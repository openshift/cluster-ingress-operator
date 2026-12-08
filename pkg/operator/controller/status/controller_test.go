package status

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	"github.com/openshift/cluster-ingress-operator/pkg/operator/controller/ingress"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

type fakeGatewayAPIIngressWatchController struct {
	controller.Controller
	watchCalls int
}

func (f *fakeGatewayAPIIngressWatchController) Watch(_ source.TypedSource[reconcile.Request]) error {
	f.watchCalls++
	return nil
}

func TestRegisterGatewayAPIIngressWatch(t *testing.T) {
	toDefaultIngressController := func(context.Context, client.Object) []reconcile.Request { return nil }

	t.Run("gate disabled does not watch", func(t *testing.T) {
		c := &fakeGatewayAPIIngressWatchController{}
		err := registerGatewayAPIIngressWatch(c, nil, Config{ModeAccessor: operatorcontroller.NewGatewayAPIModeAccessor(false)}, toDefaultIngressController)
		if err != nil {
			t.Fatal(err)
		}
		if c.watchCalls != 0 {
			t.Fatalf("expected no watch when the management-mode gate is disabled, got %d", c.watchCalls)
		}
	})

	t.Run("gate enabled watches cluster ingress", func(t *testing.T) {
		c := &fakeGatewayAPIIngressWatchController{}
		err := registerGatewayAPIIngressWatch(c, nil, Config{ModeAccessor: operatorcontroller.NewGatewayAPIModeAccessor(true)}, toDefaultIngressController)
		if err != nil {
			t.Fatal(err)
		}
		if c.watchCalls != 1 {
			t.Fatalf("expected one watch when the management-mode gate is enabled, got %d", c.watchCalls)
		}
	})
}

func TestRegisterGatewayAPIModeTransitionWatch(t *testing.T) {
	toDefaultIngressController := func(context.Context, client.Object) []reconcile.Request { return nil }

	t.Run("gate disabled does not watch", func(t *testing.T) {
		c := &fakeGatewayAPIIngressWatchController{}
		err := registerGatewayAPIModeTransitionWatch(c, Config{ModeAccessor: operatorcontroller.NewGatewayAPIModeAccessor(false)}, toDefaultIngressController)
		if err != nil {
			t.Fatal(err)
		}
		if c.watchCalls != 0 {
			t.Fatalf("expected no transition watch when the management-mode gate is disabled, got %d", c.watchCalls)
		}
	})

	t.Run("gate enabled watches transition events", func(t *testing.T) {
		c := &fakeGatewayAPIIngressWatchController{}
		err := registerGatewayAPIModeTransitionWatch(c, Config{ModeAccessor: operatorcontroller.NewGatewayAPIModeAccessor(true)}, toDefaultIngressController)
		if err != nil {
			t.Fatal(err)
		}
		if c.watchCalls != 1 {
			t.Fatalf("expected one transition watch when the management-mode gate is enabled, got %d", c.watchCalls)
		}
	})
}

