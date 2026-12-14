package tuitui

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var switchWords = regexp.MustCompile(`(?i)(?:切换到|换成|换回|改用|交给|让|使用|换用|切到|用)\s*(claude(?: code)?|codex)(?:\s*来(?:做|处理|开发))?|(?:switch to|use|let)\s+(claude|codex)\b`)
var taskWords = regexp.MustCompile(`(?i)^(?:需求[：:]|派单[：:]?|新需求|(?:请|帮我|给我|想要|我想|我要|请帮我|我们需要)*\s*(?:新增|开发|实现|修复|添加|做一个)|(?:build|implement|fix|add)\s+)`)

func chooseEngine(text string) (string, string) {
	if strings.HasPrefix(text, "/model ") {
		v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(text, "/model ")))
		if v == "codex" || v == "claude" {
			return v, ""
		}
	}
	loc := switchWords.FindStringIndex(text)
	if loc == nil || strings.ContainsAny(text, "?？") {
		return "", text
	}
	prefix := strings.TrimSpace(text[:loc[0]])
	if strings.HasSuffix(prefix, "不") || strings.HasSuffix(prefix, "别") || strings.HasSuffix(prefix, "不要") {
		return "", text
	}
	target := "codex"
	if strings.Contains(strings.ToLower(text[loc[0]:loc[1]]), "claude") {
		target = "claude"
	}
	rest := strings.Trim(prefix+" "+text[loc[1]:], " \n，,。!！吧")
	if strings.HasSuffix(rest, "这个需求") {
		rest = "/task " + strings.TrimSuffix(rest, "这个需求")
	}
	if rest == "继续" || rest == "继续处理" {
		rest = ""
	}
	return target, rest
}

