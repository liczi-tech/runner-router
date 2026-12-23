package main

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// The two scopes keep the refusal in different places: the organization, or the refused job's
// repository.
var refusalScopes = map[string]struct{ scope, place string }{
	"organization": {scopeOrganization, ""},
	"repository":   {scopeRepository, "core"},
}

// refusalRouter is a router at clock's time whose GitHub-hosted pool is the pick once the chain's
// self-hosted pools are full (refusedOrg).
func refusalRouter(t *testing.T, f *fakeGitHub, scope string, clock *fakeClock, mutate func(*Config)) (*Router, *bytes.Buffer) {
	t.Helper()
	if scope == scopeRepository && f.repoVars == nil {
		f.allRepos, f.repoVars = []string{"core"}, map[string]string{"core": `"ubuntu-latest"`}
	}
	r, done := rerouteRouter(t, f, func(c *Config) {
		c.Scope, c.VariableRefresh = scope, 5*time.Minute
		if mutate != nil {
			mutate(c)
		}
	})
	t.Cleanup(done)
	r.now = clock.Now
	var log bytes.Buffer
	r.log = slog.New(slog.NewTextHandler(&log, nil))
	return r, &log
}

func (f *fakeGitHub) refusal() (map[string]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.refusedVars), slices.Clone(f.refusedWrites)
}

func (f *fakeGitHub) setRefusal(place, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v == "" {
		delete(f.refusedVars, place)
	} else {
		f.refusedVars = map[string]string{place: v}
	}
}

// dropRefusedRuns: the refused runs are re-run or old, so only the variable remembers them.
func (f *fakeGitHub) dropRefusedRuns() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.full["core"] = f.full["core"][:1]
}

func pick(r *Router) string { return r.cfg.Pools[r.decider.Current()].Name }

const jan1 = "2027-01-01T00:00:00Z"

func TestRefusalSurvivesARestart(t *testing.T) {
	for name, s := range refusalScopes {
		t.Run(name, func(t *testing.T) {
			f, clock := refusedOrg(t0), &fakeClock{now: t0}
			r, log := refusalRouter(t, f, s.scope, clock, nil)
			r.Tick(context.Background())
			r.Release(context.Background())
			if vars, writes := f.refusal(); vars[s.place] != jan1 || len(vars) != 1 || len(writes) != 1 {
				t.Fatalf("want the refusal stored once in %q and left there on shutdown, got %v (writes %v)", s.place, vars, writes)
			}
			for _, want := range []string{"RUNS_ON_REFUSED_UNTIL", "actions/variables/RUNS_ON_REFUSED_UNTIL", "stored_in="} {
				if !strings.Contains(log.String(), want) {
					t.Fatalf("the refusal's log line must contain %q:\n%s", want, log)
				}
			}
			f.dropRefusedRuns()
			clock.Set(at(3600))
			r2, _ := refusalRouter(t, f, s.scope, clock, nil)
			r2.Tick(context.Background())
			if pick(r2) != "onprem-ci" {
				t.Fatalf("the first pick after a restart must skip the refused pool, got %s", pick(r2))
			}
			wantMetrics(t, metricsBody(r2), `runner_router_pool_refused{pool="ubuntu-latest"} 1`)
		})
	}
}

// Deleting the variable is how to clear a refusal: noticed at VARIABLE_REFRESH. Jobs refused
// before that don't bring it back; a new one does.
func TestDeletingTheVariableClearsTheRefusal(t *testing.T) {
	for name, s := range refusalScopes {
		t.Run(name, func(t *testing.T) {
			f, clock := refusedOrg(t0), &fakeClock{now: t0}
			r, _ := refusalRouter(t, f, s.scope, clock, nil)
			r.Tick(context.Background())
			f.setRefusal(s.place, "")
			clock.Set(at(4 * 60))
			r.Tick(context.Background())
			if pick(r) != "onprem-ci" {
				t.Fatalf("before VARIABLE_REFRESH the deletion is not seen, picked %s", pick(r))
			}
			for _, sec := range []int{5 * 60, 5*60 + 15, 5*60 + 30} { // the refused runs are still listed
				clock.Set(at(sec))
				r.Tick(context.Background())
			}
			if vars, _ := f.refusal(); pick(r) != "ubuntu-latest" || len(vars) != 0 {
				t.Fatalf("the pool must be back and stay, picked %s, stored %v", pick(r), vars)
			}
			f.mu.Lock()
			f.full["core"] = append(f.full["core"], &Run{ID: 203, Status: "failure", Event: "push", RunAttempt: 1, CreatedAt: at(340),
				Jobs: []Job{refusedJob(at(350), "ubuntu-latest")}})
			f.mu.Unlock()
			clock.Set(at(360))
			r.Tick(context.Background())
			if vars, _ := f.refusal(); pick(r) != "onprem-ci" || vars[s.place] != jan1 {
				t.Fatalf("a new refused job must take the pool out again, picked %s, stored %v", pick(r), vars)
			}
		})
	}
}

