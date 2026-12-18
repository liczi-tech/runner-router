package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// refusedJob is a job GitHub refused to start: failed within seconds, no runner, no step.
func refusedJob(now time.Time, labels ...string) Job {
	return Job{ID: 7, Status: "completed", Conclusion: "failure", Labels: labels,
		CreatedAt: now.Add(-10 * time.Second), StartedAt: now.Add(-10 * time.Second), CompletedAt: now.Add(-7 * time.Second)}
}

func TestJobRefused(t *testing.T) {
	now := time.Now()
	ran := refusedJob(now, "ubuntu-latest")
	ran.RunnerID, ran.RunnerName, ran.Steps = 3, "GitHub Actions 3", []struct{}{{}}
	slow := refusedJob(now, "ubuntu-latest")
	slow.CompletedAt = slow.CreatedAt.Add(2 * time.Minute)
	cancelled := refusedJob(now, "ubuntu-latest")
	cancelled.Conclusion = "cancelled"
	for name, c := range map[string]struct {
		job  Job
		want bool
	}{
		"refused":                  {refusedJob(now, "ubuntu-latest"), true},
		"ran and failed":           {ran, false},
		"failed after a minute":    {slow, false},
		"cancelled before a start": {cancelled, false},
		"no labels (bad runs-on)":  {refusedJob(now), false},
	} {
		if got := c.job.Refused(); got != c.want {
			t.Errorf("%s: Refused() = %v, want %v", name, got, c.want)
		}
	}
}

// borrowed-ci and onprem-ci full, so runs go to GitHub-hosted; then GitHub refuses a hosted job.
func refusedOrg(now time.Time) *fakeGitHub {
	busy := []Job{}
	for i := range 10 {
		busy = append(busy, Job{ID: int64(800 + i), Status: "in_progress", Labels: []string{"borrowed-ci"}})
	}
	for i := range 6 {
		busy = append(busy, Job{ID: int64(900 + i), Status: "in_progress", Labels: []string{"onprem-ci"}})
	}
	running := Run{ID: 100, Status: "in_progress", Event: "push", RunAttempt: 1, CreatedAt: now.Add(-time.Hour), Jobs: busy}
	// The fake serves a run by its status query: "failure" stands for completed with that conclusion.
	pr := Run{ID: 201, Status: "failure", Event: "pull_request", RunAttempt: 1, CreatedAt: now.Add(-10 * time.Second),
		Jobs: []Job{refusedJob(now, "ubuntu-latest")}}
	push := Run{ID: 202, Status: "failure", Event: "push", HeadBranch: "main", RunAttempt: 1, CreatedAt: now.Add(-10 * time.Second),
		Jobs: []Job{refusedJob(now, "ubuntu-latest")}}
	return &fakeGitHub{value: `"ubuntu-latest"`, repos: []string{"core"}, full: map[string][]*Run{"core": {&running, &pr, &push}}}
}

// A refused GitHub-hosted job takes the pool out until the next UTC month, and the refused
// pull-request run is re-run on the pool picked instead (a push run is left alone).
func TestRefusedHostedJobSkipsThePoolAndReRunsTheRun(t *testing.T) {
	now := time.Now()
	f := refusedOrg(now)
	r, done := rerouteRouter(t, f, nil)
	defer done()
	r.Tick(context.Background())
	if f.value != `"onprem-ci"` {
		t.Fatalf("GitHub-hosted refused: want the fail-safe pool, the variable holds %s", f.value)
	}
	if got := strings.Join(f.postLog(), ","); got != "rerun 201" {
		t.Fatalf("want the refused pull-request run re-run, got %q", got)
	}
	if v := f.rerunValue[201]; v != `"onprem-ci"` {
		t.Fatalf("the re-run must read the new pool, the variable held %s", v)
	}
	wantMetrics(t, metricsBody(r), `runner_router_pool_refused{pool="ubuntu-latest"} 1`,
		`runner_router_pool_eligible{pool="ubuntu-latest"} 0`)
	r.Tick(context.Background())
	if got := f.postLog(); len(got) != 1 {
		t.Fatalf("a refused run is re-run once, posts %v", got)
	}
	nextMonth := time.Date(now.UTC().Year(), now.UTC().Month()+1, 1, 0, 0, 0, 0, time.UTC)
	r.mu.Lock()
	until := r.decider.pools[2].refusedUntil
	r.mu.Unlock()
	if !until.Equal(nextMonth) {
		t.Fatalf("refused until %v, want the next UTC month %v", until, nextMonth)
	}
}

// Without re-routing the pool is still taken out; nothing is re-run.
func TestRefusedHostedJobWithoutReroute(t *testing.T) {
	f := refusedOrg(time.Now())
	r, done := rerouteRouter(t, f, func(c *Config) { c.Reroute.Enabled = false })
	defer done()
	r.Tick(context.Background())
	if f.value != `"onprem-ci"` || len(f.postLog()) != 0 {
		t.Fatalf("want onprem-ci and no posts, got %s %v", f.value, f.postLog())
	}
}

