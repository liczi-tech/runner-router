# Re-routing waiting runs

Off by default (`REROUTE=false`).

## Why

GitHub reads `vars` when a run is created. A run created while the variable pointed at a pool
that is now full stays queued on that pool, even though the router has since moved new runs to
a pool with room. Re-routing moves such a run: it cancels the run and re-runs it, and the new
attempt reads the variable again. In repository scope a run is re-routed only once its own
repository's variable holds the target's value.

Runs GitHub refused on the GitHub-hosted pool (no minutes left, a billing problem) are re-run
the same way, without a cancel: see [Refused by GitHub](how-it-works.md#refused-by-github).

```mermaid
sequenceDiagram
    autonumber
    participant R as runner-router
    participant GH as GitHub API
    R->>GH: PATCH RUNS_ON = target pool (same poll, first)
    R->>GH: GET run + jobs, uncached (race guard)
    alt still attempt 1, queued, no job started
        R->>GH: POST /runs/{id}/cancel
        R->>GH: GET run until completed (≤ 30 s)
        R->>GH: POST /runs/{id}/rerun
        GH-->>GH: attempt 2 reads vars.RUNS_ON → target pool
    else anything started
        R-->>R: drop it ("reroute skipped: run started")
    end
```

## Which runs move

All of these, every poll:

- **Attempt 1.** A run moves at most once, and a run someone re-ran by hand is never touched.
- **An event in `REROUTE_EVENTS`** (default `pull_request`). Runs on the default branch can
  deploy, and a re-run goes to the back of its concurrency group, so `push` stays out unless
  you add it.
- **Every job still queued.** No job in progress, completed, or `waiting` for an environment
  approval, and none assigned a runner. A run with no jobs yet is skipped. A half-done `needs:`
  chain counts as started.
- **All its jobs target one self-hosted pool that has no free slot**, and the run has existed
  for at least `REROUTE_AFTER` (60 s).
- **The target pool** (the router's current pick, eligible, measured) **has free slots for all
  of the run's queued jobs.** Its free slots are spent as runs are scheduled, oldest run first,
  at most `REROUTE_PER_POLL` (3) per poll.

The target may be the GitHub-hosted pool when that is the pick.

## The race guard

The decision uses the poll's reads, which may come from the ETag cache. **Immediately before
each cancel** the router re-reads the run and its jobs uncached and drops the move unless the
run is still `queued`, attempt 1, and every job is still queued with no runner (`runner_id`,
`runner_name`) and no `started_at` later than its `created_at`. (GitHub fills `started_at` of a
queued job with its `created_at`, so a non-empty `started_at` alone proves nothing.) A dropped
move is logged as `reroute skipped: run started`, counted in
`runner_router_reroute_skipped_started_total`, and never retried.

A run is therefore cancelled only while it is waiting for a runner, never once any of it runs.

## Slots of moved runs

GitHub's lists lag behind a re-run, so the next poll may not see the moved jobs yet and the target
would look emptier than it is. After a successful re-run the router therefore **reserves** the
run's jobs on the target pool: those the new attempt doesn't show yet count as assigned, for the
pick and for further moves. A pool with 6 slots that got 5 moved jobs, of which GitHub shows 2, has
1 free slot, not 4.

A reservation ends once the new attempt shows as many jobs as were moved, or after 60 seconds (a
short run may be done by then). Runs GitHub refused reserve their refused jobs the same way.
Reserved jobs don't count as queued, so they never make a pool look stalled. A pool measured with
`source: listener` needs no reservation: its listener knows the jobs at once.
`runner_router_pool_reserved_jobs` shows them.

## When a re-run fails

A run is cancelled at most once. If the re-run call fails, it's retried on the next polls (the
re-run only). After 3 failed tries the router logs an error naming the run, counts it in
`runner_router_reroute_rerun_failed_total`, and leaves it cancelled for a person:

```bash
gh run rerun <run-id> --repo <org>/<repo>
```

The memory of pending re-runs is in-process. A router stopped between a cancel and its re-run
logs the runs it leaves cancelled when it shuts down.

## The risk you accept

Re-routing needs the App's **Actions: Read and write** on the managed repositories. A token
with that permission can cancel and re-run **any** workflow there, including deployments. The
router only uses it as described above, but a stolen App key could do more. Keep the key in a
secret manager, mount it only into the router, and turn re-routing on only if waiting runs hurt.
With `REROUTE=false` the router doesn't even request Actions *write* for its tokens.

## Turning it on

1. Raise the App's *Actions* permission to *Read and write*; an organization owner accepts it on
   the installation ([github-app.md](github-app.md#raising-a-permission-later)).
2. `DRY_RUN=true REROUTE=true`: each decision is logged once (`dry run: would re-route run (cancel, then re-run)`) and
   counted in `runner_router_reroute_decided_total`. Nothing is cancelled.
3. `DRY_RUN=false`. The kill switch is `REROUTE=false`.