func (c *crew) accept(in crewInput) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var stop bool
	err := c.change(func(tx *sql.Tx) error {
		res, err := tx.Exec("INSERT OR IGNORE INTO events VALUES(?,?,?,?)", in.ID, in.Key, in.User, time.Now().Unix())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		t, err := getTask(tx, "active=1")
		if err != nil {
			return err
		}
		reply := func(s string) error { return enqueue(tx, notice{User: in.User, Body: s}) }
		s := strings.TrimSpace(in.Text)
		if len(in.Images) > 0 {
			if len(in.Images) > maxCrewImages {
				return reply(c.text.T(core.MsgCrewImageLimit))
			}
			if s == "" {
				s = c.text.T(core.MsgCrewImagePrompt)
			}
		}
		if s == "/queue" {
			return c.showQueue(tx, in.User, reply)
		}
		if id, ok := strings.CutPrefix(s, "/cancel_queued "); ok {
			return c.cancelQueued(tx, in.User, strings.TrimSpace(id), reply)
		}
		if (s == "换回刚才的模型" || s == "换回上一个模型") && t != nil && t.Owner == in.User && t.PreviousEngine != "" {
			s = "/model " + t.PreviousEngine
		}
		queueID := ""
		if strings.HasPrefix(s, "/reply ") {
			code, answer, ok := strings.Cut(strings.TrimPrefix(s, "/reply "), " ")
			if t == nil || t.Owner != in.User || t.State != "question" || code != t.Pending || !ok || strings.TrimSpace(answer) == "" {
				return reply(c.text.T(core.MsgCrewStale))
			}
			// Keep explicit answers as data, even if they contain a slash command.
			s = "↳ " + answer
		}
		if s == "/whoami" {
			return reply(in.User)
		}
		if s == "/help" {
			return reply(c.text.T(core.MsgCrewHelp))
		}
		if s == "/projects" {
			return reply(c.text.Tf(core.MsgCrewProjects, c.projectList()))
		}
		if s == "/sessions" {
			return listTasks(tx, in.User, reply)
		}
		if t != nil && t.Owner != in.User && t.Stage != "chat" && t.State != "done" {
			return reply(c.text.T(core.MsgCrewBusy))
		}
		if t != nil && t.Owner != in.User {
			if t.State == "running" || t.State == "queued" {
				return reply(c.text.T(core.MsgCrewBusy))
			}
			if err = archive(tx, t); err != nil {
				return err
			}
			t = nil
		}
		if id, ok := strings.CutPrefix(s, "/apply "); ok {
			return c.applyQueued(tx, t, in, strings.TrimSpace(id), reply)
		}
		if id, ok := strings.CutPrefix(s, "/take "); ok {
			if t != nil && (t.State == "running" || t.State == "queued" || t.Stage != "chat" && t.State != "done") {
				return reply(c.text.T(core.MsgCrewBusy))
			}
			item, e := loadCrewQueued(tx, in.User, strings.TrimSpace(id))
			if errors.Is(e, sql.ErrNoRows) || e == nil && item.Kind != "task" {
				return reply(c.text.T(core.MsgCrewStale))
			}
			if e != nil {
				return e
			}
			queueID = item.ID
			s = item.Text
		}
		if in.CardID != "" {
			var cardID string
			if t == nil || tx.QueryRow("SELECT msg FROM cards WHERE task=?", t.actionCardKey(s)).Scan(&cardID) != nil || cardID != in.CardID {
				return reply(c.text.T(core.MsgCrewStale))
			}
		}
		if s == "/detail" {
			if t == nil {
				return reply(c.text.T(core.MsgCrewStale))
			}
			card := c.render(t)
			return reply(fmt.Sprint(card["summary"]) + "\n" + card["body"].(map[string]string)["content"])
		}
		if s == "/stop" || strings.HasPrefix(s, "/stop ") {
			if t == nil || s != "/stop" && s != "/stop "+t.Run {
				return reply(c.text.T(core.MsgCrewStale))
			}
			if t.Stopping {
				return reply(c.text.T(core.MsgCrewStopping))
			}
			if t.State == "paused" || t.State == "done" {
				return reply(c.text.T(core.MsgCrewStale))
			}
			stop = c.activeRun != "" && t.Run == c.activeRun
			if stop {
				t.Stopping = true
				return c.save(tx, t)
			}
			if err = endRun(tx, t, "stopped", agentAnswer{}); err != nil {
				return err
			}
			t.applyEngine()
			t.State = "paused"
			t.Pending = ""
			t.Progress = c.text.T(core.MsgCrewStopped)
			return c.save(tx, t)
		}
		if t != nil && (t.State == "running" || t.State == "queued") {
			if in.File != nil {
				return reply(c.text.T(core.MsgCrewFileBusy))
			}
			if s == "/status" {
				return c.save(tx, t)
			}
			if engine, rest := chooseEngine(s); engine != "" && rest == "" {
				if t.State == "running" {
					t.NextEngine = engine
				} else {
					t.setEngine(engine)
				}
				return c.save(tx, t)
			}
			if strings.HasPrefix(s, "/task ") || taskWords.MatchString(s) || strings.HasPrefix(s, "/append ") || !strings.HasPrefix(s, "/") {
				return c.enqueueInput(tx, t, in, s, reply)
			}
			return reply(c.text.T(core.MsgCrewBusy))
		}
		if s == "/clear" || s == "/clear_cur" {
			if err = clearTasks(tx, in.User, s == "/clear"); err != nil {
				return err
			}
			return reply(c.text.T(core.MsgCrewCleared))
		}
		if strings.HasPrefix(s, "/resume ") {
			old, err := getTask(tx, "id=? AND owner=?", strings.TrimSpace(s[8:]), in.User)
			if err != nil {
				return err
			}
			if old == nil {
				return reply(c.text.T(core.MsgCrewStale))
			}
			if t != nil && t.ID != old.ID {
				if err = archive(tx, t); err != nil {
					return err
				}
			}
			t = old
			s = "/resume"
		}
		start := s == "/new" || strings.HasPrefix(s, "/new ")
		if t == nil || start {
			if t != nil {
				if err = archive(tx, t); err != nil {
					return err
				}
			}
			t = &crewTask{ID: newID()[:12], Owner: in.User, Engine: "codex", Stage: "chat", State: "idle"}
			if start {
				s = strings.TrimSpace(strings.TrimPrefix(s, "/new"))
			}
		}
		if in.File != nil && s == "" {
			return c.acceptStandaloneFile(tx, t, *in.File, reply)
		}
		if name, question, ok := workspaceSwitch(s); ok {
			return c.selectWorkspace(tx, t, name, "", question, in.Images, in.File, reply)
		}
		if t.State == "workspace" || strings.HasPrefix(s, "/project ") {
			return c.selectProject(tx, t, s, in.Images, in.File, reply)
		}
		if t.WorkspaceQuestion != "" && t.Stage == "chat" && s != "" && !strings.HasPrefix(s, "/") {
			return c.selectProject(tx, t, s, in.Images, in.File, reply)
		}
		if s == "" || s == "/status" || s == "/model" {
			return c.save(tx, t)
		}
		if s == "/resume" {
			if t.State == "paused" {
				if t.Stage == "spec" && t.Target == nil && (c.cfg.Work == "" || c.cfg.RequireProject || len(c.cfg.Projects) > 0) && t.Spec == "" {
					t.State = "workspace"
				} else if t.Question != "" {
					t.State = "question"
					t.Pending = newID()
				} else if t.Stage == "spec" && t.Spec != "" && !t.approvedSpec() || t.Stage == "plan" && t.Plan != "" && !t.canWrite() {
					t.State = "review"
					t.Pending = newID()
				} else {
					t.State = "queued"
				}
				t.Progress = ""
			}
			return c.save(tx, t)
		}
		if strings.HasPrefix(s, "/approve") || strings.HasPrefix(s, "/revise") || strings.HasPrefix(s, "/reject") {
			return c.decide(tx, t, in, s, reply)
		}
		if t.State == "paused" {
			if engine, rest := chooseEngine(s); engine != "" && rest == "" {
				t.setEngine(engine)
				return c.save(tx, t)
			}
			return reply(c.text.T(core.MsgCrewStopped))
		}
		if engine, rest := chooseEngine(s); engine != "" {
			t.setEngine(engine)
			s = rest
			if s == "" {
				return c.save(tx, t)
			}
		}
		if strings.HasPrefix(s, "/append ") || t.Stage != "chat" && t.State != "done" && (strings.HasPrefix(s, "/task ") || taskWords.MatchString(s)) {
			return c.enqueueInput(tx, t, in, s, reply)
		}
		if t.State == "review" {
			return reply(c.text.Tf(core.MsgCrewUseCode, t.Pending))
		}
		freshCard := t.Stage == "chat" || t.State == "done"
		if strings.HasPrefix(s, "/patrol ") && t.canWrite() {
			t.Tests = strings.Fields(strings.TrimPrefix(s, "/patrol "))
		} else if strings.HasPrefix(s, "/task ") || taskWords.MatchString(s) && (t.Stage == "chat" || t.State == "done") {
			if t.Stage != "chat" && t.State != "done" {
				return reply(c.text.T(core.MsgCrewBusy))
			}
			name, branch, goal, ok := taskSelection(strings.TrimSpace(strings.TrimPrefix(s, "/task ")))
			if !ok {
				return reply(c.text.Tf(core.MsgCrewProjects, c.projectList()))
			}
			target := t.Target
			if name != "" || branch != "" || target == nil || t.State == "done" {
				target, err = c.chooseTarget(c.canonicalProject(name), branch)
				if err != nil || target == nil && branch != "" {
					return reply(c.text.Tf(core.MsgCrewTargetInvalid, c.projectList()))
				}
			}
			if t.State == "done" || changedTarget(t.Target, target) {
				if err = archive(tx, t); err != nil {
					return err
				}
				pending, e := takeArchivedPendingFile(tx, t)
				if e != nil {
					return e
				}
				t = &crewTask{ID: newID()[:12], Owner: in.User, Engine: t.Engine, PendingFile: pending}
			}
			t.Target = target
			s = goal
			t.Stage = "spec"
			t.AutoAdvance = c.automaticEnabled()
			t.Goal = goal
			t.ImageURLs = in.Images
			t.DevelopmentID = newID()[:12]
			if queueID != "" {
				if _, err = tx.Exec("DELETE FROM crew_queue WHERE id=?", queueID); err != nil {
					return err
				}
			}
			if t.Target == nil && (c.cfg.Work == "" || c.cfg.RequireProject || len(c.cfg.Projects) > 0) {
				t.State = "workspace"
				t.bindFile(in.File)
				if freshCard {
					if err := t.beginCard(tx); err != nil {
						return err
					}
				}
				t.History = append(t.History, crewTurn{"user", s})
				if err := c.save(tx, t); err != nil {
					return err
				}
				return reply(c.text.Tf(core.MsgCrewProjects, c.projectList()))
			}
		} else if strings.HasPrefix(s, "/") {
			return reply(c.text.T(core.MsgCrewHelp))
		}
		if t.State == "done" && len(t.Tests) == 0 {
			// Follow-up questions cannot reuse an old plan's write privileges.
			t.Stage = "chat"
			t.Goal = ""
			t.DevelopmentID = ""
			t.Spec = ""
			t.Plan = ""
			t.SpecHash = ""
			t.PlanHash = ""
		}
		if t.State == "question" {
			if _, err = tx.Exec("INSERT INTO approvals VALUES(?,?,?,?,?,?,?,?,?)", t.Pending, t.ID, t.Stage, t.Version, digest(t.Question), in.User, "answered", in.ID, time.Now().Unix()); err != nil {
				return err
			}
		}
		if freshCard {
			if err := t.beginCard(tx); err != nil {
				return err
			}
		}
		t.ImageURLs = in.Images
		if len(t.Tests) == 0 {
			t.bindFile(in.File)
		}
		t.State = "queued"
		t.Pending = ""
		t.Question = ""
		t.Progress = ""
		t.History = append(t.History, crewTurn{"user", s})
		return c.save(tx, t)
	})
	if err == nil && stop && c.cancel != nil {
		c.cancel()
	}
	return err
}

