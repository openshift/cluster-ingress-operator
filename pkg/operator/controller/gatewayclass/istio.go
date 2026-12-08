package gatewayclass

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	sailv1 "github.com/istio-ecosystem/sail-operator/api/v1"
	"github.com/istio-ecosystem/sail-operator/pkg/config"
	"github.com/istio-ecosystem/sail-operator/pkg/install"
	"github.com/istio-ecosystem/sail-operator/pkg/istiovalues"
	openshifttls "github.com/openshift/controller-runtime-common/pkg/tls"
	v1 "k8s.io/api/core/v1"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/cluster-ingress-operator/pkg/operator/controller"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// subscriptionPrefix is the OLM label prefix indicating subscription ownership.
	subscriptionPrefix = "operators.coreos.com/"

	wafOtelCollectorAnnotation = "internal.do-not-use.openshift.io/waf-otel-collector"

	// WorkloadPartitioningManagementAnnotationKey is the annotation key for
	// workload partitioning.
	WorkloadPartitioningManagementAnnotationKey = "target.workload.openshift.io/management"
	// WorkloadPartitioningManagementPreferredScheduling is the annotation
	// value for preferred scheduling of workload.
	WorkloadPartitioningManagementPreferredScheduling = `{"effect": "PreferredDuringScheduling"}`
)

// systemClusterCriticalPriorityClassName is the keyword to specify
// cluster-critical priority class in a pod's spec.priorityClassName.
const systemClusterCriticalPriorityClassName = "system-cluster-critical"

// overwriteOLMManagedCRDFunc is used as a predicate function by the Sail Library to determine
// whether to take ownership of a CRD. Returns true if the owning OLM subscription
// no longer exists (allowing CIO to take ownership), false otherwise.
func (r *reconciler) overwriteOLMManagedCRDFunc(ctx context.Context, crd *apiextensionsv1.CustomResourceDefinition) bool {
	// defensive measure
	if ctx == nil || crd == nil {
		return false
	}

	logOverwrite := log.WithValues("crd", crd.GetName())

	labels := crd.GetLabels()
	if labels == nil {
		// no labels, we can override
		return true
	}

	// This is not a OLM managed CRD
	if val, ok := labels["olm.managed"]; !ok || val != "true" {
		return true
	}

	// Look for OLM subscription labels (format: "operators.coreos.com/<name>.<namespace>")
	// Example: "operators.coreos.com/servicemeshoperator.openshift-operators"
	// Note: Multiple labels may exist; check all to avoid non-deterministic behavior from map iteration
	type subscriptionInfo struct {
		name, namespace, label string
	}
	var subscriptions []subscriptionInfo

	for label := range labels {
		if after, ok := strings.CutPrefix(label, subscriptionPrefix); ok {
			// Split on last dot since subscription names can contain dots
			lastDot := strings.LastIndex(after, ".")
			if lastDot == -1 {
				logOverwrite.Info("ignoring invalid OLM label", "label", label)
				continue
			}
			subscriptions = append(subscriptions, subscriptionInfo{
				name:      after[:lastDot],
				namespace: after[lastDot+1:],
				label:     label,
			})
		}
	}

	if len(subscriptions) == 0 {
		logOverwrite.Info("no subscription label found")
		return true
	}

	// Check each subscription we found - if ANY have active resources, do not overwrite
	for _, sub := range subscriptions {
		// Check for InstallPlan, which effectively installs CRDs. Even if invalid it
		// may become valid at some point and overwrite CRDs.
		installPlanList := operatorsv1alpha1.InstallPlanList{}
		if err := r.cache.List(ctx, &installPlanList, client.HasLabels([]string{sub.label})); err != nil {
			log.Error(err, "error trying to list InstallPlans")
			return false
		}
		if len(installPlanList.Items) > 0 {
			logOverwrite.Info("CRD has valid InstallPlans, not overwriting")
			return false
		}

		// Next check for subscriptions.
		subscription := operatorsv1alpha1.Subscription{}
		subscription.SetNamespace(sub.namespace)
		subscription.SetName(sub.name)
		err := r.cache.Get(ctx, client.ObjectKeyFromObject(&subscription), &subscription)
		if err != nil {
			if errors.IsNotFound(err) {
				// No subscription was found, continue to check other subscriptions.
				continue
			}
			log.Error(err, "error trying to get subscription")
			return false
		}

		// If we are here means we don't have InstallPlans, but we do have a subscription
		// which means we may be in an intermediate state.
		return false
	}

	// No active subscriptions or InstallPlans found
	return true
}

