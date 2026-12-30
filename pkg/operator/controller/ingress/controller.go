package ingress

import (
	"context"
	"fmt"
	"math"
	"net"
	"regexp"
	"regexp/syntax"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/pkg/errors"

	logf "github.com/openshift/cluster-ingress-operator/pkg/log"
	"github.com/openshift/cluster-ingress-operator/pkg/manifests"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	routemetrics "github.com/openshift/cluster-ingress-operator/pkg/operator/controller/route-metrics"
	"github.com/openshift/cluster-ingress-operator/pkg/resources/dnsrecord"
	"github.com/openshift/cluster-ingress-operator/pkg/util/ingresscontroller"
	retryable "github.com/openshift/cluster-ingress-operator/pkg/util/retryableerror"
	"github.com/openshift/cluster-ingress-operator/pkg/util/slice"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"k8s.io/client-go/tools/record"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	iov1 "github.com/openshift/api/operatoringress/v1"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const (
	controllerName = "ingress_controller"
	// clusterInfrastructureName is the name of the 'cluster' infrastructure object.
	clusterInfrastructureName = "cluster"
)

// TODO: consider moving these to openshift/api
const (
	IngressControllerAdmittedConditionType                       = "Admitted"
	IngressControllerDeploymentAvailableConditionType            = "DeploymentAvailable"
	IngressControllerDeploymentReplicasMinAvailableConditionType = "DeploymentReplicasMinAvailable"
	IngressControllerDeploymentReplicasAllAvailableConditionType = "DeploymentReplicasAllAvailable"
	IngressControllerDeploymentRollingOutConditionType           = "DeploymentRollingOut"
	IngressControllerLoadBalancerProgressingConditionType        = "LoadBalancerProgressing"
	IngressControllerCanaryCheckSuccessConditionType             = "CanaryChecksSucceeding"
	IngressControllerEvaluationConditionsDetectedConditionType   = "EvaluationConditionsDetected"

	routerDefaultHeaderBufferSize           = 32768
	routerDefaultHeaderBufferMaxRewriteSize = 8192
	routerDefaultHostNetworkHTTPPort        = 80
	routerDefaultHostNetworkHTTPSPort       = 443
	routerDefaultHostNetworkStatsPort       = 1936
)

var (
	log = logf.Logger.WithName(controllerName)
	// tlsVersion13Ciphers is a list of TLS v1.3 cipher suites as specified by
	// https://www.openssl.org/docs/man1.1.1/man1/ciphers.html
	tlsVersion13Ciphers = sets.NewString(
		"TLS_AES_128_GCM_SHA256",
		"TLS_AES_256_GCM_SHA384",
		"TLS_CHACHA20_POLY1305_SHA256",
		"TLS_AES_128_CCM_SHA256",
		"TLS_AES_128_CCM_8_SHA256",
	)

	// fipsApprovedTLS13Ciphers is the set of TLS 1.3 cipher suites that are
	// FIPS-approved. These are kept in ROUTER_CIPHERSUITES when the operator
	// is running in FIPS mode, while others are filtered out.
	fipsApprovedTLS13Ciphers = sets.NewString(
		"TLS_AES_128_GCM_SHA256",
		"TLS_AES_256_GCM_SHA384",
	)

	// fipsPQHybridGroups is the ordered list of FIPS-approved ML-KEM
	// post-quantum hybrid groups (NIST P-curve based, approved as of Go 1.26).
	// These are injected into any FIPS-filtered group list that doesn't already
	// contain them, so every FIPS cluster gets post-quantum protection
	// regardless of which TLS profile is configured.
	fipsPQHybridGroups = []string{
		string(configv1.TLSGroupSecP256r1MLKEM768),
		string(configv1.TLSGroupSecP384r1MLKEM1024),
	}

	// fipsApprovedTLSGroups is the ordered fallback list used when FIPS
	// filtering empties the entire group list (e.g. an all-X25519 custom
	// profile). It contains NIST P-curves and their ML-KEM hybrids, with
	// hybrids first so PQ-capable peers negotiate ML-KEM. X25519-based groups
	// are excluded — see nonFIPSGroups.
	fipsApprovedTLSGroups = []string{
		string(configv1.TLSGroupSecP256r1MLKEM768),
		string(configv1.TLSGroupSecP384r1MLKEM1024),
		string(configv1.TLSGroupSecP256r1),
		string(configv1.TLSGroupSecP384r1),
		string(configv1.TLSGroupSecP521r1),
	}

	// nonFIPSGroups is the set of TLS groups that are NOT approved for use
	// under FIPS 140-3 / NIST SP 800-56Ar3. X25519 and X25519MLKEM768 rely
	// on Curve25519 arithmetic which is excluded from the FIPS-approved list
	// (see TRT-2597 and NIST SP 800-56Ar3 Appendix D). These are stripped from
	// any group list — explicit or default — when isFIPSEnabled is true.
	nonFIPSGroups = sets.NewString(
		string(configv1.TLSGroupX25519),
		string(configv1.TLSGroupX25519MLKEM768),
	)
)

// New creates the ingress controller from configuration. This is the controller
// that handles all the logic for implementing ingress based on
// IngressController resources.
//
// The controller will be pre-configured to watch for IngressController resources
// in the manager namespace.
func New(mgr manager.Manager, config Config) (controller.Controller, error) {
	operatorCache := mgr.GetCache()
	reconciler := &reconciler{
		config:   config,
		client:   mgr.GetClient(),
		cache:    operatorCache,
		recorder: mgr.GetEventRecorderFor(controllerName),
	}
	c, err := controller.New(controllerName, mgr, controller.Options{Reconciler: reconciler})
	if err != nil {
		return nil, err
	}
	scheme := mgr.GetClient().Scheme()
	mapper := mgr.GetClient().RESTMapper()
	if err := c.Watch(source.Kind[client.Object](operatorCache, &operatorv1.IngressController{}, &handler.EnqueueRequestForObject{})); err != nil {
		return nil, err
	}
	if err := c.Watch(source.Kind[client.Object](operatorCache, &appsv1.Deployment{}, enqueueRequestForOwningIngressController(config.Namespace))); err != nil {
		return nil, err
	}
	if config.ControlPlaneTopology == configv1.ExternalTopologyMode {
		// Watch for changes that can make a router pod schedulable. Node status
		// updates are filtered below so regular node heartbeats do not enqueue
		// all ingresscontrollers.
		if err := c.Watch(source.Kind[client.Object](operatorCache, &corev1.Node{}, handler.EnqueueRequestsFromMapFunc(reconciler.ingressConfigToIngressController), predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			DeleteFunc: func(event.DeleteEvent) bool { return true },
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldNode, oldOK := e.ObjectOld.(*corev1.Node)
				newNode, newOK := e.ObjectNew.(*corev1.Node)
				if !oldOK || !newOK {
					return true
				}
				return !cmp.Equal(oldNode.Labels, newNode.Labels) ||
					oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable ||
					!cmp.Equal(oldNode.Spec.Taints, newNode.Spec.Taints) ||
					nodeReadyStatus(oldNode) != nodeReadyStatus(newNode)
			},
			GenericFunc: func(event.GenericEvent) bool { return false },
		})); err != nil {
			return nil, err
		}
	}
	if err := c.Watch(source.Kind[client.Object](operatorCache, &corev1.Service{}, enqueueRequestForOwningIngressController(config.Namespace))); err != nil {
		return nil, err
	}
	// Watch for per-ingresscontroller network policies.
	if err := c.Watch(source.Kind[client.Object](operatorCache, &networkingv1.NetworkPolicy{}, enqueueRequestForOwningIngressController(config.Namespace))); err != nil {
		return nil, err
	}
	// Watch for the router namespace default deny all network policy. Queue
	// reconciliation for the default ingress controller.
	routerDenyAllNetworkPolicy := manifests.RouterDenyAllNetworkPolicy()
	routerDenyAllNetworkPolicyPredicate := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetNamespace() == routerDenyAllNetworkPolicy.Namespace && o.GetName() == routerDenyAllNetworkPolicy.Name
	})
	if err := c.Watch(source.Kind[client.Object](operatorCache, &networkingv1.NetworkPolicy{}, enqueueRequestForDefaultIngressController(config.Namespace), routerDenyAllNetworkPolicyPredicate)); err != nil {
		return nil, err
	}
	// Add watch for deleted pods for ensuring ingress deletion, and for pods
	// that newly cannot be scheduled so that the unschedulable condition, event,
	// and metric are refreshed without waiting for the deployment's progress
	// deadline.
	if err := c.Watch(source.Kind[client.Object](operatorCache, &corev1.Pod{}, enqueueRequestForOwningIngressController(config.Namespace), predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return podUnschedulabilityChanged(e.ObjectOld, e.ObjectNew)
		},
		GenericFunc: func(e event.GenericEvent) bool { return false },
	})); err != nil {
		return nil, err
	}
	// add watch for changes in DNS config
	if err := c.Watch(source.Kind[client.Object](operatorCache, &configv1.DNS{}, handler.EnqueueRequestsFromMapFunc(reconciler.ingressConfigToIngressController))); err != nil {
		return nil, err
	}
	if err := c.Watch(source.Kind[client.Object](operatorCache, &iov1.DNSRecord{}, handler.EnqueueRequestForOwner(scheme, mapper, &operatorv1.IngressController{}))); err != nil {
		return nil, err
	}
	if err := c.Watch(source.Kind[client.Object](operatorCache, &configv1.Ingress{}, handler.EnqueueRequestsFromMapFunc(reconciler.ingressConfigToIngressController))); err != nil {
		return nil, err
	}
	// Watch for changes to cluster-wide proxy config.
	if err := c.Watch(source.Kind[client.Object](operatorCache, &configv1.Proxy{}, handler.EnqueueRequestsFromMapFunc(reconciler.ingressConfigToIngressController))); err != nil {
		return nil, err
	}
	// Watch for changes to infrastructure config to update user defined tags.
	if err := c.Watch(source.Kind[client.Object](operatorCache, &configv1.Infrastructure{}, handler.EnqueueRequestsFromMapFunc(reconciler.ingressConfigToIngressController),
		predicate.NewPredicateFuncs(hasName(clusterInfrastructureName)),
	)); err != nil {
		return nil, err
	}
	return c, nil
}

