package main

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
)

// RerouteConfig governs moving a run that waits on a full self-hosted pool to the
// picked pool, by cancelling it and re-running it as attempt 2 (GitHub reads `vars` again for
// a re-run attempt).
type RerouteConfig struct {
	// Enabled is the kill switch (REROUTE); off by default.
	Enabled bool
	// Events are the run events that may be re-routed (REROUTE_EVENTS). Runs on the default
	// branch can deploy, and a re-run goes to the back of its concurrency group: `push` stays
	// out unless asked for.
	Events []string
	// After is how long a run must have existed before it is moved (REROUTE_AFTER).
	After time.Duration
	// PerPoll caps the runs moved per poll (REROUTE_PER_POLL).
	PerPoll int
	// CancelWait bounds the wait for a cancel to complete before the re-run; CancelPoll is the
	// interval of that wait's GETs.
	CancelWait time.Duration
	CancelPoll time.Duration
	// RerunTries is how often a re-run is tried, across polls, before it is given up (logged
	// as an error and counted).
	RerunTries int
}

func (c RerouteConfig) eventAllowed(event string) bool {
	return slices.Contains(c.Events, event)
}

// Move is one run the router re-routes: cancel, then re-run on the pool To.
type Move struct {
	Run      Run
	From, To int
}

// skipReason says why a run is not a re-route candidate away from a full pool, or "" when it is
// one. pool is the self-hosted pool all its jobs target.
func skipReason(cfg RerouteConfig, now time.Time, r Run, labels [][]string, hosted int) (string, int) {
	switch {
	case r.RunAttempt != 1:
		return "not attempt 1", -1
	case !cfg.eventAllowed(r.Event):
		return "event " + r.Event + " not in REROUTE_EVENTS", -1
	case r.Status != "queued":
		return "run is " + r.Status, -1
	case len(r.Jobs) == 0:
		return "no jobs yet", -1
	case now.Sub(r.Started()) < cfg.After:
		return "younger than REROUTE_AFTER", -1
	}
	pool := -1
	for _, j := range r.Jobs {
		// Strictly queued: a job in progress, completed or waiting for an environment, or one
		// with a runner, means the run has started, and a cancel would throw work or an
		// approval away.
		if j.Started() {
			return "a job has started (" + j.Status + ")", -1
		}
		p := PoolOfJob(j.Labels, labels, hosted)
		if p < 0 || p == hosted {
			return "a job targets no self-hosted pool the router steers", -1
		}
		if pool >= 0 && p != pool {
			return "jobs target several pools", -1
		}
		pool = p
	}
	return "", pool
}

// stillWaiting says why a freshly read run must not be cancelled, or "" while it still only
// waits for a runner: status queued, attempt 1, and every job queued with no runner and no start.
func stillWaiting(r Run) string {
	switch {
	case r.Status != "queued":
		return "run is " + r.Status
	case r.RunAttempt != 1:
		return "run is attempt " + strconv.Itoa(r.RunAttempt)
	case len(r.Jobs) == 0:
		return "no jobs"
	}
	for _, j := range r.Jobs {
		if j.Started() {
			return "job " + strconv.FormatInt(j.ID, 10) + " has started (" + j.Status + ")"
		}
	}
	return ""
}

// PlanReroutes picks the runs to move to the target pool this poll: attempt 1, an allowed event,
// every job still queued and targeting one self-hosted pool that has no free slot, waiting at
// least After, while the target has free slots for all of the run's jobs. Oldest first, at most
// PerPoll; the target's free slots are spent as runs are scheduled. skip excludes runs already
// handled. Pure: no I/O.
func PlanReroutes(cfg RerouteConfig, now time.Time, runs []Run, labels [][]string, hosted int,
	loads []*Load, target int, targetEligible bool, skip func(Run) bool) []Move {
	if target < 0 || target >= len(loads) || loads[target] == nil || !targetEligible || cfg.PerPoll <= 0 {
		return nil
	}
	free := loads[target].Free()
	type cand struct {
		run  Run
		pool int
	}
	var cands []cand
	for _, r := range runs {
		if skip != nil && skip(r) {
			continue
		}
		why, p := skipReason(cfg, now, r, labels, hosted)
		if why != "" || p == target || p >= len(loads) || loads[p] == nil || loads[p].Free() > 0 {
			continue
		}
		cands = append(cands, cand{r, p})
	}
	slices.SortStableFunc(cands, func(a, b cand) int {
		if c := a.run.Started().Compare(b.run.Started()); c != 0 {
			return c
		}
		return cmp.Compare(a.run.ID, b.run.ID)
	})
	var moves []Move
	for _, c := range cands {
		if len(moves) >= cfg.PerPoll {
			break
		}
		if n := len(c.run.Jobs); free >= n {
			free -= n
			moves = append(moves, Move{Run: c.run, From: c.pool, To: target})
		}
	}
	return moves
}