// inferencepoolCrdExists returns a Boolean value indicating whether the
// InferencePool CRD exists under the inference.networking.k8s.io or
// inference.networking.x-k8s.io API group.
func (r *reconciler) inferencepoolCrdExists(ctx context.Context) (bool, error) {
	if v, err := r.crdExists(ctx, inferencepoolCrdName); err != nil {
		return false, err
	} else if v {
		return true, nil
	}

	if v, err := r.crdExists(ctx, inferencepoolExperimentalCrdName); err != nil {
		return false, err
	} else if v {
		return true, nil
	}

	return false, nil
}

// crdExists returns a Boolean value indicating whether the named CRD exists.
func (r *reconciler) crdExists(ctx context.Context, crdName string) (bool, error) {
	namespacedName := types.NamespacedName{Name: crdName}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := r.cache.Get(ctx, namespacedName, &crd); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get CRD %s: %w", crdName, err)
	}
	return true, nil
}

// gatewayAPIPilotEnv returns the pilot environment variables for configuring
// Istio's Gateway API controller with OpenShift-specific settings.
func gatewayAPIPilotEnv(enableInferenceExtension bool) map[string]string {
	env := map[string]string{
		// Enable Gateway API.
		"PILOT_ENABLE_GATEWAY_API": "true",
		// Do not enable experimental Gateway API features.
		"PILOT_ENABLE_ALPHA_GATEWAY_API": "false",
		// Enable Istio to update status of Gateway API resources.
		"PILOT_ENABLE_GATEWAY_API_STATUS": "true",
		// Enable automated deployment, so that Istio creates an Envoy
		// proxy deployment and a service load-balancer for a gateway.
		"PILOT_ENABLE_GATEWAY_API_DEPLOYMENT_CONTROLLER": "true",
		// Do not enable Istio's gatewayclass controller, which creates
		// the default gatewayclass.  (Only the cluster-admin should be
		// managing the gatewayclass.)
		"PILOT_ENABLE_GATEWAY_API_GATEWAYCLASS_CONTROLLER": "false",
		// Set the default gatewayclass name for the gatewayclass
		// controller.  We do not enable the gatewayclass controller,
		// which otherwise would create the default gatewayclass.
		// However, Istio's deployment controller also uses this
		// setting, namely by reconciling gateways that specify this
		// gatewayclass (irrespective of the controller name that the
		// gatewayclass specifies), so we don't want to leave this at
		// the default value, which is "istio".  If we didn't set this,
		// then our Istiod instance might try to reconcile gateways
		// belonging to an unrelated Istiod instance.
		"PILOT_GATEWAY_API_DEFAULT_GATEWAYCLASS_NAME": controller.OpenShiftDefaultGatewayClassName,
		// Only reconcile resources that are associated with
		// gatewayclasses that have our controller name.
		"PILOT_GATEWAY_API_CONTROLLER_NAME": controller.OpenShiftGatewayClassControllerName,
		// Don't create an "istio-remote" gatewayclass for
		// "multi-network gateways".  This is an Istio feature that I
		// haven't really found any explanation for.
		"PILOT_MULTI_NETWORK_DISCOVER_GATEWAY_API": "false",
		// Don't allow Istio's "manual deployment" feature, which would
		// allow a gateway to specify an existing service.  Only allow
		// "automated deployment", meaning Istio creates a new load-
		// balancer service for each gateway.
		"ENABLE_GATEWAY_API_MANUAL_DEPLOYMENT": "false",
		// Only create CA Bundle CM in namespaces where there are
		// Gateway API Gateways
		"PILOT_ENABLE_GATEWAY_API_CA_CERT_ONLY": "true",
		// Disable CRL configmap creation. CRL is for revoking
		// intermediate CA certificates in service mesh deployments
		// with plugged-in enterprise CAs. We use a self-signed CA
		// for internal control plane traffic and don't support
		// custom CAs, so CRL serves no purpose.
		"PILOT_ENABLE_CA_CRL": "false",
		// Don't copy labels or annotations from gateways to resources
		// that Istiod creates for that gateway.  This is an Istio-
		// specific behavior which might not be supported by other
		// Gateway API implementations and that could allow the end-user
		// to inject unsupported configuration, for example using
		// service annotations.
		"PILOT_ENABLE_GATEWAY_API_COPY_LABELS_ANNOTATIONS": "false",
		// Ignore UDPRoute resources. CIO installs the CRD from the Gateway
		// API v1.6.3 standard channel, but the OpenShift Gateway API
		// implementation does not support this resource kind.
		"PILOT_IGNORE_RESOURCES": "udproutes.gateway.networking.k8s.io",
	}
	if enableInferenceExtension {
		env["ENABLE_GATEWAY_API_INFERENCE_EXTENSION"] = "true"
	}
	return env
}

