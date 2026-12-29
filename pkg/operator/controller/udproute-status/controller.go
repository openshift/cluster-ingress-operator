package udproute_status

import (
	"context"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"

	operatorv1 "github.com/openshift/api/operator/v1"

	logf "github.com/openshift/cluster-ingress-operator/pkg/log"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlruntimemetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	controllerName = "udproute_status_controller"

	// ReasonUnsupportedByController is the reason set on the Accepted
	// condition when a UDPRoute targets an OpenShift-managed Gateway.
	ReasonUnsupportedByController = "UnsupportedByController"

	unsupportedMessage = "UDPRoutes are not supported by the OpenShift Gateway API implementation. This UDPRoute will not be reconciled. On a future upgrade, this UDPRoute may become active and could cause unexpected traffic routing."
)

var (
	log = logf.Logger.WithName(controllerName)

	udpRouteOnManagedGatewayMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ingress_operator_udproute_on_managed_gateway",
		Help: "Set to 1 when a UDPRoute targets an OpenShift-managed Gateway. UDPRoutes are not supported and may cause unexpected traffic behavior on upgrade.",
	}, []string{"udproute_namespace", "udproute_name"})
)

func RegisterMetrics() error {
	if err := ctrlruntimemetrics.Registry.Register(udpRouteOnManagedGatewayMetric); err != nil {
		return fmt.Errorf("failed to register UDPRoute metric: %w", err)
	}
	return nil
}

