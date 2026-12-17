# Deploy on Docker Swarm

One service, one task. Files: [`deploy/swarm/`](../deploy/swarm/).

## Steps

```bash
cd deploy/swarm
$EDITOR pools.json
docker secret create runner-router-github-app-key ~/Downloads/your-app.private-key.pem

export GITHUB_ORG=your-org GITHUB_APP_ID=123456 GITHUB_APP_INSTALLATION_ID=7890123 \
       FAIL_SAFE_POOL=onprem DRY_RUN=true POOLS_REVISION=1
docker stack deploy -c stack.yaml --detach=false runner-router
docker service logs -f runner-router_runner-router
```

When the logs look right, deploy again with `DRY_RUN=false`.

`docker stack deploy` reads `${VARIABLES}` from your shell. Keep the exports in a file you
source, or in your CI's deploy job, so every deploy uses the same settings.

## What the stack sets

| | |
| --- | --- |
| `replicas: 1`, `update_config.order: stop-first` | never two routers at once, also during an update or rollback |
| `restart_policy.condition: any` | a new task after a crash or a node failure |
| `stop_grace_period: 30s` | time to set the fail-safe pool |
| secret `uid/gid 65532`, `mode 0400` | the key is readable by the router's user only |
| config `runner-router-pools-${POOLS_REVISION}` | the pool list, mode 0440 |
| `read_only`, `cap_drop: [ALL]` | |
| memory limit 128M, `GOMEMLIMIT=100MiB` | see [observability.md](observability.md#memory) |
| overlay network `runner-router`, attachable | attach Prometheus to scrape `http://runner-router:8080/metrics` |

## Changing the pool list

Swarm configs are immutable. Edit `pools.json`, raise `POOLS_REVISION`, and deploy again: the
stack creates `runner-router-pools-2` and rolls the task. Remove the old config afterwards:
`docker config rm runner-router-pools-1`.

## Rotating the App key

```bash
docker secret create runner-router-github-app-key-2 new-key.pem
GITHUB_APP_KEY_SECRET=runner-router-github-app-key-2 docker stack deploy -c stack.yaml runner-router
docker secret rm runner-router-github-app-key      # once the new task runs
```

Then delete the old key in the GitHub App's settings.

## Removing it

```bash
docker stack rm runner-router     # the task stops and sets the fail-safe pool
docker secret rm runner-router-github-app-key
```
