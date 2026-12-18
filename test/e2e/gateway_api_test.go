//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	iov1 "github.com/openshift/api/operatoringress/v1"
	routev1client "github.com/openshift/client-go/route/clientset/versioned"
	operatorclient "github.com/openshift/cluster-ingress-operator/pkg/operator/client"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	util "github.com/openshift/cluster-ingress-operator/pkg/util"
	"github.com/openshift/library-go/test/library/metrics"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	condutils "k8s.io/apimachinery/pkg/api/meta"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// The expected OSSM subscription name.
	expectedSubscriptionName = "servicemeshoperator3"
	// The expected OSSM catalog source name.
	expectedCatalogSourceName = "redhat-operators"
	// The expected catalog source namespace.
	expectedCatalogSourceNamespace = "openshift-marketplace"
	// The test gateway name used in multiple places.
	testGatewayName = "test-gateway"
	// gwapiCRDVAPName is the name of the ingress operator's Validating Admission Policy (VAP).
	gwapiCRDVAPName = "openshift-ingress-operator-gatewayapi-crd-admission"
)

var crdNames = []string{
	"gatewayclasses.gateway.networking.k8s.io",
	"gateways.gateway.networking.k8s.io",
	"grpcroutes.gateway.networking.k8s.io",
	"httproutes.gateway.networking.k8s.io",
	"referencegrants.gateway.networking.k8s.io",
	"backendtlspolicies.gateway.networking.k8s.io",
	"listenersets.gateway.networking.k8s.io",
	"tcproutes.gateway.networking.k8s.io",
	"tlsroutes.gateway.networking.k8s.io",
	"udproutes.gateway.networking.k8s.io",
}

// List of Istio CRDs for testing installation and ownership.
var istioCRDNames = []string{
	// extensions.istio.io
	"wasmplugins.extensions.istio.io",
	// networking.istio.io
	"destinationrules.networking.istio.io",
	"envoyfilters.networking.istio.io",
	"gateways.networking.istio.io",
	"proxyconfigs.networking.istio.io",
	"serviceentries.networking.istio.io",
	"sidecars.networking.istio.io",
	"virtualservices.networking.istio.io",
	"workloadentries.networking.istio.io",
	"workloadgroups.networking.istio.io",
	// security.istio.io
	"authorizationpolicies.security.istio.io",
	"peerauthentications.security.istio.io",
	"requestauthentications.security.istio.io",
	// telemetry.istio.io
	"telemetries.telemetry.istio.io",
}

var testCRDNames = []string{
	"tests.gateway.networking.k8s.io",
}

// Global variables for testing.
// The default route name to be constructed.
var defaultRoutename = ""

// If the Gateway API feature gate is enabled, run a series of tests in order
// to validate if Gateway API resources are available, objects can be created
// successfully and also work properly, and that the Istio installation was
// successful.
// NOTE: do not change the name of the test.  If new tests are added while the
// feature gate is still in effect, preface the test names with "TestGatewayAPI"
// so that they run via the openshift/release test configuration.
func TestGatewayAPI(t *testing.T) {

	gatewayAPIWithoutOLMEnabled, err := isFeatureGateEnabled(features.FeatureGateGatewayAPIWithoutOLM)
	if err != nil {
		t.Fatalf("error checking without olm feature gate enabled status: %v", err)
	}

	gatewayAPIManagementModeFGEnabled, err := isFeatureGateEnabled(features.FeatureGateGatewayAPIManagementMode)
	if err != nil {
		t.Fatalf("error checking GatewayAPIManagementMode feature gate enabled status: %v", err)
	}

	ingressesAPIExists, err := crdExists(t, apiExtensionClient, "ingresses.operator.openshift.io")
	if err != nil {
		t.Fatalf("error verifying if ManagementMode CRD exists: %v", err)
	}

	// Defer the cleanup of the test gateway.
	t.Cleanup(func() {
		testGateway := gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: testGatewayName, Namespace: operatorcontroller.DefaultOperandNamespace}}
		if err := kclient.Delete(context.TODO(), &testGateway); err != nil {
			if errors.IsNotFound(err) {
				return
			}
			t.Errorf("failed to delete gateway %q: %v", testGateway.Name, err)
		}
		// TODO: Uninstall OSSM after test is completed.
	})

	t.Run("testGatewayAPIResources", testGatewayAPIResources)
	t.Run("testGatewayAPIObjects", testGatewayAPIObjects)
	t.Run("testGatewayAPIManualDeployment", testGatewayAPIManualDeployment)
	if gatewayAPIWithoutOLMEnabled {
		t.Run("testGatewayAPIIstioInstallationSailLibrary", testGatewayAPIIstioInstallationSailLibrary)
		t.Run("testGatewayAPIManagedProfileClusterIP", testGatewayAPIManagedProfileClusterIP)
		t.Run("testGatewayAPIManagedProfileVAPProtection", testGatewayAPIManagedProfileVAPProtection)
		t.Run("testGatewayAPIManagedProfilesLifecycle", testGatewayAPIManagedProfilesLifecycle)
	} else {
		t.Run("testGatewayAPIIstioInstallationOLM", testGatewayAPIIstioInstallationOLM)
	}
	t.Run("testGatewayAPIDNS", testGatewayAPIDNS)
	t.Run("testGatewayAPIDNSListenerUpdate", testGatewayAPIDNSListenerUpdate)
	t.Run("testGatewayAPIDNSListenerWithNoHostname", testGatewayAPIDNSListenerWithNoHostname)
	t.Run("testGatewayAPIInfrastructureAnnotations", testGatewayAPIInfrastructureAnnotations)
	t.Run("testGatewayAPIInternalLoadBalancer", testGatewayAPIInternalLoadBalancer)
	t.Run("testGatewayAPIResourcesProtection", testGatewayAPIResourcesProtection)
	t.Run("testGatewayAPIRBAC", testGatewayAPIRBAC)
	t.Run("testGatewayAPITCPRoute", testGatewayAPITCPRoute)
	t.Run("testGatewayAPIListenerSetSupport", testGatewayAPIListenerSetSupport)
	t.Run("testGatewayAPIListenerSetAllowedListeners", testGatewayAPIListenerSetAllowedListeners)
	t.Run("testGatewayAPIListenerSetAllowedRoutes", testGatewayAPIListenerSetAllowedRoutes)
	t.Run("testGatewayAPIListenerSetDNSResolution", testGatewayAPIListenerSetDNSResolution)
	t.Run("testGatewayAPIListenerSetLongestMatchingSNI", testGatewayAPIListenerSetLongestMatchingSNI)
	t.Run("testGatewayAPIListenerSetConflictedConditions", testGatewayAPIListenerSetConflictedConditions)
	if !gatewayAPIManagementModeFGEnabled {
		t.Run("testOperatorDegradedCondition", testOperatorDegradedCondition)
	}
	t.Run("testGatewayOpenshiftConditions", testGatewayOpenshiftConditions)
	if gatewayAPIManagementModeFGEnabled && ingressesAPIExists {
		t.Run("testGatewayAPIManagementModeDefault", testGatewayAPIManagementModeDefault)
		t.Run("testGatewayAPIManagementModeMetrics", testGatewayAPIManagementModeMetrics)
		t.Run("testGatewayAPIManagementModeCRDCompliance", testGatewayAPIManagementModeCRDCompliance)
		t.Run("testGatewayAPIManagementModeUnmanaged", testGatewayAPIManagementModeUnmanaged)
		t.Run("testGatewayAPIManagementModeTakeover", testGatewayAPIManagementModeTakeover)
	}
	if gatewayAPIWithoutOLMEnabled {
		t.Run("testGatewayAPIIstioUninstallSailLibrary", testGatewayAPIIstioUninstallSailLibrary)
	}

}

// testGatewayAPIResources tests that Gateway API Custom Resource Definitions are available.
// It specifically verifies that when the GatewayAPI feature gate is enabled, that the Gateway API
// CRDs are created.
// It also deletes and ensure the CRDs are recreated.
func testGatewayAPIResources(t *testing.T) {
	// Make sure all the *.gateway.networking.k8s.io CRDs are available since the FeatureGate is enabled.
	ensureCRDs(t)

	// Verify that all Gateway API CRDs on the cluster are in our test list.
	assertAllGatewayAPICRDsCovered(t, crdNames)

	// Deleting CRDs to ensure they gets recreated again
	deleteCRDs(t)

	// Make sure all the *.gateway.networking.k8s.io CRDs are available since they should be recreated after manual deletion.
	ensureCRDs(t)

	// CVO previously managed the admission policy and binding; CIO now manages
	// them, so verify that CIO reconciles both resources after deletion.
	if err := assertAdmissionPolicyRecreated(t); err != nil {
		t.Fatalf("failed to verify admission policy and binding recreation: %v", err)
	}
}

// testGatewayAPIIstioInstallationOLM verifies that once the gatewayclass is
// created, the following operations are completed automatically and
// successfully:
//
//   - The required Subscription and CatalogSource are created.
//
//   - The OSSM operator is installed successfully, and it reports status
//     Running and Ready.
//
//   - Istiod is installed successfully and has status Running and Ready.
//
//   - The Istio CR is created successfully.
//
//   - If the Istio and Subscription CRs are deleted, they are recreated
//     automatically.
func testGatewayAPIIstioInstallationOLM(t *testing.T) {
	t.Log("Checking for the Subscription...")
	if err := assertSubscription(t, openshiftOperatorsNamespace, expectedSubscriptionName); err != nil {
		t.Fatalf("failed to find expected Subscription %s: %v", expectedSubscriptionName, err)
	}
	t.Log("Checking for the CatalogSource...")
	if err := assertCatalogSource(t, expectedCatalogSourceNamespace, expectedCatalogSourceName); err != nil {
		t.Fatalf("failed to find expected CatalogSource %s: %v", expectedCatalogSourceName, err)
	}
	t.Log("Checking for the OSSM operator deployment and pods...")
	if err := assertOSSMOperator(t); err != nil {
		t.Fatalf("failed to find expected Istio operator: %v", err)
	}
	t.Log("Checking for the Istiod pods...")
	if err := assertIstiodControlPlane(t); err != nil {
		t.Fatalf("failed to find expected Istiod control plane: %v", err)
	}
	t.Log("Checking for the Istio CR...")
	if err := assertIstio(t); err != nil {
		t.Fatalf("failed to find expected Istio: %v", err)
	}
	t.Log("Deleting the Istio CR...")
	if err := deleteExistingIstio(t); err != nil {
		t.Fatalf("failed to delete existing Istio: %v", err)
	}
	t.Log("Checking that the Istio CR gets recreated...")
	if err := assertIstio(t); err != nil {
		t.Fatalf("failed to find expected Istio: %v", err)
	}
	t.Log("Deleting the Subscription...")
	if err := deleteExistingSubscription(t, openshiftOperatorsNamespace, expectedSubscriptionName); err != nil {
		t.Fatalf("failed to delete existing Subscription %s: %v", expectedSubscriptionName, err)
	}
	t.Log("Checking that the Subscription gets recreated...")
	if err := assertSubscription(t, openshiftOperatorsNamespace, expectedSubscriptionName); err != nil {
		t.Fatalf("failed to find expected Subscription %s: %v", expectedSubscriptionName, err)
	}
}

// testGatewayAPIIstioInstallationSailLibrary verifies that when using the Sail
// Library installation path (without OLM), the following operations are
// completed automatically and successfully:
//
//   - Istiod is installed successfully and has status Running and Ready.
//
//   - Istio CRDs are installed and owned by CIO.
//
//   - The GatewayClass has the sail library finalizer.
//
//   - The GatewayClass has ControllerInstalled and CRDsReady status conditions.
//
//   - No Subscription exists (unlike the OLM path).
//
//   - No Istio CR exists (unlike the OLM path).
func testGatewayAPIIstioInstallationSailLibrary(t *testing.T) {
	t.Log("Checking for the Istiod pods...")
	if err := assertIstiodControlPlane(t); err != nil {
		t.Fatalf("failed to find expected Istiod control plane: %v", err)
	}
	t.Log("Validating Istio CRDs are installed...")
	if err := assertIstioCRDs(t); err != nil {
		t.Fatalf("failed to validate Istio CRDs: %v", err)
	}
	t.Log("Checking that GatewayClass has the sail library finalizer...")
	if err := assertGatewayClassFinalizer(t, "openshift-default"); err != nil {
		t.Fatalf("GatewayClass does not have expected finalizer: %v", err)
	}
	t.Log("Checking that GatewayClass has required status conditions...")
	if err := assertGatewayClassConditions(t, "openshift-default"); err != nil {
		t.Fatalf("GatewayClass does not have expected conditions: %v", err)
	}
	t.Log("Verifying that no OLM Subscription exists...")
	if err := assertNoSubscription(t, openshiftOperatorsNamespace, expectedSubscriptionName); err != nil {
		t.Fatalf("unexpected OLM Subscription found: %v", err)
	}
	t.Log("Verifying that no Istio CR exists...")
	if err := assertNoIstio(t); err != nil {
		t.Fatalf("unexpected Istio CR found: %v", err)
	}
	t.Log("Checking managed GatewayClass profiles and ConfigMap defaults...")
	if err := assertManagedGatewayClassProfiles(t); err != nil {
		t.Fatalf("managed GatewayClass profiles are not installed: %v", err)
	}
}

// testGatewayAPIIstioUninstallSailLibrary verifies that when the GatewayClass
// is deleted, Istio is fully uninstalled via the Sail Library.
func testGatewayAPIIstioUninstallSailLibrary(t *testing.T) {
	t.Log("Deleting the GatewayClass openshift-default...")
	gwc := &gatewayapiv1.GatewayClass{}
	gwc.Name = "openshift-default"
	if err := kclient.Delete(context.Background(), gwc); err != nil {
		t.Fatalf("failed to delete GatewayClass: %v", err)
	}
	t.Log("Waiting for managed GatewayClass profiles and ConfigMap defaults to be removed...")
	if err := assertManagedGatewayClassProfilesRemoved(t); err != nil {
		t.Fatalf("managed profiles were not removed: %v", err)
	}
	t.Log("Waiting for Istiod deployment to be removed...")
	if err := assertIstiodControlPlaneRemoved(t); err != nil {
		t.Fatalf("Istiod was not removed: %v", err)
	}
	t.Log("Verifying GatewayClass is deleted...")
	if err := assertGatewayClassDeleted(t, "openshift-default"); err != nil {
		t.Fatalf("GatewayClass was not deleted: %v", err)
	}
	t.Log("Verifying Istio CRDs still exist after uninstall...")
	if err := assertIstioCRDs(t); err != nil {
		t.Fatalf("Istio CRDs should persist after uninstall: %v", err)
	}
}