// NewUnmanaged creates and returns a controller that watches UDPRoutes across
// all namespaces and sets Accepted=False on parent status entries targeting
// OpenShift-managed Gateways. The gatewayapi controller starts this unmanaged
// controller after the Gateway API CRDs are established.
func NewUnmanaged(mgr manager.Manager, modeAccessor *operatorcontroller.GatewayAPIModeAccessor) (controller.Controller, error) {
	// Create a dedicated all-namespace cache because UDPRoutes and the
	// Gateways they reference may exist outside the operator's default
	// namespaces.
	allNamespacesCache, err := cache.New(mgr.GetConfig(), cache.Options{
		Scheme:           mgr.GetScheme(),
		Mapper:           mgr.GetRESTMapper(),
		DefaultTransform: cache.TransformStripManagedFields(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create all-namespaces cache: %w", err)
	}
	if err := mgr.Add(allNamespacesCache); err != nil {
		return nil, fmt.Errorf("failed to add all-namespaces cache: %w", err)
	}

	r := &reconciler{
		client:       mgr.GetClient(),
		cache:        allNamespacesCache,
		modeAccessor: modeAccessor,
	}
	c, err := controller.NewUnmanaged(controllerName, controller.Options{Reconciler: r})
	if err != nil {
		return nil, err
	}

	// Watch UDPRoutes directly. Reconcile on create, delete, UID changes, or
	// spec generation changes; ignore status-only updates to avoid write loops.
	if err := c.Watch(source.Kind[client.Object](allNamespacesCache, &gatewayapiv1.UDPRoute{}, &handler.EnqueueRequestForObject{}, udpRoutePredicate(), modeAccessor.DependentPredicate())); err != nil {
		return nil, fmt.Errorf("failed to watch UDPRoutes: %w", err)
	}

	// Watch Gateways so that creating, deleting, or changing the class of a
	// managed Gateway re-evaluates UDPRoutes referencing that Gateway.
	gatewayHasOurController := operatorcontroller.GatewayHasOurController(log, allNamespacesCache, false)
	gatewayPredicate := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return gatewayHasOurController(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldGW, okOld := e.ObjectOld.(*gatewayapiv1.Gateway)
			newGW, okNew := e.ObjectNew.(*gatewayapiv1.Gateway)
			if !okOld || !okNew {
				return false
			}
			if oldGW.Spec.GatewayClassName == newGW.Spec.GatewayClassName {
				return false
			}
			return gatewayHasOurController(e.ObjectOld) || gatewayHasOurController(e.ObjectNew)
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return gatewayHasOurController(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
	if err := c.Watch(source.Kind[client.Object](allNamespacesCache, &gatewayapiv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.gatewayToUDPRoutes), gatewayPredicate, modeAccessor.DependentPredicate())); err != nil {
		return nil, fmt.Errorf("failed to watch Gateways: %w", err)
	}

	// Watch GatewayClasses so that creating or deleting our GatewayClass
	// re-evaluates all UDPRoutes.
	isOurGatewayClass := func(o client.Object) bool {
		gc, ok := o.(*gatewayapiv1.GatewayClass)
		return ok && gc.Spec.ControllerName == operatorcontroller.OpenShiftGatewayClassControllerName
	}
	gatewayClassPredicate := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isOurGatewayClass(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld != nil && e.ObjectNew != nil && e.ObjectOld.GetUID() != e.ObjectNew.GetUID() && (isOurGatewayClass(e.ObjectOld) || isOurGatewayClass(e.ObjectNew))
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return isOurGatewayClass(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
	if err := c.Watch(source.Kind[client.Object](allNamespacesCache, &gatewayapiv1.GatewayClass{}, handler.EnqueueRequestsFromMapFunc(r.reconcileAllUDPRoutes), gatewayClassPredicate, modeAccessor.DependentPredicate())); err != nil {
		return nil, fmt.Errorf("failed to watch GatewayClasses: %w", err)
	}

	// Watch the Ingress CR for management mode transitions when the feature
	// gate is enabled.
	if modeAccessor != nil && modeAccessor.GateEnabled() {
		ingressToUDPRoutes := operatorcontroller.IngressWakeUpMapper(allNamespacesCache, func() client.ObjectList { return &gatewayapiv1.UDPRouteList{} })
		if err := c.Watch(source.Kind[client.Object](mgr.GetCache(), &operatorv1.Ingress{}, handler.EnqueueRequestsFromMapFunc(ingressToUDPRoutes), operatorcontroller.GatewayAPIModeChangePredicate())); err != nil {
			return nil, fmt.Errorf("failed to watch Ingress: %w", err)
		}
	}

	return c, nil
}

type reconciler struct {
	client       client.Client
	cache        cache.Cache
	modeAccessor *operatorcontroller.GatewayAPIModeAccessor
}

// Reconcile evaluates a single UDPRoute, updates its Prometheus metric, and
// ensures Accepted=False is set on each parent status entry targeting an
// OpenShift-managed Gateway (or removes stale entries when retargeted).
func (r *reconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log.Info("reconciling", "udproute", request.NamespacedName)
	if r.modeAccessor == nil || !r.modeAccessor.AllowDependents() {
		udpRouteOnManagedGatewayMetric.DeleteLabelValues(request.Namespace, request.Name)
		log.Info("Management mode does not allow dependent controllers, skipping reconciliation")
		return reconcile.Result{}, nil
	}

	route := &gatewayapiv1.UDPRoute{}
	if err := r.cache.Get(ctx, request.NamespacedName, route); err != nil {
		if client.IgnoreNotFound(err) == nil {
			// UDPRoute was deleted; clean up its metric.
			udpRouteOnManagedGatewayMetric.DeleteLabelValues(request.Namespace, request.Name)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("failed to get UDPRoute %s: %w", request.NamespacedName, err)
	}

	managedParents, err := r.managedGatewayParents(ctx, route)
	if err != nil {
		return reconcile.Result{}, err
	}

	if len(managedParents) == 0 {
		udpRouteOnManagedGatewayMetric.DeleteLabelValues(request.Namespace, request.Name)
	} else {
		udpRouteOnManagedGatewayMetric.WithLabelValues(request.Namespace, request.Name).Set(1)
	}

	if err := r.syncUDPRouteStatus(ctx, route, managedParents); err != nil {
		return reconcile.Result{}, err
	}

	return reconcile.Result{}, nil
}

// managedGatewayParents returns the subset of route.Spec.ParentRefs that
// resolve to Gateways controlled by OpenShift's GatewayClass controller.
func (r *reconciler) managedGatewayParents(ctx context.Context, route *gatewayapiv1.UDPRoute) ([]gatewayapiv1.ParentReference, error) {
	var managed []gatewayapiv1.ParentReference
	for _, parentRef := range route.Spec.ParentRefs {
		if !isGatewayParentRef(parentRef) {
			continue
		}

		parentName := parentGatewayName(route.Namespace, parentRef)
		gw := &gatewayapiv1.Gateway{}
		if err := r.cache.Get(ctx, parentName, gw); err != nil {
			if client.IgnoreNotFound(err) == nil {
				continue
			}
			return nil, fmt.Errorf("failed to get Gateway %s: %w", parentName, err)
		}

		gcName := types.NamespacedName{Name: string(gw.Spec.GatewayClassName)}
		gc := &gatewayapiv1.GatewayClass{}
		if err := r.cache.Get(ctx, gcName, gc); err != nil {
			if client.IgnoreNotFound(err) == nil {
				continue
			}
			return nil, fmt.Errorf("failed to get GatewayClass %s: %w", gcName, err)
		}

		if gc.Spec.ControllerName == operatorcontroller.OpenShiftGatewayClassControllerName {
			managed = append(managed, parentRef)
		}
	}
	return managed, nil
}

// syncUDPRouteStatus reconciles the OpenShift-owned entries in
// route.Status.Parents while leaving entries owned by other controllers
// untouched. It sets Accepted=False for each currently managed parent and
// drops stale OpenShift-owned entries when parents are removed or retargeted.
func (r *reconciler) syncUDPRouteStatus(ctx context.Context, route *gatewayapiv1.UDPRoute, managedParents []gatewayapiv1.ParentReference) error {
	// Separate foreign controller status entries (preserved verbatim) from
	// existing OpenShift-owned entries (reused to preserve condition
	// transition timestamps).
	desiredParents := make([]gatewayapiv1.RouteParentStatus, 0, len(route.Status.Parents)+len(managedParents))
	var existingOwned []gatewayapiv1.RouteParentStatus
	for _, parentStatus := range route.Status.Parents {
		if string(parentStatus.ControllerName) == operatorcontroller.OpenShiftGatewayClassControllerName {
			existingOwned = append(existingOwned, parentStatus)
		} else {
			desiredParents = append(desiredParents, parentStatus)
		}
	}

	// Avoid patching UDPRoutes that neither have nor need OpenShift status.
	if len(existingOwned) == 0 && len(managedParents) == 0 {
		return nil
	}

	// Build an Accepted=False status entry for each managed parentRef.
	for _, parentRef := range managedParents {
		desiredParents = append(desiredParents, buildOwnedParentStatus(existingOwned, parentRef, route.Generation))
	}

	// Skip the status patch if nothing changed.
	if apiequality.Semantic.DeepEqual(route.Status.Parents, desiredParents) {
		return nil
	}

	updated := route.DeepCopy()
	updated.Status.Parents = desiredParents
	if err := r.client.Status().Patch(ctx, updated, client.MergeFromWithOptions(route, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to patch UDPRoute %s/%s status: %w", route.Namespace, route.Name, err)
	}
	log.Info("updated UDPRoute status", "udproute", route.Name, "namespace", route.Namespace, "managedParents", len(managedParents))
	return nil
}

// buildOwnedParentStatus returns the OpenShift-owned RouteParentStatus for
// parentRef with Accepted=False set, reusing any existing conditions for the
// same parentRef so LastTransitionTime and sibling conditions are preserved.
func buildOwnedParentStatus(existingOwned []gatewayapiv1.RouteParentStatus, parentRef gatewayapiv1.ParentReference, generation int64) gatewayapiv1.RouteParentStatus {
	parentStatus := gatewayapiv1.RouteParentStatus{
		ParentRef:      parentRef,
		ControllerName: gatewayapiv1.GatewayController(operatorcontroller.OpenShiftGatewayClassControllerName),
	}
	for i := range existingOwned {
		if apiequality.Semantic.DeepEqual(existingOwned[i].ParentRef, parentRef) {
			parentStatus = *existingOwned[i].DeepCopy()
			break
		}
	}
	meta.SetStatusCondition(&parentStatus.Conditions, metav1.Condition{
		Type:               string(gatewayapiv1.RouteConditionAccepted),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             ReasonUnsupportedByController,
		Message:            unsupportedMessage,
	})
	return parentStatus
}

// gatewayToUDPRoutes maps a Gateway event to reconcile requests for all cached
// UDPRoutes whose spec.parentRefs reference that Gateway.
func (r *reconciler) gatewayToUDPRoutes(ctx context.Context, o client.Object) []reconcile.Request {
	var udpRoutes gatewayapiv1.UDPRouteList
	if err := r.cache.List(ctx, &udpRoutes); err != nil {
		log.Error(err, "failed to list UDPRoutes for Gateway", "gateway", o.GetNamespace()+"/"+o.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range udpRoutes.Items {
		route := &udpRoutes.Items[i]
		if udpRouteReferencesGateway(route, o.GetNamespace(), o.GetName()) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Namespace: route.Namespace, Name: route.Name},
			})
		}
	}
	return requests
}

// reconcileAllUDPRoutes maps a GatewayClass event to reconcile requests for
// all cached UDPRoutes.
func (r *reconciler) reconcileAllUDPRoutes(ctx context.Context, _ client.Object) []reconcile.Request {
	var udpRoutes gatewayapiv1.UDPRouteList
	if err := r.cache.List(ctx, &udpRoutes); err != nil {
		log.Error(err, "failed to list UDPRoutes for GatewayClass change")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(udpRoutes.Items))
	for i := range udpRoutes.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: udpRoutes.Items[i].Namespace, Name: udpRoutes.Items[i].Name},
		})
	}
	return requests
}

func udpRoutePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRoute, okOld := e.ObjectOld.(*gatewayapiv1.UDPRoute)
			newRoute, okNew := e.ObjectNew.(*gatewayapiv1.UDPRoute)
			if !okOld || !okNew {
				return false
			}
			return oldRoute.Generation != newRoute.Generation || oldRoute.UID != newRoute.UID
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return true },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
}

func udpRouteReferencesGateway(route *gatewayapiv1.UDPRoute, gwNamespace, gwName string) bool {
	target := types.NamespacedName{Namespace: gwNamespace, Name: gwName}
	for _, parentRef := range route.Spec.ParentRefs {
		if isGatewayParentRef(parentRef) && parentGatewayName(route.Namespace, parentRef) == target {
			return true
		}
	}
	return false
}

func isGatewayParentRef(parent gatewayapiv1.ParentReference) bool {
	groupOK := parent.Group == nil || string(*parent.Group) == gatewayapiv1.GroupName
	kindOK := parent.Kind == nil || string(*parent.Kind) == "Gateway"
	return groupOK && kindOK
}

func parentGatewayName(routeNamespace string, parent gatewayapiv1.ParentReference) types.NamespacedName {
	ns := routeNamespace
	if parent.Namespace != nil {
		ns = string(*parent.Namespace)
	}
	return types.NamespacedName{Namespace: ns, Name: string(parent.Name)}
}