// ensureIstio installs or updates Istio using the Sail Library.
// It returns an error if the installation fails.
func (r *reconciler) ensureIstio(ctx context.Context, istioVersion string, gatewayclasses []gatewayapiv1.GatewayClass, infraConfig *configv1.Infrastructure) error {
	sailInstaller := r.sailInstaller

	enableInferenceExtension, err := r.inferencepoolCrdExists(ctx)
	if err != nil {
		return fmt.Errorf("failed to check for InferencePool CRD: %w", err)
	}

	// We can ignore the error if it is not found. It means the configuration of proxy will
	// be null, and no proxy will be configured in this case
	var proxyConfig configv1.Proxy
	if err := r.cache.Get(ctx, types.NamespacedName{Name: "cluster"}, &proxyConfig); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("error verifying cluster proxy configuration: %w", err)
	}

	var apiserverConfig configv1.APIServer
	if err := r.cache.Get(ctx, types.NamespacedName{Name: "cluster"}, &apiserverConfig); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("error verifying apiserver configuration: %w", err)
	}

	// Build options from current state
	opts, err := r.buildInstallerOptions(enableInferenceExtension, istioVersion, gatewayclasses, &extraIstioConfig{
		proxyConfig:     &proxyConfig,
		infraConfig:     infraConfig,
		apiserverConfig: &apiserverConfig,
	})
	if err != nil {
		return err
	}

	opts.OverwriteOLMManagedCRD = r.overwriteOLMManagedCRDFunc

	// Re-check AllowDependents immediately before installing, while
	// holding sailLifecycleMu (shared with UninstallSail). Building opts
	// above involves several API calls, during which management mode may
	// have transitioned to Unmanaged; the earlier AllowDependents check
	// in reconcileWithSailLibrary is too far removed from this call to be
	// race-free on its own. Holding the same lock as UninstallSail makes
	// this check-then-act sequence indivisible with respect to a
	// concurrent uninstall, so a stale Apply can never land after an
	// Uninstall has completed.
	r.sailLifecycleMu.Lock()
	defer r.sailLifecycleMu.Unlock()
	if !r.modeAccessor.AllowDependents() {
		log.Info("management mode no longer allows dependents, skipping Istio install")
		return nil
	}

	// Apply triggers asynchronous installation/update. Helm charts are only applied
	// if options or values have changed. Status is checked later via r.sailInstaller.Status()
	// and mapped to GatewayClass conditions.
	if err := sailInstaller.Apply(opts); err != nil {
		return fmt.Errorf("failed to apply Istio installation options: %w", err)
	}

	return nil
}