func changedTarget(old, next *crewTarget) bool {
	return old != nil && (next == nil || old.Repo != next.Repo || old.Branch != next.Branch || old.Base != next.Base || old.Prepared != next.Prepared)
}

func (c *crew) selectProject(tx *sql.Tx, t *crewTask, input string, images []string, file *tuituiFile, reply func(string) error) error {
	if input == "" || input == "/status" {
		return c.save(tx, t)
	}
	if t.Stage != "chat" && t.State != "workspace" {
		return reply(c.text.T(core.MsgCrewTargetLocked))
	}
	if t.State == "paused" {
		return reply(c.text.T(core.MsgCrewStopped))
	}
	selection := strings.Fields(strings.TrimPrefix(input, "/project "))
	if len(selection) < 1 || len(selection) > 2 {
		return reply(c.text.Tf(core.MsgCrewProjects, c.projectList()))
	}
	branch := ""
	if len(selection) == 2 {
		branch = selection[1]
	}
	return c.selectWorkspace(tx, t, selection[0], branch, "", images, file, reply)
}

func (c *crew) selectWorkspace(tx *sql.Tx, t *crewTask, name, branch, question string, images []string, file *tuituiFile, reply func(string) error) error {
	if t.Stage != "chat" && t.State != "workspace" {
		return reply(c.text.T(core.MsgCrewTargetLocked))
	}
	if t.State == "paused" {
		return reply(c.text.T(core.MsgCrewStopped))
	}
	target, err := c.chooseTarget(c.canonicalProject(name), branch)
	if err != nil || target == nil {
		if question != "" && t.Stage == "chat" {
			t.WorkspaceQuestion = question
			t.ImageURLs = images
			if file != nil {
				t.PendingFile = file
			}
			if err = c.save(tx, t); err != nil {
				return err
			}
		}
		return reply(c.text.Tf(core.MsgCrewTargetInvalid, c.projectList()))
	}
	if len(images) == 0 && t.WorkspaceQuestion != "" {
		images = t.ImageURLs
	}
	question = firstNonEmpty(question, t.WorkspaceQuestion)
	t.WorkspaceQuestion = ""
	if t.Stage == "chat" && (changedTarget(t.Target, target) || t.Target == nil && len(t.History) > 0) {
		if err = archive(tx, t); err != nil {
			return err
		}
		pending, e := takeArchivedPendingFile(tx, t)
		if e != nil {
			return e
		}
		t = &crewTask{ID: newID()[:12], Owner: t.Owner, Engine: t.Engine, Stage: "chat", State: "idle", PendingFile: pending}
	}
	t.Target = target
	if len(images) > 0 {
		t.ImageURLs = images
		if question == "" && t.Stage == "chat" {
			question = c.text.T(core.MsgCrewImagePrompt)
		}
	}
	if t.State == "workspace" {
		if file != nil || t.File == nil {
			t.bindFile(file)
		}
		t.State = "queued"
	} else if question != "" {
		t.bindFile(file)
		if err := t.beginCard(tx); err != nil {
			return err
		}
		t.State = "queued"
		t.Question = ""
		t.Pending = ""
		t.Progress = ""
		t.History = append(t.History, crewTurn{"user", question})
	}
	if t.State != "queued" && file != nil {
		return c.acceptStandaloneFile(tx, t, *file, reply)
	}
	return c.save(tx, t)
}

