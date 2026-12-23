# Observability

## Endpoints

`LISTEN_ADDR` (`:8080`) serves:

- `/healthz`: `200 ok` while the loop ticks; `503 loop stalled` when no tick started for
  3 × `POLL_INTERVAL` + 30 s. It does **not** fail when GitHub is unreachable: a restart
  wouldn't fix GitHub. Watch the metrics for that.
- `/metrics`: Prometheus text format.

`runner-router -healthcheck` probes `/healthz` over loopback and exits 0/1. The Dockerfile's
`HEALTHCHECK` and the Compose and Swarm files use it.

## Metrics

Per pool (label `pool`):

| Metric | Type | Meaning |
| --- | --- | --- |
| `runner_router_pool{pool,github_hosted}` | gauge | 1 for the pool new runs go to |
| `runner_router_pool_eligible` | gauge | 1 while the pool may take runs (not past `until`, not stalled, not refused, budget left) |
| `runner_router_pool_stalled` | gauge | 1 while skipped for jobs queued and none running |
| `runner_router_pool_assigned_jobs` | gauge | queued + running + reserved jobs (absent while the load can't be read) |
| `runner_router_pool_queued_jobs` | gauge | jobs waiting for a runner of the pool |
| `runner_router_pool_running_jobs` | gauge | jobs running on the pool |
| `runner_router_pool_reserved_jobs` | gauge | jobs of runs just re-run on the pool that GitHub doesn't list yet ([re-routing](rerouting.md#slots-of-moved-runs)) |
| `runner_router_pool_capacity` | gauge | jobs the pool runs at once (with `countOnline`: at most the runners online) |
| `runner_router_pool_online_runners` | gauge | runners online with the pool's labels, pools with `countOnline` only |
| `runner_router_pool_free_slots` | gauge | capacity − queued − running − reserved (negative while jobs queue) |
| `runner_router_pool_budget_used_seconds` | gauge | budget spent today (this month with `budgetCarryOver`), pools with a budget |
| `runner_router_pool_budget_seconds` | gauge | the daily budget (with `budgetCarryOver`: what the month allows up to today) |
| `runner_router_pool_refused` | gauge | 1 while GitHub refuses the pool's jobs: skipped until the next UTC month, or until `RUNS_ON_REFUSED_UNTIL` is deleted |

How long jobs wait, a histogram (`_bucket`, `_sum`, `_count`; label `pool`, buckets 5 s to 30 min):

| Metric | Type | Meaning |
| --- | --- | --- |
| `runner_router_job_wait_seconds` | histogram | from a job's creation to its start on a runner, by the pool its labels target |

It costs no extra API calls: the router counts each job once, when it first sees it on a runner in
the runs it reads anyway. So it is a **sample that misses the shortest runs**: a run that starts and
finishes between two polls is never seen, and neither is a run's last job when it starts and ends
between two polls. Jobs that started before the router did, and jobs a
partial re-run copied from the attempt before, are left out; so are jobs first seen more than 10
minutes after their start (after an outage). Without any `source: github` pool and
with re-routing off, the router reads no runs and the histogram stays empty.

```promql
# 95th percentile wait per pool, last day
histogram_quantile(0.95, sum by (pool, le) (rate(runner_router_job_wait_seconds_bucket[1d])))

# jobs queued on one pool while another has free slots
runner_router_pool_queued_jobs > 0 and runner_router_pool_free_slots <= 0
  and on() (max(runner_router_pool_free_slots and runner_router_pool_eligible == 1) > 0)
```

Router-wide:

| Metric | Type | Meaning |
| --- | --- | --- |
| `runner_router_info{variable,fail_safe,version}` | gauge | static configuration |
| `runner_router_dry_run` | gauge | 1 in dry-run mode |
| `runner_router_min_free` | gauge | `MIN_FREE` |
| `runner_router_switches_total{to}` | counter | variable changes (repository scope: pick changes), by the pool switched to |
| `runner_router_scope{scope}` | gauge | `VARIABLE_SCOPE` |
| `runner_router_managed_repositories` | gauge | repositories the router steers |
| `runner_router_repositories_lagging` | gauge | managed repositories not holding the pick yet (organization scope: 1 while the variable doesn't) |
| `runner_router_variable_writes_total` | counter | variable writes, `RUNS_ON_REFUSED_UNTIL` included |
| `runner_router_rate_limit_remaining` | gauge | `x-ratelimit-remaining` of the last answer |
| `runner_router_rate_limited_total` | counter | rate-limit answers obeyed (a pause) |
| `runner_router_effective_poll_seconds` | gauge | the poll interval in use (stretched by `READS_PER_MINUTE`) |
| `runner_router_switch_hold_seconds` | gauge | how long a move back up the list waits after a switch |
| `runner_router_errors_total{op}` | counter | failed steps: `load`, `variable`, `reroute` |
| `runner_router_last_success_timestamp_seconds` | gauge | last tick that read every pool's load |
| `runner_router_reroute_enabled` | gauge | 1 while re-routing is on |
| `runner_router_reroute_decided_total` | counter | runs chosen for a re-route (dry runs included) |
| `runner_router_reroute_cancelled_total` | counter | re-routed runs cancelled |
| `runner_router_reroute_rerun_ok_total` | counter | re-routed runs re-run |
| `runner_router_reroute_rerun_failed_total` | counter | runs left cancelled after every re-run try failed |
| `runner_router_reroute_skipped_started_total` | counter | moves dropped by the race guard |
| `runner_router_reroute_pending_reruns` | gauge | cancelled runs whose re-run is still to come |

## Alerts

The Helm chart ships these as a `PrometheusRule` (`prometheusRule.enabled=true`). For other
setups, copy them:

```yaml
groups:
  - name: runner-router
    rules:
      - alert: RunnerRouterOnGitHubHosted        # GitHub minutes are being spent
        expr: max(runner_router_pool{github_hosted="true"}) == 1
        for: 1h
      - alert: RunnerRouterPoolRefused           # GitHub refuses hosted jobs: minutes or billing
        expr: max by (pool) (runner_router_pool_refused) == 1
      - alert: RunnerRouterPoolStalled           # a pool's runners take no jobs
        expr: max by (pool) (runner_router_pool_stalled) == 1
        for: 15m
      - alert: RunnerRouterRunnersOffline        # one per pool with countOnline, 2 = its capacity
        expr: runner_router_pool_online_runners{pool="servers"} < 2
        for: 15m
      - alert: RunnerRouterBlind                 # GitHub API errors, rate limit
        expr: time() - runner_router_last_success_timestamp_seconds > 600
              or absent(runner_router_last_success_timestamp_seconds)
        for: 10m
      - alert: RunnerRouterRepositoriesLagging   # writes fail or the write budget is spent
        expr: max(runner_router_repositories_lagging) > 0
        for: 30m
      - alert: RunnerRouterRerunFailed           # a run left cancelled: re-run it by hand
        expr: increase(runner_router_reroute_rerun_failed_total[1h]) > 0
```

## Logs

JSON lines on stdout (`log/slog`). The ones worth knowing:

| `msg` | Meaning |
| --- | --- |
| `runner-router started` | the configuration it runs with |
| `adopted variable` / `adopted repository variables` | the value(s) it found at start, and the pool it starts on |
| `repository opted in` / `repository opted out` | repository scope: a repository gained or lost the variable |
| `repositories lag the pick` | repository scope: writes that failed or wait for the budget, by repository |
| `GitHub rate limit: pausing every GitHub call` / `GitHub rate-limit pause ended` | a rate-limit answer, why and until when |
| `GitHub refuses jobs on the GitHub-hosted pool …` | a refused job took the pool out: the run, until when, the `variable` that remembers it, where it is (`stored_in`) and the command to `clear` it |
| `GitHub-hosted pool skipped: a stored refusal` | the variable was found at start (or set by hand) |
| `refusal cleared: …` | the variable was deleted: the pool may take runs again |
| `ignoring a refusal that is no RFC 3339 time …` | the variable holds something else: delete it |
| `refused run: re-running it on the pool picked instead` | re-routing re-runs a refused run |
| `switching pool` | `from`, `to` and a `reason` such as `onprem 4/6 jobs (0 queued, 4 running, 2 free), the first pool with 2 free` |
| `set variable` / `dry run: would set variable` | the write (or the write it would do) |
| `router step failed` | `op` and `err`: a GitHub or listener read or write failed |
| `reroute skipped: run started` | the race guard dropped a move |
| `shutdown: variable reset to the fail-safe pool` | clean stop |

## Memory

About 60 MiB resident while managing 17 busy repositories (measured), mostly the ETag cache of
run and job listings. The shipped deployments set a 128 MiB limit with `GOMEMLIMIT=100MiB`.
Raise both together for much larger organizations.
