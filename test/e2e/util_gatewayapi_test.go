//go:build e2e
// +build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sailv1 "github.com/istio-ecosystem/sail-operator/api/v1"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	v1 "github.com/openshift/api/operatoringress/v1"
	operatorclient "github.com/openshift/cluster-ingress-operator/pkg/operator/client"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	util "github.com/openshift/cluster-ingress-operator/pkg/util"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"

	"github.com/google/go-cmp/cmp"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	allNamespaces     = "All"
	defaultPortNumber = 80

	// openshiftOperatorsNamespace holds the expected OSSM subscription and Istio operator pod.
	openshiftOperatorsNamespace = "openshift-operators"
	// openshiftIstioOperatorDeploymentName holds the expected Service Mesh
	// operator deployment name.
	openshiftIstioOperatorDeploymentName = "servicemesh-operator3"
	// openshiftIstiodDeploymentName holds the expected istiod deployment name
	openshiftIstiodDeploymentName = "istiod-openshift-gateway"
	// openshiftIstioName holds the expected Istio CR name.
	openshiftIstioName = "openshift-gateway"
	// cvoNamespace is the namespace of cluster version operator (CVO).
	cvoNamespace = "openshift-cluster-version"
	// cvoDeploymentName is the name of cluster version operator's deployment.
	cvoDeploymentName = "cluster-version-operator"
)

// assertCRDExists checks if the CRD of the given name exists and returns an
// error if not.  If the CRD does exist, this function returns a slice of
// strings indicating the served versions.
func assertCRDExists(t *testing.T, crdname string) ([]string, error) {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	name := types.NamespacedName{Namespace: "", Name: crdname}
	crdVersions := []string{}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, name, crd); err != nil {
			t.Logf("failed to get crd %s: %v", name, err)
			return false, nil
		}
		crdConditions := crd.Status.Conditions
		for _, version := range crd.Spec.Versions {
			if version.Served {
				crdVersions = append(crdVersions, version.Name)
			}
		}
		for _, c := range crdConditions {
			if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
				return true, nil
			}
		}
		t.Logf("failed to find crd %s to be Established", name)
		return false, nil
	})
	return crdVersions, err
}

// deleteExistingCRD deletes if the CRD of the given name exists and returns an error if not.
func deleteExistingCRD(t *testing.T, crdClient client.Client, crdName string) error {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	newCRD := &apiextensionsv1.CustomResourceDefinition{}
	name := types.NamespacedName{Namespace: "", Name: crdName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, name, crd); err != nil {
			t.Logf("failed to get crd %s: %v", name, err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		t.Errorf("failed to get crd %s: %v", name, err)
		return err
	}
	// deleting CRD.
	err = crdClient.Delete(context.Background(), crd)
	if err != nil {
		t.Errorf("failed to delete crd %s: %v", name, err)
		return err
	}
	err = wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, name, newCRD); err != nil {
			if kerrors.IsNotFound(err) {
				return true, nil
			}
			t.Logf("failed to delete gatewayAPI CRD %s: %v", crdName, err)
			return false, nil
		}
		// if new CRD got recreated while the poll ensures the CRD is deleted.
		if newCRD != nil && newCRD.UID != crd.UID {
			return true, nil
		}
		t.Logf("crd %s still exists", crdName)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("timed out waiting for gatewayAPI CRD %s to be deleted: %v", crdName, err)
	}
	t.Logf("deleted crd %s", crdName)
	return nil
}

// deleteExistingVAP deletes if the ValidatingAdmissionPolicy of the given name exists and returns an error if not.
func deleteExistingVAP(t *testing.T, vapName string) error {
	t.Helper()

	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	newVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	name := types.NamespacedName{Name: vapName}

	// Retrieve the object to be deleted.
	if err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, name, vap); err != nil {
			t.Logf("failed to get vap %q: %v, retrying ...", vapName, err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("failed to get vap %q: %w", vapName, err)
	}

	if err := kclient.Delete(context.Background(), vap); err != nil {
		return fmt.Errorf("failed to delete vap %q: %w", vapName, err)
	}

	// Verify VAP was not recreated.
	if err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, name, newVAP); err != nil {
			if kerrors.IsNotFound(err) {
				// VAP does not exist as expected.
				return true, nil
			}
			t.Logf("failed to get vap %q: %v, retrying ...", vapName, err)
			return false, nil
		}
		// Check if new VAP got recreated.
		if newVAP != nil && newVAP.UID != vap.UID {
			return true, fmt.Errorf("vap %q got recreated", vapName)
		}
		t.Logf("vap %q still exists, retrying ...", vapName)
		return false, nil
	}); err != nil {
		return fmt.Errorf("failed to verify deletion of vap %q: %v", vapName, err)
	}

	t.Logf("deleted vap %q", vapName)
	return nil
}

// createHttpRoute checks if the HTTPRoute can be created.
// If it can't an error is returned.
func createHttpRoute(t *testing.T, namespace, routeName, parentNamespace, hostname, backendRefname string, gateway *gatewayapiv1.Gateway) (*gatewayapiv1.HTTPRoute, error) {
	if gateway == nil {
		return nil, errors.New("unable to create httpRoute, no gateway available")
	}

	// Create the backend (service and pod) needed for the route to have resolvedRefs=true.
	// The http route, service, and pod are cleaned up when the namespace is automatically deleted.
	// buildEchoReplicaSet builds a replicaset which creates a pod that listens on port 8080.
	echoRs := buildEchoReplicaSet(backendRefname, namespace)
	if err := createWithRetryOnError(t, context.TODO(), echoRs, DefaultRetryTimeout); err != nil {
		return nil, fmt.Errorf("failed to create replicaset %s/%s: %v", namespace, echoRs.Name, err)
	}
	// buildEchoService builds a service that targets port 8080.
	echoService := buildEchoService(echoRs.Name, namespace, echoRs.Spec.Template.ObjectMeta.Labels)
	if err := createWithRetryOnError(t, context.TODO(), echoService, DefaultRetryTimeout); err != nil {
		return nil, fmt.Errorf("failed to create service %s/%s: %v", echoService.Namespace, echoService.Name, err)
	}

	httpRoute := buildHTTPRoute(routeName, namespace, gateway.Name, parentNamespace, hostname, backendRefname)
	if err := createOrGetWithRetry(t, context.Background(), httpRoute, DefaultRetryTimeout); err != nil {
		return nil, fmt.Errorf("failed to create http route: %v", err)
	}
	return httpRoute, nil
}

// createGateway checks if the Gateway can be created.
// If it can, it is returned.  If it can't an error is returned.
func createGateway(t *testing.T, gatewayClass *gatewayapiv1.GatewayClass, name, namespace, domain string) (*gatewayapiv1.Gateway, error) {
	t.Helper()
	gateway := buildGateway(name, namespace, gatewayClass.Name, allNamespaces, domain)
	if err := createOrGetWithRetry(t, context.Background(), gateway, DefaultRetryTimeout); err != nil {
		return nil, fmt.Errorf("failed to create gateway: %v", err)
	}
	return gateway, nil
}

func createGatewayWithListeners(t *testing.T, gatewayClass *gatewayapiv1.GatewayClass, name, namespace string, listeners []testListener) (*gatewayapiv1.Gateway, error) {
	t.Helper()
	var gatewayListeners []gatewayapiv1.Listener
	for _, spec := range listeners {
		var hostname *gatewayapiv1.Hostname = nil
		if spec.hostname != nil {
			h := gatewayapiv1.Hostname(*spec.hostname)
			hostname = &h
		}

		fromNamespace := gatewayapiv1.FromNamespaces(allNamespaces)
		allowedRoutes := gatewayapiv1.AllowedRoutes{
			Namespaces: &gatewayapiv1.RouteNamespaces{From: &fromNamespace},
		}

		l := gatewayapiv1.Listener{
			Name:          gatewayapiv1.SectionName(spec.name),
			Hostname:      hostname,
			Port:          80,
			Protocol:      "HTTP",
			AllowedRoutes: &allowedRoutes,
		}
		gatewayListeners = append(gatewayListeners, l)
	}

	gateway := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gatewayClass.Name),
			Listeners:        gatewayListeners,
		},
	}

	if err := createWithRetryOnError(t, context.TODO(), gateway, DefaultRetryTimeout); err != nil {
		return nil, fmt.Errorf("failed to create gateway %s: %v", name, err.Error())
	}

	return gateway, nil
}

func labelNamespace(t *testing.T, namespace *corev1.Namespace, labels map[string]string) {
	t.Helper()
	original := namespace.DeepCopy()
	if namespace.Labels == nil {
		namespace.Labels = map[string]string{}
	}
	for key, value := range labels {
		namespace.Labels[key] = value
	}
	if err := kclient.Patch(context.Background(), namespace, client.MergeFrom(original)); err != nil {
		t.Fatalf("Failed to label namespace %s: %v", namespace.Name, err)
	}
}

func createListenerSetGateway(t *testing.T, gatewayClass *gatewayapiv1.GatewayClass, name string, allowedListeners *gatewayapiv1.AllowedListeners) *gatewayapiv1.Gateway {
	t.Helper()
	gateway := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: operatorcontroller.DefaultOperandNamespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gatewayClass.Name),
			AllowedListeners: allowedListeners,
			Listeners: []gatewayapiv1.Listener{{
				Name:     "http",
				Hostname: ptr.To(gatewayapiv1.Hostname(fmt.Sprintf("*.%s.gwapi.%s", name, dnsConfig.Spec.BaseDomain))),
				Port:     80,
				Protocol: "HTTP",
			}},
		},
	}
	if err := createWithRetryOnError(t, context.Background(), gateway, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create gateway %s: %v", name, err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), gateway); err != nil && !kerrors.IsNotFound(err) {
			t.Logf("Failed to delete gateway %v: %v", name, err)
		}
	})
	if _, err := assertGatewaySuccessful(t, operatorcontroller.DefaultOperandNamespace, name); err != nil {
		t.Fatalf("Failed to program gateway %s: %v", name, err)
	}
	return gateway
}

func buildListenerSet(gateway *gatewayapiv1.Gateway, namespace, name, hostname, secretName, listenerName string, allowedRoutes *gatewayapiv1.AllowedRoutes) *gatewayapiv1.ListenerSet {
	return buildListenerSetWithListeners(gateway, namespace, name, []gatewayapiv1.ListenerEntry{
		buildHTTPSListenerEntry(listenerName, hostname, secretName, 443, allowedRoutes),
	})
}

func buildListenerSetWithListeners(gateway *gatewayapiv1.Gateway, namespace, name string, listeners []gatewayapiv1.ListenerEntry) *gatewayapiv1.ListenerSet {
	return &gatewayapiv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayapiv1.ListenerSetSpec{
			ParentRef: gatewayapiv1.ParentGatewayReference{
				Name:      gatewayapiv1.ObjectName(gateway.Name),
				Namespace: ptr.To(gatewayapiv1.Namespace(gateway.Namespace)),
			},
			Listeners: listeners,
		},
	}
}

func buildHTTPListenerEntry(name, hostname string, port gatewayapiv1.PortNumber) gatewayapiv1.ListenerEntry {
	return gatewayapiv1.ListenerEntry{
		Name:     gatewayapiv1.SectionName(name),
		Hostname: ptr.To(gatewayapiv1.Hostname(hostname)),
		Port:     port,
		Protocol: gatewayapiv1.HTTPProtocolType,
	}
}

func buildHTTPSListenerEntry(name, hostname, secretName string, port gatewayapiv1.PortNumber, allowedRoutes *gatewayapiv1.AllowedRoutes) gatewayapiv1.ListenerEntry {
	return gatewayapiv1.ListenerEntry{
		Name:          gatewayapiv1.SectionName(name),
		Hostname:      ptr.To(gatewayapiv1.Hostname(hostname)),
		Port:          port,
		Protocol:      gatewayapiv1.HTTPSProtocolType,
		AllowedRoutes: allowedRoutes,
		TLS: &gatewayapiv1.ListenerTLSConfig{
			Mode: ptr.To(gatewayapiv1.TLSModeTerminate),
			CertificateRefs: []gatewayapiv1.SecretObjectReference{{
				Name: gatewayapiv1.ObjectName(secretName),
			}},
		},
	}
}

func createListenerSet(t *testing.T, gateway *gatewayapiv1.Gateway, namespace, name, hostname, secretName, listenerName string, allowedRoutes *gatewayapiv1.AllowedRoutes) *gatewayapiv1.ListenerSet {
	t.Helper()
	listenerSet := buildListenerSet(gateway, namespace, name, hostname, secretName, listenerName, allowedRoutes)
	return createListenerSetObject(t, listenerSet)
}

func createListenerSetWithListeners(t *testing.T, gateway *gatewayapiv1.Gateway, namespace, name string, listeners []gatewayapiv1.ListenerEntry) *gatewayapiv1.ListenerSet {
	t.Helper()
	listenerSet := buildListenerSetWithListeners(gateway, namespace, name, listeners)
	return createListenerSetObject(t, listenerSet)
}

func createListenerSetObject(t *testing.T, listenerSet *gatewayapiv1.ListenerSet) *gatewayapiv1.ListenerSet {
	t.Helper()
	if err := createWithRetryOnError(t, context.Background(), listenerSet, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create ListenerSet %s/%s: %v", listenerSet.Namespace, listenerSet.Name, err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), listenerSet); err != nil && !kerrors.IsNotFound(err) {
			t.Logf("Failed to delete ListenerSet %v: %v", listenerSet.Name, err)
		}
	})
	return listenerSet
}

func assertListenerSetConflictedReason(t *testing.T, listenerSet *gatewayapiv1.ListenerSet, listenerName gatewayapiv1.SectionName, reason gatewayapiv1.ListenerEntryConditionReason) {
	t.Helper()
	nsName := types.NamespacedName{Namespace: listenerSet.Namespace, Name: listenerSet.Name}
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, listenerSet); err != nil {
			t.Logf("Failed to get ListenerSet %v: %v; retrying...", nsName, err)
			return false, nil
		}
		for _, listenerStatus := range listenerSet.Status.Listeners {
			if listenerStatus.Name != listenerName {
				continue
			}
			condition := meta.FindStatusCondition(listenerStatus.Conditions, string(gatewayapiv1.ListenerEntryConditionConflicted))
			if condition == nil {
				continue
			}
			if condition.Status == metav1.ConditionTrue && condition.Reason == string(reason) {
				return true, nil
			}
		}
		t.Logf("ListenerSet %v listener %q has no Conflicted=True condition with reason %q yet; status: %+v", nsName, listenerName, reason, listenerSet.Status.Listeners)
		return false, nil
	}); err != nil {
		t.Fatalf("ListenerSet %v listener %q did not report Conflicted=True with reason %q: %v", nsName, listenerName, reason, err)
	}
}

