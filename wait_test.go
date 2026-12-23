package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// waitRouter: one active run in core, the clock at t0, and tick(sec, jobs...) to poll it.
func waitRouter(t *testing.T) (*Router, *fakeGitHub, func(sec int, jobs ...Job)) {
	t.Helper()
	run := &Run{ID: 1, Status: "in_progress", Event: "push", RunAttempt: 1, CreatedAt: t0}
	f := &fakeGitHub{value: `"borrowed-ci"`, repos: []string{"core"}, full: map[string][]*Run{"core": {run}}}
	r, done := rerouteRouter(t, f, func(c *Config) { c.Reroute.Enabled = false })
	t.Cleanup(done)
	clock := &fakeClock{now: t0}
	r.now = clock.Now
	return r, f, func(sec int, jobs ...Job) {
		t.Helper()
		clock.Set(at(sec))
		f.mu.Lock()
		run.Jobs = jobs
		f.mu.Unlock()
		r.Tick(context.Background())
	}
}

// ranJob was created and started at the given seconds, on a runner.
func ranJob(id int64, status string, created, started int, labels ...string) Job {
	return Job{ID: id, Status: status, Labels: labels, CreatedAt: at(created), StartedAt: at(started), RunnerID: 7, RunnerName: "r7"}
}

func TestJobWaitCountedOnce(t *testing.T) {
	r, _, tick := waitRouter(t)
	queued := Job{ID: 1, Status: "queued", Labels: []string{"onprem-ci"}, CreatedAt: at(5), StartedAt: at(5)}
	tick(10, queued)
	wantMetrics(t, metricsBody(r), `runner_router_job_wait_seconds_count{pool="onprem-ci"} 0`)
	tick(30, ranJob(1, "in_progress", 5, 17, "onprem-ci"))
	tick(45, ranJob(1, "in_progress", 5, 17, "onprem-ci"))
	// Job 1 done; job 2 started and finished between two polls, after 400 s, while the run goes on.
	tick(600, ranJob(1, "completed", 5, 17, "onprem-ci"), ranJob(2, "completed", 50, 450, "self-hosted", "onprem-ci"))
	body := metricsBody(r)
	wantMetrics(t, body, "# TYPE runner_router_job_wait_seconds histogram",
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="5"} 0`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="10"} 0`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="15"} 1`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="30"} 1`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="60"} 1`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="120"} 1`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="300"} 1`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="600"} 2`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="1800"} 2`,
		`runner_router_job_wait_seconds_bucket{pool="onprem-ci",le="+Inf"} 2`,
		`runner_router_job_wait_seconds_sum{pool="onprem-ci"} 412`,
		`runner_router_job_wait_seconds_count{pool="onprem-ci"} 2`,
		`runner_router_job_wait_seconds_count{pool="ubuntu-latest"} 0`)
}

func TestJobWaitLeavesOut(t *testing.T) {
	r, _, tick := waitRouter(t)
	tick(0)
	skipped := Job{ID: 1, Status: "completed", Conclusion: "skipped", Labels: []string{"onprem-ci"}, CreatedAt: at(10), StartedAt: at(20)}
	tick(60, skipped,
		ranJob(2, "in_progress", 10, 20, "self-hosted", "gpu"), // no steered pool
		ranJob(3, "completed", 30, 20, "onprem-ci"),            // copied from the attempt before
		ranJob(4, "in_progress", -60, -10, "onprem-ci"))        // started before the router
	for _, p := range r.cfg.Pools {
		wantMetrics(t, metricsBody(r), `runner_router_job_wait_seconds_count{pool="`+p.Name+`"} 0`)
	}
}

// GitHub's run lists lag: a run missing from one read is not counted again when it is back. Once
// it is gone for good, its jobs are forgotten.
func TestJobWaitMemory(t *testing.T) {
	r, f, tick := waitRouter(t)
	job := ranJob(1, "in_progress", 5, 17, "onprem-ci")
	tick(0)
	tick(30, job)
	run := f.full["core"][0]
	f.full["core"] = nil
	tick(45, job)
	f.full["core"] = []*Run{run}
	tick(60, job)
	wantMetrics(t, metricsBody(r), `runner_router_job_wait_seconds_count{pool="onprem-ci"} 1`)
	f.full["core"] = nil
	tick(60 + 601)
	if len(r.waited) != 0 {
		t.Fatalf("the run is long gone: want its jobs forgotten, still have %v", r.waited)
	}
	if n := strings.Count(metricsBody(r), "# TYPE runner_router_job_wait_seconds "); n != 1 {
		t.Fatalf("want one TYPE line, got %d", n)
	}
}

// A run waiting for an environment's approval is in neither list, for hours maybe. Back again, its
// earlier jobs are old news.
func TestJobWaitAfterAnApproval(t *testing.T) {
	r, f, tick := waitRouter(t)
	build := ranJob(1, "completed", 5, 17, "onprem-ci")
	tick(0)
	tick(30, build)
	f.full["core"][0].Status = "waiting"
	for sec := 60; sec <= 3600; sec += 60 {
		tick(sec, build)
	}
	f.full["core"][0].Status = "in_progress"
	tick(3660, build, ranJob(2, "in_progress", 3640, 3650, "onprem-ci"))
	wantMetrics(t, metricsBody(r), `runner_router_job_wait_seconds_count{pool="onprem-ci"} 2`)
}

// An outage of GitHub's API longer than the memory is no end of the run.
func TestJobWaitSurvivesAnOutage(t *testing.T) {
	r, _, tick := waitRouter(t)
	job := ranJob(1, "in_progress", 5, 17, "onprem-ci")
	tick(0)
	tick(30, job)
	r.gh.pausedUntil = time.Now().Add(time.Hour)
	for sec := 60; sec <= 1200; sec += 60 {
		tick(sec, job)
	}
	r.gh.pausedUntil = time.Time{}
	tick(1260, job)
	wantMetrics(t, metricsBody(r), `runner_router_job_wait_seconds_count{pool="onprem-ci"} 1`)
}
