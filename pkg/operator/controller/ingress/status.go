package ingress

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/openshift/cluster-ingress-operator/pkg/manifests"
	"github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	"github.com/openshift/cluster-ingress-operator/pkg/resources/status"
	"github.com/openshift/cluster-ingress-operator/pkg/util/retryableerror"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	iov1 "github.com/openshift/api/operatoringress/v1"

	oputil "github.com/openshift/cluster-ingress-operator/pkg/util"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	utilclock "k8s.io/utils/clock"
)

// clock is to enable unit testing
var clock utilclock.Clock = utilclock.RealClock{}

// expectedCondition contains a condition that is expected to be checked when
// determining Available or Degraded status of the ingress controller
type expectedCondition struct {
	condition string
	status    operatorv1.ConditionStatus
	// ifConditionsTrue is a list of prerequisite conditions that should be true
	// or else the condition is not checked.
	ifConditionsTrue []string
	gracePeriod      time.Duration
	// ignoreReasons specifies condition reasons that should be ignored when
	// determining if the expected condition is met. This allows distinguishing
	// between significant state changes (configuration rollouts) and transient
	// infrastructure events (node reboots, pod restarts).
	// ignoreReasons are only consulted when the condition exists and its Status
	// differs from expected.status; they are not consulted if the condition is
	// entirely missing.
	ignoreReasons []string
}

const (
	ReasonDeploymentRollingOut = "DeploymentRollingOut"
	ReasonNotRollingOut        = "DeploymentNotRollingOut"
	ReasonPodsStarting         = "PodsStarting"
	ReasonReplicasStabilizing  = "ReplicasStabilizing"
	ReasonAwaitingNodes        = "AwaitingNodes"

	deploymentNewRSAvailableReason = "NewReplicaSetAvailable"
	// Allow time for the deployment status to observe readiness after MinReadySeconds expires.
	deploymentAvailableGraceBuffer = 30 * time.Second
)

// syncIngressControllerStatus computes the current status of ic and
// updates status upon any changes since last sync.
func (r *reconciler) syncIngressControllerStatus(ic *operatorv1.IngressController, deployment *appsv1.Deployment, deploymentRef metav1.OwnerReference, pods *corev1.PodList, service *corev1.Service, operandEvents []corev1.Event, wildcardRecord *iov1.DNSRecord, dnsConfig *configv1.DNS, platformStatus *configv1.PlatformStatus, ingressConfig *configv1.Ingress, controlPlaneTopology configv1.TopologyMode, nodes *corev1.NodeList) (error, bool) {
	updatedIc := false
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return fmt.Errorf("deployment has invalid spec.selector: %v", err), updatedIc
	}
	waitingForNodes := shouldWaitForNodes(ic, deployment, controlPlaneTopology, nodes)
	wasWaitingForNodes := ingressControllerWasWaitingForNodes(ic)

	// Compute and publish the resource-configuration gauge before the
	// certificate lookup below, which can fail and return early, so a stale
	// value cannot survive an API error.  A nil pod list means the list call
	// failed; keep the last published value.
	var podItems []corev1.Pod
	resourceSchedulingProblem := ""
	if pods != nil {
		podItems = pods.Items
		overriddenResources := overriddenResourceNames(ic.Spec.Resources)
		if len(overriddenResources) > 0 {
			resourceSchedulingProblem = resourceUnschedulablePodMessage(deployment, podItems, overriddenResources)
		}
		SetIngressControllerResourceConfigurationUnschedulableMetric(ic.Name, resourceSchedulingProblem != "")
		// Record the event on change rather than on status update: a
		// shortage within maxUnavailable changes no condition, so the status
		// update below can be skipped while the problem persists.
		r.recordResourceSchedulingProblemEvent(ic, resourceSchedulingProblem)
	}

	secret := &corev1.Secret{}
	secretName := controller.RouterEffectiveDefaultCertificateSecretName(ic, deployment.Namespace)
	if err := r.client.Get(context.TODO(), secretName, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get the default certificate secret %s for ingresscontroller %s/%s: %w", secretName, ic.Namespace, ic.Name, err), updatedIc
	}

	var errs []error

	updated := ic.DeepCopy()
	updated.Status.AvailableReplicas = deployment.Status.AvailableReplicas
	updated.Status.Selector = selector.String()
	updated.Status.TLSProfile = computeIngressTLSProfile(ic.Status.TLSProfile, deployment)

	clearIngressControllerInactiveAWSLBTypeParametersStatus(platformStatus, updated, service)

	if updated.Status.EndpointPublishingStrategy != nil && updated.Status.EndpointPublishingStrategy.LoadBalancer != nil {
		updated.Status.EndpointPublishingStrategy.LoadBalancer.AllowedSourceRanges = computeAllowedSourceRanges(service)
	}
	if platformStatus.Type == configv1.AWSPlatformType {
		updateIngressControllerAWSSubnetStatus(updated, service)
		updateIngressControllerAWSEIPAllocationStatus(updated, service)
		updateIngressControllerAWSSecurityGroupStatus(updated, service)
	}
	if platformStatus.Type == configv1.OpenStackPlatformType {
		updateIngressControllerFloatingIPOpenStackStatus(updated, service)
	}

	haproxyVersion, _, err := getEffectiveHAProxyVersionAndImage(ic, &r.config, ingressConfig)
	if err != nil {
		errs = append(errs, err)
		haproxyVersion = ""
	}
	updated.Status.EffectiveHAProxyVersion = haproxyVersion

	deploymentAvailableCondition := computeDeploymentAvailableCondition(deployment)
	previousDeploymentAvailableCondition, hasPreviousDeploymentAvailableCondition := findOperatorCondition(ic.Status.Conditions, IngressControllerDeploymentAvailableConditionType)
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, deploymentAvailableCondition)
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeDeploymentReplicasMinAvailableCondition(deployment, podItems))
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeDeploymentReplicasAllAvailableCondition(deployment))
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeDeploymentRollingOutCondition(deployment))
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, status.ComputeLoadBalancerStatus(ic, service, operandEvents, false)...)
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeLoadBalancerProgressingStatus(updated, service, platformStatus))
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, status.ComputeDNSStatus(ic, wildcardRecord, platformStatus, dnsConfig, false)...)
	if wasWaitingForNodes && !waitingForNodes {
		resetIngressStartupConditionTransitionTimes(updated.Status.Conditions)
	}
	availableCondition, err := computeIngressAvailableCondition(updated.Status.Conditions, updated.Status.AvailableReplicas)
	errs = append(errs, err)
	if waitingForNodes && availableCondition.Status == operatorv1.ConditionFalse {
		availableCondition.Reason = ReasonAwaitingNodes
		message := "IngressController is waiting for a ready node matching the router deployment."
		if availableCondition.Message != "" {
			message += " " + availableCondition.Message
		}
		availableCondition.Message = message
	}
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, availableCondition)
	degradedCondition, err := computeIngressDegradedCondition(updated.Status.Conditions, updated.Name, deployment.Spec.MinReadySeconds, waitingForNodes)
	errs = append(errs, err)
	// When spec.resources is set and the router pods cannot be scheduled
	// because the cluster cannot satisfy the requested resources, name
	// spec.resources as the likely cause. The administrator chose these
	// values, and Red Hat does not support failures they cause.
	if resourceSchedulingProblem != "" && degradedCondition.Status == operatorv1.ConditionTrue {
		degradedCondition.Message += " The router pods may not fit the resources configured in spec.resources; reduce those values or add capacity to the cluster."
	}
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeIngressProgressingCondition(updated.Status.Conditions))
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, degradedCondition)
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeIngressUpgradeableCondition(updated, r.config, deploymentRef, service, platformStatus, secret))
	updated.Status.Conditions = MergeConditions(updated.Status.Conditions, computeIngressEvaluationConditionsDetectedCondition(ic, service))

	updated.Status.Conditions = PruneConditions(updated.Status.Conditions)

	if !IngressStatusesEqual(updated.Status, ic.Status) {
		if err := r.client.Status().Update(context.TODO(), updated); err != nil {
			errs = append(errs, fmt.Errorf("failed to update ingresscontroller status: %v", err))
		} else {
			updatedIc = true
			if hasPreviousDeploymentAvailableCondition {
				RecordDeploymentAvailableTransition(ic.Name, previousDeploymentAvailableCondition, deploymentAvailableCondition)
			}
		}
	}
	//OCPBUGS-61508 set at every reconcile the ingress_controller_conditions metrics
	SetIngressControllerConditionsMetric(updated)
	return retryableerror.NewMaybeRetryableAggregate(errs), updatedIc
}

