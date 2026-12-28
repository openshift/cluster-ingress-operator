package qe

import (
	"context"
	"fmt"
	"strconv"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	testutil "github.com/openshift/cluster-ingress-operator/tests-extension/test"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// The Gateway API cases in this file were migrated from
// openshift-tests-private/test/extended/router/gatewayapi.go. Cases already
// covered by origin OTE were not duplicated: OCP-83185 by
// origin/test/extended/router/gatewayapi_upgrade.go and OCP-88552 by
// origin/test/extended/router/gatewayapicontroller.go (LB, Service, and
// DNSRecord creation and recreation). Each case carries its OCP ID as a label.
var _ = g.Describe("[sig-network-edge][OTP][Level0][Feature:Router] Network_Edge Component_GatewayAPI", func() {
	var (
		ctx        context.Context
		kc         kubernetes.Interface
		dc         dynamic.Interface
		restConfig *rest.Config
	)

	g.BeforeEach(func() {
		ctx = context.Background()
		var err error
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		restConfig, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to build REST config from KUBECONFIG")
		kc, err = kubernetes.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create kubernetes client")
		dc, err = dynamic.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create dynamic client")
		testutil.SkipOnUnsupportedGatewayPlatform(ctx, dc)
	})

	//Author:iamin
	g.It("Ensure that RBAC works correctly for gatewayAPI resources for unprivileged users", g.Label("OCP-81976"), func() {
		const (
			testNS    = "ocp81976-gwapi"
			className = "gwapi-ocp81976"
			gateway   = "gateway81976"
			userSA    = "gwapi-unprivileged"
			routeName = "route81976"
		)
		baseDomain, err := testutil.GetBaseDomain(ctx, dc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the cluster base domain")
		gatewayHost := "*.gwapi." + baseDomain
		routeHost := routeName + ".gwapi." + baseDomain

		g.By("1. Create a test namespace, backend, and namespace-admin service account")
		o.Expect(testutil.CreateTestNamespace(ctx, kc, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func() {
			o.Expect(testutil.CleanupTestNamespace(ctx, kc, testNS, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", testNS)
		}()
		o.Expect(testutil.CreateWebServerPodAndService(ctx, kc, testNS)).To(o.Succeed(), "failed to create web server in %s", testNS)
		testutil.CreateNamespaceAdminServiceAccount(ctx, kc, testNS, userSA)
		userClient := testutil.NewImpersonatingDynamicClient(restConfig, fmt.Sprintf("system:serviceaccount:%s:%s", testNS, userSA))

		g.By("2. Create a GatewayClass and wait until it is Accepted")
		created, err := testutil.CreateGatewayClass(ctx, dc, className)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create GatewayClass %s", className)
		if created {
			defer testutil.DeleteGatewayClass(ctx, dc, className)
		}
		o.Expect(testutil.WaitForGatewayClassCondition(ctx, dc, className, "Accepted", "True", 5*time.Minute)).To(o.Succeed(), "GatewayClass %s was never accepted", className)

		g.By("3. Create a Gateway as admin in the openshift-ingress namespace")
		// Reference a parameters ConfigMap so the generated Deployment's pod
		// template is annotated as an OpenShift management workload from initial
		// creation. The ConfigMap must exist before the Gateway, or the
		// provisioner rejects the parametersRef. Create it first and remove it
		// after the Gateway (defers run last-in-first-out).
		paramsCM := gateway + "-mgmt-params"
		o.Expect(testutil.CreateGatewayManagementWorkloadParams(ctx, kc, testutil.IngressNamespace, paramsCM)).To(o.Succeed(), "failed to create gateway parameters ConfigMap %s/%s", testutil.IngressNamespace, paramsCM)
		defer testutil.CleanupConfigMap(ctx, kc, testutil.IngressNamespace, paramsCM, g.GinkgoWriter)
		o.Expect(testutil.CreateGatewayWithParametersRef(ctx, dc, gateway, testutil.IngressNamespace, className, gatewayHost, paramsCM)).To(o.Succeed(), "failed to create Gateway %s/%s", testutil.IngressNamespace, gateway)
		defer testutil.DeleteGateway(ctx, dc, testutil.IngressNamespace, gateway)
		o.Expect(testutil.WaitForGatewayCondition(ctx, dc, testutil.IngressNamespace, gateway, "Programmed", "True", 2*time.Minute)).To(o.Succeed(), "Gateway %s/%s was never programmed", testutil.IngressNamespace, gateway)
		testutil.ExpectGatewayDeploymentManagementWorkload(ctx, kc, testutil.IngressNamespace, gateway, className)

		g.By("4. An unprivileged user cannot create a Gateway in openshift-ingress")
		_, err = testutil.CreateGatewayWithClient(ctx, userClient, "user-gateway-ingress", testutil.IngressNamespace, className, "*.user."+baseDomain)
		if err == nil {
			// Register admin cleanup before failing the test on this RBAC regression.
			defer testutil.DeleteGateway(context.Background(), dc, testutil.IngressNamespace, "user-gateway-ingress")
			g.Fail("unprivileged user unexpectedly created a Gateway in " + testutil.IngressNamespace)
		}
		o.Expect(apierrors.IsForbidden(err)).To(o.BeTrue(), "expected Forbidden for unprivileged Gateway creation, got: %v", err)
		o.Expect(err.Error()).To(o.ContainSubstring(`cannot create resource "gateways"`), "unexpected error text for unprivileged Gateway creation")
		o.Expect(err.Error()).To(o.ContainSubstring(fmt.Sprintf("in the namespace %q", testutil.IngressNamespace)), "unexpected error namespace for unprivileged Gateway creation")

		g.By("5. A namespace admin cannot create a Gateway in its own namespace")
		_, err = testutil.CreateGatewayWithClient(ctx, userClient, "user-gateway", testNS, className, "*.user2."+baseDomain)
		o.Expect(apierrors.IsForbidden(err)).To(o.BeTrue(), "expected Forbidden for namespace-admin Gateway creation, got: %v", err)
		o.Expect(err.Error()).To(o.ContainSubstring(`cannot create resource "gateways"`), "unexpected error text for namespace-admin Gateway creation")
		o.Expect(err.Error()).To(o.ContainSubstring(fmt.Sprintf("in the namespace %q", testNS)), "unexpected error namespace for namespace-admin Gateway creation")

		g.By("6. The user can create an HTTPRoute, but it is rejected by the listener selector")
		o.Expect(testutil.CreateHTTPRoute(ctx, userClient, testNS, routeName, gateway, testutil.IngressNamespace, routeHost, "service-unsecure", 8080)).To(o.Succeed(), "failed to create HTTPRoute %s/%s", testNS, routeName)
		defer testutil.DeleteHTTPRoute(ctx, dc, testNS, routeName)
		o.Expect(testutil.WaitForHTTPRouteParentCondition(ctx, dc, testNS, routeName, "Accepted", "False", "NotAllowedByListeners", 2*time.Minute)).To(o.Succeed(), "HTTPRoute %s/%s was not rejected by the listener", testNS, routeName)

		g.By("7. Label the namespace with the Gateway selector")
		ns, err := kc.CoreV1().Namespaces().Get(ctx, testNS, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get namespace %s", testNS)
		if ns.Labels == nil {
			ns.Labels = map[string]string{}
		}
		ns.Labels["app"] = "gwapi"
		_, err = kc.CoreV1().Namespaces().Update(ctx, ns, metav1.UpdateOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to label namespace %s", testNS)

		g.By("8. The HTTPRoute is now accepted")
		o.Expect(testutil.WaitForHTTPRouteParentCondition(ctx, dc, testNS, routeName, "Accepted", "True", "", 2*time.Minute)).To(o.Succeed(), "HTTPRoute %s/%s was never accepted", testNS, routeName)
	})

	//Author:iamin
	g.It("View metrics showing who is using Gateway API [Serial]", g.Label("OCP-86110"), func() {
		const (
			className = "gwapi-ocp86110"
			gateway   = "gateway86110"
		)
		baseDomain, err := testutil.GetBaseDomain(ctx, dc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the cluster base domain")

		g.By("1. Create a GatewayClass and wait until it is Accepted")
		created, err := testutil.CreateGatewayClass(ctx, dc, className)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create GatewayClass %s", className)
		if created {
			defer testutil.DeleteGatewayClass(ctx, dc, className)
		}
		o.Expect(testutil.WaitForGatewayClassCondition(ctx, dc, className, "Accepted", "True", 5*time.Minute)).To(o.Succeed(), "GatewayClass %s was never accepted", className)

		g.By("2. Create a Gateway under the OpenShift GatewayClass")
		// Reference a parameters ConfigMap so the generated Deployment's pod
		// template is annotated as an OpenShift management workload from initial
		// creation. Create the ConfigMap before the Gateway, and remove it after
		// the Gateway (defers run last-in-first-out).
		paramsCM := gateway + "-mgmt-params"
		o.Expect(testutil.CreateGatewayManagementWorkloadParams(ctx, kc, testutil.IngressNamespace, paramsCM)).To(o.Succeed(), "failed to create gateway parameters ConfigMap %s/%s", testutil.IngressNamespace, paramsCM)
		defer testutil.CleanupConfigMap(ctx, kc, testutil.IngressNamespace, paramsCM, g.GinkgoWriter)
		o.Expect(testutil.CreateGatewayWithParametersRef(ctx, dc, gateway, testutil.IngressNamespace, className, "*.gwapi."+baseDomain, paramsCM)).To(o.Succeed(), "failed to create Gateway %s/%s", testutil.IngressNamespace, gateway)
		defer testutil.DeleteGateway(ctx, dc, testutil.IngressNamespace, gateway)
		o.Expect(testutil.WaitForGatewayCondition(ctx, dc, testutil.IngressNamespace, gateway, "Programmed", "True", 2*time.Minute)).To(o.Succeed(), "Gateway %s/%s was never programmed", testutil.IngressNamespace, gateway)
		testutil.ExpectGatewayDeploymentManagementWorkload(ctx, kc, testutil.IngressNamespace, gateway, className)

		g.By("3. Find a ready Prometheus pod and prepare the usage metric query")
		token, err := kc.CoreV1().ServiceAccounts("openshift-monitoring").CreateToken(ctx, "prometheus-k8s", &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to request a token for prometheus-k8s")
		pod, err := testutil.FindPrometheusPod(ctx, kc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to find a ready cluster Prometheus pod")
		url := "https://prometheus-k8s.openshift-monitoring.svc:9091/api/v1/"
		query := "query?query=openshift:gateway_api_usage:count"
		command := []string{"curl", "-k", "-s", "-H", "Authorization: Bearer " + token.Status.Token, url + query, "--connect-timeout", "10"}

		g.By("4. Confirm the metric matches the number of programmed OpenShift-managed Gateways")
		o.Expect(wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			expectedCount, err := testutil.CountProgrammedOpenShiftGateways(ctx, dc)
			if err != nil {
				return false, err
			}
			if expectedCount == 0 {
				return false, nil
			}
			stdout, _, err := testutil.ExecInPod(ctx, restConfig, kc, "openshift-monitoring", pod, "prometheus", command)
			if err != nil {
				// Do not log err or stderr: client-go can include the exec
				// request URL, which carries the bearer token, in the error.
				g.GinkgoWriter.Printf("prometheus query failed; retrying\n")
				return false, nil
			}
			// API state and the recording rule converge asynchronously. If the
			// count changed during the query, retry against the new count instead
			// of requiring other tests' or users' Gateways to disappear.
			currentCount, err := testutil.CountProgrammedOpenShiftGateways(ctx, dc)
			if err != nil {
				return false, err
			}
			if currentCount != expectedCount {
				return false, nil
			}
			g.GinkgoWriter.Printf("expecting gateway usage metric to report %d OpenShift-managed Gateways\n", expectedCount)
			return testutil.PrometheusSampleHasValue(stdout, map[string]string{"gateway_class_type": "openshift"}, strconv.Itoa(expectedCount)), nil
		})).To(o.Succeed(), "gateway usage metric never matched the number of programmed Gateways using accepted OpenShift GatewayClasses")
	})

	//Author:mjoseph
	g.It("Verify HorizontalPodAutoscaler is configured correctly for Gateway API based on infrastructure topology", g.Label("OCP-88574"), func() {
		const (
			className = "gwapi-ocp88574"
			gateway1  = "gateway-hpa-1"
			gateway2  = "gateway-hpa-2"
		)
		baseDomain, err := testutil.GetBaseDomain(ctx, dc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the cluster base domain")
		topology, err := testutil.GetInfrastructureTopology(ctx, dc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get infrastructure topology")
		expectedMinReplicas := int32(2)
		if topology == "SingleReplica" {
			expectedMinReplicas = 1
		}

		g.By("1. Create a GatewayClass and wait until it is Accepted")
		created, err := testutil.CreateGatewayClass(ctx, dc, className)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create GatewayClass %s", className)
		if created {
			defer testutil.DeleteGatewayClass(ctx, dc, className)
		}
		o.Expect(testutil.WaitForGatewayClassCondition(ctx, dc, className, "Accepted", "True", 5*time.Minute)).To(o.Succeed(), "GatewayClass %s was never accepted", className)

		g.By(fmt.Sprintf("2. Verify the istiod defaults ConfigMap uses minReplicas %d", expectedMinReplicas))
		cmName := "istio-openshift-gateway-gatewayclass-" + className
		o.Expect(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			cm, err := kc.CoreV1().ConfigMaps(testutil.IngressNamespace).Get(ctx, cmName, metav1.GetOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			minReplicas, maxReplicas, err := testutil.GatewayClassHPAConfig(cm.Data["horizontalPodAutoscaler"])
			if err != nil {
				return false, err
			}
			return minReplicas == expectedMinReplicas && maxReplicas == 10, nil
		})).To(o.Succeed(), "ConfigMap %s/%s does not contain the expected HPA configuration", testutil.IngressNamespace, cmName)

		g.By("3. Create the first Gateway and wait until it is Programmed")
		o.Expect(testutil.CreateGateway(ctx, dc, gateway1, testutil.IngressNamespace, className, "*.gwapi1."+baseDomain)).To(o.Succeed(), "failed to create Gateway %s/%s", testutil.IngressNamespace, gateway1)
		defer testutil.DeleteGateway(ctx, dc, testutil.IngressNamespace, gateway1)
		o.Expect(testutil.WaitForGatewayCondition(ctx, dc, testutil.IngressNamespace, gateway1, "Programmed", "True", 2*time.Minute)).To(o.Succeed(), "Gateway %s/%s was never programmed", testutil.IngressNamespace, gateway1)
		testutil.ExpectGatewayHPA(ctx, kc, testutil.IngressNamespace, gateway1+"-"+className, expectedMinReplicas)

		g.By("4. Create the second Gateway and wait until it is Programmed")
		o.Expect(testutil.CreateGateway(ctx, dc, gateway2, testutil.IngressNamespace, className, "*.gwapi2."+baseDomain)).To(o.Succeed(), "failed to create Gateway %s/%s", testutil.IngressNamespace, gateway2)
		defer testutil.DeleteGateway(ctx, dc, testutil.IngressNamespace, gateway2)
		o.Expect(testutil.WaitForGatewayCondition(ctx, dc, testutil.IngressNamespace, gateway2, "Programmed", "True", 2*time.Minute)).To(o.Succeed(), "Gateway %s/%s was never programmed", testutil.IngressNamespace, gateway2)
		testutil.ExpectGatewayHPA(ctx, kc, testutil.IngressNamespace, gateway2+"-"+className, expectedMinReplicas)
	})
})
