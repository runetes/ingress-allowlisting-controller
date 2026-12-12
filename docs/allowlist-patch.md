# AllowListPatch & AllowListGenerate (alpha)

Four kinds of `ipam.runetes.dev/v1alpha1` let you patch or create objects of any kind from
the CIDRs the controller resolves, instead of relying on its hard-coded writers (Ingress,
Service, NetworkPolicy, Istio, Traefik). This page describes the API; the controllers that act on
it land in later releases, so today the kinds are accepted and validated but nothing reconciles them.

| Kind | Scope | Does |
|---|---|---|
| `AllowListPatch` | namespace | sets fields of existing objects of one kind, in its own namespace |
| `ClusterAllowListPatch` | cluster | the same, for targets of every namespace |
| `AllowListGenerate` | namespace | creates objects, in its own namespace, per matching target |
| `ClusterAllowListGenerate` | cluster | the same, in any namespace (`spec.namespace`) |

The cluster kinds exist because a namespaced object cannot own a cluster-scoped or
cross-namespace object, and because the CIDRs a patch uses may be `ClusterCIDRs`.

## Choosing the targets

```yaml
spec:
  targetRef:
    apiVersion: networking.k8s.io/v1   # required
    kind: Ingress                      # required
    selector:                          # optional, a standard label selector
      matchLabels: {app: web}
  match: .self.metadata.annotations["ipam.runetes.dev/allowlist-group"] != ""   # optional, CEL
  when: .self.spec.type == "LoadBalancer"                                        # optional, CEL
```

- `targetRef.selector` is a `metav1.LabelSelector` on labels. It narrows what the controller watches.
- `match` is one CEL expression over `.self` (the target) and `.cidrs`; it covers what labels cannot.
- `when` is a CEL expression that must hold for a matching target to be acted on.

Field values are CEL expressions, with no `${}` wrapper. Variables are named for what they are:
`.self`, `.cidrs`, `.item` and `.index` (in `foreach`), `.group` (in `groupBy`).

## AllowListPatch

```yaml
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: web-allowlist, namespace: web}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    metadata:
      annotations:
        nginx.ingress.kubernetes.io/whitelist-source-range: join(flatten(findAllCIDRS(.self)), ",")
  onRemoval: Retain
```

`patch` is applied server-side. `onRemoval` is `Retain` (default: the written fields stay, the
fail-closed behaviour of the hard-coded writers) or `Revert` (the fields this object owns are removed).

## AllowListGenerate

```yaml
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: gateway-policy, namespace: web}
spec:
  targetRef: {apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute}
  foreach: .self.spec.rules          # one object per item; optional, excludes groupBy
  # groupBy: .self.metadata.annotations["merge-key"]   # one object per group; optional, excludes foreach
  name: .self.metadata.name + "-" + string(.index)   # required
  template:                          # required: the object to create
    apiVersion: security.istio.io/v1
    kind: AuthorizationPolicy
    spec: {}
```

Generated objects are owned by their target when it can own them, and carry ownership labels so
the controller finds and deletes them otherwise. Without `foreach` one object is generated per
target. `ClusterAllowListGenerate` adds `spec.namespace` (a CEL expression) for the namespace
of the generated objects.

## Validation by the API server

The CRDs refuse, at write time and without a webhook:

- a `targetRef.apiVersion` that is not `[group/]version` and a `targetRef.kind` that is not
  CamelCase without a group (`ingress`, `networking/Ingress`);
- a change of `targetRef.apiVersion` or `targetRef.kind` after creation (they are immutable: the
  tracked objects belong to that kind; delete and recreate to change it; the selector may change);
- an empty `match`, `when`, `foreach`, `groupBy` or `namespace`;
- `foreach` and `groupBy` together (one object per item or one per group, not both);
- an `onRemoval` other than `Retain` or `Revert`, and a missing `targetRef`, `patch`, `name` or
  `template`.

What needs the controller's CEL functions and the target's schema (do the expressions compile, does
the rendered object fit its kind) is checked later by the controller, not here.

## Status

`status.conditions` (`Ready`, `KindNotFound`, `RBACMissing`, `LegacyWriterActive`, `Conflict`,
`Invalid`, `StatusTruncated`), `status.matchedTargets`, `status.outputs` and
`status.observedGeneration`. `Invalid` is true while a CEL expression or a rendered object is
rejected; its message carries the CEL or API server error.

### Tracked objects

A patch kind lists every object it patched in `status.patched[]`; a generate kind lists every
object it created in `status.generated[]`. These lists are what cleanup and `Revert` read, so a
controller restart removes exactly what was recorded. An entry holds:

| Field | Meaning |
|---|---|
| `apiVersion`, `kind`, `name`, `uid` | identity, required (`namespace` is empty for cluster-scoped objects) |
| `observedGeneration`, `resourceVersion` | of the object after the last write |
| `lastApplied` | when the controller last wrote it; it changes only when a write happened |
| `state` | `Applied`, `Conflict` (write refused, nothing changed) or, for patches only, `Reverted` |
| `hash` | hash of the rendered output last written |
| `source`, `group` | generated entries only: the target (and foreach item key) it was generated for, and its `groupBy` value |

**Cap.** Each list holds at most 500 entries (about 200 KiB), so a selector matching thousands of
objects cannot push the object past the etcd size limit. Beyond that the extra objects are not
listed individually, `matchedTargets` and `outputs` keep counting them, and the `StatusTruncated`
condition is true. They are still patched or generated and are found again through their
ownership labels and field manager.

### Idempotent output

The output is canonical: CIDR lists are sorted, de-duplicated and normalised by the engine, and
groups, `foreach` items and generated names have a stable order, so the same CIDRs in another
order render the same bytes. The `hash` of an entry is the contract: when the rendered output
hashes the same as the recorded one, nothing is written (no apply, no status update, no Event),
so a write cannot retrigger its own watch. (The engine and the skip logic arrive with the
controllers; the fields are in place now.)

The hard-coded writers keep working unchanged.
