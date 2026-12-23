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
              + jobs just re-routed there that GitHub doesn't list yet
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

### One pool or several

A run keeps its pool for the whole attempt. Split two equal servers into two pools, and a run's
later jobs wait for the busy one while the other is idle. In one pool, GitHub gives each job to any
free runner, which no per-run variable can match. So:

- **One pool with a shared label** for static runners that can do the same jobs. Give every runner
  the label, and set `capacity` to the number of runners.
- **Separate pools** when the runners differ in ways a job doesn't mind: much slower hardware, a
  host that goes away (`until`), a cost limit (`dailyBudget`).
- **Another operating system or architecture** is no pool of the same list: a job could land where
  it can't run. Give it its own variable and router ([workflows.md](workflows.md)).
- **The trade-off:** within one pool there is no order of preference. GitHub may give a job to the
  slower runner while a faster one is free. If that hurts more than waiting, use two pools.

**Actions Runner Controller:** scale sets can share jobs too. GitHub lets several have
[the same name in different runner groups](https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/deploy-runner-scale-sets#high-availability-and-automatic-failover)
and hands their jobs out arbitrarily; that is one pool, with the sum of their `maxRunners` as its
`capacity`. Scale sets with different names are separate pools, and so are pools measured with
`source: listener`, which reads one listener each.

Two static servers in one pool, then GitHub-hosted for the overflow
([`static-servers.json`](../examples/pools/static-servers.json)):

```json
[
  {"name": "servers", "value": "[\"self-hosted\",\"linux\"]", "capacity": 2, "countOnline": true},
  {"name": "github", "value": "\"ubuntu-latest\"", "capacity": 20,
   "githubHosted": true, "dailyBudget": "4h"}
]
```

Set `MIN_FREE=1` with a pool this small. With the default of 2, one busy or offline server is enough
to send new runs to GitHub-hosted while the other one is idle.

### Counting online runners

`capacity` is a fixed number: with one of two runners offline the router would still count two
slots, and runs would wait for the missing one. With **`"countOnline": true`** the capacity in use
is the smaller of `capacity` and the number of the organization's runners that are online and carry
all of the pool's labels (ignoring case). It is off by default.

- **Static runners only.** Ephemeral runners (Actions Runner Controller, just-in-time) register only
  when there is work, so an idle pool would read as zero and never get any.
- **Runners registered on the organization.** Those registered on a single repository aren't in
  that list, so they don't count.
- **`MIN_FREE` still applies:** two servers with one offline have a capacity of 1, which the default
  `MIN_FREE` of 2 never picks. Use `MIN_FREE=1` for small pools.
- **No runner online:** the pool has no free slots, and the pick skips it. The fail-safe pool still
  takes runs when nothing else qualifies.
- **A failed read** (or a missing permission) never takes a pool out: the router keeps the last
  count, or uses `capacity` when there is none yet, and counts the error in
  `runner_router_errors_total{op="load"}`.
- **A runner with the labels of two pools** counts in both.

It costs one read per poll and 100 runners, and needs the App's organization permission
*Self-hosted runners: Read-only* ([github-app.md](github-app.md#create-the-github-app)).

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
    and not refused(pool)                        # by GitHub: no minutes left, a billing problem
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

`dailyBudget` caps the pool per UTC day. Once spent, the pool is skipped until 00:00 UTC and
runs go down the list instead. What spends it, `budgetCounts`:

- **`routing`** (default): the time the variable points at the pool. Not billed minutes: 4 h
  of routing to `ubuntu-latest` can start many jobs that run longer, and with the pool first in
  the list an idle day spends it too.
- **`jobs`**: the pool's running jobs × time, an approximation of what GitHub bills. The router
  counts from its polls: it misses GitHub's rounding of each job up to the minute, the
  Windows and macOS multipliers, jobs in repositories it doesn't manage, and polls whose load
  can't be read. Leave a margin. An idle day spends nothing.

With **`budgetCarryOver: true`** what a day leaves unused carries over to the next days of the
UTC month: by the end of day *d* the pool may have spent `dailyBudget` × *d*, so a day without
CI leaves two days' budget for the next one. The month starts again at zero.

Usage is kept in memory. A restart starts today's budget at zero; with carry-over it assumes
the days before were spent (the router never overspends, but forgets the carry-over).

```json
{"name": "github", "value": "\"ubuntu-latest\"", "capacity": 2, "githubHosted": true,
 "dailyBudget": "1h", "budgetCounts": "jobs", "budgetCarryOver": true}
```

That pool spends about 31 h of Linux job time a month at most, a margin under GitHub Free's
2,000 minutes. Keep a spending limit on the GitHub account as the hard backstop.

### Refused by GitHub

When the account has no GitHub-hosted minutes left and no budget to pay for more, or a payment
failed, GitHub doesn't queue hosted jobs: it fails them at once, with no runner and no step
("The job was not started because recent account payments have failed or your spending limit
needs to be increased"). The pool's load reads empty, so on load alone the router would keep
sending runs there.

While runs go to the GitHub-hosted pool, and for 15 minutes after, the router also reads the
managed repositories' failed runs of the last 15 minutes (ETag-cached): a run fails only once
its other jobs settle, sometimes minutes after its refused job. A job of the pool that failed within a minute of its
creation, on no runner and with no step, takes the pool out **until 00:00 UTC on the 1st of
next month** (when included minutes reset). A refusal from before the month turned doesn't count.
`runner_router_pool_refused` shows it. A refused pool that is also the fail-safe pool still
takes runs when nothing else qualifies: there is nowhere else to send them.

**A restart doesn't clear it.** The router stores the refusal's end on GitHub, in an Actions
variable named after the one it steers, `<VARIABLE_NAME>_REFUSED_UNTIL` (`RUNS_ON_REFUSED_UNTIL`),
and reads it before its first pick. Organization scope: an organization variable visible to no
repository. Repository scope: a variable in the repository whose job was refused; one in any
managed repository counts. The log line of the refusal says where it is.

**After raising the budget, delete that variable:**

```bash
gh api -X DELETE orgs/YOUR_ORG/actions/variables/RUNS_ON_REFUSED_UNTIL         # organization scope
gh api -X DELETE repos/YOUR_ORG/REPO/actions/variables/RUNS_ON_REFUSED_UNTIL   # repository scope
```

The router notices within `VARIABLE_REFRESH`. Jobs refused before that don't take the pool out
again; a new one does. Don't restart the router to speed it up: one restarted within 15 minutes of
the last refused job learns the refusal from that job again. Once the month has turned the router deletes the
variable itself. In dry-run mode it reads the variable but never writes it, so a refusal it finds
itself lasts until it restarts.

With [re-routing](rerouting.md) on, each refused run (attempt 1, an event in `REROUTE_EVENTS`)
is re-run once the variable (in repository scope, its repository's variable) holds the pool
picked instead, so the CI run lands there instead of staying red. It is never re-run onto the
refused pool.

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
  Repository scope: it starts on the pool most managed repositories hold.
- **Managed repositories:** organization scope, those on the variable's repository list
  (visibility `selected`); repository scope, those the credentials see that have the variable.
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

Per tick: one call for the variable's repository list (organization scope), two per managed
repository (queued and in-progress runs), and one per active run for its jobs. Most answers are
`304 Not Modified` and don't count against the rate limit. A GitHub App installation gets at
least 5,000 requests per hour. Repository scope adds, every `VARIABLE_REFRESH`, one list of the
installation's repositories and one variable list per repository (ETag-cached).

On top, when they apply: one read of the runner list per poll and 100 runners (`countOnline`); one
read of failed runs per managed repository and poll, plus one per such run, while runs go to the
GitHub-hosted pool and for 15 minutes after; and one read of the stored refusal per
`VARIABLE_REFRESH` (organization scope).

### Rate limits

The router obeys GitHub's answers: a `403`/`429` with `retry-after`, or with
`x-ratelimit-remaining: 0`, pauses **every** call until the time GitHub gives
(`retry-after` seconds, else `x-ratelimit-reset`); a secondary limit without either waits 1
minute, doubling up to 64 minutes. A `403` for a missing permission is an error, not a pause. While
fewer than 100 requests remain, load reads are skipped, so the blind rule decides, and the
writes that keep the variable right still go through. `runner_router_rate_limit_remaining` and
`runner_router_rate_limited_total` show it.

### API budget

A switch costs one write per managed repository (N; 1 in organization scope). GitHub allows 500
variable writes an hour and 80 a minute; the router keeps to `VARIABLE_WRITES_PER_HOUR` (400)
and 60 a minute, and a write over the budget waits for the next poll
(`runner_router_repositories_lagging`). The reset on shutdown ignores the hourly budget and
uses GitHub's 80 a minute; above 80 managed repositories it is partial, and the log names the
repositories to set by hand. A rate-limit pause spends no budget.

- **Hold:** a move *back up* the list waits N × 3600 / `VARIABLE_WRITES_PER_HOUR` seconds after
  the last switch, so moves back up spend at most the hourly budget. A move down (the pool is full, stalled,
  out of budget or past `until`) never waits.
- **Read pacing:** the poll interval stretches to (2 × N + active runs) / `READS_PER_MINUTE`
  minutes when that is longer than `POLL_INTERVAL`.

| Managed repositories | Writes per switch | Hold | Poll (≈5 active runs, 15 s set) |
| --- | --- | --- | --- |
| 1 | 1 | 9 s | 15 s |
| 10 | 10 | 1.5 min | 15 s |
| 20 | 20 | 3 min | 15 s |
| 50 | 50 | 7.5 min | 15 s |
| 100 | 100 | 15 min | 21 s |
| 300 | 300 (5 min at 60/min) | 45 min | 61 s |

With `runner_router_effective_poll_seconds` and `runner_router_switch_hold_seconds` you see the
values in use.
