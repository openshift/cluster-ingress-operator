package test

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/yaml"
)

const (
	OperatorNamespace      = "openshift-ingress-operator"
	IngressNamespace       = "openshift-ingress"
	PollInterval           = 5 * time.Second
	DefaultTimeout         = 3 * time.Minute
	LongTimeout            = 5 * time.Minute
	ClusterOperatorTimeout = 2 * time.Minute
)

var (
	IngressControllerGVR = schema.GroupVersionResource{Group: "operator.openshift.io", Version: "v1", Resource: "ingresscontrollers"}
	RouteGVR             = schema.GroupVersionResource{Group: "route.openshift.io", Version: "v1", Resource: "routes"}
	IngressConfigGVR     = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "ingresses"}
	DnsConfigGVR         = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "dnses"}
	ClusterOperatorGVR   = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusteroperators"}
	InfrastructureGVR    = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "infrastructures"}
	APIServerConfigGVR   = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "apiservers"}
	DnsRecordGVR         = schema.GroupVersionResource{Group: "ingress.operator.openshift.io", Version: "v1", Resource: "dnsrecords"}
	MachineSetGVR        = schema.GroupVersionResource{Group: "machine.openshift.io", Version: "v1beta1", Resource: "machinesets"}
	CredentialsReqGVR    = schema.GroupVersionResource{Group: "cloudcredential.openshift.io", Version: "v1", Resource: "credentialsrequests"}
	ServicemonitorGVR    = schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}

	privateSubnetPattern       = regexp.MustCompile(`.*-private-([a-z]+)-([a-z]+)-([0-9a-z]+)$`)
	MaxAzureSourceRangePattern = regexp.MustCompile(`exceeds the maximum number of source IP addresses \(400[1-9] > 4000\)`)
)

// clients wraps a controller-runtime client for the API groups these tests use.
type clients struct {
	client crclient.Client
}

// newClients builds a controller-runtime client from the ambient REST config
// (KUBECONFIG or in-cluster), with a scheme covering the core, operator, and
// config API groups these tests use.
func newClients() (*clients, error) {
	restConfig, err := crconfig.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get REST config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("failed to add client-go scheme: %w", err)
	}
	if err := operatorv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("failed to add operator scheme: %w", err)
	}
	if err := configv1.Install(scheme); err != nil {
		return nil, fmt.Errorf("failed to add config scheme: %w", err)
	}
	c, err := crclient.New(restConfig, crclient.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}
	return &clients{client: c}, nil
}

// getInfrastructure returns the infrastructures.config.openshift.io/cluster object.
func (c *clients) getInfrastructure(ctx context.Context) (*configv1.Infrastructure, error) {
	infra := &configv1.Infrastructure{}
	if err := c.client.Get(ctx, crclient.ObjectKey{Name: "cluster"}, infra); err != nil {
		return nil, err
	}
	return infra, nil
}

// getBaseDomain returns the cluster base domain from the dnses.config.openshift.io/cluster object.
func (c *clients) getBaseDomain(ctx context.Context) (string, error) {
	dns := &configv1.DNS{}
	if err := c.client.Get(ctx, crclient.ObjectKey{Name: "cluster"}, dns); err != nil {
		return "", fmt.Errorf("failed to get dns config: %w", err)
	}
	return dns.Spec.BaseDomain, nil
}

// getClusterName returns the cluster's infrastructure name.
func getClusterName(infra *configv1.Infrastructure) (string, error) {
	if len(infra.Status.InfrastructureName) != 0 {
		return infra.Status.InfrastructureName, nil
	}
	return "", fmt.Errorf("cluster name not found")
}

// uniqueICName returns a unique IngressController name with the given prefix. A random
// suffix keeps specs independent so they do not collide when openshift-tests runs them
// concurrently (each spec runs in its own process).
func uniqueICName(prefix string) string {
	return fmt.Sprintf("%s-%s", prefix, rand.String(5))
}

// lbServiceName returns the NamespacedName of the LoadBalancer-type Service for the named IngressController.
func lbServiceName(icName string) crclient.ObjectKey {
	return crclient.ObjectKey{Namespace: IngressNamespace, Name: "router-" + icName}
}

// newNLBIngressController builds an external NLB IngressController with the given security groups.
func newNLBIngressController(name, domain string, securityGroups []operatorv1.SecurityGroupID) *operatorv1.IngressController {
	var nlbParams *operatorv1.AWSNetworkLoadBalancerParameters
	if len(securityGroups) > 0 {
		nlbParams = &operatorv1.AWSNetworkLoadBalancerParameters{SecurityGroups: securityGroups}
	}
	return &operatorv1.IngressController{
		ObjectMeta: metav1.ObjectMeta{Namespace: OperatorNamespace, Name: name},
		Spec: operatorv1.IngressControllerSpec{
			Domain:   domain,
			Replicas: ptr.To(int32(1)),
			EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
				Type: operatorv1.LoadBalancerServiceStrategyType,
				LoadBalancer: &operatorv1.LoadBalancerStrategy{
					Scope:               operatorv1.ExternalLoadBalancer,
					DNSManagementPolicy: operatorv1.ManagedLoadBalancerDNS,
					ProviderParameters: &operatorv1.ProviderLoadBalancerParameters{
						Type: operatorv1.AWSLoadBalancerProvider,
						AWS: &operatorv1.AWSLoadBalancerParameters{
							Type:                          operatorv1.AWSNetworkLoadBalancer,
							NetworkLoadBalancerParameters: nlbParams,
						},
					},
				},
			},
		},
	}
}

// getICCondition returns the status of the named IngressController condition, or "" if not present.
func getICCondition(ic *operatorv1.IngressController, condType string) operatorv1.ConditionStatus {
	for _, cond := range ic.Status.Conditions {
		if cond.Type == condType {
			return cond.Status
		}
	}
	return ""
}

// waitForICCondition polls until the IngressController reports the expected status for the named condition.
func (c *clients) waitForICCondition(ctx context.Context, name, condType string, want operatorv1.ConditionStatus, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		ic := &operatorv1.IngressController{}
		if err := c.client.Get(ctx, crclient.ObjectKey{Namespace: OperatorNamespace, Name: name}, ic); err != nil {
			return false, nil
		}
		return getICCondition(ic, condType) == want, nil
	})
}

// waitForLBAnnotation polls until the LB Service's annotation matches the expected existence/value.
func (c *clients) waitForLBAnnotation(ctx context.Context, icName, annotation string, wantExist bool, wantValue string, timeout time.Duration) error {
	key := lbServiceName(icName)
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		svc := &corev1.Service{}
		if err := c.client.Get(ctx, key, svc); err != nil {
			return false, nil
		}
		value, ok := svc.Annotations[annotation]
		if !wantExist {
			return !ok, nil
		}
		return ok && value == wantValue, nil
	})
}

// waitForLBProvisioned polls until the LB Service reports a load balancer ingress hostname or IP.
func (c *clients) waitForLBProvisioned(ctx context.Context, icName string, timeout time.Duration) error {
	key := lbServiceName(icName)
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		svc := &corev1.Service{}
		if err := c.client.Get(ctx, key, svc); err != nil {
			return false, nil
		}
		for _, ing := range svc.Status.LoadBalancer.Ingress {
			if ing.Hostname != "" || ing.IP != "" {
				return true, nil
			}
		}
		return false, nil
	})
}

// recreateLBService deletes the LB Service and waits for the operator to recreate it.
func (c *clients) recreateLBService(ctx context.Context, icName string, timeout time.Duration) error {
	key := lbServiceName(icName)
	svc := &corev1.Service{}
	if err := c.client.Get(ctx, key, svc); err != nil {
		return fmt.Errorf("failed to get service: %w", err)
	}
	oldUID := svc.UID
	if err := c.client.Delete(ctx, svc); err != nil {
		return fmt.Errorf("failed to delete service: %w", err)
	}
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		recreated := &corev1.Service{}
		if err := c.client.Get(ctx, key, recreated); err != nil {
			return false, nil
		}
		return recreated.UID != oldUID, nil
	})
}

// createWithRetryOnError creates the object, retrying on transient API errors (for
// example, the admission webhook not yet being ready) until the timeout. An
// AlreadyExists error is treated as success.
func (c *clients) createWithRetryOnError(ctx context.Context, obj crclient.Object, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if err := c.client.Create(ctx, obj); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return true, nil
			}
			return false, nil
		}
		return true, nil
	})
}

// deleteIngressController deletes the IngressController and waits for its LB Service to be removed.
func (c *clients) deleteIngressController(ctx context.Context, name string, timeout time.Duration) error {
	ic := &operatorv1.IngressController{ObjectMeta: metav1.ObjectMeta{Namespace: OperatorNamespace, Name: name}}
	if err := c.client.Delete(ctx, ic); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ingresscontroller: %w", err)
	}
	key := lbServiceName(name)
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		svc := &corev1.Service{}
		err := c.client.Get(ctx, key, svc)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, nil
	})
}

// --- IngressController helpers (dynamic client) ---

type ICOption func(map[string]interface{})

func WithNodePort() ICOption {
	return func(spec map[string]interface{}) {
		spec["endpointPublishingStrategy"] = map[string]interface{}{
			"type": "NodePortService",
			"nodePort": map[string]interface{}{
				"protocol": "TCP",
			},
		}
	}
}

func WithPrivateLB() ICOption {
	return func(spec map[string]interface{}) {
		spec["endpointPublishingStrategy"] = map[string]interface{}{
			"type": "LoadBalancerService",
			"loadBalancer": map[string]interface{}{
				"scope": "Internal",
			},
		}
	}
}

func WithExternalLB() ICOption {
	return func(spec map[string]interface{}) {
		spec["endpointPublishingStrategy"] = map[string]interface{}{
			"type": "LoadBalancerService",
			"loadBalancer": map[string]interface{}{
				"scope": "External",
			},
		}
	}
}

func WithCLB() ICOption {
	return func(spec map[string]interface{}) {
		spec["endpointPublishingStrategy"] = map[string]interface{}{
			"type": "LoadBalancerService",
			"loadBalancer": map[string]interface{}{
				"scope": "External",
				"providerParameters": map[string]interface{}{
					"type": "AWS",
					"aws": map[string]interface{}{
						"type": "Classic",
					},
				},
			},
		}
	}
}

func WithNLB() ICOption {
	return func(spec map[string]interface{}) {
		spec["endpointPublishingStrategy"] = map[string]interface{}{
			"type": "LoadBalancerService",
			"loadBalancer": map[string]interface{}{
				"scope":               "External",
				"DNSManagementPolicy": "Managed",
				"providerParameters": map[string]interface{}{
					"type": "AWS",
					"aws": map[string]interface{}{
						"type": "NLB",
					},
				},
			},
		}
	}
}

func WithAllowedSourceRanges(cidrs []string) ICOption {
	return func(spec map[string]interface{}) {
		endpoint, ok := spec["endpointPublishingStrategy"].(map[string]interface{})
		if !ok {
			return
		}
		loadBalancer, ok := endpoint["loadBalancer"].(map[string]interface{})
		if !ok {
			return
		}
		loadBalancer["allowedSourceRanges"] = stringValues(cidrs)
	}
}

func WithTuningOptions(options map[string]interface{}) ICOption {
	return func(spec map[string]interface{}) {
		spec["tuningOptions"] = options
	}
}

func WithHostNetwork(httpPort, httpsPort, statsPort int64) ICOption {
	return func(spec map[string]interface{}) {
		spec["endpointPublishingStrategy"] = map[string]interface{}{
			"type": "HostNetwork",
			"hostNetwork": map[string]interface{}{
				"httpPort":  httpPort,
				"httpsPort": httpsPort,
				"statsPort": statsPort,
			},
		}
	}
}

func WithDefaultCertificate(secretName string) ICOption {
	return func(spec map[string]interface{}) {
		spec["defaultCertificate"] = map[string]interface{}{
			"name": secretName,
		}
	}
}

func WithClientTLS(caConfigMapName string) ICOption {
	return func(spec map[string]interface{}) {
		spec["clientTLS"] = map[string]interface{}{
			"clientCA": map[string]interface{}{
				"name": caConfigMapName,
			},
			"clientCertificatePolicy": "Required",
		}
	}
}

// WithIntermediateTLSSecurityProfile configures an IngressController with an
// explicit Intermediate TLS profile. Tests that later change the profile need
// this explicit baseline so they do not inherit a different cluster-wide
// profile and so the subsequent change always causes a router rollout.
func WithIntermediateTLSSecurityProfile() ICOption {
	return func(spec map[string]interface{}) {
		spec["tlsSecurityProfile"] = map[string]interface{}{"type": "Intermediate"}
	}
}

func CreateIC(ctx context.Context, dc dynamic.Interface, name, domain string, opts ...ICOption) error {
	spec := map[string]interface{}{
		"replicas": int64(1),
		"domain":   domain,
	}
	for _, opt := range opts {
		opt(spec)
	}
	if _, ok := spec["endpointPublishingStrategy"]; !ok {
		WithNodePort()(spec)
	}
	ic := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "IngressController",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": OperatorNamespace,
			},
			"spec": spec,
		},
	}
	_, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Create(ctx, ic, metav1.CreateOptions{})
	return err
}

func DeleteIC(ctx context.Context, dc dynamic.Interface, name string) error {
	if err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ingresscontroller %s: %w", name, err)
	}
	if err := wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("failed waiting for ingresscontroller %s to be removed: %w", name, err)
	}
	return nil
}

func WaitForICAvailable(ctx context.Context, dc dynamic.Interface, name string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		conditions, found, _ := unstructured.NestedSlice(ic.Object, "status", "conditions")
		if !found {
			return false, nil
		}
		for _, c := range conditions {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if cm["type"] == "Available" && cm["status"] == "True" {
				return true, nil
			}
		}
		return false, nil
	})
}

// deployState renders the fields that decide whether a router deployment has
// converged, so a timeout says which one was still wrong.
func deployState(deploy *appsv1.Deployment) string {
	if deploy == nil {
		return "deployment not observed"
	}
	want := int32(0)
	if deploy.Spec.Replicas != nil {
		want = *deploy.Spec.Replicas
	}
	return fmt.Sprintf("generation=%d observedGeneration=%d replicas=%d updated=%d ready=%d available=%d",
		deploy.Generation, deploy.Status.ObservedGeneration, want,
		deploy.Status.UpdatedReplicas, deploy.Status.ReadyReplicas, deploy.Status.AvailableReplicas)
}

func WaitForDeployGeneration(ctx context.Context, kc kubernetes.Interface, icName string, gen int64, timeout time.Duration) error {
	_, err := WaitForDeployGenerationSnapshot(ctx, kc, icName, gen, timeout)
	return err
}

// WaitForDeployGenerationSnapshot waits for the router Deployment to converge
// at the requested generation and returns the Deployment state observed when
// the wait succeeded.
func WaitForDeployGenerationSnapshot(ctx context.Context, kc kubernetes.Interface, icName string, gen int64, timeout time.Duration) (*appsv1.Deployment, error) {
	deployName := "router-" + icName
	started := time.Now()
	var last *appsv1.Deployment
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		deploy, err := kc.AppsV1().Deployments(IngressNamespace).Get(ctx, deployName, metav1.GetOptions{})
		if err != nil {
			// A missing deployment is expected while the operator is still
			// creating it; anything else is a real error worth keeping.
			if !apierrors.IsNotFound(err) {
				lastErr = err
			}
			return false, nil
		}
		last, lastErr = deploy, nil
		return deploy.Generation == gen && deploy.Status.ObservedGeneration == gen &&
			deploy.Status.UpdatedReplicas == *deploy.Spec.Replicas &&
			deploy.Status.AvailableReplicas == *deploy.Spec.Replicas, nil
	})
	if err != nil {
		if lastErr != nil {
			return nil, fmt.Errorf("deployment %s did not reach generation %d after %s: %s: %w",
				deployName, gen, time.Since(started).Round(time.Second), deployState(last), lastErr)
		}
		return nil, fmt.Errorf("deployment %s did not reach generation %d after %s: %s",
			deployName, gen, time.Since(started).Round(time.Second), deployState(last))
	}
	return last, nil
}

func GetRouterDeployment(ctx context.Context, kc kubernetes.Interface, icName string) (*appsv1.Deployment, error) {
	return kc.AppsV1().Deployments(IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
}

func RouterContainer(deploy *appsv1.Deployment) (*corev1.Container, error) {
	for i := range deploy.Spec.Template.Spec.Containers {
		if deploy.Spec.Template.Spec.Containers[i].Name == "router" {
			return &deploy.Spec.Template.Spec.Containers[i], nil
		}
	}
	return nil, fmt.Errorf("router container not found in deployment %s", deploy.Name)
}

// HAProxyContainer returns the haproxy container of the router deployment.
// haproxy runs as a native sidecar, so it lives in initContainers (with
// restartPolicy: Always) rather than alongside the router container.
func HAProxyContainer(deploy *appsv1.Deployment) (*corev1.Container, error) {
	for i := range deploy.Spec.Template.Spec.InitContainers {
		if deploy.Spec.Template.Spec.InitContainers[i].Name == "haproxy" {
			return &deploy.Spec.Template.Spec.InitContainers[i], nil
		}
	}
	return nil, fmt.Errorf("haproxy container not found in deployment %s", deploy.Name)
}

// --- Pod helpers (dynamic client) ---

func GetRouterPodName(ctx context.Context, kc kubernetes.Interface, icName string) (string, error) {
	label := "ingresscontroller.operator.openshift.io/deployment-ingresscontroller=" + icName
	pods, err := kc.CoreV1().Pods(IngressNamespace).List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return "", err
	}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			return p.Name, nil
		}
	}
	return "", fmt.Errorf("no running router pod found for IC %s", icName)
}