// testGatewayAPIManagedProfileClusterIP verifies fresh ClusterIP provisioning and transitions to the openshift-default GatewayClass and back.
func testGatewayAPIManagedProfileClusterIP(t *testing.T) {
	managedProfile, err := assertGatewayClassSuccessful(t, operatorcontroller.OpenShiftClusterIPGatewayClassName)
	require.NoError(t, err)

	// Provision the Gateway with the ClusterIP profile from the outset.
	namespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("managed-profile-clusterip-"))
	domain := namespace.Name + ".gws." + dnsConfig.Spec.BaseDomain
	hostname := "echo." + domain
	gateway, err := createGateway(t, managedProfile, namespace.Name, operatorcontroller.DefaultOperandNamespace, domain)
	require.NoError(t, err)
	t.Cleanup(func() {
		deleteWithRetryOnError(t, context.Background(), gateway, DefaultRetryTimeout)
	})

	// Attach a ready echo backend through an accepted HTTPRoute.
	_, err = createHttpRoute(t, namespace.Name, "echo", gateway.Namespace, hostname, "echo", gateway)
	require.NoError(t, err)
	backend := buildEchoReplicaSet("echo", namespace.Name)
	require.NoError(t, waitForReplicaSetReady(t, kclient, backend, DefaultRetryTimeout))
	clientPod := buildExecPod("client", namespace.Name, backend.Spec.Template.Spec.Containers[0].Image)
	require.NoError(t, createWithRetryOnError(t, t.Context(), clientPod, DefaultRetryTimeout))
	require.NoError(t, waitForPodReady(t, kclient, clientPod, DefaultRetryTimeout))

	// Verify the ClusterIP profile's Gateway is ready and reachable from inside the cluster.
	_, err = assertGatewaySuccessful(t, gateway.Namespace, gateway.Name)
	require.NoError(t, err)
	_, err = assertHttpRouteSuccessful(t, namespace.Name, "echo", gateway)
	require.NoError(t, err)
	clusterIPService, err := gatewayClassService(t, gateway, managedProfile.Name, corev1.ServiceTypeClusterIP)
	require.NoError(t, err)
	assertHttpRouteConnectionViaService(t, *clusterIPService, clientPod, hostname)

	// Verify the ClusterIP profile's Gateway does not have the LoadBalancerReady
	// and DNSReady conditions, which do not apply without a load balancer or DNS records.
	assertClusterIPGatewayConditionsAbsent(t, gateway)

	// Check that no DNSRecord exists for the Gateway: the ClusterIP profile never
	// publishes one, on any platform.
	require.NoError(t, assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: "*." + domain + ".", gatewayName: gateway.Name}: expectDNSRecordAbsent(),
	}))

	// Delete the Gateway's Service and verify Istio recreates it with the
	// managed profile's ClusterIP configuration.
	deleteGatewayService(t, clusterIPService)
	clusterIPService, err = gatewayClassService(t, gateway, managedProfile.Name, corev1.ServiceTypeClusterIP)
	require.NoError(t, err, "Istio did not recreate the Gateway Service with the managed profile's ClusterIP configuration")
	assertHttpRouteConnectionViaService(t, *clusterIPService, clientPod, hostname)

	// Change the GatewayClass to openshift-default and verify LoadBalancer traffic.
	_, err = assertGatewayClassSuccessful(t, operatorcontroller.OpenShiftDefaultGatewayClassName)
	require.NoError(t, err)
	require.NoError(t, updateGatewaySpecWithRetry(t, client.ObjectKeyFromObject(gateway), DefaultRetryTimeout, func(spec *gatewayapiv1.GatewaySpec) {
		spec.GatewayClassName = operatorcontroller.OpenShiftDefaultGatewayClassName
	}))
	loadBalancerService, err := gatewayClassService(t, gateway, operatorcontroller.OpenShiftDefaultGatewayClassName, corev1.ServiceTypeLoadBalancer)
	require.NoError(t, err)
	_, err = assertGatewaySuccessful(t, gateway.Namespace, gateway.Name)
	require.NoError(t, err)

	// Verify supported DNS publication for openshift-default.
	if isDNSManagementSupported(t) {
		require.NoError(t, assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
			{dnsName: "*." + domain + ".", gatewayName: gateway.Name}: expectDNSRecordPublished(),
		}))
	}

	// Manually delete the leftover Service that Istio created for the previous GatewayClass
	// and then verify traffic through the new service.
	deleteGatewayService(t, clusterIPService)
	assertHttpRouteConnectionViaService(t, *loadBalancerService, clientPod, hostname)

	// Switch back to openshift-clusterip GatewayClass.
	require.NoError(t, updateGatewaySpecWithRetry(t, client.ObjectKeyFromObject(gateway), DefaultRetryTimeout, func(spec *gatewayapiv1.GatewaySpec) {
		spec.GatewayClassName = operatorcontroller.OpenShiftClusterIPGatewayClassName
	}))
	clusterIPService, err = gatewayClassService(t, gateway, managedProfile.Name, corev1.ServiceTypeClusterIP)
	require.NoError(t, err)
	_, err = assertGatewaySuccessful(t, gateway.Namespace, gateway.Name)
	require.NoError(t, err)

	// Verify switching back to openshift-clusterip removes the stale
	// LoadBalancerReady and DNSReady conditions from the previous GatewayClass.
	assertClusterIPGatewayConditionsAbsent(t, gateway)

	// Verify switching back to openshift-clusterip removes stale DNSRecord from previous GatewayClass.
	require.NoError(t, assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: "*." + domain + ".", gatewayName: gateway.Name}: expectDNSRecordAbsent(),
	}))
	assertHttpRouteConnectionViaService(t, *clusterIPService, clientPod, hostname)
}

// testGatewayAPIObjects tests that Gateway API objects can be created successfully.
func testGatewayAPIObjects(t *testing.T) {
	// Create a test namespace that cleans itself up and sets up its own service account and role binding.
	ns := createNamespace(t, names.SimpleNameGenerator.GenerateName("test-e2e-gwapi-"))

	// Validate that Gateway API objects can be created.
	if err := ensureGatewayObjectCreation(t, ns); err != nil {
		t.Fatalf("failed to create one or more gateway object/s: %v", err)
	}

	// Wait for the Gateway API objects to reach a successful status.
	errs := ensureGatewayObjectSuccess(t, ns)
	if len(errs) > 0 {
		t.Errorf("failed to observe successful status of one or more gateway object/s: %v", strings.Join(errs, ","))
	} else {
		t.Log("gateway class, gateway, and http route created successfully")
	}
}

// testGatewayAPIManualDeployment verifies that Istio's "manual deployment"
// feature is not enabled (see
// <https://istio.io/latest/docs/tasks/traffic-management/ingress/gateway-api/#manual-deployment>).
// We only want Istio to allow "automated deployment" (see
// <https://istio.io/latest/docs/tasks/traffic-management/ingress/gateway-api/#automated-deployment>).
//
// When manual deployment is enabled, then Istio allows a gateway to use an
// existing service (for example, another gateway's service) by specifying that
// service in spec.addresses.  When a gateway using manual deployment specifies
// another gateway's service, the resulting behavior is effectively the same
// behavior as Gateway API's concept of gateway listener "merging" (see
// <https://github.com/kubernetes-sigs/gateway-api/blob/v1.2.1/apis/v1/gateway_types.go#L181-L182>).
//
// Gateway listener merging is underspecified in Gateway API and is not
// consistently implemented among Gateway API implementations, and so we do not
// want to allow it or any similar behavior (such as Istio's "manual
// deployment") until such a time as it is well defined, standard behavior.
// Instead, for the time being, we expect Istio to provision a service for a
// gateway ("automated deployment"), even if the gateway specifies some existing
// service in spec.addresses.
func testGatewayAPIManualDeployment(t *testing.T) {
	gatewayClass, err := createGatewayClass(t, "openshift-default", "openshift.io/gateway-controller/v1")
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gatewayName := types.NamespacedName{
		Name:      "manual-deployment",
		Namespace: "openshift-ingress",
	}
	// Use the router's internal service in order to ensure that the
	// referent exists.  Using an existing service isn't strictly necessary
	// in order to verify that Istio does not use manual deployment; if
	// manual deployment *is* enabled, Istio rejects the gateway if it
	// points to a non-existent referent.  However, using an existing
	// service more closely reflects the way that manual deployment *would*
	// be used if it were allowed.
	const existingServiceHostname = "router-internal-default.openshift-ingress.svc.cluster.local"
	gateway := gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayName.Name,
			Namespace: gatewayName.Namespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gatewayClass.Name),
			Addresses: []gatewayapiv1.GatewaySpecAddress{{
				Type:  ptr.To(gatewayapiv1.HostnameAddressType),
				Value: existingServiceHostname,
			}},
			Listeners: []gatewayapiv1.Listener{{
				Name:     "http",
				Hostname: ptr.To(gatewayapiv1.Hostname(fmt.Sprintf("*.manual-deployment.%s", dnsConfig.Spec.BaseDomain))),
				Port:     80,
				Protocol: "HTTP",
			}},
		},
	}
	t.Logf("Creating gateway %q...", gatewayName)
	if err := createWithRetryOnError(t, context.Background(), &gateway, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create gateway %v: %v", gatewayName, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Dumping gateway %q...", gatewayName)
			var gateway gatewayapiv1.Gateway
			if err := kclient.Get(context.Background(), gatewayName, &gateway); err != nil {
				t.Errorf("Failed to get gateway %v: %v", gatewayName, err)
			}
			t.Log(util.ToYaml(gateway))
		}
		if err := kclient.Delete(context.Background(), &gateway); err != nil {
			if !errors.IsNotFound(err) {
				t.Errorf("Failed to delete gateway %v: %v", gatewayName, err)
			}
		}
	})

	interval, timeout := 5*time.Second, 5*time.Minute
	t.Logf("Polling for up to %v to verify that the gateway is accepted...", timeout)
	if err := wait.PollUntilContextTimeout(t.Context(), interval, timeout, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, gatewayName, &gateway); err != nil {
			t.Logf("Failed to get gateway %v: %v; retrying...", gatewayName, err)

			return false, nil
		}

		for _, condition := range gateway.Status.Conditions {
			if condition.Type == string(gatewayapiv1.GatewayConditionAccepted) {
				t.Logf("Found %q status condition: %+v", gatewayapiv1.GatewayConditionAccepted, condition)

				if condition.Status == metav1.ConditionTrue {
					return true, nil
				}
			}
		}

		t.Logf("Observed that gateway %v is not yet accepted; retrying...", gatewayName)

		return false, nil
	}); err != nil {
		t.Errorf("Failed to observe the expected condition for gateway %v: %v", gatewayName, err)
	}

	serviceName := types.NamespacedName{
		Name:      fmt.Sprintf("%s-%s", gateway.Name, gatewayClass.Name),
		Namespace: gateway.Namespace,
	}
	var service corev1.Service
	t.Logf("Polling for up to %v to verify that service %q is created...", timeout, serviceName)
	if err := wait.PollUntilContextTimeout(t.Context(), interval, timeout, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, serviceName, &service); err != nil {
			t.Logf("Failed to get service %s: %v; retrying...", serviceName, err)

			return false, nil
		}

		// Just verify that the service is created.  No need to verify
		// that a load balancer is provisioned.  Indeed, provisioning
		// will likely fail because Istio copies the address hostname to
		// the service spec.loadBalancerIP field, which at least some
		// cloud provider implementations reject.

		t.Logf("Found service %q", serviceName)

		return true, nil
	}); err != nil {
		t.Errorf("Failed to observe the expected condition for service %v: %v", serviceName, err)
	}
}

// testGatewayAPIManagedProfileVAPProtection verifies users cannot create a reserved managed profile.
func testGatewayAPIManagedProfileVAPProtection(t *testing.T) {
	// Create a new GatewayClass under an openshift-* name.
	profile := &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: names.SimpleNameGenerator.GenerateName("openshift-admission-test-")},
		Spec:       gatewayapiv1.GatewayClassSpec{ControllerName: operatorcontroller.OpenShiftGatewayClassControllerName},
	}
	assertManagedProfileAdmissionDenied(t, kclient.Create(t.Context(), profile, client.DryRunAll))

	// The GatewayClass created by the automated MaaS installation path must stay user-creatable.
	exception := &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "openshift-ai-inference"},
		Spec:       gatewayapiv1.GatewayClassSpec{ControllerName: "istio.io/gateway-controller"},
	}
	require.NoError(t, kclient.Create(t.Context(), exception, client.DryRunAll),
		"GatewayClass %s must remain user-creatable", exception.Name)
}

// testGatewayAPIManagedProfilesLifecycle verifies class is always recreated and Sail defaults regeneration.
func testGatewayAPIManagedProfilesLifecycle(t *testing.T) {
	require.NoError(t, assertManagedGatewayClassProfiles(t))
	profile := &gatewayapiv1.GatewayClass{}
	key := client.ObjectKey{Name: operatorcontroller.OpenShiftClusterIPGatewayClassName}
	require.NoError(t, kclient.Get(t.Context(), key, profile))

	// Delete the managed GatewayClass profile directly; the controller must recreate it with a configured status.
	assertManagedProfileRecreated(t, profile)

	// Defaults replacement must recover association and current profile status.
	assertManagedProfileDefaultsReplacement(t, profile)
	require.NoError(t, assertManagedGatewayClassProfiles(t))
}

