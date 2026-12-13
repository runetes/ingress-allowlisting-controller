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

| Field | Meaning |
|---|---|
| `mode` | `Apply` (default): server-side apply, the fields are owned and given back by the API server. `Update`: read, merge, write with the resourceVersion, for what apply cannot own, see [Mode Update](#mode-update) |
| `revert` | mode `Update` only: what to write to take the patch back, a tree of expressions like `patch`. Required with `mode: Update` and `onRemoval: Revert` |

The CRD refuses `revert` without `mode: Update`, and `mode: Update` with `onRemoval: Revert` and no
`revert`; the admission webhook does too, and compiles `revert` and checks it against the schema of the
target as it does `patch`.

### Mode Update

Server-side apply owns what it writes, so a list that is atomic in the schema (the `rules` of an
HTTPRoute, the `egress` of a NetworkPolicy) is owned **as a whole** by whoever wrote it: applying another
value is a `Conflict`, and forcing it would take the list from its author, and `Revert` would then remove
it. `mode: Update` is for these. For each target the controller:

1. renders `patch` from the target as it is (`.self`), so the expressions say what to add to the list, and
   leave it as it is once it is there (`exists(...) ? r : merge(r, ...)` in the Traefik sample);
2. when the target already holds the render, writes nothing (idempotent: the same CIDRs in another order,
   a resync, a repeated event write nothing, and the `hash` of the status entry is unchanged);
3. otherwise merges the render into the target like a JSON merge patch does (maps by key, a `null`
   removes a key, lists and scalars are replaced as a whole; see `merge()` in the
   [CEL function reference](#cel-function-reference)) and **updates** it with the resourceVersion it read.
   When the target changed meanwhile the API server refuses, and the controller reads the target again and
   renders again from it, up to 5 times, so another writer's change is kept, never written over. It then
   fails and is retried with backoff.

A target deleted between the read and the write is no error: it is forgotten. A target that is being
deleted (a `deletionTimestamp`, even one that appeared after the read) is not written, by the patch or
by `revert`, as in mode `Apply`.

`mode` cannot change on an object (the CRD refuses it): what one mode wrote is taken back by that mode, so
to switch, delete the object (with `onRemoval: Revert`, its fields are taken back) and create it again.

What differs from `Apply`:

- **No ownership.** A field another manager wrote is overwritten when the patch sets it, and nothing says
  which fields are the patch's own: `revert` does, and the user writes it. There is no `Conflict` state.
- **Revert** (`onRemoval: Revert`) renders `revert` from the target as it is then, merges and writes it
  like the patch; a target that does not hold what the patch added is not written. It runs when the patch
  object is deleted (before anything else it depends on goes: the Middleware of the Traefik pair stays
  until its Generate is deleted), when the target stops matching (`match` false, labels changed, the
  `lookup()`ed object gone) and when `when` turns false. `Retain` leaves everything, as in mode `Apply`.
  With `Apply`, `when` false leaves the target as it is.
- **Permissions**: `update` of the target kind instead of `patch` (`rbac.extraRules`; the startup check
  and the admission dry-run ask for the verb the mode needs).
- **Kinds with a status subresource**: only the main resource is written; the update ignores `status`.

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

The hard-coded writers are deprecated: see [Migrating from the hard-coded writers](#migrating-from-the-hard-coded-writers-deprecated),
which has one tested sample per writer.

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

**The `ExtensionRef` filter on `spec.rules` (P29)** is that pattern with `mode: Update`. The example above
works for fields a server-side apply can own and give back (a map key, an annotation). `spec.rules` of
an HTTPRoute is an atomic list owned as a whole by whoever created the route: an unforced apply of it is
a `Conflict`, and a forced one would make `Revert` remove the route's rules. [Mode Update](#mode-update)
writes the list back with an optimistic lock and takes only the filters off with `spec.revert`; the
sample is [`traefik-extension-ref.yaml`](../config/samples/parity/traefik-extension-ref.yaml), shown in
[Traefik](#traefik---httproute-support-enabled).

## Installing with the chart

```bash
helm upgrade --install ingress-allowlisting-controller \
  oci://ghcr.io/runetes/charts/ingress-allowlisting-controller --version X.Y.Z \
  --namespace ingress-allowlisting \
  --set allowlistPatch.enabled=true \
  --values rbac.yaml
```

- The chart installs the six CRDs of `ipam.runetes.dev` (`CIDRs`, `ClusterCIDRs` and the four kinds of
  this page) from its `crds/` directory. Helm installs them once and never upgrades them: on an upgrade
  apply `config/crd/bases` yourself.
- `allowlistPatch.enabled` passes `--allowlist-patch-enabled` (off by default) and grants the controller
  `get`, `list` and `watch` of the four kinds and `patch` of their `status`, which is what its startup
  check asks for. `allowlistPatch.celCostLimit` passes `--allowlist-patch-cel-cost-limit`, the maximum
  estimated cost of one CEL expression of these objects (users write them); unset, the default applies.
- `allowlistPatch.webhook.*` runs the [admission webhook](#validation-by-the-admission-webhook) of the four
  kinds, on by default with `allowlistPatch.enabled`. It adds a Service (`<release>-webhook`, port 443),
  a `ValidatingWebhookConfiguration`, the serving certificate (cert-manager when the cluster has it,
  else one the chart generates: `allowlistPatch.webhook.certificate.source` is `auto`, `cert-manager`
  or `generated`; `certificate.issuerRef` names your own issuer), a read-only rule for the discovery
  and OpenAPI documents of the API server (`/api`, `/apis`, `/openapi/v3`: already the default of every
  authenticated user, written in the ClusterRole so that it is not assumed), `create` of
  `subjectaccessreviews` (to check what the requester may do before its dry-run) and, with
  `podNetworkPolicy.enabled`, the webhook port. `allowlistPatch.webhook.failurePolicy` is `Fail` by
  default and `Ignore` lets the four kinds through while no replica answers.
- **The access to the kinds the objects target and generate is yours to grant**, with `rbac.extraRules`,
  appended verbatim to the controller's own ClusterRole. For each object the controller needs `get`,
  `list` and `watch` of the target kind in every namespace (its informers are cluster-wide) and, for a
  patch kind, `patch` of it (`update` in mode `Update`); for a kind a generate object creates, `get`, `list`, `watch`, `create`,
  `patch` and `delete`; for every object, `get`, `list` and `watch` of `cidrs` and `clustercidrs` (the
  chart's own ClusterRole grants them). It asks the API server before it starts the object's controller: a missing verb
  is the `RBACMissing` condition, which lists what to grant, and the object starts by itself within 30
  seconds of the grant. What `lookup()` reads is not checked, grant it too (the examples below do).
  `selfsubjectaccessreviews` needs no rule: every authenticated user may create it (`system:basic-user`).

The rules each writer's sample needs, to put in the values file (`rbac.extraRules`):

```yaml
rbac:
  extraRules:
    # Ingress patch
    - {apiGroups: ["networking.k8s.io"], resources: ["ingresses"], verbs: ["get", "list", "watch", "patch"]}
    # Service patch
    - {apiGroups: [""], resources: ["services"], verbs: ["get", "list", "watch", "patch"]}
    # NetworkPolicy patch
    - {apiGroups: ["networking.k8s.io"], resources: ["networkpolicies"], verbs: ["get", "list", "watch", "patch"]}
    # Istio L4 and L7 generate: read the Gateways, their classes and the routes; namespaces for the
    # labels of the allowedRoutes selectors of the Gateways
    - {apiGroups: ["gateway.networking.k8s.io"], resources: ["gateways", "gatewayclasses", "httproutes"], verbs: ["get", "list", "watch"]}
    - {apiGroups: [""], resources: ["namespaces"], verbs: ["get"]}
    # ... and write the AuthorizationPolicies
    - {apiGroups: ["security.istio.io"], resources: ["authorizationpolicies"], verbs: ["get", "list", "watch", "create", "patch", "delete"]}
    # Traefik generate: the Middlewares (also read by the lookup() of the Patch)
    - {apiGroups: ["traefik.io"], resources: ["middlewares"], verbs: ["get", "list", "watch", "create", "patch", "delete"]}
```

Keep only the rules of the kinds you use. The Traefik filter half (an `AllowListPatch` of HTTPRoutes in
[mode Update](#mode-update), see [Traefik](#traefik---httproute-support-enabled)) needs `update` on
`httproutes` instead of `patch`:

```yaml
rbac:
  extraRules:
    - {apiGroups: ["gateway.networking.k8s.io"], resources: ["httproutes"], verbs: ["get", "list", "watch", "update"]}
```

Events (`events.k8s.io`) are granted by the chart whatever the values, as the CIDRs controllers need them.

## Migrating from the hard-coded writers (deprecated)

The hard-coded writers selected by `--ingress-support-enabled`, `--service-support-enabled`,
`--networkpolicy-support-enabled`, `--gateway-support-enabled` and `--httproute-support-enabled` are
**deprecated**: `-help` says so, and the controller logs a warning at startup for each of the five that
is on. They keep working unchanged, and nothing here is removed until a later release says so. The
objects of this page replace them, one at a time: `config/samples/parity/` holds one sample per writer,
shown below exactly as the tests run it (`pkg/generic/parity_*_test.go`, on a real API server).

**How to move a writer over:**

1. Create the permissions (`rbac.extraRules`, above) and set `allowlistPatch.enabled`, with the legacy
   flag still on. The controller refuses to start a patch or generate object whose target kind a legacy
   writer serves: it sets the condition `LegacyWriterActive` (see
   [What watches reconcile a target](#what-watches-reconcile-a-target)), so the two never write the same
   field. Nothing changes yet.
2. Turn the legacy flag off (`ingress.enabled=false` in the chart, and so on).
3. Delete what the legacy writer created. A patch writer created nothing: its fields stay on the
   targets, and the patch applies the same values over them (no conflict). A value that differs, because
   the CIDRs changed between the last write of the writer and the patch, is a `Conflict` (the writer's
   field manager owns it, pinned by `TestPatchConflictsWithTheFieldTheLegacyManagerOwns`; see
   [Conflicts are refused](#how-a-patch-is-applied)): remove that field from
   the target once and the patch writes it. A generate
   object does not adopt the objects a writer created, as they have no generator label: it reports them
   as `Conflict`. Delete them (for the default prefix,
   `kubectl delete authorizationpolicy -A -l 'app.kubernetes.io/managed-by=ingress-allowlisting-controller,!ipam.runetes.dev/generator'`).
   Between that delete and the first write of the generate object the allowlist is absent: do it in a
   maintenance window, or create the generate object first under other names.
4. Create the patch or generate object. The controller writes the targets again within seconds.

`--httproute-support-enabled` serves two writers, Istio L7 and Traefik: turning it off stops both, so
move both over together, or neither. The Traefik writer is two objects, the Middleware and the filter
(see [Traefik](#traefik---httproute-support-enabled)).

**The annotation prefix and the managed-by value** of the legacy writers are plain values in the samples
(`ipam.runetes.dev`): with another `--annotation-prefix`, copy the sample and change them.

### Ingress (`--ingress-support-enabled`)

Sets the ingress-nginx allowlist annotation of every Ingress that names a group. `Retain` keeps the last
allowlist when an Ingress loses its group (fail closed). `selector` is an optional label selector that the
API server applies to the informer, as `--httproute-label-selector` does for HTTPRoutes.

```yaml
# What --ingress-support-enabled does, as a ClusterAllowListPatch: every Ingress naming a group in
# ipam.runetes.dev/allowlist-group or ipam.runetes.dev/cluster-allowlist-group gets the CIDRs of
# those groups as the ingress-nginx allowlist. Pinned by TestParityIngressWhitelist, and, for the
# informer restricted by the selector, TestParitySelectorRestrictsInformer; the permissions it
# needs (get, list, watch and patch of ingresses) by TestParityRBACPreflight.
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata:
  name: ingress-whitelist
spec:
  targetRef:
    apiVersion: networking.k8s.io/v1
    kind: Ingress
    # Optional. The API server applies it to the informer, as --httproute-label-selector does for the
    # HTTPRoute writer: the Ingresses it leaves out are not even listed. For example:
    #   selector:
    #     matchLabels: {allowlist: enabled}
  # Only the Ingresses that name a group. findAllCIDRS(.self) has one list per group named.
  match: size(findAllCIDRS(.self)) > 0
  patch:
    metadata:
      annotations:
        # Sorted and de-duplicated across groups, as the hard-coded writer does.
        nginx.ingress.kubernetes.io/whitelist-source-range: join(flatten(findAllCIDRS(.self)).sort().distinct(), ",")
  # Retain is the default: an Ingress that loses its group keeps the last allowlist (fail closed).
  onRemoval: Retain
```

Tests: `TestParityIngressWhitelist`, `TestParityNoopUpdate`, `TestParityCIDRsChangeEnqueues`,
`TestParityMissingGroupEventAndMetric`, `TestParityAnnotationRemovalRetains`,
`TestParityDeletingTargetSkipped`. Access: `ingresses` `get`, `list`, `watch`, `patch`.

### Service (`--service-support-enabled`)

Sets `spec.loadBalancerSourceRanges` of a `LoadBalancer` Service that names a group. Other types are left
alone, so is a Service Istio generated for a Gateway (its allowlist is the Gateway's).

```yaml
# What --service-support-enabled does, as a ClusterAllowListPatch: a LoadBalancer Service that names
# a group gets loadBalancerSourceRanges. Other types are left alone, and so is a Service generated
# for a Gateway (Istio puts the Gateway's annotations on it; its allowlist is the Gateway's).
# Pinned by TestParityServiceSourceRanges, TestParityServiceNotLoadBalancerSkipped and
# TestParityGatewayOwnedServiceSkipped.
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata:
  name: service-source-ranges
spec:
  targetRef:
    apiVersion: v1
    kind: Service
  match: size(findAllCIDRS(.self)) > 0
  when: >-
    .self.spec.type == "LoadBalancer"
    && !.self.metadata.?ownerReferences.orValue([]).exists(o,
         o.kind == "Gateway" && o.apiVersion.startsWith("gateway.networking.k8s.io/"))
    && !(has(.self.metadata.labels) && "gateway.networking.k8s.io/gateway-name" in .self.metadata.labels)
  patch:
    spec:
      # .cidrs is every CIDR of every group, sorted and de-duplicated.
      loadBalancerSourceRanges: .cidrs
  onRemoval: Retain
```

Tests: `TestParityServiceSourceRanges`, `TestParityServiceNotLoadBalancerSkipped`,
`TestParityGatewayOwnedServiceSkipped`. Access: `services` `get`, `list`, `watch`, `patch`.

### NetworkPolicy (`--networkpolicy-support-enabled`)

Gives a NetworkPolicy that names a group one rule per policy type (Egress when it has none) whose peers
are the group's CIDRs as `ipBlock`s, and keeps the ports of the rule. A policy with more than one rule
per type is left as it is, with a Warning Event (`MultipleRulesNotSupported`).

```yaml
# What --networkpolicy-support-enabled does, as a ClusterAllowListPatch: a NetworkPolicy that names a
# group gets one rule per policy type (Egress when it has none) whose peers are the group's CIDRs
# as ipBlocks. The ports of the rule are kept. A policy with more than one rule per type is left
# as it is, with a Warning Event. Pinned by TestParityNetworkPolicyPeers and
# TestParityNetworkPolicyMultipleRules.
#
# egress and ingress are atomic lists, owned as a whole by the field manager that wrote them: a
# rule another manager set is refused with a Conflict (nothing is overwritten); once this object
# wrote the rule, the ports a user adds to it are kept.
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata:
  name: networkpolicy-peers
spec:
  targetRef:
    apiVersion: networking.k8s.io/v1
    kind: NetworkPolicy
  match: size(findAllCIDRS(.self)) > 0
  patch:
    spec:
      policyTypes: |
        size(.self.spec.?egress.orValue([])) > 1 || size(.self.spec.?ingress.orValue([])) > 1
          ? fail("MultipleRulesNotSupported",
              "has more than one ingress or egress rule: the controller only manages a NetworkPolicy with at most one of each, left as it is. Split it into NetworkPolicies of one rule each: they add up, so together they allow the same")
          : (size(.self.spec.?policyTypes.orValue([])) == 0 ? ["Egress"] : .self.spec.policyTypes)
      egress: |
        cel.bind(types, size(.self.spec.?policyTypes.orValue([])) == 0 ? ["Egress"] : .self.spec.policyTypes,
          "Egress" in types
            ? [{"to": .cidrs.map(c, {"ipBlock": {"cidr": c}}),
                "ports": size(.self.spec.?egress.orValue([])) == 1 ? .self.spec.egress[0].?ports.orValue([]) : []}]
            : [])
      ingress: |
        cel.bind(types, size(.self.spec.?policyTypes.orValue([])) == 0 ? ["Egress"] : .self.spec.policyTypes,
          "Ingress" in types
            ? [{"from": .cidrs.map(c, {"ipBlock": {"cidr": c}}),
                "ports": size(.self.spec.?ingress.orValue([])) == 1 ? .self.spec.ingress[0].?ports.orValue([]) : []}]
            : [])
  onRemoval: Retain
```

Tests: `TestParityNetworkPolicyPeers`, `TestParityNetworkPolicyRuleOfAnotherManagerIsRefused`,
`TestParityNetworkPolicyMultipleRules`. Access: `networkpolicies` `get`, `list`, `watch`, `patch`.

**Differs from the writer:** the writer overwrote a rule a user wrote; the patch refuses it (`Conflict`,
nothing changes), because `egress` and `ingress` are atomic lists the API server gives to the manager that
wrote them. The rule the patch wrote is kept when a user adds ports to it (the patch re-renders them), but a
later change of the CIDRs then conflicts with the user's ownership of the list. A `conflictPolicy` to force
the ownership is not part of this alpha.

### Istio L4 (`--gateway-support-enabled`)

Gives every Gateway that names a group, and whose GatewayClass Istio serves, an `AuthorizationPolicy` of
its name that allows the CIDRs to reach it. The policy is owned by the Gateway, carries the ownership
labels, is put back when someone changes it and goes with the annotation or the class. One that is not
ours is not touched (`AllowlistPolicyConflict`).

```yaml
# What --gateway-support-enabled does with Istio, as a ClusterAllowListGenerate: every Gateway that
# names a group, whose GatewayClass is served by Istio, gets an AuthorizationPolicy of the same name,
# in its namespace, that allows the CIDRs of the groups to reach it. The policy is owned by the
# Gateway (it goes with it), carries the ownership labels, and is put back when someone deletes or
# edits it. A Gateway that loses its annotation, or whose class is not Istio's any more, loses its
# policy. An AuthorizationPolicy of that name that is not ours is not touched (Warning Event
# AllowlistPolicyConflict, Conflict condition).
# Pinned by TestParityL4ClassSelectsWriter, TestParityL4Policy, TestParityOwnershipLabels,
# TestParityConflictNotAdopted, TestParityL4AnnotationRemovedDeletes and TestParityOutputDriftRepaired.
# Nothing here names the --annotation-prefix or the managed-by value: findAllCIDRS reads the prefix of
# the instance that runs it, and the ownership labels are its own, so two instances run this very
# sample side by side (TestParityTwoPrefixes). The Istio and the Gateway API kinds may be installed after
# the controller started: the object reports KindNotFound until they are (TestParityLateCRD), and
# RBACMissing until the controller may create, patch and delete AuthorizationPolicies
# (TestParityRBACPreflight).
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListGenerate
metadata:
  name: istio-l4-policy
spec:
  targetRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: Gateway
  # Only the Gateways that name a group. findAllCIDRS(.self) has one list per group named.
  match: size(findAllCIDRS(.self)) > 0
  # The writer is chosen by the controllerName of the GatewayClass, as the hard-coded writers are.
  # lookup(...) is an empty map for a class that does not exist, so a Gateway whose class is gone
  # does not satisfy `when` and its policy is deleted. The class is read when the Gateway is
  # reconciled: it is not watched.
  when: >-
    lookup("gateway.networking.k8s.io/v1", "GatewayClass", .self.spec.gatewayClassName)
    .?spec.controllerName.orValue("") == "istio.io/gateway-controller"
  # One policy per Gateway, named after it, in the Gateway's namespace (the namespace of the target
  # is the default).
  name: .self.metadata.name
  template:
    apiVersion: '"security.istio.io/v1"'
    kind: '"AuthorizationPolicy"'
    spec:
      action: '"ALLOW"'
      rules:
        - from:
            - source:
                # .cidrs is every CIDR of every group, sorted and de-duplicated.
                remoteIpBlocks: .cidrs
      targetRefs:
        - group: '"gateway.networking.k8s.io"'
          kind: '"Gateway"'
          name: .self.metadata.name
```

Tests: `TestParityL4ClassSelectsWriter`, `TestParityL4Policy`, `TestParityOwnershipLabels`,
`TestParityConflictNotAdopted`, `TestParityL4AnnotationRemovedDeletes`, `TestParityOutputDriftRepaired`.
Access: `gateways` and `gatewayclasses` `get`, `list`, `watch`; `authorizationpolicies` `get`, `list`,
`watch`, `create`, `patch`, `delete`. The GatewayClass is read when the Gateway is reconciled, not
watched: a class changed to or from Istio's is seen at the next resync of the Gateway.

### Istio L7 (`--httproute-support-enabled`)

Gives every HTTPRoute that names a group, for each Istio Gateway it attaches to and each of its rules, an
`AuthorizationPolicy` that allows the CIDRs on the hosts the Gateway routes for the route and the paths of
the rule (`granularity: host` makes it one per route and Gateway, on hosts only). What the policy
names, where it is written and when it goes is in the sample's comment.

```yaml
# What --httproute-support-enabled does with Istio, as a ClusterAllowListGenerate: every HTTPRoute
# that names a group gets, for each Gateway it attaches to (Istio's) and each rule, an
# AuthorizationPolicy that allows the CIDRs of the groups on the hosts the Gateway routes for the
# route and the paths of the rule.
#
#   - granularity: the annotation ipam.runetes.dev/granularity=host makes it one policy per
#     route and Gateway, on hosts only; the default is one per rule, with its paths;
#   - hosts: the hostnames of the route the Gateway accepts (allowedRoutes kinds and namespaces, the
#     hostnames of the listeners). A route the Gateway does not accept, or without hostnames, gets
#     no policy: it would allow its CIDRs on every host of the Gateway;
#   - names: {gw}-{route}[-{hash of the paths}] in the route's namespace, owned by the route;
#     {routeNS}.{gw}.{route}.{hash8} in the Gateway's namespace when it is another one, where an
#     owner reference cannot point to the route: the policy is then found, and deleted when the
#     route no longer renders it, through its ownership labels;
#   - the objects the route stopped rendering (a rule removed, a parentRef removed, the annotation
#     removed) are deleted.
#
# The annotation prefix and the managed-by value of the legacy writers are plain values here
# (ipam.runetes.dev): another --annotation-prefix is another sample.
# Pinned by TestParityL7PerRule, TestParityL7GranularityHost, TestParityL7Hostnames,
# TestParityL7SameNamespaceName, TestParityL7CrossNamespace, TestParityL7StaleOutputsDeleted,
# TestParityStartupOrphanCleanup and TestParityOwnershipLabels.
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListGenerate
metadata:
  name: istio-l7-policy
spec:
  targetRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
  match: size(findAllCIDRS(.self)) > 0
  # gatewayParents(.self) is the Gateways of the parentRefs, sorted, without duplicates. For each, the
  # hosts are those of an Istio Gateway, none otherwise (a Gateway or a class that does not exist).
  # An item per rule (one without rules gives a single item with no paths); items without hosts are
  # dropped, so no policy is generated for them. So are the rules whose only path matches are regular
  # expressions (istioPathsSupported): Istio cannot express them, and a policy without paths would
  # allow the CIDRs on every path of the hosts, more than the rule does. The hard-coded writer wrote
  # that policy; here the rule gets none (an ALLOW policy denies what no rule allows).
  foreach: >-
    cel.bind(rules, .self.spec.?rules.orValue(null) == null ? [] : .self.spec.rules,
    cel.bind(byHost, (.self.metadata.?annotations.orValue({})[?"ipam.runetes.dev/granularity"].orValue("") == "host") || size(rules) == 0,
      gatewayParents(.self).map(gw,
        cel.bind(gwObj, lookup("gateway.networking.k8s.io/v1", "Gateway", gw.namespace, gw.name),
        cel.bind(class, lookup("gateway.networking.k8s.io/v1", "GatewayClass", gwObj.?spec.gatewayClassName.orValue("")),
        cel.bind(hosts, class.?spec.controllerName.orValue("") == "istio.io/gateway-controller" ? gatewayHostnames(.self, gwObj) : [],
          (byHost ? [{}] : rules).map(rule, {"gw": gw, "rule": rule, "hosts": hosts, "ok": istioPathsSupported(rule)}))))
      ).flatten().filter(i, size(i.hosts) > 0 && i.ok)))
  # The Gateway's namespace: the policy of a Gateway of another namespace is written there.
  namespace: .item.gw.namespace
  name: >-
    .item.gw.namespace == .self.metadata.namespace
      ? name([.item.gw.name, .self.metadata.name], istioPaths(.item.rule))
      : name(.self.metadata.namespace + "." + .item.gw.name + "." + .self.metadata.name,
             ["ipam.runetes.dev", "route", .self.metadata.namespace, .item.gw.name, .self.metadata.name]
             + istioPaths(.item.rule).sort().distinct())
  template:
    apiVersion: '"security.istio.io/v1"'
    kind: '"AuthorizationPolicy"'
    spec:
      action: '"ALLOW"'
      rules:
        - from:
            - source:
                remoteIpBlocks: .cidrs
          to:
            - operation:
                hosts: .item.hosts
                paths: istioPaths(.item.rule)
      targetRefs:
        - group: '"gateway.networking.k8s.io"'
          kind: '"Gateway"'
          name: .item.gw.name
```

Tests: `TestParityL7PerRule`, `TestParityL7GranularityHost`, `TestParityL7Hostnames`,
`TestParityL7SameNamespaceName`, `TestParityL7CrossNamespace`, `TestParityL7StaleOutputsDeleted`,
`TestParityStartupOrphanCleanup`, `TestParityOwnershipLabels`. Access: `httproutes`, `gateways` and
`gatewayclasses` `get`, `list`, `watch`; `namespaces` `get` (the labels of the namespaces the Gateways'
`allowedRoutes` selectors match); `authorizationpolicies` `get`, `list`, `watch`, `create`, `patch`,
`delete`.

**Differs from the writer:** a rule whose paths are all regular expressions gets no policy (Istio cannot
express them, and one without paths would allow the CIDRs on every path); the writer wrote that wider policy.

#### With a merge key

The routes that carry `ipam.runetes.dev/merge=<key>` and attach to the same Gateway can be generated
together as one policy. Use this sample **instead of** the one above (both generate the policies of the same
routes). A route without a valid merge key gets one policy of its own, per Gateway; an invalid key
(not a Kubernetes resource name) is reported with the `InvalidMergeKey` Event and the route renders alone
until it is fixed. The sample explains the grouping and the lifecycle (the merged policy is written
before the members' own policies are deleted, and kept apart where it is refused).

```yaml
# What --httproute-support-enabled does with Istio and a merge key, as a ClusterAllowListGenerate: the
# routes that carry the annotation ipam.runetes.dev/merge=<key> and attach to the same Gateway are
# generated together, as ONE AuthorizationPolicy named merge.{gw}.{key}.{hash8} in the Gateway's
# namespace. Use it instead of istio-l7-policy.yaml (both generate the policies of the same routes):
# a route without a (valid) merge key gets one policy of its own, per Gateway.
#
#   - groupBy: one group per (Gateway, merge key). A route attached to two Gateways is in two groups.
#     A route without a merge key, or with an invalid one (not a Kubernetes resource name: the
#     InvalidMergeKey Warning Event on the route says so), is alone in a group of its own per Gateway:
#     the key is "route/{gwNS}/{gw}/{routeNS}/{route}", which the key of a merged group cannot be,
#     because a valid merge key has no "/";
#   - groupRules(): the rules of the policy. Members with different CIDR sets never share a rule,
#     the rules are ordered by CIDR set then hosts, the paths of a host are collapsed, a member that
#     has no path (granularity=host) lifts the path restriction of its hosts, operations with the same
#     paths are compacted, and a route without hostnames, or that the Gateway does not accept, is left
#     out (its rule would allow its CIDRs on every host). A group with nothing left has no policy;
#   - the group lifecycle is the engine's: the policy is written before the policies of the routes that
#     joined the group (their own, per Gateway) are deleted, and where the merged policy is refused
#     (an object of that name that is not ours: AllowlistPolicyConflict Event) they are kept; the
#     last member leaving deletes the policy.
#
# Differs from istio-l7-policy.yaml: a route without a merge key gets one policy per Gateway whose
# rule lists its paths (the same allow set), not one policy per route rule, and the policy is not
# owned by the route (a group has no single owner): the controller deletes it with the route.
#
# The annotation prefix and the managed-by value of the legacy writers are plain values here
# (ipam.runetes.dev): another --annotation-prefix is another sample.
# Pinned by TestParityMergeGroup, TestParityInvalidMergeKey, TestParityMergeLifecycle.
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListGenerate
metadata:
  name: istio-l7-merge
spec:
  targetRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
  match: size(findAllCIDRS(.self)) > 0
  # warn() reports on the route being reconciled only: the keys of the other members are evaluated
  # silently.
  groupBy: >-
    cel.bind(mergeKey, .self.metadata.?annotations.orValue({})[?"ipam.runetes.dev/merge"].orValue(""),
    cel.bind(merged, mergeKey != "" && (
        (size(mergeKey) <= 253 && mergeKey.matches(r'^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$'))
        || !warn("InvalidMergeKey", 'merge key "' + mergeKey + '" is not a valid Kubernetes resource name: ignored, the route gets its own policies until it is fixed')),
      gatewayParents(.self).map(gw,
        merged
          ? "merge/" + gw.namespace + "/" + gw.name + "/" + mergeKey
          : "route/" + gw.namespace + "/" + gw.name + "/" + .self.metadata.namespace + "/" + .self.metadata.name)))
  # The policy of a Gateway of another namespace than the route's is written in the Gateway's.
  namespace: .groupKey.split("/")[1]
  # No name, no policy: the group has no member the Gateway routes for, or the Gateway is not Istio's
  # (a Gateway or a class that does not exist). The policy written before, if any, is deleted.
  name: >-
    cel.bind(p, .groupKey.split("/"),
    cel.bind(gw, lookup("gateway.networking.k8s.io/v1", "Gateway", p[1], p[2]),
    cel.bind(class, lookup("gateway.networking.k8s.io/v1", "GatewayClass", gw.?spec.gatewayClassName.orValue("")),
      class.?spec.controllerName.orValue("") != "istio.io/gateway-controller"
        || !.group.exists(m, size(gatewayHostnames(m, gw)) > 0 && size(flatten(findAllCIDRS(m))) > 0
             && cel.bind(rules, m.spec.?rules.orValue(null) == null ? [] : m.spec.rules,
                  m.metadata.?annotations.orValue({})[?"ipam.runetes.dev/granularity"].orValue("") == "host" || size(rules) == 0
                  || rules.exists(r, istioPathsSupported(r))))
      ? ""
      : p[0] == "merge"
        ? name("merge." + p[2] + "." + p[3], ["ipam.runetes.dev", "merged", p[2], p[3]])
        : p[1] == p[3]
          ? name([p[2], p[4]])
          : name(p[3] + "." + p[2] + "." + p[4], ["ipam.runetes.dev", "route", p[3], p[2], p[4]]))))
  template:
    apiVersion: '"security.istio.io/v1"'
    kind: '"AuthorizationPolicy"'
    spec:
      action: '"ALLOW"'
      # One entry per member and rule (one per member for granularity=host or a route without rules):
      # who, on which hosts the Gateway routes for the member, on which paths. groupRules merges them.
      # A rule whose paths are all regular expressions is left out (istioPathsSupported): Istio cannot
      # express them, and an entry without paths allows the CIDRs on every path of the hosts.
      rules: >-
        cel.bind(p, .groupKey.split("/"),
        cel.bind(gw, lookup("gateway.networking.k8s.io/v1", "Gateway", p[1], p[2]),
          groupRules(.group.map(m,
            cel.bind(hosts, gatewayHostnames(m, gw),
            cel.bind(cidrs, flatten(findAllCIDRS(m)),
            cel.bind(rules, m.spec.?rules.orValue(null) == null ? [] : m.spec.rules,
            cel.bind(byHost, m.metadata.?annotations.orValue({})[?"ipam.runetes.dev/granularity"].orValue("") == "host" || size(rules) == 0,
              (byHost ? [{}] : rules.filter(r, istioPathsSupported(r))).map(r, {"cidrs": cidrs, "hosts": hosts, "paths": byHost ? [] : istioPaths(r)})))))
          ).flatten())))
      targetRefs:
        - group: '"gateway.networking.k8s.io"'
          kind: '"Gateway"'
          name: .groupKey.split("/")[2]
```

Tests: `TestParityMergeGroup`, `TestParityMergeHostlessGroupHasNoPolicy`, `TestParityInvalidMergeKey`,
`TestParityMergeLifecycle`, `TestParityMergeRefusedKeepsOwnPolicies`. The access is the one of the sample
above. See also [Grouping](#grouping-groupby).

### Traefik (`--httproute-support-enabled`)

The Traefik writer did two things for a route: it created a Middleware, and it added an `ExtensionRef`
filter to every rule of the route. The first half is an `AllowListGenerate` that gives every HTTPRoute of
the namespace that names a group a Middleware of its name, owned by the route, whose
`ipAllowList.sourceRange` is the sorted CIDRs. Deleting the object deletes the Middlewares.

```yaml
# What --httproute-support-enabled does with Traefik, first half, as an AllowListGenerate: every
# HTTPRoute of the namespace that names a group gets a Traefik Middleware of the same name, in the
# route's namespace, whose ipAllowList.sourceRange is the CIDRs of the groups (sorted, without
# duplicates). The Middleware is owned by the route (it goes with it), carries the ownership labels
# and is put back when someone deletes or edits it. A Middleware of that name that is not ours is
# not touched (Warning Event AllowlistPolicyConflict, Conflict condition).
#
# The Middleware does nothing until the routes use it: the writer also added an ExtensionRef filter
# to every rule of the route. That second half is a change of an object the route's author owns, so
# it is a second object, an AllowListPatch that depends on this one, see "Two objects, one change" in
# docs/allowlist-patch.md. Deleting this object deletes the Middlewares.
# Pinned by TestParityTraefikMiddleware, TestParityTraefikOwnershipLabels and TestParityTraefikDelete.
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata:
  name: traefik-middleware
spec:
  targetRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
  match: size(findAllCIDRS(.self)) > 0
  name: .self.metadata.name
  template:
    apiVersion: '"traefik.io/v1alpha1"'
    kind: '"Middleware"'
    spec:
      ipAllowList:
        # .cidrs is every CIDR of every group, sorted and de-duplicated.
        sourceRange: .cidrs
```

Tests: `TestParityTraefikMiddleware`, `TestParityTraefikOwnershipLabels`, `TestParityTraefikDelete`.
Access: `httproutes` `get`, `list`, `watch`; `middlewares` `get`, `list`, `watch`, `create`, `patch`, `delete`.

The second half, the `ExtensionRef` filter on every rule of the route, is the
[two-object pattern](#two-objects-one-change): an `AllowListPatch` in [mode Update](#mode-update) that
waits, through `lookup()`, for the Middleware, and takes the filters back when either object goes.

```yaml
# What --httproute-support-enabled does with Traefik, second half, as an AllowListPatch in Update
# mode: every rule of an HTTPRoute whose Middleware exists (the one traefik-middleware.yaml
# generates, named after the route) gets an ExtensionRef filter to it. The filter is not put on a
# route before the Middleware exists, and is taken off, from every rule, when the patch object is
# deleted or the Middleware goes (the route stops matching): nothing dangles, and the filters the
# route's author wrote are left alone.
#
# This is a second object because it changes an object the route's author owns. It is Update mode
# because spec.rules is an atomic list: server-side apply would own all of it (a conflict with whoever
# wrote the route, and a Revert that removes the rules). Update reads the route, merges the rules
# below into it and writes it back with the resourceVersion it read, again when the route changed
# meanwhile; `revert` is what it writes to take the filters back. merge(rule, {...}) changes one key
# of a rule, and a null removes the key (a rule that had no filters has none again; dyn(null) is the
# spelling of a null that CEL types next to a list).
#
# The Middleware is looked up when the route is reconciled, not watched: see "Two objects, one
# change" in docs/allowlist-patch.md for how soon the filter follows the Middleware. Needs `update`
# on httproutes (rbac.extraRules).
# Pinned by TestParityTraefikExtensionRef and the tests next to it in parity_traefik_ref_test.go.
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata:
  name: traefik-extension-ref
spec:
  targetRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
  mode: Update
  # The route names a group, and has a Middleware of its own: the object is there, and the route
  # owns it.
  match: >-
    size(findAllCIDRS(.self)) > 0 &&
    lookup("traefik.io/v1alpha1", "Middleware", .self.metadata.namespace, .self.metadata.name)
      .?metadata.ownerReferences.orValue([]).exists(o, o.?uid.orValue("") == .self.metadata.uid)
  patch:
    spec:
      # Every rule gets the filter, unless it has it. The filters the rule has stay, in their order.
      rules: >-
        .self.spec.?rules.orValue([]).map(r,
          r.?filters.orValue([]).exists(f,
            f.?type.orValue("") == "ExtensionRef" && f.?extensionRef.group.orValue("") == "traefik.io" &&
            f.?extensionRef.kind.orValue("") == "Middleware" && f.?extensionRef.name.orValue("") == .self.metadata.name)
          ? r
          : merge(r, {"filters": r.?filters.orValue([]) + [{
              "type": "ExtensionRef",
              "extensionRef": {"group": "traefik.io", "kind": "Middleware", "name": .self.metadata.name}}]}))
  # What to take back: the filter, from every rule that has it. A rule left without filters has no
  # `filters` key, as it had none before.
  revert:
    spec:
      rules: >-
        .self.spec.?rules.orValue([]).map(r,
          cel.bind(kept, r.?filters.orValue([]).filter(f, !(
            f.?type.orValue("") == "ExtensionRef" && f.?extensionRef.group.orValue("") == "traefik.io" &&
            f.?extensionRef.kind.orValue("") == "Middleware" && f.?extensionRef.name.orValue("") == .self.metadata.name)),
          size(kept) == size(r.?filters.orValue([])) ? r
            : merge(r, {"filters": size(kept) == 0 ? dyn(null) : kept})))
  onRemoval: Revert
```

Tests: `TestParityTraefikExtensionRef` (every rule gets the filter, the route's own stays),
`TestTraefikExtensionRefWaitsForTheMiddleware`, `TestTraefikDeletingThePatchReturnsTheRoute`,
`TestTraefikDeletingTheGenerateReturnsTheRoute`, `TestTraefikDeletingBothReturnsTheCluster` (either order),
`TestTraefikUpdateRetriesOnAConflict`, `TestTraefikRouteGoneBeforeTheUpdate`, `TestTraefikWhenFalseRevertsAnUpdate`
and `TestTraefikExtensionRefIsIdempotent` (`pkg/generic/parity_traefik_ref_test.go`). Access: `httproutes`
`get`, `list`, `watch` and **`update`** (not `patch`: the mode writes with an update). With both samples,
the Traefik writer is replaced: turn `--httproute-support-enabled` off once the Istio L7 sample is in
place too (see above). A route that someone edits between the read and the write is read again and
rendered again, as the writer did with its merge patch and the resourceVersion. The filter is also
taken off when the Middleware is gone, whatever the cause.

### Known limits

- **Two instances** (`--annotation-prefix`, `--as`) act on different targets and write different
  objects, but the `status` and the field manager of a patch or generate object are not per instance
  (P32): give each instance its own objects (their own namespace for the namespaced kinds), not one
  shared one.
- **Conflicts.** A value another manager owns is a conflict, where the writers overwrote it (see the
  NetworkPolicy section for the case that bites: the user's rule is refused instead of overwritten).
- **An unresolvable group** yields `127.0.0.2/32` from `findAllCIDRS`, as the writers do, so an empty
  allowlist never reads as "allow everyone".
- **`lookup()` is read when the target is reconciled, not watched** (the class of an Istio Gateway, the
  Middleware of the two-object pattern): a change is seen at the next resync (`Options.LookupTTL` plus 10
  percent, 11 minutes by default), and an object that did not exist is looked up again after
  `Options.LookupMissingRetry` (15 seconds). The order of deletion of the pair is not guaranteed (see
  [Two objects, one change](#two-objects-one-change)).
- **Permissions revoked after the start** are not checked again: the writes fail and are retried with
  backoff. What `lookup()` reads is not checked at all.
- **A spec edit within milliseconds of a status write** can leave a generated object of a `groupBy`
  group orphaned (a known race of this alpha, not yet fixed).
- **Mode Update has no ownership** (see [Mode Update](#mode-update)): it overwrites what it sets, and
  `revert` is the user's expression of what is the patch's own.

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
| `merge(base, overlay)` | `map` | `base` with `overlay` merged into it as a JSON merge patch does: maps by key, a `null` value removes the key, lists and scalars replace. Changing one key of a map read from `.self` (a rule of an HTTPRoute) without spelling out the others; the same merge is what mode Update writes with. `null` next to a list in a conditional needs `dyn(null)`. It copies both maps, so its cost is one plus the number of values they hold, counted against `--allowlist-patch-cel-cost-limit` | none: CEL has no map merge and no way to remove a key from a map |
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

What needs the controller's CEL functions and the schema of the target (do the expressions compile,
does the rendered object fit its kind) is checked by the admission webhook below, which the chart
installs with `allowlistPatch.enabled` (`allowlistPatch.webhook.enabled`). Without it the controller
still checks everything at each reconcile and reports it with the `Invalid` condition.

## Validation by the admission webhook

A validating webhook for the four kinds (a `ValidatingAdmissionPolicy` cannot call `findAllCIDRS`,
`groupRules` and the other helpers) is served by the controller binary
(`--allowlist-patch-webhook-enabled`, `--webhook-port`, `--webhook-cert-dir`). Every replica serves it,
the leader or not. It is called on create and on update of the object's spec, never for its status, and
an update that leaves the spec as it was (a label, a finalizer) or an object being deleted is not
checked, so an object that became invalid can still be labelled and deleted.

**Refused** (the object is not written; the answer lists every problem at once, each with its field
path and the CEL or API server message):

- an expression that does not compile, in `match`, `when`, `foreach`, `groupBy`, `name`, `namespace`
  and in every string of `patch` and `template`, with the variables of the field: `.self` and `.cidrs`
  everywhere, `.item` and `.index` only where there is a `foreach`, `.group` and `.groupKey` only where
  there is a `groupBy`. It is the controller's own CEL environment;
- an expression whose result cannot be what its field needs: `match` and `when` evaluate to a boolean,
  `foreach` to a list, `groupBy` to a string or a list, `name` and `namespace` to a string. What depends
  on the target (`.self.spec.x`) is not known before it is rendered and is not refused;
- an expression that cannot fit `--allowlist-patch-cel-cost-limit`: the estimated cost of the
  expression itself, not of the data, is above it. The cost of `.self.spec.rules.map(...)` depends on
  the target, so the limit is met at run time (the `Invalid` condition);
- a field of `patch` or `template` that the schema of the patched or generated kind does not have
  (`spec.patch.spec.rulez`, with the fields it has), a literal of the wrong type (a number in a string
  field, `1.5` in an integer field) and an expression whose type cannot fit the field (`1 + 2` for a
  string). The schema is the OpenAPI v3 document the API server serves (`/openapi/v3`, built-in kinds and
  CRDs alike), read again every two minutes; a `x-kubernetes-preserve-unknown-fields` or free-form
  object is not looked into;
- a `template` without a constant `apiVersion` and `kind`, with `metadata.name`, `generateName`,
  `namespace` or `ownerReferences` (the controller sets them), or a namespaced `AllowListGenerate` that
  sets `spec.namespace` (it writes only in its own namespace) or generates a cluster-scoped kind.

**Warned** (the object is written; `kubectl` prints the warnings), because the targets, the CIDRs and
the CRDs change after admission and the controller checks again at each reconcile:

- the target or generated kind is not served by the API server yet, or its schema cannot be read: the
  fields are not checked (the controller reports `KindNotFound` until the kind exists);
- no target matches yet: only the schema was checked;
- the patch or template rendered against the current targets (up to 3 that the selector, `match` and
  `when` keep, among the first 50 in the scope of the object) fails to render, or is refused by a
  server-side dry-run apply: the API server's message is the warning.

It fails closed on its own failures only for these four kinds: the webhook configuration lists them
alone, for create and update, and neither their status subresource nor deletes, so a webhook that is
down blocks nothing else; `allowlistPatch.webhook.failurePolicy: Ignore` lets the four kinds through too.

**What it can reach.** It reads the discovery and OpenAPI documents (read-only, `/openapi/v3`), and
renders and dry-run applies with the controller's own credentials, which the user who creates the
object does not have. So before each read and write it asks the API server, with a
`SubjectAccessReview` of that user (name, groups, UID and extra of the admission request), whether they
may do the same, and skips what they may not, with a warning that names the missing permission and
nothing of the objects:

- `get` and `list` of the targeted kind, and `patch` of it for a patch kind, in the scope of the object
  (its own namespace for the namespaced kinds, as the controllers do; every namespace for the cluster
  kinds);
- `create` and `patch` of the generated kind, in the namespace of each generated object;
- `get` of whatever `lookup()` reads (it keeps its own restrictions on top, and never reads Secrets).

Secrets are never read nor written by the dry-run. A dry-run changes nothing; it needs, for the
controller, the `patch` and `create` verbs the object needs at reconcile (`rbac.extraRules`), and
`create` of `subjectaccessreviews` (granted by the chart with the webhook; it reveals and changes
nothing). The requester's rights bound the warnings: what they may read, they may see in a warning.
A webhook that does not know the requester skips the dry-run. One deadline covers the whole admission,
whatever the number of fields: `--webhook-dry-run-timeout` (the chart sets it 3 seconds before
`allowlistPatch.webhook.timeoutSeconds`, 5 to 30). A third of it is for the static checks, which read
the OpenAPI schemas once at a time and share the answer; the rest is for the dry-run. An admission
that gives up on a slow server leaves the request running, so the next one is served by its answer
(only a request that failed is not repeated for 10 seconds), and the discovery of a kind the REST
mapper does not know yet (the kind of a `lookup()`, a target) is given up on at the deadline too, started
once per kind, never after the deadline and at most 8 at a time, 2 of them for one admission, so that a
request naming many unknown kinds cannot take the others' share. A slow API server gives warnings, not a
refusal, and not a timeout of the webhook. A refused write of one generated object (another namespace
the requester may not write) skips that object only.

**What it does not check.** The cost of an expression that depends on the data; an expression in
`.self` of a target that does not exist yet (no synthetic object is rendered); required fields, enums
and formats of the patched kind (the dry-run says them for the targets that exist); and nothing about
who may create the object: that stays RBAC on the four kinds. The checks of one object are
independent of the others: two objects that conflict are reported by the controller (`Conflict`).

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
