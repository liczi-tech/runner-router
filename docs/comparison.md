# Comparison

GitHub Actions has no built-in fallback from self-hosted to GitHub-hosted runners
([community discussion #20019](https://github.com/orgs/community/discussions/20019)). These are
the other ways people solve it, as of December 2026.

| | How it decides | Runs where | Per-workflow cost | Sees the queue | Moves waiting runs |
| --- | --- | --- | --- | --- | --- |
| **runner-router** | one controller sets an org variable every 15 s | your infrastructure | one `runs-on` expression | yes: queued + running jobs per pool | yes, opt-in, only unstarted runs |
| Pre-flight actions ([mikehardy/runner-fallback-action](https://github.com/mikehardy/runner-fallback-action), [lod-softworks/available-runner-action](https://github.com/lod-softworks/available-runner-action), [O-Mutt/runner-fallback-action](https://github.com/O-Mutt/runner-fallback-action)) | an extra job per run lists runners | GitHub-hosted (the extra job) | an extra job, a hosted minute, an org-admin token in every repo | idle runners only, no queue depth | no |
| Quota-driven actions ([hutch-fail/github-runner-then-fallback](https://github.com/hutch-fail/github-runner-then-fallback)) | an extra job reads billing usage | GitHub-hosted | as above, plus a billing token | no | no |
| [RelayRunner](https://github.com/relayrunner/relayrunner) | a relay job per job, answered by its service | hosted service (open source, Apache-2.0; self-hosting not the supported path) | a relay job per routed job | yes, and reserves machines | re-runs jobs whose runner failed |
| Autoscalers ([ARC](https://github.com/actions/actions-runner-controller), [terraform-aws-github-runner](https://github.com/github-aws-runners/terraform-aws-github-runner), [actions-gateway](https://github.com/actions-gateway/github-actions-gateway)) | grow one pool on demand | your infrastructure | none | within their pool | no (some re-run evicted jobs) |
| A hand-flipped org variable | a person | | one expression | no | no |

## When to choose which

- **runner-router**: you already run (or borrow) self-hosted runners, want overflow to another
  pool or GitHub-hosted without touching every workflow's structure, and want nothing outside
  your infrastructure in the CI control plane. It routes whole runs, not single jobs.
- **A pre-flight action**: a handful of repositories, one self-hosted runner, and you'd rather
  not run a service. Accept the race (two runs pick the same idle runner) and the extra job.
- **RelayRunner**: you want per-job routing across many hosted providers, a dashboard and
  laptops as runners, and are fine with a hosted service deciding where your jobs run.
- **An autoscaler**: your pool can always grow. It pairs well with runner-router: the
  autoscaler grows the pool up to its limit, and the router moves work elsewhere past it.

Corrections are welcome: open an issue or a pull request.