func assertListenerSetNotConflicted(t *testing.T, listenerSet *gatewayapiv1.ListenerSet, listenerName gatewayapiv1.SectionName) {
	t.Helper()
	nsName := types.NamespacedName{Namespace: listenerSet.Namespace, Name: listenerSet.Name}
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, listenerSet); err != nil {
			t.Logf("Failed to get ListenerSet %v: %v; retrying...", nsName, err)
			return false, nil
		}
		for _, listenerStatus := range listenerSet.Status.Listeners {
			if listenerStatus.Name != listenerName {
				continue
			}
			condition := meta.FindStatusCondition(listenerStatus.Conditions, string(gatewayapiv1.ListenerEntryConditionConflicted))
			if condition == nil {
				continue
			}
			if condition.Status == metav1.ConditionFalse && condition.Reason == string(gatewayapiv1.ListenerReasonNoConflicts) {
				return true, nil
			}
		}
		t.Logf("ListenerSet %v listener %q has no Conflicted=False condition with reason %q yet; status: %+v", nsName, listenerName, gatewayapiv1.ListenerReasonNoConflicts, listenerSet.Status.Listeners)
		return false, nil
	}); err != nil {
		t.Fatalf("ListenerSet %v listener %q did not report Conflicted=False with reason %q: %v", nsName, listenerName, gatewayapiv1.ListenerReasonNoConflicts, err)
	}
}

func assertListenerSetStatus(t *testing.T, listenerSet *gatewayapiv1.ListenerSet, expected bool) {
	t.Helper()
	nsName := types.NamespacedName{Namespace: listenerSet.Namespace, Name: listenerSet.Name}
	if err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, listenerSet); err != nil {
			t.Logf("Failed to get ListenerSet %v: %v; retrying...", nsName, err)
			return false, nil
		}
		acceptedCondition := meta.FindStatusCondition(listenerSet.Status.Conditions, string(gatewayapiv1.ListenerSetConditionAccepted))
		programmedCondition := meta.FindStatusCondition(listenerSet.Status.Conditions, string(gatewayapiv1.ListenerSetConditionProgrammed))
		if acceptedCondition == nil || programmedCondition == nil {
			t.Logf("ListenerSet %v does not yet have Accepted and Programmed conditions; status: %+v", nsName, listenerSet.Status.Conditions)
			return false, nil
		}
		acceptedStatus := acceptedCondition.Status
		programmedStatus := programmedCondition.Status
		// ConditionUnknown is not rejection; keep polling for a final status.
		if !conditionStatusesMatchExpected(expected, acceptedStatus, programmedStatus) {
			t.Logf("ListenerSet %v accepted=%v programmed=%v; want both %v", nsName, acceptedStatus, programmedStatus, conditionStatusForExpected(expected))
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("ListenerSet %v did not reach accepted=%v: %v", nsName, expected, err)
	}
}

func createListenerSetBackend(t *testing.T, namespace, name string) {
	t.Helper()
	echoReplicaSet := buildEchoReplicaSet(name, namespace)
	if err := createWithRetryOnError(t, context.Background(), echoReplicaSet, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create backend ReplicaSet in %s: %v", namespace, err)
	}
	echoService := buildEchoService(echoReplicaSet.Name, namespace, echoReplicaSet.Spec.Template.Labels)
	if err := createWithRetryOnError(t, context.Background(), echoService, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create backend Service in %s: %v", namespace, err)
	}
}

func createListenerSetTLSBackend(t *testing.T, namespace, name, secretName string) {
	t.Helper()
	podLabels := map[string]string{"app": name, "type": "test-pod"}
	backend := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    podLabels,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers: []corev1.Container{{
				Name:    "tls",
				Image:   "image-registry.openshift-image-registry.svc:5000/openshift/tools:latest",
				Command: []string{"/usr/bin/openssl"},
				Args: []string{
					"s_server",
					"-accept", "8443",
					"-cert", "/certs/tls.crt",
					"-key", "/certs/tls.key",
					"-www",
				},
				Ports: []corev1.ContainerPort{{
					Name:          "tls",
					ContainerPort: 8443,
					Protocol:      corev1.ProtocolTCP,
				}},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt(8443),
						},
					},
					PeriodSeconds:    1,
					FailureThreshold: 30,
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{"ALL"},
					},
					RunAsNonRoot: ptr.To(true),
					SeccompProfile: &corev1.SeccompProfile{
						Type: corev1.SeccompProfileTypeRuntimeDefault,
					},
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "certs",
					MountPath: "/certs",
					ReadOnly:  true,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "certs",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: secretName,
					},
				},
			}},
		},
	}
	if err := createWithRetryOnError(t, context.Background(), backend, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create TLS backend Pod in %s: %v", namespace, err)
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				Name:     "tls",
				Port:     8443,
				Protocol: corev1.ProtocolTCP,
			}},
			Selector: podLabels,
		},
	}
	if err := createWithRetryOnError(t, context.Background(), service, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create TLS backend Service in %s: %v", namespace, err)
	}
	if err := waitForPodReady(t, kclient, backend, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to wait for TLS backend Pod in %s: %v", namespace, err)
	}
}

func buildListenerSetTLSRoute(routeName, routeNamespace, listenerSetName, listenerSetNamespace, hostname, backendName, listenerName string) *gatewayapiv1.TLSRoute {
	parentGroup := gatewayapiv1.Group("gateway.networking.k8s.io")
	parentKind := gatewayapiv1.Kind("ListenerSet")
	parentNamespace := gatewayapiv1.Namespace(listenerSetNamespace)
	parentSectionName := gatewayapiv1.SectionName(listenerName)
	return &gatewayapiv1.TLSRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      routeName,
			Namespace: routeNamespace,
		},
		Spec: gatewayapiv1.TLSRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{{
					Group:       &parentGroup,
					Kind:        &parentKind,
					Namespace:   &parentNamespace,
					Name:        gatewayapiv1.ObjectName(listenerSetName),
					SectionName: &parentSectionName,
				}},
			},
			Hostnames: []gatewayapiv1.Hostname{gatewayapiv1.Hostname(hostname)},
			Rules: []gatewayapiv1.TLSRouteRule{{
				BackendRefs: []gatewayapiv1.BackendRef{{
					BackendObjectReference: gatewayapiv1.BackendObjectReference{
						Name: gatewayapiv1.ObjectName(backendName),
						Port: ptr.To(gatewayapiv1.PortNumber(8443)),
					},
				}},
			}},
		},
	}
}

func createListenerSetTLSRoute(t *testing.T, routeName, routeNamespace, listenerSetName, listenerSetNamespace, hostname, backendName, listenerName string) *gatewayapiv1.TLSRoute {
	t.Helper()
	tlsRoute := buildListenerSetTLSRoute(routeName, routeNamespace, listenerSetName, listenerSetNamespace, hostname, backendName, listenerName)
	if err := createWithRetryOnError(t, context.Background(), tlsRoute, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create TLSRoute attached to ListenerSet: %v", err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), tlsRoute); err != nil && !kerrors.IsNotFound(err) {
			t.Logf("Failed to delete TLSRoute %v: %v", routeName, err)
		}
	})
	return tlsRoute
}

func assertListenerSetTLSRouteAccepted(t *testing.T, tlsRoute *gatewayapiv1.TLSRoute, listenerSetName string) {
	t.Helper()
	nsName := types.NamespacedName{Namespace: tlsRoute.Namespace, Name: tlsRoute.Name}
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, tlsRoute); err != nil {
			t.Logf("Failed to get TLSRoute %v: %v; retrying...", nsName, err)
			return false, nil
		}
		if len(tlsRoute.Status.Parents) == 0 {
			t.Logf("TLSRoute %v has no parent status yet", nsName)
			return false, nil
		}
		parent := tlsRoute.Status.Parents[0]
		if parent.ParentRef.Name != gatewayapiv1.ObjectName(listenerSetName) {
			t.Logf("TLSRoute %v attached to unexpected parent %v", nsName, parent.ParentRef.Name)
			return false, nil
		}
		acceptedCondition := meta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionAccepted))
		resolvedRefsCondition := meta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionResolvedRefs))
		if acceptedCondition == nil || resolvedRefsCondition == nil {
			t.Logf("TLSRoute %v does not yet have Accepted and ResolvedRefs conditions; status: %+v", nsName, tlsRoute.Status)
			return false, nil
		}
		if acceptedCondition.Status != metav1.ConditionTrue || resolvedRefsCondition.Status != metav1.ConditionTrue {
			t.Logf("TLSRoute %v accepted=%v resolvedRefs=%v; want both True", nsName, acceptedCondition.Status, resolvedRefsCondition.Status)
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("TLSRoute %v did not become accepted with resolved references: %v", nsName, err)
	}
}

func buildListenerSetHTTPRoute(routeName, routeNamespace, listenerSetName, listenerSetNamespace, hostname, backendName, listenerName string) *gatewayapiv1.HTTPRoute {
	parentGroup := gatewayapiv1.Group("gateway.networking.k8s.io")
	parentKind := gatewayapiv1.Kind("ListenerSet")
	parentNamespace := gatewayapiv1.Namespace(listenerSetNamespace)
	parentSectionName := gatewayapiv1.SectionName(listenerName)
	return &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      routeName,
			Namespace: routeNamespace,
		},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{{
					Group:       &parentGroup,
					Kind:        &parentKind,
					Namespace:   &parentNamespace,
					Name:        gatewayapiv1.ObjectName(listenerSetName),
					SectionName: &parentSectionName,
				}},
			},
			Hostnames: []gatewayapiv1.Hostname{gatewayapiv1.Hostname(hostname)},
			Rules: []gatewayapiv1.HTTPRouteRule{{
				BackendRefs: []gatewayapiv1.HTTPBackendRef{{
					BackendRef: gatewayapiv1.BackendRef{
						BackendObjectReference: gatewayapiv1.BackendObjectReference{
							Name: gatewayapiv1.ObjectName(backendName),
							Port: ptr.To(gatewayapiv1.PortNumber(80)),
						},
					},
				}},
			}},
		},
	}
}

func createListenerSetHTTPRoute(t *testing.T, routeName, routeNamespace, listenerSetName, listenerSetNamespace, hostname, backendName, listenerName string) *gatewayapiv1.HTTPRoute {
	t.Helper()
	httpRoute := buildListenerSetHTTPRoute(routeName, routeNamespace, listenerSetName, listenerSetNamespace, hostname, backendName, listenerName)
	if err := createWithRetryOnError(t, context.Background(), httpRoute, DefaultRetryTimeout); err != nil {
		t.Fatalf("Failed to create HTTPRoute attached to ListenerSet: %v", err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), httpRoute); err != nil && !kerrors.IsNotFound(err) {
			t.Logf("Failed to delete HTTPRoute %v: %v", routeName, err)
		}
	})
	return httpRoute
}

func assertListenerSetHTTPRouteAccepted(t *testing.T, httpRoute *gatewayapiv1.HTTPRoute, listenerSetName string, accepted bool) {
	t.Helper()
	nsName := types.NamespacedName{Namespace: httpRoute.Namespace, Name: httpRoute.Name}
	if err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, httpRoute); err != nil {
			t.Logf("Failed to get HTTPRoute %v: %v; retrying...", nsName, err)
			return false, nil
		}
		if len(httpRoute.Status.Parents) == 0 {
			t.Logf("HTTPRoute %v has no parent status yet", nsName)
			return false, nil
		}
		parent := httpRoute.Status.Parents[0]
		if parent.ParentRef.Name != gatewayapiv1.ObjectName(listenerSetName) {
			t.Logf("HTTPRoute %v attached to unexpected parent %v", nsName, parent.ParentRef.Name)
			return false, nil
		}
		acceptedCondition := meta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionAccepted))
		if acceptedCondition == nil {
			t.Logf("HTTPRoute %v has no Accepted condition yet", nsName)
			return false, nil
		}
		acceptedStatus := acceptedCondition.Status
		// ConditionUnknown is not rejection; keep polling for a final status.
		if !conditionStatusesMatchExpected(accepted, acceptedStatus) {
			t.Logf("HTTPRoute %v accepted=%v; want %v", nsName, acceptedStatus, conditionStatusForExpected(accepted))
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("HTTPRoute %v did not reach accepted=%v: %v", nsName, accepted, err)
	}
}

func conditionStatusesMatchExpected(expected bool, statuses ...metav1.ConditionStatus) bool {
	for _, status := range statuses {
		if expected {
			if status != metav1.ConditionTrue {
				return false
			}
			continue
		}
		if status != metav1.ConditionFalse {
			return false
		}
	}
	return true
}

func conditionStatusForExpected(expected bool) metav1.ConditionStatus {
	if expected {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

// waitForGatewayLoadBalancerAddresses returns every address published by the
// Gateway's LoadBalancer Service. It waits until the same non-empty address
// set has been observed on two consecutive polls, because providers may
// publish additional addresses asynchronously.
func waitForGatewayLoadBalancerAddresses(t *testing.T, gateway *gatewayapiv1.Gateway) []string {
	t.Helper()
	var (
		addresses []string
		previous  []string
	)
	service := &corev1.Service{}
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, operatorcontroller.LoadBalancerServiceNameFromGatewayName(gateway.Name), service); err != nil {
			t.Logf("Failed to get gateway LoadBalancer Service %v: %v; retrying...", operatorcontroller.LoadBalancerServiceNameFromGatewayName(gateway.Name), err)
			return false, nil
		}

		current := make([]string, 0, len(service.Status.LoadBalancer.Ingress))
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			address := ingress.Hostname
			if address == "" {
				address = ingress.IP
			}
			if address != "" {
				current = append(current, address)
			}
		}
		slices.Sort(current)
		if len(current) == 0 {
			previous = nil
			t.Logf("Gateway LoadBalancer Service %s/%s has no ingress addresses yet", service.Namespace, service.Name)
			return false, nil
		}
		if !slices.Equal(current, previous) {
			previous = current
			t.Logf("Gateway LoadBalancer Service %s/%s published addresses %v; waiting for them to stabilize", service.Namespace, service.Name, current)
			return false, nil
		}
		addresses = current
		return true, nil
	}); err != nil {
		t.Fatalf("Failed to get addresses for gateway LoadBalancer Service: %v", err)
	}
	return addresses
}

