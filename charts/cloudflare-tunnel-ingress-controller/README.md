# cloudflare-tunnel-ingress-controller Helm chart

Installs the controller, its RBAC, an IngressClass and the Secret that holds the Cloudflare API token.

The chart does not run cloudflared. The controller creates one Cloudflare Tunnel per IngressClass, and for each one it creates a cloudflared Deployment and a tunnel token Secret in the release namespace.

## Install

The API token needs these permissions:

- Account > Cloudflare Tunnel: Edit
- Zone > DNS: Edit
- Zone > Zone: Read

```sh
helm install cloudflare-tunnel \
  oci://ghcr.io/ramseymcgrath/charts/cloudflare-tunnel-ingress-controller \
  --namespace cloudflare-tunnel --create-namespace \
  --set cloudflare.accountId=<account id> \
  --set cloudflare.apiToken=<api token> \
  --set clusterName=<unique name>
```

To keep the token out of Helm values, create the Secret yourself and point the chart at it:

```sh
kubectl -n cloudflare-tunnel create secret generic cloudflare-api \
  --from-literal=api-token=<api token>

helm install cloudflare-tunnel \
  oci://ghcr.io/ramseymcgrath/charts/cloudflare-tunnel-ingress-controller \
  --namespace cloudflare-tunnel \
  --set cloudflare.accountId=<account id> \
  --set cloudflare.existingSecret=cloudflare-api
```

Then set `spec.ingressClassName: cloudflare-tunnel` on an Ingress.

## Values

| Key | Default | Description |
| --- | --- | --- |
| `cloudflare.accountId` | `""` | Cloudflare account ID. Required. |
| `cloudflare.apiToken` | `""` | API token. The chart stores it in a Secret. |
| `cloudflare.existingSecret` | `""` | Existing Secret with the API token. Takes precedence over `apiToken`. |
| `cloudflare.apiTokenKey` | `api-token` | Key of the token in the Secret. |
| `clusterName` | `kubernetes` | Used in tunnel names and DNS record ownership. Must be unique per Cloudflare account. |
| `resyncPeriod` | `10m` | How often the controller re-checks each IngressClass against Cloudflare. |
| `cloudflared.image.repository` | `cloudflare/cloudflared` | Image the controller uses for cloudflared Deployments. |
| `cloudflared.image.tag` | `2026.12.0` | cloudflared version. |
| `cloudflared.replicas` | `2` | Replicas of each cloudflared Deployment. |
| `ingressClass.create` | `true` | Create the IngressClass. |
| `ingressClass.name` | `cloudflare-tunnel` | IngressClass name. |
| `ingressClass.isDefault` | `false` | Make it the cluster's default IngressClass. |
| `replicaCount` | `1` | Controller replicas. Extra replicas wait as standbys behind leader election. |
| `leaderElection.enabled` | `true` | Pass `--leader-elect`. |
| `cleanupHook.enabled` | `true` | Delete the IngressClass on uninstall while the controller is still running. |
| `cleanupHook.image.repository` | `alpine/kubectl` | Image for the cleanup Job. Needs `kubectl` on its `PATH`. |
| `cleanupHook.timeoutSeconds` | `240` | How long the Job waits for the controller to finish cleanup. |
| `image.repository` | `ghcr.io/ramseymcgrath/cloudflare-tunnel-ingress-controller` | Controller image. |
| `image.tag` | chart `appVersion` | Controller image tag. |
| `metrics.port` | `8080` | Metrics port. |
| `metrics.service.enabled` | `false` | Create a metrics Service. |
| `metrics.serviceMonitor.enabled` | `false` | Create a Prometheus Operator ServiceMonitor. Needs the metrics Service. |
| `healthProbe.port` | `8081` | Port for `/healthz` and `/readyz`. |
| `podDisruptionBudget.enabled` | `false` | Create a PodDisruptionBudget. |
| `extraArgs` | `[]` | Extra controller flags. |
| `extraEnv` | `[]` | Extra controller environment variables. |

See [values.yaml](values.yaml) for scheduling, security context and resource settings.

## Uninstall

The controller puts a finalizer on the IngressClass and on each Ingress. When the IngressClass is deleted, the controller removes the tunnel's DNS records, the cloudflared Deployment and token Secret, and the Cloudflare Tunnel itself.

That cleanup needs the controller to be running, so the chart adds a pre-delete hook. On `helm uninstall`, a Job deletes the IngressClass and waits up to `cleanupHook.timeoutSeconds` (default 240) for the controller to finish, before Helm removes the controller. Helm waits for the hook only as long as its own `--timeout` (default 5m), so raise both together. If you run `helm uninstall --no-hooks`, or set `cleanupHook.enabled=false`, delete the IngressClass yourself first:

```sh
kubectl delete ingressclass cloudflare-tunnel --wait --timeout=5m
helm uninstall cloudflare-tunnel -n cloudflare-tunnel
```

If the controller is already gone, the IngressClass and any Ingress deleted afterwards stay stuck on the finalizer. Remove it by hand from the IngressClass and from each stuck Ingress, then delete the tunnel and its CNAME records in the Cloudflare dashboard:

```sh
kubectl patch ingressclass cloudflare-tunnel --type=json \
  -p '[{"op":"remove","path":"/metadata/finalizers"}]'
kubectl -n <namespace> patch ingress <name> --type=json \
  -p '[{"op":"remove","path":"/metadata/finalizers"}]'
```

The hook uses the `alpine/kubectl` image by default. Point `cleanupHook.image` at any image that has `kubectl` on its `PATH`.
