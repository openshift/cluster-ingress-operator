package udproute_status

import (
	"context"
	"strings"
	"testing"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	ctrltestutil "github.com/openshift/cluster-ingress-operator/pkg/operator/controller/test/util"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestReconcile(t *testing.T) {
	gc := &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "openshift-default",
		},
		Spec: gatewayapiv1.GatewayClassSpec{
			ControllerName: operatorcontroller.OpenShiftGatewayClassControllerName,
		},
	}
	unmanagedGC := &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-class",
		},
		Spec: gatewayapiv1.GatewayClassSpec{
			ControllerName: "example.com/other-controller",
		},
	}
	gw := gwWithClass("openshift-ingress", "test-gw", "openshift-default")
	unmanagedGW := gwWithClass("app-ns", "other-gw", "other-class")

	route := &gatewayapiv1.UDPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-udproute",
			Namespace:  "app-ns",
			Generation: 3,
		},
		Spec: gatewayapiv1.UDPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{
					{
						Name:      "test-gw",
						Namespace: ptr.To(gatewayapiv1.Namespace("openshift-ingress")),
					},
				},
			},
			Rules: []gatewayapiv1.UDPRouteRule{
				{
					BackendRefs: []gatewayapiv1.BackendRef{
						{
							BackendObjectReference: gatewayapiv1.BackendObjectReference{
								Name: "backend-svc",
								Port: ptr.To(gatewayapiv1.PortNumber(53)),
							},
						},
					},
				},
			},
		},
	}

	foreignStatus := gatewayapiv1.RouteParentStatus{
		ParentRef:      gatewayapiv1.ParentReference{Name: "other-gw"},
		ControllerName: "example.com/other-controller",
		Conditions: []metav1.Condition{
			{
				Type:   string(gatewayapiv1.RouteConditionAccepted),
				Status: metav1.ConditionTrue,
				Reason: string(gatewayapiv1.RouteReasonAccepted),
			},
		},
	}
	routeWithForeignParent := route.DeepCopy()
	routeWithForeignParent.Spec.ParentRefs = append(routeWithForeignParent.Spec.ParentRefs, gatewayapiv1.ParentReference{Name: "other-gw"})
	routeWithForeignParent.Status.Parents = []gatewayapiv1.RouteParentStatus{foreignStatus}

	request := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Namespace: route.Namespace,
			Name:      route.Name,
		},
	}

	tests := []struct {
		name            string
		objects         []runtime.Object
		expectedMetric  string
		expectedCount   int
		expectCondition bool
		expectForeign   bool
		// removeObject, if set, is called after the first reconcile
		// to delete an object before a second reconcile that should
		// clean up the metric and any owned status entry.
		removeObject func(t *testing.T, r *reconciler)
	}{
		{
			name:    "metric and condition set when UDPRoute targets managed Gateway",
			objects: []runtime.Object{gc, gw, route},
			expectedMetric: `
# HELP ingress_operator_udproute_on_managed_gateway Set to 1 when a UDPRoute targets an OpenShift-managed Gateway. UDPRoutes are not supported and may cause unexpected traffic behavior on upgrade.
# TYPE ingress_operator_udproute_on_managed_gateway gauge
ingress_operator_udproute_on_managed_gateway{udproute_name="test-udproute",udproute_namespace="app-ns"} 1
`,
			expectedCount:   1,
			expectCondition: true,
		},
		{
			name:            "foreign parent status preserved when UDPRoute targets managed and unmanaged Gateways",
			objects:         []runtime.Object{gc, unmanagedGC, gw, unmanagedGW, routeWithForeignParent},
			expectedCount:   1,
			expectCondition: true,
			expectForeign:   true,
		},
		{
			name:          "metric cleared when UDPRoute not found",
			objects:       []runtime.Object{gc, gw},
			expectedCount: 0,
		},
		{
			name:          "metric cleared when Gateway not found",
			objects:       []runtime.Object{gc, route},
			expectedCount: 0,
		},
		{
			name:          "metric cleared when GatewayClass not found",
			objects:       []runtime.Object{gw, route},
			expectedCount: 0,
		},
		{
			name:          "metric cleared when GatewayClass has different controller",
			objects:       []runtime.Object{unmanagedGC, gwWithClass("openshift-ingress", "test-gw", "other-class"), route},
			expectedCount: 0,
		},
		{
			name:          "metric cleaned up after UDPRoute deletion",
			objects:       []runtime.Object{gc, gw, route},
			expectedCount: 0,
			removeObject: func(t *testing.T, r *reconciler) {
				if err := r.client.Delete(context.Background(), route.DeepCopy()); err != nil {
					t.Fatalf("failed to delete UDPRoute: %v", err)
				}
			},
		},
		{
			name:          "metric and status cleaned up after Gateway deletion",
			objects:       []runtime.Object{gc, gw, route},
			expectedCount: 0,
			removeObject: func(t *testing.T, r *reconciler) {
				if err := r.client.Delete(context.Background(), gw.DeepCopy()); err != nil {
					t.Fatalf("failed to delete Gateway: %v", err)
				}
			},
		},
		{
			name:          "metric and status cleaned up after GatewayClass deletion",
			objects:       []runtime.Object{gc, gw, route},
			expectedCount: 0,
			removeObject: func(t *testing.T, r *reconciler) {
				if err := r.client.Delete(context.Background(), gc.DeepCopy()); err != nil {
					t.Fatalf("failed to delete GatewayClass: %v", err)
				}
			},
		},
		{
			name:          "metric cleaned up after UDPRoute deletion while dependents disallowed",
			objects:       []runtime.Object{gc, gw, route},
			expectedCount: 0,
			removeObject: func(t *testing.T, r *reconciler) {
				r.modeAccessor.SetCRDsEstablished(false)
				if err := r.client.Delete(context.Background(), route.DeepCopy()); err != nil {
					t.Fatalf("failed to delete UDPRoute: %v", err)
				}
			},
		},
		{
			name:            "metric cleared without status write when dependents disallowed",
			objects:         []runtime.Object{gc, gw, route},
			expectedCount:   0,
			expectCondition: true,
			removeObject: func(t *testing.T, r *reconciler) {
				r.modeAccessor.SetCRDsEstablished(false)
				if err := r.client.Delete(context.Background(), gw.DeepCopy()); err != nil {
					t.Fatalf("failed to delete Gateway: %v", err)
				}
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := gatewayapiv1.Install(scheme); err != nil {
		t.Fatalf("failed to install gateway API scheme: %v", err)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			udpRouteOnManagedGatewayMetric.Reset()

			clientObjects := make([]runtime.Object, len(tc.objects))
			for i := range tc.objects {
				clientObjects[i] = tc.objects[i].DeepCopyObject()
			}

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithRuntimeObjects(clientObjects...).
				WithStatusSubresource(&gatewayapiv1.UDPRoute{}).
				Build()
			informer := informertest.FakeInformers{Scheme: scheme}
			fakeCache := ctrltestutil.FakeCache{Informers: &informer, Reader: cl}

			testModeAccessor := operatorcontroller.NewGatewayAPIModeAccessor(false)
			testModeAccessor.SetCRDsEstablished(true)
			r := &reconciler{
				client:       cl,
				cache:        fakeCache,
				modeAccessor: testModeAccessor,
			}

			_, err := r.Reconcile(context.Background(), request)
			assert.NoError(t, err)

			if tc.removeObject != nil {
				assert.Equal(t, 1, promtestutil.CollectAndCount(udpRouteOnManagedGatewayMetric), "metric should be set before deletion")
				tc.removeObject(t, r)
				_, err = r.Reconcile(context.Background(), request)
				assert.NoError(t, err)
			}

			count := promtestutil.CollectAndCount(udpRouteOnManagedGatewayMetric)
			assert.Equal(t, tc.expectedCount, count, "unexpected metric count")

			if tc.expectedMetric != "" {
				err := promtestutil.CollectAndCompare(udpRouteOnManagedGatewayMetric, strings.NewReader(tc.expectedMetric))
				assert.NoError(t, err, "metric mismatch")
			}

			updated := &gatewayapiv1.UDPRoute{}
			if err := cl.Get(context.Background(), request.NamespacedName, updated); client.IgnoreNotFound(err) == nil && updated.Name != "" {
				var owned, foreign []gatewayapiv1.RouteParentStatus
				for _, p := range updated.Status.Parents {
					if string(p.ControllerName) == operatorcontroller.OpenShiftGatewayClassControllerName {
						owned = append(owned, p)
					} else {
						foreign = append(foreign, p)
					}
				}
				if tc.expectCondition {
					if assert.Len(t, owned, 1) {
						cond := apimeta.FindStatusCondition(owned[0].Conditions, string(gatewayapiv1.RouteConditionAccepted))
						if assert.NotNil(t, cond, "Accepted condition should be set") {
							assert.Equal(t, metav1.ConditionFalse, cond.Status)
							assert.Equal(t, ReasonUnsupportedByController, cond.Reason)
						}
					}
				} else {
					assert.Empty(t, owned)
				}
				if tc.expectForeign {
					assert.Equal(t, []gatewayapiv1.RouteParentStatus{foreignStatus}, foreign)
				}
			}
		})
	}
}