// buildInstallerOptions creates Sail Library installation options by merging
// Gateway API defaults with OpenShift-specific overrides
func (r *reconciler) buildInstallerOptions(enableInferenceExtension bool, istioVersion string, gatewayclasses []gatewayapiv1.GatewayClass, extraConfig *extraIstioConfig) (install.Options, error) {
	// Start with Gateway API defaults
	values := install.GatewayAPIDefaults(r.config.OperandNamespace)

	// Apply OpenShift-specific overrides
	openshiftOverrides, err := openshiftValues(enableInferenceExtension, r.config.OperandNamespace, gatewayclasses, extraConfig)
	if err != nil {
		return install.Options{}, err
	}
	values, err = install.MergeValues(values, openshiftOverrides)
	if err != nil {
		return install.Options{}, fmt.Errorf("failed to merge Istio values: %w", err)
	}

	tlsOptions := &config.OpenShiftTLS{}
	if extraConfig.apiserverConfig != nil {
		tlsOptions, err = getTLSOptions(extraConfig.apiserverConfig.Spec.TLSSecurityProfile, extraConfig.apiserverConfig.Spec.TLSAdherence)
		if err != nil {
			return install.Options{}, fmt.Errorf("failed to get TLS Profile spec: %w", err)
		}
	}

	return install.Options{
		Namespace:      r.config.OperandNamespace,
		Revision:       controller.IstioName("").Name,
		Values:         values,
		Version:        istioVersion,
		ManageCRDs:     true,
		IncludeAllCRDs: true,
		OpenShiftTLS:   tlsOptions,
	}, nil
}

func getTLSOptions(profile *configv1.TLSSecurityProfile, adherence configv1.TLSAdherencePolicy) (*config.OpenShiftTLS, error) {
	tlsOptions := &config.OpenShiftTLS{}
	if profile == nil {
		return tlsOptions, nil
	}

	tlsspec, err := openshifttls.GetTLSProfileSpec(profile)
	if err != nil {
		return tlsOptions, fmt.Errorf("failed to get TLS Profile spec: %w", err)
	}

	tlsconfig, _ := openshifttls.NewTLSConfigFromProfile(tlsspec)

	tlsOptions.TLSAdherencePolicy = adherence
	tlsOptions.TLSProfileSpec = tlsspec
	tlsOptions.TLSConfigFunc = tlsconfig

	return tlsOptions, nil

}

