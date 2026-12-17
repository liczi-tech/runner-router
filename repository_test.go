package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The new settings default to today's behaviour and refuse bad values at start, naming the setting.
func TestLoadConfigScopeAndBudget(t *testing.T) {
	t.Setenv("GITHUB_ORG", "Org")
	t.Setenv("POOLS", chainPools)
	t.Setenv("FAIL_SAFE_POOL", "onprem-ci")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Scope != scopeOrganization || c.WritesPerHour != 400 || c.ReadsPerMinute != 600 {
		t.Fatalf("defaults: scope %q writes/h %d reads/min %d", c.Scope, c.WritesPerHour, c.ReadsPerMinute)
	}
	t.Setenv("VARIABLE_SCOPE", "repository")
	if c, err = loadConfig(); err != nil || c.Scope != scopeRepository {
		t.Fatalf("repository scope: %q %v", c.Scope, err)
	}
	for name, bad := range map[string]string{
		"VARIABLE_SCOPE":           "enterprise",
		"VARIABLE_WRITES_PER_HOUR": "0",
		"READS_PER_MINUTE":         "-5",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, bad)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%s must be refused naming the setting, got %v", name, bad, err)
			}
		})
	}
}

// The setup the router was built for: GitHub-hosted first, then nora, then the Mac; nora is the
// fail-safe pool.
const (
	hostedV = `"ubuntu-latest"`
	noraV   = `["self-hosted","mikrus"]`
	macV    = `["self-hosted","mac"]`
)

func repoRouter(t *testing.T, f *fakeGitHub, mutate func(*Config)) (*Router, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	cfg := testRouterConfig(t, `[
		{"name":"github","value":"\"ubuntu-latest\"","capacity":2,"githubHosted":true},
		{"name":"nora","value":"[\"self-hosted\",\"mikrus\"]","capacity":2},
		{"name":"mac","value":"[\"self-hosted\",\"mac\"]","capacity":1}]`, "nora")
	cfg.Scope = scopeRepository
	if mutate != nil {
		mutate(&cfg)
	}
	var log bytes.Buffer
	gh := &GitHub{API: srv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: srv.Client()}
	return NewRouter(cfg, gh, srv.Client(), slog.New(slog.NewTextHandler(&log, nil))), &log
}

func (f *fakeGitHub) repoState() (map[string]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.repoVars), append([]string(nil), f.repoPatches...)
}

func (f *fakeGitHub) setRepoVar(repo, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v == "" {
		delete(f.repoVars, repo)
	} else {
		f.repoVars[repo] = v
	}
}

// Managed: the visible, non-archived repositories that have the variable. Only those are
// written, and never the organization variable.
func TestRepositoryScopeWritesEveryManagedRepository(t *testing.T) {
	f := &fakeGitHub{allRepos: []string{"ats", "windeal", "docs", "old"}, archived: map[string]bool{"old": true},
		repoVars: map[string]string{"ats": noraV, "windeal": `["self-hosted","liczi-ci"]`, "old": noraV}}
	r, _ := repoRouter(t, f, nil)
	r.Tick(context.Background())
	vars, patches := f.repoState()
	if vars["ats"] != hostedV || vars["windeal"] != hostedV || vars["old"] != noraV || len(patches) != 2 {
		t.Fatalf("idle pools: ats and windeal (a value that is no pool's too) go to github, old (archived) and docs (no variable) are left; vars %v patches %v", vars, patches)
	}
	if _, orgPatches := f.state(); len(orgPatches) != 0 {
		t.Fatalf("repository scope must not write the organization variable, patched %v", orgPatches)
	}
	r.Tick(context.Background())
	if _, again := f.repoState(); len(again) != 2 {
		t.Fatalf("an unchanged pick writes nothing, patches %v", again)
	}
	wantMetrics(t, metricsBody(r), `runner_router_scope{scope="repository"} 1`, `runner_router_managed_repositories 2`,
		`runner_router_repositories_lagging 0`, `runner_router_variable_writes_total 2`, `runner_router_switches_total{to="github"} 1`)
}