func Test_computeOperatorProgressingCondition(t *testing.T) {
	type versions struct {
		operator, operand1, operand2 string
	}

	testCases := []struct {
		description                          string
		noNamespace                          bool
		allIngressesAvailable                bool
		someIngressProgressing               bool
		deploymentRollingOutReason           string
		additionalDeploymentRollingOutReason string
		reportedVersions                     versions
		oldVersions                          versions
		curVersions                          versions
		expectProgressing                    configv1.ConditionStatus
	}{
		{
			description:           "all ingress controllers are available",
			allIngressesAvailable: true,
			expectProgressing:     configv1.ConditionFalse,
		},
		{
			description:            "some ingress controller is progressing",
			allIngressesAvailable:  true,
			someIngressProgressing: true,
			expectProgressing:      configv1.ConditionTrue,
		},
		{
			description:       "all ingress controllers are not available",
			expectProgressing: configv1.ConditionTrue,
		},
		{
			description:                "unavailable due to infrastructure-driven replicas stabilizing",
			deploymentRollingOutReason: ingress.ReasonReplicasStabilizing,
			expectProgressing:          configv1.ConditionFalse,
		},
		{
			description:                "unavailable due to infrastructure-driven pods starting",
			deploymentRollingOutReason: ingress.ReasonPodsStarting,
			expectProgressing:          configv1.ConditionFalse,
		},
		{
			description:                "unavailable due to genuine deployment rollout",
			deploymentRollingOutReason: ingress.ReasonDeploymentRollingOut,
			expectProgressing:          configv1.ConditionTrue,
		},
		{
			description:                          "mixed infra and non-infra unavailability blocks suppression",
			deploymentRollingOutReason:           ingress.ReasonReplicasStabilizing,
			additionalDeploymentRollingOutReason: ingress.ReasonDeploymentRollingOut,
			expectProgressing:                    configv1.ConditionTrue,
		},
		{
			description:           "versions match",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v1", "ic-v1", "c-v1"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v1", "ic-v1", "c-v1"},
			expectProgressing:     configv1.ConditionFalse,
		},
		{
			description:           "operator upgrade in progress",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v1", "ic-v1", "c-v1"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v1", "c-v1"},
			expectProgressing:     configv1.ConditionTrue,
		},
		{
			description:           "operand upgrade in progress",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v1", "ic-v1", "c-v1"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v1", "ic-v2", "c-v2"},
			expectProgressing:     configv1.ConditionTrue,
		},
		{
			description:           "operator and operand upgrade in progress",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v1", "ic-v1", "c-v1"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v2", "c-v2"},
			expectProgressing:     configv1.ConditionTrue,
		},
		{
			description:           "operator upgrade done",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v2", "ic-v1", "c-v1"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v1", "c-v1"},
			expectProgressing:     configv1.ConditionFalse,
		},
		{
			description:           "operand upgrade done",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v1", "ic-v2", "c-v2"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v1", "ic-v2", "c-v2"},
			expectProgressing:     configv1.ConditionFalse,
		},
		{
			description:           "operator and operand upgrade done",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v2", "ic-v2", "c-v2"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v2", "c-v2"},
			expectProgressing:     configv1.ConditionFalse,
		},
		{
			description:           "operator upgrade in progress, operand upgrade done",
			allIngressesAvailable: true,
			reportedVersions:      versions{"v2", "ic-v1", "c-v1"},
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v2", "c-v2"},
			expectProgressing:     configv1.ConditionTrue,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			oldVersions := []configv1.OperandVersion{
				{
					Name:    OperatorVersionName,
					Version: tc.oldVersions.operator,
				},
				{
					Name:    IngressControllerVersionName,
					Version: tc.oldVersions.operand1,
				},
				{
					Name:    CanaryImageVersionName,
					Version: tc.oldVersions.operand2,
				},
			}
			reportedVersions := []configv1.OperandVersion{
				{
					Name:    OperatorVersionName,
					Version: tc.reportedVersions.operator,
				},
				{
					Name:    IngressControllerVersionName,
					Version: tc.reportedVersions.operand1,
				},
				{
					Name:    CanaryImageVersionName,
					Version: tc.reportedVersions.operand2,
				},
			}

			expected := configv1.ClusterOperatorStatusCondition{
				Type:   configv1.OperatorProgressing,
				Status: tc.expectProgressing,
			}

			var ingresscontrollers []operatorv1.IngressController
			ic := operatorv1.IngressController{
				Status: operatorv1.IngressControllerStatus{
					Conditions: []operatorv1.OperatorCondition{{
						Type:   operatorv1.OperatorStatusTypeProgressing,
						Status: operatorv1.ConditionFalse,
					}},
				},
			}
			if tc.someIngressProgressing {
				ic.Status.Conditions[0].Status = operatorv1.ConditionTrue
			}
			if len(tc.deploymentRollingOutReason) > 0 {
				ic.Status.Conditions = append(ic.Status.Conditions, operatorv1.OperatorCondition{
					Type:   ingress.IngressControllerDeploymentRollingOutConditionType,
					Status: operatorv1.ConditionTrue,
					Reason: tc.deploymentRollingOutReason,
				})
			}
			ingresscontrollers = append(ingresscontrollers, ic)
			if len(tc.additionalDeploymentRollingOutReason) > 0 {
				ic2 := operatorv1.IngressController{
					Status: operatorv1.IngressControllerStatus{
						Conditions: []operatorv1.OperatorCondition{
							{
								Type:   operatorv1.OperatorStatusTypeProgressing,
								Status: operatorv1.ConditionFalse,
							},
							{
								Type:   ingress.IngressControllerDeploymentRollingOutConditionType,
								Status: operatorv1.ConditionTrue,
								Reason: tc.additionalDeploymentRollingOutReason,
							},
						},
					},
				}
				ingresscontrollers = append(ingresscontrollers, ic2)
			}

			actual := computeOperatorProgressingCondition(ingresscontrollers, tc.allIngressesAvailable, oldVersions, reportedVersions, tc.curVersions.operator, tc.curVersions.operand1, tc.curVersions.operand2, operatorcontroller.TransitionState{})
			conditionsCmpOpts := []cmp.Option{
				cmpopts.IgnoreFields(configv1.ClusterOperatorStatusCondition{}, "LastTransitionTime", "Reason", "Message"),
			}
			if !cmp.Equal(actual, expected, conditionsCmpOpts...) {
				t.Fatalf("expected %#v, got %#v", expected, actual)
			}
		})
	}
}

