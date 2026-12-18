package main

import (
	"testing"
	"time"
)

// The example chain: borrowed-ci (10, ends 2027-01-31) -> onprem-ci (6, fail-safe) -> ubuntu-latest
// (20, 4 h a day), MIN_FREE 2.
const (
	borrowed = 0
	onprem   = 1
	gh       = 2
)

var loanEnd = time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

var chainCfg = DecideConfig{
	Pools: []PoolRule{
		{Name: "borrowed-ci", Until: loanEnd},
		{Name: "onprem-ci"},
		{Name: "ubuntu-latest", DailyBudget: 4 * time.Hour},
	},
	FailSafe:   onprem,
	MinFree:    2,
	StallAfter: 5 * time.Minute,
	BlindAfter: 5 * time.Minute,
}

var t0 = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func at(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

// load is a pool whose runners work: as many jobs run as it has slots, the rest queue.
func load(assigned, capacity int) *Load {
	running := min(assigned, capacity)
	return &Load{Assigned: assigned, Queued: assigned - running, Running: running, Capacity: capacity}
}

// chain is the chain's loads.
func chain(borrowedJobs, onpremJobs, ghJobs int) []*Load {
	return []*Load{load(borrowedJobs, 10), load(onpremJobs, 6), load(ghJobs, 20)}
}

func name(cfg DecideConfig, p int) string { return cfg.Pools[p].Name }

// The pick, every poll: the first pool with MIN_FREE free slots, else GitHub-hosted, else the
// fail-safe pool.
func TestPickFirstPoolWithFreeSlots(t *testing.T) {
	cases := []struct {
		what    string
		i, o, g int
		want    int
	}{
		{"borrowed-ci with 2 free", 8, 6, 20, borrowed},
		{"borrowed-ci idle", 0, 0, 0, borrowed},
		{"borrowed-ci with 1 free", 9, 0, 0, onprem},
		{"borrowed-ci full", 10, 4, 0, onprem},
		{"borrowed-ci over capacity", 14, 3, 0, onprem},
		{"both self-hosted pools full", 10, 5, 0, gh},
		{"both full, GitHub-hosted with 2 free", 12, 9, 18, gh},
		{"everything full", 12, 9, 19, onprem},
	}
	for _, c := range cases {
		d := NewDecider(chainCfg, onprem)
		if p, _ := d.Tick(at(0), chain(c.i, c.o, c.g)); p != c.want {
			t.Errorf("%s (%d/%d/%d): want %s, got %s", c.what, c.i, c.o, c.g, name(chainCfg, c.want), name(chainCfg, p))
		}
	}
}

// borrowed-ci (10) with 9 active and onprem-ci (6) with 2 -> onprem-ci; at 8 active the next
// poll sets borrowed-ci, with no waiting period.
func TestFreeSlotPickHasNoWaitingPeriod(t *testing.T) {
	d := NewDecider(chainCfg, borrowed)
	p, why := d.Tick(at(0), chain(9, 2, 0))
	if p != onprem || why == "" {
		t.Fatalf("borrowed-ci 9/10: want onprem-ci, got %s %q", name(chainCfg, p), why)
	}
	p, why = d.Tick(at(15), chain(8, 2, 0))
	if p != borrowed || why == "" {
		t.Fatalf("borrowed-ci 8/10 at the next poll: want borrowed-ci, got %s %q", name(chainCfg, p), why)
	}
	// And straight back again when it fills: the target follows every poll.
	if p, _ := d.Tick(at(30), chain(9, 2, 0)); p != onprem {
		t.Fatalf("borrowed-ci 9/10 again: want onprem-ci, got %s", name(chainCfg, p))
	}
	// An unchanged pick reports no switch.
	if p, why := d.Tick(at(45), chain(9, 3, 0)); p != onprem || why != "" {
		t.Fatalf("unchanged pick must not report a switch, got %s %q", name(chainCfg, p), why)
	}
}

func TestMinFreeIsConfigurable(t *testing.T) {
	cfg := chainCfg
	cfg.MinFree = 1
	d := NewDecider(cfg, onprem)
	if p, _ := d.Tick(at(0), chain(9, 0, 0)); p != borrowed {
		t.Fatalf("MIN_FREE 1 with one free slot: want borrowed-ci, got %s", name(cfg, p))
	}
}

// GitHub-hosted with the daily budget spent: the fail-safe pool, until 00:00 UTC.
func TestBudgetSpentGoesToFailSafeUntilMidnight(t *testing.T) {
	cfg := chainCfg
	cfg.Pools = []PoolRule{chainCfg.Pools[0], chainCfg.Pools[1], {Name: "ubuntu-latest", DailyBudget: 30 * time.Minute}}
	busy := chain(12, 8, 5)
	d := NewDecider(cfg, onprem)
	start := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	if p, _ := d.Tick(start, busy); p != gh {
		t.Fatalf("both self-hosted full: want ubuntu-latest, got %s", name(cfg, p))
	}
	var p int
	var why string
	for s := 15; s <= 1800; s += 15 {
		p, why = d.Tick(start.Add(time.Duration(s)*time.Second), busy)
	}
	if p != onprem || why == "" || d.Eligible(gh) {
		t.Fatalf("30 min on ubuntu-latest must end on the fail-safe pool, got %s %q (used %s)", name(cfg, p), why, d.BudgetUsed(gh))
	}
	for s := 1815; s < 7200; s += 15 {
		if p, _ := d.Tick(start.Add(time.Duration(s)*time.Second), busy); p != onprem {
			t.Fatalf("%ds: with the budget spent, runs must queue on the fail-safe pool", s)
		}
	}
	if d.BudgetUsed(gh) > 30*time.Minute+15*time.Second {
		t.Fatalf("time on the fail-safe pool must not be charged to ubuntu-latest, used %s", d.BudgetUsed(gh))
	}
	midnight := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	if p, _ := d.Tick(midnight, busy); p != gh {
		t.Fatalf("a new UTC day must allow ubuntu-latest again, got %s", name(cfg, p))
	}
	if d.BudgetUsed(gh) != 0 {
		t.Fatalf("budget must restart at 0, used %s", d.BudgetUsed(gh))
	}
}

// Only time on the pool is charged: a pool with a budget that is not the target spends nothing.
func TestBudgetChargedOnlyWhileCurrent(t *testing.T) {
	d := NewDecider(chainCfg, borrowed)
	for s := 0; s <= 3600; s += 15 {
		d.Tick(at(s), chain(3, 0, 0))
	}
	if d.BudgetUsed(gh) != 0 {
		t.Fatalf("ubuntu-latest was never picked, used %s", d.BudgetUsed(gh))
	}
}

// past its end, borrowed-ci never gets runs again, whatever its load.
func TestUntilPassed(t *testing.T) {
	before := loanEnd.Add(-2 * time.Minute)
	d := NewDecider(chainCfg, borrowed)
	if p, _ := d.Tick(before, chain(2, 0, 0)); p != borrowed {
		t.Fatal("before its end borrowed-ci keeps runs")
	}
	p, why := d.Tick(loanEnd, chain(2, 0, 0))
	if p != onprem || why == "" || d.Eligible(borrowed) {
		t.Fatalf("at its end borrowed-ci must hand over to the next pool, got %s %q", name(chainCfg, p), why)
	}
	for s := 0; s <= 3*24*3600; s += 60 {
		if p, _ := d.Tick(loanEnd.Add(time.Duration(s)*time.Second), chain(0, 0, 0)); p == borrowed {
			t.Fatalf("%s after its end: borrowed-ci got runs back", time.Duration(s)*time.Second)
		}
	}
	// onprem-ci full at the end: the next pool with room takes the runs.
	d = NewDecider(chainCfg, borrowed)
	if p, _ := d.Tick(loanEnd, chain(0, 6, 0)); p != gh {
		t.Fatalf("with onprem-ci full the runs must go to ubuntu-latest, got %s", name(chainCfg, p))
	}
	// Blind at the end: leaving needs no data.
	d = NewDecider(chainCfg, borrowed)
	d.Tick(before, chain(2, 0, 0))
	if p, why := d.Tick(loanEnd.Add(20*time.Second), []*Load{nil, nil, nil}); p != onprem || why == "" {
		t.Fatalf("blind at its end, borrowed-ci must still hand over to the fail-safe pool, got %s", name(chainCfg, p))
	}
}

// A pool with jobs queued and none running for STALL_AFTER has no working runners: skipped
// until it runs a job again, then picked again at once (no hysteresis).
func TestStalledPoolSkippedThenEligibleAgain(t *testing.T) {
	stuck := func(queued int) *Load { return &Load{Assigned: queued, Queued: queued, Capacity: 10} }
	d := NewDecider(chainCfg, borrowed)
	for s := 0; s < 300; s += 15 {
		if p, _ := d.Tick(at(s), []*Load{stuck(3), load(1, 6), load(0, 20)}); p != borrowed {
			t.Fatalf("t=%ds: stalled for less than 5 min must not move (7 free)", s)
		}
	}
	p, why := d.Tick(at(300), []*Load{stuck(3), load(1, 6), load(0, 20)})
	if p != onprem || why == "" || !d.Stalled(borrowed) {
		t.Fatalf("3 queued and none running for 5 min must skip borrowed-ci, got %s %q", name(chainCfg, p), why)
	}
	// Its queue drains (cancelled) but nothing ran: still stalled, no runs back.
	for s := 315; s <= 3600; s += 15 {
		if p, _ := d.Tick(at(s), []*Load{load(0, 10), load(1, 6), load(0, 20)}); p != onprem {
			t.Fatalf("t=%ds: a stalled pool must not get runs back before it runs a job", s)
		}
	}
	// A runner comes back and picks up a job: eligible again at once.
	if p, _ := d.Tick(at(3615), []*Load{load(1, 10), load(1, 6), load(0, 20)}); p != borrowed || d.Stalled(borrowed) {
		t.Fatalf("a running job must end the stall, got %s", name(chainCfg, p))
	}
}

func TestStalledPoolIsNoTarget(t *testing.T) {
	stuck := &Load{Assigned: 2, Queued: 2, Capacity: 6}
	d := NewDecider(chainCfg, borrowed)
	for s := 0; s <= 300; s += 30 {
		d.Tick(at(s), []*Load{load(5, 10), stuck, load(0, 20)})
	}
	if !d.Stalled(onprem) || d.Current() != borrowed {
		t.Fatal("onprem-ci must be stalled while borrowed-ci keeps the runs")
	}
	if p, _ := d.Tick(at(330), []*Load{load(10, 10), stuck, load(0, 20)}); p != gh {
		t.Fatalf("borrowed-ci full and onprem-ci stalled: runs must go to ubuntu-latest, got %s", name(chainCfg, p))
	}
}

func TestBlind(t *testing.T) {
	blind := []*Load{nil, nil, nil}
	// Never move on a single failed read, nor before BLIND_AFTER.
	d := NewDecider(chainCfg, borrowed)
	d.Tick(at(0), chain(3, 0, 0))
	for s := 15; s < 315; s += 15 {
		if p, _ := d.Tick(at(s), blind); p != borrowed {
			t.Fatalf("t=%ds: blind must not move before BLIND_AFTER", s)
		}
	}
	// BLIND_AFTER blind: the fail-safe pool, not the first pool (a dead borrowed server must
	// not hold every new run).
	if p, why := d.Tick(at(315), blind); p != onprem || why == "" {
		t.Fatalf("5 min blind must go to the fail-safe pool, got %s", name(chainCfg, p))
	}
	for s := 330; s <= 7200; s += 60 {
		if p, _ := d.Tick(at(s), blind); p != onprem {
			t.Fatal("blind on the fail-safe pool must stay there")
		}
	}
	// A pool without data is never picked: borrowed-ci unreadable, onprem-ci with room.
	d = NewDecider(chainCfg, onprem)
	for s := 0; s <= 600; s += 15 {
		if p, _ := d.Tick(at(s), []*Load{nil, load(1, 6), load(0, 20)}); p != onprem {
			t.Fatal("a pool without data must not be picked")
		}
	}
	// Only GitHub-hosted unreadable, self-hosted full: no guess, the fail-safe pool.
	d = NewDecider(chainCfg, borrowed)
	if p, _ := d.Tick(at(0), []*Load{load(12, 10), load(9, 6), nil}); p != onprem {
		t.Fatalf("no measured pool with room: want the fail-safe pool, got %s", name(chainCfg, p))
	}
	// One pool's data back is enough to pick it.
	d = NewDecider(chainCfg, gh)
	if p, _ := d.Tick(at(0), []*Load{load(3, 10), nil, nil}); p != borrowed {
		t.Fatalf("borrowed-ci measured with room, got %s", name(chainCfg, p))
	}
}

// Two-pool lists work too: onprem-ci first, then GitHub-hosted; and GitHub-hosted
// first (list order decides).
func TestTwoPoolLists(t *testing.T) {
	cfg := DecideConfig{Pools: []PoolRule{{Name: "onprem-ci"}, {Name: "ubuntu-latest", DailyBudget: 4 * time.Hour}},
		FailSafe: 0, MinFree: 2, StallAfter: 5 * time.Minute, BlindAfter: 5 * time.Minute}
	d := NewDecider(cfg, 0)
	for _, c := range []struct{ onprem, want int }{{4, 0}, {5, 1}, {9, 1}, {4, 0}} {
		if p, _ := d.Tick(at(0), []*Load{load(c.onprem, 6), load(0, 20)}); p != c.want {
			t.Fatalf("onprem-ci %d/6: want %s, got %s", c.onprem, name(cfg, c.want), name(cfg, p))
		}
	}
	cfg.Pools = []PoolRule{{Name: "ubuntu-latest"}, {Name: "onprem-ci"}}
	d = NewDecider(cfg, 0)
	if p, _ := d.Tick(at(0), []*Load{load(19, 20), load(2, 6)}); p != 1 {
		t.Fatalf("GitHub-hosted first with 1 free: want onprem-ci, got %s", name(cfg, p))
	}
	if p, _ := d.Tick(at(15), []*Load{load(18, 20), load(2, 6)}); p != 0 {
		t.Fatalf("GitHub-hosted first with 2 free: want ubuntu-latest, got %s", name(cfg, p))
	}
}

// After a switch, a move back up the list waits for the hold; a move off a full pool does not.
func TestHoldDelaysOnlyMovesBackUp(t *testing.T) {
	d := NewDecider(chainCfg, borrowed)
	d.Hold = 90 * time.Second
	if p, _ := d.Tick(at(0), chain(9, 2, 0)); p != onprem {
		t.Fatalf("borrowed-ci with 1 free: the move off it is immediate, got %s", name(chainCfg, p))
	}
	for _, s := range []int{15, 89} {
		if p, _ := d.Tick(at(s), chain(8, 2, 0)); p != onprem {
			t.Fatalf("%ds after the switch: the move back up to borrowed-ci waits for the hold, got %s", s, name(chainCfg, p))
		}
	}
	if p, why := d.Tick(at(90), chain(8, 2, 0)); p != borrowed || why == "" {
		t.Fatalf("after the hold the runs go back up to borrowed-ci, got %s", name(chainCfg, p))
	}
	// Down the list again, at once, and the hold starts over.
	if p, _ := d.Tick(at(95), chain(10, 6, 0)); p != gh {
		t.Fatalf("borrowed-ci and onprem-ci full: ubuntu-latest at once, got %s", name(chainCfg, p))
	}
	if p, _ := d.Tick(at(110), chain(10, 2, 0)); p != gh {
		t.Fatalf("15 s after the switch onprem-ci must wait for the hold, got %s", name(chainCfg, p))
	}
}

// A current pool that must be left (past its end, out of budget, stalled, blind) is left at
// once, even for a pool further up the list during the hold.
func TestForcedMovesIgnoreHold(t *testing.T) {
	held := func(cfg DecideConfig, first []*Load, want int) *Decider {
		t.Helper()
		d := NewDecider(cfg, borrowed)
		d.Hold = time.Hour
		if p, _ := d.Tick(at(0), first); p != want {
			t.Fatalf("setup: want %s, got %s", name(cfg, want), name(cfg, p))
		}
		return d
	}
	until := chainCfg
	until.Pools = []PoolRule{{Name: "borrowed-ci"}, {Name: "onprem-ci", Until: at(60)}, chainCfg.Pools[gh]}
	d := held(until, chain(10, 0, 0), onprem)
	if p, _ := d.Tick(at(60), chain(0, 0, 0)); p != borrowed {
		t.Fatalf("onprem-ci past its end: back up to borrowed-ci despite the hold, got %s", name(until, p))
	}

	budget := chainCfg
	budget.Pools = []PoolRule{chainCfg.Pools[borrowed], chainCfg.Pools[onprem], {Name: "ubuntu-latest", DailyBudget: time.Minute}}
	d = held(budget, chain(10, 6, 0), gh)
	if p, _ := d.Tick(at(61), chain(0, 6, 0)); p != borrowed {
		t.Fatalf("ubuntu-latest out of budget: back up to borrowed-ci despite the hold, got %s", name(budget, p))
	}

	d = held(chainCfg, chain(10, 0, 0), onprem)
	stuck := &Load{Assigned: 1, Queued: 1, Capacity: 6}
	d.Tick(at(15), []*Load{load(10, 10), stuck, load(0, 20)})
	if p, _ := d.Tick(at(15+300), []*Load{load(0, 10), stuck, load(0, 20)}); p != borrowed {
		t.Fatalf("onprem-ci stalled: back up to borrowed-ci despite the hold, got %s", name(chainCfg, p))
	}

	d = held(chainCfg, chain(10, 0, 0), onprem)
	if p, _ := d.Tick(at(15), []*Load{load(0, 10), nil, load(0, 20)}); p != borrowed {
		t.Fatalf("onprem-ci unreadable: back up to borrowed-ci despite the hold, got %s", name(chainCfg, p))
	}

	d = held(chainCfg, chain(10, 6, 0), gh)
	d.Tick(at(15), []*Load{nil, nil, nil})
	if p, _ := d.Tick(at(15+300), []*Load{nil, nil, nil}); p != onprem {
		t.Fatalf("blind for BLIND_AFTER: up to the fail-safe pool despite the hold, got %s", name(chainCfg, p))
	}
}

// GitHub refused a job on the pool (no minutes left, a failed payment): skipped until the
// time given, then eligible again.
func TestRefusedPoolSkippedUntilGiven(t *testing.T) {
	d := NewDecider(chainCfg, gh)
	nextMonth := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	d.Refuse(gh, nextMonth)
	p, why := d.Tick(at(0), chain(12, 9, 0))
	if p != onprem || why == "" || d.Eligible(gh) || !d.Refused(gh) {
		t.Fatalf("refused ubuntu-latest: want the fail-safe pool, got %s %q", name(chainCfg, p), why)
	}
	if p, _ := d.Tick(nextMonth, chain(12, 9, 0)); p != gh || d.Refused(gh) {
		t.Fatalf("at the time given ubuntu-latest is eligible again, got %s", name(chainCfg, p))
	}
}

// budgetCounts jobs: only the pool's running jobs spend the budget (job x time), idle time on
// the pool spends nothing.
func TestBudgetCountsJobs(t *testing.T) {
	cfg := chainCfg
	cfg.Pools = []PoolRule{{Name: "ubuntu-latest", DailyBudget: time.Hour, BudgetJobs: true}, chainCfg.Pools[1]}
	cfg.FailSafe = 1
	d := NewDecider(cfg, 0)
	idle := []*Load{load(0, 20), load(0, 6)}
	for s := 0; s <= 7200; s += 60 {
		d.Tick(at(s), idle)
	}
	if used := d.BudgetUsed(0); used != 0 {
		t.Fatalf("two idle hours on the pool spend nothing, used %s", used)
	}
	busy := []*Load{load(2, 20), load(0, 6)} // 2 jobs running: 1 h of budget in 30 min
	var p int
	for s := 7260; s <= 7200+1800; s += 60 {
		p, _ = d.Tick(at(s), busy)
	}
	if p != 1 || d.BudgetUsed(0) != time.Hour {
		t.Fatalf("2 jobs x 30 min spend the 1 h budget: want the fail-safe pool, got %s (used %s)", name(cfg, p), d.BudgetUsed(0))
	}
}

// budgetCarryOver: what a day leaves unused carries over to the next days of the UTC month.
// The month starts again at zero, and a router started mid-month gets one day's budget.
func TestBudgetCarryOver(t *testing.T) {
	cfg := chainCfg
	cfg.Pools = []PoolRule{{Name: "ubuntu-latest", DailyBudget: time.Hour, BudgetJobs: true, BudgetCarryOver: true}, chainCfg.Pools[1]}
	cfg.FailSafe = 1
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	// busyUntil: idle at from, then one job running, a tick a minute, until to.
	busyUntil := func(d *Decider, from, to time.Time) int {
		p, _ := d.Tick(from, []*Load{load(0, 20), load(0, 6)})
		for t := from.Add(time.Minute); !t.After(to); t = t.Add(time.Minute) {
			p, _ = d.Tick(t, []*Load{load(1, 20), load(0, 6)})
		}
		return p
	}
	d := NewDecider(cfg, 0)
	d.Tick(day(10, 8), []*Load{load(0, 20), load(0, 6)}) // started on the 10th: one day's budget
	if p := busyUntil(d, day(10, 9), day(10, 10)); p != 1 {
		t.Fatalf("started mid-month: 1 h on the 10th, then the fail-safe pool, got %s (used %s)", name(cfg, p), d.BudgetUsed(0))
	}
	d.Tick(day(11, 0), []*Load{load(0, 20), load(0, 6)}) // the 11th: no CI all day
	if p := busyUntil(d, day(12, 9), day(12, 11).Add(-time.Minute)); p != 0 {
		t.Fatalf("the 11th's unused hour carries over: 2 h on the 12th, got %s (used %s)", name(cfg, p), d.BudgetUsed(0))
	}
	if p := busyUntil(d, day(12, 11), day(12, 12)); p != 1 {
		t.Fatalf("after 2 h on the 12th the budget is spent, got %s", name(cfg, p))
	}
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if p, _ := d.Tick(jan, []*Load{load(0, 20), load(0, 6)}); p != 0 || d.BudgetUsed(0) != 0 {
		t.Fatalf("a new month starts at zero, got %s (used %s)", name(cfg, p), d.BudgetUsed(0))
	}
}