// syncIngressControllerSelectorStatus syncs the routeSelector and namespaceSelector
// from the spec to the status for tracking selector state.
func (r *reconciler) syncIngressControllerSelectorStatus(ic *operatorv1.IngressController) error {
	// Sync selectors from Spec to Status. This allows us to determine if either of these were updated.
	updated := ic.DeepCopy()
	updated.Status.RouteSelector = ic.Spec.RouteSelector
	updated.Status.NamespaceSelector = ic.Spec.NamespaceSelector

	if err := r.client.Status().Update(context.TODO(), updated); err != nil {
		return fmt.Errorf("failed to update ingresscontroller status: %w", err)
	}

	return nil
}

// MergeConditions adds or updates matching conditions, and updates
// the transition time if the status of a condition changed. Returns
// the updated condition array.
func MergeConditions(conditions []operatorv1.OperatorCondition, updates ...operatorv1.OperatorCondition) []operatorv1.OperatorCondition {
	now := metav1.NewTime(clock.Now())
	var additions []operatorv1.OperatorCondition
	for i, update := range updates {
		add := true
		for j, cond := range conditions {
			if cond.Type == update.Type {
				add = false
				if update.Status != conditions[j].Status {
					conditions[j].LastTransitionTime = now
				}
				conditions[j].Reason = update.Reason
				conditions[j].Message = update.Message
				conditions[j].Status = update.Status
				break
			}
		}
		if add {
			updates[i].LastTransitionTime = now
			additions = append(additions, updates[i])
		}
	}
	conditions = append(conditions, additions...)
	return conditions
}

// findOperatorCondition returns the condition of the given type from
// conditions, and a Boolean indicating whether it was found.
func findOperatorCondition(conditions []operatorv1.OperatorCondition, conditionType string) (operatorv1.OperatorCondition, bool) {
	for _, c := range conditions {
		if c.Type == conditionType {
			return c, true
		}
	}
	return operatorv1.OperatorCondition{}, false
}

// findPodCondition returns the pod's condition of the given type, or nil.
func findPodCondition(pod *corev1.Pod, conditionType corev1.PodConditionType) *corev1.PodCondition {
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == conditionType {
			return &pod.Status.Conditions[i]
		}
	}
	return nil
}

// PruneConditions removes any conditions that are not currently supported.
// Returns the updated condition array.
func PruneConditions(conditions []operatorv1.OperatorCondition) []operatorv1.OperatorCondition {
	for i, condition := range conditions {
		// PodsScheduled was removed in 4.13.0.
		// TODO: Remove this fix-up logic in 4.14.
		if condition.Type == "PodsScheduled" {
			conditions = append(conditions[:i], conditions[i+1:]...)
		}
	}
	return conditions
}

// computeIngressTLSProfile computes the ingresscontroller's current TLS
// profile.  If the deployment is ready, then the TLS profile is inferred from
// deployment's pod template spec.  Otherwise the previous TLS profile is used.
func computeIngressTLSProfile(oldProfile *configv1.TLSProfileSpec, deployment *appsv1.Deployment) *configv1.TLSProfileSpec {
	if deployment.Status.Replicas != deployment.Status.UpdatedReplicas {
		return oldProfile
	}

	newProfile := inferTLSProfileSpecFromDeployment(deployment)

	return newProfile
}

// computeAllowedSourceRanges computes the effective AllowedSourceRanges value
// by looking at the LoadBalancerSourceRanges field and service.beta.kubernetes.io/load-balancer-source-ranges
// annotation of the LoadBalancer-typed Service. The field takes precedence over the annotation.
func computeAllowedSourceRanges(service *corev1.Service) []operatorv1.CIDR {
	if service == nil {
		return nil
	}
	cidrs := []operatorv1.CIDR{}
	if len(service.Spec.LoadBalancerSourceRanges) > 0 {
		for _, r := range service.Spec.LoadBalancerSourceRanges {
			cidrs = append(cidrs, operatorv1.CIDR(r))
		}
		return cidrs
	}

	if a, ok := service.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey]; ok {
		a = strings.TrimSpace(a)
		if len(a) > 0 {
			sourceRanges := strings.Split(a, ",")
			for _, r := range sourceRanges {
				cidrs = append(cidrs, operatorv1.CIDR(r))
			}
			return cidrs
		}
	}

	return nil
}

// checkPodsScheduledForDeployment checks whether the given deployment has a
// valid label selector and whether all of the deployment's pods are reporting
// PodsScheduled=True.  This function returns an error value indicating the
// result of that check.
func checkPodsScheduledForDeployment(deployment *appsv1.Deployment, pods []corev1.Pod) error {
	if deployment == nil {
		return errors.New("System error detected: deployment was nil.  Please report this issue to Red Hat: https://issues.redhat.com/secure/CreateIssueDetails!init.jspa?pid=12332330&issuetype=1&components=12367900&priority=10300&customfield_12316142=26752")
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil || selector.Empty() {
		return errors.New("Deployment has an invalid label selector.")
	}
	unscheduled := make(map[*corev1.Pod]corev1.PodCondition)
	for i, pod := range pods {
		if !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		for j, cond := range pod.Status.Conditions {
			if cond.Type != corev1.PodScheduled {
				continue
			}
			if cond.Status == corev1.ConditionTrue {
				continue
			}
			unscheduled[&pods[i]] = pod.Status.Conditions[j]
		}
	}
	if len(unscheduled) != 0 {
		var haveUnschedulable bool
		message := "Some pods are not scheduled:"
		// Sort keys so that the result is deterministic.
		keys := make([]*corev1.Pod, 0, len(unscheduled))
		for pod := range unscheduled {
			keys = append(keys, pod)
		}
		sort.Slice(keys, func(i, j int) bool {
			return oputil.ObjectLess(&keys[i].ObjectMeta, &keys[j].ObjectMeta)
		})
		for _, pod := range keys {
			cond := unscheduled[pod]
			if cond.Reason == corev1.PodReasonUnschedulable {
				haveUnschedulable = true
				message = fmt.Sprintf("%s Pod %q cannot be scheduled: %s", message, pod.Name, cond.Message)
			} else {
				message = fmt.Sprintf("%s Pod %q is not yet scheduled: %s: %s", message, pod.Name, cond.Reason, cond.Message)
			}
		}
		if haveUnschedulable {
			message = message + " Make sure you have sufficient worker nodes."
		}
		return errors.New(message)
	}
	return nil
}

// overriddenResourceNames returns the resource names that spec.resources sets
// for either ingress container.
func overriddenResourceNames(resources operatorv1.IngressControllerResources) map[corev1.ResourceName]struct{} {
	names := map[corev1.ResourceName]struct{}{}
	for _, overrides := range [][]operatorv1.IngressControllerContainerResource{resources.Router, resources.HAProxy} {
		for _, override := range overrides {
			names[corev1.ResourceName(override.Name)] = struct{}{}
		}
	}
	return names
}

// recordResourceSchedulingProblemEvent records the warning event for a
// spec.resources scheduling problem when the message first appears or changes,
// so a persistent problem does not emit an event on every status sync. It is
// independent of the status comparison in syncIngressControllerStatus because
// a shortage within maxUnavailable changes no condition and the status update
// can be skipped while the problem persists.
func (r *reconciler) recordResourceSchedulingProblemEvent(ic *operatorv1.IngressController, message string) {
	if r.lastResourceSchedulingProblem == nil {
		r.lastResourceSchedulingProblem = map[string]string{}
	}
	if message == "" {
		delete(r.lastResourceSchedulingProblem, ic.Name)
		return
	}
	if prev, ok := r.lastResourceSchedulingProblem[ic.Name]; ok && prev == message {
		return
	}
	r.lastResourceSchedulingProblem[ic.Name] = message
	r.recorder.Eventf(ic, "Warning", "ResourceConfigurationUnschedulable", "Router pod cannot be scheduled with the resources configured in spec.resources: %s. Reduce the requests or limits in spec.resources or add capacity to the cluster.", message)
}

// resourceUnschedulablePodMessage returns a description of the first of the
// deployment's current pods that is unschedulable because the cluster cannot
// satisfy an overridden resource, or the empty string if there is none.
// This lets the operator point the cluster administrator at spec.resources when
// a configured resource override is the likely cause of a degraded ingress
// controller; the platform does not validate those values against the cluster's
// capacity.
func resourceUnschedulablePodMessage(deployment *appsv1.Deployment, pods []corev1.Pod, overriddenResources map[corev1.ResourceName]struct{}) string {
	if deployment == nil {
		return ""
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil || selector.Empty() {
		return ""
	}
	// Pods from a previous ReplicaSet linger briefly after a change and still
	// carry the old resource values, so only consider the current revision.
	currentHash := deployment.Spec.Template.Labels[controller.ControllerDeploymentHashLabel]
	for _, pod := range pods {
		if !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		if currentHash != "" && pod.Labels[controller.ControllerDeploymentHashLabel] != currentHash {
			continue
		}
		cond := findPodCondition(&pod, corev1.PodScheduled)
		if cond == nil || cond.Status == corev1.ConditionTrue || cond.Reason != corev1.PodReasonUnschedulable || !mentionsOverriddenResource(cond.Message, overriddenResources) {
			continue
		}
		return fmt.Sprintf("pod %q is pending because the cluster does not have the resources requested for it: %s", pod.Name, cond.Message)
	}
	return ""
}

// mentionsOverriddenResource reports whether an unschedulable message reports a
// shortage of one of the overridden resources. Scheduler messages list the
// resource names, for example "3 Insufficient cpu".
func mentionsOverriddenResource(message string, overriddenResources map[corev1.ResourceName]struct{}) bool {
	fields := strings.Fields(message)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] != "Insufficient" {
			continue
		}
		name := corev1.ResourceName(strings.Trim(fields[i+1], ".,;:()"))
		if _, ok := overriddenResources[name]; ok {
			return true
		}
	}
	return false
}

