package tuitui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type crewProject struct {
	Aliases         []string
	Work            string
	Branch          string
	Prepared        bool
	AdditionalRoots []string
	Delivery        *crewDeliveryConfig
}

type crewTarget struct {
	Name, Repo, Branch, Base string
	Prepared                 bool
	AdditionalRoots          []string
	AdditionalBases          map[string]string `json:",omitempty"`
}

var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,159}$`)
var switchWorkShort = regexp.MustCompile(`^(?:请帮我|请|帮我)?\s*(?:切换到|切换至|切到|进入)\s*([^，,。？！?\r\n]+?)[，,：:]\s*(.+)$`)
var switchWork = regexp.MustCompile(`^(?:请帮我|请|帮我)?\s*(?:切换到|切换至|切到|进入)\s*([^，,。？！?\r\n]+?)(?:的)?\s*工作区[，,。:：\s]*(.*)$`)

func workspaceSwitch(text string) (name, question string, ok bool) {
	parts := switchWork.FindStringSubmatch(text)
	if len(parts) != 3 {
		parts = switchWorkShort.FindStringSubmatch(text)
	}
	if len(parts) != 3 {
		return "", "", false
	}
	return strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2]), true
}

func validateProjectAliases(projects map[string]crewProject) error {
	names := map[string]bool{"default": true}
	for name := range projects {
		names[strings.ToLower(name)] = true
	}
	for _, p := range projects {
		for _, alias := range p.Aliases {
			key := strings.ToLower(strings.TrimSpace(alias))
			if key == "" || names[key] || strings.HasPrefix(key, "/") {
				return errors.New("mobile crew: empty, ambiguous or invalid project alias")
			}
			names[key] = true
		}
	}
	return nil
}

func (c *crew) canonicalProject(name string) string {
	if _, ok := c.preset(name); ok {
		return name
	}
	for id, project := range c.cfg.Projects {
		for _, alias := range project.Aliases {
			if strings.EqualFold(strings.TrimSpace(alias), name) {
				return id
			}
		}
	}
	return name
}

func proposalDifference(before, after string) (string, string) {
	left, right := strings.Split(before, "\n"), strings.Split(after, "\n")
	for len(left) > 0 && len(right) > 0 && left[0] == right[0] {
		left, right = left[1:], right[1:]
	}
	for len(left) > 0 && len(right) > 0 && left[len(left)-1] == right[len(right)-1] {
		left, right = left[:len(left)-1], right[:len(right)-1]
	}
	return strings.Join(left, "\n"), strings.Join(right, "\n")
}

var crewTaskID = regexp.MustCompile(`^[0-9a-f]{12}$`)

func crewGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (c *crew) projectList() string {
	names := make([]string, 0, len(c.cfg.Projects)+1)
	for name := range c.cfg.Projects {
		names = append(names, name)
	}
	if c.cfg.Work != "" {
		if _, configured := c.cfg.Projects["default"]; !configured {
			names = append(names, "default")
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func (c *crew) preset(name string) (crewProject, bool) {
	p, ok := c.cfg.Projects[name]
	if !ok && name == "default" && c.cfg.Work != "" {
		return crewProject{Work: c.cfg.Work, Prepared: true}, true
	}
	return p, ok
}

func (c *crew) chooseTarget(name, branch string) (*crewTarget, error) {
	if name == "" {
		name = c.cfg.DefaultProject

	}
	if name == "" {
		return nil, nil
	}
	p, ok := c.preset(name)
	if !ok {
		return nil, errors.New("unknown project")
	}
	if !filepath.IsAbs(p.Work) {
		return nil, errors.New("invalid repository path")
	}
	if branch == "" {
		branch = p.Branch
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(p.Work)
	if err != nil {
		return nil, err
	}
	root, err := crewGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || root != dir {
		return nil, errors.New("project must be a Git root")
	}
	if branch == "" {
		branch, err = crewGit(ctx, dir, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			return nil, err
		}
	}
	if !branchName.MatchString(branch) {
		return nil, errors.New("invalid branch")
	}
	if _, err = crewGit(ctx, dir, "check-ref-format", "refs/heads/"+branch); err != nil {
		return nil, err
	}
	ref := "refs/remotes/origin/" + branch
	if p.Prepared {
		ref = "HEAD"
	}
	base, err := crewGit(ctx, dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil && !p.Prepared {
		base, err = crewGit(ctx, dir, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
	}
	if err != nil {
		return nil, err
	}
	if p.Prepared {
		current, e := crewGit(ctx, dir, "symbolic-ref", "--short", "HEAD")
		if e != nil || current != branch {
			return nil, errors.New("prepared checkout is on a different branch")
		}
	}
	target := &crewTarget{Name: name, Repo: dir, Branch: branch, Base: base, Prepared: p.Prepared}
	if len(p.AdditionalRoots) > 0 {
		target.AdditionalBases = make(map[string]string, len(p.AdditionalRoots))
		for _, additional := range p.AdditionalRoots {
			path, err := filepath.EvalSymlinks(additional)
			if err != nil {
				return nil, err
			}
			top, err := crewGit(ctx, path, "rev-parse", "--show-toplevel")
			if err != nil || top != path || path == dir || target.AdditionalBases[path] != "" {
				return nil, errors.New("invalid or duplicated additional Git root")
			}
			sha, err := crewGit(ctx, path, "rev-parse", "--verify", "HEAD")
			if err != nil {
				return nil, err
			}
			target.AdditionalRoots = append(target.AdditionalRoots, path)
			target.AdditionalBases[path] = sha
		}
	}
	return target, nil
}

func taskSelection(text string) (name, branch, goal string, ok bool) {
	text = strings.TrimSpace(text)
	for strings.HasPrefix(text, "--") {
		fields := strings.Fields(text)
		if len(fields) < 2 || strings.HasPrefix(fields[1], "--") {
			return "", "", "", false
		}
		switch fields[0] {
		case "--project":
			if name != "" || !projectName.MatchString(fields[1]) {
				return "", "", "", false
			}
			name = fields[1]
		case "--branch":
			if branch != "" || !branchName.MatchString(fields[1]) {
				return "", "", "", false
			}
			branch = fields[1]
		default:
			return "", "", "", false
		}
		_, rest, _ := strings.Cut(text, fields[0])
		_, rest, _ = strings.Cut(rest, fields[1])
		text = strings.TrimSpace(rest)
	}
	return name, branch, text, text != ""
}

func (c *crew) prepareWorkspace(ctx context.Context, t *crewTask) (string, error) {
	target := t.Target
	if target == nil {
		if t.Stage == "chat" {
			if name := c.cfg.DefaultProject; name != "" {
				selected, err := c.chooseTarget(name, "")
				if err != nil {
					return "", err
				}
				// Bind only explicit selections or development tasks; the default is
				// sufficient as a read-only starting directory for a plain question.
				return selected.Repo, nil
			}
			if c.cfg.Work == "" || c.cfg.RequireProject || len(c.cfg.Projects) > 0 {
				p := filepath.Join(filepath.Dir(c.cfg.DB), "idle")
				return p, os.MkdirAll(p, 0700)
			}
		}
		// Old conversation data did not store a target. Only use its unchanged
		// configured checkout; a deployment without one must not resume writes.
		if c.cfg.Work != "" {
			return c.cfg.Work, nil
		}
		return "", errors.New("task has no repository binding")
	}
	if target.Prepared {
		dir, err := crewGit(ctx, target.Repo, "rev-parse", "--show-toplevel")
		if err != nil || dir != target.Repo {
			return "", errors.New("configured checkout changed")
		}
		if target.Prepared {
			branch, e := crewGit(ctx, target.Repo, "symbolic-ref", "--short", "HEAD")
			if e != nil || branch != target.Branch {
				return "", errors.New("configured checkout is no longer on the selected branch")
			}
		}
		return dir, nil
	}
	if !crewTaskID.MatchString(t.ID) {
		return "", errors.New("invalid task workspace ID")
	}
	folder := filepath.Join(filepath.Dir(c.cfg.DB), "worktrees", t.ID)
	branch := "mobile-crew/task-" + t.ID
	if _, err := os.Lstat(folder); errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(filepath.Dir(folder), 0700); err != nil {
			return "", err
		}
		if _, err = crewGit(ctx, target.Repo, "worktree", "add", "-b", branch, "--", folder, target.Base); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return "", err
	}
	actual, err := crewGit(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil || root != actual {
		return "", errors.New("task worktree was replaced")
	}
	current, err := crewGit(ctx, root, "symbolic-ref", "--short", "HEAD")
	if err != nil || current != branch {
		return "", errors.New("task branch was changed")
	}
	common := func(dir string) (string, error) {
		return crewGit(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	}
	from, e1 := common(target.Repo)
	to, e2 := common(root)
	if e1 != nil || e2 != nil || from != to {
		return "", errors.New("task worktree belongs to another repository")
	}
	return root, nil
}

func (t *crewTask) agentCommand(bin string, claude bool) []any {
	command := []any{bin}
	if t.Target == nil || len(t.Target.AdditionalRoots) == 0 {
		return command
	}
	if claude {
		for _, root := range t.Target.AdditionalRoots {
			command = append(command, "--add-dir", root)
		}
	} else if t.canWrite() {
		quoted, _ := json.Marshal(t.Target.AdditionalRoots)
		command = append(command, "-c", "sandbox_workspace_write.writable_roots="+string(quoted))
	}
	return command
}
