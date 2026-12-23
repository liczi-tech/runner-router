# Deploy with Docker (Compose)

One container on one host. Files: [`deploy/docker/`](../deploy/docker/).

## Steps

```bash
git clone https://github.com/liczi-tech/runner-router && cd runner-router/deploy/docker
cp .env.example .env                    # GITHUB_ORG, FAIL_SAFE_POOL, App IDs; DRY_RUN=true
$EDITOR pools.json                      # your pools, most preferred first
install -m 0400 ~/Downloads/your-app.private-key.pem github-app.pem
sudo chown 65532:65532 github-app.pem   # Linux: the container runs as uid 65532
docker compose up -d
docker compose logs -f
```

The secret and the pool list are bind-mounted, so the file owner on the host is the owner in
the container. On Linux, give the key to uid 65532 as above, or the router can't read it and
exits with `credentials: open /run/secrets/github_app_private_key: permission denied`. Docker
Desktop and OrbStack map file ownership for you.

Watch a few polls, then go live:

```bash
docker compose logs | grep -E 'switching pool|would set'
sed -i 's/^DRY_RUN=true/DRY_RUN=false/' .env && docker compose up -d
```

## What the Compose file sets

| | |
| --- | --- |
| `restart: unless-stopped` | back after a reboot or crash |
| `stop_grace_period: 30s` | time to set the fail-safe pool on `docker compose down` |
| `read_only`, `cap_drop: [ALL]`, `no-new-privileges` | nothing to write, nothing to escalate |
| `mem_limit: 128m`, `GOMEMLIMIT=100MiB` | see [observability.md](observability.md#memory) |
| `ports: 127.0.0.1:8080:8080` | metrics and health on loopback only |
| health check | the binary's own `-healthcheck` (the image has no shell) |

Pin the image by digest in production: `RUNNER_ROUTER_IMAGE=docker.io/liczitech/runner-router:0.3.0@sha256:...`
in `.env`.

## Without Compose

```bash
docker run -d --name runner-router --restart unless-stopped --stop-timeout 30 \
  --read-only --cap-drop ALL --security-opt no-new-privileges --memory 128m \
  --env-file .env -e GOMEMLIMIT=100MiB \
  -e POOLS_FILE=/etc/runner-router/pools.json -v "$PWD/pools.json:/etc/runner-router/pools.json:ro" \
  -e GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/key -v "$PWD/github-app.pem:/run/secrets/key:ro" \
  -p 127.0.0.1:8080:8080 \
  docker.io/liczitech/runner-router:0.3.0
```

## Without a container

```bash
go install github.com/liczi-tech/runner-router@latest   # Go 1.27+
GITHUB_ORG=your-org FAIL_SAFE_POOL=onprem POOLS_FILE=pools.json DRY_RUN=true \
  GITHUB_TOKEN="$(gh auth token)" runner-router
```

As a systemd service, set `KillSignal=SIGTERM` and `TimeoutStopSec=30` so it resets the
variable on stop.

## Changing the configuration

Edit `pools.json` or `.env`, then `docker compose up -d --force-recreate`. The old container is
stopped (and sets the fail-safe pool) before the new one starts, which adopts the variable
again on its first poll.
