package main

import (
	"fmt"
	"io"
	"maps"
	"time"
)

// waitBuckets are the upper bounds, in seconds, of runner_router_job_wait_seconds.
var waitBuckets = [...]float64{5, 10, 15, 30, 60, 120, 300, 600, 1800}

// waitMemory is how long a counted job is remembered after its run was last listed: GitHub's
// lists lag, and a run missing from one read must not be counted again.
const waitMemory = 10 * time.Minute

// waitHistogram is how long one pool's jobs waited for a runner.
type waitHistogram struct {
	buckets [len(waitBuckets)]int // cumulative, as Prometheus wants them
	sum     float64
	count   int
}

func (h *waitHistogram) observe(seconds float64) {
	for i, le := range waitBuckets {
		if seconds <= le {
			h.buckets[i]++
		}
	}
	h.sum += seconds
	h.count++
}

// observeWaits counts each job once, when it is first seen on a runner: the time from its creation
// to its start. Left out are jobs that started before the router did (a restart would count them
// twice), those a partial re-run copied from the attempt before (started before created), and those
// that started before the router's memory begins (a run back from waiting for an approval).
func (r *Router) observeWaits(now time.Time, runs []Run) {
	if runs == nil {
		return // a failed read: nothing to count, and nothing ended
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range allJobs(runs) {
		p := PoolOfJob(j.Labels, r.labels, r.hosted)
		if p < 0 || j.RunnerID == 0 && j.RunnerName == "" || j.StartedAt.Before(r.firstTick) || j.StartedAt.Before(j.CreatedAt) {
			continue
		}
		if _, counted := r.waited[j.ID]; !counted && now.Sub(j.StartedAt) <= waitMemory {
			r.waits[p].observe(j.StartedAt.Sub(j.CreatedAt).Seconds())
		}
		r.waited[j.ID] = now
	}
	maps.DeleteFunc(r.waited, func(_ int64, seen time.Time) bool { return now.Sub(seen) > waitMemory })
}

// writeWaits writes the histogram. Callers hold r.mu.
func (r *Router) writeWaits(w io.Writer) {
	const name = "runner_router_job_wait_seconds"
	fmt.Fprintf(w, "# HELP %s Time from a job's creation to its start on a runner, by the pool its labels target.\n# TYPE %s histogram\n", name, name)
	for i, p := range r.cfg.Pools {
		h := r.waits[i]
		for b, le := range waitBuckets {
			fmt.Fprintf(w, "%s_bucket{pool=%q,le=\"%g\"} %d\n", name, p.Name, le, h.buckets[b])
		}
		fmt.Fprintf(w, "%s_bucket{pool=%q,le=\"+Inf\"} %d\n%s_sum{pool=%q} %g\n%s_count{pool=%q} %d\n",
			name, p.Name, h.count, name, p.Name, h.sum, name, p.Name, h.count)
	}
}