func GetRouterPodNames(ctx context.Context, kc kubernetes.Interface, icName string) ([]string, error) {
	label := "ingresscontroller.operator.openshift.io/deployment-ingresscontroller=" + icName
	pods, err := kc.CoreV1().Pods(IngressNamespace).List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	return names, nil
}

func WaitForRouterPod(ctx context.Context, kc kubernetes.Interface, icName string, timeout time.Duration) (string, error) {
	var podName string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		name, err := GetRouterPodName(ctx, kc, icName)
		if err != nil {
			return false, nil
		}
		podName = name
		return true, nil
	})
	return podName, err
}

func WaitForNewRouterPod(ctx context.Context, kc kubernetes.Interface, icName, oldPod string, timeout time.Duration) (string, error) {
	var podName string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		name, err := GetRouterPodName(ctx, kc, icName)
		if err != nil || name == oldPod {
			return false, nil
		}
		podName = name
		return true, nil
	})
	return podName, err
}

func WaitForPodDisappear(ctx context.Context, kc kubernetes.Interface, namespace, podName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		_, err := kc.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, nil
	})
}

// WaitForRouterPodStopped waits until the old router process has exited. A
// terminating pod can remain in the API during its graceful shutdown, even
// after the router container has stopped.
func WaitForRouterPodStopped(ctx context.Context, kc kubernetes.Interface, podName string, timeout time.Duration) error {
	lastState := "pod not observed"
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		pod, err := kc.CoreV1().Pods(IngressNamespace).Get(ctx, podName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			return true, nil
		}
		lastState = fmt.Sprintf("phase=%s, deletionTimestamp=%v, router container status missing", pod.Status.Phase, pod.DeletionTimestamp)
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != "router" {
				continue
			}
			if status.State.Terminated != nil {
				return true, nil
			}
			lastState = fmt.Sprintf("phase=%s, deletionTimestamp=%v, router container state=%+v", pod.Status.Phase, pod.DeletionTimestamp, status.State)
			break
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("router pod %s did not stop: %s: %w", podName, lastState, err)
	}
	return nil
}

func WaitForPodReady(ctx context.Context, kc kubernetes.Interface, namespace, labelSelector string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		pods, err := kc.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
		if err != nil || len(pods.Items) == 0 {
			return false, nil
		}
		activePods := 0
		for _, p := range pods.Items {
			if p.DeletionTimestamp != nil {
				continue
			}
			activePods++
			if p.Status.Phase != corev1.PodRunning {
				return false, nil
			}
			ready := false
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodReady {
					if c.Status != corev1.ConditionTrue {
						return false, nil
					}
					ready = true
					break
				}
			}
			if !ready {
				return false, nil
			}
		}
		return activePods > 0, nil
	})
}

func GetPodsByLabel(ctx context.Context, kc kubernetes.Interface, namespace, label string) ([]corev1.Pod, error) {
	pods, err := kc.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

func DeleteAllPodsByLabel(ctx context.Context, kc kubernetes.Interface, namespace, label string) error {
	return kc.CoreV1().Pods(namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: label})
}

func GetWorkerNodeCount(ctx context.Context, kc kubernetes.Interface) (int, error) {
	nodes, err := kc.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/worker"})
	if err != nil {
		return 0, err
	}
	return len(nodes.Items), nil
}

// --- Pod exec ---

func ExecInPod(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, namespace, podName, container string, command []string) (string, string, error) {
	req := kc.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Command:   command,
			Container: container,
			Stdout:    true,
			Stderr:    true,
		}, clientgoscheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(restCfg, "POST", req.URL())
	if err != nil {
		return "", "", err
	}
	var stdout, stderr bytes.Buffer
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}

func ExecInRouterPod(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName string, cmd string) (string, error) {
	stdout, _, err := ExecInPod(ctx, restCfg, kc, IngressNamespace, podName, "router", []string{"bash", "-c", cmd})
	return stdout, err
}

func RouterPodEnvValue(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, name string) (string, bool, error) {
	output, err := ExecInRouterPod(ctx, restCfg, kc, podName, "/usr/bin/env")
	if err != nil {
		return "", false, fmt.Errorf("failed to read router pod environment: %w", err)
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if value, found := strings.CutPrefix(line, name+"="); found {
			return value, true, nil
		}
	}
	return "", false, nil
}

func HAProxyConfigHasLine(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, expected string) (bool, error) {
	output, err := ExecInRouterPod(ctx, restCfg, kc, podName, "cat haproxy.config")
	if err != nil {
		return false, fmt.Errorf("failed to read haproxy.config: %w", err)
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == expected {
			return true, nil
		}
	}
	return false, nil
}

func HAProxyConfigHasDirective(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, directive string) (bool, error) {
	output, err := ExecInRouterPod(ctx, restCfg, kc, podName, "cat haproxy.config")
	if err != nil {
		return false, fmt.Errorf("failed to read haproxy.config: %w", err)
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == directive || strings.HasPrefix(line, directive+" ") {
			return true, nil
		}
	}
	return false, nil
}

// --- Cluster info helpers (dynamic client) ---

func GetBaseDomain(ctx context.Context, dc dynamic.Interface) (string, error) {
	dns, err := dc.Resource(DnsConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	domain, found, err := unstructured.NestedString(dns.Object, "spec", "baseDomain")
	if err != nil || !found {
		return "", fmt.Errorf("baseDomain not found in dns.config/cluster")
	}
	return domain, nil
}

func GetClusterPlatform(ctx context.Context, dc dynamic.Interface) (string, error) {
	infra, err := dc.Resource(InfrastructureGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	platform, _, _ := unstructured.NestedString(infra.Object, "status", "platformStatus", "type")
	return strings.ToLower(platform), nil
}

func GetIngressDomain(ctx context.Context, dc dynamic.Interface) (string, error) {
	ingress, err := dc.Resource(IngressConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	domain, _, _ := unstructured.NestedString(ingress.Object, "spec", "domain")
	return domain, nil
}

func GetDefaultPlacement(ctx context.Context, dc dynamic.Interface) (string, error) {
	ingress, err := dc.Resource(IngressConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	placement, _, _ := unstructured.NestedString(ingress.Object, "status", "defaultPlacement")
	return placement, nil
}

// --- Patch helpers ---

func PatchICMerge(ctx context.Context, dc dynamic.Interface, name, patchJSON string) error {
	_, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Patch(
		ctx, name, types.MergePatchType, []byte(patchJSON), metav1.PatchOptions{})
	return err
}

func PatchICJSON(ctx context.Context, dc dynamic.Interface, name, patchJSON string) error {
	_, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Patch(
		ctx, name, types.JSONPatchType, []byte(patchJSON), metav1.PatchOptions{})
	return err
}

func PatchICAndWaitForNewRouterPod(ctx context.Context, dc dynamic.Interface, kc kubernetes.Interface, icName, patchJSON string, generation int64, oldPod string) (string, error) {
	if err := PatchICMerge(ctx, dc, icName, patchJSON); err != nil {
		return "", fmt.Errorf("failed to patch ingresscontroller: %w", err)
	}
	deployment, err := WaitForDeployGenerationSnapshot(ctx, kc, icName, generation, LongTimeout)
	if err != nil {
		return "", err
	}
	return waitForNewRouterPodForCurrentReplicaSet(ctx, kc, icName, deployment, oldPod, LongTimeout)
}

// GetCurrentRouterPod waits for the router Deployment to settle, then returns
// a ready pod from its current ReplicaSet. It retries across a rollout instead
// of timing out when the Deployment changes while the pod is selected.
func GetCurrentRouterPod(ctx context.Context, kc kubernetes.Interface, icName string, timeout time.Duration) (string, error) {
	_, pod, err := WaitForSettledRouterDeploymentAndPod(ctx, kc, icName, timeout)
	return pod, err
}

// SettledRouterDeploymentAndPod returns the router Deployment and a ready pod
// from its current ReplicaSet once the Deployment controller has observed the
// current generation and every replica is updated and available. The boolean
// is false while a rollout is still in progress or no ready pod exists yet.
func SettledRouterDeploymentAndPod(ctx context.Context, kc kubernetes.Interface, icName string) (*appsv1.Deployment, string, bool, error) {
	deployment, err := GetRouterDeployment(ctx, kc, icName)
	if err != nil {
		return nil, "", false, err
	}
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	if deployment.Status.ObservedGeneration != deployment.Generation ||
		deployment.Status.Replicas != replicas ||
		deployment.Status.UpdatedReplicas != replicas ||
		deployment.Status.AvailableReplicas != replicas {
		return deployment, "", false, nil
	}
	pod, found, err := routerPodForDeployment(ctx, kc, icName, deployment, "")
	if err != nil {
		return deployment, "", false, err
	}
	if !found {
		return deployment, "", false, nil
	}
	// Re-read after selecting the pod so a rollout or loss of available
	// replicas observed during selection is not returned as settled.
	current, err := GetRouterDeployment(ctx, kc, icName)
	if err != nil {
		return deployment, "", false, err
	}
	if current.UID != deployment.UID ||
		current.Generation != deployment.Generation ||
		current.Status.ObservedGeneration != deployment.Status.ObservedGeneration ||
		current.Status.Replicas != replicas ||
		current.Status.UpdatedReplicas != replicas ||
		current.Status.AvailableReplicas != replicas {
		return current, "", false, nil
	}
	return deployment, pod, true, nil
}

// WaitForSettledRouterDeploymentAndPod waits until
// SettledRouterDeploymentAndPod returns a ready pod, retrying across a router
// rollout.
func WaitForSettledRouterDeploymentAndPod(ctx context.Context, kc kubernetes.Interface, icName string, timeout time.Duration) (*appsv1.Deployment, string, error) {
	var (
		deployment *appsv1.Deployment
		pod        string
		lastState  string
		lastErr    error
	)
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		current, name, found, err := SettledRouterDeploymentAndPod(ctx, kc, icName)
		if err != nil {
			lastErr = err
			lastState = "failed to read router deployment"
			return false, nil
		}
		if !found {
			if current != nil {
				lastState = deployState(current)
			}
			return false, nil
		}
		deployment, pod, lastErr = current, name, nil
		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			return nil, "", fmt.Errorf("router deployment %s did not settle with a ready pod after %s: %s: %w",
				"router-"+icName, timeout, lastState, lastErr)
		}
		return nil, "", fmt.Errorf("router deployment %s did not settle with a ready pod after %s: %s",
			"router-"+icName, timeout, lastState)
	}
	return deployment, pod, nil
}

// waitForNewRouterPodForCurrentReplicaSet waits for a running, ready pod owned
// by the current ReplicaSet of the Deployment snapshot that the caller
// accepted. A pod with a different name from oldPod is preferred, but oldPod
// is accepted as a fallback: when a rollback returns to an earlier template,
// Kubernetes may retain the pod that already uses that template instead of
// creating another pod with a different name.
func waitForNewRouterPodForCurrentReplicaSet(ctx context.Context, kc kubernetes.Interface, icName string, deployment *appsv1.Deployment, oldPod string, timeout time.Duration) (string, error) {
	var (
		podName   string
		lastState string
		lastErr   error
	)
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		current, err := GetRouterDeployment(ctx, kc, icName)
		if err != nil {
			lastErr = err
			lastState = "failed to read router deployment"
			return false, nil
		}
		if current.Generation != deployment.Generation || current.Status.ObservedGeneration != deployment.Status.ObservedGeneration {
			lastErr = nil
			lastState = "router deployment generation changed: " + deployState(current)
			return false, nil
		}
		name, found, err := routerPodForDeployment(ctx, kc, icName, deployment, oldPod)
		if err != nil {
			lastErr = err
			lastState = "failed to find a ready pod from the current ReplicaSet"
			return false, nil
		}
		if !found {
			lastErr = nil
			lastState = "no ready pod from the current ReplicaSet"
			return false, nil
		}
		podName = name
		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			return "", fmt.Errorf("router deployment %s did not get a new ready pod after %s: %s: %w",
				"router-"+icName, timeout, lastState, lastErr)
		}
		return "", fmt.Errorf("router deployment %s did not get a new ready pod after %s: %s",
			"router-"+icName, timeout, lastState)
	}
	return podName, nil
}

// routerPodForDeployment returns a running, ready pod from the ReplicaSet that
// corresponds to the given Deployment snapshot. A pod with a different name
// from oldPod is preferred; oldPod is accepted as a fallback because a rollback
// may retain a pod that already uses the earlier template.
func routerPodForDeployment(ctx context.Context, kc kubernetes.Interface, icName string, deployment *appsv1.Deployment, oldPod string) (string, bool, error) {
	icLabel := "ingresscontroller.operator.openshift.io/deployment-ingresscontroller=" + icName
	revision := deployment.Annotations["deployment.kubernetes.io/revision"]
	if revision == "" {
		return "", false, nil
	}
	replicaSets, err := kc.AppsV1().ReplicaSets(IngressNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", false, err
	}
	podTemplateHash := ""
	for i := range replicaSets.Items {
		replicaSet := &replicaSets.Items[i]
		if !metav1.IsControlledBy(replicaSet, deployment) {
			continue
		}
		if replicaSet.Annotations["deployment.kubernetes.io/revision"] == revision {
			podTemplateHash = replicaSet.Labels["pod-template-hash"]
			if podTemplateHash == "" {
				podTemplateHash = replicaSet.Spec.Template.Labels["pod-template-hash"]
			}
			break
		}
	}
	if podTemplateHash == "" {
		return "", false, nil
	}

	pods, err := kc.CoreV1().Pods(IngressNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: icLabel + ",pod-template-hash=" + podTemplateHash,
	})
	if err != nil {
		return "", false, err
	}
	retainedPod := ""
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || !podReady(pod) {
			continue
		}
		if pod.Name == oldPod {
			retainedPod = pod.Name
			continue
		}
		return pod.Name, true, nil
	}
	if retainedPod != "" {
		return retainedPod, true, nil
	}
	return "", false, nil
}

// podReady reports whether the pod's Ready condition is true.
func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func CreateICAndWaitForRouterPod(ctx context.Context, dc dynamic.Interface, kc kubernetes.Interface, name string, opts ...ICOption) string {
	domain, err := GetBaseDomain(ctx, dc)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get base domain")
	o.Expect(CreateIC(ctx, dc, name, name+"."+domain, opts...)).To(o.Succeed(), "failed to create ingresscontroller %s", name)
	o.Expect(WaitForDeployGeneration(ctx, kc, name, 1, LongTimeout)).To(o.Succeed(), "failed to wait for ingresscontroller %s generation 1", name)
	pod, err := GetRouterPodName(ctx, kc, name)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router pod for ingresscontroller %s", name)
	return pod
}

func UpdateICAndWaitForNewRouterPod(ctx context.Context, dc dynamic.Interface, kc kubernetes.Interface, icName, patchJSON string, generation int64, oldPod string) string {
	pod, err := PatchICAndWaitForNewRouterPod(ctx, dc, kc, icName, patchJSON, generation, oldPod)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to update ingresscontroller %s to generation %d", icName, generation)
	return pod
}

func ExpectRouterPodEnv(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, name, value string) {
	actual, found, err := RouterPodEnvValue(ctx, restCfg, kc, podName, name)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read %s from router pod %s", name, podName)
	o.Expect(found).To(o.BeTrue(), "%s was not set in router pod %s", name, podName)
	o.Expect(actual).To(o.Equal(value), "unexpected %s in router pod %s", name, podName)
}

func ExpectRouterPodEnvAbsent(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, name string) {
	_, found, err := RouterPodEnvValue(ctx, restCfg, kc, podName, name)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read environment from router pod %s", podName)
	o.Expect(found).To(o.BeFalse(), "%s was unexpectedly set in router pod %s", name, podName)
}

func ExpectHAProxyConfigLine(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, line string) {
	found, err := HAProxyConfigHasLine(ctx, restCfg, kc, podName, line)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read haproxy.config from router pod %s", podName)
	o.Expect(found).To(o.BeTrue(), "haproxy.config did not contain the exact line %q in router pod %s", line, podName)
}

func ExpectHAProxyConfigDirectiveAbsent(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, directive string) {
	found, err := HAProxyConfigHasDirective(ctx, restCfg, kc, podName, directive)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read haproxy.config from router pod %s", podName)
	o.Expect(found).To(o.BeFalse(), "haproxy.config unexpectedly contained directive %q in router pod %s", directive, podName)
}

