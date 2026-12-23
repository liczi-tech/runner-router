# GitHub App and the variable

## Plan requirement

Organization variables reach **private** repositories only on GitHub Team and Enterprise. On
GitHub Free they reach public repositories only
([GitHub docs](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/use-variables#creating-configuration-variables-for-an-organization)).

On GitHub Free with private repositories, run the router with `VARIABLE_SCOPE=repository`: it
steers one repository variable per repository instead (see
[Repository scope](#repository-scope) below).

Free gives private repositories **2,000 GitHub-hosted minutes a month**. When they run out and
the Actions budget is $0, GitHub refuses hosted jobs ("recent account payments have failed or
your spending limit needs to be increased"); the router then skips the pool until the next
month, or until you delete the variable that remembers it
([Refused by GitHub](how-it-works.md#refused-by-github)). To spread the minutes over the
month instead, give the GitHub-hosted pool `"dailyBudget": "1h", "budgetCounts": "jobs",
"budgetCarryOver": true`, and keep a self-hosted pool as the fail-safe.

## Create the GitHub App

Quickest, from a manifest (one click on GitHub; Actions *read and write*, Variables for the
scope you pass, no webhook; the key lands in `~/.runner-router/`, mode 0600). For `countOnline`,
add the organization permission *Self-hosted runners: Read-only* by hand afterwards:

```bash
python3 skills/runner-router-setup/scripts/create-github-app.py --org YOUR_ORG --scope repository
```

Or by hand: organization settings → Developer settings → GitHub Apps → **New GitHub App**:

- **Webhook:** off (uncheck *Active*). The router polls; it receives nothing.
- **Repository permissions:**
  - *Actions:* **Read-only**. It lists runs and jobs. Needed whenever a pool uses
    `source: github` (the default).
  - *Actions:* **Read and write** only if you turn on [re-routing](rerouting.md) (cancel and
    re-run).
  - *Metadata:* Read-only (mandatory).
- **Organization permissions:**
  - *Variables:* **Read and write**. It reads the variable, its repository list, and writes its
    value. It also creates and deletes `RUNS_ON_REFUSED_UNTIL`, which remembers
    [a refusal by GitHub](how-it-works.md#refused-by-github).
  - *Self-hosted runners:* **Read-only** (`organization_self_hosted_runners`), in either scope,
    only if a pool uses [`countOnline`](how-it-works.md#counting-online-runners).
- **Where can this GitHub App be installed?** Only on this account.

Repository scope needs no organization permission, unless a pool uses `countOnline`. Instead:

- **Repository permissions:** *Variables:* **Read and write** (`actions_variables` in a
  manifest or token request), *Actions:* **Read-only**, *Metadata:* Read-only. Variables also
  covers `RUNS_ON_REFUSED_UNTIL`, created and deleted in a repository whose job GitHub refused.

Then **Generate a private key** (a `.pem` download), and **Install App** on the organization:
*All repositories*, or the repositories you will manage. In repository scope, install it on
exactly the repositories the router may steer: it never touches a repository outside the
installation.

Look up the two IDs:

```bash
gh api /orgs/YOUR_ORG/installations --jq '.installations[] | {app_slug, app_id, id}'
#   app_id → GITHUB_APP_ID, id → GITHUB_APP_INSTALLATION_ID
```

The router mints short-lived installation tokens (1 h) narrowed to exactly what its
configuration uses: Actions *write* is requested only while `REROUTE=true`, *Self-hosted runners*
only while a pool uses `countOnline`. Store the key in
your secret manager and mount it as a file (`GITHUB_APP_PRIVATE_KEY_FILE`).

### Raising a permission later

When you turn on re-routing, change *Actions* to *Read and write* in the App's settings. An
organization owner must then **accept the new permission** on the installation (Organization
settings → GitHub Apps → the App → *Review request*). Until then every cancel fails with `403`,
logged with `op="reroute"`, and nothing is moved.

*Self-hosted runners* for `countOnline` is raised and accepted the same way. Until then the router
runs without it: it logs a `403` on every poll and uses the configured `capacity`. It asks for the
permission again with its next token, within an hour, or at once after a restart.

## Or a token

For a trial, or where an App isn't possible, `GITHUB_TOKEN` (or `GITHUB_TOKEN_FILE`) takes a
token instead:

- **Fine-grained personal access token**, resource owner = the organization: organization
  permission *Variables: Read and write*, repository permission *Actions: Read* (or *Read and
  write* for re-routing) on the managed repositories; for `countOnline` also the organization
  permission *Self-hosted runners: Read*. Repository scope: repository permission
  *Variables: Read and write* instead of the organization one; the router manages every
  repository the token sees that has the variable.
- **Classic token:** `admin:org` and `repo`. Too broad for production.

A token belongs to a person: it stops working when they leave, and its rate limit is shared
with everything else they run. Prefer the App.

## Create the variable

The variable's **repository list is the router's list of managed repositories**. Create it with
visibility `selected`:

```bash
ORG=your-org
args=()
for r in api web worker; do
  args+=(-F "selected_repository_ids[]=$(gh api "repos/$ORG/$r" --jq .id)")
done
gh api -X POST "orgs/$ORG/actions/variables" \
  -f name=RUNS_ON -f value='"onprem-ci"' -f visibility=selected "${args[@]}"
```

The value is JSON (here the string `"onprem-ci"`), exactly as one pool's `value` holds it.

Add a repository later (opting it in):

```bash
gh api -X PUT "orgs/$ORG/actions/variables/RUNS_ON/repositories/$(gh api repos/$ORG/newrepo --jq .id)"
```

- **Opt repositories in through this list, never with a repository variable of the same name.**
  A repository-level `RUNS_ON` overrides the organization's (GitHub's precedence) and silently
  takes the repository away from the router. That is, however, the way to pin one repository to
  one pool by hand, on purpose.
- **Setting the variable by hand while the router runs** doesn't stick: it puts its own value
  back within `VARIABLE_REFRESH`. Stop the router first. Stopping it sets the fail-safe pool.
- To set it by hand when the router is down:
  `gh api -X PATCH orgs/$ORG/actions/variables/RUNS_ON -f value='"ubuntu-latest"'`.

## Repository scope

With `VARIABLE_SCOPE=repository`, **every repository the credentials see that has the variable
is managed**: an App sees its installation's repositories, a token the organization's.
Archived repositories are skipped.

- **Opt a repository in** by creating the variable in it, with any pool's value:
  `gh api -X POST repos/$ORG/newrepo/actions/variables -f name=RUNS_ON -f value='"ubuntu-latest"'`.
  The router picks it up within `VARIABLE_REFRESH`. **Opt it out** by deleting the variable.
- **Start:** the router reads every managed repository and starts on the pool most of them
  hold (a tie, or none: the fail-safe pool); the first tick writes the rest.
- **A switch writes every managed repository**, eight at a time, within the write budget
  ([how-it-works.md](how-it-works.md#api-budget)). A write that fails is retried on the next
  poll; `runner_router_repositories_lagging` counts the repositories not there yet.
- **Pinning one repository to one pool by hand** isn't possible while it is managed: a hand
  edit is put back within `VARIABLE_REFRESH`. Take it out of the installation (or delete its
  variable and pin it in the workflow) instead.
- **Shutdown** sets every managed repository to the fail-safe pool and logs, by name, any it
  could not reset in time: set those by hand.
