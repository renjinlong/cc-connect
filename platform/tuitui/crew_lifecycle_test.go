package tuitui

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCrewReviewSurvivesMainCardUpdates(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	deliver(t, c, "request", "alice", "/task add search")
	respond(t, c, "SPEC\nSearch by title")
	spec := currentJob(t, c)
	deliver(t, c, "status", "alice", "/status")
	var pending int
	if err := c.db.QueryRow("SELECT count(*) FROM outbox WHERE card=1 AND task=?", spec.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 2 {
		t.Fatalf("expected one progress and one approval card, got %d", pending)
	}
	deliver(t, c, "allow", "alice", "/approve "+spec.Pending)
	deliver(t, c, "duplicate", "alice", "/approve "+spec.Pending)
	respond(t, c, "PLAN\nWrite tests")
	var approvals int
	if err := c.db.QueryRow("SELECT count(*) FROM approvals WHERE decision='approved'").Scan(&approvals); err != nil || approvals != 1 {
		t.Fatalf("approvals=%d err=%v", approvals, err)
	}
}

func TestCrewHeartbeatCannotCountAsActivity(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	deliver(t, c, "request", "alice", "list files")
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	if err = c.change(func(tx *sql.Tx) error {
		job.Started = time.Now().Add(-6 * time.Minute).Unix()
		job.LastActive = job.Started
		return c.save(tx, job)
	}); err != nil {
		t.Fatal(err)
	}
	rendered := c.render(currentJob(t, c))["body"].(map[string]string)["content"]
	if !strings.Contains(rendered, "疑似停滞") {
		t.Fatalf("missing notice on stale run: %q", rendered)
	}
	c.update(job, "example", "read")
	rendered = c.render(currentJob(t, c))["body"].(map[string]string)["content"]
	if strings.Contains(rendered, "疑似停滞") {
		t.Fatalf("new activity did not clear the notice: %q", rendered)
	}
}
