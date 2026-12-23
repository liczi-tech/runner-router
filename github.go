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
	"log/slog"
	"maps"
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
	// Optional permissions are left out when the installation hasn't granted them: GitHub refuses
	// a token that asks for one too many, and the rest must keep working.
	Optional map[string]string
	HTTP     *http.Client
	Now      func() time.Time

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
	perms := maps.Clone(a.Permissions)
	maps.Copy(perms, a.Optional)
	resp, err := a.requestToken(ctx, jwt, perms)
	if err == nil && resp.StatusCode == http.StatusUnprocessableEntity && len(a.Optional) > 0 {
		resp.Body.Close()
		resp, err = a.requestToken(ctx, jwt, a.Permissions)
	}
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

func (a *AppToken) requestToken(ctx context.Context, jwt string, perms map[string]string) (*http.Response, error) {
	body, _ := json.Marshal(map[string]any{"permissions": perms})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.API+"/app/installations/"+url.PathEscape(a.InstallationID)+"/access_tokens", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return a.HTTP.Do(req)
}

type cached struct {
	etag string
	body []byte
}

// GitHub is the small REST client the router needs. GETs are conditional (ETag): a 304 does
// not count against the rate limit, which keeps polling every managed repository cheap.
//
// It obeys GitHub's rate-limit rules for every call: after a 403/429 rate-limit response no
// call goes out until retry-after, else x-ratelimit-reset when the limit is spent, else 60 s
// doubling while it repeats. Continuing to call can get the integration banned.
type GitHub struct {
	API    string
	Org    string
	Tokens TokenSource
	HTTP   *http.Client
	Now    func() time.Time // nil: time.Now
	Log    *slog.Logger     // nil: no logs

	mu    sync.Mutex
	cache map[string]cached
	used  map[string]bool

	remaining    int // x-ratelimit-remaining of the last response that carried it
	hasRemaining bool
	reset        time.Time
	pausedUntil  time.Time
	backoffs     int // rate-limit responses in a row without retry-after or reset
	limited      int // rate-limit responses
}

var (
	ErrNotFound    = errors.New("not found")
	ErrForbidden   = errors.New("forbidden")
	ErrRateLimited = errors.New("GitHub rate limit: calls paused")
)

// rateLimitReserve is the calls kept for writes: below it the router skips its load reads.
const rateLimitReserve = 100

func (g *GitHub) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GitHub) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (g *GitHub) do(ctx context.Context, method, path string, in any) (*http.Response, error) {
	return g.request(ctx, method, path, in, true)
}

// request sends one API call; conditional GETs carry the cached ETag. During a rate-limit
// pause it sends nothing and returns ErrRateLimited.
func (g *GitHub) request(ctx context.Context, method, path string, in any, conditional bool) (*http.Response, error) {
	if err := g.checkPause(); err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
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
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if err := g.observe(resp); err != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	return resp, nil
}

// checkPause refuses a call during a rate-limit pause, and logs the end of one.
func (g *GitHub) checkPause() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pausedUntil.IsZero() {
		return nil
	}
	if g.now().Before(g.pausedUntil) {
		return fmt.Errorf("%w until %s", ErrRateLimited, g.pausedUntil.UTC().Format(time.RFC3339))
	}
	g.log().Info("GitHub rate-limit pause ended", "paused_until", g.pausedUntil.UTC().Format(time.RFC3339))
	g.pausedUntil = time.Time{}
	return nil
}

// observe records the rate-limit headers and, on a rate-limit response, starts a pause. A 403
// for a missing permission is not a rate limit: the caller sees it as an ordinary error.
func (g *GitHub) observe(resp *http.Response) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := resp.Header
	if n, err := strconv.Atoi(h.Get("X-RateLimit-Remaining")); err == nil {
		g.remaining, g.hasRemaining = n, true
	}
	if s, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		g.reset = time.Unix(s, 0)
	}
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		g.backoffs = 0
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	retryAfter, spent := h.Get("Retry-After"), h.Get("X-RateLimit-Remaining") == "0"
	if resp.StatusCode == http.StatusForbidden && retryAfter == "" && !spent &&
		!strings.Contains(strings.ToLower(string(body)), "rate limit") {
		return nil
	}
	now := g.now()
	var why string
	// shortcut: retry-after as seconds only (what GitHub sends), not as an HTTP date.
	if s, err := strconv.Atoi(retryAfter); err == nil {
		g.pausedUntil, why = now.Add(time.Duration(s)*time.Second), "retry-after"
	} else if spent && !g.reset.IsZero() {
		g.pausedUntil, why = g.reset, "x-ratelimit-reset"
	} else if now.Before(g.pausedUntil) {
		why = "backoff, same burst" // requests in flight together: one pause, not one each
	} else {
		g.pausedUntil, why = now.Add(time.Minute<<min(g.backoffs, 6)), "backoff"
		g.backoffs++
	}
	g.limited++
	g.log().Warn("GitHub rate limit: pausing every GitHub call", "status", resp.Status, "why", why,
		"until", g.pausedUntil.UTC().Format(time.RFC3339), "message", strings.TrimSpace(string(body)))
	return fmt.Errorf("%s: %w until %s (%s)", resp.Status, ErrRateLimited, g.pausedUntil.UTC().Format(time.RFC3339), why)
}

