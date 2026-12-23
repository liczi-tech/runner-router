# Changelog

All notable changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.3.0] - 2026-12-23

### Added

- Pool field `countOnline`, for static runners: the pool's capacity is at most the number of its
  runners online. Off by default; needs the App's organization permission *Self-hosted runners:
  Read-only*. Metric `runner_router_pool_online_runners`, Helm alert `RunnerRouterRunnersOffline`
  (#10).
- Histogram `runner_router_job_wait_seconds{pool}`: how long jobs wait from their creation to their
  start on a runner (#11).
- Re-routed runs keep their slots on the target pool reserved until GitHub lists their jobs there,
  for 60 seconds at most, so the pool isn't picked again by mistake. Metric
  `runner_router_pool_reserved_jobs` (#12).

### Changed

- A refusal by GitHub (no minutes left, a billing problem) survives a restart: the router stores
  its end in the variable `<VARIABLE_NAME>_REFUSED_UNTIL`. **Restarting the router no longer
  clears it:** delete that variable after raising the budget (#9).
- Docs: *One pool or several* says when static runners belong in one pool with a shared label; the
  setup skill asks about it (#13).
- Docs: the comparison is re-checked against each project's own docs and adds SuperCI,
  actions-runner-control and shuntman; the README says where it runs in production.

## [0.2.0] - 2026-12-18

### Added

- `VARIABLE_SCOPE=repository`: one repository variable per repository, for GitHub Free
  organizations with private repositories. Every repository the credentials see that has the
  variable is managed; the token asks for repository *Variables* only.
- API budget: `VARIABLE_WRITES_PER_HOUR` (400) and 60 writes a minute, a hold on moves back up
  the list, and `READS_PER_MINUTE` (600) read pacing.
- Refused GitHub-hosted jobs (no minutes left, a billing problem) take the GitHub-hosted pool
  out until the next UTC month; with re-routing on, the refused runs are re-run on the pool
  picked instead. Metric `runner_router_pool_refused`, Helm alert `RunnerRouterPoolRefused`.
- Pool fields `budgetCounts` (`routing` or `jobs`: running jobs × time, about what GitHub bills) and
  `budgetCarryOver` (unused budget carries over within the UTC month).
- Metrics `runner_router_scope`, `_managed_repositories`, `_repositories_lagging`,
  `_variable_writes_total`, `_rate_limit_remaining`, `_rate_limited_total`,
  `_effective_poll_seconds`, `_switch_hold_seconds`; Helm alert `RunnerRouterRepositoriesLagging`.
- `skills/runner-router-setup`: an agent skill that walks the setup end to end, with a script
  that creates the GitHub App from a manifest and a proof workflow.
- A logo: at the top of the README, and printed to stderr with the version on startup (stdout
  stays JSON logs).

### Changed

- GitHub rate-limit answers pause every call until GitHub's time; load reads are skipped while
  fewer than 100 requests remain.

## [0.1.0] - 2026-12-17

First public release.

### Added

- Routing along an ordered pool list: on every poll the organization variable points at the
  first eligible pool with `MIN_FREE` free slots, else the fail-safe pool.
- Pool load from GitHub's queued and running jobs in the managed repositories (ETag-cached), or
  from an Actions Runner Controller listener.
- Pool `until` dates, per-pool daily budgets, stall detection, blind mode, fail-safe on shutdown,
  drift correction of hand edits.
- Optional re-routing of waiting pull-request runs (cancel, re-run), with an uncached race
  guard before every cancel.
- GitHub App authentication with installation tokens narrowed to the configuration; token
  alternative (`GITHUB_TOKEN`, `GITHUB_TOKEN_FILE`).
- `POOLS_FILE`, for Docker/Swarm configs and Kubernetes ConfigMaps.
- `-healthcheck` flag, used by the image's `HEALTHCHECK`.
- Prometheus metrics, `/healthz`.
- Multi-platform image (linux/amd64, linux/arm64), Docker Compose file, Swarm stack, Helm chart
  with optional ServiceMonitor, PrometheusRule and NetworkPolicy.

[Unreleased]: https://github.com/liczi-tech/runner-router/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/liczi-tech/runner-router/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/liczi-tech/runner-router/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/liczi-tech/runner-router/releases/tag/v0.1.0
