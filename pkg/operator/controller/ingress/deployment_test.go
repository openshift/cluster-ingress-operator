package ingress

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	securityv1 "github.com/openshift/api/security/v1"

	"github.com/openshift/cluster-ingress-operator/pkg/operator/controller"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	ingressControllerImage = "quay.io/openshift/router:latest"
	routerContainerName    = "router"

	routerInitContainerName        = "init-router"
	routerHAProxyContainerName     = "haproxy"
	routerHAProxyConfigVolume      = "haproxy-config"
	routerServiceAccountVolumeName = "kube-api-access"
)

const (
	// These tests don't depend on real supported versions, so use local
	// constants instead of the operatorv1.HAProxyVersion* values.
	haproxyVersion28 operatorv1.HAProxyVersion = "2.8"
	haproxyVersion32 operatorv1.HAProxyVersion = "3.2"
	haproxyVersion34 operatorv1.HAProxyVersion = "3.4"

	defaultHAProxyVersion   = haproxyVersion32
	alternateHAProxyVersion = haproxyVersion28
)

var toleration = corev1.Toleration{
	Key:      "foo",
	Value:    "bar",
	Operator: corev1.TolerationOpExists,
	Effect:   corev1.TaintEffectNoExecute,
}

var otherToleration = corev1.Toleration{
	Key:      "xyz",
	Value:    "bar",
	Operator: corev1.TolerationOpExists,
	Effect:   corev1.TaintEffectNoExecute,
}

func checkDeploymentHasEnvSorted(t *testing.T, deployment *appsv1.Deployment) {
	t.Helper()

	env := deployment.Spec.Template.Spec.Containers[0].Env
	isSorted := sort.SliceIsSorted(env, func(i, j int) bool {
		return env[i].Name < env[j].Name
	})
	if !isSorted {
		t.Errorf("router Deployment environment variables are unsorted")
	}
}

func checkDeploymentHasContainer(t *testing.T, containers []corev1.Container, name string, expect bool) {
	t.Helper()

	for _, container := range containers {
		if container.Name == name {
			if expect {
				return
			}
			t.Errorf("router Deployment has unexpected %q container", name)
		}
	}
	if expect {
		t.Errorf("router Deployment has no %q container", name)
	}
}

func getNamedInitContainer(t *testing.T, deployment *appsv1.Deployment, name string) *corev1.Container {
	t.Helper()

	for i := range deployment.Spec.Template.Spec.InitContainers {
		container := &deployment.Spec.Template.Spec.InitContainers[i]
		if container.Name == name {
			return container
		}
	}

	require.FailNow(t, fmt.Sprintf("%s container not found", name))
	return nil
}

func checkContainerSecurityContexts(t *testing.T, deployment *appsv1.Deployment) {
	t.Helper()

	// Check the router container has readOnlyRootFilesystem.
	routerContainer := &deployment.Spec.Template.Spec.Containers[0]
	require.Equal(t, routerContainerName, routerContainer.Name, "expected first container to be %q", routerContainerName)
	require.NotNil(t, routerContainer.SecurityContext, "containers[%s].securityContext", routerContainerName)
	if readOnlyFS := routerContainer.SecurityContext.ReadOnlyRootFilesystem; readOnlyFS == nil || !*readOnlyFS {
		t.Errorf("%s container does not have securityContext.readOnlyRootFilesystem: true", routerContainerName)
	}

	// Check the init-router container has readOnlyRootFilesystem.
	initContainer := getNamedInitContainer(t, deployment, routerInitContainerName)
	require.NotNil(t, initContainer.SecurityContext, "initContainers[%s].securityContext", routerInitContainerName)
	if readOnlyFS := initContainer.SecurityContext.ReadOnlyRootFilesystem; readOnlyFS == nil || !*readOnlyFS {
		t.Errorf("%s container does not have securityContext.readOnlyRootFilesystem: true", routerInitContainerName)
	}

	// Check the haproxy container has allowPrivilegeEscalation and readOnlyRootFilesystem.
	haproxyContainer := getNamedInitContainer(t, deployment, routerHAProxyContainerName)
	require.NotNil(t, haproxyContainer.SecurityContext, "initContainers[%s].securityContext", routerHAProxyContainerName)
	if allowPrivEsc := haproxyContainer.SecurityContext.AllowPrivilegeEscalation; allowPrivEsc == nil || !*allowPrivEsc {
		t.Errorf("%s container does not have securityContext.allowPrivilegeEscalation: true", routerHAProxyContainerName)
	}
	if readOnlyFS := haproxyContainer.SecurityContext.ReadOnlyRootFilesystem; readOnlyFS == nil || !*readOnlyFS {
		t.Errorf("%s container does not have securityContext.readOnlyRootFilesystem: true", routerHAProxyContainerName)
	}
}

func checkHAProxyContainerSocketRef(t *testing.T, deployment *appsv1.Deployment) {
	t.Helper()
	container := getNamedInitContainer(t, deployment, routerHAProxyContainerName)

	require.Equal(t, container.Args, []string{"-W", "-db", "-S", routerHAProxyAdminSocket + ",mode,600", "-f", "/var/lib/haproxy/conf/haproxy.config"}, "containers[haproxy].Args")

	require.NotNil(t, container.StartupProbe, "containers[haproxy].startupProbe")
	require.NotNil(t, container.StartupProbe.Exec, "containers[haproxy].startupProbe.exec")
	require.Equal(t, container.StartupProbe.Exec.Command, []string{"/bin/sh", "-c", "echo show version | socat - " + routerHAProxyAdminSocket}, "containers[haproxy].startupProbe.exec.command")
}

func checkDeploymentHash(t *testing.T, deployment *appsv1.Deployment) {
	t.Helper()
	expectedHash := deploymentTemplateHash(deployment)
	actualHash, haveHashLabel := deployment.Spec.Template.Labels[controller.ControllerDeploymentHashLabel]
	if !haveHashLabel {
		t.Error("router Deployment is missing hash label")
	} else if actualHash != expectedHash {
		t.Errorf("router Deployment has wrong hash; expected: %s, got: %s", expectedHash, actualHash)
	}
}

func checkRollingUpdateParams(t *testing.T, deployment *appsv1.Deployment, maxUnavailable intstr.IntOrString, maxSurge intstr.IntOrString) {
	t.Helper()

	params := deployment.Spec.Strategy.RollingUpdate
	if params == nil {
		t.Error("router Deployment does not specify rolling update parameters")
		return
	}

	if params.MaxSurge == nil {
		t.Errorf("router Deployment does not specify MaxSurge: %#v", params)
	} else if *params.MaxSurge != maxSurge {
		t.Errorf("router Deployment has unexpected MaxSurge value; expected %#v, got %#v", maxSurge, params.MaxSurge)
	}

	if params.MaxUnavailable == nil {
		t.Errorf("router Deployment does not specify MaxUnavailable: %#v", params)
	} else if *params.MaxUnavailable != maxUnavailable {
		t.Errorf("router Deployment has unexpected MaxUnavailable value; expected %#v, got %#v", maxUnavailable, params.MaxUnavailable)
	}
}

// envData contains the name of an environment variable, whether it is expected to be present, and its expectedValue
type envData struct {
	name          string
	expectPresent bool
	expectedValue string
}

func checkDeploymentEnvironment(t *testing.T, deployment *appsv1.Deployment, expected []envData) error {
	t.Helper()

	var (
		errors      []error
		actualValue string
		foundValue  bool
	)

	for _, test := range expected {
		foundValue = false
		for _, envVar := range deployment.Spec.Template.Spec.Containers[0].Env {
			if envVar.Name == test.name {
				foundValue = true
				actualValue = envVar.Value
				break
			}
		}
		switch {
		case !test.expectPresent && foundValue:
			errors = append(errors, fmt.Errorf("router Deployment has unexpected %s setting: %q", test.name, actualValue))
		case test.expectPresent && !foundValue:
			errors = append(errors, fmt.Errorf("router Deployment is missing %v", test.name))
		case test.expectPresent && test.expectedValue != actualValue:
			errors = append(errors, fmt.Errorf("router Deployment has unexpected %s setting: expected %q, got %q", test.name, test.expectedValue, actualValue))
		}
	}
	return utilerrors.NewAggregate(errors)
}

func TestTuningOptions(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)

	// Set up tuning options
	ic.Spec.TuningOptions.ClientTimeout = &metav1.Duration{Duration: 45 * time.Second}
	ic.Spec.TuningOptions.ClientFinTimeout = &metav1.Duration{Duration: 3 * time.Second}
	ic.Spec.TuningOptions.ServerTimeout = &metav1.Duration{Duration: 60 * time.Second}
	ic.Spec.TuningOptions.ServerFinTimeout = &metav1.Duration{Duration: 4 * time.Second}
	ic.Spec.TuningOptions.TunnelTimeout = &metav1.Duration{Duration: 30 * time.Minute}
	ic.Spec.TuningOptions.ConnectTimeout = &metav1.Duration{Duration: 30 * time.Second}
	ic.Spec.TuningOptions.TLSInspectDelay = &metav1.Duration{Duration: 5 * time.Second}
	ic.Spec.TuningOptions.HealthCheckInterval = &metav1.Duration{Duration: 15 * time.Second}
	ic.Spec.TuningOptions.ReloadInterval = metav1.Duration{Duration: 30 * time.Second}
	ic.Spec.TuningOptions.HTTPKeepAliveTimeout = &metav1.Duration{Duration: 30 * time.Second}

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	// Verify tuning options
	tests := []envData{
		{"ROUTER_DEFAULT_CLIENT_TIMEOUT", true, "45s"},
		{"ROUTER_CLIENT_FIN_TIMEOUT", true, "3s"},
		{"ROUTER_DEFAULT_SERVER_TIMEOUT", true, "1m"},
		{"ROUTER_DEFAULT_SERVER_FIN_TIMEOUT", true, "4s"},
		{"ROUTER_DEFAULT_TUNNEL_TIMEOUT", true, "30m"},
		{"ROUTER_DEFAULT_CONNECT_TIMEOUT", true, "30s"},
		{"ROUTER_SLOWLORIS_HTTP_KEEPALIVE", true, "30s"},
		{"ROUTER_INSPECT_DELAY", true, "5s"},
		{RouterBackendCheckInterval, true, "15s"},
		{RouterReloadIntervalEnvName, true, "30s"},
	}

	if err := checkDeploymentEnvironment(t, deployment, tests); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)
}

func TestTuningOptionForAWSNLB(t *testing.T) {
	awsPlatform := configv1.AWSPlatformType
	gcpPlatform := configv1.GCPPlatformType
	awsCLB := &operatorv1.AWSLoadBalancerParameters{Type: operatorv1.AWSClassicLoadBalancer}
	awsNLB := &operatorv1.AWSLoadBalancerParameters{Type: operatorv1.AWSNetworkLoadBalancer}

	expectedDefaultNLBTimeout := fmt.Sprintf("%ds", awsNLBDefaultTunnelTimeoutSeconds-1)

	testCases := []struct {
		name                 string
		providerParamsType   configv1.PlatformType
		providerParamsAWS    *operatorv1.AWSLoadBalancerParameters
		lbService            *corev1.Service
		userTimeoutTunnel    *time.Duration
		expectedTimeoutValue string
	}{
		// missing param, being AWS or being NLB
		{
			name:                 "should skip timeout if missing ProviderParameters",
			providerParamsType:   "",
			providerParamsAWS:    nil,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using AWS as provider type and missing AWS parameters",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    nil,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using CLB on AWS parameters and missing provider type as AWS",
			providerParamsType:   "",
			providerParamsAWS:    awsCLB,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using NLB on AWS parameters and missing provider type as AWS",
			providerParamsType:   "",
			providerParamsAWS:    awsNLB,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using NLB on AWS parameters and another provider type",
			providerParamsType:   gcpPlatform,
			providerParamsAWS:    awsNLB,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using AWS as provider type and CLB on AWS parameters",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    awsCLB,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using CLB from Status, NLB from service annotation and another provider type",
			providerParamsType:   gcpPlatform,
			providerParamsAWS:    awsCLB, // LB service annotation should win and consider NLB, but skipping due to platform type
			lbService:            &corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AWSLBTypeAnnotation: AWSNLBAnnotation}}},
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},
		{
			name:                 "should skip timeout if using NLB from Status and CLB from service annotation",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    awsNLB, // LB service annotation should win, consider CLB, and skip timeout configuration
			lbService:            &corev1.Service{},
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: "",
		},

		// NLB, with and without user config
		{
			name:                 "should use default timeout if using NLB without user timeout",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    awsNLB,
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: expectedDefaultNLBTimeout,
		},
		{
			name:                 "should use custom timeout if using NLB and a lower user timeout",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    awsNLB,
			userTimeoutTunnel:    ptr.To(time.Minute),
			expectedTimeoutValue: "1m",
		},
		{
			name:                 "should use custom timeout if using NLB and a higher user timeout",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    awsNLB,
			userTimeoutTunnel:    ptr.To(time.Hour),
			expectedTimeoutValue: "1h",
		},
		{
			name:                 "should use default timeout if using CLB from Status and NLB from service annotation",
			providerParamsType:   awsPlatform,
			providerParamsAWS:    awsCLB, // LB service annotation should win and configure timeout
			lbService:            &corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AWSLBTypeAnnotation: AWSNLBAnnotation}}},
			userTimeoutTunnel:    nil,
			expectedTimeoutValue: expectedDefaultNLBTimeout,
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)
			ic.Status.EndpointPublishingStrategy = &operatorv1.EndpointPublishingStrategy{
				LoadBalancer: &operatorv1.LoadBalancerStrategy{
					ProviderParameters: &operatorv1.ProviderLoadBalancerParameters{
						Type: operatorv1.LoadBalancerProviderType(test.providerParamsType), // just for completeness, checking via infraConfig below
						AWS:  test.providerParamsAWS,
					},
				},
			}
			infraConfig.Status.PlatformStatus.Type = test.providerParamsType
			if test.userTimeoutTunnel != nil {
				ic.Spec.TuningOptions.TunnelTimeout = &metav1.Duration{Duration: *test.userTimeoutTunnel}
			}
			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, test.lbService, false, false, nil, clusterProxyConfig)
			if err != nil {
				t.Fatalf("invalid router Deployment: %v", err)
			}

			// Verify tuning options
			tests := []envData{
				{"ROUTER_DEFAULT_TUNNEL_TIMEOUT", test.expectedTimeoutValue != "", test.expectedTimeoutValue},
			}

			if err := checkDeploymentEnvironment(t, deployment, tests); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestConfigOverridesOptions(t *testing.T) {
	testCases := []struct {
		name           string
		configOverride string
		expectedEnv    []envData
		expectedError  string
	}{
		{
			name:           "all configurations missing",
			configOverride: ``,
			expectedEnv: []envData{
				// add all new config validations here
				{RouterEnableEndpointAddressValidation, false, ""},
				{RouterQAT, false, ""},
			},
		},
		{
			name:           "hostnameTargetReferencePolicy allowing",
			configOverride: `{"hostnameTargetReferencePolicy":"AllowAll"}`,
			expectedEnv: []envData{
				{RouterEnableEndpointAddressValidation, true, "false"},
			},
		},
		{
			name:           "hostnameTargetReferencePolicy denying",
			configOverride: `{"hostnameTargetReferencePolicy":"DenyAll"}`,
			expectedEnv: []envData{
				{RouterEnableEndpointAddressValidation, false, ""},
			},
		},
		{
			name:           "hostnameTargetReferencePolicy misconfigured",
			configOverride: `{"hostnameTargetReferencePolicy":"invalid"}`,
			expectedError:  `ingresscontroller "default" has invalid spec.unsupportedConfigOverrides.hostnameTargetReferencePolicy: invalid`,
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)

			ic.Spec.UnsupportedConfigOverrides = runtime.RawExtension{
				Raw: []byte(test.configOverride),
			}

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
			if test.expectedError != "" {
				require.EqualError(t, err, test.expectedError)
			} else {
				require.NoError(t, err)

				err = checkDeploymentEnvironment(t, deployment, test.expectedEnv)
				require.NoError(t, err)

				checkDeploymentHasEnvSorted(t, deployment)
			}

		})
	}

}

// TestClusterProxy tests that the cluster-wide proxy settings from proxies.config.openshift.io/cluster are included in the desired router deployment.
func TestClusterProxy(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	// Verify that with an empty cluster proxy config, none of the proxy variables are set.
	expectedEnv := []envData{
		{"HTTP_PROXY", false, ""},
		{"http_proxy", false, ""},
		{"HTTPS_PROXY", false, ""},
		{"https_proxy", false, ""},
		{"NO_PROXY", false, ""},
		{"no_proxy", false, ""},
	}

	if err := checkDeploymentEnvironment(t, deployment, expectedEnv); err != nil {
		t.Errorf("empty configv1.Proxy: %v", err)
	}

	// With values set in the cluster proxy config, verify that those values are set in the desired deployment.
	clusterProxyConfig.Status.HTTPProxy = "foo"
	clusterProxyConfig.Status.HTTPSProxy = "bar"
	clusterProxyConfig.Status.NoProxy = "baz"

	deployment, err = desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	expectedEnv = []envData{
		{"HTTP_PROXY", true, clusterProxyConfig.Status.HTTPProxy},
		{"http_proxy", true, clusterProxyConfig.Status.HTTPProxy},
		{"HTTPS_PROXY", true, clusterProxyConfig.Status.HTTPSProxy},
		{"https_proxy", true, clusterProxyConfig.Status.HTTPSProxy},
		{"NO_PROXY", true, clusterProxyConfig.Status.NoProxy},
		{"no_proxy", true, clusterProxyConfig.Status.NoProxy},
	}

	if err := checkDeploymentEnvironment(t, deployment, expectedEnv); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)
}

