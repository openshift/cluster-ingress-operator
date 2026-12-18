package gatewayclass

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestIstioImageOverrides(t *testing.T) {
	overrides := istioImageOverrides("v1.26.8")
	if !assert.NotNil(t, overrides, "expected image overrides for v1.26.8") {
		return
	}
	assert.Equal(t, istioV1268IstiodImage, derefString(overrides.Pilot.Image))
	assert.Equal(t, istioV1268ProxyImage, derefString(overrides.Global.Proxy.Image))
	assert.Equal(t, istioV1268ProxyImage, derefString(overrides.Global.ProxyInit.Image))

	for _, version := range []string{"", "v1.27.8", "v1.26-latest", "v1.28.5"} {
		t.Run(version, func(t *testing.T) {
			assert.Nil(t, istioImageOverrides(version))
		})
	}
}

// TestBuildInstallerOptionsPinsImages verifies that the v1.26.8 OSSM 3.3.8
// image override survives merging with the Gateway API defaults and the
// OpenShift-specific values, and that other versions are left alone.
func TestBuildInstallerOptionsPinsImages(t *testing.T) {
	r := &reconciler{config: Config{OperandNamespace: "openshift-ingress"}}

	pinned := r.buildInstallerOptions(false, "v1.26.8", nil)
	assert.Equal(t, istioV1268IstiodImage, derefString(pinned.Values.Pilot.Image))
	assert.Equal(t, istioV1268ProxyImage, derefString(pinned.Values.Global.Proxy.Image))
	assert.Equal(t, istioV1268ProxyImage, derefString(pinned.Values.Global.ProxyInit.Image))

	unpinned := r.buildInstallerOptions(false, "v1.27.8", nil)
	assert.Empty(t, derefString(unpinned.Values.Pilot.Image))
	if unpinned.Values.Global.Proxy != nil {
		assert.Empty(t, derefString(unpinned.Values.Global.Proxy.Image))
	}
	if unpinned.Values.Global.ProxyInit != nil {
		assert.Empty(t, derefString(unpinned.Values.Global.ProxyInit.Image))
	}
}
