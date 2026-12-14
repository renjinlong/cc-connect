package tuitui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func newTestCrew(t *testing.T, path string) *crew {
	t.Helper()
	c, err := openCrew(crewConfig{DB: path, Work: t.TempDir(), Employee: "demo", Language: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.db.Close() })
	return c
}

func deliver(t *testing.T, c *crew, id, user, text string) {
	t.Helper()
	if err := c.accept(crewInput{ID: id, Key: id, User: user, Text: text}); err != nil {
		t.Fatal(err)
	}
}

func currentJob(t *testing.T, c *crew) *crewTask {
	t.Helper()
	task, err := c.active()
	if err != nil || task == nil {
		t.Fatalf("no active task: %v", err)
	}
	return task
}

func respond(t *testing.T, c *crew, answer string) {
	t.Helper()
	task, err := c.claim()
	if err != nil || task == nil {
		t.Fatalf("claim: %v", err)
	}
	if err = c.complete(task, agentAnswer{Text: answer, Model: "test-model"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCrewApprovalsReplayAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	c := newTestCrew(t, path)
	deliver(t, c, "1", "alice", "/task add a filter")
	deliver(t, c, "1", "alice", "/task add a filter")
	deliver(t, c, "2", "bob", "/task other")
	respond(t, c, "ASK\nWhich field?")
	q := currentJob(t, c)
	if q.Owner != "alice" || q.State != "question" || q.Pending == "" {
		t.Fatalf("unexpected pending question: %+v", q)
	}
	deliver(t, c, "3", "bob", "title")
	if currentJob(t, c).Pending != q.Pending {
		t.Fatal("unrelated answer")
	}
	c.db.Close()
	c = newTestCrew(t, path)
	deliver(t, c, "4", "alice", "title only")
	respond(t, c, "SPEC\nfilter titles")
	spec := currentJob(t, c)
	deliver(t, c, "5", "bob", "/approve "+spec.Pending)
	deliver(t, c, "6", "alice", "yes")
	if currentJob(t, c).State != "review" {
		t.Fatal("implicit approval")
	}
	deliver(t, c, "7", "alice", "/revise exact matches")
	respond(t, c, "SPEC\nexact match")
	revised := currentJob(t, c)
	deliver(t, c, "8", "alice", "/approve "+spec.Pending)
	if currentJob(t, c).Pending != revised.Pending || revised.Pending == spec.Pending {
		t.Fatal("stale card")
	}
	deliver(t, c, "9", "alice", "/approve "+revised.Pending)
	deliver(t, c, "10", "alice", "/approve "+revised.Pending)
	if currentJob(t, c).Stage != "plan" {
		t.Fatal("spec was not accepted")
	}
	respond(t, c, "PLAN\nrun tests")
	plan := currentJob(t, c)
	if plan.canWrite() {
		t.Fatal("unapproved plan has write access")
	}
	deliver(t, c, "11", "alice", "/approve "+plan.Pending)
	job, err := c.claim()
	if err != nil || job == nil || !job.canWrite() {
		t.Fatal("approved task cannot run")
	}
	if !strings.Contains(job.prompt(), "exact match") {
		t.Fatal("missing approved context")
	}
	c.db.Close()
	c = newTestCrew(t, path)
	if currentJob(t, c).State != "paused" {
		t.Fatal("interrupted write must be reconciled before resume")
	}
	deliver(t, c, "12", "alice", "/resume")
	if !currentJob(t, c).canWrite() {
		t.Fatal("resume lost its approval")
	}
	var count int
	if err := c.db.QueryRow("SELECT count(*) FROM approvals WHERE actor='alice' AND decision='approved'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("approvals: %d %v", count, err)
	}
}

func TestCrewSwitchRoundTrip(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "tasks.db"))
	deliver(t, c, "1", "alice", "/task let Claude handle this")
	respond(t, c, "ASK\nWhich region?")
	deliver(t, c, "2", "alice", "换成 Codex")
	deliver(t, c, "3", "alice", "north")
	if currentJob(t, c).Engine != "codex" {
		t.Fatal("no switch")
	}
	respond(t, c, "SPEC\nnorth, title only")
	deliver(t, c, "4", "alice", "换回 Claude")
	task := currentJob(t, c)
	if task.Engine != "claude" || !strings.Contains(task.prompt(), "north, title only") {
		t.Fatal("context lost")
	}
	deliver(t, c, "5", "alice", "/stop")
	if task, err := c.claim(); err != nil || task != nil {
		t.Fatal("stop did not cancel")
	}
}

func TestCrewCancelDuringApproval(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "tasks.db"))
	deliver(t, c, "1", "alice", "/task feature")
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatal("no job")
	}
	deliver(t, c, "2", "alice", "/stop")
	if err := c.complete(job, agentAnswer{}, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if currentJob(t, c).State != "paused" {
		t.Fatal("late result revived stopped task")
	}
}

func TestCrewInlineQuestionStopsWork(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "tasks.db"))
	for _, reply := range []string{"ASK: command failed", "ASK：command failed", "**ASK:** command failed", "ASK\ncommand failed"} {
		t.Run(reply, func(t *testing.T) {
			job := &crewTask{Stage: "work", State: "running"}
			c.next(job, reply)
			if job.State != "question" || job.Pending == "" || job.Question != "command failed" {
				t.Fatalf("question not preserved: %+v", job)
			}
		})
	}
}

func TestCrewDeferredSwitchAndCardIsolation(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "tasks.db"))
	deliver(t, c, "1", "alice", "/task implement search")
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatal("run not claimed")
	}
	deliver(t, c, "2", "alice", "/model claude")
	if currentJob(t, c).Engine != "codex" {
		t.Fatal("changed an in-flight writer")
	}
	if err = c.complete(job, agentAnswer{Text: "ASK: What should be searched?"}, nil); err != nil {
		t.Fatal(err)
	}
	next := currentJob(t, c)
	if next.Engine != "claude" || next.Pending == "" {
		t.Fatal("handoff did not retain the question")
	}
	deliver(t, c, "3", "alice", "/reply stale guess")
	if currentJob(t, c).State != "question" {
		t.Fatal("answered old question")
	}
	deliver(t, c, "4", "alice", "/reply "+next.Pending+" titles")
	if currentJob(t, c).State != "queued" {
		t.Fatal("current question did not resume")
	}
}