// return defaulted IngressController, Ingress config, Infrastructure config, APIServer config, Network config,
// and whether proxy is needed
func getRouterDeploymentComponents(t *testing.T) (*operatorv1.IngressController, *configv1.Ingress, *configv1.Infrastructure, *configv1.APIServer, *configv1.Network, bool, *configv1.Proxy) {
	t.Helper()

	var one int32 = 1
	var headerNameXFrame string = "X-Frame-Options"
	var headerNameXSS string = "X-XSS-Protection"

	ingressConfig := &configv1.Ingress{}
	ic := &operatorv1.IngressController{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
		Spec: operatorv1.IngressControllerSpec{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"foo": "bar",
				},
			},
			Replicas: &one,
			RouteSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"baz": "quux",
				},
			},
			HTTPHeaders: &operatorv1.IngressControllerHTTPHeaders{

				Actions: operatorv1.IngressControllerHTTPHeaderActions{
					Response: []operatorv1.IngressControllerHTTPHeader{
						{
							Name: headerNameXFrame,
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Set,
								Set: &operatorv1.IngressControllerSetHTTPHeader{
									Value: "DENY",
								},
							},
						},
						{
							Name: headerNameXSS,
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Set,
								Set: &operatorv1.IngressControllerSetHTTPHeader{
									Value: "1;mode=block",
								},
							},
						},
						{
							Name: "x-forwarded-client-cert",
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Set,
								Set: &operatorv1.IngressControllerSetHTTPHeader{
									Value: "%{+Q}[ssl_c_der,base64]",
								},
							},
						},
						{

							Name: headerNameXFrame,
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Delete,
							},
						},
						{

							Name: headerNameXSS,
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Delete,
							},
						},
					},

					Request: []operatorv1.IngressControllerHTTPHeader{
						{
							Name: "Accept",
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Set,
								Set: &operatorv1.IngressControllerSetHTTPHeader{
									Value: "text/plain, text/html",
								},
							},
						},
						{

							Name: "Accept-Encoding",
							Action: operatorv1.IngressControllerHTTPHeaderActionUnion{
								Type: operatorv1.Delete,
							},
						},
					},
				},
			},
		},
		Status: operatorv1.IngressControllerStatus{
			EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
				Type: operatorv1.PrivateStrategyType,
			},
		},
	}
	infraConfig := &configv1.Infrastructure{
		Status: configv1.InfrastructureStatus{
			PlatformStatus: &configv1.PlatformStatus{
				Type: configv1.AWSPlatformType,
			},
		},
	}
	apiConfig := &configv1.APIServer{
		Spec: configv1.APIServerSpec{
			TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						Ciphers: []string{
							"foo",
							"bar",
							"baz",
						},
						MinTLSVersion: configv1.VersionTLS11,
					},
				},
			},
		},
	}
	networkConfig := &configv1.Network{
		Status: configv1.NetworkStatus{
			ClusterNetwork: []configv1.ClusterNetworkEntry{
				{CIDR: "10.0.0.1/8"},
			},
		},
	}
	proxyNeeded, err := IsProxyProtocolNeeded(ic, infraConfig.Status.PlatformStatus, nil)
	if err != nil {
		t.Errorf("failed to determine infrastructure platform status for ingresscontroller %s/%s: %v", ic.Namespace, ic.Name, err)
	}

	clusterProxyConfig := &configv1.Proxy{}

	return ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig
}

func Test_desiredRouterDeployment(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	checkContainerSecurityContexts(t, deployment)
	checkHAProxyContainerSocketRef(t, deployment)
	checkDeploymentHash(t, deployment)

	if deployment.Spec.Replicas == nil {
		t.Error("router Deployment has nil replicas")
	} else if *deployment.Spec.Replicas != 1 {
		t.Errorf("expected replicas to be 1, got %d", *deployment.Spec.Replicas)
	}

	checkRollingUpdateParams(t, deployment, intstr.FromString("50%"), intstr.FromString("25%"))

	if len(deployment.Spec.Template.Spec.NodeSelector) == 0 {
		t.Error("router Deployment has no default node selector")
	}
	e2eToleration := corev1.Toleration{
		Key:      "kubernetes.io/e2e-evict-taint-key",
		Value:    "evictTaintVal",
		Operator: corev1.TolerationOpEqual,
		Effect:   corev1.TaintEffectNoExecute,
	}
	expectedTolerations := []corev1.Toleration{e2eToleration}
	if !reflect.DeepEqual(deployment.Spec.Template.Spec.Tolerations, expectedTolerations) {
		t.Errorf("router Deployment has unexpected tolerations, expected: %#v, got: %#v", expectedTolerations, deployment.Spec.Template.Spec.Tolerations)
	}
	tests := []envData{
		{"NAMESPACE_LABELS", true, "foo=bar"},
		{RouterReloadIntervalEnvName, true, "5s"},
		{"ROUTE_LABELS", true, "baz=quux"},
		{RouterBackendCheckInterval, false, ""},
		{RouterCompressionMIMETypes, false, ""},
		{RouterEnableCompression, false, ""},
		{RouterDontLogNull, false, ""},
		{RouterHAProxyThreadsEnvName, true, strconv.Itoa(RouterHAProxyThreadsDefaultValue)},
		{RouterHTTPIgnoreProbes, false, ""},
		{"ROUTER_BUF_SIZE", false, ""},
		{"ROUTER_CANONICAL_HOSTNAME", false, ""},
		{"ROUTER_CAPTURE_HTTP_COOKIE", false, ""},
		{"ROUTER_CAPTURE_HTTP_REQUEST_HEADERS", false, ""},
		{"ROUTER_CAPTURE_HTTP_RESPONSE_HEADERS", false, ""},
		{"ROUTER_CIPHERS", true, "foo:bar:baz"},
		{"ROUTER_CIPHERSUITES", false, ""},
		{"ROUTER_CLIENT_FIN_TIMEOUT", false, ""},
		{"ROUTER_DEFAULT_CLIENT_TIMEOUT", false, ""},
		{"ROUTER_DEFAULT_SERVER_FIN_TIMEOUT", false, ""},
		{"ROUTER_DEFAULT_SERVER_TIMEOUT", false, ""},
		{"ROUTER_DEFAULT_TUNNEL_TIMEOUT", false, ""},
		{"ROUTER_DEFAULT_CONNECT_TIMEOUT", false, ""},
		{"ROUTER_SLOWLORIS_HTTP_KEEPALIVE", false, ""},
		{"ROUTER_ERRORFILE_503", false, ""},
		{"ROUTER_ERRORFILE_404", false, ""},
		{"ROUTER_HAPROXY_CONFIG_MANAGER", false, ""},
		{"ROUTER_MAX_DYNAMIC_SERVERS", false, ""},
		{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", false, ""},
		{"ROUTER_H1_CASE_ADJUST", false, ""},
		{"ROUTER_INSPECT_DELAY", false, ""},
		{"ROUTER_IP_V4_V6_MODE", false, ""},
		{"ROUTER_LOAD_BALANCE_ALGORITHM", true, "random"},
		{"ROUTER_LOG_FACILITY", false, ""},
		{"ROUTER_LOG_LEVEL", false, ""},
		{"ROUTER_LOG_MAX_LENGTH", false, ""},
		{"ROUTER_MAX_CONNECTIONS", false, ""},
		{"ROUTER_MAX_REWRITE_SIZE", false, ""},
		{"ROUTER_SYSLOG_ADDRESS", false, ""},
		{"ROUTER_SYSLOG_FORMAT", false, ""},
		{"ROUTER_TCP_BALANCE_SCHEME", true, "source"},
		{"ROUTER_UNIQUE_ID_FORMAT", false, ""},
		{"ROUTER_UNIQUE_ID_HEADER_NAME", false, ""},
		{"ROUTER_USE_PROXY_PROTOCOL", false, ""},
		{"STATS_USERNAME_FILE", true, "/var/lib/haproxy/conf/metrics-auth/statsUsername"},
		{"STATS_PASSWORD_FILE", true, "/var/lib/haproxy/conf/metrics-auth/statsPassword"},
		{"SSL_MIN_VERSION", true, "TLSv1.1"},
		{WildcardRouteAdmissionPolicy, true, "false"},
		{"ROUTER_DOMAIN", false, ""},
		{"ROUTER_HTTP_RESPONSE_HEADERS", true, "X-Frame-Options:DENY:Set,X-XSS-Protection:1%3Bmode%3Dblock:Set,x-forwarded-client-cert:%25%7B%2BQ%7D%5Bssl_c_der%2Cbase64%5D:Set,X-Frame-Options:Delete,X-XSS-Protection:Delete"},
		{"ROUTER_HTTP_REQUEST_HEADERS", true, "Accept:text%2Fplain%2C+text%2Fhtml:Set,Accept-Encoding:Delete"},
	}
	if err := checkDeploymentEnvironment(t, deployment, tests); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)
}

// assertHasVolumes asserts that the given slice of volumes has all of the
// named volumes.
func assertHasVolumes(t *testing.T, volumes []corev1.Volume, expectedVolumeNames []string) {
	t.Helper()

	actualVolumeNames := []string{}
	for _, volume := range volumes {
		actualVolumeNames = append(actualVolumeNames, volume.Name)
	}
	assert.Equal(t, len(expectedVolumeNames), len(actualVolumeNames))
	for _, volume := range expectedVolumeNames {
		assert.Contains(t, actualVolumeNames, volume)
	}
}

// assertVolumeHasDefaultMode asserts that the given int32 pointer points to a
// value that is equal to the given int32 value.
func assertVolumeHasDefaultMode(t *testing.T, expected int32, actual *int32, volumeName string) {
	t.Helper()

	if assert.NotNil(t, actual, "router deployment volume %s does not specify defaultMode", volumeName) {
		assert.Equal(t, expected, *actual, "router deployment volume %s has unexpected defaultMode; expected: %O, got %O", volumeName, expected, *actual)
	}
}

func assertVolumeHasServiceAccount(t *testing.T, volume corev1.Volume) {
	t.Helper()

	if !assert.NotNil(t, volume.Projected) {
		return
	}

	assertVolumeHasDefaultMode(t, int32(0400), volume.Projected.DefaultMode, volume.Name)

	require.Len(t, volume.Projected.Sources, 3, "expected 3 projected sources")

	var hasToken, hasConfigMap, hasDownwardAPI bool
	for _, source := range volume.Projected.Sources {
		switch {
		case source.ServiceAccountToken != nil:
			assert.Equal(t, ptr.To(int64(3600)), source.ServiceAccountToken.ExpirationSeconds)
			assert.Equal(t, "token", source.ServiceAccountToken.Path)
			hasToken = true
		case source.ConfigMap != nil:
			assert.Equal(t, "kube-root-ca.crt", source.ConfigMap.Name)
			assert.Equal(t, []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}, source.ConfigMap.Items)
			hasConfigMap = true
		case source.DownwardAPI != nil:
			volumeFile := []corev1.DownwardAPIVolumeFile{{
				Path: "namespace",
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace"},
			}}
			assert.Equal(t, volumeFile, source.DownwardAPI.Items)
			hasDownwardAPI = true
		}
	}
	assert.True(t, hasToken, "missing ServiceAccountToken source")
	assert.True(t, hasConfigMap, "missing ConfigMap source")
	assert.True(t, hasDownwardAPI, "missing DownwardAPI source")
}

// checkProbes asserts that the given container specifies liveness, readiness,
// and startup probes, and that these probes have the expected parameters.  If
// useLocalhost is true, checkProbes asserts that the probe's HTTP action
// specifies host "localhost"; else, checkProbes asserts that the probe does not
// specify a host.
func checkProbes(t *testing.T, container *corev1.Container, useLocalhost bool) {
	t.Helper()

	checkHandler := func(probe *corev1.Probe) {
		switch {
		case probe.Exec != nil:
			if assert.Len(t, probe.Exec.Command, 3) {
				assert.Equal(t, "/bin/sh", probe.Exec.Command[0])
				assert.Equal(t, "-c", probe.Exec.Command[1])
				assert.Contains(t, probe.Exec.Command[2], "echo show version | socat - /var/lib/haproxy/run/")
			}
		case probe.HTTPGet != nil:
			assert.Equal(t, corev1.URIScheme("HTTP"), probe.HTTPGet.Scheme)
			if useLocalhost {
				assert.Equal(t, "localhost", probe.HTTPGet.Host)
			} else {
				assert.Empty(t, probe.HTTPGet.Host)
			}
		default:
			require.Fail(t, "container probe missing", "container %q does not configure neither exec nor httpGet probe", container.Name)
		}
	}

	assert.Equal(t, int32(3), container.LivenessProbe.FailureThreshold)
	assert.Equal(t, int32(10), container.LivenessProbe.PeriodSeconds)
	assert.Equal(t, int32(1), container.LivenessProbe.SuccessThreshold)
	assert.Equal(t, int32(1), container.LivenessProbe.TimeoutSeconds)
	checkHandler(container.LivenessProbe)
	assert.NotNil(t, container.LivenessProbe.TerminationGracePeriodSeconds, "expected liveness probe's termination grace period to be set")

	assert.Equal(t, int32(3), container.ReadinessProbe.FailureThreshold)
	assert.Equal(t, int32(10), container.ReadinessProbe.PeriodSeconds)
	assert.Equal(t, int32(1), container.ReadinessProbe.SuccessThreshold)
	assert.Equal(t, int32(1), container.ReadinessProbe.TimeoutSeconds)
	checkHandler(container.ReadinessProbe)

	assert.Equal(t, int32(120), container.StartupProbe.FailureThreshold)
	assert.Equal(t, int32(1), container.StartupProbe.PeriodSeconds)
	assert.Equal(t, int32(1), container.StartupProbe.SuccessThreshold)
	assert.Equal(t, int32(1), container.StartupProbe.TimeoutSeconds)
	checkHandler(container.StartupProbe)
}

func TestDesiredRouterDeploymentSpecTemplate(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	expectedVolumes := []string{
		"default-certificate",
		"metrics-certs",
		"stats-auth",
		"service-ca-bundle",
		routerServiceAccountVolumeName,
		routerHAProxyConfigVolume,
	}
	hasDesiredRouterDeploymentSpecTemplate(t, ic, deployment, expectedVolumes)
}

func TestDesiredRouterDeploymentSpecTemplateSidecar(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	require.Len(t, deployment.Spec.Template.Spec.InitContainers, 2, "len(initContainers)")
	require.Len(t, deployment.Spec.Template.Spec.Containers, 1, "len(containers)")

	checkDeploymentHasContainer(t, deployment.Spec.Template.Spec.InitContainers, routerHAProxyContainerName, true)
	checkDeploymentHasContainer(t, deployment.Spec.Template.Spec.InitContainers, routerInitContainerName, true)

	envvars := []envData{
		{name: "ROUTER_HAPROXY_ADMIN_UNIX_SOCKET", expectPresent: true, expectedValue: routerHAProxyAdminSocket},
	}
	if err := checkDeploymentEnvironment(t, deployment, envvars); err != nil {
		t.Error(err)
	}

	expectedVolumes := []string{
		"default-certificate",
		"metrics-certs",
		"stats-auth",
		"service-ca-bundle",
		routerServiceAccountVolumeName, // available in the pod but not mounted in the container
		routerHAProxyConfigVolume,
	}
	hasDesiredRouterDeploymentSpecTemplate(t, ic, deployment, expectedVolumes)

	haproxyContainer := getNamedInitContainer(t, deployment, routerHAProxyContainerName)

	// restartPolicy == Always configures an init container as a sidecar
	require.Equal(t, haproxyContainer.RestartPolicy, ptr.To(corev1.ContainerRestartPolicyAlways))

	kubeAPIAccessMounted := slices.ContainsFunc(haproxyContainer.VolumeMounts, func(mount corev1.VolumeMount) bool {
		return mount.Name == routerServiceAccountVolumeName
	})
	require.Falsef(t, kubeAPIAccessMounted, "haproxy sidecar is unexpectedly mounting volume %q", routerServiceAccountVolumeName)

	haproxyConfigMounted := slices.ContainsFunc(haproxyContainer.VolumeMounts, func(mount corev1.VolumeMount) bool {
		return mount.Name == routerHAProxyConfigVolume
	})
	require.Truef(t, haproxyConfigMounted, "haproxy sidecar is missing volume %q", routerHAProxyConfigVolume)
}

// hasDesiredRouterDeploymentSpecTemplate has common configuration for router deployments, with and without an HAProxy sidecar
func hasDesiredRouterDeploymentSpecTemplate(t *testing.T, ic *operatorv1.IngressController, deployment *appsv1.Deployment, expectedVolumes []string) {
	assertHasVolumes(t, deployment.Spec.Template.Spec.Volumes, expectedVolumes)

	expectedVolumeSecretPairs := map[string]string{
		"default-certificate": fmt.Sprintf("router-certs-%s", ic.Name),
		"metrics-certs":       fmt.Sprintf("router-metrics-certs-%s", ic.Name),
		"stats-auth":          fmt.Sprintf("router-stats-%s", ic.Name),
	}
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if secretName, ok := expectedVolumeSecretPairs[volume.Name]; ok {
			if volume.Secret.SecretName != secretName {
				t.Errorf("router Deployment expected volume %s to have secret %s, got %s", volume.Name, secretName, volume.Secret.SecretName)
			}
			assertVolumeHasDefaultMode(t, int32(0644), volume.Secret.DefaultMode, volume.Name)
			continue
		}
		switch volume.Name {
		case "service-ca-bundle":
			assertVolumeHasDefaultMode(t, int32(0644), volume.ConfigMap.DefaultMode, volume.Name)
		case routerServiceAccountVolumeName:
			assertVolumeHasServiceAccount(t, volume)
		case routerHAProxyConfigVolume:
		default:
			t.Errorf("router deployment has unexpected volume %s", volume.Name)
		}
	}

	if expected, got := 2, len(deployment.Spec.Template.Annotations); expected != got {
		t.Errorf("expected len(annotations)=%v, got %v", expected, got)
	}

	if val, ok := deployment.Spec.Template.Annotations[LivenessGracePeriodSecondsAnnotation]; ok {
		t.Errorf("expected annotation %[1]q not to be set, got %[1]s=%[2]s", LivenessGracePeriodSecondsAnnotation, val)
	}

	if val, ok := deployment.Spec.Template.Annotations[WorkloadPartitioningManagement]; !ok {
		t.Errorf("missing annotation %q", WorkloadPartitioningManagement)
	} else if expected := "{\"effect\": \"PreferredDuringScheduling\"}"; expected != val {
		t.Errorf("expected annotation %q to be %q, got %q", WorkloadPartitioningManagement, expected, val)
	}

	expected := "restricted"
	if ic.Status.EndpointPublishingStrategy.Type == operatorv1.HostNetworkStrategyType {
		expected = "hostnetwork"
	}
	if val, ok := deployment.Spec.Template.Annotations[securityv1.RequiredSCCAnnotation]; !ok {
		t.Errorf("missing annotation %q", securityv1.RequiredSCCAnnotation)
	} else if expected != val {
		t.Errorf("expected annotation %q to be %q, got %q", securityv1.RequiredSCCAnnotation, expected, val)
	}

	if deployment.Spec.Template.Spec.HostNetwork != false {
		t.Error("expected host network to be false")
	}

	if deployment.Spec.Template.Spec.DNSPolicy != corev1.DNSClusterFirst {
		t.Errorf("expected dnsPolicy to be %s, got %s", corev1.DNSClusterFirst, deployment.Spec.Template.Spec.DNSPolicy)
	}

	checkProbes(t, &deployment.Spec.Template.Spec.Containers[0], false)

	haproxyContainer := getNamedInitContainer(t, deployment, routerHAProxyContainerName)
	checkProbes(t, haproxyContainer, false)

	checkDeploymentHasContainer(t, deployment.Spec.Template.Spec.Containers, operatorv1.ContainerLoggingSidecarContainerName, false)

	checkDeploymentHasEnvSorted(t, deployment)
}