func (r *reconciler) ingressConfigToIngressController(ctx context.Context, _ client.Object) []reconcile.Request {
	var requests []reconcile.Request
	controllers := &operatorv1.IngressControllerList{}
	if err := r.cache.List(ctx, controllers, client.InNamespace(r.config.Namespace)); err != nil {
		log.Error(err, "failed to list ingresscontrollers")
		return requests
	}
	for _, ic := range controllers.Items {
		log.Info("queueing ingresscontroller", "name", ic.Name)
		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: ic.Namespace,
				Name:      ic.Name,
			},
		}
		requests = append(requests, request)
	}
	return requests
}

func enqueueRequestForOwningIngressController(namespace string) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(
		func(ctx context.Context, a client.Object) []reconcile.Request {
			labels := a.GetLabels()
			if ingressName, ok := labels[manifests.OwningIngressControllerLabel]; ok {
				log.Info("queueing ingress", "name", ingressName, "related", a.GetSelfLink())
				return []reconcile.Request{
					{
						NamespacedName: types.NamespacedName{
							Namespace: namespace,
							Name:      ingressName,
						},
					},
				}
			} else if ingressName, ok := labels[operatorcontroller.ControllerDeploymentLabel]; ok {
				log.Info("queueing ingress", "name", ingressName, "related", a.GetSelfLink())
				return []reconcile.Request{
					{
						NamespacedName: types.NamespacedName{
							Namespace: namespace,
							Name:      ingressName,
						},
					},
				}
			} else {
				return []reconcile.Request{}
			}
		})
}

// podUnschedulableCondition returns the pod's PodScheduled condition if the
// scheduler cannot place it on any node.
func podUnschedulableCondition(obj client.Object) (corev1.PodCondition, bool) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return corev1.PodCondition{}, false
	}
	cond := findPodCondition(pod, corev1.PodScheduled)
	if cond != nil && cond.Status != corev1.ConditionTrue && cond.Reason == corev1.PodReasonUnschedulable {
		return *cond, true
	}
	return corev1.PodCondition{}, false
}

// podUnschedulabilityChanged reports whether a pod entered or left the
// unschedulable state, or its unschedulable condition now reports a different
// message, so that the owning IngressController's diagnosis is refreshed.
// The scheduler rewrites the message as the cluster changes, for example from
// a taint failure to "Insufficient cpu", without the pod leaving the
// unschedulable state.  Leaving the state must refresh the diagnosis too:
// otherwise the unschedulable gauge keeps reporting a shortage that no longer
// exists.
func podUnschedulabilityChanged(oldObj, newObj client.Object) bool {
	oldCond, oldUnschedulable := podUnschedulableCondition(oldObj)
	newCond, newUnschedulable := podUnschedulableCondition(newObj)
	if oldUnschedulable != newUnschedulable {
		return true
	}
	if !newUnschedulable {
		return false
	}
	return oldCond.Message != newCond.Message
}

func enqueueRequestForDefaultIngressController(namespace string) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(
		func(ctx context.Context, a client.Object) []reconcile.Request {
			return []reconcile.Request{
				{
					NamespacedName: types.NamespacedName{
						Namespace: namespace,
						Name:      manifests.DefaultIngressControllerName,
					},
				},
			}
		})
}

// hasName returns a predicate which checks whether an object has the given name.
func hasName(name string) func(o client.Object) bool {
	return func(o client.Object) bool {
		return o.GetName() == name
	}
}

// Config holds all the things necessary for the controller to run.
type Config struct {
	Namespace                   string
	IngressControllerImage      string
	HAProxyImages               map[operatorv1.HAProxyVersion]string
	DefaultHAProxyVersion       operatorv1.HAProxyVersion
	DeprecatedHAProxyVersion    []string
	IngressControllerDCMEnabled bool
	FeatureMultiHAProxyEnabled  bool
	// ControlPlaneTopology is used to register the Node watch only for
	// external-control-plane clusters, where guest nodes may join after the
	// ingress operator starts.
	ControlPlaneTopology configv1.TopologyMode
}

// reconciler handles the actual ingress reconciliation logic in response to
// events.
type reconciler struct {
	config   Config
	client   client.Client
	cache    cache.Cache
	recorder record.EventRecorder
	// lastResourceSchedulingProblem tracks the last reported spec.resources
	// scheduling problem per ingresscontroller name so the warning event is
	// only recorded when the problem appears or changes.
	lastResourceSchedulingProblem map[string]string
}

// admissionRejection is an error type for ingresscontroller admission
// rejections.
type admissionRejection struct {
	// Reason describes why the ingresscontroller was rejected.
	Reason string
}

// Error returns the reason or reasons why an ingresscontroller was rejected.
func (e *admissionRejection) Error() string {
	return e.Reason
}

// Reconcile expects request to refer to a ingresscontroller in the operator
// namespace, and will do all the work to ensure the ingresscontroller is in the
// desired state.
//
// Reconcile reconciles an IngressController object as follows:
//
//  1. Get the IngressController object.
//
//  2. If the IngressController object is marked for deletion, call
//     ensureIngressDeleted to delete related resources and remove finalizers.
//
//  3. Otherwise, get the cluster config objects needed for reconciliation.
//
//  4. If the IngressController object has not been admitted or if it requires
//     re-admission or re-initialization, call admit, which does the following:
//
//     * Initialize status.
//
//     * Validate the IngressController.
//
//     * Reject the IngressController if it is invalid, in which case
//     reconciliation terminates.
//
//     * Accept the IngressController if it is valid, in which case Reconcile
//     re-queues it for reconciliation, now with status fully initialized.
//
//  5. If the IngressController has been admitted, call ensureIngressController
//     to reconcile it and its related resources.  The ensureIngressController
//     method and related methods may assume that the status on which they
//     depend has been initialized by the admit method.
func (r *reconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log.Info("reconciling", "request", request)

	// Only proceed if we can get the ingresscontroller's state.
	ingress := &operatorv1.IngressController{}
	if err := r.client.Get(ctx, request.NamespacedName, ingress); err != nil {
		if kerrors.IsNotFound(err) {
			// This means the ingress was already deleted/finalized and there are
			// stale queue entries (or something edge triggering from a related
			// resource that got deleted async).
			log.Info("ingresscontroller not found; reconciliation will be skipped", "request", request)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("failed to get ingresscontroller %q: %v", request, err)
	}

	// If the ingresscontroller is deleted, handle that and return early.
	if ingress.DeletionTimestamp != nil {
		if err := r.ensureIngressDeleted(ingress); err != nil {
			switch e := err.(type) {
			case retryable.Error:
				log.Error(e, "got retryable error; requeueing", "after", e.After())
				return reconcile.Result{RequeueAfter: e.After()}, nil
			default:
				return reconcile.Result{}, fmt.Errorf("failed to ensure ingress deletion: %v", err)
			}
		}
		log.Info("ingresscontroller was successfully deleted", "ingresscontroller", ingress)
		return reconcile.Result{}, nil
	}

	// Only proceed if we can collect cluster config.
	apiConfig := &configv1.APIServer{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: "cluster"}, apiConfig); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get apiserver 'cluster': %v", err)
	}
	dnsConfig := &configv1.DNS{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: "cluster"}, dnsConfig); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get dns 'cluster': %v", err)
	}
	infraConfig := &configv1.Infrastructure{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: "cluster"}, infraConfig); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get infrastructure 'cluster': %v", err)
	}
	ingressConfig := &configv1.Ingress{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: "cluster"}, ingressConfig); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get ingress 'cluster': %v", err)
	}
	networkConfig := &configv1.Network{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: "cluster"}, networkConfig); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get network 'cluster': %v", err)
	}
	platformStatus := infraConfig.Status.PlatformStatus
	if platformStatus == nil {
		return reconcile.Result{}, fmt.Errorf("failed to determine infrastructure platform status for ingresscontroller %s/%s: PlatformStatus is nil", ingress.Namespace, ingress.Name)
	}
	clusterProxyConfig := &configv1.Proxy{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: "cluster"}, clusterProxyConfig); err != nil {
		if !kerrors.IsNotFound(err) {
			return reconcile.Result{}, fmt.Errorf("failed to get proxy 'cluster': %v", err)
		}
	}

	// Admit if necessary. Don't process until admission succeeds. If admission is
	// successful, immediately re-queue to refresh state.
	alreadyAdmitted := ingresscontroller.IsAdmitted(ingress)
	if !alreadyAdmitted || needsReadmission(ingress) {
		if err := r.admit(ingress, ingressConfig, platformStatus, dnsConfig, apiConfig, alreadyAdmitted); err != nil {
			switch err := err.(type) {
			case *admissionRejection:
				log.Info("IngressController rejected", "namespace", ingress.Namespace, "name", ingress.Name, "reason", err.Reason)
				r.recorder.Event(ingress, "Warning", "Rejected", err.Reason)
				return reconcile.Result{}, nil
			default:
				return reconcile.Result{}, fmt.Errorf("failed to admit ingresscontroller: %v", err)
			}
		}
		log.Info("IngressController admitted", "namespace", ingress.Namespace, "name", ingress.Name)
		r.recorder.Event(ingress, "Normal", "Admitted", "ingresscontroller passed validation")
		// Just re-queue for simplicity
		return reconcile.Result{Requeue: true}, nil
	}

	// The ingresscontroller is safe to process, so ensure it.
	if err := r.ensureIngressController(ingress, dnsConfig, infraConfig, platformStatus, ingressConfig, apiConfig, networkConfig, clusterProxyConfig); err != nil {
		switch e := err.(type) {
		case retryable.Error:
			log.Error(e, "got retryable error; requeueing", "after", e.After())
			return reconcile.Result{RequeueAfter: e.After()}, nil
		default:
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{}, nil
}

// admit processes the given ingresscontroller by defaulting and validating its
// fields.  Returns an error value, which will have a non-nil value of type
// admissionRejection if the ingresscontroller was rejected, or a non-nil
// value of a different type if the ingresscontroller could not be processed.
func (r *reconciler) admit(current *operatorv1.IngressController, ingressConfig *configv1.Ingress, platformStatus *configv1.PlatformStatus, dnsConfig *configv1.DNS, apiConfig *configv1.APIServer, alreadyAdmitted bool) error {
	updated := current.DeepCopy()

	setDefaultDomain(updated, ingressConfig)

	// To set default publishing strategy we need to verify if the domains match
	// so that we can set the appropriate dnsManagementPolicy. This can only be
	// done after status.domain has been updated in setDefaultDomain().
	domainMatchesBaseDomain := dnsrecord.ManageDNSForDomain(updated.Status.Domain, platformStatus, dnsConfig)
	setDefaultPublishingStrategy(updated, platformStatus, domainMatchesBaseDomain, ingressConfig, alreadyAdmitted)

	// The TLS security profile need not be defaulted.  If none is set, we
	// get the default from the APIServer config (which is assumed to be
	// valid).

	if err := r.validate(updated, apiConfig); err != nil {
		switch err := err.(type) {
		case *admissionRejection:
			updated.Status.Conditions = MergeConditions(updated.Status.Conditions, operatorv1.OperatorCondition{
				Type:    IngressControllerAdmittedConditionType,
				Status:  operatorv1.ConditionFalse,
				Reason:  "Invalid",
				Message: err.Reason,
			})
			updated.Status.ObservedGeneration = updated.Generation
			if !IngressStatusesEqual(current.Status, updated.Status) {
				diff := cmp.Diff(current.Status, updated.Status, cmpopts.EquateEmpty())
				log.Info("updated ingresscontroller status", "namespace", updated.Namespace, "name", updated.Name, "diff", diff)
				if err := r.client.Status().Update(context.TODO(), updated); err != nil {
					return fmt.Errorf("failed to update status: %v", err)
				}
			}
		}
		return err
	}

	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, operatorv1.OperatorCondition{
		Type:   IngressControllerAdmittedConditionType,
		Status: operatorv1.ConditionTrue,
		Reason: "Valid",
	})
	updated.Status.ObservedGeneration = updated.Generation

	if !domainMatchesBaseDomain {
		log.Info("Domain does not match base domain, DNS management disabled", "namespace", updated.Namespace, "name", updated.Name, "domain", updated.Status.Domain, "baseDomain", dnsConfig.Spec.BaseDomain)
		r.recorder.Eventf(updated, "Warning", "DomainNotMatching", "Domain [%s] of ingresscontroller does not match the baseDomain [%s] of the cluster DNS config, so DNS management is not supported.", updated.Status.Domain, dnsConfig.Spec.BaseDomain)
	}

	if !IngressStatusesEqual(current.Status, updated.Status) {
		diff := cmp.Diff(current.Status, updated.Status, cmpopts.EquateEmpty())
		log.Info("updated ingresscontroller status", "namespace", updated.Namespace, "name", updated.Name, "diff", diff)
		if err := r.client.Status().Update(context.TODO(), updated); err != nil {
			return fmt.Errorf("failed to update status: %v", err)
		}
	}
	return nil
}

