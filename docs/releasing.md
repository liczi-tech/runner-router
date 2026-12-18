# Releasing (maintainers)

## One-time setup

1. **Docker Hub:** the public repository `liczitech/runner-router`. Create a token that can
   push to it:
   - a personal access token of an account with push rights (Account settings → Personal
     access tokens, access *Read & Write*, with an expiry). It covers every repository the
     account can push to, not just this one; or
   - on a Docker Team or Business organization, an organization access token
     (Organization settings → Access tokens) limited to `liczitech/runner-router`, push and
     pull. Its username is the organization name.

   Then in this GitHub repository:
   - secret `DOCKERHUB_TOKEN`: the token;
   - variable `DOCKERHUB_USERNAME`: the account (or organization) the token belongs to.

   ```bash
   gh secret set DOCKERHUB_TOKEN -R liczi-tech/runner-router
   gh variable set DOCKERHUB_USERNAME -R liczi-tech/runner-router -b <docker-hub-user>
   ```

2. **Environment `release`** (Settings → Environments): add required reviewers so a tag
   publishes only after approval, and limit it to tags `v*`.
3. **GHCR chart visibility:** the first release creates the package
   `ghcr.io/liczi-tech/charts/runner-router`, private by default. Make it public once: the
   organization's *Packages* tab → the package → *Package settings* → *Change visibility*. The
   organization must allow public packages (Settings → Packages).
4. Optional: `PUBLISH_GHCR=true` also pushes the image to `ghcr.io/liczi-tech/runner-router`
   (make that package public the same way). `DOCKERHUB_IMAGE` and `CHART_REPOSITORY` move the
   image and the chart elsewhere.

## Cutting a release

1. Update `CHANGELOG.md`, and set `version` and `appVersion` in
   `deploy/helm/runner-router/Chart.yaml` to the new version. The release fails when they
   differ from the tag. Update the default image tag in `deploy/docker/compose.yaml`,
   `deploy/swarm/stack.yaml` and the docs (`grep -rn '0\.1\.0' --include='*.md' --include='*.yaml'`).
2. Merge that to `main` with CI green.
3. Tag and push:

   ```bash
   git tag -s v0.2.0 -m v0.2.0 && git push origin v0.2.0
   ```

4. `release.yml` builds linux/amd64 and linux/arm64, pushes `0.2.0`, `0.2`, `latest` and
   `sha-<commit>` (plus `0` from 1.0 on), signs with cosign, attaches SBOM and provenance,
   pushes the chart, and creates the GitHub release. A tag with a suffix (`v0.2.0-rc.1`) is a
   pre-release: only its own tag and `sha-<commit>`, no `latest`.

## Verifying a published image

Use cosign v3 or later: the release signs with cosign v3, which stores signatures as OCI
referrers that cosign v2 doesn't find ("no signatures found").

```bash
cosign verify docker.io/liczitech/runner-router:0.2.0 \
  --certificate-identity-regexp '^https://github.com/liczi-tech/runner-router/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
docker buildx imagetools inspect docker.io/liczitech/runner-router:0.2.0 --format '{{ json .SBOM }}' | head
```
