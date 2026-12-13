/*


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	gatewayApiv1 "sigs.k8s.io/gateway-api/apis/v1"

	log "github.com/runetes/go-log-toolkit"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
	"github.com/runetes/ingress-allowlisting-controller/pkg/resolvers"
	// +kubebuilder:scaffold:imports
)

var (
	setupLog    = log.DefaultLogger.WithField("setup", "bootstrap")
	mainContext = signals.SetupSignalHandler()
)

func main() {
	ctx := mainContext
	var metricsAddr string
	var logLevel string
	var healthProbeAddr string
	var enableLeaderElection bool
	var leaderElectionNamespace string
	var ingressSupportEnabled bool
	var gatewaySupportEnabled bool
	var networkPolicySupportEnabled bool
	var serviceSupportEnabled bool
	var httpRouteSupportEnabled bool
	var httpRouteLabelSelector string
	var secretLabelSelector string
	var as string
	var annotationPrefix string
	var httpHeadersEnabled bool
	var allowListPatchEnabled bool
	var allowListPatchCELCostLimit uint64
	var allowListPatchWebhookEnabled bool
	var webhookPort int
	var webhookCertDir string
	var webhookDryRunTimeout time.Duration
	cidrSource := controllers.DefaultCIDRSourceOptions()
	var allowlist stringListFlag
	flag.StringVar(&metricsAddr, "metrics-addr", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&logLevel, "log-level", "info", "Log level: panic, fatal, error, warn, info, debug or trace.")
	flag.StringVar(&healthProbeAddr, "health-probe-bind-address", ":8081", "The address the /healthz and /readyz probe endpoints bind to. \"0\" disables them.")
	flag.BoolVar(&enableLeaderElection, "enable-leader-election", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&leaderElectionNamespace, "leader-election-namespace", "",
		"Namespace of the leader election lease. Defaults to the controller's own namespace when it runs in a cluster.")
	flag.StringVar(&as, "as", "", "The user to impersonate to run this controller")
	flag.StringVar(&annotationPrefix, "annotation-prefix", "ipam.runetes.dev", "Prefix of the allowlist annotations the controller reads: <prefix>/allowlist-group and <prefix>/cluster-allowlist-group.")
	flagGroup("CIDRs / ClusterCIDRs", func() {
		flag.BoolVar(&httpHeadersEnabled, "http-headers-enabled", false, "Enable reading Secrets and ConfigMaps as HTTP header sources for CIDR URL fetches. Disabling removes secret/configmap access entirely and skips reactive re-reconciliation on their changes.")
		flag.StringVar(&secretLabelSelector, "secret-label-selector", "", "Label selector of the Secrets and ConfigMaps the controller caches and may read as HTTP header sources; others can't be read. Defaults to '<annotation-prefix>/cidr-header-source=true'. Only used with --http-headers-enabled.")
		flag.StringVar(&cidrSource.ClusterHeadersNamespace, "cluster-cidrs-headers-namespace", "", "The only namespace the headersFrom of a ClusterCIDRs may read Secrets and ConfigMaps from. Defaults to the controller's own namespace when it runs in a cluster. A CIDRs object always reads from its own namespace.")
		flag.IntVar(&cidrSource.MinMaskIPv4, "cidr-source-min-mask-ipv4", cidrSource.MinMaskIPv4, "Widest IPv4 prefix (smallest mask length) accepted from a remote CIDR source. A fetch containing a wider prefix is rejected and the last-known-good allowlist is kept. Range 1-32.")
		flag.IntVar(&cidrSource.MinMaskIPv6, "cidr-source-min-mask-ipv6", cidrSource.MinMaskIPv6, "Widest IPv6 prefix (smallest mask length) accepted from a remote CIDR source. A fetch containing a wider prefix is rejected and the last-known-good allowlist is kept. Range 1-128.")
		flag.DurationVar(&cidrSource.FetchTimeout, "cidr-source-fetch-timeout", cidrSource.FetchTimeout, "Maximum time for fetching one remote CIDR source (connect, response headers and reading the body). Processing the response is bounded by the CEL cost limit and the checks on nesting depth and JSONPath, not by this timeout.")
		flag.Int64Var(&cidrSource.MaxResponseBytes, "cidr-source-max-response-bytes", cidrSource.MaxResponseBytes, "Maximum size in bytes of a remote CIDR source response body. A larger response fails the fetch; it is never truncated.")
		flag.Uint64Var(&cidrSource.CELCostLimit, "cidr-source-cel-cost-limit", cidrSource.CELCostLimit, "Maximum estimated cost of one CEL expression evaluated on a remote CIDR source. Exceeding it fails the fetch.")
		flag.DurationVar(&cidrSource.RetryInterval, "cidr-source-retry-interval", cidrSource.RetryInterval, "How soon a failed remote CIDR source fetch is retried. An object with a shorter spec.requeueAfter is retried at that interval instead.")
		flag.DurationVar(&cidrSource.ApplyDelay, "cidr-source-apply-delay", cidrSource.ApplyDelay, "How long a CIDR new to a remote CIDR source waits in status.pending before it is used (e.g. 24h), so that a compromised source can be seen and stopped before it opens access. Only additions from the source's response wait: CIDRs the source removes are taken out right away, and spec.cidrs, the first list of a new object, and a source changed in spec.location (uri, cel, jsonPath, format) are used right away. 0 (the default) uses new CIDRs right away.")
		flag.Var(&allowlist, "cidr-source-allowlist", "Origin a remote CIDR source may be fetched from, as scheme://host[:port]; a bare host[:port] means https. Repeat the flag or comma-separate to allow several (e.g. https://ip-ranges.amazonaws.com,http://ip-ranges.amazonaws.com). Exact host match: no wildcards, no path or prefix matching. Redirect targets are checked too. When empty, any host is allowed (a warning is logged at startup).")
		flag.BoolVar(&cidrSource.AllowPrivateDestinations, "cidr-source-allow-private-destinations", cidrSource.AllowPrivateDestinations, "Allow remote CIDR sources to connect to non-public addresses (loopback, link-local incl. cloud metadata, private, CGNAT). By default such connections are refused. Enable only for feeds that are really internal.")
	})
	flagGroup("Gateway (Istio)", func() {
		flag.BoolVar(&gatewaySupportEnabled, "gateway-support-enabled", false, "Enable gateway support for the controller")
	})
	flagGroup("HTTPRoute (Istio / Traefik)", func() {
		flag.BoolVar(&httpRouteSupportEnabled, "httproute-support-enabled", false, "Enable HTTPRoute support for the controller")
		flag.StringVar(&httpRouteLabelSelector, "httproute-label-selector", "", "Label selector to filter HTTPRoutes watched by the controller (e.g. 'app.kubernetes.io/managed-by=my-team'). Restricts the informer cache at the API server level.")
	})
	flagGroup("Ingress (nginx)", func() {
		flag.BoolVar(&ingressSupportEnabled, "ingress-support-enabled", false, "Enable Ingress support for the controller")
	})
	flagGroup("NetworkPolicy", func() {
		flag.BoolVar(&networkPolicySupportEnabled, "networkpolicy-support-enabled", false, "Enable networkpolicy support for the controller")
	})
	flagGroup("Service (LoadBalancer)", func() {
		flag.BoolVar(&serviceSupportEnabled, "service-support-enabled", false, "Enable Service loadBalancerSourceRanges support for the controller")
	})
	flagGroup("AllowListPatch / AllowListGenerate (alpha)", func() {
		flag.BoolVar(&allowListPatchEnabled, "allowlist-patch-enabled", false, "Run the controllers of AllowListPatch, ClusterAllowListPatch, AllowListGenerate and ClusterAllowListGenerate objects (alpha: the patch kinds patch their targets, the generate kinds create objects; they replace the deprecated --*-support-enabled writers, see docs/allowlist-patch.md). Needs their CRDs, the RBAC to watch them and to patch their status, and the RBAC to get, list, watch and patch the kinds they target (the chart's rbac.extraRules). An object targeting a kind whose --*-support-enabled flag is set is not started: the hard-coded writer keeps it (condition LegacyWriterActive).")
		flag.Uint64Var(&allowListPatchCELCostLimit, "allowlist-patch-cel-cost-limit", generic.DefaultCELCostLimit, "Maximum estimated cost of one CEL expression of an AllowListPatch or AllowListGenerate object, which users write. An expression above it is rejected with the Invalid condition. Only used with --allowlist-patch-enabled.")
		flag.BoolVar(&allowListPatchWebhookEnabled, "allowlist-patch-webhook-enabled", false, "Serve the validating admission webhook of the four kinds (path "+generic.ValidatePath+"): it refuses at write time an expression that does not compile, a patch or template the schema of its kind does not fit, and a namespaced AllowListGenerate that names another namespace, and warns of what a server-side dry-run of the rendered objects shows. Every replica serves it, whether it holds the leader election or not. Needs --allowlist-patch-enabled, a certificate in --webhook-cert-dir and the ValidatingWebhookConfiguration of the chart (allowlistPatch.webhook.enabled). The controller reads the OpenAPI schemas of the API server (/openapi/v3) and dry-run applies in the scope of the object only.")
		flag.IntVar(&webhookPort, "webhook-port", 9443, "The port the admission webhook serves on, over TLS. Only used with --allowlist-patch-webhook-enabled.")
		flag.DurationVar(&webhookDryRunTimeout, "webhook-dry-run-timeout", generic.DefaultDryRunTimeout, "The time the admission webhook spends on one object in all (schemas, discovery, targets, dry-run applies; a third of it for the static checks), before it answers without what is not done (with a warning). It must be shorter than what the API server waits for the webhook (allowlistPatch.webhook.timeoutSeconds in the chart, which sets it). Only used with --allowlist-patch-webhook-enabled.")
		flag.StringVar(&webhookCertDir, "webhook-cert-dir", "", "The directory of the webhook's tls.crt and tls.key, which are read again when they change. Defaults to controller-runtime's /tmp/k8s-webhook-server/serving-certs. Only used with --allowlist-patch-webhook-enabled.")
	})
	deprecateFlags(flag.CommandLine, legacyWriterFlags)
	flag.Usage = func() { printUsage(flag.CommandLine, flagGroups) }
	flag.Parse()
	if err := setLogLevel(logLevel); err != nil {
		setupLog.Fatal(err, " <- invalid --log-level")
	}
	cidrSource.Allowlist = allowlist
	if err := validateWebhook(allowListPatchEnabled, allowListPatchWebhookEnabled, webhookPort); err != nil {
		setupLog.Fatal(err, " <- fix and restart")
	}
	if err := validateHTTPHeaders(httpHeadersEnabled, allowlist); err != nil {
		setupLog.Fatal(err, " <- fix and restart")
	}
	secretLabelSelector = defaultSecretLabelSelector(httpHeadersEnabled, secretLabelSelector, annotationPrefix)
	cidrSource.ClusterHeadersNamespace = resolveClusterHeadersNamespace(httpHeadersEnabled, cidrSource.ClusterHeadersNamespace)
	ctrl.SetLogger(log.NewLogr(log.DefaultLogger))

	if err := cidrSource.Validate(); err != nil {
		setupLog.Fatal(err, " <- invalid --cidr-source-* flags, fix them and restart")
	}
	// These are protections: loosening them widens the blast radius of a broken feed, so the
	// effective values (and warnings about permissive ones) are always in the startup log.
	cidrSource.LogEffective()

	var err error
	scheme, err := controllers.Scheme()
	if err != nil {
		setupLog.Fatal(err, "unable to register Scheme")
	}

	restConfig := ctrl.GetConfigOrDie()

	if as != "" {
		restConfig.Impersonate.UserName = as
	}

	// Build a REST mapper from the rest config for pre-flight CRD detection.
	// This runs before the manager starts, so we can't use mgr.GetRESTMapper() yet.
	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		setupLog.Fatal(err, "unable to create http client for REST mapper")
	}
	preflightMapper, err := apiutil.NewDynamicRESTMapper(restConfig, httpClient)
	if err != nil {
		setupLog.Fatal(err, "unable to create REST mapper for preflight")
	}

	// nil client is fine here — writers are only used to call RequiredPermissions(), not for K8s ops.
	l4Writers, l7Writers := controllers.BuildWriterRegistries(nil, preflightMapper, "preflight", resolvers.CidrResolver{AnnotationPrefix: annotationPrefix})
	features := rbacFeatures{
		ingress:        ingressSupportEnabled,
		gateway:        gatewaySupportEnabled,
		networkPolicy:  networkPolicySupportEnabled,
		service:        serviceSupportEnabled,
		httpRoute:      httpRouteSupportEnabled,
		httpHeaders:    httpHeadersEnabled,
		allowListPatch: allowListPatchEnabled,
		webhook:        allowListPatchEnabled && allowListPatchWebhookEnabled,
		leaderElection: enableLeaderElection,
		// Resolved like controller-runtime does for the lease, so the preflight checks the
		// namespace the lease really lives in (the chart grants it with a namespaced Role).
		leaderElectionNamespace: resolveLeaderElectionNamespace(enableLeaderElection, leaderElectionNamespace),
	}
	warnIfNoDestination(features)
	warnDeprecatedLegacyWriters(features)
	checkRBAC(restConfig, requiredPermissions(features, l4Writers, l7Writers))

	mgrOptions := ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress:  healthProbeAddr,
		LeaderElection:          enableLeaderElection,
		LeaderElectionNamespace: leaderElectionNamespace,
		LeaderElectionID:        leaderElectionID,
	}
	if allowListPatchWebhookEnabled {
		// The webhook server does not take part in the leader election: every replica serves.
		mgrOptions.WebhookServer = webhook.NewServer(webhook.Options{Port: webhookPort, CertDir: webhookCertDir})
	}
	byObject := map[client.Object]cache.ByObject{}
	if httpRouteSupportEnabled && httpRouteLabelSelector != "" {
		selector, err := labels.Parse(httpRouteLabelSelector)
		if err != nil {
			setupLog.Fatal(err, "invalid --httproute-label-selector")
		}
		byObject[&gatewayApiv1.HTTPRoute{}] = cache.ByObject{Label: selector}
		setupLog.Infof("HTTPRoute informer cache restricted to label selector: %s", httpRouteLabelSelector)
	}
	if httpHeadersEnabled && secretLabelSelector != "" {
		selector, err := labels.Parse(secretLabelSelector)
		if err != nil {
			setupLog.Fatal(err, "invalid --secret-label-selector")
		}
		byObject[&corev1.Secret{}] = cache.ByObject{Label: selector}
		byObject[&corev1.ConfigMap{}] = cache.ByObject{Label: selector}
		setupLog.Infof("Secret/ConfigMap informer cache restricted to label selector: %s", secretLabelSelector)
	}
	if len(byObject) > 0 {
		mgrOptions.Cache = cache.Options{ByObject: byObject}
	}
	mgr, err := ctrl.NewManager(restConfig, mgrOptions)
	if err != nil {
		setupLog.Fatal(err, "unable to start manager")
	}
	// Liveness and readiness only say the process serves requests; they don't check that the
	// reconcile workers make progress.
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Fatal(err, "unable to set up health check")
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Fatal(err, "unable to set up ready check")
	}

	if err = controllers.SetupControllersWithManager(mgr, controllers.SetupOptions{
		IngressEnabled:       ingressSupportEnabled,
		GatewayEnabled:       gatewaySupportEnabled,
		NetworkPolicyEnabled: networkPolicySupportEnabled,
		ServiceEnabled:       serviceSupportEnabled,
		HTTPRouteEnabled:     httpRouteSupportEnabled,
		HTTPHeadersEnabled:   httpHeadersEnabled,
		AnnotationPrefix:     annotationPrefix,
		CIDRSource:           cidrSource,
	}); err != nil {
		setupLog.Fatal(err, "unable to setup controllers")
	}

	if allowListPatchEnabled {
		patchOpts := allowListPatchOptions(ingressSupportEnabled, gatewaySupportEnabled, networkPolicySupportEnabled, serviceSupportEnabled, httpRouteSupportEnabled)
		patchOpts.AnnotationPrefix = annotationPrefix
		patchOpts.CELCostLimit = allowListPatchCELCostLimit
		if _, err := generic.Setup(mgr, patchOpts); err != nil {
			setupLog.Fatal(err, "unable to setup the AllowListPatch and AllowListGenerate controllers")
		}
		if allowListPatchWebhookEnabled {
			patchOpts.DryRunTimeout = webhookDryRunTimeout
			if err := generic.SetupWebhook(mgr, patchOpts); err != nil {
				setupLog.Fatal(err, "unable to setup the admission webhook of the AllowListPatch and AllowListGenerate kinds")
			}
		}
	}

	// +kubebuilder:scaffold:builder
	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Fatal(err, "problem running manager")
	}
}

// stringListFlag is a flag that can be repeated and also accepts comma-separated values.
type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }

func (f *stringListFlag) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*f = append(*f, part)
		}
	}
	return nil
}

// rbacFeatures are the enabled features whose permissions the RBAC preflight checks.
type rbacFeatures struct {
	ingress, gateway, networkPolicy, service, httpRoute, httpHeaders, leaderElection bool
	// allowListPatch is --allowlist-patch-enabled: the controller watches the four patch and generate kinds.
	allowListPatch bool
	// webhook is --allowlist-patch-webhook-enabled: the admission webhook asks, for each object, what
	// the requester may read and write.
	webhook bool
	// leaderElectionNamespace is where the lease and the leader election Events are written.
	leaderElectionNamespace string
}

// validateWebhook refuses --allowlist-patch-webhook-enabled without --allowlist-patch-enabled: the
// webhook validates the objects of the controllers it belongs to, and shares their CEL environment
// and cost limit.
func validateWebhook(patchEnabled, webhookEnabled bool, port int) error {
	if !webhookEnabled {
		return nil
	}
	if !patchEnabled {
		return errors.New("--allowlist-patch-webhook-enabled requires --allowlist-patch-enabled (the webhook validates the objects of those controllers)")
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("--webhook-port %d is not a port", port)
	}
	return nil
}

// validateHTTPHeaders refuses --http-headers-enabled without an origin allowlist: header values
// only go to listed hosts, not to any host the author of a CIDRs object picks.
func validateHTTPHeaders(enabled bool, allowlist []string) error {
	if enabled && len(allowlist) == 0 {
		return errors.New("--http-headers-enabled requires --cidr-source-allowlist (header values only go to listed origins)")
	}
	return nil
}

// defaultSecretLabelSelector returns the label selector of the Secrets and ConfigMaps the controller
// may read for headersFrom: the flag value, or <annotation-prefix>/cidr-header-source=true. It is
// never empty while headers are on: the controller reads through its cache, so only labelled
// Secrets and ConfigMaps can be read at all.
func defaultSecretLabelSelector(httpHeadersEnabled bool, flagValue, annotationPrefix string) string {
	if !httpHeadersEnabled {
		return ""
	}
	if strings.TrimSpace(flagValue) != "" {
		return flagValue
	}
	return annotationPrefix + "/cidr-header-source=true"
}

// resolveClusterHeadersNamespace returns the namespace ClusterCIDRs may read headersFrom from: the
// flag value, or the controller's own namespace when it runs in a cluster. Without either, a
// ClusterCIDRs can't use headersFrom. While headers are off it is empty whatever the flag says, so
// the startup log doesn't show a restriction for a feature that is off.
func resolveClusterHeadersNamespace(httpHeadersEnabled bool, flagValue string) string {
	if !httpHeadersEnabled {
		return ""
	}
	if flagValue != "" {
		return flagValue
	}
	ns, ok := readInClusterNamespace()
	if !ok {
		setupLog.Warn("ClusterCIDRs can't use headersFrom: not running in a cluster and no --cluster-cidrs-headers-namespace is set")
	}
	return ns
}

// warnIfNoDestination warns at startup when every kind the controller writes allowlists to is
// disabled (the default): it then only reconciles CIDRs and ClusterCIDRs and allowlists nothing.
func warnIfNoDestination(f rbacFeatures) {
	if f.ingress || f.gateway || f.httpRoute || f.networkPolicy || f.service {
		return
	}
	setupLog.Warn("no allowlist destination is enabled, the controller only reconciles CIDRs and ClusterCIDRs and watches no Ingress, Gateway, HTTPRoute, NetworkPolicy or Service. Enable the ones you need: --ingress-support-enabled, --gateway-support-enabled, --httproute-support-enabled, --networkpolicy-support-enabled, --service-support-enabled")
}

// leaderElectionID is the name of the Lease the replicas compete for with --enable-leader-election.
// It must be a valid object name: the scaffolded "c72663fe.<module path>" contained '/',
// which client-go refuses, so no replica could ever take the lease and none reconciled.
const leaderElectionID = "c72663fe.ipam.runetes.dev"

// inClusterNamespaceFile holds the pod's namespace (the ServiceAccount token mount).
var inClusterNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// readInClusterNamespace returns the pod's own namespace, and false when not running in a cluster.
func readInClusterNamespace() (string, bool) {
	ns, err := os.ReadFile(inClusterNamespaceFile)
	if err != nil || strings.TrimSpace(string(ns)) == "" {
		return "", false
	}
	return strings.TrimSpace(string(ns)), true
}

// resolveLeaderElectionNamespace returns the flag value, or, like controller-runtime, the pod's own
// namespace when running in a cluster. Without either, leader election can't start: the manager
// would fail later with a less clear message, so stop here.
func resolveLeaderElectionNamespace(enabled bool, flagValue string) string {
	if !enabled || flagValue != "" {
		return flagValue
	}
	ns, ok := readInClusterNamespace()
	if !ok {
		setupLog.Fatal(errors.New("--enable-leader-election needs --leader-election-namespace when not running in a cluster"), "RBAC preflight failed")
	}
	return ns
}

// watched is what a resource the controller reads through its cache needs: the informer lists and
// watches it, and gets go to the cache.
func watched(group string, resources ...string) []writers.Permission {
	var perms []writers.Permission
	for _, r := range resources {
		perms = append(perms, writers.Permissions(group, r, "get", "list", "watch")...)
	}
	return perms
}

// requiredPermissions lists every permission the enabled features use, so a ClusterRole that
// lacks one stops the controller at startup with a clear message instead of failing later (caches
// that never sync, forbidden writes).
func requiredPermissions(f rbacFeatures, l4Writers writers.L4WriterRegistry, l7Writers writers.L7WriterRegistry) []writers.Permission {
	perms := watched("ipam.runetes.dev", "cidrs", "clustercidrs")
	perms = append(perms,
		writers.Permission{Group: "ipam.runetes.dev", Resource: "cidrs", Subresource: "status", Verb: "update"},
		writers.Permission{Group: "ipam.runetes.dev", Resource: "clustercidrs", Subresource: "status", Verb: "update"},
	)
	// Events for missing CIDRs objects, written by the resolver's event recorder (no reads).
	perms = append(perms, writers.Permissions("events.k8s.io", "events", "create", "patch")...)
	if f.httpHeaders {
		perms = append(perms, watched("", "secrets", "configmaps")...)
	}
	if f.allowListPatch {
		// The kinds the objects target and the objects the controllers write need rules of their
		// own, checked per object once the controllers act (they differ per object).
		perms = append(perms, watched("ipam.runetes.dev", generic.Resources...)...)
		for _, resource := range generic.Resources {
			perms = append(perms, writers.Permission{Group: "ipam.runetes.dev", Resource: resource, Subresource: "status", Verb: "patch"})
		}
	}
	if f.webhook {
		perms = append(perms, writers.Permissions("authorization.k8s.io", "subjectaccessreviews", "create")...)
	}
	if f.leaderElection {
		// The lease, and the Events leader election records with the core Events API, live in one
		// namespace only.
		for _, p := range append(writers.Permissions("coordination.k8s.io", "leases", "get", "create", "update"),
			writers.Permissions("", "events", "create", "patch")...) {
			p.Namespace = f.leaderElectionNamespace
			perms = append(perms, p)
		}
	}
	if f.ingress {
		perms = append(perms, watched("networking.k8s.io", "ingresses")...)
		perms = append(perms, writers.Permissions("networking.k8s.io", "ingresses", "update")...)
	}
	if f.gateway {
		perms = append(perms, watched("gateway.networking.k8s.io", "gateways", "gatewayclasses")...)
		for _, w := range l4Writers {
			if pp, ok := w.(writers.PermissionProvider); ok {
				perms = append(perms, pp.RequiredPermissions()...)
			}
		}
	}
	if f.httpRoute {
		perms = append(perms, watched("gateway.networking.k8s.io", "httproutes", "gateways", "gatewayclasses")...)
		perms = append(perms,
			// Namespace labels for the Gateways' allowedRoutes namespace selectors (no watch).
			writers.Permission{Group: "", Resource: "namespaces", Verb: "get"},
		)
		for _, w := range l7Writers {
			if pp, ok := w.(writers.PermissionProvider); ok {
				perms = append(perms, pp.RequiredPermissions()...)
			}
		}
	}
	if f.networkPolicy {
		perms = append(perms, watched("networking.k8s.io", "networkpolicies")...)
		perms = append(perms, writers.Permissions("networking.k8s.io", "networkpolicies", "update")...)
	}
	if f.service {
		perms = append(perms, watched("", "services")...)
		perms = append(perms, writers.Permissions("", "services", "update")...)
	}
	return perms
}

func checkRBAC(restConfig *rest.Config, perms []writers.Permission) {
	cs := kubernetes.NewForConfigOrDie(restConfig)

	// Deduplicate before checking.
	seen := map[writers.Permission]struct{}{}
	for _, p := range perms {
		if _, already := seen[p]; already {
			continue
		}
		seen[p] = struct{}{}

		resource := p.Resource
		if p.Subresource != "" {
			resource += "/" + p.Subresource
		}
		if p.Namespace != "" {
			resource += " in namespace " + p.Namespace
		}
		sar := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:        p.Verb,
					Group:       p.Group,
					Resource:    p.Resource,
					Subresource: p.Subresource,
					Namespace:   p.Namespace,
				},
			},
		}
		result, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(
			context.Background(), sar, metav1.CreateOptions{},
		)
		if err != nil {
			setupLog.Fatal(fmt.Errorf("RBAC preflight: cannot check %s %s/%s: %w", p.Verb, p.Group, resource, err), "preflight failed")
		}
		if !result.Status.Allowed {
			setupLog.Fatal(fmt.Errorf("missing permission: cannot %s %s/%s — fix ClusterRole and redeploy", p.Verb, p.Group, resource), "RBAC preflight failed")
		}
	}
}

// setLogLevel sets the level of the controller's logger, which controller-runtime logs through too.
// An unknown name is refused and leaves the level unchanged.
func setLogLevel(name string) error {
	level := log.DefaultLogger.GetLevel()
	if err := level.UnmarshalText([]byte(name)); err != nil {
		return fmt.Errorf("unknown log level %q, use panic, fatal, error, warn, info, debug or trace", name)
	}
	log.DefaultLogger.SetLevel(level)
	return nil
}