// Paused reports whether a rate-limit pause holds every call back.
func (g *GitHub) Paused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.now().Before(g.pausedUntil)
}

// Low reports whether fewer than rateLimitReserve calls remain before the limit resets.
func (g *GitHub) Low() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hasRemaining && g.remaining < rateLimitReserve && g.now().Before(g.reset)
}

// RateLimit is the last x-ratelimit-remaining (ok false before one) and the rate-limit
// responses so far.
func (g *GitHub) RateLimit() (remaining int, ok bool, limited int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.remaining, g.hasRemaining, g.limited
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
	case resp.StatusCode == http.StatusForbidden:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %w: %s", path, ErrForbidden, msg)
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, msg)
	}
	return json.Unmarshal(b, out)
}

// PruneCache drops ETag entries of runs no call used since the last prune (finished runs): the
// only paths that grow without bound.
func (g *GitHub) PruneCache() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.cache {
		if !g.used[k] && strings.Contains(k, "/actions/runs") {
			delete(g.cache, k)
		}
	}
	g.used = map[string]bool{}
}

func (g *GitHub) varPath(name string) string {
	return g.varsPath("") + "/" + url.PathEscape(name)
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

// StoreVariable creates a variable, or sets its value when it exists: in the repository, or with
// repo "" in the organization, visible to no repository.
func (g *GitHub) StoreVariable(ctx context.Context, repo, name, value string) error {
	path, body := g.varsPath(repo), map[string]any{"name": name, "value": value}
	if repo == "" {
		body["visibility"], body["selected_repository_ids"] = "selected", []int64{}
	}
	resp, err := g.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusConflict && repo == "":
		return g.SetVariable(ctx, name, value)
	case resp.StatusCode == http.StatusConflict:
		return g.SetRepoVariable(ctx, repo, name, value)
	case resp.StatusCode != http.StatusCreated:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("POST %s %s: %s: %s", path, name, resp.Status, msg)
	}
	return nil
}

// DeleteVariable deletes a variable of the repository, or with repo "" of the organization. One
// that is already gone is fine.
func (g *GitHub) DeleteVariable(ctx context.Context, repo, name string) error {
	path := g.varsPath(repo) + "/" + url.PathEscape(name)
	resp, err := g.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("DELETE %s: %s: %s", path, resp.Status, msg)
	}
	return nil
}

// varsPath is the variables of a repository, or with repo "" of the organization.
func (g *GitHub) varsPath(repo string) string {
	if repo == "" {
		return "/orgs/" + url.PathEscape(g.Org) + "/actions/variables"
	}
	return "/repos/" + url.PathEscape(g.Org) + "/" + url.PathEscape(repo) + "/actions/variables"
}