const policyActor = "system:policy"

func (t *crewTask) recordDecision(tx *sql.Tx, actor, decision, event string) error {
	hash := digest(t.Spec)
	pending := t.Pending
	if t.Stage == "plan" {
		if decision != "rejected" && !t.approvedSpec() {
			return errors.New("the specification no longer matches the approved version")
		}
		hash = digest(t.SpecHash + "\n" + t.Plan)
	}
	_, err := tx.Exec("INSERT INTO approvals VALUES(?,?,?,?,?,?,?,?,?)", t.Pending, t.ID, t.Stage, t.Version, hash, actor, decision, event, time.Now().Unix())
	if err != nil {
		return err
	}
	t.Pending, t.Progress = "", ""
	t.State = "queued"
	if decision == "rejected" {
		return nil
	}
	if t.Stage == "spec" {
		t.SpecHash = hash
		t.SpecApproval = pending
		t.ApprovedTarget = t.targetFingerprint()
		t.Stage = "plan"
	} else {
		t.PlanHash = hash
		t.PlanApproval = pending
		t.Stage = "work"
	}
	return nil
}

func (c *crew) decide(tx *sql.Tx, t *crewTask, in crewInput, s string, reply func(string) error) error {
	if t.State != "review" || t.Pending == "" || (t.Stage != "spec" && t.Stage != "plan") {
		return reply(c.text.T(core.MsgCrewStale))
	}
	allowMR := s == "/approve "+t.Pending+" mr" && t.Stage == "plan" && t.offersDelivery()
	approved := s == "/approve "+t.Pending || allowMR
	revise := strings.HasPrefix(s, "/revise ") && in.CardID == ""
	reject := s == "/reject "+t.Pending
	if !approved && !revise && !reject {
		return reply(c.text.T(core.MsgCrewStale))
	}
	decision := "rejected"
	if approved {
		decision = "approved"
	}
	if allowMR {
		if _, err := tx.Exec("INSERT INTO crew_delivery_authority VALUES(?,?,?)", t.Pending, t.ID, in.User); err != nil {
			return err
		}
	}
	if t.Stage == "plan" {
		t.MRAllowed = allowMR
	}
	key := t.reviewCardKey()
	if err := c.closeReviewCard(tx, t, key, decision); err != nil {
		return err
	}
	if err := t.recordDecision(tx, in.User, decision, in.ID); err != nil {
		return err
	}
	if !approved {
		t.PreviousPlan = t.Plan
		t.Plan = ""
		t.PlanHash = ""
		t.MRAllowed, t.DeliverRequested = false, false
		feedback := strings.TrimSpace(strings.TrimPrefix(s, "/revise "))
		if t.Stage == "spec" || strings.HasPrefix(feedback, "spec ") {
			t.Stage = "spec"
			t.PreviousSpec = t.Spec
			t.Spec = ""
			t.SpecHash = ""
		}
		if reject {
			t.Question = c.text.T(core.MsgCrewFeedback)
			t.State = "question"
			t.Pending = newID()
		} else {
			t.History = append(t.History, crewTurn{"user", feedback})
		}
	}
	return c.save(tx, t)
}

