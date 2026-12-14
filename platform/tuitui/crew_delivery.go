package tuitui

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// All delivery coordinates are operator-configured. Agent output can request
// verification but cannot choose a server, credential, branch, or project.
type crewDeliveryConfig struct {
	Origin         string
	ProjectID      int
	TokenFile      string
	ReviewFile     string
	TargetBranch   string
	RequiredPatrol []string
}

type crewMergeRequest struct {
	Repository    string `json:"repository,omitempty"`
	IID           int    `json:"iid"`
	SHA           string `json:"sha"`
	URL           string `json:"web_url"`
	State         string `json:"state"`
	Source        string `json:"source_branch"`
	Target        string `json:"target_branch"`
	SourceProject int    `json:"source_project_id"`
	TargetProject int    `json:"target_project_id"`
	Pipeline      *struct {
		SHA    string `json:"sha"`
		Status string `json:"status"`
	} `json:"head_pipeline"`
}

type crewGitLab struct {
	origin  *url.URL
	project int
	token   string
	client  *http.Client
}

func readCrewPrivate(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("private file path must be absolute")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("expected a private regular file")
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

func openCrewGitLab(cfg crewDeliveryConfig) (crewGitLab, error) {
	origin, err := url.Parse(cfg.Origin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "" {
		return crewGitLab{}, errors.New("delivery requires a private configured HTTPS origin")
	}
	if cfg.ProjectID <= 0 {
		return crewGitLab{}, errors.New("delivery project ID required")
	}
	raw, err := readCrewPrivate(cfg.TokenFile)
	if err != nil {
		return crewGitLab{}, err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return crewGitLab{}, errors.New("invalid delivery credential")
	}
	client := &http.Client{Timeout: 16 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return crewGitLab{origin, cfg.ProjectID, token, client}, nil
}

func (g crewGitLab) request(ctx context.Context, method, suffix string, params url.Values, body any, result any) error {
	endpoint := *g.origin
	endpoint.Path = "/api/v4/projects/" + strconv.Itoa(g.project) + "/" + suffix
	endpoint.RawQuery = params.Encode()
	var data io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		data = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), data)
	if err != nil {
		return err
	}
	req.Header.Set("PRIVATE-TOKEN", g.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("delivery API: HTTP %d", res.StatusCode)
	}
	// Duplicate detection may not rely on a truncated candidate list.
	if res.Header.Get("X-Next-Page") != "" {
		return errors.New("delivery lookup returned multiple pages")
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(result)
}

func (g crewGitLab) lookup(ctx context.Context, source, target, sha string) (*crewMergeRequest, error) {
	query := url.Values{"source_branch": {source}, "target_branch": {target}, "scope": {"all"}, "per_page": {"100"}}
	var list []crewMergeRequest
	if err := g.request(ctx, http.MethodGet, "merge_requests", query, nil, &list); err != nil {
		return nil, err
	}
	var candidate *crewMergeRequest
	for _, mr := range list {
		if mr.Source != source || mr.Target != target || mr.TargetProject != g.project || mr.SourceProject != g.project {
			continue
		}
		if candidate != nil {
			return nil, errors.New("more than one merge request matches the destination")
		}
		copy := mr
		candidate = &copy
	}
	if candidate == nil {
		return nil, nil
	}
	var verified crewMergeRequest
	if err := g.request(ctx, http.MethodGet, fmt.Sprintf("merge_requests/%d", candidate.IID), nil, nil, &verified); err != nil {
		return nil, err
	}
	link, err := url.Parse(verified.URL)
	if err != nil || link.Scheme != g.origin.Scheme || !strings.EqualFold(link.Host, g.origin.Host) || link.User != nil ||
		verified.IID <= 0 || verified.Source != source || verified.Target != target || verified.SHA != sha ||
		verified.TargetProject != g.project || verified.SourceProject != g.project {
		return nil, errors.New("merge request identity or submitted revision does not match")
	}
	return &verified, nil
}

func (c *crew) submitOrLookup(ctx context.Context, t *crewTask, g crewGitLab, source, target, sha string) (*crewMergeRequest, error) {
	existing, err := g.lookup(ctx, source, target, sha)
	if err != nil || existing != nil {
		return existing, err
	}
	key := digest(g.origin.String() + "\x00" + strconv.Itoa(g.project) + "\x00" + source + "\x00" + target + "\x00" + sha)
	// Persist intent before the POST. If its response was lost, all subsequent
	// calls reconcile with GET; they do not make another external write.
	res, err := c.db.ExecContext(ctx, "INSERT OR IGNORE INTO crew_delivery VALUES(?,?,?,?)", key, t.ID, sha, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, errors.New("previous submit outcome unknown; reconcile with the server")
	}
	var sent crewMergeRequest
	postErr := g.request(ctx, http.MethodPost, "merge_requests", nil, map[string]string{
		"source_branch": source, "target_branch": target, "title": short(t.Goal, 110),
	}, &sent)
	verified, err := g.lookup(ctx, source, target, sha)
	if err != nil || verified == nil {
		return nil, errors.Join(errors.New("merge request outcome not confirmed"), postErr, err)
	}
	return verified, nil
}

func (c *crew) eligibleEvidence(ctx context.Context, t *crewTask, snapshot string, required []string) error {
	if len(required) == 0 {
		return errors.New("project has no configured required test set")
	}
	rows, err := c.db.QueryContext(ctx, "SELECT result,report FROM crew_evidence WHERE task=? AND snapshot=? ORDER BY created DESC,rowid DESC", t.ID, snapshot)
	if err != nil {
		return err
	}
	defer rows.Close()
	latest := map[string]bool{}
	for rows.Next() {
		var result, report string
		if err = rows.Scan(&result, &report); err != nil {
			return err
		}
		var e crewEvidence
		if err = json.Unmarshal([]byte(report), &e); err != nil {
			return err
		}
		for _, test := range e.Tests {
			if _, seen := latest[test]; !seen {
				latest[test] = result == "passed"
			}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, test := range required {
		if !latest[test] {
			return fmt.Errorf("missing a passing result on this revision for %s", test)
		}
	}
	return nil
}

type crewDeliveryTarget struct {
	name, source, target, sha string
	gitlab                    crewGitLab
}

func (c *crew) deliverMR(ctx context.Context, t *crewTask, root string) ([]crewMergeRequest, error) {
	if !t.canWrite() || !t.MRAllowed || t.AutoAdvance || t.Target == nil {
		return nil, errors.New("explicit Plan authorization required")
	}
	var authority int
	if err := c.db.QueryRowContext(ctx, "SELECT count(*) FROM crew_delivery_authority WHERE nonce=? AND task=? AND actor=?", t.PlanApproval, t.ID, t.Owner).Scan(&authority); err != nil || authority != 1 {
		return nil, errors.New("no recorded merge request authorization for the current Plan")
	}
	fp, err := crewFingerprint(ctx, root, t)
	if err != nil {
		return nil, err
	}
	dirs := append([]string{root}, t.Target.AdditionalRoots...)
	names := map[string]string{root: t.Target.Name}
	for name, preset := range c.cfg.Projects {
		if len(dirs) == 1 {
			break
		}
		if preset.Delivery == nil {
			continue
		}
		path, err := filepath.EvalSymlinks(preset.Work)
		if err == nil && path != root {
			if prev := names[path]; prev != "" {
				return nil, errors.New("ambiguous registered delivery target")
			}
			names[path] = name
		}
	}
	var work []crewDeliveryTarget
	// Prepare and validate every changed repository before the first write.
	for _, dir := range dirs {
		base := t.Target.Base
		if dir != root {
			base = t.Target.AdditionalBases[dir]
		}
		if base == "" {
			return nil, errors.New("delivery requires a recorded baseline for each checkout")
		}
		if !cleanCrewRoots(ctx, []string{dir}) {
			return nil, errors.New("delivery requires committed checkouts")
		}
		sha, err := crewGit(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return nil, err
		}
		if sha == base {
			continue
		}
		if _, err = crewGit(ctx, dir, "merge-base", "--is-ancestor", base, sha); err != nil {
			return nil, errors.New("checkout does not descend from its approved baseline")
		}
		name := names[dir]
		p, ok := c.preset(name)
		if !ok || p.Delivery == nil {
			return nil, errors.New("no delivery integration configured for a changed repository")
		}
		target, err := c.preflightDelivery(ctx, t, dir, name, sha, fp, *p.Delivery)
		if err != nil {
			return nil, err
		}
		work = append(work, target)
	}
	if len(work) == 0 {
		return nil, errors.New("no changed repository to deliver")
	}
	var confirmed []crewMergeRequest
	for _, w := range work {
		mr, err := c.submitOrLookup(ctx, t, w.gitlab, w.source, w.target, w.sha)
		if err != nil {
			return confirmed, err
		}
		mr.Repository = w.name
		confirmed = append(confirmed, *mr)
	}
	return confirmed, nil
}

func (c *crew) preflightDelivery(ctx context.Context, t *crewTask, dir, name, sha, fp string, cfg crewDeliveryConfig) (crewDeliveryTarget, error) {
	var result crewDeliveryTarget
	g, err := openCrewGitLab(cfg)
	if err != nil {
		return result, err
	}
	source, err := crewGit(ctx, dir, "symbolic-ref", "--short", "HEAD")
	target := firstNonEmpty(cfg.TargetBranch, t.Target.Branch)
	if err != nil || source == target || !branchName.MatchString(source) || !branchName.MatchString(target) || !strings.HasPrefix(source, "mobile-crew/") {
		return result, errors.New("delivery requires an isolated task branch")
	}
	if err = c.eligibleEvidence(ctx, t, fp, cfg.RequiredPatrol); err != nil {
		return result, err
	}
	raw, err := readCrewPrivate(cfg.ReviewFile)
	if err != nil {
		return result, err
	}
	var review struct{ Task, SHA, Decision string }
	if json.Unmarshal(raw, &review) != nil || review.Task != t.ID || review.SHA != sha || review.Decision != "passed" {
		return result, errors.New("independent review for this revision still required")
	}
	// Validate the already-published revision without pushing an unverified branch.
	var branches []struct {
		Name   string
		Commit struct{ ID string }
	}
	if err = g.request(ctx, http.MethodGet, "repository/branches", url.Values{"search": {"^" + source + "$"}}, nil, &branches); err != nil {
		return result, err
	}
	for _, branch := range branches {
		if branch.Name == source && branch.Commit.ID == sha {
			return crewDeliveryTarget{name, source, target, sha, g}, nil
		}
	}
	return result, errors.New("published source branch not found at the reviewed commit")
}

func saveCrewMR(tx *sql.Tx, t *crewTask, receipts []crewMergeRequest) error {
	payload, err := json.Marshal(receipts)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT OR REPLACE INTO crew_delivery_results VALUES(?,?,?)", t.ID, t.Run, string(payload))
	return err
}

func (t *crewTask) offersDelivery() bool {
	for _, line := range strings.Split(t.Plan, "\n") {
		if strings.EqualFold(strings.TrimSpace(line), "MR: yes") {
			return true
		}
	}
	return false
}
