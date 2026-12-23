package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// reserveRouter: borrowed-ci has 6 slots and nothing running; onprem-ci is full with a stuck
// pull-request run of 5 jobs. The first tick moves it to borrowed-ci.
func reserveRouter(t *testing.T, mutate func(*Config)) (*Router, *fakeGitHub, func(sec int)) {
	t.Helper()
	f := stuckOrg(t0)
	f.full["core"][1].Jobs = queuedJobs(5, "onprem-ci")
	r, done := rerouteRouter(t, f, func(c *Config) {
		c.Pools[0].Capacity = 6
		if mutate != nil {
			mutate(c)
		}
	})
	t.Cleanup(done)
	clock := &fakeClock{now: t0}
	r.now = clock.Now
	return r, f, func(sec int) {
		clock.Set(at(sec))
		r.Tick(context.Background())
	}
}

// show makes GitHub list the re-run (attempt 2) with n jobs on borrowed-ci.
func (f *fakeGitHub) show(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	jobs := queuedJobs(n, "borrowed-ci")
	for i := range jobs {
		jobs[i].RunAttempt = 2
	}
	f.full["core"][1].Jobs = jobs
}

func reserved(t *testing.T, r *Router, what, reserved, free string) {
	t.Helper()
	t.Log(what)
	wantMetrics(t, metricsBody(r), `runner_router_pool_reserved_jobs{pool="borrowed-ci"} `+reserved, `runner_router_pool_free_slots{pool="borrowed-ci"} `+free)
}

func TestMovedJobsHoldTheirSlotsUntilListed(t *testing.T) {
	r, f, tick := reserveRouter(t, nil)
	tick(0)
	if got := len(f.postLog()); got != 2 {
		t.Fatalf("want the run cancelled and re-run, posts %v", f.postLog())
	}
	tick(10)
	reserved(t, r, "attempt 1's jobs are still listed: nothing of the re-run shows", "5", "1")
	f.show(2)
	tick(20)
	reserved(t, r, "2 of 5 listed: counted once each", "3", "1")
	if pick(r) == "borrowed-ci" {
		t.Fatal("1 free slot of 6 must not attract new runs (MIN_FREE 2)")
	}
	f.show(5)
	tick(30)
	reserved(t, r, "all listed", "0", "1")
	f.show(0) // done already
	tick(40)
	reserved(t, r, "a reservation that ended stays ended", "0", "6")
}

func TestReservationEndsAfterAMinute(t *testing.T) {
	r, f, tick := reserveRouter(t, func(c *Config) { c.Decide.StallAfter = 30 * time.Second })
	tick(0)
	f.show(0)
	for _, sec := range []int{10, 45, 59} {
		tick(sec)
		reserved(t, r, "never listed", "5", "1")
		wantMetrics(t, metricsBody(r), `runner_router_pool_stalled{pool="borrowed-ci"} 0`, `runner_router_pool_queued_jobs{pool="borrowed-ci"} 0`)
	}
	tick(61)
	reserved(t, r, "a minute later", "0", "6")
}

func TestFailedReRunReservesNothing(t *testing.T) {
	r, f, tick := reserveRouter(t, nil)
	f.rerunFails = 1
	tick(0)
	if len(r.rr.reserved) != 0 {
		t.Fatalf("the re-run failed: want no reservation, got %v", r.rr.reserved)
	}
	f.show(0)
	tick(10) // retried, and it works
	tick(20)
	reserved(t, r, "after the retry", "5", "1")
}

// A refused run re-run on the pool picked instead holds its slots too, already for the runs moved
// in the same poll.
func TestRefusedReRunHoldsItsSlots(t *testing.T) {
	f := stuckOrg(t0)
	f.value = `"ubuntu-latest"`
	refused := &Run{ID: 201, Status: "failure", Event: "pull_request", RunAttempt: 1, CreatedAt: at(-10)}
	for range 5 {
		refused.Jobs = append(refused.Jobs, refusedJob(t0, "ubuntu-latest"))
	}
	refused.Jobs = append(refused.Jobs, Job{Status: "completed", Conclusion: "skipped", Labels: []string{"ubuntu-latest"}})
	f.full["core"] = append(f.full["core"], refused) // run 101 waits on onprem-ci with 2 jobs
	r, done := rerouteRouter(t, f, func(c *Config) { c.Pools[0].Capacity = 6 })
	defer done()
	clock := &fakeClock{now: t0}
	r.now = clock.Now
	r.Tick(context.Background())
	if got := f.postLog(); len(got) != 1 || got[0] != "rerun 201" {
		t.Fatalf("5 of 6 slots are spoken for: run 101 (2 jobs) must wait, posts %v", got)
	}
	clock.Set(at(10))
	r.Tick(context.Background())
	reserved(t, r, "the 5 refused jobs, not the skipped one", "5", "1")
}

// A listener knows its jobs at once: GitHub's lagging list must not add them a second time.
func TestListenerPoolNeedsNoReservation(t *testing.T) {
	assigned := 0
	lsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "gha_assigned_jobs %d\ngha_running_jobs %d\ngha_max_runners 6\n", assigned, assigned)
	}))
	defer lsrv.Close()
	r, f, tick := reserveRouter(t, func(c *Config) {
		c.Pools[0].Source, c.Pools[0].ListenerMetricsURL = sourceListener, lsrv.URL
	})
	tick(0)
	if len(f.postLog()) != 2 {
		t.Fatalf("want the run moved, posts %v", f.postLog())
	}
	assigned = 5
	f.show(0)
	tick(10)
	reserved(t, r, "the listener shows all 5", "0", "1")
}
