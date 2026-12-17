package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TokenSource returns a token for GitHub's REST API.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a fixed token (a local run with `gh auth token`; never in the cluster).
type StaticToken string

func (s StaticToken) Token(context.Context) (string, error) { return string(s), nil }

// AppToken mints GitHub App installation tokens, narrowed to the permissions the router uses.
type AppToken struct {
	API            string
	AppID          string
	InstallationID string
	Key            *rsa.PrivateKey
	Permissions    map[string]string
	HTTP           *http.Client
	Now            func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func ParseRSAKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("private key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key: not RSA")
	}
	return rk, nil
}

func (a *AppToken) jwt(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(), // GitHub's clock-skew advice
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": a.AppID,
	})
	signing := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

func (a *AppToken) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	if a.token != "" && now.Before(a.expires.Add(-5*time.Minute)) {
		return a.token, nil
	}
	jwt, err := a.jwt(now)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]any{"permissions": a.Permissions})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.API+"/app/installations/"+url.PathEscape(a.InstallationID)+"/access_tokens", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("installation token: %s: %s", resp.Status, b)
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	a.token, a.expires = out.Token, out.ExpiresAt
	return a.token, nil
}

type cached struct {
	etag string
	body []byte
}

// GitHub is the small REST client the router needs. GETs are conditional (ETag): a 304 does
// not count against the rate limit, which keeps polling every managed repository cheap.
type GitHub struct {
	API    string
	Org    string
	Tokens TokenSource
	HTTP   *http.Client

	mu    sync.Mutex
	cache map[string]cached
	used  map[string]bool
}

var ErrNotFound = errors.New("not found")

func (g *GitHub) do(ctx context.Context, method, path string, in any) (*http.Response, error) {
	return g.request(ctx, method, path, in, true)
}

// request sends one API call; conditional GETs carry the cached ETag.
func (g *GitHub) request(ctx context.Context, method, path string, in any, conditional bool) (*http.Response, error) {
	tok, err := g.Tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, g.API+path, body)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodGet && conditional {
		g.mu.Lock()
		if c, ok := g.cache[path]; ok && c.etag != "" {
			req.Header.Set("If-None-Match", c.etag)
		}
		g.mu.Unlock()
	}
	return g.HTTP.Do(req)
}

// get returns the body of a GET, from the ETag cache on 304.
func (g *GitHub) get(ctx context.Context, path string, out any) error {
	resp, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cache == nil {
		g.cache, g.used = map[string]cached{}, map[string]bool{}
	}
	g.used[path] = true
	var b []byte
	switch {
	case resp.StatusCode == http.StatusNotModified:
		b = g.cache[path].body
	case resp.StatusCode == http.StatusOK:
		b, err = io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		g.cache[path] = cached{etag: resp.Header.Get("ETag"), body: b}
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("GET %s: %w", path, ErrNotFound)
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, msg)
	}
	return json.Unmarshal(b, out)
}

// PruneCache drops ETag entries no call used since the last prune (finished runs).
func (g *GitHub) PruneCache() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.cache {
		if !g.used[k] {
			delete(g.cache, k)
		}
	}
	g.used = map[string]bool{}
}

func (g *GitHub) varPath(name string) string {
	return "/orgs/" + url.PathEscape(g.Org) + "/actions/variables/" + url.PathEscape(name)
}

// Variable reads an organization variable's value.
func (g *GitHub) Variable(ctx context.Context, name string) (string, error) {
	var v struct {
		Value string `json:"value"`
	}
	if err := g.get(ctx, g.varPath(name), &v); err != nil {
		return "", err
	}
	return v.Value, nil
}

// SetVariable changes only the value; visibility and the selected repositories stay.
func (g *GitHub) SetVariable(ctx context.Context, name, value string) error {
	resp, err := g.do(ctx, http.MethodPatch, g.varPath(name), map[string]string{"name": name, "value": value})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PATCH variable %s: %s: %s", name, resp.Status, msg)
	}
	return nil
}

// VariableRepositories lists the repositories an organization variable is visible to
// (visibility `selected`): the repositories the router manages.
func (g *GitHub) VariableRepositories(ctx context.Context, name string) ([]string, error) {
	var names []string
	for page := 1; ; page++ {
		var out struct {
			Total int `json:"total_count"`
			Repos []struct {
				Name string `json:"name"`
			} `json:"repositories"`
		}
		if err := g.get(ctx, g.varPath(name)+"/repositories?per_page=100&page="+strconv.Itoa(page), &out); err != nil {
			return nil, err
		}
		for _, r := range out.Repos {
			names = append(names, r.Name)
		}
		if len(out.Repos) < 100 || len(names) >= out.Total {
			return names, nil
		}
	}
}

