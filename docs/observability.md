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
| `runner_router_pool_eligible` | gauge | 1 while the pool may take runs (not past `until`, not stalled, budget left) |
| `runner_router_pool_stalled` | gauge | 1 while skipped for jobs queued and none running |
| `runner_router_pool_assigned_jobs` | gauge | queued + running jobs (absent while the load can't be read) |
| `runner_router_pool_queued_jobs` | gauge | jobs waiting for a runner of the pool |
| `runner_router_pool_running_jobs` | gauge | jobs running on the pool |
| `runner_router_pool_capacity` | gauge | jobs the pool runs at once |
| `runner_router_pool_free_slots` | gauge | capacity − queued − running (negative while jobs queue) |
| `runner_router_pool_budget_used_seconds` | gauge | routing time today (UTC), pools with a budget |
| `runner_router_pool_budget_seconds` | gauge | the pool's daily budget |

Router-wide:

| Metric | Type | Meaning |
| --- | --- | --- |
| `runner_router_info{variable,fail_safe,version}` | gauge | static configuration |
| `runner_router_dry_run` | gauge | 1 in dry-run mode |
| `runner_router_min_free` | gauge | `MIN_FREE` |
| `runner_router_switches_total{to}` | counter | variable changes, by the pool switched to |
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
      - alert: RunnerRouterPoolStalled           # a pool's runners take no jobs
        expr: max by (pool) (runner_router_pool_stalled) == 1
        for: 15m
      - alert: RunnerRouterBlind                 # GitHub API errors, rate limit
        expr: time() - runner_router_last_success_timestamp_seconds > 600
              or absent(runner_router_last_success_timestamp_seconds)
        for: 10m
      - alert: RunnerRouterRerunFailed           # a run left cancelled: re-run it by hand
        expr: increase(runner_router_reroute_rerun_failed_total[1h]) > 0
```

## Logs

JSON lines on stdout (`log/slog`). The ones worth knowing:

| `msg` | Meaning |
| --- | --- |
| `runner-router started` | the configuration it runs with |
| `adopted variable` | the value it found at start, and the pool it starts on |
| `switching pool` | `from`, `to` and a `reason` such as `onprem 4/6 jobs (0 queued, 4 running, 2 free), the first pool with 2 free` |
| `set variable` / `dry run: would set variable` | the write (or the write it would do) |
| `router step failed` | `op` and `err`: a GitHub or listener read or write failed |
| `reroute skipped: run started` | the race guard dropped a move |
| `shutdown: variable reset to the fail-safe pool` | clean stop |

## Memory

About 60 MiB resident while managing 17 busy repositories (measured), mostly the ETag cache of
run and job listings. The shipped deployments set a 128 MiB limit with `GOMEMLIMIT=100MiB`.
Raise both together for much larger organizations.
