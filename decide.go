package main

import (
	"fmt"
	"time"
)

// Load is one pool's state at one moment: jobs assigned to it (queued or running), how many
// of those wait for a runner and how many run, and how many it can run at once.
type Load struct {
	Assigned int
	Queued   int
	Running  int
	Capacity int
}

// Free is the pool's free slots: capacity minus active jobs, negative while jobs queue.
func (l *Load) Free() int { return l.Capacity - l.Assigned }

// PoolRule is what the decider needs to know about a pool besides its load.
type PoolRule struct {
	Name string
	// Until ends the pool (a borrowed server): from then on it is skipped. Zero = no end.
	Until time.Time
	// DailyBudget caps the time per UTC day the variable may point at the pool. 0 = no cap.
	DailyBudget time.Duration
}

// DecideConfig holds the ordered pool list (most preferred first) and the rules of the pick.
//
// Every tick the target is the first eligible pool, in list order, with at least MinFree free
// slots; when none has them, the fail-safe pool. There is no time-based hysteresis. A pool with
// jobs queued and none running for StallAfter has no working runners and is skipped until it
// runs a job again (0 = never). BlindAfter is how long the decider stays on the current pool
// while it has no load data for it and no other pool qualifies, before it goes to the fail-safe
// pool.
type DecideConfig struct {
	Pools      []PoolRule
	FailSafe   int
	MinFree    int
	StallAfter time.Duration
	BlindAfter time.Duration
}

// poolState is what the decider remembers about one pool between ticks.
type poolState struct {
	idleSince  time.Time // continuously jobs queued and none running since
	stalled    bool
	budgetUsed time.Duration
}

// Decider is the pure state machine: no I/O, so every transition is unit-tested.
type Decider struct {
	cfg     DecideConfig
	current int
	pools   []poolState

	// Hold is how long after a switch a move back up the list, to a more preferred pool, waits:
	// a switch costs one write per managed repository. Leaving a pool that no longer qualifies
	// is never held. 0 = no hold.
	Hold       time.Duration
	switchedAt time.Time

	blindSince time.Time
	budgetDay  string
	lastTick   time.Time
}

func NewDecider(cfg DecideConfig, start int) *Decider {
	if start < 0 || start >= len(cfg.Pools) {
		start = cfg.FailSafe
	}
	return &Decider{cfg: cfg, current: start, pools: make([]poolState, len(cfg.Pools))}
}

// Current is the index of the pool new runs go to.
func (d *Decider) Current() int { return d.current }

// BudgetUsed is the time spent on pool i in the current UTC day.
func (d *Decider) BudgetUsed(i int) time.Duration { return d.pools[i].budgetUsed }

// Stalled reports whether pool i is skipped because its runners do not pick up jobs.
func (d *Decider) Stalled(i int) bool { return d.pools[i].stalled }

// Eligible reports whether pool i could take new runs at the last tick (load data aside).
func (d *Decider) Eligible(i int) bool { return d.ineligible(i, d.lastTick) == "" }

// ineligible says why pool i must not take new runs at now, or "" when it may.
func (d *Decider) ineligible(i int, now time.Time) string {
	p := d.cfg.Pools[i]
	switch {
	case !p.Until.IsZero() && !now.Before(p.Until):
		return fmt.Sprintf("past its end %s", p.Until.UTC().Format(time.RFC3339))
	case d.pools[i].stalled:
		return fmt.Sprintf("stalled (jobs queued, none running for %s)", d.cfg.StallAfter)
	case p.DailyBudget > 0 && d.pools[i].budgetUsed >= p.DailyBudget:
		return fmt.Sprintf("out of its daily budget %s", p.DailyBudget)
	}
	return ""
}

// account charges the time since the last tick to the current pool's budget. A new UTC day
// starts every budget at zero.
func (d *Decider) account(now time.Time) {
	day := now.UTC().Format("2006-01-02")
	if day != d.budgetDay {
		d.budgetDay = day
		for i := range d.pools {
			d.pools[i].budgetUsed = 0
		}
	} else if d.cfg.Pools[d.current].DailyBudget > 0 && !d.lastTick.IsZero() && now.After(d.lastTick) {
		d.pools[d.current].budgetUsed += now.Sub(d.lastTick)
	}
	d.lastTick = now
}