// assertListenerSetTLSCertificate performs a TLS handshake against every
// Gateway load-balancer address until one returns the expected certificate.
func assertListenerSetTLSCertificate(t *testing.T, addresses []string, serverName, expectedCommonName string) error {
	t.Helper()

	// Istio can report ListenerSet Programmed=True before every Gateway
	// endpoint has the updated certificate configuration, so retry the
	// handshake until it returns the expected certificate.
	var lastErr error
	if err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, 120*time.Second, true, func(ctx context.Context) (bool, error) {
		for _, address := range addresses {
			dialer := &tls.Dialer{
				NetDialer: &net.Dialer{Timeout: 10 * time.Second},
				Config: &tls.Config{
					ServerName: serverName,
					// Certificate trust is intentionally not checked here;
					// the certificate identity is verified below.
					InsecureSkipVerify: true,
				},
			}
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address, "443"))
			if err != nil {
				lastErr = fmt.Errorf("failed TLS handshake for SNI %q through %q: %w", serverName, address, err)
				t.Logf("%v; retrying...", lastErr)
				continue
			}

			tlsConn, ok := conn.(*tls.Conn)
			if !ok {
				closeErr := conn.Close()
				lastErr = fmt.Errorf("TLS handshake for SNI %q through %q returned connection type %T", serverName, address, conn)
				if closeErr != nil {
					lastErr = fmt.Errorf("%v; failed to close connection: %w", lastErr, closeErr)
				}
				t.Logf("%v; retrying...", lastErr)
				continue
			}
			defer func() {
				if err := tlsConn.Close(); err != nil {
					t.Logf("Failed to close TLS connection for SNI %q through %q: %v", serverName, address, err)
				}
			}()

			peerCertificates := tlsConn.ConnectionState().PeerCertificates
			if len(peerCertificates) == 0 {
				lastErr = fmt.Errorf("TLS handshake for SNI %q through %q returned no peer certificate", serverName, address)
				t.Logf("%v; retrying...", lastErr)
				continue
			}
			// peerCertificates[0] is the peer's leaf cert; the remaining entries
			// form the chain and don't count for SNI validation.
			if err := peerCertificates[0].VerifyHostname(serverName); err != nil {
				lastErr = fmt.Errorf("certificate selected for SNI %q through %q does not match that hostname: %w", serverName, address, err)
				t.Logf("%v; retrying...", lastErr)
				continue
			}
			if peerCertificates[0].Subject.CommonName != expectedCommonName {
				lastErr = fmt.Errorf("TLS handshake for SNI %q through %q selected certificate %q; expected %q", serverName, address, peerCertificates[0].Subject.CommonName, expectedCommonName)
				t.Logf("%v; retrying...", lastErr)
				continue
			}
			return true, nil
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("failed to observe expected certificate for SNI %q: %w; last error: %v", serverName, err, lastErr)
	}
	return nil
}

// assertGatewayAttachedListenerSets waits until the Gateway reports the
// expected number of successfully attached ListenerSets.
func assertGatewayAttachedListenerSets(t *testing.T, gateway *gatewayapiv1.Gateway, expected int32) {
	t.Helper()
	nsName := types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		currentGateway := &gatewayapiv1.Gateway{}
		if err := kclient.Get(ctx, nsName, currentGateway); err != nil {
			t.Logf("Failed to get Gateway %v: %v; retrying...", nsName, err)
			return false, nil
		}
		if currentGateway.Status.AttachedListenerSets == nil {
			t.Logf("Gateway %v has no attachedListenerSets status yet", nsName)
			return false, nil
		}
		if *currentGateway.Status.AttachedListenerSets != expected {
			t.Logf("Gateway %v has %d attached ListenerSets; expected %d", nsName, *currentGateway.Status.AttachedListenerSets, expected)
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("Gateway %v did not report %d attached ListenerSets: %v", nsName, expected, err)
	}
}

// createGatewayClass checks if the GatewayClass can be created.
// If it can, it is returned.  If it can't an error is returned.
func createGatewayClass(t *testing.T, name, controllerName string) (*gatewayapiv1.GatewayClass, error) {
	t.Helper()

	gatewayClass := buildGatewayClass(name, controllerName)
	customCatalog := os.Getenv("CUSTOM_CATALOG_SOURCE")
	ossmVersion := os.Getenv("CUSTOM_OSSM_VERSION")
	ossmChannel := os.Getenv("CUSTOM_OSSM_CHANNEL")
	istioVersion := os.Getenv("CUSTOM_ISTIO_VERSION")
	if customCatalog != "" && ossmVersion != "" && ossmChannel != "" && istioVersion != "" {
		gatewayClass.Annotations = map[string]string{
			"unsupported.do-not-use.openshift.io/ossm-catalog":  customCatalog,
			"unsupported.do-not-use.openshift.io/ossm-channel":  ossmChannel,
			"unsupported.do-not-use.openshift.io/ossm-version":  ossmVersion,
			"unsupported.do-not-use.openshift.io/istio-version": istioVersion,
		}
	}
	nsName := types.NamespacedName{Namespace: "", Name: name}
	if err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if err := kclient.Create(ctx, gatewayClass); err != nil {
			if kerrors.IsAlreadyExists(err) {
				if err := kclient.Get(ctx, nsName, gatewayClass); err != nil {
					t.Logf("gatewayclass %s already exists, but get failed: %v; retrying...", nsName.Name, err)
					return false, nil
				}
				return true, nil
			}
			t.Logf("error creating gatewayclass %s: %v; retrying...", nsName.Name, err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		return nil, err
	}

	return gatewayClass, nil
}

// createCRD creates the CRD with the given name or retrieves it if already exists.
func createCRD(t *testing.T, crdClient client.Client, name string) (*apiextensionsv1.CustomResourceDefinition, error) {
	t.Helper()
	crd := buildGWAPICRDFromName(name)
	if err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, DefaultRetryTimeout, true, func(ctx context.Context) (bool, error) {
		if err := crdClient.Create(ctx, crd); err != nil {
			if kerrors.IsAlreadyExists(err) {
				return true, nil
			}
			t.Logf("failed to create CRD %s: %v; retrying...", name, err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		return nil, fmt.Errorf("failed to create crd %q: %w", name, err)
	}
	return crd, nil
}

// buildGatewayClass initializes the GatewayClass and returns its address.
func buildGatewayClass(name, controllerName string) *gatewayapiv1.GatewayClass {
	return &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: gatewayapiv1.GatewayClassSpec{
			ControllerName: gatewayapiv1.GatewayController(controllerName),
		},
	}
}

// buildGateway initializes the Gateway and returns its address.
func buildGateway(name, namespace, gcname, fromNs, domain string) *gatewayapiv1.Gateway {
	hostname := gatewayapiv1.Hostname("*." + domain)
	fromNamespace := gatewayapiv1.FromNamespaces(fromNs)
	// Tell the gateway listener to allow routes from the namespace/s in the fromNamespaces variable, which could be "All".
	allowedRoutes := gatewayapiv1.AllowedRoutes{Namespaces: &gatewayapiv1.RouteNamespaces{From: &fromNamespace}}
	listener1 := gatewayapiv1.Listener{Name: "http", Hostname: &hostname, Port: 80, Protocol: "HTTP", AllowedRoutes: &allowedRoutes}

	return &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gcname),
			Listeners:        []gatewayapiv1.Listener{listener1},
		},
	}
}

// buildHTTPRoute initializes the HTTPRoute and returns its address.
func buildHTTPRoute(routeName, namespace, parentgateway, parentNamespace, hostname, backendRefname string) *gatewayapiv1.HTTPRoute {
	parentns := gatewayapiv1.Namespace(parentNamespace)
	parent := gatewayapiv1.ParentReference{Name: gatewayapiv1.ObjectName(parentgateway), Namespace: &parentns}
	port := gatewayapiv1.PortNumber(defaultPortNumber)
	rule := gatewayapiv1.HTTPRouteRule{
		BackendRefs: []gatewayapiv1.HTTPBackendRef{{
			BackendRef: gatewayapiv1.BackendRef{
				BackendObjectReference: gatewayapiv1.BackendObjectReference{
					Name: gatewayapiv1.ObjectName(backendRefname),
					Port: &port,
				},
			},
		}},
	}

	return &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: namespace},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{ParentRefs: []gatewayapiv1.ParentReference{parent}},
			Hostnames:       []gatewayapiv1.Hostname{gatewayapiv1.Hostname(hostname)},
			Rules:           []gatewayapiv1.HTTPRouteRule{rule},
		},
	}
}

// buildGWAPICRDFromName initializes the GatewayAPI CRD deducing most of its required fields from the given name.
func buildGWAPICRDFromName(name string) *apiextensionsv1.CustomResourceDefinition {
	var (
		plural   = strings.Split(name, ".")[0]
		group, _ = strings.CutPrefix(name, plural+".")
		scope    = apiextensionsv1.NamespaceScoped
		// removing trailing "s"
		singular = plural[0 : len(plural)-1]
		versions = []map[string]bool{{"v1": true /*storage version*/}, {"v1beta1": false}}
		kind     string
	)

	switch plural {
	case "gatewayclasses":
		singular = "gatewayclass"
		kind = "GatewayClass"
		scope = apiextensionsv1.ClusterScoped
	case "gateways":
		kind = "Gateway"
	case "httproutes":
		kind = "HTTPRoute"
	case "referencegrants":
		kind = "ReferenceGrant"
		versions = []map[string]bool{{"v1beta1": true}}
	case "backendtlspolicies":
		singular = "backendtlspolicy"
		kind = "BackendTLSPolicy"
		versions = []map[string]bool{{"v1": true /*storage version*/}, {"v1alpha3": false}}
	case "tests":
		kind = "Test"
		versions = []map[string]bool{{"v1": true}}
	case "grpcroutes":
		kind = "GRPCRoute"
		versions = []map[string]bool{{"v1": true}}
	case "listenersets":
		kind = "ListenerSet"
		versions = []map[string]bool{{"v1": true}}
	case "tlsroutes":
		kind = "TLSRoute"
		versions = []map[string]bool{{"v1": true}}
	case "tcproutes":
		kind = "TCPRoute"
		versions = []map[string]bool{{"v1": true /*storage version*/}, {"v1alpha2": false}}
	case "udproutes":
		kind = "UDPRoute"
		versions = []map[string]bool{{"v1": true /*storage version*/}, {"v1alpha2": false}}
	}

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: plural + "." + group,
			Annotations: map[string]string{
				"api-approved.kubernetes.io": "https://github.com/kubernetes-sigs/gateway-api/pull/2466",
			},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Singular: singular,
				Plural:   plural,
				Kind:     kind,
			},
			Scope: scope,
		},
	}

	for _, v := range versions {
		for name, storage := range v {
			crd.Spec.Versions = append(crd.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{
				Name:    name,
				Storage: storage,
				Served:  true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object",
					},
				},
			})
		}
	}

	return crd
}

// assertSubscription checks if the Subscription of the given name exists and returns an error if not.
func assertSubscription(t *testing.T, namespace, subName string) error {
	t.Helper()
	subscription := &operatorsv1alpha1.Subscription{}
	nsName := types.NamespacedName{Namespace: namespace, Name: subName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, subscription); err != nil {
			t.Logf("failed to get subscription %s, retrying...", subName)
			return false, nil
		}
		t.Logf("found subscription %s at installed version %s", subscription.Name, subscription.Status.InstalledCSV)
		return true, nil
	})
	return err
}

// assertNoSubscription verifies that no Subscription exists with the given name
// and returns an error if one is found.
func assertNoSubscription(t *testing.T, namespace, subName string) error {
	t.Helper()
	subscription := &operatorsv1alpha1.Subscription{}
	nsName := types.NamespacedName{Namespace: namespace, Name: subName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, subscription); err != nil {
			if kerrors.IsNotFound(err) {
				t.Logf("verified that subscription %s does not exist (as expected)", subName)
				return true, nil
			}
			t.Logf("failed to get subscription %s, retrying...", subName)
			return false, nil
		}
		t.Logf("found subscription %s at installed version %s, but it should not exist", subscription.Name, subscription.Status.InstalledCSV)
		return false, fmt.Errorf("subscription %s should not exist in Sail Library mode", subName)
	})
	return err
}

// deleteExistingSubscription deletes if the subscription of the given name exists and returns an error if not.
func deleteExistingSubscription(t *testing.T, namespace, subName string) error {
	t.Helper()
	existingSubscription := &operatorsv1alpha1.Subscription{}
	newSubscription := &operatorsv1alpha1.Subscription{}
	nsName := types.NamespacedName{Namespace: namespace, Name: subName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, existingSubscription); err != nil {
			t.Logf("failed to get Subscription %s: %v", nsName.Name, err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("timed out getting subscription %s: %w", nsName.Name, err)
	}
	// deleting Subscription.
	err = kclient.Delete(context.Background(), existingSubscription)
	if err != nil {
		return err
	}
	err = wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, newSubscription); err != nil {
			if kerrors.IsNotFound(err) {
				return true, nil
			}
			t.Logf("failed to get deleted subscription %s: %v", nsName.Name, err)
			return false, nil
		}
		// if new Subscription got recreated while the poll ensures the Subscription is deleted.
		if newSubscription != nil && newSubscription.UID != existingSubscription.UID {
			return true, nil
		}
		t.Logf("Subscription %s still exists", nsName.Name)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("timed out waiting for Subscription %s to be deleted: %v", nsName.Name, err)
	}
	t.Logf("deleted Subscription %s", nsName.Name)
	return nil

}

// assertOSSMOperator checks if the OSSM Istio operator gets successfully installed
// and returns an error if not.
func assertOSSMOperator(t *testing.T) error {
	t.Helper()
	dep := &appsv1.Deployment{}
	ns := types.NamespacedName{Namespace: openshiftOperatorsNamespace, Name: openshiftIstioOperatorDeploymentName}

	// Get the Istio operator deployment.
	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, ns, dep); err != nil {
			t.Logf("failed to get deployment %v, retrying...", ns)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("error finding deployment %v: %v", ns, err)
	}

	// Get the istio-operator pod.
	podlist, err := getPods(t, kclient, dep)
	if err != nil {
		return fmt.Errorf("error finding pod for deployment %v: %v", ns, err)
	}
	if len(podlist.Items) > 1 {
		return fmt.Errorf("too many pods for deployment %v: %d", ns, len(podlist.Items))
	}
	pod := podlist.Items[0]
	if pod.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("OSSM operator failure: pod %s is not running, it is %v", pod.Name, pod.Status.Phase)
	}

	t.Logf("found OSSM operator pod %s/%s to be %s", pod.Namespace, pod.Name, pod.Status.Phase)
	return nil
}