// computeIngressAvailableCondition computes the ingress controller's current Available status state
// by inspecting the following:
// 1) the Available condition of Deployment,
// 2) the DNSReady condition of the IngressController, and
// 3) the LoadBalancerReady condition of the IngressController.
// The ingresscontroller is judged Available only if all 3 conditions are true
//
// The DeploymentAvailable condition is granted a short grace period before it
// can mark the ingresscontroller as unavailable, but only if at least one
// replica is currently available (availableReplicas > 0). This tolerates the
// case where deployment briefly reports Available=False while dropping below
// the configured minimum availability threshold (e.g. during a node reboot or
// pod eviction) but other replicas are still serving traffic. If zero
// replicas are available, the ingresscontroller is a genuine outage and is
// reported unavailable immediately, without any grace period.
func computeIngressAvailableCondition(conditions []operatorv1.OperatorCondition, availableReplicas int32) (operatorv1.OperatorCondition, error) {
	deploymentAvailableGracePeriod := time.Second * 60
	if availableReplicas == 0 {
		deploymentAvailableGracePeriod = 0
	}
	expected := []expectedCondition{
		{
			condition:   IngressControllerDeploymentAvailableConditionType,
			status:      operatorv1.ConditionTrue,
			gracePeriod: deploymentAvailableGracePeriod,
		},
		{
			condition: operatorv1.DNSReadyIngressConditionType,
			status:    operatorv1.ConditionTrue,
			ifConditionsTrue: []string{
				operatorv1.LoadBalancerManagedIngressConditionType,
				operatorv1.LoadBalancerReadyIngressConditionType,
				operatorv1.DNSManagedIngressConditionType,
			},
		},
		{
			condition:        operatorv1.LoadBalancerReadyIngressConditionType,
			status:           operatorv1.ConditionTrue,
			ifConditionsTrue: []string{operatorv1.LoadBalancerManagedIngressConditionType},
		},
	}

	// Cover the rare case of no conditions
	if len(conditions) == 0 {
		return operatorv1.OperatorCondition{Type: operatorv1.OperatorStatusTypeAvailable, Status: operatorv1.ConditionFalse}, nil
	}
	graceConditions, unavailableConditions, requeueAfter := checkConditions(expected, conditions)
	if len(unavailableConditions) != 0 {
		unavailable := formatConditions(unavailableConditions)
		condition := operatorv1.OperatorCondition{
			Type:    operatorv1.IngressControllerAvailableConditionType,
			Status:  operatorv1.ConditionFalse,
			Reason:  "IngressControllerUnavailable",
			Message: "One or more status conditions indicate unavailable: " + unavailable,
		}
		return condition, retryableerror.New(errors.New("IngressController is unavailable: "+unavailable), time.Minute)
	}
	condition := operatorv1.OperatorCondition{
		Type:   operatorv1.IngressControllerAvailableConditionType,
		Status: operatorv1.ConditionTrue,
	}
	var err error
	if len(graceConditions) != 0 {
		var grace string
		for _, cond := range graceConditions {
			grace = grace + fmt.Sprintf(", %s=%s", cond.Type, cond.Status)
		}
		grace = grace[2:]
		err = retryableerror.New(errors.New("IngressController may become unavailable soon: "+grace), requeueAfter)
	}
	return condition, err
}

// checkConditions compares expected operator conditions to existing operator
// conditions and returns a list of graceConditions, degradedconditions, and a
// requeueing wait time.
func checkConditions(expectedConds []expectedCondition, conditions []operatorv1.OperatorCondition) ([]*operatorv1.OperatorCondition, []*operatorv1.OperatorCondition, time.Duration) {
	var graceConditions, degradedConditions []*operatorv1.OperatorCondition
	var requeueAfter time.Duration
	conditionsMap := make(map[string]*operatorv1.OperatorCondition)

	for i := range conditions {
		conditionsMap[conditions[i].Type] = &conditions[i]
	}
	now := clock.Now()
	for _, expected := range expectedConds {
		condition, haveCondition := conditionsMap[expected.condition]
		if !haveCondition {
			continue
		}
		if condition.Status == expected.status || slices.Contains(expected.ignoreReasons, condition.Reason) {
			continue
		}
		failedPredicates := false
		for _, ifCond := range expected.ifConditionsTrue {
			predicate, havePredicate := conditionsMap[ifCond]
			if !havePredicate || predicate.Status != operatorv1.ConditionTrue {
				failedPredicates = true
				break
			}
		}
		if failedPredicates {
			continue
		}
		if expected.gracePeriod != 0 {
			t1 := now.Add(-expected.gracePeriod)
			t2 := condition.LastTransitionTime
			if t2.After(t1) {
				d := t2.Sub(t1)
				if len(graceConditions) == 0 || d < requeueAfter {
					// Recompute status conditions again
					// after the grace period has elapsed.
					requeueAfter = d
				}
				graceConditions = append(graceConditions, condition)
				continue
			}
		}
		degradedConditions = append(degradedConditions, condition)
	}
	return graceConditions, degradedConditions, requeueAfter
}

// computeDeploymentAvailableCondition computes the ingresscontroller's
// "DeploymentAvailable" status condition by examining the status conditions of
// the deployment.  The "DeploymentAvailable" condition is true if the
// deployment's "Available" condition is true.
//
// Note: Due to a defect in the deployment controller, the deployment reports
// Available=True before minimum availability requirements are met (see
// <https://bugzilla.redhat.com/show_bug.cgi?id=1830271#c5>).
func computeDeploymentAvailableCondition(deployment *appsv1.Deployment) operatorv1.OperatorCondition {
	for _, cond := range deployment.Status.Conditions {
		if cond.Type == appsv1.DeploymentAvailable {
			switch cond.Status {
			case corev1.ConditionFalse:
				return operatorv1.OperatorCondition{
					Type:    IngressControllerDeploymentAvailableConditionType,
					Status:  operatorv1.ConditionFalse,
					Reason:  "DeploymentUnavailable",
					Message: fmt.Sprintf("The deployment has Available status condition set to False (reason: %s) with message: %s", cond.Reason, cond.Message),
				}
			case corev1.ConditionTrue:
				return operatorv1.OperatorCondition{
					Type:    IngressControllerDeploymentAvailableConditionType,
					Status:  operatorv1.ConditionTrue,
					Reason:  "DeploymentAvailable",
					Message: "The deployment has Available status condition set to True",
				}
			}
			break
		}
	}
	return operatorv1.OperatorCondition{
		Type:    IngressControllerDeploymentAvailableConditionType,
		Status:  operatorv1.ConditionUnknown,
		Reason:  "DeploymentAvailabilityUnknown",
		Message: "The deployment has no Available status condition set",
	}
}