func TestUDPRoutePredicate(t *testing.T) {
	pred := udpRoutePredicate()
	base := &gatewayapiv1.UDPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-udproute",
			Namespace:  "app-ns",
			UID:        "uid-1",
			Generation: 1,
		},
	}

	assert.True(t, pred.Create(event.CreateEvent{Object: base}), "create events should reconcile")
	assert.True(t, pred.Delete(event.DeleteEvent{Object: base}), "delete events should reconcile")
	assert.False(t, pred.Generic(event.GenericEvent{Object: base}), "generic events should be ignored")

	same := base.DeepCopy()
	same.ResourceVersion = "2"
	assert.False(t, pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: same}), "status/metadata-only updates with same UID and generation should be ignored")

	newGen := base.DeepCopy()
	newGen.Generation = 2
	assert.True(t, pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: newGen}), "generation change should reconcile")

	newUID := base.DeepCopy()
	newUID.UID = "uid-2"
	assert.True(t, pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: newUID}), "UID change with same generation should reconcile")

	nonRoute := gwWithClass("openshift-ingress", "test-gw", "openshift-default")
	assert.False(t, pred.Update(event.UpdateEvent{ObjectOld: nonRoute, ObjectNew: base}), "unexpected object type should be ignored")
}

func gwWithClass(namespace, name, className string) *gatewayapiv1.Gateway {
	return &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(className),
			Listeners: []gatewayapiv1.Listener{
				{
					Name:     "udp",
					Port:     53,
					Protocol: gatewayapiv1.UDPProtocolType,
				},
			},
		},
	}
}