func archive(tx *sql.Tx, t *crewTask) error {
	_, err := tx.Exec("UPDATE tasks SET active=0 WHERE id=?", t.ID)
	return err
}
func clearTasks(tx *sql.Tx, user string, all bool) error {
	for _, query := range []string{
		"DELETE FROM crew_queue WHERE owner=? AND (? OR task IN (SELECT id FROM tasks WHERE active=1))",
		"DELETE FROM outbox WHERE user=? AND (? OR task IN (SELECT id FROM tasks WHERE active=1))",
		"DELETE FROM cards WHERE EXISTS (SELECT 1 FROM tasks WHERE owner=? AND (? OR active=1) AND (cards.task=id OR substr(cards.task,1,length(id)+1)=id||':'))",
		"DELETE FROM tasks WHERE owner=? AND (? OR active=1)",
	} {
		if _, err := tx.Exec(query, user, all); err != nil {
			return err
		}
	}
	return nil
}
func listTasks(tx *sql.Tx, user string, reply func(string) error) error {
	rows, err := tx.Query("SELECT id,stage,state FROM tasks WHERE owner=? ORDER BY updated DESC LIMIT 20", user)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out strings.Builder
	out.WriteString("/resume <ID>")
	for rows.Next() {
		var id, stage, state string
		if err = rows.Scan(&id, &stage, &state); err != nil {
			return err
		}
		fmt.Fprintf(&out, "\n%s · %s · %s", id, stage, state)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return reply(out.String())
}
