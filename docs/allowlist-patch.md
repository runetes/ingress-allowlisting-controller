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

In `patch` and `template`, map keys are literal and every string value is an expression, so a
literal string is a CEL string literal (`'"Ingress"'` in YAML). The result keeps its CEL type: a
list stays a list, a number a number. Numbers, booleans and null written in the YAML are kept as is.
The full list of functions is in [CEL function reference](#cel-function-reference).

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
    apiVersion: '"security.istio.io/v1"'   # a string value is a CEL expression: a literal is quoted
    kind: '"AuthorizationPolicy"'
    spec: {}
```

Generated objects are owned by their target when it can own them, and carry ownership labels so
the controller finds and deletes them otherwise. Without `foreach` one object is generated per
target. `ClusterAllowListGenerate` adds `spec.namespace` (a CEL expression) for the namespace
of the generated objects.

## CEL function reference

Expressions are plain CEL. Native CEL and the cel-go extensions come first (`ext.Lists`,
`ext.Strings`, `ext.Encoders`, optionals: `sort()`, `distinct()`, `split`, `lowerAscii`,
`base64.encode`, `?.`...). The controller adds a helper only where CEL cannot do the job or
where it would take heavy boilerplate. Each one is listed with what it replaces and whether
cel-go has an alternative. Evaluation is capped by `--cel-cost-limit`.

| Function | Returns | Boilerplate it removes | cel-go alternative |
|---|---|---|---|
| `findAllCIDRS(.self)` | `list<list<string>>`, one list per group the target names | resolving the target's group annotations against `CIDRs` and `ClusterCIDRs`, with the `AllowlistGroupNotFound` Event and `missing_cidrs` metric for a missing group, then reading each source | none: it reaches the cluster, and what is allowed stays in Go |
| `join(list, sep)` | `string` | the spelling only: same as the member `list.join(sep)` | `list.join(sep)` (`ext.Strings`); the global form is an alias |
| `flatten(list)` | `list` | the spelling only: same as the member `list.flatten()`, one level | `list.flatten()` (`ext.Lists`); the global form is an alias |

Variables: `.self` (the target as it is in the cluster), `.cidrs` (the CIDRs of the object, as
`list<string>`), `.item`, `.index`, `.group`. A variable that does not exist where the expression
runs (`.item` in a patch) is a compile error, and so is a misspelled function: nothing falls back
to a literal string.

### Canonical output

Which outputs are already in canonical order:

- `findAllCIDRS` returns every list normalised (a bare IP becomes `/32` or `/128`, IPv6 lower
  case and compressed), sorted and de-duplicated, and the lists themselves ordered by content with
  identical lists dropped. `join(flatten(findAllCIDRS(.self)), ",")` is therefore the same string
  whatever the order of the CIDRs in a `CIDRs` object, in a remote source, or across `CIDRs` objects.
  A CIDR that appears in two groups appears twice after `flatten`; use `.distinct()` to drop it
  and `.sort()` to order the whole flattened list: `join(flatten(findAllCIDRS(.self)).sort().distinct(), ",")`.
- `.cidrs` is canonical as well.
- Maps are written with sorted keys, so a map built in CEL does not change the output.
- Lists you build yourself keep your order; sort them when their source has no order.

The engine hashes the rendered object (SHA-256 of its JSON with sorted keys); that is the `hash`
recorded in status.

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
