# Configuration

runner-router is configured with environment variables. The pool list is JSON, given inline
(`POOLS`) or as a file (`POOLS_FILE`). The router checks the whole configuration at start and
refuses to run on any error, naming each one.

## Settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `GITHUB_ORG` | required | the organization whose variable the router steers |
| `POOLS` / `POOLS_FILE` | one required | the pool list (below): inline JSON, or a path to a JSON file |
| `FAIL_SAFE_POOL` | required | a pool's `name`; must have neither `until` nor `dailyBudget` |
| `VARIABLE_NAME` | `RUNS_ON` | the variable: an organization variable with visibility `selected`, or (repository scope) each managed repository's variable |
| `VARIABLE_SCOPE` | `organization` | `organization`: one organization variable; `repository`: one variable per repository, for GitHub Free with private repositories (see [github-app.md](github-app.md)) |
| `MIN_FREE` | `2` | free slots a pool needs to be picked (at least 1) |
| `STALL_AFTER` | `5m` | jobs queued and none running this long: the pool is skipped; `0` disables |
| `BLIND_AFTER` | `5m` | how long without the current pool's load before falling back to the fail-safe pool |
| `POLL_INTERVAL` | `15s` | at least `1s` |
| `VARIABLE_REFRESH` | `5m` | how often the variable is re-read (a hand edit is put back; a deleted `<VARIABLE_NAME>_REFUSED_UNTIL` clears a [refusal](how-it-works.md#refused-by-github); repository scope: repositories that gained or lost the variable are picked up) |
| `VARIABLE_WRITES_PER_HOUR` | `400` | variable writes per hour at most (GitHub allows 500); also sets the hold, see [how-it-works.md](how-it-works.md#api-budget) |
| `READS_PER_MINUTE` | `600` | the poll interval stretches so a load pass stays within this (GitHub allows 900) |
| `DRY_RUN` | `false` | `true`: log every decision, write nothing, cancel nothing |
| `REROUTE` | `false` | `true`: re-route waiting runs, see [rerouting.md](rerouting.md) |
| `REROUTE_EVENTS` | `pull_request` | comma-separated run events that may be re-routed |
| `REROUTE_AFTER` | `60s` | minimum age of a run before it is re-routed |
| `REROUTE_PER_POLL` | `3` | runs re-routed per poll at most |
| `LISTEN_ADDR` | `:8080` | `/metrics` and `/healthz` |
| `GITHUB_API_URL` | `https://api.github.com` | REST API root (GHE.com data residency, GitHub Enterprise Server) |
| `GITHUB_APP_ID` | | GitHub App authentication, see [github-app.md](github-app.md) |
| `GITHUB_APP_INSTALLATION_ID` | | |
| `GITHUB_APP_PRIVATE_KEY_FILE` | | path to the App's PEM key (or `GITHUB_APP_PRIVATE_KEY` with the PEM itself) |
| `GITHUB_TOKEN` / `GITHUB_TOKEN_FILE` | | a token instead of the App; takes precedence over the App settings |
| `GOMEMLIMIT` | | Go's soft memory limit; set it below the container's memory limit (e.g. `100MiB` under 128 MiB) |

Durations use Go syntax: `90s`, `5m`, `4h`, `1h30m`.

Command-line flags: `-version` prints the version; `-healthcheck` probes a running router's
`/healthz` on `LISTEN_ADDR` over loopback and exits 0 when it is healthy (the image has no shell,
so Docker and Swarm health checks run the binary itself).

## The pool list

A JSON array, **most preferred first**.

| Field | Required | Meaning |
| --- | --- | --- |
| `name` | yes | unique; used in logs and the metrics' `pool` label |
| `value` | yes | the variable's exact value for this pool, JSON as `fromJSON` reads it: `"\"onprem-ci\""` or `"[\"self-hosted\",\"linux\"]"`; unique |
| `capacity` | yes | jobs the pool runs at once, above 0; with `source: listener`, `0` takes the listener's `maxRunners` |
| `countOnline` | | `true`: the capacity in use is the smaller of `capacity` and the runners online with all of the pool's labels. For static runners registered on the organization, not for ephemeral ones (ARC); small pools need `MIN_FREE=1`; needs one more permission, see [how-it-works.md](how-it-works.md#counting-online-runners) |
| `source` | | `github` (default): the managed repositories' queued and running jobs; `listener`: an ARC listener's metrics |
| `listenerMetricsUrl` | with `listener` | the listener's `/metrics` URL |
| `githubHosted` | | `true` for GitHub's machines: counts every job that targets no other pool and doesn't ask for `self-hosted`; at most one pool |
| `until` | | RFC 3339 date-time, or a date (00:00 UTC that day); from then on the pool is skipped |
| `dailyBudget` | | the pool's budget per UTC day (`4h`), see [how-it-works.md](how-it-works.md#daily-budget) |
| `budgetCounts` | | what spends `dailyBudget`: `routing` (default), the time the variable points at the pool; or `jobs`, the pool's running jobs × time (about what GitHub bills) |
| `budgetCarryOver` | | `true`: what a day leaves unused carries over to the next days of the UTC month |

The router refuses: unknown fields, duplicate names or values (including `"x"` and `["x"]`,
which target the same runners), a value that isn't a JSON string or an array of strings, two
GitHub-hosted pools, a listener pool without its URL, `countOnline` on a GitHub-hosted or listener pool, a fail-safe pool that ends or has a
budget, and `budgetCounts` or `budgetCarryOver` without `dailyBudget`.

### Writing `value`

`value` is a JSON string whose **content** is itself JSON, because that is what the variable
holds and what `fromJSON(vars.RUNS_ON)` parses:

| Workflows should get | Variable value | `value` in the pool list |
| --- | --- | --- |
| `runs-on: onprem-ci` | `"onprem-ci"` | `"\"onprem-ci\""` |
| `runs-on: [self-hosted, linux, x64]` | `["self-hosted","linux","x64"]` | `"[\"self-hosted\",\"linux\",\"x64\"]"` |
| `runs-on: ubuntu-latest` | `"ubuntu-latest"` | `"\"ubuntu-latest\""` |

In YAML (Helm values), single quotes avoid the escaping: `value: '"onprem-ci"'`.

### Examples

[`examples/pools/`](../examples/pools/):

| File | Order |
| --- | --- |
| `self-hosted-first.json` | your runners, then GitHub-hosted for up to 4 h a day |
| `borrowed-host-first.json` | a temporary server until its end date, then your runners, then GitHub-hosted |
| `static-servers.json` | two static servers in one pool, counted while online, then GitHub-hosted for the overflow |
| `github-first.json` | GitHub-hosted (included minutes) first, then your runners as the fail-safe pool |
| `arc-listener.json` | an ARC scale set measured on its listener, then GitHub-hosted |

`github-first` is the "use what you paid for, then our machines" order. Without a
`dailyBudget` on the GitHub-hosted pool, its `capacity` is the only thing that moves runs to your
runners, so set it to the concurrency you're willing to pay for.