func ExpectInvalidICPatch(ctx context.Context, dc dynamic.Interface, name, patchJSON, expectedError string) {
	err := PatchICMerge(ctx, dc, name, patchJSON)
	o.Expect(err).To(o.HaveOccurred(), "patch for ingresscontroller %s unexpectedly succeeded", name)
	o.Expect(err.Error()).To(o.ContainSubstring(expectedError), "unexpected validation error for ingresscontroller %s", name)
}

func PatchResourceMerge(ctx context.Context, dc dynamic.Interface, gvr schema.GroupVersionResource, namespace, name, patchJSON string) error {
	_, err := dc.Resource(gvr).Namespace(namespace).Patch(
		ctx, name, types.MergePatchType, []byte(patchJSON), metav1.PatchOptions{})
	return err
}

func PatchClusterResourceMerge(ctx context.Context, dc dynamic.Interface, gvr schema.GroupVersionResource, name, patchJSON string) error {
	_, err := dc.Resource(gvr).Patch(
		ctx, name, types.MergePatchType, []byte(patchJSON), metav1.PatchOptions{})
	return err
}

func PatchICMergeAndWaitForPodDisappear(ctx context.Context, dc dynamic.Interface, kc kubernetes.Interface, icName, patchJSON, podName string, timeout time.Duration) error {
	if err := PatchICMerge(ctx, dc, icName, patchJSON); err != nil {
		return err
	}
	return WaitForPodDisappear(ctx, kc, IngressNamespace, podName, timeout)
}

// PatchICMergeAndWaitForRouterStop waits for the old router process to exit.
func PatchICMergeAndWaitForRouterStop(ctx context.Context, dc dynamic.Interface, kc kubernetes.Interface, icName, patchJSON, podName string, timeout time.Duration) error {
	if err := PatchICMerge(ctx, dc, icName, patchJSON); err != nil {
		return err
	}
	return WaitForRouterPodStopped(ctx, kc, podName, timeout)
}

// --- Route helpers ---

func CreateRoute(ctx context.Context, dc dynamic.Interface, namespace, name, serviceName, hostname string) error {
	route := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "route.openshift.io/v1",
			"kind":       "Route",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
			"spec": map[string]interface{}{
				"to": map[string]interface{}{
					"kind": "Service",
					"name": serviceName,
				},
			},
		},
	}
	if hostname != "" {
		_ = unstructured.SetNestedField(route.Object, hostname, "spec", "host")
	}
	_, err := dc.Resource(RouteGVR).Namespace(namespace).Create(ctx, route, metav1.CreateOptions{})
	return err
}

func WaitForRouteAdmittedByIC(ctx context.Context, dc dynamic.Interface, namespace, routeName, icName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, routeName, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		ingress, found, _ := unstructured.NestedSlice(route.Object, "status", "ingress")
		if !found {
			return false, nil
		}
		for _, ing := range ingress {
			im, ok := ing.(map[string]interface{})
			if !ok {
				continue
			}
			if im["routerName"] == icName {
				conds, ok := im["conditions"].([]interface{})
				if !ok {
					continue
				}
				for _, c := range conds {
					cm, ok := c.(map[string]interface{})
					if !ok {
						continue
					}
					if cm["type"] == "Admitted" && cm["status"] == "True" {
						return true, nil
					}
				}
			}
		}
		return false, nil
	})
}

func WaitForRouteNotAdmittedByIC(ctx context.Context, dc dynamic.Interface, namespace, routeName, icName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, routeName, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		ingress, found, _ := unstructured.NestedSlice(route.Object, "status", "ingress")
		if !found {
			return true, nil
		}
		for _, ing := range ingress {
			im, ok := ing.(map[string]interface{})
			if !ok {
				continue
			}
			if im["routerName"] != icName {
				continue
			}
			conds, _ := im["conditions"].([]interface{})
			for _, c := range conds {
				cm, ok := c.(map[string]interface{})
				if !ok || cm["type"] != "Admitted" {
					continue
				}
				if status, _ := cm["status"].(string); status != "" {
					return false, nil
				}
			}
		}
		return true, nil
	})
}

func LabelRoute(ctx context.Context, dc dynamic.Interface, namespace, name, key, value string) error {
	patch := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, key, value)
	return PatchResourceMerge(ctx, dc, RouteGVR, namespace, name, patch)
}

// --- Namespace helpers (dynamic client) ---

func CreateTestNamespace(ctx context.Context, kc kubernetes.Interface, name string) error {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
	_, err := kc.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	return err
}

func DeleteTestNamespace(ctx context.Context, kc kubernetes.Interface, name string) error {
	if err := kc.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete namespace %s: %w", name, err)
	}
	return nil
}

func LabelNamespace(ctx context.Context, kc kubernetes.Interface, name, key, value string) error {
	patch := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, key, value)
	_, err := kc.CoreV1().Namespaces().Patch(ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

// --- Workload helpers ---

// WebServerImage is the image backing the test web server.
//
// This must be an image that resolves on every lane the tests run on,
// including disconnected and IPv6-only metal.  An external registry does not
// qualify: quay.io is unreachable there, the pod never becomes ready, and the
// route assertions that follow never execute (OCPBUGS-132070).  The internal
// registry serves the payload's "tools" imagestream, so it is present wherever
// the cluster itself installed, and "image-registry.openshift-image-registry.svc"
// is on origin's known-image allow list.
//
// test/e2e/util_test.go (buildEchoPod) uses the same image for the same reason.
const WebServerImage = "image-registry.openshift-image-registry.svc:5000/openshift/tools:latest"

// defaultServiceAccountPullSecrets waits until the namespace's default service
// account references at least one usable image pull secret.
//
// A new namespace's default service account is created asynchronously, and the
// integrated-registry pull secret is attached to it a moment later. A pod
// created in that window is scheduled before the secret is available, so CRI-O
// attempts an anonymous pull, the registry returns 401, and the pod sits in
// ImagePullBackOff. The repeated BackOff events trip the
// legacy-test-framework-invariants-pathological monitor in upgrade jobs; that
// is the failure that led to the PR #1654 revert.
func defaultServiceAccountPullSecrets(ctx context.Context, kc kubernetes.Interface, namespace string, timeout time.Duration) ([]corev1.LocalObjectReference, error) {
	var refs []corev1.LocalObjectReference
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		sa, err := kc.CoreV1().ServiceAccounts(namespace).Get(ctx, "default", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		// OpenShift stores the generated registry credentials in a
		// "<namespace>-dockercfg-*" secret. Depending on the controller
		// version it is referenced from .secrets, .imagePullSecrets, or both,
		// and its type may be kubernetes.io/dockercfg or
		// kubernetes.io/dockerconfigjson. Accept any reference whose secret
		// actually carries credential data.
		valid := make([]corev1.LocalObjectReference, 0, len(sa.Secrets)+len(sa.ImagePullSecrets))
		seen := make(map[string]bool, len(sa.Secrets)+len(sa.ImagePullSecrets))
		check := func(name string) (bool, error) {
			if seen[name] {
				return false, nil
			}
			seen[name] = true
			secret, err := kc.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				// The service account controller can add the reference
				// before the secret is fully visible.
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if len(secret.Data[corev1.DockerConfigKey]) == 0 && len(secret.Data[corev1.DockerConfigJsonKey]) == 0 {
				return false, nil
			}
			valid = append(valid, corev1.LocalObjectReference{Name: name})
			return true, nil
		}
		for _, ref := range sa.Secrets {
			if _, err := check(ref.Name); err != nil {
				return false, err
			}
		}
		for _, ref := range sa.ImagePullSecrets {
			if _, err := check(ref.Name); err != nil {
				return false, err
			}
		}
		if len(valid) == 0 {
			return false, nil
		}
		refs = valid
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("namespace %s default service account did not receive usable registry credentials within %s: %w", namespace, timeout, err)
	}
	return refs, nil
}

func CreateWebServerPodAndService(ctx context.Context, kc kubernetes.Interface, namespace string) error {
	// Resolve the pull secret before creating the pod. Creating it first is
	// what produced the ImagePullBackOff event storm described above.
	pullSecrets, err := defaultServiceAccountPullSecrets(ctx, kc, namespace, DefaultTimeout)
	if err != nil {
		return err
	}

	labels := map[string]string{"name": "web-server-deploy", "app": "web-server"}

	allowEscalation := false
	runAsNonRoot := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-server-deploy",
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			// Set the resolved references explicitly as well as relying on
			// ServiceAccount admission, so the pod never starts a pull without
			// the integrated-registry credentials.
			ImagePullSecrets: pullSecrets,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &runAsNonRoot,
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name: "web-server",
				// socat answers every connection with a bare HTTP 200. The
				// tests only need the service to have a ready endpoint so the
				// router admits and backs the route; nothing inspects the body.
				Command: []string{"/bin/socat"},
				Args: []string{
					"TCP4-LISTEN:8080,reuseaddr,fork",
					`EXEC:'/bin/bash -c \"printf \\\"HTTP/1.0 200 OK\r\n\r\n\\\"; sed -e \\\"/^\r/q\\\"\"'`,
				},
				Image: WebServerImage,
				Ports: []corev1.ContainerPort{{ContainerPort: 8080, Name: "http"}},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &allowEscalation,
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{"ALL"},
					},
				},
			}},
		},
	}
	if _, err := kc.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return err
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "service-unsecure",
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{{
				Port:       8080,
				TargetPort: intstr.FromInt32(8080),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
	if _, err := kc.CoreV1().Services(namespace).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		return err
	}

	// Do not let a test continue while the backend pod is unavailable: a pod
	// stuck in ImagePullBackOff would otherwise generate repeated events for
	// the rest of the spec while the route assertions still passed.
	if err := waitForWebServerPodReady(ctx, kc, namespace, DefaultTimeout); err != nil {
		return fmt.Errorf("web server pod in namespace %s did not become ready: %w", namespace, err)
	}
	return nil
}

// waitForWebServerPodReady waits for the web server pod, but gives up after a
// short, persistent image pull failure instead of polling for the full
// timeout. Every retry emits BackOff and ImagePullBackOff events; failing
// quickly keeps a genuine image problem from tripping the pathological-events
// invariant while still allowing a transient registry blip to recover.
func waitForWebServerPodReady(ctx context.Context, kc kubernetes.Interface, namespace string, timeout time.Duration) error {
	var pullFailureSince time.Time
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		pods, err := kc.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "name=web-server-deploy"})
		if err != nil {
			return false, err
		}
		if len(pods.Items) == 0 {
			return false, nil
		}
		pod := pods.Items[0]
		if pod.Status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("pod %s failed: %s", pod.Name, pod.Status.Message)
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.State.Waiting == nil {
				continue
			}
			switch status.State.Waiting.Reason {
			case "ErrImagePull", "ImagePullBackOff":
				if pullFailureSince.IsZero() {
					pullFailureSince = time.Now()
				}
				if time.Since(pullFailureSince) >= 30*time.Second {
					return false, fmt.Errorf("pod %s image pull failed (%s): %s", pod.Name, status.State.Waiting.Reason, status.State.Waiting.Message)
				}
				return false, nil
			}
		}
		pullFailureSince = time.Time{}
		if pod.Status.Phase != corev1.PodRunning {
			return false, nil
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady {
				return condition.Status == corev1.ConditionTrue, nil
			}
		}
		return false, nil
	})
}

// --- Secret helpers ---

func CreateTLSSecret(ctx context.Context, kc kubernetes.Interface, namespace, name string, certPEM, keyPEM []byte) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}
	_, err := kc.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	return err
}

func DeleteSecret(ctx context.Context, kc kubernetes.Interface, namespace, name string) error {
	if err := kc.CoreV1().Secrets(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete secret %s/%s: %w", namespace, name, err)
	}
	return nil
}

func CreateConfigMap(ctx context.Context, kc kubernetes.Interface, namespace, name string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	_, err := kc.CoreV1().ConfigMaps(namespace).Create(ctx, cm, metav1.CreateOptions{})
	return err
}

func DeleteConfigMap(ctx context.Context, kc kubernetes.Interface, namespace, name string) error {
	if err := kc.CoreV1().ConfigMaps(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete configmap %s/%s: %w", namespace, name, err)
	}
	return nil
}

// --- Operator log helpers ---

func GetOperatorLogs(ctx context.Context, kc kubernetes.Interface, tailLines int64, sinceTime ...metav1.Time) (string, error) {
	const selector = "name=ingress-operator"
	pods, err := kc.CoreV1().Pods(OperatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		// An absent namespace, a denied request, and a throttled or dropped
		// connection are different problems with different fixes.  Reporting
		// them all as "no pod found" is what made the HyperShift failures in
		// OCPBUGS-132070 read as a missing operator rather than as the guest
		// cluster simply not hosting one.
		switch {
		case apierrors.IsNotFound(err):
			return "", fmt.Errorf("namespace %s not found while listing ingress-operator pods (expected on a HyperShift guest cluster, where the operator runs on the management cluster): %w", OperatorNamespace, err)
		case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
			return "", fmt.Errorf("not permitted to list pods in %s with selector %q: %w", OperatorNamespace, selector, err)
		default:
			return "", fmt.Errorf("failed to list pods in %s with selector %q: %w", OperatorNamespace, selector, err)
		}
	}
	podName := ""
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil {
			podName = pod.Name
			break
		}
	}
	if podName == "" {
		return "", fmt.Errorf("no active pod matched selector %q in namespace %s", selector, OperatorNamespace)
	}
	opts := &corev1.PodLogOptions{
		Container: "ingress-operator",
		TailLines: &tailLines,
	}
	if len(sinceTime) > 0 {
		opts.SinceTime = &sinceTime[0]
	}
	result := kc.CoreV1().Pods(OperatorNamespace).GetLogs(podName, opts)
	logBytes, err := result.Do(ctx).Raw()
	if err != nil {
		return "", err
	}
	return string(logBytes), nil
}

// --- ClusterOperator helpers ---

// clusterOperatorConditions renders the three conditions WaitForClusterOperatorNormal
// cares about, so a timeout says which one was still wrong instead of just "deadline
// exceeded".
func clusterOperatorConditions(co *unstructured.Unstructured) string {
	if co == nil {
		return "clusteroperator not observed"
	}
	conditions, found, _ := unstructured.NestedSlice(co.Object, "status", "conditions")
	if !found {
		return "no status.conditions reported"
	}
	avail, prog, deg := "Unknown", "Unknown", "Unknown"
	for _, c := range conditions {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		status, _ := cm["status"].(string)
		switch cm["type"] {
		case "Available":
			avail = status
		case "Progressing":
			prog = status
		case "Degraded":
			deg = status
		}
	}
	return fmt.Sprintf("Available=%s Progressing=%s Degraded=%s", avail, prog, deg)
}

func WaitForClusterOperatorNormal(ctx context.Context, dc dynamic.Interface, name string, timeout time.Duration) error {
	started := time.Now()
	var last *unstructured.Unstructured
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		co, err := dc.Resource(ClusterOperatorGVR).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			// A missing clusteroperator is unexpected but not what this wait is
			// for; keep the error for the timeout message without failing the
			// poll early on a single transient read error.
			if !apierrors.IsNotFound(err) {
				lastErr = err
			}
			return false, nil
		}
		last, lastErr = co, nil
		conditions, found, _ := unstructured.NestedSlice(co.Object, "status", "conditions")
		if !found {
			return false, nil
		}
		avail, prog, deg := false, false, false
		for _, c := range conditions {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			switch cm["type"] {
			case "Available":
				avail = cm["status"] == "True"
			case "Progressing":
				prog = cm["status"] == "True"
			case "Degraded":
				deg = cm["status"] == "True"
			}
		}
		return avail && !prog && !deg, nil
	})
	if err != nil {
		if lastErr != nil {
			return fmt.Errorf("clusteroperator/%s not Available/non-Progressing/non-Degraded after %s: %s: %w",
				name, time.Since(started).Round(time.Second), clusterOperatorConditions(last), lastErr)
		}
		return fmt.Errorf("clusteroperator/%s not Available/non-Progressing/non-Degraded after %s: %s",
			name, time.Since(started).Round(time.Second), clusterOperatorConditions(last))
	}
	return nil
}

// --- Unstructured field helpers ---

func NestedString(obj map[string]interface{}, fields ...string) string {
	val, _, _ := unstructured.NestedString(obj, fields...)
	return val
}

// --- JSON helpers ---

func ToJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// --- LB Security Groups helpers ---

const (
	awsLBSecurityGroupsAnnotation        = "service.beta.kubernetes.io/aws-load-balancer-security-groups"
	autoDeleteLoadBalancerAnnotation     = "ingress.operator.openshift.io/auto-delete-load-balancer"
	loadBalancerProgressingConditionType = "LoadBalancerProgressing"
)

func joinSecurityGroups(securityGroups []operatorv1.SecurityGroupID, sep string) string {
	var buffer bytes.Buffer
	first := true
	for _, sg := range securityGroups {
		if len(string(sg)) == 0 {
			continue
		}
		if !first {
			buffer.WriteString(sep)
		}
		first = false
		buffer.WriteString(string(sg))
	}
	return buffer.String()
}

