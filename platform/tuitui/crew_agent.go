package tuitui

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (c *crew) runJobs(ctx context.Context) {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		c.mu.Lock()
		t, err := c.claim()
		if err != nil || t == nil {
			c.mu.Unlock()
			if err != nil {
				slog.Error("crew: claim failed", "error", err)
			}
			continue
		}
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
		c.activeRun, c.cancel = t.Run, cancel
		c.mu.Unlock()
		var answer agentAnswer
		if len(t.Tests) > 0 {
			answer, err = c.patrol(runCtx, t)
		} else {
			answer, err = c.ask(runCtx, t)
		}
		cancel()
		c.mu.Lock()
		if ctx.Err() == nil {
			if e := c.complete(t, answer, err); e != nil {
				slog.Error("crew: commit run failed", "error", e)
			}
		}
		c.activeRun, c.cancel = "", nil
		c.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
	}
}

func (c *crew) update(t *crewTask, model, step string) {
	err := c.change(func(tx *sql.Tx) error {
		latest, err := getTask(tx, "active=1 AND state='running'")
		if err != nil || latest == nil || latest.Run != t.Run {
			return err
		}
		if model != "" {
			latest.Model = model
		}
		latest.Progress = step
		return c.save(tx, latest)
	})
	if err != nil {
		slog.Warn("crew: progress update failed", "error", err)
	}
}

func (c *crew) ask(ctx context.Context, t *crewTask) (agentAnswer, error) {
	var answer agentAnswer
	root, err := c.prepareWorkspace(ctx, t)
	if err != nil {
		return answer, err
	}
	opts := map[string]any{"work_dir": root}
	agentName := t.Engine
	switch t.Engine {
	case "codex":
		opts["cmd"] = t.agentCommand(c.cfg.Codex, false)
		opts["backend"] = "app_server"
		opts["mode"] = "suggest"
		if t.canWrite() {
			opts["mode"] = "auto-edit"
		}
	case "claude":
		agentName = "claudecode"
		opts["cmd"] = t.agentCommand(c.cfg.Claude, true)
		opts["mode"] = "plan"
		if t.canWrite() {
			opts["mode"] = "acceptEdits"
		} else {
			opts["disallowed_tools"] = []any{"Edit", "Write", "Bash", "NotebookEdit", "Agent", "Task", "ExitPlanMode"}
		}
	default:
		return answer, errors.New("unsupported engine")
	}
	agent, err := core.CreateAgent(agentName, opts)
	if err != nil {
		return answer, err
	}
	defer agent.Stop()
	session, err := agent.StartSession(ctx, "")
	if err != nil {
		return answer, err
	}
	defer session.Close()
	if provider, ok := session.(interface{ GetModel() string }); ok {
		if model := provider.GetModel(); model != "" {
			answer.Model = model
			c.update(t, model, "")
		}
	}
	if err = session.Send(t.prompt(), t.Run, nil, nil); err != nil {
		return answer, err
	}
	for {
		select {
		case <-ctx.Done():
			return answer, ctx.Err()
		case e, ok := <-session.Events():
			if !ok {
				return answer, errors.New("agent exited without result")
			}
			if provider, ok := session.(interface{ GetModel() string }); ok {
				if model := provider.GetModel(); model != "" && model != answer.Model {
					answer.Model = model
					c.update(t, model, "")
				}
			}
			switch e.Type {
			case core.EventModelSwitch:
				if e.ModelSwitch != nil {
					answer.Model = e.ModelSwitch.To
					c.update(t, answer.Model, "")
				}
			case core.EventText:
				if strings.TrimSpace(e.Content) != "" {
					answer.Text = e.Content
				}
			case core.EventToolUse:
				c.update(t, answer.Model, e.ToolName)
			case core.EventError:
				return answer, errors.New("model error")
			case core.EventUserInputRequest, core.EventPermissionRequest:
				if e.RequestID != "" {
					if err := session.RespondPermission(e.RequestID, core.PermissionResult{Behavior: "deny", Message: "Do not escalate. Return the pending question or blocker."}); err != nil {
						return answer, err
					}
				}
				if len(e.Questions) > 0 {
					answer.Text = "ASK\n" + e.Questions[0].Question
					return answer, nil
				}
			case core.EventResult:
				answer.Session = session.CurrentSessionID()
				if e.ResultStatus == core.ResultStatusError {
					return answer, errors.New("unsuccessful model result")
				}
				if strings.TrimSpace(e.Content) != "" {
					answer.Text = e.Content
				}
				if strings.TrimSpace(answer.Text) == "" {
					return answer, errors.New("empty result")
				}
				return answer, nil
			}
		}
	}
}