// Opt in by creating the variable, opt out by deleting it; hand edits are put back. All at the
// next VARIABLE_REFRESH.
func TestRepositoryScopeRefreshFindsOptInsOptOutsAndHandEdits(t *testing.T) {
	f := &fakeGitHub{allRepos: []string{"ats", "windeal", "docs"}, repoVars: map[string]string{"ats": noraV, "windeal": noraV}}
	clock := &fakeClock{now: at(0)}
	r, _ := repoRouter(t, f, func(c *Config) { c.VariableRefresh = 5 * time.Minute })
	r.now = clock.Now
	r.Tick(context.Background())
	f.setRepoVar("docs", noraV) // opt in
	f.setRepoVar("windeal", "") // opt out
	f.setRepoVar("ats", macV)   // hand edit
	clock.Set(at(4 * 60))
	r.Tick(context.Background())
	if vars, _ := f.repoState(); vars["docs"] != noraV || vars["ats"] != macV {
		t.Fatalf("before VARIABLE_REFRESH nothing is re-read, vars %v", vars)
	}
	clock.Set(at(5 * 60))
	r.Tick(context.Background())
	vars, patches := f.repoState()
	if vars["docs"] != hostedV || vars["ats"] != hostedV {
		t.Fatalf("at VARIABLE_REFRESH the opt-in is written and the hand edit put back, vars %v", vars)
	}
	if _, ok := vars["windeal"]; ok || len(patches) != 4 {
		t.Fatalf("an opted-out repository is never written again, vars %v patches %v", vars, patches)
	}
	wantMetrics(t, metricsBody(r), `runner_router_managed_repositories 2`)
}

