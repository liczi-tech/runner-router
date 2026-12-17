# Security

## Reporting a vulnerability

Please **don't open a public issue**. Report it privately through GitHub:
[Security → Report a vulnerability](https://github.com/liczi-tech/runner-router/security/advisories/new).
We aim to answer within 5 working days and to agree on a disclosure date with you.

Supported versions: the latest minor release.

## Threat model

runner-router holds a credential that can steer where an organization's CI runs. Treat it like
a deploy key.

| Asset | What an attacker with it can do | Mitigation |
| --- | --- | --- |
| The GitHub App private key (or token) | set **any** organization variable, including `RUNS_ON`: send managed repositories' runs to a runner label they control, and those runs carry the repositories' secrets | mount it as a file from a secret manager, only into the router; the router mints 1-hour installation tokens narrowed to what its configuration uses; rotate the key on suspicion |
| The same, with `REROUTE=true` | additionally cancel and re-run **any** workflow in the managed repositories, deployments included | keep re-routing off unless waiting runs hurt ([rerouting.md](docs/rerouting.md)) |
| The `POOLS` configuration | route runs to another pool's label | it lives in your deployment config: review changes like code |
| `/metrics` | learn pool names, labels and load | serve it on loopback or an internal network only; the chart's NetworkPolicy restricts ingress |

What the router does **not** do: it never receives webhooks, opens no inbound endpoint besides
metrics and health, runs no job code, and never sees secrets or logs of workflows. It talks to
the GitHub REST API (and, for `source: listener` pools, to ARC listeners) only.

### Hardening defaults

- Image: distroless static, no shell, non-root uid 65532, Go standard library only, rebuilt
  weekly by Dependabot base-image updates; released images are signed (cosign, keyless) and
  carry an SBOM and SLSA provenance.
- Deployments: read-only root filesystem, all capabilities dropped, no privilege escalation,
  seccomp `RuntimeDefault` (Kubernetes), no ServiceAccount token, memory limit.
- **Labels are not a security boundary.** Anyone who can edit a workflow in a managed
  repository can write any `runs-on`. Restrict who may use which runners with runner groups
  (repository and workflow access), not with this router.

### Self-hosted runners and untrusted code

Routing pull-request runs to self-hosted runners means running pull-request code on your
machines. For public repositories, require approval for fork pull-request workflows and use
ephemeral, isolated runners (ARC, one job per runner) without access to your internal network.