// needsReadmission returns a Boolean value indicating whether the given
// ingresscontroller needs to be re-admitted.  Re-admission is necessary in
// order to revalidate mutable fields that are subject to admission checks.  To
// determine whether re-admission is needed, this function compares the
// ingresscontroller's current generation and the observed generation recorded
// in its status.  This function also checks whether status is missing required
// fields, which could indicate that someone or something else other than this
// operator has tampered with status.
func needsReadmission(ic *operatorv1.IngressController) bool {
	if ic.Generation != ic.Status.ObservedGeneration {
		return true
	}
	if ic.Status.EndpointPublishingStrategy == nil {
		return true
	}
	switch ic.Status.EndpointPublishingStrategy.Type {
	case operatorv1.LoadBalancerServiceStrategyType:
		if ic.Status.EndpointPublishingStrategy.LoadBalancer == nil {
			return true
		}
	}
	return false
}

func setDefaultDomain(ic *operatorv1.IngressController, ingressConfig *configv1.Ingress) bool {
	var effectiveDomain string
	switch {
	case len(ic.Spec.Domain) > 0:
		effectiveDomain = ic.Spec.Domain
	default:
		effectiveDomain = ingressConfig.Spec.Domain
	}
	if len(ic.Status.Domain) == 0 {
		ic.Status.Domain = effectiveDomain
		return true
	}
	return false
}

// setDefaultPublishingStrategy sets a default value for the given
// ingresscontroller's status.endpointPublishingStrategy field and union member
// sub-field if either of these fields is nil.  This function returns a Boolean
// value indicating whether it updated the status.  This function also mutates
// the given ingresscontroller's status.
//
// NOTE: This function represents status as desired state (spec + defaults)
// rather than observed actual state. Two approaches exist for modeling status:
//
//  1. Status as desired state (this function):
//     Status fields contain spec values + defaults, providing a single source
//     for "effective configuration" but may not reflect actual resource state.
//
//  2. Status as actual state (recommended for new fields):
//     Status reflects observed state from managed resources. Spec is the source
//     of desired state. Use syncIngressControllerStatus() to populate status.
//
// Approach #2 is preferred for new fields. Use approach #1 only when you need
// defaulting that cannot be performed in the spec.
func setDefaultPublishingStrategy(ic *operatorv1.IngressController, platformStatus *configv1.PlatformStatus, domainMatchesBaseDomain bool, ingressConfig *configv1.Ingress, alreadyAdmitted bool) bool {
	isNewIngressController := ic.Status.EndpointPublishingStrategy == nil
	effectiveStrategy := computeEffectivePublishingStrategy(ic, platformStatus, domainMatchesBaseDomain, ingressConfig, alreadyAdmitted, isNewIngressController)

	// updatePublishingStrategy expects ic.Status.EndpointPublishingStrategy
	// not to be nil.  However, updatePublishingStrategy also expects
	// ic.Status.EndpointPublishingStrategy to have the stored status so
	// that updatePublishingStrategy can identify changes from the effective
	// strategy.  Thus it is necessary to set status here if, and only if,
	// it is nil.  Note that updatePublishingStrategy mutates
	// ic.Status.EndpointPublishingStrategy (and thus effectiveStrategy).
	if ic.Status.EndpointPublishingStrategy == nil {
		ic.Status.EndpointPublishingStrategy = effectiveStrategy
		return true
	}

	if updatePublishingStrategy(ic, effectiveStrategy) {
		return true
	}

	return false
}

// computeEffectivePublishingStrategy takes an endpoint publishing strategy,
// fills in missing fields with empty structs or default values, and returns
// the result.
func computeEffectivePublishingStrategy(ic *operatorv1.IngressController, platformStatus *configv1.PlatformStatus, domainMatchesBaseDomain bool, ingressConfig *configv1.Ingress, alreadyAdmitted bool, isNewIngressController bool) *operatorv1.EndpointPublishingStrategy {
	effectiveStrategy := ic.Spec.EndpointPublishingStrategy.DeepCopy()
	if effectiveStrategy == nil {
		var strategyType operatorv1.EndpointPublishingStrategyType
		switch platformStatus.Type {
		case configv1.AWSPlatformType, configv1.AzurePlatformType, configv1.GCPPlatformType, configv1.IBMCloudPlatformType, configv1.PowerVSPlatformType:
			strategyType = operatorv1.LoadBalancerServiceStrategyType
		case configv1.LibvirtPlatformType:
			strategyType = operatorv1.HostNetworkStrategyType
		default:
			strategyType = operatorv1.HostNetworkStrategyType
		}
		effectiveStrategy = &operatorv1.EndpointPublishingStrategy{
			Type: strategyType,
		}
	}
	switch effectiveStrategy.Type {
	case operatorv1.LoadBalancerServiceStrategyType:
		if effectiveStrategy.LoadBalancer == nil {
			effectiveStrategy.LoadBalancer = &operatorv1.LoadBalancerStrategy{
				DNSManagementPolicy: operatorv1.ManagedLoadBalancerDNS,
				Scope:               operatorv1.ExternalLoadBalancer,
			}
		}

		// Set dnsManagementPolicy based on current domain on the ingresscontroller
		// and base domain on dns config.
		if !domainMatchesBaseDomain {
			effectiveStrategy.LoadBalancer.DNSManagementPolicy = operatorv1.UnmanagedLoadBalancerDNS
		}

		// OpenStack platform does not support managed DNS for load balancers.
		if platformStatus.Type == configv1.OpenStackPlatformType {
			effectiveStrategy.LoadBalancer.DNSManagementPolicy = operatorv1.UnmanagedLoadBalancerDNS
		}

		// When the platform's default DNS solution cannot be used, set the DNSManagementPolicy
		// accordingly. This feature is currently being implemented for GCP and AWS. Will be
		// extended to the Azure platform later.
		switch platformStatus.Type {
		case configv1.AWSPlatformType:
			if platformStatus.AWS != nil && platformStatus.AWS.CloudLoadBalancerConfig != nil &&
				platformStatus.AWS.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType {
				effectiveStrategy.LoadBalancer.DNSManagementPolicy = operatorv1.UnmanagedLoadBalancerDNS
			}
		case configv1.AzurePlatformType:
			if platformStatus.Azure != nil && platformStatus.Azure.CloudLoadBalancerConfig != nil &&
				platformStatus.Azure.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType {
				effectiveStrategy.LoadBalancer.DNSManagementPolicy = operatorv1.UnmanagedLoadBalancerDNS
			}
		case configv1.GCPPlatformType:
			if platformStatus.GCP != nil && platformStatus.GCP.CloudLoadBalancerConfig != nil &&
				platformStatus.GCP.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType {
				effectiveStrategy.LoadBalancer.DNSManagementPolicy = operatorv1.UnmanagedLoadBalancerDNS
			}
		}

		// Set provider parameters based on the cluster ingress config and controller-managed defaults.
		setDefaultProviderParameters(effectiveStrategy.LoadBalancer, ingressConfig, alreadyAdmitted, isNewIngressController)

	case operatorv1.NodePortServiceStrategyType:
		if effectiveStrategy.NodePort == nil {
			effectiveStrategy.NodePort = &operatorv1.NodePortStrategy{}
		}
		if effectiveStrategy.NodePort.Protocol == operatorv1.DefaultProtocol {
			effectiveStrategy.NodePort.Protocol = operatorv1.TCPProtocol
		}
	case operatorv1.HostNetworkStrategyType:
		if effectiveStrategy.HostNetwork == nil {
			effectiveStrategy.HostNetwork = &operatorv1.HostNetworkStrategy{}
		}
		// explicitly set the default ports if some of them are omitted
		if effectiveStrategy.HostNetwork.HTTPPort == 0 {
			effectiveStrategy.HostNetwork.HTTPPort = routerDefaultHostNetworkHTTPPort
		}
		if effectiveStrategy.HostNetwork.HTTPSPort == 0 {
			effectiveStrategy.HostNetwork.HTTPSPort = routerDefaultHostNetworkHTTPSPort
		}
		if effectiveStrategy.HostNetwork.StatsPort == 0 {
			effectiveStrategy.HostNetwork.StatsPort = routerDefaultHostNetworkStatsPort
		}

		if effectiveStrategy.HostNetwork.Protocol == operatorv1.DefaultProtocol {
			effectiveStrategy.HostNetwork.Protocol = operatorv1.TCPProtocol
		}
	case operatorv1.PrivateStrategyType:
		if effectiveStrategy.Private == nil {
			effectiveStrategy.Private = &operatorv1.PrivateStrategy{}
		}
		if effectiveStrategy.Private.Protocol == operatorv1.DefaultProtocol {
			effectiveStrategy.Private.Protocol = operatorv1.TCPProtocol
		}
	}

	return effectiveStrategy
}

