package gatewayclass

import (
	sailv1 "github.com/istio-ecosystem/sail-operator/api/v1"
	"k8s.io/utils/ptr"
)

// Istio 1.26.8 images from OSSM 3.3.8. The vendored OSSM 3.3.1 Sail library
// embeds older 1.26.8 image digests, so these are taken from the OSSM 3.3.8
// CSV (openshift-service-mesh/sail-operator commit
// d8e8ebc0e3e5b9dbcf6172ffd1d20b026aeec385). OSSM 3.3.1 and 3.3.8 build the
// 1.26.8 charts from the same istio-release commit, so only the images need to
// be pinned.
const (
	istioV1268IstiodImage = "registry.redhat.io/openshift-service-mesh/istio-pilot-rhel9@sha256:8246611548b0cf0fef5c5aff363aa311981a55119c253dd2d6ff64d625e337bb"
	istioV1268ProxyImage  = "registry.redhat.io/openshift-service-mesh/istio-proxyv2-rhel9@sha256:5d69e03e98f17e9d253444a8009db20c3efbe9657d77736a8d4be076c7f91165"
)

// istioImageOverrides returns image overrides for Istio versions whose
// required images are newer than the digests embedded in the vendored Sail
// library. The Sail library's ApplyDigests only sets images that are unset, so
// merging these values overrides the embedded CSV digests.
func istioImageOverrides(istioVersion string) *sailv1.Values {
	switch istioVersion {
	case "v1.26.8":
		return &sailv1.Values{
			Global: &sailv1.GlobalConfig{
				Proxy:     &sailv1.ProxyConfig{Image: ptr.To(istioV1268ProxyImage)},
				ProxyInit: &sailv1.ProxyInitConfig{Image: ptr.To(istioV1268ProxyImage)},
			},
			Pilot: &sailv1.PilotConfig{
				Image: ptr.To(istioV1268IstiodImage),
			},
		}
	default:
		return nil
	}
}
