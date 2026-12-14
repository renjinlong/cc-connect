package tuitui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type devicePool struct {
	Gateway, ADB string
	Devices      []struct{ ID, Address, Serial string }
	token        string
}
type poolRequest struct {
	Request struct {
		ID, State string
		Lease     struct {
			ID, Address, DeviceID, Platform string
			ExpiresAt                       time.Time
		}
	}
}

func loadPool(cfg crewConfig) (devicePool, error) {
	var pool devicePool
	raw, err := os.ReadFile(cfg.Pool)
	if err != nil {
		return pool, err
	}
	if err = json.Unmarshal(raw, &pool); err != nil {
		return pool, err
	}
	u, err := url.Parse(pool.Gateway)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return pool, errors.New("only local gateway or loopback tunnel accepted")
	}
	info, err := os.Stat(cfg.AgentFile)
	if err != nil {
		return pool, err
	}
	if info.Mode().Perm()&0077 != 0 {
		return pool, errors.New("agent file must be private")
	}
	data, err := os.ReadFile(cfg.AgentFile)
	if err != nil {
		return pool, err
	}
	var auth struct{ Secret string }
	if json.Unmarshal(data, &auth) != nil || auth.Secret == "" {
		return pool, errors.New("missing lease credential")
	}
	pool.token = auth.Secret
	return pool, nil
}
func (p devicePool) request(ctx context.Context, method, path, key string, payload any, target any) error {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.Gateway+"/v1/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("gateway: HTTP %d", res.StatusCode)
	}
	if target == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(target)
}
func (p devicePool) release(id string) error {
	return p.request(context.Background(), "DELETE", "leases/"+url.PathEscape(id), "", nil, nil)
}
func (p devicePool) cancelRequest(id string) {
	path := "lease-requests/" + url.PathEscape(id)
	if err := p.request(context.Background(), "DELETE", path, "", nil, nil); err == nil {
		return
	}
	var current poolRequest
	if err := p.request(context.Background(), "GET", path, "", nil, &current); err != nil {
		slog.Warn("crew: check pending lease cleanup", "error", err)
	} else if lease := current.Request.Lease.ID; lease != "" {
		if err = p.release(lease); err != nil {
			slog.Warn("crew: release after cancellation failed", "error", err)
		}
	}
}

func (p devicePool) acquire(ctx context.Context, run string) (poolRequest, error) {
	var grant poolRequest
	payload := map[string]any{"platform": "android", "physical": true, "timeoutMs": 300000, "ttlMs": 180000, "runId": run}
	if err := p.request(ctx, "POST", "lease-requests", run, payload, &grant); err != nil {
		return grant, err
	}
	id := grant.Request.ID
	if id == "" {
		return grant, errors.New("no request ID")
	}
	for grant.Request.State != "granted" {
		if grant.Request.State == "failed" || grant.Request.State == "cancelled" {
			return grant, errors.New("device not allocated")
		}
		var next poolRequest
		if err := p.request(ctx, "GET", "lease-requests/"+url.PathEscape(id)+"?wait=8", "", nil, &next); err != nil || next.Request.ID != id {
			p.cancelRequest(id)
			return grant, errors.New("lost lease request")
		}
		grant = next
	}
	if grant.Request.Lease.ID == "" {
		return grant, errors.New("empty grant")
	}
	return grant, nil
}

func deviceEnvironment() []string {
	env := make([]string, 0)
	for _, pair := range os.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		if strings.HasPrefix(key, "TUITUI_") || strings.HasPrefix(key, "CC_CONNECT_") || key == "SIMLOCK_TOKEN" || key == "SIMLOCK_ADMIN_TOKEN" || key == "ANDROID_SERIAL" {
			continue
		}
		env = append(env, pair)
	}
	return env
}
func (p devicePool) verify(ctx context.Context, g poolRequest) (string, error) {
	l := g.Request.Lease
	for _, device := range p.Devices {
		if device.ID != l.DeviceID || l.Platform != "android" || device.Address == "" || device.Serial == "" {
			continue
		}
		if l.Address != "" && l.Address != device.Address {
			continue
		}
		adb := firstNonEmpty(p.ADB, "adb")
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(probe, adb, "-s", device.Address, "shell", "getprop", "ro.serialno")
		cmd.Env = deviceEnvironment()
		serial, err := cmd.Output()
		if err == nil && strings.TrimSpace(string(serial)) == device.Serial {
			return device.Address, nil
		}
	}
	return "", errors.New("local device does not match the grant")
}