func TestDesiredRouterDeploymentSpecHAProxyVersion(t *testing.T) {
	var haproxyImages = map[operatorv1.HAProxyVersion]string{
		haproxyVersion28: "quay.io/openshift/haproxy:2.8",
		haproxyVersion32: "quay.io/openshift/haproxy:3.2",
	}

	testCases := map[string]struct {
		featureGateEnabled     bool
		haproxyImages          map[operatorv1.HAProxyVersion]string
		defaultVersionAnn      operatorv1.HAProxyVersion
		defaultVersionCmdline  operatorv1.HAProxyVersion
		desiredHAProxyVersion  operatorv1.HAProxyVersion
		expectedHAProxyVersion operatorv1.HAProxyVersion
		expectedHAProxyImage   string
		expectedError          string
	}{
		"should deploy default haproxy if unset": {
			expectedHAProxyVersion: defaultHAProxyVersion,
			featureGateEnabled:     true,
			haproxyImages:          haproxyImages,
			defaultVersionCmdline:  defaultHAProxyVersion,
			desiredHAProxyVersion:  "",
			expectedHAProxyImage:   haproxyImages[defaultHAProxyVersion],
		},
		"should override default version if using annotation": {
			expectedHAProxyVersion: haproxyVersion28,
			featureGateEnabled:     true,
			haproxyImages:          haproxyImages,
			defaultVersionAnn:      haproxyVersion28,
			defaultVersionCmdline:  haproxyVersion32,
			desiredHAProxyVersion:  "",
			expectedHAProxyImage:   haproxyImages[haproxyVersion28],
		},
		"should deploy default haproxy if unset and default is overridden": {
			expectedHAProxyVersion: haproxyVersion28,
			featureGateEnabled:     true,
			haproxyImages:          haproxyImages,
			defaultVersionCmdline:  haproxyVersion28,
			desiredHAProxyVersion:  "",
			expectedHAProxyImage:   haproxyImages[haproxyVersion28],
		},
		"should deploy router image if images map is not provided": {
			featureGateEnabled:    true,
			defaultVersionCmdline: haproxyVersion28,
			desiredHAProxyVersion: "",
			expectedHAProxyImage:  ingressControllerImage,
		},
		"should deploy haproxy 3.2": {
			expectedHAProxyVersion: haproxyVersion32,
			featureGateEnabled:     true,
			haproxyImages:          haproxyImages,
			defaultVersionCmdline:  defaultHAProxyVersion,
			desiredHAProxyVersion:  haproxyVersion32,
			expectedHAProxyImage:   haproxyImages[haproxyVersion32],
		},
		"should deploy haproxy 2.8": {
			expectedHAProxyVersion: haproxyVersion28,
			featureGateEnabled:     true,
			haproxyImages:          haproxyImages,
			defaultVersionCmdline:  defaultHAProxyVersion,
			desiredHAProxyVersion:  haproxyVersion28,
			expectedHAProxyImage:   haproxyImages[haproxyVersion28],
		},
		"should fail when requested haproxy image is missing": {
			featureGateEnabled:    true,
			haproxyImages:         map[operatorv1.HAProxyVersion]string{defaultHAProxyVersion: haproxyImages[defaultHAProxyVersion]},
			defaultVersionCmdline: defaultHAProxyVersion,
			desiredHAProxyVersion: alternateHAProxyVersion,
			expectedError:         fmt.Sprintf("haproxy image for version %q is not available for ingresscontroller %q; ensure the operator is configured with --haproxy-image for this version", alternateHAProxyVersion, "default"),
		},
		"should fail when default haproxy image is missing": {
			featureGateEnabled:    true,
			haproxyImages:         map[operatorv1.HAProxyVersion]string{alternateHAProxyVersion: haproxyImages[alternateHAProxyVersion]},
			defaultVersionCmdline: defaultHAProxyVersion,
			expectedError:         fmt.Sprintf("haproxy images map is missing the default version '%s': %v", defaultHAProxyVersion, map[operatorv1.HAProxyVersion]string{alternateHAProxyVersion: haproxyImages[alternateHAProxyVersion]}),
		},
		"should ignore requested haproxy version if feature gate is disabled": {
			featureGateEnabled:    false,
			haproxyImages:         haproxyImages,
			defaultVersionCmdline: defaultHAProxyVersion,
			desiredHAProxyVersion: alternateHAProxyVersion,
			expectedHAProxyImage:  ingressControllerImage,
		},
		"should fail on invalid haproxy version": {
			featureGateEnabled:    true,
			haproxyImages:         haproxyImages,
			defaultVersionCmdline: defaultHAProxyVersion,
			desiredHAProxyVersion: "zz",
			expectedError:         `haproxy image for version "zz" is not available for ingresscontroller "default"; ensure the operator is configured with --haproxy-image for this version`,
		},
		"should ignore configuration if feature gate is disabled": {
			featureGateEnabled:    false,
			haproxyImages:         haproxyImages,
			defaultVersionCmdline: defaultHAProxyVersion,
			desiredHAProxyVersion: "zz",
			expectedHAProxyImage:  ingressControllerImage,
		},
	}

	for name, test := range testCases {
		t.Run(name, func(t *testing.T) {
			ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
			ic.Spec.HAProxyVersion = test.desiredHAProxyVersion

			if test.defaultVersionAnn != "" {
				if ingressConfig.Annotations == nil {
					ingressConfig.Annotations = make(map[string]string)
				}
				ingressConfig.Annotations[defaultHAProxyVersionAnnotation] = string(test.defaultVersionAnn)
			}

			deploymentConfig := &Config{
				IngressControllerImage:     ingressControllerImage,
				HAProxyImages:              test.haproxyImages,
				DefaultHAProxyVersion:      test.defaultVersionCmdline,
				FeatureMultiHAProxyEnabled: test.featureGateEnabled,
			}

			deployment, err := desiredRouterDeployment(ic, deploymentConfig, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
			if test.expectedError == "" {
				require.NoError(t, err, "invalid router Deployment")
				effectiveVersion, image, err := getEffectiveHAProxyVersionAndImage(ic, deploymentConfig, ingressConfig)
				require.NoError(t, err)
				require.Equal(t, test.expectedHAProxyVersion, effectiveVersion)
				require.Equal(t, test.expectedHAProxyImage, image)
				initContainers := deployment.Spec.Template.Spec.InitContainers
				require.Len(t, initContainers, 2, "len(initContainers)")
				require.Equal(t, test.expectedHAProxyImage, initContainers[1].Image)
			} else {
				require.EqualError(t, err, test.expectedError)
			}
		})
	}
}

func TestDesiredRouterDeploymentResources(t *testing.T) {
	var (
		cpu500m     = resource.MustParse("500m")
		cpu1        = resource.MustParse("1")
		memory512Mi = resource.MustParse("512Mi")
		storage1Gi  = resource.MustParse("1Gi")
	)

	defaultRouterResources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("25m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
	defaultHAProxyResources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}

	testCases := map[string]struct {
		resources       operatorv1.IngressControllerResources
		expectedRouter  corev1.ResourceRequirements
		expectedHAProxy corev1.ResourceRequirements
	}{
		"defaults when unset": {
			expectedRouter:  defaultRouterResources,
			expectedHAProxy: defaultHAProxyResources,
		},
		"defaults when lists are empty": {
			resources: operatorv1.IngressControllerResources{
				Router:  []operatorv1.IngressControllerContainerResource{},
				HAProxy: []operatorv1.IngressControllerContainerResource{},
			},
			expectedRouter:  defaultRouterResources,
			expectedHAProxy: defaultHAProxyResources,
		},
		"router request only keeps default memory request": {
			resources: operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{
					{Name: "cpu", Request: &cpu500m},
				},
			},
			expectedRouter: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    cpu500m,
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
			},
			expectedHAProxy: defaultHAProxyResources,
		},
		"haproxy limit only becomes both limit and request": {
			resources: operatorv1.IngressControllerResources{
				HAProxy: []operatorv1.IngressControllerContainerResource{
					{Name: "memory", Limit: &memory512Mi},
				},
			},
			expectedRouter: defaultRouterResources,
			expectedHAProxy: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: memory512Mi,
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: memory512Mi,
				},
			},
		},
		"request and limit": {
			resources: operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{
					{Name: "cpu", Request: &cpu500m, Limit: &cpu1},
				},
			},
			expectedRouter: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    cpu500m,
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: cpu1,
				},
			},
			expectedHAProxy: defaultHAProxyResources,
		},
		"extra resource keeps cpu and memory defaults": {
			resources: operatorv1.IngressControllerResources{
				HAProxy: []operatorv1.IngressControllerContainerResource{
					{Name: "ephemeral-storage", Request: &storage1Gi, Limit: &storage1Gi},
				},
			},
			expectedRouter: defaultRouterResources,
			expectedHAProxy: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("100m"),
					corev1.ResourceMemory:           resource.MustParse("256Mi"),
					corev1.ResourceEphemeralStorage: storage1Gi,
				},
				Limits: corev1.ResourceList{
					corev1.ResourceEphemeralStorage: storage1Gi,
				},
			},
		},
	}

	defaultHash := func() string {
		ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
		deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
		require.NoError(t, err)
		return deploymentHash(deployment)
	}()

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
			ic.Spec.Resources = tc.resources

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
			require.NoError(t, err)

			containers := deployment.Spec.Template.Spec.Containers
			require.Len(t, containers, 1)
			require.Equal(t, tc.expectedRouter, containers[0].Resources, "router container resources")

			initContainers := deployment.Spec.Template.Spec.InitContainers
			require.Len(t, initContainers, 2)
			require.Equal(t, tc.expectedHAProxy, initContainers[1].Resources, "haproxy container resources")

			expectedHashChanged := len(tc.resources.Router) != 0 || len(tc.resources.HAProxy) != 0
			require.Equal(t, expectedHashChanged, deploymentHash(deployment) != defaultHash, "deployment hash changed")
		})
	}
}

// deploymentHashForResources returns the deployment and template hashes of a
// router deployment with the given spec.resources overrides applied.
func deploymentHashForResources(t *testing.T, resources operatorv1.IngressControllerResources) (string, string) {
	t.Helper()

	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
	ic.Spec.Resources = resources
	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	require.NoError(t, err)
	return deploymentHash(deployment), deploymentTemplateHash(deployment)
}

func TestDeploymentHashCanonicalResources(t *testing.T) {
	t.Run("cpu 500m and 0.5 hash the same", func(t *testing.T) {
		routerCPU := func(q resource.Quantity) operatorv1.IngressControllerResources {
			return operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{{Name: "cpu", Request: &q}},
			}
		}
		hash500m, template500m := deploymentHashForResources(t, routerCPU(resource.MustParse("500m")))
		hashHalf, templateHalf := deploymentHashForResources(t, routerCPU(resource.MustParse("0.5")))
		require.Equal(t, hash500m, hashHalf, "500m vs 0.5 should hash the same")
		require.Equal(t, template500m, templateHalf)

		hash600m, _ := deploymentHashForResources(t, routerCPU(resource.MustParse("600m")))
		require.NotEqual(t, hash500m, hash600m, "different quantity should change hash")
	})

	t.Run("memory 512Mi and 0.5Gi hash the same", func(t *testing.T) {
		haproxyMemory := func(q resource.Quantity) operatorv1.IngressControllerResources {
			return operatorv1.IngressControllerResources{
				HAProxy: []operatorv1.IngressControllerContainerResource{{Name: "memory", Limit: &q}},
			}
		}
		hash512Mi, template512Mi := deploymentHashForResources(t, haproxyMemory(resource.MustParse("512Mi")))
		hashHalfGi, templateHalfGi := deploymentHashForResources(t, haproxyMemory(resource.MustParse("0.5Gi")))
		require.Equal(t, hash512Mi, hashHalfGi)
		require.Equal(t, template512Mi, templateHalfGi)
	})

	t.Run("memory 64Mi and 67108864 hash the same", func(t *testing.T) {
		routerMemory := func(q resource.Quantity) operatorv1.IngressControllerResources {
			return operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{{Name: "memory", Request: &q}},
			}
		}
		hash64Mi, template64Mi := deploymentHashForResources(t, routerMemory(resource.MustParse("64Mi")))
		hashDecimal, templateDecimal := deploymentHashForResources(t, routerMemory(resource.MustParse("67108864")))
		require.Equal(t, hash64Mi, hashDecimal, "64Mi vs 67108864 should hash the same")
		require.Equal(t, template64Mi, templateDecimal)
	})

	t.Run("cpu 0.5m and 1m hash the same", func(t *testing.T) {
		// The API server re-serializes 0.5m as 1m: consumers derive
		// milli-values, which round sub-milli quantities up.
		routerCPU := func(q resource.Quantity) operatorv1.IngressControllerResources {
			return operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{{Name: "cpu", Request: &q}},
			}
		}
		hashHalfMilli, templateHalfMilli := deploymentHashForResources(t, routerCPU(resource.MustParse("0.5m")))
		hash1m, template1m := deploymentHashForResources(t, routerCPU(resource.MustParse("1m")))
		require.Equal(t, hashHalfMilli, hash1m, "0.5m vs 1m should hash the same")
		require.Equal(t, templateHalfMilli, template1m)
	})
}

// TestDesiredRouterDeploymentCombinedRequests verifies that the summed
// requests of the router pod's containers are rejected when they exceed the
// maximum quantity consumers can represent: the scheduler adds the
// restartable haproxy sidecar's requests to the router container's, and a sum
// that wraps around negative skips the corresponding fit check.
func TestDesiredRouterDeploymentCombinedRequests(t *testing.T) {
	request := func(value string) *resource.Quantity {
		q := resource.MustParse(value)
		return &q
	}
	testCases := []struct {
		name          string
		resources     operatorv1.IngressControllerResources
		expectedError string
	}{
		{
			name: "router cpu that sums with the haproxy default to the maximum",
			resources: operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{{Name: "cpu", Request: request("9223372036854775707m")}},
			},
		},
		{
			name: "router cpu at the maximum overflows when the haproxy default is added",
			resources: operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{{Name: "cpu", Request: request("9223372036854775807m")}},
			},
			expectedError: `ingresscontroller "default" has invalid resource requests: the combined cpu request of the pod's containers exceeds the maximum supported quantity "9223372036854775807m"`,
		},
		{
			name: "router memory at the maximum overflows when the haproxy default is added",
			resources: operatorv1.IngressControllerResources{
				Router: []operatorv1.IngressControllerContainerResource{{Name: "memory", Request: request("9223372036854775807")}},
			},
			expectedError: `ingresscontroller "default" has invalid resource requests: the combined memory request of the pod's containers exceeds the maximum supported quantity "9223372036854775807"`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
			ic.Spec.Resources = tc.resources
			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
			if tc.expectedError != "" {
				require.EqualError(t, err, tc.expectedError)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, deployment)
		})
	}
}

