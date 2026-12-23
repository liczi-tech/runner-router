---
name: runner-router-setup
description: Use when a user wants to set up, configure, deploy or debug runner-router (GitHub Actions overflow across runner pools via a RUNS_ON variable). Walks the setup end to end and proves it works.
---

# Set up runner-router

runner-router keeps a variable, `RUNS_ON`, pointed at the first runner pool in the user's list
that has room. Workflows read it in `runs-on`. You help the user go from nothing to a router
that has proven, with real jobs, that it moves runs down their pool list and back.

The docs in this repository are the reference; this skill is the order of work and the traps.
Read `docs/configuration.md`, `docs/how-it-works.md` and `docs/github-app.md` before deciding
anything they cover.

## Ground rules

- **Never ask for, print or paste a secret.** The App's private key stays a file (mode 0600)
  that goes straight into a Kubernetes secret, a Compose secret file or a Swarm secret.
- **`DRY_RUN=true` first**, live only after the user has seen the decisions it logs.
- **One router per variable.** Two would fight over it.
- The user decides the pool order, the fail-safe pool and anything that spends money (GitHub
  minutes). Recommend, then ask.

## 1. Gather the facts

Ask, or read with `gh` where the user's token allows:

| Fact | How to find it |
| --- | --- |
| Organization and its plan | `gh api orgs/ORG --jq .plan.name` (`free`, `team`, `enterprise`) |
| Repositories to steer, private or public | `gh repo list ORG --json name,visibility,isArchived` |
| Self-hosted runners and their labels | `gh api orgs/ORG/actions/runners --jq '.runners[] \| [.name,.status,([.labels[].name]\|join(","))]'` |
| Which self-hosted runners are interchangeable | the user: can they do the same jobs at about the same speed? |
| Pool order, most preferred first | the user: e.g. GitHub-hosted → own server → laptop |
| Fail-safe pool | the pool the user trusts most; no `until`, no `dailyBudget` |
| Hosted minutes left this month | `gh api "organizations/ORG/settings/billing/usage/summary"` (org admin) |
| Where it runs | Kubernetes (Helm), Docker Compose, or Swarm |

A pool is one label set: every runner that should take a pool's jobs carries the pool's
labels. `capacity` = how many jobs those runners run at once (usually the runner count).

**Ask whether the runners are interchangeable before you propose separate pools.** Those that are
belong in one pool with a shared label: a run keeps its pool, so with two pools its later jobs wait
for one runner while the other is idle. Separate pools are for much slower hardware, an end date or
a cost limit; another OS or architecture needs its own variable and router. See *One pool or several* in
`docs/how-it-works.md`.

## 2. Choose the scope

- **Team / Enterprise, or public repositories:** `VARIABLE_SCOPE=organization`. One
  organization variable with visibility `selected`; its repository list is the managed set.
- **GitHub Free with private repositories:** `VARIABLE_SCOPE=repository`. Organization
  variables don't reach private repositories on Free. The router writes each repository's own
  `RUNS_ON`; every repository the App is installed on that has the variable is managed.

## 3. Point the workflows at the variable

In every job that may move, in each managed repository:

```yaml
runs-on: ${{ fromJSON(vars.RUNS_ON || '"ubuntu-latest"') }}
```

Leave out jobs that must stay put (deploys that hold credentials, macOS, arm64): see
`docs/workflows.md`. Steps that differ by runner branch on `runner.environment`
(`github-hosted` or `self-hosted`). This is a change in the user's repositories: propose it as
a PR there.

## 4. Create the GitHub App

```bash
python3 skills/runner-router-setup/scripts/create-github-app.py --org ORG --scope repository
```

It opens a local page; the user clicks **Create on GitHub**, then installs the App:
repository scope on exactly the repositories to steer, organization scope on the organization.
Defaults: **Actions: read and write** (write re-runs runs GitHub refused and re-routes stuck
ones, used only while `REROUTE=true`) and Variables: read and write (`actions_variables` for
repository scope, `organization_actions_variables` for organization scope). No webhook. For pools with `countOnline`
the user adds the organization permission *Self-hosted runners: Read-only* by hand.

It writes `~/.runner-router/github-app.pem` and `github-app.json` (0600, outside any git
checkout) and prints
`GITHUB_APP_ID`. Get `GITHUB_APP_INSTALLATION_ID` with the `gh api orgs/ORG/installations`
line it prints.

Traps:

- The permission is **`actions_variables`**, not `variables`. A manifest asking for
  `variables` is rejected: "Default permission records resource is not included in the list".
- A permission raised later must be **accepted** on the installation (organization settings
  → GitHub Apps → the App → review request) before tokens get it.
- Right after installing, variable writes can answer `500` for several minutes. The router
  retries every poll; don't debug it before ten minutes have passed.

## 5. Create the variable