func patrolTargets(work string, tests []string) ([]string, error) {
	root, err := filepath.EvalSymlinks(work)
	if err != nil {
		return nil, err
	}
	if len(tests) == 0 || len(tests) > 80 {
		return nil, errors.New("invalid target count")
	}
	var args []string
	for _, name := range tests {
		rel := filepath.Clean(name)
		if !filepath.IsLocal(rel) || !strings.HasPrefix(rel, "patrol_test/") || !strings.HasSuffix(rel, "_test.dart") {
			return nil, errors.New("invalid test target")
		}
		full := filepath.Join(root, rel)
		real, err := filepath.EvalSymlinks(full)
		if err != nil || real != full {
			return nil, errors.New("missing target or symlink")
		}
		if stat, err := os.Stat(real); err != nil || !stat.Mode().IsRegular() {
			return nil, errors.New("not a test file")
		}
		args = append(args, "--target", rel)
	}
	return args, nil
}

func (c *crew) patrol(ctx context.Context, t *crewTask) (result agentAnswer, err error) {
	if !t.canWrite() {
		return result, errors.New("no approved plan")
	}
	root, err := c.prepareWorkspace(ctx, t)
	if err != nil {
		return result, err
	}
	args, err := patrolTargets(root, t.Tests)
	if err != nil {
		return result, err
	}
	pool, err := loadPool(c.cfg)
	if err != nil {
		return result, err
	}
	c.update(t, "", c.text.T(core.MsgCrewDevice))
	wait, stop := context.WithTimeout(ctx, 6*time.Minute)
	defer stop()
	grant, err := pool.acquire(wait, t.Run)
	if err != nil {
		return result, err
	}
	l := grant.Request.Lease
	defer func() {
		if releaseErr := pool.release(l.ID); releaseErr != nil {
			slog.Warn("crew: release failed; verify expiry before retry", "run", t.Run, "deadline", l.ExpiresAt, "error", releaseErr)
			err = errors.Join(err, releaseErr)
		}
	}()
	serial, err := pool.verify(ctx, grant)
	if err != nil {
		return result, err
	}
	c.update(t, "", "Patrol · "+serial)
	logDir := filepath.Join(filepath.Dir(c.cfg.DB), "evidence")
	if err = os.MkdirAll(logDir, 0700); err != nil {
		return result, err
	}
	output := filepath.Join(logDir, t.Run+".log")
	file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return result, err
	}
	defer file.Close()
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(run, "patrol", append([]string{"test", "--device", serial}, args...)...)
	cmd.Dir = root
	cmd.Env = append(deviceEnvironment(), "ANDROID_SERIAL="+serial)
	cmd.Stdout = file
	cmd.Stderr = file
	preparePatrol(cmd)
	if err = cmd.Start(); err != nil {
		return result, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var finished error
	deadline := l.ExpiresAt
	for {
		duration := time.Until(deadline)
		if duration < 25*time.Second {
			cancel()
			<-done
			return result, errors.New("lease deadline too close")
		}
		select {
		case <-ctx.Done():
			cancel()
			<-done
			return result, ctx.Err()
		case finished = <-done:
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if finished != nil && cmd.ProcessState.ExitCode() < 0 {
				return result, finished
			}
			result.Text = fmt.Sprintf("Patrol %s · exit=%d · run=%s · evidence=%s · targets=%s", serial, cmd.ProcessState.ExitCode(), t.Run, output, strings.Join(t.Tests, ", "))
			return result, nil
		case <-time.After(duration / 3):
			var renewal struct{ ExpiresAt time.Time }
			if err = pool.request(ctx, "POST", "leases/"+url.PathEscape(l.ID)+"/renew", "", nil, &renewal); err != nil {
				cancel()
				<-done
				return result, err
			}
			deadline = renewal.ExpiresAt
		}
	}
}
