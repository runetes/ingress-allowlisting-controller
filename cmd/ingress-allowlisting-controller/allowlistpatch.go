package main

import "github.com/runetes/ingress-allowlisting-controller/pkg/generic"

// allowListPatchOptions maps the --*-support-enabled flags to the kinds the patch and generate
// objects leave to the hard-coded writers. The gateway flag is the Istio L4 writer (Gateways).
func allowListPatchOptions(ingress, gateway, networkPolicy, service, httpRoute bool) generic.Options {
	return generic.Options{Legacy: generic.LegacyWriters{
		Ingress:       ingress,
		Gateway:       gateway,
		NetworkPolicy: networkPolicy,
		Service:       service,
		HTTPRoute:     httpRoute,
	}}
}