func getStatusSecurityGroups(ic *operatorv1.IngressController) []operatorv1.SecurityGroupID {
	eps := ic.Status.EndpointPublishingStrategy
	if eps != nil && eps.LoadBalancer != nil && eps.LoadBalancer.ProviderParameters != nil &&
		eps.LoadBalancer.ProviderParameters.AWS != nil &&
		eps.LoadBalancer.ProviderParameters.AWS.NetworkLoadBalancerParameters != nil {
		return eps.LoadBalancer.ProviderParameters.AWS.NetworkLoadBalancerParameters.SecurityGroups
	}
	return nil
}

func getSpecSecurityGroups(ic *operatorv1.IngressController) []operatorv1.SecurityGroupID {
	eps := ic.Spec.EndpointPublishingStrategy
	if eps != nil && eps.LoadBalancer != nil && eps.LoadBalancer.ProviderParameters != nil &&
		eps.LoadBalancer.ProviderParameters.AWS != nil &&
		eps.LoadBalancer.ProviderParameters.AWS.NetworkLoadBalancerParameters != nil {
		return eps.LoadBalancer.ProviderParameters.AWS.NetworkLoadBalancerParameters.SecurityGroups
	}
	return nil
}

func (c *clients) waitForStatusMatchesSpec(ctx context.Context, name string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		ic := &operatorv1.IngressController{}
		if err := c.client.Get(ctx, crclient.ObjectKey{Namespace: OperatorNamespace, Name: name}, ic); err != nil {
			return false, nil
		}
		return securityGroupsEqual(getSpecSecurityGroups(ic), getStatusSecurityGroups(ic)), nil
	})
}

// waitForSecurityGroupsConverged polls until the IngressController has observed its
// current generation and its spec and status both report the expected security groups.
func (c *clients) waitForSecurityGroupsConverged(ctx context.Context, name string, expected []operatorv1.SecurityGroupID, timeout time.Duration) error {
	var latestGetErr error
	pollErr := wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		ic := &operatorv1.IngressController{}
		latestGetErr = c.client.Get(ctx, crclient.ObjectKey{Namespace: OperatorNamespace, Name: name}, ic)
		if latestGetErr != nil {
			return false, nil
		}
		return securityGroupsConverged(ic, expected), nil
	})
	if pollErr != nil && latestGetErr != nil {
		return fmt.Errorf("polling for ingresscontroller %s/%s security groups: %w (latest read error: %w)", OperatorNamespace, name, pollErr, latestGetErr)
	}
	return pollErr
}

// securityGroupsConverged reports whether the IngressController has observed its
// current generation and its spec and status both report the expected security groups.
func securityGroupsConverged(ic *operatorv1.IngressController, expected []operatorv1.SecurityGroupID) bool {
	return ic.Generation == ic.Status.ObservedGeneration &&
		securityGroupsEqual(expected, getSpecSecurityGroups(ic)) &&
		securityGroupsEqual(expected, getStatusSecurityGroups(ic))
}

func securityGroupsEqual(a, b []operatorv1.SecurityGroupID) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[operatorv1.SecurityGroupID]int, len(a))
	for _, sg := range a {
		counts[sg]++
	}
	for _, sg := range b {
		counts[sg]--
	}
	for _, c := range counts {
		if c != 0 {
			return false
		}
	}
	return true
}

func (c *clients) updateSecurityGroups(ctx context.Context, name string, securityGroups []operatorv1.SecurityGroupID, autoDelete bool, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		ic := &operatorv1.IngressController{}
		if err := c.client.Get(ctx, crclient.ObjectKey{Namespace: OperatorNamespace, Name: name}, ic); err != nil {
			return false, nil
		}
		eps := ic.Spec.EndpointPublishingStrategy
		if eps == nil || eps.LoadBalancer == nil || eps.LoadBalancer.ProviderParameters == nil || eps.LoadBalancer.ProviderParameters.AWS == nil {
			return false, fmt.Errorf("ingresscontroller %s is not configured with AWS load balancer provider parameters", name)
		}
		awsParams := eps.LoadBalancer.ProviderParameters.AWS
		if awsParams.NetworkLoadBalancerParameters == nil {
			awsParams.NetworkLoadBalancerParameters = &operatorv1.AWSNetworkLoadBalancerParameters{}
		}
		awsParams.NetworkLoadBalancerParameters.SecurityGroups = securityGroups
		if autoDelete {
			if ic.Annotations == nil {
				ic.Annotations = map[string]string{}
			}
			ic.Annotations[autoDeleteLoadBalancerAnnotation] = ""
		}
		if err := c.client.Update(ctx, ic); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	})
}

func (c *clients) setServiceSecurityGroupsAnnotation(ctx context.Context, icName, value string, timeout time.Duration) error {
	key := lbServiceName(icName)
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		svc := &corev1.Service{}
		if err := c.client.Get(ctx, key, svc); err != nil {
			return false, nil
		}
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		svc.Annotations[awsLBSecurityGroupsAnnotation] = value
		if err := c.client.Update(ctx, svc); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	})
}

// --- Router TLS helpers ---

// DeploymentEnv returns the value of an environment variable in the router
// container.
func DeploymentEnv(deployment *appsv1.Deployment, name string) (string, bool) {
	container, err := RouterContainer(deployment)
	if err != nil {
		return "", false
	}
	for _, env := range container.Env {
		if env.Name == name {
			return env.Value, true
		}
	}
	return "", false
}

// ClusterFIPSEnabled reads /proc/sys/crypto/fips_enabled from an active
// ingress-operator pod. This is independent of the router deployment values
// under test and matches the signal used by the operator's own FIPS detection.
func ClusterFIPSEnabled(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface) bool {
	var podName string
	waitErr := wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		pods, err := kc.CoreV1().Pods(OperatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: "name=ingress-operator"})
		if err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
				continue
			}
			for _, status := range pod.Status.ContainerStatuses {
				if status.Name == "ingress-operator" && status.Ready && status.State.Running != nil {
					podName = pod.Name
					return true, nil
				}
			}
		}
		return false, nil
	})
	o.Expect(waitErr).NotTo(o.HaveOccurred(), "no running ingress-operator container was found")
	stdout, _, err := ExecInPod(ctx, restCfg, kc, OperatorNamespace, podName, "ingress-operator",
		[]string{"cat", "/proc/sys/crypto/fips_enabled"})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read the cluster FIPS state from ingress-operator pod %s", podName)
	return strings.TrimSpace(stdout) == "1"
}

// tls13CipherSuites lists the cipher suites that belong in the router's
// ROUTER_CIPHERSUITES environment variable rather than ROUTER_CIPHERS. The list
// matches the one the ingress operator uses when it renders the router
// deployment.
var tls13CipherSuites = []string{
	"TLS_AES_128_GCM_SHA256",
	"TLS_AES_256_GCM_SHA384",
	"TLS_CHACHA20_POLY1305_SHA256",
	"TLS_AES_128_CCM_SHA256",
	"TLS_AES_128_CCM_8_SHA256",
}

// fipsApprovedTLS13CipherSuites is the subset of tls13CipherSuites that the
// router keeps in ROUTER_CIPHERSUITES on FIPS-enabled clusters.
var fipsApprovedTLS13CipherSuites = []string{
	"TLS_AES_128_GCM_SHA256",
	"TLS_AES_256_GCM_SHA384",
}

// Router curve lists. defaultRouterCurves applies when the requested TLS
// profile does not set curve preferences. On FIPS-enabled clusters the
// Curve25519-based groups are dropped and the NIST P-curve based ML-KEM
// hybrids are preferred, so fipsFallbackCurves and fipsPQHybridCurves mirror
// that filtering.
var (
	defaultRouterCurves = []string{"X25519MLKEM768", "X25519", "secp256r1", "secp384r1", "secp521r1"}
	fipsPQHybridCurves  = []string{"SecP256r1MLKEM768", "SecP384r1MLKEM1024"}
	fipsFallbackCurves  = []string{"SecP256r1MLKEM768", "SecP384r1MLKEM1024", "secp256r1", "secp384r1", "secp521r1"}
	nonFIPSCurves       = []string{"X25519", "X25519MLKEM768"}
)

// RequestedTLSProfile returns the TLS profile spec that the given
// IngressController asks for: its own spec.tlsSecurityProfile, else the cluster
// APIServer profile, else the Intermediate defaults. The operator infers
// status.tlsProfile from the router deployment, so assertions must be derived
// from this independently resolved profile; otherwise a cipher or curve dropped
// while rendering the deployment could still satisfy the check.
func RequestedTLSProfile(ctx context.Context, dc dynamic.Interface, name string) (configv1.TLSProfileSpec, error) {
	ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return configv1.TLSProfileSpec{}, fmt.Errorf("failed to get ingresscontroller %s: %w", name, err)
	}
	profile, err := tlsSecurityProfileAt(ic.Object, "spec", "tlsSecurityProfile")
	if err != nil {
		return configv1.TLSProfileSpec{}, fmt.Errorf("failed to read spec.tlsSecurityProfile of ingresscontroller %s: %w", name, err)
	}
	if profile != nil && profile.Type != "" {
		return tlsProfileSpecForSecurityProfile(profile), nil
	}

	// Without an IngressController profile the operator falls back to the
	// cluster APIServer profile, and to Intermediate if that is unset too.
	apiConfig, err := dc.Resource(APIServerConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return tlsProfileSpecForSecurityProfile(nil), nil
	}
	if err != nil {
		return configv1.TLSProfileSpec{}, fmt.Errorf("failed to get apiserver.config.openshift.io/cluster: %w", err)
	}
	profile, err = tlsSecurityProfileAt(apiConfig.Object, "spec", "tlsSecurityProfile")
	if err != nil {
		return configv1.TLSProfileSpec{}, fmt.Errorf("failed to read spec.tlsSecurityProfile of apiserver.config.openshift.io/cluster: %w", err)
	}
	return tlsProfileSpecForSecurityProfile(profile), nil
}

// tlsSecurityProfileAt decodes the TLS security profile embedded at the given
// path in obj. It returns nil when the path is absent.
func tlsSecurityProfileAt(obj map[string]interface{}, fields ...string) (*configv1.TLSSecurityProfile, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(obj, fields...)
	if err != nil {
		return nil, err
	}
	if !found || raw == nil {
		return nil, nil
	}
	profileMap, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("expected an object at %s, got %T", strings.Join(fields, "."), raw)
	}
	var profile configv1.TLSSecurityProfile
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(profileMap, &profile); err != nil {
		return nil, err
	}
	return &profile, nil
}

// tlsProfileSpecForSecurityProfile resolves a TLS security profile to its
// concrete spec the way the ingress operator does: Custom profiles contribute
// their inline spec, predefined profiles come from configv1.TLSProfiles, and an
// absent or unknown profile falls back to Intermediate.
func tlsProfileSpecForSecurityProfile(profile *configv1.TLSSecurityProfile) configv1.TLSProfileSpec {
	if profile != nil {
		if profile.Type == configv1.TLSProfileCustomType {
			if profile.Custom == nil {
				return configv1.TLSProfileSpec{}
			}
			return *profile.Custom.TLSProfileSpec.DeepCopy()
		}
		if spec, ok := configv1.TLSProfiles[profile.Type]; ok {
			return *spec.DeepCopy()
		}
	}
	return *configv1.TLSProfiles[configv1.TLSProfileIntermediateType].DeepCopy()
}

// ExpectedRouterCurves returns the colon-joined ROUTER_CURVES value for the
// given requested TLS profile on a cluster with the given FIPS state. Curve
// preferences set by the profile are honored; otherwise the router defaults
// apply. On FIPS-enabled clusters Curve25519-based groups are removed and the
// FIPS-approved ML-KEM hybrids are prepended.
func ExpectedRouterCurves(profile configv1.TLSProfileSpec, fips bool) string {
	curves := defaultRouterCurves
	if len(profile.Groups) > 0 {
		curves = make([]string, 0, len(profile.Groups))
		for _, group := range profile.Groups {
			curves = append(curves, string(group))
		}
	}
	if !fips {
		return strings.Join(curves, ":")
	}
	curves = withoutStrings(curves, nonFIPSCurves)
	if len(curves) == 0 {
		return strings.Join(fipsFallbackCurves, ":")
	}
	var missing []string
	for _, curve := range fipsPQHybridCurves {
		if !slices.Contains(curves, curve) {
			missing = append(missing, curve)
		}
	}
	return strings.Join(append(missing, curves...), ":")
}

// withoutStrings returns the elements of in that are not in exclude. The
// result never aliases in.
func withoutStrings(in, exclude []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !slices.Contains(exclude, s) {
			out = append(out, s)
		}
	}
	return out
}

// ExpectRouterTLSProfile verifies the router deployment environment generated
// for the requested TLS profile on a cluster with the given FIPS state. Profile
// cipher lists contain TLS 1.3 suites followed by TLS 1.2 and earlier ciphers,
// which the router splits into ROUTER_CIPHERSUITES and ROUTER_CIPHERS.
func ExpectRouterTLSProfile(deployment *appsv1.Deployment, profile configv1.TLSProfileSpec, fips bool) {
	version, err := TLSVersion(profile.MinTLSVersion)
	o.Expect(err).NotTo(o.HaveOccurred(), "unsupported TLS version %q", profile.MinTLSVersion)
	sslMinVersion, found := DeploymentEnv(deployment, "SSL_MIN_VERSION")
	o.Expect(found).To(o.BeTrue(), "router deployment does not set SSL_MIN_VERSION")
	o.Expect(sslMinVersion).To(o.Equal(version))

	suites := ExpectedCipherSuites(profile, fips)
	cipherSuites, found := DeploymentEnv(deployment, "ROUTER_CIPHERSUITES")
	if suites == "" {
		o.Expect(found).To(o.BeFalse(), "router deployment sets ROUTER_CIPHERSUITES for a profile without TLS 1.3 suites")
	} else {
		o.Expect(found).To(o.BeTrue(), "router deployment does not set ROUTER_CIPHERSUITES")
		o.Expect(cipherSuites).To(o.Equal(suites), "router deployment has unexpected ROUTER_CIPHERSUITES")
	}
	// The operator always renders ROUTER_CIPHERS, even when it is empty.
	routerCiphers, found := DeploymentEnv(deployment, "ROUTER_CIPHERS")
	o.Expect(found).To(o.BeTrue(), "router deployment does not set ROUTER_CIPHERS")
	o.Expect(routerCiphers).To(o.Equal(ExpectedCiphers(profile)), "router deployment has unexpected ROUTER_CIPHERS")

	curves := ExpectedRouterCurves(profile, fips)
	routerCurves, found := DeploymentEnv(deployment, "ROUTER_CURVES")
	o.Expect(found).To(o.BeTrue(), "router deployment does not set ROUTER_CURVES")
	o.Expect(routerCurves).To(o.Equal(curves), "router deployment has unexpected ROUTER_CURVES")
}

// ExpectRouterPodTLSProfile verifies the TLS environment of a running router
// pod against the requested profile and the cluster FIPS state. The router
// container carries the same values the operator renders into the deployment,
// so check the running pod after each rollout instead of trusting only the
// deployment spec.
func ExpectRouterPodTLSProfile(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName string, profile configv1.TLSProfileSpec, fips bool) {
	execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	version, err := TLSVersion(profile.MinTLSVersion)
	o.Expect(err).NotTo(o.HaveOccurred(), "unsupported TLS version %q", profile.MinTLSVersion)
	ExpectRouterPodEnv(execCtx, restCfg, kc, podName, "SSL_MIN_VERSION", version)

	suites := ExpectedCipherSuites(profile, fips)
	if suites == "" {
		ExpectRouterPodEnvAbsent(execCtx, restCfg, kc, podName, "ROUTER_CIPHERSUITES")
	} else {
		ExpectRouterPodEnv(execCtx, restCfg, kc, podName, "ROUTER_CIPHERSUITES", suites)
	}
	if ciphers := ExpectedCiphers(profile); ciphers != "" {
		ExpectRouterPodEnv(execCtx, restCfg, kc, podName, "ROUTER_CIPHERS", ciphers)
	} else {
		// The operator always renders ROUTER_CIPHERS, even when the profile
		// has no TLS 1.2 and earlier ciphers, so it must be present but empty.
		ExpectRouterPodEnv(execCtx, restCfg, kc, podName, "ROUTER_CIPHERS", "")
	}
	ExpectRouterPodEnv(execCtx, restCfg, kc, podName, "ROUTER_CURVES", ExpectedRouterCurves(profile, fips))
}

// ExpectICTLSProfile waits for status.tlsProfile of the given IngressController
// to report the profile the router deployment is expected to carry for the
// requested profile and FIPS state.
func ExpectICTLSProfile(ctx context.Context, dc dynamic.Interface, name string, requested configv1.TLSProfileSpec, fips bool) {
	expected := ExpectedEffectiveTLSProfile(requested, fips)
	var actual configv1.TLSProfileSpec
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			lastErr = err
			return false, nil
		}
		profile, found, err := unstructured.NestedMap(ic.Object, "status", "tlsProfile")
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
		actual = configv1.TLSProfileSpec{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(profile, &actual); err != nil {
			return false, err
		}
		return tlsProfilesEqual(actual, expected), nil
	})
	if lastErr != nil && err != nil {
		err = fmt.Errorf("%w (last read error: %v)", err, lastErr)
	}
	o.Expect(err).NotTo(o.HaveOccurred(),
		"status.tlsProfile of ingresscontroller %s did not reach the expected profile (ciphers %v, min TLS version %s); last observed ciphers %v, min TLS version %s",
		name, expected.Ciphers, expected.MinTLSVersion, actual.Ciphers, actual.MinTLSVersion)
}

