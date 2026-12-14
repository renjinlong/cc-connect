package tuitui

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func policyCrew(t *testing.T, dir, flag string) *crew {
	t.Helper()
	var cfg crewConfig
	if err := json.Unmarshal([]byte(flag), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.DB = filepath.Join(dir, "tasks.db")
	cfg.Employee = "test"
	cfg.Work = dir
	cfg.Language = "en"
	c, err := openCrew(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.db.Close() })
	return c
}

func TestCrewManualApprovalDefaultAndUpgrade(t *testing.T) {
	for _, config := range []string{`{}`, `{"RequireSpecPlanApproval":true}`, `{"RequireSpecPlanApproval":null}`} {
		t.Run(config, func(t *testing.T) {
			dir := t.TempDir()
			c := policyCrew(t, dir, config)
			deliver(t, c, "request", "alice", "/task add search")
			respond(t, c, "SPEC\nSearch by title")
			spec := currentJob(t, c)
			if spec.State != "review" || spec.Pending == "" || spec.canWrite() {
				t.Fatal("spec must wait")
			}
			c.db.Close()
			c = policyCrew(t, dir, `{"RequireSpecPlanApproval":false}`)
			deliver(t, c, "bypass", "alice", "/resume")
			if currentJob(t, c).Pending != spec.Pending {
				t.Fatal("policy change unlocked a pending spec")
			}
			deliver(t, c, "yes", "alice", "/approve "+spec.Pending)
			respond(t, c, "PLAN\nWrite a regression test")
			plan := currentJob(t, c)
			if plan.State != "review" || plan.canWrite() {
				t.Fatal("old task must still require Plan approval")
			}
			deliver(t, c, "wrong", "bob", "/approve "+plan.Pending)
			deliver(t, c, "stale", "alice", "/approve "+spec.Pending)
			if currentJob(t, c).State != "review" {
				t.Fatal("approval confused actors or versions")
			}
			deliver(t, c, "approve", "alice", "/approve "+plan.Pending)
			if !currentJob(t, c).canWrite() {
				t.Fatal("missing write access after both confirmations")
			}
		})
	}
}

func TestCrewAutomaticStillNeedsArtifactsAndEvidence(t *testing.T) {
	dir := t.TempDir()
	c := policyCrew(t, dir, `{"RequireSpecPlanApproval":false}`)
	deliver(t, c, "request", "alice", "/task add search")
	respond(t, c, "ASK: Which field?")
	if currentJob(t, c).State != "question" {
		t.Fatal("did not wait for a product decision")
	}
	deliver(t, c, "input", "alice", "title")
	respond(t, c, "SPEC\nSearch by title")
	spec := currentJob(t, c)
	if spec.State != "queued" || spec.Stage != "plan" || spec.Pending != "" || spec.canWrite() {
		t.Fatal("valid spec should advance only to plan")
	}
	c.db.Close()
	c = policyCrew(t, dir, `{"RequireSpecPlanApproval":false}`)
	respond(t, c, "PLAN\n")
	if currentJob(t, c).State != "question" || currentJob(t, c).canWrite() {
		t.Fatal("empty plan cannot enable work")
	}
	deliver(t, c, "answer", "alice", "use prior requirements")
	respond(t, c, "PLAN\nWrite tests then implement")
	job, err := c.claim()
	if err != nil || job == nil || !job.canWrite() || !strings.Contains(job.prompt(), "Search by title") {
		t.Fatalf("missing bound work: %v", err)
	}
	var count int
	if err = c.db.QueryRow("SELECT count(*) FROM approvals WHERE decision='automatic' AND actor='system:policy'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("automatic audit %d %v", count, err)
	}
	if err = c.db.QueryRow("SELECT count(*) FROM approvals WHERE decision='approved' OR actor='alice' AND decision='automatic'").Scan(&count); err != nil || count != 0 {
		t.Fatal("automated transition recorded as human approval")
	}
	if err = c.db.QueryRow("SELECT count(*) FROM outbox WHERE body LIKE '%/approve %'").Scan(&count); err != nil || count != 0 {
		t.Fatal("sent a false approval request")
	}
	if err = c.complete(job, agentAnswer{Text: "ASK\nA missing permission"}, nil); err != nil {
		t.Fatal(err)
	}
	if currentJob(t, c).State != "question" {
		t.Fatal("execution blocker lost")
	}
}

func TestCrewReenableDoesNotStartAutomaticWork(t *testing.T) {
	dir := t.TempDir()
	c := policyCrew(t, dir, `{"RequireSpecPlanApproval":false}`)
	deliver(t, c, "request", "alice", "/task add search")
	respond(t, c, "SPEC\ntitle")
	respond(t, c, "PLAN\nwrite tests")
	c.db.Close()
	c = policyCrew(t, dir, `{"RequireSpecPlanApproval":true}`)
	if job, err := c.claim(); err != nil || job != nil {
		t.Fatal("re-enabled policy must not launch automatic work")
	}
	task := currentJob(t, c)
	if task.Stage != "spec" || task.State != "review" || task.Pending == "" || task.canWrite() {
		t.Fatal("new approval is required")
	}
}