// testGatewayAPIResourcesProtection verifies that the ingress operator's Validating Admission Policy
// denies admission requests attempting to modify Gateway API CRDs on behalf of a user
// who is not the ingress operator's service account.
func testGatewayAPIResourcesProtection(t *testing.T) {
	// Create test CRDs to be able to check the VAP protection
	// of the update verb for the Gateway API group.
	// Since an API `Get` is called before the update, the CRD must exist in the cluster,
	// just like standard Gateway API CRDs.
	ensureTestCRDs(t)
	t.Cleanup(func() {
		deleteTestCRDs(t)
	})
	// Get kube client which impersonates the ingress operator's service
	// account with cluster-admin RBAC.  The "system:masters" group
	// ensures RBAC never blocks the request so the VAP is the only
	// enforcement layer under test.
	kubeConfig, err := config.GetConfig()
	if err != nil {
		t.Fatalf("failed to get kube config: %v", err)
	}
	kubeConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:openshift-ingress-operator:ingress-operator",
		Groups:   []string{"system:masters"},
	}
	kubeClient, err := operatorclient.NewClient(kubeConfig)
	if err != nil {
		t.Fatalf("failed to to create kube client: %v", err)
	}

	// Create test CRDs.
	var testCRDs []*apiextensionsv1.CustomResourceDefinition
	for _, name := range append(crdNames, testCRDNames...) {
		testCRDs = append(testCRDs, buildGWAPICRDFromName(name))
	}

	testCases := []struct {
		name               string
		kclient            client.Client
		expectedErrMsg     string
		requiresPodBinding bool
	}{
		{
			name:           "Ingress operator service account required",
			kclient:        kclient,
			expectedErrMsg: "Gateway API Custom Resource Definitions are managed by the Ingress Operator and may not be modified",
		},
		{
			name:               "Pod binding required",
			kclient:            kubeClient,
			expectedErrMsg:     "this user must have both \"authentication.kubernetes.io/node-name\" and \"authentication.kubernetes.io/pod-name\" claims",
			requiresPodBinding: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.requiresPodBinding && (infraConfig.Status.ControlPlaneTopology == configv1.ExternalTopologyMode ||
				(infraConfig.Status.PlatformStatus != nil && infraConfig.Status.PlatformStatus.Type == configv1.IBMCloudPlatformType)) {
				t.Skip("pod-bound validation is not required on External topology or IBMCloud")
			}
			ctx := t.Context()
			// Verify that GatewayAPI CRD creation is forbidden.
			for i := range testCRDs {
				if err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, 60*time.Second, false, func(ctx context.Context) (bool, error) {
					if err := tc.kclient.Create(ctx, testCRDs[i]); err != nil {
						if kerrors.IsAlreadyExists(err) {
							// It may take some time for the API server to observe admission policy changes.
							// As a result, we might encounter a "CRD X already exists" error.
							// To handle this, we allow the API server some time to catch up.
							t.Logf("Failed to create CRD %q: %v; retrying...", testCRDs[i].Name, err)
							return false, nil
						}
						if isNetworkError(err) {
							// Retry if the creation of CRD failed due to networking
							// problems with the api server.
							t.Logf("Failed to create CRD %q due to network error: %v, retrying", testCRDs[i].Name, err)
							return false, nil
						}
						if !strings.Contains(err.Error(), tc.expectedErrMsg) {
							return false, fmt.Errorf("unexpected error received while creating CRD %q: %v", testCRDs[i].Name, err)
						}
						return true, nil
					}
					return false, fmt.Errorf("admission error is expected while creating CRD %q but not received", testCRDs[i].Name)
				}); err != nil {
					t.Errorf("failed to verify VAP protection for creating gateway API CRD %q: %v", testCRDs[i].Name, err)
				}
			}

			// Verify that GatewayAPI CRD update is forbidden.
			for i := range testCRDs {
				crdName := types.NamespacedName{Name: testCRDs[i].Name}
				crd := &apiextensionsv1.CustomResourceDefinition{}
				if err := tc.kclient.Get(ctx, crdName, crd); err != nil {
					t.Errorf("failed to get %q CRD: %v", crdName.Name, err)
					continue
				}
				crd.Spec = testCRDs[i].Spec
				if err := tc.kclient.Update(ctx, crd); err != nil {
					if !strings.Contains(err.Error(), tc.expectedErrMsg) {
						t.Errorf("unexpected error received while updating CRD %q: %v", testCRDs[i].Name, err)
					}
				} else {
					t.Errorf("admission error is expected while updating CRD %q but not received", testCRDs[i].Name)
				}
			}

			// Verify that GatewayAPI CRD deletion is forbidden.
			for i := range testCRDs {
				if err := tc.kclient.Delete(ctx, testCRDs[i]); err != nil {
					if !strings.Contains(err.Error(), tc.expectedErrMsg) {
						t.Errorf("unexpected error received while deleting CRD %q: %v", testCRDs[i].Name, err)
					}
				} else {
					t.Errorf("admission error is expected while deleting CRD %q but not received", testCRDs[i].Name)
				}
			}
		})
	}
}

// testGatewayAPIRBAC checks whether RBAC resources for Gateway API (such as the
// aggregated ClusterRoles) are properly deployed and aggregated.
func testGatewayAPIRBAC(t *testing.T) {
	aggregationMapping := map[string][]string{
		"system:openshift:gateway-api:aggregate-to-admin": {"admin", "edit"},
		"system:openshift:gateway-api:aggregate-to-view":  {"view"},
	}

	for srcClusterRoleName, destClusterRoleNames := range aggregationMapping {
		t.Logf("verifying that ClusterRole %s covers all namespaced Gateway API CRDs", srcClusterRoleName)
		assertClusterRoleCoversGatewayAPICRDs(t, srcClusterRoleName)

		for _, destClusterRoleName := range destClusterRoleNames {
			t.Logf("verifying that ClusterRole %s aggregates all PolicyRules from %s", destClusterRoleName, srcClusterRoleName)

			if err := eventuallyClusterRoleContainsAggregatedPolicies(t, destClusterRoleName, srcClusterRoleName); err != nil {
				t.Errorf("ClusterRole %s did not aggregate PolicyRules from %s", destClusterRoleName, srcClusterRoleName)
			}
		}
	}
}

// testGatewayAPITCPRoute tests OpenShift-specific TCPRoute scenarios: status conditions
// set by the Istio-based controller, cross-namespace backend access controlled by
// ReferenceGrant, and proper error reporting for invalid backend references.
func testGatewayAPITCPRoute(t *testing.T) {
	gatewayClass, err := assertGatewayClassSuccessful(t, operatorcontroller.OpenShiftDefaultGatewayClassName)
	if err != nil {
		t.Fatalf("failed to get openshift-default GatewayClass: %v", err)
	}

	// Create a shared namespace for TCPRoutes; each subtest cleans up its own
	// TCPRoute so routes do not contend on the shared TCP listener across subtests.
	routeNS := createNamespace(t, names.SimpleNameGenerator.GenerateName("test-tcproute-"))

	const tcpPort = gatewayapiv1.PortNumber(9001)

	gwName := names.SimpleNameGenerator.GenerateName("tcp-gateway-")
	gwHostname := fmt.Sprintf("%s.gwapi.%s", gwName, dnsConfig.Spec.BaseDomain)
	gateway := buildTCPGatewayWithListener(gwName, operatorcontroller.DefaultOperandNamespace, gatewayClass.Name, gwHostname, tcpPort)
	if err := createWithRetryOnError(t, t.Context(), gateway, DefaultRetryTimeout); err != nil {
		t.Fatalf("failed to create TCP Gateway %s: %v", gwName, err)
	}
	t.Cleanup(func() { deleteWithRetryOnError(t, context.Background(), gateway, DefaultRetryTimeout) })

	if _, err := assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, gwName); err != nil {
		t.Fatalf("TCP Gateway %s did not become ready: %v", gwName, err)
	}

	gwNN := types.NamespacedName{Name: gwName, Namespace: operatorcontroller.DefaultOperandNamespace}

	t.Run("TCPRoute with valid backend is Accepted and ResolvedRefs=True", func(t *testing.T) {
		echoRS := buildEchoReplicaSet("tcp-echo", routeNS.Name)
		if err := createWithRetryOnError(t, t.Context(), echoRS, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create echo ReplicaSet: %v", err)
		}
		if err := waitForReplicaSetReady(t, kclient, echoRS, DefaultRetryTimeout); err != nil {
			t.Fatalf("echo ReplicaSet never became ready: %v", err)
		}
		echoSvc := buildEchoService(echoRS.Name, routeNS.Name, echoRS.Spec.Template.Labels)
		if err := createWithRetryOnError(t, t.Context(), echoSvc, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create echo Service: %v", err)
		}

		route := buildTCPRoute("tcp-route-valid", routeNS.Name, gwName, operatorcontroller.DefaultOperandNamespace, echoSvc.Name, routeNS.Name, echoSvc.Spec.Ports[0].Port)
		if err := createWithRetryOnError(t, t.Context(), route, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create TCPRoute: %v", err)
		}
		t.Cleanup(func() { deleteWithRetryOnError(t, context.Background(), route, DefaultRetryTimeout) })
		routeNN := types.NamespacedName{Name: "tcp-route-valid", Namespace: routeNS.Name}
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionAccepted), metav1.ConditionTrue, "", 3*time.Minute)
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionResolvedRefs), metav1.ConditionTrue, "", 3*time.Minute)

		var addresses []string
		if isDNSManagementSupported(t) {
			dnsRecordName := operatorcontroller.GatewayDNSRecordName(gateway, gwHostname+".")
			require.NoError(t, assertDNSRecord(t, dnsRecordName), "failed to ensure DNSRecord for TCP Gateway")
			addresses = []string{gwHostname}
		} else {
			addresses = waitForGatewayLoadBalancerAddresses(t, gateway)
		}
		assertTCPEchoTraffic(t, addresses, int(tcpPort), 5*time.Minute)
	})

	t.Run("TCPRoute with nonexistent backend has ResolvedRefs=False and reason BackendNotFound", func(t *testing.T) {
		route := buildTCPRoute("tcp-route-missing-backend", routeNS.Name, gwName, operatorcontroller.DefaultOperandNamespace, "nonexistent-service", routeNS.Name, 8080)
		if err := createWithRetryOnError(t, t.Context(), route, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create TCPRoute: %v", err)
		}
		t.Cleanup(func() { deleteWithRetryOnError(t, context.Background(), route, DefaultRetryTimeout) })
		routeNN := types.NamespacedName{Name: "tcp-route-missing-backend", Namespace: routeNS.Name}
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionAccepted), metav1.ConditionTrue, "", 3*time.Minute)
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionResolvedRefs), metav1.ConditionFalse, string(gatewayapiv1.RouteReasonBackendNotFound), 3*time.Minute)
	})

	t.Run("TCPRoute cross-namespace backend is blocked without ReferenceGrant and allowed with one", func(t *testing.T) {
		backendNS := createNamespace(t, names.SimpleNameGenerator.GenerateName("test-tcproute-backend-"))

		backendSvc := buildEchoService("cross-ns-echo", backendNS.Name, map[string]string{"app": "cross-ns-echo"})
		if err := createWithRetryOnError(t, t.Context(), backendSvc, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create backend Service: %v", err)
		}

		// Create a TCPRoute in routeNS referencing a backend in backendNS with no ReferenceGrant.
		route := buildTCPRoute("tcp-route-cross-ns", routeNS.Name, gwName, operatorcontroller.DefaultOperandNamespace, backendSvc.Name, backendNS.Name, backendSvc.Spec.Ports[0].Port)
		if err := createWithRetryOnError(t, t.Context(), route, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create cross-namespace TCPRoute: %v", err)
		}
		t.Cleanup(func() { deleteWithRetryOnError(t, context.Background(), route, DefaultRetryTimeout) })
		routeNN := types.NamespacedName{Name: "tcp-route-cross-ns", Namespace: routeNS.Name}

		t.Log("Verifying TCPRoute is Accepted but ResolvedRefs=False (RefNotPermitted) without a ReferenceGrant...")
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionAccepted), metav1.ConditionTrue, "", 3*time.Minute)
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionResolvedRefs), metav1.ConditionFalse, string(gatewayapiv1.RouteReasonRefNotPermitted), 3*time.Minute)

		// Create a ReferenceGrant in backendNS permitting TCPRoute from routeNS.
		refGrant := buildReferenceGrantForTCPRoute("tcp-cross-ns-grant", routeNS.Name, backendNS.Name)
		if err := createWithRetryOnError(t, t.Context(), refGrant, DefaultRetryTimeout); err != nil {
			t.Fatalf("failed to create ReferenceGrant: %v", err)
		}

		t.Log("Verifying TCPRoute ResolvedRefs becomes True after ReferenceGrant is created...")
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionResolvedRefs), metav1.ConditionTrue, "", 3*time.Minute)

		// Delete the ReferenceGrant and verify the permission is revoked.
		deleteWithRetryOnError(t, t.Context(), refGrant, DefaultRetryTimeout)

		t.Log("Verifying TCPRoute ResolvedRefs reverts to False after ReferenceGrant is deleted...")
		assertTCPRouteCondition(t, routeNN, gwNN, string(gatewayapiv1.RouteConditionResolvedRefs), metav1.ConditionFalse, string(gatewayapiv1.RouteReasonRefNotPermitted), 3*time.Minute)
	})
}

