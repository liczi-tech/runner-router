package main

import (
	"fmt"
	"time"
)

// Load is one pool's state at one moment: jobs assigned to it (queued or running), how many
// of those wait for a runner and how many run, and how many it can run at once.
//
// Assigned also counts Reserved, jobs of a re-run GitHub doesn't list yet: they take slots, but
// neither queue nor run, so they never make a pool look stalled.
type Load struct {
	Assigned int
	Reserved int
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
	// DailyBudget caps the pool's time per UTC day. 0 = no cap.
	DailyBudget time.Duration
	// BudgetJobs counts the pool's running jobs x time (what GitHub bills) instead of the time
	// the variable points at the pool.
	BudgetJobs bool
	// BudgetCarryOver carries what a day leaves unused over to the next days of the UTC month.
	BudgetCarryOver bool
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
	budgetUsed time.Duration // today, or this month with carry-over
	// refusedUntil: GitHub refused the pool's jobs (no minutes left, a failed payment).
	refusedUntil time.Time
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

// BudgetUsed is pool i's budget spent today, or this month with carry-over.
func (d *Decider) BudgetUsed(i int) time.Duration { return d.pools[i].budgetUsed }

// BudgetLimit is what pool i may spend by the end of the day at now: its daily budget, or with
// carry-over the daily budget times the day of the month.
func (d *Decider) BudgetLimit(i int, now time.Time) time.Duration {
	p := d.cfg.Pools[i]
	if p.BudgetCarryOver {
		return p.DailyBudget * time.Duration(now.UTC().Day())
	}
	return p.DailyBudget
}

// Refuse skips pool i until the time given, because GitHub refuses its jobs; zero clears that.
func (d *Decider) Refuse(i int, until time.Time) { d.pools[i].refusedUntil = until }

// RefusedUntil is when pool i's refusal ends, zero when it never was refused.
func (d *Decider) RefusedUntil(i int) time.Time { return d.pools[i].refusedUntil }

// Refused reports whether pool i is skipped at the last tick because GitHub refuses its jobs.
func (d *Decider) Refused(i int) bool { return d.lastTick.Before(d.pools[i].refusedUntil) }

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
	case now.Before(d.pools[i].refusedUntil):
		return fmt.Sprintf("refused by GitHub (no minutes left or a billing problem) until %s", d.pools[i].refusedUntil.UTC().Format(time.RFC3339))
	case p.DailyBudget > 0 && d.pools[i].budgetUsed >= d.BudgetLimit(i, now):
		return fmt.Sprintf("out of its budget %s", d.BudgetLimit(i, now))
	}
	return ""
}

// account charges the time since the last tick: to the current pool, or to every pool that
// counts jobs, times its running jobs. A new UTC day starts every budget at zero; with
// carry-over, a new UTC month does.
func (d *Decider) account(now time.Time, loads []*Load) {
	day := now.UTC().Format("2006-01-02")
	if day != d.budgetDay {
		first, newMonth := d.budgetDay == "", d.budgetDay == "" || day[:7] != d.budgetDay[:7]
		d.budgetDay = day
		for i, p := range d.cfg.Pools {
			switch {
			case p.BudgetCarryOver && first:
				// shortcut: usage is kept in memory, so a router started mid-month assumes the days
				// before were spent (never overspends, forgets the carry-over); persist it if
				// restarts are frequent.
				d.pools[i].budgetUsed = p.DailyBudget * time.Duration(now.UTC().Day()-1)
			case !p.BudgetCarryOver || newMonth:
				d.pools[i].budgetUsed = 0
			}
		}
	} else if !d.lastTick.IsZero() && now.After(d.lastTick) {
		dt := now.Sub(d.lastTick)
		for i, p := range d.cfg.Pools {
			switch {
			case p.DailyBudget == 0:
			case p.BudgetJobs:
				if i < len(loads) && loads[i] != nil {
					d.pools[i].budgetUsed += dt * time.Duration(loads[i].Running)
				}
			case i == d.current:
				d.pools[i].budgetUsed += dt
			}
		}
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
	reserved := ""
	if l.Reserved > 0 {
		reserved = fmt.Sprintf("%d reserved, ", l.Reserved)
	}
	return fmt.Sprintf("%s %d/%d jobs (%d queued, %d running, %s%d free)", name, l.Assigned, l.Capacity, l.Queued, l.Running, reserved, l.Free())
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
	d.account(now, loads)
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