func TestDesiredRouterDeploymentSpecAndNetwork(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	ic.Spec.Logging = &operatorv1.IngressControllerLogging{
		Access: &operatorv1.AccessLogging{
			Destination: operatorv1.LoggingDestination{
				Type:      operatorv1.ContainerLoggingDestinationType,
				Container: &operatorv1.ContainerLoggingDestinationParameters{},
			},
			HttpLogFormat: "%ci:%cp [%t] %ft %b/%s %B %bq %HM %HU %HV",
			HTTPCaptureCookies: []operatorv1.IngressControllerCaptureHTTPCookie{{
				IngressControllerCaptureHTTPCookieUnion: operatorv1.IngressControllerCaptureHTTPCookieUnion{
					MatchType:  "Prefix",
					NamePrefix: "foo",
				},
			}},
			LogEmptyRequests: "Ignore",
		},
	}
	ic.Spec.HTTPHeaders = &operatorv1.IngressControllerHTTPHeaders{
		UniqueId: operatorv1.IngressControllerHTTPUniqueIdHeaderPolicy{
			Name: "unique-id",
		},
		HeaderNameCaseAdjustments: []operatorv1.IngressControllerHTTPHeaderNameCaseAdjustment{
			"Host",
			"Cache-Control",
		},
	}
	ic.Spec.TuningOptions = operatorv1.IngressControllerTuningOptions{
		HeaderBufferBytes:           16384,
		HeaderBufferMaxRewriteBytes: 4096,
		ThreadCount:                 RouterHAProxyThreadsDefaultValue * 2,
		MaxConnections:              -1,
	}
	ic.Spec.HTTPEmptyRequestsPolicy = "Ignore"

	ic.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{
			TLSProfileSpec: configv1.TLSProfileSpec{
				Ciphers: []string{
					"quux",
					"TLS_AES_256_GCM_SHA384",
					"TLS_CHACHA20_POLY1305_SHA256",
				},
				Groups: []configv1.TLSGroup{
					configv1.TLSGroupX25519,
					configv1.TLSGroupSecP256r1,
					configv1.TLSGroupSecP521r1,
					configv1.TLSGroupSecP384r1,
				},
				MinTLSVersion: configv1.VersionTLS12,
			},
		},
	}
	networkConfig.Status.ClusterNetwork = []configv1.ClusterNetworkEntry{
		{CIDR: "10.0.0.1/8"},
		{CIDR: "2620:0:2d0:200::7/32"},
	}
	var expectedReplicas int32 = 8
	ic.Spec.Replicas = &expectedReplicas
	ic.Spec.UnsupportedConfigOverrides = runtime.RawExtension{
		Raw: []byte(`{"loadBalancingAlgorithm":"leastconn","dynamicConfigManager":"false"}`),
	}
	ic.Spec.HttpErrorCodePages = configv1.ConfigMapNameReference{
		Name: "my-custom-error-code-pages",
	}
	ic.Spec.HTTPCompression.MimeTypes = []operatorv1.CompressionMIMEType{"text/html", "application/*"}
	ic.Status.Domain = "example.com"
	ic.Status.EndpointPublishingStrategy.Type = operatorv1.LoadBalancerServiceStrategyType

	proxyNeeded, err := IsProxyProtocolNeeded(ic, infraConfig.Status.PlatformStatus, nil)
	if err != nil {
		t.Errorf("failed to determine infrastructure platform status for ingresscontroller %s/%s: %v", ic.Namespace, ic.Name, err)
	}
	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	checkDeploymentHash(t, deployment)
	checkRollingUpdateParams(t, deployment, intstr.FromString("25%"), intstr.FromString("25%"))

	if deployment.Spec.Template.Spec.HostNetwork != false {
		t.Error("expected host network to be false")
	}
	if deployment.Spec.Template.Spec.DNSPolicy != corev1.DNSClusterFirst {
		t.Errorf("expected dnsPolicy to be %s, got %s", corev1.DNSClusterFirst, deployment.Spec.Template.Spec.DNSPolicy)
	}

	checkProbes(t, &deployment.Spec.Template.Spec.Containers[0], false)

	haproxyContainer := getNamedInitContainer(t, deployment, routerHAProxyContainerName)
	checkProbes(t, haproxyContainer, false)

	expectedVolumes := []string{
		"default-certificate",
		"metrics-certs",
		"stats-auth",
		"service-ca-bundle",
		"error-pages",
		"rsyslog-config",
		"rsyslog-socket",
		routerServiceAccountVolumeName,
		routerHAProxyConfigVolume,
	}
	assertHasVolumes(t, deployment.Spec.Template.Spec.Volumes, expectedVolumes)
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		switch volume.Name {
		case "default-certificate", "metrics-certs", "stats-auth":
			assertVolumeHasDefaultMode(t, int32(0644), volume.Secret.DefaultMode, volume.Name)
		case "error-pages", "rsyslog-config", "service-ca-bundle":
			assertVolumeHasDefaultMode(t, int32(0644), volume.ConfigMap.DefaultMode, volume.Name)
		case routerServiceAccountVolumeName:
			assertVolumeHasServiceAccount(t, volume)
		case routerHAProxyConfigVolume:
		case "rsyslog-socket":
		default:
			t.Errorf("router deployment has unexpected volume %s", volume.Name)
		}
	}

	checkDeploymentHasContainer(t, deployment.Spec.Template.Spec.Containers, operatorv1.ContainerLoggingSidecarContainerName, true)
	tests := []envData{
		{"ROUTER_HAPROXY_CONFIG_MANAGER", false, ""},
		{"ROUTER_LOAD_BALANCE_ALGORITHM", true, "leastconn"},
		{"ROUTER_MAX_DYNAMIC_SERVERS", false, ""},
		{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", false, ""},
		{"ROUTER_TCP_BALANCE_SCHEME", true, "source"},
		{"ROUTER_MAX_CONNECTIONS", true, "auto"},
		{RouterReloadIntervalEnvName, true, "5s"},
		{"ROUTER_USE_PROXY_PROTOCOL", true, "true"},
		{"ROUTER_UNIQUE_ID_HEADER_NAME", true, "unique-id"},
		{"ROUTER_UNIQUE_ID_FORMAT", true, `"%{+X}o %ci:%cp_%fi:%fp_%Ts_%rt:%pid"`},
		{"ROUTER_H1_CASE_ADJUST", true, "Host,Cache-Control"},
		{"ROUTER_CANONICAL_HOSTNAME", true, "router-" + ic.Name + "." + ic.Status.Domain},
		{"ROUTER_LOG_FACILITY", false, ""},
		{"ROUTER_LOG_MAX_LENGTH", false, ""},
		{"ROUTER_LOG_LEVEL", true, "info"},
		{"ROUTER_SYSLOG_ADDRESS", true, "/var/lib/rsyslog/rsyslog.sock"},
		{"ROUTER_SYSLOG_FORMAT", true, `"%ci:%cp [%t] %ft %b/%s %B %bq %HM %HU %HV"`},
		{"ROUTER_CAPTURE_HTTP_COOKIE", true, "foo:256"},
		{RouterDontLogNull, true, "true"},
		{"ROUTER_BUF_SIZE", true, "16384"},
		{"ROUTER_MAX_REWRITE_SIZE", true, "4096"},
		{RouterHAProxyThreadsEnvName, true, strconv.Itoa(RouterHAProxyThreadsDefaultValue * 2)},
		{"ROUTER_SET_FORWARDED_HEADERS", true, "append"},
		{RouterHTTPIgnoreProbes, true, "true"},
		{"ROUTER_CIPHERS", true, "quux"},
		{"ROUTER_CIPHERSUITES", true, "TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256"},
		{"ROUTER_CURVES", true, "X25519:secp256r1:secp521r1:secp384r1"},
		{"SSL_MIN_VERSION", true, "TLSv1.2"},
		{"ROUTER_IP_V4_V6_MODE", true, "v4v6"},
		{RouterEnableCompression, true, "true"},
		{RouterCompressionMIMETypes, true, "text/html application/*"},
		{"ROUTER_DOMAIN", true, ic.Status.Domain},
	}
	if err := checkDeploymentEnvironment(t, deployment, tests); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)

	// Any value for loadBalancingAlgorithm other than "leastconn" should be
	// ignored.
	ic.Spec.UnsupportedConfigOverrides = runtime.RawExtension{
		Raw: []byte(`{"loadBalancingAlgorithm":"source","dynamicConfigManager":"true"}`),
	}
	ic.Spec.TuningOptions.MaxConnections = 40000
	ic.Status.EndpointPublishingStrategy.LoadBalancer = &operatorv1.LoadBalancerStrategy{
		Scope: operatorv1.ExternalLoadBalancer,
		ProviderParameters: &operatorv1.ProviderLoadBalancerParameters{
			Type: operatorv1.AWSLoadBalancerProvider,
			AWS: &operatorv1.AWSLoadBalancerParameters{
				Type: operatorv1.AWSNetworkLoadBalancer,
			},
		},
	}
	proxyNeeded, err = IsProxyProtocolNeeded(ic, infraConfig.Status.PlatformStatus, nil)
	if err != nil {
		t.Errorf("failed to determine infrastructure platform status for ingresscontroller %s/%s: %v", ic.Namespace, ic.Name, err)
	}
	deployment, err = desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}
	checkDeploymentHash(t, deployment)
	checkRollingUpdateParams(t, deployment, intstr.FromString("25%"), intstr.FromString("25%"))
	if deployment.Spec.Template.Spec.HostNetwork != false {
		t.Error("expected host network to be false")
	}

	checkProbes(t, &deployment.Spec.Template.Spec.Containers[0], false)

	tests = []envData{
		{"ROUTER_HAPROXY_CONFIG_MANAGER", true, "true"},
		{"ROUTER_LOAD_BALANCE_ALGORITHM", true, "random"},
		{"ROUTER_MAX_DYNAMIC_SERVERS", true, "1"},
		{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", true, "0"},
		{"ROUTER_TCP_BALANCE_SCHEME", true, "source"},
		{"ROUTER_MAX_CONNECTIONS", true, "40000"},
		{RouterReloadIntervalEnvName, true, "5s"},
		{"ROUTER_USE_PROXY_PROTOCOL", false, ""},
	}
	if err := checkDeploymentEnvironment(t, deployment, tests); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)
}

func TestDesiredRouterDeploymentVariety(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	secretName := fmt.Sprintf("secret-%v", time.Now().UnixNano())
	ic.Spec.DefaultCertificate = &corev1.LocalObjectReference{
		Name: secretName,
	}
	ic.Spec.Logging = &operatorv1.IngressControllerLogging{
		Access: &operatorv1.AccessLogging{
			Destination: operatorv1.LoggingDestination{
				Type: operatorv1.SyslogLoggingDestinationType,
				Syslog: &operatorv1.SyslogLoggingDestinationParameters{
					Address:   "1.2.3.4",
					Port:      uint32(12345),
					Facility:  "local2",
					MaxLength: uint32(4096),
				},
			},
			HTTPCaptureHeaders: operatorv1.IngressControllerCaptureHTTPHeaders{
				Request: []operatorv1.IngressControllerCaptureHTTPHeader{
					{Name: "Host", MaxLength: 15},
					{Name: "Referer", MaxLength: 15},
				},
				Response: []operatorv1.IngressControllerCaptureHTTPHeader{
					{Name: "Content-length", MaxLength: 9},
					{Name: "Location", MaxLength: 15},
				},
			},
			HTTPCaptureCookies: []operatorv1.IngressControllerCaptureHTTPCookie{{
				IngressControllerCaptureHTTPCookieUnion: operatorv1.IngressControllerCaptureHTTPCookieUnion{
					MatchType: "Exact",
					Name:      "foo",
				},
				MaxLength: 15,
			}},
		},
	}
	ic.Spec.HTTPHeaders = &operatorv1.IngressControllerHTTPHeaders{
		ForwardedHeaderPolicy: operatorv1.NeverHTTPHeaderPolicy,
		UniqueId: operatorv1.IngressControllerHTTPUniqueIdHeaderPolicy{
			Name:   "unique-id",
			Format: "foo",
		},
	}
	ic.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{
			TLSProfileSpec: configv1.TLSProfileSpec{
				Ciphers: []string{
					"quux",
					"TLS_AES_256_GCM_SHA384",
					"TLS_CHACHA20_POLY1305_SHA256",
				},
				MinTLSVersion: configv1.VersionTLS13,
			},
		},
	}
	ic.Spec.NodePlacement = &operatorv1.NodePlacement{
		NodeSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"xyzzy": "quux",
			},
		},
		Tolerations: []corev1.Toleration{toleration},
	}
	expectedReplicas := int32(3)
	ic.Spec.Replicas = &expectedReplicas
	ic.Status.EndpointPublishingStrategy.Type = operatorv1.HostNetworkStrategyType
	ic.Status.EndpointPublishingStrategy.HostNetwork = &operatorv1.HostNetworkStrategy{
		Protocol:  operatorv1.TCPProtocol,
		HTTPPort:  8080,
		HTTPSPort: 8443,
		StatsPort: 9146,
	}
	networkConfig.Status.ClusterNetwork = []configv1.ClusterNetworkEntry{
		{CIDR: "2620:0:2d0:200::7/32"},
	}
	proxyNeeded, err := IsProxyProtocolNeeded(ic, infraConfig.Status.PlatformStatus, nil)
	if err != nil {
		t.Errorf("failed to determine infrastructure platform status for ingresscontroller %s/%s: %v", ic.Namespace, ic.Name, err)
	}
	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}
	checkDeploymentHash(t, deployment)
	if len(deployment.Spec.Template.Spec.NodeSelector) != 1 ||
		deployment.Spec.Template.Spec.NodeSelector["xyzzy"] != "quux" {
		t.Errorf("router Deployment has unexpected node selector: %#v",
			deployment.Spec.Template.Spec.NodeSelector)
	}
	if len(deployment.Spec.Template.Spec.Tolerations) != 1 ||
		!reflect.DeepEqual(ic.Spec.NodePlacement.Tolerations, deployment.Spec.Template.Spec.Tolerations) {
		t.Errorf("router Deployment has unexpected tolerations, expected: %#v,  got: %#v",
			ic.Spec.NodePlacement.Tolerations, deployment.Spec.Template.Spec.Tolerations)
	}
	if deployment.Spec.Replicas == nil {
		t.Error("router Deployment has nil replicas")
	} else if *deployment.Spec.Replicas != expectedReplicas {
		t.Errorf("expected replicas to be %d, got %d", expectedReplicas, *deployment.Spec.Replicas)
	}
	checkRollingUpdateParams(t, deployment, intstr.FromString("25%"), intstr.FromInt(0))
	if e, a := ingressControllerImage, deployment.Spec.Template.Spec.Containers[0].Image; e != a {
		t.Errorf("expected router Deployment image %q, got %q", e, a)
	}

	if deployment.Spec.Template.Spec.HostNetwork != true {
		t.Error("expected host network to be true")
	}

	if deployment.Spec.Template.Spec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Errorf("expected dnsPolicy to be %s, got %s", corev1.DNSClusterFirstWithHostNet, deployment.Spec.Template.Spec.DNSPolicy)
	}

	checkProbes(t, &deployment.Spec.Template.Spec.Containers[0], true)

	haproxyContainer := getNamedInitContainer(t, deployment, routerHAProxyContainerName)
	checkProbes(t, haproxyContainer, false)

	expectedVolumeSecretPairs := map[string]string{
		"default-certificate": secretName,
		"metrics-certs":       fmt.Sprintf("router-metrics-certs-%s", ic.Name),
		"stats-auth":          fmt.Sprintf("router-stats-%s", ic.Name),
	}
	expectedVolumes := []string{
		"default-certificate",
		"metrics-certs",
		"stats-auth",
		"service-ca-bundle",
		routerServiceAccountVolumeName,
		routerHAProxyConfigVolume,
	}
	assertHasVolumes(t, deployment.Spec.Template.Spec.Volumes, expectedVolumes)
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if secretName, ok := expectedVolumeSecretPairs[volume.Name]; ok {
			if volume.Secret.SecretName != secretName {
				t.Errorf("router Deployment expected volume %s to have secret %s, got %s", volume.Name, secretName, volume.Secret.SecretName)
			}
			assertVolumeHasDefaultMode(t, int32(0644), volume.Secret.DefaultMode, volume.Name)
			continue
		}
		switch volume.Name {
		case "service-ca-bundle":
			assertVolumeHasDefaultMode(t, int32(0644), volume.ConfigMap.DefaultMode, volume.Name)
		case routerServiceAccountVolumeName:
			assertVolumeHasServiceAccount(t, volume)
		case routerHAProxyConfigVolume:
		default:
			t.Errorf("router deployment has unexpected volume %s", volume.Name)
		}
	}

	checkDeploymentHasContainer(t, deployment.Spec.Template.Spec.Containers, operatorv1.ContainerLoggingSidecarContainerName, false)
	tests := []envData{
		{"ROUTER_LOG_FACILITY", true, "local2"},
		{"ROUTER_LOG_MAX_LENGTH", true, "4096"},
		{"ROUTER_LOG_LEVEL", true, "info"},
		{"ROUTER_SYSLOG_ADDRESS", true, "1.2.3.4:12345"},
		{"ROUTER_SYSLOG_FORMAT", false, ""},
		{"ROUTER_CAPTURE_HTTP_REQUEST_HEADERS", true, "Host:15,Referer:15"},
		{"ROUTER_CAPTURE_HTTP_RESPONSE_HEADERS", true, "Content-length:9,Location:15"},
		{"ROUTER_CAPTURE_HTTP_COOKIE", true, "foo=:15"},

		{"ROUTER_SET_FORWARDED_HEADERS", true, "never"},

		{"ROUTER_CIPHERS", true, "quux"},
		{"ROUTER_CIPHERSUITES", true, "TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256"},

		{"SSL_MIN_VERSION", true, "TLSv1.3"},

		{"ROUTER_IP_V4_V6_MODE", true, "v6"},
		{RouterDisableHTTP2EnvName, true, "true"},

		{"ROUTER_UNIQUE_ID_HEADER_NAME", true, "unique-id"},
		{"ROUTER_UNIQUE_ID_FORMAT", true, `"foo"`},

		{"ROUTER_H1_CASE_ADJUST", false, ""},
		{RouterHardStopAfterEnvName, false, ""},
		{"STATS_PORT", true, "9146"},
		{"ROUTER_SERVICE_HTTP_PORT", true, "8080"},
		{"ROUTER_SERVICE_HTTPS_PORT", true, "8443"},
	}
	if err := checkDeploymentEnvironment(t, deployment, tests); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)

	checkContainerPort(t, deployment, "http", 8080)
	checkContainerPort(t, deployment, "https", 8443)
	checkContainerPort(t, deployment, "metrics", 9146)
}

// TestDesiredRouterDeploymentFIPS verifies that on a FIPS-enabled cluster,
// TLS_CHACHA20_POLY1305_SHA256 is removed from ROUTER_CIPHERSUITES while
// FIPS-compliant TLS 1.3 ciphers are kept (OCPBUGS-3917).
func TestDesiredRouterDeploymentFIPS(t *testing.T) {
	// Simulate FIPS mode by swapping the package-level isFIPSEnabled var.
	origFIPS := isFIPSEnabled
	isFIPSEnabled = true
	defer func() { isFIPSEnabled = origFIPS }()

	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	// Profile: two FIPS-compliant TLS 1.3 ciphers + one non-FIPS TLS 1.3 cipher.
	ic.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{
			TLSProfileSpec: configv1.TLSProfileSpec{
				Ciphers: []string{
					"ECDHE-RSA-AES128-GCM-SHA256",  // TLS 1.2
					"TLS_AES_128_GCM_SHA256",       // TLS 1.3, FIPS-compliant
					"TLS_AES_256_GCM_SHA384",       // TLS 1.3, FIPS-compliant
					"TLS_CHACHA20_POLY1305_SHA256", // TLS 1.3, non-FIPS — must be removed
				},
				MinTLSVersion: configv1.VersionTLS12,
			},
		},
	}

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// CHACHA20 must be absent; the two FIPS-compliant ciphers must be present.
	expected := []envData{
		{"ROUTER_CIPHERS", true, "ECDHE-RSA-AES128-GCM-SHA256"},
		{"ROUTER_CIPHERSUITES", true, "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384"},
	}
	if err := checkDeploymentEnvironment(t, deployment, expected); err != nil {
		t.Errorf("FIPS cipher filtering: %v", err)
	}

	checkDeploymentHasEnvSorted(t, deployment)

	// Also verify non-FIPS mode leaves all ciphers intact.
	isFIPSEnabled = false
	deploymentNonFIPS, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("unexpected error (non-FIPS): %v", err)
	}
	expectedNonFIPS := []envData{
		{"ROUTER_CIPHERS", true, "ECDHE-RSA-AES128-GCM-SHA256"},
		{"ROUTER_CIPHERSUITES", true, "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256"},
	}
	if err := checkDeploymentEnvironment(t, deploymentNonFIPS, expectedNonFIPS); err != nil {
		t.Errorf("non-FIPS cipher passthrough: %v", err)
	}
}

// TestDesiredRouterDeploymentHostNetworkNil verifies that
// desiredRouterDeployment behaves correctly when
// status.endpointPublishingStrategy.type is "HostNetwork" but
// status.endpointPublishingStrategy.hostNetwork is nil, which can happen on a
// cluster that was upgraded from a version of OpenShift that did not define any
// subfields for spec.endpointPublishingStrategy.hostNetwork.
// See <https://bugzilla.redhat.com/show_bug.cgi?id=2095229>.
func TestDesiredRouterDeploymentHostNetworkNil(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)
	ic.Status.EndpointPublishingStrategy.Type = operatorv1.HostNetworkStrategyType
	proxyNeeded, err := IsProxyProtocolNeeded(ic, infraConfig.Status.PlatformStatus, nil)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatal(err)
	}
	env := []envData{
		{"STATS_PORT", true, "1936"},
		{"ROUTER_SERVICE_HTTP_PORT", true, "80"},
		{"ROUTER_SERVICE_HTTPS_PORT", true, "443"},
	}
	if err := checkDeploymentEnvironment(t, deployment, env); err != nil {
		t.Error(err)
	}
	checkDeploymentHasEnvSorted(t, deployment)
	checkContainerPort(t, deployment, "http", 80)
	checkContainerPort(t, deployment, "https", 443)
	checkContainerPort(t, deployment, "metrics", 1936)
}

func TestDesiredRouterDeploymentSingleReplica(t *testing.T) {
	ic, ingressConfig, _, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)

	infraConfig := &configv1.Infrastructure{
		Status: configv1.InfrastructureStatus{
			PlatformStatus: &configv1.PlatformStatus{
				Type: configv1.IBMCloudPlatformType,
			},
			ControlPlaneTopology:   configv1.ExternalTopologyMode,
			InfrastructureTopology: configv1.SingleReplicaTopologyMode,
		},
	}

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	if *deployment.Spec.Replicas != 1 {
		t.Errorf("expected replicas to be 1, got %d", *deployment.Spec.Replicas)
	}

	if deployment.Spec.Template.Spec.Affinity.PodAffinity != nil {
		t.Errorf("expected no pod affinity, got %+v", *deployment.Spec.Template.Spec.Affinity)
	}

	if deployment.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType ||
		deployment.Spec.Strategy.RollingUpdate == nil ||
		deployment.Spec.Strategy.RollingUpdate.MaxUnavailable == nil ||
		deployment.Spec.Strategy.RollingUpdate.MaxSurge == nil ||
		*deployment.Spec.Strategy.RollingUpdate.MaxUnavailable != intstr.FromString("25%") ||
		*deployment.Spec.Strategy.RollingUpdate.MaxSurge != intstr.FromString("25%") {
		t.Errorf("expected default deployment strategy, got %+v", deployment.Spec.Strategy)
	}
}

