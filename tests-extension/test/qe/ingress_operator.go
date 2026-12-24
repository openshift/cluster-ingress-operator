package qe

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	testutil "github.com/openshift/cluster-ingress-operator/tests-extension/test"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var _ = g.Describe("[sig-network-edge][OTP][Level0][Feature:Router] Network_Edge Component_Ingress-Operator", func() {
	var (
		ctx           context.Context
		kubeClient    kubernetes.Interface
		dynamicClient dynamic.Interface
		restConfig    *rest.Config
	)

	g.BeforeEach(func() {
		ctx = context.Background()
		var err error
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		restConfig, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to build REST config from KUBECONFIG")
		kubeClient, err = kubernetes.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create kubernetes client")
		dynamicClient, err = dynamic.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create dynamic client")
	})

	// baseDomain resolves the cluster's base domain at the point of use.
	//
	// Deliberately not resolved in BeforeEach: dns.config/cluster does not
	// exist on MicroShift, so looking it up during shared setup failed every
	// spec in this file with a 404 before its own assertions ran
	// (OCPBUGS-132070).  Resolving it only in the specs that build an
	// IngressController domain keeps a platform-specific failure attributed
	// to the spec that needs the API instead of to the whole file.
	baseDomain := func() string {
		domain, err := testutil.GetBaseDomain(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get base domain")
		return domain
	}

	//Author:shudili
	g.It("misc tests for ingress operator", g.Label("OCP-26150"), func() {
		var (
			namespace          = testutil.OperatorNamespace
			servicemonitorName = "ingress-operator"
			rolebindingName    = "prometheus-k8s"
		)

		g.By(fmt.Sprintf("1. Check whether servicemonitor %s exists or not", servicemonitorName))
		sm, err := dynamicClient.Resource(testutil.ServicemonitorGVR).Namespace(namespace).Get(ctx, servicemonitorName, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "ServiceMonitor should exist")
		o.Expect(sm.GetName()).To(o.Equal(servicemonitorName))

		g.By(fmt.Sprintf("2. Check whether rolebinding %s exists or not", rolebindingName))
		rb, err := kubeClient.RbacV1().RoleBindings(namespace).Get(ctx, rolebindingName, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "RoleBinding should exist")
		o.Expect(rb.Name).To(o.Equal(rolebindingName))

		g.By(fmt.Sprintf("3. Check the openshift.io/cluster-monitoring label of the namespace %s, which should be true", namespace))
		ns, err := kubeClient.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(ns.Labels).To(o.HaveKeyWithValue("openshift.io/cluster-monitoring", "true"))
	})

	//Author:hongli
	g.It("The nodeSelector and tolerations of router deployment are controlled by ingresscontroller", g.Label("OCP-22633"), func() {
		var (
			icName = "ocp22633"
		)

		placement, err := testutil.GetDefaultPlacement(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		if placement == "ControlPlane" {
			g.Skip("Skip since nodeSelector is set to ControlPlane by default on this cluster")
		}

		icDomain := icName + "." + baseDomain()
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)

		g.By("1. Create one custom ingresscontroller")
		err = testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Ensure the nodeSelector and tolerations of router deployment is the default")
		deploy, err := testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(deploy.Spec.Template.Spec.NodeSelector).To(o.HaveKey("node-role.kubernetes.io/worker"))
		for _, t := range deploy.Spec.Template.Spec.Tolerations {
			o.Expect(string(t.Effect)).NotTo(o.Equal("NoSchedule"), "default tolerations should not contain NoSchedule")
		}

		g.By("3. Update the ingresscontroller nodeSelector and tolerations to deploy router pod to control-plane node")
		patch := `{"spec":{"nodePlacement":{"nodeSelector":{"matchLabels":{"node-role.kubernetes.io/control-plane":""}},"tolerations":[{"effect":"NoSchedule","operator":"Exists"}]}}}`
		err = testutil.PatchICMerge(ctx, dynamicClient, icName, patch)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 2, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Ensure the nodeSelector and tolerations of router deployment is updated")
		deploy, err = testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(deploy.Spec.Template.Spec.NodeSelector).To(o.HaveKey("node-role.kubernetes.io/control-plane"))
		foundNoSchedule := false
		for _, t := range deploy.Spec.Template.Spec.Tolerations {
			if string(t.Effect) == "NoSchedule" && string(t.Operator) == "Exists" {
				foundNoSchedule = true
				break
			}
		}
		o.Expect(foundNoSchedule).To(o.BeTrue(), "tolerations should contain NoSchedule/Exists")
	})

	//Author:mjoseph
	g.It("The namespaceSelector of router is controlled by ingresscontroller", g.Label("OCP-22636"), func() {
		var (
			icName  = "ocp22636"
			srvName = "service-unsecure"
			testNS  = "ocp22636-test-ns"
		)

		icDomain := icName + "." + baseDomain()
		routeHost := srvName + "." + icDomain
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		defer func(name string) {
			o.Expect(testutil.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)

		g.By("1. Create one custom ingresscontroller")
		err := testutil.CreateTestNamespace(ctx, kubeClient, testNS)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create a server pod and expose an unsecure service")
		err = testutil.CreateWebServerPodAndService(ctx, kubeClient, testNS)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateRoute(ctx, dynamicClient, testNS, srvName, srvName, routeHost)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("3. Label the namespace to 'namespace=router-test'")
		err = testutil.LabelNamespace(ctx, kubeClient, testNS, "namespace", "router-test")
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Patch the custom ingresscontroller with the namespaceSelector")
		oldPod, err := testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch := `{"spec":{"namespaceSelector":{"matchLabels":{"namespace":"router-test"}}}}`
		err = testutil.PatchICMerge(ctx, dynamicClient, icName, patch)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 2, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		newPod, err := testutil.WaitForNewRouterPod(ctx, kubeClient, icName, oldPod, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5. Check the haproxy config on the custom router pod to find the backend details of the " + testNS + " route")
		checkoutput, err := testutil.ExecInRouterPod(ctx, restConfig, kubeClient, newPod, `cat haproxy.config | grep "service-unsecure"`)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(checkoutput).To(o.ContainSubstring("backend be_http:" + testNS + ":" + srvName))

		g.By("6. Check the haproxy config on the custom router to confirm no backend details of other routes are present")
		_, canaryErr := testutil.ExecInRouterPod(ctx, restConfig, kubeClient, newPod, "cat haproxy.config | grep canary")
		o.Expect(canaryErr).To(o.HaveOccurred())
	})

	//Author:mjoseph
	g.It("The routeSelector of router is controlled by ingresscontroller", g.Label("OCP-22637"), func() {
		var (
			icName  = "ocp22637"
			srvName = "service-unsecure"
			testNS  = "ocp22637-test-ns"
		)

		icDomain := icName + "." + baseDomain()
		routeHost := srvName + "." + icDomain
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		defer func(name string) {
			o.Expect(testutil.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)

		g.By("1. Create one custom ingresscontroller")
		err := testutil.CreateTestNamespace(ctx, kubeClient, testNS)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create a server pod and expose an unsecure service")
		err = testutil.CreateWebServerPodAndService(ctx, kubeClient, testNS)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateRoute(ctx, dynamicClient, testNS, srvName, srvName, routeHost)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("3. Label the route to 'route=router-test'")
		err = testutil.LabelRoute(ctx, dynamicClient, testNS, srvName, "route", "router-test")
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Patch the custom ingresscontroller with the routeSelector")
		oldPod, err := testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch := `{"spec":{"routeSelector":{"matchLabels":{"route":"router-test"}}}}`
		err = testutil.PatchICMerge(ctx, dynamicClient, icName, patch)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 2, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		newPod, err := testutil.WaitForNewRouterPod(ctx, kubeClient, icName, oldPod, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5. Check the haproxy config on the custom router pod to find the backend details of the route for " + srvName)
		checkoutput, err := testutil.ExecInRouterPod(ctx, restConfig, kubeClient, newPod, `cat haproxy.config | grep "service-unsecure"`)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(checkoutput).To(o.ContainSubstring("backend be_http:" + testNS + ":" + srvName))

		g.By("6. Check the haproxy config on the custom router to confirm no backend details of other routes are present")
		_, canaryErr := testutil.ExecInRouterPod(ctx, restConfig, kubeClient, newPod, "cat haproxy.config | grep canary")
		o.Expect(canaryErr).To(o.HaveOccurred())
	})

	// bug: 2007246
	//
	// The fix for BZ 2007246 (which removed allowPrivilegeEscalation) was reverted
	// in d251584b5; 89ecdc61a then set allowPrivilegeEscalation: true deliberately,
	// because without an explicit request the router pods get assigned an SCC that
	// is too restrictive. haproxy later moved into a native sidecar, so the setting
	// now lives on the haproxy initContainer rather than the router container.
	//Author:shudili
	g.It("Ingress Controller sets allowPrivilegeEscalation on the haproxy container in the router deployment [Serial]", g.Label("OCP-56772"), func() {
		var (
			icName = "ocp56772"
		)

		icDomain := icName + "." + baseDomain()
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)

		g.By("1. Create a custom ingresscontroller")
		err := testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, icName, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Verify the haproxy container sets allowPrivilegeEscalation: true")
		deploy, err := testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		haproxyCtr, err := testutil.HAProxyContainer(deploy)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(haproxyCtr.SecurityContext).NotTo(o.BeNil(), "haproxy container should have a securityContext")
		o.Expect(haproxyCtr.SecurityContext.AllowPrivilegeEscalation).NotTo(o.BeNil(), "haproxy container should set allowPrivilegeEscalation explicitly")
		o.Expect(*haproxyCtr.SecurityContext.AllowPrivilegeEscalation).To(o.BeTrue(), "haproxy container should set allowPrivilegeEscalation: true")

		g.By("3. Get router pods and then delete one router pod")
		podNames1, err := testutil.GetRouterPodNames(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(len(podNames1)).To(o.BeNumerically(">", 0))
		routerPod := podNames1[0]
		err = kubeClient.CoreV1().Pods(testutil.IngressNamespace).Delete(ctx, routerPod, metav1.DeleteOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForPodDisappear(ctx, kubeClient, testutil.IngressNamespace, routerPod, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Get router pods again, and check if it is different with the previous router pod list")
		podNames2, err := testutil.GetRouterPodNames(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(len(podNames2)).To(o.Equal(len(podNames1)))
		o.Expect(strings.Join(podNames2, ",")).NotTo(o.Equal(strings.Join(podNames1, ",")))
	})

	//Author:shudili
	g.It("matchExpressions for routeSelector defined in an ingress-controller", g.Label("OCP-60012"), func() {
		var (
			icName  = "ocp60012"
			srvName = "service-unsecure"
			testNS  = "ocp60012-test-ns"
		)

		icDomain := icName + "." + baseDomain()
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		defer func(name string) {
			o.Expect(testutil.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)

		g.By("1. Create one custom ingresscontroller")
		err := testutil.CreateTestNamespace(ctx, kubeClient, testNS)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateWebServerPodAndService(ctx, kubeClient, testNS)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create 4 routes for the testing")
		for _, rn := range []string{"unsrv-1", "unsrv-2", "unsrv-3", "unsrv-4"} {
			err = testutil.CreateRoute(ctx, dynamicClient, testNS, rn, srvName, "")
			o.Expect(err).NotTo(o.HaveOccurred())
		}

		g.By("3. Add labels to 3 routes")
		err = testutil.LabelRoute(ctx, dynamicClient, testNS, "unsrv-1", "test", "aaa")
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.LabelRoute(ctx, dynamicClient, testNS, "unsrv-2", "test", "bbb")
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.LabelRoute(ctx, dynamicClient, testNS, "unsrv-3", "test", "ccc")
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Patch the custom ingress-controllers with In matchExpressions routeSelector")
		routerPod, err := testutil.WaitForRouterPod(ctx, kubeClient, icName, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch := `{"spec":{"routeSelector":{"matchExpressions":[{"key":"test","operator":"In","values":["aaa","bbb"]}]}}}`
		err = testutil.PatchICMergeAndWaitForPodDisappear(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5. Check if route unsrv-1 and unsrv-2 are admitted by the custom IC with In matchExpressions routeSelector, while route unsrv-3 and unsrv-4 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())

		g.By("6. Patch the custom ingress-controllers with NotIn matchExpressions routeSelector")
		routerPod, err = testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch = `{"spec":{"routeSelector":{"matchExpressions":[{"key":"test","operator":"NotIn","values":["aaa","bbb"]}]}}}`
		err = testutil.PatchICMergeAndWaitForPodDisappear(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("7. Check if route unsrv-3 and unsrv-4 are admitted by the custom IC with NotIn matchExpressions routeSelector, while route unsrv-1 and unsrv-2 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())

		g.By("8. Patch the custom ingress-controllers with Exists matchExpressions routeSelector")
		routerPod, err = testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch = `{"spec":{"routeSelector":{"matchExpressions":[{"key":"test","operator":"Exists"}]}}}`
		err = testutil.PatchICMergeAndWaitForPodDisappear(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("9. Check if route unsrv-1, unsrv-2 and unsrv-3 are admitted by the custom IC with Exists matchExpressions routeSelector, while route unsrv-4 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())

		g.By("10. Patch the custom ingress-controllers with DoesNotExist matchExpressions routeSelector")
		routerPod, err = testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch = `{"spec":{"routeSelector":{"matchExpressions":[{"key":"test","operator":"DoesNotExist"}]}}}`
		err = testutil.PatchICMergeAndWaitForPodDisappear(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("11. Check if route unsrv-4 is admitted by the custom IC with DoesNotExist matchExpressions routeSelector, while route unsrv-1, unsrv-2 and unsrv-3 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, testNS, "unsrv-3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
	})

	//Author:shudili
	g.It("matchExpressions for namespaceSelector defined in an ingress-controller", g.Label("OCP-60013"), func() {
		var (
			icName   = "ocp60013"
			srvName  = "service-unsecure"
			projects = []string{"ocp60013-ns1", "ocp60013-ns2", "ocp60013-ns3", "ocp60013-ns4"}
		)

		icDomain := icName + "." + baseDomain()
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		for _, p := range projects {
			defer func(name string) {
				o.Expect(testutil.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
			}(p)
		}

		g.By("1. Create one custom ingresscontroller")
		err := testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create an unsecure service and its backend pod, create the route in each of the 4 projects")
		for i, ns := range projects {
			err = testutil.CreateTestNamespace(ctx, kubeClient, ns)
			o.Expect(err).NotTo(o.HaveOccurred())
			err = testutil.CreateWebServerPodAndService(ctx, kubeClient, ns)
			o.Expect(err).NotTo(o.HaveOccurred())
			routeName := fmt.Sprintf("shard-ns%d", i+1)
			err = testutil.CreateRoute(ctx, dynamicClient, ns, routeName, srvName, "")
			o.Expect(err).NotTo(o.HaveOccurred())
		}

		g.By("3. Add labels to 3 projects")
		err = testutil.LabelNamespace(ctx, kubeClient, projects[0], "test", "aaa")
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.LabelNamespace(ctx, kubeClient, projects[1], "test", "bbb")
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.LabelNamespace(ctx, kubeClient, projects[2], "test", "ccc")
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Patch the custom ingresscontroller with In matchExpressions namespaceSelector")
		routerPod, err := testutil.WaitForRouterPod(ctx, kubeClient, icName, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch := `{"spec":{"namespaceSelector":{"matchExpressions":[{"key":"test","operator":"In","values":["aaa","bbb"]}]}}}`
		err = testutil.PatchICMergeAndWaitForRouterStop(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5. Check if route shard-ns1 and shard-ns2 are admitted by the custom IC with In matchExpressions namespaceSelector, while route shard-ns3 and shard-ns4 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[0], "shard-ns1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[1], "shard-ns2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[2], "shard-ns3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[3], "shard-ns4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())

		g.By("6. Patch the custom ingresscontroller with NotIn matchExpressions namespaceSelector")
		routerPod, err = testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch = `{"spec":{"namespaceSelector":{"matchExpressions":[{"key":"test","operator":"NotIn","values":["aaa","bbb"]}]}}}`
		err = testutil.PatchICMergeAndWaitForRouterStop(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("7. Check if route shard-ns3 and shard-ns4 are admitted by the custom IC with NotIn matchExpressions namespaceSelector, while route shard-ns1 and shard-ns2 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[2], "shard-ns3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[0], "shard-ns1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[1], "shard-ns2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[3], "shard-ns4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())

		g.By("8. Patch the custom ingresscontroller with Exists matchExpressions namespaceSelector")
		routerPod, err = testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch = `{"spec":{"namespaceSelector":{"matchExpressions":[{"key":"test","operator":"Exists"}]}}}`
		err = testutil.PatchICMergeAndWaitForRouterStop(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("9. Check if route shard-ns1, shard-ns2 and shard-ns3 are admitted by the custom IC with Exists matchExpressions namespaceSelector, while route shard-ns4 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[0], "shard-ns1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[1], "shard-ns2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[2], "shard-ns3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[3], "shard-ns4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())

		g.By("10. Patch the custom ingresscontroller with DoesNotExist matchExpressions namespaceSelector")
		routerPod, err = testutil.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred())
		patch = `{"spec":{"namespaceSelector":{"matchExpressions":[{"key":"test","operator":"DoesNotExist"}]}}}`
		err = testutil.PatchICMergeAndWaitForRouterStop(ctx, dynamicClient, kubeClient, icName, patch, routerPod, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("11. Check if route shard-ns4 is admitted by the custom IC with DoesNotExist matchExpressions namespaceSelector, while route shard-ns1, shard-ns2 and shard-ns3 not")
		o.Expect(testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, projects[3], "shard-ns4", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[0], "shard-ns1", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[1], "shard-ns2", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
		o.Expect(testutil.WaitForRouteNotAdmittedByIC(ctx, dynamicClient, projects[2], "shard-ns3", icName, testutil.DefaultTimeout)).NotTo(o.HaveOccurred())
	})

	// OCPBUGS-853
	//Author:shudili
	g.It("openshift ingress operator is failing to update router-certs [Serial]", g.Label("OCP-62530"), func() {
		var (
			icName        = "ocp62530"
			tlsSecretName = "custom-cert-62530"
		)

		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		defer testutil.CleanupSecret(ctx, kubeClient, testutil.IngressNamespace, tlsSecretName, g.GinkgoWriter)

		g.By("1. Create a CA and a user certificate for the router")
		_, certPEM, keyPEM, err := testutil.MakeTestCAAndCertificate("*.ocp62530.example.com", "*.ocp62530.example.com")
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create a tls secret in openshift-ingress ns")
		err = testutil.CreateTLSSecret(ctx, kubeClient, testutil.IngressNamespace, tlsSecretName, certPEM, keyPEM)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("3. Record the router-certs data count before creating the custom IC")
		secretBefore, err := kubeClient.CoreV1().Secrets("openshift-config-managed").Get(ctx, "router-certs", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		routerCertsCountBefore := len(secretBefore.Data)

		g.By("4. Create a custom ingresscontroller")
		err = testutil.CreateIC(ctx, dynamicClient, icName, icName+".example.com", testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5. Patch defaultCertificate with custom secret to the IC")
		patch := fmt.Sprintf(`{"spec":{"defaultCertificate":{"name":"%s"}}}`, tlsSecretName)
		err = testutil.PatchICMerge(ctx, dynamicClient, icName, patch)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 2, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("6. Verify the IC spec has the correct certificate name")
		ic, err := dynamicClient.Resource(testutil.IngressControllerGVR).Namespace(testutil.OperatorNamespace).Get(ctx, icName, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		certName := testutil.NestedString(ic.Object, "spec", "defaultCertificate", "name")
		o.Expect(certName).To(o.ContainSubstring(tlsSecretName))

		g.By("7. Check the router-certs in the openshift-config-managed namespace, the data count should not increase")
		secretAfter, err := kubeClient.CoreV1().Secrets("openshift-config-managed").Get(ctx, "router-certs", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(len(secretAfter.Data)).To(o.Equal(routerCertsCountBefore), "router-certs data count should not increase with custom IC cert")
	})

	// bug: https://issues.redhat.com/browse/OCPBUGS-6013
	//Author:asood
	g.It("Cluster ingress health checks and routes fail on swapping application router between public and private", g.Label("OCP-63832"), func() {
		var (
			icName = "ocp63832"
		)

		platform, err := testutil.GetClusterPlatform(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		if platform != "aws" {
			g.Skip("Test cases should be run on AWS cluster, skip for other platforms!!")
		}

		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)

		g.By("1. Create a custom ingress controller")
		err = testutil.CreateIC(ctx, dynamicClient, icName, "63832.test.com", testutil.WithCLB())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, icName, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Annotate ingress controller")
		annotatePatch := `{"metadata":{"annotations":{"ingress.operator.openshift.io/auto-delete-load-balancer":""}}}`
		err = testutil.PatchICMerge(ctx, dynamicClient, icName, annotatePatch)
		o.Expect(err).NotTo(o.HaveOccurred())

		strategyScope := []string{
			`{"spec":{"endpointPublishingStrategy":{"loadBalancer":{"scope":"Internal"},"type":"LoadBalancerService"}}}`,
			`{"spec":{"endpointPublishingStrategy":{"loadBalancer":{"scope":"External"},"type":"LoadBalancerService"}}}`,
		}

		g.By("3. Get the health check node port")
		svc, err := kubeClient.CoreV1().Services(testutil.IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		prevPort := svc.Spec.HealthCheckNodePort

		for i := 0; i < len(strategyScope); i++ {
			g.By("3. Change the endpoint publishing strategy")
			err = testutil.PatchICMerge(ctx, dynamicClient, icName, strategyScope[i])
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("3.1 Check the state of custom ingress operator")
			err = testutil.WaitForICAvailable(ctx, dynamicClient, icName, testutil.LongTimeout)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("3.4. Get new health check node port")
			var newPort int32
			waitErr := wait.PollUntilContextTimeout(ctx, 30*time.Second, testutil.LongTimeout, true, func(ctx context.Context) (bool, error) {
				svc, err := kubeClient.CoreV1().Services(testutil.IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
				if err != nil {
					return false, nil
				}
				if svc.Spec.HealthCheckNodePort != prevPort {
					newPort = svc.Spec.HealthCheckNodePort
					return true, nil
				}
				return false, nil
			})
			o.Expect(waitErr).NotTo(o.HaveOccurred(), "health check node port should change after scope swap")
			prevPort = newPort
		}
	})

	//Author:mjoseph
	g.It("Ingress operator support for private hosted zones in Shared VPC clusters", g.Label("OCP-64611"), func() {
		var (
			icExternal = "ocp64611external"
			icCLB      = "ocp64611clb"
		)

		g.By("Pre-flight check for the platform type")
		platform, err := testutil.GetClusterPlatform(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		if platform != "aws" {
			g.Skip("Test requires AWS platform")
		}

		g.By("Pre-flight check for the shared VPC platform")
		dnsConfig, err := dynamicClient.Resource(testutil.DnsConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		privateZoneIAMRole, _, _ := unstructured.NestedString(dnsConfig.Object, "spec", "platform", "aws", "privateZoneIAMRole")
		if privateZoneIAMRole == "" {
			g.Skip("Skip since this is not a shared vpc cluster")
		}

		g.By("1. Check the STS Role in the cluster")
		cr, err := dynamicClient.Resource(testutil.CredentialsReqGVR).Namespace("openshift-cloud-credential-operator").Get(ctx, "openshift-ingress", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		crJSON := testutil.ToJSON(cr.Object)
		o.Expect(crJSON).To(o.ContainSubstring("sts:AssumeRole"))

		g.By("2. Check whether the privateZoneIAMRole is created using the ARN")
		arnRegex := regexp.MustCompile(`arn:(aws|aws-cn|aws-us-gov):iam::[0-9]{12}:role/.*`)
		o.Expect(arnRegex.MatchString(privateZoneIAMRole)).To(o.BeTrue(), "privateZoneIAMRole should be a valid ARN")

		g.By("3. Check the default DNS management status")
		defaultDNSRecord, err := dynamicClient.Resource(testutil.DnsRecordGVR).Namespace(testutil.OperatorNamespace).Get(ctx, "default-wildcard", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		policy := testutil.NestedString(defaultDNSRecord.Object, "spec", "dnsManagementPolicy")
		o.Expect(policy).To(o.Equal("Managed"))

		g.By("4. Collecting the public zone and private zone id from dns config")
		privateZoneId, _, _ := unstructured.NestedString(dnsConfig.Object, "spec", "privateZone", "id")
		publicZoneId, _, _ := unstructured.NestedString(dnsConfig.Object, "spec", "publicZone", "id")

		g.By("5. Collecting zone details from default ingress controller and cross checking it with dns config details")
		defaultZones, _, _ := unstructured.NestedSlice(defaultDNSRecord.Object, "status", "zones")
		zonesJSON := testutil.ToJSON(defaultZones)
		o.Expect(zonesJSON).To(o.ContainSubstring(privateZoneId))
		if publicZoneId != "" {
			o.Expect(zonesJSON).To(o.ContainSubstring(publicZoneId))
		}

		g.By("6. Check the default dnsrecord of the ingress operator to confirm there is no degrades")
		for _, z := range defaultZones {
			zm, ok := z.(map[string]interface{})
			if !ok {
				continue
			}
			zConds, _ := zm["conditions"].([]interface{})
			for _, c := range zConds {
				cm, ok := c.(map[string]interface{})
				if !ok {
					continue
				}
				if cm["type"] == "Published" {
					o.Expect(cm["status"]).To(o.Equal("True"))
					o.Expect(cm["reason"]).To(o.Equal("ProviderSuccess"))
				}
			}
		}

		g.By("7. Create two custom ingresscontrollers")
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icExternal)
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icCLB)
		err = testutil.CreateIC(ctx, dynamicClient, icExternal, icExternal+"."+baseDomain(), testutil.WithExternalLB())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateIC(ctx, dynamicClient, icCLB, icCLB+"."+baseDomain(), testutil.WithCLB())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, icExternal, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, icCLB, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("8. Check the custom DNS management status")
		for _, recordName := range []string{icExternal + "-wildcard", icCLB + "-wildcard"} {
			record, err := dynamicClient.Resource(testutil.DnsRecordGVR).Namespace(testutil.OperatorNamespace).Get(ctx, recordName, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())
			p := testutil.NestedString(record.Object, "spec", "dnsManagementPolicy")
			o.Expect(p).To(o.Equal("Managed"))
		}

		g.By("9. Collecting zone details from custom ingress controller and cross checking it with dns zone details")
		for _, recordName := range []string{icExternal + "-wildcard", icCLB + "-wildcard"} {
			record, err := dynamicClient.Resource(testutil.DnsRecordGVR).Namespace(testutil.OperatorNamespace).Get(ctx, recordName, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())
			zones, _, _ := unstructured.NestedSlice(record.Object, "status", "zones")
			zJSON := testutil.ToJSON(zones)
			o.Expect(zJSON).To(o.ContainSubstring(privateZoneId))
			if publicZoneId != "" {
				o.Expect(zJSON).To(o.ContainSubstring(publicZoneId))
			}
		}

		g.By("10. Check the custom dnsrecord of the ingress operator to confirm there is no degrades")
		for _, recordName := range []string{icExternal + "-wildcard", icCLB + "-wildcard"} {
			record, err := dynamicClient.Resource(testutil.DnsRecordGVR).Namespace(testutil.OperatorNamespace).Get(ctx, recordName, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())
			zones, _, _ := unstructured.NestedSlice(record.Object, "status", "zones")
			for _, z := range zones {
				zm, ok := z.(map[string]interface{})
				if !ok {
					continue
				}
				zConds, _ := zm["conditions"].([]interface{})
				for _, c := range zConds {
					cm, ok := c.(map[string]interface{})
					if !ok {
						continue
					}
					if cm["type"] == "Published" {
						o.Expect(cm["status"]).To(o.Equal("True"))
						o.Expect(cm["reason"]).To(o.Equal("ProviderSuccess"))
					}
				}
			}
		}
	})

	// Including OCPBUGS-33657,OCPBUGS-35027 and OCPBUGS-35454 in OCP-75907
	// No ingress operator namespace on HyperShift guest cluster so this case is not available
	//Author:shudili
	g.It("Ingress Operator should not remain progressing after a clientca-configmap or service port change [Disruptive]", g.Label("OCP-75907"), func() {
		workerNodeCount, err := testutil.GetWorkerNodeCount(ctx, kubeClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		if workerNodeCount < 1 {
			g.Skip("Skipping as we at least need one Linux worker node")
		}

		testStartTime := metav1.Now()

		err = testutil.WaitForClusterOperatorNormal(ctx, dynamicClient, "ingress", testutil.ClusterOperatorTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "ingress ClusterOperator should be normal before test")

		// OCPBUGS-35027
		g.By("1. Create a configmap with empty configuration")
		cmName := "custom-ca35027"
		defer testutil.CleanupConfigMap(ctx, kubeClient, "openshift-config", cmName, g.GinkgoWriter)
		err = testutil.CreateConfigMap(ctx, kubeClient, "openshift-config", cmName)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create a ingresscontroller for OCPBUGS-35027")
		icName35027 := "bug35027"
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName35027)
		err = testutil.CreateIC(ctx, dynamicClient, icName35027, icName35027+"."+baseDomain(), testutil.WithPrivateLB(), testutil.WithClientTLS(cmName))
		o.Expect(err).NotTo(o.HaveOccurred())

		// The configmap is empty, so it has no ca-bundle.pem key. The router
		// deployment mounts that key explicitly, so the pod is created but can
		// never mount the volume ("configmap references non-existent config key:
		// ca-bundle.pem") and therefore never becomes ready. Assert on readiness
		// rather than on the absence of the pod object.
		g.By("3. Check the custom router pod should never become ready for the abnormal ingresscontroller")
		o.Consistently(func() (bool, error) {
			pods, err := testutil.GetPodsByLabel(ctx, kubeClient, testutil.IngressNamespace, "ingresscontroller.operator.openshift.io/deployment-ingresscontroller="+icName35027)
			if err != nil {
				return false, err
			}
			for _, pod := range pods {
				for _, cs := range pod.Status.ContainerStatuses {
					if cs.Ready {
						return true, nil
					}
				}
			}
			return false, nil
		}, 30*time.Second, 5*time.Second).Should(o.BeFalse(), "no router pod should become ready for abnormal IC")

		g.By("4. Delete the custom ingress controller, and then check the logs that clientca-configmap finalizer log should not appear")
		o.Expect(testutil.DeleteIC(ctx, dynamicClient, icName35027)).To(o.Succeed(), "failed to delete ingresscontroller %s", icName35027)
		logs, err := testutil.GetOperatorLogs(ctx, kubeClient, 20, testStartTime)
		o.Expect(err).NotTo(o.HaveOccurred())
		// The operator logs a fixed message that does not interpolate the
		// configmap name; see clientca-configmap/controller.go.
		o.Expect(logs).NotTo(o.ContainSubstring("failed to add client-ca-configmap finalizer"))

		// OCPBUGS-35454
		g.By("5. Create the custom ingress controller for OCPBUGS-35454")
		icName35454 := "bug35454"
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName35454)
		err = testutil.CreateIC(ctx, dynamicClient, icName35454, icName35454+"."+baseDomain(), testutil.WithHostNetwork(22080, 22443, 22936))
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, icName35454, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("6. Check the service's spec ports of http/https/metrics")
		svc, err := kubeClient.CoreV1().Services(testutil.IngressNamespace).Get(ctx, "router-internal-"+icName35454, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		svcJSON := testutil.ToJSON(svc.Spec.Ports)
		o.Expect(svcJSON).To(o.ContainSubstring(`"port":80`))
		o.Expect(svcJSON).To(o.ContainSubstring(`"port":443`))
		o.Expect(svcJSON).To(o.ContainSubstring(`"port":1936`))

		g.By("7. Check the service's ep of http/https/metrics")
		ep, err := kubeClient.CoreV1().Endpoints(testutil.IngressNamespace).Get(ctx, "router-internal-"+icName35454, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		epJSON := testutil.ToJSON(ep.Subsets)
		o.Expect(epJSON).To(o.ContainSubstring(`"port":22080`))
		o.Expect(epJSON).To(o.ContainSubstring(`"port":22443`))
		o.Expect(epJSON).To(o.ContainSubstring(`"port":22936`))

		g.By("8. Check the configuration update for the custom router deployment and the internal service")
		deploy, err := testutil.GetRouterDeployment(ctx, kubeClient, icName35454)
		o.Expect(err).NotTo(o.HaveOccurred())
		rc, rcErr := testutil.RouterContainer(deploy)
		o.Expect(rcErr).NotTo(o.HaveOccurred())
		deployJSON := testutil.ToJSON(rc.LivenessProbe)
		o.Expect(deployJSON).To(o.ContainSubstring(`"failureThreshold":3`))
		o.Expect(deployJSON).To(o.ContainSubstring(`"scheme":"HTTP"`))
		deployJSON = testutil.ToJSON(rc.ReadinessProbe)
		o.Expect(deployJSON).To(o.ContainSubstring(`"failureThreshold":3`))
		o.Expect(deployJSON).To(o.ContainSubstring(`"scheme":"HTTP"`))
		deployJSON = testutil.ToJSON(rc.StartupProbe)
		o.Expect(deployJSON).To(o.ContainSubstring(`"scheme":"HTTP"`))
		deployJSON = testutil.ToJSON(deploy.Spec.Template.Spec.Volumes)
		o.Expect(deployJSON).To(o.ContainSubstring(`"defaultMode":420`))

		g.By("9. Check the service's sessionAffinity, which should be None")
		o.Expect(string(svc.Spec.SessionAffinity)).To(o.Equal("None"))

		g.By("10. Patch the custom ingress controller with other http/https/metrics ports")
		portPatch := `{"spec":{"endpointPublishingStrategy":{"hostNetwork":{"httpPort":23080,"httpsPort":23443,"statsPort":23936}}}}`
		err = testutil.PatchICMerge(ctx, dynamicClient, icName35454, portPatch)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForDeployGeneration(ctx, kubeClient, icName35454, 2, testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("11. Check the service's ep of http/https/metrics, which should be updated to the specified ports")
		ep, err = kubeClient.CoreV1().Endpoints(testutil.IngressNamespace).Get(ctx, "router-internal-"+icName35454, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		epJSON = testutil.ToJSON(ep.Subsets)
		o.Expect(epJSON).To(o.ContainSubstring(`"port":23080`))
		o.Expect(epJSON).To(o.ContainSubstring(`"port":23443`))
		o.Expect(epJSON).To(o.ContainSubstring(`"port":23936`))
	})

	// OCPBUGS-29373
	//Author:shudili
	g.It("http2 connection coalescing component routing should not be broken with single certificate [Disruptive]", g.Label("OCP-75908"), func() {
		g.By("1. skip for http2 not enabled clusters")
		routerPod, err := testutil.GetRouterPodName(ctx, kubeClient, "default")
		o.Expect(err).NotTo(o.HaveOccurred())
		deploy, err := testutil.GetRouterDeployment(ctx, kubeClient, "default")
		o.Expect(err).NotTo(o.HaveOccurred())
		rc, rcErr := testutil.RouterContainer(deploy)
		o.Expect(rcErr).NotTo(o.HaveOccurred())
		http2Enabled := false
		for _, env := range rc.Env {
			if env.Name == "ROUTER_DISABLE_HTTP2" && env.Value == "false" {
				http2Enabled = true
				break
			}
		}
		if !http2Enabled {
			g.Skip("OCPBUGS-29373 occur on ROSA/OSD cluster, skip for http2 not enabled clusters!")
		}

		g.By("2. Get some info including hostnames of console/oauth route for the testing")
		ingressDomain, err := testutil.GetIngressDomain(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		consoleRoute, err := dynamicClient.Resource(testutil.RouteGVR).Namespace("openshift-console").Get(ctx, "console", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		consoleHost := testutil.NestedString(consoleRoute.Object, "spec", "host")
		oauthRoute, err := dynamicClient.Resource(testutil.RouteGVR).Namespace("openshift-authentication").Get(ctx, "oauth-openshift", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		oauthHost := testutil.NestedString(oauthRoute.Object, "spec", "host")
		defaultRoute := "foo.apps." + baseDomain()
		if ingressDomain != "" {
			defaultRoute = "foo." + ingressDomain
		}

		g.By("3. Create a CA and a user certificate for the console and OAuth hosts")
		_, certPEM, keyPEM, err := testutil.MakeTestCAAndCertificate("*."+ingressDomain, consoleHost, oauthHost)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Create the custom secret on the cluster with the created user certification and user key")
		secretName := "custom-cert75908"
		defer testutil.CleanupSecret(ctx, kubeClient, "openshift-config", secretName, g.GinkgoWriter)
		err = testutil.CreateTLSSecret(ctx, kubeClient, "openshift-config", secretName, certPEM, keyPEM)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5. Patch the ingress with the console route host and the custom secret")
		ingressCfg, err := dynamicClient.Resource(testutil.IngressConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		origComponentRoutes, _, _ := unstructured.NestedSlice(ingressCfg.Object, "spec", "componentRoutes")
		defer func() {
			restorePatch := fmt.Sprintf(`{"spec":{"componentRoutes":%s}}`, testutil.ToJSON(origComponentRoutes))
			restoreCtx, cancel := context.WithTimeout(context.Background(), testutil.LongTimeout)
			defer cancel()
			o.Expect(testutil.PatchClusterResourceMerge(restoreCtx, dynamicClient, testutil.IngressConfigGVR, "cluster", restorePatch)).
				To(o.Succeed(), "failed to restore spec.componentRoutes in ingress.config/cluster")
		}()

		patchContent := fmt.Sprintf(`{"spec":{"componentRoutes":[{"hostname":"%s","name":"console","namespace":"openshift-console","servingCertKeyPairSecret":{"name":"%s"}}]}}`, consoleHost, secretName)
		err = testutil.PatchClusterResourceMerge(ctx, dynamicClient, testutil.IngressConfigGVR, "cluster", patchContent)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("6. Check the console route has HTTP/2 enabled")
		o.Eventually(func() (string, error) {
			return testutil.ExecInRouterPod(ctx, restConfig, kubeClient, routerPod, "cat cert_config.map")
		}, testutil.LongTimeout, testutil.PollInterval).Should(
			o.ContainSubstring(fmt.Sprintf("console.pem [alpn h2,http/1.1] %s", consoleHost)))

		// SHA-1 is used only to print a stable fingerprint for comparison; no
		// certificate is signed with SHA-1 in this case.
		g.By("7. Check console certificate has different SHA1 Fingerprint with OAuth certificate and default certificate, by using openssl command")
		opPods, err := testutil.GetPodsByLabel(ctx, kubeClient, testutil.OperatorNamespace, "name=ingress-operator")
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(len(opPods)).To(o.BeNumerically(">", 0))
		opPodName := opPods[0].Name

		consoleFP, _, err := testutil.ExecInPod(ctx, restConfig, kubeClient, testutil.OperatorNamespace, opPodName, "ingress-operator",
			[]string{"bash", "-c", fmt.Sprintf(`openssl s_client -connect '%s':443 </dev/null 2>/dev/null | openssl x509 -sha1 -in /dev/stdin -noout -fingerprint`, consoleHost)})
		o.Expect(err).NotTo(o.HaveOccurred())
		oauthFP, _, err := testutil.ExecInPod(ctx, restConfig, kubeClient, testutil.OperatorNamespace, opPodName, "ingress-operator",
			[]string{"bash", "-c", fmt.Sprintf(`openssl s_client -connect '%s':443 </dev/null 2>/dev/null | openssl x509 -sha1 -in /dev/stdin -noout -fingerprint`, oauthHost)})
		o.Expect(err).NotTo(o.HaveOccurred())
		defaultFP, _, err := testutil.ExecInPod(ctx, restConfig, kubeClient, testutil.OperatorNamespace, opPodName, "ingress-operator",
			[]string{"bash", "-c", fmt.Sprintf(`openssl s_client -connect '%s':443 </dev/null 2>/dev/null | openssl x509 -sha1 -in /dev/stdin -noout -fingerprint`, defaultRoute)})
		o.Expect(err).NotTo(o.HaveOccurred())

		consoleFP = strings.TrimSpace(consoleFP)
		oauthFP = strings.TrimSpace(oauthFP)
		defaultFP = strings.TrimSpace(defaultFP)
		o.Expect(consoleFP).NotTo(o.BeEmpty(), "failed to get console certificate fingerprint")
		o.Expect(oauthFP).NotTo(o.BeEmpty(), "failed to get oauth certificate fingerprint")
		o.Expect(defaultFP).NotTo(o.BeEmpty(), "failed to get default route certificate fingerprint")
		o.Expect(consoleFP).NotTo(o.ContainSubstring(oauthFP), "console and oauth should use different certificates")
		o.Expect(oauthFP).To(o.ContainSubstring(defaultFP), "oauth and default should use the same certificate")
	})

	// Including OCPBUGS-34757, OCPBUGS-34110 and OCPBUGS-34888 in OCP-75909
	// No ingress operator namespace on HyperShift guest cluster so this case is not available
	//Author:shudili
	g.It("Ingress Operator should not remain progressing from repeated internal service or router deployment updates [Disruptive]", g.Label("OCP-75909"), func() {
		var (
			ic34757one = "bug34757one"
			ic34757two = "bug34757two"
			ic34888one = "bug34888one"
			ic34888two = "bug34888two"
		)

		workerNodeCount, err := testutil.GetWorkerNodeCount(ctx, kubeClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		if workerNodeCount < 1 {
			g.Skip("Skipping as we at least need one Linux worker node")
		}

		testStartTime := metav1.Now()

		// OCPBUGS-34757
		g.By("1. after the cluster is ready, check openshift-ingress-operator logs, which should not contain updated internal service")
		logs, err := testutil.GetOperatorLogs(ctx, kubeClient, 100, testStartTime)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(strings.Contains(logs, "updated internal service")).NotTo(o.BeTrue())

		g.By("2. Create two custom ingresscontrollers for OCPBUGS-34757")
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(ic34757one)
		err = testutil.CreateIC(ctx, dynamicClient, ic34757one, ic34757one+"."+baseDomain(), testutil.WithNodePort())
		o.Expect(err).NotTo(o.HaveOccurred())
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(ic34757two)
		err = testutil.CreateIC(ctx, dynamicClient, ic34757two, ic34757two+"."+baseDomain(), testutil.WithPrivateLB())
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, ic34757one, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, ic34757two, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("3. Check the logs again after the custom ingresscontrollers are ready, which should not contain updated internal service")
		logs, err = testutil.GetOperatorLogs(ctx, kubeClient, 100, testStartTime)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(strings.Contains(logs, "updated internal service")).NotTo(o.BeTrue())
		o.Expect(testutil.DeleteIC(ctx, dynamicClient, ic34757one)).To(o.Succeed(), "failed to delete ingresscontroller %s", ic34757one)
		o.Expect(testutil.DeleteIC(ctx, dynamicClient, ic34757two)).To(o.Succeed(), "failed to delete ingresscontroller %s", ic34757two)

		// OCPBUGS-34110
		g.By("4. delete the ingress-operator pod")
		err = testutil.DeleteAllPodsByLabel(ctx, kubeClient, testutil.OperatorNamespace, "name=ingress-operator")
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForPodReady(ctx, kubeClient, testutil.OperatorNamespace, "name=ingress-operator", testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForClusterOperatorNormal(ctx, dynamicClient, "ingress", testutil.ClusterOperatorTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		logs, err = testutil.GetOperatorLogs(ctx, kubeClient, 100, testStartTime)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(strings.Contains(logs, "updated IngressClass")).NotTo(o.BeTrue())

		// OCPBUGS-34888
		g.By("5. Create two custom ingresscontrollers for OCPBUGS-34888")
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(ic34888one)
		err = testutil.CreateIC(ctx, dynamicClient, ic34888one, ic34888one+"."+baseDomain(), testutil.WithHostNetwork(10080, 10443, 10936))
		o.Expect(err).NotTo(o.HaveOccurred())
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(ic34888two)
		err = testutil.CreateIC(ctx, dynamicClient, ic34888two, ic34888two+"."+baseDomain(), testutil.WithHostNetwork(11080, 11443, 11936))
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, ic34888one, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, ic34888two, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("6. Check there was not the updated router deployment log")
		logs, err = testutil.GetOperatorLogs(ctx, kubeClient, 100, testStartTime)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(logs).NotTo(o.ContainSubstring("updated router deployment"))
	})

	// [OCPBUGS-42480](https://issues.redhat.com/browse/OCPBUGS-42480)
	// [OCPBUGS-43063](https://issues.redhat.com/browse/OCPBUGS-43063)
	// OCP-77283 intentionally exercises SHA-1 CA compatibility: the router must
	// keep accepting a SHA-1-signed CA in the default certificate chain. This
	// is test-only compatibility coverage, not a production signing choice.
	//Author:shudili
	g.It("Router should support SHA1 CA certificates in the default certificate chain", g.Label("OCP-77283"), func() {
		var (
			icName         = "77283"
			tlsSecretName  = "custom-cert77283"
			dirname        = "/tmp/OCP-77283-ca/"
			validity       = 30
			caSubj         = "/C=US/ST=SC/L=Default City/O=Default Company Ltd/OU=Test CA/CN=www.exampleca.com/emailAddress=example@example.com"
			caCrt          = dirname + "77283-ca.crt"
			caKey          = dirname + "77283-ca.key"
			usrSubj        = "/CN=www.example.com/ST=SC/C=US/emailAddress=example@example.com/O=Example/OU=Example"
			usrCrt         = dirname + "77283-usr.crt"
			usrKey         = dirname + "77283-usr.key"
			usrCsr         = dirname + "77283-usr.csr"
			ext            = dirname + "77283-extfile"
			combinationCrt = dirname + "77283-combo.crt"
		)

		g.By("1. Use openssl to create the certification and key")
		defer func() {
			if rmErr := os.RemoveAll(dirname); rmErr != nil {
				_, _ = fmt.Fprintf(g.GinkgoWriter, "failed to remove %s: %v\n", dirname, rmErr)
			}
		}()
		err := os.MkdirAll(dirname, 0755)
		o.Expect(err).NotTo(o.HaveOccurred())
		ingressDomain, err := testutil.GetIngressDomain(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred())
		wildcard := "*." + ingressDomain

		g.By("1.1 Create a new self-signed sha1 root CA including the ca certification and ca key")
		_, err = exec.Command("bash", "-c", fmt.Sprintf(`openssl req -x509 -sha1 -newkey rsa:2048 -days %d -keyout %s -out %s -nodes -subj '%s'`, validity, caKey, caCrt, caSubj)).Output()
		if err != nil {
			// The CI OpenSSL 3.0.7 1 Nov 2022 (Library: OpenSSL 3.0.7 1 Nov 2022) under Red Hat Enterprise Linux release doesn't support sha1 certification, skip this case if the error occur
			g.Skip("Skipping as openssl under the OS doesn't support sha1 certification")
		}

		g.By("1.2 Create the user CSR and the user key")
		_, err = exec.Command("bash", "-c", fmt.Sprintf(`openssl req -newkey rsa:2048 -nodes -keyout %s -out %s -subj %s`, usrKey, usrCsr, usrSubj)).Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("1.3 Create the extension file, then create the user certification")
		_, err = exec.Command("bash", "-c", fmt.Sprintf(`echo $'[ext]\nbasicConstraints = CA:FALSE\nsubjectKeyIdentifier = none\nauthorityKeyIdentifier = none\nextendedKeyUsage=serverAuth,clientAuth\nkeyUsage=nonRepudiation, digitalSignature, keyEncipherment\nsubjectAltName = DNS:'%s > %s`, wildcard, ext)).Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		_, err = exec.Command("bash", "-c", fmt.Sprintf(`openssl x509 -req -days %d -sha256 -in %s -CA %s -CAcreateserial -CAkey %s -extfile %s -extensions ext -out %s`, validity, usrCsr, caCrt, caKey, ext, usrCrt)).Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("1.4 Create the file including the sha1 certification and user certification")
		_, err = exec.Command("bash", "-c", fmt.Sprintf("cat %s %s > %s", usrCrt, caCrt, combinationCrt)).Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2. Create the custom secret on the cluster with the combination certifications and user key")
		defer testutil.CleanupSecret(ctx, kubeClient, testutil.IngressNamespace, tlsSecretName, g.GinkgoWriter)
		comboPEM, err := os.ReadFile(combinationCrt)
		o.Expect(err).NotTo(o.HaveOccurred())
		keyPEM, err := os.ReadFile(usrKey)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.CreateTLSSecret(ctx, kubeClient, testutil.IngressNamespace, tlsSecretName, comboPEM, keyPEM)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("3. Create the custom ingresscontroller for the testing")
		defer func(name string) {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		err = testutil.CreateIC(ctx, dynamicClient, icName, icName+"."+baseDomain(), testutil.WithNodePort(), testutil.WithDefaultCertificate(tlsSecretName))
		o.Expect(err).NotTo(o.HaveOccurred())
		err = testutil.WaitForICAvailable(ctx, dynamicClient, icName, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4. Check the ingress co, it should be upgradable")
		co, err := dynamicClient.Resource(testutil.ClusterOperatorGVR).Get(ctx, "ingress", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		conditions, _, _ := unstructured.NestedSlice(co.Object, "status", "conditions")
		for _, c := range conditions {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if cm["type"] == "Upgradeable" {
				o.Expect(cm["status"]).To(o.Equal("True"))
			}
		}

		g.By("5. The canary route is accessible")
		err = testutil.WaitForRouteAdmittedByIC(ctx, dynamicClient, "openshift-ingress-canary", "canary", "default", testutil.DefaultTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "canary route should be admitted by default ingress controller")
	})
})