func testGatewayAPIDNS(t *testing.T) {
	if !isDNSManagementSupported(t) {
		t.Skip("this test can be executed just on platforms that support managed DNS")
	}

	domain := "gws." + dnsConfig.Spec.BaseDomain

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("failed to create gatewayclass: %v", err)
	}

	testCases := []struct {
		name                       string
		createGateways             []testGateway
		expectedListenerConditions []metav1.Condition
		expectedDNSRecords         map[expectedDnsRecord]dnsRecordExpectation
		// establishDNSOwnershipFirst waits for each gateway (except the last)
		// to have its DNSRecords published before creating the next gateway.
		// Required for same-hostname conflict cases: ownership is based on
		// DNSRecord CreationTimestamp, not Gateway create order, and Istio may
		// provision Services/DNSRecords out of Gateway creation order.
		establishDNSOwnershipFirst bool
	}{
		// Only the oldest DNSRecord for a DNS name is published (#1229).
		// Serialize ownership: publish gw1's DNSRecord before creating gw2 so
		// gw1 is guaranteed to be the oldest claimant.
		// TODO: Gateway Listeners should eventually be reported as Conflicted.
		{
			name:                       "multipleGatewaysSameListenerHostname",
			establishDNSOwnershipFirst: true,
			createGateways: []testGateway{
				{gatewayName: "gw1",
					namespace: operatorcontroller.DefaultOperandNamespace,
					listeners: []testListener{
						{
							name:     "http",
							hostname: ptr.To("abc." + domain),
						},
					},
				},
				{gatewayName: "gw2",
					namespace: operatorcontroller.DefaultOperandNamespace,
					listeners: []testListener{
						{
							name:     "http",
							hostname: ptr.To("abc." + domain)},
					},
				},
			},
			expectedListenerConditions: []metav1.Condition{
				{Type: "Accepted", Status: metav1.ConditionTrue},
				{Type: "Conflicted", Status: metav1.ConditionFalse},
				{Type: "Programmed", Status: metav1.ConditionTrue},
				{Type: "ResolvedRefs", Status: metav1.ConditionTrue},
			},
			expectedDNSRecords: map[expectedDnsRecord]dnsRecordExpectation{
				{dnsName: "abc." + domain + ".", gatewayName: "gw1"}: expectDNSRecordPublished(),
				{dnsName: "abc." + domain + ".", gatewayName: "gw2"}: expectDNSRecordUnpublished("DomainAlreadyInUse"),
			},
		},
		{
			// Use a dedicated subdomain so this case does not collide with the
			// suite-scoped test-gateway (*.gws.<basedomain>) from testGatewayAPIObjects.
			name: "gatewayListenersWithOverlappingHostname",
			createGateways: []testGateway{
				{gatewayName: "gw3",
					namespace: operatorcontroller.DefaultOperandNamespace,
					listeners: []testListener{
						{
							name:     "http",
							hostname: ptr.To("qwe.overlap-gws." + dnsConfig.Spec.BaseDomain)},
					},
				},
				{gatewayName: "gw4",
					namespace: operatorcontroller.DefaultOperandNamespace,
					listeners: []testListener{
						{
							name:     "http",
							hostname: ptr.To("*.overlap-gws." + dnsConfig.Spec.BaseDomain),
						},
					},
				},
			},
			expectedListenerConditions: []metav1.Condition{
				{Type: "Accepted", Status: metav1.ConditionTrue},
				{Type: "Conflicted", Status: metav1.ConditionFalse},
				{Type: "Programmed", Status: metav1.ConditionTrue},
				{Type: "ResolvedRefs", Status: metav1.ConditionTrue},
			},
			expectedDNSRecords: map[expectedDnsRecord]dnsRecordExpectation{
				{dnsName: "qwe.overlap-gws." + dnsConfig.Spec.BaseDomain + ".", gatewayName: "gw3"}: expectDNSRecordPublished(),
				{dnsName: "*.overlap-gws." + dnsConfig.Spec.BaseDomain + ".", gatewayName: "gw4"}:   expectDNSRecordPublished(),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var gateways []*gatewayapiv1.Gateway

			for i, gateway := range tc.createGateways {
				createdGateway, err := createGatewayWithListeners(t, gatewayClass, gateway.gatewayName, gateway.namespace, gateway.listeners)
				if err != nil {
					t.Fatalf("failed to create gateway %s: %v", gateway.gatewayName, err)
				}
				gateways = append(gateways, createdGateway)

				if tc.establishDNSOwnershipFirst && i < len(tc.createGateways)-1 {
					_, err := assertGatewaySuccessful(t, gateway.namespace, gateway.gatewayName)
					require.NoErrorf(t, err, "failed to accept/program gateway %s before creating the next gateway", gateway.gatewayName)
					err = assertExpectedDNSRecords(t, publishedDNSRecordExpectations(gateway))
					require.NoErrorf(t, err, "failed to establish DNS ownership for gateway %s before creating the next gateway", gateway.gatewayName)
				}
			}

			t.Cleanup(func() {
				for _, gateway := range gateways {
					if err := kclient.Delete(context.TODO(), gateway); err != nil {
						if errors.IsNotFound(err) {
							continue
						}
						t.Errorf("Failed to delete gateway %q: %v", gateway.Name, err)
					}
				}
			})

			for _, gateway := range gateways {
				_, err := assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, gateway.Name)
				if err != nil {
					t.Fatalf("failed to accept/program gateway %s: %v", gateway.Name, err)
				}
			}

			if err := assertExpectedDNSRecords(t, tc.expectedDNSRecords); err != nil {
				t.Fatalf("dnsRecord expectations not met: %v", err)
			}

			t.Logf("Check if gateways listener conditions match expected state.")
			for _, gateway := range gateways {
				for _, listener := range gateway.Spec.Listeners {
					if err := waitForGatewayListenerCondition(t, types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}, string(listener.Name), tc.expectedListenerConditions...); err != nil {
						t.Fatalf("did not get expected listener %s condition: %v", listener.Name, err)
					} else {
						t.Logf("gateway: %s listener %s conditions match expected state.", gateway.Name, listener.Name)
					}
				}
			}
		})
	}
}

