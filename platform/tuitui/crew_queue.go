package tuitui

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (c *crew) enqueueInput(tx *sql.Tx, t *crewTask, in crewInput, text string, reply func(string) error) error {
	if len(in.Images) > 0 {
		return reply(c.text.T(core.MsgCrewImageBusy))
	}
	if in.File != nil {
		return reply(c.text.T(core.MsgCrewFileBusy))
	}
	kind := "supplement"
	message := core.MsgCrewQueuedInput
	if strings.HasPrefix(text, "/task ") || taskWords.MatchString(text) {
		kind = "task"
		message = core.MsgCrewQueuedTask
	} else {
		text = strings.TrimSpace(strings.TrimPrefix(text, "/append "))
	}
	if text == "" || strings.HasPrefix(text, "/") && kind != "task" {
		return reply(c.text.T(core.MsgCrewHelp))
	}
	id := newID()[:12]
	_, err := tx.Exec("INSERT INTO crew_queue VALUES(?,?,?,?,?,?)", id, in.User, t.ID, kind, text, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	return reply(c.text.T(message) + " · " + id + " · /queue")
}

func (c *crew) showQueue(tx *sql.Tx, owner string, reply func(string) error) error {
	rows, err := tx.Query("SELECT id,kind,text FROM crew_queue WHERE owner=? ORDER BY created,id LIMIT 20", owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var id, kind, text string
		if err = rows.Scan(&id, &kind, &text); err != nil {
			return err
		}
		command := "/apply "
		if kind == "task" {
			command = "/take "
		}
		fmt.Fprintf(&out, "%s%s · %s\n", command, id, short(text, 96))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return reply("/queue · /cancel_queued <ID>\n" + out.String())
}

func (c *crew) cancelQueued(tx *sql.Tx, owner, id string, reply func(string) error) error {
	res, err := tx.Exec("DELETE FROM crew_queue WHERE id=? AND owner=?", id, owner)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return reply(c.text.T(core.MsgCrewStale))
	}
	return reply(c.text.T(core.MsgCrewCancelled))
}

type crewQueuedInput struct{ ID, Task, Kind, Text string }

func loadCrewQueued(tx *sql.Tx, owner, id string) (crewQueuedInput, error) {
	q := crewQueuedInput{ID: id}
	err := tx.QueryRow("SELECT task,kind,text FROM crew_queue WHERE id=? AND owner=?", id, owner).Scan(&q.Task, &q.Kind, &q.Text)
	return q, err
}

func (c *crew) applyQueued(tx *sql.Tx, t *crewTask, in crewInput, id string, reply func(string) error) error {
	item, err := loadCrewQueued(tx, in.User, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (t == nil || t.ID != item.Task || item.Kind != "supplement") {
		return reply(c.text.T(core.MsgCrewStale))
	}
	if err != nil {
		return err
	}
	if t.State == "running" || t.State == "queued" || t.Stopping {
		return reply(c.text.T(core.MsgCrewBusy))
	}
	if t.Stage != "chat" {
		if t.State == "review" {
			if err = c.closeReviewCard(tx, t, t.reviewCardKey(), "superseded"); err != nil {
				return err
			}
		}
		// A supplement is unrestricted natural language. Do not assume it leaves
		// approved scope unchanged. Keep the prior work but reopen authorization.
		t.Stage = "spec"
		t.AutoAdvance = false
		t.Spec, t.Plan, t.SpecHash, t.PlanHash = "", "", "", ""
		t.SpecApproval, t.PlanApproval, t.ApprovedTarget = "", "", ""
		t.Tests = nil
		t.MRAllowed, t.DeliverRequested = false, false
	}
	t.File = nil
	t.Pending, t.Question, t.Progress = "", "", ""
	t.History = append(t.History, crewTurn{"user", item.Text})
	t.State = "queued"
	if _, err = tx.Exec("DELETE FROM crew_queue WHERE id=?", id); err != nil {
		return err
	}
	return c.save(tx, t)
}
