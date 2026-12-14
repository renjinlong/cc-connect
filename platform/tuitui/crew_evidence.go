package tuitui

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type crewEvidence struct {
	Snapshot         string
	ExitCode         int
	Report           string
	Tests            []string
	Device, Platform string
	Valid            bool
}

func storeCrewEvidence(tx *sql.Tx, t *crewTask, e crewEvidence) error {
	// Report metadata and command output are independent. A success exit code
	// certifies only the requested suite on this exact fingerprint.
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	state := "stale"
	if e.Valid {
		state = "failed"
		if e.ExitCode == 0 {
			state = "passed"
		}
	}
	_, err = tx.Exec("INSERT INTO crew_evidence VALUES(?,?,?,?,?,?)", t.Run, t.ID, e.Snapshot, state, string(raw), time.Now().Unix())
	return err
}

func crewFingerprint(ctx context.Context, root string, t *crewTask) (string, error) {
	hash := sha256.New()
	roots := []string{root}
	if t.Target != nil {
		roots = append(roots, t.Target.AdditionalRoots...)
	}
	for _, dir := range roots {
		if err := fingerprintCheckout(ctx, hash, dir); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func fingerprintCheckout(ctx context.Context, dst io.Writer, root string) error {
	head, err := crewGit(ctx, root, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	fmt.Fprintf(dst, "%s\x00", head)
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-ext-diff", "--no-textconv", "--binary", "HEAD", "--")
	cmd.Dir = root
	cmd.Stdout = dst
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("fingerprint checkout diff: %w", err)
	}
	cmd = exec.CommandContext(ctx, "git", "ls-files", "--others", "--exclude-standard", "-z")
	cmd.Dir = root
	paths, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("fingerprint untracked files: %w", err)
	}
	for _, rel := range strings.Split(string(paths), "\x00") {
		if rel == "" {
			continue
		}
		if !filepath.IsLocal(rel) {
			return errors.New("invalid untracked file path")
		}
		path := filepath.Join(root, rel)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(dst, "\x00%s\x00%s\x00%d\x00", rel, info.Mode(), info.Size())
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			io.WriteString(dst, link)
			continue
		}
		if !info.Mode().IsRegular() {
			return errors.New("unsupported untracked file type")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, f)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

type crewLeaseJournal struct {
	Run, Request, Lease string
	Expires             time.Time
	PID                 int
	MayBeRunning        bool
}

func (c *crew) deviceJournal() string {
	return filepath.Join(filepath.Dir(c.cfg.DB), "device-lease.json")
}

// Reconcile the previous service's one device slot before requesting another.
// Never start a new test on an uncertain grant.
func (c *crew) reconcileDevice(pool devicePool) error {
	raw, err := os.ReadFile(c.deviceJournal())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var journal crewLeaseJournal
	if err = json.Unmarshal(raw, &journal); err != nil {
		return err
	}
	if journal.MayBeRunning && (journal.PID == 0 || crewProcessAlive(journal.PID)) {
		return errors.New("prior device test process is not confirmed stopped")
	}
	if journal.Lease != "" {
		if err = pool.release(journal.Lease); err != nil && !errors.Is(err, errPoolAbsent) && time.Now().Before(journal.Expires) {
			return err
		}
	} else if journal.Request != "" {
		if err = pool.cancelRequest(journal.Request); err != nil {
			return err
		}
	}
	return os.Remove(c.deviceJournal())
}

func writeCrewLeaseJournal(path string, j crewLeaseJournal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "lease-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err = errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
