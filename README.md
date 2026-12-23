# runner-router

```text
             ██████╗ ██╗   ██╗███╗   ██╗███╗   ██╗███████╗██████╗
             ██╔══██╗██║   ██║████╗  ██║████╗  ██║██╔════╝██╔══██╗
      ┏━━━▶  ██████╔╝██║   ██║██╔██╗ ██║██╔██╗ ██║█████╗  ██████╔╝
      ┃      ██╔══██╗██║   ██║██║╚██╗██║██║╚██╗██║██╔══╝  ██╔══██╗
      ┃      ██║  ██║╚██████╔╝██║ ╚████║██║ ╚████║███████╗██║  ██║
      ┃      ╚═╝  ╚═╝ ╚═════╝ ╚═╝  ╚═══╝╚═╝  ╚═══╝╚══════╝╚═╝  ╚═╝
  ●━━━┫
      ┃      ██████╗  ██████╗ ██╗   ██╗████████╗███████╗██████╗
      ┃      ██╔══██╗██╔═══██╗██║   ██║╚══██╔══╝██╔════╝██╔══██╗
      ┃      ██████╔╝██║   ██║██║   ██║   ██║   █████╗  ██████╔╝
      ┗━━━▶  ██╔══██╗██║   ██║██║   ██║   ██║   ██╔══╝  ██╔══██╗
             ██║  ██║╚██████╔╝╚██████╔╝   ██║   ███████╗██║  ██║
             ╚═╝  ╚═╝ ╚═════╝  ╚═════╝    ╚═╝   ╚══════╝╚═╝  ╚═╝
```

**Overflow for self-hosted GitHub Actions runners, with no extra job in your workflows and no
third-party service.**

runner-router keeps one organization variable, `RUNS_ON`, pointed at the first runner pool in
your preference list that has room. Workflows read it in `runs-on`:

```yaml
jobs:
  test:
    runs-on: ${{ fromJSON(vars.RUNS_ON || '"ubuntu-latest"') }}
```

Your own runners take the work while they have free slots. When they're full, down or past
their end date, new runs go to the next pool: another self-hosted pool, or GitHub-hosted
runners within a daily budget. When room comes back, new runs go back too. Optionally, runs
that are still waiting on a full pool are moved, but only while none of their jobs has started.

It is one small Go binary (standard library only) that runs as a single container on Docker,
Docker Swarm or Kubernetes.

## The problem

GitHub Actions has no "self-hosted if available, otherwise hosted". A job's `runs-on` is a
label match, not a scheduler:

- A job for `[self-hosted, linux]` **waits** while all your runners are busy, and waits up to
  24 hours if they're offline. It never spills over.
- A runner group can't mix your runners with the standard GitHub-hosted ones.
- Since mid-2025, a self-hosted runner labelled `ubuntu-latest` no longer receives hosted
  `ubuntu-latest` jobs, so that old overflow trick is gone.
- Autoscalers (Actions Runner Controller, terraform-aws-github-runner) grow **one** pool up to a
  hard limit. Past that limit, jobs still wait.

The usual workaround is a "pick a runner" job at the start of every workflow that asks the API
whether a runner is idle. That costs a hosted minute and a token with org-admin rights in every
repository, and it races: two runs see the same idle runner and both pick it. It also can't
see how many jobs are already queued.

## How runner-router solves it

```mermaid
sequenceDiagram
    autonumber
    participant R as runner-router
    participant GH as GitHub API
    participant W as New workflow run
    loop every 15 s
        R->>GH: queued + running jobs per pool (managed repos, ETag-cached)
        R->>R: pick = first eligible pool with ≥ MIN_FREE free slots
        R->>GH: PATCH org variable RUNS_ON = pick (only when it changes)
    end
    W->>GH: run created
    GH-->>W: vars.RUNS_ON snapshot → every job of the run targets that pool
```

Each poll, in pseudocode:

```text
for pool in POOLS (most preferred first):
    skip if past pool.until
    skip if pool.dailyBudget is spent for today (UTC)
    skip if stalled: jobs queued and none running for STALL_AFTER (its runners are down)
    skip if GitHub refuses its jobs: no hosted minutes left, or a billing problem
    skip if its load could not be read
    if pool.capacity - (queued + running jobs) >= MIN_FREE: RUNS_ON = pool; done
RUNS_ON = FAIL_SAFE_POOL            # nothing has room: runs queue on the pool you trust
```

- **No pre-flight job and no per-repo token.** Workflows add one expression. The router is the
  only thing holding credentials.
- **It counts jobs, not idle runners.** Load comes from GitHub's queued and in-progress jobs for
  each pool's labels, so a pool with 6 runners and 16 queued jobs reads as full. (Autoscaler
  listener metrics stop at the runner limit and can't show that backlog.)
- **N pools, in order.** Borrowed or temporary hosts expire on their `until` date. GitHub-hosted
  runners are capped by a daily budget. Dead pools are skipped automatically.
- **It fails safe.** On shutdown, a crash, or 5 minutes without data, the variable goes to the
  fail-safe pool (never one that expires or costs money), and a hand edit is put back.
- **Re-routing waiting runs (optional).** GitHub snapshots `vars` when a run is created, so a
  run already queued on a full pool stays there. With `REROUTE=true` the router cancels and
  re-runs such pull-request runs on the new pick, but only first attempts in which no job has
  started, re-checked uncached right before the cancel.

