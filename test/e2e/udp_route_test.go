//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	udproutestatuscontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller/udproute-status"
	"github.com/stretchr/testify/assert"

	"k8s.io/apimachinery/pkg/api/errors"
	condutils "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/utils/ptr"

	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// testUDPRouteNotAccepted verifies that a UDPRoute targeting an
// OpenShift-managed Gateway gets Accepted=False and that the Prometheus
// metric is set and cleaned up on both UDPRoute deletion and Gateway
// deletion.
func testUDPRouteNotAccepted(t *testing.T) {
	// Create a dedicated user namespace for the UDPRoutes so the test
	// exercises watching UDPRoutes outside the operator's default namespaces.
	ns := createNamespace(t, names.SimpleNameGenerator.GenerateName("test-e2e-udproute-"))

	// Create an OpenShift-managed Gateway in openshift-ingress that the
	// UDPRoutes will target.
	gwName := names.SimpleNameGenerator.GenerateName("test-udp-gw-")
	gw := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gwName,
			Namespace: operatorcontroller.DefaultOperandNamespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: operatorcontroller.OpenShiftDefaultGatewayClassName,
			Listeners: []gatewayapiv1.Listener{
				{
					Name:     "http",
					Port:     80,
					Protocol: gatewayapiv1.HTTPProtocolType,
				},
			},
		},
	}
	t.Logf("creating Gateway %s/%s", gw.Namespace, gw.Name)
	if err := kclient.Create(t.Context(), gw); err != nil {
		t.Fatalf("failed to create Gateway: %v", err)
	}
	t.Cleanup(func() {
		if err := kclient.Delete(context.Background(), gw); err != nil && !errors.IsNotFound(err) {
			t.Logf("failed to delete Gateway: %v", err)
		}
	})

	// Create two UDPRoutes in the test namespace targeting the managed
	// Gateway: one to test direct deletion and one to test Gateway deletion.
	createUDPRoute := func(name string) *gatewayapiv1.UDPRoute {
		route := &gatewayapiv1.UDPRoute{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns.Name,
			},
			Spec: gatewayapiv1.UDPRouteSpec{
				CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
					ParentRefs: []gatewayapiv1.ParentReference{
						{
							Name:      gatewayapiv1.ObjectName(gwName),
							Namespace: ptr.To(gatewayapiv1.Namespace(operatorcontroller.DefaultOperandNamespace)),
						},
					},
				},
				Rules: []gatewayapiv1.UDPRouteRule{
					{
						BackendRefs: []gatewayapiv1.BackendRef{
							{
								BackendObjectReference: gatewayapiv1.BackendObjectReference{
									Name: "unused-backend",
									Port: ptr.To(gatewayapiv1.PortNumber(53)),
								},
							},
						},
					},
				},
			},
		}
		t.Logf("creating UDPRoute %s/%s targeting gateway %s", route.Namespace, route.Name, gwName)
		if err := kclient.Create(t.Context(), route); err != nil {
			t.Fatalf("failed to create UDPRoute: %v", err)
		}
		t.Cleanup(func() {
			if err := kclient.Delete(context.Background(), route); err != nil && !errors.IsNotFound(err) {
				t.Logf("failed to delete UDPRoute: %v", err)
			}
		})
		return route
	}

	route1Name := names.SimpleNameGenerator.GenerateName("test-udproute-")
	route2Name := names.SimpleNameGenerator.GenerateName("test-udproute-")
	route1 := createUDPRoute(route1Name)
	route2 := createUDPRoute(route2Name)

	// Wait for both UDPRoutes to get Accepted=False with reason
	// UnsupportedByController on the OpenShift-owned parent status entry.
	for _, route := range []*gatewayapiv1.UDPRoute{route1, route2} {
		t.Logf("verifying UDPRoute %s gets Accepted=False", route.Name)
		nsName := types.NamespacedName{Namespace: route.Namespace, Name: route.Name}
		routeCopy := route.DeepCopy()
		assert.Eventually(t, func() bool {
			if err := kclient.Get(t.Context(), nsName, routeCopy); err != nil {
				t.Logf("failed to get UDPRoute: %v", err)
				return false
			}
			for _, parent := range routeCopy.Status.Parents {
				if string(parent.ControllerName) != operatorcontroller.OpenShiftGatewayClassControllerName {
					continue
				}
				cond := condutils.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionAccepted))
				return cond != nil &&
					cond.Status == metav1.ConditionFalse &&
					cond.Reason == udproutestatuscontroller.ReasonUnsupportedByController
			}
			return false
		}, 2*time.Minute, 2*time.Second, "UDPRoute %s did not get Accepted=False", route.Name)
	}

	// Query Prometheus and verify the metric is set to 1 for both UDPRoutes.
	prometheusClient := createPrometheusClient(t)
	metricQuery1 := fmt.Sprintf(`ingress_operator_udproute_on_managed_gateway{udproute_name="%s",udproute_namespace="%s"}`, route1Name, ns.Name)
	metricQuery2 := fmt.Sprintf(`ingress_operator_udproute_on_managed_gateway{udproute_name="%s",udproute_namespace="%s"}`, route2Name, ns.Name)

	t.Log("verifying Prometheus metrics are set for both UDPRoutes")
	assertMetricValue(t, prometheusClient, metricQuery1, 1, "Prometheus metric was not set for UDPRoute 1")
	assertMetricValue(t, prometheusClient, metricQuery2, 1, "Prometheus metric was not set for UDPRoute 2")

	// Delete the first UDPRoute directly and verify its metric is cleaned up.
	t.Logf("deleting UDPRoute %s and verifying metric cleanup", route1Name)
	if err := kclient.Delete(t.Context(), route1); err != nil && !errors.IsNotFound(err) {
		t.Fatalf("failed to delete UDPRoute: %v", err)
	}
	assertMetricGone(t, prometheusClient, metricQuery1, "Prometheus metric was not cleaned up after UDPRoute deletion")

	// Delete the Gateway and verify the second UDPRoute's owned parent
	// status entry and Prometheus metric are cleaned up.
	t.Logf("deleting Gateway %s and verifying UDPRoute %s status and metric cleanup", gwName, route2Name)
	if err := kclient.Delete(t.Context(), gw); err != nil && !errors.IsNotFound(err) {
		t.Fatalf("failed to delete Gateway: %v", err)
	}
	assert.Eventually(t, func() bool {
		current := &gatewayapiv1.UDPRoute{}
		if err := kclient.Get(t.Context(), types.NamespacedName{Namespace: route2.Namespace, Name: route2.Name}, current); err != nil {
			t.Logf("failed to get UDPRoute: %v", err)
			return false
		}
		for _, parent := range current.Status.Parents {
			if string(parent.ControllerName) == operatorcontroller.OpenShiftGatewayClassControllerName {
				return false
			}
		}
		return true
	}, 2*time.Minute, 2*time.Second, "UDPRoute %s still had OpenShift parent status after Gateway deletion", route2Name)
	assertMetricGone(t, prometheusClient, metricQuery2, "Prometheus metric was not cleaned up after Gateway deletion")
}
