//go:build e2e
// +build e2e

package e2e

import (
	"testing"
	"time"
)

// Define default timeouts
const (
	DefaultRetryTimeout = 2 * time.Minute
)

// TestAll is the entrypoint for `make test-e2e` unless you override
// with: make TEST=Test<foo> test-e2e.
//
// The overriding goal of this test is to run as many tests in
// parallel as possible before running those tests that must run serially. There
// are two goals: 1) cut down on test execution time and 2) provide
// explicit ordering for tests that do not expect a rolling update of
// ingresscontroller pods because a previous test modified the
// ingressconfig object and the defer logic for cleanup is still
// runnng when the new test starts.
func TestAll(t *testing.T) {
	// This call to Run() will not return until all of its
	// parallel subtests complete. Each "parallel" test must
	// invoke t.Parallel().
	t.Run("parallel", func(t *testing.T) {
		t.Run("TestAWSELBConnectionIdleTimeout", TestAWSELBConnectionIdleTimeout)
		t.Run("TestClientTLS", TestClientTLS)
		t.Run("TestMTLSWithCRLs", TestMTLSWithCRLs)
		t.Run("TestCRLUpdate", TestCRLUpdate)
		t.Run("TestContainerLogging", TestContainerLogging)
		t.Run("TestContainerLoggingMaxLength", TestContainerLoggingMaxLength)
		t.Run("TestContainerLoggingMinLength", TestContainerLoggingMinLength)
		t.Run("TestCustomErrorpages", TestCustomErrorpages)
		t.Run("TestCustomIngressClass", TestCustomIngressClass)
		t.Run("TestDomainNotMatchingBase", TestDomainNotMatchingBase)
		t.Run("TestUnsupportedConfigOverride", TestUnsupportedConfigOverride)
		t.Run("TestForwardedHeaderPolicyAppend", TestForwardedHeaderPolicyAppend)
		t.Run("TestForwardedHeaderPolicyIfNone", TestForwardedHeaderPolicyIfNone)
		t.Run("TestForwardedHeaderPolicyNever", TestForwardedHeaderPolicyNever)
		t.Run("TestForwardedHeaderPolicyReplace", TestForwardedHeaderPolicyReplace)
		t.Run("TestHAProxyTimeouts", TestHAProxyTimeouts)
		t.Run("TestHAProxyTimeoutsRejection", TestHAProxyTimeoutsRejection)
		t.Run("TestCookieLen", TestCookieLen)
		t.Run("TestHTTPCookieCapture", TestHTTPCookieCapture)
		t.Run("TestHTTPHeaderBufferSize", TestHTTPHeaderBufferSize)
		t.Run("TestHTTPHeaderCapture", TestHTTPHeaderCapture)
		t.Run("TestHeaderNameCaseAdjustment", TestHeaderNameCaseAdjustment)
		t.Run("TestHealthCheckIntervalIngressController", TestHealthCheckIntervalIngressController)
		t.Run("TestHostNetworkEndpointPublishingStrategy", TestHostNetworkEndpointPublishingStrategy)
		t.Run("TestHostedClusterCustomRouterReadiness", TestHostedClusterCustomRouterReadiness)
		t.Run("TestIngressControllerScale", TestIngressControllerScale)
		t.Run("TestIngressControllerServiceNameCollision", TestIngressControllerServiceNameCollision)
		t.Run("TestInternalLoadBalancer", TestInternalLoadBalancer)
		t.Run("TestInternalLoadBalancerGlobalAccessGCP", TestInternalLoadBalancerGlobalAccessGCP)
		t.Run("TestLoadBalancingAlgorithmUnsupportedConfigOverride", TestLoadBalancingAlgorithmUnsupportedConfigOverride)
		t.Run("TestLocalWithFallbackOverrideForNodePortService", TestLocalWithFallbackOverrideForNodePortService)
		t.Run("TestNetworkLoadBalancer", TestNetworkLoadBalancer)
		t.Run("TestNodePortServiceEndpointPublishingStrategy", TestNodePortServiceEndpointPublishingStrategy)
		t.Run("TestProxyProtocolAPI", TestProxyProtocolAPI)
		t.Run("TestRouteAdmissionPolicy", TestRouteAdmissionPolicy)
		t.Run("TestRouterCompressionParsing", TestRouterCompressionParsing)
		t.Run("TestScopeChange", TestScopeChange)
		t.Run("TestSyslogLogging", TestSyslogLogging)
		t.Run("TestTLSSecurityProfile", TestTLSSecurityProfile)
		t.Run("TestTunableMaxConnectionsInvalidValues", TestTunableMaxConnectionsInvalidValues)
		t.Run("TestTunableMaxConnectionsValidValues", TestTunableMaxConnectionsValidValues)
		t.Run("TestTunableRouterKubeletProbesForCustomIngressController", TestTunableRouterKubeletProbesForCustomIngressController)
		t.Run("TestUniqueDomainRejection", TestUniqueDomainRejection)
		t.Run("TestUniqueIdHeader", TestUniqueIdHeader)
		t.Run("TestUserDefinedIngressController", TestUserDefinedIngressController)
		t.Run("TestIngressOperatorCacheIsNotGlobal", TestIngressOperatorCacheIsNotGlobal)
		t.Run("TestDeleteIngressControllerShouldClearRouteStatus", TestDeleteIngressControllerShouldClearRouteStatus)
		t.Run("TestIngressControllerRouteSelectorUpdateShouldClearRouteStatus", TestIngressControllerRouteSelectorUpdateShouldClearRouteStatus)
		t.Run("TestIngressControllerNamespaceSelectorUpdateShouldClearRouteStatus", TestIngressControllerNamespaceSelectorUpdateShouldClearRouteStatus)
		t.Run("TestReloadInterval", TestReloadInterval)
		t.Run("TestAWSLBTypeChange", TestAWSLBTypeChange)
		t.Run("TestAllowedSourceRanges", TestAllowedSourceRanges)
		t.Run("TestAllowedSourceRangesStatus", TestAllowedSourceRangesStatus)
		t.Run("TestSourceRangesProgressingAndEvaluationConditionsDetectedStatuses", TestSourceRangesProgressingAndEvaluationConditionsDetectedStatuses)
		t.Run("TestUnmanagedDNSToManagedDNSIngressController", TestUnmanagedDNSToManagedDNSIngressController)
		t.Run("TestManagedDNSToUnmanagedDNSIngressController", TestManagedDNSToUnmanagedDNSIngressController)
		t.Run("TestUnmanagedDNSToManagedDNSInternalIngressController", TestUnmanagedDNSToManagedDNSInternalIngressController)
		t.Run("TestRouteMetricsControllerOnlyRouteSelector", TestRouteMetricsControllerOnlyRouteSelector)
		t.Run("TestRouteMetricsControllerOnlyNamespaceSelector", TestRouteMetricsControllerOnlyNamespaceSelector)
		t.Run("TestRouteMetricsControllerRouteAndNamespaceSelector", TestRouteMetricsControllerRouteAndNamespaceSelector)
		t.Run("TestSetIngressControllerResponseHeaders", TestSetIngressControllerResponseHeaders)
		t.Run("TestSetRouteResponseHeaders", TestSetRouteResponseHeaders)
		t.Run("TestReconcileInternalService", TestReconcileInternalService)
		t.Run("TestConnectTimeout", TestConnectTimeout)
		t.Run("TestAWSLBSubnets", TestAWSLBSubnets)
		t.Run("TestUnmanagedAWSLBSubnets", TestUnmanagedAWSLBSubnets)
		t.Run("TestAWSEIPAllocationsForNLB", TestAWSEIPAllocationsForNLB)
		t.Run("TestAWSNLBProtocol", TestAWSNLBProtocol)
		t.Run("TestAWSNLBDefaultProtocol", TestAWSNLBDefaultProtocol)
		t.Run("TestAWSNLBUpgradeAnnotationPreservation", TestAWSNLBUpgradeAnnotationPreservation)
		t.Run("TestAWSLBTypeTransitionSafety", TestAWSLBTypeTransitionSafety)
		t.Run("TestUnmanagedAWSEIPAllocations", TestUnmanagedAWSEIPAllocations)
		t.Run("TestAWSSecurityGroupsForNLB", TestAWSSecurityGroupsForNLB)
		t.Run("TestUnmanagedAWSSecurityGroups", TestUnmanagedAWSSecurityGroups)
		t.Run("Test_IdleConnectionTerminationPolicyImmediate", Test_IdleConnectionTerminationPolicyImmediate)
		t.Run("Test_IdleConnectionTerminationPolicyDeferred", Test_IdleConnectionTerminationPolicyDeferred)
		t.Run("Test_HTTPKeepAliveTimeout", Test_HTTPKeepAliveTimeout)
		t.Run("TestSecureRedirectCorrectness", TestSecureRedirectCorrectness)
		t.Run("TestMaxConnectionsMetric", TestMaxConnectionsMetric)
	})

	t.Run("serial", func(t *testing.T) {
		t.Run("TestDefaultIngressControllerSteadyConditions", TestDefaultIngressControllerSteadyConditions)
		t.Run("TestClusterOperatorStatusRelatedObjects", TestClusterOperatorStatusRelatedObjects)
		t.Run("TestConfigurableRouteNoConsumingUserNoRBAC", TestConfigurableRouteNoConsumingUserNoRBAC)
		t.Run("TestConfigurableRouteNoSecretNoRBAC", TestConfigurableRouteNoSecretNoRBAC)
		t.Run("TestConfigurableRouteRBAC", TestConfigurableRouteRBAC)
		t.Run("TestDefaultIngressCertificate", TestDefaultIngressCertificate)
		t.Run("TestDefaultIngressClass", TestDefaultIngressClass)
		t.Run("TestOperatorRecreatesItsClusterOperator", TestOperatorRecreatesItsClusterOperator)
		t.Run("TestAWSLBTypeDefaulting", TestAWSLBTypeDefaulting)
		t.Run("TestAWSResourceTagsChanged", TestAWSResourceTagsChanged)
		t.Run("TestHstsPolicyWorks", TestHstsPolicyWorks)
		t.Run("TestIngressStatus", TestIngressStatus)
		t.Run("TestLocalWithFallbackOverrideForLoadBalancerService", TestLocalWithFallbackOverrideForLoadBalancerService)
		t.Run("TestOperatorSteadyConditions", TestOperatorSteadyConditions)
		t.Run("TestPodDisruptionBudgetExists", TestPodDisruptionBudgetExists)
		t.Run("TestProxyProtocolOnAWS", TestProxyProtocolOnAWS)
		t.Run("TestRouteHTTP2EnableAndDisableIngressController", TestRouteHTTP2EnableAndDisableIngressController)
		t.Run("TestRouteHardStopAfterEnableOnIngressController", TestRouteHardStopAfterEnableOnIngressController)
		t.Run("TestRouteHardStopAfterTestInvalidDuration", TestRouteHardStopAfterTestInvalidDuration)
		t.Run("TestRouteHardStopAfterTestOneDayDuration", TestRouteHardStopAfterTestOneDayDuration)
		t.Run("TestRouteHardStopAfterTestZeroLengthDuration", TestRouteHardStopAfterTestZeroLengthDuration)
		t.Run("TestRouteNbthreadIngressController", TestRouteNbthreadIngressController)
		t.Run("TestRouterCompressionOperation", TestRouterCompressionOperation)
		t.Run("TestUpdateDefaultIngressControllerSecret", TestUpdateDefaultIngressControllerSecret)
		t.Run("TestCanaryRoute", TestCanaryRoute)
		t.Run("TestCanaryWithMTLS", TestCanaryWithMTLS)
		t.Run("TestCanaryRouteClearsSpecHost", TestCanaryRouteClearsSpecHost)
		t.Run("TestCanaryNodePlacementTolerations", TestCanaryNodePlacementTolerations)
		t.Run("TestRouteHTTP2EnableAndDisableIngressConfig", TestRouteHTTP2EnableAndDisableIngressConfig)
		t.Run("TestRouteHardStopAfterEnableOnIngressConfig", TestRouteHardStopAfterEnableOnIngressConfig)
		t.Run("TestRouteHardStopAfterEnableOnIngressControllerHasPriorityOverIngressConfig", TestRouteHardStopAfterEnableOnIngressControllerHasPriorityOverIngressConfig)
		t.Run("TestHostNetworkPortBinding", TestHostNetworkPortBinding)
		t.Run("TestDashboardCreation", TestDashboardCreation)
		// TestGatewayAPI creates a test ServiceMeshControlPlane (SMCP) resource,
		// which triggers the creation of a mutating webhook for all pods in the cluster.
		// This introduces a race condition where any pod creation request between
		// the webhook's creation and the SMCP pod becoming ready can fail with:
		//
		// failed calling webhook "sidecar-injector.istio.io": failed to call webhook:
		// no endpoints available for service "istiod-openshift-gateway"
		//
		// Serializing the test ensures it runs in isolation with other tests,
		// preventing any impact of the mutating webhook on pod creation in the cluster
		t.Run("TestGatewayAPI", TestGatewayAPI)
		// TestMultiHAProxyUpgradeableCondition checks a ClusterOperator resource condition,
		// its state could be changed by other parallel tests. Isolating the test ensures that
		// the ClusterOperator/ingress resource reports only "default" ingress and the ingress
		// resource being tested.
		t.Run("TestMultiHAProxyUpgradeableCondition", TestMultiHAProxyUpgradeableCondition)
		// TestGatewayAPITLSScannerSetup skips unless GATEWAYAPI_TLS_SCANNER_SETUP=1
		// (make gatewayapi-tls-scanner-setup). It intentionally leaves Gateway
		// resources for the CI TLS scanner and must not run during normal e2e.
		t.Run("TestGatewayAPITLSScannerSetup", TestGatewayAPITLSScannerSetup)
		// TestGatewayAPIUnmanagedUpgrade skips unless
		// GATEWAYAPI_UNMANAGED_UPGRADE_PHASE is set (make
		// gatewayapi-unmanaged-upgrade-setup and make
		// gatewayapi-unmanaged-upgrade-verify).  Its setup phase
		// intentionally leaves Gateway API in Unmanaged mode for a
		// subsequent upgrade and must not run during normal e2e.
		t.Run("TestGatewayAPIUnmanagedUpgrade", TestGatewayAPIUnmanagedUpgrade)
		t.Run("TestIngressControllerConditionsMetricAfterRestart", TestIngressControllerConditionsMetricAfterRestart)
		// TestIngressControllerCustomEndpoints must run last because
		// modifying Infrastructure.spec.platformSpec.aws.serviceEndpoints
		// triggers MachineConfig re-rendering, causing a full cluster
		// node rollout. Running it last avoids disrupting other tests.
		t.Run("TestIngressControllerCustomEndpoints", TestIngressControllerCustomEndpoints)
	})
}