// pendingRerun is a run the router cancelled and has not re-run yet.
type pendingRerun struct {
	run     Run
	to      string
	jobs    int // jobs that will need a slot at once
	tries   int
	refused bool // GitHub refused the run on the GitHub-hosted pool: no cancel was needed
}

// reserveFor is how long a re-run's jobs hold their slots when GitHub never lists them: its lists
// lag, or the run is already done.
const reserveFor = 60 * time.Second

// reservation is the slots a re-run's jobs take on a pool until GitHub lists them there.
type reservation struct {
	pool, jobs int
	attempt    int // the new attempt: jobs of the one before don't count
	until      time.Time
}

// rerouteState is what the router remembers about re-routes, in memory only: a restart forgets
// pending re-runs (they are logged at shutdown) and decided runs (they are attempt 2 by then).
type rerouteState struct {
	decided     map[int64]bool // never decided twice, whatever happened next
	pending     map[int64]*pendingRerun
	reserved    map[int64]reservation // by run
	nDecided    int
	nCancelled  int
	nRerunOK    int
	nRerunError int
	nSkipped    int // the race guard found the run started
}

func newRerouteState() rerouteState {
	return rerouteState{decided: map[int64]bool{}, pending: map[int64]*pendingRerun{}, reserved: map[int64]reservation{}}
}

func runAttrs(r Run) []any {
	return []any{"repo", r.Repo, "run", r.ID, "event", r.Event, "branch", r.HeadBranch, "jobs", len(r.Jobs),
		"waiting", time.Since(r.Started()).Round(time.Second).String()}
}

// reroute runs after the variable holds the target pool's value: re-runs still pending from
// earlier polls first, then this poll's moves. ctx is the tick's context; the cancel/re-run
// pair itself runs on a context that SIGTERM does not cut, so a run is not left cancelled
// halfway.
func (r *Router) reroute(ctx context.Context, now time.Time, runs []Run, loads []*Load, target int) {
	cfg := r.cfg.Reroute
	act, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.CancelWait+20*time.Second)
	defer cancel()

	r.mu.Lock()
	if runs != nil {
		// Forget decided runs that are no longer active: they finished, or were re-run as
		// attempt 2, and can never qualify again. Keeps the memory bounded.
		active := map[int64]bool{}
		for _, run := range runs {
			active[run.ID] = true
		}
		for id := range r.rr.decided {
			if !active[id] && r.rr.pending[id] == nil {
				delete(r.rr.decided, id)
			}
		}
	}
	var retry []*pendingRerun
	for _, p := range r.rr.pending {
		retry = append(retry, p)
	}
	eligible := r.decider.Eligible(target)
	targetRefused := r.decider.Refused(target) // a refused fail-safe pool still takes new runs
	r.mu.Unlock()
	slices.SortFunc(retry, func(a, b *pendingRerun) int { return cmp.Compare(a.run.ID, b.run.ID) })
	spent := 0
	for _, p := range retry {
		if !(p.refused && targetRefused) && !r.waitsForVariable(ctx, p.run, target) && r.rerun(act, p, target) {
			spent += p.jobs
		}
	}
	if spent > 0 && loads[target] != nil {
		l := *loads[target]
		l.Assigned += spent
		loads = slices.Clone(loads)
		loads[target] = &l
	}

	moves := PlanReroutes(cfg, now, runs, r.labels, r.hosted, loads, target, eligible, func(run Run) bool {
		r.mu.Lock()
		decided := r.rr.decided[run.ID]
		r.mu.Unlock()
		return decided || r.waitsForVariable(ctx, run, target)
	})
	if len(moves) == 0 {
		return
	}
	var cancelled []*pendingRerun
	for _, m := range moves {
		from, to := r.cfg.Pools[m.From].Name, r.cfg.Pools[m.To].Name
		attrs := append(runAttrs(m.Run), "from", from, "to", to, "dry_run", r.cfg.DryRun)
		r.mu.Lock()
		r.rr.decided[m.Run.ID] = true
		r.rr.nDecided++
		r.mu.Unlock()
		if r.cfg.DryRun {
			r.log.Info("dry run: would re-route run (cancel, then re-run)", attrs...)
			continue
		}
		// Race guard: the decision rests on this poll's (possibly ETag-cached) reads. Re-read
		// the run and its jobs fresh and cancel only if it still waits for a runner.
		fresh, err := r.gh.FreshRun(act, m.Run.Repo, m.Run.ID)
		if err != nil {
			r.fail("reroute", err)
			r.log.Warn("reroute skipped: could not re-read the run before cancelling", append(attrs, "err", err.Error())...)
			continue
		}
		if why := stillWaiting(fresh); why != "" {
			r.mu.Lock()
			r.rr.nSkipped++
			r.mu.Unlock()
			r.log.Info("reroute skipped: run started", append(attrs, "why", why)...)
			continue
		}
		if err := r.gh.CancelRun(act, m.Run.Repo, m.Run.ID); err != nil {
			// Not cancelled: the run keeps its place; it is never decided again.
			r.fail("reroute", err)
			r.log.Error("re-route: cancel failed, run left as it was", append(attrs, "err", err.Error())...)
			continue
		}
		p := &pendingRerun{run: m.Run, to: to, jobs: len(fresh.Jobs)}
		r.mu.Lock()
		r.rr.nCancelled++
		r.rr.pending[m.Run.ID] = p
		r.mu.Unlock()
		r.log.Warn("re-route: run cancelled, re-run follows", attrs...)
		cancelled = append(cancelled, p)
	}
	if len(cancelled) == 0 {
		return
	}
	r.waitCancelled(ctx, act, cancelled)
	for _, p := range cancelled {
		r.rerun(act, p, target)
	}
}