// This e2e test will verify the following scenarios:
// 1 - Creating a gateway with the right base domain but outside of `openshift-ingress`
// namespace will not generate a DNSRecord nor add conditions to the gateway
// 2 - Creating a Gateway on `openshift-ingress` namespace using the wrong base
// domain should add DNS conditions that there are no managed zones for this case
// 3 - Creating a Gateway with the right base domain on `openshift-ingress` will
// add the conditions on the gateway reflecting the right status of LoadBalancer and DNSRecord
// 4 - Bumping some label on the Gateway should trigger a reconciliation that will
// bump the generation of conditions
// 5 - Adding a label on DNSRecord and/or Service will trigger a reconciliation
// that should be verified by a newly recorded event
func testGatewayOpenshiftConditions(t *testing.T) {
	if infraConfig.Status.PlatformStatus == nil {
		t.Skip("test skipped on nil platform")
	}

	if infraConfig.Status.PlatformStatus.Type != configv1.AWSPlatformType && infraConfig.Status.PlatformStatus.Type != configv1.GCPPlatformType {
		t.Skip("test skipped on non-aws or non-gcp platform")
	}

	domain := "gwcondtest." + dnsConfig.Spec.BaseDomain

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	require.NoError(t, err, "failed to create gatewayclass")

	t.Run("creating a new gateway outside of 'openshift-ingress' namespace should not get openshift conditions", func(t *testing.T) {
		name := names.SimpleNameGenerator.GenerateName("gw-test-")
		rnd := rand.IntN(1000000)
		testDomain := fmt.Sprintf("some-%d.%s", rnd, domain)
		gateway, err := createGateway(t, gatewayClass, name, "default", testDomain)
		require.NoError(t, err, "failed to create gateway", "name", name)
		t.Cleanup(func() {
			if err := client.IgnoreNotFound(kclient.Delete(context.TODO(), gateway)); err != nil {
				t.Errorf("failed to clean test gateway %q: %v", name, err)
			}
		})

		gateway, err = assertGatewaySuccessful(t, "default", name)
		require.NoError(t, err, "failed waiting gateway to be ready")
		// Give some time to guarantee our controller will watch the change but ignore it
		time.Sleep(time.Second)

		// Get gateway a 2nd time to check the conditions
		gateway, err = assertGatewaySuccessful(t, "default", name)
		require.NoError(t, err, "failed waiting gateway to have conditions")
		require.Nil(t, condutils.FindStatusCondition(gateway.Status.Conditions, "LoadBalancerReady"), "condition should not be present")
		lsIndex := -1
		for i, ls := range gateway.Status.Listeners {
			if ls.Name == gatewayapiv1.SectionName("http") {
				lsIndex = i
				break
			}
		}
		require.GreaterOrEqual(t, lsIndex, 0, "http listener should exist")
		require.Nil(t, condutils.FindStatusCondition(gateway.Status.Listeners[lsIndex].Conditions, "DNSReady"), "listener DNSReady should not be present")
	})

	t.Run("creating a new gateway with the wrong base domain should add openshift conditions reflecting the failure", func(t *testing.T) {
		name := names.SimpleNameGenerator.GenerateName("gw-test-")
		rnd := rand.IntN(1000000)
		testDomain := fmt.Sprintf("some-%d.not.something.managed.tld", rnd)
		gateway, err := createGateway(t, gatewayClass, name, operatorcontroller.DefaultOperandNamespace, testDomain)
		require.NoError(t, err, "failed to create gateway", "name", name)
		t.Cleanup(func() {
			if err := client.IgnoreNotFound(kclient.Delete(context.TODO(), gateway)); err != nil {
				t.Errorf("failed to clean test gateway %q: %v", name, err)
			}
		})

		gateway, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, name)
		require.NoError(t, err, "failed waiting gateway to be ready")

		assert.Eventuallyf(t, func() bool {
			gw := &gatewayapiv1.Gateway{}
			nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}
			if err := kclient.Get(context.Background(), nsName, gw); err != nil {
				t.Logf("Failed to get gateway %v: %v; retrying...", nsName, err)
				return false
			}

			lsIndex := -1
			for i, ls := range gw.Status.Listeners {
				if ls.Name == gatewayapiv1.SectionName("http") {
					lsIndex = i
				}
			}
			if lsIndex < 0 {
				t.Logf("matching listener not found yet")
				return false
			}

			if condutils.IsStatusConditionPresentAndEqual(gw.Status.Listeners[lsIndex].Conditions, "DNSReady", metav1.ConditionUnknown) &&
				condutils.IsStatusConditionTrue(gw.Status.Conditions, "LoadBalancerReady") &&
				condutils.IsStatusConditionFalse(gw.Status.Conditions, "DNSReady") {
				return true
			}
			t.Logf("conditions are not yet the expected: %v, listeners: %v, retrying...", gw.Status.Conditions, gw.Status.Listeners)
			return false
		}, 30*time.Second, 2*time.Second, "error waiting for openshift conditions to be present on Gateway")
	})

	t.Run("creating a new gateway with the right base domain", func(t *testing.T) {
		name := names.SimpleNameGenerator.GenerateName("gw-test-")
		rnd := rand.IntN(1000000)
		testDomain := fmt.Sprintf("some-%d.%s", rnd, domain)
		gateway, err := createGateway(t, gatewayClass, name, operatorcontroller.DefaultOperandNamespace, testDomain)
		require.NoError(t, err, "failed to create gateway", "name", name)
		t.Cleanup(func() {
			if err := client.IgnoreNotFound(kclient.Delete(context.TODO(), gateway)); err != nil {
				t.Errorf("failed to clean test gateway %q: %v", name, err)
			}
		})

		gateway, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, name)
		require.NoError(t, err, "failed waiting gateway to be ready")

		err = assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
			{dnsName: "*." + testDomain + ".", gatewayName: name}: expectDNSRecordPublished()})

		require.NoError(t, err, "dnsrecord never got ready")

		t.Run("should add openshift conditions", func(t *testing.T) {
			assert.Eventuallyf(t, func() bool {
				gw := &gatewayapiv1.Gateway{}
				nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}
				if err := kclient.Get(context.Background(), nsName, gw); err != nil {
					t.Logf("Failed to get gateway %v: %v; retrying...", nsName, err)
					return false
				}
				lsIndex := -1
				for i, ls := range gw.Status.Listeners {
					if ls.Name == gatewayapiv1.SectionName("http") {
						lsIndex = i
					}
				}
				if lsIndex < 0 {
					t.Logf("matching listener not found yet")
					return false
				}

				if condutils.IsStatusConditionTrue(gw.Status.Listeners[lsIndex].Conditions, "DNSReady") &&
					condutils.IsStatusConditionTrue(gw.Status.Conditions, "LoadBalancerReady") &&
					condutils.IsStatusConditionTrue(gw.Status.Conditions, "DNSReady") {

					return true
				}
				t.Logf("conditions are not yet the expected: %v, listeners: %v, retrying...", gw.Status.Conditions, gw.Status.Listeners)
				return false
			}, 30*time.Second, 2*time.Second, "error waiting for openshift conditions to be present on Gateway")
		})

		t.Run("should bump openshift conditions when the gateway is changed", func(t *testing.T) {
			// Try to add a new infrastructure label, forcing the generation to bump
			originalGateway := &gatewayapiv1.Gateway{}
			assert.Eventually(t, func() bool {
				gw := &gatewayapiv1.Gateway{}
				nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}
				if err := kclient.Get(context.Background(), nsName, gw); err != nil {
					t.Logf("Failed to get gateway %v: %v; retrying...", nsName, err)
					return false
				}
				originalGateway = gw.DeepCopy()
				if gw.Spec.Infrastructure == nil {
					gw.Spec.Infrastructure = &gatewayapiv1.GatewayInfrastructure{}
				}
				if gw.Spec.Infrastructure.Labels == nil {
					gw.Spec.Infrastructure.Labels = make(map[gatewayapiv1.LabelKey]gatewayapiv1.LabelValue)
				}

				gw.Spec.Infrastructure.Labels["something"] = "somelabel"

				if err := kclient.Patch(context.Background(), gw, client.MergeFrom(originalGateway)); err != nil {
					t.Logf("failed to patch gateway %v: %v; retrying...", nsName, err)
					return false
				}
				return true
			}, 30*time.Second, 2*time.Second, "timeout waiting to patch the gateway")

			gw := &gatewayapiv1.Gateway{}
			// Get the Gateway and check if conditions are there, and if their generation are different from the originalGateway value
			assert.Eventually(t, func() bool {
				nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}
				if err := kclient.Get(context.Background(), nsName, gw); err != nil {
					t.Logf("Failed to get gateway %v: %v; retrying...", nsName, err)
					return false
				}

				lsIndex := -1
				for i, ls := range gw.Status.Listeners {
					if ls.Name == gatewayapiv1.SectionName("http") {
						lsIndex = i
					}
				}
				if lsIndex < 0 {
					t.Logf("matching listener not found yet")
					return false
				}

				dnsReadyListener := condutils.FindStatusCondition(gw.Status.Listeners[lsIndex].Conditions, "DNSReady")
				loadBalancerReady := condutils.FindStatusCondition(gw.Status.Conditions, "LoadBalancerReady")
				dnsReady := condutils.FindStatusCondition(gw.Status.Conditions, "DNSReady")

				// Check if all conditions are not null and have a different generation from the original one
				// before adding the label
				if (dnsReadyListener != nil && dnsReadyListener.ObservedGeneration != originalGateway.Generation) &&
					(loadBalancerReady != nil && loadBalancerReady.ObservedGeneration != originalGateway.Generation) &&
					(dnsReady != nil && dnsReady.ObservedGeneration != originalGateway.Generation) {
					// We expect exactly 5 conditions for a listener. If we get more than it, Istio is adding
					// more conditions and we need to be aware that Gateway API status.conditons has a maxItems of 8
					assert.Len(t, gw.Status.Listeners[lsIndex].Conditions, 5)
					return true
				}

				t.Logf("conditions are not yet the expected: %v, retrying...", gw.Status.Conditions)
				return false
			}, 30*time.Second, 2*time.Second, "error waiting for openshift conditions to be present on Gateway")
			// We expect exactly 5 conditions: the standard Gateway conditions set by
			// Istio (Accepted, Programmed, ResolvedRefs) plus the OpenShift-specific
			// LoadBalancerReady and DNSReady. If we get more than that, Istio is adding
			// more conditions and we need to be aware that Gateway API status.conditions
			// has a maxItems of 8.
			assert.Len(t, gw.Status.Conditions, 5)
			conditionTypes := make([]string, 0, len(gw.Status.Conditions))
			for _, condition := range gw.Status.Conditions {
				conditionTypes = append(conditionTypes, condition.Type)
			}
			assert.ElementsMatch(t, conditionTypes, []string{
				string(gatewayapiv1.GatewayConditionAccepted),
				string(gatewayapiv1.GatewayConditionProgrammed),
				string(gatewayapiv1.GatewayConditionResolvedRefs),
				"LoadBalancerReady",
				"DNSReady",
			})
		})

		// This test will delete the Gateway service. This should kick a new reconciliation
		// from Istio to recreate the services, and the condition "Programmed" should have
		// a different lastTransitionTime before the service being deleted.
		// But the condition "Accepted" on the listener should have the original timestamp,
		// meaning they weren't changed
		t.Run("should not replace openshift conditions when Istio reconciles the gateway", func(t *testing.T) {
			originalGateway := &gatewayapiv1.Gateway{}
			nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}
			lsIndex := -1
			require.Eventually(t, func() bool {
				if err := kclient.Get(context.Background(), nsName, originalGateway); err != nil {
					t.Logf("Failed to get gateway %v: %v; retrying...", nsName, err)
					return false
				}
				for i, ls := range originalGateway.Status.Listeners {
					if ls.Name == gatewayapiv1.SectionName("http") {
						lsIndex = i
					}
				}
				if lsIndex < 0 {
					t.Logf("matching listener not found yet")
					return false
				}
				return true
			}, 30*time.Second, 2*time.Second)

			// These lastTransitionTime should not change
			// Also do a sanity check that they are true / ready
			originalListenerAcceptedCondition := condutils.FindStatusCondition(originalGateway.Status.Listeners[lsIndex].Conditions, "Accepted")
			require.NotNil(t, originalListenerAcceptedCondition)
			require.Equal(t, metav1.ConditionTrue, originalListenerAcceptedCondition.Status)

			// These lastTransitionTime should change once the service is deleted and reprovisioned
			originalLoadBalancerReadyCondition := condutils.FindStatusCondition(originalGateway.Status.Conditions, "LoadBalancerReady")
			require.NotNil(t, originalLoadBalancerReadyCondition)
			require.Equal(t, metav1.ConditionTrue, originalLoadBalancerReadyCondition.Status)
			originalProgrammedCondition := condutils.FindStatusCondition(originalGateway.Status.Conditions, "Programmed")
			require.NotNil(t, originalProgrammedCondition)
			require.Equal(t, metav1.ConditionTrue, originalProgrammedCondition.Status)

			t.Run("deleting a service managed by Istio", func(t *testing.T) {
				ctx := context.Background()
				svcList := &corev1.ServiceList{}
				assert.Eventually(t, func() bool {
					if err := kclient.List(ctx, svcList,
						client.InNamespace(operatorcontroller.DefaultOperandNamespace),
						client.MatchingLabels{operatorcontroller.GatewayNameLabelKey: originalGateway.GetName()},
					); err != nil {
						t.Logf("Failed to list services attached to Gateway %s; retrying...: %s", originalGateway.GetName(), err)
						return false
					}
					return len(svcList.Items) == 1
				}, 30*time.Second, 2*time.Second)

				require.Len(t, svcList.Items, 1)
				svc := svcList.Items[0]

				// Delete the service
				assert.Eventually(t, func() bool {
					if err := kclient.Delete(ctx, &svc); client.IgnoreNotFound(err) != nil {
						t.Logf("Failed to delete service %s attached to Gateway %s; retrying...: %s", svc.GetName(), originalGateway.GetName(), err)
						return false
					}
					return true
				}, 30*time.Second, time.Second)
			})

			currentGateway := &gatewayapiv1.Gateway{}
			var currentListenerAcceptedCondition *metav1.Condition
			t.Run("lastTransitionTime should change for some conditions and not for others", func(t *testing.T) {
				require.Eventually(t, func() bool {

					nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}

					if err := kclient.Get(context.Background(), nsName, currentGateway); err != nil {
						t.Logf("Failed to get current gateway %v: %v; retrying...", nsName, err)
						return false
					}
					lsIndex := -1
					for i, ls := range currentGateway.Status.Listeners {
						if ls.Name == gatewayapiv1.SectionName("http") {
							lsIndex = i
						}
					}
					if lsIndex < 0 {
						t.Logf("matching listener not found yet")
						return false
					}

					currentListenerAcceptedCondition = condutils.FindStatusCondition(currentGateway.Status.Listeners[lsIndex].Conditions, "Accepted")
					currentLoadBalancerReadyCondition := condutils.FindStatusCondition(currentGateway.Status.Conditions, "LoadBalancerReady")
					currentProgrammedCondition := condutils.FindStatusCondition(currentGateway.Status.Conditions, "Programmed")

					// Expect conditions to be ready
					if (currentListenerAcceptedCondition == nil || currentListenerAcceptedCondition.Status != metav1.ConditionTrue) ||
						(currentLoadBalancerReadyCondition == nil || currentLoadBalancerReadyCondition.Status != metav1.ConditionTrue) ||
						(currentProgrammedCondition == nil || currentProgrammedCondition.Status != metav1.ConditionTrue) {

						t.Logf("conditions on gateway %s are not ready yet: %+v", currentGateway.GetName(), currentGateway.Status.Conditions)
						return false
					}

					// Expect LoadBalancerReady and Programmed condition to have a new transition time
					if !currentLoadBalancerReadyCondition.LastTransitionTime.After(originalLoadBalancerReadyCondition.LastTransitionTime.Time) ||
						!currentProgrammedCondition.LastTransitionTime.After(originalProgrammedCondition.LastTransitionTime.Time) {
						t.Logf("conditions on gateway %s didn't changed yet: %+v", currentGateway.GetName(), currentGateway.Status.Conditions)
						return false
					}

					return true
				}, 3*time.Minute, 3*time.Second)
				require.NotNil(t, currentListenerAcceptedCondition, "listener Accepted condition should be present before comparing transition time")
			})
			// After conditions are bumped, the original ones should not change
			assert.Equal(t, originalListenerAcceptedCondition.LastTransitionTime, currentListenerAcceptedCondition.LastTransitionTime, "the Accepted condition LastTransitionTime should not change")
		})

		// Creating a second Gateway with the same domain is unsupported after
		// #1229: only the oldest DNSRecord is published; the duplicate is blocked.
		t.Run("should report DNS conflict when a second Gateway uses the same domain", func(t *testing.T) {
			dupName := gateway.GetName() + "-dup"
			dupGateway, err := createGateway(t, gatewayClass, dupName, operatorcontroller.DefaultOperandNamespace, testDomain)
			require.NoErrorf(t, err, "failed to create duplicate gateway %q", dupName)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), DefaultRetryTimeout)
				defer cancel()
				if err := client.IgnoreNotFound(kclient.Delete(ctx, dupGateway)); err != nil {
					t.Errorf("failed to clean duplicated test gateway %q: %v", dupName, err)
				}
			})

			_, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, dupName)
			require.NoError(t, err, "failed waiting for duplicate gateway to be Accepted/Programmed")

			require.NoError(t, assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
				{dnsName: "*." + testDomain + ".", gatewayName: name}:    expectDNSRecordPublished(),
				{dnsName: "*." + testDomain + ".", gatewayName: dupName}: expectDNSRecordUnpublished("DomainAlreadyInUse"),
			}), "expected original DNSRecord published and duplicate blocked")

			assert.Eventuallyf(t, func() bool {
				original := &gatewayapiv1.Gateway{}
				nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: name}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if err := kclient.Get(ctx, nsName, original); err != nil {
					t.Logf("Failed to get original gateway %v: %v; retrying...", nsName, err)
					return false
				}
				duplicate := &gatewayapiv1.Gateway{}
				dupNSName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: dupName}
				ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if err := kclient.Get(ctx, dupNSName, duplicate); err != nil {
					t.Logf("Failed to get duplicate gateway %v: %v; retrying...", dupNSName, err)
					return false
				}

				if !condutils.IsStatusConditionTrue(original.Status.Conditions, "DNSReady") ||
					!condutils.IsStatusConditionTrue(original.Status.Conditions, "LoadBalancerReady") {
					t.Logf("original gateway conditions not ready yet: %v; retrying...", original.Status.Conditions)
					return false
				}
				if !condutils.IsStatusConditionFalse(duplicate.Status.Conditions, "DNSReady") ||
					!condutils.IsStatusConditionTrue(duplicate.Status.Conditions, "LoadBalancerReady") {
					t.Logf("duplicate gateway conditions not conflicted yet: %v; retrying...", duplicate.Status.Conditions)
					return false
				}
				// Gateway-level DNSReady aggregates listener DNS failures as
				// SomeListenersNotReady; FailedZones is reported on the listener.
				dnsReady := condutils.FindStatusCondition(duplicate.Status.Conditions, "DNSReady")
				if dnsReady == nil || dnsReady.Reason != "SomeListenersNotReady" {
					t.Logf("duplicate gateway DNSReady reason want SomeListenersNotReady, got %#v; retrying...", dnsReady)
					return false
				}
				lsIndex := -1
				for i, ls := range duplicate.Status.Listeners {
					if ls.Name == gatewayapiv1.SectionName("http") {
						lsIndex = i
						break
					}
				}
				if lsIndex < 0 {
					t.Logf("duplicate gateway http listener status not found yet; retrying...")
					return false
				}
				listenerDNSReady := condutils.FindStatusCondition(duplicate.Status.Listeners[lsIndex].Conditions, "DNSReady")
				if listenerDNSReady == nil || listenerDNSReady.Status != metav1.ConditionFalse || listenerDNSReady.Reason != "FailedZones" {
					t.Logf("duplicate listener DNSReady want False/FailedZones, got %#v; retrying...", listenerDNSReady)
					return false
				}
				return true
			}, 3*time.Minute, 3*time.Second, "expected original DNSReady=True and duplicate DNSReady=False/SomeListenersNotReady with listener FailedZones")
		})

	})
}

func testGatewayAPIDNSListenerUpdate(t *testing.T) {
	if !isDNSManagementSupported(t) {
		t.Skip("this test can be executed just on platforms that support managed DNS")
	}

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("failed to create gatewayclass: %v", err)
	}

	domain := "gws." + dnsConfig.Spec.BaseDomain

	gateway, err := createGatewayWithListeners(t, gatewayClass, "test-gateway-update", operatorcontroller.DefaultOperandNamespace, []testListener{
		{name: "http-listener1", hostname: ptr.To("foo." + domain)},
		{name: "http-listener2", hostname: ptr.To("bar." + domain)},
	})

	if err != nil {
		t.Fatalf("failed to create gateway with multiple listeners: %v", err)
	}
	t.Logf("Created gateway %s with multiple hostnames", gateway.Name)

	t.Cleanup(func() {
		if err := kclient.Delete(context.TODO(), gateway); err != nil {
			if errors.IsNotFound(err) {
				return
			}
			t.Errorf("failed to delete gateway %q: %v", gateway.Name, err)
		}
	})

	if _, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, "test-gateway-update"); err != nil {
		t.Fatalf("failed to accept/program gateway test-gateway-update: %v", err)
	}

	if err := assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: "foo." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordPublished(),
	}); err != nil {
		t.Fatalf("DNSRecord %s expectations not met: %v", "foo."+domain+".", err)
	}

	gatewayNSName := types.NamespacedName{Name: "test-gateway-update", Namespace: operatorcontroller.DefaultOperandNamespace}

	// Modify one gateway listener hostname
	if err := updateGatewaySpecWithRetry(t, gatewayNSName, timeout, func(spec *gatewayapiv1.GatewaySpec) {
		newHostname := gatewayapiv1.Hostname("baz." + domain)
		spec.Listeners[0].Hostname = &newHostname
	}); err != nil {
		t.Fatalf("failed to update gateway listener: %v", err)
	}
	t.Logf("Modified gateway %s's listener hostname from %s to: %s", gateway.Name, "foo."+domain+".", "baz."+domain+".")

	if err := assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: "foo." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordAbsent(),
		{dnsName: "bar." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordPublished(),
		{dnsName: "baz." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordPublished(),
	}); err != nil {
		t.Fatalf("DNSRecord %s expectations not met: %v", "baz."+domain+".", err)
	}

	// Delete one of the listeners
	if err := updateGatewaySpecWithRetry(t, gatewayNSName, timeout, func(spec *gatewayapiv1.GatewaySpec) {
		spec.Listeners = spec.Listeners[0 : len(gateway.Spec.Listeners)-1]
	}); err != nil {
		t.Fatalf("failed to delete gateway listener: %v", err)
	}
	t.Logf("Deleted listener %s from gateway %s.", "http-listener2", gateway.Name)

	t.Logf("Checking that the dnsRecord for %s gets removed after removing the listener.", "bar."+domain+".")
	if err := assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: "baz." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordPublished(),
		{dnsName: "bar." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordAbsent(),
	}); err != nil {
		t.Fatalf("expected bar.%s. to be deleted, but it was not: %v", domain, err)
	}

	{
		ctx, cancel := context.WithTimeout(t.Context(), DefaultRetryTimeout)
		defer cancel()
		deleteWithRetryOnError(t, ctx, gateway, DefaultRetryTimeout)
	}
	t.Logf("Deleted gateway %q", gateway.Name)

	// The load balancer deprovisioning can take some time.
	// Signal a long deprovisioning to help distinguish it from DNS management problems.
	gtwSvcName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: gateway.Name + "-" + gatewayClass.Name}
	t.Logf("Checking the deletion of service %q", gtwSvcName)
	if err := wait.PollUntilContextTimeout(context.Background(), 3*time.Second, 3*time.Minute, false, func(ctx context.Context) (bool, error) {
		svc := &corev1.Service{}
		if err := kclient.Get(ctx, gtwSvcName, svc); err != nil {
			if kerrors.IsNotFound(err) {
				t.Logf("Service %q is deleted", gtwSvcName)
				return true, nil
			}
			t.Logf("Failed to get service %q: %v, retrying ...", gtwSvcName, err)
			return false, nil
		}
		t.Logf("Service %q still exists, retrying ...", gtwSvcName)
		return false, nil
	}); err != nil {
		t.Logf("Timed out waiting for the service %q to finalize the deletion", gtwSvcName)
	}

	t.Logf("Checking the remaining DNSRecord %s gets deleted after gateway deletion.", "baz."+domain+".")
	if err := assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: "baz." + domain + ".", gatewayName: "test-gateway-update"}: expectDNSRecordAbsent(),
	}); err != nil {
		t.Fatalf("expected baz.%s. to be deleted, but it was not: %v", domain, err)
	}
	t.Logf("Confirmed DNSRecord removed after gateway deletion.")
}