// TestDesiredRouterDeploymentClientTLS verifies that desiredRouterDeployment
// returns the expected deployment when client TLS is enabled.
func TestDesiredRouterDeploymentClientTLS(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)
	ic.Spec.ClientTLS = operatorv1.ClientTLS{
		AllowedSubjectPatterns:  []string{"foo", "bar"},
		ClientCertificatePolicy: "Optional",
		ClientCA: configv1.ConfigMapNameReference{
			Name: "baz",
		},
	}
	clientCAConfigmap := &corev1.ConfigMap{}
	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, true, clientCAConfigmap, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router deployment: %v", err)
	}

	env := []envData{
		{"ROUTER_MUTUAL_TLS_AUTH", true, "optional"},
		{"ROUTER_MUTUAL_TLS_AUTH_CA", true, "/etc/pki/tls/client-ca/ca-bundle.pem"},
		{"ROUTER_MUTUAL_TLS_AUTH_FILTER", true, `(?:foo|bar)`},
	}
	if err := checkDeploymentEnvironment(t, deployment, env); err != nil {
		t.Error(err)
	}
	expectedVolumes := []string{
		"default-certificate",
		"metrics-certs",
		"stats-auth",
		"service-ca-bundle",
		"client-ca",
		routerServiceAccountVolumeName,
		routerHAProxyConfigVolume,
	}
	assertHasVolumes(t, deployment.Spec.Template.Spec.Volumes, expectedVolumes)
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		switch volume.Name {
		case "default-certificate", "metrics-certs", "stats-auth":
			assertVolumeHasDefaultMode(t, int32(0644), volume.Secret.DefaultMode, volume.Name)
		case "service-ca-bundle":
			assertVolumeHasDefaultMode(t, int32(0644), volume.ConfigMap.DefaultMode, volume.Name)
		case "client-ca":
			assertVolumeHasDefaultMode(t, int32(0644), volume.ConfigMap.DefaultMode, volume.Name)
			assert.Equal(t, "router-client-ca-default", volume.VolumeSource.ConfigMap.LocalObjectReference.Name)
		case routerServiceAccountVolumeName:
			assertVolumeHasServiceAccount(t, volume)
		case routerHAProxyConfigVolume:
		default:
			t.Errorf("router deployment has unexpected volume %s", volume.Name)
		}
	}
}

