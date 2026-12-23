# Deploy on Kubernetes (Helm)

Chart: [`deploy/helm/runner-router`](../deploy/helm/runner-router/), published with every
release to `oci://ghcr.io/liczi-tech/charts/runner-router` and attached to the GitHub release.

## Steps

1. The App's credentials as a Secret. Prefer your secret manager (External Secrets, Sealed
   Secrets, SOPS); by hand:

   ```bash
   kubectl create namespace runner-router
   kubectl -n runner-router create secret generic runner-router-github-app \
     --from-literal=app-id=123456 \
     --from-literal=installation-id=7890123 \
     --from-file=private-key=your-app.private-key.pem
   ```

2. Values:

   ```yaml
   # values.yaml
   github:
     org: your-org
     existingSecret: runner-router-github-app
   pools:
     - name: onprem
       value: '"onprem-ci"'
       capacity: 6
     - name: github
       value: '"ubuntu-latest"'
       capacity: 20
       githubHosted: true
       dailyBudget: 4h
   failSafePool: onprem
   dryRun: true
   ```

3. Install, then watch:

   ```bash
   helm install runner-router oci://ghcr.io/liczi-tech/charts/runner-router \
     --version 0.3.0 -n runner-router -f values.yaml
   kubectl -n runner-router logs deploy/runner-router -f
   ```

4. Go live: `helm upgrade ... --set dryRun=false`.

Without Helm at runtime (GitOps, plain kubectl), render once and commit the output:
`helm template runner-router oci://ghcr.io/liczi-tech/charts/runner-router --version 0.3.0 -n runner-router -f values.yaml`.
Argo CD and Flux can use the OCI chart directly.

## What the chart renders

| Object | |
| --- | --- |
| `Deployment` | 1 replica, `strategy: Recreate` (two routers would both write the variable); no ServiceAccount token (it never talks to Kubernetes); non-root uid 65532, read-only root, no capabilities, `RuntimeDefault` seccomp; liveness and readiness on `/healthz`; 30 s grace to set the fail-safe pool |
| `ConfigMap` | `pools.json`; its checksum rolls the pod on change |
| `Secret` | only without `github.existingSecret` (not recommended: credentials in values) |
| `Service` | ClusterIP, port 8080, for scraping |
| `ServiceMonitor`, `PrometheusRule` | opt-in, need the Prometheus Operator CRDs |
| `NetworkPolicy` | opt-in: in from `networkPolicy.metricsFrom` only; out to DNS and public HTTPS only, plus `extraEgress` |

The chart refuses to render without `github.org`, `pools` and a `failSafePool` that names a
pool, or without credentials.

## Values

| Key | Default | |
| --- | --- | --- |
| `image.repository` | `docker.io/liczitech/runner-router` | |
| `image.tag` | the chart's `appVersion` | |
| `image.digest` | | pin `sha256:...` in production |
| `github.org` | required | |
| `github.variable` | `RUNS_ON` | |
| `github.apiUrl` | `https://api.github.com` | |
| `github.auth` | `app` | or `token` |
| `github.existingSecret` | | Secret with the keys in `github.secretKeys` |
| `github.secretKeys` | `app-id`, `installation-id`, `private-key`, `token` | key names in that Secret |
| `pools` | required | [configuration.md](configuration.md#the-pool-list) |
| `failSafePool` | required | |
| `minFree`, `stallAfter`, `blindAfter`, `pollInterval`, `variableRefresh` | `2`, `5m`, `5m`, `15s`, `5m` | |
| `dryRun` | `false` | |
| `reroute.enabled`, `.events`, `.after`, `.perPoll` | `false`, `pull_request`, `60s`, `3` | [rerouting.md](rerouting.md) |
| `resources` | requests 10m/64Mi, limit 128Mi | |
| `goMemLimit` | `100MiB` | keep below the memory limit |
| `serviceMonitor.enabled`, `prometheusRule.enabled`, `networkPolicy.enabled` | `false` | |
| `prometheusRule.githubHostedFor`, `.stalledFor`, `.runnersOfflineFor`, `.laggingFor` | `1h`, `15m`, `15m`, `30m` | how long before each alert fires |
| `extraEnv`, `nodeSelector`, `tolerations`, `affinity`, `podAnnotations`, `podLabels`, `priorityClassName`, `imagePullSecrets` | | |

All values with comments: [`values.yaml`](../deploy/helm/runner-router/values.yaml).

## Measuring a pool on its ARC listener

`source: listener` reads an Actions Runner Controller listener's metrics. ARC creates no Service
for the listener and only serves metrics when its controller chart enables them
(`metrics.listenerAddr: ":8080"`, `metrics.listenerEndpoint: /metrics`). Add a Service for it:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: arc-runners-listener-metrics
  namespace: arc-systems
spec:
  selector:
    app.kubernetes.io/component: runner-scale-set-listener
    actions.github.com/scale-set-name: arc-runners
  ports:
    - name: metrics
      port: 8080
```

With `networkPolicy.enabled`, allow the router to reach it:

```yaml
networkPolicy:
  extraEgress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: arc-systems
          podSelector:
            matchLabels:
              app.kubernetes.io/component: runner-scale-set-listener
      ports:
        - protocol: TCP
          port: 8080
```

The listener can't see a backlog beyond the runner limit
([how-it-works.md](how-it-works.md#measuring-a-pool)), so prefer `source: github`.
