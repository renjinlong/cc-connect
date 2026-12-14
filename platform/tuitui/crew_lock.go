package tuitui

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var (
	errWorkspaceBusy  = errors.New("workspace is busy")
	errWorkspaceCheck = errors.New("workspace needs reconciliation")
)

type crewWorkspaceLease struct {
	Roots  []string
	Active bool
}

func (c *crew) sharedRoots(ctx context.Context, t *crewTask) ([]string, error) {
	var paths []string
	if t.Target != nil && t.Target.Prepared {
		paths = append([]string{t.Target.Repo}, t.Target.AdditionalRoots...)
	} else if t.Target == nil && t.canWrite() {
		paths = []string{c.cfg.Work}
	}
	roots := make([]string, 0, len(paths))
	for _, path := range paths {
		dir, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		canonical, err := crewGit(ctx, dir, "rev-parse", "--show-toplevel")
		if err != nil || canonical != dir {
			return nil, errWorkspaceCheck
		}
		roots = append(roots, canonical)
	}
	slices.Sort(roots)
	return slices.Compact(roots), nil
}

func overlappingRoots(left, right []string) bool {
	for _, a := range left {
		for _, b := range right {
			if a == b || strings.HasPrefix(a, b+string(os.PathSeparator)) || strings.HasPrefix(b, a+string(os.PathSeparator)) {
				return true
			}
			ai, ae := os.Stat(a)
			bi, be := os.Stat(b)
			if ae == nil && be == nil && os.SameFile(ai, bi) {
				return true
			}
		}
	}
	return false
}

func cleanCrewRoots(ctx context.Context, roots []string) bool {
	for _, root := range roots {
		dirty, err := crewGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=all")
		if err != nil || dirty != "" {
			return false
		}
	}
	return true
}

// All employees under one Mac user coordinate only shared, prepared checkouts.
// The short registry lock protects admission, never a user wait or a tool call.
func (c *crew) leaseWorkspace(ctx context.Context, t *crewTask) (func() error, error) {
	roots, err := c.sharedRoots(ctx, t)
	if err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return func() error { return nil }, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".local", "state", "mobile-crew", "workspace-locks")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	key := digest(c.cfg.DB + ":" + t.ID)
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		release, err := admitCrewWorkspace(ctx, dir, key, roots)
		if !errors.Is(err, errWorkspaceBusy) {
			if err == nil {
				c.setWait(t, "")
			}
			return release, err
		}
		c.setWait(t, core.MsgCrewWorkspaceBusy)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func admitCrewWorkspace(ctx context.Context, dir, key string, roots []string) (func() error, error) {
	registry, err := tryCrewFileLock(filepath.Join(dir, "registry.lock"))
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	own := filepath.Join(dir, key+".json")
	mine := false
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		name := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		var lease crewWorkspaceLease
		if json.Unmarshal(raw, &lease) != nil {
			return nil, errWorkspaceCheck
		}
		if !overlappingRoots(roots, lease.Roots) {
			continue
		}
		if lease.Active {
			running, err := tryCrewFileLock(strings.TrimSuffix(name, ".json") + ".lock")
			if err != nil {
				return nil, err
			}
			running.Close()
			// The service is gone. Do not hand off a checkout while an orphan or
			// partial write may remain. An operator can reconcile and release it.
			return nil, errWorkspaceCheck
		}
		if name == own {
			if !slices.Equal(roots, lease.Roots) {
				return nil, errWorkspaceCheck
			}
			mine = true
		} else if !cleanCrewRoots(ctx, lease.Roots) {
			return nil, errWorkspaceCheck
		} else if err = os.Remove(name); err != nil {
			return nil, err
		}
	}
	if !mine && !cleanCrewRoots(ctx, roots) {
		return nil, errWorkspaceCheck
	}
	running, err := tryCrewFileLock(filepath.Join(dir, key+".lock"))
	if err != nil {
		return nil, err
	}
	if err = recordWorkspaceLease(own, crewWorkspaceLease{Roots: roots, Active: true}); err != nil {
		running.Close()
		return nil, err
	}
	return func() error {
		defer running.Close()
		// Recompute in the next admission. An unfinished checkout is still owned
		// by this task, but a clean checkout can be reused by another task.
		return recordWorkspaceLease(own, crewWorkspaceLease{Roots: roots})
	}, nil
}

func recordWorkspaceLease(path string, lease crewWorkspaceLease) error {
	encoded, err := json.Marshal(lease)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "workspace-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(encoded)
	closeErr := f.Close()
	if err = errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (c *crew) setWait(t *crewTask, wait core.MsgKey) {
	err := c.change(func(tx *sql.Tx) error {
		latest, err := getTask(tx, "id=? AND state='running' AND active=1", t.ID)
		if err != nil || latest == nil || latest.Run != t.Run || latest.Wait == string(wait) || latest.Stopping {
			return err
		}
		latest.Wait = string(wait)
		latest.LastActive = time.Now().Unix()
		return c.save(tx, latest)
	})
	if err != nil {
		slog.Warn("crew: could not record wait state", "run", t.Run, "error", err)
	}
}