// Minutes are back on the 1st: a stored value in the past is ignored and removed, at start and
// in a running router. One that doesn't parse is ignored, logged and left alone.
func TestPastOrUnreadableRefusalIsIgnored(t *testing.T) {
	for name, s := range refusalScopes {
		t.Run(name, func(t *testing.T) {
			f, clock := refusedOrg(t0), &fakeClock{now: t0}
			f.dropRefusedRuns()
			f.setRefusal(s.place, "2026-12-01T00:00:00Z")
			r, _ := refusalRouter(t, f, s.scope, clock, nil)
			r.Tick(context.Background())
			if vars, _ := f.refusal(); pick(r) != "ubuntu-latest" || len(vars) != 0 {
				t.Fatalf("a past value: want ubuntu-latest and the variable gone, got %s %v", pick(r), vars)
			}

			f.setRefusal(s.place, "2026-12-17T12:00:00Z")
			r, _ = refusalRouter(t, f, s.scope, clock, func(c *Config) { c.VariableRefresh = 24 * time.Hour })
			r.Tick(context.Background())
			if pick(r) != "onprem-ci" {
				t.Fatalf("a value two hours ahead must keep the pool out, picked %s", pick(r))
			}
			clock.Set(at(2 * 3600))
			r.Tick(context.Background())
			if vars, _ := f.refusal(); pick(r) != "ubuntu-latest" || len(vars) != 0 {
				t.Fatalf("its end passed: want ubuntu-latest and the variable gone, got %s %v", pick(r), vars)
			}

			clock.Set(t0)
			f.setRefusal(s.place, "next month")
			r, log := refusalRouter(t, f, s.scope, clock, nil)
			r.Tick(context.Background())
			if vars, _ := f.refusal(); pick(r) != "ubuntu-latest" || vars[s.place] != "next month" || !strings.Contains(log.String(), "next month") {
				t.Fatalf("an unreadable value: want ubuntu-latest, the variable left and a log line, got %s %v:\n%s", pick(r), vars, log)
			}
		})
	}
}

// A failed write keeps the pool out and is retried; a refresh before it succeeds is no deletion.
func TestFailedRefusalWriteIsRetried(t *testing.T) {
	for name, s := range refusalScopes {
		t.Run(name, func(t *testing.T) {
			f, clock := refusedOrg(t0), &fakeClock{now: t0}
			f.refusedWriteFails = 2
			r, _ := refusalRouter(t, f, s.scope, clock, func(c *Config) { c.VariableRefresh = time.Second })
			for i := range 3 {
				clock.Set(at(15 * i))
				r.Tick(context.Background())
				if pick(r) != "onprem-ci" {
					t.Fatalf("poll %d: the pool must stay out while the write fails, picked %s", i, pick(r))
				}
				f.dropRefusedRuns()
			}
			if vars, writes := f.refusal(); vars[s.place] != jan1 || len(writes) != 3 {
				t.Fatalf("want the third try stored, got %v (writes %v)", vars, writes)
			}
			wantMetrics(t, metricsBody(r), `runner_router_errors_total{op="variable"} 2`)
		})
	}
}

// Only a successful read that lacks the variable is a deletion.
func TestFailedRefusalReadIsNoDeletion(t *testing.T) {
	t.Run("organization", func(t *testing.T) {
		f, clock := refusedOrg(t0), &fakeClock{now: t0}
		r, _ := refusalRouter(t, f, scopeOrganization, clock, nil)
		r.Tick(context.Background())
		f.dropRefusedRuns()
		f.mu.Lock()
		f.refusedReadFails = true
		f.mu.Unlock()
		for _, sec := range []int{300, 315} {
			clock.Set(at(sec))
			r.Tick(context.Background())
		}
		if pick(r) != "onprem-ci" {
			t.Fatalf("a failed read must keep the refusal, picked %s", pick(r))
		}
		// At start the router waits for a read rather than guess.
		r2, _ := refusalRouter(t, f, scopeOrganization, clock, nil)
		r2.Tick(context.Background())
		if r2.started {
			t.Fatal("the router must not start picking before it could read the refusal")
		}
	})
	t.Run("repository", func(t *testing.T) {
		f, clock := refusedOrg(t0), &fakeClock{now: t0}
		f.allRepos, f.repoVars = []string{"core", "web"}, map[string]string{"core": `"ubuntu-latest"`, "web": `"ubuntu-latest"`}
		r, _ := refusalRouter(t, f, scopeRepository, clock, nil)
		r.Tick(context.Background())
		f.dropRefusedRuns()
		f.mu.Lock()
		f.allRepos = []string{"web"} // core is out of the credentials' reach
		f.mu.Unlock()
		for _, sec := range []int{300, 315} {
			clock.Set(at(sec))
			r.Tick(context.Background())
		}
		wantMetrics(t, metricsBody(r), `runner_router_pool_refused{pool="ubuntu-latest"} 1`)
	})
}