func testGatewayAPIDNSListenerWithNoHostname(t *testing.T) {
	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("failed to create gatewayclass: %v", err)
	}

	gateway, err := createGatewayWithListeners(t, gatewayClass, "test-nohost-gateway", operatorcontroller.DefaultOperandNamespace, []testListener{
		{name: "http-listener-no-host", hostname: nil},
	})

	if err != nil {
		t.Fatalf("failed to create gateway with a listener with no hostname: %v", err)
	}

	t.Cleanup(func() {
		if err := kclient.Delete(context.TODO(), gateway); err != nil {
			t.Errorf("failed to delete gateway %q: %v", gateway.Name, err)
		}
	})

	if _, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, "test-nohost-gateway"); err != nil {
		t.Fatalf("failed to accept/program gateway test-nohost-gateway: %v", err)
	}

	t.Logf("Created gateway %s with a listener with no hostname", gateway.Name)

	err = wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(context context.Context) (bool, error) {
		dnsRecords := &iov1.DNSRecordList{}
		// List all DNSRecords from the default operand namespace.
		if err := kclient.List(context, dnsRecords, client.InNamespace(operatorcontroller.DefaultOperandNamespace)); err != nil {
			t.Logf("failed to list DNSRecords: %v; retrying...", err)
			return false, nil
		}

		for _, record := range dnsRecords.Items {
			if record.Labels["gateway.networking.k8s.io/gateway-name"] == gateway.Name {
				t.Fatalf("dnsrecord found while not expected: %v", err)
			}
		}
		t.Logf("No DNSRecord for gateway listener with no hostname, continuing polling...")
		return false, nil
	})
	t.Logf("Confirmed no DNSRecord created for gateway listener with no hostname.")
}

func testGatewayAPIInfrastructureAnnotations(t *testing.T) {
	// This test uses AWS-specific annotations, so skip on other platforms
	if infraConfig.Status.PlatformStatus == nil {
		t.Skip("Skipping test: platform status is nil")
	}
	if infraConfig.Status.PlatformStatus.Type != configv1.AWSPlatformType {
		t.Skipf("Skipping test on platform %q: test is specific to AWS", infraConfig.Status.PlatformStatus.Type)
	}

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gatewayName := "test-gateway-infra-annotations"

	// Create a gateway with infrastructure annotations
	// Use a unique wildcard hostname to avoid conflicts with other gateways
	gateway := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayName,
			Namespace: operatorcontroller.DefaultOperandNamespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gatewayClass.Name),
			Infrastructure: &gatewayapiv1.GatewayInfrastructure{
				Annotations: map[gatewayapiv1.AnnotationKey]gatewayapiv1.AnnotationValue{
					"service.beta.kubernetes.io/aws-load-balancer-internal": "true",
				},
			},
			Listeners: []gatewayapiv1.Listener{{
				Name:     "http",
				Hostname: ptr.To(gatewayapiv1.Hostname(fmt.Sprintf("*.infra-annotations.%s", dnsConfig.Spec.BaseDomain))),
				Port:     80,
				Protocol: "HTTP",
			}},
		},
	}

	t.Logf("Creating gateway %s with infrastructure annotations...", gatewayName)
	if err := createWithRetryOnError(t, t.Context(), gateway, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create gateway %s: %v", gatewayName, err)
	}

	t.Cleanup(func() {
		if err := kclient.Delete(context.TODO(), gateway); err != nil {
			if errors.IsNotFound(err) {
				return
			}
			t.Errorf("Failed to delete gateway %q: %v", gateway.Name, err)
		}
	})

	// Wait for the gateway to be accepted and programmed
	if _, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, gatewayName); err != nil {
		t.Fatalf("Failed to accept/program gateway %s: %v", gatewayName, err)
	}

	// Wait for the service to be created and verify it has the expected annotation
	// Use label selectors to find the service (same approach as the gateway-service-dns controller)
	// Istio converts the controller name "openshift.io/gateway-controller/v1" to the label value
	// "openshift.io-gateway-controller-v1" by replacing slashes with dashes
	managedLabelValue := strings.ReplaceAll(operatorcontroller.OpenShiftGatewayClassControllerName, "/", "-")
	interval, timeout := 5*time.Second, 3*time.Minute
	t.Logf("Polling for up to %v to verify that service for gateway %q has the expected annotation...", timeout, gatewayName)
	if err := wait.PollUntilContextTimeout(t.Context(), interval, timeout, false, func(ctx context.Context) (bool, error) {
		// List services with the gateway labels
		var services corev1.ServiceList
		listOpts := []client.ListOption{
			client.MatchingLabels{
				"gateway.istio.io/managed":               managedLabelValue,
				"gateway.networking.k8s.io/gateway-name": gatewayName,
			},
			client.InNamespace(gateway.Namespace),
		}
		if err := kclient.List(ctx, &services, listOpts...); err != nil {
			t.Logf("Failed to list services for gateway %s: %v; retrying...", gatewayName, err)
			return false, nil
		}

		if len(services.Items) == 0 {
			t.Logf("No services found for gateway %s yet; retrying...", gatewayName)
			return false, nil
		}

		if len(services.Items) > 1 {
			t.Fatalf("Expected 1 service for gateway %s, found %d", gatewayName, len(services.Items))
		}

		service := services.Items[0]

		// Check if the annotation is present on the service
		annotationKey := "service.beta.kubernetes.io/aws-load-balancer-internal"
		if value, ok := service.Annotations[annotationKey]; ok {
			if value == "true" {
				t.Logf("Found expected annotation %s=%s on service %s", annotationKey, value, service.Name)
				return true, nil
			}
			t.Logf("Service %s has annotation %s but value is %q, expected %q; retrying...", service.Name, annotationKey, value, "true")
			return false, nil
		}

		t.Logf("Service %s does not have annotation %s yet; retrying...", service.Name, annotationKey)
		return false, nil
	}); err != nil {
		t.Fatalf("Failed to observe the expected annotation on service for gateway %s: %v", gatewayName, err)
	}

	t.Logf("Successfully verified that infrastructure annotation was propagated to service for gateway %s", gatewayName)
}

func testGatewayAPIInternalLoadBalancer(t *testing.T) {
	ctx := t.Context()
	platform := infraConfig.Status.PlatformStatus.Type

	supportedPlatforms := map[configv1.PlatformType]map[gatewayapiv1.AnnotationKey]gatewayapiv1.AnnotationValue{
		configv1.AWSPlatformType: {
			"service.beta.kubernetes.io/aws-load-balancer-internal": "true",
		},
		configv1.AzurePlatformType: {
			"service.beta.kubernetes.io/azure-load-balancer-internal": "true",
		},
		configv1.GCPPlatformType: {
			"cloud.google.com/load-balancer-type": "Internal",
		},
	}

	if _, supported := supportedPlatforms[platform]; !supported {
		t.Skipf("Test is not supported on platform %q, skipping...", platform)
	}

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gatewayName := "test-gateway-internal-lb"

	gateway := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayName,
			Namespace: operatorcontroller.DefaultOperandNamespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gatewayClass.Name),
			Infrastructure: &gatewayapiv1.GatewayInfrastructure{
				Annotations: supportedPlatforms[platform],
			},
			Listeners: []gatewayapiv1.Listener{{
				Name:     "http",
				Hostname: ptr.To(gatewayapiv1.Hostname(fmt.Sprintf("*.internal-lb.%s", dnsConfig.Spec.BaseDomain))),
				Port:     80,
				Protocol: "HTTP",
			}},
		},
	}

	// create gateway and wait for it to be programmed
	t.Logf("Creating gateway %s", gatewayName)
	if err := createWithRetryOnError(t, ctx, gateway, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create gateway %s: %v", gatewayName, err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), gateway); err != nil {
			if !errors.IsNotFound(err) {
				t.Logf("Failed to delete gateway %v: %v", gatewayName, err)
			}
		}
	})

	if _, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, gatewayName); err != nil {
		t.Fatalf("Failed to program gateway %s: %v", gatewayName, err)
	}

	lbService := &corev1.Service{}
	var hostname string
	if err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, false, func(context context.Context) (bool, error) {

		if err := kclient.Get(ctx, operatorcontroller.LoadBalancerServiceNameFromGatewayName(gatewayName), lbService); err != nil {
			t.Logf("Unable to get the LoadBalancer service, retrying...")
			return false, nil
		}
		switch {
		case platform == configv1.AWSPlatformType:
			if len(lbService.Status.LoadBalancer.Ingress) > 0 {
				hostname = lbService.Status.LoadBalancer.Ingress[0].Hostname
			}
			if strings.Contains(hostname, "internal") {
				t.Logf("The gateway %s, has successfully created an internal LoadBalancer service on the %s platform.", gatewayName, platform)
				return true, nil
			}
			t.Logf("The hostname is empty or does not contain the correct substring, retrying...")
			return false, nil
		case platform == configv1.AzurePlatformType || platform == configv1.GCPPlatformType:
			var ip netip.Addr
			var err error
			if len(lbService.Status.LoadBalancer.Ingress) > 0 {
				hostname = lbService.Status.LoadBalancer.Ingress[0].IP
			}
			ip, err = netip.ParseAddr(hostname)
			if err != nil {
				t.Logf("The hostname does not have a valid IP Address, retrying...")
				return false, nil
			}
			if ip.IsPrivate() {
				t.Logf("The gateway %s, has successfully created an internal LoadBalancer service on the %s platform.", gatewayName, platform)
				return true, nil
			} else {
				t.Errorf("The gateway %s, does not have a private IP address on the LoadBalancer service", gatewayName)
			}
		}
		return false, nil
	}); err != nil {
		t.Fatalf("The gateway %s, has failed to create an internal LoadBalancer service on the %s platform.", gatewayName, platform)
	}
}

func testGatewayAPIListenerSetSupport(t *testing.T) {
	listenerSetNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("listenerset-e2e-"))

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gatewayName := "gateway-listenerset"

	gateway := createListenerSetGateway(t, gatewayClass, gatewayName, &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{
			From: ptr.To(gatewayapiv1.NamespacesFromAll),
		},
	})
	domain := "gws." + dnsConfig.Spec.BaseDomain

	listenerHostname := fmt.Sprintf("listenerset.%s", domain)
	listenerSetSecretName := "listenerset-cert"
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, listenerSetSecretName, listenerHostname); err != nil {
		t.Fatalf("Failed to create ListenerSet certificate secret: %v", err)
	}

	listenerSetName := "test-listenerset"
	listenerSet := createListenerSet(t, gateway, listenerSetNamespace.Name, listenerSetName, listenerHostname, listenerSetSecretName, "https-app", nil)
	assertListenerSetStatus(t, listenerSet, true)

	createListenerSetBackend(t, listenerSetNamespace.Name, "listenerset-backend")

	routeName := "listenerset-route"
	httpRoute := createListenerSetHTTPRoute(t, routeName, listenerSetNamespace.Name, listenerSetName, listenerSetNamespace.Name, listenerHostname, "listenerset-backend", "https-app")

	if httpRoute, err = assertHttpRouteSuccessful(t, listenerSetNamespace.Name, routeName, gateway); err != nil {
		t.Fatalf("HTTPRoute attached to ListenerSet was not accepted: %v", err)
	}
	if httpRoute.Status.Parents[0].ParentRef.Name != gatewayapiv1.ObjectName(listenerSetName) {
		t.Fatalf("HTTPRoute did not attach to ListenerSet %s: %+v", listenerSetName, httpRoute.Status.Parents)
	}
	if err := assertHttpRouteListenerSetConnection(t, listenerHostname, gateway); err != nil {
		t.Fatalf("HTTPRoute attached to ListenerSet did not connect: %v", err)
	}

}