// openshiftValues returns the OpenShift-specific value overrides for Istio.
// These values are merged on top of the gateway-api preset defaults.
func openshiftValues(enableInferenceExtension bool, operandNamespace string, gatewayclasses []gatewayapiv1.GatewayClass, extraConfig *extraIstioConfig) (*sailv1.Values, error) {
	pilotEnv := gatewayAPIPilotEnv(enableInferenceExtension)

	val := &sailv1.Values{
		Global: &sailv1.GlobalConfig{
			DefaultPodDisruptionBudget: &sailv1.DefaultPodDisruptionBudgetConfig{
				Enabled: ptr.To(false),
			},
			IstioNamespace: ptr.To(operandNamespace),
			// Use system-cluster-critical priority for OpenShift system workloads
			PriorityClassName: ptr.To(systemClusterCriticalPriorityClassName),
			// OpenShift-specific CA trust bundle
			TrustBundleName: ptr.To(controller.OpenShiftGatewayCARootCertName),
		},
		Pilot: &sailv1.PilotConfig{
			Env: pilotEnv,
			// Workload partitioning for OpenShift management workloads
			PodAnnotations: map[string]string{
				WorkloadPartitioningManagementAnnotationKey: WorkloadPartitioningManagementPreferredScheduling,
			},
		},
		MeshConfig: &sailv1.MeshConfig{
			AccessLogFile:         ptr.To("/dev/stdout"),
			IngressControllerMode: sailv1.MeshConfigIngressControllerModeOff,
			DefaultConfig: &sailv1.MeshConfigProxyConfig{
				ProxyHeaders: &sailv1.ProxyConfigProxyHeaders{
					Server: &sailv1.ProxyConfigProxyHeadersServer{
						Disabled: ptr.To(true),
					},
					EnvoyDebugHeaders: &sailv1.ProxyConfigProxyHeadersEnvoyDebugHeaders{
						Disabled: ptr.To(true),
					},
					MetadataExchangeHeaders: &sailv1.ProxyConfigProxyHeadersMetadataExchangeHeaders{
						Mode: sailv1.ProxyConfigProxyHeadersMetadataExchangeModeInMesh,
					},
				},
			},
		},
	}

	var infraConfig *configv1.Infrastructure
	if extraConfig != nil {
		if extraConfig.proxyConfig != nil {
			if proxyMetadata := buildProxyMetadata(extraConfig.proxyConfig); proxyMetadata != nil {
				val.MeshConfig.DefaultConfig.ProxyMetadata = proxyMetadata
			}
		}
		infraConfig = extraConfig.infraConfig
	}

	if gwClassConfig, err := buildGatewayClassesConfig(infraConfig, gatewayclasses); err != nil {
		return nil, fmt.Errorf("failed to build gateway class config: %w", err)
	} else {
		val.GatewayClasses = gwClassConfig
	}

	// (rikatz): This is related to WAF implementation for observability. Once Gateway API
	// supports TelemetryPolicy + Logging, we can drop this implementation and migrate to
	// a pure Gateway API approach, that creates a provider per Gateway directly on Istio
	// outputs
	// While that, we need a way to signal to sail-installer/Istio that a provider must be
	// created to ship WAF logs, and this provider is created via this internal annotation
	for _, gc := range gatewayclasses {
		if wafOtelval, ok := gc.Annotations[wafOtelCollectorAnnotation]; ok && gc.Name == controller.OpenShiftDefaultGatewayClassName {
			wafCollectorHost, port, err := net.SplitHostPort(wafOtelval)
			if err != nil {
				log.Error(err, "invalid value for WAF collector host:port, skipping", "gatewayclass", gc, "value", wafOtelval)
				break
			}
			if wafCollectorHost == "" {
				log.Error(err, "WAF collector value does not contain a host, skipping", "gatewayclass", gc, "value", wafOtelval)
				break
			}
			wafCollectorPort, err := strconv.Atoi(port)
			if err != nil || wafCollectorPort < 1 || wafCollectorPort > 65535 {
				log.Error(err, "invalid value for WAF collector port, skipping", "gatewayclass", gc, "value", wafOtelval)
				break
			}

			if len(val.MeshConfig.ExtensionProviders) == 0 {
				val.MeshConfig.ExtensionProviders = make([]*sailv1.MeshConfigExtensionProvider, 0)
			}
			val.MeshConfig.ExtensionProviders = append(val.MeshConfig.ExtensionProviders, &sailv1.MeshConfigExtensionProvider{

				Name: new("waf-log-collector"),
				EnvoyOtelAls: &sailv1.MeshConfigExtensionProviderEnvoyOpenTelemetryLogProvider{
					Service: new(wafCollectorHost),
					Port:    new(uint32(wafCollectorPort)),
					// Define later if we really need it, or if OTEL can do parsing on its side
					LogFormat: &sailv1.MeshConfigExtensionProviderEnvoyOpenTelemetryLogProviderLogFormat{
						Labels: map[string]string{
							"start_time":     "%START_TIME%",
							"namespace":      "%ENVIRONMENT(POD_NAMESPACE)%",
							"gateway":        "%ENVIRONMENT(ISTIO_META_WORKLOAD_NAME)%",
							"pod_name":       "%ENVIRONMENT(POD_NAME)%",
							"method":         "%REQ(:METHOD)%",
							"path":           "%REQ(X-ENVOY-ORIGINAL-PATH?:PATH)%",
							"response_code":  "%RESPONSE_CODE%",
							"response_flags": "%RESPONSE_FLAGS%",
							"route_name":     "%ROUTE_NAME%",
							"authority":      "%REQ(:AUTHORITY)%",
							"duration":       "%DURATION%",
							"client_ip":      "%REQ(X-FORWARDED-FOR)%",
							"request_id":     "%REQ(X-REQUEST-ID)%",
							"sni_hostname":   "%REQUESTED_SERVER_NAME%",
							"waf_event":      "%FILTER_STATE(wasm.io.coraza.waf.event:PLAIN)%",
							"rule_id":        "%FILTER_STATE(wasm.io.coraza.waf.rule_id:PLAIN)%",
							"action":         "%FILTER_STATE(wasm.io.coraza.waf.action:PLAIN)%",
							"phase":          "%FILTER_STATE(wasm.io.coraza.waf.phase:PLAIN)%",
							"waf_status":     "%FILTER_STATE(wasm.io.coraza.waf.status:PLAIN)%",
							"severity":       "%FILTER_STATE(wasm.io.coraza.waf.severity:PLAIN)%",
							"category":       "%FILTER_STATE(wasm.io.coraza.waf.category:PLAIN)%",
						},
					},
				},
			})
			break
		}
	}

	return val, nil
}

