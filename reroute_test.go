package main

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The chain's labels: borrowed-ci, onprem-ci, ubuntu-latest (GitHub-hosted, index 2).
var chainLabels = [][]string{{"borrowed-ci"}, {"onprem-ci"}, {"ubuntu-latest"}}

var rrCfg = RerouteConfig{Enabled: true, Events: []string{"pull_request"}, After: time.Minute, PerPoll: 3,
	CancelWait: time.Second, CancelPoll: 10 * time.Millisecond, RerunTries: 3}

func queuedJobs(n int, labels ...string) []Job {
	js := make([]Job, n)
	for i := range js {
		js[i] = Job{ID: int64(i + 1), Status: "queued", Labels: labels}
	}
	return js
}

// prRun is a pull-request run, attempt 1, created age ago, with its jobs.
func prRun(id int64, age time.Duration, now time.Time, jobs []Job) Run {
	return Run{Repo: "core", ID: id, Status: "queued", Event: "pull_request", RunAttempt: 1, HeadBranch: "feat/x",
		CreatedAt: now.Add(-age), RunStartedAt: now.Add(-age), Jobs: jobs}
}

// onprem-ci full (6 of 6 running plus whatever queues), borrowed-ci with free slots.
func rrLoads(borrowedActive, onpremActive int) []*Load {
	return []*Load{load(borrowedActive, 10), load(onpremActive, 6), load(0, 20)}
}

func plan(runs []Run, loads []*Load, target int) []Move {
	return PlanReroutes(rrCfg, t0, runs, chainLabels, 2, loads, target, true, nil)
}

func ids(ms []Move) string {
	var s []string
	for _, m := range ms {
		s = append(s, strconv.FormatInt(m.Run.ID, 10))
	}
	return strings.Join(s, ",")
}

// a pull-request run, attempt 1, all jobs queued for 60 s on a full onprem-ci, borrowed-ci
// with room for all of them, is moved.
func TestPlanMovesStuckPullRequestRun(t *testing.T) {
	run := prRun(1, 90*time.Second, t0, queuedJobs(2, "onprem-ci"))
	ms := plan([]Run{run}, rrLoads(3, 8), borrowed)
	if len(ms) != 1 || ms[0].From != onprem || ms[0].To != borrowed {
		t.Fatalf("want run 1 moved onprem-ci -> borrowed-ci, got %+v", ms)
	}
	// `[self-hosted, onprem-ci]` targets onprem-ci too (the same rule as load counting).
	run.Jobs = queuedJobs(2, "self-hosted", "onprem-ci")
	if ms := plan([]Run{run}, rrLoads(3, 8), borrowed); len(ms) != 1 {
		t.Fatalf("self-hosted + onprem-ci jobs: want a move, got %+v", ms)
	}
}