// TestDesiredRouterDeploymentDynamicConfigManager verifies that desiredRouterDeployment
// returns the expected deployment when DCM featuregate is enabled.
func TestDesiredRouterDeploymentDynamicConfigManager(t *testing.T) {
	notSet := []envData{
		{"ROUTER_HAPROXY_CONFIG_MANAGER", false, ""},
		{"ROUTER_MAX_DYNAMIC_SERVERS", false, ""},
		{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", false, ""},
	}
	testCases := []struct {
		name                       string
		configurationManagement    operatorv1.IngressControllerConfigurationManagement
		unsupportedConfigOverrides string
		dcmEnabled                 bool
		expectedEnv                []envData
	}{
		{
			name:       "featuregate-enabled-configurationManagement-omitted-default-values",
			dcmEnabled: true,
			/* configurationManagement omitted. */
			expectedEnv: notSet,
		},
		{
			name:                    "featuregate-enabled-configurationManagement-ForkAndReload-default-values",
			dcmEnabled:              true,
			configurationManagement: operatorv1.IngressControllerConfigurationManagementForkAndReload,
			expectedEnv:             notSet,
		},
		{
			name:                    "featuregate-enabled-configurationManagement-Dynamic-default-values",
			dcmEnabled:              true,
			configurationManagement: operatorv1.IngressControllerConfigurationManagementDynamic,
			expectedEnv: []envData{
				{"ROUTER_HAPROXY_CONFIG_MANAGER", true, "true"},
				{"ROUTER_MAX_DYNAMIC_SERVERS", true, "1"},
				{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", true, "0"},
			},
		},
		{
			name:                       "featuregate-enabled-configurationManagement-omitted-max-servers",
			unsupportedConfigOverrides: `{"maxDynamicServers":"7"}`,
			dcmEnabled:                 true,
			/* configurationManagement omitted. */
			expectedEnv: notSet,
		},
		{
			name:                       "featuregate-enabled-configurationManagement-ForkAndReload-max-servers",
			unsupportedConfigOverrides: `{"maxDynamicServers":"7"}`,
			configurationManagement:    operatorv1.IngressControllerConfigurationManagementForkAndReload,
			dcmEnabled:                 true,
			expectedEnv:                notSet,
		},
		{
			name:                       "featuregate-enabled-configurationManagement-Dynamic-max-servers-lower-limit",
			unsupportedConfigOverrides: `{"maxDynamicServers":"0"}`,
			dcmEnabled:                 true,
			configurationManagement:    operatorv1.IngressControllerConfigurationManagementDynamic,
			expectedEnv: []envData{
				{"ROUTER_HAPROXY_CONFIG_MANAGER", true, "true"},
				{"ROUTER_MAX_DYNAMIC_SERVERS", true, "1"},
				{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", true, "0"},
			},
		},
		{
			name:                       "featuregate-enabled-configurationManagement-omitted-max-servers-invalid-value",
			unsupportedConfigOverrides: `{"maxDynamicServers":"10K"}`,
			dcmEnabled:                 true,
			/* configurationManagement omitted. */
			expectedEnv: notSet,
		},
		{
			name:                       "featuregate-enabled-configurationManagement-ForkAndReload-max-servers-invalid-value",
			unsupportedConfigOverrides: `{"maxDynamicServers":"10K"}`,
			dcmEnabled:                 true,
			configurationManagement:    operatorv1.IngressControllerConfigurationManagementForkAndReload,
			expectedEnv:                notSet,
		},
		{
			name:                       "featuregate-enabled-configurationManagement-Dynamic-max-servers-invalid-value",
			unsupportedConfigOverrides: `{"maxDynamicServers":"10K"}`,
			dcmEnabled:                 true,
			configurationManagement:    operatorv1.IngressControllerConfigurationManagementDynamic,
			expectedEnv: []envData{
				{"ROUTER_HAPROXY_CONFIG_MANAGER", true, "true"},
				{"ROUTER_MAX_DYNAMIC_SERVERS", true, "1"},
				{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", true, "0"},
			},
		},
		{
			name:                       "featuregate-enabled-configurationManagement-omitted-dcm-override",
			unsupportedConfigOverrides: `{"dynamicConfigManager":"false","maxDynamicServers":"7"}`,
			dcmEnabled:                 true,
			/* configurationManagement omitted. */
			expectedEnv: notSet,
		},
		{
			name:                       "featuregate-enabled-configurationManagement-ForkAndReload-dcm-override",
			unsupportedConfigOverrides: `{"dynamicConfigManager":"false","maxDynamicServers":"7"}`,
			dcmEnabled:                 true,
			configurationManagement:    operatorv1.IngressControllerConfigurationManagementForkAndReload,
			expectedEnv:                notSet,
		},
		{
			name:                       "featuregate-enabled-configurationManagement-Dynamic-dcm-override",
			unsupportedConfigOverrides: `{"dynamicConfigManager":"false","maxDynamicServers":"7"}`,
			dcmEnabled:                 true,
			configurationManagement:    operatorv1.IngressControllerConfigurationManagementDynamic,
			expectedEnv:                notSet,
		},
		{
			name:       "featuregate-disabled-default-values",
			dcmEnabled: false,
			/* configurationManagement omitted. */
			expectedEnv: notSet,
		},
		{
			name:                    "featuregate-disabled-configurationManagement-ForkAndReload-default-values",
			dcmEnabled:              false,
			configurationManagement: operatorv1.IngressControllerConfigurationManagementForkAndReload,
			expectedEnv:             notSet,
		},
		{
			name:                    "featuregate-disabled-configurationManagement-Dynamic-default-values",
			dcmEnabled:              false,
			configurationManagement: operatorv1.IngressControllerConfigurationManagementDynamic,
			expectedEnv:             notSet,
		},
		{
			name:                       "featuregate-disabled-max-servers",
			unsupportedConfigOverrides: `{"maxDynamicServers":"7"}`,
			dcmEnabled:                 false,
			expectedEnv:                notSet,
		},
		{
			name:                       "featuregate-disabled-dcm-override",
			unsupportedConfigOverrides: `{"dynamicConfigManager":"true","maxDynamicServers":"100"}`,
			dcmEnabled:                 false,
			expectedEnv: []envData{
				{"ROUTER_HAPROXY_CONFIG_MANAGER", true, "true"},
				{"ROUTER_MAX_DYNAMIC_SERVERS", true, "100"},
				{"ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", true, "0"},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ic := &operatorv1.IngressController{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default",
				},
				Spec: operatorv1.IngressControllerSpec{
					TuningOptions: operatorv1.IngressControllerTuningOptions{
						ConfigurationManagement: tc.configurationManagement,
					},
					UnsupportedConfigOverrides: runtime.RawExtension{
						Raw: []byte(tc.unsupportedConfigOverrides),
					},
				},
				// The status does not matter in the context of this test, just use a dummy value.
				Status: operatorv1.IngressControllerStatus{
					EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
						Type: operatorv1.PrivateStrategyType,
					},
				},
			}

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage, IngressControllerDCMEnabled: tc.dcmEnabled}, &configv1.Ingress{}, &configv1.Infrastructure{}, &configv1.APIServer{}, &configv1.Network{}, nil, false, false, nil, &configv1.Proxy{})
			if err != nil {
				t.Error(err)
			}

			if err := checkDeploymentEnvironment(t, deployment, tc.expectedEnv); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestDesiredRouterDeploymentMutualTLSHeaderFilter(t *testing.T) {
	testCases := []struct {
		name                       string
		unsupportedConfigOverrides string
		expectedEnv                []envData
	}{
		{
			name:                       "not-set",
			unsupportedConfigOverrides: `{}`,
			expectedEnv: []envData{
				{"ROUTER_MUTUAL_TLS_HEADER_FILTER", false, ""},
			},
		},
		{
			name:                       "set-to-false",
			unsupportedConfigOverrides: `{"mutualTLSHeaderFilter":"false"}`,
			expectedEnv: []envData{
				{"ROUTER_MUTUAL_TLS_HEADER_FILTER", true, "false"},
			},
		},
		{
			name:                       "set-to-true",
			unsupportedConfigOverrides: `{"mutualTLSHeaderFilter":"true"}`,
			expectedEnv: []envData{
				{"ROUTER_MUTUAL_TLS_HEADER_FILTER", false, ""},
			},
		},
		{
			name:                       "set-to-invalid-value",
			unsupportedConfigOverrides: `{"mutualTLSHeaderFilter":"banana"}`,
			expectedEnv: []envData{
				{"ROUTER_MUTUAL_TLS_HEADER_FILTER", false, ""},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ic := &operatorv1.IngressController{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default",
				},
				Spec: operatorv1.IngressControllerSpec{
					UnsupportedConfigOverrides: runtime.RawExtension{
						Raw: []byte(tc.unsupportedConfigOverrides),
					},
				},
				Status: operatorv1.IngressControllerStatus{
					EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
						Type: operatorv1.PrivateStrategyType,
					},
				},
			}

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, &configv1.Ingress{}, &configv1.Infrastructure{}, &configv1.APIServer{}, &configv1.Network{}, nil, false, false, nil, &configv1.Proxy{})
			assert.NoError(t, err)
			assert.NoError(t, checkDeploymentEnvironment(t, deployment, tc.expectedEnv))
		})
	}
}

// TestDesiredRouterDeploymentQAT verifies that the qatCryptoLimit unsupported
// config override configures the QAT crypto resource on the haproxy container
// and enables QAT in the router only when it is a positive number, and that it
// is refused if the effective HAProxy version does not support QAT.
func TestDesiredRouterDeploymentQAT(t *testing.T) {
	haproxyImages := map[operatorv1.HAProxyVersion]string{
		haproxyVersion28: "quay.io/openshift/haproxy:2.8",
		haproxyVersion32: "quay.io/openshift/haproxy:3.2",
		haproxyVersion34: "quay.io/openshift/haproxy:3.4",
	}
	testCases := []struct {
		name                       string
		unsupportedConfigOverrides string
		// haproxyVersion is the desired version; the default is set to 3.4,
		// which is the minimum supported for QAT.
		haproxyVersion   operatorv1.HAProxyVersion
		expectedQATLimit int64
		expectedError    string
	}{
		{
			name:                       "not-set",
			unsupportedConfigOverrides: `{}`,
		},
		{
			name:                       "set-to-1",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"1"}`,
			expectedQATLimit:           1,
		},
		{
			name:                       "set-to-4",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"4"}`,
			expectedQATLimit:           4,
		},
		{
			// 1000 is serialized in its canonical form, "1k".
			name:                       "set-to-1000",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"1000"}`,
			expectedQATLimit:           1000,
		},
		{
			name:                       "set-to-0",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"0"}`,
		},
		{
			name:                       "set-to-empty",
			unsupportedConfigOverrides: `{"qatCryptoLimit":""}`,
		},
		{
			name:                       "set-to-negative",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"-1"}`,
			expectedError:              `ingresscontroller "default" has invalid spec.unsupportedConfigOverrides.qatCryptoLimit: "-1" is not a non-negative integer`,
		},
		{
			name:                       "set-to-invalid-value",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"banana"}`,
			expectedError:              `ingresscontroller "default" has invalid spec.unsupportedConfigOverrides.qatCryptoLimit: "banana" is not a non-negative integer`,
		},
		{
			name:                       "set-to-1-haproxy-3.4",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"1"}`,
			haproxyVersion:             haproxyVersion34,
			expectedQATLimit:           1,
		},
		{
			name:                       "set-to-1-haproxy-3.2",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"1"}`,
			haproxyVersion:             haproxyVersion32,
			expectedError:              `ingresscontroller "default" has invalid spec.unsupportedConfigOverrides.qatCryptoLimit: QAT requires HAProxy 3.4 or newer, effective HAProxy version is "3.2"`,
		},
		{
			name:                       "set-to-1-haproxy-2.8",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"1"}`,
			haproxyVersion:             haproxyVersion28,
			expectedError:              `ingresscontroller "default" has invalid spec.unsupportedConfigOverrides.qatCryptoLimit: QAT requires HAProxy 3.4 or newer, effective HAProxy version is "2.8"`,
		},
		{
			name:                       "set-to-0-haproxy-3.2",
			unsupportedConfigOverrides: `{"qatCryptoLimit":"0"}`,
			haproxyVersion:             haproxyVersion32,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)
			ic.Spec.UnsupportedConfigOverrides = runtime.RawExtension{
				Raw: []byte(tc.unsupportedConfigOverrides),
			}
			ic.Spec.HAProxyVersion = tc.haproxyVersion

			deploymentConfig := &Config{
				IngressControllerImage:     ingressControllerImage,
				HAProxyImages:              haproxyImages,
				DefaultHAProxyVersion:      haproxyVersion34,
				FeatureMultiHAProxyEnabled: true,
			}

			deployment, err := desiredRouterDeployment(ic, deploymentConfig, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
			if tc.expectedError != "" {
				require.EqualError(t, err, tc.expectedError)
				return
			}
			require.NoError(t, err)

			expectedEnv := []envData{{RouterQAT, false, ""}}
			if tc.expectedQATLimit > 0 {
				expectedEnv = []envData{{RouterQAT, true, "true"}}
			}
			assert.NoError(t, checkDeploymentEnvironment(t, deployment, expectedEnv))

			haproxyResources := deployment.Spec.Template.Spec.InitContainers[1].Resources
			if tc.expectedQATLimit > 0 {
				// Extended resources require requests to be equal to limits.
				requests, requestsFound := haproxyResources.Requests[QATCryptoResourceName]
				if assert.True(t, requestsFound, "missing %s in haproxy requests", QATCryptoResourceName) {
					assert.Equal(t, tc.expectedQATLimit, requests.Value(), "unexpected %s in haproxy requests", QATCryptoResourceName)
				}
				limits, limitsFound := haproxyResources.Limits[QATCryptoResourceName]
				if assert.True(t, limitsFound, "missing %s in haproxy limits", QATCryptoResourceName) {
					assert.Equal(t, tc.expectedQATLimit, limits.Value(), "unexpected %s in haproxy limits", QATCryptoResourceName)
				}
				assert.Len(t, haproxyResources.Limits, 1, "haproxy limits should only have the QAT resource")
			} else {
				assert.NotContains(t, haproxyResources.Requests, QATCryptoResourceName)
				assert.Empty(t, haproxyResources.Limits)
			}

			// The original cpu and memory requests from the manifest must be preserved.
			assert.Contains(t, haproxyResources.Requests, corev1.ResourceCPU)
			assert.Contains(t, haproxyResources.Requests, corev1.ResourceMemory)

			// The QAT resource is only assigned to the haproxy container.
			routerResources := deployment.Spec.Template.Spec.Containers[0].Resources
			assert.NotContains(t, routerResources.Requests, QATCryptoResourceName)
			assert.NotContains(t, routerResources.Limits, QATCryptoResourceName)

			// The deployment read back from the API server is decoded from
			// its serialized form, and must not be seen as changed when
			// compared with the desired one, otherwise every reconciliation
			// would issue an update.
			data, err := json.Marshal(deployment)
			require.NoError(t, err)
			stored := &appsv1.Deployment{}
			require.NoError(t, json.Unmarshal(data, stored))
			changed, _ := deploymentConfigChanged(stored, deployment)
			assert.False(t, changed, "stored deployment should not differ from the desired one")
		})
	}
}

// TestDesiredRouterDeploymentQATAndResources verifies the precedence when
// qatCryptoLimit and spec.resources both configure qat.intel.com/cy for the
// haproxy container: spec.resources sets the device count, and qatCryptoLimit
// keeps enabling the engine.
func TestDesiredRouterDeploymentQATAndResources(t *testing.T) {
	qat2 := resource.MustParse("2")
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)
	ic.Spec.UnsupportedConfigOverrides = runtime.RawExtension{
		Raw: []byte(`{"qatCryptoLimit":"4"}`),
	}
	ic.Spec.HAProxyVersion = haproxyVersion34
	ic.Spec.Resources = operatorv1.IngressControllerResources{
		HAProxy: []operatorv1.IngressControllerContainerResource{{
			Name:    string(QATCryptoResourceName),
			Request: &qat2,
			// Extended resources cannot be overcommitted, so the limit
			// matches the request.
			Limit: &qat2,
		}},
	}

	deploymentConfig := &Config{
		IngressControllerImage: ingressControllerImage,
		HAProxyImages: map[operatorv1.HAProxyVersion]string{
			haproxyVersion34: "quay.io/openshift/haproxy:3.4",
		},
		DefaultHAProxyVersion:      haproxyVersion34,
		FeatureMultiHAProxyEnabled: true,
	}

	deployment, err := desiredRouterDeployment(ic, deploymentConfig, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
	require.NoError(t, err)

	haproxyResources := deployment.Spec.Template.Spec.InitContainers[1].Resources
	if requests, found := haproxyResources.Requests[QATCryptoResourceName]; assert.True(t, found, "missing %s in haproxy requests", QATCryptoResourceName) {
		assert.Equal(t, int64(2), requests.Value(), "spec.resources should set the %s count", QATCryptoResourceName)
	}
	if limits, found := haproxyResources.Limits[QATCryptoResourceName]; assert.True(t, found, "missing %s in haproxy limits", QATCryptoResourceName) {
		assert.Equal(t, int64(2), limits.Value(), "spec.resources should set the %s limit", QATCryptoResourceName)
	}
	assert.NoError(t, checkDeploymentEnvironment(t, deployment, []envData{{RouterQAT, true, "true"}}))
}

func checkContainerPort(t *testing.T, d *appsv1.Deployment, portName string, port int32) {
	t.Helper()
	for _, p := range d.Spec.Template.Spec.Containers[0].Ports {
		if p.Name == portName && p.ContainerPort == port {
			if d.Spec.Template.Spec.HostNetwork && p.ContainerPort != p.HostPort {
				t.Errorf("deployment %q specifies HostNetwork but specifies port %q with container port %d and hostport %d", d.Name, portName, p.ContainerPort, p.HostPort)
			}
			return
		}
	}
	t.Errorf("deployment %s container does not have port with name %s and number %d", d.Name, portName, port)
}

func Test_inferTLSProfileSpecFromDeployment(t *testing.T) {
	testCases := []struct {
		description string
		containers  []corev1.Container
		expected    *configv1.TLSProfileSpec
	}{
		{
			description: "no router container -> empty spec",
			containers:  []corev1.Container{{Name: "foo"}},
			expected:    &configv1.TLSProfileSpec{},
		},
		{
			description: "missing environment variables -> nil ciphers, TLSv1.2",
			containers:  []corev1.Container{{Name: "router"}},
			expected: &configv1.TLSProfileSpec{
				Ciphers:       nil,
				MinTLSVersion: configv1.VersionTLS12,
			},
		},
		{
			description: "normal deployment -> normal profile",
			containers: []corev1.Container{
				{
					Name: "router",
					Env: []corev1.EnvVar{
						{
							Name:  "ROUTER_CIPHERS",
							Value: "foo:bar:baz",
						},
						{
							Name:  "SSL_MIN_VERSION",
							Value: "TLSv1.1",
						},
					},
				},
				{
					Name: "logs",
				},
			},
			expected: &configv1.TLSProfileSpec{
				Ciphers:       []string{"foo", "bar", "baz"},
				MinTLSVersion: configv1.VersionTLS11,
			},
		},
		{
			description: "min TLS version 1.2",
			containers: []corev1.Container{
				{
					Name: "router",
					Env: []corev1.EnvVar{
						{
							Name:  "ROUTER_CIPHERS",
							Value: "foo:bar:baz",
						},
						{
							Name:  "SSL_MIN_VERSION",
							Value: "TLSv1.2",
						},
					},
				},
				{
					Name: "logs",
				},
			},
			expected: &configv1.TLSProfileSpec{
				Ciphers:       []string{"foo", "bar", "baz"},
				MinTLSVersion: configv1.VersionTLS12,
			},
		},
		{
			description: "min TLS version 1.3",
			containers: []corev1.Container{
				{
					Name: "router",
					Env: []corev1.EnvVar{
						{
							Name:  "ROUTER_CIPHERS",
							Value: "foo:bar:baz",
						},
						{
							Name:  "SSL_MIN_VERSION",
							Value: "TLSv1.3",
						},
						{
							Name:  "ROUTER_CURVES",
							Value: "foo:bar",
						},
					},
				},
				{
					Name: "logs",
				},
			},
			expected: &configv1.TLSProfileSpec{
				Ciphers:       []string{"foo", "bar", "baz"},
				MinTLSVersion: configv1.VersionTLS13,
				Groups:        []configv1.TLSGroup{"foo", "bar"},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			deployment := &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: tc.containers,
						},
					},
				},
			}
			tlsProfileSpec := inferTLSProfileSpecFromDeployment(deployment)
			if !reflect.DeepEqual(tlsProfileSpec, tc.expected) {
				t.Errorf("expected %#v, got %#v", tc.expected, tlsProfileSpec)
			}
		})
	}
}

// TestDeploymentHash verifies that the hash values that deploymentHash and
// deploymentTemplateHash return change exactly when expected with respect to
// mutations to a deployment.
func TestDeploymentHash(t *testing.T) {
	three := int32(3)
	testCases := []struct {
		description                 string
		mutate                      func(*appsv1.Deployment)
		expectDeploymentHashChanged bool
		expectTemplateHashChanged   bool
	}{
		{
			description: "if nothing changes",
			mutate:      func(_ *appsv1.Deployment) {},
		},
		{
			description: "if .uid changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.UID = "2"
			},
		},
		{
			description: "if .name changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Name = "foo"
			},
			expectDeploymentHashChanged: true,
			expectTemplateHashChanged:   true,
		},
		{
			description: "if .spec.replicas changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Replicas = &three
			},
			expectDeploymentHashChanged: true,
		},
		{
			description: "if .spec.template.spec.tolerations change",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Tolerations = []corev1.Toleration{toleration}
			},
			expectDeploymentHashChanged: true,
			expectTemplateHashChanged:   true,
		},
		{
			description: "if ports are changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort = int32(8080)
				deployment.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort = int32(8443)
				deployment.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort = int32(8936)
			},
			expectDeploymentHashChanged: true,
			expectTemplateHashChanged:   true,
		},
		{
			description: "if volume mounts are changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
					Name:      "shared",
					MountPath: "/tmp/shared",
				}}
			},
			expectDeploymentHashChanged: true,
			expectTemplateHashChanged:   true,
		},
		{
			description: "if projected volume downwardAPI fieldRef.apiVersion is defaulted to v1",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Volumes[0].Projected.Sources[1].DownwardAPI.Items[0].FieldRef.APIVersion = "v1"
			},
		},
		{
			description: "if projected volume defaultMode is defaulted to 420",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Volumes[0].Projected.DefaultMode = ptr.To[int32](420)
			},
		},
		{
			description: "if projected volume serviceAccountToken expirationSeconds is defaulted to 3600",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Volumes[0].Projected.Sources[0].ServiceAccountToken = &corev1.ServiceAccountTokenProjection{
					ExpirationSeconds: ptr.To[int64](3600),
					Path:              "token",
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			two := int32(2)
			original := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "router-original",
					Namespace: "openshift-ingress",
					UID:       "1",
				},
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Tolerations: []corev1.Toleration{toleration, otherToleration},
							Containers: []corev1.Container{
								{
									Ports: []corev1.ContainerPort{
										{ContainerPort: 80},
										{ContainerPort: 443},
										{ContainerPort: 1936},
									},
								},
							},
							Volumes: []corev1.Volume{
								{
									Name: routerServiceAccountVolumeName,
									VolumeSource: corev1.VolumeSource{
										Projected: &corev1.ProjectedVolumeSource{
											Sources: []corev1.VolumeProjection{
												{
													ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
														Path: "token",
													},
												},
												{
													DownwardAPI: &corev1.DownwardAPIProjection{
														Items: []corev1.DownwardAPIVolumeFile{
															{
																Path: "namespace",
																FieldRef: &corev1.ObjectFieldSelector{
																	FieldPath: "metadata.namespace",
																},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
					Replicas: &two,
				},
			}
			mutated := original.DeepCopy()
			tc.mutate(mutated)
			deploymentHashChanged := deploymentHash(original) != deploymentHash(mutated)
			templateHashChanged := deploymentTemplateHash(original) != deploymentTemplateHash(mutated)
			if templateHashChanged && !deploymentHashChanged {
				t.Error("deployment hash changed but the template hash did not")
			}
			if deploymentHashChanged != tc.expectDeploymentHashChanged {
				t.Errorf("expected deployment hash changed to be %t, got %t", tc.expectDeploymentHashChanged, deploymentHashChanged)
			}
			if templateHashChanged != tc.expectTemplateHashChanged {
				t.Errorf("expected template hash changed to be %t, got %t", tc.expectTemplateHashChanged, templateHashChanged)
			}
		})
	}
}

func Test_deploymentConfigChanged(t *testing.T) {
	pointerTo := func(ios intstr.IntOrString) *intstr.IntOrString { return &ios }
	testCases := []struct {
		description string
		mutateCurr  func(*appsv1.Deployment) // current, coming from live deployment
		mutate      func(*appsv1.Deployment) // expected, coming from desired deployment
		expect      bool
		assert      func(*testing.T, *appsv1.Deployment)
	}{
		{
			description: "if nothing changes",
			mutate:      func(_ *appsv1.Deployment) {},
			expect:      false,
		},
		{
			description: "if .uid changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.UID = "2"
			},
			expect: false,
		},
		{
			description: "if the deployment hash changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Labels[controller.ControllerDeploymentHashLabel] = "2"
			},
			expect: false,
		},
		{
			description: "if .spec.template.spec.volumes is set to empty",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Volumes = []corev1.Volume{}
			},
			expect: true,
		},
		{
			description: "if .spec.template.spec.volumes is set to nil",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Volumes = nil
			},
			expect: true,
		},
		{
			description: "if the default-certificates default mode value changes",
			mutate: func(deployment *appsv1.Deployment) {
				newVal := int32(0)
				deployment.Spec.Template.Spec.Volumes[0].Secret.DefaultMode = &newVal
			},
			expect: true,
		},
		{
			description: "if the default-certificates default mode value is omitted",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Volumes[0].Secret.DefaultMode = nil
			},
			expect: false,
		},
		{
			description: "if .spec.template.spec.nodeSelector changes",
			mutate: func(deployment *appsv1.Deployment) {
				ns := map[string]string{"xyzzy": "quux"}
				deployment.Spec.Template.Spec.NodeSelector = ns
			},
			expect: true,
		},
		{
			description: "if .spec.template.spec.tolerations change",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Tolerations = []corev1.Toleration{toleration}
			},
			expect: true,
		},
		{
			description: "if the tolerations change ordering",
			mutate: func(deployment *appsv1.Deployment) {
				tolerations := deployment.Spec.Template.Spec.Tolerations
				tolerations[1], tolerations[0] = tolerations[0], tolerations[1]
			},
			expect: false,
		},
		{
			description: "if .spec.template.spec.topologySpreadConstraints.maxSkew changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.TopologySpreadConstraints[0].MaxSkew = int32(2)
			},
			expect: true,
		},
		{
			description: "if .spec.template.spec.topologySpreadConstraints is zeroed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{}
			},
			expect: true,
		},
		{
			description: "if the hash in .spec.template.spec.topologySpreadConstraints changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.TopologySpreadConstraints[0].LabelSelector.MatchExpressions[0].Values = []string{"xyz"}
			},
			expect: false,
		},
		{
			description: "if ROUTER_CANONICAL_HOSTNAME changes",
			mutate: func(deployment *appsv1.Deployment) {
				envs := deployment.Spec.Template.Spec.Containers[0].Env
				for i, env := range envs {
					if env.Name == "ROUTER_CANONICAL_HOSTNAME" {
						envs[i].Value = "mutated.example.com"
					}
				}
				deployment.Spec.Template.Spec.Containers[0].Env = envs
			},
			expect: true,
		},
		{
			description: "if ROUTER_HTTP_RESPONSE_HEADERS changes",
			mutate: func(deployment *appsv1.Deployment) {
				envs := deployment.Spec.Template.Spec.Containers[0].Env
				for i, env := range envs {
					if env.Name == "ROUTER_HTTP_RESPONSE_HEADERS" {
						envs[i].Value = "X-Frame-Options%3ASAMEORIGIN%3ASet%2CX-XSS-Protection%3A1%253Bmode%253Dblock%3ASet%2Cx-forwarded-client-cert%3A%2525%257B%252BQ%257D%255Bssl_c_der%252Cbase64%255D%3ASet%2CX-Frame-Options%3ADelete%2CX-XSS-Protection%3ADelete"
					}
				}
				deployment.Spec.Template.Spec.Containers[0].Env = envs
			},
			expect: true,
		},
		{
			description: "if ROUTER_HTTP_REQUEST_HEADERS changes",
			mutate: func(deployment *appsv1.Deployment) {
				envs := deployment.Spec.Template.Spec.Containers[0].Env
				for i, env := range envs {
					if env.Name == "ROUTER_HTTP_REQUEST_HEADERS" {
						envs[i].Value = "Accept%3Atext%252Fplain%252C%2Bapplication%252Fxml%3ASet%2CAccept-Encoding%3ADelete"
					}
				}
				deployment.Spec.Template.Spec.Containers[0].Env = envs
			},
			expect: true,
		},
		{
			description: "if ROUTER_USE_PROXY_PROTOCOL changes",
			mutate: func(deployment *appsv1.Deployment) {
				envs := deployment.Spec.Template.Spec.Containers[0].Env
				for i, env := range envs {
					if env.Name == "ROUTER_USE_PROXY_PROTOCOL" {
						envs[i].Value = "true"
					}
				}
				deployment.Spec.Template.Spec.Containers[0].Env = envs
			},
			expect: true,
		},
		{
			description: "if ROUTER_ALLOW_WILDCARD_ROUTES changes",
			mutate: func(deployment *appsv1.Deployment) {
				envs := deployment.Spec.Template.Spec.Containers[0].Env
				for i, env := range envs {
					if env.Name == WildcardRouteAdmissionPolicy {
						envs[i].Value = "true"
					}
				}
				deployment.Spec.Template.Spec.Containers[0].Env = envs
			},
			expect: true,
		},
		{
			description: "if NAMESPACE_LABELS is added",
			mutate: func(deployment *appsv1.Deployment) {
				envs := deployment.Spec.Template.Spec.Containers[0].Env
				env := corev1.EnvVar{
					Name:  "NAMESPACE_LABELS",
					Value: "x=y",
				}
				envs = append(envs, env)
				deployment.Spec.Template.Spec.Containers[0].Env = envs
			},
			expect: true,
		},
		{
			description: "if ROUTE_LABELS is deleted",
			mutate: func(deployment *appsv1.Deployment) {
				oldEnvs := deployment.Spec.Template.Spec.Containers[0].Env
				newEnvs := []corev1.EnvVar{}
				for _, env := range oldEnvs {
					if env.Name != "ROUTE_LABELS" {
						newEnvs = append(newEnvs, env)
					}
				}
				deployment.Spec.Template.Spec.Containers[0].Env = newEnvs
			},
			expect: true,
		},
		{
			description: "if the container resources is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				}
			},
			expect: true,
		},
		{
			description: "if the container image is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Image = "openshift/origin-cluster-ingress-operator:latest"
			},
			expect: true,
		},
		{
			description: "if the container args is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Args = []string{"--version"}
			},
			expect: false,
		},
		{
			description: "if the container command is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Command = []string{"bash", "-c", "sleep 1"}
			},
			expect: false,
		},
		{
			description: "if the init container args is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[0].Args = []string{"--version"}
			},
			expect: true,
		},
		{
			description: "if the init container command is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[0].Command = []string{"bash", "-c", "sleep 1"}
			},
			expect: true,
		},
		{
			description: "if the init container restart policy is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[0].RestartPolicy = ptr.To(corev1.ContainerRestartPolicyNever)
			},
			expect: true,
		},
		{
			description: "if the init container image is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[0].Image = "openshift/init:latest"
			},
			expect: true,
		},
		{
			description: "if the sidecar container image is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[1].Image = "openshift/haproxy-v28:latest"
			},
			expect: true,
		},
		{
			description: "if the sidecar container resources is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[1].Resources = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				}
			},
			expect: true,
		},
		{
			description: "if the sidecar container QAT resource is added",
			mutate: func(deployment *appsv1.Deployment) {
				resources := &deployment.Spec.Template.Spec.InitContainers[1].Resources
				resources.Requests[QATCryptoResourceName] = resource.MustParse("2")
				resources.Limits = corev1.ResourceList{QATCryptoResourceName: resource.MustParse("2")}
			},
			expect: true,
			assert: func(t *testing.T, deployment *appsv1.Deployment) {
				resources := deployment.Spec.Template.Spec.InitContainers[1].Resources
				assert.Contains(t, resources.Requests, QATCryptoResourceName)
				assert.Contains(t, resources.Limits, QATCryptoResourceName)
			},
		},
		{
			description: "if the sidecar container QAT resource is removed",
			mutateCurr: func(deployment *appsv1.Deployment) {
				resources := &deployment.Spec.Template.Spec.InitContainers[1].Resources
				resources.Requests[QATCryptoResourceName] = resource.MustParse("2")
				resources.Limits = corev1.ResourceList{QATCryptoResourceName: resource.MustParse("2")}
			},
			expect: true,
			assert: func(t *testing.T, deployment *appsv1.Deployment) {
				resources := deployment.Spec.Template.Spec.InitContainers[1].Resources
				assert.NotContains(t, resources.Requests, QATCryptoResourceName)
				assert.NotContains(t, resources.Limits, QATCryptoResourceName)
			},
		},
		{
			description: "if the current init container slice is missing from an upgrade",
			mutateCurr: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers = nil
			},
			expect: true,
			assert: func(t *testing.T, deployment *appsv1.Deployment) {
				assert.Len(t, deployment.Spec.Template.Spec.InitContainers, 2)
			},
		},
		{
			description: "if the current init container slice is missing a container",
			mutateCurr: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers = deployment.Spec.Template.Spec.InitContainers[:1]
			},
			expect: true,
			assert: func(t *testing.T, deployment *appsv1.Deployment) {
				assert.Len(t, deployment.Spec.Template.Spec.InitContainers, 2)
			},
		},
		{
			description: "if the current init container slice has a 3rd container",
			mutateCurr: func(deployment *appsv1.Deployment) {
				container := corev1.Container{}
				deployment.Spec.Template.Spec.InitContainers = append(deployment.Spec.Template.Spec.InitContainers, container)
			},
			expect: true,
			assert: func(t *testing.T, deployment *appsv1.Deployment) {
				assert.Len(t, deployment.Spec.Template.Spec.InitContainers, 2)
			},
		},
		{
			description: "if the init container k8s-defaulted fields are preserved during an update",
			mutateCurr: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[0].TerminationMessagePath = "/dev/termination-log"
				deployment.Spec.Template.Spec.InitContainers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
			},
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.InitContainers[0].Image = "openshift/init:latest"
			},
			expect: true,
			assert: func(t *testing.T, deployment *appsv1.Deployment) {
				assert.Equal(t, "/dev/termination-log", deployment.Spec.Template.Spec.InitContainers[0].TerminationMessagePath)
				assert.Equal(t, corev1.TerminationMessageReadFile, deployment.Spec.Template.Spec.InitContainers[0].TerminationMessagePolicy)
				assert.Equal(t, "openshift/init:latest", deployment.Spec.Template.Spec.InitContainers[0].Image)
			},
		},
		{
			description: "if the init container k8s-defaulted fields are preserved",
			mutateCurr: func(deployment *appsv1.Deployment) {
				// Simulate what k8s injects on save
				deployment.Spec.Template.Spec.InitContainers[0].TerminationMessagePath = "/dev/termination-log"
				deployment.Spec.Template.Spec.InitContainers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
			},
			expect: false, // k8s-defaulted fields are not operator-managed, no change expected
		},
		{
			description: "if the volumes change ordering",
			mutate: func(deployment *appsv1.Deployment) {
				vols := deployment.Spec.Template.Spec.Volumes
				vols[1], vols[0] = vols[0], vols[1]
			},
			expect: false,
		},
		{
			description: "if the rolling update strategy's max surge parameter is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Strategy.RollingUpdate.MaxSurge = pointerTo(intstr.FromString("25%"))
			},
			expect: true,
		},
		{
			description: "if the rolling update strategy's max unavailable parameter is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Strategy.RollingUpdate.MaxUnavailable = pointerTo(intstr.FromString("50%"))
			},
			expect: true,
		},
		{
			description: "if the deployment template affinity is deleted",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Affinity = nil
			},
			expect: true,
		},
		{
			description: "if the deployment template anti-affinity is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchExpressions[1].Values = []string{"xyz"}
			},
			expect: true,
		},
		{
			description: "if the deployment template affinity label selector expressions change ordering",
			mutate: func(deployment *appsv1.Deployment) {
				exprs := deployment.Spec.Template.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchExpressions
				exprs[0], exprs[1] = exprs[1], exprs[0]
			},
			expect: false,
		},
		{
			description: "if the deployment template anti-affinity label selector expressions change ordering",
			mutate: func(deployment *appsv1.Deployment) {
				exprs := deployment.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchExpressions
				exprs[0], exprs[1] = exprs[1], exprs[0]
			},
			expect: false,
		},
		{
			description: "if the hash in the deployment template affinity is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchExpressions[0].Values = []string{"2"}
			},
			expect: false,
		},
		{
			description: "if the deployment template node affinity is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Values = []string{"xyz"}
			},
			expect: true,
		},
		{
			description: "if the deployment template -affinity node selector expressions change ordering",
			mutate: func(deployment *appsv1.Deployment) {
				exprs := deployment.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchExpressions
				exprs[0], exprs[1] = exprs[1], exprs[0]
			},
			expect: false,
		},
		{
			description: "if probe values are set to default values",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.ProbeHandler.HTTPGet.Scheme = "HTTP"
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.TimeoutSeconds = int32(1)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.PeriodSeconds = int32(10)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.SuccessThreshold = int32(1)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.FailureThreshold = int32(3)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.HTTPGet.Scheme = "HTTP"
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.TimeoutSeconds = int32(1)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.PeriodSeconds = int32(10)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.SuccessThreshold = int32(1)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.FailureThreshold = int32(3)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.HTTPGet.Scheme = "HTTP"
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds = int32(1)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.PeriodSeconds = int32(10)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.SuccessThreshold = int32(1)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold = int32(3)
			},
			expect: false,
		},
		{
			description: "if probe timeoutSecond values are set to non-default values",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.TimeoutSeconds = int32(2)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.TimeoutSeconds = int32(2)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds = int32(2)
			},
			expect: false,
		},
		{
			description: "if liveness probe values are set to non-default values",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.ProbeHandler.HTTPGet.Scheme = "HTTPS"
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.TimeoutSeconds = int32(2)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.PeriodSeconds = int32(20)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.SuccessThreshold = int32(2)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.FailureThreshold = int32(30)
			},
			expect: true,
		},
		{
			description: "if the liveness probe's terminationGracePeriodSeconds is changed",
			mutate: func(deployment *appsv1.Deployment) {
				v := int64(123)
				deployment.Spec.Template.Spec.Containers[0].LivenessProbe.TerminationGracePeriodSeconds = &v
			},
			expect: true,
		},
		{
			description: "if readiness probe values are set to non-default values",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.HTTPGet.Scheme = "HTTPS"
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.TimeoutSeconds = int32(2)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.PeriodSeconds = int32(20)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.SuccessThreshold = int32(2)
				deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.FailureThreshold = int32(30)
			},
			expect: true,
		},
		{
			description: "if startup probe values are set to non-default values",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.HTTPGet.Scheme = "HTTPS"
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds = int32(2)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.PeriodSeconds = int32(20)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.SuccessThreshold = int32(2)
				deployment.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold = int32(30)
			},
			expect: true,
		},
		{
			description: "if automountServiceAccountToken is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.AutomountServiceAccountToken = ptr.To(true)
			},
			expect: true,
		},
		{
			description: "if shareProcessNamespace is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.ShareProcessNamespace = ptr.To(true)
			},
			expect: true,
		},
		{
			description: "if dnsPolicy is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
			},
			expect: true,
		},
		{
			description: "if management workload partitioning annotation is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Annotations[WorkloadPartitioningManagement] = "someNewValue"
			},
			expect: true,
		},
		{
			description: "if .spec.minReadySeconds changes to non-zero",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.MinReadySeconds = 10
			},
			expect: true,
		},
		{
			description: "if .spec.minReadySeconds changes to none",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.MinReadySeconds = 0
			},
			expect: true,
		},
		{
			description: "if .spec.HTTPCompressionPolicy changes",
			mutate: func(deployment *appsv1.Deployment) {
				enableEV := corev1.EnvVar{Name: RouterEnableCompression, Value: "true"}
				mimes := "text/html application/*"
				mimesEV := corev1.EnvVar{Name: RouterCompressionMIMETypes, Value: mimes}
				deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env, enableEV)
				deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env, mimesEV)
			},
			expect: true,
		},
		{
			description: "if the router container .securityContext.allowPrivilegeEscalation changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = ptr.To[bool](false)
			},
			expect: true,
		},
		{
			description: "if the router container .securityContext.readOnlyRootFilesystem changes",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem = ptr.To[bool](true)
			},
			expect: true,
		},
		{
			description: "if container HTTP port is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort = 8080
			},
			expect: true,
		},
		{
			description: "if container HTTPS port is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Ports[1].ContainerPort = 8443
			},
			expect: true,
		},
		{
			description: "if container Stats port is changed",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Ports[2].ContainerPort = 8936
			},
			expect: true,
		},
		{
			description: "if the protocol for container ports is set to the default value",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Ports[0].Protocol = corev1.ProtocolTCP
				deployment.Spec.Template.Spec.Containers[0].Ports[1].Protocol = corev1.ProtocolTCP
				deployment.Spec.Template.Spec.Containers[0].Ports[2].Protocol = corev1.ProtocolTCP
			},
			expect: false,
		},
		{
			description: "if the protocol for container ports is set to a non-default value",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Template.Spec.Containers[0].Ports[0].Protocol = corev1.ProtocolUDP
				deployment.Spec.Template.Spec.Containers[0].Ports[1].Protocol = corev1.ProtocolUDP
				deployment.Spec.Template.Spec.Containers[0].Ports[2].Protocol = corev1.ProtocolUDP
			},
			expect: true,
		},
		{
			// This test case can be removed after OpenShift 4.13.
			// See <https://issues.redhat.com/browse/OCPBUGS-4703>.
			description: "if the unsupported.do-not-use.openshift.io/override-liveness-grace-period-seconds annotation is removed",
			mutate: func(deployment *appsv1.Deployment) {
				delete(deployment.Spec.Template.Annotations, LivenessGracePeriodSecondsAnnotation)
			},
			expect: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			nineteen := int32(19)
			fourTwenty := int32(420) // = 0644 octal.
			original := appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "router-original",
					Namespace: "openshift-ingress",
					UID:       "1",
				},
				Spec: appsv1.DeploymentSpec{
					MinReadySeconds: 30,
					Strategy: appsv1.DeploymentStrategy{
						Type: appsv1.RollingUpdateDeploymentStrategyType,
						RollingUpdate: &appsv1.RollingUpdateDeployment{
							MaxUnavailable: pointerTo(intstr.FromString("25%")),
							MaxSurge:       pointerTo(intstr.FromInt(0)),
						},
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{
								controller.ControllerDeploymentHashLabel: "1",
							},
							Annotations: map[string]string{
								LivenessGracePeriodSecondsAnnotation: "10",
								WorkloadPartitioningManagement:       "{\"effect\": \"PreferredDuringScheduling\"}",
							},
						},
						Spec: corev1.PodSpec{
							AutomountServiceAccountToken: ptr.To(false),
							ShareProcessNamespace:        ptr.To(false),
							DNSPolicy:                    corev1.DNSClusterFirst,
							Volumes: []corev1.Volume{
								{
									Name: "default-certificate",
									VolumeSource: corev1.VolumeSource{
										Secret: &corev1.SecretVolumeSource{
											SecretName:  "secrets-volume",
											DefaultMode: &fourTwenty,
										},
									},
								},
								{
									Name: "metrics-certs",
									VolumeSource: corev1.VolumeSource{
										Secret: &corev1.SecretVolumeSource{
											SecretName: "router-metrics-certs-default",
										},
									},
								},
								{
									Name: "stats-auth",
									VolumeSource: corev1.VolumeSource{
										Secret: &corev1.SecretVolumeSource{
											SecretName: "router-stats-default",
										},
									},
								},
							},
							Containers: []corev1.Container{
								{
									Env: []corev1.EnvVar{
										{
											Name:  "ROUTER_CANONICAL_HOSTNAME",
											Value: "example.com",
										},
										{
											Name:  "ROUTER_USE_PROXY_PROTOCOL",
											Value: "false",
										},
										{
											Name:  "ROUTER_ALLOW_WILDCARD_ROUTES",
											Value: "false",
										},
										{
											Name:  "ROUTE_LABELS",
											Value: "foo=bar",
										},
										{
											Name:  "ROUTER_HTTP_RESPONSE_HEADERS",
											Value: "X-Frame-Options%3ADENY%3ASet%2CX-XSS-Protection%3A1%253Bmode%253Dblock%3ASet%2Cx-forwarded-client-cert%3A%2525%257B%252BQ%257D%255Bssl_c_der%252Cbase64%255D%3ASet%2CX-Frame-Options%3ADelete%2CX-XSS-Protection%3ADelete",
										},
										{
											Name:  "ROUTER_HTTP_REQUEST_HEADERS",
											Value: "Accept%3Atext%252Fplain%252C%2Btext%252Fhtml%3ASet%2CAccept-Encoding%3ADelete",
										},
									},
									Image: "openshift/origin-cluster-ingress-operator:v4.0",
									LivenessProbe: &corev1.Probe{
										ProbeHandler: corev1.ProbeHandler{
											HTTPGet: &corev1.HTTPGetAction{
												Path: "/healthz",
												Port: intstr.IntOrString{
													IntVal: int32(1936),
												},
											},
										},
									},
									ReadinessProbe: &corev1.Probe{
										ProbeHandler: corev1.ProbeHandler{
											HTTPGet: &corev1.HTTPGetAction{
												Path: "/healthz/ready",
												Port: intstr.IntOrString{
													IntVal: int32(1936),
												},
											},
										},
									},
									StartupProbe: &corev1.Probe{
										ProbeHandler: corev1.ProbeHandler{
											HTTPGet: &corev1.HTTPGetAction{
												Path: "/healthz",
												Port: intstr.IntOrString{
													IntVal: int32(1936),
												},
											},
										},
									},
									Resources: corev1.ResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceCPU:    resource.MustParse("25m"),
											corev1.ResourceMemory: resource.MustParse("64Mi"),
										},
									},
									Ports: []corev1.ContainerPort{
										{
											Name:          "http",
											ContainerPort: int32(80),
											Protocol:      corev1.ProtocolTCP,
										},
										{
											Name:          "https",
											ContainerPort: 443,
											Protocol:      corev1.ProtocolTCP,
										},
										{
											Name:          "metrics",
											ContainerPort: 1936,
											Protocol:      corev1.ProtocolTCP,
										},
									},
									SecurityContext: &corev1.SecurityContext{
										AllowPrivilegeEscalation: ptr.To(true),
										ReadOnlyRootFilesystem:   ptr.To(false),
									},
								},
							},
							InitContainers: []corev1.Container{
								{
									Image: "openshift/origin-cluster-ingress-operator-init:v4.0",
								},
								{
									Image: "openshift/haproxy-v28:v4.0",
									Resources: corev1.ResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceCPU:    resource.MustParse("100m"),
											corev1.ResourceMemory: resource.MustParse("256Mi"),
										},
									},
								},
							},
							Affinity: &corev1.Affinity{
								PodAffinity: &corev1.PodAffinity{
									PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
										{
											Weight: int32(100),
											PodAffinityTerm: corev1.PodAffinityTerm{
												TopologyKey: "kubernetes.io/hostname",
												LabelSelector: &metav1.LabelSelector{
													MatchExpressions: []metav1.LabelSelectorRequirement{
														{
															Key:      controller.ControllerDeploymentHashLabel,
															Operator: metav1.LabelSelectorOpNotIn,
															Values:   []string{"1"},
														},
														{
															Key:      controller.ControllerDeploymentLabel,
															Operator: metav1.LabelSelectorOpIn,
															Values:   []string{"default"},
														},
													},
												},
											},
										},
									},
								},
								PodAntiAffinity: &corev1.PodAntiAffinity{
									RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
										{
											TopologyKey: "kubernetes.io/hostname",
											LabelSelector: &metav1.LabelSelector{
												MatchExpressions: []metav1.LabelSelectorRequirement{
													{
														Key:      controller.ControllerDeploymentHashLabel,
														Operator: metav1.LabelSelectorOpIn,
														Values:   []string{"1"},
													},
													{
														Key:      controller.ControllerDeploymentLabel,
														Operator: metav1.LabelSelectorOpIn,
														Values:   []string{"default"},
													},
												},
											},
										},
									},
								},
								NodeAffinity: &corev1.NodeAffinity{
									RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
										NodeSelectorTerms: []corev1.NodeSelectorTerm{{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      controller.RemoteWorkerLabel,
													Operator: corev1.NodeSelectorOpNotIn,
													Values:   []string{""},
												},
												// this match expression was added only for ordering change test case
												{
													Key:      controller.ControllerDeploymentHashLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{"1"},
												},
											},
										}},
									},
								},
							},
							Tolerations: []corev1.Toleration{toleration, otherToleration},
							TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
								MaxSkew:           int32(1),
								TopologyKey:       "topology.kubernetes.io/zone",
								WhenUnsatisfiable: corev1.ScheduleAnyway,
								LabelSelector: &metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      controller.ControllerDeploymentHashLabel,
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{"default"},
										},
									},
								},
							}},
						},
					},
					Replicas: &nineteen,
				},
			}
			current := original.DeepCopy()
			mutated := original.DeepCopy()
			if tc.mutateCurr != nil {
				tc.mutateCurr(current)
			}
			if tc.mutate != nil {
				tc.mutate(mutated)
			}
			changed, updated := deploymentConfigChanged(current, mutated)
			if changed != tc.expect {
				t.Errorf("expect deploymentConfigChanged to be %t, got %t", tc.expect, changed)
			} else if changed {
				if updatedChanged, _ := deploymentConfigChanged(current, updated); !updatedChanged {
					t.Error("deploymentConfigChanged reported changes but did not make any update")
				}
				if changedAgain, _ := deploymentConfigChanged(mutated, updated); changedAgain {
					t.Error("deploymentConfigChanged does not behave as a fixed point function")
				}
			}
			if tc.assert != nil {
				tc.assert(t, updated)
			}
		})
	}
}

func Test_durationToHAProxyTimespec(t *testing.T) {
	testCases := []struct {
		inputDuration  time.Duration
		expectedOutput string
	}{
		// A value below the minimum 0s returns 0s
		{-1, "0s"},

		// Values above the maximum 2147483647ms return 2147483647ms
		{2147489999 * time.Millisecond, "2147483647ms"},
		{2147483647009 * time.Microsecond, "2147483647ms"},
		{720 * time.Hour, "2147483647ms"},

		// A value less than a millisecond should return microseconds
		{10 * time.Microsecond, "10us"},

		// A value that would return fractional milliseconds should return microseconds
		{500 * time.Microsecond, "500us"},
		{1500 * time.Microsecond, "1500us"},

		// A value that would return fractional seconds should return milliseconds
		{time.Duration(1.5 * float64(time.Second)), "1500ms"},

		// Values that can be converted to the next higher time unit should be converted
		{2000 * time.Microsecond, "2ms"},
		{1000 * time.Millisecond, "1s"},
		{60 * time.Second, "1m"},
		{120 * time.Minute, "2h"},

		{0, "0s"},
		{100 * time.Millisecond, "100ms"},
		{1500 * time.Millisecond, "1500ms"},
		{10 * time.Second, "10s"},
		{90 * time.Second, "90s"},
		{2 * time.Minute, "2m"},
		{75 * time.Minute, "75m"},
		{48 * time.Hour, "48h"},
	}
	for _, tc := range testCases {
		output := durationToHAProxyTimespec(tc.inputDuration)
		if output != tc.expectedOutput {
			t.Errorf("Expected %q, got %q", tc.expectedOutput, output)
		}
	}
}

func Test_capReloadIntervalValue(t *testing.T) {
	testCases := []struct {
		inputDuration  time.Duration
		expectedOutput time.Duration
	}{
		// Values below the minimum 1s returns 1s.
		{20 * time.Nanosecond, 1 * time.Second},
		{5 * time.Microsecond, 1 * time.Second},
		{1 * time.Millisecond, 1 * time.Second},
		{-1, 1 * time.Second},

		// Values above the maximum 120s returns 120s.
		{6 * time.Minute, 120 * time.Second},
		{1 * time.Hour, 120 * time.Second},
		{365 * time.Second, 120 * time.Second},

		// Values in the allowed range returns itself (i.e. between 1s and 120s).
		{1 * time.Minute, 1 * time.Minute},
		{2 * time.Minute, 2 * time.Minute},
		{1 * time.Second, 1 * time.Second},
		{20 * time.Second, 20 * time.Second},

		// Value of 0 returns default of 5s.
		{0, 5 * time.Second},
	}
	for _, tc := range testCases {
		output := capReloadIntervalValue(tc.inputDuration)
		if output != tc.expectedOutput {
			t.Errorf("Expected %q, got %q", tc.expectedOutput, output)
		}
	}
}

func Test_GetMIMETypes(t *testing.T) {
	testCases := []struct {
		mimeArrayInput []operatorv1.CompressionMIMEType
		expectedOutput string
	}{
		{nil, ""},
		{[]operatorv1.CompressionMIMEType{"text/html", "application/json"}, "text/html application/json"},
		{[]operatorv1.CompressionMIMEType{"text/html", "image/svg+xml"}, "text/html image/svg+xml"},
		{[]operatorv1.CompressionMIMEType{"text/html", "image/\x7F"}, "text/html image/\x7F"},
		// the input quotes a string with an embedded space
		{[]operatorv1.CompressionMIMEType{"text/html", "text/css; charset=utf-8"}, "text/html \"text/css; charset=utf-8\""},
		// the input escapes a doublequote with \ for an usual string like text/xx"xx.  We expect " to be \" in the output
		{[]operatorv1.CompressionMIMEType{"text/html", `text/xx"xx`}, `text/html "text/xx\"xx"`},
		// the input escapes a literal \ with a \.  We expect this to be \ before each literal \, and \ before a ' or " in the output
		{[]operatorv1.CompressionMIMEType{"text/html", ` '<>@,\;:"[]?.`}, `text/html " \'<>@,\\;:\"[]?."`},
		// the input doesn't escape special characters other than a space, \, ', or "
		{[]operatorv1.CompressionMIMEType{"text/html", "<>@,;:[]?."}, "text/html <>@,;:[]?."},
	}
	for _, tc := range testCases {
		output := GetMIMETypes(tc.mimeArrayInput)
		if strings.Join(output, " ") != tc.expectedOutput {
			t.Errorf("Expected %s, got %s", tc.expectedOutput, output)
		}
	}
}

