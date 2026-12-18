# Comparison

GitHub Actions has no built-in fallback from self-hosted to GitHub-hosted runners
([community discussion #20019](https://github.com/orgs/community/discussions/20019)). These are
the other ways people solve it, as of December 2026.

| | How it decides | Runs where | Per-workflow cost | Sees the queue | Moves waiting runs |
| --- | --- | --- | --- | --- | --- |
| **runner-router** | one controller sets an org variable, or one per repository, every 15 s | your infrastructure | one `runs-on` expression | yes: queued + running jobs per pool | yes, opt-in, only unstarted runs |
| Pre-flight actions ([mikehardy/runner-fallback-action](https://github.com/mikehardy/runner-fallback-action), [lod-softworks/available-runner-action](https://github.com/lod-softworks/available-runner-action), [O-Mutt/runner-fallback-action](https://github.com/O-Mutt/runner-fallback-action)) | an extra job per run lists runners (lod-softworks can dispatch a probe run instead) | GitHub-hosted (the extra job) | an extra job and a hosted minute per run, and a token that can list runners: `admin:org` for org runners in the runner-fallback-action forks; lod-softworks needs runner read, or no extra token in its probe mode | idle runners only, no queue depth | no |
| Quota-driven actions ([hutch-fail/github-runner-then-fallback](https://github.com/hutch-fail/github-runner-then-fallback)) | an extra job reads the org's billing usage: GitHub-hosted below a share of the included minutes, then Blacksmith, then Jog | GitHub-hosted | an extra job and a hosted minute per run, and a classic token with `admin:org` for billing usage | no | no |
| Heartbeat routing ([shuntman](https://github.com/shuntman/shuntman)) | each of your machines writes a heartbeat to a repository variable; a `route` job per run reads it | GitHub-hosted (the `route` job); private repositories of a personal account only | a `route` job and a hosted minute per run, no token in the repository | no: hosted only when no machine has a fresh heartbeat, busy machines queue jobs | no |
| Quota-aware supervisor ([kodifydev/actions-runner-control](https://github.com/kodifydev/actions-runner-control)) | a scheduled workflow, about every 5 minutes, sets a repository variable from billing usage and runner state: GitHub-hosted until the included minutes run low, then a self-hosted VPS if a runner is online and idle | GitHub-hosted (scheduled workflow in a control repository) | a `runs-on` expression, workflows rewritten by its migration tool, a GitHub App, enrollment per repository | queued jobs and online, idle runners | yes, for opted-in jobs on their first attempt: cancels a stalled or overflowing run with no job started and re-runs it on GitHub-hosted |
| [RelayRunner](https://github.com/relayrunner/relayrunner) | a relay job per job, answered by its service | hosted service (source open, Apache-2.0) | a relay job per routed job (it runs no steps and bills no minutes) | yes: running and queued jobs; waiting jobs take free machine slots in order | partly: a job a hosted provider doesn't start is ended and routed again once the run finishes; opt-in re-runs of jobs whose runner failed |
| [SuperCI](https://github.com/supercorp-ai/superci) | its control plane starts a machine per job at the first provider in your order with room (AWS spot, AWS on-demand, Cloudflare, Modal) | your cloud account | a `superci` label in `runs-on` | yes: jobs at once and monthly budget per provider; jobs wait until a provider has room | not needed (a job gets its machine only once one has room); re-runs jobs whose Modal Function was preempted |
| Autoscalers ([ARC](https://github.com/actions/actions-runner-controller), [terraform-aws-github-runner](https://github.com/github-aws-runners/terraform-aws-github-runner), [actions-gateway](https://github.com/actions-gateway/github-actions-gateway)) | grow one pool on demand | your infrastructure | none | within their pool | no (actions-gateway re-runs jobs the cluster disrupted) |
| A hand-flipped org variable | a person | | one expression | no | no |

## When to choose which

- **runner-router**: you already run (or borrow) self-hosted runners, want overflow to another
  pool or GitHub-hosted without touching every workflow's structure, and want nothing outside
  your infrastructure in the CI control plane. It routes whole runs, not single jobs.
- **A pre-flight action**: a handful of repositories, one self-hosted runner, and you'd rather
  not run a service. Accept the race (two runs pick the same idle runner) and the extra job.
- **shuntman**: private repositories on a personal account, and Macs or Linux machines you own
  that should take the jobs while they're awake. It falls back when no machine is awake, not
  when they're busy.
- **actions-runner-control**: one self-hosted VPS next to GitHub-hosted runners, with the
  included minutes spent first and no server of your own for the supervisor. Its README lists
  activation steps that are still open.
- **RelayRunner**: you want per-job routing across many hosted providers, a dashboard and
  laptops as runners, and are fine with a hosted service deciding where your jobs run.
- **SuperCI**: you'd rather start a fresh machine per job in your own AWS, Cloudflare or Modal
  account than keep a pool. Its order holds only those providers; a job runs on GitHub-hosted
  runners when its `runs-on` names them.
- **An autoscaler**: your pool can always grow. It pairs well with runner-router: the
  autoscaler grows the pool up to its limit, and the router moves work elsewhere past it.

Corrections are welcome: open an issue or a pull request.