// assertIstiodControlPlane checks if the OSSM Istiod control plane gets successfully installed
// and returns an error if not.
func assertIstiodControlPlane(t *testing.T) error {
	t.Helper()
	dep := &appsv1.Deployment{}
	ns := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: openshiftIstiodDeploymentName}

	// Get the Istiod deployment.
	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, ns, dep); err != nil {
			t.Logf("failed to get deployment %v, retrying...", ns)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("error finding deployment %v: %v", ns, err)
	}

	// Get the Istiod pod.
	podlist, err := getPods(t, kclient, dep)
	if err != nil {
		return fmt.Errorf("error finding pod for deployment %v: %v", ns, err)
	}
	if len(podlist.Items) < 1 {
		return fmt.Errorf("Insufficient amount of pods in deployment %v: %d", ns, len(podlist.Items))
	}
	pod := podlist.Items[0]
	if pod.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("Istiod failure: pod %s is not running, it is %v", pod.Name, pod.Status.Phase)
	}

	t.Logf("found istiod pod %s/%s to be %s", pod.Namespace, pod.Name, pod.Status.Phase)
	return nil
}

// assertIstioCRDs validates that all required Istio CRDs are installed and owned by CIO.
// It checks that each CRD exists and has the CIO ownership label.
func assertIstioCRDs(t *testing.T) error {
	t.Helper()
	const cioOwnershipLabel = "ingress.operator.openshift.io/owned"

	for _, crdName := range istioCRDNames {
		_, err := assertCRDExists(t, crdName)
		if err != nil {
			return fmt.Errorf("failed to find istio crd %s: %w", crdName, err)
		}

		// Wait for CIO ownership label
		crd := &apiextensionsv1.CustomResourceDefinition{}
		name := types.NamespacedName{Name: crdName}
		if err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
			if err := kclient.Get(ctx, name, crd); err != nil {
				t.Logf("failed to get crd %s: %v", name, err)
				return false, nil
			}
			labels := crd.GetLabels()
			if labels == nil || labels[cioOwnershipLabel] != "true" {
				t.Logf("istio crd %s is missing CIO ownership label %s...retrying", crdName, cioOwnershipLabel)
				return false, nil
			}
			return true, nil
		}); err != nil {
			return fmt.Errorf("timed out waiting for CIO ownership label on CRD %s: %w", crdName, err)
		}
		t.Logf("Verified Istio CRD %s has CIO ownership label", crdName)
	}
	return nil
}

// assertIstiodControlPlaneRemoved checks if the Istiod control plane has been successfully removed
// and returns an error if not.
func assertIstiodControlPlaneRemoved(t *testing.T) error {
	t.Helper()
	dep := &appsv1.Deployment{}
	ns := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: openshiftIstiodDeploymentName}

	err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, DefaultRetryTimeout, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, ns, dep); err != nil {
			if kerrors.IsNotFound(err) {
				t.Logf("verified that istiod deployment %v has been removed", ns)
				return true, nil
			}
			t.Logf("failed to get deployment %v, retrying...", ns)
			return false, nil
		}
		t.Logf("istiod deployment %v still exists, waiting for removal...", ns)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("error waiting for deployment %v to be removed: %v", ns, err)
	}
	return nil
}

// assertGatewayClassSuccessful checks if the gateway class was created and accepted successfully
// and returns an error if not.
func assertGatewayClassSuccessful(t *testing.T, name string) (*gatewayapiv1.GatewayClass, error) {
	t.Helper()

	gwc := &gatewayapiv1.GatewayClass{}
	nsName := types.NamespacedName{Namespace: "", Name: name}
	recordedConditionMsg := "not found"

	// Wait up to 5 minutes for the gateway class to be Accepted.
	// The GatewayClass is accepted by Istiod, which requires the full
	// OSSM installation pipeline to complete first: Subscription creation,
	// OSSM operator installation, Istio CR creation, and Istiod deployment.
	// This chain can take several minutes, especially on slower platforms.
	err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, gwc); err != nil {
			t.Logf("Failed to get gatewayclass %s: %v; retrying...", name, err)
			return false, nil
		}
		for _, condition := range gwc.Status.Conditions {
			if condition.Type == string(gatewayapiv1.GatewayClassConditionStatusAccepted) {
				recordedConditionMsg = condition.Message
				if condition.Status == metav1.ConditionTrue {
					return true, nil
				}
			}
		}
		t.Logf("Found gatewayclass %s, but it is not yet accepted; retrying...", name)
		return false, nil
	})
	if err != nil {
		t.Logf("[%s] Last observed gatewayclass:\n%s", time.Now().Format(time.DateTime), util.ToYaml(gwc))
		return nil, fmt.Errorf("gatewayclass %s is not %v; last recorded status message: %s", name, gatewayapiv1.GatewayClassConditionStatusAccepted, recordedConditionMsg)
	}

	t.Logf("[%s] Observed that gatewayclass %s has been accepted: %+v", time.Now().Format(time.DateTime), name, gwc.Status)

	return gwc, nil
}

// assertGatewaySuccessful checks if the gateway was created and accepted successfully
// and returns an error if not.
func assertGatewaySuccessful(t *testing.T, namespace, name string) (*gatewayapiv1.Gateway, error) {
	t.Helper()

	gw := &gatewayapiv1.Gateway{}
	nsName := types.NamespacedName{Namespace: namespace, Name: name}
	recordedAcceptedConditionMsg, recordedProgrammedConditionMsg := "", ""

	// Wait for the gateway to be accepted and programmed.
	// Load balancer provisioning can take several minutes on some platforms.
	// Therefore, a timeout of 5 minutes is set to accommodate potential delays.
	err := wait.PollUntilContextTimeout(context.Background(), 3*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, gw); err != nil {
			t.Logf("Failed to get gateway %v: %v; retrying...", nsName, err)
			return false, nil
		}
		acceptedConditionFound, programmedConditionFound := false, false
		for _, condition := range gw.Status.Conditions {
			if condition.Type == string(gatewayapiv1.GatewayConditionAccepted) {
				recordedAcceptedConditionMsg = condition.Message
				if condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == gw.Generation {
					t.Logf("[%s] Found gateway %v as Accepted", time.Now().Format(time.DateTime), nsName)
					acceptedConditionFound = true
				}
			}
			// Ensuring the gateway configuration is ready.
			// `AddressNotAssigned` may happen if the gateway service
			// didn't get its load balancer target.
			if condition.Type == string(gatewayapiv1.GatewayConditionProgrammed) {
				recordedProgrammedConditionMsg = condition.Message
				if condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == gw.Generation {
					t.Logf("[%s] Found gateway %v as Programmed", time.Now().Format(time.DateTime), nsName)
					programmedConditionFound = true
				}
			}
		}
		if acceptedConditionFound && programmedConditionFound {
			return true, nil
		}
		t.Logf("[%s] Not all expected gateway conditions are found (Accepted=%v, Programmed=%v), checking gateway service...", time.Now().Format(time.DateTime), acceptedConditionFound, programmedConditionFound)

		// The creation of the gateway service may be delayed.
		// Check the current status of the service to see where we are.
		svc := &corev1.Service{}
		svcNsName := types.NamespacedName{Namespace: namespace, Name: gw.Name + "-" + string(gw.Spec.GatewayClassName)}
		if err := kclient.Get(ctx, svcNsName, svc); err != nil {
			t.Logf("Failed to get gateway service %v: %v; retrying...", svcNsName, err)
			return false, nil
		}
		t.Logf("[%s] Found gateway service: %+v", time.Now().Format(time.DateTime), svc)
		return false, nil
	})
	if err != nil {
		t.Logf("[%s] Last observed gateway:\n%s", time.Now().Format(time.DateTime), util.ToYaml(gw))
		return nil, fmt.Errorf("gateway %v does not have all expected conditions, last recorded status messages status messages for Accepted: %q, Programmed: %q", nsName, recordedAcceptedConditionMsg, recordedProgrammedConditionMsg)
	}

	t.Logf("[%s] Observed that gateway %v has been accepted: %+v", time.Now().Format(time.DateTime), nsName, gw.Status)

	return gw, nil
}

// assertHorizontalPodAutoscalerEnabled verifies that HPA is enabled and
// configured appropriately for the given gateway.
func assertHorizontalPodAutoscalerEnabled(t *testing.T, namespaceName, gatewayName, gatewayclassName string, expectedMinReplicas int) {
	t.Helper()

	var hpa autoscalingv2.HorizontalPodAutoscaler
	hpaName := types.NamespacedName{
		Namespace: namespaceName,
		Name:      fmt.Sprintf("%s-%s", gatewayName, gatewayclassName),
	}
	gatewayNamespacedName := types.NamespacedName{
		Namespace: namespaceName,
		Name:      gatewayName,
	}
	t.Logf("Getting HorizontalPodAutoscaler %s for Gateway %s...", hpaName, gatewayNamespacedName)
	if err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, hpaName, &hpa); err != nil {
			t.Logf("Failed to get HorizontalPodAutoscaler %s: %v; retrying...", hpaName, err)

			return false, nil
		}

		if hpa.Spec.MinReplicas == nil {
			t.Logf("HorizontalPodAutoscaler %s has no minReplicas set yet; retrying...", hpaName)

			return false, nil
		}

		if int(*hpa.Spec.MinReplicas) != expectedMinReplicas {
			t.Logf("HorizontalPodAutoscaler %s has minReplicas %d; expected %d; retrying...", hpaName, *hpa.Spec.MinReplicas, expectedMinReplicas)
			return false, nil
		}

		return true, nil
	}); err != nil {
		t.Errorf("Failed to verify that gateway %s has the expected HorizontalPodAutoscaler: %v", gatewayNamespacedName, err)
	}
}

// assertProxyDeployCustomConfigurations verifies that the deployment sets
// the right custom configurations on pods.
func assertProxyDeployCustomConfigurations(t *testing.T, namespaceName, gatewayName, gatewayclassName string) {
	t.Helper()

	deploymentName := types.NamespacedName{
		Namespace: namespaceName,
		Name:      fmt.Sprintf("%s-%s", gatewayName, gatewayclassName),
	}
	t.Logf("Verifying custom configurations on deployment %s...", deploymentName)
	if err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 2*time.Minute, false, func(ctx context.Context) (bool, error) {
		var dep appsv1.Deployment
		if err := kclient.Get(ctx, deploymentName, &dep); err != nil {
			t.Logf("Failed to get Deployment %s: %v; retrying...", deploymentName, err)
			return false, nil
		}

		foundIstioProxy := false
		for _, c := range dep.Spec.Template.Spec.Containers {
			if c.Name == "istio-proxy" {
				foundIstioProxy = true
				if c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
					t.Logf("Container %q has terminationMessagePolicy %q, expected FallbackToLogsOnError; retrying...", c.Name, c.TerminationMessagePolicy)
					return false, nil
				}
			}
		}

		if !foundIstioProxy {
			t.Log("Container 'istio-proxy' was not found; retrying...")
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Errorf("Failed to verify the proxy configuration on deployment %s: %v", deploymentName, err)
	}
}

// assertGatewayInfrastructureLabelsPropagated verifies that labels from
// Gateway.spec.infrastructure.labels are present on the generated proxy
// Deployment pod template and on at least one Ready pod.
func assertGatewayInfrastructureLabelsPropagated(t *testing.T, namespace, gatewayName, gatewayClassName string, infrastructureLabels map[string]string) error {
	t.Helper()

	deploymentName := types.NamespacedName{
		Namespace: namespace,
		Name:      fmt.Sprintf("%s-%s", gatewayName, gatewayClassName),
	}
	expectedLabels := map[string]string{
		operatorcontroller.GatewayNameLabelKey: gatewayName,
	}
	for key, value := range infrastructureLabels {
		expectedLabels[key] = value
	}

	return wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 3*time.Minute, false, func(ctx context.Context) (bool, error) {
		var dep appsv1.Deployment
		if err := kclient.Get(ctx, deploymentName, &dep); err != nil {
			t.Logf("failed to get deployment %v: %v; retrying...", deploymentName, err)
			return false, nil
		}
		for key, want := range expectedLabels {
			if got := dep.Spec.Template.Labels[key]; got != want {
				t.Logf("deployment %v pod template missing label %s=%q (got %q); retrying...", deploymentName, key, want, got)
				return false, nil
			}
		}

		var pods corev1.PodList
		if err := kclient.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(expectedLabels)); err != nil {
			t.Logf("failed to list pods with infrastructure labels: %v; retrying...", err)
			return false, nil
		}
		ready := 0
		for _, pod := range pods.Items {
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					ready++
					break
				}
			}
		}
		if ready == 0 {
			t.Logf("no Ready pods matched labels %v yet (found %d pods); retrying...", expectedLabels, len(pods.Items))
			return false, nil
		}
		t.Logf("observed %d Ready pod(s) with infrastructure labels %v", ready, expectedLabels)
		return true, nil
	})
}

// assertHttpRouteConnectionViaService verifies HTTPRoute connectivity from inside the cluster,
// bypassing a load balancer, as in ClusterIP scenarios. It curls the Gateway's Service from a pod
// and checks that the request reaches the echo backend with its Host and path intact.
func assertHttpRouteConnectionViaService(t *testing.T, service corev1.Service, clientPod *corev1.Pod, hostname string) {
	t.Helper()
	url := "http://" + service.Name + "." + service.Namespace + ".svc/managed-profile"
	command := []string{"curl", "--silent", "--show-error", "--fail", "--noproxy", "*", "--connect-timeout", "2", "--max-time", "5", "--header", "Host: " + hostname, url}

	// Retry actual in-cluster requests until the backend echoes the expected Host and path.
	var stdout, stderr bytes.Buffer
	err := wait.PollUntilContextTimeout(t.Context(), time.Second, DefaultRetryTimeout, true, func(context.Context) (bool, error) {
		stdout.Reset()
		stderr.Reset()
		if err := podExec(t, *clientPod, &stdout, &stderr, command); err != nil {
			t.Logf("gateway request failed: %v: %s", err, stderr.String())
			return false, nil
		}
		if !strings.Contains(stdout.String(), "GET /managed-profile HTTP/1.1") || !strings.Contains(stdout.String(), hostname) {
			t.Logf("waiting for echo response with request path /managed-profile and Host %s; got %q", hostname, stdout.String())
			return false, nil
		}
		return true, nil
	})
	require.NoError(t, err, "gateway Service %s must return the echo backend response; stdout: %s; stderr: %s", service.Name, stdout.String(), stderr.String())
}

// assertManagedProfileAdmissionDenied distinguishes the profile policy from RBAC or schema errors.
func assertManagedProfileAdmissionDenied(t *testing.T, err error) {
	t.Helper()
	require.True(t, kerrors.IsForbidden(err), "expected policy rejection, got %v", err)
	require.ErrorContains(t, err, "openshift-ingress-operator-gatewayclasses")
	require.ErrorContains(t, err, "Only openshift-default may be created by users; all other openshift-* GatewayClass names are reserved for the Ingress Operator")
}

