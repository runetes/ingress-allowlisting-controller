package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

func TestAllowListPatchOptionsLeaveEnabledLegacyKindsToTheirWriters(t *testing.T) {
	opts := allowListPatchOptions(true, false, true, false, true)
	assert.Equal(t, generic.LegacyWriters{Ingress: true, NetworkPolicy: true, HTTPRoute: true}, opts.Legacy)
}

func TestAllowListPatchAsksForNothingWhileItIsOff(t *testing.T) {
	perms := requiredPermissions(rbacFeatures{}, nil, nil)
	for _, resource := range generic.Resources {
		assert.NotContains(t, perms, writers.Permission{Group: "ipam.runetes.dev", Resource: resource, Verb: "watch"})
	}
}

func TestAllowListPatchNeedsToWatchItsKindsAndPatchTheirStatus(t *testing.T) {
	perms := requiredPermissions(rbacFeatures{allowListPatch: true}, nil, nil)
	for _, resource := range generic.Resources {
		for _, verb := range []string{"get", "list", "watch"} {
			assert.Contains(t, perms, writers.Permission{Group: "ipam.runetes.dev", Resource: resource, Verb: verb})
		}
		assert.Contains(t, perms, writers.Permission{Group: "ipam.runetes.dev", Resource: resource, Subresource: "status", Verb: "patch"})
	}
}
