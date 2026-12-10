# Ingress Allowlisting Controller

A Kubernetes controller that manages IP allowlists. You define ranges once in a `CIDRs` or `ClusterCIDRs` object, name it in an annotation, and the controller writes the addresses into your resource and keeps them current. The ranges can be listed inline or fetched from a URL.

Maturity: [Experimental](https://runetes.dev/#maturity). A community fork of [adevinta/ingress-allowlisting-controller](https://github.com/adevinta/ingress-allowlisting-controller).

| You annotate | The controller writes | Chart value | Requires |
|---|---|---|---|
| `Ingress` | `nginx.ingress.kubernetes.io/whitelist-source-range` | `ingress.enabled` | ingress-nginx |
| `Gateway` | L4 `AuthorizationPolicy` | `gateway.enabled` | Gateway API and Istio |
| `HTTPRoute` | L7 `AuthorizationPolicy` | `httproute.enabled` | Gateway API and Istio |
| `HTTPRoute` | Traefik `Middleware` (IPAllowList) | `httproute.enabled` | Gateway API and Traefik |
| `NetworkPolicy` | `ipBlock` peers (ingress, egress or both) | `networkpolicy.enabled` | a CNI that enforces NetworkPolicy |
| `Service` | `spec.loadBalancerSourceRanges` | `service.enabled` | `type: LoadBalancer` with source range support |

Istio and Traefik support turns on at startup when their CRDs are installed.

## Prerequisites

- Kubernetes 1.32 or later (the chart refuses older versions).
- Helm, Docker with Buildx, and a registry your cluster can pull from.
- Whatever the "Requires" column lists for the resources you use.

## Install

[Releases](https://github.com/runetes/ingress-allowlisting-controller/releases) are git tags with no attached artifacts, there is no chart repository, and the image the chart points to cannot be pulled anonymously. Build the image and install the chart from a clone:

```bash
git clone https://github.com/runetes/ingress-allowlisting-controller.git
cd ingress-allowlisting-controller
docker buildx build --platform linux/amd64 \
  -t registry.example.com/ingress-allowlisting-controller:dev --push .
helm upgrade --install ingress-allowlisting-controller \
  ./helm-chart/ingress-allowlisting-controller \
  --namespace ingress-allowlisting --create-namespace \
  --set image.fullyQualifiedURL=registry.example.com/ingress-allowlisting-controller:dev \
  --set ingress.enabled=true
```

Every destination is off by default, so enable the ones you use. The chart installs the CRDs on first install only: apply `config/crd/bases` yourself when you upgrade.

`v0.1.6` and earlier use the `ipam.adevinta.com` API group. To move from the Adevinta version, install with every destination off, apply your objects again as `ipam.runetes.dev/v1alpha1`, check their status, then enable the destinations. Set `annotationPrefix: ipam.adevinta.com` to keep your existing annotations.

## Example

```yaml
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterCIDRs
metadata:
  name: office
spec:
  cidrs:
  - 192.0.2.0/24
  - 198.51.100.7
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: my-app
  annotations:
    ipam.runetes.dev/cluster-allowlist-group: office
spec:
  rules:
  - host: app.example.com
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: my-app
            port:
              number: 80
```

The Ingress gets `nginx.ingress.kubernetes.io/whitelist-source-range: 192.0.2.0/24,198.51.100.7/32`.

- `ipam.runetes.dev/allowlist-group` names `CIDRs` in the same namespace, `cluster-allowlist-group` names `ClusterCIDRs`. Both take a comma-separated list and can be combined.
- If the names resolve to no address, the controller writes `127.0.0.2/32`, so **nothing is allowed**. Create the lists before the objects that name them.

To fetch ranges from a URL instead:

```yaml
spec:
  requeueAfter: 30m
  location:
    uri: https://ip-ranges.amazonaws.com/ip-ranges.json
    cel: data.prefixes.filter(p, p.service == "EC2").map(p, p.ip_prefix)
```

A failed fetch keeps the last good list.

## Configure

| Chart value | Default | Effect |
|---|---|---|
| `image.fullyQualifiedURL` | a `ghcr.io/runetes` tag | Image to run. Set your own. |
| `<kind>.enabled` | `false` | One per destination, see the first table. |
| `annotationPrefix` | `ipam.runetes.dev` | Prefix of the two annotations. |
| `replicaCount`, `leaderElection.enabled` | `1`, `false` | More than one replica needs leader election. |
| `logLevel` | `info` | `panic` to `trace`. |
| `cidrSource.allowlist` | unset (any host) | Origins a remote source may be fetched from, as `https://host[:port]`. |
| `cidrSource.applyDelay` | `0` | Hold new addresses from a source, for example `24h`. Removals apply at once. |
| `httpHeadersEnabled` | `false` | Send headers from Secrets and ConfigMaps to sources. Needs `cidrSource.allowlist` and grants cluster-wide read on both kinds. |
| `httproute.labelSelector` | empty | Only watch matching HTTPRoutes. |

The remaining values are documented in [values.yaml](helm-chart/ingress-allowlisting-controller/values.yaml). Headers can only come from objects labelled `ipam.runetes.dev/cidr-header-source=true`, see [headersFrom](docs/cidrs.md#headers-from-secrets-and-configmaps-headersfrom).

## Check and troubleshoot

```bash
kubectl -n ingress-allowlisting rollout status deploy/ingress-allowlisting-controller
kubectl -n ingress-allowlisting logs deploy/ingress-allowlisting-controller
kubectl get clustercidrs office -o jsonpath='{.status.cidrs}'
kubectl get events -A --field-selector reason=AllowlistGroupNotFound
```

Metrics are on port 8080, plain HTTP without authentication. Alert when `ingress_allowlisting_controller_missing_cidrs` is above 0.

| You see | Likely cause |
|---|---|
| Startup exits with `missing permission` | The ClusterRole lacks a permission an enabled feature needs. |
| Nothing is written | The destination is not enabled, or Istio or Traefik CRDs were installed after startup (restart). |
| `127.0.0.2/32` in an allowlist | No named list has addresses. Check names, scope and status. |
| `access refused` in the log | The source is not in the allowlist, or resolves to a non-public address. |

## Known limitations

- Removing the annotation from an Ingress, Service or NetworkPolicy leaves the last value in place.
- A NetworkPolicy with more than one ingress or egress rule is left alone, and the controller replaces all peers of the rules it does manage.
- With Istio, an `HTTPRoute` without `hostnames` gets no policy.
- Do not annotate both a Gateway and its HTTPRoutes: Istio allows a request that matches any ALLOW policy.
- Annotating a Gateway does nothing on Traefik.
- Any namespace can reference any `ClusterCIDRs` and read its addresses back.
- Remote source width limits (IPv4 `/8`, IPv6 `/20`) do not apply to `spec.cidrs`: `0.0.0.0/0` is accepted there.
- ingress-nginx has been [retired by the Kubernetes project](https://www.kubernetes.dev/blog/2025/11/12/ingress-nginx-retirement/).

## Documentation

<https://ingress-allowlisting-controller.runetes.dev/>, built from [`site/`](site/).
In this repository: [Ingress](docs/ingress.md), [Gateway API](docs/gateway-api.md), [NetworkPolicy](docs/networkpolicy.md), [Service](docs/service.md), [CIDRs](docs/cidrs.md), [Security](docs/security.md), [Architecture](docs/architecture.md), [Metrics](docs/metrics.md), [Functional tests](docs/functional-tests.md), [Releases](docs/releases.md).

## Develop

Needs the Go version in [go.mod](go.mod).

```bash
go test ./...
make lint
make verify-manifests
```

See [CONTRIBUTIONS.md](CONTRIBUTIONS.md) and [CODE-CONTRIBUTIONS.md](CODE-CONTRIBUTIONS.md).

## Licence

[MIT](LICENSE), copyright Adevinta. See also [DISCLAIMER.md](DISCLAIMER.md).
