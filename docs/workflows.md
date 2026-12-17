# Adopting `RUNS_ON` in workflows

## The one line

```yaml
jobs:
  build:
    runs-on: ${{ fromJSON(vars.RUNS_ON || '"ubuntu-latest"') }}
```

- `vars.RUNS_ON` holds JSON (a string or an array of labels), so `fromJSON` is required.
- The part after `||` is the **fallback** for a repository that can't see the variable (not on
  its list, or a fork). Use the job's original label, as JSON: `'"ubuntu-latest"'`, or
  `'["self-hosted","linux"]'`.
- Opting a repository in = adding it to the variable's repository list
  ([github-app.md](github-app.md#create-the-variable)). Opting out = removing it. The workflow
  line stays either way.

## Which jobs to route

Route a job when it can run on **every** pool in your list. Keep a literal label, and say why
on the line, when it can't:

```yaml
  release-macos:
    runs-on: macos-15            # not routed: no macOS pool
  build-arm64:
    runs-on: ubuntu-24.04-arm    # not routed: the pools are amd64
  e2e-full:
    runs-on: onprem-ci           # not routed: needs the on-prem network
```

Things that typically differ between your runners and `ubuntu-latest`:

- **OS and architecture.** One variable per family (`RUNS_ON` for Linux x64, `RUNS_ON_ARM` for
  arm64, each with its own router) instead of mixing them.
- **Tools.** Hosted images ship hundreds of tools; a self-hosted image ships what you put in it.
  Branch on the runner with `runner.environment` (`github-hosted` or `self-hosted`):

  ```yaml
      - name: Install jq (self-hosted image lacks it)
        if: runner.environment == 'self-hosted'
        run: sudo apt-get update && sudo apt-get install -y jq
  ```

- **Network.** A job that needs your private network can't move to GitHub-hosted runners, and a
  job that needs a public IP allowlisted elsewhere may not work from your runners.
- **Credentials.** Deciding whether production deploy jobs may run on self-hosted runners
  shared with pull-request jobs is a security call. If they may not, keep them on a dedicated
  label.

## Pitfalls

- **A run keeps the pool it was created with.** Changing the variable doesn't move a run that
  is already queued; only [re-routing](rerouting.md) does. A job that becomes ready late in a
  long run (after `needs:`) still uses the run's original value.
- **A re-run is a new attempt and reads the variable again** (verified for *Re-run all jobs*).
  A run that queued on a dead pool lands on the current pick when you re-run it.
- **Reusable workflows** (`workflow_call`): `vars` in the called workflow are the **caller's**.
  The called workflow can use the same line. Its jobs follow the caller repository's variable.
- **Matrix jobs** all read the same value. For an OS matrix, route only the Linux leg:

  ```yaml
      strategy:
        matrix:
          os: [ubuntu-latest, macos-15, windows-2025]
      runs-on: ${{ matrix.os == 'ubuntu-latest' && fromJSON(vars.RUNS_ON || '"ubuntu-latest"') || matrix.os }}
  ```
- **Repository variable named `RUNS_ON`**: it wins over the organization's and the router can't
  steer that repository anymore. Remove it, unless pinning the repository is the point.
- **Public repositories and forks**: whether untrusted pull requests may reach your runners is
  decided by runner group settings and *Require approval for fork pull request workflows*, not
  by the variable. Configure those before routing a public repository to self-hosted runners.

## Enforcing it

A policy check helps once many repositories opt in: fail a pull request that adds a
`runs-on:` without `vars.RUNS_ON` and without an exemption comment. For example, with
[actionlint](https://github.com/rhysd/actionlint) plus a grep in CI:

```bash
# every runs-on routes, or says why not
grep -rnE '^\s*runs-on:' .github/workflows \
  | grep -v 'vars.RUNS_ON' | grep -v '# not routed:' && exit 1 || true
```