// addReservations adds to the load of pools measured on GitHub the re-run jobs GitHub doesn't list yet, and drops the
// reservations whose jobs are all listed or that ran out.
func (r *Router) addReservations(now time.Time, runs []Run, loads []*Load) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, res := range r.rr.reserved {
		if !now.Before(res.until) {
			delete(r.rr.reserved, id)
			continue
		}
		if runs == nil {
			continue // a failed read shows neither
		}
		listed := 0
		for _, run := range runs {
			for _, j := range run.Jobs {
				if run.ID == id && j.RunAttempt >= res.attempt {
					listed++
				}
			}
		}
		if listed >= res.jobs {
			delete(r.rr.reserved, id)
		} else if l := loads[res.pool]; l != nil && r.cfg.Pools[res.pool].Source == sourceGitHub { // a listener doesn't lag
			l.Reserved += res.jobs - listed
			l.Assigned += res.jobs - listed
		}
	}
}

// waitCancelled polls the cancelled runs until each is completed, CancelWait passes, or the tick
// ends (SIGTERM). Whatever has not completed is still re-run: a failed re-run is retried.
func (r *Router) waitCancelled(tick, act context.Context, ps []*pendingRerun) {
	cfg := r.cfg.Reroute
	deadline := time.Now().Add(cfg.CancelWait)
	open := map[int64]*pendingRerun{}
	for _, p := range ps {
		open[p.run.ID] = p
	}
	for len(open) > 0 {
		for id, p := range open {
			st, err := r.gh.RunStatus(act, p.run.Repo, id)
			if err != nil {
				r.fail("reroute", err)
				continue
			}
			if st == "completed" {
				delete(open, id)
			}
		}
		if len(open) == 0 || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-tick.Done():
			return
		case <-time.After(cfg.CancelPoll):
		}
	}
	for id := range open {
		r.log.Warn("re-route: cancel not completed in time, re-running anyway", "run", id, "waited", cfg.CancelWait.String())
	}
}

// waitsForVariable: in repository scope a re-run reads its own repository's variable, so it
// waits until that holds the target pool's value.
func (r *Router) waitsForVariable(ctx context.Context, run Run, target int) bool {
	if r.cfg.Scope != scopeRepository {
		return false
	}
	vars, err := r.gh.repoVariables(ctx, run.Repo)
	return err != nil || vars[strings.ToUpper(r.cfg.Variable)] != r.cfg.Pools[target].Value
}

// rerun tries one re-run of a cancelled run on the target pool, reserves its slots there, and
// reports whether it worked. After RerunTries failures it gives up loudly: the run stays cancelled
// and someone must re-run it by hand.
func (r *Router) rerun(ctx context.Context, p *pendingRerun, target int) bool {
	attrs := append(runAttrs(p.run), "to", p.to)
	err := r.gh.RerunRun(ctx, p.run.Repo, p.run.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.rr.pending, p.run.ID)
		r.rr.nRerunOK++
		r.rr.reserved[p.run.ID] = reservation{pool: target, jobs: p.jobs, attempt: p.run.RunAttempt + 1, until: r.now().Add(reserveFor)}
		r.log.Info("re-route: run re-run", attrs...)
		return true
	}
	p.tries++
	r.errorsByOp["reroute"]++
	attrs = append(attrs, "try", p.tries, "err", err.Error())
	if p.tries >= r.cfg.Reroute.RerunTries {
		delete(r.rr.pending, p.run.ID)
		r.rr.nRerunError++
		r.log.Error("re-route: re-run failed for good, the run stays cancelled: re-run it by hand", attrs...)
		return false
	}
	r.log.Warn("re-route: RE-RUN FAILED, the run is cancelled; retrying next poll", attrs...)
	return false
}

// pendingIDs lists cancelled runs not re-run yet, for the shutdown log.
func (r *Router) pendingIDs() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for _, p := range r.rr.pending {
		ids = append(ids, p.run.Repo+"#"+strconv.FormatInt(p.run.ID, 10))
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}