func testGatewayAPIListenerSetAllowedListeners(t *testing.T) {
	listenerSetNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("listenerset-allowed-"))
	unmatchedNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("listenerset-unmatched-"))

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	labelNamespace(t, listenerSetNamespace, map[string]string{"listenerset": "allowed"})
	domain := "gws." + dnsConfig.Spec.BaseDomain

	noneGateway := createListenerSetGateway(t, gatewayClass, "gateway-listenerset-none", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{From: ptr.To(gatewayapiv1.NamespacesFromNone)},
	})
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, "listenerset-none-cert", fmt.Sprintf("none.%s", domain)); err != nil {
		t.Fatalf("Failed to create ListenerSet certificate secret for None: %v", err)
	}
	noneListenerSet := createListenerSet(t, noneGateway, listenerSetNamespace.Name, "listenerset-none", fmt.Sprintf("none.%s", domain), "listenerset-none-cert", "https-app", nil)
	assertListenerSetStatus(t, noneListenerSet, false)

	sameGateway := createListenerSetGateway(t, gatewayClass, "gateway-listenerset-same", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{From: ptr.To(gatewayapiv1.NamespacesFromSame)},
	})
	sameSecret, err := ensureGatewayTLSSecret(t, operatorcontroller.DefaultOperandNamespace, "listenerset-same-cert", fmt.Sprintf("same.%s", domain))
	if err != nil {
		t.Fatalf("Failed to create ListenerSet certificate secret for Same: %v", err)
	}
	// This secret requires explicit cleanup because it is not
	// in a namespace that is automatically cleaned up.
	t.Cleanup(func() {
		deleteWithRetryOnError(t, context.Background(), sameSecret, DefaultRetryTimeout)
	})
	sameListenerSet := createListenerSet(t, sameGateway, operatorcontroller.DefaultOperandNamespace, "listenerset-same", fmt.Sprintf("same.%s", domain), "listenerset-same-cert", "https-app", nil)
	assertListenerSetStatus(t, sameListenerSet, true)

	selectorGateway := createListenerSetGateway(t, gatewayClass, "gateway-listenerset-selector", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{
			From: ptr.To(gatewayapiv1.NamespacesFromSelector),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"listenerset": "allowed"},
			},
		},
	})
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, "listenerset-selector-cert", fmt.Sprintf("selector.%s", domain)); err != nil {
		t.Fatalf("Failed to create ListenerSet certificate secret for Selector: %v", err)
	}
	selectorListenerSet := createListenerSet(t, selectorGateway, listenerSetNamespace.Name, "listenerset-selector", fmt.Sprintf("selector.%s", domain), "listenerset-selector-cert", "https-app", nil)
	assertListenerSetStatus(t, selectorListenerSet, true)

	if _, err := ensureGatewayTLSSecret(t, unmatchedNamespace.Name, "listenerset-unmatched-cert", fmt.Sprintf("unmatched.%s", domain)); err != nil {
		t.Fatalf("Failed to create ListenerSet certificate secret for unmatched Selector case: %v", err)
	}
	unmatchedListenerSet := createListenerSet(t, selectorGateway, unmatchedNamespace.Name, "listenerset-unmatched", fmt.Sprintf("unmatched.%s", domain), "listenerset-unmatched-cert", "https-app", nil)
	assertListenerSetStatus(t, unmatchedListenerSet, false)

	allGateway := createListenerSetGateway(t, gatewayClass, "gateway-listenerset-all", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{From: ptr.To(gatewayapiv1.NamespacesFromAll)},
	})
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, "listenerset-all-cert", fmt.Sprintf("all.%s", domain)); err != nil {
		t.Fatalf("Failed to create ListenerSet certificate secret for All: %v", err)
	}
	allListenerSet := createListenerSet(t, allGateway, listenerSetNamespace.Name, "listenerset-all", fmt.Sprintf("all.%s", domain), "listenerset-all-cert", "https-app", nil)
	assertListenerSetStatus(t, allListenerSet, true)
}

func testGatewayAPIListenerSetAllowedRoutes(t *testing.T) {
	listenerSetNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("allowed-routes-listenerset-"))
	selectorRouteNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("allowed-routes-selector-"))
	unmatchedRouteNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("allowed-routes-unmatched-"))
	allRouteNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("allowed-routes-all-"))

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	labelNamespace(t, selectorRouteNamespace, map[string]string{"allowed-routes": "selector"})
	gateway := createListenerSetGateway(t, gatewayClass, "gateway-allowed-routes", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{
			From: ptr.To(gatewayapiv1.NamespacesFromAll),
		},
	})
	domain := "gws." + dnsConfig.Spec.BaseDomain
	createListenerSetBackend(t, listenerSetNamespace.Name, "allowed-routes-backend")
	createListenerSetBackend(t, selectorRouteNamespace.Name, "allowed-routes-backend")
	createListenerSetBackend(t, unmatchedRouteNamespace.Name, "allowed-routes-backend")
	createListenerSetBackend(t, allRouteNamespace.Name, "allowed-routes-backend")

	tests := []struct {
		name           string
		allowedRoutes  *gatewayapiv1.AllowedRoutes
		routeNamespace string
		expectAccepted bool
	}{
		{
			name: "Same",
			allowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{From: ptr.To(gatewayapiv1.NamespacesFromSame)},
			},
			routeNamespace: listenerSetNamespace.Name,
			expectAccepted: true,
		},
		{
			name: "Selector match",
			allowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{
					From: ptr.To(gatewayapiv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"allowed-routes": "selector"},
					},
				},
			},
			routeNamespace: selectorRouteNamespace.Name,
			expectAccepted: true,
		},
		{
			name: "Selector does not match",
			allowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{
					From: ptr.To(gatewayapiv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"allowed-routes": "selector"},
					},
				},
			},
			routeNamespace: unmatchedRouteNamespace.Name,
			expectAccepted: false,
		},
		{
			name: "All",
			allowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{From: ptr.To(gatewayapiv1.NamespacesFromAll)},
			},
			routeNamespace: allRouteNamespace.Name,
			expectAccepted: true,
		},
		{
			name: "Empty defaults to Same namespaces",
			allowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{},
			},
			routeNamespace: allRouteNamespace.Name,
			expectAccepted: false, // Empty RouteNamespace.From defaults to Same, not All.
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listenerSetName := "listenerset-" + strings.ToLower(strings.ReplaceAll(test.name, " ", "-"))
			routeName := "route-" + strings.ToLower(strings.ReplaceAll(test.name, " ", "-"))
			hostname := fmt.Sprintf("%s.%s", strings.ToLower(strings.ReplaceAll(test.name, " ", "-")), domain)
			listenerSetSecretName := "listenerset-" + strings.ToLower(strings.ReplaceAll(test.name, " ", "-")) + "-cert"
			if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, listenerSetSecretName, hostname); err != nil {
				t.Fatalf("Failed to create ListenerSet certificate secret: %v", err)
			}

			listenerSet := createListenerSet(t, gateway, listenerSetNamespace.Name, listenerSetName, hostname, listenerSetSecretName, "https", test.allowedRoutes)
			assertListenerSetStatus(t, listenerSet, true)
			httpRoute := createListenerSetHTTPRoute(t, routeName, test.routeNamespace, listenerSetName, listenerSetNamespace.Name, hostname, "allowed-routes-backend", "https")
			assertListenerSetHTTPRouteAccepted(t, httpRoute, listenerSetName, test.expectAccepted)
		})
	}
}

// testGatewayAPIListenerSetDNSResolution verifies that a hostname in a ListenerSet
// is covered by its parent Gateway's wildcard DNS and that a connection to the
// resolved address reaches the Gateway load balancer.
// Certificate management is not tested here, as it is handled elsewhere.
func testGatewayAPIListenerSetDNSResolution(t *testing.T) {
	if !isDNSManagementSupported(t) {
		t.Skip("this test can only be executed on platforms that support managed DNS")
	}

	listenerSetNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("test-adopted-dns-"))
	// This label is used later to identify the namespace selected by AllowedListeners.
	labelNamespace(t, listenerSetNamespace, map[string]string{"name": "test-adopted-dns"})

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gatewayName := "gateway-listenerset-dns"
	// Use a dedicated subdomain so this wildcard does not overlap the
	// suite-scoped test-gateway (*.gws.<baseDomain>).
	domain := "listenerset-dns." + dnsConfig.Spec.BaseDomain
	gatewayWildcardHostname := fmt.Sprintf("*.%s", domain)
	listenerHostname := fmt.Sprintf("test-adopted-dns.%s", domain)

	gateway := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayName,
			Namespace: operatorcontroller.DefaultOperandNamespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gatewayClass.Name),
			AllowedListeners: &gatewayapiv1.AllowedListeners{
				Namespaces: &gatewayapiv1.ListenerNamespaces{
					From: ptr.To(gatewayapiv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"name": "test-adopted-dns"},
					},
				},
			},
			Listeners: []gatewayapiv1.Listener{{
				Name:     "tls",
				Hostname: ptr.To(gatewayapiv1.Hostname(gatewayWildcardHostname)),
				Port:     443,
				Protocol: gatewayapiv1.TLSProtocolType,
				TLS: &gatewayapiv1.ListenerTLSConfig{
					Mode: ptr.To(gatewayapiv1.TLSModePassthrough),
				},
			}},
		},
	}
	if err := createWithRetryOnError(t, context.Background(), gateway, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create Gateway %s: %v", gatewayName, err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), gateway); err != nil && !kerrors.IsNotFound(err) {
			t.Logf("Failed to delete Gateway %s: %v", gatewayName, err)
		}
	})
	if _, err := assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, gatewayName); err != nil {
		t.Fatalf("Failed to program Gateway %s: %v", gatewayName, err)
	}

	listenerSet := buildListenerSetWithListeners(gateway, listenerSetNamespace.Name, "test-adopted-dns", []gatewayapiv1.ListenerEntry{{
		Name:     "tls",
		Hostname: ptr.To(gatewayapiv1.Hostname(listenerHostname)),
		Port:     443,
		Protocol: gatewayapiv1.TLSProtocolType,
		TLS: &gatewayapiv1.ListenerTLSConfig{
			Mode: ptr.To(gatewayapiv1.TLSModePassthrough),
		},
	}})
	listenerSet = createListenerSetObject(t, listenerSet)
	assertListenerSetStatus(t, listenerSet, true)

	backendName := "listenerset-dns-backend"
	backendSecretName := backendName + "-cert"
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, backendSecretName, listenerHostname); err != nil {
		t.Fatalf("Failed to create TLSRoute backend certificate secret: %v", err)
	}
	createListenerSetTLSBackend(t, listenerSetNamespace.Name, backendName, backendSecretName)
	tlsRoute := createListenerSetTLSRoute(t, "listenerset-dns-route", listenerSetNamespace.Name, listenerSet.Name, listenerSet.Namespace, listenerHostname, backendName, "tls")
	assertListenerSetTLSRouteAccepted(t, tlsRoute, listenerSet.Name)

	gatewayAddresses := waitForGatewayLoadBalancerAddresses(t, gateway)

	// ListenerSet hostnames are covered by the parent Gateway's wildcard
	// DNS record; they do not yet get their own DNSRecord.
	gatewayWildcardDNSName := gatewayWildcardHostname + "."
	gatewayWildcardDNSRecordName := operatorcontroller.GatewayDNSRecordName(gateway, gatewayWildcardDNSName)
	// Ensure the parent Gateway's wildcard DNSRecord is published.
	require.NoError(t, assertDNSRecord(t, gatewayWildcardDNSRecordName), "failed to ensure wildcard DNSRecord for Gateway listener")

	gatewayWildcardDNSRecord := &iov1.DNSRecord{}
	require.NoError(t, kclient.Get(t.Context(), gatewayWildcardDNSRecordName, gatewayWildcardDNSRecord), "failed to get wildcard DNSRecord for Gateway listener")
	require.NotEmpty(t, gatewayWildcardDNSRecord.Spec.Targets, "wildcard DNSRecord for Gateway listener has no targets")
	// The wildcard DNSRecord must target the Gateway load balancer.
	require.Truef(
		t,
		containsAny(gatewayWildcardDNSRecord.Spec.Targets, gatewayAddresses),
		"Gateway wildcard DNSRecord must target the Gateway load balancer; dnsRecordTargets=%v gatewayAddresses=%v",
		gatewayWildcardDNSRecord.Spec.Targets,
		gatewayAddresses,
	)
	// Ensure the ListenerSet hostname has no DNSRecord of its own.
	require.NoError(t, assertExpectedDNSRecords(t, map[expectedDnsRecord]dnsRecordExpectation{
		{dnsName: listenerHostname + ".", gatewayName: gateway.Name}: expectDNSRecordAbsent(),
	}), "failed to ensure ListenerSet hostname has no DNSRecord")

	t.Logf("Listener hostname under test: %s", listenerHostname)
	// Ensure the hostname in the listenerSet resolves.
	lsAddrs := assertDNSResolution(t, listenerHostname)
	require.NotEmpty(t, lsAddrs, "failed to resolve the hostname %q in the ListenerSet", listenerHostname)

	// A TLS handshake proves that traffic traverses the TLSRoute and reaches
	// its backend; this can't be tested without a TLSRoute, because a routeless
	// passthrough listener does not program Envoy.
	require.NoError(t, assertListenerSetTLSCertificate(t, lsAddrs, listenerHostname, listenerHostname))
	t.Logf("Successfully completed ListenerSet connection via Gateway wildcard hostname resolution")
}