func TestDesiredRouterDeploymentDefaultPlacement(t *testing.T) {
	var (
		workerNodeSelector = map[string]string{
			"kubernetes.io/os":               "linux",
			"node-role.kubernetes.io/worker": "",
		}
		controlPlaneNodeSelector = map[string]string{
			"kubernetes.io/os":               "linux",
			"node-role.kubernetes.io/master": "",
		}
		highlyAvailableTopologyReplicas = int32(2)
		singleReplicaTopologyReplicas   = int32(1)
	)

	testCases := []struct {
		name                 string
		ingressConfig        *configv1.Ingress
		infraConfig          *configv1.Infrastructure
		expectedNodeSelector map[string]string
		expectedReplicas     int32
	}{
		{
			name:          "empty ingress/infra config",
			ingressConfig: &configv1.Ingress{},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
		{
			name:          "empty ingress, single/single topologies",
			ingressConfig: &configv1.Ingress{},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.SingleReplicaTopologyMode,
					ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     singleReplicaTopologyReplicas,
		},
		{
			name:          "empty ingress, high/single topologies",
			ingressConfig: &configv1.Ingress{},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
					ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
		{
			name:          "empty ingress, single/high topologies",
			ingressConfig: &configv1.Ingress{},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.SingleReplicaTopologyMode,
					ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     singleReplicaTopologyReplicas,
		},
		{
			name:          "empty ingress, high/high topologies",
			ingressConfig: &configv1.Ingress{},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
					ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
		{
			name: "worker default ingress, single/single topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementWorkers,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.SingleReplicaTopologyMode,
					ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     singleReplicaTopologyReplicas,
		},
		{
			name: "worker default ingress, high/single topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementWorkers,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
					ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
		{
			name: "worker default ingress, single/high topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementWorkers,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.SingleReplicaTopologyMode,
					ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     singleReplicaTopologyReplicas,
		},
		{
			name: "worker default ingress, high/high topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementWorkers,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
					ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: workerNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
		{
			name: "control-plane default ingress, single/single topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementControlPlane,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.SingleReplicaTopologyMode,
					ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: controlPlaneNodeSelector,
			expectedReplicas:     singleReplicaTopologyReplicas,
		},
		{
			name: "control-plane default ingress, high/single topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementControlPlane,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
					ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: controlPlaneNodeSelector,
			expectedReplicas:     singleReplicaTopologyReplicas,
		},
		{
			name: "control-plane default ingress, single/high topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementControlPlane,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.SingleReplicaTopologyMode,
					ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: controlPlaneNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
		{
			name: "control-plane default ingress, high/high topologies",
			ingressConfig: &configv1.Ingress{
				Status: configv1.IngressStatus{
					DefaultPlacement: configv1.DefaultPlacementControlPlane,
				},
			},
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{
					InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
					ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.AWSPlatformType,
					},
				},
			},
			expectedNodeSelector: controlPlaneNodeSelector,
			expectedReplicas:     highlyAvailableTopologyReplicas,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				ic = &operatorv1.IngressController{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
					},
					Spec: operatorv1.IngressControllerSpec{},
					Status: operatorv1.IngressControllerStatus{
						EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
							Type: operatorv1.PrivateStrategyType,
						},
					},
				}
				ingressControllerImage = "quay.io/openshift/router:latest"
				apiConfig              = &configv1.APIServer{}
				networkConfig          = &configv1.Network{}
			)

			// This value does not matter in the context of this test, just use a dummy value
			dummyProxyNeeded := true

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, tc.ingressConfig, tc.infraConfig, apiConfig, networkConfig, nil, dummyProxyNeeded, false, nil, &configv1.Proxy{})
			if err != nil {
				t.Error(err)
			}

			expectedReplicas := tc.expectedReplicas
			if !reflect.DeepEqual(deployment.Spec.Replicas, &expectedReplicas) {
				t.Errorf("expected replicas to be %v, got %v", expectedReplicas, *deployment.Spec.Replicas)
			}

			if !reflect.DeepEqual(deployment.Spec.Template.Spec.NodeSelector, tc.expectedNodeSelector) {
				t.Errorf("expected node selector to be %v, got %v", tc.expectedNodeSelector, deployment.Spec.Template.Spec.NodeSelector)
			}
		})
	}

}

