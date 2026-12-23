package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// refusedWindow bounds the failed runs read for refusals: GitHub refuses a job seconds after its
// run is created, and an older refusal (last month's) must not take the pool out now.
const refusedWindow = 15 * time.Minute

// refusedSuffix makes the name of the variable that remembers a refusal across restarts, next to
// the steered one (RUNS_ON_REFUSED_UNTIL). It holds the refusal's RFC 3339 end, in the
// organization, or in repository scope in the repository whose job was refused. Deleting it
// clears the refusal.
const refusedSuffix = "_REFUSED_UNTIL"

// checkRefused takes the GitHub-hosted pool out until the next UTC month when GitHub refused one
// of its jobs (no minutes left, a billing problem), and with re-routing on queues the refused
// runs for a re-run on the pool picked instead.
func (r *Router) checkRefused(ctx context.Context, now time.Time, repos []string) {
	runs, err := r.gh.FailedRuns(ctx, repos, now.Add(-refusedWindow))
	if err != nil {
		r.fail("load", err)
		return
	}
	r.mu.Lock()
	r.passRuns += len(repos) + len(runs) // these reads count for READS_PER_MINUTE too
	for id, at := range r.refusedRuns {
		if now.Sub(at) > refusedWindow {
			delete(r.refusedRuns, id)
		}
	}
	r.mu.Unlock()
	refusedHere := func(j Job) bool { return j.Refused() && PoolOfJob(j.Labels, r.labels, r.hosted) == r.hosted }
	for _, run := range runs {
		i := slices.IndexFunc(run.Jobs, refusedHere)
		if i < 0 {
			continue
		}
		// Minutes reset on the 1st: a refusal from before the month turned is history.
		at := run.Jobs[i].CompletedAt.UTC()
		until := time.Date(at.Year(), at.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		if !now.Before(until) {
			continue
		}
		cfg := r.cfg.Reroute
		r.mu.Lock()
		// A job refused before someone cleared the refusal says nothing about now.
		newly := !r.decider.Refused(r.hosted) && at.After(r.refusalCleared)
		if newly {
			r.decider.Refuse(r.hosted, until)
			if r.cfg.Scope == scopeRepository {
				r.refusedIn = run.Repo
			}
		}
		_, seen := r.refusedRuns[run.ID]
		rerun := cfg.Enabled && run.RunAttempt == 1 && slices.Contains(cfg.Events, run.Event) && !seen
		if !seen {
			r.refusedRuns[run.ID] = now
		}
		if rerun {
			r.rr.nDecided++
			if !r.cfg.DryRun {
				jobs := 0
				for _, j := range run.Jobs {
					if refusedHere(j) {
						jobs++
					}
				}
				r.rr.pending[run.ID] = &pendingRerun{run: run, to: "the pool picked instead", jobs: jobs, refused: true}
			}
		}
		r.mu.Unlock()
		if newly {
			in, undo := "organization "+r.cfg.Org, "gh api -X DELETE "+r.gh.varPath(r.cfg.Variable + refusedSuffix)[1:]
			if r.cfg.Scope == scopeRepository {
				in, undo = "repository "+run.Repo, "gh api -X DELETE "+r.gh.repoVarsPath(run.Repo)[1:]+"/"+r.cfg.Variable+refusedSuffix
			}
			if r.cfg.DryRun {
				in, undo = "memory only (dry run)", "restart the router"
			}
			r.log.Warn("GitHub refuses jobs on the GitHub-hosted pool (no minutes left or a billing problem): skipped until the next UTC month, or until the variable that remembers it is deleted",
				append(runAttrs(run), "pool", r.cfg.Pools[r.hosted].Name, "until", until.Format(time.RFC3339),
					"variable", r.cfg.Variable+refusedSuffix, "stored_in", in, "clear", undo)...)
		}
		switch {
		case rerun && r.cfg.DryRun:
			r.log.Info("dry run: would re-run refused run", runAttrs(run)...)
		case rerun:
			r.log.Info("refused run: re-running it on the pool picked instead", runAttrs(run)...)
		}
	}
}

// orgRefusal reads the refusal stored in the organization, in readRefusals' form.
func (r *Router) orgRefusal(ctx context.Context) (map[string]string, error) {
	if r.hosted < 0 {
		return nil, nil
	}
	v, err := r.gh.Variable(ctx, r.cfg.Variable+refusedSuffix)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return map[string]string{"": v}, err
}

// refusalEnds parses a stored refusal; ok is false for none and for a value that isn't a time.
func refusalEnds(v string) (until time.Time, ok bool) {
	until, err := time.Parse(time.RFC3339, v)
	return until, err == nil
}

// readRefusals takes over the refusals just read from GitHub: the pool is out while one of them
// lasts. Where one was stored and none is left, someone deleted it: the pool may take runs again.
func (r *Router) readRefusals(now time.Time, refusals map[string]string) {
	if r.hosted < 0 {
		return
	}
	var until time.Time
	var in string
	for place, v := range refusals {
		t, ok := refusalEnds(v)
		if !ok {
			r.log.Warn("ignoring a refusal that is no RFC 3339 time: delete the variable", "variable", r.cfg.Variable+refusedSuffix, "repo", place, "value", v)
		}
		if t.After(until) {
			until, in = t, place
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	was, _ := refusalEnds(r.refusals[r.refusedIn])
	r.refusals = maps.Clone(refusals)
	if r.refusals == nil {
		r.refusals = map[string]string{}
	}
	switch {
	case now.Before(until):
		if !r.decider.RefusedUntil(r.hosted).Equal(until) {
			r.log.Info("GitHub-hosted pool skipped: a stored refusal", "variable", r.cfg.Variable+refusedSuffix, "repo", in, "until", until.Format(time.RFC3339))
		}
		r.decider.Refuse(r.hosted, until)
		r.refusedIn = in
	case now.Before(was):
		r.decider.Refuse(r.hosted, time.Time{})
		r.refusalCleared = now
		r.log.Info("refusal cleared: its variable was deleted, the GitHub-hosted pool may take runs again", "variable", r.cfg.Variable+refusedSuffix)
	}
}

// syncRefusal keeps the stored refusal right: re-read every VARIABLE_REFRESH (repository scope:
// syncRepos did), stored when the router just learned of it, deleted once it is over. What fails
// is tried again on the next poll.
func (r *Router) syncRefusal(ctx context.Context, now time.Time) {
	if r.hosted < 0 {
		return
	}
	if r.cfg.Scope != scopeRepository && now.Sub(r.refusalsAt) >= r.cfg.VariableRefresh {
		if refusals, err := r.orgRefusal(ctx); err != nil {
			r.fail("variable", err)
		} else {
			r.refusalsAt = now
			r.readRefusals(now, refusals)
		}
	}
	if r.cfg.DryRun {
		return
	}
	name := r.cfg.Variable + refusedSuffix
	write := func(place, value string, do func() error) {
		if !r.takeWrite(now, true) {
			r.log.Warn("variable write budget spent: the stored refusal lags", "variable", name, "repo", place)
			return
		}
		if err := do(); err != nil {
			r.fail("variable", err)
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.nWrites++
		if value == "" {
			delete(r.refusals, place)
		} else {
			r.refusals[place] = value
		}
	}
	r.mu.Lock()
	until, in := r.decider.RefusedUntil(r.hosted), r.refusedIn
	stored, _ := refusalEnds(r.refusals[in])
	r.mu.Unlock()
	if v := until.UTC().Format(time.RFC3339); now.Before(until) && !now.Before(stored) {
		write(in, v, func() error { return r.gh.StoreVariable(ctx, in, name, v) })
	}
	for place, v := range maps.Clone(r.refusals) {
		if t, ok := refusalEnds(v); ok && !now.Before(t) {
			write(place, "", func() error { return r.gh.DeleteVariable(ctx, place, name) })
		}
	}
}
