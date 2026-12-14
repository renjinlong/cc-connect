package tuitui

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCrewSchemaUpgradePreservesPendingReview(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "employee.db")
	c := newTestCrew(t, dbPath)
	deliver(t, c, "old", "alice", "/task add search")
	respond(t, c, "SPEC\nSearch names")
	old := currentJob(t, c)
	if _, err := c.db.Exec(`
  DROP TABLE crew_delivery_results;
  DROP TABLE crew_delivery_authority;
  DROP TABLE crew_delivery;
  DROP TABLE crew_evidence;
  DROP TABLE crew_queue;
  ALTER TABLE outbox DROP COLUMN card_key;
  ALTER TABLE outbox DROP COLUMN priority;
  PRAGMA user_version=0;
 `); err != nil {
		t.Fatal(err)
	}
	cfg := c.cfg
	c.db.Close()
	for range 2 {
		upgraded, err := openCrew(cfg)
		if err != nil {
			t.Fatal(err)
		}
		current := currentJob(t, upgraded)
		if current.ID != old.ID || current.Pending != old.Pending || current.State != "review" || current.canWrite() {
			t.Fatalf("pending review was changed: %+v", current)
		}
		deliver(t, upgraded, "old", "alice", "/task duplicate")
		var count int
		if err = upgraded.db.QueryRow("SELECT count(*) FROM events").Scan(&count); err != nil || count != 1 {
			t.Fatal(count, err)
		}
		upgraded.db.Close()
	}
}