// updatePublishingStrategy detects changes to endpoint publishing strategy
// parameters in spec that the operator can safely update.  If such changes are
// detected, this function mutates the given ingresscontroller's status
// accordingly.  Finally, this function returns a Boolean value indicating
// whether it detected changes.
func updatePublishingStrategy(ic *operatorv1.IngressController, effectiveStrategy *operatorv1.EndpointPublishingStrategy) bool {
	changed := false

	switch effectiveStrategy.Type {
	case operatorv1.LoadBalancerServiceStrategyType:
		if ic.Status.EndpointPublishingStrategy.LoadBalancer == nil {
			ic.Status.EndpointPublishingStrategy.LoadBalancer = &operatorv1.LoadBalancerStrategy{}
		}

		// Update if LB provider parameters changed.
		statusLB := ic.Status.EndpointPublishingStrategy.LoadBalancer
		specLB := effectiveStrategy.LoadBalancer

		// Detect changes to LB scope.
		if specLB.Scope != statusLB.Scope {
			ic.Status.EndpointPublishingStrategy.LoadBalancer.Scope = effectiveStrategy.LoadBalancer.Scope
			changed = true
		}

		// Detect changes to LB dnsManagementPolicy
		if specLB.DNSManagementPolicy != statusLB.DNSManagementPolicy {
			ic.Status.EndpointPublishingStrategy.LoadBalancer.DNSManagementPolicy = effectiveStrategy.LoadBalancer.DNSManagementPolicy
			changed = true
		}

		// Detect changes to provider-specific parameters.
		// Currently the only platforms with configurable
		// provider-specific parameters are AWS and GCP.
		var lbType operatorv1.LoadBalancerProviderType
		if specLB.ProviderParameters != nil {
			lbType = specLB.ProviderParameters.Type
		}
		switch lbType {
		case operatorv1.AWSLoadBalancerProvider:
			if statusLB.ProviderParameters == nil {
				statusLB.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
			}
			if len(statusLB.ProviderParameters.Type) == 0 {
				statusLB.ProviderParameters.Type = operatorv1.AWSLoadBalancerProvider
			}
			if statusLB.ProviderParameters.AWS == nil {
				statusLB.ProviderParameters.AWS = &operatorv1.AWSLoadBalancerParameters{}
			}
			previousStatusLBType := statusLB.ProviderParameters.AWS.Type
			if specLB.ProviderParameters.AWS.Type != statusLB.ProviderParameters.AWS.Type {
				statusLB.ProviderParameters.AWS.Type = specLB.ProviderParameters.AWS.Type
				changed = true
			}
			if statusLB.ProviderParameters.AWS.Type == operatorv1.AWSClassicLoadBalancer {
				if statusLB.ProviderParameters.AWS.ClassicLoadBalancerParameters == nil {
					statusLB.ProviderParameters.AWS.ClassicLoadBalancerParameters = &operatorv1.AWSClassicLoadBalancerParameters{}
				}
				// The only provider parameter that is
				// supported for AWS Classic ELBs is the
				// connection idle timeout.
				var specIdleTimeout metav1.Duration
				if specLB.ProviderParameters.AWS != nil && specLB.ProviderParameters.AWS.ClassicLoadBalancerParameters != nil {
					specIdleTimeout = specLB.ProviderParameters.AWS.ClassicLoadBalancerParameters.ConnectionIdleTimeout
				}
				statusIdleTimeout := statusLB.ProviderParameters.AWS.ClassicLoadBalancerParameters.ConnectionIdleTimeout
				if specIdleTimeout != statusIdleTimeout {
					var v metav1.Duration
					if specIdleTimeout.Duration > 0 {
						v = specIdleTimeout
					}
					statusLB.ProviderParameters.AWS.ClassicLoadBalancerParameters.ConnectionIdleTimeout = v
					changed = true
				}
			}
			if statusLB.ProviderParameters.AWS.Type == operatorv1.AWSNetworkLoadBalancer {
				if statusLB.ProviderParameters.AWS.NetworkLoadBalancerParameters == nil {
					statusLB.ProviderParameters.AWS.NetworkLoadBalancerParameters = &operatorv1.AWSNetworkLoadBalancerParameters{}
				}
				var specNLBProtocol operatorv1.NLBProtocol
				if specLB.ProviderParameters.AWS != nil && specLB.ProviderParameters.AWS.NetworkLoadBalancerParameters != nil {
					specNLBProtocol = specLB.ProviderParameters.AWS.NetworkLoadBalancerParameters.Protocol
				}
				statusNLBProtocol := statusLB.ProviderParameters.AWS.NetworkLoadBalancerParameters.Protocol
				// isPreExistingNLB is true when this NLB existed before the protocol field
				// was introduced. Both spec and status protocol are empty, and the status
				// type was already NLB before this reconcile. Don't default protocol for
				// these ICs to avoid stomping manually-set target-group-attributes annotations.
				isPreExistingNLB := len(specNLBProtocol) == 0 && len(statusNLBProtocol) == 0 &&
					previousStatusLBType == operatorv1.AWSNetworkLoadBalancer
				if len(specNLBProtocol) > 0 && specNLBProtocol != statusNLBProtocol {
					statusLB.ProviderParameters.AWS.NetworkLoadBalancerParameters.Protocol = specNLBProtocol
					changed = true
				} else if len(specNLBProtocol) == 0 && !isPreExistingNLB && statusNLBProtocol != operatorv1.NLBProtocolProxy {
					statusLB.ProviderParameters.AWS.NetworkLoadBalancerParameters.Protocol = operatorv1.NLBProtocolProxy
					changed = true
				}
			}
		case operatorv1.GCPLoadBalancerProvider:
			// The only provider parameter that is supported
			// for GCP is the ClientAccess parameter.
			var statusClientAccess operatorv1.GCPClientAccess
			specClientAccess := specLB.ProviderParameters.GCP.ClientAccess
			if statusLB.ProviderParameters != nil && statusLB.ProviderParameters.GCP != nil {
				statusClientAccess = statusLB.ProviderParameters.GCP.ClientAccess
			}
			if specClientAccess != statusClientAccess {
				if statusLB.ProviderParameters == nil {
					statusLB.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
				}
				if len(statusLB.ProviderParameters.Type) == 0 {
					statusLB.ProviderParameters.Type = operatorv1.GCPLoadBalancerProvider
				}
				if statusLB.ProviderParameters.GCP == nil {
					statusLB.ProviderParameters.GCP = &operatorv1.GCPLoadBalancerParameters{}
				}
				statusLB.ProviderParameters.GCP.ClientAccess = specClientAccess
				changed = true
			}
		case operatorv1.IBMLoadBalancerProvider:
			// The only provider parameter that is supported
			// for IBM is the Protocol parameter.
			var statusProtocol operatorv1.IngressControllerProtocol
			specProtocol := specLB.ProviderParameters.IBM.Protocol
			if statusLB.ProviderParameters != nil && statusLB.ProviderParameters.IBM != nil {
				statusProtocol = statusLB.ProviderParameters.IBM.Protocol
			}
			if specProtocol != statusProtocol {
				if statusLB.ProviderParameters == nil {
					statusLB.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
				}
				if len(statusLB.ProviderParameters.Type) == 0 {
					statusLB.ProviderParameters.Type = operatorv1.IBMLoadBalancerProvider
				}
				if statusLB.ProviderParameters.IBM == nil {
					statusLB.ProviderParameters.IBM = &operatorv1.IBMLoadBalancerParameters{}
				}
				statusLB.ProviderParameters.IBM.Protocol = specProtocol
				changed = true
			}
		}
	case operatorv1.NodePortServiceStrategyType:
		// Update if PROXY protocol is turned on or off.
		if ic.Status.EndpointPublishingStrategy.NodePort == nil {
			ic.Status.EndpointPublishingStrategy.NodePort = &operatorv1.NodePortStrategy{}
		}
		statusNP := ic.Status.EndpointPublishingStrategy.NodePort
		specNP := effectiveStrategy.NodePort
		if specNP != nil && specNP.Protocol != statusNP.Protocol {
			statusNP.Protocol = specNP.Protocol
			changed = true
		}
	case operatorv1.HostNetworkStrategyType:
		if ic.Status.EndpointPublishingStrategy.HostNetwork == nil {
			ic.Status.EndpointPublishingStrategy.HostNetwork = &operatorv1.HostNetworkStrategy{}
		}

		statusHN := ic.Status.EndpointPublishingStrategy.HostNetwork
		specHN := effectiveStrategy.HostNetwork

		if specHN != nil {
			// Update if PROXY protocol is turned on or off.
			if specHN.Protocol != statusHN.Protocol {
				statusHN.Protocol = specHN.Protocol
				changed = true
			}

			// Update if ports have been changed.
			if specHN.HTTPPort != statusHN.HTTPPort {
				statusHN.HTTPPort = specHN.HTTPPort
				changed = true
			}
			if specHN.HTTPSPort != statusHN.HTTPSPort {
				statusHN.HTTPSPort = specHN.HTTPSPort
				changed = true
			}
			if specHN.StatsPort != statusHN.StatsPort {
				statusHN.StatsPort = specHN.StatsPort
				changed = true
			}
		}
	case operatorv1.PrivateStrategyType:
		// Update if PROXY protocol is turned on or off.
		if ic.Status.EndpointPublishingStrategy.Private == nil {
			ic.Status.EndpointPublishingStrategy.Private = &operatorv1.PrivateStrategy{}
		}
		statusPrivate := ic.Status.EndpointPublishingStrategy.Private
		specPrivate := effectiveStrategy.Private
		if specPrivate != nil && specPrivate.Protocol != statusPrivate.Protocol {
			statusPrivate.Protocol = specPrivate.Protocol
			changed = true
		}
	}

	return changed
}

