package test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// canaryNodePlacementGate is the feature gate that gates both the
// spec.canary API on ingresses.operator.openshift.io and the ingress
// operator's reconciliation of it.
const canaryNodePlacementGate = "IngressCanaryNodePlacement"

// defaultCanaryTolerationKey is the toleration key the canary daemonset
// manifest applies by default; tolerations configured on the cluster ingress
// are added on top of it.
const defaultCanaryTolerationKey = "node-role.kubernetes.io/infra"

// Tolerations with these keys do not match any taint present on CI nodes, so
// applying them to the canary daemonset changes scheduling of no pod.
const (
	testCanaryTolerationKey  = "example.com/canary-node-placement-ote"
	testCanaryTolerationKey2 = "example.com/canary-node-placement-ote-2"
	testCanaryTolerationKey3 = "example.com/canary-node-placement-ote-3"

	// canaryNamespace is the namespace of the ingress canary daemonset.
	canaryNamespace = "openshift-ingress-canary"
)

// Canary node placement tolerations configured on the cluster ingress
// (ingresses.operator.openshift.io/cluster).
//
// The five gate-enabled specs are Serial because they mutate the
// singleton spec.canary.nodePlacement.tolerations on
// ingresses.operator.openshift.io/cluster and the resulting canary
// daemonset — parallel runs would clobber MergeFrom patches and the
// DeferCleanup restore. The gate-disabled spec is not Serial: it
// runs only when the gate is disabled, where no other canary spec
// writes, so it can run in parallel. All are Informing until they
// build a reliability record (see qe/README.md).
var _ = g.Describe("[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations", func() {

	g.Describe("on clusters with the IngressCanaryNodePlacement feature gate enabled", g.Label("informing"), func() {
		g.It("are applied to the canary daemonset, replaced when the list changes, and removed when spec.canary is cleared [Serial] [OCPFeatureGate:IngressCanaryNodePlacement]", func(ctx context.Context) {
			cl := setupCanaryNodePlacementTest(ctx)

			g.By("Configuring one canary toleration on the operator ingress config")
			err := setCanaryTolerations(ctx, cl, []any{
				map[string]any{"key": testCanaryTolerationKey, "operator": "Exists", "effect": "NoSchedule"},
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to configure the canary toleration")

			first := corev1.Toleration{
				Key:      testCanaryTolerationKey,
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			}
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, first, true, LongTimeout)).To(o.Succeed(),
				"canary daemonset did not gain the configured toleration")

			g.By("Replacing the toleration list with two tolerations")
			err = setCanaryTolerations(ctx, cl, []any{
				map[string]any{"key": testCanaryTolerationKey2, "operator": "Equal", "value": "test", "effect": "NoSchedule"},
				map[string]any{"key": testCanaryTolerationKey3, "operator": "Exists", "effect": "NoSchedule"},
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to replace the canary tolerations")

			second := corev1.Toleration{
				Key:      testCanaryTolerationKey2,
				Operator: corev1.TolerationOpEqual,
				Value:    "test",
				Effect:   corev1.TaintEffectNoSchedule,
			}
			third := corev1.Toleration{
				Key:      testCanaryTolerationKey3,
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			}
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, second, true, LongTimeout)).To(o.Succeed(),
				"canary daemonset did not gain the replaced toleration")
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, third, true, LongTimeout)).To(o.Succeed(),
				"canary daemonset did not gain the additional toleration")
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, first, false, time.Minute)).To(o.Succeed(),
				"canary daemonset kept a toleration removed from the config")

			g.By("Verifying the default daemonset toleration is preserved")
			daemonset, err := getCanaryDaemonSet(ctx, cl)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the canary daemonset")
			o.Expect(slices.ContainsFunc(daemonset.Spec.Template.Spec.Tolerations, func(t corev1.Toleration) bool {
				return t.Key == defaultCanaryTolerationKey
			})).To(o.BeTrue(), "canary daemonset lost its default toleration")

			g.By("Clearing spec.canary from the operator ingress config")
			err = clearCanaryConfig(ctx, cl)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to clear spec.canary")
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, second, false, LongTimeout)).To(o.Succeed(),
				"canary daemonset kept a toleration after spec.canary was cleared")
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, third, false, LongTimeout)).To(o.Succeed(),
				"canary daemonset kept a toleration after spec.canary was cleared")
		})

		g.It("are plumbed to the canary daemonset unmodified for boundary-case values [Serial] [OCPFeatureGate:IngressCanaryNodePlacement]", func(ctx context.Context) {
			cl := setupCanaryNodePlacementTest(ctx)

			// Boundary cases the CRD documents: PreferNoSchedule, an
			// indefinite NoExecute (tolerationSeconds omitted), zero and
			// negative tolerationSeconds (preserved), Equal without a value,
			// overlapping tolerations that share a key but differ in effect,
			// a 1-character key name, and a DNS-prefixed key.
			zero := int64(0)
			negative := int64(-1)
			expected := append(canaryBaselineTolerations(),
				corev1.Toleration{Key: testCanaryTolerationKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectPreferNoSchedule},
				corev1.Toleration{Key: testCanaryTolerationKey, Operator: corev1.TolerationOpEqual, Value: "value-1", Effect: corev1.TaintEffectNoExecute},
				corev1.Toleration{Key: testCanaryTolerationKey, Operator: corev1.TolerationOpEqual, Value: "value-1", Effect: corev1.TaintEffectNoSchedule},
				corev1.Toleration{Key: testCanaryTolerationKey2, Operator: corev1.TolerationOpEqual, Value: "value-2", Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &zero},
				corev1.Toleration{Key: testCanaryTolerationKey2, Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoSchedule},
				corev1.Toleration{Key: testCanaryTolerationKey3, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &negative},
				corev1.Toleration{Key: "a", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				corev1.Toleration{Key: "sub.example.com/canary-node-placement-ote", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			)
			configured := make([]any, 0, len(expected)-1)
			for _, toleration := range expected[1:] {
				configured = append(configured, tolerationToRaw(toleration))
			}

			g.By("Configuring boundary-case tolerations on the operator ingress config")
			o.Expect(setCanaryTolerations(ctx, cl, configured)).To(o.Succeed(), "failed to configure the canary tolerations")

			g.By("Verifying every configured toleration reaches the canary daemonset exactly as written")
			o.Expect(waitForCanaryDaemonSetTolerationsSet(ctx, cl, expected)).To(o.Succeed(),
				"canary daemonset tolerations do not match the boundary-case tolerations verbatim")
		})

		g.It("with empty or omitted key, operator, value, or effect are rejected by the API [Serial] [OCPFeatureGate:IngressCanaryNodePlacement]", func(ctx context.Context) {
			cl := setupCanaryNodePlacementTest(ctx)

			g.By("Removing any existing canary configuration to get a clean baseline")
			o.Expect(clearCanaryConfig(ctx, cl)).To(o.Succeed(), "failed to clear spec.canary")
			o.Expect(waitForCanaryDaemonSetTolerationsSet(ctx, cl, canaryBaselineTolerations())).To(o.Succeed(),
				"failed to reach the default canary tolerations")

			// The empty-key and empty-effect forms are meaningful core/v1
			// Toleration wildcards; this API rejects them, and the wildcard
			// toleration (empty key with operator Exists) in particular, as
			// documented on spec.canary.
			key := testCanaryTolerationKey
			empty := []struct {
				description string
				toleration  map[string]any
			}{
				{"an empty key", map[string]any{"key": "", "operator": "Exists", "effect": "NoSchedule"}},
				{"an omitted key", map[string]any{"operator": "Exists", "effect": "NoSchedule"}},
				{"an empty key and an omitted effect (the wildcard toleration)", map[string]any{"operator": "Exists"}},
				{"an empty operator", map[string]any{"key": key, "operator": "", "effect": "NoSchedule"}},
				{"an omitted operator", map[string]any{"key": key, "effect": "NoSchedule"}},
				{"an empty effect", map[string]any{"key": key, "operator": "Exists", "effect": ""}},
				{"an omitted effect", map[string]any{"key": key, "operator": "Exists"}},
				{"an empty value with operator Equal", map[string]any{"key": key, "operator": "Equal", "value": "", "effect": "NoSchedule"}},
			}
			for _, tc := range empty {
				g.By(fmt.Sprintf("Configuring a toleration with %s and expecting the API to reject the write", tc.description))
				expectCanaryTolerationsRejected(ctx, cl, tc.description, []any{tc.toleration})
			}

			g.By("Verifying the canary daemonset kept its default tolerations throughout")
			daemonset, err := getCanaryDaemonSet(ctx, cl)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the canary daemonset")
			o.Expect(tolerationsEqualIgnoreOrder(daemonset.Spec.Template.Spec.Tolerations, canaryBaselineTolerations())).To(o.BeTrue(),
				"canary daemonset tolerations changed although every write was rejected")
		})

		g.It("with invalid values or malformed containers are rejected by the API [Serial] [OCPFeatureGate:IngressCanaryNodePlacement]", func(ctx context.Context) {
			cl := setupCanaryNodePlacementTest(ctx)

			g.By("Removing any existing canary configuration to get a clean baseline")
			o.Expect(clearCanaryConfig(ctx, cl)).To(o.Succeed(), "failed to clear spec.canary")
			o.Expect(waitForCanaryDaemonSetTolerationsSet(ctx, cl, canaryBaselineTolerations())).To(o.Succeed(),
				"failed to reach the default canary tolerations")

			key := testCanaryTolerationKey
			noExecute := map[string]any{"key": key, "operator": "Exists", "effect": "NoExecute"}
			tooMany := make([]any, 0, 33)
			for i := 0; i < 33; i++ {
				tooMany = append(tooMany, map[string]any{
					"key":      fmt.Sprintf("%s-%02d", key, i),
					"operator": "Exists",
					"effect":   "NoSchedule",
				})
			}
			invalid := []struct {
				description string
				tolerations []any
			}{
				{"operator Lt", []any{map[string]any{"key": key, "operator": "Lt", "effect": "NoSchedule"}}},
				{"operator Gt", []any{map[string]any{"key": key, "operator": "Gt", "effect": "NoSchedule"}}},
				{"an unknown operator", []any{map[string]any{"key": key, "operator": "Bogus", "effect": "NoSchedule"}}},
				{"an unknown effect", []any{map[string]any{"key": key, "operator": "Exists", "effect": "Bogus"}}},
				{"a value set although the operator is Exists", []any{map[string]any{"key": key, "operator": "Exists", "value": "value", "effect": "NoSchedule"}}},
				{"an Equal value that starts with a dash", []any{map[string]any{"key": key, "operator": "Equal", "value": "-value", "effect": "NoSchedule"}}},
				{"an Equal value longer than 63 characters", []any{map[string]any{"key": key, "operator": "Equal", "value": strings.Repeat("v", 64), "effect": "NoSchedule"}}},
				{"tolerationSeconds although the effect is NoSchedule", []any{map[string]any{"key": key, "operator": "Exists", "effect": "NoSchedule", "tolerationSeconds": int64(60)}}},
				{"a key name that starts with a dash", []any{map[string]any{"key": "-invalid", "operator": "Exists", "effect": "NoSchedule"}}},
				{"a key name longer than 63 characters", []any{map[string]any{"key": fmt.Sprintf("example.com/%s", strings.Repeat("k", 64)), "operator": "Exists", "effect": "NoSchedule"}}},
				{"duplicate tolerations", []any{noExecute, noExecute}},
				{"duplicates that differ only in tolerationSeconds", []any{
					map[string]any{"key": key, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(60)},
					map[string]any{"key": key, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(120)},
				}},
				{"more than 32 tolerations", tooMany},
			}
			for _, tc := range invalid {
				g.By(fmt.Sprintf("Configuring %s and expecting the API to reject the write", tc.description))
				expectCanaryTolerationsRejected(ctx, cl, tc.description, tc.tolerations)
			}

			g.By("Configuring empty canary and nodePlacement objects and an empty tolerations list, expecting rejections")
			// Empty object/list → MinProperties/MinItems rejection via merge patch.
			malformed := []struct {
				description string
				mutate      func(*unstructured.Unstructured) error
			}{
				{"an empty canary object", func(ingress *unstructured.Unstructured) error {
					return unstructured.SetNestedField(ingress.Object, map[string]any{}, "spec", "canary")
				}},
				{"an empty nodePlacement object", func(ingress *unstructured.Unstructured) error {
					return unstructured.SetNestedField(ingress.Object, map[string]any{}, "spec", "canary", "nodePlacement")
				}},
				{"an empty tolerations list", func(ingress *unstructured.Unstructured) error {
					return unstructured.SetNestedField(ingress.Object, []any{}, "spec", "canary", "nodePlacement", "tolerations")
				}},
			}
			for _, tc := range malformed {
				g.By(fmt.Sprintf("Configuring %s and expecting the API to reject the write", tc.description))
				expectRejected(ctx, cl, tc.description, tc.mutate)
			}

			g.By("Verifying the canary daemonset kept its default tolerations throughout")
			daemonset, err := getCanaryDaemonSet(ctx, cl)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the canary daemonset")
			o.Expect(tolerationsEqualIgnoreOrder(daemonset.Spec.Template.Spec.Tolerations, canaryBaselineTolerations())).To(o.BeTrue(),
				"canary daemonset tolerations changed although every write was rejected")
		})

		g.It("leave the ingress operator available and reconciling when the API rejects a write [Serial] [OCPFeatureGate:IngressCanaryNodePlacement]", func(ctx context.Context) {
			cl := setupCanaryNodePlacementTest(ctx)

			g.By("Removing any existing canary configuration to get a clean baseline")
			o.Expect(clearCanaryConfig(ctx, cl)).To(o.Succeed(), "failed to clear spec.canary")
			o.Expect(waitForCanaryDaemonSetTolerationsSet(ctx, cl, canaryBaselineTolerations())).To(o.Succeed(),
				"failed to reach the default canary tolerations")

			g.By("Hammering the operator ingress config with writes the API rejects")
			key := testCanaryTolerationKey
			for _, tc := range []struct {
				description string
				tolerations []any
			}{
				{"an omitted key", []any{map[string]any{"operator": "Exists", "effect": "NoSchedule"}}},
				{"a value set although the operator is Exists", []any{map[string]any{"key": key, "operator": "Exists", "value": "value", "effect": "NoSchedule"}}},
				{"tolerationSeconds although the effect is NoSchedule", []any{map[string]any{"key": key, "operator": "Exists", "effect": "NoSchedule", "tolerationSeconds": int64(60)}}},
			} {
				expectCanaryTolerationsRejected(ctx, cl, tc.description, tc.tolerations)
			}

			g.By("Checking the ingress operator is still available")
			err := wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
				co := &configv1.ClusterOperator{}
				if err := cl.client.Get(ctx, crclient.ObjectKey{Name: "ingress"}, co); err != nil {
					return false, nil
				}
				for _, condition := range co.Status.Conditions {
					if condition.Type == configv1.OperatorAvailable {
						return condition.Status == configv1.ConditionTrue, nil
					}
				}
				return false, nil
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "the ingress ClusterOperator is not Available after rejected writes")

			g.By("Configuring a valid toleration and verifying the operator still reconciles it")
			valid := corev1.Toleration{Key: testCanaryTolerationKey2, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
			o.Expect(setCanaryTolerations(ctx, cl, []any{tolerationToRaw(valid)})).To(o.Succeed(),
				"failed to configure a valid canary toleration")
			o.Expect(waitForCanaryDaemonSetToleration(ctx, cl, valid, true, LongTimeout)).To(o.Succeed(),
				"the operator stopped reconciling canary tolerations after rejected writes")
		})
	})

	g.Describe("on HyperShift hosted clusters (guest API)", g.Label("informing"), func() {
		g.It("leave the guest canary daemonset unchanged when the management-only canary API is not exposed", func(ctx context.Context) {
			g.By("Building clients for the cluster")
			cl, err := newClients()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to build clients")

			g.By("Skipping when the cluster is not a HyperShift hosted cluster")
			infra := &configv1.Infrastructure{}
			err = cl.client.Get(ctx, crclient.ObjectKey{Name: "cluster"}, infra)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get infrastructure/cluster")
			if infra.Status.ControlPlaneTopology != configv1.ExternalTopologyMode {
				g.Skip("not a HyperShift hosted cluster (controlPlaneTopology != External)")
			}

			g.By("Skipping when the operator ingress config or the canary daemonset is not exposed to the guest")
			_, err = getOperatorIngressConfig(ctx, cl)
			if err == nil {
				g.Skip("operator ingress config is exposed to guest; not a pure hosted guest")
			}
			if !missingOperatorIngress(err) {
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the operator ingress config")
			}
			daemonset, err := getCanaryDaemonSet(ctx, cl)
			if apierrors.IsNotFound(err) {
				g.Skip("canary daemonset not exposed to guest")
			}
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the canary daemonset")
			original := daemonset.Spec.Template.Spec.Tolerations

			g.By("Attempting a canary toleration write via the guest API")
			// On HyperShift hosted clusters the CRD lives on management; a
			// guest write should fail with NoMatch/NotFound or be pruned.
			err = setCanaryTolerations(ctx, cl, []any{
				map[string]any{"key": testCanaryTolerationKey, "operator": "Exists", "effect": "NoSchedule"},
			})
			if err != nil {
				if !missingOperatorIngress(err) && !apierrors.IsInvalid(err) {
					o.Expect(err).NotTo(o.HaveOccurred(), "unexpected error writing guest canary toleration: %v", err)
				}
				g.GinkgoWriter.Printf("Note: guest canary write failed as expected (not exposed to guest): %v\n", err)
			} else {
				ingress, err := getOperatorIngressConfig(ctx, cl)
				if err != nil {
					o.Expect(err).NotTo(o.HaveOccurred(), "failed to get operator ingress config after guest write")
				} else {
					tolerations, found, err := unstructured.NestedSlice(ingress.Object, "spec", "canary", "nodePlacement", "tolerations")
					o.Expect(err).NotTo(o.HaveOccurred(), "failed to get canary tolerations from ingress config")
					if found && len(tolerations) > 0 {
						g.GinkgoWriter.Printf("Note: guest canary tolerations persisted; expecting no guest daemonset change (management reconciles separately)\n")
					}
				}
			}

			g.By(fmt.Sprintf("Checking that the guest canary daemonset never changes for %s", DefaultTimeout))
			err = wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
				observed, err := getCanaryDaemonSet(ctx, cl)
				if err != nil {
					return false, err
				}
				if !equality.Semantic.DeepEqual(observed.Spec.Template.Spec.Tolerations, original) {
					return false, fmt.Errorf("guest canary daemonset tolerations changed on hosted cluster: want %v, got %v",
						original, observed.Spec.Template.Spec.Tolerations)
				}
				return false, nil
			})
			o.Expect(wait.Interrupted(err)).To(o.BeTrue(),
				"guest canary daemonset must not change on HyperShift hosted cluster: %v", err)
		})
	})

	g.Describe("on clusters with the IngressCanaryNodePlacement feature gate disabled", g.Label("informing"), func() {
		g.It("leave the canary daemonset unchanged", func(ctx context.Context) {
			g.By("Building clients for the cluster")
			cl, err := newClients()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to build clients")

			g.By(fmt.Sprintf("Skipping when the %s feature gate is enabled", canaryNodePlacementGate))
			enabled, err := featureGateEnabled(ctx, cl, canaryNodePlacementGate)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to check the cluster feature gates")
			if enabled {
				g.Skip(fmt.Sprintf("%s is enabled", canaryNodePlacementGate))
			}

			g.By("Skipping when the operator ingress config or the canary daemonset is not deployed")
			_, err = getOperatorIngressConfig(ctx, cl)
			if missingOperatorIngress(err) {
				g.Skip("operator ingress config is not present on this cluster")
			}
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the operator ingress config")
			daemonset, err := getCanaryDaemonSet(ctx, cl)
			if apierrors.IsNotFound(err) {
				g.Skip("canary daemonset is not deployed on this cluster")
			}
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the canary daemonset")
			original := daemonset.Spec.Template.Spec.Tolerations

			g.By("Saving the original spec.canary and canary tolerations to restore at the end of the test")
			restore, err := captureCanaryConfig(ctx, cl, original)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to capture the original spec.canary")
			g.DeferCleanup(func(ctx context.Context) {
				o.Expect(restore(ctx)).To(o.Succeed(), "failed to restore the original spec.canary")
			})

			g.By("Configuring a canary toleration on the operator ingress config")
			// On the Default feature set the ingresses CRD schema omits
			// spec.canary, so the API server prunes or rejects the write; on
			// a Custom feature set that ships the schema without enabling the
			// gate, the write persists and the operator must ignore it.
			// Either way the canary daemonset must not change.
			err = setCanaryTolerations(ctx, cl, []any{
				map[string]any{"key": testCanaryTolerationKey, "operator": "Exists", "effect": "NoSchedule"},
			})
			if err != nil {
				if !missingOperatorIngress(err) && !apierrors.IsInvalid(err) {
					o.Expect(err).NotTo(o.HaveOccurred(), "unexpected error configuring spec.canary while gate disabled: %v", err)
				}
				g.GinkgoWriter.Printf("Note: configuring spec.canary failed, the API server may reject the field while the gate is disabled: %v\n", err)
			}
			ingress, err := getOperatorIngressConfig(ctx, cl)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the operator ingress config")
			if tolerations, found, err := unstructured.NestedSlice(ingress.Object, "spec", "canary", "nodePlacement", "tolerations"); err != nil {
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to get canary tolerations from ingress config")
			} else if found && len(tolerations) > 0 {
				g.GinkgoWriter.Printf("Note: the canary tolerations persisted on the ingress config; expecting the operator to ignore them while the gate is disabled\n")
			}

			g.By(fmt.Sprintf("Checking that the canary daemonset never changes for %s", DefaultTimeout))
			// A failed check returns an error and aborts the poll immediately;
			// the expected outcome is that the window elapses with the
			// tolerations never changing, which polls as an interrupted error.
			err = wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
				observed, err := getCanaryDaemonSet(ctx, cl)
				if err != nil {
					return false, err
				}
				if !equality.Semantic.DeepEqual(observed.Spec.Template.Spec.Tolerations, original) {
					return false, fmt.Errorf("canary daemonset tolerations changed while %s is disabled: want %v, got %v",
						canaryNodePlacementGate, original, observed.Spec.Template.Spec.Tolerations)
				}
				return false, nil
			})
			o.Expect(wait.Interrupted(err)).To(o.BeTrue(),
				"canary daemonset tolerations must not change while the feature gate is disabled: %v", err)
		})
	})
})