// A started run is never moved, and the other refusals.
func TestPlanSkips(t *testing.T) {
	ok := func() Run { return prRun(1, 90*time.Second, t0, queuedJobs(2, "onprem-ci")) }
	cases := map[string]struct {
		run    func() Run
		loads  []*Load
		target int
	}{
		"attempt 2": {func() Run { r := ok(); r.RunAttempt = 2; return r }, rrLoads(0, 8), borrowed},
		"push to the default branch": {func() Run {
			r := ok()
			r.Event, r.HeadBranch = "push", "main"
			return r
		}, rrLoads(0, 8), borrowed},
		"one job in progress":   {func() Run { r := ok(); r.Jobs[1].Status = "in_progress"; return r }, rrLoads(0, 8), borrowed},
		"one job completed":     {func() Run { r := ok(); r.Jobs[1].Status = "completed"; return r }, rrLoads(0, 8), borrowed},
		"a job waiting":         {func() Run { r := ok(); r.Jobs[0].Status = "waiting"; return r }, rrLoads(0, 8), borrowed},
		"a job started":         {func() Run { r := ok(); r.Jobs[0].StartedAt = t0; return r }, rrLoads(0, 8), borrowed},
		"a job has a runner":    {func() Run { r := ok(); r.Jobs[0].RunnerName = "onprem-ci-abc"; return r }, rrLoads(0, 8), borrowed},
		"a job has a runner id": {func() Run { r := ok(); r.Jobs[0].RunnerID = 7; return r }, rrLoads(0, 8), borrowed},
		"run not queued":        {func() Run { r := ok(); r.Status = "in_progress"; return r }, rrLoads(0, 8), borrowed},
		"no jobs":               {func() Run { r := ok(); r.Jobs = nil; return r }, rrLoads(0, 8), borrowed},
		"P has free slots":      {ok, rrLoads(0, 5), borrowed},
		"T lacks free slots":    {func() Run { r := ok(); r.Jobs = queuedJobs(4, "onprem-ci"); return r }, rrLoads(7, 10), borrowed},
		"younger than REROUTE_AFTER": {func() Run {
			r := ok()
			r.CreatedAt, r.RunStartedAt = t0.Add(-59*time.Second), t0.Add(-59*time.Second)
			return r
		}, rrLoads(0, 8), borrowed},
		"target is P":         {ok, rrLoads(10, 8), onprem},
		"jobs on two pools":   {func() Run { r := ok(); r.Jobs[1].Labels = []string{"borrowed-ci"}; return r }, rrLoads(0, 8), gh},
		"GitHub-hosted jobs":  {func() Run { r := ok(); r.Jobs = queuedJobs(2, "ubuntu-latest"); return r }, rrLoads(0, 0), borrowed},
		"unmanaged label":     {func() Run { r := ok(); r.Jobs = queuedJobs(2, "self-hosted", "mikrus"); return r }, rrLoads(0, 0), borrowed},
		"target without data": {ok, []*Load{nil, load(8, 6), load(0, 20)}, borrowed},
		"P without data":      {ok, []*Load{load(0, 10), nil, load(0, 20)}, borrowed},
	}
	for name, c := range cases {
		if ms := plan([]Run{c.run()}, c.loads, c.target); len(ms) != 0 {
			t.Errorf("%s: must not be re-routed, got %+v", name, ms)
		}
	}
	// An ineligible target (past its end, stalled, out of budget) takes no runs either.
	if ms := PlanReroutes(rrCfg, t0, []Run{ok()}, chainLabels, 2, rrLoads(0, 8), borrowed, false, nil); len(ms) != 0 {
		t.Errorf("ineligible target: got %+v", ms)
	}
	// Runs already handled are skipped.
	if ms := PlanReroutes(rrCfg, t0, []Run{ok()}, chainLabels, 2, rrLoads(0, 8), borrowed, true, func(Run) bool { return true }); len(ms) != 0 {
		t.Errorf("handled run: got %+v", ms)
	}
	// Push is re-routed only when the allowlist names it.
	cfg := rrCfg
	cfg.Events = []string{"pull_request", "push"}
	r := ok()
	r.Event = "push"
	if ms := PlanReroutes(cfg, t0, []Run{r}, chainLabels, 2, rrLoads(0, 8), borrowed, true, nil); len(ms) != 1 {
		t.Errorf("push in REROUTE_EVENTS: want a move, got %+v", ms)
	}
}

// GitHub fills started_at of a queued job with its creation time: that is not a start.
func TestPlanQueuedJobWithStartedAtEqualCreated(t *testing.T) {
	run := prRun(1, 90*time.Second, t0, queuedJobs(2, "onprem-ci"))
	for i := range run.Jobs {
		run.Jobs[i].CreatedAt, run.Jobs[i].StartedAt = t0.Add(-90*time.Second), t0.Add(-90*time.Second)
	}
	if ms := plan([]Run{run}, rrLoads(0, 8), borrowed); len(ms) != 1 {
		t.Fatalf("queued jobs with started_at == created_at are still waiting, got %+v", ms)
	}
}

// Oldest first, at most REROUTE_PER_POLL, and the target's free slots are spent as runs are
// scheduled.
func TestPlanOrderCapAndCapacity(t *testing.T) {
	var runs []Run
	for i := int64(1); i <= 5; i++ {
		runs = append(runs, prRun(i, time.Duration(60+10*i)*time.Second, t0, queuedJobs(1, "onprem-ci")))
	}
	if got := ids(plan(runs, rrLoads(0, 10), borrowed)); got != "5,4,3" {
		t.Fatalf("want the three oldest runs (5,4,3), got %s", got)
	}
	// borrowed-ci with 5 free: a 4-job run fits, the next 4-job run does not, a 1-job run does.
	big := []Run{
		prRun(1, 300*time.Second, t0, queuedJobs(4, "onprem-ci")),
		prRun(2, 200*time.Second, t0, queuedJobs(4, "onprem-ci")),
		prRun(3, 100*time.Second, t0, queuedJobs(1, "onprem-ci")),
	}
	if got := ids(plan(big, rrLoads(5, 15), borrowed)); got != "1,3" {
		t.Fatalf("want runs 1 and 3 (5 free slots), got %s", got)
	}
}

