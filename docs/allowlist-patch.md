# AllowListPatch & AllowListGenerate (alpha)

Four kinds of `ipam.runetes.dev/v1alpha1` let you patch or create objects of any kind from
the CIDRs the controller resolves, instead of relying on its hard-coded writers (Ingress,
Service, NetworkPolicy, Istio, Traefik). With `--allowlist-patch-enabled` a controller starts for
each object (see [Architecture](#architecture)). The two patch kinds change their targets (see
[How a patch is applied](#how-a-patch-is-applied)); the two generate kinds create objects (see
[How objects are generated](#how-objects-are-generated)); with `groupBy` the targets that share a key
are generated together as one object (see [Grouping](#grouping-groupby)).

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

- `targetRef.selector` is a `metav1.LabelSelector` on labels. It is applied by the API server to the
  informer of the kind (as `--httproute-label-selector` is for the HTTPRoute writer), so the objects it
  leaves out cost no traffic and are never reconciled; objects whose labels stop matching are released
  (see [When a target stops matching](#when-a-target-stops-matching)). Without a selector every object
  of the kind is a candidate: a missing or empty selector matches every object of the kind that
  `match` allows (in the reconciler as well as on the informer). A selector that cannot be read (an unknown operator) starts nothing, so
  the controller never watches every object of the kind: the object gets the `Invalid` condition
  (reason `InvalidSelector`) with the parse error, until the selector is fixed. Two objects with the same selector on one kind share an informer, objects
  with different selectors on the same kind each have their own, which goes with its last object.
- `match` is one CEL expression over `.self` (the target) and `.cidrs`; it covers what labels cannot.
- `when` is a CEL expression that must hold for a matching target to be acted on.

Field values are CEL expressions, with no `${}` wrapper. Variables are named for what they are:
`.self`, `.cidrs`, `.item` and `.index` (in `foreach`), `.group` and `.groupKey` (in what a `groupBy`
generates).

In `patch` and `template`, map keys are literal and every string value is an expression, so a
literal string is a CEL string literal (`'"Ingress"'` in YAML). The result keeps its CEL type: a
list stays a list, a number a number. Numbers, booleans and null written in the YAML are kept as is.
The full list of functions is in [CEL function reference](#cel-function-reference).

## Around the writers: kinds that come later, several instances, permissions

Four more behaviours of the hard-coded writers are properties of the controller, not of an object
(`TestParitySelectorRestrictsInformer`, `TestParityLateCRD`, `TestParityTwoPrefixes`,
`TestParityRBACPreflight`):

- **A kind installed after the start.** The hard-coded writers look for the Istio and Traefik CRDs
  once, at start. An object whose target kind, or the kind it generates, is not served yet gets the
  `KindNotFound` condition and is built again every 30 seconds, so the controller starts, with the
  informers of the kinds, as soon as the CRD is installed, with no restart.
- **Several instances.** `--annotation-prefix` is the prefix of the annotations `findAllCIDRS` reads and
  of the ownership labels (`<prefix>/owner-kind`, `owner-namespace`, `owner-name`, `generator`); the
  `app.kubernetes.io/managed-by` label is `ingress-allowlisting-controller`, with the instance's name
  prefix in front when it has one. Instances of different prefixes act on different targets
  (`match: size(findAllCIDRS(.self)) > 0` only holds for the annotations of the instance's prefix), label
  what they generate with their own prefix, and look for what to delete, at start and at each pass, only
  by their own labels, `generator` included: one never sweeps, overwrites or deletes the objects of
  another. A prefix written in a sample (the `granularity` and `merge` annotations of the Istio L7
  samples) is a plain value: another prefix is another copy of the sample. The `status` and the field
  manager of an object are not per instance, though: two instances should not act on one patch or
  generate object, give each its own (their own namespace for the namespaced kinds).
- **Permissions.** Before an object's controller is registered, the controller asks the API server
  (`SelfSubjectAccessReview`) for each verb it needs and does not start it when one is missing: the
  object gets the `RBACMissing` condition, whose message lists what to grant, and is checked again every
  30 seconds, so it starts by itself once the role is granted. When the check itself fails (the API
  server does not answer) the condition is `Unknown` with the error, nothing starts, and the next
  check is at the same interval. For a patch kind that is `get`, `list`
  and `watch` of the targets in every namespace (informers are cluster wide) and `patch` of them, in
  the namespace of the object for `AllowListPatch`, anywhere for the cluster kind. A generate kind needs
  the same reads of its targets, and for the kind it generates `get`, `list`, `watch` and, in its scope,
  `create`, `patch` and `delete`. The startup check of `--allowlist-patch-enabled` still covers the
  four kinds, the CIDRs and the Events, which the controller needs whatever the objects say. What
  `lookup()` reads is not checked (it is only known when an expression runs: a Forbidden is the
  expression's error), and neither is a permission revoked later: the writes fail and are retried with
  backoff.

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
  # groupBy: .self.metadata.annotations["merge-key"]   # one object per group of targets; optional, excludes foreach
  name: .self.metadata.name + "-" + string(.index)   # required
  template:                          # required: the object to create
    apiVersion: '"security.istio.io/v1"'   # a string value is a CEL expression: a literal is quoted
    kind: '"AuthorizationPolicy"'
    spec: {}
```

Without `foreach` one object is generated per target. `ClusterAllowListGenerate` adds
`spec.namespace` (a CEL expression) for the namespace of the generated objects.

### How objects are generated

For each target of `targetRef.kind` (read with a Get at every reconcile), in this order:

1. A namespaced `AllowListGenerate` acts only in its own namespace and writes only there; a target
   being deleted is not written (its objects go with it: by its owner reference, or when it is gone).
2. The target must match the label selector, `match` and `when`. When it does not, or is gone, the
   objects generated for it are deleted. (`when` is evaluated at each reconcile of the target. What
   `lookup()` reads is not watched: a target whose expressions called it is reconciled again every
   10 minutes, a little over the time a namespace is cached, so a changed namespace label, class or
   Gateway is seen within that time. `Options.LookupTTL` sets it; an object that is not there is looked for again after
   `Options.LookupMissingRetry`, 15 seconds. A reconcile that finds nothing to
   change writes nothing.)
3. `foreach` gives the items (`.item`, `.index`); `name` (and, for a cluster kind, `namespace`) and
   `template` are rendered per item. `apiVersion` and `kind` of the template must not depend on a
   variable: the controller watches that kind. The template may set labels and annotations, not
   `metadata.name`, `namespace` or `ownerReferences`: the controller owns them.
4. The objects are in canonical order (by kind, namespace and name). Two items that render the same
   name differently are `Invalid`; identical ones are one object.
5. Each object gets the **ownership labels**, `app.kubernetes.io/managed-by` (the writers' value),
   `<prefix>/owner-kind`, `<prefix>/owner-namespace`, `<prefix>/owner-name` (the target, through
   `labelSafe`) and `<prefix>/generator`, and, when the target can own it, an **ownerReference** to the
   target (`controller: true`, `blockOwnerDeletion: true`, as the writers). A target can own an object
   of its namespace; a cluster-scoped target can own anything; a namespaced target cannot own an
   object of another namespace or a cluster-scoped one, which then has no owner reference and is
   found, and deleted, through its labels.
6. It is applied server-side under the field manager `allowlist-patch/<namespace>.<name>`, **forced**:
   a generated object is ours as a whole, so a field someone else edited is taken back. The write
   cannot overwrite what the ownership check did not see: a new object is created (it fails when the
   name was taken meanwhile) and then applied, an existing one is applied at the resourceVersion that
   was read (it fails when it changed); either failure is retried, and the retry checks whose the
   object is. A namespaced `AllowListGenerate` cannot generate a cluster-scoped object or write in
   another namespace: use a `ClusterAllowListGenerate`. A `spec.namespace` on an `AllowListGenerate`
   (the field is there so that it is not dropped without a word) is `Invalid`, and nothing is written.
7. The objects the target rendered before and does not render now (a rule went, a parentRef went, the
   annotation went) are deleted, after the new ones are written.

**Conflicts are refused, not resolved.** An object that exists under the name to write and does not
carry every ownership label of this target, the generator label of this generate object included, is
not touched: the target gets one `AllowlistPolicyConflict` Warning Event, the entry in
`status.generated` is `Conflict` (with the UID of the object in the way, which is never overwritten or
deleted), `Conflict` is true and `Ready` false. No error is returned: once the other object is deleted
or renamed, the watch of the generated kind reconciles the target and writes it. Labels can be
written by anyone, so they are the line between ours and in the way, not a proof of origin; the
controller's RBAC is what limits who can write the kinds.

**Migrating from a hard-coded writer.** The objects a writer created carry the ownership labels but
no generator label, so a generate object does not adopt them: it reports them as `Conflict`, and a
writer and a generate object never write the same object. To move over, turn the writer's
`--*-support-enabled` flag off (the controller refuses to start a patch or generate object for a kind
whose writer is on: `LegacyWriterActive`), delete the objects the writer created
(`kubectl delete authorizationpolicy -A -l 'app.kubernetes.io/managed-by=ingress-allowlisting-controller,!ipam.runetes.dev/generator'`
for the default prefix), and create the generate object, which writes
them again. Between the delete and the write the allowlist is absent: do it in a maintenance window,
or create the generate object under other names first.

**Drift.** The controller watches the generated kind: an object someone deleted or edited is
written again. The echo of its own writes is ignored (the resourceVersion its apply returned).

**Orphans.** When its controller starts, the object lists what carries its generator label, in the
kinds of its template and of its status: what belongs to a target that no longer exists is deleted
(the target of an object the status does not record is found by listing the targets of the namespace
and comparing `labelSafe` of their names, since the label of a name over 63 characters is cut and
hashed),
and the rest is taken up as recorded, so the reconcile of each target deletes what it no longer
renders even when the status was capped or lost. When the generate object is deleted, everything it
recorded is deleted (not the objects in `Conflict`), and, if the status was capped, everything that
carries its generator label. Every delete checks the labels again: managed-by, generator, and the
owner kind, namespace and name of the target the object was recorded for (for a sweep by label, the
owner kind must be the kind targeted and an owner name must be present).

**A kind that is not served yet.** When the kind of the template is not served, no controller runs
for the object: it gets the `KindNotFound` condition and is tried again every 30 seconds, like a
target kind, so the watch of the generated kind is registered once the kind is installed.

The samples [`istio-l4-policy.yaml`](../config/samples/parity/istio-l4-policy.yaml) and
[`istio-l7-policy.yaml`](../config/samples/parity/istio-l7-policy.yaml) are the Istio writers as
`ClusterAllowListGenerate` objects, with the GatewayClass check, the granularity, the hosts, the names
and the cleanup; the tests `TestParityL4*`, `TestParityL7*`, `TestParityOwnershipLabels`,
`TestParityConflictNotAdopted`, `TestParityOutputDriftRepaired` and `TestParityStartupOrphanCleanup`
pin them (`pkg/generic/parity_istio_*_test.go`). Three things differ from the writers: a route that
attaches to the same Gateway through several parentRefs gets the union of the hostnames (the writers
wrote the last parentRef's), a route without hostnames gets no policy and no log line, and a rule whose
only path matches are regular expressions gets no policy (the writers wrote one without paths, which
allowed the CIDRs on every path of the hosts, more than the rule does; an ALLOW policy denies what no
rule allows, so the paths of that rule are closed until the rule is written with a prefix or exact path).

The merge key of the Istio writer is [`istio-l7-merge.yaml`](../config/samples/parity/istio-l7-merge.yaml),
see [Grouping](#grouping-groupby).

### Grouping (`groupBy`)

`groupBy` is a CEL expression over the target (`.self`, `.cidrs`) that gives the group key: a string, or
a list of strings for a target that belongs to several groups (an HTTPRoute attached to two Gateways is
in one group per Gateway). The targets that give the same key are **generated together, as one object**
per key, rendered from all of them: `name`, `namespace` and `template` see `.group`, the list of the
members (the targets, as `.self` is, ordered by namespace and name), and `.groupKey`, the key. `.self`
and `.cidrs` are not there: a group has no single target. `groupBy` replaces `foreach` (the CRD refuses
both: one object per item or one per group, not both); the items of what the group generates, such as
the rules of a policy, are built from `.group` in the template, with `groupRules()` for the Istio
policy.

```yaml
spec:
  targetRef: {apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute}
  groupBy: .self.metadata.?annotations.orValue({})[?"ipam.runetes.dev/merge"].orValue("")
  namespace: '"gateways"'
  name: '"merged-" + .groupKey'
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'
    data:
      routes: join(.group.map(m, m.metadata.namespace + "/" + m.metadata.name), ",")
```

- **Alone.** A target that is in no group (its key is unusable, see below, or `[]`) is generated alone: the template
  is rendered with `.group` holding only it and `.groupKey` empty, and its object is owned and
  recorded like one without `groupBy` (`source` is the target). A key that is unusable is not an
  error: a value that is not a string or a list of strings, an item of a list that is not a string or
  is empty, or an expression that fails, gives the target no key (the usable items of a list stay) and
  a Warning Event `InvalidMergeKey` on it, once until the message changes; the target is generated
  alone, not rejected. An empty string and `null` are unusable too (they warn); only an empty list `[]`
is "in no group" without an Event. A `name` that evaluates to an empty
  string means *no object* for that group (with `groupBy` only; without it an empty name is `Invalid`):
  a group whose Gateway is not Istio's, or with no member left to allow, has no object, and the one
  written before is deleted.
- **The object of a group.** It carries the ownership labels with the kind of the members as
  `owner-kind`, `GROUP` as `owner-namespace` (no namespace can be called that) and the key
  (`labelSafe`) as `owner-name`, and the generator label. It has **no ownerReference**: a group has no
  single owner, so the controller deletes the object when the group has no member. A cluster kind
  needs `spec.namespace` (a group has no namespace of its own); a namespaced kind writes in its own.
- **Membership.** One List of the targets of the object per reconcile (scoped to its namespace for a
  namespaced kind), then each target's selector, `match`, `when` and `groupBy`; a target that cannot be
  evaluated is left out of the groups and reported at its own reconcile. A reconcile of a target renders
  again its groups, the ones it left since the last sync (which lose it) and the recorded ones that
  have no member any more, so any member can be reconciled and all of them write the same object.
  A reconcile costs one List and the CEL of every target, so a restart costs it once per target: fine
  for the hundreds of routes an allowlist covers, to revisit with metrics beyond. The reconciles of
  one object's groups run one at a time.
- **Lifecycle.** The objects of the groups are written first; what the target had of its own before it
  joined a group (its objects when it was alone, the group it left) is deleted after, and **only when
  every group of the target was written**: where a group's object is refused (an object of that name that
  is not ours, `AllowlistPolicyConflict` Event, `Conflict` entry) or rejected, the target keeps the
  objects it had, which is all it has. That covers the objects a group no longer renders (its name
  changed) as well. In the other direction, a target that stops having a group is generated alone and
  leaves its groups, which the other members keep rendering with it until it does, only once its own
  object is written; refused or rejected, it stays in them (after a restart, a target that came up
  alone has no groups to stay in). The last member leaving deletes the object of the group, a
  deleted target or one that stops matching leaves its groups at once (a target being deleted does,
  without waiting for its finalizers). At start, the recorded groups that have no member (their targets
  went while the controller was down) are deleted, and removing `groupBy` from the spec deletes the
  objects of the groups.
- **Security.** A namespaced `AllowListGenerate` groups the targets of its own namespace only, whatever
  its selector would give: a group never merges what the object cannot write to. A cluster kind groups
  every namespace, as it acts in all of them. A group key is whatever `groupBy` gives, so an
  expression that builds it from user input must validate it (the Istio sample accepts a merge key that
  is a Kubernetes resource name only, so that it cannot contain the `/` that separates the parts of the
  key, and reports the others).
- **Idempotent.** The members are ordered, `groupRules()` is canonical, and the hash and the write
  follow [Idempotent output](#idempotent-output): the same members and CIDRs in another order, a
  reconcile of another member, a restart, write nothing and send no Event.
- **Status.** The entry of the object of a group has `group` (the key) and an empty `source`.

The sample [`istio-l7-merge.yaml`](../config/samples/parity/istio-l7-merge.yaml) is the merge key of
`--httproute-support-enabled` with Istio: the routes with the annotation `ipam.runetes.dev/merge=<key>`
that attach to the same Gateway are one AuthorizationPolicy `merge.{gw}.{key}.{hash8}` in the
Gateway's namespace, the same name the writer gives, whose rules `groupRules()` builds. A route without
a merge key, or with an invalid one, is a group of its own per Gateway (key
`route/{gwNS}/{gw}/{routeNS}/{route}`, which a valid merge key, with no `/`, cannot be) and gets one
policy per Gateway; an invalid key is the `InvalidMergeKey` Warning Event of the route (`warn()`,
once until it changes). Use it **instead of** `istio-l7-policy.yaml`, which generates the policies of
the same routes. `TestParityMergeGroup`, `TestParityMergeHostlessGroupHasNoPolicy`,
`TestParityInvalidMergeKey`, `TestParityMergeLifecycle` and `TestParityMergeRefusedKeepsOwnPolicies`
pin it; `TestGroupBy*`, `TestGrouped*` and `TestMergeGroupShuffledInputWritesNothing` pin the engine
(`pkg/generic/generate_group*_test.go`). It differs from the writers in three ways: a route without a
merge key gets one policy per Gateway listing its paths (the same allow set), not one policy per rule;
that policy is not owned by the route; and the merge key of a route attached to two Gateways is a
group on each, as the writers did.

## Two objects, one change

The Traefik writer did two things for a route: it created a Middleware, and it added an `ExtensionRef`
filter to the route. There is no `targetPatch`: a change of two objects is two objects, a
`AllowListGenerate` for what is created and an `AllowListPatch` for what is changed
([`traefik-middleware.yaml`](../config/samples/parity/traefik-middleware.yaml) is the first half, P28:
the Middleware is named after the route, in its namespace, owned by it, with `ipAllowList.sourceRange`
the sorted CIDRs and the ownership labels). Removing either one removes the change it made: the
Generate's objects are deleted with it, and an `AllowListPatch` with `onRemoval: Revert` gives its
fields back.

**The Patch depends on the generated object through `lookup()`**, in `match`:

```yaml
kind: AllowListPatch
spec:
  targetRef: {apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute}
  match: >-
    lookup("traefik.io/v1alpha1", "Middleware", .self.metadata.namespace, .self.metadata.name)
    .?metadata.name.orValue("") == .self.metadata.name
  patch: {metadata: {annotations: {example.com/middleware: .self.metadata.name}}}
  onRemoval: Revert
```

- Until the Middleware exists the route does not match, so nothing is written: no reference to
  something that is not there. A reconcile that looked up an object that does not exist runs again
  after `Options.LookupMissingRetry` (15 seconds by default), so the patch lands soon after the
  Generate creates the object.
- When the Middleware goes (its Generate was deleted, or someone deleted it and it is not written
  again) the route stops matching and, with `Revert`, the patch is reverted. What `lookup()` reads is
  not watched, so this is seen at the next resync, `Options.LookupTTL` plus 10 percent (11 minutes by
  default).
- **Order caveat.** Deleting the Patch first removes its fields at once, then the Generate removes the
  Middleware: nothing dangles. Deleting the Generate first, or both together, leaves the reference
  for up to one resync interval after the Middleware is gone. A guaranteed order needs the Patch to
  watch the kinds it looks up, which is not part of this alpha.
- A namespaced `AllowListPatch` looks up objects of its own namespace only (`ClusterAllowListPatch`
  for others).

`TestPatchWaitsForTheGeneratedObject`, `TestDeletingThePatchRevertsItAndKeepsTheMiddleware`,
`TestDeletingTheGenerateRevertsThePatch`, `TestDeletingBothRestoresTheStartState` and
`TestPairIsIdempotent` (`pkg/generic/parity_traefik_test.go`) pin the pattern: delete either object, or
both, and the cluster is as it was; the same CIDRs in another order write nothing.

**Pending: the `ExtensionRef` filter on `spec.rules` (P29).** The pattern above works for fields a
server-side apply can own and give back (a map key, an annotation). `spec.rules` of an HTTPRoute is an
atomic list owned as a whole by whoever created the route: an unforced apply of it is a `Conflict`,
and a forced one would make `Revert` remove the route's rules. How a patch may change such a list is
the open question [tjamet/philarmony#1342](https://gitea.jamet.me/tjamet/philarmony/issues/1342); the
Patch half of the Traefik writer (iac 7b) follows its answer, and no sample ships for it until then.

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
| `lookup(apiVersion, kind, namespace, name)`, `lookup(apiVersion, kind, name)` | `map`: the object, an empty map when it does not exist | a Get of another object (a GatewayClass, a Gateway, a Namespace) from an expression; `lookup(...).?spec.controllerName.orValue("")` is the safe read of a field of an object that may not exist. Read once per reconcile; a Namespace is kept 10 minutes. Not watched, so a target that called it is reconciled again every 10 minutes (a little over the cache TTL) to bound the staleness. Restricted, because it runs with the controller's credentials on what users write: **Secrets are never read** (an error), and a namespaced `AllowListPatch` or `AllowListGenerate` reads namespaced objects of its own namespace only (cluster-scoped objects such as a GatewayClass or a Namespace are readable); the cluster kinds read any namespace. | none: it reaches the cluster |
| `labelSafe(s)` | `string` | making a name a label value: invalid characters become `_`, a value over 63 characters is cut to 54 and suffixed with `-<fnv32>` (the ownership labels use it) | none in CEL (`replace` takes no regular expression; the hash needs a function) |
| `name(parts)` | `string` | `parts` joined with `-`, cut to 253 characters with a `-<fnv32>` suffix when longer | `parts.join("-")` for the join; the cut and the hash are the helper |
| `name(parts, discriminators)` | `string` | the same with `-<fnv32 of the sorted, de-duplicated discriminators>` appended when there are some: `{gw}-{route}-{hash of the paths}`, the name the writers give | none (no hash function) |
| `name(readable, identity)` | `string` | `readable.<hash8>`, the first 8 hex digits of a SHA-256 of the identity parts, `readable` cut so that the name fits 253 characters and the hash is whole: names that join parts of several namespaces collide when they only join them | none (no hash function) |
| `istioPaths(rule)` | `list<string>` | the paths of an Istio AuthorizationPolicy for the matches of an HTTPRoute rule: `PathPrefix /a` gives `/a`, `/a/*`; `/` gives `/*`; `Exact` stays; a regular expression is skipped | a `rule.matches.map(...)` with a conditional per path type, about ten lines; not worth repeating, and the translation is the one the writers use |
| `istioPathsSupported(rule)` | `bool` | false when the path matches of a rule are all regular expressions: `istioPaths` is then empty, and an ALLOW policy with no path allows its CIDRs on every path of the hosts, more than the rule does. Filter such rules out (the Istio L7 sample does), so that no policy is written for them. True for a rule with no matches, or whose matches have no path (they match every path), or with at least one translatable path | a `rule.matches` `exists`/`all` over the path types, about three lines; kept next to `istioPaths` so that the two stay in step |
| `gatewayParents(route)` | `list<{namespace, name}>` | the Gateways of the parentRefs of an HTTPRoute, sorted, without duplicates, a parentRef without kind or group being a Gateway and one without namespace being in the route's | a `filter` and a `map` with the defaults, about five lines; the sort and the de-duplication keep the output canonical |
| `gatewayHostnames(route, gateway)` | `list<string>` | the hostnames of the route the Gateway routes for it, sorted, over every parentRef to it: the Gateway API attachment rules (listeners by `sectionName` and `port`, `allowedRoutes.kinds`, `allowedRoutes.namespaces` Same, All, None or Selector, wildcard intersection with the listener hostnames); none for a route that is not accepted or has no hostnames | none practical: the rules are a page of code, and what is allowed stays in Go |
| `groupRules(entries)` | `list<object>`: the `rules` of an Istio AuthorizationPolicy | merging what the members of a group contribute into one policy. An entry is `{"cidrs": [...], "hosts": [...], "paths": [...]}` (no `paths`, or an empty list, is every path): the rules are one per CIDR set, ordered by the set, never sharing a rule between two sets (a CIDR allowed on one host must not gain another); inside a rule the entries of the same hosts are one operation whose paths are the union of theirs, unless one of them has none, which lifts the restriction for those hosts; operations of the same paths are compacted, joining their hosts; an entry without hosts or CIDRs is left out (its rule would allow its CIDRs on every host of the Gateway). Every list is sorted and de-duplicated, whatever the order of the entries. | none practical: the grouping by CIDR set, host set and path set, the compaction and the canonical order are a page of Go with maps keyed by sorted lists, which CEL has no way to write short; what is allowed stays in Go |
| `warn(reason, message)` | `bool`, always `true` | reporting a value that is wrong without failing: a Warning Event with `reason` and `message` on the target being reconciled, once until the message changes. It is `true` so that `valid \|\| !warn(...)` is a check that reports; it records nothing where the expression is not the one of the target being reconciled (the `groupBy` of the other members of a group) | none: CEL has no side effect. `fail()` leaves the target untouched, `warn()` lets the expression go on (the invalid merge key is ignored, the route renders alone) |
| `cel.bind(name, value, body)` | the body | naming a value used twice in one expression | `ext.Bindings` (cel-go), enabled as is |

Variables: `.self` (the target as it is in the cluster), `.cidrs` (the CIDRs of the object, as
`list<string>`), `.item`, `.index`, `.group` (`list<object>`, the members of the group), `.groupKey`
(`string`, empty for a target generated alone). A variable that does not exist where the expression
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
- `groupRules()` is canonical (rules ordered by CIDR set, operations by paths, lists sorted), and `.group`
  is ordered by namespace and name.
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
  supervisor writes `KindNotFound`, `RBACMissing` and `LegacyWriterActive` under another, so neither removes the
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
| `source`, `group` | generated entries only: the target (and foreach item key) it was generated for, and its `groupBy` key; the object of a group has a `group` and no `source`, one generated alone a `source` and no `group` |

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
asks for them. The permissions on the kinds the objects target and write differ per object: they
are checked per object, before its controller starts (see [Around the
writers](#around-the-writers-kinds-that-come-later-several-instances-permissions)), and grant them
with the chart's `rbac.extraRules` (iac 9). `--allowlist-patch-cel-cost-limit` caps the cost of one expression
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
  picked up;
- **waits** for the permissions it needs on the target kind and on the kind it generates: the object
  gets the `RBACMissing` condition and is checked again every 30 seconds.

The supervisor's conditions are applied server-side under their own field manager
(`allowlist-patch-supervisor`) and only when they change. The informer of a target kind carries the
label part of `targetRef.selector`.

An informer exists per target kind while a controller uses it: it starts with the first controller
and stops with the last, so `Informers()` is empty once the last object is deleted.

The controller of a patch object is the patch controller (`generic.NewPatchFactory`); the one of a
generate object is the generate controller (`generic.NewGenerateFactory`). A reconciler that
implements `generic.Starter` is started once, right after its controller is registered (the generate
controller's orphan cleanup); an error is retried by building the controller again.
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