// assertManagedProfileRecreated verifies direct deletion and a configured replacement with a new UID.
func assertManagedProfileRecreated(t *testing.T, profile *gatewayapiv1.GatewayClass) {
	t.Helper()
	key := client.ObjectKeyFromObject(profile)
	oldUID := profile.UID

	// Delete the GatewayClass as an ordinary client: the VAP reserves the name
	// against CREATE only, not DELETE.
	require.NoError(t, kclient.Delete(t.Context(), profile, client.Preconditions{UID: &oldUID}))
	require.NoError(t, wait.PollUntilContextTimeout(t.Context(), time.Second, DefaultRetryTimeout, true, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, key, profile); err != nil {
			t.Logf("waiting for recreated managed GatewayClass profile %s after UID %s: %v", key, oldUID, err)
			return false, client.IgnoreNotFound(err)
		}
		condition := meta.FindStatusCondition(profile.Status.Conditions, "openshift.io/Configured")
		configured := condition != nil &&
			condition.Status == metav1.ConditionTrue &&
			condition.ObservedGeneration == profile.Generation
		if profile.UID == oldUID || !configured {
			t.Logf("waiting for new UID and openshift.io/Configured=True; oldUID=%s UID=%s generation=%d condition=%+v",
				oldUID, profile.UID, profile.Generation, condition)
			return false, nil
		}
		return true, nil
	}))
}

// assertManagedProfileDefaultsReplacement verifies Sail replaces a deleted managed-profile defaults ConfigMap
// with a new UID and the correct GatewayClass association.
func assertManagedProfileDefaultsReplacement(t *testing.T, profile *gatewayapiv1.GatewayClass) {
	t.Helper()
	// Delete the profile's defaults ConfigMap; Sail regenerates it.
	defaults := &corev1.ConfigMap{}
	defaultsKey := client.ObjectKey{Namespace: operatorcontroller.DefaultOperandNamespace, Name: "istio-" + operatorcontroller.IstioName("").Name + "-gatewayclass-" + profile.Name}
	require.NoError(t, kclient.Get(t.Context(), defaultsKey, defaults))
	defaultsUID := defaults.UID
	require.NoError(t, kclient.Delete(t.Context(), defaults, client.Preconditions{UID: &defaultsUID}))

	// Wait for a replacement ConfigMap, identified by a new UID and this
	// profile's defaults-for-class label.
	require.NoError(t, wait.PollUntilContextTimeout(t.Context(), time.Second, DefaultRetryTimeout, true, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, defaultsKey, defaults); err != nil {
			t.Logf("waiting for recreated ConfigMap %s after UID %s: %v", defaultsKey, defaultsUID, err)
			return false, client.IgnoreNotFound(err)
		}
		if defaults.UID == defaultsUID ||
			defaults.Labels[operatorcontroller.GatewayClassDefaultsLabel] != profile.Name {
			t.Logf("waiting for new ConfigMap UID and GatewayClass %s association; oldUID=%s UID=%s labels=%v",
				profile.Name, defaultsUID, defaults.UID, defaults.Labels)
			return false, nil
		}
		return true, nil
	}))
}

func waitForGatewayListenerCondition(t *testing.T, gatewayName types.NamespacedName, listenerName string, conditions ...metav1.Condition) error {
	t.Helper()

	gateway := &gatewayapiv1.Gateway{}
	expected := gatewayListenerConditionMap(conditions...)
	current := map[string]string{}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, gatewayName, gateway); err != nil {
			t.Logf("failed to get gateway %s, retrying...", gatewayName.Name)
			return false, nil
		}

		for _, ls := range gateway.Status.Listeners {
			if string(ls.Name) == listenerName {
				current = gatewayListenerConditionMap(ls.Conditions...)
				return conditionsMatchExpected(expected, current), nil
			}
		}

		t.Logf("gateway %s's listener %s has not been updated with status, retrying...", gatewayName.Name, listenerName)
		return false, nil
	})

	if err != nil {
		return fmt.Errorf("Expected conditions: %v do not match\n Current conditions: %v", expected, current)
	}
	return err
}

func gatewayListenerConditionMap(conditions ...metav1.Condition) map[string]string {
	conds := map[string]string{}
	for _, cond := range conditions {
		conds[cond.Type] = string(cond.Status)
	}
	return conds
}

// waitForGatewayConditionAbsent waits for the given condition type to be
// removed from the Gateway's status.
func waitForGatewayConditionAbsent(t *testing.T, gatewayName types.NamespacedName, conditionType string) error {
	t.Helper()

	gateway := &gatewayapiv1.Gateway{}
	return wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, gatewayName, gateway); err != nil {
			t.Logf("failed to get gateway %s, retrying...", gatewayName.Name)
			return false, nil
		}
		return meta.FindStatusCondition(gateway.Status.Conditions, conditionType) == nil, nil
	})
}

// waitForGatewayListenerConditionAbsent waits for the given condition type to
// be removed from the given Gateway listener's status. It keeps polling while
// the listener has no status entry, so a missing entry is not mistaken for an
// absent condition.
func waitForGatewayListenerConditionAbsent(t *testing.T, gatewayName types.NamespacedName, listenerName string, conditionType string) error {
	t.Helper()

	gateway := &gatewayapiv1.Gateway{}
	return wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, gatewayName, gateway); err != nil {
			t.Logf("failed to get gateway %s, retrying...", gatewayName.Name)
			return false, nil
		}

		for _, ls := range gateway.Status.Listeners {
			if string(ls.Name) == listenerName {
				return meta.FindStatusCondition(ls.Conditions, conditionType) == nil, nil
			}
		}

		t.Logf("gateway %s's listener %s has not been updated with status, retrying...", gatewayName.Name, listenerName)
		return false, nil
	})
}

// assertClusterIPGatewayConditionsAbsent checks that the Gateway does not have
// the LoadBalancerReady and DNSReady conditions, which do not apply to ClusterIP
// Gateways, and that its listeners do not have the DNSReady condition.
func assertClusterIPGatewayConditionsAbsent(t *testing.T, gateway *gatewayapiv1.Gateway) {
	t.Helper()

	gatewayName := client.ObjectKeyFromObject(gateway)
	require.NoError(t, waitForGatewayConditionAbsent(t, gatewayName, operatorv1.LoadBalancerReadyIngressConditionType))
	require.NoError(t, waitForGatewayConditionAbsent(t, gatewayName, operatorv1.DNSReadyIngressConditionType))
	for _, listener := range gateway.Spec.Listeners {
		require.NoError(t, waitForGatewayListenerConditionAbsent(t, gatewayName, string(listener.Name), operatorv1.DNSReadyIngressConditionType))
	}
}

// expectedDnsRecord is used to represent a DNSRecord expectation key.
type expectedDnsRecord struct {
	dnsName     string
	gatewayName string
}

// dnsRecordExpectation describes the desired presence and publish state of a DNSRecord.
type dnsRecordExpectation struct {
	present   bool
	published bool
	// reason, when non-empty and published is false, must match the Published
	// condition Reason on at least one zone.
	reason string
}

func expectDNSRecordPublished() dnsRecordExpectation {
	return dnsRecordExpectation{present: true, published: true}
}

func expectDNSRecordAbsent() dnsRecordExpectation {
	return dnsRecordExpectation{present: false}
}

func expectDNSRecordUnpublished(reason string) dnsRecordExpectation {
	return dnsRecordExpectation{present: true, published: false, reason: reason}
}

// publishedDNSRecordExpectations builds Published=True expectations for every
// listener hostname on the given gateway.
func publishedDNSRecordExpectations(gateway testGateway) map[expectedDnsRecord]dnsRecordExpectation {
	expectations := make(map[expectedDnsRecord]dnsRecordExpectation, len(gateway.listeners))
	for _, listener := range gateway.listeners {
		if listener.hostname == nil || len(*listener.hostname) == 0 {
			continue
		}
		dnsName := *listener.hostname
		if !strings.HasSuffix(dnsName, ".") {
			dnsName += "."
		}
		expectations[expectedDnsRecord{dnsName: dnsName, gatewayName: gateway.gatewayName}] = expectDNSRecordPublished()
	}
	return expectations
}

type testGateway struct {
	gatewayName string
	namespace   string
	listeners   []testListener
}

type testListener struct {
	name     string
	hostname *string
}

// assertExpectedDNSRecords polls until the DNSRecords in the default operand namespace match the given expectations.
func assertExpectedDNSRecords(t *testing.T, expectations map[expectedDnsRecord]dnsRecordExpectation) error {
	t.Helper()

	var expectationsMet bool

	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, DefaultRetryTimeout, false, func(ctx context.Context) (bool, error) {
		// Only mark met after a successful evaluation of all expectations.
		expectationsMet = false

		dnsRecords := &v1.DNSRecordList{}
		if err := kclient.List(ctx, dnsRecords, client.InNamespace(operatorcontroller.DefaultOperandNamespace)); err != nil {
			t.Logf("failed to list DNSRecords: %v, retrying...", err)
			return false, nil
		}

		for exp, want := range expectations {
			found := false
			// Look for a DNSRecord that matches the expected gateway and DNS name.
			for _, record := range dnsRecords.Items {
				if record.Labels[operatorcontroller.GatewayNameLabelKey] != exp.gatewayName ||
					record.Spec.DNSName != exp.dnsName {
					continue
				}
				found = true

				if !want.present {
					t.Logf("DNSRecord %q (%s) found but should not be present.", record.Name, exp.dnsName)
					return false, nil
				}

				publishedTrue, publishedFalseMatchingReason := false, false
				for _, zone := range record.Status.Zones {
					for _, condition := range zone.Conditions {
						if condition.Type != v1.DNSRecordPublishedConditionType {
							continue
						}
						t.Logf("Found DNSRecord %q (%s) %s=%s reason=%s", record.Name, exp.dnsName, condition.Type, condition.Status, condition.Reason)
						switch condition.Status {
						case string(metav1.ConditionTrue):
							publishedTrue = true
						case string(metav1.ConditionFalse):
							if want.reason == "" || condition.Reason == want.reason {
								publishedFalseMatchingReason = true
							}
						}
					}
				}

				if want.published {
					if !publishedTrue {
						t.Logf("DNSRecord %q (%s) is expected to be published but is not; retrying...", record.Name, exp.dnsName)
						return false, nil
					}
				} else {
					if publishedTrue {
						t.Logf("DNSRecord %q (%s) is published but expected not to be; retrying...", record.Name, exp.dnsName)
						return false, nil
					}
					if !publishedFalseMatchingReason {
						t.Logf("DNSRecord %q (%s) is expected unpublished (reason=%q) but matching condition not found; retrying...", record.Name, exp.dnsName, want.reason)
						return false, nil
					}
				}
			}

			if want.present && !found {
				t.Logf("DNSRecord for hostname %q (gateway: %s) is expected to be present but was not found; retrying...", exp.dnsName, exp.gatewayName)
				return false, nil
			}
			if !want.present && found {
				t.Logf("DNSRecord for hostname %q (gateway: %s) is present but was expected to be absent; retrying...", exp.dnsName, exp.gatewayName)
				return false, nil
			}
		}
		// All expectations (including absences) are satisfied; succeed immediately
		// rather than burning the full timeout, which races a final List against a
		// cancelled poll context and can falsely fail.
		expectationsMet = true
		return true, nil
	})

	if !expectationsMet {
		return fmt.Errorf("failed to observe expected DNSRecords: %v", err)
	}
	return nil
}

// assertHttpRouteSuccessful checks if the http route was created and has parent conditions that indicate
// it was accepted successfully.  A parent is usually a gateway.  Returns an error not accepted and/or not resolved.
func assertHttpRouteSuccessful(t *testing.T, namespace, name string, gateway *gatewayapiv1.Gateway) (*gatewayapiv1.HTTPRoute, error) {
	t.Helper()

	if gateway == nil {
		return nil, errors.New("unable to validate httpRoute, no gateway available")
	}
	httproute := &gatewayapiv1.HTTPRoute{}
	nsName := types.NamespacedName{Namespace: namespace, Name: name}

	// Wait 1 minute for parent/s to update
	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, httproute); err != nil {
			t.Logf("Failed to get httproute %v: %v; retrying...", nsName, err)
			return false, nil
		}
		numParents := len(httproute.Status.Parents)
		if numParents == 0 {
			t.Logf("Found no parents in httproute %v with status %+v; retrying...", nsName, httproute.Status)
			return false, nil
		}
		t.Logf("Found httproute %v with %d parent/s; status: %+v", nsName, numParents, httproute.Status)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	acceptedConditionMsg := "no accepted parent conditions"
	resolvedRefConditionMsg := "no resolved ref parent conditions"
	accepted := false
	resolvedRefs := false

	// The http route must have at least one parent for which it is successful.
	// TODO - If it must be successful for all parents, this will need to change.
	for _, parent := range httproute.Status.Parents {
		// For each parent conditions should be true for both Accepted and ResolvedRefs
		for _, condition := range parent.Conditions {
			switch condition.Type {
			case string(gatewayapiv1.RouteConditionAccepted):
				acceptedConditionMsg = condition.Message
				if condition.Status == metav1.ConditionTrue {
					accepted = true
				}
			case string(gatewayapiv1.RouteConditionResolvedRefs):
				resolvedRefConditionMsg = condition.Message
				if condition.Status == metav1.ConditionTrue {
					resolvedRefs = true
				}
			}
		}
		// Check the results for each parent.
		switch {
		case !accepted && !resolvedRefs:
			return nil, fmt.Errorf("httpRoute %s/%s, parent %v/%v neither %v nor %v, last recorded status messages: %s, %s", namespace, name, parent.ParentRef.Namespace, parent.ParentRef.Name, gatewayapiv1.RouteConditionAccepted, gatewayapiv1.RouteConditionResolvedRefs, acceptedConditionMsg, resolvedRefConditionMsg)
		case !accepted:
			return nil, fmt.Errorf("httpRoute %s/%s, parent %v/%v not %v, last recorded status message: %s", namespace, name, parent.ParentRef.Namespace, parent.ParentRef.Name, gatewayapiv1.RouteConditionAccepted, acceptedConditionMsg)
		case !resolvedRefs:
			return nil, fmt.Errorf("httpRoute %s/%s, parent %v/%v not %v, last recorded status message: %s", namespace, name, parent.ParentRef.Namespace, parent.ParentRef.Name, gatewayapiv1.RouteConditionResolvedRefs, resolvedRefConditionMsg)
		}
	}

	t.Logf("Observed that all parents of httproute %v report accepted and resolved; status: %+v", nsName, httproute.Status)

	return httproute, nil
}

