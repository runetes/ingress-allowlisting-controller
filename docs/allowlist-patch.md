# AllowListPatch & AllowListGenerate (alpha)

Four kinds of `ipam.runetes.dev/v1alpha1` let you patch or create objects of any kind from
the CIDRs the controller resolves, instead of relying on its hard-coded writers (Ingress,
Service, NetworkPolicy, Istio, Traefik). With `--allowlist-patch-enabled` a controller starts for
each object (see [Architecture](#architecture)). The two patch kinds change their targets (see
[How a patch is applied](#how-a-patch-is-applied)); the two generate kinds are accepted and validated,
but do not create anything yet.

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

### How a patch is applied

For each target of `targetRef.kind` (the controller reads it with a Get at every reconcile: the
informers are metadata-only), in this order:

1. A namespaced `AllowListPatch` acts only in its own namespace; a target being deleted
   (`deletionTimestamp`) is not written.
2. The target must match the label selector, then `match`. A target that does not match is
   [released](#when-a-target-stops-matching).
3. `when` must hold; when it does not, the target is left as it is (no write, no Event).
4. `patch` is rendered: every string is a CEL expression. A `fail(reason, message)` in it
   (see [CEL function reference](#cel-function-reference)) leaves the target untouched and records a
   Warning Event with that reason.
5. The rendered patch is applied by **server-side apply**, under the field manager
   `allowlist-patch/<namespace>.<name>` (`allowlist-patch/.<name>` for a cluster kind), **without
   forcing**: the identity (`apiVersion`, `kind`, `name`, `namespace`) is the target's, whatever the
   patch says.
6. `status.patched` records the target (see [Tracked objects](#tracked-objects)).

**Conflicts are refused, not resolved.** When another field manager owns a field the patch sets
with another value, the API server answers 409 and the controller changes nothing: the entry of the
target is `Conflict`, the `Conflict` condition is true (and `Ready` false), and the target gets a
`AllowlistPatchConflict` Warning Event naming the fields. It is tried again when the target changes
(for instance once the other manager lets go of the field). This is the SSA ownership at work:
`nginx.ingress.kubernetes.io/whitelist-source-range` written by another tool is a conflict; so is a
rule in a NetworkPolicy's `egress` that a user wrote (an atomic list is owned as a whole, see the
[NetworkPolicy sample](../config/samples/parity/networkpolicy-peers.yaml)). A `conflictPolicy` to force
the ownership is not part of this alpha.

**Invalid.** An expression that does not compile or evaluate, a result that is not an object, or a
rendered object the API server rejects (422) sets the `Invalid` condition with the CEL or API server
error and its target; the target is tried again every minute and on every change of the target or of
the CIDRs it names. An edit of the patch object takes effect at once.

#### When a target stops matching

The group annotation is removed, the labels change, `match` is false: the target is released.

- `onRemoval: Retain` (default): the fields stay in place (fail closed), the controller logs it once and
  forgets the target (it leaves `status.patched`).
- `onRemoval: Revert`: the controller applies an empty object under its field manager, which removes
  the fields only it owns (a field another manager also owns stays). The entry stays in
  `status.patched` with state `Reverted`, and goes back to `Applied` if the target matches again.

The same revert runs, for every recorded target, when the patch object is deleted (the supervisor calls
`Cleanup`); with `Retain` nothing is touched. Cleanup reads the lists the controller recorded in
the status, so after a restart exactly those objects are reverted. When the status was capped (see
[Tracked objects](#tracked-objects)) it also reverts the targets that hold fields of its field manager
beyond the cap.

The objects have no finalizer: a patch object deleted while the controller is down is not cleaned up.

#### What watches reconcile a target

A change of the target itself, of a `CIDRs` object of the target's namespace or of a `ClusterCIDRs` object
the target names in its group annotations (`<prefix>/allowlist-group`, `<prefix>/cluster-allowlist-group`),
and the edit of the patch object (the controller is replaced and reconciles every target). The
controller ignores the echo of its own writes: an update event whose resourceVersion is the one its
last apply returned. When the targets a CIDRs change concerns cannot be listed (after a few tries), the
targets the object patched are reconciled instead, so a change is never dropped.

A group a target names that is missing is reported (`AllowlistGroupNotFound` Event, `missing_cidrs`
series) only for a target that passes `match` and `when`; a target left alone is not. A Warning
Event of a refused or failed target is recorded when the refusal starts or changes, not at every
reconcile. Cleanup does not write a target that is being deleted.

### Parity with the hard-coded writers

`config/samples/parity/` holds one sample per legacy writer, each pinned by tests that run the writer's
scenario through the patch controller (`pkg/generic/parity_*_test.go`, on a real API server):

| Sample | Legacy writer | Tests |
|---|---|---|
| `ingress-whitelist.yaml` | `--ingress-support-enabled`: ingress-nginx allowlist annotation | `TestParityIngressWhitelist`, `TestParityNoopUpdate`, `TestParityCIDRsChangeEnqueues`, `TestParityMissingGroupEventAndMetric`, `TestParityAnnotationRemovalRetains`, `TestParityDeletingTargetSkipped` |
| `service-source-ranges.yaml` | `--service-support-enabled`: `loadBalancerSourceRanges`, LoadBalancer only, Gateway-owned Services skipped | `TestParityServiceSourceRanges`, `TestParityServiceNotLoadBalancerSkipped`, `TestParityGatewayOwnedServiceSkipped` |
| `networkpolicy-peers.yaml` | `--networkpolicy-support-enabled`: one rule per policy type with `ipBlock` peers, ports kept, more than one rule refused | `TestParityNetworkPolicyPeers`, `TestParityNetworkPolicyRuleOfAnotherManagerIsRefused`, `TestParityNetworkPolicyMultipleRules` |

Two things differ from the hard-coded writers, both from the server-side apply:

- A value another manager owns is a conflict (see above), where the writers overwrote it. For a
  NetworkPolicy, the rule a user wrote before the patch is refused; the rule the patch wrote is kept
  when a user adds ports to it (the patch re-renders them), but a later change of the CIDRs then
  conflicts with the user's ownership of the list.
- A group that cannot be resolved yields `127.0.0.2/32` from `findAllCIDRS`, as the writers do, so an
  empty allowlist never reads as "allow everyone".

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
| `fail(message)`, `fail(reason, message)` | never (an error) | saying that this target cannot be handled: the target is left as it is and gets a Warning Event with `reason` (`TemplateFailed` for the one-argument form) and `message`, instead of the template being reported broken (`Invalid`) | none: CEL has no way to raise a typed error |
| `cel.bind(name, value, body)` | the body | naming a value used twice in one expression | `ext.Bindings` (cel-go), enabled as is |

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
rejected; its message carries the CEL or API server error. For a patch kind:

- `matchedTargets` counts the targets that match, `outputs` the ones whose patch is applied;
- `Ready` is true while no target is refused or invalid; `Conflict` is true while a target is
  refused (the message lists up to three); `StatusTruncated` while the lists are capped;
- the controller writes these under its own field manager (`allowlist-patch-controller`) and the
  supervisor writes `KindNotFound` and `LegacyWriterActive` under another, so neither removes the
  other's conditions. The status is written only when it differs from what the API holds: a reconcile
  that decides the same writes nothing.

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
so a write cannot retrigger its own watch. `lastApplied` changes only when an apply happened.

The patch controller skips the apply when the hash equals the recorded one **and** the target still
holds every field the patch sets (a read of the Get it made anyway): a field someone removed is put
back, a CIDRs object whose CIDRs only changed order is not an event. The tests shuffle the CIDRs
of a `CIDRs` object, of a remote source and across two `CIDRs` objects, and count the API writes
(zero), compare the hash and the Events (`TestShuffledCIDRs...`, run with `-race -count=3 -shuffle=on`).

## Architecture

`--allowlist-patch-enabled` (off by default, alpha) registers `pkg/generic`. It needs the four CRDs
and the permission to get, list and watch them and to patch their `status`; the startup RBAC check
asks for them. The permissions on the kinds the objects target and write (`get`, `list`, `watch`
and `patch` of each, and the CIDRs kinds) are not checked yet: grant them with the chart's
`rbac.extraRules` (iac 9). `--allowlist-patch-cel-cost-limit` caps the cost of one expression
(default 1,000,000), because the objects are written by users.

```text
controller-runtime manager (leader election, as the legacy controllers)
├── a supervisor per kind: AllowListPatch, ClusterAllowListPatch, AllowListGenerate, ClusterAllowListGenerate
└── dcr manager (added with mgr.Add: it runs on the leader only)
    └── one controller per patch or generate object, watching its targetRef kind
```

The supervisors read the objects through controller-runtime; the controllers of the objects run in a
[dynamic-controller-runtime](https://github.com/runetes/dynamic-controller-runtime) (dcr) manager,
which starts and stops controllers, and the informers behind them, at run time. dcr watches metadata
only and ships no client: the controller gives each reconciler its own dynamic client (the targets
and what is generated), an `events.k8s.io` recorder and the controller-runtime client (the objects
themselves, with their status).

Per object, the supervisor:

- **starts** a dcr controller named `<kind>.<namespace>.<name>` that reconciles the targets of
  `targetRef.kind`, built by the `Factory` of the patch or generate controller;
- **replaces** it when `metadata.generation` changes, that is on a change of the spec (a status write
  does not): the replacement is built first, takes over what the old controller had queued and
  reconciles every target again, and a build that fails leaves the old controller running;
- **removes** it when the object is deleted, then calls `Cleanup` if the reconciler has one. The
  objects have no finalizer, so `Cleanup` is called with the object as last seen, `status` included;
  it runs again after an error. An object deleted and created again between two events is
  cleaned up as the one it replaced;
- **does not start** it while the legacy writer of the target kind is enabled (`--ingress-support-enabled`
  for `Ingress`, `--service-support-enabled`, `--networkpolicy-support-enabled`,
  `--gateway-support-enabled` for `Gateway`, `--httproute-support-enabled`): both writers would change
  the same field. The object gets the `LegacyWriterActive` condition instead;
- **waits** for a target kind the cluster does not serve: the object gets the `KindNotFound`
  condition and is tried again every 30 seconds, so a CRD installed after the controller started is
  picked up. Both conditions are applied server-side under their own field manager
  (`allowlist-patch-supervisor`) and only when they change.

An informer exists per target kind while a controller uses it: it starts with the first controller
and stops with the last, so `Informers()` is empty once the last object is deleted.

The controller of a patch object is the patch controller (`generic.NewPatchFactory`); the one of a
generate object is still a stub that accepts every request until the generate controller lands.
dcr's own metrics (`controller_runtime_reconcile_*` of its controllers) are in dcr's
registry, which this release does not serve.

### What a patch or generate controller implements

A `generic.Factory` builds the reconciler of one object from a `generic.Object`:

| `Object` field | Content |
|---|---|
| `Kind`, `Key`, `UID`, `Generation` | which of the four kinds, name (and namespace) and the generation the snapshot was taken at |
| `Target` | the `GroupVersionKind` of `spec.targetRef` |
| `Targeting` | `spec.targetRef`, `match` and `when` |
| `Patch` or `Generate` | the spec of a patch kind, or of a generate kind (`Namespace` empty for `AllowListGenerate`); the other is nil |
| `Source` | a copy of the API object as read, status included |
| `Deps` | `Dynamic` (client-go dynamic client), `Events` (`events.k8s.io` recorder), `Client` (controller-runtime client), `Mapper` (REST mapper of the target kind, which rediscovers on a miss) |

The snapshot never changes: a spec edit builds a new reconciler, so a reconciler needs no lock around
its configuration. The factory also receives the dcr builder, already set to reconcile `Target`, to
add `Owns` and `Watches`; the reconciler's `Reconcile` gets the name of one target. A reconciler
that implements `Cleaner` is called on removal.

The hard-coded writers keep working unchanged.