// At start: the pool most managed repositories hold; the fail-safe pool on a tie or when none
// holds a pool's value.
func TestRepositoryScopeAdoptsTheMajorityPool(t *testing.T) {
	for _, c := range []struct {
		what string
		vars map[string]string
		want string
	}{
		{"majority", map[string]string{"a": macV, "b": macV, "c": noraV}, "mac"},
		{"tie", map[string]string{"a": macV, "b": hostedV}, "nora"},
		{"no pool's value", map[string]string{"a": `"x"`}, "nora"},
		{"no managed repository", map[string]string{}, "nora"},
	} {
		f := &fakeGitHub{allRepos: []string{"a", "b", "c"}, repoVars: c.vars}
		r, _ := repoRouter(t, f, nil)
		if err := r.adopt(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := r.cfg.Pools[r.decider.Current()].Name; got != c.want {
			t.Errorf("%s: want %s, got %s", c.what, c.want, got)
		}
	}
}

// One repository's failed write does not stop the others and is retried on the next poll.
func TestRepositoryScopeFailedWriteRetriedAlone(t *testing.T) {
	f := &fakeGitHub{allRepos: []string{"ats", "windeal"}, repoVars: map[string]string{"ats": noraV, "windeal": noraV},
		patchFails: map[string]int{"ats": 1}}
	r, _ := repoRouter(t, f, nil)
	r.Tick(context.Background())
	if vars, _ := f.repoState(); vars["windeal"] != hostedV || vars["ats"] != noraV {
		t.Fatalf("windeal is written although ats failed, vars %v", vars)
	}
	wantMetrics(t, metricsBody(r), `runner_router_errors_total{op="variable"} 1`, `runner_router_repositories_lagging 1`)
	r.Tick(context.Background())
	if vars, patches := f.repoState(); vars["ats"] != hostedV || len(patches) != 2 {
		t.Fatalf("ats is retried on the next poll, vars %v patches %v", vars, patches)
	}
}

func TestRepositoryScopeDryRunLogsEveryWrite(t *testing.T) {
	f := &fakeGitHub{allRepos: []string{"ats", "windeal"}, repoVars: map[string]string{"ats": noraV, "windeal": macV}}
	r, log := repoRouter(t, f, func(c *Config) { c.DryRun = true })
	r.Tick(context.Background())
	r.Release(context.Background())
	if _, patches := f.repoState(); len(patches) != 0 {
		t.Fatalf("dry run writes nothing, patched %v", patches)
	}
	for _, repo := range []string{"ats", "windeal"} {
		if !strings.Contains(log.String(), `msg="dry run: would set variable" repo=`+repo) {
			t.Fatalf("dry run must log the write of %s:\n%s", repo, log)
		}
	}
}

// Shutdown sets every managed repository to the fail-safe pool and names the ones it couldn't.
func TestRepositoryScopeReleaseReportsWhatItCouldNotReset(t *testing.T) {
	f := &fakeGitHub{allRepos: []string{"ats", "windeal"}, repoVars: map[string]string{"ats": noraV, "windeal": noraV}}
	r, log := repoRouter(t, f, nil)
	r.Tick(context.Background())
	f.mu.Lock()
	f.patchFails = map[string]int{"windeal": 5}
	f.mu.Unlock()
	r.Release(context.Background())
	if vars, _ := f.repoState(); vars["ats"] != noraV || vars["windeal"] != hostedV {
		t.Fatalf("ats is reset to nora, windeal failed, vars %v", vars)
	}
	if !strings.Contains(log.String(), "repos=windeal") {
		t.Fatalf("shutdown must name the repositories it could not reset:\n%s", log)
	}
}

// A re-route cancels and re-runs only once the run's own repository holds the target's value.
func TestRepositoryScopeRerouteWaitsForTheRunsRepository(t *testing.T) {
	f := stuckOrg(time.Now())
	f.allRepos, f.repoVars, f.patchFails = []string{"core"}, map[string]string{"core": `"onprem-ci"`}, map[string]int{"core": 1}
	r, done := rerouteRouter(t, f, func(c *Config) { c.Scope = scopeRepository })
	defer done()
	r.Tick(context.Background())
	if posts := f.postLog(); len(posts) != 0 {
		t.Fatalf("core still holds onprem-ci: no re-route yet, posts %v", posts)
	}
	r.Tick(context.Background())
	if got := strings.Join(f.postLog(), ","); got != "cancel 101,rerun 101" {
		t.Fatalf("core holds borrowed-ci now: want the re-route, got %s", got)
	}
	if v := f.rerunValue[101]; v != `"borrowed-ci"` {
		t.Fatalf("the re-run must read borrowed-ci, core held %s", v)
	}
}

// Repository scope asks for repository Variables, never an organization permission.
func TestRepositoryScopeTokenPermissions(t *testing.T) {
	cfg := testRouterConfig(t, chainPools, "onprem-ci")
	cfg.Scope = scopeRepository
	if p := tokenPermissions(cfg); p["actions_variables"] != "write" || p["actions"] != "read" || len(p) != 2 {
		t.Fatalf("want actions_variables: write and actions: read only, got %v", p)
	}
}

// Writes stay within 60 a minute and VARIABLE_WRITES_PER_HOUR; the rest lag and are written as
// budget frees up. Shutdown is not held to the hourly budget.
func TestWriteBudget(t *testing.T) {
	f := &fakeGitHub{repoVars: map[string]string{}}
	for i := range 100 {
		repo := fmt.Sprintf("r%03d", i)
		f.allRepos = append(f.allRepos, repo)
		f.repoVars[repo] = macV
	}
	clock := &fakeClock{now: at(0)}
	r, _ := repoRouter(t, f, func(c *Config) { c.WritesPerHour = 70 })
	r.now = clock.Now
	steps := []struct {
		sec, written, lagging int
	}{
		{0, 60, 40},    // 60 a minute
		{30, 60, 40},   // same minute
		{60, 70, 30},   // 70 an hour
		{1800, 70, 30}, // same hour
		{3600, 100, 0}, // the first minute's writes left the hour
	}
	for _, s := range steps {
		clock.Set(at(s.sec))
		r.Tick(context.Background())
		if _, patches := f.repoState(); len(patches) != s.written {
			t.Fatalf("at %ds: want %d writes, got %d", s.sec, s.written, len(patches))
		}
		wantMetrics(t, metricsBody(r), fmt.Sprintf("runner_router_repositories_lagging %d", s.lagging))
	}

	// Shutdown with the hourly budget spent: GitHub's 80 a minute still go out.
	clock.Set(at(3661))
	r.Release(context.Background())
	if _, patches := f.repoState(); len(patches) != 180 {
		t.Fatalf("shutdown ignores the hourly budget (80 a minute): want 180 writes, got %d", len(patches))
	}
}

func TestEffectivePollStretchesWithRepositories(t *testing.T) {
	for _, c := range []struct {
		repos int
		want  time.Duration
	}{{1, 15 * time.Second}, {20, 15 * time.Second}, {100, 20500 * time.Millisecond}, {300, 60500 * time.Millisecond}} {
		if got := effectivePoll(15*time.Second, c.repos, 5, 600); got != c.want {
			t.Errorf("%d repositories, 5 active runs: want %s, got %s", c.repos, c.want, got)
		}
	}
}

func TestSwitchHoldScalesWithRepositories(t *testing.T) {
	if h := switchHold(1, 400); h >= 15*time.Second {
		t.Fatalf("organization scope (1 write a switch) must hold less than the default poll, got %s", h)
	}
	for repos, want := range map[int]time.Duration{10: 90 * time.Second, 100: 15 * time.Minute, 300: 45 * time.Minute} {
		if got := switchHold(repos, 400); got != want {
			t.Errorf("%d repositories: want %s, got %s", repos, want, got)
		}
	}
	f := &fakeGitHub{allRepos: []string{"a", "b"}, repoVars: map[string]string{"a": noraV, "b": noraV}}
	r, _ := repoRouter(t, f, func(c *Config) { c.WritesPerHour, c.ReadsPerMinute = 400, 600 })
	r.Tick(context.Background())
	wantMetrics(t, metricsBody(r), `runner_router_switch_hold_seconds 18`, `runner_router_effective_poll_seconds 1`)
}

// The re-run reads its repository's variable as it is now: a hand edit since the last refresh
// holds the re-route back.
func TestRepositoryScopeRerouteReadsTheVariableFresh(t *testing.T) {
	f := stuckOrg(time.Now())
	f.allRepos, f.repoVars = []string{"core"}, map[string]string{"core": `"borrowed-ci"`}
	r, done := rerouteRouter(t, f, func(c *Config) { c.Scope = scopeRepository })
	defer done()
	if err := r.adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.setRepoVar("core", `"onprem-ci"`) // a hand edit the router hasn't refreshed yet
	r.Tick(context.Background())
	if posts := f.postLog(); len(posts) != 0 {
		t.Fatalf("core holds onprem-ci: a re-run would land there again, posts %v", posts)
	}
}

// A rate-limit pause spends no write budget: the writes go out once it ends.
func TestRateLimitPauseKeepsTheWriteBudget(t *testing.T) {
	f := &fakeGitHub{repoVars: map[string]string{}}
	for i := range 100 {
		repo := fmt.Sprintf("r%03d", i)
		f.allRepos = append(f.allRepos, repo)
		f.repoVars[repo] = macV
	}
	clock := &fakeClock{now: at(0)}
	r, _ := repoRouter(t, f, func(c *Config) { c.WritesPerHour = 70 })
	r.now, r.gh.Now = clock.Now, clock.Now
	if err := r.adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.gh.pausedUntil = at(120)
	for _, sec := range []int{0, 60} {
		clock.Set(at(sec))
		r.Tick(context.Background())
	}
	clock.Set(at(120))
	r.Tick(context.Background())
	if _, patches := f.repoState(); len(patches) != 60 {
		t.Fatalf("after the pause: want 60 writes (a full minute's budget), got %d", len(patches))
	}
}
