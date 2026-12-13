# Ingress Allowlisting Controller

A Kubernetes controller that manages IP allowlisting for Ingress, Gateway API, and NetworkPolicy resources, driven by custom `CIDRs` / `ClusterCIDRs` CRDs and optional remote CIDR sources.

## Features

| Source | Destination | Requires |
|---|---|---|
| `kind: Ingress` | `metadata.annotation:`<br>`nginx.ingress.kubernetes.io/whitelist-source-range` | nginx Ingress Controller |
| `kind: Gateway` | `kind: AuthorizationPolicy` (L4, gateway-scoped) | Gateway API + Istio |
| `kind: HTTPRoute` | `kind: AuthorizationPolicy` (L7, per-route) | Gateway API + Istio |
| `kind: HTTPRoute` | `kind: Middleware` (IPAllowList, per-route) | Gateway API + Traefik |
| `kind: NetworkPolicy` | `spec.ingress[].from[].ipBlock`<br>AND/OR<br>`spec.egress[].to[].ipBlock` | CNI with NetworkPolicy support (e.g. Calico, AWS VPC CNI) |
| `kind: Service` | `spec.loadBalancerSourceRanges` | `type: LoadBalancer` + a load balancer that honours source ranges |

> **Deprecated:** these hard-coded writers, selected by the `--*-support-enabled` flags, keep working
> unchanged, and `AllowListPatch` / `AllowListGenerate` objects (alpha) replace them, with one tested
> sample per writer and a migration: [docs/allowlist-patch.md](docs/allowlist-patch.md#migrating-from-the-hard-coded-writers-deprecated).

Istio and Traefik support is **auto-detected** at startup — no flags needed. The controller checks which CRDs are installed and registers only the relevant writers.

## Installation

Requires **Kubernetes 1.32** or later: the chart refuses older versions (`kubeVersion`).

```bash
helm install ingress-allowlisting-controller \
  oci://ghcr.io/runetes/charts/ingress-allowlisting-controller --version X.Y.Z \
  --namespace ingress-allowlisting --create-namespace
```

`X.Y.Z` is a [release](https://github.com/runetes/ingress-allowlisting-controller/releases) that
has a chart (none up to `v0.1.9`), without the `v`; the chart runs that release's image.
`--version 0.0.0-latest` is the last `main` build. See
[Releases and versions](docs/releases.md#chart), also for Argo CD.

Verify:
```bash
kubectl get pods -n ingress-allowlisting
```

By default every kind the controller writes allowlists to is off: it only reconciles `CIDRs` and
`ClusterCIDRs`, and warns about it at startup. Enable the kinds you use, for example:

```bash
helm upgrade --install ingress-allowlisting-controller \
  oci://ghcr.io/runetes/charts/ingress-allowlisting-controller --version X.Y.Z \
  --namespace ingress-allowlisting --set ingress.enabled=true --set httproute.enabled=true
```

The values are `ingress`, `gateway`, `httproute`, `networkpolicy` and `service` (`.enabled`).
These flags are deprecated (see above). Their replacement is `allowlistPatch.enabled`, which runs the
controllers of the `AllowListPatch` and `AllowListGenerate` kinds (`allowlistPatch.celCostLimit` caps
their CEL expressions); the access they need to the kinds they target is `rbac.extraRules`, with an
example per writer in [docs/allowlist-patch.md](docs/allowlist-patch.md#installing-with-the-chart).
With them the chart also installs a validating admission webhook for these four kinds
(`allowlistPatch.webhook.*`): it refuses an expression that does not compile or a patch the schema of
its kind does not fit, and warns of what a dry-run apply shows. Its certificate comes from cert-manager
when the cluster has it, else the chart generates one (`allowlistPatch.webhook.certificate.source`);
`allowlistPatch.webhook.failurePolicy: Ignore` lets these four kinds through while it is down. See
[Validation by the admission webhook](docs/allowlist-patch.md#validation-by-the-admission-webhook).
`headersFrom` in remote CIDR sources needs `httpHeadersEnabled: true` (off by default) and
`cidrSource.allowlist`. Only Secrets and ConfigMaps labelled
`<annotationPrefix>/cidr-header-source=true` (or matching `secretLabelSelector`) can be read; see
[Headers from Secrets and ConfigMaps](docs/cidrs.md#headers-from-secrets-and-configmaps-headersfrom).

By default the controller runs as a single replica. For more, enable leader election: only the
leader reconciles, the others take over within seconds. The chart then adds a Role for the lease
in the release namespace and a PodDisruptionBudget, and refuses several replicas without it.

```bash
helm upgrade --install ingress-allowlisting-controller \
  oci://ghcr.io/runetes/charts/ingress-allowlisting-controller --version X.Y.Z \
  --namespace ingress-allowlisting --set replicaCount=2 --set leaderElection.enabled=true
```

## Documentation

- [Ingress](docs/ingress.md)
- [Gateway API — Gateway & HTTPRoute (Istio + Traefik)](docs/gateway-api.md)
- [NetworkPolicy](docs/networkpolicy.md)
- [Service (loadBalancerSourceRanges)](docs/service.md)
- [CIDRs & ClusterCIDRs CRDs](docs/cidrs.md)
- [AllowListPatch & AllowListGenerate CRDs (alpha)](docs/allowlist-patch.md)
- [Security considerations](docs/security.md)
- [Architecture & support matrix](docs/architecture.md)
- [Metrics](docs/metrics.md)
- [Functional tests (real cluster, local only)](docs/functional-tests.md)
- [Releases and versions](docs/releases.md)

## Quick start

Define your IP ranges as a `ClusterCIDRs` object:

```yaml
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterCIDRs
metadata:
  name: office-ips
spec:
  cidrs:
  - 10.0.0.0/8
  - 192.168.0.0/16
```

Then reference it from any supported resource:

```yaml
metadata:
  annotations:
    ipam.runetes.dev/cluster-allowlist-group: office-ips
```

The annotation value can be a comma-separated list: `office-ips,partner-ips,cloudfront`.

See [CIDRs & ClusterCIDRs](docs/cidrs.md) for namespace-scoped CIDRs, remote HTTP sources, and GitHub-hosted lists.

## Documentation

<https://ingress-allowlisting-controller.runetes.dev/>, built from [`site/`](site/) and published by
[`.github/workflows/pages.yml`](.github/workflows/pages.yml) on a push to `main`.