// missingOperatorIngress reports whether the error means that neither the
// ingresses.operator.openshift.io CRD nor the cluster config instance exists.
func missingOperatorIngress(err error) bool {
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// featureGateEnabled reports whether the named feature gate is enabled for
// the cluster's current version, as recorded in featuregates.config.openshift.io.
// It returns an error when the status has no entry for the current version,
// e.g. while it catches up with an in-flight upgrade, so callers fail
// instead of mistaking an undetermined state for a disabled gate.
func featureGateEnabled(ctx context.Context, cl *clients, gate string) (bool, error) {
	version := &configv1.ClusterVersion{}
	if err := cl.client.Get(ctx, crclient.ObjectKey{Name: "cluster"}, version); err != nil {
		return false, fmt.Errorf("failed to get cluster version: %w", err)
	}
	desired := version.Status.Desired.Version
	if desired == "" && len(version.Status.History) > 0 {
		desired = version.Status.History[0].Version
	}
	featureGate := &configv1.FeatureGate{}
	if err := cl.client.Get(ctx, crclient.ObjectKey{Name: "cluster"}, featureGate); err != nil {
		return false, fmt.Errorf("failed to get cluster feature gates: %w", err)
	}
	for _, v := range featureGate.Status.FeatureGates {
		if v.Version != desired {
			continue
		}
		for _, enabled := range v.Enabled {
			if string(enabled.Name) == gate {
				return true, nil
			}
		}
		return false, nil
	}
	return false, fmt.Errorf("featuregates.config.openshift.io/cluster has no entry for the desired cluster version %q", desired)
}

// getOperatorIngressConfig returns the cluster-scoped
// ingresses.operator.openshift.io/cluster config. Unstructured is used
// because the canary API fields postdate the openshift/api version vendored
// in this module.
func getOperatorIngressConfig(ctx context.Context, cl *clients) (*unstructured.Unstructured, error) {
	ingress := &unstructured.Unstructured{}
	ingress.SetAPIVersion("operator.openshift.io/v1")
	ingress.SetKind("Ingress")
	err := cl.client.Get(ctx, crclient.ObjectKey{Name: "cluster"}, ingress)
	return ingress, err
}

// patchOperatorIngressConfig merge-patches ingresses.operator.openshift.io/cluster.
func patchOperatorIngressConfig(ctx context.Context, cl *clients, mutate func(*unstructured.Unstructured) error) error {
	ingress, err := getOperatorIngressConfig(ctx, cl)
	if err != nil {
		return err
	}
	before := ingress.DeepCopy()
	if err := mutate(ingress); err != nil {
		return err
	}
	return cl.client.Patch(ctx, ingress, crclient.MergeFrom(before))
}

// setCanaryTolerations merge-patches spec.canary.nodePlacement.tolerations
// with the given raw JSON list.
func setCanaryTolerations(ctx context.Context, cl *clients, tolerations []any) error {
	return patchOperatorIngressConfig(ctx, cl, func(ingress *unstructured.Unstructured) error {
		return unstructured.SetNestedField(ingress.Object, tolerations, "spec", "canary", "nodePlacement", "tolerations")
	})
}

// clearCanaryConfig merge-patches away the whole spec.canary field, the
// documented way to remove all canary node placement configuration.
func clearCanaryConfig(ctx context.Context, cl *clients) error {
	return patchOperatorIngressConfig(ctx, cl, func(ingress *unstructured.Unstructured) error {
		unstructured.RemoveNestedField(ingress.Object, "spec", "canary")
		return nil
	})
}

// captureCanaryConfig snapshots spec.canary of the operator ingress config
// and the canary daemonset's current tolerations, and returns a function
// restoring the config and waiting for the daemonset to converge back, so
// a failed spec cannot leave the canary mid-roll for the next one.
func captureCanaryConfig(ctx context.Context, cl *clients, tolerations []corev1.Toleration) (func(context.Context) error, error) {
	ingress, err := getOperatorIngressConfig(ctx, cl)
	if err != nil {
		return nil, err
	}
	original, found, err := unstructured.NestedMap(ingress.Object, "spec", "canary")
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		if err := patchOperatorIngressConfig(ctx, cl, func(ingress *unstructured.Unstructured) error {
			if found {
				return unstructured.SetNestedField(ingress.Object, original, "spec", "canary")
			}
			unstructured.RemoveNestedField(ingress.Object, "spec", "canary")
			return nil
		}); err != nil {
			return err
		}
		return waitForCanaryDaemonSetTolerationsSet(ctx, cl, tolerations)
	}, nil
}