func Test_operatorStatusesEqual(t *testing.T) {
	testCases := []struct {
		description string
		expected    bool
		a, b        configv1.ClusterOperatorStatus
	}{
		{
			description: "zero-valued ClusterOperatorStatus should be equal",
			expected:    true,
		},
		{
			description: "nil and non-nil slices are equal",
			expected:    true,
			a: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{},
			},
		},
		{
			description: "empty slices should be equal",
			expected:    true,
			a: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{},
			},
			b: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{},
			},
		},
		{
			description: "check no change in versions",
			expected:    true,
			a: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{
					{
						Name:    "operator",
						Version: "v1",
					},
					{
						Name:    "router",
						Version: "v2",
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{
					{
						Name:    "operator",
						Version: "v1",
					},
					{
						Name:    "router",
						Version: "v2",
					},
				},
			},
		},
		{
			description: "condition LastTransitionTime should not be ignored",
			expected:    false,
			a: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type:               configv1.OperatorAvailable,
						Status:             configv1.ConditionTrue,
						LastTransitionTime: metav1.Unix(0, 0),
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type:               configv1.OperatorAvailable,
						Status:             configv1.ConditionTrue,
						LastTransitionTime: metav1.Unix(1, 0),
					},
				},
			},
		},
		{
			description: "order of versions should not matter",
			expected:    true,
			a: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{
					{
						Name:    "operator",
						Version: "v1",
					},
					{
						Name:    "router",
						Version: "v2",
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{
					{
						Name:    "router",
						Version: "v2",
					},
					{
						Name:    "operator",
						Version: "v1",
					},
				},
			},
		},
		{
			description: "check missing related objects",
			expected:    false,
			a: configv1.ClusterOperatorStatus{
				RelatedObjects: []configv1.ObjectReference{
					{
						Name: "openshift-ingress",
					},
					{
						Name: "default",
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				RelatedObjects: []configv1.ObjectReference{
					{
						Name: "default",
					},
				},
			},
		},
		{
			description: "check extra related objects",
			expected:    false,
			a: configv1.ClusterOperatorStatus{
				RelatedObjects: []configv1.ObjectReference{
					{
						Name: "default",
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				RelatedObjects: []configv1.ObjectReference{
					{
						Name: "openshift-ingress",
					},
					{
						Name: "default",
					},
				},
			},
		},
		{
			description: "check condition reason differs",
			expected:    false,
			a: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type:   configv1.OperatorAvailable,
						Status: configv1.ConditionFalse,
						Reason: "foo",
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type:   configv1.OperatorAvailable,
						Status: configv1.ConditionFalse,
						Reason: "bar",
					},
				},
			},
		},
		{
			description: "check duplicate with single condition",
			expected:    false,
			a: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type:    configv1.OperatorAvailable,
						Message: "foo",
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type:    configv1.OperatorAvailable,
						Message: "foo",
					},
					{
						Type:    configv1.OperatorAvailable,
						Message: "foo",
					},
				},
			},
		},
		{
			description: "check duplicate with multiple conditions",
			expected:    false,
			a: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type: configv1.OperatorAvailable,
					},
					{
						Type: configv1.OperatorProgressing,
					},
					{
						Type: configv1.OperatorAvailable,
					},
				},
			},
			b: configv1.ClusterOperatorStatus{
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{
						Type: configv1.OperatorProgressing,
					},
					{
						Type: configv1.OperatorAvailable,
					},
					{
						Type: configv1.OperatorProgressing,
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			if actual := operatorStatusesEqual(tc.a, tc.b); actual != tc.expected {
				t.Fatalf("expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

func Test_computeOperatorStatusVersions(t *testing.T) {
	type versions struct {
		operator string
		operand1 string
		operand2 string
	}

	testCases := []struct {
		description           string
		oldVersions           versions
		curVersions           versions
		allIngressesAvailable bool
		expectedVersions      versions
	}{
		{
			description:           "initialize versions, operator is available",
			oldVersions:           versions{UnknownVersionValue, UnknownVersionValue, UnknownVersionValue},
			curVersions:           versions{"v1", "ic-v1", "c-v1"},
			allIngressesAvailable: true,
			expectedVersions:      versions{"v1", "ic-v1", "c-v1"},
		},
		{
			description:      "initialize versions, operator is not available",
			oldVersions:      versions{UnknownVersionValue, UnknownVersionValue, UnknownVersionValue},
			curVersions:      versions{"v1", "ic-v1", "c-v1"},
			expectedVersions: versions{UnknownVersionValue, UnknownVersionValue, UnknownVersionValue},
		},
		{
			description:           "update with no change",
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v1", "ic-v1", "c-v1"},
			allIngressesAvailable: true,
			expectedVersions:      versions{"v1", "ic-v1", "c-v1"},
		},
		{
			description:      "update operator version, operator is not available",
			oldVersions:      versions{"v1", "ic-v1", "c-v1"},
			curVersions:      versions{"v2", "ic-v2", "c-v2"},
			expectedVersions: versions{"v1", "ic-v1", "c-v1"},
		},
		{
			description:           "update operator version, operator is available",
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v2", "c-v2"},
			allIngressesAvailable: true,
			expectedVersions:      versions{"v2", "ic-v2", "c-v2"},
		},
		{
			description:      "update ingress controller and canary images, operator is not available",
			oldVersions:      versions{"v1", "ic-v1", "c-v1"},
			curVersions:      versions{"v1", "ic-v2", "c-v2"},
			expectedVersions: versions{"v1", "ic-v1", "c-v1"},
		},
		{
			description:           "update ingress controller and canary images, operator is available",
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v1", "ic-v2", "c-v2"},
			allIngressesAvailable: true,
			expectedVersions:      versions{"v1", "ic-v2", "c-v2"},
		},
		{
			description:      "update operator, ingress controller, and canary images, operator is not available - no match",
			oldVersions:      versions{"v1", "ic-v1", "c-v1"},
			curVersions:      versions{"v2", "ic-v2", "c-v2"},
			expectedVersions: versions{"v1", "ic-v1", "c-v1"},
		},
		{
			description:           "update operator, ingress controller, and canary images, operator is available",
			oldVersions:           versions{"v1", "ic-v1", "c-v1"},
			curVersions:           versions{"v2", "ic-v2", "c-v2"},
			allIngressesAvailable: true,
			expectedVersions:      versions{"v2", "ic-v2", "c-v2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			var (
				oldVersions      []configv1.OperandVersion
				expectedVersions []configv1.OperandVersion
			)

			oldVersions = []configv1.OperandVersion{
				{
					Name:    OperatorVersionName,
					Version: tc.oldVersions.operator,
				},
				{
					Name:    IngressControllerVersionName,
					Version: tc.oldVersions.operand1,
				},
				{
					Name:    CanaryImageVersionName,
					Version: tc.oldVersions.operand2,
				},
			}
			expectedVersions = []configv1.OperandVersion{
				{
					Name:    OperatorVersionName,
					Version: tc.expectedVersions.operator,
				},
				{
					Name:    IngressControllerVersionName,
					Version: tc.expectedVersions.operand1,
				},
				{
					Name:    CanaryImageVersionName,
					Version: tc.expectedVersions.operand2,
				},
			}

			r := &reconciler{
				config: Config{
					OperatorReleaseVersion: tc.curVersions.operator,
					IngressControllerImage: tc.curVersions.operand1,
					CanaryImage:            tc.curVersions.operand2,
				},
			}
			versions := r.computeOperatorStatusVersions(oldVersions, tc.allIngressesAvailable)
			versionsCmpOpts := []cmp.Option{
				cmpopts.EquateEmpty(),
				cmpopts.SortSlices(func(a, b configv1.OperandVersion) bool { return a.Name < b.Name }),
			}
			if !cmp.Equal(versions, expectedVersions, versionsCmpOpts...) {
				t.Fatalf("expected %v, got %v", expectedVersions, versions)
			}
		})
	}
}

func Test_computeOperatorUpgradeableCondition(t *testing.T) {
	testCases := []struct {
		description                   string
		ingresscontrollersUpgradeable []bool
		expectUpgradeable             bool
	}{
		{
			description:                   "no ingresscontrollers exist",
			ingresscontrollersUpgradeable: []bool{},
			expectUpgradeable:             true,
		},
		{
			description:                   "no ingresscontrollers are upgradeable",
			ingresscontrollersUpgradeable: []bool{false, false},
			expectUpgradeable:             false,
		},
		{
			description:                   "some ingresscontrollers are upgradeable",
			ingresscontrollersUpgradeable: []bool{false, true},
			expectUpgradeable:             false,
		},
		{
			description:                   "all ingresscontrollers are upgradeable",
			ingresscontrollersUpgradeable: []bool{true, true},
			expectUpgradeable:             true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ingresscontrollers := []operatorv1.IngressController{}
			for _, upgradeable := range tc.ingresscontrollersUpgradeable {
				upgradeableStatus := operatorv1.ConditionFalse
				if upgradeable {
					upgradeableStatus = operatorv1.ConditionTrue
				}
				ic := operatorv1.IngressController{
					Status: operatorv1.IngressControllerStatus{
						Conditions: []operatorv1.OperatorCondition{{
							Type:   "Upgradeable",
							Status: upgradeableStatus,
						}},
					},
				}
				ingresscontrollers = append(ingresscontrollers, ic)
			}

			expected := configv1.ClusterOperatorStatusCondition{
				Type:   configv1.OperatorUpgradeable,
				Status: configv1.ConditionFalse,
			}
			if tc.expectUpgradeable {
				expected.Status = configv1.ConditionTrue
			}

			actual := computeOperatorUpgradeableCondition(ingresscontrollers)
			conditionsCmpOpts := []cmp.Option{
				cmpopts.IgnoreFields(configv1.ClusterOperatorStatusCondition{}, "LastTransitionTime", "Reason", "Message"),
			}
			if !cmp.Equal(actual, expected, conditionsCmpOpts...) {
				t.Fatalf("expected %#v, got %#v", expected, actual)
			}
		})
	}
}

func Test_computeOperatorEvaluationConditionsDetectedCondition(t *testing.T) {
	testCases := []struct {
		description                                string
		ingresscontrollersHaveEvaluationConditions []bool
		expectEvaluationConditionsDetected         bool
	}{
		{
			description: "no ingresscontrollers exist",
			ingresscontrollersHaveEvaluationConditions: []bool{},
			expectEvaluationConditionsDetected:         false,
		},
		{
			description: "all ingresscontrollers have evaluation conditions",
			ingresscontrollersHaveEvaluationConditions: []bool{true, true},
			expectEvaluationConditionsDetected:         true,
		},
		{
			description: "some ingresscontrollers have evaluation conditions",
			ingresscontrollersHaveEvaluationConditions: []bool{false, true},
			expectEvaluationConditionsDetected:         true,
		},
		{
			description: "no ingresscontrollers have evaluation conditions",
			ingresscontrollersHaveEvaluationConditions: []bool{false, false},
			expectEvaluationConditionsDetected:         false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ingresscontrollers := []operatorv1.IngressController{}
			for _, has := range tc.ingresscontrollersHaveEvaluationConditions {
				evaluationConditionsDetectedStatus := operatorv1.ConditionFalse
				if has {
					evaluationConditionsDetectedStatus = operatorv1.ConditionTrue
				}
				ic := operatorv1.IngressController{
					Status: operatorv1.IngressControllerStatus{
						Conditions: []operatorv1.OperatorCondition{{
							Type:   ingress.IngressControllerEvaluationConditionsDetectedConditionType,
							Status: evaluationConditionsDetectedStatus,
						}},
					},
				}
				ingresscontrollers = append(ingresscontrollers, ic)
			}

			expected := configv1.ClusterOperatorStatusCondition{
				Type:   ingress.IngressControllerEvaluationConditionsDetectedConditionType,
				Status: configv1.ConditionFalse,
			}
			if tc.expectEvaluationConditionsDetected {
				expected.Status = configv1.ConditionTrue
			}

			actual := computeOperatorEvaluationConditionsDetectedCondition(ingresscontrollers)
			conditionsCmpOpts := []cmp.Option{
				cmpopts.IgnoreFields(configv1.ClusterOperatorStatusCondition{}, "LastTransitionTime", "Reason", "Message"),
			}
			if !cmp.Equal(actual, expected, conditionsCmpOpts...) {
				t.Fatalf("expected %#v, got %#v", expected, actual)
			}
		})
	}
}

func Test_computeOperatorDegradedCondition(t *testing.T) {
	ic := func(name string) operatorv1.IngressController {
		return operatorv1.IngressController{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Status: operatorv1.IngressControllerStatus{
				Conditions: []operatorv1.OperatorCondition{
					{
						Type:    "Degraded",
						Status:  operatorv1.ConditionUnknown,
						Reason:  "dummy",
						Message: "dummy",
					},
				},
			},
		}
	}
	icWithStatus := func(name string, condStatus bool) operatorv1.IngressController {
		ic := ic(name)
		ic.Status.Conditions[0].Status = operatorv1.ConditionFalse
		if condStatus {
			ic.Status.Conditions[0].Status = operatorv1.ConditionTrue
		}
		return ic
	}

	testCases := []struct {
		description     string
		state           operatorState
		expectCondition configv1.ClusterOperatorStatusCondition
	}{
		{
			description: "no ingresscontrollers exist",
			state:       operatorState{},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionTrue,
				Reason:  "IngressDoesNotExist",
				Message: `The "default" ingress controller does not exist.`,
			},
		},
		{
			description: "no default ingresscontroller",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("test1", false),
					icWithStatus("test2", false),
				},
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionTrue,
				Reason:  "IngressDoesNotExist",
				Message: `The "default" ingress controller does not exist.`,
			},
		},
		{
			description: "default ingresscontroller degraded",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", true),
					icWithStatus("test", false),
				},
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionTrue,
				Reason:  "IngressDegraded",
				Message: `The "default" ingress controller reports Degraded=True: dummy: dummy.`,
			},
		},
		{
			description: "default ingresscontroller not degraded",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", false),
					icWithStatus("test2", true),
				},
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionFalse,
				Reason:  "IngressNotDegraded",
				Message: `The "default" ingress controller reports Degraded=False.`,
			},
		},
		{
			description: "default ingresscontroller status unknown",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					ic("default"),
				},
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionUnknown,
				Reason:  "IngressDegradedStatusUnknown",
				Message: `The "default" ingress controller reports Degraded=Unknown.`,
			},
		},
		{
			description: "unmanaged gateway api crds degrade the operator when management mode is disabled",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", false),
				},
				unmanagedGatewayAPICRDNames:     "notvalid.gateway.networking.k8s.io",
				gatewayAPIManagementModeEnabled: false,
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionTrue,
				Reason:  "GatewayAPICRDsDegraded",
				Message: "Unmanaged Gateway API CRDs found: notvalid.gateway.networking.k8s.io.",
			},
		},
		{
			description: "unmanaged gateway api crds contribute to degradation when management mode is disabled",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", true),
				},
				unmanagedGatewayAPICRDNames:     "notvalid.gateway.networking.k8s.io",
				gatewayAPIManagementModeEnabled: false,
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionTrue,
				Reason:  "IngressDegradedAndGatewayAPICRDsDegraded",
				Message: `The "default" ingress controller reports Degraded=True: dummy: dummy.` + "\n" + `Unmanaged Gateway API CRDs found: notvalid.gateway.networking.k8s.io.`,
			},
		},
		// Orphaned OSSM subscription diagnostics
		{
			description: "orphaned CIO-owned subscription detected after migration",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", false),
				},
				orphanedOSSMSubscriptions: []operatorsv1alpha1.Subscription{
					sub("servicemeshoperator3", "servicemeshoperator3", "servicemeshoperator3.v3.1.0", true),
				},
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:   configv1.OperatorDegraded,
				Status: configv1.ConditionFalse,
				Reason: "IngressNotDegradedAndOrphanedOSSMSubscription",
				Message: `The "default" ingress controller reports Degraded=False.` + "\n" +
					"Orphaned OSSM subscription(s) found after the Cluster Ingress Operator migrated Gateway API from OLM-managed to direct installation: foo/servicemeshoperator3. " +
					"The subscription(s) are no longer managed by the Cluster Ingress Operator. " +
					"To take ownership, remove the 'ingress.operator.openshift.io/owned' annotation. " +
					"To uninstall the operator entirely, follow the procedure in the OpenShift documentation for deleting operators from a cluster.",
			},
		},
		{
			description: "no orphaned subscription warning when no CIO-owned subscriptions exist",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", false),
				},
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionFalse,
				Reason:  "IngressNotDegraded",
				Message: `The "default" ingress controller reports Degraded=False.`,
			},
		},
		// GatewayAPIManagementMode specific tests
		{
			// Unmanaged/foreign Gateway API CRDs are observable via the
			// ClusterOperator extension status and the takeover-blocking
			// TakeoverBlocked reason on the Ingress CR, but must never
			// set ClusterOperator Degraded: see
			// ingress_controller_gateway_api_unmanaged_crds and its alert.
			description: "management gate-on: unmanaged gateway api crds use the alert instead of degraded",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", false),
				},
				unmanagedGatewayAPICRDNames:     "notvalid.gateway.networking.k8s.io",
				gatewayAPIManagementModeEnabled: true,
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionFalse,
				Reason:  "IngressNotDegraded",
				Message: `The "default" ingress controller reports Degraded=False.`,
			},
		},
		{
			description: "default ingresscontroller degraded, unmanaged gateway api crds do not add to degraded when using GatewayAPIManagementMode",
			state: operatorState{
				IngressControllers: []operatorv1.IngressController{
					icWithStatus("default", true),
				},
				unmanagedGatewayAPICRDNames:     "notvalid.gateway.networking.k8s.io",
				gatewayAPIManagementModeEnabled: true,
			},
			expectCondition: configv1.ClusterOperatorStatusCondition{
				Type:    configv1.OperatorDegraded,
				Status:  configv1.ConditionTrue,
				Reason:  "IngressDegraded",
				Message: `The "default" ingress controller reports Degraded=True: dummy: dummy.`,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			actual := computeOperatorDegradedCondition(tc.state)
			if diff := cmp.Diff(actual, tc.expectCondition); diff != "" {
				t.Fatalf("actual condition differs from expected: %v", diff)
			}
		})
	}
}