// computeDeploymentReplicasMinAvailableCondition computes the
// ingresscontroller's "DeploymentReplicasMinAvailable" status condition by
// examining the number of available replicas reported in the deployment's
// status and the maximum unavailable as configured in the deployment's rolling
// update parameters.  The "DeploymentReplicasMinAvailable" condition is true if
// the number of available replicas is equal to or greater than the number of
// desired replicas less the number minimum available.
func computeDeploymentReplicasMinAvailableCondition(deployment *appsv1.Deployment, pods []corev1.Pod) operatorv1.OperatorCondition {
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}

	pointerTo := func(val intstr.IntOrString) *intstr.IntOrString { return &val }
	maxUnavailableIntStr := pointerTo(intstr.FromString("25%"))
	maxSurgeIntStr := pointerTo(intstr.FromString("25%"))
	if deployment.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType && deployment.Spec.Strategy.RollingUpdate != nil {
		if deployment.Spec.Strategy.RollingUpdate.MaxUnavailable != nil {
			maxUnavailableIntStr = deployment.Spec.Strategy.RollingUpdate.MaxUnavailable
		}
		if deployment.Spec.Strategy.RollingUpdate.MaxSurge != nil {
			maxSurgeIntStr = deployment.Spec.Strategy.RollingUpdate.MaxSurge
		}
	}
	maxSurge, err := intstr.GetValueFromIntOrPercent(maxSurgeIntStr, int(replicas), true)
	if err != nil {
		return operatorv1.OperatorCondition{
			Type:    IngressControllerDeploymentReplicasMinAvailableConditionType,
			Status:  operatorv1.ConditionUnknown,
			Reason:  "InvalidMaxSurgeValue",
			Message: fmt.Sprintf("invalid value for max surge: %v", err),
		}
	}
	maxUnavailable, err := intstr.GetValueFromIntOrPercent(maxUnavailableIntStr, int(replicas), false)
	if err != nil {
		return operatorv1.OperatorCondition{
			Type:    IngressControllerDeploymentReplicasMinAvailableConditionType,
			Status:  operatorv1.ConditionUnknown,
			Reason:  "InvalidMaxUnavailableValue",
			Message: fmt.Sprintf("invalid value for max unavailable: %v", err),
		}
	}
	if maxSurge == 0 && maxUnavailable == 0 {
		maxUnavailable = 1
	}
	if int(deployment.Status.AvailableReplicas) < int(replicas)-maxUnavailable {
		message := fmt.Sprintf("%d/%d of replicas are available, max unavailable is %d", deployment.Status.AvailableReplicas, replicas, maxUnavailable)
		if err := checkPodsScheduledForDeployment(deployment, pods); err != nil {
			message = fmt.Sprintf("%s: %s", message, err.Error())
		}
		return operatorv1.OperatorCondition{
			Type:    IngressControllerDeploymentReplicasMinAvailableConditionType,
			Status:  operatorv1.ConditionFalse,
			Reason:  "DeploymentMinimumReplicasNotMet",
			Message: message,
		}
	}

	return operatorv1.OperatorCondition{
		Type:    IngressControllerDeploymentReplicasMinAvailableConditionType,
		Status:  operatorv1.ConditionTrue,
		Reason:  "DeploymentMinimumReplicasMet",
		Message: "Minimum replicas requirement is met",
	}
}

// computeDeploymentReplicasAllAvailableCondition computes the
// ingresscontroller's "DeploymentReplicasAllAvailable" status condition by
// examining the number of available replicas reported in the deployment's
// status.  The "DeploymentReplicasAllAvailable" condition is true if the number
// of available replicas is equal to or greater than the number of desired
// replicas.
func computeDeploymentReplicasAllAvailableCondition(deployment *appsv1.Deployment) operatorv1.OperatorCondition {
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}

	if deployment.Status.AvailableReplicas < replicas {
		return operatorv1.OperatorCondition{
			Type:    IngressControllerDeploymentReplicasAllAvailableConditionType,
			Status:  operatorv1.ConditionFalse,
			Reason:  "DeploymentReplicasNotAvailable",
			Message: fmt.Sprintf("%d/%d of replicas are available", deployment.Status.AvailableReplicas, replicas),
		}
	}

	return operatorv1.OperatorCondition{
		Type:    IngressControllerDeploymentReplicasAllAvailableConditionType,
		Status:  operatorv1.ConditionTrue,
		Reason:  "DeploymentReplicasAvailable",
		Message: "All replicas are available",
	}
}

// computeDeploymentRollingOutCondition computes the ingress controller's
// "DeploymentRollingOut" status condition by examining the number of updated
// replicas reported in the deployment's status. The "DeploymentRollingOut"
// condition is true if the number of updated replicas is not equal to the number
// of expected or available replicas.
// See Reference: https://github.com/kubernetes/kubectl/blob/master/pkg/polymorphichelpers/rollout_status.go
func computeDeploymentRollingOutCondition(deployment *appsv1.Deployment) operatorv1.OperatorCondition {
	// If updated replicas is less than desired replicas, then we are waiting for updated replicas to be created.
	if deployment.Spec.Replicas != nil && deployment.Status.UpdatedReplicas < *deployment.Spec.Replicas {
		reason := computeDeploymentRollingOutReason(deployment)
		return operatorv1.OperatorCondition{
			Type:   IngressControllerDeploymentRollingOutConditionType,
			Status: operatorv1.ConditionTrue,
			Reason: reason,
			Message: fmt.Sprintf(
				"Waiting for router deployment rollout to finish: %d out of %d new replica(s) have been updated...\n",
				deployment.Status.UpdatedReplicas, *deployment.Spec.Replicas),
		}
	}
	// If have replicas greater than updated replicas, then we are waiting for old replicas to terminate.
	if deployment.Status.Replicas > deployment.Status.UpdatedReplicas {
		reason := computeDeploymentRollingOutReason(deployment)
		return operatorv1.OperatorCondition{
			Type:   IngressControllerDeploymentRollingOutConditionType,
			Status: operatorv1.ConditionTrue,
			Reason: reason,
			Message: fmt.Sprintf(
				"Waiting for router deployment rollout to finish: %d old replica(s) are pending termination...\n",
				deployment.Status.Replicas-deployment.Status.UpdatedReplicas),
		}
	}
	// If available replicas less than updated replicas, then we are waiting for updated replicas to become available.
	if deployment.Status.AvailableReplicas < deployment.Status.UpdatedReplicas {
		reason := computeDeploymentRollingOutReason(deployment)
		return operatorv1.OperatorCondition{
			Type:   IngressControllerDeploymentRollingOutConditionType,
			Status: operatorv1.ConditionTrue,
			Reason: reason,
			Message: fmt.Sprintf(
				"Waiting for router deployment rollout to finish: %d of %d updated replica(s) are available...\n",
				deployment.Status.AvailableReplicas, deployment.Status.UpdatedReplicas),
		}
	}

	return operatorv1.OperatorCondition{
		Type:    IngressControllerDeploymentRollingOutConditionType,
		Status:  operatorv1.ConditionFalse,
		Reason:  ReasonNotRollingOut,
		Message: "Deployment is not actively rolling out",
	}
}