// getCanaryDaemonSet returns the ingress-canary daemonset in
// openshift-ingress-canary.
func getCanaryDaemonSet(ctx context.Context, cl *clients) (*appsv1.DaemonSet, error) {
	daemonset := &appsv1.DaemonSet{}
	err := cl.client.Get(ctx, crclient.ObjectKey{Namespace: canaryNamespace, Name: "ingress-canary"}, daemonset)
	return daemonset, err
}

// waitForCanaryDaemonSetToleration waits for the canary daemonset pods to
// carry (want=true) or not carry (want=false) the given toleration.
func waitForCanaryDaemonSetToleration(ctx context.Context, cl *clients, toleration corev1.Toleration, want bool, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		daemonset, err := getCanaryDaemonSet(ctx, cl)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, observed := range daemonset.Spec.Template.Spec.Tolerations {
			if equality.Semantic.DeepEqual(observed, toleration) {
				return want, nil
			}
		}
		return !want, nil
	})
}

// setupCanaryNodePlacementTest skips unless the gate and canary are present,
// snapshots spec.canary, and registers a DeferCleanup to restore it.
func setupCanaryNodePlacementTest(ctx context.Context) *clients {
	cl, err := newClients()
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to build clients")

	enabled, err := featureGateEnabled(ctx, cl, canaryNodePlacementGate)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to check the cluster feature gates")
	if !enabled {
		g.Skip(fmt.Sprintf("%s is disabled", canaryNodePlacementGate))
	}

	// The Ingress CRD is absent on clusters upgrading from releases that did
	// not ship it, or unreachable on HyperShift hosted clusters where the
	// operator and its CRD live in the hosted control-plane namespace on
	// the management cluster and are not exposed to the guest kubeconfig
	// (routers still run on guest nodes).
	_, err = getOperatorIngressConfig(ctx, cl)
	if missingOperatorIngress(err) {
		g.Skip("operator ingress config is not present on this cluster")
	}
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the operator ingress config")
	daemonset, err := getCanaryDaemonSet(ctx, cl)
	if apierrors.IsNotFound(err) {
		g.Skip("canary daemonset is not deployed on this cluster")
	}
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the canary daemonset")

	restore, err := captureCanaryConfig(ctx, cl, daemonset.Spec.Template.Spec.Tolerations)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to capture the original spec.canary")
	g.DeferCleanup(func(ctx context.Context) {
		o.Expect(restore(ctx)).To(o.Succeed(), "failed to restore the original spec.canary")
	})
	return cl
}