func sub(name, pack, version string, cioOwned bool) operatorsv1alpha1.Subscription {
	subscription := operatorsv1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "foo",
		},
		Spec: &operatorsv1alpha1.SubscriptionSpec{
			Package: pack,
		},
		Status: operatorsv1alpha1.SubscriptionStatus{
			InstalledCSV: version,
		},
	}
	if cioOwned {
		subscription.Annotations = map[string]string{
			operatorcontroller.IngressOperatorOwnedAnnotation: "",
		}
	}
	return subscription
}

func Test_computeOperatorProgressingCondition_modeTransition(t *testing.T) {
	testCases := []struct {
		description       string
		modeTransition    operatorcontroller.TransitionState
		expectProgressing configv1.ConditionStatus
		expectInMessage   string
	}{
		{
			description:       "no mode transition",
			modeTransition:    operatorcontroller.TransitionState{},
			expectProgressing: configv1.ConditionFalse,
		},
		{
			description: "mode transition in progress to Unmanaged",
			modeTransition: operatorcontroller.TransitionState{
				InProgress: true,
				Target:     operatorv1.GatewayAPIManagementModeUnmanaged,
			},
			expectProgressing: configv1.ConditionTrue,
			expectInMessage:   "Transitioning Gateway API management mode to Unmanaged",
		},
		{
			description: "mode transition in progress to Managed",
			modeTransition: operatorcontroller.TransitionState{
				InProgress: true,
				Target:     operatorv1.GatewayAPIManagementModeManaged,
			},
			expectProgressing: configv1.ConditionTrue,
			expectInMessage:   "Transitioning Gateway API management mode to Managed",
		},
		{
			description: "mode transition with error still reports progressing",
			modeTransition: operatorcontroller.TransitionState{
				InProgress: true,
				Target:     operatorv1.GatewayAPIManagementModeUnmanaged,
				Error:      fmt.Errorf("some error"),
			},
			expectProgressing: configv1.ConditionTrue,
			expectInMessage:   "Failed to transition Gateway API management mode to Unmanaged, retrying: some error",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			ingresscontrollers := []operatorv1.IngressController{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "default"},
					Status: operatorv1.IngressControllerStatus{
						Conditions: []operatorv1.OperatorCondition{
							{
								Type:   operatorv1.OperatorStatusTypeAvailable,
								Status: operatorv1.ConditionTrue,
							},
						},
					},
				},
			}
			versions := []configv1.OperandVersion{
				{Name: OperatorVersionName, Version: "v1"},
				{Name: IngressControllerVersionName, Version: "ic-v1"},
				{Name: CanaryImageVersionName, Version: "c-v1"},
			}
			actual := computeOperatorProgressingCondition(
				ingresscontrollers, true,
				versions, versions,
				"v1", "ic-v1", "c-v1",
				tc.modeTransition,
			)
			if actual.Status != tc.expectProgressing {
				t.Errorf("expected status %q, got %q", tc.expectProgressing, actual.Status)
			}
			if tc.expectInMessage != "" {
				if !strings.Contains(actual.Message, tc.expectInMessage) {
					t.Errorf("expected message to contain %q, got %q", tc.expectInMessage, actual.Message)
				}
			}
		})
	}
}