// A failure that ran, or a refusal from before the window, takes nothing out.
func TestOldOrRealFailuresKeepThePool(t *testing.T) {
	now := time.Now()
	f := refusedOrg(now)
	ran := refusedJob(now, "ubuntu-latest")
	ran.RunnerID, ran.RunnerName, ran.Steps = 3, "GitHub Actions 3", []struct{}{{}}
	f.full["core"][1].Jobs = []Job{ran}
	f.full["core"][2].CreatedAt = now.Add(-20 * time.Minute)
	r, done := rerouteRouter(t, f, nil)
	defer done()
	r.Tick(context.Background())
	if f.value != `"ubuntu-latest"` || len(f.postLog()) != 0 {
		t.Fatalf("nothing refused: want ubuntu-latest kept and no posts, got %s %v", f.value, f.postLog())
	}
}

// Repository scope: the refused run is re-run only once its repository's variable holds the
// pool picked instead.
func TestRefusedRunWaitsForItsRepositoryVariable(t *testing.T) {
	f := refusedOrg(time.Now())
	f.allRepos, f.repoVars, f.patchFails = []string{"core"}, map[string]string{"core": `"ubuntu-latest"`}, map[string]int{"core": 1}
	r, done := rerouteRouter(t, f, func(c *Config) { c.Scope = scopeRepository })
	defer done()
	r.Tick(context.Background())
	if posts := f.postLog(); len(posts) != 0 {
		t.Fatalf("core still holds ubuntu-latest: no re-run yet, posts %v", posts)
	}
	r.Tick(context.Background())
	if got := strings.Join(f.postLog(), ","); got != "rerun 201" || f.rerunValue[201] != `"onprem-ci"` {
		t.Fatalf("core holds onprem-ci now: want the re-run there, got %q (%s)", got, f.rerunValue[201])
	}
}

// A refusal just before the month turned doesn't outlast it: minutes reset on the 1st.
func TestRefusalBeforeTheMonthTurnedIsHistory(t *testing.T) {
	newYear := time.Date(2027, 1, 1, 0, 5, 0, 0, time.UTC)
	f := refusedOrg(newYear.Add(-10 * time.Minute)) // refused at 23:55 on 31 December
	r, done := rerouteRouter(t, f, nil)
	defer done()
	r.now = func() time.Time { return newYear }
	r.Tick(context.Background())
	if f.value != `"ubuntu-latest"` || len(f.postLog()) != 0 {
		t.Fatalf("January has minutes again: want ubuntu-latest kept and no posts, got %s %v", f.value, f.postLog())
	}
}

// GitHub-hosted as the fail-safe pool: refused, it still takes runs (nothing else can), but a
// refused run isn't re-run onto it.
func TestRefusedRunNotReRunOntoTheRefusedPool(t *testing.T) {
	f := refusedOrg(time.Now())
	r, done := rerouteRouter(t, f, func(c *Config) {
		c.Pools[2].DailyBudget = 0
		c.Decide.Pools[2].DailyBudget = 0
		c.FailSafe, c.Decide.FailSafe = 2, 2
	})
	defer done()
	r.Tick(context.Background())
	if f.value != `"ubuntu-latest"` || len(f.postLog()) != 0 {
		t.Fatalf("the refused fail-safe pool keeps the runs, but nothing is re-run onto it: got %s %v", f.value, f.postLog())
	}
}

// A refused run is handled once, whatever happens to its re-run: a dry run logs it once, and a
// run whose re-run failed for good isn't queued again.
func TestRefusedRunHandledOnce(t *testing.T) {
	f := refusedOrg(time.Now())
	var log strings.Builder
	r, done := rerouteRouter(t, f, func(c *Config) { c.DryRun = true })
	defer done()
	r.log = slog.New(slog.NewTextHandler(&log, nil))
	r.hostedAt, r.effPoll = time.Now(), time.Minute // runs went to GitHub-hosted until just now
	for range 10 {
		r.Tick(context.Background())
	}
	if n := strings.Count(log.String(), "dry run: would re-run refused run"); n != 1 {
		t.Fatalf("dry run: want the refused run logged once, got %d", n)
	}

	f = refusedOrg(time.Now())
	f.rerunFails = 99
	r2, done2 := rerouteRouter(t, f, nil)
	defer done2()
	r2.hostedAt, r2.effPoll = time.Now(), time.Minute
	for range 12 {
		r2.Tick(context.Background())
	}
	if n := len(f.postLog()); n != 3 {
		t.Fatalf("a re-run that fails gives up after RerunTries (3), got %d tries", n)
	}
}

// A run whose refusal shows up minutes after the router left the pool (it failed once its
// skipped jobs were settled) is still re-run.
func TestRefusedRunFailingLateIsStillReRun(t *testing.T) {
	now := time.Now()
	f := refusedOrg(now)
	late := f.full["core"][1] // the pull-request run
	f.full["core"] = []*Run{f.full["core"][0], f.full["core"][2]}
	clock := now
	r, done := rerouteRouter(t, f, nil)
	defer done()
	r.now = func() time.Time { return clock }
	r.Tick(context.Background()) // the push run's refusal takes the pool out
	clock = clock.Add(2 * time.Minute)
	f.mu.Lock()
	f.full["core"] = append(f.full["core"], late)
	f.mu.Unlock()
	r.Tick(context.Background())
	if got := strings.Join(f.postLog(), ","); got != "rerun 201" {
		t.Fatalf("want the late refused run re-run, got %q", got)
	}
}