// canaryBaselineTolerations returns the tolerations the canary daemonset
// carries when no tolerations are configured on the cluster ingress: only the
// default toleration for the node-role.kubernetes.io/infra taint.
func canaryBaselineTolerations() []corev1.Toleration {
	return []corev1.Toleration{{
		Key:      defaultCanaryTolerationKey,
		Operator: corev1.TolerationOpExists,
	}}
}

// tolerationToRaw converts a toleration to the raw JSON map shape the
// unstructured writes to the operator ingress config use.
func tolerationToRaw(toleration corev1.Toleration) map[string]any {
	raw := map[string]any{
		"key":      toleration.Key,
		"operator": string(toleration.Operator),
		"effect":   string(toleration.Effect),
	}
	if toleration.Value != "" {
		raw["value"] = toleration.Value
	}
	if toleration.TolerationSeconds != nil {
		raw["tolerationSeconds"] = *toleration.TolerationSeconds
	}
	return raw
}

// tolerationsEqualIgnoreOrder compares toleration lists as multisets: same
// length, and every toleration on one side has an unmatched DeepEqual
// counterpart on the other.
func tolerationsEqualIgnoreOrder(a, b []corev1.Toleration) bool {
	if len(a) != len(b) {
		return false
	}
	used := make([]bool, len(b))
	for _, x := range a {
		found := false
		for i, y := range b {
			if !used[i] && equality.Semantic.DeepEqual(x, y) {
				used[i] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// waitForCanaryDaemonSetTolerationsSet waits for the canary daemonset pod
// template to carry exactly the given tolerations, in any order.
func waitForCanaryDaemonSetTolerationsSet(ctx context.Context, cl *clients, tolerations []corev1.Toleration) error {
	return wait.PollUntilContextTimeout(ctx, PollInterval, LongTimeout, true, func(ctx context.Context) (bool, error) {
		daemonset, err := getCanaryDaemonSet(ctx, cl)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return tolerationsEqualIgnoreOrder(daemonset.Spec.Template.Spec.Tolerations, tolerations), nil
	})
}

// expectRejected patches the operator ingress config with the given mutation,
// and verifies the API server rejects the result as invalid and spec.canary
// stays absent from the stored config. Callers must start from a config
// without spec.canary.
func expectRejected(ctx context.Context, cl *clients, description string, mutate func(*unstructured.Unstructured) error) {
	err := patchOperatorIngressConfig(ctx, cl, mutate)
	o.Expect(err).To(o.HaveOccurred(), "the API accepted %s", description)
	o.Expect(apierrors.IsInvalid(err)).To(o.BeTrue(), "expected an Invalid rejection for %s, got: %v", description, err)
	ingress, err := getOperatorIngressConfig(ctx, cl)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get the operator ingress config")
	_, found, err := unstructured.NestedSlice(ingress.Object, "spec", "canary", "nodePlacement", "tolerations")
	o.Expect(err).NotTo(o.HaveOccurred())
	o.Expect(found).To(o.BeFalse(), "spec.canary changed despite the rejected write (%s)", description)
}

// expectCanaryTolerationsRejected verifies the API server rejects configuring
// the given raw tolerations list.
func expectCanaryTolerationsRejected(ctx context.Context, cl *clients, description string, tolerations []any) {
	expectRejected(ctx, cl, description, func(ingress *unstructured.Unstructured) error {
		return unstructured.SetNestedField(ingress.Object, tolerations, "spec", "canary", "nodePlacement", "tolerations")
	})
}