// ExpectedEffectiveTLSProfile returns the profile the router deployment carries
// for the given requested profile: the minimum TLS version as rendered into
// SSL_MIN_VERSION, and the TLS 1.2 and earlier ciphers followed by the TLS 1.3
// suites. The operator reconstructs status.tlsProfile from these deployment
// values in this order. Curve lists are left out because the API server prunes
// status.tlsProfile.groups unless the TLSGroupPreferences feature gate is
// enabled; use ExpectedRouterCurves for deployment and HAProxy curve checks.
func ExpectedEffectiveTLSProfile(requested configv1.TLSProfileSpec, fips bool) configv1.TLSProfileSpec {
	effective := configv1.TLSProfileSpec{
		MinTLSVersion: effectiveTLSVersion(requested.MinTLSVersion),
	}
	if ciphers := ExpectedCiphers(requested); ciphers != "" {
		effective.Ciphers = append(effective.Ciphers, strings.Split(ciphers, ":")...)
	}
	if suites := ExpectedCipherSuites(requested, fips); suites != "" {
		effective.Ciphers = append(effective.Ciphers, strings.Split(suites, ":")...)
	}
	return effective
}

// effectiveTLSVersion returns the version the router reports after mapping the
// requested version to the one HAProxy supports.
func effectiveTLSVersion(version configv1.TLSProtocolVersion) configv1.TLSProtocolVersion {
	if version == configv1.VersionTLS10 {
		// HAProxy does not support TLS 1.0, so the router configures TLS 1.1.
		return configv1.VersionTLS11
	}
	return version
}

// tlsProfilesEqual reports whether two profiles describe the same TLS
// configuration. Cipher order is not significant because the TLS 1.2 and TLS
// 1.3 ciphers are stored in separate deployment variables.
func tlsProfilesEqual(a, b configv1.TLSProfileSpec) bool {
	return a.MinTLSVersion == b.MinTLSVersion &&
		slices.Equal(slices.Sorted(slices.Values(a.Ciphers)), slices.Sorted(slices.Values(b.Ciphers)))
}

// ExpectedCipherSuites returns the colon-joined TLS 1.3 suites for the given
// profile, excluding suites that are not FIPS-approved in FIPS mode.
func ExpectedCipherSuites(profile configv1.TLSProfileSpec, fips bool) string {
	suites := make([]string, 0, len(profile.Ciphers))
	for _, cipher := range profile.Ciphers {
		if !slices.Contains(tls13CipherSuites, cipher) {
			continue
		}
		if fips && !slices.Contains(fipsApprovedTLS13CipherSuites, cipher) {
			continue
		}
		suites = append(suites, cipher)
	}
	return strings.Join(suites, ":")
}

// ExpectedCiphers returns the colon-joined TLS 1.2 and earlier cipher names.
func ExpectedCiphers(profile configv1.TLSProfileSpec) string {
	ciphers := make([]string, 0, len(profile.Ciphers))
	for _, cipher := range profile.Ciphers {
		if !slices.Contains(tls13CipherSuites, cipher) {
			ciphers = append(ciphers, cipher)
		}
	}
	return strings.Join(ciphers, ":")
}

// TLSVersion maps an OpenShift TLS protocol version to HAProxy's spelling.
func TLSVersion(version configv1.TLSProtocolVersion) (string, error) {
	switch version {
	case configv1.VersionTLS10:
		// The router maps TLS 1.0 to TLS 1.1 because HAProxy does not support TLS 1.0.
		return "TLSv1.1", nil
	case configv1.VersionTLS11:
		return "TLSv1.1", nil
	case configv1.VersionTLS12:
		return "TLSv1.2", nil
	case configv1.VersionTLS13:
		return "TLSv1.3", nil
	default:
		return "", errors.New("unsupported TLS protocol version")
	}
}

// --- Cleanup and certificate helpers ---

// CleanupIC deletes an IngressController, reports a cleanup failure to w, and
// returns the deletion error.
func CleanupIC(ctx context.Context, dc dynamic.Interface, name string, w io.Writer) error {
	if err := DeleteIC(ctx, dc, name); err != nil {
		cleanupErr := fmt.Errorf("failed to clean up ingresscontroller %s: %w", name, err)
		_, _ = fmt.Fprintln(w, cleanupErr)
		return cleanupErr
	}
	return nil
}

func CleanupICWithTimeout(dc dynamic.Interface, name string, w io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), LongTimeout)
	defer cancel()
	return CleanupIC(ctx, dc, name, w)
}

// CleanupTestNamespace deletes a namespace, waits for it to disappear, and
// returns any cleanup error. Waiting matters because a namespace can remain
// in Terminating state after the API accepts the delete request.
func CleanupTestNamespace(ctx context.Context, kc kubernetes.Interface, name string, w io.Writer) error {
	if err := DeleteTestNamespace(ctx, kc, name); err != nil {
		cleanupErr := fmt.Errorf("failed to clean up namespace %s: %w", name, err)
		_, _ = fmt.Fprintln(w, cleanupErr)
		return cleanupErr
	}
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := kc.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		return false, nil
	})
	if err != nil {
		cleanupErr := WithLastError(err, lastErr)
		_, _ = fmt.Fprintf(w, "failed to wait for namespace %s to be removed: %v\n", name, cleanupErr)
		return cleanupErr
	}
	return nil
}

// CleanupSecret deletes a secret and reports a cleanup failure to w.
func CleanupSecret(ctx context.Context, kc kubernetes.Interface, namespace, name string, w io.Writer) {
	if err := DeleteSecret(ctx, kc, namespace, name); err != nil {
		_, _ = fmt.Fprintf(w, "failed to clean up secret %s/%s: %v\n", namespace, name, err)
	}
}

// CleanupConfigMap deletes a configmap and reports a cleanup failure to w.
func CleanupConfigMap(ctx context.Context, kc kubernetes.Interface, namespace, name string, w io.Writer) {
	if err := DeleteConfigMap(ctx, kc, namespace, name); err != nil {
		_, _ = fmt.Fprintf(w, "failed to clean up configmap %s/%s: %v\n", namespace, name, err)
	}
}

// MakeTestCAAndCertificate creates a short-lived test CA and a leaf
// certificate signed by it. The returned PEM slices are the CA certificate,
// the leaf certificate, and the leaf private key.
func MakeTestCAAndCertificate(commonName string, hosts ...string) ([]byte, []byte, []byte, error) {
	caPEM, _, certPEM, keyPEM, err := MakeTestCAAndCertificateWithKey(commonName, hosts...)
	return caPEM, certPEM, keyPEM, err
}

// MakeTestCAAndCertificateWithKey creates a short-lived test CA and a leaf
// certificate signed by it. Unlike MakeTestCAAndCertificate, it also returns
// the CA private key so callers can construct a valid TLS secret whose
// certificate is the CA.
func MakeTestCAAndCertificateWithKey(commonName string, hosts ...string) ([]byte, []byte, []byte, []byte, error) {
	caKey, err := rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "qe-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(cryptorand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	leafKey, err := rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              hosts,
	}
	leafDER, err := x509.CreateCertificate(cryptorand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(caKey)})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(leafKey)})
	return caPEM, caKeyPEM, certPEM, keyPEM, nil
}

// ComponentRouteEntry returns the spec.componentRoutes entry for the given
// route name and namespace, or nil when there is none.
func ComponentRouteEntry(componentRoutes []interface{}, namespace, name string) interface{} {
	for _, entry := range componentRoutes {
		route, ok := entry.(map[string]interface{})
		if ok && route["name"] == name && route["namespace"] == namespace {
			return entry
		}
	}
	return nil
}

// WithComponentRoute returns componentRoutes with testEntry in place of any
// entry for the same route name and namespace.
func WithComponentRoute(componentRoutes []interface{}, namespace, name string, testEntry interface{}) []interface{} {
	updated := make([]interface{}, 0, len(componentRoutes)+1)
	for _, entry := range componentRoutes {
		route, ok := entry.(map[string]interface{})
		if ok && route["name"] == name && route["namespace"] == namespace {
			continue
		}
		updated = append(updated, entry)
	}
	return append(updated, testEntry)
}

// componentRouteMatchesTestEntry reports whether entry still matches the
// componentRoutes entry a test added. Fields the API server defaults to an
// empty value are ignored; any other field added or changed by another writer
// makes the entry no longer match.
func componentRouteMatchesTestEntry(entry, testEntry interface{}) bool {
	entryMap, ok := entry.(map[string]interface{})
	if !ok {
		return false
	}
	testMap, ok := testEntry.(map[string]interface{})
	if !ok {
		return false
	}
	for key, want := range testMap {
		if !reflect.DeepEqual(entryMap[key], want) {
			return false
		}
	}
	for key, got := range entryMap {
		if _, ok := testMap[key]; ok {
			continue
		}
		if !isEmptyComponentRouteValue(got) {
			return false
		}
	}
	return true
}

// isEmptyComponentRouteValue reports whether value is a zero value that the
// API server can add to a componentRoutes entry.
func isEmptyComponentRouteValue(value interface{}) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case map[string]interface{}:
		for _, nested := range v {
			if !isEmptyComponentRouteValue(nested) {
				return false
			}
		}
		return true
	case []interface{}:
		return len(v) == 0
	default:
		return false
	}
}

// WithoutComponentRoute restores componentRoutes after a test has replaced or
// added the entry for the given route name and namespace. If the current entry
// still uses the hostname the test wrote, the original hostname and fields are
// restored while independent edits to the entry are preserved. If another
// writer replaced the hostname, the current entry is left untouched. An
// unchanged entry the test added to an empty baseline is removed. If the test
// added the entry and another writer has since modified it, cleanup fails
// instead of discarding that writer's change or leaving the test hostname.
func WithoutComponentRoute(componentRoutes []interface{}, namespace, name string, testEntry, original interface{}) ([]interface{}, error) {
	restored := make([]interface{}, 0, len(componentRoutes))
	testMap, testOK := testEntry.(map[string]interface{})
	originalMap, originalOK := original.(map[string]interface{})
	for _, entry := range componentRoutes {
		route, ok := entry.(map[string]interface{})
		if !ok || route["name"] != name || route["namespace"] != namespace {
			restored = append(restored, entry)
			continue
		}
		if testOK && route["hostname"] == testMap["hostname"] {
			if originalOK {
				merged := make(map[string]interface{}, len(route)+len(originalMap))
				for key, value := range route {
					merged[key] = value
				}
				for key, value := range originalMap {
					if _, isTest := testMap[key]; isTest {
						merged[key] = value
						continue
					}
					if _, exists := merged[key]; !exists {
						merged[key] = value
					}
				}
				restored = append(restored, merged)
				continue
			}
			if componentRouteMatchesTestEntry(entry, testEntry) {
				continue
			}
			return nil, fmt.Errorf("cannot restore test component route %s/%s without discarding another writer's changes because no original entry exists", namespace, name)
		}
		restored = append(restored, entry)
	}
	return restored, nil
}

func stringValues(values []string) []interface{} {
	converted := make([]interface{}, 0, len(values))
	for _, value := range values {
		converted = append(converted, value)
	}
	return converted
}

// --- Cloud load balancer helpers ---

func SkipUnlessPlatform(ctx context.Context, dc dynamic.Interface, platform string) {
	actual, err := GetClusterPlatform(ctx, dc)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster platform")
	if actual != platform {
		g.Skip(fmt.Sprintf("test skipped on platform %q", actual))
	}
}

func WaitForDefaultEndpointPublishingStrategy(ctx context.Context, dc dynamic.Interface) (string, error) {
	var strategyType string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, "default", metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		strategyType = NestedString(ic.Object, "status", "endpointPublishingStrategy", "type")
		return strategyType != "", nil
	})
	return strategyType, err
}

func DefaultICHasExplicitEndpointPublishingStrategy(ctx context.Context, dc dynamic.Interface) (bool, error) {
	ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, "default", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to get default ingresscontroller: %w", err)
	}
	strategyType, found, err := unstructured.NestedString(ic.Object, "spec", "endpointPublishingStrategy", "type")
	if err != nil {
		return false, fmt.Errorf("failed to read default ingresscontroller endpointPublishingStrategy: %w", err)
	}
	return found && strategyType != "", nil
}

func GetICGeneration(ctx context.Context, dc dynamic.Interface, name string) (int64, error) {
	ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("failed to get ingresscontroller %s: %w", name, err)
	}
	return ic.GetGeneration(), nil
}

func WaitForICObservedGeneration(ctx context.Context, dc dynamic.Interface, name string, generation int64, timeout time.Duration) error {
	started := time.Now()
	var observedGeneration int64
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		observedGeneration, _, err = unstructured.NestedInt64(ic.Object, "status", "observedGeneration")
		if err != nil {
			return false, fmt.Errorf("failed to decode status.observedGeneration for ingresscontroller %s: %w", name, err)
		}
		return observedGeneration >= generation, nil
	})
	if err != nil {
		return fmt.Errorf("ingresscontroller %s did not observe generation %d after %s; last observed generation was %d: %w", name, generation, time.Since(started).Round(time.Second), observedGeneration, err)
	}
	return nil
}

func WaitForICConditions(ctx context.Context, dc dynamic.Interface, name string, want map[string]string, timeout time.Duration) error {
	started := time.Now()
	var last map[string]string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		conditions, _, err := unstructured.NestedSlice(ic.Object, "status", "conditions")
		if err != nil {
			return false, fmt.Errorf("failed to decode status.conditions for ingresscontroller %s: %w", name, err)
		}
		last = map[string]string{}
		for _, condition := range conditions {
			conditionMap, ok := condition.(map[string]interface{})
			if !ok {
				continue
			}
			last[fmt.Sprint(conditionMap["type"])] = fmt.Sprint(conditionMap["status"])
		}
		for conditionType, status := range want {
			if last[conditionType] != status {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("ingresscontroller %s did not reach conditions %v after %s; last conditions were %v: %w", name, want, time.Since(started).Round(time.Second), last, err)
	}
	return nil
}

func WaitForICProgressingMessage(ctx context.Context, dc dynamic.Interface, name string) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		ic, err := dc.Resource(IngressControllerGVR).Namespace(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		conditions, _, err := unstructured.NestedSlice(ic.Object, "status", "conditions")
		if err != nil {
			return false, fmt.Errorf("failed to decode status.conditions for ingresscontroller %s: %w", name, err)
		}
		for _, condition := range conditions {
			conditionMap, ok := condition.(map[string]interface{})
			if !ok || fmt.Sprint(conditionMap["type"]) != "Progressing" {
				continue
			}
			return fmt.Sprint(conditionMap["status"]) == "True" &&
				strings.Contains(fmt.Sprint(conditionMap["message"]), "To effectuate this change, you must delete the service"), nil
		}
		return false, nil
	})
}

func WaitForLBProvisioned(ctx context.Context, kc kubernetes.Interface, icName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		_, err := getLBIngress(ctx, kc, icName)
		return err == nil, nil
	})
}

func getLBIngress(ctx context.Context, kc kubernetes.Interface, icName string) (string, error) {
	service, err := kc.CoreV1().Services(IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	for _, ingress := range service.Status.LoadBalancer.Ingress {
		if ingress.Hostname != "" {
			return ingress.Hostname, nil
		}
		if ingress.IP != "" {
			return ingress.IP, nil
		}
	}
	return "", fmt.Errorf("load balancer service %s/router-%s has no ingress hostname or IP", IngressNamespace, icName)
}

func isAWSLoadBalancerHostname(hostname string) bool {
	return strings.Contains(hostname, ".elb.") &&
		(strings.HasSuffix(hostname, ".amazonaws.com") || strings.HasSuffix(hostname, ".amazonaws.com.cn"))
}

func GetLBHostname(ctx context.Context, kc kubernetes.Interface, icName string) (string, error) {
	var hostname string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		value, err := getLBIngress(ctx, kc, icName)
		if err != nil {
			return false, nil
		}
		hostname = value
		return isAWSLoadBalancerHostname(value), nil
	})
	return hostname, err
}

func WaitForLBAnnotation(ctx context.Context, kc kubernetes.Interface, icName, key string, wantExist bool, wantValue string, timeout time.Duration) error {
	started := time.Now()
	var last string
	var found bool
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		service, err := kc.CoreV1().Services(IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		last, found = service.Annotations[key]
		if !wantExist {
			return !found, nil
		}
		return found && last == wantValue, nil
	})
	if err != nil {
		state := fmt.Sprintf("value %q (present=%t)", last, found)
		return fmt.Errorf("load balancer service annotation %s did not converge after %s; last %s", key, time.Since(started).Round(time.Second), state)
	}
	return nil
}