// --- the flow against a fake GitHub ---

func rerouteRouter(t *testing.T, f *fakeGitHub, mutate func(*Config)) (*Router, func()) {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	cfg := testRouterConfig(t, `[
		{"name":"borrowed-ci","value":"\"borrowed-ci\"","capacity":10,"until":"2999-01-01"},
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true,"dailyBudget":"4h"}]`, "onprem-ci")
	cfg.Reroute.Enabled = true
	if mutate != nil {
		mutate(&cfg)
	}
	gh := &GitHub{API: srv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: srv.Client()}
	return NewRouter(cfg, gh, srv.Client(), quietLog()), srv.Close
}

// onprem-ci busy with 6 running jobs; a pull-request run with 2 queued onprem-ci jobs waiting 90 s;
// a push run on main in the same state; borrowed-ci empty.
func stuckOrg(now time.Time) *fakeGitHub {
	busy := make([]Job, 6)
	for i := range busy {
		busy[i] = Job{ID: int64(900 + i), Status: "in_progress", Labels: []string{"onprem-ci"}, StartedAt: now.Add(-5 * time.Minute)}
	}
	pr := prRun(101, 90*time.Second, now, queuedJobs(2, "onprem-ci"))
	push := prRun(102, 120*time.Second, now, queuedJobs(1, "onprem-ci"))
	push.Event, push.HeadBranch = "push", "main"
	running := Run{ID: 100, Status: "in_progress", Event: "pull_request", RunAttempt: 1, CreatedAt: now.Add(-6 * time.Minute), Jobs: busy}
	return &fakeGitHub{value: `"onprem-ci"`, repos: []string{"core"},
		full: map[string][]*Run{"core": {&running, &pr, &push}}}
}

func (f *fakeGitHub) postLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posts...)
}

func metricsBody(r *Router) string {
	rec := httptest.NewRecorder()
	r.metrics(rec, nil)
	return rec.Body.String()
}

func wantMetrics(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w+"\n") {
			t.Fatalf("metrics lack %q:\n%s", w, body)
		}
	}
}

// End to end: the variable is set to borrowed-ci first, then the run is cancelled, its
// cancel seen completed, and re-run (attempt 2 reads borrowed-ci). The push run is left alone.
func TestRerouteMovesStuckRun(t *testing.T) {
	f := stuckOrg(time.Now())
	f.cancelPolls = 2
	r, done := rerouteRouter(t, f, nil)
	defer done()
	r.Tick(context.Background())
	if got := strings.Join(f.postLog(), ","); got != "cancel 101,rerun 101" {
		t.Fatalf("want cancel then re-run of run 101 only, got %s", got)
	}
	if v := f.rerunValue[101]; v != `"borrowed-ci"` {
		t.Fatalf("the variable must hold borrowed-ci before the re-run, it held %s", v)
	}
	if f.statusGets[101] < 3 {
		t.Fatalf("the re-run must wait for the cancel to complete, status read %d times", f.statusGets[101])
	}
	wantMetrics(t, metricsBody(r),
		`runner_router_reroute_decided_total 1`, `runner_router_reroute_cancelled_total 1`,
		`runner_router_reroute_rerun_ok_total 1`, `runner_router_reroute_rerun_failed_total 0`,
		`runner_router_reroute_pending_reruns 0`, `runner_router_reroute_enabled 1`,
		`runner_router_pool_free_slots{pool="onprem-ci"} -3`, `runner_router_pool_free_slots{pool="borrowed-ci"} 10`)
	// Next poll: the run is attempt 2 now (and was decided): never touched again.
	r.Tick(context.Background())
	if got := f.postLog(); len(got) != 2 {
		t.Fatalf("a re-routed run must not move twice, posts %v", got)
	}
}

func TestRerouteDryRunPostsNothing(t *testing.T) {
	f := stuckOrg(time.Now())
	r, done := rerouteRouter(t, f, func(c *Config) { c.DryRun = true })
	defer done()
	r.Tick(context.Background())
	r.Tick(context.Background())
	if v, patches := f.state(); len(f.postLog()) != 0 || len(patches) != 0 || v != `"onprem-ci"` {
		t.Fatalf("dry run must write nothing, posts %v patches %v", f.postLog(), patches)
	}
	wantMetrics(t, metricsBody(r), `runner_router_reroute_decided_total 1`, `runner_router_reroute_cancelled_total 0`)
}