// RepositoryVariables reads the variables (upper-case name -> value) of every repository the
// credentials see (an App: its installation's; a token: the organization's), not archived. A
// repository whose variables are out of reach is left out. Each repository costs one ETag-cached
// GET of its variable list.
func (g *GitHub) RepositoryVariables(ctx context.Context) (map[string]map[string]string, error) {
	type repo struct {
		Name     string `json:"name"`
		Archived bool   `json:"archived"`
	}
	_, app := g.Tokens.(*AppToken)
	var visible []string
	for page := 1; ; page++ {
		var out []repo
		var err error
		if app {
			var inst struct {
				Repos []repo `json:"repositories"`
			}
			err = g.get(ctx, "/installation/repositories?per_page=100&page="+strconv.Itoa(page), &inst)
			out = inst.Repos
		} else {
			err = g.get(ctx, "/orgs/"+url.PathEscape(g.Org)+"/repos?type=all&per_page=100&page="+strconv.Itoa(page), &out)
		}
		if err != nil {
			return nil, err
		}
		for _, r := range out {
			if !r.Archived {
				visible = append(visible, r.Name)
			}
		}
		if len(out) < 100 {
			break
		}
	}
	var (
		mu       sync.Mutex
		firstErr error
		values   = map[string]map[string]string{}
	)
	parallel(visible, func(repo string) {
		v, err := g.repoVariables(ctx, repo)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil && firstErr == nil:
			firstErr = err
		case v != nil:
			values[repo] = v
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return values, nil
}

// repoVariables reads one repository's variables, upper-case name -> value; nil when they are out
// of the credentials' reach.
func (g *GitHub) repoVariables(ctx context.Context, repo string) (map[string]string, error) {
	vars := map[string]string{}
	for page := 1; ; page++ {
		var out struct {
			Variables []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"variables"`
		}
		err := g.get(ctx, g.varsPath(repo)+"?per_page=30&page="+strconv.Itoa(page), &out)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
			g.log().Warn("cannot read the repository's variables: not managed", "repo", repo, "err", err)
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, v := range out.Variables {
			vars[strings.ToUpper(v.Name)] = v.Value
		}
		if len(out.Variables) < 30 {
			return vars, nil
		}
	}
}

// SetRepoVariable changes a repository variable's value.
func (g *GitHub) SetRepoVariable(ctx context.Context, repo, name, value string) error {
	resp, err := g.do(ctx, http.MethodPatch, g.varsPath(repo)+"/"+url.PathEscape(name), map[string]string{"name": name, "value": value})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PATCH %s variable %s: %s: %s", repo, name, resp.Status, msg)
	}
	return nil
}

// OnlineRunners returns the labels of every online self-hosted runner registered on the
// organization (organization permission Self-hosted runners: read).
func (g *GitHub) OnlineRunners(ctx context.Context) ([][]string, error) {
	var online [][]string
	for page := 1; ; page++ {
		var out struct {
			Runners []struct {
				Status string `json:"status"`
				Labels []struct {
					Name string `json:"name"`
				} `json:"labels"`
			} `json:"runners"`
		}
		if err := g.get(ctx, "/orgs/"+url.PathEscape(g.Org)+"/actions/runners?per_page=100&page="+strconv.Itoa(page), &out); err != nil {
			return nil, err
		}
		for _, r := range out.Runners {
			if r.Status != "online" {
				continue
			}
			var labels []string
			for _, l := range r.Labels {
				labels = append(labels, l.Name)
			}
			online = append(online, labels)
		}
		if len(out.Runners) < 100 {
			return online, nil
		}
	}
}

// parallel calls fn for every item, repoParallelism at a time, and waits for all of them.
func parallel(items []string, fn func(string)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, repoParallelism)
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			fn(it)
		}()
	}
	wg.Wait()
}

// Job is the part of a workflow job the router reads.
type Job struct {
	ID         int64     `json:"id"`
	RunAttempt int       `json:"run_attempt"`
	Status     string    `json:"status"`
	Labels     []string  `json:"labels"`
	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"started_at"`
	RunnerID   int64     `json:"runner_id"`
	RunnerName string    `json:"runner_name"`
	// For refused jobs (Refused).
	Conclusion  string     `json:"conclusion"`
	CompletedAt time.Time  `json:"completed_at"`
	Steps       []struct{} `json:"steps"`
}

// Refused reports whether GitHub refused to start the job: it failed within a minute of its
// creation, on no runner and with no step. GitHub does that to GitHub-hosted jobs when the
// account has no minutes left or a billing problem ("The job was not started because recent
// account payments have failed or your spending limit needs to be increased"). A job without
// labels (a runs-on that failed to evaluate) doesn't count.
func (j Job) Refused() bool {
	return j.Status == "completed" && j.Conclusion == "failure" && j.RunnerID == 0 && j.RunnerName == "" &&
		len(j.Steps) == 0 && len(j.Labels) > 0 && j.CompletedAt.Sub(j.CreatedAt) < time.Minute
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
	return g.runsIn(ctx, repos, time.Time{}, "queued", "in_progress")
}

// FailedRuns returns the failed workflow runs created since the time given, with their jobs.
func (g *GitHub) FailedRuns(ctx context.Context, repos []string, since time.Time) ([]Run, error) {
	return g.runsIn(ctx, repos, since, "failure")
}

func (g *GitHub) runsIn(ctx context.Context, repos []string, since time.Time, statuses ...string) ([]Run, error) {
	var (
		mu       sync.Mutex
		runs     []Run
		firstErr error
	)
	parallel(repos, func(repo string) {
		rs, err := g.repoRuns(ctx, repo, since, statuses...)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return
		}
		runs = append(runs, rs...)
	})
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

func (g *GitHub) repoRuns(ctx context.Context, repo string, since time.Time, statuses ...string) ([]Run, error) {
	var out []Run
	base := g.runsPath(repo)
	seen := map[int64]bool{}
	for _, status := range statuses {
		var runs struct {
			Runs []Run `json:"workflow_runs"`
		}
		if err := g.get(ctx, base+"?per_page=100&status="+status, &runs); err != nil {
			return nil, err
		}
		for _, r := range runs.Runs {
			if seen[r.ID] || r.CreatedAt.Before(since) {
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