// assertHttpRouteConnection checks if the http route of the given name replies successfully,
// and returns an error if not
func assertHttpRouteConnection(t *testing.T, hostname string, gateway *gatewayapiv1.Gateway) error {
	domain := ""

	// Get gateway listener hostname to use for dnsRecord.
	if len(gateway.Spec.Listeners) > 0 {
		if gateway.Spec.Listeners[0].Hostname != nil && len(string(*gateway.Spec.Listeners[0].Hostname)) > 0 {
			domain = string(*gateway.Spec.Listeners[0].Hostname)
			if !strings.HasSuffix(domain, ".") {
				domain = domain + "."
			}
		}
	}

	managedDns := isDNSManagementSupported(t)

	// On-prem platforms the DNS may not be managed, so we cannot check if it is available
	if managedDns {
		// Obtain the standard formatting of the dnsRecord.
		dnsRecordName := operatorcontroller.GatewayDNSRecordName(gateway, domain)
		t.Logf("Making sure DNSRecord %v for domain %q is ready to use...", dnsRecordName, domain)
		if err := assertDNSRecord(t, dnsRecordName); err != nil {
			return err
		}
		// Make sure the hostname resolves first.  If it doesn't, the test fails.
		assertDNSResolution(t, hostname)
	}

	// This is currently for an HTTP test, no TLS config required.
	transport := &http.Transport{}

	if !managedDns {
		if len(gateway.Status.Addresses) == 0 ||
			gateway.Status.Addresses[0].Type == nil ||
			*gateway.Status.Addresses[0].Type != gatewayapiv1.IPAddressType ||
			gateway.Status.Addresses[0].Value == "" {
			t.Fatalf("gateway test without managed DNS needs at least one address status set, got %v", gateway.Status.Addresses)
		}

		targetIP := gateway.Status.Addresses[0].Value
		dialer := &net.Dialer{
			Timeout: 15 * time.Second,
		}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}

			destination := net.JoinHostPort(targetIP, port)
			return dialer.DialContext(ctx, network, destination)
		}
	}

	// Create the http client to check the header.
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
	}

	var (
		statusCode int
		body       string
		headers    http.Header
	)
	t.Logf("Probing %s...", hostname)
	if err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		var err error
		statusCode, headers, body, err = getHTTPResponse(client, hostname)
		if err != nil {
			t.Logf("GET %s failed: %v, retrying...", hostname, err)
			return false, nil
		}
		if statusCode != http.StatusOK {
			t.Logf("GET %s failed: status %v, expected %v, retrying...", hostname, statusCode, http.StatusOK)
			return false, nil // retry on 503 as pod/service may not be ready
		}
		t.Logf("Request to %s was successful", hostname)
		return true, nil

	}); err != nil {
		if statusCode != 0 {
			t.Log("Response headers for most recent request:", headers)
			t.Log("Reponse body for most recent request:", body)
		}
		t.Fatalf("Error connecting to %s: %v", hostname, err)
	}

	return nil
}

// assertHttpRouteListenerSetConnection checks that an HTTPS request for the
// ListenerSet hostname reaches the parent Gateway load balancer and returns
// successfully from the HTTPRoute backend.
func assertHttpRouteListenerSetConnection(t *testing.T, hostname string, gateway *gatewayapiv1.Gateway) error {
	t.Helper()

	loadBalancerAddresses := waitForGatewayLoadBalancerAddresses(t, gateway)
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			ServerName:         hostname,
			InsecureSkipVerify: true,
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, loadBalancerAddress := range loadBalancerAddresses {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(loadBalancerAddress, port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
	}

	var (
		statusCode int
		body       string
	)
	t.Logf("Probing ListenerSet HTTPRoute %s...", hostname)
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostname, nil)
		if err != nil {
			return false, err
		}
		response, err := client.Do(request)
		if err != nil {
			t.Logf("GET https://%s failed: %v; retrying...", hostname, err)
			return false, nil
		}
		responseBody, err := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		if err != nil {
			return false, fmt.Errorf("failed to read response from https://%s: %w", hostname, err)
		}
		if closeErr != nil {
			return false, fmt.Errorf("failed to close response from https://%s: %w", hostname, closeErr)
		}

		statusCode = response.StatusCode
		body = string(responseBody)
		if statusCode != http.StatusOK {
			t.Logf("GET https://%s failed: status %v, expected %v; retrying...", hostname, statusCode, http.StatusOK)
			return false, nil
		}
		t.Logf("Request to ListenerSet HTTPRoute %s was successful", hostname)
		return true, nil
	}); err != nil {
		if statusCode != 0 {
			t.Log("Response body for most recent request:", body)
		}
		return fmt.Errorf("failed to connect to ListenerSet HTTPRoute %s: %w", hostname, err)
	}
	return nil
}

// Wait and check that the dns name resolves first, and return its addresses.
// dnsResolutionTimeout is 10 minutes.
func assertDNSResolution(t *testing.T, hostname string) []string {
	if net.ParseIP(hostname) != nil {
		return []string{hostname}
	}

	var addrs []string

	if err := wait.PollUntilContextTimeout(t.Context(), 10*time.Second, dnsResolutionTimeout, false, func(ctx context.Context) (bool, error) {
		var err error

		addrs, err = net.DefaultResolver.LookupHost(ctx, hostname)
		if err != nil {
			t.Logf("%v waiting for HTTP route name %s to resolve (%v)", time.Now(), hostname, err)
			return false, nil
		}
		return len(addrs) > 0, nil
	}); err != nil {
		t.Fatalf("Failed to resolve host name %s: %v", hostname, err)
	}
	t.Logf("Hostname %v resolved to these addresses: %v", hostname, addrs)
	return addrs
}

func containsAny(candidates, values []string) bool {
	for _, candidate := range candidates {
		if slices.Contains(values, candidate) {
			return true
		}
	}
	return false
}

func getHTTPResponse(client *http.Client, name string) (int, http.Header, string, error) {
	// Send the HTTP request.
	response, err := client.Get("http://" + name)
	if err != nil {
		return 0, nil, "", fmt.Errorf("GET %s failed: %v", name, err)
	}

	// Close response body.
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, nil, "", fmt.Errorf("failed to read response body: %w", err)
	}

	return response.StatusCode, response.Header, string(body), nil
}

// assertCatalogSource checks if the CatalogSource of the given name exists,
// and returns an error if not.
func assertCatalogSource(t *testing.T, namespace, csName string) error {
	t.Helper()
	catalogSource := &operatorsv1alpha1.CatalogSource{}
	nsName := types.NamespacedName{Namespace: namespace, Name: csName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, catalogSource); err != nil {
			t.Logf("Failed to get CatalogSource %s: %v.  Retrying...", csName, err)
			return false, nil
		}
		if catalogSource.Status.GRPCConnectionState != nil && catalogSource.Status.GRPCConnectionState.LastObservedState == "READY" {
			t.Logf("Found CatalogSource %s with last observed state: %s", catalogSource.Name, catalogSource.Status.GRPCConnectionState.LastObservedState)
			return true, nil
		}
		t.Logf("Found CatalogSource %s but could not determine last observed state.  Retrying...", catalogSource.Name)
		return false, nil
	})
	return err
}

// assertIstio checks if the Istio exists in a ready state,
// and returns an error if not.
func assertIstio(t *testing.T) error {
	t.Helper()
	istio := &sailv1.Istio{}
	nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: openshiftIstioName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 3*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, istio); err != nil {
			t.Logf("Failed to get Istio %s/%s: %v.  Retrying...", nsName.Namespace, nsName.Name, err)
			return false, nil
		}
		if istio.Status.GetCondition(sailv1.IstioConditionReady).Status == metav1.ConditionTrue {
			t.Logf("Found Istio %s/%s, and it reports ready", istio.Namespace, istio.Name)
			return true, nil
		}
		t.Logf("Found Istio %s/%s, but it isn't ready.  Retrying...", istio.Namespace, istio.Name)
		return false, nil
	})
	return err
}

// assertNoIstio verifies that no Istio CR exists
// and returns an error if one is found.
func assertNoIstio(t *testing.T) error {
	t.Helper()
	istio := &sailv1.Istio{}
	nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: openshiftIstioName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, istio); err != nil {
			if kerrors.IsNotFound(err) {
				t.Logf("Verified that Istio %s/%s does not exist (as expected)", nsName.Namespace, nsName.Name)
				return true, nil
			}
			if meta.IsNoMatchError(err) {
				t.Logf("Verified that Istio CRD does not exist (Sail Library mode)")
				return true, nil
			}
			t.Logf("Got unexpected error when checking for Istio %s/%s: %v.  Retrying...", nsName.Namespace, nsName.Name, err)
			return false, nil
		}
		t.Logf("Found Istio %s/%s, but it should not exist", istio.Namespace, istio.Name)
		return false, fmt.Errorf("Istio %s/%s should not exist in Sail Library mode", istio.Namespace, istio.Name)
	})
	return err
}

// deleteExistingIstio deletes if the Istio exists and returns an error if not.
func deleteExistingIstio(t *testing.T) error {
	t.Helper()
	existingIstio := &sailv1.Istio{}
	newIstio := &sailv1.Istio{}
	nsName := types.NamespacedName{Namespace: operatorcontroller.DefaultOperandNamespace, Name: openshiftIstioName}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, existingIstio); err != nil {
			t.Logf("Failed to get Istio %s: %v", nsName.Name, err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("timed out getting Istio %s: %w", nsName.Name, err)
	}
	t.Logf("Deleting Istio %s...", existingIstio.Name)
	err = kclient.Delete(context.Background(), existingIstio)
	if err != nil {
		t.Errorf("Failed to delete Istio %s: %v", nsName.Name, err)
		return err
	}
	err = wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, newIstio); err != nil {
			if kerrors.IsNotFound(err) {
				return true, nil
			}
			t.Logf("Got unexpected error when trying to get Istio %s after deletion: %v", nsName.Name, err)
			return false, nil
		}
		// Compare the UID to determine whether it is the same object
		// or whether it is a new one with the same name.
		if newIstio.UID != existingIstio.UID {
			t.Logf("Istio %s has been recreated (old UID: %v, new UID: %v)", nsName.Name, existingIstio.UID, newIstio.UID)
			return true, nil
		}
		t.Logf("Istio %s still exists (UID: %v)", nsName.Name, existingIstio.UID)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("Timed out waiting for Istio %s to be deleted: %v", nsName.Name, err)
	}
	t.Logf("Deleted Istio %s", nsName.Name)
	return nil
}

// assertGatewayClassFinalizer verifies that the GatewayClass has the expected
// sail library finalizer and returns an error if not.
func assertGatewayClassFinalizer(t *testing.T, name string) error {
	t.Helper()
	gwc := &gatewayapiv1.GatewayClass{}
	nsName := types.NamespacedName{Namespace: "", Name: name}
	expectedFinalizer := "openshift.io/ingress-operator-sail-finalizer"

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, gwc); err != nil {
			t.Logf("Failed to get GatewayClass %s: %v; retrying...", name, err)
			return false, nil
		}
		for _, finalizer := range gwc.Finalizers {
			if finalizer == expectedFinalizer {
				t.Logf("Verified that GatewayClass %s has finalizer %s", name, expectedFinalizer)
				return true, nil
			}
		}
		t.Logf("GatewayClass %s does not have expected finalizer %s; retrying...", name, expectedFinalizer)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("GatewayClass %s does not have expected finalizer %s", name, expectedFinalizer)
	}
	return nil
}

// assertGatewayClassConditions verifies that the GatewayClass has the expected
// ControllerInstalled and CRDsReady conditions and returns an error if not.
func assertGatewayClassConditions(t *testing.T, name string) error {
	t.Helper()
	gwc := &gatewayapiv1.GatewayClass{}
	nsName := types.NamespacedName{Namespace: "", Name: name}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, DefaultRetryTimeout, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, gwc); err != nil {
			t.Logf("Failed to get GatewayClass %s: %v; retrying...", name, err)
			return false, nil
		}

		controllerInstalledFound := meta.IsStatusConditionTrue(gwc.Status.Conditions, "ControllerInstalled")
		crdsReadyFound := meta.IsStatusConditionTrue(gwc.Status.Conditions, "CRDsReady")
		if controllerInstalledFound && crdsReadyFound {
			t.Logf("Verified that GatewayClass %s has required conditions (ControllerInstalled: %v, CRDsReady: %v)",
				name, controllerInstalledFound, crdsReadyFound)
			return true, nil
		}

		t.Logf("GatewayClass %s does not yet have all required conditions (ControllerInstalled: %v, CRDsReady: %v); retrying...",
			name, controllerInstalledFound, crdsReadyFound)
		return false, nil
	})
	if err != nil {
		t.Logf("Last observed GatewayClass:\n%s", util.ToYaml(gwc))
		return fmt.Errorf("GatewayClass %s does not have expected conditions", name)
	}
	return nil
}

// waitForGatewayClassCondition waits for a GatewayClass condition to report the
// given status and reason for the GatewayClass's current generation within timeout.
func waitForGatewayClassCondition(t *testing.T, name string, timeout time.Duration, condition metav1.Condition) error {
	t.Helper()
	key := types.NamespacedName{Name: name}
	var current *metav1.Condition

	err := wait.PollUntilContextTimeout(t.Context(), time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		gatewayClass := &gatewayapiv1.GatewayClass{}
		if err := kclient.Get(ctx, key, gatewayClass); err != nil {
			t.Logf("failed to get GatewayClass %s, retrying: %v", name, err)
			return false, nil
		}
		current = meta.FindStatusCondition(gatewayClass.Status.Conditions, condition.Type)
		if current == nil ||
			current.Status != condition.Status ||
			current.Reason != condition.Reason ||
			current.ObservedGeneration != gatewayClass.Generation {
			t.Logf("waiting for GatewayClass %s condition %s=%s/%s at generation %d; got %+v",
				name, condition.Type, condition.Status, condition.Reason, gatewayClass.Generation, current)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("GatewayClass %s condition %s did not reach %s/%s (last observed: %+v): %w",
			name, condition.Type, condition.Status, condition.Reason, current, err)
	}
	return nil
}

// assertGatewayClassDeleted verifies that the GatewayClass has been deleted.
func assertGatewayClassDeleted(t *testing.T, name string) error {
	t.Helper()
	gwc := &gatewayapiv1.GatewayClass{}
	nsName := types.NamespacedName{Namespace: "", Name: name}

	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 1*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, nsName, gwc); err != nil {
			if kerrors.IsNotFound(err) {
				t.Logf("Verified that GatewayClass %s has been deleted", name)
				return true, nil
			}
			t.Logf("Error checking for GatewayClass: %v, retrying...", err)
			return false, nil
		}
		t.Logf("GatewayClass %s still exists (DeletionTimestamp: %v, Finalizers: %v), waiting for deletion...",
			gwc.Name, gwc.DeletionTimestamp, gwc.Finalizers)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("GatewayClass %s was not deleted within timeout", name)
	}
	return nil
}