func Test_isOrphanedOSSMSubscriptionCandidate(t *testing.T) {
	subscription := func(namespace, pkg string, owned bool) *operatorsv1alpha1.Subscription {
		s := &operatorsv1alpha1.Subscription{
			ObjectMeta: metav1.ObjectMeta{Name: "servicemeshoperator3", Namespace: namespace},
			Spec:       &operatorsv1alpha1.SubscriptionSpec{Package: pkg},
		}
		if owned {
			s.Annotations = map[string]string{operatorcontroller.IngressOperatorOwnedAnnotation: ""}
		}
		return s
	}
	ns, pkg := operatorcontroller.OpenshiftOperatorNamespace, operatorcontroller.ServiceMeshOperatorSubscriptionPackage
	testCases := []struct {
		name     string
		object   client.Object
		expected bool
	}{
		{name: "operator-owned OSSM subscription", object: subscription(ns, pkg, true), expected: true},
		{name: "OSSM subscription after the owned annotation is removed", object: subscription(ns, pkg, false), expected: true},
		{name: "OSSM subscription in another namespace", object: subscription("foo", pkg, true), expected: false},
		{name: "subscription for another package", object: subscription(ns, "sailoperator", true), expected: false},
		{name: "subscription without a spec", object: &operatorsv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}, expected: false},
		{name: "object that is not a subscription", object: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}, expected: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if actual := isOrphanedOSSMSubscriptionCandidate(tc.object); actual != tc.expected {
				t.Errorf("expected %t, got %t", tc.expected, actual)
			}
		})
	}
}