func TestDesiredRouterDeploymentRouterExternalCertificate(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, _, clusterProxyConfig := getRouterDeploymentComponents(t)

	deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, false, false, nil, clusterProxyConfig)
	if err != nil {
		t.Fatalf("invalid router Deployment: %v", err)
	}

	// Verify that router external certificate env var is set to true.
	expectedEnv := []envData{
		{"ROUTER_ENABLE_EXTERNAL_CERTIFICATE", true, "true"},
	}

	if err := checkDeploymentEnvironment(t, deployment, expectedEnv); err != nil {
		t.Error(err)
	}

	checkDeploymentHasEnvSorted(t, deployment)
}

// Test_IdleConnectionTerminationPolicy validates that the ingress
// controller correctly sets the ROUTER_IDLE_CLOSE_ON_RESPONSE
// environment variable based on the setting of the
// IngressController's IdleConnectionTerminationPolicy.
func Test_IdleConnectionTerminationPolicy(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	for _, tc := range []struct {
		name                string
		policy              operatorv1.IngressControllerConnectionTerminationPolicy
		expectEnvVarPresent bool
		expectedEnvVarValue string
	}{{
		name:                "IdleConnectionTerminationPolicy is Deferred",
		policy:              operatorv1.IngressControllerConnectionTerminationPolicyDeferred,
		expectEnvVarPresent: true,
		expectedEnvVarValue: "true",
	}, {
		name:                "IdleConnectionTerminationPolicy is not set",
		policy:              "",
		expectEnvVarPresent: false,
		expectedEnvVarValue: "",
	}, {
		name:                "IdleConnectionTerminationPolicy is Immediate (default)",
		policy:              operatorv1.IngressControllerConnectionTerminationPolicyImmediate,
		expectEnvVarPresent: false,
		expectedEnvVarValue: "",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			ic.Spec.IdleConnectionTerminationPolicy = tc.policy

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
			if err != nil {
				t.Fatalf("failed to generate desired router Deployment: %v", err)
			}

			expectedEnv := []envData{{
				name:          "ROUTER_IDLE_CLOSE_ON_RESPONSE",
				expectPresent: tc.expectEnvVarPresent,
				expectedValue: tc.expectedEnvVarValue,
			}}

			if err := checkDeploymentEnvironment(t, deployment, expectedEnv); err != nil {
				t.Errorf("environment variable check failed: %v", err)
			}

			checkDeploymentHasEnvSorted(t, deployment)
		})
	}
}

// Test_ClosedClientConnectionPolicy validates that the ingress
// controller correctly sets the ROUTER_ABORT_ON_CLOSE
// environment variable based on the setting of the
// IngressController's ClosedClientConnectionPolicy.
func Test_ClosedClientConnectionPolicy(t *testing.T) {
	ic, ingressConfig, infraConfig, apiConfig, networkConfig, proxyNeeded, clusterProxyConfig := getRouterDeploymentComponents(t)

	for _, tc := range []struct {
		name                string
		policy              operatorv1.IngressControllerClosedClientConnectionPolicy
		expectEnvVarPresent bool
		expectedEnvVarValue string
	}{{
		name:                "ClosedClientConnectionPolicy is Abort",
		policy:              operatorv1.IngressControllerClosedClientConnectionPolicyAbort,
		expectEnvVarPresent: true,
		expectedEnvVarValue: "true",
	}, {
		name:                "ClosedClientConnectionPolicy is not set",
		policy:              "",
		expectEnvVarPresent: false,
		expectedEnvVarValue: "",
	}, {
		name:                "ClosedClientConnectionPolicy is Continue (default)",
		policy:              operatorv1.IngressControllerClosedClientConnectionPolicyContinue,
		expectEnvVarPresent: false,
		expectedEnvVarValue: "",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			ic.Spec.ClosedClientConnectionPolicy = tc.policy

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, ingressConfig, infraConfig, apiConfig, networkConfig, nil, proxyNeeded, false, nil, clusterProxyConfig)
			if err != nil {
				t.Fatalf("failed to generate desired router Deployment: %v", err)
			}

			expectedEnv := []envData{{
				name:          "ROUTER_ABORT_ON_CLOSE",
				expectPresent: tc.expectEnvVarPresent,
				expectedValue: tc.expectedEnvVarValue,
			}}

			if err := checkDeploymentEnvironment(t, deployment, expectedEnv); err != nil {
				t.Errorf("environment variable check failed: %v", err)
			}

			checkDeploymentHasEnvSorted(t, deployment)
		})
	}
}

// TestDesiredRouterDeploymentTLSGroups verifies that desiredRouterDeployment
// sets ROUTER_CURVES correctly for both default and explicit group
// configurations, including proper FIPS filtering in both cases.
func TestDesiredRouterDeploymentTLSGroups(t *testing.T) {
	testCases := []struct {
		name           string
		fipsEnabled    bool
		explicitGroups []configv1.TLSGroup // nil means no Custom profile; non-nil (even empty) sets a Custom profile
		expectedEnv    []envData
	}{
		// ── Pre-defined profile type (Old, Intermediate, Modern) ────────────
		// Modern, Intermediate, and Old profiles all have the same pre-defined
		// groups:
		//	TLSGroupX25519MLKEM768,
		//	TLSGroupX25519,
		//	TLSGroupSecP256r1,
		//	TLSGroupSecP384r1,
		// The else-branch fallback (which also includes secp521r1) is only
		// reached when the TLSCurvePreferences feature gate is disabled and
		// Groups is absent entirely.
		{
			name:        "Pre-defined: Groups passed through when FIPS is not enabled",
			fipsEnabled: false,
			expectedEnv: []envData{
				{"ROUTER_CURVES", true, "X25519MLKEM768:X25519:secp256r1:secp384r1"},
			},
		},
		{
			name:        "Pre-defined: groups are filtered when FIPS is enabled",
			fipsEnabled: true,
			expectedEnv: []envData{
				// X25519MLKEM768 and X25519 are filtered; PQ hybrids are prepended.
				{"ROUTER_CURVES", true, "SecP256r1MLKEM768:SecP384r1MLKEM1024:secp256r1:secp384r1"},
			},
		},
		// ── Custom groups (Custom TLS profile) ────────────────────────────
		{
			name:        "Custom groups: groups passed through unchanged when FIPS is not enabled",
			fipsEnabled: false,
			explicitGroups: []configv1.TLSGroup{
				configv1.TLSGroupX25519MLKEM768,
				configv1.TLSGroupX25519,
				configv1.TLSGroupSecP256r1,
			},
			expectedEnv: []envData{
				{"ROUTER_CURVES", true, "X25519MLKEM768:X25519:secp256r1"},
			},
		},
		{
			name:        "Custom Groups: non-FIPS groups filtered out when FIPS is enabled",
			fipsEnabled: true,
			explicitGroups: []configv1.TLSGroup{
				configv1.TLSGroupX25519MLKEM768,
				configv1.TLSGroupX25519,
				configv1.TLSGroupSecP256r1,
				configv1.TLSGroupSecP384r1,
			},
			expectedEnv: []envData{
				// X25519MLKEM768 and X25519 are non-FIPS; PQ hybrids are prepended to remainder.
				{"ROUTER_CURVES", true, "SecP256r1MLKEM768:SecP384r1MLKEM1024:secp256r1:secp384r1"},
			},
		},
		{
			name:        "Custom Groups: fall back to FIPS defaults when all explicit groups are non-FIPS",
			fipsEnabled: true,
			explicitGroups: []configv1.TLSGroup{
				configv1.TLSGroupX25519MLKEM768,
				configv1.TLSGroupX25519,
			},
			expectedEnv: []envData{
				// Entire list is non-FIPS; must fall back to SecP256r1MLKEM768:SecP384r1MLKEM1024:secp256r1:secp384r1:secp521r1.
				{"ROUTER_CURVES", true, "SecP256r1MLKEM768:SecP384r1MLKEM1024:secp256r1:secp384r1:secp521r1"},
			},
		},
		// ── Feature-gate disabled (Groups field absent) ──────────────────────
		{
			// When TLSCurvePreferences is disabled, Groups is absent from the
			// profile spec and the operator falls back to its own built-in
			// defaults, which include secp521r1 (P-521).
			name:           "Gate-disabled: operator built-in defaults include P-521 when FIPS is not enabled",
			fipsEnabled:    false,
			explicitGroups: []configv1.TLSGroup{}, // non-nil but empty → Custom profile with no groups
			expectedEnv: []envData{
				{"ROUTER_CURVES", true, "X25519MLKEM768:X25519:secp256r1:secp384r1:secp521r1"},
			},
		},
		{
			name:           "Gate-disabled: FIPS filters non-approved groups from built-in defaults",
			fipsEnabled:    true,
			explicitGroups: []configv1.TLSGroup{}, // non-nil but empty → Custom profile with no groups
			expectedEnv: []envData{
				// X25519MLKEM768 and X25519 filtered; PQ hybrids prepended to remainder.
				{"ROUTER_CURVES", true, "SecP256r1MLKEM768:SecP384r1MLKEM1024:secp256r1:secp384r1:secp521r1"},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ic := &operatorv1.IngressController{
				Status: operatorv1.IngressControllerStatus{
					EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
						Type: operatorv1.PrivateStrategyType,
					},
				},
			}
			if tc.explicitGroups != nil {
				ic.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{
					Type: configv1.TLSProfileCustomType,
					Custom: &configv1.CustomTLSProfile{
						TLSProfileSpec: configv1.TLSProfileSpec{
							Groups:        tc.explicitGroups,
							MinTLSVersion: configv1.VersionTLS12,
						},
					},
				}
			}

			wasFIPSEnabled := isFIPSEnabled
			// Restore the real value of isFIPSEnabled in case it is used by other tests.
			defer func() {
				isFIPSEnabled = wasFIPSEnabled
			}()
			// Use the temporary test case status of FIPS enablement for testing.
			isFIPSEnabled = tc.fipsEnabled

			deployment, err := desiredRouterDeployment(ic, &Config{IngressControllerImage: ingressControllerImage}, &configv1.Ingress{}, &configv1.Infrastructure{}, &configv1.APIServer{}, &configv1.Network{}, nil, false, false, nil, &configv1.Proxy{})
			if err != nil {
				t.Error(err)
			}

			if err := checkDeploymentEnvironment(t, deployment, tc.expectedEnv); err != nil {
				t.Error(err)
			}
		})
	}
}

// Test_detectFIPS verifies that detectFIPS correctly checks the FIPS_ENABLED
// environment variable if it is set and falls back to the
// /proc/sys/crypto/fips_enabled file.
func Test_detectFIPS(t *testing.T) {
	defer func() {
		lookupEnv = os.LookupEnv
		readFile = os.ReadFile
	}()

	var fipsEnabledEnvVar *string
	lookupEnv = func(name string) (string, bool) {
		switch name {
		case "FIPS_ENABLED":
			if fipsEnabledEnvVar == nil {
				return "", false
			} else {
				return *fipsEnabledEnvVar, true
			}
		default:
			t.Fatalf("unexpected argument for lookupEnv: %s", name)
			return "", false
		}
	}

	var fipsEnabledProcfsData []byte
	readFile = func(name string) ([]byte, error) {
		switch name {
		case "/proc/sys/crypto/fips_enabled":
			return fipsEnabledProcfsData, nil
		default:
			t.Fatalf("unexpected argument for readFile: %s", name)

			return fipsEnabledProcfsData, nil
		}
	}

	testCases := []struct {
		name        string
		envVarValue *string
		procfsData  []byte
		expected    bool
	}{{
		name:        `expect false if no env var and procfs has "0"`,
		envVarValue: nil,
		procfsData:  []byte{'0'},
		expected:    false,
	}, {
		name:        `expect true if no env var and procfs has "1"`,
		envVarValue: nil,
		procfsData:  []byte{'1'},
		expected:    true,
	}, {
		name:        `expect false if env var has "false"`,
		envVarValue: ptr.To("false"),
		procfsData:  []byte{'1'},
		expected:    false,
	}, {
		name:        `expect true if env var has "true"`,
		envVarValue: ptr.To("true"),
		procfsData:  []byte{'1'},
		expected:    true,
	}, {
		name:        `expect false if env var is empty and procfs has "0"`,
		envVarValue: ptr.To(""),
		procfsData:  []byte{'0'},
		expected:    false,
	}, {
		name:        `expect true if env var is empty and procfs has "1"`,
		envVarValue: ptr.To(""),
		procfsData:  []byte{'1'},
		expected:    true,
	}, {
		name:        `expect false if env var has garbage and procfs has "0"`,
		envVarValue: ptr.To("garbage"),
		procfsData:  []byte{'0'},
		expected:    false,
	}, {
		name:        `expect true if env var has garbage and procfs has "1"`,
		envVarValue: ptr.To("garbage"),
		procfsData:  []byte{'1'},
		expected:    true,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fipsEnabledEnvVar = tc.envVarValue
			fipsEnabledProcfsData = tc.procfsData
			assert.Equal(t, tc.expected, detectFIPS())
		})
	}
}