// assertDNSRecord checks to make sure a DNSRecord exists in a published state,
// and returns an error if not.
func assertDNSRecord(t *testing.T, recordName types.NamespacedName) error {
	t.Helper()
	dnsRecord := &v1.DNSRecord{}

	err := wait.PollUntilContextTimeout(t.Context(), 10*time.Second, 10*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, recordName, dnsRecord); err != nil {
			t.Logf("[%s] Failed to get DNSRecord %v: %v; retrying...", time.Now().Format(time.DateTime), recordName, err)
			return false, nil
		}
		// Determine the current state of the DNSRecord.
		reason := "missing published condition"
		if len(dnsRecord.Status.Zones) > 0 {
			for _, zone := range dnsRecord.Status.Zones {
				for _, condition := range zone.Conditions {
					if condition.Type == v1.DNSRecordPublishedConditionType {
						reason = "unexpected published condition value"
						if condition.Status == string(metav1.ConditionTrue) {
							t.Logf("[%s] Found DNSRecord %v %s=%s", time.Now().Format(time.DateTime), recordName, condition.Type, condition.Status)
							return true, nil
						}
					}
				}
			}
		} else {
			reason = "missing zones"
		}
		t.Logf("[%s] Found DNSRecord %v but could not determine its readiness due to %s; retrying...", time.Now().Format(time.DateTime), recordName, reason)
		return false, nil
	})
	return err
}

// assertVAP checks if the ValidatingAdmissionPolicy of the given name exists, and returns an error if not.
func assertVAP(t *testing.T, name string) error {
	t.Helper()
	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	// Re-creation of VAP by the ingress operator can take some time.
	// Use a large timeout of 5 minutes to avoid flakes.
	return wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, types.NamespacedName{Name: name}, vap); err != nil {
			t.Logf("failed to get vap %q: %v, retrying...", name, err)
			return false, nil
		}
		t.Logf("found vap %q", name)
		return true, nil
	})
}

// assertAdmissionPolicyRecreated deletes the Gateway API admission policy and
// binding and waits for both to be recreated with new UIDs while CIO is running.
func assertAdmissionPolicyRecreated(t *testing.T) error {
	t.Helper()
	name := types.NamespacedName{Name: gwapiCRDVAPName}
	originals := []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicy{},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{},
	}
	for _, original := range originals {
		if err := kclient.Get(context.Background(), name, original); err != nil {
			return fmt.Errorf("failed to get %T %q: %w", original, name, err)
		}
		if original.GetUID() == "" {
			return fmt.Errorf("%T %q has no UID", original, name)
		}
	}
	for _, original := range originals {
		if err := kclient.Delete(context.Background(), original); err != nil {
			return fmt.Errorf("failed to delete %T %q: %w", original, name, err)
		}
	}
	err := wait.PollUntilContextTimeout(context.Background(), time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		recreated := []client.Object{
			&admissionregistrationv1.ValidatingAdmissionPolicy{},
			&admissionregistrationv1.ValidatingAdmissionPolicyBinding{},
		}
		for index, current := range recreated {
			if err := kclient.Get(ctx, name, current); err != nil {
				t.Logf("failed to get %T %q: %v, retrying...", current, name, err)
				return false, nil
			}
			if current.GetUID() == "" || current.GetUID() == originals[index].GetUID() || current.GetDeletionTimestamp() != nil {
				t.Logf("waiting for %T %q to be recreated", current, name)
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("failed to verify admission policy and binding %q recreation: %w", name, err)
	}
	t.Logf("admission policy and binding %q recreated", name)
	return nil
}

// scaleDeployment scales the deployment with the given name to the specified number of replicas.
func scaleDeployment(t *testing.T, namespace, name string, replicas int32) error {
	t.Helper()

	nsName := types.NamespacedName{Namespace: namespace, Name: name}
	return wait.PollUntilContextTimeout(context.Background(), 2*time.Second, DefaultRetryTimeout, false, func(ctx context.Context) (bool, error) {
		depl := &appsv1.Deployment{}
		if err := kclient.Get(ctx, nsName, depl); err != nil {
			t.Logf("failed to get deployment %q: %v, retrying...", nsName, err)
			return false, nil
		}
		if *depl.Spec.Replicas != replicas {
			depl.Spec.Replicas = &replicas
			if err := kclient.Update(ctx, depl); err != nil {
				t.Logf("failed to update deployment %q: %v, retrying...", nsName, err)
				return false, nil
			}
			t.Logf("scaled deployment %q to %d replica(s)", nsName, replicas)
		}
		if depl.Status.AvailableReplicas != replicas {
			t.Logf("deployment %q expected to have %d available replica(s) but got %d, retrying...", nsName, replicas, depl.Status.AvailableReplicas)
			return false, nil
		}
		t.Logf("deployment %q has %d available replica(s)", nsName, replicas)
		return true, nil
	})
}

// gatewayAPICRDClient uses authorized service-account impersonation for test-only
// CRD mutations without removing admission protection or stopping CIO. It includes
// system:masters for RBAC and topology-required pod/node extras for admission;
// the impersonated extras are not a real pod-bound token.
func gatewayAPICRDClient(t *testing.T) client.Client {
	t.Helper()
	kubeConfig, err := config.GetConfig()
	if err != nil {
		t.Fatalf("failed to get kube config: %v", err)
	}
	kubeConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:openshift-ingress-operator:ingress-operator",
		Groups:   []string{"system:masters"},
	}
	skipPodBound := infraConfig.Status.ControlPlaneTopology == configv1.ExternalTopologyMode ||
		(infraConfig.Status.PlatformStatus != nil && infraConfig.Status.PlatformStatus.Type == configv1.IBMCloudPlatformType)
	if !skipPodBound {
		pods := &corev1.PodList{}
		if err := kclient.List(context.Background(), pods, client.InNamespace(operatorcontroller.DefaultOperatorNamespace), client.MatchingLabels{"name": "ingress-operator"}); err != nil {
			t.Fatalf("failed to list ingress operator pods: %v", err)
		}
		for _, pod := range pods.Items {
			if pod.Spec.ServiceAccountName != "ingress-operator" || pod.Spec.NodeName == "" || pod.DeletionTimestamp != nil {
				continue
			}
			kubeConfig.Impersonate.Extra = map[string][]string{
				"authentication.kubernetes.io/node-name": {pod.Spec.NodeName},
				"authentication.kubernetes.io/pod-name":  {pod.Name},
			}
			break
		}
		if kubeConfig.Impersonate.Extra == nil {
			t.Fatal("no scheduled ingress operator pod found")
		}
	}
	crdClient, err := operatorclient.NewClient(kubeConfig)
	if err != nil {
		t.Fatalf("failed to create CRD client: %v", err)
	}
	return crdClient
}

func eventuallyClusterRoleContainsAggregatedPolicies(t *testing.T, destClusterRoleName, srcClusterRoleName string) error {
	t.Helper()

	return wait.PollImmediate(time.Second, timeout, func() (bool, error) {
		var destClusterRole rbacv1.ClusterRole
		if err := kclient.Get(context.Background(), types.NamespacedName{Name: destClusterRoleName}, &destClusterRole); err != nil {
			t.Logf("Failed to get destination ClusterRole %s; retrying...: %v", destClusterRoleName, err)
			return false, nil
		}

		var srcClusterRole rbacv1.ClusterRole
		if err := kclient.Get(context.Background(), types.NamespacedName{Name: srcClusterRoleName}, &srcClusterRole); err != nil {
			t.Logf("Failed to get source ClusterRole %s: %v; retrying...", srcClusterRoleName, err)
			return false, nil
		}

		if len(destClusterRole.Rules) == 0 {
			return false, fmt.Errorf("ClusterRole %s unexpectedly had no PolicyRules set", destClusterRoleName)
		}

		if len(srcClusterRole.Rules) == 0 {
			return false, fmt.Errorf("ClusterRole %s unexpectedly had no PolicyRules set", srcClusterRoleName)
		}

		if containsPolicyRules(destClusterRole.Rules, srcClusterRole.Rules) {
			t.Logf("ClusterRole %s aggregated all rules from %s", destClusterRoleName, srcClusterRoleName)
			return true, nil
		}

		return false, nil
	})
}

func assertAllGatewayAPICRDsCovered(t *testing.T, wantCRDs []string) {
	t.Helper()
	haveCRDs := &apiextensionsv1.CustomResourceDefinitionList{}
	require.NoError(t, kclient.List(t.Context(), haveCRDs), "failed to list CRDs")
	var extraCRDs []string
	for _, crd := range haveCRDs.Items {
		if crd.Spec.Group == "gateway.networking.k8s.io" {
			if !slices.Contains(wantCRDs, crd.Name) {
				extraCRDs = append(extraCRDs, crd.Name)
			}
		}
	}
	assert.Len(t, extraCRDs, 0, "Gateway API CRDs installed but not tested: %q", extraCRDs)
}

func assertClusterRoleCoversGatewayAPICRDs(t *testing.T, clusterRoleName string) {
	t.Helper()

	var clusterRole rbacv1.ClusterRole
	err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, types.NamespacedName{Name: clusterRoleName}, &clusterRole); err != nil {
			t.Logf("failed to get ClusterRole %s: %v; retrying...", clusterRoleName, err)
			return false, nil
		}
		return true, nil
	})
	require.NoError(t, err, "failed to get ClusterRole %s", clusterRoleName)

	var roleResources []string
	for _, rule := range clusterRole.Rules {
		if slices.Contains(rule.APIGroups, "gateway.networking.k8s.io") {
			for _, res := range rule.Resources {
				require.NotEqual(t, "*", res, "ClusterRole %s uses wildcard resource for gateway.networking.k8s.io; expected explicit resource names", clusterRoleName)
				// Skip subresources (e.g. gatewayclasses/status) since
				// we are only checking top-level resource coverage.
				if !strings.Contains(res, "/") {
					roleResources = append(roleResources, res)
				}
			}
		}
	}

	crdList := &apiextensionsv1.CustomResourceDefinitionList{}
	require.NoError(t, kclient.List(t.Context(), crdList), "failed to list CRDs")
	for _, crd := range crdList.Items {
		// Cluster-scoped CRDs (e.g. GatewayClass) use separate RBAC and
		// are not expected in namespace-scoped aggregated ClusterRoles.
		if crd.Spec.Group == "gateway.networking.k8s.io" && crd.Spec.Scope == apiextensionsv1.NamespaceScoped {
			assert.Contains(t, roleResources, crd.Spec.Names.Plural,
				"ClusterRole %s missing rule for Gateway API resource %q (CRD %s)", clusterRoleName, crd.Spec.Names.Plural, crd.Name)
		}
	}
}

func containsPolicyRules(destRules, srcRules []rbacv1.PolicyRule) bool {
	for _, srcRule := range srcRules {
		if !slices.ContainsFunc(destRules, func(destRule rbacv1.PolicyRule) bool {
			return cmp.Equal(destRule, srcRule)
		}) {
			return false
		}
	}

	return true
}

// updateGatewaySpecWithRetry gets a fresh copy
// of the named gateway object, calls mutateSpecFn() where
// callers can modify fields of the spec, and then updates the gateway
// object. If there is any error during get or update, it will log
// and retry
func updateGatewaySpecWithRetry(t *testing.T, name types.NamespacedName, timeout time.Duration, mutateSpecFn func(*gatewayapiv1.GatewaySpec)) error {
	gw := gatewayapiv1.Gateway{}
	return wait.PollUntilContextTimeout(context.Background(), 1*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, name, &gw); err != nil {
			t.Logf("error getting gateway resource %v: %v, retrying...", name, err)
			return false, nil
		}
		mutateSpecFn(&gw.Spec)
		if err := kclient.Update(ctx, &gw); err != nil {
			t.Logf("error when updating gateway spec %v: %v, retrying...", name, err)
			return false, nil
		}
		return true, nil
	})
}

func buildBackendTLSPolicy(name, namespace, targetServiceName, configMapName, hostname string) *gatewayapiv1.BackendTLSPolicy {
	return &gatewayapiv1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayapiv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayapiv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayapiv1.LocalPolicyTargetReference{
					Group: "",
					Kind:  "Service",
					Name:  gatewayapiv1.ObjectName(targetServiceName),
				},
			}},
			Validation: gatewayapiv1.BackendTLSPolicyValidation{
				CACertificateRefs: []gatewayapiv1.LocalObjectReference{{
					Group: "",
					Kind:  "ConfigMap",
					Name:  gatewayapiv1.ObjectName(configMapName),
				}},
				Hostname: gatewayapiv1.PreciseHostname(hostname),
			},
		},
	}
}

// createBackendTLSPolicy creates the prerequisite Service and ConfigMap, then
// creates a BackendTLSPolicy and verifies it can be retrieved from the API server.
func createBackendTLSPolicy(t *testing.T, ns *corev1.Namespace) {
	t.Helper()
	ctx := t.Context()

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "btlspolicy-target-svc",
			Namespace: ns.Name,
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				Name:     "https",
				Port:     443,
				Protocol: corev1.ProtocolTCP,
			}},
			Selector: map[string]string{"app": "btlspolicy-target"},
		},
	}
	require.NoError(t, createWithRetryOnError(t, ctx, svc, DefaultRetryTimeout), "failed to create target service")

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "btlspolicy-ca-cert",
			Namespace: ns.Name,
		},
		Data: map[string]string{
			"ca.crt": "placeholder-ca-cert-data",
		},
	}
	require.NoError(t, createWithRetryOnError(t, ctx, cm, DefaultRetryTimeout), "failed to create CA cert configmap")

	btlsPolicy := buildBackendTLSPolicy("test-btlspolicy", ns.Name, svc.Name, cm.Name, "backend.example.com")
	require.NoError(t, createWithRetryOnError(t, ctx, btlsPolicy, DefaultRetryTimeout), "failed to create BackendTLSPolicy")

	retrieved := &gatewayapiv1.BackendTLSPolicy{}
	require.NoError(t, kclient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: "test-btlspolicy"}, retrieved), "failed to get created BackendTLSPolicy")
	t.Logf("successfully created and retrieved BackendTLSPolicy %s/%s", retrieved.Namespace, retrieved.Name)
}

func buildReferenceGrantUnstructured(name, namespace, version string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "gateway.networking.k8s.io/" + version,
			"kind":       "ReferenceGrant",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
			"spec": map[string]interface{}{
				"from": []interface{}{
					map[string]interface{}{
						"group":     "gateway.networking.k8s.io",
						"kind":      "HTTPRoute",
						"namespace": namespace,
					},
				},
				"to": []interface{}{
					map[string]interface{}{
						"group": "",
						"kind":  "Service",
					},
				},
			},
		},
	}
}

