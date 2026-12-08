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
| `cloudflared.image.repository` | `cloudflare/cloudflared` | Image the controller uses for cloudflared Deployments. |
| `cloudflared.image.tag` | `2026.12.0` | cloudflared version. |
| `cloudflared.replicas` | `2` | Replicas of each cloudflared Deployment. |
| `ingressClass.create` | `true` | Create the IngressClass. |
| `ingressClass.name` | `cloudflare-tunnel` | IngressClass name. |
| `ingressClass.isDefault` | `false` | Make it the cluster's default IngressClass. |
| `replicaCount` | `1` | Controller replicas. Extra replicas wait as standbys behind leader election. |
| `leaderElection.enabled` | `true` | Pass `--leader-elect`. |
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

`helm uninstall` removes the controller but not the tunnels, DNS records or cloudflared Deployments it created. Delete your Ingresses first, so the controller can clean up those resources, then uninstall.
