package qe

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	util "github.com/openshift/cluster-ingress-operator/tests-extension/test"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// apiRequestTimeout bounds each client-go request. The specs use
// context.Background(), so without a timeout a stalled API response could
// block a spec until the runner kills it and skips deferred cleanup.
const apiRequestTimeout = 30 * time.Second

var (
	clusterVersionGVR = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusterversions"}
	crdGVR            = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

// The Ingress-to-Route cases in this file were migrated from
// openshift-tests-private/test/extended/router/ingress.go. They follow the
// same structure as ingress_operator.go: each case creates and cleans up its
// own namespace and fixtures, documents its steps with g.By, and carries its
// OCP case ID as a Ginkgo label.
var _ = g.Describe("[sig-network-edge][OTP][Level0][Feature:Router] Network_Edge Component_Ingress", func() {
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
		restConfig.Timeout = apiRequestTimeout
		kubeClient, err = kubernetes.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create kubernetes client")
		dynamicClient, err = dynamic.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create dynamic client")
	})

	// baseDomain resolves the cluster's base domain at the point of use.
	//
	// Deliberately not resolved in BeforeEach: dns.config/cluster does not
	// exist on MicroShift, so looking it up during shared setup would fail
	// every spec in this file with a 404 before its own assertions ran
	// (OCPBUGS-132070). The API-group environment selector in
	// cmd/environment_selectors.go already keeps these specs off MicroShift.
	baseDomain := func() string {
		domain, err := util.GetBaseDomain(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get base domain")
		return domain
	}

	// defaultRouterDomain resolves the domain the default ingresscontroller
	// uses for generated route hosts. The installer sets
	// ingress.config/cluster's spec.domain to "apps.<base domain>", but it can
	// be configured independently, so the DNS base domain is not a substitute.
	defaultRouterDomain := func() string {
		domain, err := util.GetIngressDomain(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get ingress domain")
		if domain != "" {
			return domain
		}
		return "apps." + baseDomain()
	}

	//Author:mjoseph
	g.It("Setting route.openshift.io/termination annotation to Edge/Passthrough/Reencrypt in ingress resource", g.Label("OCP-33960"), func() {
		const testNS = "ocp33960-test-ns"

		g.By("1. Create a test namespace, web server pod, and unsecure and secure services")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		_, err := kubeClient.CoreV1().Services(testNS).Create(ctx, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "service-secure", Namespace: testNS},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"name": "web-server-deploy"},
				Ports:    []corev1.ServicePort{{Name: "https", Port: 8443, TargetPort: intstr.FromInt32(8080)}},
			},
		}, metav1.CreateOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create service %q in namespace %s", "service-secure", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		g.By("2. Create a TLS secret for the edge and reencrypt ingress resources")
		domain := baseDomain()
		edgeHost := "edge." + testNS + ".apps." + domain
		passthroughHost := "passthrough." + testNS + ".apps." + domain
		reencryptHost := "reencrypt." + testNS + ".apps." + domain
		randomHost := "random." + testNS + ".apps." + domain
		cert, key, err := util.MakeTestCertificate(edgeHost, reencryptHost)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to generate test certificate")
		o.Expect(util.CreateTLSSecret(ctx, kubeClient, testNS, "ingress-secret", cert, key)).To(o.Succeed(), "failed to create TLS secret %q in namespace %s", "ingress-secret", testNS)

		g.By("3. Create ingress resources for edge, passthrough, reencrypt, and an unsupported termination value")
		cases := []struct {
			name            string
			host            string
			service         string
			port            int32
			termination     string
			secret          string
			wantTLS         bool
			wantTermination string
		}{
			{name: "ingress-edge", host: edgeHost, service: "service-unsecure", port: 8080, termination: "edge", secret: "ingress-secret", wantTLS: true, wantTermination: "edge"},
			{name: "ingress-passthrough", host: passthroughHost, service: "service-secure", port: 8443, termination: "passthrough", wantTLS: true, wantTermination: "passthrough"},
			{name: "ingress-reencrypt", host: reencryptHost, service: "service-secure", port: 8443, termination: "reencrypt", secret: "ingress-secret", wantTLS: true, wantTermination: "reencrypt"},
			{name: "ingress-random", host: randomHost, service: "service-unsecure", port: 8080, termination: "abcd"},
		}
		ingresses := make([]*networkingv1.Ingress, 0, len(cases))
		for _, tc := range cases {
			ing, err := util.CreateIngress(ctx, kubeClient, testNS, tc.name, tc.host, tc.service, tc.port, tc.termination, tc.secret)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to create ingress %s in namespace %s", tc.name, testNS)
			ingresses = append(ingresses, ing)
		}

		g.By("4. Verify each generated route carries the expected TLS termination")
		for i, tc := range cases {
			route := util.WaitForIngressRoute(ctx, dynamicClient, testNS, ingresses[i], util.DefaultTimeout)
			specTLS, found, err := unstructured.NestedMap(route.Object, "spec", "tls")
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to read TLS configuration from route %s", route.GetName())
			if !tc.wantTLS {
				o.Expect(found).To(o.BeFalse(), "route %s should not have a TLS configuration", route.GetName())
				continue
			}
			o.Expect(found).To(o.BeTrue(), "route %s should have a TLS configuration", route.GetName())
			o.Expect(specTLS["termination"]).To(o.Equal(tc.wantTermination))
		}
	})

	//Author:hongli
	g.It("use IngressClass controller for ingress-to-route", g.Label("OCP-41109"), func() {
		const testNS = "ocp41109-test-ns"

		g.By("1. Create a test namespace, web server, and an ingress with a non-matching IngressClass")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		domain := baseDomain()
		ing, err := util.CreateIngressWithClass(ctx, kubeClient, testNS, "ingress-class-test", "class."+testNS+".apps."+domain, "service-unsecure", 8080, "", "", "does-not-match")
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create ingress %q in namespace %s", "ingress-class-test", testNS)

		g.By("2. Confirm no route is created while the IngressClass does not match")
		o.Consistently(func() (bool, error) {
			return util.RouteOwnedByIngress(ctx, dynamicClient, testNS, ing)
		}, 30*time.Second, 5*time.Second).Should(o.BeFalse())

		g.By("3. Patch the ingress to use the default IngressClass")
		o.Expect(util.PatchIngress(ctx, kubeClient, testNS, ing.Name, []byte(`{"spec":{"ingressClassName":"openshift-default"}}`))).To(o.Succeed(), "failed to set the IngressClass on ingress %s/%s", testNS, ing.Name)

		g.By("4. Confirm the route is created and owned by the ingress")
		route := util.WaitForIngressRoute(ctx, dynamicClient, testNS, ing, util.DefaultTimeout)
		o.Expect(route.GetOwnerReferences()).To(o.ContainElement(o.HaveField("Name", ing.GetName())))

		g.By("5. Confirm the ingress address is populated with the default router domain")
		o.Expect(util.WaitForIngressAddress(ctx, kubeClient, testNS, ing.Name, "router-default."+defaultRouterDomain())).To(o.Succeed(), "ingress %s/%s was not populated with the default router address", testNS, ing.Name)
	})

	//Author:mjoseph
	g.It("host name of the route depends on the subdomain if provided", g.Label("OCP-51148"), func() {
		const testNS = "ocp51148-test-ns"

		g.By("1. Create a test namespace, web server pod, and unsecure service")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		domain := baseDomain()
		defaultDomain := defaultRouterDomain()
		routes := []struct {
			name      string
			subdomain string
			host      string
			wantHost  string
		}{
			{name: "foo-unsecure1", subdomain: "foo", wantHost: "foo." + defaultDomain},
			{name: "foo-unsecure2", wantHost: "foo-unsecure2-" + testNS + "." + defaultDomain},
			{name: "foo-unsecure3", subdomain: "foo", host: "man-" + testNS + ".apps." + domain, wantHost: "man-" + testNS + ".apps." + domain},
			{name: "foo-unsecure4", host: "bar-" + testNS + ".apps." + domain, wantHost: "bar-" + testNS + ".apps." + domain},
		}

		g.By("2. Create routes with and without a subdomain and host")
		for _, tc := range routes {
			spec := map[string]interface{}{
				"to": map[string]interface{}{"kind": "Service", "name": "service-unsecure"},
			}
			if tc.subdomain != "" {
				spec["subdomain"] = tc.subdomain
			}
			if tc.host != "" {
				spec["host"] = tc.host
			}
			_, err := util.CreateRouteWithSpec(ctx, dynamicClient, testNS, tc.name, map[string]string{"name": "service-unsecure"}, spec)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to create route %s in namespace %s", tc.name, testNS)
		}

		g.By("3. Verify each route retains the subdomain and host it was created with")
		for _, tc := range routes {
			got, err := dynamicClient.Resource(util.RouteGVR).Namespace(testNS).Get(ctx, tc.name, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get route %s/%s", testNS, tc.name)
			spec, _, err := unstructured.NestedMap(got.Object, "spec")
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to read spec from route %s/%s", testNS, tc.name)
			if tc.subdomain != "" {
				o.Expect(spec).To(o.HaveKeyWithValue("subdomain", tc.subdomain))
			} else {
				o.Expect(spec).NotTo(o.HaveKey("subdomain"))
			}
			if tc.host != "" {
				o.Expect(spec).To(o.HaveKeyWithValue("host", tc.host))
			}
		}

		g.By("4. Verify the default router reports the expected host for each route")
		for _, tc := range routes {
			o.Expect(util.WaitForRouteIngressStatus(ctx, dynamicClient, testNS, tc.name, "default", tc.wantHost)).To(o.Succeed(), "default router did not report host %s for route %s/%s", tc.wantHost, testNS, tc.name)
		}
	})

	//Author:mjoseph
	g.It("different router deployment with same route using subdomain", g.Label("OCP-51429"), func() {
		const (
			testNS = "ocp51429-test-ns"
			icName = "ocp51429"
		)

		g.By("1. Create a test namespace and web server pod")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		g.By("2. Create a custom ingresscontroller")
		domain := baseDomain()
		defer func(name string) {
			o.Expect(util.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
		}(icName)
		o.Expect(util.CreateIC(ctx, dynamicClient, icName, icName+"."+domain, util.WithNodePort())).To(o.Succeed(), "failed to create ingresscontroller %s", icName)
		o.Expect(util.WaitForICAvailable(ctx, dynamicClient, icName, util.LongTimeout)).To(o.Succeed(), "ingresscontroller %s did not become available", icName)

		g.By("3. Create a route with a subdomain")
		_, err := util.CreateRouteWithSpec(ctx, dynamicClient, testNS, "foobar-unsecure", map[string]string{"name": "service-unsecure"}, map[string]interface{}{
			"subdomain": "foobar",
			"to":        map[string]interface{}{"kind": "Service", "name": "service-unsecure"},
		})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create route %q in namespace %s", "foobar-unsecure", testNS)

		g.By("4. Verify the default and custom routers both report the subdomain-based host")
		o.Expect(util.WaitForRouteIngressStatus(ctx, dynamicClient, testNS, "foobar-unsecure", "default", "foobar."+defaultRouterDomain())).To(o.Succeed(), "default router did not report the subdomain-based host for route %s/%s", testNS, "foobar-unsecure")
		o.Expect(util.WaitForRouteIngressStatus(ctx, dynamicClient, testNS, "foobar-unsecure", icName, "foobar."+icName+"."+domain)).To(o.Succeed(), "ingresscontroller %s did not report the subdomain-based host for route %s/%s", icName, testNS, "foobar-unsecure")

		g.By("5. Verify the route backend is present in the haproxy configuration of both routers")
		defaultPod, err := util.GetRouterPodName(ctx, kubeClient, "default")
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the default router pod")
		customPod, err := util.GetRouterPodName(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the router pod for ingresscontroller %s", icName)
		backend := "backend be_http:" + testNS + ":foobar-unsecure"
		o.Expect(util.EventuallyRouterConfigContains(ctx, restConfig, kubeClient, defaultPod, backend, util.LongTimeout)).To(o.Succeed(), "default router configuration does not contain backend %s", backend)
		o.Expect(util.EventuallyRouterConfigContains(ctx, restConfig, kubeClient, customPod, backend, util.LongTimeout)).To(o.Succeed(), "router configuration for ingresscontroller %s does not contain backend %s", icName, backend)
	})

	//Author:mjoseph
	g.It("Router deployment using different shard with same subdomain", g.Label("OCP-51437"), func() {
		const testNS = "ocp51437-test-ns"

		g.By("1. Create a test namespace and web server pod")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		g.By("2. Create one ingresscontroller for each shard")
		domain := baseDomain()
		controllers := []struct{ name, shard string }{
			{name: "ocp51437-alpha", shard: "alpha"},
			{name: "ocp51437-beta", shard: "beta"},
		}
		routerPods := make([]string, 0, len(controllers))
		for _, controller := range controllers {
			name, shard := controller.name, controller.shard
			defer func(name string) {
				o.Expect(util.CleanupIC(ctx, dynamicClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", name)
			}(name)
			o.Expect(util.CreateIC(ctx, dynamicClient, name, name+"."+domain, util.WithNodePort())).To(o.Succeed(), "failed to create ingresscontroller %s", name)
			o.Expect(util.WaitForICAvailable(ctx, dynamicClient, name, util.LongTimeout)).To(o.Succeed(), "ingresscontroller %s did not become available", name)
			oldPod, err := util.GetRouterPodName(ctx, kubeClient, name)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the router pod for ingresscontroller %s", name)
			o.Expect(util.PatchICMerge(ctx, dynamicClient, name, fmt.Sprintf(`{"spec":{"routeSelector":{"matchLabels":{"shard":%q}}}}`, shard))).To(o.Succeed(), "failed to set the route selector on ingresscontroller %s", name)
			// The selector change rolls the router deployment; read the
			// configuration from the replacement pod, not the one that is
			// terminating.
			newPod, err := util.WaitForNewRouterPod(ctx, kubeClient, name, oldPod, util.LongTimeout)
			o.Expect(err).NotTo(o.HaveOccurred(), "ingresscontroller %s did not get a replacement router pod", name)
			o.Expect(util.WaitForICAvailable(ctx, dynamicClient, name, util.LongTimeout)).To(o.Succeed(), "ingresscontroller %s did not become available after the route selector change", name)
			routerPods = append(routerPods, newPod)
		}

		g.By("3. Create a route in the alpha shard with a subdomain")
		_, err := util.CreateRouteWithSpec(ctx, dynamicClient, testNS, "bar-unsecure", map[string]string{"shard": "alpha"}, map[string]interface{}{
			"subdomain": "bar",
			"to":        map[string]interface{}{"kind": "Service", "name": "service-unsecure"},
		})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create route %q in namespace %s", "bar-unsecure", testNS)

		alphaPod, betaPod := routerPods[0], routerPods[1]
		backend := "backend be_http:" + testNS + ":bar-unsecure"

		g.By("4. Verify the default and alpha routers use the subdomain-based host")
		o.Expect(util.WaitForRouteIngressStatus(ctx, dynamicClient, testNS, "bar-unsecure", "default", "bar."+defaultRouterDomain())).To(o.Succeed(), "default router did not report the subdomain-based host for route %s/%s", testNS, "bar-unsecure")
		o.Expect(util.WaitForRouteIngressStatus(ctx, dynamicClient, testNS, "bar-unsecure", controllers[0].name, "bar."+controllers[0].name+"."+domain)).To(o.Succeed(), "ingresscontroller %s did not report the subdomain-based host for route %s/%s", controllers[0].name, testNS, "bar-unsecure")
		o.Expect(util.EventuallyRouterConfigContains(ctx, restConfig, kubeClient, alphaPod, backend, util.LongTimeout)).To(o.Succeed(), "alpha router configuration does not contain backend %s", backend)

		g.By("5. Move the route to the beta shard and verify the beta router takes it over")
		o.Expect(util.LabelRoute(ctx, dynamicClient, testNS, "bar-unsecure", "shard", "beta")).To(o.Succeed(), "failed to label route %s/%s for the beta shard", testNS, "bar-unsecure")
		o.Expect(util.WaitForRouteIngressStatus(ctx, dynamicClient, testNS, "bar-unsecure", controllers[1].name, "bar."+controllers[1].name+"."+domain)).To(o.Succeed(), "ingresscontroller %s did not report the subdomain-based host for route %s/%s", controllers[1].name, testNS, "bar-unsecure")
		o.Expect(util.EventuallyRouterConfigContains(ctx, restConfig, kubeClient, betaPod, backend, util.LongTimeout)).To(o.Succeed(), "beta router configuration does not contain backend %s", backend)

		g.By("6. Verify the alpha router drops the backend it no longer selects")
		o.Expect(util.EventuallyRouterConfigAbsent(ctx, restConfig, kubeClient, alphaPod, backend, util.LongTimeout)).To(o.Succeed(),
			"alpha router still serves backend %s after the route moved to the beta shard", backend)
	})

	//Author:shudili
	g.It("Deletion of default router service is recovered [Disruptive]", g.Label("OCP-56228"), func() {
		g.By("1. Confirm the default router service exists")
		svc, err := kubeClient.CoreV1().Services(util.IngressNamespace).Get(ctx, "router-default", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			g.Skip("router-default Service is not present")
		}
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get service %s/%s", util.IngressNamespace, "router-default")
		originalUID := svc.UID

		g.By("2. Delete the default router service")
		o.Expect(kubeClient.CoreV1().Services(util.IngressNamespace).Delete(ctx, svc.Name, metav1.DeleteOptions{})).To(o.Succeed(), "failed to delete service %s/%s", util.IngressNamespace, svc.Name)

		g.By("3. Wait for the operator to recreate the service")
		o.Expect(wait.PollUntilContextTimeout(ctx, util.PollInterval, util.LongTimeout, true, func(ctx context.Context) (bool, error) {
			current, err := kubeClient.CoreV1().Services(util.IngressNamespace).Get(ctx, svc.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			return current.UID != originalUID, nil
		})).To(o.Succeed(), "the operator did not recreate service %s/%s", util.IngressNamespace, svc.Name)

		g.By("4. Confirm the ingress clusteroperator returns to a normal state")
		o.Expect(util.WaitForClusterOperatorNormal(ctx, dynamicClient, "ingress", util.LongTimeout)).To(o.Succeed(), "the ingress clusteroperator did not return to a normal state")
	})

	//Author:shudili
	g.It("Azure external and internal load balancer services receive IPs", g.Label("OCP-57089"), func() {
		const testNS = "ocp57089-test-ns"

		g.By("1. Confirm the cluster runs on Azure")
		platform, err := util.GetClusterPlatform(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster platform")
		if !strings.EqualFold(platform, "azure") {
			g.Skip("Azure-only case")
		}

		g.By("2. Create a test namespace and web server pod")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		g.By("3. Create external and internal load balancer services")
		services := []struct {
			name        string
			annotations map[string]string
		}{
			{name: "external-lb-57089"},
			{name: "internal-lb-57089", annotations: map[string]string{"service.beta.kubernetes.io/azure-load-balancer-internal": "true"}},
		}
		for _, tc := range services {
			_, err := kubeClient.CoreV1().Services(testNS).Create(ctx, &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: testNS, Annotations: tc.annotations},
				Spec: corev1.ServiceSpec{
					Type:     corev1.ServiceTypeLoadBalancer,
					Selector: map[string]string{"name": "web-server-deploy"},
					Ports:    []corev1.ServicePort{{Port: 443, TargetPort: intstr.FromInt32(8080)}},
				},
			}, metav1.CreateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to create service %s in namespace %s", tc.name, testNS)
		}

		g.By("4. Confirm both load balancer services receive an IP address or hostname")
		for _, tc := range services {
			o.Expect(wait.PollUntilContextTimeout(ctx, util.PollInterval, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
				current, err := kubeClient.CoreV1().Services(testNS).Get(ctx, tc.name, metav1.GetOptions{})
				if err != nil {
					return false, err
				}
				for _, ingress := range current.Status.LoadBalancer.Ingress {
					if ingress.IP != "" || ingress.Hostname != "" {
						return true, nil
					}
				}
				return false, nil
			})).To(o.Succeed(), "load balancer service %s did not receive an address", tc.name)
		}
	})

	//Author:mjoseph
	g.It("component route hostname is RFC compliant [Serial]", g.Label("OCP-57370"), func() {
		const (
			consoleNamespace = "openshift-console"
			host             = "1digit9"
		)

		g.By("1. Skip when the console operator is not installed")
		if _, err := kubeClient.CoreV1().Namespaces().Get(ctx, consoleNamespace, metav1.GetOptions{}); apierrors.IsNotFound(err) {
			g.Skip("console namespace is not present")
		} else {
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get namespace %s", consoleNamespace)
		}

		wantHost := host + "." + defaultRouterDomain()

		g.By("2. Add a component route whose hostname starts with a digit")
		testEntry := map[string]interface{}{
			"name":      "downloads",
			"namespace": consoleNamespace,
			"hostname":  wantHost,
		}
		var (
			originalEntry interface{}
			cleanupNeeded bool
		)
		// Register cleanup before the update. The API server can commit an
		// update and still return an error, for example when the response is
		// lost; without the guard the test hostname would survive in shared
		// cluster configuration.
		defer func() {
			if !cleanupNeeded {
				return
			}
			cleanupCtx, cancel := context.WithTimeout(context.Background(), util.LongTimeout)
			defer cancel()
			o.Expect(util.UpdateIngressConfig(cleanupCtx, dynamicClient, func(ingress *unstructured.Unstructured) error {
				current, _, err := unstructured.NestedSlice(ingress.Object, "spec", "componentRoutes")
				if err != nil {
					return err
				}
				// Remove only the entry this test added and put back any entry
				// it replaced, so edits by other writers survive.
				componentRoutes, err := util.WithoutComponentRoute(current, consoleNamespace, "downloads", testEntry, originalEntry)
				if err != nil {
					return err
				}
				return unstructured.SetNestedSlice(ingress.Object, componentRoutes, "spec", "componentRoutes")
			})).To(o.Succeed(), "failed to restore spec.componentRoutes in ingress.config/cluster")
			o.Expect(util.WaitForComponentRouteReconciled(cleanupCtx, dynamicClient, consoleNamespace, "downloads", "downloads-custom", wantHost, util.LongTimeout)).To(o.Succeed(),
				"component route %s/%s did not reconcile after restoring ingress.config/cluster", consoleNamespace, "downloads-custom")
		}()

		o.Expect(util.UpdateIngressConfig(ctx, dynamicClient, func(ingress *unstructured.Unstructured) error {
			current, _, err := unstructured.NestedSlice(ingress.Object, "spec", "componentRoutes")
			if err != nil {
				return err
			}
			// Record the baseline from this attempt. util.UpdateIngressConfig
			// retries with a fresh read after a conflict, and a snapshot from
			// a rejected attempt can omit another writer's accepted entry.
			originalEntry = util.ComponentRouteEntry(current, consoleNamespace, "downloads")
			cleanupNeeded = true
			componentRoutes := util.WithComponentRoute(current, consoleNamespace, "downloads", testEntry)
			return unstructured.SetNestedSlice(ingress.Object, componentRoutes, "spec", "componentRoutes")
		})).To(o.Succeed(), "failed to add the downloads component route to ingress.config/cluster")

		g.By("3. Confirm the component route is created with the requested hostname")
		o.Expect(util.WaitForRouteHost(ctx, dynamicClient, consoleNamespace, "downloads-custom", wantHost, util.LongTimeout)).To(o.Succeed(),
			"route %s/%s did not get host %s", consoleNamespace, "downloads-custom", wantHost)

		g.By("4. Confirm the default router loads the component route")
		pod, err := util.GetRouterPodName(ctx, kubeClient, "default")
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the default router pod")
		o.Expect(util.EventuallyRouterConfigContains(ctx, restConfig, kubeClient, pod, "backend be_edge_http:"+consoleNamespace+":downloads-custom", util.LongTimeout)).To(o.Succeed(), "default router configuration does not contain the downloads-custom backend")
	})

	//Author:mjoseph
	g.It("Ingress operator is enabled as an optional component", g.Label("OCP-73619"), func() {
		g.By("1. Confirm the Ingress capability is enabled in the cluster version")
		version, err := dynamicClient.Resource(clusterVersionGVR).Get(ctx, "version", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get clusterversion version")
		capabilities, _, err := unstructured.NestedStringSlice(version.Object, "status", "capabilities", "enabledCapabilities")
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to read enabled capabilities from clusterversion version")
		o.Expect(capabilities).To(o.ContainElement("Ingress"))

		g.By("2. Confirm the ingress CRDs carry the Ingress capability annotation")
		for _, name := range []string{"dnsrecords.ingress.operator.openshift.io", "ingresscontrollers.operator.openshift.io"} {
			crd, err := dynamicClient.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get CRD %s", name)
			annotations, _, err := unstructured.NestedStringMap(crd.Object, "metadata", "annotations")
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to read annotations from CRD %s", name)
			o.Expect(annotations["capability.openshift.io/name"]).To(o.Equal("Ingress"))
		}
	})

	//Author:shudili
	g.It("router rejects invalid certificate content on ingress [Serial]", g.Label("OCP-85280"), func() {
		const testNS = "ocp85280-test-ns"

		g.By("1. Create a test namespace, web server pod, and unsecure service")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)

		g.By("2. Create a TLS secret whose certificate content is invalid")
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to generate RSA private key")
		privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
		o.Expect(util.CreateTLSSecret(ctx, kubeClient, testNS, "bad-tls", []byte("not-a-certificate"), privateKey)).To(o.Succeed(), "failed to create TLS secret %q in namespace %s", "bad-tls", testNS)

		g.By("3. Create an ingress that references the invalid secret")
		domain := baseDomain()
		host := "invalid." + testNS + ".apps." + domain
		ing, err := util.CreateIngress(ctx, kubeClient, testNS, "invalid-cert", host, "service-unsecure", 8080, "", "bad-tls")
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create ingress %q in namespace %s", "invalid-cert", testNS)

		g.By("4. Confirm the generated route is rejected with ExtendedValidationFailed")
		route := util.WaitForIngressRoute(ctx, dynamicClient, testNS, ing, util.DefaultTimeout)
		o.Expect(util.WaitForRouteStatusContains(ctx, dynamicClient, testNS, route.GetName(), "ExtendedValidationFailed")).To(o.Succeed(), "route %s/%s was not rejected with ExtendedValidationFailed", testNS, route.GetName())
	})

	//Author:shudili
	g.It("Propagate ingress labels to generated routes", g.Label("OCP-85950"), func() {
		const testNS = "ocp85950-test-ns"

		g.By("1. Create a test namespace, web server pod, and ingress")
		o.Expect(util.CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
		defer func(name string) {
			o.Expect(util.CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
		}(testNS)
		o.Expect(util.CreateWebServerPodAndService(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create web server pod and service in namespace %s", testNS)
		o.Expect(util.WaitForPodReady(ctx, kubeClient, testNS, "name=web-server-deploy", util.DefaultTimeout)).To(o.Succeed(), "web server pod did not become ready in namespace %s", testNS)
		domain := baseDomain()
		ing, err := util.CreateIngress(ctx, kubeClient, testNS, "label-ingress", "labels."+testNS+".apps."+domain, "service-unsecure", 8080, "", "")
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create ingress %q in namespace %s", "label-ingress", testNS)
		route := util.WaitForIngressRoute(ctx, dynamicClient, testNS, ing, util.DefaultTimeout)

		g.By("2. Enable label reconciliation and add a label to the ingress")
		o.Expect(util.PatchIngress(ctx, kubeClient, testNS, ing.Name,
			[]byte(`{"metadata":{"annotations":{"route.openshift.io/reconcile-labels":"true"},"labels":{"shard":"alpha"}}}`))).To(o.Succeed(), "failed to enable label reconciliation on ingress %s/%s", testNS, ing.Name)
		o.Expect(util.WaitForRouteLabel(ctx, dynamicClient, testNS, route.GetName(), "shard", "alpha")).To(o.Succeed(), "route %s/%s did not get label shard=alpha", testNS, route.GetName())
		o.Expect(util.WaitForRouteAnnotation(ctx, dynamicClient, testNS, route.GetName(), "route.openshift.io/reconcile-labels", "true")).To(o.Succeed(), "route %s/%s did not get annotation route.openshift.io/reconcile-labels=true", testNS, route.GetName())

		g.By("3. Set an invalid reconciliation value and confirm new labels are not propagated")
		o.Expect(util.PatchIngress(ctx, kubeClient, testNS, ing.Name,
			[]byte(`{"metadata":{"annotations":{"route.openshift.io/reconcile-labels":"ffalse"},"labels":{"custom":"internal"}}}`))).To(o.Succeed(), "failed to set an invalid label reconciliation value on ingress %s/%s", testNS, ing.Name)
		o.Expect(util.WaitForRouteAnnotation(ctx, dynamicClient, testNS, route.GetName(), "route.openshift.io/reconcile-labels", "ffalse")).To(o.Succeed(), "route %s/%s did not get annotation route.openshift.io/reconcile-labels=ffalse", testNS, route.GetName())
		o.Consistently(func() (bool, error) {
			current, err := dynamicClient.Resource(util.RouteGVR).Namespace(testNS).Get(ctx, route.GetName(), metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			_, found := current.GetLabels()["custom"]
			return found, nil
		}, 10*time.Second, 2*time.Second).Should(o.BeFalse())

		g.By("4. Update the label and re-enable reconciliation, and confirm all labels are propagated")
		o.Expect(util.PatchIngress(ctx, kubeClient, testNS, ing.Name,
			[]byte(`{"metadata":{"annotations":{"route.openshift.io/reconcile-labels":"true"},"labels":{"shard":"beta","custom":"internal"}}}`))).To(o.Succeed(), "failed to restore label reconciliation and update labels on ingress %s/%s", testNS, ing.Name)
		o.Expect(util.WaitForRouteLabel(ctx, dynamicClient, testNS, route.GetName(), "shard", "beta")).To(o.Succeed(), "route %s/%s did not get label shard=beta", testNS, route.GetName())
		o.Expect(util.WaitForRouteLabel(ctx, dynamicClient, testNS, route.GetName(), "custom", "internal")).To(o.Succeed(), "route %s/%s did not get label custom=internal", testNS, route.GetName())

		g.By("5. Add a label with uppercase characters and confirm it is propagated")
		o.Expect(util.PatchIngress(ctx, kubeClient, testNS, ing.Name,
			[]byte(`{"metadata":{"labels":{"Market_01":"No1-In-APEC"}}}`))).To(o.Succeed(), "failed to add the Market_01 label to ingress %s/%s", testNS, ing.Name)
		o.Expect(util.WaitForRouteLabel(ctx, dynamicClient, testNS, route.GetName(), "Market_01", "No1-In-APEC")).To(o.Succeed(), "route %s/%s did not get label Market_01=No1-In-APEC", testNS, route.GetName())

		g.By("6. Remove a label from the ingress and confirm it is removed from the route")
		o.Expect(util.PatchIngress(ctx, kubeClient, testNS, ing.Name,
			[]byte(`{"metadata":{"labels":{"custom":null}}}`))).To(o.Succeed(), "failed to remove the custom label from ingress %s/%s", testNS, ing.Name)
		o.Expect(util.WaitForRouteLabelAbsent(ctx, dynamicClient, testNS, route.GetName(), "custom")).To(o.Succeed(), "route %s/%s still has label custom after it was removed from the ingress", testNS, route.GetName())

		g.By("7. Delete the route and confirm it is recreated with the ingress labels")
		originalUID := route.GetUID()
		o.Expect(dynamicClient.Resource(util.RouteGVR).Namespace(testNS).Delete(ctx, route.GetName(), metav1.DeleteOptions{})).To(o.Succeed(), "failed to delete route %s/%s", testNS, route.GetName())
		recreated := util.WaitForIngressRouteRecreated(ctx, dynamicClient, testNS, ing, originalUID)
		o.Expect(util.WaitForRouteLabel(ctx, dynamicClient, testNS, recreated.GetName(), "shard", "beta")).To(o.Succeed(), "recreated route %s/%s did not get label shard=beta", testNS, recreated.GetName())
		o.Expect(util.WaitForRouteLabel(ctx, dynamicClient, testNS, recreated.GetName(), "Market_01", "No1-In-APEC")).To(o.Succeed(), "recreated route %s/%s did not get label Market_01=No1-In-APEC", testNS, recreated.GetName())
	})

	//Author:mjoseph
	g.It("destination-ca-certificate-secret annotation uses an Opaque destination CA certificate", g.Label("OCP-50842"), func() {
		suffix := utilrand.String(5)
		g.By("1. Create an Ingress with an Opaque destination CA certificate secret")
		util.RunDestinationCACertificateCase(ctx, kubeClient, dynamicClient, restConfig, baseDomain(), "ocp50842-"+suffix, "ingress-dca-opq-"+suffix, corev1.SecretTypeOpaque)
	})

	//Author:mjoseph
	g.It("destination-ca-certificate-secret annotation uses a TLS destination CA certificate", g.Label("OCP-51980"), func() {
		suffix := utilrand.String(5)
		g.By("1. Create an Ingress with a TLS destination CA certificate secret")
		util.RunDestinationCACertificateCase(ctx, kubeClient, dynamicClient, restConfig, baseDomain(), "ocp51980-"+suffix, "ingress-dca-tls-"+suffix, corev1.SecretTypeTLS)
	})
})