// referenceGrantStorageVersion returns the storage version of the ReferenceGrant
// CRD so we can build unstructured objects with the correct apiVersion rather
// than hardcoding v1beta1, which may change as the API graduates.
func referenceGrantStorageVersion(t *testing.T) string {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, kclient.Get(t.Context(),
		types.NamespacedName{Name: "referencegrants.gateway.networking.k8s.io"}, crd),
		"failed to get ReferenceGrant CRD")
	for _, v := range crd.Spec.Versions {
		if v.Storage {
			return v.Name
		}
	}
	return "v1beta1"
}

// buildTCPGatewayWithListener builds a Gateway with a TCP listener on the given
// port and a dummy HTTP listener with a hostname so DNS is provisioned for the Gateway.
func buildTCPGatewayWithListener(name, namespace, gcName, hostname string, port gatewayapiv1.PortNumber) *gatewayapiv1.Gateway {
	fromNamespace := gatewayapiv1.FromNamespaces(allNamespaces)
	allowedRoutes := gatewayapiv1.AllowedRoutes{
		Namespaces: &gatewayapiv1.RouteNamespaces{From: &fromNamespace},
	}
	return &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gcName),
			Listeners: []gatewayapiv1.Listener{
				{
					Name:     "http",
					Hostname: ptr.To(gatewayapiv1.Hostname(hostname)),
					Port:     80,
					Protocol: gatewayapiv1.HTTPProtocolType,
				},
				{
					Name:          "tcp",
					Port:          port,
					Protocol:      gatewayapiv1.TCPProtocolType,
					AllowedRoutes: &allowedRoutes,
				},
			},
		},
	}
}

// buildTCPRoute builds a typed TCPRoute that attaches to the given gateway and
// forwards to a Service backend.
func buildTCPRoute(name, namespace, gatewayName, gatewayNamespace, backendName, backendNamespace string, backendPort int32) *gatewayapiv1.TCPRoute {
	gwNS := gatewayapiv1.Namespace(gatewayNamespace)
	backendNS := gatewayapiv1.Namespace(backendNamespace)
	return &gatewayapiv1.TCPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayapiv1.TCPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{{
					Name:      gatewayapiv1.ObjectName(gatewayName),
					Namespace: &gwNS,
				}},
			},
			Rules: []gatewayapiv1.TCPRouteRule{{
				BackendRefs: []gatewayapiv1.BackendRef{{
					BackendObjectReference: gatewayapiv1.BackendObjectReference{
						Name:      gatewayapiv1.ObjectName(backendName),
						Namespace: &backendNS,
						Port:      ptr.To(gatewayapiv1.PortNumber(backendPort)),
					},
				}},
			}},
		},
	}
}

// assertTCPRouteCondition polls until the named TCPRoute has the expected
// condition on the given parent gateway, or until the timeout elapses.
func assertTCPRouteCondition(t *testing.T, routeNN, gwNN types.NamespacedName, condType string, condStatus metav1.ConditionStatus, reason string, timeout time.Duration) {
	t.Helper()
	route := &gatewayapiv1.TCPRoute{}
	if err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, routeNN, route); err != nil {
			t.Logf("failed to get TCPRoute %v: %v; retrying...", routeNN, err)
			return false, nil
		}
		if len(route.Status.Parents) == 0 {
			t.Logf("TCPRoute %v: no parent status for gateway %v yet", routeNN, gwNN)
			return false, nil
		}
		for _, p := range route.Status.Parents {
			if string(p.ParentRef.Name) != gwNN.Name {
				continue
			}
			// Per Gateway API spec, an omitted namespace defaults to the route's
			// own namespace, not the gateway's namespace.
			parentNS := routeNN.Namespace
			if p.ParentRef.Namespace != nil {
				parentNS = string(*p.ParentRef.Namespace)
			}
			if parentNS != gwNN.Namespace {
				continue
			}
			c := meta.FindStatusCondition(p.Conditions, condType)
			if c == nil {
				t.Logf("TCPRoute %v: parent %v has no %q condition yet", routeNN, gwNN, condType)
				return false, nil
			}
			if c.ObservedGeneration != route.Generation {
				t.Logf("TCPRoute %v: condition %q observedGeneration %d != generation %d; retrying...", routeNN, condType, c.ObservedGeneration, route.Generation)
				return false, nil
			}
			if c.Status != condStatus {
				t.Logf("TCPRoute %v: condition %q is %v (want %v), reason=%q", routeNN, condType, c.Status, condStatus, c.Reason)
				return false, nil
			}
			if reason != "" && c.Reason != reason {
				t.Logf("TCPRoute %v: condition %q has reason %q (want %q)", routeNN, condType, c.Reason, reason)
				return false, nil
			}
			return true, nil
		}
		t.Logf("TCPRoute %v: no matching parent for gateway %v in status", routeNN, gwNN)
		return false, nil
	}); err != nil {
		t.Logf("Last observed TCPRoute:\n%s", util.ToYaml(route))
		t.Fatalf("TCPRoute %v did not reach condition %q=%v (reason=%q) within %v: %v", routeNN, condType, condStatus, reason, timeout, err)
	}
}

// assertTCPEchoTraffic dials each gateway address on the given port and
// verifies that the socat echo backend returns an HTTP/1.0 200 response,
// proving traffic flows end-to-end through the TCPRoute.
func assertTCPEchoTraffic(t *testing.T, addresses []string, port int, timeout time.Duration) {
	t.Helper()
	require.NotEmpty(t, addresses, "no gateway addresses to dial")
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	for _, address := range addresses {
		assertDNSResolution(t, address)
		addr := net.JoinHostPort(address, strconv.Itoa(port))
		if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			if err != nil {
				t.Logf("TCP dial %s: %v; retrying...", addr, err)
				return false, nil
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Logf("TCP SetDeadline %s: %v; retrying...", addr, err)
				return false, nil
			}
			if _, err := fmt.Fprintf(conn, "GET / HTTP/1.0\r\n\r\n"); err != nil {
				t.Logf("TCP write to %s: %v; retrying...", addr, err)
				return false, nil
			}
			response, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				t.Logf("TCP read from %s: %v; retrying...", addr, err)
				return false, nil
			}
			if !strings.HasPrefix(response, "HTTP/1.0 200") {
				t.Logf("TCP response from %s: %q; retrying...", addr, response)
				return false, nil
			}
			return true, nil
		}); err != nil {
			t.Errorf("TCP traffic through gateway %s did not succeed within %v: %v", addr, timeout, err)
		}
	}
}

// buildReferenceGrantForTCPRoute builds a ReferenceGrant in backendNamespace
// that permits TCPRoutes from routeNamespace to reference Services in backendNamespace.
func buildReferenceGrantForTCPRoute(name, routeNamespace, backendNamespace string) *gatewayapiv1.ReferenceGrant {
	return &gatewayapiv1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: backendNamespace,
		},
		Spec: gatewayapiv1.ReferenceGrantSpec{
			From: []gatewayapiv1.ReferenceGrantFrom{{
				Group:     gatewayapiv1.GroupName,
				Kind:      "TCPRoute",
				Namespace: gatewayapiv1.Namespace(routeNamespace),
			}},
			To: []gatewayapiv1.ReferenceGrantTo{{
				Group: "",
				Kind:  "Service",
			}},
		},
	}
}

// createReferenceGrant creates a ReferenceGrant using unstructured objects (since
// the Go type lives in v1beta1 which is not vendored) and verifies it can be
// retrieved from the API server. The version is determined dynamically from the
// CRD to avoid hardcoding v1beta1 across a Gateway API upgrade.
func createReferenceGrant(t *testing.T, ns *corev1.Namespace) {
	t.Helper()
	ctx := t.Context()

	version := referenceGrantStorageVersion(t)
	refGrant := buildReferenceGrantUnstructured("test-referencegrant", ns.Name, version)
	require.NoError(t, createWithRetryOnError(t, ctx, refGrant, DefaultRetryTimeout), "failed to create ReferenceGrant")

	retrieved := &unstructured.Unstructured{}
	retrieved.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "gateway.networking.k8s.io",
		Version: version,
		Kind:    "ReferenceGrant",
	})
	require.NoError(t, kclient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: "test-referencegrant"}, retrieved), "failed to get created ReferenceGrant")
	t.Logf("successfully created and retrieved ReferenceGrant %s/%s", retrieved.GetNamespace(), retrieved.GetName())
}

// assertManagedGatewayClassProfiles verifies enabled profiles and Sail ConfigMap defaults without creating Gateways.
func assertManagedGatewayClassProfiles(t *testing.T) error {
	t.Helper()
	for _, name := range []string{operatorcontroller.OpenShiftClusterIPGatewayClassName} {
		profile, err := assertGatewayClassSuccessful(t, name)
		if err != nil {
			return err
		}

		// The Managed GatewayClass Profile label and the operator's controller
		// name should be set on the profile.
		if profile.Labels[operatorcontroller.ManagedGatewayClassProfileLabel] != "true" ||
			profile.Spec.ControllerName != operatorcontroller.OpenShiftGatewayClassControllerName {
			return fmt.Errorf("managed GatewayClass profile %s: controller=%s labels=%v",
				name, profile.Spec.ControllerName, profile.Labels)
		}

		// Check for OpenShift control plane conditions like ControllerInstalled
		// and CRDsReady.
		if err := assertGatewayClassConditions(t, name); err != nil {
			return err
		}

		// Check for the managed GatewayClass profile specific openshift.io/Configured condition.
		if err := waitForGatewayClassCondition(t, name, DefaultRetryTimeout,
			metav1.Condition{Type: "openshift.io/Configured", Status: metav1.ConditionTrue, Reason: "Configured"}); err != nil {
			return err
		}

		// Query the defaults ConfigMap and confirm the expected labels are set:
		// Sail ownership, the defaults-for-class label, and the release.
		defaults := &corev1.ConfigMap{}
		defaultsKey := client.ObjectKey{Namespace: operatorcontroller.DefaultOperandNamespace, Name: "istio-" + operatorcontroller.IstioName("").Name + "-gatewayclass-" + name}
		if err := kclient.Get(t.Context(), defaultsKey, defaults); err != nil {
			return err
		}
		if defaults.Labels[operatorcontroller.GatewayClassDefaultsLabel] != name ||
			defaults.Labels["managed-by"] != "sail-library" ||
			defaults.Labels["release"] != operatorcontroller.IstioName("").Name+"-istiod" {
			return fmt.Errorf("ConfigMap %s labels selecting GatewayClass %s and CIO Sail release; got %v",
				defaultsKey, name, defaults.Labels)
		}
	}
	return nil
}

// assertManagedGatewayClassProfilesRemoved waits for exact enabled profiles and ConfigMap defaults to disappear.
func assertManagedGatewayClassProfilesRemoved(t *testing.T) error {
	t.Helper()
	return wait.PollUntilContextTimeout(t.Context(), time.Second, DefaultRetryTimeout, true, func(ctx context.Context) (bool, error) {
		for _, name := range []string{operatorcontroller.OpenShiftClusterIPGatewayClassName} {
			for _, object := range []client.Object{
				&gatewayapiv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: name}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: operatorcontroller.DefaultOperandNamespace, Name: "istio-" + operatorcontroller.IstioName("").Name + "-gatewayclass-" + name}},
			} {
				readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := kclient.Get(readCtx, client.ObjectKeyFromObject(object), object)
				cancel()
				if err == nil {
					t.Logf("waiting for %T %s to disappear; deletionTimestamp=%v finalizers=%v",
						object, client.ObjectKeyFromObject(object), object.GetDeletionTimestamp(), object.GetFinalizers())
					return false, nil
				}
				if !kerrors.IsNotFound(err) {
					t.Logf("waiting for %T %s to disappear: %v", object, client.ObjectKeyFromObject(object), err)
					return false, nil
				}
			}
		}
		return true, nil
	})
}

// gatewayClassService captures the actual Service identity for one GatewayClass, including its Gateway owner.
func gatewayClassService(t *testing.T, gateway *gatewayapiv1.Gateway, gatewayClassName string, serviceType corev1.ServiceType) (*corev1.Service, error) {
	t.Helper()
	var current *corev1.Service
	err := wait.PollUntilContextTimeout(t.Context(), time.Second, DefaultRetryTimeout, true, func(ctx context.Context) (bool, error) {
		var services corev1.ServiceList
		if err := kclient.List(ctx, &services, client.InNamespace(gateway.Namespace), client.MatchingLabels{
			operatorcontroller.GatewayNameLabelKey:         gateway.Name,
			"gateway.networking.k8s.io/gateway-class-name": gatewayClassName,
		}); err != nil {
			t.Logf("waiting for Services for Gateway %s with GatewayClass %s: %v", client.ObjectKeyFromObject(gateway), gatewayClassName, err)
			return false, nil
		}
		if len(services.Items) == 0 {
			t.Logf("waiting for Gateway %s Service with GatewayClass %s", client.ObjectKeyFromObject(gateway), gatewayClassName)
			return false, nil
		}
		if len(services.Items) != 1 {
			return false, fmt.Errorf("expected one Service for Gateway %s with GatewayClass %s, got %d", client.ObjectKeyFromObject(gateway), gatewayClassName, len(services.Items))
		}

		// GatewayClass labels select the candidate; the owner's exact identity authorizes later cleanup.
		service := &services.Items[0]
		owned := slices.ContainsFunc(service.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == gatewayapiv1.GroupVersion.String() && owner.Kind == "Gateway" && owner.Name == gateway.Name && owner.UID == gateway.UID
		})
		if !owned || service.UID == "" {
			return false, fmt.Errorf("Service %s does not have the expected Gateway owner or a UID", client.ObjectKeyFromObject(service))
		}
		if service.Spec.Type != serviceType || !service.DeletionTimestamp.IsZero() {
			return false, nil
		}
		current = service.DeepCopy()
		return true, nil
	})
	return current, err
}

// deleteGatewayService deletes the Service and waits for that UID to be gone so
// it cannot be mistaken for a replacement created under the same name.
func deleteGatewayService(t *testing.T, service *corev1.Service) {
	t.Helper()
	key := client.ObjectKeyFromObject(service)
	require.NoError(t, client.IgnoreNotFound(kclient.Delete(t.Context(), service, client.Preconditions{UID: &service.UID})))

	// Poll until the Service with the deleted UID no longer exists.
	var current corev1.Service
	require.NoError(t, wait.PollUntilContextTimeout(t.Context(), time.Second, DefaultRetryTimeout, true, func(ctx context.Context) (bool, error) {
		if err := kclient.Get(ctx, key, &current); err != nil {
			if kerrors.IsNotFound(err) {
				return true, nil
			}
			t.Logf("waiting for Service %s to be deleted: %v", key, err)
			return false, nil
		}
		// A same-named replacement means the deleted Service is already gone.
		if current.UID != service.UID {
			return true, nil
		}
		t.Logf("waiting for Service %s (UID %s) to be deleted", key, service.UID)
		return false, nil
	}))
}
