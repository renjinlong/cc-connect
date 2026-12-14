package tuitui

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type crewAction struct {
	User         struct{ Account, UID string }
	Sender       struct{ Account, UID string }
	Conversation struct{ Type string }
	MsgID        string
	Action       []struct{ Value json.RawMessage }
}
type actionValue struct {
	Command string `json:"command"`
	Token   string `json:"token"`
}

func (p *Platform) crewInput(data []byte, frame *tuituiFrame) (crewInput, bool) {
	body := frame.Body
	id := frame.EventID()
	var meta struct {
		Header map[string]any
		Body   struct {
			Bot   bool   `json:"user_is_bot"`
			Group string `json:"group_id"`
			Data  json.RawMessage
		}
	}
	if json.Unmarshal(data, &meta) != nil || meta.Body.Bot || meta.Body.Group != "" || body.Data.GroupID != "" {
		return crewInput{}, false
	}
	if app, _ := meta.Header["X-Tuitui-Robot-Appid"].(string); app != "" && app != p.appID {
		return crewInput{}, false
	}
	user := normalizeID(firstNonEmpty(body.User, body.UID))
	text := strings.TrimSpace(body.Data.Text)
	key := firstNonEmpty(body.Data.MsgID, id)
	in := crewInput{}
	switch body.Event {
	case "single_chat":
		in.Images = crewImageURLs(body.Data)
		in.File = crewFile(body.Data)
		if text == "" && len(in.Images) == 0 && in.File == nil {
			return in, false
		}
	case "interactive_action":
		var nested struct{ Message json.RawMessage }
		raw := meta.Body.Data
		if json.Unmarshal(raw, &nested) == nil && len(nested.Message) > 0 {
			raw = nested.Message
		}
		var a crewAction
		if json.Unmarshal(raw, &a) != nil || a.Conversation.Type == "group" || len(a.Action) != 1 || a.MsgID == "" {
			return in, false
		}
		user = normalizeID(firstNonEmpty(a.User.Account, body.User, a.Sender.Account, a.User.UID, body.UID))
		value := a.Action[0].Value
		var encoded string
		if json.Unmarshal(value, &encoded) == nil {
			value = []byte(encoded)
		}
		var action actionValue
		if json.Unmarshal(value, &action) != nil || action.Token == "" {
			return in, false
		}
		switch action.Command {
		case "approve", "approve_mr", "reject", "stop":
		default:
			return in, false
		}
		text = "/" + action.Command + " " + action.Token
		if action.Command == "approve_mr" {
			text = "/approve " + action.Token + " mr"
		}
		in.CardID = a.MsgID
		key = a.MsgID + ":" + text
	default:
		return in, false
	}
	if user == "" || user == normalizeID(p.appID) || !core.AllowList(p.allowFrom, user) || allowListConfigured(p.ignoreFrom, user) || key == "" {
		return in, false
	}
	in.ID = firstNonEmpty(id, user+":"+key)
	in.Key = body.Event + ":" + user + ":" + key
	in.User = user
	in.Text = text
	return in, true
}

func (p *Platform) persistFrame(data []byte, frame *tuituiFrame) error {
	if in, ok := p.crewInput(data, frame); ok {
		return p.crew.accept(in)
	}
	return nil
}