func DeleteLBService(ctx context.Context, kc kubernetes.Interface, icName string) error {
	service, err := kc.CoreV1().Services(IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get load balancer service: %w", err)
	}
	oldUID := service.UID
	if err := kc.CoreV1().Services(IngressNamespace).Delete(ctx, service.Name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("failed to delete load balancer service: %w", err)
	}
	return wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		recreated, err := kc.CoreV1().Services(IngressNamespace).Get(ctx, service.Name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return recreated.UID != oldUID, nil
	})
}

func CleanupICAndWaitForLBService(ctx context.Context, dc dynamic.Interface, kc kubernetes.Interface, name string, w io.Writer) error {
	var cleanupErrors []error
	if err := DeleteIC(ctx, dc, name); err != nil {
		cleanupErr := fmt.Errorf("failed to clean up ingresscontroller %s: %w", name, err)
		_, _ = fmt.Fprintln(w, cleanupErr)
		cleanupErrors = append(cleanupErrors, cleanupErr)
	}
	if err := wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := kc.CoreV1().Services(IngressNamespace).Get(ctx, "router-"+name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		cleanupErr := fmt.Errorf("failed to wait for load balancer service router-%s to be removed: %w", name, err)
		_, _ = fmt.Fprintln(w, cleanupErr)
		cleanupErrors = append(cleanupErrors, cleanupErr)
	}
	return errors.Join(cleanupErrors...)
}

func serviceEventMessages(ctx context.Context, kc kubernetes.Interface, icName string) (string, error) {
	service, err := kc.CoreV1().Services(IngressNamespace).Get(ctx, "router-"+icName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get load balancer service for events: %w", err)
	}
	selector := fields.Set{
		"involvedObject.name": service.Name,
		"involvedObject.uid":  string(service.UID),
	}.AsSelector().String()
	events, err := kc.CoreV1().Events(IngressNamespace).List(ctx, metav1.ListOptions{
		FieldSelector: selector,
	})
	if err != nil {
		return "", err
	}
	messages := make([]string, 0, len(events.Items))
	for _, event := range events.Items {
		if event.InvolvedObject.Kind == "Service" {
			messages = append(messages, event.Message)
		}
	}
	return strings.Join(messages, "\n"), nil
}

func WaitForServiceEvent(ctx context.Context, kc kubernetes.Interface, icName, substring string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		messages, err := serviceEventMessages(ctx, kc, icName)
		if err != nil {
			return false, nil
		}
		return strings.Contains(messages, substring), nil
	})
}

func WaitForServiceEventPattern(ctx context.Context, kc kubernetes.Interface, icName string, pattern *regexp.Regexp, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		messages, err := serviceEventMessages(ctx, kc, icName)
		if err != nil {
			return false, nil
		}
		return pattern.MatchString(messages), nil
	})
}

func AzureMaximumSourceRanges(count int) []string {
	cidrs := make([]string, 0, count)
	for secondOctet := 1; secondOctet <= 32 && len(cidrs) < count; secondOctet++ {
		for lastOctet := 2; lastOctet <= 254 && len(cidrs) < count; lastOctet += 2 {
			cidrs = append(cidrs, fmt.Sprintf("1.1.%d.%d/32", secondOctet, lastOctet))
		}
	}
	return cidrs
}

func PublicSubnetNames(ctx context.Context, dc dynamic.Interface) ([]string, error) {
	machineSets, err := dc.Resource(MachineSetGVR).Namespace("openshift-machine-api").List(ctx, metav1.ListOptions{})
	if err == nil && len(machineSets.Items) > 0 {
		return publicSubnetNamesFromMAPI(machineSets)
	}

	capiGVR := schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "machinesets"}
	capiMachineSets, err := dc.Resource(capiGVR).Namespace("openshift-cluster-api").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list MachineSets: %w", err)
	}
	if len(capiMachineSets.Items) == 0 {
		return nil, fmt.Errorf("no MachineSets found")
	}

	infra, err := dc.Resource(InfrastructureGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get infrastructure config: %w", err)
	}
	infrastructureName := NestedString(infra.Object, "status", "infrastructureName")
	if infrastructureName == "" {
		return nil, fmt.Errorf("infrastructure name not found")
	}

	names := make([]string, 0, len(capiMachineSets.Items))
	seen := map[string]bool{}
	for _, machineSet := range capiMachineSets.Items {
		availabilityZone, found, err := unstructured.NestedString(machineSet.Object, "spec", "template", "spec", "failureDomain")
		if err != nil || !found || availabilityZone == "" {
			return nil, fmt.Errorf("machineset %q has no failureDomain", machineSet.GetName())
		}
		name := infrastructureName + "-subnet-public-" + availabilityZone
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, nil
}

func publicSubnetNamesFromMAPI(machineSets *unstructured.UnstructuredList) ([]string, error) {
	names := make([]string, 0, len(machineSets.Items))
	seen := map[string]bool{}
	for _, machineSet := range machineSets.Items {
		subnets, err := machineSetSubnets(machineSet)
		if err != nil {
			return nil, err
		}
		for _, subnet := range subnets {
			if !strings.Contains(subnet, "subnet-private") || !privateSubnetPattern.MatchString(subnet) {
				continue
			}
			publicSubnet := strings.Replace(subnet, "subnet-private", "subnet-public", 1)
			if !seen[publicSubnet] {
				seen[publicSubnet] = true
				names = append(names, publicSubnet)
			}
		}
	}
	return names, nil
}

func machineSetSubnets(machineSet unstructured.Unstructured) ([]string, error) {
	subnet, found, err := unstructured.NestedString(machineSet.Object, "spec", "template", "spec", "providerSpec", "value", "subnet", "id")
	if err != nil {
		return nil, fmt.Errorf("failed to decode subnet.id for machineset %s: %w", machineSet.GetName(), err)
	}
	if found && subnet != "" {
		return []string{subnet}, nil
	}

	// Supported MAPI schemas use either a list of filter strings or a list of
	// objects with a values field. Decode the generic list first so an object
	// element is not rejected before the object form can be handled.
	filters, found, err := unstructured.NestedSlice(machineSet.Object, "spec", "template", "spec", "providerSpec", "value", "subnet", "filters")
	if err != nil {
		return nil, fmt.Errorf("failed to decode subnet.filters for machineset %s: %w", machineSet.GetName(), err)
	}
	if !found {
		return nil, nil
	}
	values := make([]string, 0, len(filters))
	for i, filter := range filters {
		switch value := filter.(type) {
		case string:
			values = append(values, value)
		case map[string]interface{}:
			filterValues, _, err := unstructured.NestedStringSlice(value, "values")
			if err != nil {
				return nil, fmt.Errorf("failed to decode subnet filter values for machineset %s: %w", machineSet.GetName(), err)
			}
			values = append(values, filterValues...)
		default:
			return nil, fmt.Errorf("unsupported subnet filter type %T at index %d for machineset %s", filter, i, machineSet.GetName())
		}
	}
	return values, nil
}

// ElasticIPCapacity returns the number of Elastic IPs already allocated in the
// account's current region and the account's VPC Elastic IP limit.
func ElasticIPCapacity(ctx context.Context, client *ec2.Client) (used, limit int, err error) {
	attributes, err := client.DescribeAccountAttributes(ctx, &ec2.DescribeAccountAttributesInput{
		AttributeNames: []ec2types.AccountAttributeName{"vpc-max-elastic-ips"},
	})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to describe Elastic IP account quota: %w", err)
	}
	for _, attribute := range attributes.AccountAttributes {
		if aws.ToString(attribute.AttributeName) != "vpc-max-elastic-ips" || len(attribute.AttributeValues) == 0 {
			continue
		}
		limit, err = strconv.Atoi(aws.ToString(attribute.AttributeValues[0].AttributeValue))
		if err != nil {
			return 0, 0, fmt.Errorf("failed to parse Elastic IP quota %q: %w", aws.ToString(attribute.AttributeValues[0].AttributeValue), err)
		}
		break
	}
	if limit == 0 {
		return 0, 0, errors.New("EC2 did not return vpc-max-elastic-ips")
	}

	addresses, err := client.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to describe existing Elastic IPs: %w", err)
	}
	return elasticIPQuotaUsage(addresses.Addresses), limit, nil
}

// isBYOIPAddress reports whether address was allocated from an address pool
// owned by the account rather than Amazon's pool. DescribeAddresses reports
// Amazon-owned Elastic IPs with the public IPv4 pool "amazon"; BYOIP Elastic
// IPs carry their BYOIP pool ID, and customer-owned (Outpost) Elastic IPs carry
// CustomerOwnedIpv4Pool. AWS does not count BYOIP or customer-owned
// allocations against the Elastic IP quota.
func isBYOIPAddress(address ec2types.Address) bool {
	if aws.ToString(address.CustomerOwnedIpv4Pool) != "" {
		return true
	}
	pool := aws.ToString(address.PublicIpv4Pool)
	return pool != "" && pool != "amazon"
}

// elasticIPQuotaUsage returns the number of addresses that count against the
// account's VPC Elastic IP quota.
func elasticIPQuotaUsage(addresses []ec2types.Address) int {
	used := 0
	for _, address := range addresses {
		if isBYOIPAddress(address) {
			continue
		}
		used++
	}
	return used
}

// HasElasticIPCapacity reports whether needed additional Elastic IPs fit
// within the account quota and returns a message suitable for a skip reason.
func HasElasticIPCapacity(ctx context.Context, client *ec2.Client, needed int) (bool, string, error) {
	used, limit, err := ElasticIPCapacity(ctx, client)
	if err != nil {
		return false, "", err
	}
	message := fmt.Sprintf("Skipping because the AWS account has %d of %d Elastic IPs allocated and this test needs %d more", used, limit, needed)
	return used+needed <= limit, message, nil
}

// IsElasticIPQuotaExceeded reports whether err is EC2's AddressLimitExceeded
// error. The capacity pre-check cannot reserve addresses, so an allocation can
// still fail with this error when another caller consumes the quota first.
func IsElasticIPQuotaExceeded(err error) bool {
	return isAWSErrorCode(err, "AddressLimitExceeded")
}

func WaitForElasticIPsAssociated(ctx context.Context, client *ec2.Client, allocationIDs []string, timeout time.Duration) error {
	var lastState string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		output, err := client.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: allocationIDs})
		if err != nil {
			return false, nil
		}
		addresses := make(map[string]ec2types.Address, len(output.Addresses))
		for _, address := range output.Addresses {
			addresses[aws.ToString(address.AllocationId)] = address
		}
		unassociated := make([]string, 0)
		for _, allocationID := range allocationIDs {
			address, found := addresses[allocationID]
			if !found || aws.ToString(address.AssociationId) == "" || aws.ToString(address.NetworkInterfaceId) == "" || aws.ToString(address.PublicIp) == "" {
				unassociated = append(unassociated, allocationID)
			}
		}
		lastState = fmt.Sprintf("unassociated allocation IDs: %v", unassociated)
		return len(unassociated) == 0, nil
	})
	if err != nil {
		return fmt.Errorf("Elastic IPs were not associated within %s: %s: %w", timeout, lastState, err)
	}
	return nil
}

func AllocateElasticIPs(ctx context.Context, client *ec2.Client, count int) ([]string, error) {
	allocationIDs := make([]string, 0, count)
	for i := 0; i < count; i++ {
		result, err := client.AllocateAddress(ctx, &ec2.AllocateAddressInput{
			Domain: ec2types.DomainTypeVpc,
		})
		if err != nil {
			allocationErr := fmt.Errorf("failed to allocate Elastic IP %d of %d: %w", i+1, count, err)
			rollbackErr := ReleaseElasticIPs(ctx, client, allocationIDs, io.Discard)
			if rollbackErr != nil {
				return allocationIDs, errors.Join(allocationErr, fmt.Errorf("failed to release partially allocated Elastic IPs: %w", rollbackErr))
			}
			return nil, allocationErr
		}
		allocationIDs = append(allocationIDs, aws.ToString(result.AllocationId))
	}
	return allocationIDs, nil
}

func ReleaseElasticIPs(ctx context.Context, client *ec2.Client, allocationIDs []string, w io.Writer) error {
	if len(allocationIDs) == 0 {
		return nil
	}
	pending := append([]string(nil), allocationIDs...)
	releaseErrors := make(map[string]error, len(pending))
	for {
		remaining := make([]string, 0, len(pending))
		for _, allocationID := range pending {
			_, err := client.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(allocationID)})
			switch {
			case err == nil || isAWSErrorCode(err, "InvalidAllocationID.NotFound"):
				delete(releaseErrors, allocationID)
			default:
				releaseErrors[allocationID] = err
				remaining = append(remaining, allocationID)
			}
		}
		pending = remaining
		if len(pending) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			cleanupErrors := []error{fmt.Errorf("cleanup deadline expired while releasing Elastic IPs: %w", ctx.Err())}
			for _, allocationID := range pending {
				releaseErr := fmt.Errorf("failed to release Elastic IP %s: %w", allocationID, releaseErrors[allocationID])
				cleanupErrors = append(cleanupErrors, releaseErr)
				_, _ = fmt.Fprintln(w, releaseErr)
			}
			return errors.Join(cleanupErrors...)
		case <-time.After(10 * time.Second):
		}
	}
}

func QuoteJoin(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, fmt.Sprintf("%q", value))
	}
	return strings.Join(quoted, ",")
}

// --- Ingress-to-Route helpers ---

// RunDestinationCACertificateCase verifies that an Ingress annotation can
// select a destination CA secret of either Opaque or kubernetes.io/tls type.
func RunDestinationCACertificateCase(
	ctx context.Context,
	kubeClient kubernetes.Interface,
	dynamicClient dynamic.Interface,
	restConfig *rest.Config,
	baseDomain, testNS, ingressName string,
	secretType corev1.SecretType,
) {
	icName := "destination-ca-" + ingressName

	g.By("2. Create a test namespace, CA, backend certificate, and TLS backend")
	o.Expect(CreateTestNamespace(ctx, kubeClient, testNS)).To(o.Succeed(), "failed to create namespace %s", testNS)
	defer func(name string) {
		o.Expect(CleanupTestNamespace(ctx, kubeClient, name, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up namespace %s", name)
	}(testNS)

	caPEM, caKeyPEM, certPEM, keyPEM, err := MakeTestCAAndCertificateWithKey(
		"service-secure", "service-secure", "service-secure."+testNS+".svc")
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to create the destination CA and backend certificate")
	o.Expect(CreateTLSSecret(ctx, kubeClient, testNS, "backend-cert", certPEM, keyPEM)).To(o.Succeed(), "failed to create backend TLS secret in namespace %s", testNS)
	o.Expect(CreateTLSServerAndService(ctx, kubeClient, testNS, "backend-cert")).To(o.Succeed(), "failed to create TLS backend in namespace %s", testNS)

	g.By("3. Create the destination CA secret")
	destinationSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "service-secret", Namespace: testNS},
		Type:       secretType,
		Data:       map[string][]byte{"tls.crt": caPEM},
	}
	if secretType == corev1.SecretTypeTLS {
		destinationSecret.Data["tls.key"] = caKeyPEM
	}
	_, err = kubeClient.CoreV1().Secrets(testNS).Create(ctx, destinationSecret, metav1.CreateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to create destination CA secret in namespace %s", testNS)

	g.By("4. Create a custom ingresscontroller")
	icDomain := icName + "." + baseDomain
	defer func() {
		o.Expect(CleanupIC(ctx, dynamicClient, icName, g.GinkgoWriter)).To(o.Succeed(), "failed to clean up ingresscontroller %s", icName)
	}()
	o.Expect(CreateIC(ctx, dynamicClient, icName, icDomain, WithNodePort())).To(o.Succeed(), "failed to create ingresscontroller %s", icName)
	o.Expect(WaitForICAvailable(ctx, dynamicClient, icName, LongTimeout)).To(o.Succeed(), "ingresscontroller %s did not become available", icName)
	o.Expect(WaitForDeployGeneration(ctx, kubeClient, icName, 1, DefaultTimeout)).To(o.Succeed(), "ingresscontroller %s did not reach deployment generation 1", icName)
	routerPod, err := GetRouterPodName(ctx, kubeClient, icName)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router pod for ingresscontroller %s", icName)

	g.By("5. Create a reencrypt Ingress that references the destination CA secret")
	host := "service-secure-" + testNS + "." + icDomain
	ingress := NewDestinationCAIngress(testNS, ingressName, host, "service-secure", 8443)
	ingress, err = kubeClient.NetworkingV1().Ingresses(testNS).Create(ctx, ingress, metav1.CreateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to create ingress %s/%s", testNS, ingressName)
	route := WaitForIngressRoute(ctx, dynamicClient, testNS, ingress, DefaultTimeout)

	g.By("6. Verify the generated route carries the destination CA annotation and expected host")
	annotations, _, err := unstructured.NestedStringMap(route.Object, "metadata", "annotations")
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read annotations from route %s/%s", testNS, route.GetName())
	o.Expect(annotations).To(o.HaveKeyWithValue("route.openshift.io/destination-ca-certificate-secret", "service-secret"))
	routeHost, _, err := unstructured.NestedString(route.Object, "spec", "host")
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to read host from route %s/%s", testNS, route.GetName())
	o.Expect(routeHost).To(o.Equal(host))
	o.Expect(WaitForRouteIngressStatus(ctx, dynamicClient, testNS, route.GetName(), icName, host)).To(o.Succeed(), "ingresscontroller %s did not report the expected host", icName)

	g.By("7. Verify the custom router loads the route backend")
	backend := "backend be_secure:" + testNS + ":" + route.GetName()
	o.Expect(EventuallyRouterConfigContains(ctx, restConfig, kubeClient, routerPod, backend, LongTimeout)).To(o.Succeed(), "router configuration does not contain backend %s", backend)

	g.By("8. Verify the route is reachable through the custom router")
	curlPod := CreateCurlPod(ctx, kubeClient, testNS, ingressName+"-curl")
	o.Expect(WaitForPodReady(ctx, kubeClient, testNS, "name="+curlPod.Name, DefaultTimeout)).To(o.Succeed(), "curl pod %s/%s did not become ready", testNS, curlPod.Name)
	routerAddress := RouterPodAddress(ctx, kubeClient, routerPod)
	var status string
	var lastErr error
	err = wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		current, err := CurlRouteStatus(ctx, restConfig, kubeClient, testNS, curlPod.Name, host, routerAddress)
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		status = current
		return status == "200", nil
	})
	o.Expect(WithLastError(err, lastErr)).To(o.Succeed(), "route %s did not become reachable through ingresscontroller %s; last HTTP status: %s", host, icName, status)
}