func TestCrewQueueDoesNotLeakOrAutoConsume(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "employee.db"))
	deliver(t, c, "original", "alice", "/task implement one")
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	deliver(t, c, "append", "alice", "/append Only local names")
	deliver(t, c, "new-task", "alice", "/task Implement a second feature")
	deliver(t, c, "other", "bob", "/task My own request")
	if err = c.complete(job, agentAnswer{Text: "SPEC\nOriginal scope"}, nil); err != nil {
		t.Fatal(err)
	}
	var id string
	if err = c.db.QueryRow("SELECT id FROM crew_queue WHERE owner='alice' AND kind='supplement'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	deliver(t, c, "wrong", "bob", "/cancel_queued "+id)
	deliver(t, c, "apply", "alice", "/apply "+id)
	next := currentJob(t, c)
	if next.Stage != "spec" || next.State != "queued" || next.Spec != "" || !strings.Contains(next.prompt(), "Only local names") || next.canWrite() {
		t.Fatalf("supplement did not reopen spec: %+v", next)
	}
	var count int
	if err = c.db.QueryRow("SELECT count(*) FROM crew_queue WHERE kind='task' AND owner='alice'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestCrewCompoundAliasRetainsUnknownRequest(t *testing.T) {
	dir := workspaceRepository(t)
	c, err := openCrew(crewConfig{Employee: "example", DB: filepath.Join(t.TempDir(), "employee.db"), Projects: map[string]crewProject{
		"editor": {Work: dir, Branch: "main", Aliases: []string{"示例工程"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	deliver(t, c, "original", "alice", "切到示例，列出仓库")
	pending := currentJob(t, c)
	if pending.WorkspaceQuestion != "列出仓库" || pending.Target != nil {
		t.Fatalf("did not retain intent: %+v", pending)
	}
	deliver(t, c, "select", "alice", "/project 示例工程")
	pending = currentJob(t, c)
	if pending.Target == nil || pending.Target.Name != "editor" || pending.State != "queued" || !strings.Contains(pending.prompt(), "列出仓库") {
		t.Fatalf("query lost on disambiguation: %+v", pending)
	}
}

func TestCrewEvidenceRequiresCurrentSnapshot(t *testing.T) {
	ctx := context.Background()
	root := workspaceRepository(t)
	c := newTestCrew(t, filepath.Join(t.TempDir(), "employee.db"))
	job := &crewTask{ID: "example", Run: "first"}
	fp, err := crewFingerprint(ctx, root, job)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.change(func(tx *sql.Tx) error {
		return storeCrewEvidence(tx, job, crewEvidence{Snapshot: fp, Tests: []string{"case-a", "case-b"}, Valid: true})
	}); err != nil {
		t.Fatal(err)
	}
	if err = c.eligibleEvidence(ctx, job, fp, []string{"case-a", "case-b"}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "untracked.txt"), []byte("behavior changed"), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := crewFingerprint(ctx, root, job)
	if err != nil || fp == next {
		t.Fatal("untracked changes missing", err)
	}
	if err = c.eligibleEvidence(ctx, job, next, []string{"case-a", "case-b"}); err == nil {
		t.Fatal("stale evidence was accepted")
	}
}

func TestCrewMergeRequestReconcilesLostResponse(t *testing.T) {
	ctx := context.Background()
	var posts atomic.Int32
	var available atomic.Bool
	var origin string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "fixture" {
			t.Error("missing test credential")
		}
		mr := crewMergeRequest{IID: 42, SHA: "commit-a", URL: origin + "/example/-/merge_requests/42", Source: "feature", Target: "main", SourceProject: 7, TargetProject: 7}
		if r.Method == "POST" {
			posts.Add(1)
			http.Error(w, "simulated lost response", http.StatusServiceUnavailable)
		} else if strings.HasSuffix(r.URL.Path, "/42") {
			json.NewEncoder(w).Encode(mr)
		} else if available.Load() {
			json.NewEncoder(w).Encode([]crewMergeRequest{mr})
		} else {
			fmt.Fprint(w, "[]")
		}
	}))
	defer server.Close()
	origin = server.URL
	u, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	g := crewGitLab{origin: u, project: 7, token: "fixture", client: server.Client()}
	dir := t.TempDir()
	c := newTestCrew(t, filepath.Join(dir, "employee.db"))
	job := &crewTask{ID: "example", Goal: "test delivery"}
	if mr, err := c.submitOrLookup(ctx, job, g, "feature", "main", "commit-a"); err == nil || mr != nil {
		t.Fatal("unverified response accepted")
	}
	cfg := c.cfg
	c.db.Close()
	restored, err := openCrew(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.db.Close()
	if mr, err := restored.submitOrLookup(ctx, job, g, "feature", "main", "commit-a"); err == nil || mr != nil || posts.Load() != 1 {
		t.Fatal("a repeated POST was attempted")
	}
	available.Store(true)
	mr, err := restored.submitOrLookup(ctx, job, g, "feature", "main", "commit-a")
	if err != nil || mr == nil || mr.IID != 42 || posts.Load() != 1 {
		t.Fatal("did not reconcile original MR", mr, err, posts.Load())
	}
}

func TestCrewWorkspaceLockAcrossProcesses(t *testing.T) {
	if os.Getenv("CREW_LOCK_FIXTURE") == "child" {
		release, err := admitCrewWorkspace(context.Background(), os.Getenv("CREW_LOCK_DIR"), "child", []string{os.Getenv("CREW_LOCK_REPO")})
		if err == nil {
			release()
			t.Fatal("a second process acquired shared roots")
		}
		if !errors.Is(err, errWorkspaceBusy) {
			t.Fatal(err)
		}
		return
	}
	ctx := context.Background()
	repo := workspaceRepository(t)
	lockDir := t.TempDir()
	release, err := admitCrewWorkspace(ctx, lockDir, "parent", []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	proc := exec.Command(os.Args[0], "-test.run=^TestCrewWorkspaceLockAcrossProcesses$")
	proc.Env = append(os.Environ(), "CREW_LOCK_FIXTURE=child", "CREW_LOCK_DIR="+lockDir, "CREW_LOCK_REPO="+repo)
	out, err := proc.CombinedOutput()
	if err != nil {
		t.Fatalf("child error: %v %s", err, out)
	}
	if err = release(); err != nil {
		t.Fatal(err)
	}
	next, err := admitCrewWorkspace(ctx, lockDir, "next", []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if err = next(); err != nil {
		t.Fatal(err)
	}
}