// Job is the part of a workflow job the router reads.
type Job struct {
	ID         int64     `json:"id"`
	Status     string    `json:"status"`
	Labels     []string  `json:"labels"`
	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"started_at"`
	RunnerID   int64     `json:"runner_id"`
	RunnerName string    `json:"runner_name"`
}

// Started reports whether anything of the job has begun: a status other than queued, a runner
// assigned, or a start time after its creation (GitHub fills started_at of a queued job with its
// creation time).
func (j Job) Started() bool {
	return j.Status != "queued" || j.RunnerID != 0 || j.RunnerName != "" ||
		(!j.StartedAt.IsZero() && j.StartedAt.After(j.CreatedAt))
}

// Run is the part of a workflow run the router reads, with its latest attempt's jobs. Every
// field comes from the runs list and the jobs list the load pass reads anyway; re-routing adds
// only the race guard's fresh re-read, the cancel, its completion poll and the re-run.
type Run struct {
	Repo         string    `json:"-"`
	ID           int64     `json:"id"`
	Status       string    `json:"status"`
	Event        string    `json:"event"`
	RunAttempt   int       `json:"run_attempt"`
	HeadBranch   string    `json:"head_branch"`
	CreatedAt    time.Time `json:"created_at"`
	RunStartedAt time.Time `json:"run_started_at"`
	Jobs         []Job     `json:"-"`
}

// Started is when the run's current attempt began (its creation for attempt 1).
func (r Run) Started() time.Time {
	if !r.RunStartedAt.IsZero() {
		return r.RunStartedAt
	}
	return r.CreatedAt
}

// repoParallelism bounds concurrent repositories per poll: twenty managed repositories read one
// after another took longer than a 20 s poll.
const repoParallelism = 8

// ActiveRuns returns every queued or running workflow run in the repositories, with its jobs.
func (g *GitHub) ActiveRuns(ctx context.Context, repos []string) ([]Run, error) {
	var (
		mu       sync.Mutex
		runs     []Run
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, repoParallelism)
	)
	for _, repo := range repos {
		wg.Add(1)
		sem <- struct{}{}
		go func(repo string) {
			defer wg.Done()
			defer func() { <-sem }()
			rs, err := g.repoActiveRuns(ctx, repo)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			runs = append(runs, rs...)
		}(repo)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return runs, nil
}

// ActiveJobs returns the jobs of every queued or running workflow run in the repositories.
func (g *GitHub) ActiveJobs(ctx context.Context, repos []string) ([]Job, error) {
	runs, err := g.ActiveRuns(ctx, repos)
	if err != nil {
		return nil, err
	}
	return allJobs(runs), nil
}

func allJobs(runs []Run) []Job {
	var jobs []Job
	for _, r := range runs {
		jobs = append(jobs, r.Jobs...)
	}
	return jobs
}

func (g *GitHub) runsPath(repo string) string {
	return "/repos/" + url.PathEscape(g.Org) + "/" + url.PathEscape(repo) + "/actions/runs"
}

func (g *GitHub) repoActiveRuns(ctx context.Context, repo string) ([]Run, error) {
	var out []Run
	base := g.runsPath(repo)
	seen := map[int64]bool{}
	for _, status := range []string{"queued", "in_progress"} {
		var runs struct {
			Runs []Run `json:"workflow_runs"`
		}
		if err := g.get(ctx, base+"?per_page=100&status="+status, &runs); err != nil {
			return nil, err
		}
		for _, r := range runs.Runs {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			var js struct {
				Jobs []Job `json:"jobs"`
			}
			if err := g.get(ctx, base+"/"+strconv.FormatInt(r.ID, 10)+"/jobs?filter=latest&per_page=100", &js); err != nil {
				if errors.Is(err, ErrNotFound) {
					continue // the run was deleted between the two calls
				}
				return nil, err
			}
			r.Repo, r.Jobs = repo, js.Jobs
			out = append(out, r)
		}
	}
	return out, nil
}

// post sends a POST without a body and accepts the listed statuses.
func (g *GitHub) post(ctx context.Context, path string, ok ...int) error {
	resp, err := g.do(ctx, http.MethodPost, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for _, s := range ok {
		if resp.StatusCode == s {
			return nil
		}
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("POST %s: %s: %s", path, resp.Status, msg)
}

// CancelRun asks GitHub to cancel a workflow run (Actions: write).
func (g *GitHub) CancelRun(ctx context.Context, repo string, id int64) error {
	return g.post(ctx, g.runsPath(repo)+"/"+strconv.FormatInt(id, 10)+"/cancel", http.StatusAccepted)
}

// RerunRun re-runs a whole workflow run as its next attempt (Actions: write). GitHub reads
// `vars` again for the new attempt.
func (g *GitHub) RerunRun(ctx context.Context, repo string, id int64) error {
	return g.post(ctx, g.runsPath(repo)+"/"+strconv.FormatInt(id, 10)+"/rerun", http.StatusCreated)
}

// getFresh is a GET that bypasses the ETag cache entirely: no If-None-Match, nothing stored.
func (g *GitHub) getFresh(ctx context.Context, path string, out any) error {
	resp, err := g.request(ctx, http.MethodGet, path, nil, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, msg)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// FreshRun re-reads one run and its latest jobs past the ETag cache: the race guard right
// before a cancel.
func (g *GitHub) FreshRun(ctx context.Context, repo string, id int64) (Run, error) {
	var r Run
	path := g.runsPath(repo) + "/" + strconv.FormatInt(id, 10)
	if err := g.getFresh(ctx, path, &r); err != nil {
		return r, err
	}
	var js struct {
		Jobs []Job `json:"jobs"`
	}
	if err := g.getFresh(ctx, path+"/jobs?filter=latest&per_page=100", &js); err != nil {
		return r, err
	}
	r.Repo, r.Jobs = repo, js.Jobs
	return r, nil
}

// RunStatus reads one run's status, to see a cancel complete. Not ETag-cached: it is polled
// only while a cancel completes and must see the change at once.
func (g *GitHub) RunStatus(ctx context.Context, repo string, id int64) (string, error) {
	path := g.runsPath(repo) + "/" + strconv.FormatInt(id, 10)
	resp, err := g.request(ctx, http.MethodGet, path, nil, false)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("GET %s: %s: %s", path, resp.Status, msg)
	}
	var r Run
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	return r.Status, nil
}

// Job states the router counts. `waiting` (an environment's approval) neither holds nor waits
// for a runner; `pending` and `requested` wait for one like `queued`.
func isQueued(status string) bool {
	switch status {
	case "queued", "pending", "requested":
		return true
	}
	return false
}

func isRunning(status string) bool { return status == "in_progress" }

// hasAll reports whether a job's requested labels include every label in want.
func hasAll(jobLabels, want []string) bool {
	for _, w := range want {
		found := false
		for _, l := range jobLabels {
			if strings.EqualFold(l, w) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// PoolCount is one pool's active jobs.
type PoolCount struct {
	Queued  int
	Running int
}

// CountPools sorts active jobs into pools. labels holds each pool's runs-on labels; the pool at
// index githubHosted (-1 for none) is GitHub's machines and takes every job that matches no
// other pool and does not ask for a `self-hosted` runner.
//
// A job belongs to a pool when it asks for all of the pool's labels. A job that matches
// several pools is counted once, in the pool whose labels it matches most of (`[self-hosted,
// gpu]` belongs to a `gpu` pool rather than to a plain `self-hosted` one), and on a tie in the
// more preferred pool: no runner carries two scale sets' names, so such a job is a mistake,
// and counting it twice would make two pools look busier than they are.
func CountPools(jobs []Job, labels [][]string, githubHosted int) []PoolCount {
	out := make([]PoolCount, len(labels))
	for _, j := range jobs {
		queued, running := isQueued(j.Status), isRunning(j.Status)
		if !queued && !running {
			continue
		}
		best := PoolOfJob(j.Labels, labels, githubHosted)
		if best < 0 {
			continue // another self-hosted pool the router does not steer
		}
		if running {
			out[best].Running++
		} else {
			out[best].Queued++
		}
	}
	return out
}

// PoolOfJob is the pool a job's runs-on labels target, by CountPools' rule; -1 for none.
func PoolOfJob(jobLabels []string, labels [][]string, githubHosted int) int {
	best := -1
	for i, want := range labels {
		if i == githubHosted || !hasAll(jobLabels, want) {
			continue
		}
		if best < 0 || len(want) > len(labels[best]) {
			best = i
		}
	}
	if best < 0 && githubHosted >= 0 && !hasAll(jobLabels, []string{"self-hosted"}) {
		best = githubHosted
	}
	return best
}