func TestRerouteOffPostsNothing(t *testing.T) {
	f := stuckOrg(time.Now())
	r, done := rerouteRouter(t, f, func(c *Config) { c.Reroute.Enabled = false })
	defer done()
	r.Tick(context.Background())
	if len(f.postLog()) != 0 {
		t.Fatalf("REROUTE=false must not cancel or re-run, posts %v", f.postLog())
	}
	if v, _ := f.state(); v != `"borrowed-ci"` {
		t.Fatalf("routing goes on without re-routing, variable %s", v)
	}
	if p := tokenPermissions(r.cfg); p["actions"] != "read" {
		t.Fatalf("REROUTE=false: the token must not ask for actions: write, got %v", p)
	}
	wantMetrics(t, metricsBody(r), `runner_router_reroute_enabled 0`, `runner_router_reroute_decided_total 0`)
}

// A failed re-run is retried on the next polls (never a second cancel), and after three
// failures given up and counted.
func TestRerouteRerunFailureRetriedThenCounted(t *testing.T) {
	f := stuckOrg(time.Now())
	f.rerunFails = 1
	r, done := rerouteRouter(t, f, nil)
	defer done()
	r.Tick(context.Background())
	wantMetrics(t, metricsBody(r), `runner_router_reroute_pending_reruns 1`, `runner_router_reroute_rerun_ok_total 0`)
	r.Tick(context.Background())
	if got := strings.Join(f.postLog(), ","); got != "cancel 101,rerun 101,rerun 101" {
		t.Fatalf("want one cancel and a retried re-run, got %s", got)
	}
	wantMetrics(t, metricsBody(r), `runner_router_reroute_pending_reruns 0`, `runner_router_reroute_rerun_ok_total 1`,
		`runner_router_reroute_rerun_failed_total 0`)

	f = stuckOrg(time.Now())
	f.rerunFails = 5
	r, done2 := rerouteRouter(t, f, nil)
	defer done2()
	for i := 0; i < 5; i++ {
		r.Tick(context.Background())
	}
	if got := strings.Join(f.postLog(), ","); got != "cancel 101,rerun 101,rerun 101,rerun 101" {
		t.Fatalf("want one cancel and three re-run tries, got %s", got)
	}
	wantMetrics(t, metricsBody(r), `runner_router_reroute_pending_reruns 0`, `runner_router_reroute_rerun_failed_total 1`,
		`runner_router_reroute_cancelled_total 1`, `runner_router_errors_total{op="reroute"} 3`)
}

// A cancel that does not complete within the wait is re-run anyway (and retried if GitHub
// refuses), so a tick never blocks for longer than CancelWait.
func TestRerouteCancelWaitIsBounded(t *testing.T) {
	f := stuckOrg(time.Now())
	f.cancelPolls = 1 << 30
	r, done := rerouteRouter(t, f, func(c *Config) { c.Reroute.CancelWait = 50 * time.Millisecond })
	defer done()
	start := time.Now()
	r.Tick(context.Background())
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the tick took %s", d)
	}
	if got := strings.Join(f.postLog(), ","); got != "cancel 101,rerun 101" {
		t.Fatalf("got %s", got)
	}
}

// At most REROUTE_PER_POLL runs per poll; the rest follow on later polls.
func TestReroutePerPollCap(t *testing.T) {
	now := time.Now()
	f := stuckOrg(now)
	for i := int64(0); i < 3; i++ {
		run := prRun(200+i, time.Duration(70+i)*time.Second, now, queuedJobs(1, "onprem-ci"))
		f.full["core"] = append(f.full["core"], &run)
	}
	r, done := rerouteRouter(t, f, func(c *Config) { c.Reroute.PerPoll = 2 })
	defer done()
	r.Tick(context.Background())
	if got := strings.Join(f.postLog(), ","); got != "cancel 101,cancel 202,rerun 101,rerun 202" {
		t.Fatalf("want the two oldest pull-request runs, got %s", got)
	}
	r.Tick(context.Background())
	if got := f.postLog(); len(got) != 8 {
		t.Fatalf("the next poll moves the next two, posts %v", got)
	}
}

// --- the race guard: a fresh re-read right before the cancel ---

