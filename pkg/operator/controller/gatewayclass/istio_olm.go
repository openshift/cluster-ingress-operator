package gatewayclass

import (
	"context"
	"fmt"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	sailv1 "github.com/istio-ecosystem/sail-operator/api/v1"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/cluster-ingress-operator/pkg/operator/controller"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

// ensureIstioOLM attempts to ensure that an Istio CR is present and returns a
// Boolean indicating whether it exists, the CR if it exists, and an error
// value.
func (r *reconciler) ensureIstioOLM(ctx context.Context, gatewayclass *gatewayapiv1.GatewayClass, istioVersion string, gatewayclasses []gatewayapiv1.GatewayClass, infraConfig *configv1.Infrastructure) (bool, *sailv1.Istio, error) {
	name := controller.IstioName(r.config.OperandNamespace)
	have, current, err := r.currentIstio(ctx, name)
	if err != nil {
		return false, nil, err
	}

	ownerRef := metav1.OwnerReference{
		APIVersion: gatewayapiv1.SchemeGroupVersion.String(),
		Kind:       "GatewayClass",
		Name:       gatewayclass.Name,
		UID:        gatewayclass.UID,
	}

	enableInferenceExtension, err := r.inferencepoolCrdExists(ctx)
	if err != nil {
		return have, current, err
	}

	// We can ignore the error if it is not found. It means the configuration of proxy will
	// be null, and no proxy will be configured in this case
	var proxyConfig configv1.Proxy
	if err := r.cache.Get(ctx, types.NamespacedName{Name: "cluster"}, &proxyConfig); err != nil && !errors.IsNotFound(err) {
		return have, current, fmt.Errorf("error verifying cluster proxy configuration: %w", err)
	}

	desired, err := desiredIstio(name, ownerRef, istioVersion, enableInferenceExtension, gatewayclasses, &extraIstioConfig{
		proxyConfig: &proxyConfig,
		infraConfig: infraConfig,
	})
	if err != nil {
		return have, current, err
	}

	switch {
	case !have:
		if err := r.createIstio(ctx, desired); err != nil {
			return false, nil, err
		}
		return r.currentIstio(ctx, name)
	case have:
		if updated, err := r.updateIstio(ctx, current, desired); err != nil {
			return have, current, err
		} else if updated {
			return r.currentIstio(ctx, name)
		}
	}
	return true, current, nil
}

// desiredIstio returns the desired Istio CR.
func desiredIstio(name types.NamespacedName, ownerRef metav1.OwnerReference, istioVersion string, enableInferenceExtension bool, gatewayclasses []gatewayapiv1.GatewayClass, extraConfig *extraIstioConfig) (*sailv1.Istio, error) {
	pilotContainerEnv := gatewayAPIPilotEnv(enableInferenceExtension)
	istio := &sailv1.Istio{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       name.Namespace,
			Name:            name.Name,
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: sailv1.IstioSpec{
			Namespace: controller.DefaultOperandNamespace,
			UpdateStrategy: &sailv1.IstioUpdateStrategy{
				Type: sailv1.UpdateStrategyTypeInPlace,
			},
			Values: &sailv1.Values{
				Global: &sailv1.GlobalConfig{
					DefaultPodDisruptionBudget: &sailv1.DefaultPodDisruptionBudgetConfig{
						Enabled: ptr.To(false),
					},
					IstioNamespace:    ptr.To(controller.DefaultOperandNamespace),
					PriorityClassName: ptr.To(systemClusterCriticalPriorityClassName),
					TrustBundleName:   ptr.To(controller.OpenShiftGatewayCARootCertName),
				},
				Pilot: &sailv1.PilotConfig{
					Cni: &sailv1.CNIUsageConfig{
						Enabled: ptr.To(false),
					},
					Enabled:            ptr.To(true),
					Env:                pilotContainerEnv,
					ExtraContainerArgs: []string{},
					PodAnnotations: map[string]string{
						WorkloadPartitioningManagementAnnotationKey: WorkloadPartitioningManagementPreferredScheduling,
					},
				},
				SidecarInjectorWebhook: &sailv1.SidecarInjectorConfig{
					EnableNamespacesByDefault: ptr.To(false),
				},
				MeshConfig: &sailv1.MeshConfig{
					AccessLogFile: ptr.To("/dev/stdout"),
					DefaultConfig: &sailv1.MeshConfigProxyConfig{
						ProxyHeaders: &sailv1.ProxyConfigProxyHeaders{
							// Don't set the Server HTTP header.
							Server: &sailv1.ProxyConfigProxyHeadersServer{
								Disabled: ptr.To(true),
							},
							// Don't set the X-Envoy-* header.
							EnvoyDebugHeaders: &sailv1.ProxyConfigProxyHeadersEnvoyDebugHeaders{
								Disabled: ptr.To(true),
							},
							// Don't set X-Envoy-Peer-Metadata
							// or X-Envoy-Peer-Metadata-Id.
							MetadataExchangeHeaders: &sailv1.ProxyConfigProxyHeadersMetadataExchangeHeaders{
								Mode: sailv1.ProxyConfigProxyHeadersMetadataExchangeModeInMesh,
							},
						},
					},
					IngressControllerMode: sailv1.MeshConfigIngressControllerModeOff,
				},
			},
			Version: istioVersion,
		},
	}

	var infraConfig *configv1.Infrastructure
	if extraConfig != nil {
		if extraConfig.proxyConfig != nil {
			if proxyMetadata := buildProxyMetadata(extraConfig.proxyConfig); proxyMetadata != nil {
				istio.Spec.Values.MeshConfig.DefaultConfig.ProxyMetadata = proxyMetadata
			}
		}
		infraConfig = extraConfig.infraConfig
	}

	if gwClassConfig, err := buildGatewayClassesConfig(infraConfig, gatewayclasses); err != nil {
		return nil, err
	} else {
		istio.Spec.Values.GatewayClasses = gwClassConfig
	}

	return istio, nil
}

// currentIstio returns the current istio CR.
func (r *reconciler) currentIstio(ctx context.Context, name types.NamespacedName) (bool, *sailv1.Istio, error) {
	var istio sailv1.Istio
	if err := r.cache.Get(ctx, name, &istio); err != nil {
		if errors.IsNotFound(err) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("failed to get istio %s: %w", name, err)
	}
	return true, &istio, nil
}

// createIstio creates an Istio CR.
func (r *reconciler) createIstio(ctx context.Context, istio *sailv1.Istio) error {
	if err := r.client.Create(ctx, istio); err != nil {
		return fmt.Errorf("failed to create istio %s/%s: %w", istio.Namespace, istio.Name, err)
	}
	log.Info("created istio", "namespace", istio.Namespace, "name", istio.Name)
	return nil
}

// istioCmpOpts is an array of options for go-cmp to use when comparing Istio
// CRs.
var istioCmpOpts = []cmp.Option{
	cmpopts.EquateEmpty(),
}

// updateIstio updates an Istio CR.
func (r *reconciler) updateIstio(ctx context.Context, current, desired *sailv1.Istio) (bool, error) {
	changed, updated := istioChanged(current, desired)
	if !changed {
		return false, nil
	}

	// Diff before updating because the client may mutate the object.
	// Only diff spec because status may include unexported fields that
	// cause go-cmp to panic.
	diff := cmp.Diff(current.Spec, updated.Spec, istioCmpOpts...)
	if err := r.client.Update(ctx, updated); err != nil {
		return false, fmt.Errorf("failed to update istio %s/%s: %w", updated.Namespace, updated.Name, err)
	}
	log.Info("updated istio", "namespace", updated.Namespace, "name", updated.Name, "diff", diff)
	return true, nil
}

// istioChanged returns a Boolean indicating whether the current Istio CR
// matches the expected CR, and the updated CR if they do not match.
func istioChanged(current, expected *sailv1.Istio) (bool, *sailv1.Istio) {
	changed := false

	if !cmp.Equal(current.Spec, expected.Spec, istioCmpOpts...) {
		changed = true
	}

	if !cmp.Equal(current.OwnerReferences, expected.OwnerReferences, cmpopts.EquateEmpty()) {
		log.Info("Unexpected ownerReferences, possibly caused by a logic error in this controller or tampering by another entity", "name", current.Name, "ownerReferences", current.OwnerReferences)
		changed = true
	}

	if !changed {
		return false, nil
	}

	updated := current.DeepCopy()
	updated.Spec = expected.Spec
	updated.OwnerReferences = expected.OwnerReferences

	return true, updated
}
