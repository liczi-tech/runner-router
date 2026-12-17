# Contributing

Thanks for helping. Bug reports, documentation fixes and pull requests are all welcome.

## Before you start

- **Bugs:** open an issue with the router's version, its configuration (pool list and
  settings, **without** credentials) and the log lines around the problem.
- **Features:** open an issue first for anything beyond a small fix, so we can agree on the
  behaviour before you write code. The router steers production CI: predictable and boring
  beats clever.
- **Security issues:** see [SECURITY.md](SECURITY.md), not the issue tracker.

## Development

Go 1.27+, standard library only.

```bash
make test        # go test -race
make lint        # gofmt + go vet
make helm-lint   # helm lint + template (needs helm)
make image       # container image for your platform
make ci          # lint, test, helm-lint
```

A local dry run against your organization logs what it would do and writes nothing:

```bash
GITHUB_TOKEN="$(gh auth token)" GITHUB_ORG=your-org FAIL_SAFE_POOL=onprem \
  POOLS_FILE=examples/pools/self-hosted-first.json DRY_RUN=true \
  LISTEN_ADDR=127.0.0.1:18080 go run .
```

## Rules for changes

- **No third-party Go modules** without a strong reason in the pull request. Small dependency
  surface is a feature.
- **Decisions stay pure and tested.** `decide.go` (the pick) and `PlanReroutes` (re-routing)
  have no I/O. Every behaviour change comes with a test that fails without it.
- **Anything that cancels or writes re-reads first.** Keep the race guard in re-routing intact.
- **New settings** need a default that keeps today's behaviour, an entry in
  `docs/configuration.md`, the Helm values, and the Compose/Swarm examples where relevant.
- **Configuration errors fail at start**, naming the setting.
- Commit messages: [Conventional Commits](https://www.conventionalcommits.org/)
  (`feat:`, `fix:`, `docs:`, `chore:`).
- Update `CHANGELOG.md` under *Unreleased*.

By contributing you agree that your contribution is licensed under the
[Apache License 2.0](LICENSE).
