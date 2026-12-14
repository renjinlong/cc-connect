package tuitui

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func workspaceGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func workspaceRepository(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspaceGit(t, dir, "init", "-b", "main")
	if err = os.WriteFile(filepath.Join(dir, "tracked"), []byte("main"), 0600); err != nil {
		t.Fatal(err)
	}
	workspaceGit(t, dir, "add", "tracked")
	workspaceGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "base")
	workspaceGit(t, dir, "branch", "feature/base")
	return dir
}

func TestCrewProjectSelectionAndTaskWorktree(t *testing.T) {
	dir := workspaceRepository(t)
	cfg := crewConfig{Employee: "example", Language: "en", DB: filepath.Join(t.TempDir(), "crew.db"), Projects: map[string]crewProject{"other": {Work: dir, Branch: "main"}}}
	c, err := openCrew(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	deliver(t, c, "one", "alice", "/task Change the tracked file")
	pending := currentJob(t, c)
	if pending.State != "workspace" || pending.Goal != "Change the tracked file" {
		t.Fatalf("task should wait: %+v", pending)
	}
	deliver(t, c, "two", "alice", "/project other ../main")
	if currentJob(t, c).State != "workspace" {
		t.Fatal("invalid branch routed")
	}
	deliver(t, c, "three", "alice", "/project other feature/base")
	bound := currentJob(t, c)
	if bound.Target == nil || bound.Target.Branch != "feature/base" {
		t.Fatal("target not persisted")
	}
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatalf("claim: %v", err)
	}
	root, err := c.prepareWorkspace(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if root == dir || workspaceGit(t, root, "branch", "--show-current") != "mobile-crew/task-"+job.ID {
		t.Fatal("no independent worktree")
	}
	if err := os.WriteFile(filepath.Join(root, "tracked"), []byte("in progress"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.complete(job, agentAnswer{Text: "SPEC\nchange tracked"}, nil); err != nil {
		t.Fatal(err)
	}
	review := currentJob(t, c)
	deliver(t, c, "four", "alice", "/project other main")
	if currentJob(t, c).Pending != review.Pending || currentJob(t, c).Target.Branch != "feature/base" {
		t.Fatal("changed approval target")
	}
	c.db.Close()
	c, err = openCrew(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	deliver(t, c, "five", "alice", "/approve "+review.Pending)
	deliver(t, c, "six", "alice", "/model claude")
	job, err = c.claim()
	if err != nil || job == nil || job.Engine != "claude" {
		t.Fatalf("resume: %v", err)
	}
	again, err := c.prepareWorkspace(context.Background(), job)
	if err != nil || again != root {
		t.Fatalf("target lost after switch: %q %v", again, err)
	}
	original, _ := os.ReadFile(filepath.Join(dir, "tracked"))
	restored, _ := os.ReadFile(filepath.Join(root, "tracked"))
	if string(original) != "main" || string(restored) != "in progress" {
		t.Fatal("work leaked or lost")
	}
}

func TestCrewPreparedCheckoutRejectsBranchDrift(t *testing.T) {
	dir := workspaceRepository(t)
	c, err := openCrew(crewConfig{Employee: "example", DB: filepath.Join(t.TempDir(), "crew.db"), DefaultProject: "demo",
		Projects: map[string]crewProject{"demo": {Work: dir, Branch: "main", Prepared: true}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	deliver(t, c, "1", "alice", "/task demo")
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatalf("claim: %v", err)
	}
	workspaceGit(t, dir, "switch", "feature/base")
	if _, err = c.prepareWorkspace(context.Background(), job); err == nil {
		t.Fatal("changed checkout was accepted")
	}
}

func TestCrewNewRequestDoesNotInheritCompletedTarget(t *testing.T) {
	dir := workspaceRepository(t)
	c, err := openCrew(crewConfig{Employee: "example", DB: filepath.Join(t.TempDir(), "crew.db"),
		Projects: map[string]crewProject{"demo": {Work: dir, Branch: "main"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	deliver(t, c, "1", "alice", "/task --project demo Initial task")
	first := currentJob(t, c)
	if err := c.change(func(tx *sql.Tx) error {
		first.State = "done"
		return c.save(tx, first)
	}); err != nil {
		t.Fatal(err)
	}
	deliver(t, c, "2", "alice", "/task Different task")
	second := currentJob(t, c)
	if first.ID == second.ID || second.Target != nil || second.State != "workspace" {
		t.Fatalf("new task inherited a target: %+v", second)
	}
}