func (c *crew) render(t *crewTask) map[string]any {
	label := map[string]core.MsgKey{"workspace": core.MsgCrewTargetWaiting, "review": core.MsgCrewReview, "question": core.MsgCrewQuestion, "paused": core.MsgCrewStopped, "running": core.MsgCrewRunning, "queued": core.MsgCrewQueued, "idle": core.MsgCrewIdle, "done": core.MsgCrewDone}
	model := firstNonEmpty(t.Model, c.text.T(core.MsgCrewUnknown))
	title := fmt.Sprintf("%s · %s · %s", t.Engine, model, t.ID)
	if t.NextEngine != "" {
		title += " → " + t.NextEngine
	}
	status := fmt.Sprintf("%s · %s", strings.ToUpper(t.Stage), c.text.T(label[t.State]))
	if t.Stopping {
		status = c.text.T(core.MsgCrewStopping)
	} else if t.Wait != "" {
		status = c.text.T(core.MsgKey(t.Wait))
	}
	if t.Version > 0 {
		status += fmt.Sprintf(" · v%d", t.Version)
	}
	if t.State == "running" {
		status += " · " + time.Since(time.Unix(t.Started, 0)).Truncate(time.Second).String()
	}
	project := ""
	if t.Target != nil {
		project = t.Target.Name + " · " + t.Target.Branch
	}
	if t.State == "workspace" {
		project = c.text.Tf(core.MsgCrewProjects, c.projectList())
	}
	if t.DevelopmentID != "" {
		project = strings.TrimSpace(project + " · " + t.DevelopmentID)
	}
	goal := t.Goal
	if goal == "" && t.Stage == "chat" {
		for i := len(t.History) - 1; i >= 0; i-- {
			if t.History[i].Role == "user" {
				goal = t.History[i].Text
				break
			}
		}
	}
	content := strings.Join(nonEmpty([]string{project, short(goal, 130), t.Progress, short(t.Question, 220), c.activityText(t, time.Now())}), "\n")
	var actions []map[string]any
	button := func(cmd, token string, k core.MsgKey) {
		actions = append(actions, map[string]any{"name": cmd, "text": c.text.T(k), "value": actionValue{Command: cmd, Token: token}})
	}
	if t.State == "question" {
		content += "\n/reply " + t.Pending + " …"
	}
	if t.State == "review" && t.Pending != "" {
		button("approve", t.Pending, core.MsgCrewApprove)
		if t.Stage == "plan" && t.offersDelivery() {
			button("approve_mr", t.Pending, core.MsgCrewApproveMR)
		}
		button("reject", t.Pending, core.MsgCrewRevise)
		content += "\n/approve " + t.Pending
		if t.Stage == "plan" && t.offersDelivery() {
			content += "\n/approve " + t.Pending + " mr"
		}
	}
	if t.State == "running" && !t.Stopping {
		button("stop", t.Run, core.MsgCrewStop)
	}
	card := map[string]any{
		"head":    map[string]string{"text": title, "bgcolor": "#185ABD", "tcolor": "#FFFFFF"},
		"body":    map[string]string{"title": status, "content": strings.TrimSpace(content)},
		"summary": title + " · " + status,
		"footer":  []map[string]string{{"text": c.cfg.Employee + " · @" + t.Owner + " · /status · /detail"}},
	}
	if len(actions) > 0 {
		card["action"] = actions
	}
	return card
}
func short(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
func (p *Platform) sendCrewCard(ctx context.Context, user, existing string, card map[string]any) (string, error) {
	path := "/robot/message/custom/send"
	payload := map[string]any{"msgtype": "interactive", "interactive": card, "tousers": []string{user}}
	if existing != "" {
		path = "/robot/message/custom/modify"
		payload["tousers"] = []map[string]string{{"user": user, "msgid": existing}}
	}
	var result struct {
		Code int    `json:"errcode"`
		ID   string `json:"msgid"`
		IDs  []struct {
			ID string `json:"msgid"`
		} `json:"msgids"`
	}
	if err := p.postJSON(ctx, path, payload, &result); err != nil {
		return "", err
	}
	if result.Code != 0 {
		return "", fmt.Errorf("card API: %d", result.Code)
	}
	if existing != "" {
		return existing, nil
	}
	if len(result.IDs) > 0 && result.ID == "" {
		result.ID = result.IDs[0].ID
	}
	if result.ID == "" {
		return "", errors.New("card ID missing")
	}
	return result.ID, nil
}

func (p *Platform) dispatchNotice(ctx context.Context, n notice) error {
	c := p.crew
	if !n.Card {
		return p.sendText(ctx, replyContext{chatID: n.User, chatType: chatTypeDirect}, n.Body)
	}
	t, err := getTask(c.db, "id=? AND owner=?", n.Task, n.User)
	if err != nil || t == nil {
		return err
	}
	key := firstNonEmpty(n.Key, t.cardKey())
	card, err := c.noticeCard(t, n)
	if err != nil || card == nil {
		return err
	}
	var existing string
	err = c.db.QueryRow("SELECT msg FROM cards WHERE task=?", key).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	id, err := p.sendCrewCard(ctx, t.Owner, existing, card)
	if err != nil {
		return err
	}
	if existing == "" {
		_, err = c.db.Exec("INSERT OR REPLACE INTO cards SELECT ?,? FROM tasks WHERE id=? AND owner=?", key, id, t.ID, n.User)
	}
	return err
}
func (p *Platform) flush(ctx context.Context) error {
	var n notice
	var id int64
	var attempts int
	db := p.crew.db
	err := db.QueryRow("SELECT id,user,task,body,card,attempts,card_key FROM outbox WHERE due<=? ORDER BY priority DESC,id LIMIT 1", time.Now().Unix()).Scan(&id, &n.User, &n.Task, &n.Body, &n.Card, &attempts, &n.Key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err = p.dispatchNotice(deadline, n); err != nil {
		slog.Warn("crew: delivery deferred", "attempt", attempts+1, "kind", fmt.Sprintf("%T", err))
		if n.Card && attempts >= 2 {
			t, e := getTask(db, "id=? AND owner=?", n.Task, n.User)
			if e != nil {
				return e
			}
			if t != nil {
				card, e := p.crew.noticeCard(t, n)
				if e != nil {
					return e
				}
				if card != nil {
					body, _ := card["body"].(map[string]any)
					_, e = db.Exec("UPDATE outbox SET body=?,card=0,attempts=0 WHERE id=?", fmt.Sprint(card["summary"])+"\n"+fmt.Sprint(body["content"]), id)
					return e
				}
			}
		} else {
			_, e := db.Exec("UPDATE outbox SET attempts=attempts+1,due=? WHERE id=?", time.Now().Unix()+(1<<min(attempts, 6)), id)
			return e
		}
	}
	_, err = db.Exec("DELETE FROM outbox WHERE id=?", id)
	return err
}
func (p *Platform) serveCrew(ctx context.Context) {
	defer p.crewWG.Done()
	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if time.Since(last) >= 15*time.Second {
				last = time.Now()
				if t, err := p.crew.active(); err == nil && t != nil && t.State == "running" {
					if err = p.crew.change(func(tx *sql.Tx) error {
						job, e := getTask(tx, "id=? AND active=1 AND state='running'", t.ID)
						if e != nil || job == nil {
							return e
						}
						return p.crew.queueCards(tx, job)
					}); err != nil {
						slog.Warn("crew: heartbeat failed", "error", err)
					}
				}
			}
		case <-p.crew.wake:
		}
		if err := p.flush(ctx); err != nil {
			slog.Warn("crew: outbox error", "error", err)
		}
	}
}

func loadCrewConfig(path string) (crewConfig, error) {
	var cfg crewConfig
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	err = d.Decode(&cfg)
	return cfg, err
}