func guardRouter(t *testing.T, hook func(*Run)) (*fakeGitHub, *Router, func()) {
	f := stuckOrg(time.Now())
	f.beforeGuard = map[int64]func(*Run){101: hook}
	r, done := rerouteRouter(t, f, nil)
	return f, r, done
}

func assertNoCancel(t *testing.T, f *fakeGitHub, r *Router) {
	t.Helper()
	if got := f.postLog(); len(got) != 0 {
		t.Fatalf("a run that started must never be cancelled, posts %v", got)
	}
	wantMetrics(t, metricsBody(r), `runner_router_reroute_skipped_started_total 1`, `runner_router_reroute_cancelled_total 0`,
		`runner_router_reroute_decided_total 1`)
	for _, inm := range f.runGetINM {
		if inm != "" {
			t.Fatalf("the guard's re-read must bypass the ETag cache, sent If-None-Match %q", inm)
		}
	}
	if len(f.runGetINM) != 2 {
		t.Fatalf("want the run and its jobs re-read once each, got %d GETs", len(f.runGetINM))
	}
}

// (1) A job goes in_progress between the poll and the cancel.
func TestGuardJobStartedBeforeCancel(t *testing.T) {
	f, r, done := guardRouter(t, func(run *Run) {
		run.Jobs[0].Status, run.Jobs[0].RunnerName, run.Jobs[0].RunnerID = "in_progress", "borrowed-ci-x", 3
	})
	defer done()
	r.Tick(context.Background())
	assertNoCancel(t, f, r)
}

// A runner assigned (job still reported queued) is a start too.
func TestGuardRunnerAssignedBeforeCancel(t *testing.T) {
	f, r, done := guardRouter(t, func(run *Run) { run.Jobs[1].RunnerName = "onprem-ci-runner-1" })
	defer done()
	r.Tick(context.Background())
	assertNoCancel(t, f, r)
}

// (2) The run's status changes to in_progress.
func TestGuardRunInProgressBeforeCancel(t *testing.T) {
	f, r, done := guardRouter(t, func(run *Run) { run.Status = "in_progress" })
	defer done()
	r.Tick(context.Background())
	assertNoCancel(t, f, r)
	// Never decided again on a later poll.
	r.Tick(context.Background())
	if got := f.postLog(); len(got) != 0 {
		t.Fatalf("posts %v", got)
	}
}

// (3) A needs chain: one job completed, the next queued on a full pool. Never cancelled, on any
// poll, even though the run itself reads queued.
func TestNeedsChainNeverCancelled(t *testing.T) {
	now := time.Now()
	f := stuckOrg(now)
	chainRun := prRun(103, 5*time.Minute, now, []Job{
		{ID: 1, Status: "completed", Labels: []string{"onprem-ci"}, CreatedAt: now.Add(-5 * time.Minute),
			StartedAt: now.Add(-4 * time.Minute), RunnerName: "onprem-ci-1", RunnerID: 1},
		{ID: 2, Status: "queued", Labels: []string{"onprem-ci"}, CreatedAt: now.Add(-2 * time.Minute), StartedAt: now.Add(-2 * time.Minute)},
	})
	f.full["core"] = []*Run{f.full["core"][0], &chainRun} // the busy run and the chain only
	r, done := rerouteRouter(t, f, nil)
	defer done()
	for i := 0; i < 3; i++ {
		r.Tick(context.Background())
	}
	if got := f.postLog(); len(got) != 0 {
		t.Fatalf("a run with a completed job must never be cancelled, posts %v", got)
	}
	wantMetrics(t, metricsBody(r), `runner_router_reroute_decided_total 0`)
	// And the guard refuses it on its own as well.
	if why := stillWaiting(chainRun); why == "" {
		t.Fatal("stillWaiting must refuse a run with a completed job")
	}
}

// The fresh re-read never answers from the ETag cache.
func TestFreshRunBypassesCache(t *testing.T) {
	f := stuckOrg(time.Now())
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	gh := &GitHub{API: srv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: srv.Client()}
	ctx := context.Background()
	if _, err := gh.ActiveRuns(ctx, []string{"core"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.full["core"][1].Jobs[0].Status = "in_progress"
	f.mu.Unlock()
	run, err := gh.FreshRun(ctx, "core", 101)
	if err != nil {
		t.Fatal(err)
	}
	if run.Jobs[0].Status != "in_progress" || run.RunAttempt != 1 || run.Event != "pull_request" {
		t.Fatalf("fresh read must see the change, got %+v", run)
	}
}
