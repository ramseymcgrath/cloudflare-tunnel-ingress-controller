# cloudflare-tunnel-ingress-controller

A Kubernetes ingress controller that publishes Ingresses through Cloudflare Tunnels. Nothing in the cluster needs a public IP or an open inbound port.

## How it works

Each IngressClass whose `spec.controller` is `github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller` gets its own remotely managed Cloudflare tunnel, named `k8s-<cluster-name>-<class>`. For each class the controller:

1. Creates the tunnel (or adopts an existing one with that name) and stores its token in the Secret `cloudflared-token-<class>` in the controller's namespace.
2. Runs cloudflared as the Deployment `cloudflared-<class>` in the same namespace. The Secret and the Deployment are owned by the IngressClass.
3. Turns every rule of every Ingress of the class into a tunnel ingress rule that points at `http://<service>.<namespace>.svc:<port>`, and pushes the whole set to Cloudflare. A catch-all `http_status:404` rule always comes last.
4. Creates a proxied CNAME `<host> -> <tunnel-id>.cfargotunnel.com` for each hostname, in the account zone whose name is the longest suffix of the hostname. A record that points anywhere else is left alone and reported as a `DNSConflict` event. CNAMEs that point at the tunnel but are no longer used are deleted.
5. Sets each Ingress's `status.loadBalancer.ingress[0].hostname` to the tunnel's `cfargotunnel.com` hostname.

Every IngressClass is reconciled again every `--resync-period` to repair changes made in the Cloudflare dashboard. If the tunnel was deleted there, the controller creates a new one and moves the DNS records to it.

### Paths

Cloudflare matches paths with regular expressions, so Kubernetes path types are translated:

| pathType | path | tunnel rule |
| --- | --- | --- |
| `Prefix` or `ImplementationSpecific` | `/` | no path (matches everything) |
| `Prefix` or `ImplementationSpecific` | `/api` | `^/api(/.*)?$` |
| `Exact` | `/healthz` | `^/healthz$` |

Explicit hostnames come before wildcard hostnames such as `*.example.com`. Within a hostname, exact paths come first, then longer prefixes. If two Ingresses claim the same hostname and path, the older one wins and the newer one gets a `DuplicateRule` event. cloudflared runs with path normalization turned on, so encoded or dot-segment paths cannot get past path rules.

### Not supported

- Rules without a `host`, and `spec.defaultBackend`: tunnels route by hostname.
- `spec.tls`: Cloudflare terminates TLS at the edge with its own certificates.
- Resource backends: only Service backends work.

## Annotations

All annotations go on the Ingress and apply to all of its rules.

| Annotation | Values | Effect |
| --- | --- | --- |
| `cloudflare-tunnel.ramseymcgrath.github.io/backend-protocol` | `http` (default), `https` | Scheme used to reach the Service |
| `cloudflare-tunnel.ramseymcgrath.github.io/no-tls-verify` | `true`, `false` | Skip verification of the origin's certificate |
| `cloudflare-tunnel.ramseymcgrath.github.io/origin-server-name` | hostname | SNI and certificate name expected from the origin |
| `cloudflare-tunnel.ramseymcgrath.github.io/http-host-header` | hostname | Host header sent to the origin |

## Cleanup

The controller adds the finalizer `cloudflare-tunnel.ramseymcgrath.github.io/cleanup` to its IngressClasses and Ingresses.

- When an Ingress is deleted, or moves to a class this controller does not handle, its rules and CNAMEs are removed before the finalizer is.
- When an IngressClass is deleted, the controller deletes its CNAMEs, the cloudflared Deployment, the Cloudflare tunnel and the token Secret, then releases the class's Ingresses and the class.

The controller has to be running for this to happen. Delete the IngressClass before uninstalling the controller.

## Configuration

Environment:

| Variable | Required | Description |
| --- | --- | --- |
| `CLOUDFLARE_API_TOKEN` | yes | API token with Account: Cloudflare Tunnel: Edit, Zone: DNS: Edit and Zone: Zone: Read |
| `CLOUDFLARE_ACCOUNT_ID` | yes | Account that owns the tunnels and zones |
| `POD_NAMESPACE` | yes, unless `--namespace` is set | Namespace for cloudflared Deployments and token Secrets |

Flags:

| Flag | Default | Description |
| --- | --- | --- |
| `--cluster-name` | `kubernetes` | Part of every tunnel name, so several clusters can share one account |
| `--cloudflared-image` | `cloudflare/cloudflared:latest` | cloudflared image; pin a version in production |
| `--cloudflared-replicas` | `2` | Replicas of each cloudflared Deployment |
| `--resync-period` | `10m` | How often each IngressClass is reconciled against Cloudflare |
| `--namespace` | `$POD_NAMESPACE` | Overrides the namespace for cloudflared resources |
| `--metrics-bind-address` | `:8080` | Metrics endpoint; `0` disables it |
| `--health-probe-bind-address` | `:8081` | Serves `/healthz` and `/readyz` |
| `--leader-elect` | `false` | Turn on when running more than one replica |

## Development

Requires Go 1.26.

```sh
go test -race ./...
```

The controller tests start a local API server with [envtest](https://book.kubebuilder.io/reference/envtest.html) and use an in-memory Cloudflare fake. If `KUBEBUILDER_ASSETS` is not set, the test binaries are downloaded on first run. To fetch them ahead of time:

```sh
export KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3 use -p path)"
```
