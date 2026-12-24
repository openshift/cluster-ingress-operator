package qe

import (
	"context"
	"fmt"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	testutil "github.com/openshift/cluster-ingress-operator/tests-extension/test"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var _ = g.Describe("[sig-network-edge][OTP][Level0][Feature:Router] Network_Edge Component_Route-TLS", func() {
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
		restConfig.Timeout = 30 * time.Second
		kubeClient, err = kubernetes.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create kubernetes client")
		dynamicClient, err = dynamic.NewForConfig(restConfig)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create dynamic client")
	})

	baseDomain := func() string {
		domain, err := testutil.GetBaseDomain(ctx, dynamicClient)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get base domain")
		return domain
	}

	//Author:hongli
	g.It("IngressController tlsSecurityProfile can be updated", g.Label("OCP-25702"), func() {
		const icName = "ocp25702"
		icDomain := icName + "." + baseDomain()
		defer func() {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, icName, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", icName)
		}()

		g.By("1. Create an IngressController with an explicit Intermediate TLS profile")
		o.Expect(testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort(), testutil.WithIntermediateTLSSecurityProfile())).To(o.Succeed(), "failed to create ingresscontroller %s", icName)
		o.Expect(testutil.WaitForICAvailable(ctx, dynamicClient, icName, testutil.LongTimeout)).To(o.Succeed(), "ingresscontroller %s did not become available", icName)
		o.Expect(testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)).To(o.Succeed(), "ingresscontroller %s did not reach deployment generation 1", icName)
		pod, err := testutil.GetCurrentRouterPod(ctx, kubeClient, icName, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get a ready router pod for ingresscontroller %s", icName)

		g.By("2. Verify the Intermediate profile in the deployment, router pod, and status")
		deployment, err := testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router deployment for ingresscontroller %s", icName)
		fips := testutil.ClusterFIPSEnabled(ctx, restConfig, kubeClient)
		requestedProfile, err := testutil.RequestedTLSProfile(ctx, dynamicClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the requested Intermediate TLS profile for ingresscontroller %s", icName)
		testutil.ExpectRouterTLSProfile(deployment, requestedProfile, fips)
		testutil.ExpectRouterPodTLSProfile(ctx, restConfig, kubeClient, pod, requestedProfile, fips)
		testutil.ExpectICTLSProfile(ctx, dynamicClient, icName, requestedProfile, fips)

		g.By("3. Update the IngressController to the Old profile")
		pod, err = testutil.PatchICAndWaitForNewRouterPod(ctx, dynamicClient, kubeClient, icName,
			`{"spec":{"tlsSecurityProfile":{"type":"Old"}}}`, 2, pod)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to roll out the Old TLS profile for ingresscontroller %s", icName)
		o.Expect(pod).NotTo(o.BeEmpty(), "failed to find the Old-profile router pod for ingresscontroller %s", icName)
		deployment, err = testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router deployment after setting the Old profile")
		requestedProfile, err = testutil.RequestedTLSProfile(ctx, dynamicClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the requested Old TLS profile for ingresscontroller %s", icName)
		testutil.ExpectRouterTLSProfile(deployment, requestedProfile, fips)
		testutil.ExpectRouterPodTLSProfile(ctx, restConfig, kubeClient, pod, requestedProfile, fips)
		testutil.ExpectICTLSProfile(ctx, dynamicClient, icName, requestedProfile, fips)

		g.By("4. Update the IngressController back to the Intermediate profile")
		pod, err = testutil.PatchICAndWaitForNewRouterPod(ctx, dynamicClient, kubeClient, icName,
			`{"spec":{"tlsSecurityProfile":{"type":"Intermediate"}}}`, 3, pod)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to roll out the Intermediate TLS profile for ingresscontroller %s", icName)
		o.Expect(pod).NotTo(o.BeEmpty(), "failed to find the Intermediate-profile router pod for ingresscontroller %s", icName)
		deployment, err = testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router deployment after restoring the Intermediate profile")
		requestedProfile, err = testutil.RequestedTLSProfile(ctx, dynamicClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the requested Intermediate TLS profile for ingresscontroller %s", icName)
		testutil.ExpectRouterTLSProfile(deployment, requestedProfile, fips)
		testutil.ExpectRouterPodTLSProfile(ctx, restConfig, kubeClient, pod, requestedProfile, fips)
		testutil.ExpectICTLSProfile(ctx, dynamicClient, icName, requestedProfile, fips)

		g.By("5. Update the IngressController to a Custom profile")
		pod, err = testutil.PatchICAndWaitForNewRouterPod(ctx, dynamicClient, kubeClient, icName,
			`{"spec":{"tlsSecurityProfile":{"type":"Custom","custom":{"ciphers":["DHE-RSA-AES256-GCM-SHA384","ECDHE-ECDSA-AES256-GCM-SHA384"],"minTLSVersion":"VersionTLS12"}}}}`,
			4, pod)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to roll out the Custom TLS profile for ingresscontroller %s", icName)
		o.Expect(pod).NotTo(o.BeEmpty(), "failed to find the Custom-profile router pod for ingresscontroller %s", icName)
		deployment, err = testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router deployment after setting the Custom profile")
		requestedProfile, err = testutil.RequestedTLSProfile(ctx, dynamicClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the requested Custom TLS profile for ingresscontroller %s", icName)
		testutil.ExpectRouterTLSProfile(deployment, requestedProfile, fips)
		testutil.ExpectRouterPodTLSProfile(ctx, restConfig, kubeClient, pod, requestedProfile, fips)
		testutil.ExpectICTLSProfile(ctx, dynamicClient, icName, requestedProfile, fips)
	})

	//Author:mjoseph
	g.It("IngressController tlsSecurityProfile can be set to Modern TLSv1.3", g.Label("OCP-43284"), func() {
		const icName = "ocp43284"
		icDomain := icName + "." + baseDomain()
		defer func() {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, icName, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", icName)
		}()

		g.By("1. Create an IngressController with Intermediate TLS and update it to Modern")
		o.Expect(testutil.CreateIC(ctx, dynamicClient, icName, icDomain, testutil.WithNodePort(), testutil.WithIntermediateTLSSecurityProfile())).To(o.Succeed(), "failed to create ingresscontroller %s", icName)
		o.Expect(testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)).To(o.Succeed(), "ingresscontroller %s did not reach deployment generation 1", icName)
		oldPod, err := testutil.GetCurrentRouterPod(ctx, kubeClient, icName, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the initial router pod for ingresscontroller %s", icName)
		pod, err := testutil.PatchICAndWaitForNewRouterPod(ctx, dynamicClient, kubeClient, icName,
			`{"spec":{"tlsSecurityProfile":{"type":"Modern"}}}`, 2, oldPod)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to roll out the Modern TLS profile for ingresscontroller %s", icName)
		o.Expect(pod).NotTo(o.BeEmpty(), "failed to find the Modern-profile router pod for ingresscontroller %s", icName)

		g.By("2. Verify the Modern profile in the deployment, router pod, and status")
		deployment, err := testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router deployment for ingresscontroller %s", icName)
		fips := testutil.ClusterFIPSEnabled(ctx, restConfig, kubeClient)
		requestedProfile, err := testutil.RequestedTLSProfile(ctx, dynamicClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the requested Modern TLS profile for ingresscontroller %s", icName)
		testutil.ExpectRouterTLSProfile(deployment, requestedProfile, fips)
		testutil.ExpectRouterPodTLSProfile(ctx, restConfig, kubeClient, pod, requestedProfile, fips)
		testutil.ExpectICTLSProfile(ctx, dynamicClient, icName, requestedProfile, fips)

		g.By("3. Verify TLSv1.3 and its cipher suites in HAProxy")
		execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		testutil.ExpectHAProxyConfigLine(execCtx, restConfig, kubeClient, pod, "ssl-default-bind-options ssl-min-ver TLSv1.3")
		cipherSuites := testutil.ExpectedCipherSuites(requestedProfile, fips)
		o.Expect(cipherSuites).NotTo(o.BeEmpty(), "the Modern TLS profile has no FIPS-approved TLS 1.3 cipher suites")
		testutil.ExpectHAProxyConfigLine(execCtx, restConfig, kubeClient, pod, "ssl-default-bind-ciphersuites "+cipherSuites)
	})

	//Author:mjoseph
	g.It("ROUTER_CURVES configures post-quantum cryptography curves", g.Label("OCP-88875"), func() {
		const icName = "ocp88875"
		icDomain := icName + "." + baseDomain()
		defer func() {
			o.Expect(testutil.CleanupIC(ctx, dynamicClient, icName, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", icName)
		}()

		fips := testutil.ClusterFIPSEnabled(ctx, restConfig, kubeClient)

		g.By("1. Verify ROUTER_CURVES on the default router from its requested TLS profile")
		o.Eventually(func() error {
			profile, err := testutil.RequestedTLSProfile(ctx, dynamicClient, "default")
			if err != nil {
				return err
			}
			curves := testutil.ExpectedRouterCurves(profile, fips)
			deployment, pod, found, err := testutil.SettledRouterDeploymentAndPod(ctx, kubeClient, "default")
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("default router deployment is still rolling out or has no ready pod")
			}
			actualCurves, found := testutil.DeploymentEnv(deployment, "ROUTER_CURVES")
			if !found {
				return fmt.Errorf("default router deployment does not set ROUTER_CURVES")
			}
			if actualCurves != curves {
				return fmt.Errorf("default router deployment has ROUTER_CURVES %q, want %q", actualCurves, curves)
			}
			execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			podCurves, found, err := testutil.RouterPodEnvValue(execCtx, restConfig, kubeClient, pod, "ROUTER_CURVES")
			if err != nil {
				return err
			}
			if !found || podCurves != curves {
				return fmt.Errorf("default router pod %s has ROUTER_CURVES %q (found %v), want %q", pod, podCurves, found, curves)
			}
			hasCurveLine, err := testutil.HAProxyConfigHasLine(execCtx, restConfig, kubeClient, pod, "ssl-default-bind-curves "+curves)
			if err != nil {
				return err
			}
			if !hasCurveLine {
				return fmt.Errorf("default router pod %s haproxy.config does not contain the expected curve line", pod)
			}
			// Retry if a rollout replaced the Deployment or the request changed
			// while the checks ran.
			currentProfile, err := testutil.RequestedTLSProfile(ctx, dynamicClient, "default")
			if err != nil {
				return err
			}
			if currentCurves := testutil.ExpectedRouterCurves(currentProfile, fips); currentCurves != curves {
				return fmt.Errorf("default ingresscontroller requested curves changed from %q to %q during verification", curves, currentCurves)
			}
			current, err := testutil.GetRouterDeployment(ctx, kubeClient, "default")
			if err != nil {
				return err
			}
			if current.UID != deployment.UID ||
				current.Generation != deployment.Generation ||
				current.Status.ObservedGeneration != deployment.Status.ObservedGeneration {
				return fmt.Errorf("default router deployment changed during verification")
			}
			return nil
		}, testutil.LongTimeout, testutil.PollInterval).Should(o.Succeed(), "default router ROUTER_CURVES did not match the requested profile")

		g.By("2. Create an IngressController with an explicit predefined TLS profile")
		o.Expect(testutil.CreateIC(ctx, dynamicClient, icName, icDomain,
			testutil.WithNodePort(), testutil.WithIntermediateTLSSecurityProfile())).To(o.Succeed(), "failed to create ingresscontroller %s", icName)
		o.Expect(testutil.WaitForICAvailable(ctx, dynamicClient, icName, testutil.LongTimeout)).To(o.Succeed(), "ingresscontroller %s did not become available", icName)
		o.Expect(testutil.WaitForDeployGeneration(ctx, kubeClient, icName, 1, testutil.DefaultTimeout)).To(o.Succeed(), "ingresscontroller %s did not reach deployment generation 1", icName)

		g.By("3. Verify ROUTER_CURVES matches the expected post-quantum curve list for the cluster FIPS mode")
		requestedProfile, err := testutil.RequestedTLSProfile(ctx, dynamicClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the requested TLS profile for ingresscontroller %s", icName)
		curves := testutil.ExpectedRouterCurves(requestedProfile, fips)
		deployment, err := testutil.GetRouterDeployment(ctx, kubeClient, icName)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router deployment for ingresscontroller %s", icName)
		actualCurves, found := testutil.DeploymentEnv(deployment, "ROUTER_CURVES")
		o.Expect(found).To(o.BeTrue(), "router deployment for ingresscontroller %s does not set ROUTER_CURVES", icName)
		o.Expect(actualCurves).To(o.Equal(curves), "router deployment for ingresscontroller %s has unexpected ROUTER_CURVES", icName)

		g.By("4. Verify the curve settings in the running router pod")
		pod, err := testutil.GetCurrentRouterPod(ctx, kubeClient, icName, testutil.LongTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get a ready router pod for ingresscontroller %s", icName)
		execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		testutil.ExpectRouterPodEnv(execCtx, restConfig, kubeClient, pod, "ROUTER_CURVES", curves)
		testutil.ExpectHAProxyConfigLine(execCtx, restConfig, kubeClient, pod, "ssl-default-bind-curves "+curves)
	})
})