// computeDeploymentRollingOutReason computes the Reason for the DeploymentRollingOut
// condition by checking the deployment's "NewReplicaSetAvailable" condition, pod
// replica counts, and generation metadata to distinguish between an ingress
// controller configuration rollout and an infrastructure-driven change (e.g.
// node reboot, scale up/down).
func computeDeploymentRollingOutReason(deployment *appsv1.Deployment) string {
	// Check if the deployment has the "NewReplicaSetAvailable" condition.
	// This indicates that Kubernetes has successfully completed a rollout.
	hasNewReplicaSetAvailable := false
	for _, cond := range deployment.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing &&
			cond.Status == corev1.ConditionTrue &&
			cond.Reason == deploymentNewRSAvailableReason {
			hasNewReplicaSetAvailable = true
			break
		}
	}

	var (
		wantReplicas      = int32(1)
		haveReplicas      = deployment.Status.Replicas
		updatedReplicas   = deployment.Status.UpdatedReplicas
		availableReplicas = deployment.Status.AvailableReplicas
	)

	if deployment.Spec.Replicas != nil {
		wantReplicas = *deployment.Spec.Replicas
	}

	currentGen := deployment.Generation
	observedGen := deployment.Status.ObservedGeneration
	if hasNewReplicaSetAvailable && currentGen == observedGen && updatedReplicas == wantReplicas {
		if haveReplicas != wantReplicas {
			return ReasonReplicasStabilizing
		}
	}

	// If rollout was previously completed and now only availability is lagging,
	// treat it as infrastructure-driven pod startup.
	if hasNewReplicaSetAvailable &&
		currentGen == observedGen &&
		updatedReplicas == wantReplicas &&
		haveReplicas == wantReplicas &&
		availableReplicas < wantReplicas {
		return ReasonPodsStarting
	}
	return ReasonDeploymentRollingOut
}

// shouldWaitForNodes reports whether an external-control-plane cluster is
// still waiting for its first ready node that can run the router deployment.
// The Available condition reason is used to remember that this is initial
// startup, so a later loss of all nodes is still reported as an outage.
func shouldWaitForNodes(ic *operatorv1.IngressController, deployment *appsv1.Deployment, controlPlaneTopology configv1.TopologyMode, nodes *corev1.NodeList) bool {
	if controlPlaneTopology != configv1.ExternalTopologyMode {
		return false
	}
	// Preserve the startup exception when the Node list is temporarily
	// unavailable. A previously recorded AwaitingNodes state is the only case
	// where an unknown Node state should continue suppressing startup checks.
	if nodes == nil {
		return ingressControllerWasWaitingForNodes(ic)
	}
	if hasReadyNodeForDeployment(deployment, nodes.Items) {
		return false
	}

	availableCondition, found := findOperatorCondition(ic.Status.Conditions, operatorv1.IngressControllerAvailableConditionType)
	if !found {
		return true
	}

	return availableCondition.Status == operatorv1.ConditionFalse && availableCondition.Reason == ReasonAwaitingNodes
}

// ingressControllerWasWaitingForNodes reports whether the previous status
// recorded the initial external-control-plane node wait.
func ingressControllerWasWaitingForNodes(ic *operatorv1.IngressController) bool {
	availableCondition, found := findOperatorCondition(ic.Status.Conditions, operatorv1.IngressControllerAvailableConditionType)
	return found && availableCondition.Status == operatorv1.ConditionFalse && availableCondition.Reason == ReasonAwaitingNodes
}

// resetIngressStartupConditionTransitionTimes starts fresh grace periods for
// conditions that were intentionally ignored while waiting for the first
// eligible node in an external-control-plane cluster.
func resetIngressStartupConditionTransitionTimes(conditions []operatorv1.OperatorCondition) {
	now := metav1.NewTime(clock.Now())
	for i := range conditions {
		if conditions[i].Status == operatorv1.ConditionTrue {
			continue
		}
		switch conditions[i].Type {
		case IngressControllerDeploymentAvailableConditionType,
			IngressControllerDeploymentReplicasMinAvailableConditionType,
			IngressControllerDeploymentReplicasAllAvailableConditionType,
			IngressControllerCanaryCheckSuccessConditionType:
			conditions[i].LastTransitionTime = now
		}
	}
}