func TestRefusalDryRunWritesNothing(t *testing.T) {
	for name, s := range refusalScopes {
		t.Run(name, func(t *testing.T) {
			f, clock := refusedOrg(t0), &fakeClock{now: t0}
			f.setRefusal(s.place, "2026-12-01T00:00:00Z") // past: would be deleted
			r, _ := refusalRouter(t, f, s.scope, clock, func(c *Config) { c.DryRun = true })
			for i := range 3 {
				clock.Set(at(300 * i))
				r.Tick(context.Background())
			}
			r.Release(context.Background())
			if _, writes := f.refusal(); len(writes) != 0 || pick(r) != "onprem-ci" {
				t.Fatalf("dry run: want no write and the pool out, got %v, picked %s", writes, pick(r))
			}
		})
	}
}

// Storing the refusal spends the variable write budget like any write, and goes first: with many
// repositories the switch can take the whole hour's budget.
func TestRefusalWritesCountTowardsTheBudget(t *testing.T) {
	for name, s := range refusalScopes {
		t.Run(name, func(t *testing.T) {
			f, clock := refusedOrg(t0), &fakeClock{now: t0}
			r, _ := refusalRouter(t, f, s.scope, clock, func(c *Config) { c.WritesPerHour = 1 })
			r.Tick(context.Background())
			if vars, _ := f.refusal(); vars[s.place] != jan1 {
				t.Fatalf("want the hour's only write to store the refusal, got %v", vars)
			}
			wantMetrics(t, metricsBody(r), `runner_router_variable_writes_total 1`, `runner_router_repositories_lagging 1`)
			clock.Set(at(3600))
			r.Tick(context.Background())
			wantMetrics(t, metricsBody(r), `runner_router_variable_writes_total 2`, `runner_router_repositories_lagging 0`)
		})
	}
}

// The billing problem outlasts the month: a job refused right after midnight takes the pool out
// again on the first poll of the new month.
func TestRefusedAgainRightAfterTheMonthTurned(t *testing.T) {
	newYear := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	f, clock := refusedOrg(newYear.Add(-time.Minute)), &fakeClock{now: newYear.Add(-30 * time.Second)}
	r, _ := refusalRouter(t, f, scopeOrganization, clock, nil)
	r.Tick(context.Background())
	f.dropRefusedRuns()
	f.mu.Lock()
	f.full["core"] = append(f.full["core"], &Run{ID: 204, Status: "failure", Event: "push", RunAttempt: 1, CreatedAt: newYear.Add(2 * time.Second),
		Jobs: []Job{refusedJob(newYear.Add(12*time.Second), "ubuntu-latest")}})
	f.mu.Unlock()
	clock.Set(newYear.Add(10 * time.Second))
	r.Tick(context.Background())
	if vars, _ := f.refusal(); pick(r) != "onprem-ci" || vars[""] != "2027-02-01T00:00:00Z" {
		t.Fatalf("want the pool out until February, picked %s, stored %v", pick(r), vars)
	}
}

// The repository holding the refusal is out of reach when the refusal ends: nothing left to delete.
func TestEndedRefusalOutOfReachIsForgotten(t *testing.T) {
	f, clock := refusedOrg(t0), &fakeClock{now: t0}
	f.allRepos, f.repoVars = []string{"core", "web"}, map[string]string{"core": `"ubuntu-latest"`, "web": `"ubuntu-latest"`}
	r, _ := refusalRouter(t, f, scopeRepository, clock, nil)
	r.Tick(context.Background())
	f.dropRefusedRuns()
	f.mu.Lock()
	f.archived, f.refusedWriteFails = map[string]bool{"core": true}, 99
	f.mu.Unlock()
	jan := time.Date(2027, 1, 1, 0, 0, 10, 0, time.UTC)
	for i := range 10 {
		clock.Set(jan.Add(time.Duration(i) * time.Minute))
		r.Tick(context.Background())
	}
	if _, writes := f.refusal(); len(writes) > 2 {
		t.Fatalf("want no endless deletes in an archived repository, got %v", writes)
	}
}

// Repository scope: a refusal stored in any managed repository counts, one in a repository the
// router doesn't steer does not.
func TestRefusalInAnyManagedRepositoryCounts(t *testing.T) {
	for place, want := range map[string]string{"web": "onprem-ci", "docs": "ubuntu-latest"} {
		f, clock := refusedOrg(t0), &fakeClock{now: t0}
		f.dropRefusedRuns()
		f.allRepos, f.repoVars = []string{"core", "web", "docs"}, map[string]string{"core": `"ubuntu-latest"`, "web": `"ubuntu-latest"`}
		f.setRefusal(place, jan1)
		r, _ := refusalRouter(t, f, scopeRepository, clock, nil)
		r.Tick(context.Background())
		if pick(r) != want {
			t.Errorf("stored in %s: want %s, got %s", place, want, pick(r))
		}
	}
}