// NewDestinationCAIngress builds a reencrypt Ingress whose generated Route
// uses the service-secret destination CA secret.
func NewDestinationCAIngress(namespace, name, host, service string, port int32) *networkingv1.Ingress {
	ingress := NewIngress(namespace, name, host, service, port, "", "", "openshift-default")
	// The QE fixture and the documented destination-CA Ingress examples leave
	// ingressClassName unset. Keep that behavior exactly; explicitly selecting
	// openshift-default is not required for Ingress-to-Route conversion and
	// diverges from the case being migrated.
	ingress.Spec.IngressClassName = nil
	ingress.Annotations["route.openshift.io/destination-ca-certificate-secret"] = "service-secret"
	ingress.Annotations["route.openshift.io/termination"] = "reencrypt"
	return ingress
}

// CreateTLSServerAndService creates an openssl TLS backend and a service named
// service-secure. The backend certificate is supplied by secretName.
func CreateTLSServerAndService(ctx context.Context, kc kubernetes.Interface, namespace, secretName string) error {
	pullSecrets, err := defaultServiceAccountPullSecrets(ctx, kc, namespace, DefaultTimeout)
	if err != nil {
		return err
	}
	labels := map[string]string{"name": "tls-web-server"}
	allowEscalation := false
	runAsNonRoot := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "tls-web-server", Namespace: namespace, Labels: labels},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &runAsNonRoot,
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name:  "tls-web-server",
				Image: WebServerImage,
				Command: []string{
					"openssl", "s_server", "-accept", "8443",
					"-cert", "/certs/tls.crt", "-key", "/certs/tls.key", "-www",
				},
				Ports: []corev1.ContainerPort{{ContainerPort: 8443, Name: "https"}},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "backend-cert",
					MountPath: "/certs",
					ReadOnly:  true,
				}},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &allowEscalation,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			Volumes: []corev1.Volume{{
				Name: "backend-cert",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: secretName},
				},
			}},
		},
	}
	pod.Spec.ImagePullSecrets = pullSecrets
	if _, err := kc.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return err
	}

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "service-secure", Namespace: namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{{
				Name:       "https",
				Port:       8443,
				TargetPort: intstr.FromInt32(8443),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
	if _, err := kc.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil {
		return err
	}
	return WaitForPodReady(ctx, kc, namespace, "name=tls-web-server", DefaultTimeout)
}

// CreateCurlPod creates a long-lived tools pod used to execute curl commands.
func CreateCurlPod(ctx context.Context, kc kubernetes.Interface, namespace, name string) *corev1.Pod {
	pullSecrets, err := defaultServiceAccountPullSecrets(ctx, kc, namespace, DefaultTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get registry pull secrets for namespace %s", namespace)
	allowEscalation := false
	runAsNonRoot := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"name": name},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &runAsNonRoot,
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name:    "curl",
				Image:   WebServerImage,
				Command: []string{"sleep", "600"},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &allowEscalation,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
	pod.Spec.ImagePullSecrets = pullSecrets
	_, err = kc.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to create curl pod %s/%s", namespace, name)
	return pod
}

// RouterPodAddress returns the primary IP address of a router pod.
func RouterPodAddress(ctx context.Context, kc kubernetes.Interface, podName string) string {
	pod, err := kc.CoreV1().Pods(IngressNamespace).Get(ctx, podName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get router pod %s/%s", IngressNamespace, podName)
	o.Expect(pod.Status.PodIP).NotTo(o.BeEmpty(), "router pod %s has no IP address", podName)
	return pod.Status.PodIP
}

// CurlRouteStatus curls a route through a router pod address and returns the
// HTTP status emitted by curl.
func CurlRouteStatus(ctx context.Context, restConfig *rest.Config, kc kubernetes.Interface, namespace, podName, host, routerAddress string) (string, error) {
	command := []string{
		"curl", "-sk", "-o", "/dev/null", "-w", "%{http_code}",
		"--resolve", CurlResolve(host, 443, routerAddress), "https://" + host,
	}
	stdout, _, err := ExecInPod(ctx, restConfig, kc, namespace, podName, "curl", command)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(stdout), nil
}

// CurlResolve formats a curl --resolve value and brackets IPv6 addresses.
func CurlResolve(host string, port int, address string) string {
	if strings.Contains(address, ":") {
		address = "[" + address + "]"
	}
	return fmt.Sprintf("%s:%d:%s", host, port, address)
}

// CreateIngress creates an Ingress in the default IngressClass.
func CreateIngress(ctx context.Context, kc kubernetes.Interface, namespace, name, host, service string, port int32, termination, tlsSecret string) (*networkingv1.Ingress, error) {
	return CreateIngressWithClass(ctx, kc, namespace, name, host, service, port, termination, tlsSecret, "openshift-default")
}

// CreateIngressWithClass creates an Ingress in the given IngressClass.
func CreateIngressWithClass(ctx context.Context, kc kubernetes.Interface, namespace, name, host, service string, port int32, termination, tlsSecret, className string) (*networkingv1.Ingress, error) {
	return kc.NetworkingV1().Ingresses(namespace).Create(ctx, NewIngress(namespace, name, host, service, port, termination, tlsSecret, className), metav1.CreateOptions{})
}

// NewIngress builds an Ingress with a single rule and optional TLS
// termination.
func NewIngress(namespace, name, host, service string, port int32, termination, tlsSecret, className string) *networkingv1.Ingress {
	path := "/"
	pathType := networkingv1.PathTypePrefix
	if termination == "passthrough" {
		// Passthrough routes cannot have a path. ImplementationSpecific allows
		// an empty Ingress path, which converts to a pathless Route.
		path = ""
		pathType = networkingv1.PathTypeImplementationSpecific
	}

	annotations := map[string]string{}
	if termination != "" {
		annotations["route.openshift.io/termination"] = termination
	}
	var tls []networkingv1.IngressTLS
	if tlsSecret != "" {
		tls = []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: tlsSecret}}
	}

	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &className,
			TLS:              tls,
			Rules: []networkingv1.IngressRule{{
				Host: host,
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     path,
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: service,
									Port: networkingv1.ServiceBackendPort{Number: port},
								},
							},
						}},
					},
				},
			}},
		},
	}
}

func PatchIngress(ctx context.Context, kc kubernetes.Interface, namespace, name string, patch []byte) error {
	_, err := kc.NetworkingV1().Ingresses(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func CreateRouteWithSpec(ctx context.Context, dc dynamic.Interface, namespace, name string, labels map[string]string, spec map[string]interface{}) (*unstructured.Unstructured, error) {
	metadata := map[string]interface{}{"name": name}
	if len(labels) > 0 {
		labelMap := make(map[string]interface{}, len(labels))
		for key, value := range labels {
			labelMap[key] = value
		}
		metadata["labels"] = labelMap
	}
	route := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   metadata,
		"spec":       spec,
	}}
	return dc.Resource(RouteGVR).Namespace(namespace).Create(ctx, route, metav1.CreateOptions{})
}

func RouteOwnedByIngress(ctx context.Context, dc dynamic.Interface, namespace string, ingress *networkingv1.Ingress) (bool, error) {
	routes, err := dc.Resource(RouteGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for i := range routes.Items {
		for _, owner := range routes.Items[i].GetOwnerReferences() {
			if owner.Kind == "Ingress" && owner.Name == ingress.Name && owner.UID == ingress.UID {
				return true, nil
			}
		}
	}
	return false, nil
}

func WaitForIngressRoute(ctx context.Context, dc dynamic.Interface, namespace string, ingress *networkingv1.Ingress, timeout time.Duration) *unstructured.Unstructured {
	var result *unstructured.Unstructured
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		routes, err := dc.Resource(RouteGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		for i := range routes.Items {
			for _, owner := range routes.Items[i].GetOwnerReferences() {
				if owner.Kind == "Ingress" && owner.Name == ingress.Name && owner.UID == ingress.UID {
					result = &routes.Items[i]
					return true, nil
				}
			}
		}
		return false, nil
	})
	o.Expect(WithLastError(err, lastErr)).NotTo(o.HaveOccurred(), "route owned by Ingress %s/%s was not created", namespace, ingress.Name)
	return result
}

// WaitForIngressRouteRecreated waits for a route owned by ingress whose UID is
// not oldUID. The ingress-to-route controller appends a generated suffix to
// route names, so a replacement route can have a different name than the one
// that was deleted.
func WaitForIngressRouteRecreated(ctx context.Context, dc dynamic.Interface, namespace string, ingress *networkingv1.Ingress, oldUID types.UID) *unstructured.Unstructured {
	var result *unstructured.Unstructured
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, LongTimeout, true, func(ctx context.Context) (bool, error) {
		routes, err := dc.Resource(RouteGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		for i := range routes.Items {
			if routes.Items[i].GetUID() == oldUID {
				continue
			}
			for _, owner := range routes.Items[i].GetOwnerReferences() {
				if owner.Kind == "Ingress" && owner.Name == ingress.Name && owner.UID == ingress.UID {
					result = &routes.Items[i]
					return true, nil
				}
			}
		}
		return false, nil
	})
	o.Expect(WithLastError(err, lastErr)).NotTo(o.HaveOccurred(), "route owned by Ingress %s/%s was not recreated", namespace, ingress.Name)
	return result
}

// IsNonRetryableRequestError reports whether a polling callback should stop
// instead of retrying. Authorization failures will not resolve with time.
func IsNonRetryableRequestError(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err)
}

// WithLastError adds the last retryable error observed while polling to a
// timeout, so the failure reports why the wait never succeeded instead of only
// the timeout.
func WithLastError(err, lastErr error) error {
	if err == nil || lastErr == nil || !wait.Interrupted(err) {
		return err
	}
	return fmt.Errorf("%w (last observed error: %v)", err, lastErr)
}

func WaitForIngressAddress(ctx context.Context, kc kubernetes.Interface, namespace, name, want string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		ingress, err := kc.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		for _, address := range ingress.Status.LoadBalancer.Ingress {
			if address.Hostname == want {
				return true, nil
			}
		}
		return false, nil
	})
	return WithLastError(err, lastErr)
}

// WaitForRouteHost waits until the route exists and its spec.host equals
// wantHost.
func WaitForRouteHost(ctx context.Context, dc dynamic.Interface, namespace, name, wantHost string, timeout time.Duration) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		host, _, err := unstructured.NestedString(route.Object, "spec", "host")
		if err != nil {
			return false, err
		}
		return host == wantHost, nil
	})
	return WithLastError(err, lastErr)
}

func WaitForRouteIngressStatus(ctx context.Context, dc dynamic.Interface, namespace, name, routerName, wantHost string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, LongTimeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		statuses, _, err := unstructured.NestedSlice(route.Object, "status", "ingress")
		if err != nil {
			return false, err
		}
		for _, status := range statuses {
			entry, _ := status.(map[string]interface{})
			if entry["routerName"] != routerName {
				continue
			}
			if host, _ := entry["host"].(string); host == wantHost {
				return true, nil
			}
		}
		return false, nil
	})
	return WithLastError(err, lastErr)
}

func WaitForRouteStatusContains(ctx context.Context, dc dynamic.Interface, namespace, name, want string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, LongTimeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		statuses, _, err := unstructured.NestedSlice(route.Object, "status", "ingress")
		if err != nil {
			return false, err
		}
		return strings.Contains(fmt.Sprint(statuses), want), nil
	})
	return WithLastError(err, lastErr)
}

func WaitForRouteLabel(ctx context.Context, dc dynamic.Interface, namespace, name, key, value string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		return route.GetLabels()[key] == value, nil
	})
	return WithLastError(err, lastErr)
}

func WaitForRouteLabelAbsent(ctx context.Context, dc dynamic.Interface, namespace, name, key string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		_, found := route.GetLabels()[key]
		return !found, nil
	})
	return WithLastError(err, lastErr)
}

func WaitForRouteAnnotation(ctx context.Context, dc dynamic.Interface, namespace, name, key, value string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		return route.GetAnnotations()[key] == value, nil
	})
	return WithLastError(err, lastErr)
}

// WaitForComponentRouteReconciled waits until the route matches the current
// componentRoutes entry for componentName. Re-reading the entry on every poll
// keeps the expectation current when another writer changes it. When the entry
// is gone, the route must disappear or stop using testHost.
func WaitForComponentRouteReconciled(ctx context.Context, dc dynamic.Interface, namespace, componentName, routeName, testHost string, timeout time.Duration) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		config, err := dc.Resource(IngressConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		componentRoutes, _, err := unstructured.NestedSlice(config.Object, "spec", "componentRoutes")
		if err != nil {
			return false, err
		}
		expectedHost := ""
		if entry, ok := ComponentRouteEntry(componentRoutes, namespace, componentName).(map[string]interface{}); ok {
			expectedHost, _ = entry["hostname"].(string)
		}

		route, err := dc.Resource(RouteGVR).Namespace(namespace).Get(ctx, routeName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return expectedHost == "", nil
		}
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		host, _, err := unstructured.NestedString(route.Object, "spec", "host")
		if err != nil {
			return false, err
		}
		if expectedHost != "" {
			return host == expectedHost, nil
		}
		return host != testHost, nil
	})
	return WithLastError(err, lastErr)
}

// UpdateIngressConfig retries a read-modify-write of ingress.config/cluster on
// resource-version conflicts. The API server rejects an update that races the
// ingress operator, which reconciles the same object.
func UpdateIngressConfig(ctx context.Context, dc dynamic.Interface, mutate func(*unstructured.Unstructured) error) error {
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		ingress, err := dc.Resource(IngressConfigGVR).Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if err := mutate(ingress); err != nil {
			return err
		}
		if _, err := dc.Resource(IngressConfigGVR).Update(ctx, ingress, metav1.UpdateOptions{}); err != nil {
			if !apierrors.IsConflict(err) {
				return err
			}
			lastErr = err
			if attempt == 9 {
				break
			}
			timer := time.NewTimer(time.Duration(attempt+1) * time.Second)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				if lastErr != nil {
					return lastErr
				}
				return ctx.Err()
			}
			continue
		}
		return nil
	}
	return lastErr
}

func EventuallyRouterConfigContains(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, want string, timeout time.Duration) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		output, err := ExecInRouterPod(ctx, restCfg, kc, podName, "cat haproxy.config")
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		return strings.Contains(output, want), nil
	})
	return WithLastError(err, lastErr)
}

// EventuallyRouterConfigAbsent waits until the router pod's configuration no
// longer contains want.
func EventuallyRouterConfigAbsent(ctx context.Context, restCfg *rest.Config, kc kubernetes.Interface, podName, want string, timeout time.Duration) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		output, err := ExecInRouterPod(ctx, restCfg, kc, podName, "cat haproxy.config")
		if err != nil {
			if IsNonRetryableRequestError(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		return !strings.Contains(output, want), nil
	})
	return WithLastError(err, lastErr)
}

func MakeTestCertificate(hosts ...string) ([]byte, []byte, error) {
	key, err := rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "qe-router-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              hosts,
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return cert, privateKey, nil
}

// Gateway API helpers shared by the Gateway API QE cases in test/qe.

const GatewayAPIControllerName = "openshift.io/gateway-controller/v1"

var (
	GatewayClassGVR = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gatewayclasses"}
	GatewayGVR      = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gateways"}
	HTTPRouteGVR    = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}
)