- **Repository scope:** create `RUNS_ON` in each repository to steer, with the fail-safe
  pool's value. That is the opt-in; deleting it opts out.
  `gh api -X POST repos/ORG/REPO/actions/variables -f name=RUNS_ON -f value='["self-hosted","linux"]'`
- **Organization scope:** see `docs/github-app.md` (visibility `selected`). A repository
  variable of the same name overrides it and silently takes that repository away.

## 6. Write the pool list

Most preferred first; `value` is the variable's exact JSON (`docs/configuration.md`,
*Writing `value`*). Example: GitHub-hosted first on GitHub Free, then own servers:

```json
[
  {"name": "github", "value": "\"ubuntu-latest\"", "capacity": 2, "githubHosted": true,
   "dailyBudget": "1h", "budgetCounts": "jobs", "budgetCarryOver": true},
  {"name": "server", "value": "[\"self-hosted\",\"server\"]", "capacity": 2},
  {"name": "laptop", "value": "[\"self-hosted\",\"laptop\"]", "capacity": 1}
]
```

with `FAIL_SAFE_POOL=server` and `MIN_FREE=1` for small pools. `server` and `laptop` are separate
because the laptop is slower and often off; two equal servers would share one pool.

GitHub-hosted on GitHub Free:

- **Minutes:** Free gives private repositories 2,000 Linux minutes a month. `budgetCounts: jobs` counts only running jobs, and `budgetCarryOver` lets a quiet day's budget go to a busy one. `1h` a day stays near 31 h a month.
- **When they run out:** with a $0 Actions budget, GitHub *refuses* hosted jobs instead of queueing them. The router notices the first refused job and skips the pool until the 1st. With `REROUTE=true` it re-runs the refused run on the next pool.
- **Check first:** look at the month's usage before putting GitHub-hosted first.

## 7. Deploy, dry run first

Follow the platform guide: `docs/deploy-kubernetes.md`, `docs/deploy-docker.md` or
`docs/deploy-swarm.md`. Set `VARIABLE_SCOPE`, the pool list, `FAIL_SAFE_POOL`, the App
settings and `DRY_RUN=true`. Put the key in the platform's secret, from the file:

```bash
kubectl -n runner-router create secret generic runner-router-github-app \
  --from-literal=app-id=APP_ID --from-literal=installation-id=INSTALLATION_ID \
  --from-file=private-key=$HOME/.runner-router/github-app.pem
```

On startup the router prints its logo and version on stderr, then JSON logs on stdout. Check:

- `runner-router started` shows the scope, the pools in order, the fail-safe pool;
- `adopted repository variables` (or `adopted variable`) lists the managed repositories:
  exactly the ones intended;
- `dry run: would set variable` lines name the pool it would pick, and why.

Then go live (`DRY_RUN=false`) and turn on `REROUTE=true` when the user agrees: it also
cancels and re-runs pull-request runs stuck on a full pool.

## 8. Prove it with real jobs

Add `assets/runner-router-proof.yml` to one managed repository on a branch named
`runner-router-proof` (it only sleeps and prints the runner). Push the branch: GitHub can only
dispatch a workflow that has run once or is on the default branch. Then fill the pools in
order:

```bash
gh workflow run runner-router-proof.yml -R ORG/REPO --ref runner-router-proof -f jobs='[1,2]' -f seconds=240
sleep 45   # the router sees the first pool full and repoints RUNS_ON
gh workflow run runner-router-proof.yml -R ORG/REPO --ref runner-router-proof -f jobs='[1]' -f seconds=120
gh api repos/ORG/REPO/actions/runs/RUN_ID/jobs --jq '.jobs[] | [.name, .runner_name, (.labels | join(","))] | @tsv'
```

Done when each step's jobs ran on the expected pool's runners, the router logged `switching
pool` for each move, it went back up when the runners freed, and stopping it logged the
reset to the fail-safe pool. Show the user that evidence.

## Troubleshooting

| Symptom | Cause, fix |
| --- | --- |
| `403` on token or variable calls | a permission missing or not accepted on the installation (step 4) |
| A repository isn't managed | the App isn't installed on it, it has no `RUNS_ON`, or it is archived |
| Hosted jobs fail at once: "recent account payments have failed or your spending limit…" | no minutes left: the router skips the pool until the 1st; raise the Actions budget, then delete the `RUNS_ON_REFUSED_UNTIL` variable (the refusal's log line has the command) to use GitHub-hosted again |
| `runner_router_repositories_lagging` above 0 | writes fail or the write budget (`VARIABLE_WRITES_PER_HOUR`) is spent; see `router step failed` logs |
| `GitHub rate limit: pausing every GitHub call` | obeyed automatically; raise `POLL_INTERVAL` if it repeats |
| Runs queue on a pool that looks free | the runners lack the pool's labels, or the runner group doesn't allow the repository |