// hasReadyNodeForDeployment reports whether at least one Ready node matches
// the router deployment's scheduling constraints.
func hasReadyNodeForDeployment(deployment *appsv1.Deployment, nodes []corev1.Node) bool {
	if deployment == nil {
		return false
	}

	nodeSelector := labels.SelectorFromSet(deployment.Spec.Template.Spec.NodeSelector)
	for i := range nodes {
		node := &nodes[i]
		if node.Spec.Unschedulable || !nodeSelector.Matches(labels.Set(node.Labels)) || !nodeMatchesRequiredAffinity(deployment, node) || !nodeTaintsTolerated(deployment, node) {
			continue
		}
		if nodeReadyStatus(node) == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// nodeTaintsTolerated reports whether the router pod tolerates all blocking
// taints on the node.
func nodeTaintsTolerated(deployment *appsv1.Deployment, node *corev1.Node) bool {
	for i := range node.Spec.Taints {
		taint := &node.Spec.Taints[i]
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}

		tolerated := false
		for j := range deployment.Spec.Template.Spec.Tolerations {
			if deployment.Spec.Template.Spec.Tolerations[j].ToleratesTaint(klog.Background(), taint, true) {
				tolerated = true
				break
			}
		}
		if !tolerated {
			return false
		}
	}
	return true
}

// nodeMatchesRequiredAffinity reports whether a node satisfies the router
// deployment's required node-affinity expressions.
func nodeMatchesRequiredAffinity(deployment *appsv1.Deployment, node *corev1.Node) bool {
	affinity := deployment.Spec.Template.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}

	selector := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	for _, term := range selector.NodeSelectorTerms {
		if len(term.MatchFields) != 0 || len(term.MatchExpressions) == 0 {
			// Empty terms match no nodes. The router does not use field
			// requirements; fail closed for unsupported requirements too.
			continue
		}

		matches := true
		for _, expression := range term.MatchExpressions {
			// NodeSelectorOperator and selection.Operator use different wire
			// values (for example, "NotIn" and "notin"). A type conversion
			// does not translate between them.
			var op selection.Operator
			switch expression.Operator {
			case corev1.NodeSelectorOpIn:
				op = selection.In
			case corev1.NodeSelectorOpNotIn:
				op = selection.NotIn
			case corev1.NodeSelectorOpExists:
				op = selection.Exists
			case corev1.NodeSelectorOpDoesNotExist:
				op = selection.DoesNotExist
			case corev1.NodeSelectorOpGt:
				op = selection.GreaterThan
			case corev1.NodeSelectorOpLt:
				op = selection.LessThan
			}
			requirement, err := labels.NewRequirement(expression.Key, op, expression.Values)
			if err != nil || !requirement.Matches(labels.Set(node.Labels)) {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

// nodeReadyStatus returns the current Ready condition status for a node.
func nodeReadyStatus(node *corev1.Node) corev1.ConditionStatus {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status
		}
	}
	return corev1.ConditionUnknown
}

// computeIngressDegradedCondition computes the ingresscontroller's "Degraded"
// status condition, which aggregates other status conditions that can indicate
// a degraded state.  In addition, computeIngressDegradedCondition returns a
// duration value that indicates, if it is non-zero, that the operator should
// reconcile the ingresscontroller again after that period to update its status
// conditions.
func computeIngressDegradedCondition(conditions []operatorv1.OperatorCondition, icName string, minReadySeconds int32, waitingForNodes bool) (operatorv1.OperatorCondition, error) {
	deploymentAvailableGracePeriod := time.Duration(minReadySeconds)*time.Second + deploymentAvailableGraceBuffer
	expectedConditions := []expectedCondition{
		{
			condition: IngressControllerAdmittedConditionType,
			status:    operatorv1.ConditionTrue,
		},
	}
	if !waitingForNodes {
		expectedConditions = append(expectedConditions, expectedCondition{
			condition:   IngressControllerDeploymentAvailableConditionType,
			status:      operatorv1.ConditionTrue,
			gracePeriod: deploymentAvailableGracePeriod,
		}, expectedCondition{
			condition:   IngressControllerDeploymentReplicasMinAvailableConditionType,
			status:      operatorv1.ConditionTrue,
			gracePeriod: time.Second * 60,
		}, expectedCondition{
			condition:   IngressControllerDeploymentReplicasAllAvailableConditionType,
			status:      operatorv1.ConditionTrue,
			gracePeriod: time.Minute * 60,
		})
	}

	// During initial HCP startup, the router deployment and the default
	// ingress canary cannot become ready until a guest node exists. Keep those
	// startup-dependent conditions out of Degraded evaluation, while
	// continuing to evaluate load balancer and DNS failures.
	expectedConditions = append(expectedConditions, expectedCondition{
		condition:        operatorv1.LoadBalancerReadyIngressConditionType,
		status:           operatorv1.ConditionTrue,
		ifConditionsTrue: []string{operatorv1.LoadBalancerManagedIngressConditionType},
		gracePeriod:      time.Second * 90,
	}, expectedCondition{
		condition: operatorv1.DNSReadyIngressConditionType,
		status:    operatorv1.ConditionTrue,
		ifConditionsTrue: []string{
			operatorv1.LoadBalancerManagedIngressConditionType,
			operatorv1.LoadBalancerReadyIngressConditionType,
			operatorv1.DNSManagedIngressConditionType,
		},
		gracePeriod: time.Second * 30,
	})

	// Only check the default ingress controller for the canary
	// success status condition.
	if icName == manifests.DefaultIngressControllerName && !waitingForNodes {
		canaryCond := expectedCondition{
			condition:   IngressControllerCanaryCheckSuccessConditionType,
			status:      operatorv1.ConditionTrue,
			gracePeriod: time.Second * 60,
		}

		expectedConditions = append(expectedConditions, canaryCond)
	}

	// Cover the rare case of no conditions
	if len(conditions) == 0 {
		return operatorv1.OperatorCondition{Type: operatorv1.OperatorStatusTypeDegraded, Status: operatorv1.ConditionFalse}, nil
	}
	graceConditions, degradedConditions, requeueAfter := checkConditions(expectedConditions, conditions)
	if len(degradedConditions) != 0 {
		// Keep checking conditions every minute while degraded.
		retryAfter := time.Minute

		degraded := formatConditions(degradedConditions)
		condition := operatorv1.OperatorCondition{
			Type:    operatorv1.OperatorStatusTypeDegraded,
			Status:  operatorv1.ConditionTrue,
			Reason:  "DegradedConditions",
			Message: "One or more other status conditions indicate a degraded state: " + degraded,
		}

		return condition, retryableerror.New(errors.New("IngressController is degraded: "+degraded), retryAfter)
	}
	condition := operatorv1.OperatorCondition{
		Type:   operatorv1.OperatorStatusTypeDegraded,
		Status: operatorv1.ConditionFalse,
	}
	var err error
	if len(graceConditions) != 0 {
		var grace string
		for _, cond := range graceConditions {
			grace = grace + fmt.Sprintf(", %s=%s", cond.Type, cond.Status)
		}
		grace = grace[2:]

		err = retryableerror.New(errors.New("IngressController may become degraded soon: "+grace), requeueAfter)
	}
	return condition, err
}

// computeIngressUpgradeableCondition computes the IngressController's "Upgradeable" status condition.
func computeIngressUpgradeableCondition(ic *operatorv1.IngressController, config Config, deploymentRef metav1.OwnerReference, service *corev1.Service, platform *configv1.PlatformStatus, secret *corev1.Secret) operatorv1.OperatorCondition {
	var errs []error

	errs = append(errs, checkDefaultCertificate(secret, "*."+ic.Status.Domain))

	errs = append(errs, checkDeprecatedHAProxyVersion(ic, config.DeprecatedHAProxyVersion))

	if service != nil {
		errs = append(errs, loadBalancerServiceIsUpgradeable(ic, deploymentRef, service, platform))
	}

	if err := kerrors.NewAggregate(errs); err != nil {
		return operatorv1.OperatorCondition{
			Type:    operatorv1.OperatorStatusTypeUpgradeable,
			Status:  operatorv1.ConditionFalse,
			Reason:  "OperandsNotUpgradeable",
			Message: fmt.Sprintf("One or more managed resources are not upgradeable: %s", err),
		}
	}

	return operatorv1.OperatorCondition{
		Type:    operatorv1.OperatorStatusTypeUpgradeable,
		Status:  operatorv1.ConditionTrue,
		Reason:  "Upgradeable",
		Message: "IngressController is upgradeable.",
	}
}

// computeIngressEvaluationConditionsDetectedCondition computes the IngressController's "EvaluationConditionsDetected" status condition.
func computeIngressEvaluationConditionsDetectedCondition(ic *operatorv1.IngressController, service *corev1.Service) operatorv1.OperatorCondition {
	var errs []error

	if service != nil {
		errs = append(errs, loadBalancerServiceEvaluationConditionsDetected(ic, service))
	}

	if err := kerrors.NewAggregate(errs); err != nil {
		return operatorv1.OperatorCondition{
			Type:    IngressControllerEvaluationConditionsDetectedConditionType,
			Status:  operatorv1.ConditionTrue,
			Reason:  "OperandsEvaluationConditionsDetected",
			Message: fmt.Sprintf("One or more managed resources have evaluation conditions: %s", err),
		}
	}

	return operatorv1.OperatorCondition{
		Type:    IngressControllerEvaluationConditionsDetectedConditionType,
		Status:  operatorv1.ConditionFalse,
		Reason:  "NoEvaluationCondition",
		Message: "No evaluation condition is detected.",
	}
}

// checkDefaultCertificate returns an error value indicating whether the default
// certificate is safe for upgrades.  In particular, if the current default
// certificate specifies a Subject Alternative Name (SAN) for the ingress
// domain, then it is safe to upgrade, and the return value is nil.  Otherwise,
// if the certificate has a legacy Common Name (CN) and no SAN, then the return
// value is an error indicating that the certificate must be replaced by one
// with a SAN before upgrading is allowed.  This check is necessary because
// OpenShift 4.10 and newer are built using Go 1.17, which rejects certificates
// without SANs.  Note that this function only checks the validity of the
// certificate insofar as it affects upgrades.
func checkDefaultCertificate(secret *corev1.Secret, domain string) error {
	var certData []byte
	if v, ok := secret.Data["tls.crt"]; !ok {
		return nil
	} else {
		certData = v
	}

	for len(certData) > 0 {
		block, data := pem.Decode(certData)
		if block == nil {
			break
		}
		certData = data
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		foundSAN := false
		for i := range cert.DNSNames {
			if cert.DNSNames[i] == domain {
				foundSAN = true
			}
		}
		if cert.Subject.CommonName == domain && !foundSAN {
			return fmt.Errorf("certificate in secret %s/%s has legacy Common Name (CN) but has no Subject Alternative Name (SAN) for domain: %s", secret.Namespace, secret.Name, domain)
		}
	}

	return nil
}

// checkDeprecatedHAProxyVersion returns an error if the provided IngressController
// resource references a HAProxy version unsupported in the next release.
func checkDeprecatedHAProxyVersion(ic *operatorv1.IngressController, deprecatedHAProxyVersion []string) error {
	if version := string(ic.Status.EffectiveHAProxyVersion); slices.Contains(deprecatedHAProxyVersion, version) {
		return fmt.Errorf("haproxy %q is being removed in the next release; update or unset spec.haproxyVersion before upgrading", version)
	}
	return nil
}

func formatConditions(conditions []*operatorv1.OperatorCondition) string {
	var formatted string
	if len(conditions) == 0 {
		return ""
	}
	for _, cond := range conditions {
		formatted = formatted + fmt.Sprintf(", %s=%s (%s: %s)", cond.Type, cond.Status, cond.Reason, cond.Message)
	}
	formatted = formatted[2:]
	return formatted
}

// computeIngressProgressingCondition computes the IngressController's current Progressing status state
// by inspecting the following:
// 1) the Deployment Replicas Updated condition of the IngressController
// 2) the LoadBalancer Progressing condition of the IngressController
// The IngressController is judged NOT Progressing only if all 2 conditions are true; otherwise
// it is considered to be Progressing.
func computeIngressProgressingCondition(conditions []operatorv1.OperatorCondition) operatorv1.OperatorCondition {
	expected := []expectedCondition{
		{
			condition:        IngressControllerLoadBalancerProgressingConditionType,
			status:           operatorv1.ConditionFalse,
			ifConditionsTrue: []string{operatorv1.LoadBalancerManagedIngressConditionType},
		},
		{
			condition: IngressControllerDeploymentRollingOutConditionType,
			status:    operatorv1.ConditionFalse,
			// Ignore infrastructure-driven deployment rollouts when computing
			// the IngressController's Progressing condition.
			ignoreReasons: []string{
				ReasonReplicasStabilizing, // Node reboots, pod evictions
				ReasonPodsStarting,        // Pods restarting after infrastructure events
			},
		},
	}

	// Check for the rare case of no conditions
	if len(conditions) != 0 {
		_, progressingConditions, _ := checkConditions(expected, conditions)
		if len(progressingConditions) != 0 {
			progressing := formatConditions(progressingConditions)
			return operatorv1.OperatorCondition{
				Type:    operatorv1.OperatorStatusTypeProgressing,
				Status:  operatorv1.ConditionTrue,
				Reason:  "IngressControllerProgressing",
				Message: "One or more status conditions indicate progressing: " + progressing,
			}
		}
	}
	return operatorv1.OperatorCondition{
		Type:   operatorv1.OperatorStatusTypeProgressing,
		Status: operatorv1.ConditionFalse,
	}
}

// IngressStatusesEqual compares two IngressControllerStatus values.  Returns true
// if the provided values should be considered equal for the purpose of determining
// whether an update is necessary, false otherwise.
func IngressStatusesEqual(a, b operatorv1.IngressControllerStatus) bool {
	if a.ObservedGeneration != b.ObservedGeneration {
		return false
	}
	if !conditionsEqual(a.Conditions, b.Conditions) || a.AvailableReplicas != b.AvailableReplicas ||
		a.Selector != b.Selector {
		return false
	}
	if !reflect.DeepEqual(a.TLSProfile, b.TLSProfile) {
		return false
	}
	if getEndpointPublishingStrategyType(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyType(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyLBScope(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyLBScope(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyDNSManagementPolicy(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyDNSManagementPolicy(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyAWSELBType(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyAWSELBType(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyAWSCLBConnectionIdleTimeout(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyAWSCLBConnectionIdleTimeout(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyGCPClientAccess(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyGCPClientAccess(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyIBMProtocol(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyIBMProtocol(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyHostNetworkProtocol(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyHostNetworkProtocol(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyPrivateProtocol(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyPrivateProtocol(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyNodePortProtocol(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyNodePortProtocol(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyHostNetworkHTTPPort(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyHostNetworkHTTPPort(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyHostNetworkHTTPSPort(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyHostNetworkHTTPSPort(b.EndpointPublishingStrategy) {
		return false
	}
	if getEndpointPublishingStrategyHostNetworkStatsPort(a.EndpointPublishingStrategy) != getEndpointPublishingStrategyHostNetworkStatsPort(b.EndpointPublishingStrategy) {
		return false
	}
	if !reflect.DeepEqual(getAllowedSourceRanges(a.EndpointPublishingStrategy), getAllowedSourceRanges(b.EndpointPublishingStrategy)) {
		return false
	}
	if !awsSubnetsEqual(getAWSNLBSubnets(a.EndpointPublishingStrategy), getAWSNLBSubnets(b.EndpointPublishingStrategy)) {
		return false
	}
	if !awsEIPAllocationsEqual(getAWSNLBEIPAllocations(a.EndpointPublishingStrategy), getAWSNLBEIPAllocations(b.EndpointPublishingStrategy)) {
		return false
	}
	if !awsSecurityGroupsEqual(getAWSNLBSecurityGroups(a.EndpointPublishingStrategy), getAWSNLBSecurityGroups(b.EndpointPublishingStrategy)) {
		return false
	}
	if !awsSubnetsEqual(getAWSCLBSubnets(a.EndpointPublishingStrategy), getAWSCLBSubnets(b.EndpointPublishingStrategy)) {
		return false
	}
	if getOpenStackFloatingIPInEPS(a.EndpointPublishingStrategy) != getOpenStackFloatingIPInEPS(b.EndpointPublishingStrategy) {
		return false
	}
	if a.EffectiveHAProxyVersion != b.EffectiveHAProxyVersion {
		return false
	}
	if getAWSNLBProtocol(a.EndpointPublishingStrategy) != getAWSNLBProtocol(b.EndpointPublishingStrategy) {
		return false
	}

	return true
}

func getEndpointPublishingStrategyType(eps *operatorv1.EndpointPublishingStrategy) operatorv1.EndpointPublishingStrategyType {
	if eps != nil {
		return eps.Type
	}

	return ""
}

func getEndpointPublishingStrategyLBScope(eps *operatorv1.EndpointPublishingStrategy) operatorv1.LoadBalancerScope {
	if eps != nil && eps.LoadBalancer != nil {
		return eps.LoadBalancer.Scope
	}

	return ""
}

func getEndpointPublishingStrategyDNSManagementPolicy(eps *operatorv1.EndpointPublishingStrategy) operatorv1.LoadBalancerDNSManagementPolicy {
	if eps != nil && eps.LoadBalancer != nil {
		return eps.LoadBalancer.DNSManagementPolicy
	}

	return ""
}

func getEndpointPublishingStrategyAWSELBType(eps *operatorv1.EndpointPublishingStrategy) operatorv1.AWSLoadBalancerType {
	if eps != nil && eps.LoadBalancer != nil && eps.LoadBalancer.ProviderParameters != nil && eps.LoadBalancer.ProviderParameters.AWS != nil {
		return eps.LoadBalancer.ProviderParameters.AWS.Type
	}

	return ""
}

func getEndpointPublishingStrategyAWSCLBConnectionIdleTimeout(eps *operatorv1.EndpointPublishingStrategy) metav1.Duration {
	if eps != nil && eps.LoadBalancer != nil && eps.LoadBalancer.ProviderParameters != nil && eps.LoadBalancer.ProviderParameters.AWS != nil && eps.LoadBalancer.ProviderParameters.AWS.ClassicLoadBalancerParameters != nil {
		return eps.LoadBalancer.ProviderParameters.AWS.ClassicLoadBalancerParameters.ConnectionIdleTimeout
	}

	return metav1.Duration{}
}

func getEndpointPublishingStrategyGCPClientAccess(eps *operatorv1.EndpointPublishingStrategy) operatorv1.GCPClientAccess {
	if eps != nil && eps.LoadBalancer != nil && eps.LoadBalancer.ProviderParameters != nil && eps.LoadBalancer.ProviderParameters.GCP != nil {
		return eps.LoadBalancer.ProviderParameters.GCP.ClientAccess
	}

	return ""
}

func getEndpointPublishingStrategyIBMProtocol(eps *operatorv1.EndpointPublishingStrategy) operatorv1.IngressControllerProtocol {
	if eps != nil && eps.LoadBalancer != nil && eps.LoadBalancer.ProviderParameters != nil && eps.LoadBalancer.ProviderParameters.IBM != nil {
		return eps.LoadBalancer.ProviderParameters.IBM.Protocol
	}

	return ""
}

func getEndpointPublishingStrategyHostNetworkProtocol(eps *operatorv1.EndpointPublishingStrategy) operatorv1.IngressControllerProtocol {
	if eps != nil && eps.HostNetwork != nil {
		return eps.HostNetwork.Protocol
	}

	return ""
}

func getEndpointPublishingStrategyPrivateProtocol(eps *operatorv1.EndpointPublishingStrategy) operatorv1.IngressControllerProtocol {
	if eps != nil && eps.Private != nil {
		return eps.Private.Protocol
	}

	return ""
}

func getEndpointPublishingStrategyNodePortProtocol(eps *operatorv1.EndpointPublishingStrategy) operatorv1.IngressControllerProtocol {
	if eps != nil && eps.NodePort != nil {
		return eps.NodePort.Protocol
	}

	return ""
}

func getEndpointPublishingStrategyHostNetworkHTTPPort(eps *operatorv1.EndpointPublishingStrategy) int32 {
	if eps != nil && eps.HostNetwork != nil {
		return eps.HostNetwork.HTTPPort
	}

	return int32(0)
}

func getEndpointPublishingStrategyHostNetworkHTTPSPort(eps *operatorv1.EndpointPublishingStrategy) int32 {
	if eps != nil && eps.HostNetwork != nil {
		return eps.HostNetwork.HTTPSPort
	}

	return int32(0)
}

func getEndpointPublishingStrategyHostNetworkStatsPort(eps *operatorv1.EndpointPublishingStrategy) int32 {
	if eps != nil && eps.HostNetwork != nil {
		return eps.HostNetwork.StatsPort
	}

	return int32(0)
}

func conditionsEqual(a, b []operatorv1.OperatorCondition) bool {
	conditionCmpOpts := []cmp.Option{
		cmpopts.EquateEmpty(),
		cmpopts.SortSlices(func(a, b operatorv1.OperatorCondition) bool { return a.Type < b.Type }),
	}

	return cmp.Equal(a, b, conditionCmpOpts...)
}

// computeLoadBalancerProgressingStatus returns the LoadBalancerProgressing
// conditions for the given ingress controller. These conditions subsequently determine
// the ingress controller's Progressing status.
func computeLoadBalancerProgressingStatus(ic *operatorv1.IngressController, service *corev1.Service, platform *configv1.PlatformStatus) operatorv1.OperatorCondition {
	// Compute the IngressControllerLoadBalancerProgressingConditionType condition for the LoadBalancer
	if ic.Status.EndpointPublishingStrategy.Type == operatorv1.LoadBalancerServiceStrategyType {
		switch {
		case ic.Status.EndpointPublishingStrategy.LoadBalancer == nil:
			return operatorv1.OperatorCondition{
				Type:    IngressControllerLoadBalancerProgressingConditionType,
				Status:  operatorv1.ConditionUnknown,
				Reason:  "StatusIncomplete",
				Message: "status.endpointPublishingStrategy.loadBalancer is not set.",
			}
		case service == nil:
			return operatorv1.OperatorCondition{
				Type:    IngressControllerLoadBalancerProgressingConditionType,
				Status:  operatorv1.ConditionTrue,
				Reason:  "NoService",
				Message: "LoadBalancer Service not created.",
			}
		default:
			if err := loadBalancerServiceIsProgressing(ic, service, platform); err != nil {
				return operatorv1.OperatorCondition{
					Type:    IngressControllerLoadBalancerProgressingConditionType,
					Status:  operatorv1.ConditionTrue,
					Reason:  "OperandsProgressing",
					Message: fmt.Sprintf("One or more managed resources are progressing: %s", err),
				}
			}
		}
	}
	return operatorv1.OperatorCondition{
		Type:    IngressControllerLoadBalancerProgressingConditionType,
		Status:  operatorv1.ConditionFalse,
		Reason:  "LoadBalancerNotProgressing",
		Message: "LoadBalancer is not progressing",
	}
}

// clearIngressControllerInactiveAWSLBTypeParametersStatus clears AWS parameters for the inactive load balancer type,
// unless there is a load balancer type change is pending. When a change is pending, setDefaultPublishingStrategy
// sets the desired parameters for the new LB type. To avoid removing the desired state, we allow
// parameters for both classicLoadBalancer and networkLoadBalancer to exist during the transition.
func clearIngressControllerInactiveAWSLBTypeParametersStatus(platformStatus *configv1.PlatformStatus, ic *operatorv1.IngressController, service *corev1.Service) {
	if service == nil {
		return
	}
	if platformStatus.Type == configv1.AWSPlatformType {
		haveLBType := getAWSLoadBalancerTypeFromServiceAnnotation(service)
		wantLBType := getAWSLoadBalancerTypeInStatus(ic)
		if haveLBType == wantLBType {
			switch haveLBType {
			case operatorv1.AWSNetworkLoadBalancer:
				if getAWSClassicLoadBalancerParametersInStatus(ic) != nil {
					ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters.AWS.ClassicLoadBalancerParameters = nil
				}
			case operatorv1.AWSClassicLoadBalancer:
				if getAWSNetworkLoadBalancerParametersInStatus(ic) != nil {
					ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters.AWS.NetworkLoadBalancerParameters = nil
				}
			}
		}
	}
}

// updateIngressControllerAWSSubnetStatus mutates the provided IngressController object to
// sync its status to the effective subnets on the LoadBalancer-type service.
func updateIngressControllerAWSSubnetStatus(ic *operatorv1.IngressController, service *corev1.Service) {
	// Set the subnets status based on the actual service annotation and the load balancer type,
	// as NLBs and CLBs have separate subnet configuration fields.
	switch getAWSLoadBalancerTypeFromServiceAnnotation(service) {
	case operatorv1.AWSNetworkLoadBalancer:
		// NetworkLoadBalancerParameters should be initialized by setDefaultPublishingStrategy
		// when an IngressController is admitted, so we don't need to initialize here.
		if nlbParams := getAWSNetworkLoadBalancerParametersInStatus(ic); nlbParams != nil {
			nlbParams.Subnets = getSubnetsFromServiceAnnotation(service)
		}
	case operatorv1.AWSClassicLoadBalancer:
		// ClassicLoadBalancerParameters should be initialized by setDefaultPublishingStrategy
		// when an IngressController is admitted, so we don't need to initialize here.
		if clbParams := getAWSClassicLoadBalancerParametersInStatus(ic); clbParams != nil {
			clbParams.Subnets = getSubnetsFromServiceAnnotation(service)
		}
	}
}

// updateIngressControllerAWSEIPAllocationStatus mutates the provided IngressController object to
// sync its status to the effective eipAllocations on the LoadBalancer-type service.
func updateIngressControllerAWSEIPAllocationStatus(ic *operatorv1.IngressController, service *corev1.Service) {
	// Set the eipAllocations status based on the actual service annotation and on the load balancer type `NLB`.
	switch getAWSLoadBalancerTypeFromServiceAnnotation(service) {
	case operatorv1.AWSNetworkLoadBalancer:
		// NetworkLoadBalancerParameters should be initialized by setDefaultPublishingStrategy
		// when an IngressController is admitted, so we don't need to initialize here.
		nlbParams := getAWSNetworkLoadBalancerParametersInStatus(ic)
		if nlbParams != nil {
			nlbParams.EIPAllocations = getEIPAllocationsFromServiceAnnotation(service)
		}
	}
}

// updateIngressControllerAWSSecurityGroupStatus mutates the provided IngressController object to
// sync its status to the effective securityGroups on the LoadBalancer-type service.
func updateIngressControllerAWSSecurityGroupStatus(ic *operatorv1.IngressController, service *corev1.Service) {
	switch getAWSLoadBalancerTypeFromServiceAnnotation(service) {
	case operatorv1.AWSNetworkLoadBalancer:
		nlbParams := getAWSNetworkLoadBalancerParametersInStatus(ic)
		if nlbParams != nil {
			nlbParams.SecurityGroups = getSecurityGroupsFromServiceAnnotation(service)
		}
	}
}

// updateIngressControllerFloatingIPOpenStackStatus mutates the provided IngressController object to
// sync its status to the effective floatingIP on the LoadBalancer-type service.
func updateIngressControllerFloatingIPOpenStackStatus(ic *operatorv1.IngressController, service *corev1.Service) {
	if ic.Status.EndpointPublishingStrategy != nil &&
		ic.Status.EndpointPublishingStrategy.LoadBalancer != nil &&
		ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters != nil &&
		ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters.OpenStack != nil {
		ic.Status.EndpointPublishingStrategy.LoadBalancer.ProviderParameters.OpenStack.FloatingIP = getLoadBalancerIPFromService(service)
	}
}

// checkZoneInConfig - private utility to check for a zone in the current config
func checkZoneInConfig(dnsConfig *configv1.DNS, zone configv1.DNSZone) bool {
	return zonesMatch(&zone, dnsConfig.Spec.PublicZone) || zonesMatch(&zone, dnsConfig.Spec.PrivateZone)
}

// zonesMatch returns a Boolean value indicating whether two DNS zones have the
// matching ID or "Name" tag.  If either or both zones are nil, this function
// returns false.
func zonesMatch(a, b *configv1.DNSZone) bool {
	if a == nil || b == nil {
		return false
	}

	if a.ID != "" && b.ID != "" && a.ID == b.ID {
		return true
	}

	if a.Tags["Name"] != "" && b.Tags["Name"] != "" && a.Tags["Name"] == b.Tags["Name"] {
		return true
	}

	return false
}