// SkipOnUnsupportedGatewayPlatform skips the Gateway API QE cases outside
// their cloud-platform coverage. Private and HyperShift clusters are not excluded.
func SkipOnUnsupportedGatewayPlatform(ctx context.Context, dc dynamic.Interface) {
	platform, err := GetClusterPlatform(ctx, dc)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the cluster platform")
	switch platform {
	case "aws", "azure", "gcp", "ibmcloud", "powervs":
	default:
		g.Skip(fmt.Sprintf("Gateway API cases require a cloud platform, got %q", platform))
	}
}

// GetInfrastructureTopology returns status.infrastructureTopology from
// infrastructure/cluster.
func GetInfrastructureTopology(ctx context.Context, dc dynamic.Interface) (string, error) {
	infra, err := dc.Resource(InfrastructureGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	topology, _, _ := unstructured.NestedString(infra.Object, "status", "infrastructureTopology")
	return topology, nil
}

// NewGatewayClassObject builds a GatewayClass for the OpenShift controller.
func NewGatewayClassObject(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "GatewayClass",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"controllerName": GatewayAPIControllerName},
	}}
}

// CreateGatewayClass creates a GatewayClass and reports whether this call
// created it. Callers must only delete classes they created: an existing class
// may belong to another run.
func CreateGatewayClass(ctx context.Context, dc dynamic.Interface, name string) (bool, error) {
	_, err := dc.Resource(GatewayClassGVR).Create(ctx, NewGatewayClassObject(name), metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DeleteGatewayClass deletes a GatewayClass, ignoring NotFound.
func DeleteGatewayClass(ctx context.Context, dc dynamic.Interface, name string) {
	err := dc.Resource(GatewayClassGVR).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		g.GinkgoWriter.Printf("failed to delete GatewayClass %s: %v\n", name, err)
	}
}

// newGatewayObject builds a Gateway with an HTTP listener whose allowedRoutes
// selector matches namespaces labeled app=gwapi. When paramsConfigMap is
// non-empty, it sets spec.infrastructure.parametersRef to that ConfigMap so the
// Gateway provisioner overlays the referenced per-Gateway configuration onto the
// generated resources.
func newGatewayObject(name, namespace, className, hostname, paramsConfigMap string) *unstructured.Unstructured {
	spec := map[string]any{
		"gatewayClassName": className,
		"listeners": []any{map[string]any{
			"name":     "demo",
			"hostname": hostname,
			"port":     int64(80),
			"protocol": "HTTP",
			"allowedRoutes": map[string]any{
				"namespaces": map[string]any{
					"from":     "Selector",
					"selector": map[string]any{"matchLabels": map[string]any{"app": "gwapi"}},
				},
			},
		}},
	}
	if paramsConfigMap != "" {
		spec["infrastructure"] = map[string]any{
			"parametersRef": map[string]any{
				// Core ConfigMap in the Gateway's own namespace; the Gateway
				// provisioner (Istio) requires group "" and kind "ConfigMap".
				"group": "",
				"kind":  "ConfigMap",
				"name":  paramsConfigMap,
			},
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "Gateway",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec":       spec,
	}}
}

// CreateGateway creates a Gateway with an HTTP listener whose allowedRoutes
// selector matches namespaces labeled app=gwapi.
func CreateGateway(ctx context.Context, dc dynamic.Interface, name, namespace, className, hostname string) error {
	_, err := CreateGatewayWithClient(ctx, dc, name, namespace, className, hostname)
	return err
}

// CreateGatewayWithClient creates a Gateway with the given client, so callers
// can exercise RBAC with an impersonated client.
func CreateGatewayWithClient(ctx context.Context, dc dynamic.Interface, name, namespace, className, hostname string) (*unstructured.Unstructured, error) {
	return dc.Resource(GatewayGVR).Namespace(namespace).Create(ctx, newGatewayObject(name, namespace, className, hostname, ""), metav1.CreateOptions{})
}

// CreateGatewayWithParametersRef creates a Gateway whose
// spec.infrastructure.parametersRef points at the named ConfigMap in the
// Gateway's namespace. The ConfigMap must already exist, or the Gateway
// provisioner rejects the Gateway; create it first (see
// CreateGatewayManagementWorkloadParams).
func CreateGatewayWithParametersRef(ctx context.Context, dc dynamic.Interface, name, namespace, className, hostname, paramsConfigMap string) error {
	_, err := dc.Resource(GatewayGVR).Namespace(namespace).Create(ctx, newGatewayObject(name, namespace, className, hostname, paramsConfigMap), metav1.CreateOptions{})
	return err
}

// gatewayManagementWorkloadDeploymentOverlay is the per-Gateway "deployment"
// overlay that pins the generated Gateway Deployment's pod template as an
// OpenShift management workload. The Gateway provisioner strategically merges
// this onto the generated Deployment before it is created, so the pod template
// carries the annotation from initial creation. The ConfigMap must contain only
// supported overlay keys, so this sets the "deployment" key alone.
const gatewayManagementWorkloadDeploymentOverlay = `spec:
  template:
    metadata:
      annotations:
        target.workload.openshift.io/management: '{"effect": "PreferredDuringScheduling"}'
`

// CreateGatewayManagementWorkloadParams creates a ConfigMap in namespace that a
// Gateway can reference through spec.infrastructure.parametersRef to have its
// generated Deployment's pod template annotated as an OpenShift management
// workload. This keeps the generated Deployment compliant with the platform
// workload-partitioning requirement without changing any operator defaults.
func CreateGatewayManagementWorkloadParams(ctx context.Context, kc kubernetes.Interface, namespace, name string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string]string{
			"deployment": gatewayManagementWorkloadDeploymentOverlay,
		},
	}
	if _, err := kc.CoreV1().ConfigMaps(namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("failed to create gateway parameters ConfigMap %s/%s: %w", namespace, name, err)
	}
	return nil
}

// DeleteGateway deletes a Gateway, ignoring NotFound.
func DeleteGateway(ctx context.Context, dc dynamic.Interface, namespace, name string) {
	err := dc.Resource(GatewayGVR).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		g.GinkgoWriter.Printf("failed to delete Gateway %s/%s: %v\n", namespace, name, err)
	}
}

// CreateHTTPRoute creates an HTTPRoute attached to parentName in
// parentNamespace.
func CreateHTTPRoute(ctx context.Context, dc dynamic.Interface, namespace, name, parentName, parentNamespace, hostname, backend string, port int64) error {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "HTTPRoute",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": parentName, "namespace": parentNamespace}},
			"hostnames":  []any{hostname},
			"rules": []any{map[string]any{
				"backendRefs": []any{map[string]any{"name": backend, "port": port}},
			}},
		},
	}}
	_, err := dc.Resource(HTTPRouteGVR).Namespace(namespace).Create(ctx, obj, metav1.CreateOptions{})
	return err
}

// DeleteHTTPRoute deletes an HTTPRoute, ignoring NotFound.
func DeleteHTTPRoute(ctx context.Context, dc dynamic.Interface, namespace, name string) {
	err := dc.Resource(HTTPRouteGVR).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		g.GinkgoWriter.Printf("failed to delete HTTPRoute %s/%s: %v\n", namespace, name, err)
	}
}

// WaitForGatewayClassCondition waits until the GatewayClass condition of type
// condType has the status specified by want (for example, Accepted=True).
func WaitForGatewayClassCondition(ctx context.Context, dc dynamic.Interface, name, condType, want string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		obj, err := dc.Resource(GatewayClassGVR).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		return HasConditionStatus(obj, condType, want)
	})
}

// WaitForGatewayCondition waits until the Gateway condition of type condType
// has the status specified by want (for example, Programmed=True).
func WaitForGatewayCondition(ctx context.Context, dc dynamic.Interface, namespace, name, condType, want string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		obj, err := dc.Resource(GatewayGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		return HasConditionStatus(obj, condType, want)
	})
}

// HasConditionStatus reports whether the object has condType with the given status.
func HasConditionStatus(obj *unstructured.Unstructured, condType, want string) (bool, error) {
	var resource struct {
		Status struct {
			Conditions []metav1.Condition `json:"conditions"`
		} `json:"status"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &resource); err != nil {
		return false, fmt.Errorf("failed to decode conditions for %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	return meta.IsStatusConditionPresentAndEqual(resource.Status.Conditions, condType, metav1.ConditionStatus(want)), nil
}

// WaitForHTTPRouteParentCondition waits for an HTTPRoute parent condition with
// the given status and, when wantReason is non-empty, the given reason.
func WaitForHTTPRouteParentCondition(ctx context.Context, dc dynamic.Interface, namespace, name, condType, wantStatus, wantReason string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		obj, err := dc.Resource(HTTPRouteGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to get HTTPRoute %s/%s while waiting for %s=%s: %w", namespace, name, condType, wantStatus, err)
		}
		parents, _, err := unstructured.NestedSlice(obj.Object, "status", "parents")
		if err != nil {
			return false, err
		}
		for _, parent := range parents {
			entry, ok := parent.(map[string]any)
			if !ok {
				return false, fmt.Errorf("HTTPRoute parent %v has type %T, want map[string]any", parent, parent)
			}
			conditions, ok := entry["conditions"].([]any)
			if !ok {
				return false, fmt.Errorf("HTTPRoute parent conditions have type %T, want []any", entry["conditions"])
			}
			for _, condition := range conditions {
				c, ok := condition.(map[string]any)
				if !ok {
					return false, fmt.Errorf("HTTPRoute condition %v has type %T, want map[string]any", condition, condition)
				}
				if c["type"] != condType || c["status"] != wantStatus {
					continue
				}
				if wantReason == "" || c["reason"] == wantReason {
					return true, nil
				}
			}
		}
		return false, nil
	})
}

// CreateNamespaceAdminServiceAccount creates a ServiceAccount and binds the
// admin ClusterRole in the namespace, modeling a privileged namespace user
// without cluster-administrator permissions.
func CreateNamespaceAdminServiceAccount(ctx context.Context, kc kubernetes.Interface, namespace, name string) {
	_, err := kc.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}, metav1.CreateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to create ServiceAccount %s/%s", namespace, name)
	_, err = kc.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-admin", Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "admin"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: namespace}},
	}, metav1.CreateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to bind admin to ServiceAccount %s/%s", namespace, name)
}

// NewImpersonatingDynamicClient returns a dynamic client that impersonates user.
func NewImpersonatingDynamicClient(base *rest.Config, user string) dynamic.Interface {
	cfg := rest.CopyConfig(base)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	client, err := dynamic.NewForConfig(cfg)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to create impersonating client")
	return client
}

// FindPrometheusPod returns the name of a running, ready cluster Prometheus pod
// in openshift-monitoring, or an error if none is available. Terminating pods and
// other Prometheus instances are not suitable for querying cluster metrics.
func FindPrometheusPod(ctx context.Context, kc kubernetes.Interface) (string, error) {
	pods, err := kc.CoreV1().Pods("openshift-monitoring").List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=prometheus,prometheus=k8s",
	})
	if err != nil {
		return "", fmt.Errorf("failed to list cluster Prometheus pods: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				return pod.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no running, ready cluster Prometheus pod found in openshift-monitoring")
}

// ExpectGatewayHPA asserts that the Gateway HPA has the expected sizing and
// targets its own Available Deployment.
func ExpectGatewayHPA(ctx context.Context, kc kubernetes.Interface, namespace, name string, minReplicas int32) {
	o.Expect(wait.PollUntilContextTimeout(ctx, 5*time.Second, LongTimeout, true, func(ctx context.Context) (bool, error) {
		hpa, err := kc.AutoscalingV2().HorizontalPodAutoscalers(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if hpa.Spec.MinReplicas == nil || *hpa.Spec.MinReplicas != minReplicas {
			return false, nil
		}
		if hpa.Spec.MaxReplicas != 10 || hpa.Spec.ScaleTargetRef.Name != name {
			return false, nil
		}
		// Only an apps/v1 Deployment is a valid target here; a StatefulSet
		// target must not pass because a same-named Deployment is available.
		if hpa.Spec.ScaleTargetRef.APIVersion != "apps/v1" || hpa.Spec.ScaleTargetRef.Kind != "Deployment" {
			return false, nil
		}
		deploy, err := kc.AppsV1().Deployments(namespace).Get(ctx, hpa.Spec.ScaleTargetRef.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		for _, condition := range deploy.Status.Conditions {
			if condition.Type == "Available" && condition.Status == "True" {
				return true, nil
			}
		}
		return false, nil
	})).To(o.Succeed(), "HPA %s/%s did not converge", namespace, name)
}

// ExpectGatewayDeploymentManagementWorkload verifies that the Deployment the
// Gateway provisioner generates for a Gateway (named "<gateway>-<class>" in the
// operand namespace) carries the OpenShift management workload annotation on its
// pod template. This confirms the per-Gateway parametersRef overlay propagated
// to the generated Deployment, keeping it compliant with platform workload
// partitioning.
func ExpectGatewayDeploymentManagementWorkload(ctx context.Context, kc kubernetes.Interface, namespace, gatewayName, className string) {
	const (
		annotationKey   = "target.workload.openshift.io/management"
		annotationValue = `{"effect": "PreferredDuringScheduling"}`
	)
	deploymentName := gatewayName + "-" + className
	o.Expect(wait.PollUntilContextTimeout(ctx, 5*time.Second, LongTimeout, true, func(ctx context.Context) (bool, error) {
		deploy, err := kc.AppsV1().Deployments(namespace).Get(ctx, deploymentName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		return deploy.Spec.Template.Annotations[annotationKey] == annotationValue, nil
	})).To(o.Succeed(), "Deployment %s/%s pod template is missing annotation %s=%s", namespace, deploymentName, annotationKey, annotationValue)
}

// PrometheusSampleHasValue reports whether a Prometheus query response has a
// sample whose labels include every entry in labels and whose value equals
// wantValue. It lets callers assert a label and a value on the same sample
// instead of accepting them from unrelated series.
func PrometheusSampleHasValue(body string, labels map[string]string, wantValue string) bool {
	var response struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil || response.Status != "success" {
		return false
	}
	for _, sample := range response.Data.Result {
		matches := true
		for key, wantLabel := range labels {
			if sample.Metric[key] != wantLabel {
				matches = false
				break
			}
		}
		if !matches || len(sample.Value) < 2 {
			continue
		}
		if fmt.Sprint(sample.Value[1]) == wantValue {
			return true
		}
	}
	return false
}

// CountProgrammedOpenShiftGateways counts Gateways across all namespaces whose
// Programmed condition is True and whose GatewayClass is Accepted=True and uses
// the OpenShift controller. These are the filters used by the recording rule
// openshift:gateway_api_usage:count for gateway_class_type="openshift".
func CountProgrammedOpenShiftGateways(ctx context.Context, dc dynamic.Interface) (int, error) {
	// The shipped GatewayClass CRD does not declare spec.controllerName in
	// selectableFields, so the API server cannot filter this list by controller.
	classes, err := dc.Resource(GatewayClassGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("failed to list GatewayClasses: %w", err)
	}
	openShiftClasses := map[string]struct{}{}
	for i := range classes.Items {
		class := &classes.Items[i]
		controller, _, err := unstructured.NestedString(class.Object, "spec", "controllerName")
		if err != nil {
			return 0, err
		}
		if controller != GatewayAPIControllerName {
			continue
		}
		accepted, err := HasConditionStatus(class, "Accepted", "True")
		if err != nil {
			return 0, err
		}
		if accepted {
			openShiftClasses[class.GetName()] = struct{}{}
		}
	}
	if len(openShiftClasses) == 0 {
		return 0, nil
	}

	gateways, err := dc.Resource(GatewayGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("failed to list Gateways: %w", err)
	}
	count := 0
	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		className, _, err := unstructured.NestedString(gateway.Object, "spec", "gatewayClassName")
		if err != nil {
			return 0, err
		}
		if _, ok := openShiftClasses[className]; !ok {
			continue
		}
		programmed, err := HasConditionStatus(gateway, "Programmed", "True")
		if err != nil {
			return 0, err
		}
		if programmed {
			count++
		}
	}
	return count, nil
}

// GatewayClassHPAConfig decodes the horizontalPodAutoscaler value rendered by
// Sail into a GatewayClass defaults ConfigMap and returns the exact replica
// counts. Substring checks would accept values such as minReplicas 20 or
// maxReplicas 100 when 2 and 10 are expected.
func GatewayClassHPAConfig(raw string) (int32, int32, error) {
	var config struct {
		Spec struct {
			MinReplicas *int32 `yaml:"minReplicas"`
			MaxReplicas *int32 `yaml:"maxReplicas"`
		} `yaml:"spec"`
	}
	if strings.TrimSpace(raw) == "" {
		return 0, 0, fmt.Errorf("horizontalPodAutoscaler is empty")
	}
	if err := yaml.Unmarshal([]byte(raw), &config); err != nil {
		return 0, 0, fmt.Errorf("failed to decode horizontalPodAutoscaler: %w", err)
	}
	if config.Spec.MinReplicas == nil || config.Spec.MaxReplicas == nil {
		return 0, 0, fmt.Errorf("horizontalPodAutoscaler is missing minReplicas or maxReplicas")
	}
	return *config.Spec.MinReplicas, *config.Spec.MaxReplicas, nil
}
