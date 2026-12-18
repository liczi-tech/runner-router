package main

import (
	"context"
	"slices"
	"time"
)

// refusedWindow bounds the failed runs read for refusals: GitHub refuses a job seconds after its
// run is created, and an older refusal (last month's) must not take the pool out now.
const refusedWindow = 15 * time.Minute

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
	for _, run := range runs {
		i := slices.IndexFunc(run.Jobs, func(j Job) bool {
			return j.Refused() && PoolOfJob(j.Labels, r.labels, r.hosted) == r.hosted
		})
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
		newly := r.decider.Refuse(r.hosted, until)
		_, seen := r.refusedRuns[run.ID]
		rerun := cfg.Enabled && run.RunAttempt == 1 && slices.Contains(cfg.Events, run.Event) && !seen
		if !seen {
			r.refusedRuns[run.ID] = now
		}
		if rerun {
			r.rr.nDecided++
			if !r.cfg.DryRun {
				r.rr.pending[run.ID] = &pendingRerun{run: run, to: "the pool picked instead", refused: true}
			}
		}
		r.mu.Unlock()
		if newly {
			r.log.Warn("GitHub refuses jobs on the GitHub-hosted pool (no minutes left or a billing problem): skipped until the next UTC month or a restart",
				append(runAttrs(run), "pool", r.cfg.Pools[r.hosted].Name, "until", until.Format(time.RFC3339))...)
		}
		switch {
		case rerun && r.cfg.DryRun:
			r.log.Info("dry run: would re-run refused run", runAttrs(run)...)
		case rerun:
			r.log.Info("refused run: re-running it on the pool picked instead", runAttrs(run)...)
		}
	}
}