// setDefaultProviderParameters mutates the given LoadBalancerStrategy by
// defaulting its ProviderParameters field based on the cluster ingress config
// and controller-managed defaults.
func setDefaultProviderParameters(lbs *operatorv1.LoadBalancerStrategy, ingressConfig *configv1.Ingress, alreadyAdmitted bool, isNewIngressController bool) {
	var provider operatorv1.LoadBalancerProviderType
	if lbs.ProviderParameters != nil {
		provider = lbs.ProviderParameters.Type
	}
	if len(provider) == 0 && !alreadyAdmitted {
		// Infer the LB type from the cluster ingress config, but only
		// if the ingresscontroller isn't already admitted.
		switch ingressConfig.Spec.LoadBalancer.Platform.Type {
		case configv1.AWSPlatformType:
			provider = operatorv1.AWSLoadBalancerProvider
		}
	}
	switch provider {
	case operatorv1.AWSLoadBalancerProvider:
		if lbs.ProviderParameters == nil {
			lbs.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
		}
		lbs.ProviderParameters.Type = provider
		defaultLBType := operatorv1.AWSClassicLoadBalancer
		if p := ingressConfig.Spec.LoadBalancer.Platform; !alreadyAdmitted && p.Type == configv1.AWSPlatformType && p.AWS != nil {
			if p.AWS.Type == configv1.NLB {
				defaultLBType = operatorv1.AWSNetworkLoadBalancer
			}
		}
		if lbs.ProviderParameters.AWS == nil {
			lbs.ProviderParameters.AWS = &operatorv1.AWSLoadBalancerParameters{}
		}
		if len(lbs.ProviderParameters.AWS.Type) == 0 {
			lbs.ProviderParameters.AWS.Type = defaultLBType
		}
		switch lbs.ProviderParameters.AWS.Type {
		case operatorv1.AWSClassicLoadBalancer:
			if lbs.ProviderParameters.AWS.ClassicLoadBalancerParameters == nil {
				lbs.ProviderParameters.AWS.ClassicLoadBalancerParameters = &operatorv1.AWSClassicLoadBalancerParameters{}
			}
		case operatorv1.AWSNetworkLoadBalancer:
			if lbs.ProviderParameters.AWS.NetworkLoadBalancerParameters == nil {
				lbs.ProviderParameters.AWS.NetworkLoadBalancerParameters = &operatorv1.AWSNetworkLoadBalancerParameters{}
			}
			// Default protocol to PROXY for new IngressControllers. Use isNewIngressController
			// (status not yet initialized) instead of !alreadyAdmitted because alreadyAdmitted
			// can flip on re-admission, which would incorrectly re-default protocol for existing NLBs.
			if len(lbs.ProviderParameters.AWS.NetworkLoadBalancerParameters.Protocol) == 0 && isNewIngressController {
				lbs.ProviderParameters.AWS.NetworkLoadBalancerParameters.Protocol = operatorv1.NLBProtocolProxy
			}
		}

	case operatorv1.GCPLoadBalancerProvider:
		if lbs.ProviderParameters == nil {
			lbs.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
		}
		lbs.ProviderParameters.Type = provider
		if lbs.ProviderParameters.GCP == nil {
			lbs.ProviderParameters.GCP = &operatorv1.GCPLoadBalancerParameters{}
		}
	case operatorv1.IBMLoadBalancerProvider:
		if lbs.ProviderParameters == nil {
			lbs.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
		}
		lbs.ProviderParameters.Type = provider
		if lbs.ProviderParameters.IBM == nil {
			lbs.ProviderParameters.IBM = &operatorv1.IBMLoadBalancerParameters{}
		}
	case operatorv1.OpenStackLoadBalancerProvider:
		if lbs.ProviderParameters == nil {
			lbs.ProviderParameters = &operatorv1.ProviderLoadBalancerParameters{}
		}
		lbs.ProviderParameters.Type = provider
		if lbs.ProviderParameters.OpenStack == nil {
			lbs.ProviderParameters.OpenStack = &operatorv1.OpenStackLoadBalancerParameters{}
		}
	}
}

// tlsProfileSpecForIngressController returns a TLS profile spec based on either
// the profile specified by the given ingresscontroller, the profile specified
// by the APIServer config if the ingresscontroller does not specify one, or the
// "Intermediate" profile if neither the ingresscontroller nor the APIServer
// config specifies one.  Note that the return value must not be mutated by the
// caller; the caller must make a copy if it needs to mutate the value.
func tlsProfileSpecForIngressController(ic *operatorv1.IngressController, apiConfig *configv1.APIServer) *configv1.TLSProfileSpec {
	if hasTLSSecurityProfile(ic) {
		return operatorcontroller.TLSProfileSpecForSecurityProfile(ic.Spec.TLSSecurityProfile)
	}
	return operatorcontroller.TLSProfileSpecForSecurityProfile(apiConfig.Spec.TLSSecurityProfile)
}

// hasTLSSecurityProfile checks whether the given ingresscontroller specifies a
// TLS security profile.
func hasTLSSecurityProfile(ic *operatorv1.IngressController) bool {
	if ic.Spec.TLSSecurityProfile == nil {
		return false
	}
	if len(ic.Spec.TLSSecurityProfile.Type) == 0 {
		return false
	}
	return true
}

// validate attempts to perform validation of the given ingresscontroller and
// returns an error value, which will have a non-nil value of type
// admissionRejection if the ingresscontroller is invalid, or a non-nil value of
// a different type if validation could not be completed.
func (r *reconciler) validate(ic *operatorv1.IngressController, apiConfig *configv1.APIServer) error {
	var errors []error

	ingresses := &operatorv1.IngressControllerList{}
	if err := r.cache.List(context.TODO(), ingresses, client.InNamespace(r.config.Namespace)); err != nil {
		return fmt.Errorf("failed to list ingresscontrollers: %v", err)
	}

	if err := validateDomain(ic); err != nil {
		errors = append(errors, err)
	}
	if err := validateDomainUniqueness(ic, ingresses.Items); err != nil {
		errors = append(errors, err)
	}
	if err := validateTLSSecurityProfile(ic, apiConfig); err != nil {
		errors = append(errors, err)
	}
	if err := validateHTTPHeaderBufferValues(ic); err != nil {
		errors = append(errors, err)
	}
	if err := validateClientTLS(ic); err != nil {
		errors = append(errors, err)
	}
	if err := validateIngressControllerResources(ic); err != nil {
		errors = append(errors, err)
	}
	if err := utilerrors.NewAggregate(errors); err != nil {
		return &admissionRejection{err.Error()}
	}

	return nil
}

// validateIngressControllerResources rejects spec.resources quantities that
// overflow the int64 values consumers derive from them.  Kubernetes converts
// CPU to millicores and every other resource to whole units, and a quantity
// that does not fit silently becomes zero, so the pod would schedule with no
// reservation instead of staying Pending.  It also rejects hugepage sizes
// that are not exact binary multiples and hugepage names that are not in the
// canonical binary form nodes advertise.
func validateIngressControllerResources(ic *operatorv1.IngressController) error {
	cpuMax := resource.NewMilliQuantity(math.MaxInt64, resource.DecimalSI)
	otherMax := resource.NewQuantity(math.MaxInt64, resource.DecimalSI)

	var errs []error
	validateContainer := func(container string, overrides []operatorv1.IngressControllerContainerResource) {
		for _, override := range overrides {
			max := otherMax
			if corev1.ResourceName(override.Name) == corev1.ResourceCPU {
				max = cpuMax
			}
			check := func(field string, q *resource.Quantity) {
				if q != nil && q.Cmp(*max) > 0 {
					errs = append(errs, fmt.Errorf("invalid spec.resources: %s %q %s %q exceeds the maximum supported quantity %q", container, override.Name, field, q.String(), max.String()))
				}
			}
			check("request", override.Request)
			check("limit", override.Limit)
			if size, ok := strings.CutPrefix(override.Name, "hugepages-"); ok {
				if q, err := resource.ParseQuantity(size); err != nil {
					errs = append(errs, fmt.Errorf("invalid spec.resources: %s %q is not a valid hugepage name: %v", container, override.Name, err))
				} else {
					// Nodes advertise hugepages in the canonical binary form
					// (hugepages-2Mi, hugepages-1Gi).  Hugepage sizes are
					// powers of 1024, so a size that is not an exact binary
					// multiple (hugepages-1G) canonicalizes to a plain
					// integer ("1000000000"), a name no node advertises
					// either; reject it instead of suggesting that name.
					// An alias such as hugepages-2048Ki names a different
					// resource, so a pod requesting it never matches any
					// node's capacity.
					s := resource.NewQuantity(q.Value(), resource.BinarySI).String()
					if !strings.HasSuffix(s, "i") {
						errs = append(errs, fmt.Errorf("invalid spec.resources: %s %q is not an exact binary multiple: nodes only advertise hugepage sizes such as hugepages-2Mi and hugepages-1Gi", container, override.Name))
					} else if s != size {
						errs = append(errs, fmt.Errorf("invalid spec.resources: %s %q must use the canonical form %q that nodes advertise", container, override.Name, "hugepages-"+s))
					}
				}
			}
		}
	}
	validateContainer("router", ic.Spec.Resources.Router)
	validateContainer("haproxy", ic.Spec.Resources.HAProxy)
	return utilerrors.NewAggregate(errs)
}

func validateDomain(ic *operatorv1.IngressController) error {
	if len(ic.Status.Domain) == 0 {
		return fmt.Errorf("domain is required")
	}
	return nil
}

// validateDomainUniqueness returns an error if the desired controller's domain
// conflicts with any other admitted controllers.
func validateDomainUniqueness(desired *operatorv1.IngressController, existing []operatorv1.IngressController) error {
	for i := range existing {
		current := existing[i]
		if !ingresscontroller.IsAdmitted(&current) {
			continue
		}
		if desired.UID != current.UID && desired.Status.Domain == current.Status.Domain {
			return fmt.Errorf("conflicts with: %s", current.Name)
		}
	}

	return nil
}