func testGatewayAPIListenerSetLongestMatchingSNI(t *testing.T) {
	listenerSetNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("listenerset-sni-"))

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gateway := createListenerSetGateway(t, gatewayClass, "gateway-listenerset-sni", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{
			From: ptr.To(gatewayapiv1.NamespacesFromAll),
		},
	})

	// Use a dedicated subdomain so this wildcard does not overlap the
	// suite-scoped test-gateway (*.gws.<baseDomain>).
	domain := fmt.Sprintf("listenerset-sni.%s", dnsConfig.Spec.BaseDomain)
	wildcardHostname := fmt.Sprintf("*.%s", domain)
	exactHostname := fmt.Sprintf("app.%s", domain)

	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, "listenerset-wildcard-sni-cert", wildcardHostname); err != nil {
		t.Fatalf("Failed to create wildcard ListenerSet certificate secret: %v", err)
	}
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, "listenerset-exact-sni-cert", exactHostname); err != nil {
		t.Fatalf("Failed to create exact-hostname ListenerSet certificate secret: %v", err)
	}

	wildcardListenerSet := createListenerSet(t, gateway, listenerSetNamespace.Name, "listenerset-wildcard-sni", wildcardHostname, "listenerset-wildcard-sni-cert", "https", nil)
	assertListenerSetStatus(t, wildcardListenerSet, true)

	exactListenerSet := createListenerSet(t, gateway, listenerSetNamespace.Name, "listenerset-exact-sni", exactHostname, "listenerset-exact-sni-cert", "https", nil)
	assertListenerSetStatus(t, exactListenerSet, true)

	// Both ListenerSets attach to the same parent Gateway. The Gateway merges
	// their listeners, and certificate selection must prefer the exact
	// hostname over the wildcard hostname during a TLS handshake.
	assertGatewayAttachedListenerSets(t, gateway, 2)

	gatewayAddresses := waitForGatewayLoadBalancerAddresses(t, gateway)
	var resolvedAddresses []string
	for _, gatewayAddress := range gatewayAddresses {
		resolvedAddresses = append(resolvedAddresses, assertDNSResolution(t, gatewayAddress)...)
	}
	t.Logf("Successfully resolved gateway addresses: %v", resolvedAddresses)

	require.NotEmpty(t, resolvedAddresses, "failed to resolve Gateway load-balancer addresses %v", gatewayAddresses)
	// Handshake with the exact hostname matches returned certificate's hostname and common name (not the wildcard hostname).
	require.NoError(t, assertListenerSetTLSCertificate(t, resolvedAddresses, exactHostname, exactHostname))
	// Handshake with another hostname only matches wildcard certificate.
	require.NoError(t, assertListenerSetTLSCertificate(t, resolvedAddresses, fmt.Sprintf("other.%s", domain), wildcardHostname))
	t.Logf("Successfully verified that ListenerSet longest matching SNI prevails")
}

func testGatewayAPIListenerSetConflictedConditions(t *testing.T) {
	listenerSetNamespace := createNamespace(t, names.SimpleNameGenerator.GenerateName("listenerset-conflict-"))

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		t.Fatalf("Failed to create gatewayclass: %v", err)
	}

	gateway := createListenerSetGateway(t, gatewayClass, "gateway-listenerset-conflict", &gatewayapiv1.AllowedListeners{
		Namespaces: &gatewayapiv1.ListenerNamespaces{
			From: ptr.To(gatewayapiv1.NamespacesFromAll),
		},
	})
	domain := "gws." + dnsConfig.Spec.BaseDomain
	hostnameConflict := fmt.Sprintf("hostname-conflict.%s", domain)
	hostnameConflictSecret := "listenerset-hostname-conflict-cert"
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, hostnameConflictSecret, hostnameConflict); err != nil {
		t.Fatalf("Failed to create hostname-conflict certificate secret: %v", err)
	}
	firstHostnameListenerSet := createListenerSetWithListeners(t, gateway, listenerSetNamespace.Name, "listenerset-hostname-conflict-first", []gatewayapiv1.ListenerEntry{
		buildHTTPSListenerEntry("https-first", hostnameConflict, hostnameConflictSecret, 8081, nil),
	})
	secondHostnameListenerSet := createListenerSetWithListeners(t, gateway, listenerSetNamespace.Name, "listenerset-hostname-conflict-second", []gatewayapiv1.ListenerEntry{
		buildHTTPSListenerEntry("https-second", hostnameConflict, hostnameConflictSecret, 8081, nil),
	})
	// The first should not be conflicted, but the second should be conflicted.
	assertListenerSetNotConflicted(t, firstHostnameListenerSet, "https-first")
	assertListenerSetConflictedReason(t, secondHostnameListenerSet, "https-second", gatewayapiv1.ListenerEntryReasonHostnameConflict)

	protocolConflictHostname := fmt.Sprintf("protocol-conflict.%s", domain)
	protocolConflictSecret := "listenerset-protocol-conflict-cert"
	if _, err := ensureGatewayTLSSecret(t, listenerSetNamespace.Name, protocolConflictSecret, protocolConflictHostname); err != nil {
		t.Fatalf("Failed to create protocol-conflict certificate secret: %v", err)
	}
	protocolConflictListenerSet := createListenerSetWithListeners(t, gateway, listenerSetNamespace.Name, "listenerset-protocol-conflict", []gatewayapiv1.ListenerEntry{
		buildHTTPListenerEntry("http", protocolConflictHostname, 8082),
		buildHTTPSListenerEntry("https", protocolConflictHostname, protocolConflictSecret, 8082, nil),
	})
	// The listener with protocol http should not be conflicted,
	// but the one with protocol https should be conflicted.
	assertListenerSetNotConflicted(t, protocolConflictListenerSet, "http")
	assertListenerSetConflictedReason(t, protocolConflictListenerSet, "https", gatewayapiv1.ListenerEntryReasonProtocolConflict)
	// Istio does not currently implement the ListenerConflict reason.
}

// testOperatorDegradedCondition verifies that unmanaged Gateway API CRDs affect
// the ingress cluster operator's Degraded status.
func testOperatorDegradedCondition(t *testing.T) {
	// Ensure that the ingress operator is not in a Degraded state
	// to prevent conflicts with the unmanaged Gateway API CRDs logic.
	expectedDegraded := []configv1.ClusterOperatorStatusCondition{
		{
			Type:   configv1.OperatorDegraded,
			Status: configv1.ConditionFalse,
			Reason: "IngressNotDegraded",
		},
	}
	if err := waitForClusterOperatorConditions(t, kclient, expectedDegraded...); err != nil {
		t.Fatalf("Operator should be Degraded=False: %v", err)
	}

	// Create test CRDs to check if the ingress cluster operator
	// transitions to the Degraded state.
	ensureTestCRDs(t)
	expectedDegraded = []configv1.ClusterOperatorStatusCondition{
		{
			Type:   configv1.OperatorDegraded,
			Status: configv1.ConditionTrue,
			Reason: "GatewayAPICRDsDegraded",
		},
	}
	if err := waitForClusterOperatorConditions(t, kclient, expectedDegraded...); err != nil {
		t.Errorf("Did not get expected Degraded=True condition: %v", err)
	}

	// Remove the experimental CRDs to checks that the ingress cluster operator
	// recovers from the Degraded state.
	deleteTestCRDs(t)
	expectedDegraded = []configv1.ClusterOperatorStatusCondition{
		{
			Type:   configv1.OperatorDegraded,
			Status: configv1.ConditionFalse,
			Reason: "IngressNotDegraded",
		},
	}
	if err := waitForClusterOperatorConditions(t, kclient, expectedDegraded...); err != nil {
		t.Errorf("Did not get expected Degraded=False condition: %v", err)
	}
}

// ensureCRDs tests that the Gateway API custom resource definitions exist.
func ensureCRDs(t *testing.T) {
	t.Helper()
	for _, crdName := range crdNames {
		crdVersions, err := assertCRDExists(t, crdName)
		if err != nil {
			t.Fatalf("failed to find crd %s: %v", crdName, err)
		}
		t.Logf("Found CRD %s with the following served versions: %s", crdName, strings.Join(crdVersions, ", "))
	}
}

// deleteCRDs deletes Gateway API custom resource definitions.
func deleteCRDs(t *testing.T) {
	t.Helper()
	crdClient := gatewayAPICRDClient(t)

	for _, crdName := range crdNames {
		err := deleteExistingCRD(t, crdClient, crdName)
		if err != nil {
			t.Errorf("failed to delete crd %s: %v", crdName, err)
		}
	}
}

// ensureGatewayObjectCreation tests that gateway class, gateway, and http route objects can be created.
func ensureGatewayObjectCreation(t *testing.T, ns *corev1.Namespace) error {
	var domain string

	gatewayClass, err := createGatewayClass(t, operatorcontroller.OpenShiftDefaultGatewayClassName, operatorcontroller.OpenShiftGatewayClassControllerName)
	if err != nil {
		return fmt.Errorf("feature gate was enabled, but gateway class object could not be created: %v", err)
	}
	// We don't need to delete the gateway class so there is no cleanup function for it.

	// Use the dnsConfig base domain set up in TestMain.
	domain = "gws." + dnsConfig.Spec.BaseDomain

	testGateway, err := createGateway(t, gatewayClass, testGatewayName, operatorcontroller.DefaultOperandNamespace, domain)
	if err != nil {
		return fmt.Errorf("feature gate was enabled, but gateway object could not be created: %v", err)
	}
	// The gateway is cleaned up in TestGatewayAPI.

	hostname := names.SimpleNameGenerator.GenerateName("test-hostname-")
	defaultRoutename = hostname + "." + domain

	_, err = createHttpRoute(t, ns.Name, "test-httproute", operatorcontroller.DefaultOperandNamespace, defaultRoutename, testGatewayName+"-"+operatorcontroller.OpenShiftDefaultGatewayClassName, testGateway)
	if err != nil {
		return fmt.Errorf("feature gate was enabled, but http route object could not be created: %v", err)
	}
	// The http route is cleaned up when the namespace is deleted.

	// Create BackendTLSPolicy and ReferenceGrant CR instances. The operator
	// installs these CRDs but does not reconcile them, so this validates
	// the CRD schemas are functional and objects can be persisted.
	createBackendTLSPolicy(t, ns)
	createReferenceGrant(t, ns)

	return nil
}

// deleteTestCRDs deletes test Gateway API custom resource definitions.
func deleteTestCRDs(t *testing.T) {
	t.Helper()
	crdClient := gatewayAPICRDClient(t)

	for _, crdName := range testCRDNames {
		err := deleteExistingCRD(t, crdClient, crdName)
		if err != nil {
			t.Errorf("failed to delete crd %s: %v", crdName, err)
		}
	}
}

// ensureTestCRDs creates test Gateway API custom resource definitions.
func ensureTestCRDs(t *testing.T) {
	crdClient := gatewayAPICRDClient(t)
	for _, crdName := range testCRDNames {
		if _, err := createCRD(t, crdClient, crdName); err != nil {
			t.Fatalf("failed to create test crd %q: %v", crdName, err)
		} else {
			t.Logf("created test crd %q", crdName)
		}
	}
}

// ensureGatewayObjectSuccess tests that gateway class, gateway, and http route objects were accepted as valid,
// and that a curl to the application via the http route returns with a valid response.
func ensureGatewayObjectSuccess(t *testing.T, ns *corev1.Namespace) []string {
	errs := []string{}
	gateway := &gatewayapiv1.Gateway{}

	t.Log("Making sure the gatewayclass is created and accepted...")
	_, err := assertGatewayClassSuccessful(t, operatorcontroller.OpenShiftDefaultGatewayClassName)
	if err != nil {
		errs = append(errs, error.Error(err))
	}

	t.Log("Making sure the gateway is created and accepted...")
	gateway, err = assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, testGatewayName)
	if err != nil {
		errs = append(errs, error.Error(err))
	}

	// Keep going even if there was an error; the gateway might be partially
	// configured, and the test should report what is or isn't as expected.

	t.Log("Verifying HPA is enabled...")
	var expectedMinReplicas = 2
	if infraConfig.Status.InfrastructureTopology == configv1.SingleReplicaTopologyMode {
		expectedMinReplicas = 1
	}
	assertHorizontalPodAutoscalerEnabled(t, operatorcontroller.DefaultOperandNamespace, testGatewayName, operatorcontroller.OpenShiftDefaultGatewayClassName, expectedMinReplicas)

	assertProxyDeployCustomConfigurations(t, operatorcontroller.DefaultOperandNamespace, testGatewayName, operatorcontroller.OpenShiftDefaultGatewayClassName)

	t.Log("Making sure the httproute is created and accepted...")
	_, err = assertHttpRouteSuccessful(t, ns.Name, "test-httproute", gateway)
	if err != nil {
		errs = append(errs, error.Error(err))
	} else {
		t.Log("Validating the connectivity to the backend application via the httproute...")
		err = assertHttpRouteConnection(t, defaultRoutename, gateway)
		if err != nil {
			errs = append(errs, error.Error(err))
		}
	}

	return errs
}

func createPrometheusClient(t *testing.T) prometheusv1.API {
	t.Helper()
	kubeConfig, err := config.GetConfig()
	if err != nil {
		t.Fatalf("failed to get kube config: %v", err)
	}
	kubeClient, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		t.Fatalf("failed to create kube client: %v", err)
	}
	routeClient, err := routev1client.NewForConfig(kubeConfig)
	if err != nil {
		t.Fatalf("failed to create route client: %v", err)
	}
	prometheusClient, err := metrics.NewPrometheusClient(t.Context(), kubeClient, routeClient)
	if err != nil {
		t.Fatalf("failed to create Prometheus client: %v", err)
	}
	return prometheusClient
}

func assertMetricValue(t *testing.T, client prometheusv1.API, query string, expected float64, msg string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		result, _, _, err := client.Query(t.Context(), query, time.Now())
		if err != nil {
			t.Logf("failed to query Prometheus: %v", err)
			return false
		}
		vector, ok := result.(model.Vector)
		if !ok {
			t.Logf("unexpected result type: %T", result)
			return false
		}
		if len(vector) == 0 {
			t.Logf("metric not yet available (empty vector)")
			return false
		}
		t.Logf("metric found: labels=%v value=%v", vector[0].Metric, vector[0].Value)
		return float64(vector[0].Value) == expected
	}, 2*time.Minute, 5*time.Second, msg)
}

func assertMetricGone(t *testing.T, client prometheusv1.API, query string, msg string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		result, _, _, err := client.Query(t.Context(), query, time.Now())
		if err != nil {
			t.Logf("failed to query Prometheus: %v", err)
			return false
		}
		vector, ok := result.(model.Vector)
		if !ok {
			return false
		}
		if len(vector) > 0 {
			t.Logf("metric still present: labels=%v value=%v", vector[0].Metric, vector[0].Value)
			return false
		}
		return true
	}, 2*time.Minute, 5*time.Second, msg)
}