// observe updates pool i's stall timer from a fresh load. Pools without data keep their state:
// a single failed read neither confirms nor clears a stall.
func (d *Decider) observe(i int, now time.Time, l *Load) {
	p := &d.pools[i]
	switch {
	case l.Running > 0:
		// A running job proves the runners work again.
		p.stalled, p.idleSince = false, time.Time{}
	case l.Queued > 0:
		if p.idleSince.IsZero() {
			p.idleSince = now
		}
		if d.cfg.StallAfter > 0 && now.Sub(p.idleSince) >= d.cfg.StallAfter {
			p.stalled = true
		}
	default:
		// Nothing queued: no evidence either way. A stalled pool stays stalled until it runs a
		// job, so a dead pool whose queue was cancelled does not get new runs again.
		p.idleSince = time.Time{}
	}
}

func describe(name string, l *Load) string {
	return fmt.Sprintf("%s %d/%d jobs (%d queued, %d running, %d free)", name, l.Assigned, l.Capacity, l.Queued, l.Running, l.Free())
}

// qualifies reports whether pool k may be picked: load data, eligible, at least MinFree free.
func (d *Decider) qualifies(k int, now time.Time, loads []*Load) bool {
	return k < len(loads) && loads[k] != nil && d.ineligible(k, now) == "" && loads[k].Free() >= d.cfg.MinFree
}

// pick is the first eligible pool, in list order, that has load data and at least MinFree free
// slots; -1 when none has. A pool without data is never picked.
func (d *Decider) pick(now time.Time, loads []*Load) int {
	for k := range d.cfg.Pools {
		if d.qualifies(k, now, loads) {
			return k
		}
	}
	return -1
}

func (d *Decider) switchTo(i int) int {
	d.current, d.switchedAt = i, d.lastTick
	return i
}

// Tick takes every pool's load (in pool order; nil where it could not be read) and returns the
// pool new runs should go to, with a reason when it changed.
func (d *Decider) Tick(now time.Time, loads []*Load) (int, string) {
	d.account(now)
	for i, l := range loads {
		if l != nil && i < len(d.pools) {
			d.observe(i, now, l)
		}
	}
	i, fs := d.current, d.cfg.FailSafe
	name := func(k int) string { return d.cfg.Pools[k].Name }
	var cur *Load
	if i < len(loads) {
		cur = loads[i]
	}
	if cur == nil {
		if d.blindSince.IsZero() {
			d.blindSince = now
		}
	} else {
		d.blindSince = time.Time{}
	}

	if k := d.pick(now, loads); k >= 0 {
		if k == i {
			return i, ""
		}
		if k < i && d.qualifies(i, now, loads) && now.Sub(d.switchedAt) < d.Hold {
			return i, "" // back up the list only after the hold
		}
		d.switchTo(k)
		return k, fmt.Sprintf("%s, the first pool with %d free", describe(name(k), loads[k]), d.cfg.MinFree)
	}

	// No pool qualifies: runs queue on the fail-safe pool, except while the current pool is
	// merely unreadable (a single failed read must not move runs) for less than BlindAfter.
	if i == fs {
		return i, ""
	}
	if cur == nil {
		if why := d.ineligible(i, now); why != "" {
			d.switchTo(fs)
			return fs, fmt.Sprintf("%s is %s and its load is unknown", name(i), why)
		}
		if blind := now.Sub(d.blindSince); blind < d.cfg.BlindAfter {
			return i, ""
		}
		blind := now.Sub(d.blindSince).Round(time.Second)
		d.switchTo(fs)
		return fs, fmt.Sprintf("no load data for %s for %s and no other pool has %d free", name(i), blind, d.cfg.MinFree)
	}
	why := describe(name(i), cur)
	if w := d.ineligible(i, now); w != "" {
		why = fmt.Sprintf("%s is %s", name(i), w)
	}
	d.switchTo(fs)
	return fs, fmt.Sprintf("%s; no eligible pool has %d free", why, d.cfg.MinFree)
}
