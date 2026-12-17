# How it works

runner-router is a loop. Every `POLL_INTERVAL` (15 s) it measures every pool, picks the pool
new workflow runs should use, and writes that pool's value into one organization variable
(`RUNS_ON`) when it differs. Workflows read the variable in `runs-on`.

## Why a variable

GitHub evaluates `vars` **once per run attempt, when the attempt is created**. Every job of that
attempt then uses the same value, even a job that only becomes ready an hour later. So:

- Flipping the variable moves **new** runs only. A run that already exists keeps its pool.
- A re-run attempt reads the variable again. That is how [re-routing](rerouting.md) moves a
  waiting run: cancel it, then re-run it.
- An organization variable with visibility `selected` reaches exactly the repositories in its
  list. That list is also the router's list of **managed repositories**: it reads their jobs and
  nothing else.

## Measuring a pool

A pool is a set of runner labels (its `value`, as JSON) and a `capacity`: how many jobs it runs
at once.

```text
load(pool)  = queued jobs + running jobs that ask for all of pool's labels
free(pool)  = capacity - load
```

- **`source: github`** (default): one pass per tick over the managed repositories' `queued` and
  `in_progress` workflow runs and their jobs (latest attempt), eight repositories at a time.
  Requests are conditional (ETag); a `304 Not Modified` doesn't count against the rate limit.
  `queued`, `pending` and `requested` jobs count as waiting and `in_progress` as running. A job
  `waiting` for an environment approval counts as neither.
- **`source: listener`**: an Actions Runner Controller listener's `/metrics`
  (`gha_assigned_jobs`, `gha_running_jobs`, `gha_max_runners`). This sees every repository's
  jobs, managed or not, but **can't see a backlog**: the listener is only assigned as many jobs
  as it has runners, so a saturated pool reads exactly full, never over. Prefer `github`.
- **A job belongs to one pool:** the pool whose labels it asks for (all of them). A job that
  matches several pools counts once, in the pool whose labels it matches most of (so
  `[self-hosted, gpu]` belongs to the `gpu` pool rather than a plain `self-hosted` one), and on
  a tie in the more preferred pool.
- **The GitHub-hosted pool** (`githubHosted: true`, at most one) counts every active job that
  matches no other pool and doesn't ask for `self-hosted`.
- **Only managed repositories are seen** with `source: github`. A repository outside the
  variable's list that uses a pool's label directly loads that pool invisibly. Set the pool's
  `capacity` to what the managed repositories may use, or use `source: listener` for it.

## The pick

```text
every tick:
    for pool in POOLS, most preferred first:
        if not eligible(pool): continue
        if load(pool) unknown: continue          # a pool without data is never picked
        if free(pool) >= MIN_FREE: target = pool; break
    else:
        target = FAIL_SAFE_POOL                  # see "blind" below for one exception

eligible(pool) =
    now < pool.until                             # if set
    and budget_used_today(pool) < pool.dailyBudget   # if set
    and not stalled(pool)
```

- **No time hysteresis.** A pool gets runs back on the first poll it has `MIN_FREE` (2) free
  slots, and loses them on the first poll it hasn't. `MIN_FREE` is the hysteresis: with 2, a run
  of two jobs still fits when it arrives just after the poll.
- **Writes only on change.** The variable is PATCHed only when the pick differs from its value.
  Every `VARIABLE_REFRESH` (5 min) the router re-reads it and puts back a hand edit. To take
  over by hand, stop the router (see *Shutdown*).

### Until

A pool with `until` is skipped from that moment on, for good. Use it for borrowed or
temporary hosts: set `until` a day before the host goes away, so its queue drains while new
runs already go elsewhere. A bare date means 00:00 UTC that day.

### Daily budget

`dailyBudget` caps how long per UTC day the variable may point at the pool. It is a cap on
*routing time*, not on billed minutes: 4 h of routing to `ubuntu-latest` can start many jobs
that run longer. Once spent, the pool is skipped until 00:00 UTC and runs queue on the
fail-safe pool instead. Keep a spending limit on the GitHub account as the hard backstop.

### Stalled pools

A pool that has had jobs queued and none running for `STALL_AFTER` (5 min) has no working
runners. It is skipped until one of its jobs runs again. A pool whose queue is cancelled while
it's stalled stays stalled: nothing proves its runners came back until a job runs there. Jobs
that reach it by hand, or by a literal label, will show it.

### Blind

If the current pool's load can't be read (GitHub API errors, a listener down) and no other pool
qualifies, the router stays put for up to `BLIND_AFTER` (5 min) and then goes to the fail-safe
pool. One failed read never moves runs. Leaving a pool whose `until` passed or whose budget is
spent needs no data.

### Fail-safe pool

`FAIL_SAFE_POOL` names where runs go when nothing qualifies, when the router stops, and when it
has been blind too long. The router refuses to start if the fail-safe pool has `until` or
`dailyBudget`: a stopped router must never leave runs on a host that goes away or on a pool that
spends money unattended. Pick the pool you control and trust, even if it's slow.

## Start and shutdown

- **Start:** the router reads the variable. If the value is one of the pools', it starts there
  (a router restarted on GitHub-hosted keeps charging that pool's budget). If not (a hand edit,
  a pool removed from the list), it starts on the fail-safe pool and the first tick writes it.
- **Shutdown (SIGTERM/SIGINT):** the router sets the variable to the fail-safe pool, then exits.
  Give it 30 s (`stop_grace_period`, `terminationGracePeriodSeconds`). In dry-run mode it writes
  nothing.
- **Exactly one router per variable.** Two routers would both write it. The Compose file, the
  Swarm stack (`order: stop-first`) and the Helm chart (`Recreate`) never run two at once.

## Changing the pool list

- **Add a pool:** add an entry at its place in the list once its runners are registered on
  GitHub, and restart the router.
- **Remove a pool:** drop its entry, or let its `until` pass. If the variable holds a dropped
  pool's value, the router moves it to the fail-safe pool at start.

## What it costs in API calls

Per tick: one call for the variable's repository list, two per managed repository (queued and
in-progress runs), and one per active run for its jobs. Most answers are `304 Not Modified` and
don't count against the rate limit. A GitHub App installation gets at least 5,000 requests per
hour. With many busy repositories, raise `POLL_INTERVAL` and watch
`runner_router_errors_total{op="load"}`.
