package tuitui

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
		answer, err := c.executeRun(runCtx, t)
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

func (c *crew) executeRun(ctx context.Context, t *crewTask) (answer agentAnswer, err error) {
	release, err := c.leaseWorkspace(ctx, t)
	if err != nil {
		return answer, err
	}
	defer func() { err = errors.Join(err, release()) }()
	if len(t.Tests) > 0 {
		return c.patrol(ctx, t)
	}
	if t.DeliverRequested {
		root, err := c.prepareWorkspace(ctx, t)
		if err != nil {
			return answer, err
		}
		answer.MR, err = c.deliverMR(ctx, t, root)
		return answer, err
	}
	return c.ask(ctx, t)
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
		latest.LastActive = time.Now().Unix()
		if step != "" {
			latest.Progress = short(step, 100)
		}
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
	if t.Stage == "chat" && len(t.ImageURLs) == 0 && t.File == nil && t.Target != nil && len(t.History) > 0 && repositoryInventory(t.History[len(t.History)-1].Text) {
		text, err := c.inspectProject(ctx, t, root)
		return agentAnswer{Text: text}, err
	}
	var images []core.ImageAttachment
	prompt := t.prompt()
	stageDir := ""
	if len(t.ImageURLs) > 0 || t.File != nil {
		stage, stageErr := os.MkdirTemp(filepath.Dir(c.cfg.DB), "attachment-turn-")
		if stageErr != nil {
			if t.File != nil {
				return answer, errCrewFile
			}
			return answer, errCrewImage
		}
		stageDir = stage
		defer func() {
			if e := os.RemoveAll(stageDir); e != nil {
				slog.Warn("crew: attachment staging cleanup failed", "run", t.Run)
			}
		}()
	}
	if t.File != nil {
		c.update(t, "", c.text.T(core.MsgCrewFileReading))
		ref, e := c.stageCrewFile(ctx, t, stageDir)
		if e != nil {
			return answer, e
		}
		prompt += ref
	}
	if len(t.ImageURLs) > 0 {
		if c.loadImages == nil {
			return answer, errCrewImage
		}
		c.update(t, "", c.text.T(core.MsgCrewImageReading))
		images, err = c.loadImages(ctx, t.ImageURLs)
		if err != nil {
			return answer, err
		}
		for i := range images {
			images[i].TransientDir = stageDir
		}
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
	if err = session.Send(prompt, t.Run, images, nil); err != nil {
		return answer, err
	}
	var lastText time.Time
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
					if time.Since(lastText) >= time.Second {
						lastText = time.Now()
						c.update(t, answer.Model, "")
					}
				}
			case core.EventToolUse, core.EventToolResult:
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
		t.Wait = ""
		if a.Evidence != nil {
			if failure != nil {
				a.Evidence.Valid = false
			}
			if err = storeCrewEvidence(tx, t, *a.Evidence); err != nil {
				return err
			}
		}
		if len(a.MR) > 0 {
			if err = saveCrewMR(tx, t, a.MR); err != nil {
				return err
			}
		}
		if t.Stopping {
			t.Stopping = false
			t.State = "paused"
			t.Pending = ""
			t.ImageURLs = nil
			t.File = nil
			t.Progress = c.text.T(core.MsgCrewStopped)
			t.applyEngine()
			if err = endRun(tx, t, "stopped", a); err != nil {
				return err
			}
			return c.save(tx, t)
		}
		status := "finished"
		message := strings.TrimSpace(a.Text)
		if failure != nil {
			status = "failed"
			t.State = "paused"
			message = c.text.T(core.MsgCrewFailed)
			if errors.Is(failure, errCrewImage) || errors.Is(failure, errCrewFile) {
				if errors.Is(failure, errCrewFile) {
					message = c.text.T(core.MsgCrewFileFailed)
				} else {
					message = c.text.T(core.MsgCrewImageFailed)
				}
				t.ImageURLs = nil
				t.File = nil
				if t.Stage == "chat" {
					t.State = "idle"
				} else {
					t.State = "question"
					t.Question = message
					t.Pending = newID()
				}
			}
			if t.DeliverRequested {
				message = c.text.T(core.MsgCrewDeliveryPending)
				if len(a.MR) > 0 {
					message += "\n" + c.renderMRs(a.MR)
				}
			}
			if errors.Is(failure, errWorkspaceCheck) {
				message = c.text.T(core.MsgCrewWorkspaceCheck)
			}
			if len(t.Tests) > 0 {
				message = c.text.T(core.MsgCrewDeviceFailed)
			}
			t.Progress = message
			slog.Warn("crew: job interrupted", "run", t.Run, "kind", fmt.Sprintf("%T", failure))
		} else if len(a.MR) > 0 {
			t.DeliverRequested = false
			t.State = "done"
			t.Progress = c.renderMRs(a.MR)
			message = t.Progress
		} else if len(t.Tests) > 0 {
			if a.Evidence != nil && !a.Evidence.Valid {
				message += "\n" + c.text.T(core.MsgCrewEvidenceStale)
			}
			t.History = append(t.History, crewTurn{"patrol", message})
			t.Tests = nil
			t.State = "queued"
		} else {
			t.ImageURLs = nil
			t.File = nil
			t.History = append(t.History, crewTurn{t.Engine, message})
			message = c.next(t, message)
			if t.State == "review" && t.AutoAdvance && c.automaticEnabled() {
				if err := t.recordDecision(tx, policyActor, "automatic", t.Run); err != nil {
					return err
				}
				message += "\n" + c.text.T(core.MsgCrewAutomatic)
			}
		}
		t.applyEngine()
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

func (t *crewTask) reviewText(body string) string {
	text := fmt.Sprintf("%s · v%d · %s\n%s", strings.ToUpper(t.Stage), t.Version, t.ID, body)
	if t.AutoAdvance {
		return text
	}
	return text + "\n/approve " + t.Pending
}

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
		return t.reviewText(body)
	case "work":
		if marker == "DELIVER" && t.MRAllowed && !t.AutoAdvance {
			t.DeliverRequested = true
			t.State = "queued"
			return body
		}
		if marker == "PATROL" && body != "" {
			t.Tests = strings.Fields(body)
			t.State = "queued"
			return ""
		}
		t.State = "done"
		t.Progress = c.text.T(core.MsgCrewUnverified)
		message += "\n" + t.Progress
	}
	return message
}

func (c *crew) renderMRs(receipts []crewMergeRequest) string {
	lines := make([]string, 0, len(receipts))
	for _, mr := range receipts {
		pipeline := c.text.T(core.MsgCrewUnknown)
		if p := mr.Pipeline; p != nil && p.SHA == mr.SHA && p.Status != "" {
			pipeline = p.Status
		}
		lines = append(lines, mr.Repository+" · "+c.text.Tf(core.MsgCrewMRReceipt, mr.IID, mr.State, pipeline)+"\n"+mr.URL)
	}
	return strings.Join(lines, "\n")
}