func (c *crew) complete(job *crewTask, a agentAnswer, failure error) error {
	return c.change(func(tx *sql.Tx) error {
		t, err := getTask(tx, "id=? AND active=1", job.ID)
		if err != nil || t == nil || t.Run != job.Run || t.State != "running" {
			return err
		}
		if a.Model != "" {
			t.Model = a.Model
		}
		t.Progress = ""
		status := "finished"
		message := strings.TrimSpace(a.Text)
		if failure != nil {
			status = "failed"
			t.State = "paused"
			message = c.text.T(core.MsgCrewFailed)
			if len(t.Tests) > 0 {
				message = c.text.T(core.MsgCrewDeviceFailed)
			}
			t.Progress = message
			slog.Warn("crew: job interrupted", "run", t.Run, "kind", fmt.Sprintf("%T", failure))
		} else if len(t.Tests) > 0 {
			t.History = append(t.History, crewTurn{"patrol", message})
			t.Tests = nil
			t.State = "queued"
		} else {
			t.History = append(t.History, crewTurn{t.Engine, message})
			message = c.next(t, message)
		}
		if t.NextEngine != "" {
			t.Engine = t.NextEngine
			t.NextEngine = ""
			t.Model = ""
		}
		if err = endRun(tx, t, status, a); err != nil {
			return err
		}
		if message != "" {
			if err = queueText(tx, t, message); err != nil {
				return err
			}
		}
		return c.save(tx, t)
	})
}
func queueText(tx *sql.Tx, t *crewTask, s string) error {
	runes := []rune(s)
	for len(runes) > 0 {
		n := min(len(runes), 1200)
		if err := enqueue(tx, notice{User: t.Owner, Task: t.ID, Body: string(runes[:n])}); err != nil {
			return err
		}
		runes = runes[n:]
	}
	return nil
}

var inlineQuestion = regexp.MustCompile(`(?i)^\s*[*# ]*ASK[* ]*[:：][* ]*`)

func (c *crew) next(t *crewTask, message string) string {
	if loc := inlineQuestion.FindStringIndex(message); loc != nil {
		message = "ASK\n" + message[loc[1]:]
	}
	marker, body, _ := strings.Cut(message, "\n")
	marker = strings.Trim(strings.TrimSpace(marker), "#*:：` ")
	body = strings.TrimSpace(body)
	if strings.EqualFold(marker, "ASK") && body != "" {
		t.State = "question"
		t.Pending = newID()
		t.Question = body
		return body
	}
	switch t.Stage {
	case "chat":
		t.State = "idle"
	case "spec", "plan":
		if !strings.EqualFold(marker, t.Stage) || body == "" {
			t.State = "question"
			t.Pending = newID()
			t.Question = message
			return message
		}
		if t.Stage == "spec" {
			t.Spec = body
		} else {
			t.Plan = body
		}
		t.Version++
		t.State = "review"
		t.Pending = newID()
		return fmt.Sprintf("%s · v%d · %s\n%s\n/approve %s", strings.ToUpper(t.Stage), t.Version, t.ID, body, t.Pending)
	case "work":
		if marker == "PATROL" && body != "" {
			t.Tests = strings.Fields(body)
			t.State = "queued"
			return ""
		}
		t.State = "done"
	}
	return message
}