func buildProxyMetadata(proxyConfig *configv1.Proxy) map[string]string {
	if proxyConfig == nil {
		return nil
	}
	proxyCfg := proxyConfig.Status
	proxyMetadata := map[string]string{}
	if proxyCfg.HTTPProxy != "" {
		proxyMetadata["HTTP_PROXY"] = proxyCfg.HTTPProxy
		proxyMetadata["http_proxy"] = proxyCfg.HTTPProxy
	}
	if proxyCfg.HTTPSProxy != "" {
		proxyMetadata["HTTPS_PROXY"] = proxyCfg.HTTPSProxy
		proxyMetadata["https_proxy"] = proxyCfg.HTTPSProxy
	}
	if proxyCfg.NoProxy != "" {
		proxyMetadata["NO_PROXY"] = proxyCfg.NoProxy
		proxyMetadata["no_proxy"] = proxyCfg.NoProxy
	}
	if len(proxyMetadata) == 0 {
		return nil
	}
	return proxyMetadata
}

// defaultGatewayClassConfig returns the gatewayclass configuration shared by
// all GatewayClasses.
func defaultGatewayClassConfig(minReplicas int) map[string]any {
	const maxReplicas = 10

	return map[string]any{
		"horizontalPodAutoscaler": map[string]any{
			"spec": map[string]any{
				"minReplicas": minReplicas,
				"maxReplicas": maxReplicas,
			},
		},
		"deployment": map[string]any{
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []map[string]any{
							{
								"name":                     gatewayProxyContainerName,
								"terminationMessagePolicy": v1.TerminationMessageFallbackToLogsOnError,
							},
						},
					},
				},
			},
		},
	}
}

// buildGatewayClassesConfig returns Istio per-gatewayclass configuration
// overlays given an infrastructure config and a slice of gatewayclasses.
func buildGatewayClassesConfig(infraConfig *configv1.Infrastructure, gatewayclasses []gatewayapiv1.GatewayClass) (json.RawMessage, error) {
	var minReplicas = 2
	if infraConfig != nil && infraConfig.Status.InfrastructureTopology == configv1.SingleReplicaTopologyMode {
		minReplicas = 1
	}

	gatewayclassesConfig := map[string]any{}
	for _, gatewayclass := range gatewayclasses {
		// Start from a fresh map so profile overrides cannot leak between classes.
		config := defaultGatewayClassConfig(minReplicas)
		if profile, ok := managedProfiles[gatewayclass.Name]; ok {
			istiovalues.MergeOverwrite(config, profile.overrides)
		}
		gatewayclassesConfig[gatewayclass.Name] = config
	}

	gatewayclassesConfigJson, err := json.Marshal(gatewayclassesConfig)
	if err != nil {
		return nil, err
	}

	return gatewayclassesConfigJson, nil
}