var (
	// validTLSVersions is all allowed values for TLSProtocolVersion.
	validTLSVersions = map[configv1.TLSProtocolVersion]struct{}{
		configv1.VersionTLS10: {},
		configv1.VersionTLS11: {},
		configv1.VersionTLS12: {},
		configv1.VersionTLS13: {},
	}

	// isValidCipher is a regexp for strings that look like cipher names.
	isValidCipher = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]+$`).MatchString
)

// validateTLSSecurityProfile validates the effective TLS security profile used
// for the given ingresscontroller's deployment. The effective profile may be
// specified by the ingresscontroller or inherited from the APIServer config. If
// neither specifies a profile, the Intermediate profile is used.
func validateTLSSecurityProfile(ic *operatorv1.IngressController, apiConfig *configv1.APIServer) error {
	var errs []error

	if apiConfig == nil {
		apiConfig = &configv1.APIServer{}
	}

	// 1. Figure out which profile is in effect.
	var effectiveProfile *configv1.TLSSecurityProfile
	if hasTLSSecurityProfile(ic) {
		effectiveProfile = ic.Spec.TLSSecurityProfile
	} else {
		effectiveProfile = apiConfig.Spec.TLSSecurityProfile
	}

	// 2. Validate the effective profile.
	if effectiveProfile != nil && effectiveProfile.Type == configv1.TLSProfileCustomType {
		spec := effectiveProfile.Custom
		if spec == nil {
			return fmt.Errorf("security profile is not defined")
		}

		if len(spec.Ciphers) == 0 {
			// APIServer requires an empty cipher list for TLS 1.3-only custom
			// profiles, so accept an empty list when the minimum is TLS 1.3.
			if spec.MinTLSVersion != configv1.VersionTLS13 {
				errs = append(errs, fmt.Errorf("security profile has an empty ciphers list"))
			}
		} else {
			invalidCiphers := []string{}
			for _, cipher := range spec.Ciphers {
				if !isValidCipher(strings.TrimPrefix(cipher, "!")) {
					invalidCiphers = append(invalidCiphers, cipher)
				}
			}
			if len(invalidCiphers) != 0 {
				errs = append(errs, fmt.Errorf("security profile has invalid ciphers: %s", strings.Join(invalidCiphers, ", ")))
			}
			switch spec.MinTLSVersion {
			case configv1.VersionTLS10, configv1.VersionTLS11, configv1.VersionTLS12:
				if tlsVersion13Ciphers.HasAll(spec.Ciphers...) {
					errs = append(errs, fmt.Errorf("security profile specifies minTLSVersion: %s and contains only TLSv1.3 cipher suites", spec.MinTLSVersion))
				}
			case configv1.VersionTLS13:
				if !tlsVersion13Ciphers.HasAny(spec.Ciphers...) {
					errs = append(errs, fmt.Errorf("security profile specifies minTLSVersion: %s and contains no TLSv1.3 cipher suites", spec.MinTLSVersion))
				}
			}
		}

		if _, ok := validTLSVersions[spec.MinTLSVersion]; !ok {
			errs = append(errs, fmt.Errorf("security profile has invalid minimum security protocol version: %q", spec.MinTLSVersion))
		}
	}

	// On FIPS-enabled clusters, non-FIPS TLS 1.3 ciphers are filtered from
	// ROUTER_CIPHERSUITES. If the effective profile's only TLS 1.3 cipher suites
	// are non-FIPS, they would all be removed, leaving no TLS 1.3 ciphers
	// configured. Reject such profiles with a clear error message.
	if isFIPSEnabled {
		effectiveProfileSpec := operatorcontroller.TLSProfileSpecForSecurityProfile(effectiveProfile)
		tls13InProfile := tlsVersion13Ciphers.Intersection(sets.NewString(effectiveProfileSpec.Ciphers...))
		if tls13InProfile.Len() > 0 && !tls13InProfile.HasAny(fipsApprovedTLS13Ciphers.UnsortedList()...) {
			errs = append(errs, fmt.Errorf(
				"security profile's TLS 1.3 cipher suites (%s) are not FIPS-compliant"+
					" and will be removed on this FIPS-enabled cluster,"+
					" leaving no TLS 1.3 ciphers configured;"+
					" specify at least one FIPS-compliant TLS 1.3 cipher suite"+
					" (e.g. TLS_AES_128_GCM_SHA256 or TLS_AES_256_GCM_SHA384)"+
					" or remove the non-FIPS cipher suites from the profile",
				strings.Join(tls13InProfile.List(), ", ")))
		}
	}

	return utilerrors.NewAggregate(errs)
}

// validateHTTPHeaderBufferValues validates the given ingresscontroller's header buffer
// size configuration, if it specifies one.
func validateHTTPHeaderBufferValues(ic *operatorv1.IngressController) error {
	bufSize := int(ic.Spec.TuningOptions.HeaderBufferBytes)
	maxRewrite := int(ic.Spec.TuningOptions.HeaderBufferMaxRewriteBytes)

	if bufSize == 0 && maxRewrite == 0 {
		return nil
	}

	// HeaderBufferBytes and HeaderBufferMaxRewriteBytes are both
	// optional fields. Substitute the default values used by the
	// router when either field is empty so that we can ensure that
	// tune.maxrewrite will never wind up being greater than tune.bufsize
	// (which would break router reloads).
	if bufSize == 0 {
		bufSize = routerDefaultHeaderBufferSize
	}
	if maxRewrite == 0 {
		maxRewrite = routerDefaultHeaderBufferMaxRewriteSize
	}

	if bufSize <= maxRewrite {
		return fmt.Errorf("invalid spec.httpHeaderBuffer: headerBufferBytes (%d) "+
			"must be larger than headerBufferMaxRewriteBytes (%d)", bufSize, maxRewrite)
	}

	return nil
}

// validateClientTLS validates the given ingresscontroller's client TLS
// configuration.
func validateClientTLS(ic *operatorv1.IngressController) error {
	errs := []error{}
	for i, pattern := range ic.Spec.ClientTLS.AllowedSubjectPatterns {
		if _, err := syntax.Parse(pattern, syntax.Perl); err != nil {
			errs = append(errs, errors.Wrapf(err, "failed to parse spec.clientTLS.allowedSubjectPatterns[%d]", i))
		}
	}
	return utilerrors.NewAggregate(errs)
}

// ensureIngressDeleted tries to delete ingress, and if successful, will remove
// the finalizer.
func (r *reconciler) ensureIngressDeleted(ingress *operatorv1.IngressController) error {
	errs := []error{}

	// Delete the wildcard DNS record, and block ingresscontroller finalization
	// until the dnsrecord has been finalized.
	dnsRecordName := operatorcontroller.WildcardDNSRecordName(ingress)
	if err := dnsrecord.DeleteDNSRecord(r.client, dnsRecordName); err != nil {
		errs = append(errs, fmt.Errorf("failed to delete wildcard dnsrecord for ingress %s/%s: %v", ingress.Namespace, ingress.Name, err))
	}
	haveRec, _, err := dnsrecord.CurrentDNSRecord(r.client, dnsRecordName)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("failed to get current wildcard dnsrecord for ingress %s/%s: %v. Treating it as present", ingress.Namespace, ingress.Name, err))
	case err == nil && haveRec:
		errs = append(errs, fmt.Errorf("found wildcard dnsrecord after delete for ingress %s/%s: %v", ingress.Namespace, ingress.Name, err))
	default:
		// The router deployment manages the load-balancer service
		// which is used to find the hosted zone id. Delete the deployment
		// only when the dnsrecord does not exist.
		if err := r.ensureRouterDeleted(ingress); err != nil {
			errs = append(errs, fmt.Errorf("failed to delete deployment for ingress %s/%s: %v", ingress.Namespace, ingress.Name, err))
		}
		if haveDepl, _, err := r.currentRouterDeployment(ingress); err != nil {
			errs = append(errs, fmt.Errorf("failed to get deployment for ingress %s/%s: %v", ingress.Namespace, ingress.Name, err))
		} else if haveDepl {
			errs = append(errs, fmt.Errorf("deployment still exists for ingress %s/%s", ingress.Namespace, ingress.Name))
		} else {
			// Wait for all the router pods to be deleted. This is important because the router deployment
			// gets deleted a handful of milliseconds before the router pods process the graceful shutdown. This causes
			// a race condition in which we clear route status, then the router pod will race to re-admit the status in
			// these few milliseconds before it initiates the graceful shutdown. The only way to avoid is to wait
			// until all router pods are deleted.
			if allDeleted, err := r.allRouterPodsDeleted(ingress); err != nil {
				errs = append(errs, err)
			} else if allDeleted {
				// Deployment has been deleted and there are no more pods left.
				// Clear all routes status for this ingress controller.
				statusErrs := r.clearAllRoutesStatusForIngressController(ingress.ObjectMeta.Name)
				errs = append(errs, statusErrs...)
			} else {
				errs = append(errs, retryable.New(fmt.Errorf("not all router pods have been deleted for %s/%s", ingress.Namespace, ingress.Name), 15*time.Second))
			}
		}
	}

	// Delete the metrics related to the ingresscontroller
	DeleteIngressControllerConditionsMetric(ingress)
	DeleteActiveNLBMetrics(ingress)
	DeleteNLBHairpinRiskMetric(ingress)
	DeleteDeploymentAvailableTransitionsMetric(ingress)
	DeleteIngressControllerResourceConfigurationUnschedulableMetric(ingress.Name)
	delete(r.lastResourceSchedulingProblem, ingress.Name)

	// Delete the RoutesPerShard metric label corresponding to the Ingress Controller.
	routemetrics.DeleteRouteMetricsControllerRoutesPerShardMetric(ingress.Name)

	if len(errs) == 0 {
		// Remove the ingresscontroller finalizer.
		if slice.ContainsString(ingress.Finalizers, manifests.IngressControllerFinalizer) {
			updated := ingress.DeepCopy()
			updated.Finalizers = slice.RemoveString(updated.Finalizers, manifests.IngressControllerFinalizer)
			if err := r.client.Update(context.TODO(), updated); err != nil {
				errs = append(errs, fmt.Errorf("failed to remove finalizer from ingresscontroller %s: %v", ingress.Name, err))
			}
		}
	}
	return retryable.NewMaybeRetryableAggregate(errs)
}

// ensureIngressController ensures all necessary router resources exist for a
// given ingresscontroller.  Any error values are collected into either a
// retryable.Error value, if any of the error values are retryable, or else an
// Aggregate error value.
func (r *reconciler) ensureIngressController(ci *operatorv1.IngressController, dnsConfig *configv1.DNS, infraConfig *configv1.Infrastructure, platformStatus *configv1.PlatformStatus, ingressConfig *configv1.Ingress, apiConfig *configv1.APIServer, networkConfig *configv1.Network, clusterProxyConfig *configv1.Proxy) error {
	// Before doing anything at all with the controller, ensure it has a finalizer
	// so we can clean up later.
	if !slice.ContainsString(ci.Finalizers, manifests.IngressControllerFinalizer) {
		updated := ci.DeepCopy()
		updated.Finalizers = append(updated.Finalizers, manifests.IngressControllerFinalizer)
		if err := r.client.Update(context.TODO(), updated); err != nil {
			return fmt.Errorf("failed to update finalizers: %w", err)
		}
		if err := r.client.Get(context.TODO(), types.NamespacedName{Namespace: updated.Namespace, Name: updated.Name}, updated); err != nil {
			return fmt.Errorf("failed to get ingresscontroller: %w", err)
		}
		ci = updated
	}

	if _, _, err := r.ensureClusterRole(); err != nil {
		return fmt.Errorf("failed to ensure cluster role: %w", err)
	}

	if _, _, err := r.ensureRouterNamespace(); err != nil {
		return fmt.Errorf("failed to ensure namespace: %w", err)
	}

	if err := r.ensureRouterServiceAccount(); err != nil {
		return fmt.Errorf("failed to ensure service account: %w", err)
	}

	if err := r.ensureRouterClusterRoleBinding(); err != nil {
		return fmt.Errorf("failed to ensure cluster role binding: %w", err)
	}

	var errs []error
	if _, _, err := r.ensureServiceCAConfigMap(); err != nil {
		// Even if we were unable to create the configmap at this time,
		// it is still safe try to create the deployment, as it
		// specifies that the volume mount is non-optional, meaning the
		// deployment will not start until the configmap exists.
		errs = append(errs, err)
	}

	var haveClientCAConfigmap bool
	clientCAConfigmap := &corev1.ConfigMap{}
	if len(ci.Spec.ClientTLS.ClientCA.Name) != 0 {
		name := operatorcontroller.ClientCAConfigMapName(ci)
		if err := r.cache.Get(context.TODO(), name, clientCAConfigmap); err != nil {
			errs = append(errs, fmt.Errorf("failed to get client CA configmap: %w", err))
			return utilerrors.NewAggregate(errs)
		}
		haveClientCAConfigmap = true
	}

	_, currentLBService, err := r.currentLoadBalancerService(ci)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to get load balancer service for %s: %w", ci.Name, err))
		return utilerrors.NewAggregate(errs)
	}

	// When auto-delete is set, the service will be deleted and recreated in this reconcile.
	// Use status (nil) so proxyNeeded reflects the intended state, not the old service.
	serviceForProxyCheck := currentLBService
	if _, autoDelete := ci.Annotations[autoDeleteLoadBalancerAnnotation]; autoDelete {
		serviceForProxyCheck = nil
	}
	proxyNeeded, err := IsProxyProtocolNeeded(ci, platformStatus, serviceForProxyCheck)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to determine if proxy protocol is needed for ingresscontroller %s/%s: %w", ci.Namespace, ci.Name, err))
		return utilerrors.NewAggregate(errs)
	}

	haveDepl, deployment, err := r.ensureRouterDeployment(ci, infraConfig, ingressConfig, apiConfig, networkConfig, haveClientCAConfigmap, clientCAConfigmap, clusterProxyConfig, currentLBService, proxyNeeded)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to ensure deployment: %w", err))
		return utilerrors.NewAggregate(errs)
	} else if !haveDepl {
		errs = append(errs, fmt.Errorf("failed to get router deployment %s/%s", ci.Namespace, ci.Name))
		return utilerrors.NewAggregate(errs)
	}

	trueVar := true
	deploymentRef := metav1.OwnerReference{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       deployment.Name,
		UID:        deployment.UID,
		Controller: &trueVar,
	}

	if err := r.ensureRouterNetworkPolicy(ci, deploymentRef); err != nil {
		return fmt.Errorf("failed to ensure network policy: %w", err)
	}

	if _, _, err := r.ensureRouterDenyAllNetworkPolicy(); err != nil {
		return fmt.Errorf("failed to ensure default namespace network policy: %w", err)
	}

	var wildcardRecord *iov1.DNSRecord
	haveLB, lbService, err := r.ensureLoadBalancerService(ci, deploymentRef, platformStatus, proxyNeeded)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to ensure load balancer service for %s: %v", ci.Name, err))
	} else {
		dnsRecordName := operatorcontroller.WildcardDNSRecordName(ci)
		icRef := metav1.OwnerReference{
			APIVersion:         operatorv1.GroupVersion.String(),
			Kind:               "IngressController",
			Name:               ci.Name,
			UID:                ci.UID,
			Controller:         &trueVar,
			BlockOwnerDeletion: &trueVar,
		}
		dnsRecordLabels := map[string]string{
			manifests.OwningIngressControllerLabel: ci.Name,
		}
		if _, record, err := dnsrecord.EnsureWildcardDNSRecord(r.client, dnsRecordName, dnsRecordLabels, icRef, ci.Status.Domain, ci.Status.EndpointPublishingStrategy, lbService, haveLB, platformStatus); err != nil {
			errs = append(errs, fmt.Errorf("failed to ensure wildcard dnsrecord for %s: %v", ci.Name, err))
		} else {
			wildcardRecord = record
		}
	}

	if _, _, err := r.ensureNodePortService(ci, deploymentRef); err != nil {
		errs = append(errs, err)
	}

	if haveSvc, internalSvc, err := r.ensureInternalIngressControllerService(ci, deploymentRef); err != nil {
		errs = append(errs, fmt.Errorf("failed to create internal router service for ingresscontroller %s: %v", ci.Name, err))
	} else if !haveSvc {
		errs = append(errs, fmt.Errorf("failed to get internal route service for ingresscontroller %s: %w", ci.Name, err))
	} else if err := r.ensureMetricsIntegration(ci, internalSvc, deploymentRef); err != nil {
		errs = append(errs, fmt.Errorf("failed to integrate metrics with openshift-monitoring for ingresscontroller %s: %v", ci.Name, err))
	}

	if _, _, err := r.ensureRsyslogConfigMap(ci, deploymentRef); err != nil {
		errs = append(errs, err)
	}

	if _, _, err := r.ensureRouterPodDisruptionBudget(ci, deploymentRef, ingressConfig, infraConfig); err != nil {
		errs = append(errs, err)
	}

	operandEvents := &corev1.EventList{}
	if err := r.cache.List(context.TODO(), operandEvents, client.InNamespace(operatorcontroller.DefaultOperandNamespace)); err != nil {
		errs = append(errs, fmt.Errorf("failed to list events in namespace %q: %v", operatorcontroller.DefaultOperandNamespace, err))
	}

	pods := &corev1.PodList{}
	if err := r.cache.List(context.TODO(), pods, client.InNamespace(operatorcontroller.DefaultOperandNamespace)); err != nil {
		errs = append(errs, fmt.Errorf("failed to list pods in namespace %q: %v", operatorcontroller.DefaultOperandNamespace, err))
		// A list failure must not be treated as an empty list, or the
		// status sync would report recovery from unknown pod state and
		// reset the resource-configuration alert.
		pods = nil
	}

	// The node list is used only for external-control-plane clusters to
	// distinguish the initial HCP state, where the ingress operator can be
	// ready before guest worker nodes exist, from a later router outage. A list
	// failure must not be treated as an empty list.
	var nodes *corev1.NodeList
	if infraConfig.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
		nodes = &corev1.NodeList{}
		if err := r.cache.List(context.TODO(), nodes); err != nil {
			errs = append(errs, fmt.Errorf("failed to list nodes: %w", err))
			nodes = nil
		}
	}

	syncStatusErr, updated := r.syncIngressControllerStatus(ci, deployment, deploymentRef, pods, lbService, operandEvents.Items, wildcardRecord, dnsConfig, platformStatus, ingressConfig, infraConfig.Status.ControlPlaneTopology, nodes)
	errs = append(errs, syncStatusErr)

	// If syncIngressControllerStatus updated our ingress status, it's important we query for that new object.
	// If we don't, then the next function syncRouteStatus would always fail because it has a stale ingress object.
	if updated {
		updatedIc := &operatorv1.IngressController{}
		if err := r.client.Get(context.TODO(), types.NamespacedName{Namespace: ci.Namespace, Name: ci.Name}, updatedIc); err != nil {
			errs = append(errs, fmt.Errorf("failed to get ingresscontroller: %w", err))
		}
		ci = updatedIc
	}

	SetIngressControllerNLBMetric(ci)
	SetNLBHairpinRiskMetric(ci)

	// If the lbService exists for the "default" IngressController, then update Infra CR's PlatformStatus with the Ingress LB IPs.
	if haveLB && ci.Name == manifests.DefaultIngressControllerName {
		// For platforms with ClusterHosted DNS, only update Infrastructure API after machine-config is ready.
		// Background: MCO uses the infrastructure CR to generate its master ignition. Adding the ingress
		// LB IPs before MCO has done that would cause the ignition file generated by the MCO to be
		// different from the one generated by the Installer (without the ingress LB IPs). This race
		// prevents masters (usually master 1 or 2) from becoming ready.
		// This fix would cause a reboot of the master nodes when the Infra CR is eventually mutated but
		// we are OK with that.
		if needsClusterHostedDNS(infraConfig) {
			if !isMCOReady(context.TODO(), r.client) {
				log.Info("Skipping Infrastructure status update: machine-config not yet ready")
			} else {
				if updated, err := computeUpdatedInfraFromService(lbService, infraConfig); err != nil {
					errs = append(errs, fmt.Errorf("failed to update Infrastructure PlatformStatus: %w", err))
				} else if updated {
					if err := r.client.Status().Update(context.TODO(), infraConfig); err != nil {
						errs = append(errs, fmt.Errorf("failed to update Infrastructure CR after updating Ingress LB IPs: %w", err))
					} else {
						log.Info("successfully updated Infra CR with Ingress Load Balancer IPs")
					}
				}
			}
		}
	}
	errs = append(errs, r.syncRouteStatus(ci)...)

	return retryable.NewMaybeRetryableAggregate(errs)
}

// IsStatusDomainSet checks whether status.domain of ingress is set.
func IsStatusDomainSet(ingress *operatorv1.IngressController) bool {
	if len(ingress.Status.Domain) == 0 {
		return false
	}
	return true
}

// IsProxyProtocolNeeded checks whether proxy protocol is needed based
// upon the given ic and platform.
func IsProxyProtocolNeeded(ic *operatorv1.IngressController, platform *configv1.PlatformStatus, service *corev1.Service) (bool, error) {
	if platform == nil {
		return false, fmt.Errorf("platform status is missing; failed to determine if proxy protocol is needed for %s/%s",
			ic.Namespace, ic.Name)
	}
	switch ic.Status.EndpointPublishingStrategy.Type {
	case operatorv1.LoadBalancerServiceStrategyType:
		// This can really be done for any external [cloud] LBs that support the proxy protocol.
		switch platform.Type {
		case configv1.AWSPlatformType:
			// TRICKY: If the service exists, use the LB type annotation from the service,
			//         as status will be inaccurate if a LB type update is pending.
			//         If the service does not exist, the status WILL be what determines the next LB type.
			lbType := getEffectiveAWSLoadBalancerType(ic, service)
			if lbType == operatorv1.AWSClassicLoadBalancer {
				return true, nil
			}
			if lbType == operatorv1.AWSNetworkLoadBalancer &&
				getAWSNLBProtocol(ic.Status.EndpointPublishingStrategy) == operatorv1.NLBProtocolProxy {
				return true, nil
			}
			return false, nil
		case configv1.IBMCloudPlatformType:
			if ic.Status.EndpointPublishingStrategy.LoadBalancer != nil &&
				ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters != nil &&
				ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters.IBM != nil &&
				ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters.IBM.Protocol == operatorv1.ProxyProtocol {
				return true, nil
			}
		}

	case operatorv1.HostNetworkStrategyType:
		if ic.Status.EndpointPublishingStrategy.HostNetwork != nil {
			return ic.Status.EndpointPublishingStrategy.HostNetwork.Protocol == operatorv1.ProxyProtocol, nil
		}
	case operatorv1.NodePortServiceStrategyType:
		if ic.Status.EndpointPublishingStrategy.NodePort != nil {
			return ic.Status.EndpointPublishingStrategy.NodePort.Protocol == operatorv1.ProxyProtocol, nil
		}
	case operatorv1.PrivateStrategyType:
		if ic.Status.EndpointPublishingStrategy.Private != nil {
			return ic.Status.EndpointPublishingStrategy.Private.Protocol == operatorv1.ProxyProtocol, nil
		}
	}
	return false, nil
}

// allRouterPodsDeleted determines if all the router pods for a given ingress controller are deleted.
func (r *reconciler) allRouterPodsDeleted(ingress *operatorv1.IngressController) (bool, error) {
	// List all pods that are owned by the ingress controller.
	podList := &corev1.PodList{}
	labels := map[string]string{
		operatorcontroller.ControllerDeploymentLabel: ingress.Name,
	}
	if err := r.client.List(context.TODO(), podList, client.InNamespace(operatorcontroller.DefaultOperandNamespace), client.MatchingLabels(labels)); err != nil {
		return false, fmt.Errorf("failed to list all pods owned by %s: %w", ingress.Name, err)
	}
	// If any pods exist, return false since they haven't all been deleted.
	if len(podList.Items) > 0 {
		return false, nil
	}

	return true, nil
}

// needsClusterHostedDNS checks if the platform is configured with ClusterHosted DNS type.
func needsClusterHostedDNS(infraConfig *configv1.Infrastructure) bool {
	platformStatus := infraConfig.Status.PlatformStatus
	if platformStatus == nil {
		return false
	}

	switch platformStatus.Type {
	case configv1.AWSPlatformType:
		return platformStatus.AWS != nil &&
			platformStatus.AWS.CloudLoadBalancerConfig != nil &&
			platformStatus.AWS.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType
	case configv1.AzurePlatformType:
		return platformStatus.Azure != nil &&
			platformStatus.Azure.CloudLoadBalancerConfig != nil &&
			platformStatus.Azure.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType
	case configv1.GCPPlatformType:
		return platformStatus.GCP != nil &&
			platformStatus.GCP.CloudLoadBalancerConfig != nil &&
			platformStatus.GCP.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType
	default:
		return false
	}
}

// isMCOReady checks if the machine-config-operator is ready by examining its
// ClusterOperator conditions. Returns true if machine-config-operator is
// Available=True and Progressing=False.
func isMCOReady(ctx context.Context, client client.Client) bool {
	mco := &configv1.ClusterOperator{}
	if err := client.Get(ctx, types.NamespacedName{Name: "machine-config"}, mco); err != nil {
		// If machine-config is not available, assume it's not ready
		if kerrors.IsNotFound(err) {
			log.V(2).Info("failed to get machine-config ClusterOperator, assuming not ready", "error", err)
		} else {
			log.Error(err, "failed to get machine-config ClusterOperator")
		}
		return false
	}

	availableCondition := false
	progressingCondition := true // Default to true (progressing) if not found

	for _, condition := range mco.Status.Conditions {
		if condition.Type == configv1.OperatorAvailable && condition.Status == configv1.ConditionTrue {
			availableCondition = true
		}
		if condition.Type == configv1.OperatorProgressing && condition.Status == configv1.ConditionFalse {
			progressingCondition = false
		}
	}

	// MCO is ready when Available=True and Progressing=False
	return availableCondition && !progressingCondition
}

// computeUpdatedInfraFromService updates PlatformStatus for AWS, Azure and GCP with Ingress LB IPs when the DNSType is `ClusterHosted`.
func computeUpdatedInfraFromService(service *corev1.Service, infraConfig *configv1.Infrastructure) (bool, error) {
	platformStatus := infraConfig.Status.PlatformStatus
	if platformStatus == nil {
		return false, fmt.Errorf("invalid PlatformStatus within Infrastructure config")
	}
	ipCmpOpts := []cmp.Option{
		cmpopts.EquateEmpty(),
		cmpopts.SortSlices(func(a, b configv1.IP) bool {
			return a < b
		}),
	}
	// The cluster has to run its own CoreDNS pod for DNS. Update Infra CR with the Ingress LB IPs.
	// These values are used to configure the in-cluster DNS to provide resolution for *.apps.
	switch platformStatus.Type {
	case configv1.AWSPlatformType:
		// On the AWS platform, only the Ingress LB's Hostname is available.
		// Resolve this Hostname to its IPs before adding to the Infra CR.
		if platformStatus.AWS != nil && platformStatus.AWS.CloudLoadBalancerConfig != nil && platformStatus.AWS.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType {
			if platformStatus.AWS.CloudLoadBalancerConfig.ClusterHosted == nil {
				platformStatus.AWS.CloudLoadBalancerConfig.ClusterHosted = &configv1.CloudLoadBalancerIPs{}
			}
			ingresses := service.Status.LoadBalancer.Ingress
			ingressLBIPs := []configv1.IP{}
			for _, ingress := range ingresses {
				// Resolving the LoadBalancer's IPs is not ideal because they may change, but currently there is no better alternative.
				ingressIPs, err := net.LookupIP(ingress.Hostname)
				if err != nil {
					return false, fmt.Errorf("failed to lookup IP addresses corresponding to AWS LB hostname: %w", err)
				}

				if len(ingressIPs) > 0 {
					for _, ingressIP := range ingressIPs {
						ingressLBIPs = append(ingressLBIPs, configv1.IP(ingressIP.String()))
					}
				}
			}
			if !cmp.Equal(platformStatus.AWS.CloudLoadBalancerConfig.ClusterHosted.IngressLoadBalancerIPs, ingressLBIPs, ipCmpOpts...) {
				platformStatus.AWS.CloudLoadBalancerConfig.ClusterHosted.IngressLoadBalancerIPs = ingressLBIPs
				log.Info("Updating AWS Infrastructure status with Ingress Load Balancer IPs")
				return true, nil
			}
		}
		return false, nil
	case configv1.AzurePlatformType:
		if platformStatus.Azure != nil && platformStatus.Azure.CloudLoadBalancerConfig != nil && platformStatus.Azure.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType {
			if platformStatus.Azure.CloudLoadBalancerConfig.ClusterHosted == nil {
				platformStatus.Azure.CloudLoadBalancerConfig.ClusterHosted = &configv1.CloudLoadBalancerIPs{}
			}
			ingresses := service.Status.LoadBalancer.Ingress
			ingressLBIPs := []configv1.IP{}
			for _, ingress := range ingresses {
				if len(ingress.IP) > 0 {
					ingressLBIPs = append(ingressLBIPs, configv1.IP(ingress.IP))
				}
			}
			if !cmp.Equal(platformStatus.Azure.CloudLoadBalancerConfig.ClusterHosted.IngressLoadBalancerIPs, ingressLBIPs, ipCmpOpts...) {
				platformStatus.Azure.CloudLoadBalancerConfig.ClusterHosted.IngressLoadBalancerIPs = ingressLBIPs
				log.Info("Updating Azure Infrastructure status with Ingress Load Balancer IPs")
				return true, nil
			}
		}
		return false, nil
	case configv1.GCPPlatformType:
		if platformStatus.GCP != nil && platformStatus.GCP.CloudLoadBalancerConfig != nil && platformStatus.GCP.CloudLoadBalancerConfig.DNSType == configv1.ClusterHostedDNSType {
			if platformStatus.GCP.CloudLoadBalancerConfig.ClusterHosted == nil {
				platformStatus.GCP.CloudLoadBalancerConfig.ClusterHosted = &configv1.CloudLoadBalancerIPs{}
			}
			ingresses := service.Status.LoadBalancer.Ingress
			ingressLBIPs := []configv1.IP{}
			for _, ingress := range ingresses {
				if len(ingress.IP) > 0 {
					ingressLBIPs = append(ingressLBIPs, configv1.IP(ingress.IP))
				}
			}
			if !cmp.Equal(platformStatus.GCP.CloudLoadBalancerConfig.ClusterHosted.IngressLoadBalancerIPs, ingressLBIPs, ipCmpOpts...) {
				platformStatus.GCP.CloudLoadBalancerConfig.ClusterHosted.IngressLoadBalancerIPs = ingressLBIPs
				log.Info("Updating GCP Infrastructure status with Ingress Load Balancer IPs")
				return true, nil
			}
		}
		return false, nil
	default:
		return false, nil
	}
}
