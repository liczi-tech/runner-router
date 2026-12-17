# Changelog

All notable changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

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

[Unreleased]: https://github.com/liczi-tech/runner-router/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/liczi-tech/runner-router/releases/tag/v0.1.0