Details: [how it works](docs/how-it-works.md).

## Quick start

Using an AI coding agent? Point it at [skills/runner-router-setup](skills/runner-router-setup/SKILL.md):
it walks the setup below with you and proves it with real jobs.

1. **Create a GitHub App** with organization *Variables: read and write* and repository
   *Actions: read*, install it on your organization, and download a private key.
   See [docs/github-app.md](docs/github-app.md).
2. **Create the organization variable** with the repositories it should manage:

   ```bash
   gh api -X POST orgs/YOUR_ORG/actions/variables \
     -f name=RUNS_ON -f value='"onprem-ci"' -f visibility=selected \
     -F 'selected_repository_ids[]=123456789'
   ```

3. **Point the workflows at it**, keeping today's label as the fallback:

   ```yaml
   runs-on: ${{ fromJSON(vars.RUNS_ON || '"ubuntu-latest"') }}
   ```

   See [docs/workflows.md](docs/workflows.md) for what to leave out (deploys holding
   credentials, macOS, arm64).
4. **Describe your pools**, most preferred first ([more examples](examples/pools/)). Runners that
   can do the same jobs belong in one pool:
   [one pool or several](docs/how-it-works.md#one-pool-or-several).

   ```json
   [
     {"name": "onprem", "value": "\"onprem-ci\"",     "capacity": 6},
     {"name": "github", "value": "\"ubuntu-latest\"", "capacity": 20,
      "githubHosted": true, "dailyBudget": "4h"}
   ]
   ```

5. **Run it with `DRY_RUN=true` first.** It logs what it would set and writes nothing. For a
   first look your own token is enough, if it may read organization variables (for the `gh`
   CLI: `gh auth refresh -s admin:org`); in production use the App:

   | Platform | Guide |
   | --- | --- |
   | Docker / Compose | [docs/deploy-docker.md](docs/deploy-docker.md) |
   | Docker Swarm | [docs/deploy-swarm.md](docs/deploy-swarm.md) |
   | Kubernetes (Helm) | [docs/deploy-kubernetes.md](docs/deploy-kubernetes.md) |

   ```bash
   docker run --rm -e DRY_RUN=true -e GITHUB_ORG=your-org -e FAIL_SAFE_POOL=onprem \
     -e GITHUB_TOKEN="$(gh auth token)" -e POOLS="$(cat pools.json)" \
     docker.io/liczitech/runner-router:0.3.0
   ```

## Is it for you?

**Good fit:**

- An organization with self-hosted runners (ARC, VMs, bare metal, a borrowed server) that wants
  overflow instead of queues.
- GitHub Free organizations with private repositories: `VARIABLE_SCOPE=repository` steers one
  variable per repository, since organization variables don't reach them on Free.
- A team that wants to spend included GitHub minutes first and fall back to its own runners, or
  the other way round.
- Teams that keep the CI control plane in-house for compliance reasons (NIS2, ISO 27001): no
  SaaS sees your jobs and no third party can route them.

**Not a fit, or not yet:**

- **Per-job placement.** The router steers whole runs, organization-wide: every job of a run
  lands on the pool the variable named when the run was created. A burst of runs created
  between two polls (15 s) can overshoot a pool by a few jobs.
- **Several pools of different OSes or architectures behind one variable.** Use one variable
  (and one router) per family, e.g. `RUNS_ON` for Linux x64 and `RUNS_ON_ARM` for arm64.
- **Stopping a job that is already running.** Routing happens before a job starts. If a runner
  dies mid-job, the job fails as usual.

How it compares with the alternatives (pre-flight actions, RelayRunner, SuperCI, autoscalers):
[docs/comparison.md](docs/comparison.md).

## Documentation

| | |
| --- | --- |
| [How it works](docs/how-it-works.md) | the pick, free slots, stalls, budgets, blind mode, fail-safe |
| [Configuration](docs/configuration.md) | every setting and pool field |
| [GitHub App and variable](docs/github-app.md) | permissions, installation, token alternative |
| [Workflows](docs/workflows.md) | adopting `RUNS_ON`, exemptions, pitfalls |
| [Re-routing waiting runs](docs/rerouting.md) | the rules, the race guard, the risk |
| [Observability](docs/observability.md) | metrics, alerts, logs |
| [Deploy: Docker](docs/deploy-docker.md) · [Swarm](docs/deploy-swarm.md) · [Kubernetes](docs/deploy-kubernetes.md) | |
| [Comparison](docs/comparison.md) | other ways to solve this |
| [Security](SECURITY.md) | threat model, reporting a vulnerability |
| [Releasing](docs/releasing.md) | for maintainers: image, chart, registry |

## Origin

runner-router started as an internal tool. Since December 2026 it has routed production CI in
three GitHub organizations:

- a Team-plan organization with about two dozen repositories, on the organization variable;
- a Free-plan organization with private repositories, on repository variables
  (`VARIABLE_SCOPE=repository`);
- a small team's organization.

From 2 to 18 December 2026, the repositories it manages in the first two ran about 1,350
workflow runs (3,500 jobs, about 150 job-hours), split roughly evenly between self-hosted pools
and GitHub-hosted runners.

It is maintained by [Liczi Tech](https://liczi.tech).

## License

[Apache License 2.0](LICENSE). Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md).
