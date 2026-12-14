package tuitui

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (c *crew) invalidApproval(tx *sql.Tx, t *crewTask) error {
	t.State = "paused"
	t.Pending = ""
	t.Progress = c.text.T(core.MsgCrewStale)
	return c.save(tx, t)
}

func migrateCrew(tx *sql.Tx) error {
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		_, err := tx.Exec(`
    ALTER TABLE outbox ADD COLUMN card_key TEXT NOT NULL DEFAULT '';
    ALTER TABLE outbox ADD COLUMN priority INTEGER NOT NULL DEFAULT 0;
    CREATE TABLE crew_queue (
      id TEXT PRIMARY KEY, owner TEXT NOT NULL, task TEXT NOT NULL,
      kind TEXT NOT NULL, text TEXT NOT NULL, created INTEGER NOT NULL);
    CREATE TABLE crew_evidence (
      run TEXT PRIMARY KEY, task TEXT NOT NULL, snapshot TEXT NOT NULL,
      result TEXT NOT NULL, report TEXT NOT NULL, created INTEGER NOT NULL);
    PRAGMA user_version=1;
  `)
		if err != nil {
			return err
		}
		fallthrough
	case 1:
		_, err := tx.Exec(`
          CREATE TABLE crew_delivery (
            key TEXT PRIMARY KEY, task TEXT NOT NULL, sha TEXT NOT NULL, started INTEGER NOT NULL);
          CREATE TABLE crew_delivery_authority (
            nonce TEXT PRIMARY KEY, task TEXT NOT NULL, actor TEXT NOT NULL);
          CREATE TABLE crew_delivery_results (
            task TEXT PRIMARY KEY, run TEXT NOT NULL, payload TEXT NOT NULL);
          PRAGMA user_version=2;
        `)
		return err
	case 2:
		return nil
	default:
		return fmt.Errorf("unsupported mobile crew schema: %d", version)
	}
}

func (t *crewTask) applyEngine() {
	if t.NextEngine == "" {
		return
	}
	t.setEngine(t.NextEngine)
	t.NextEngine = ""
}

func (t *crewTask) setEngine(engine string) {
	if engine != "" && t.Engine != engine {
		t.PreviousEngine, t.Engine, t.Model = t.Engine, engine, ""
	}
}

// A clock tick can refresh the rendered age but must never extend the activity window.
func (c *crew) activityText(t *crewTask, now time.Time) string {
	if t.State != "running" || t.Wait != "" || t.Stopping {
		return ""
	}
	at := t.LastActive
	if at == 0 {
		at = t.Started
	}
	age := now.Sub(time.Unix(at, 0))
	switch {
	case age >= 300*time.Second:
		return c.text.T(core.MsgCrewStalled)
	case age >= 180*time.Second:
		return c.text.T(core.MsgCrewStallCheck)
	case age >= 60*time.Second:
		return c.text.T(core.MsgCrewStallWarning)
	}
	return ""
}

func (t *crewTask) reviewCardKey() string {
	return t.ID + ":review:" + t.Pending
}

func (t *crewTask) actionCardKey(command string) string {
	if strings.HasPrefix(command, "/approve ") || strings.HasPrefix(command, "/reject ") {
		return t.reviewCardKey()
	}
	return t.cardKey()
}

func (c *crew) queueCards(tx *sql.Tx, t *crewTask) error {
	priority := 0
	if t.State == "review" || t.State == "question" || t.State == "paused" || t.State == "done" || t.Stopping {
		priority = 1
	}
	main := notice{User: t.Owner, Task: t.ID, Card: true, Key: t.cardKey(), Priority: priority}
	if t.State == "idle" || t.State == "paused" || t.State == "done" {
		frozen, err := json.Marshal(c.render(t))
		if err != nil {
			return err
		}
		main.Body = string(frozen)
	}
	if err := enqueue(tx, main); err != nil {
		return err
	}
	if t.State == "review" && t.Pending != "" {
		return enqueue(tx, notice{User: t.Owner, Task: t.ID, Card: true, Key: t.reviewCardKey(), Priority: 2})
	}
	return nil
}

func (c *crew) closeReviewCard(tx *sql.Tx, t *crewTask, key, decision string) error {
	// If the open card was not delivered, the next state and approval audit are
	// sufficient; never send an already expired approval button.
	var id string
	err := tx.QueryRow("SELECT msg FROM cards WHERE task=?", key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.Exec("DELETE FROM outbox WHERE task=? AND card_key=?", t.ID, key)
		return err
	}
	if err != nil {
		return err
	}
	display := c.render(t)
	delete(display, "action")
	body := display["body"].(map[string]string)
	body["title"] = c.text.T(core.MsgCrewRecorded)
	body["content"] = fmt.Sprintf("%s · v%d · %s · @%s", strings.ToUpper(t.Stage), t.Version, decision, t.Owner)
	display["summary"] = body["title"]
	encoded, err := json.Marshal(display)
	if err != nil {
		return err
	}
	return enqueue(tx, notice{User: t.Owner, Task: t.ID, Body: string(encoded), Card: true, Key: key, Priority: 2})
}

func (c *crew) noticeCard(t *crewTask, n notice) (map[string]any, error) {
	review := strings.HasPrefix(n.Key, t.ID+":review:")
	var display map[string]any
	if n.Body != "" {
		err := json.Unmarshal([]byte(n.Body), &display)
		return display, err
	}
	if review && (t.State != "review" || t.reviewCardKey() != n.Key) || !review && n.Key != "" && t.cardKey() != n.Key {
		return nil, nil
	}
	if !review && t.State == "review" {
		tCopy := *t
		tCopy.Pending = ""
		t = &tCopy
	}
	display = c.render(t)
	if review {
		body := display["body"].(map[string]string)
		body["content"] += "\n\n" + short(t.proposalBody(), 360)
		previous := t.PreviousSpec
		if t.Stage == "plan" {
			previous = t.PreviousPlan
		}
		if previous != "" {
			before, after := proposalDifference(previous, t.proposalBody())
			body["content"] += "\n\n− " + short(before, 160) + "\n+ " + short(after, 160)
		}
	}
	// Normalize stored snapshots and live cards for the text fallback.
	encoded, err := json.Marshal(display)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	err = json.Unmarshal(encoded, &normalized)
	return normalized, err
}

func (t *crewTask) targetFingerprint() string {
	encoded, _ := json.Marshal(t.Target)
	return digest(string(encoded))
}

func (t *crewTask) approvalNonce(stage string) string {
	if stage == "plan" {
		return t.PlanApproval
	}
	return t.SpecApproval
}

func (t *crewTask) proposalBody() string {
	if t.Stage == "plan" {
		return t.Plan
	}
	return t.Spec
}
