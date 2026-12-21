//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	operatorv1 "github.com/openshift/api/operator/v1"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	"github.com/openshift/cluster-ingress-operator/test/gatewayapiupgrade"

	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// gatewayAPIUnmanagedUpgradePhaseEnv selects the phase of
	// TestGatewayAPIUnmanagedUpgrade to run.  The Makefile
	// gatewayapi-unmanaged-upgrade-setup and gatewayapi-unmanaged-upgrade-verify
	// targets set it.
	gatewayAPIUnmanagedUpgradePhaseEnv = "GATEWAYAPI_UNMANAGED_UPGRADE_PHASE"
	// gatewayAPIUnmanagedUpgradeStateFileEnv is the path of the file in which
	// the setup phase records state for the verify phase.  In CI, the file is
	// in SHARED_DIR so that it passes from the setup step to the verify step.
	gatewayAPIUnmanagedUpgradeStateFileEnv = "GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE"
	// gatewayAPIUnmanagedUpgradeTargetEnv is the release image that the
	// upgrade driver upgrades the cluster to.
	gatewayAPIUnmanagedUpgradeTargetEnv = "GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE"

	gatewayAPIUnmanagedUpgradePhaseSetup  = "setup"
	gatewayAPIUnmanagedUpgradePhaseVerify = "verify"

	// ingressCRDName is the name of the CRD of the operator Ingress object.
	ingressCRDName = "ingresses.operator.openshift.io"

	gatewayAPIUnmanagedUpgradePollInterval = 5 * time.Second
)

// TestGatewayAPIUnmanagedUpgrade verifies that Gateway API Unmanaged mode, and
// the Gateway API CRDs that Unmanaged mode leaves to the cluster administrator,
// are preserved when the cluster is upgraded.
//
// The test runs in two phases, in separate CI steps before and after the step
// that upgrades the cluster:
//
//   - setup (make gatewayapi-unmanaged-upgrade-setup) requires Gateway API in
//     Managed mode, sets Unmanaged mode, waits for the ingress operator to
//     apply and report it, and records the source release and the Gateway API
//     CRDs in the state file.
//
//   - verify (make gatewayapi-unmanaged-upgrade-verify) requires the cluster to
//     have completed the upgrade from the recorded source release to the
//     target release image, and only then checks that Unmanaged mode is still
//     persisted and reported and that the Gateway API CRDs were not changed.
//
// Without GATEWAYAPI_UNMANAGED_UPGRADE_PHASE, the test skips, so it does not
// run with the other e2e tests.  With a phase selected, it never skips: a
// missing prerequisite, setup state, or upgrade fails the test.
//
// Neither phase restores Managed mode.  Setup must leave Unmanaged mode in
// place for the upgrade, verify only reads the cluster, and the CI cluster is
// discarded after the job.
func TestGatewayAPIUnmanagedUpgrade(t *testing.T) {
	switch phase := os.Getenv(gatewayAPIUnmanagedUpgradePhaseEnv); phase {
	case "":
		t.Skipf("skipping: set %s to %q or %q to run a phase of the Gateway API Unmanaged upgrade test (make gatewayapi-unmanaged-upgrade-setup or make gatewayapi-unmanaged-upgrade-verify)",
			gatewayAPIUnmanagedUpgradePhaseEnv, gatewayAPIUnmanagedUpgradePhaseSetup, gatewayAPIUnmanagedUpgradePhaseVerify)
	case gatewayAPIUnmanagedUpgradePhaseSetup:
		testGatewayAPIUnmanagedUpgradeSetup(t)
	case gatewayAPIUnmanagedUpgradePhaseVerify:
		testGatewayAPIUnmanagedUpgradeVerify(t)
	default:
		t.Fatalf("%s is %q, expected %q or %q", gatewayAPIUnmanagedUpgradePhaseEnv, phase, gatewayAPIUnmanagedUpgradePhaseSetup, gatewayAPIUnmanagedUpgradePhaseVerify)
	}
}

// testGatewayAPIUnmanagedUpgradeSetup sets Unmanaged mode on the cluster before
// the upgrade and records the state that the verify phase compares with.
func testGatewayAPIUnmanagedUpgradeSetup(t *testing.T) {
	ctx := t.Context()
	stateFile, target := gatewayAPIUnmanagedUpgradeConfig(t)

	if _, err := os.Stat(stateFile); err == nil {
		t.Fatalf("state file %s already exists; setup must run exactly once, before the upgrade", stateFile)
	} else if !os.IsNotExist(err) {
		t.Fatalf("failed to check state file %s: %v", stateFile, err)
	}

	t.Logf("Checking that the cluster supports Gateway API management mode before the upgrade")
	if problems := gatewayAPIManagementModeSupportProblems(t); len(problems) > 0 {
		t.Fatalf("the cluster does not support Gateway API management mode before the upgrade:\n%s", strings.Join(problems, "\n"))
	}

	t.Logf("Checking that the cluster runs a completed source release other than the target %s", target)
	cv := &configv1.ClusterVersion{}
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, 5*time.Minute, "the cluster did not report a settled source release", func(ctx context.Context) []string {
		if err := kclient.Get(ctx, types.NamespacedName{Name: "version"}, cv); err != nil {
			return []string{"failed to get ClusterVersion: " + err.Error()}
		}
		return gatewayapiupgrade.SourceReleaseProblems(cv, target)
	})
	source := cv.Status.History[0]
	t.Logf("Source release: version %s, image %s", source.Version, source.Image)

	t.Logf("Waiting for Gateway API to be Managed with the CRDs present and compliant")
	ingress := &operatorv1.Ingress{}
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, 5*time.Minute, "Gateway API was not Managed with the CRDs present and compliant", gatewayAPIUnmanagedUpgradeIngressCheck(ingress, gatewayapiupgrade.ManagedProblems))

	t.Logf("Setting Gateway API management mode to Unmanaged")
	setGatewayAPIManagementMode(ctx, t, operatorv1.GatewayAPIManagementModeUnmanaged)

	t.Logf("Waiting for Unmanaged mode to be persisted and reported by the ingress operator")
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, 3*time.Minute, "Unmanaged mode was not persisted and reported", gatewayAPIUnmanagedUpgradeIngressCheck(ingress, gatewayapiupgrade.UnmanagedProblems))

	t.Logf("Waiting for the ingress operator to remove the Gateway API CRD admission policy")
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, 2*time.Minute, "the Gateway API CRD admission policy was not removed in Unmanaged mode", gatewayAPICRDAdmissionPolicyProblems)

	t.Logf("Waiting for the ingress ClusterOperator to settle")
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, 5*time.Minute, "the ingress ClusterOperator did not settle", gatewayAPIUnmanagedUpgradeClusterOperatorCheck(cv.Status.Desired.Version))

	// The CRDs to preserve are all of the CRDs in the Gateway API group once
	// the ingress operator of the source release has reported its own CRDs as
	// present and compliant.  They are not required to match crdNames, which
	// lists the CRDs that the operator built from this source tree, the
	// target, installs.
	t.Logf("Recording the Gateway API CRDs before the upgrade")
	crds, err := recordGatewayAPICRDs(t, ctx, time.Minute, gatewayapiupgrade.CRDRecordProblems, "before-upgrade")
	if err != nil {
		t.Fatalf("failed to record the Gateway API CRDs that the source release installed: %v", err)
	}
	if missing := gatewayapiupgrade.MissingCRDNames(crds, crdNames); len(missing) > 0 {
		t.Logf("The source release does not install these Gateway API CRDs that the target installs in Managed mode: %s. Verify fails if the upgrade creates them while Gateway API is Unmanaged.", strings.Join(missing, ", "))
	}
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, time.Minute, "Unmanaged mode was not persisted and reported", gatewayAPIUnmanagedUpgradeIngressCheck(ingress, gatewayapiupgrade.UnmanagedProblems))
	operatorImage, err := getIngressOperatorDeploymentImage(t, kclient, time.Minute)
	require.NoError(t, err, "failed to get the ingress operator image")

	state := &gatewayapiupgrade.State{
		Version:            gatewayapiupgrade.StateVersion,
		ClusterID:          cv.Spec.ClusterID,
		TargetReleaseImage: target,
		Source:             source,
		HistoryLength:      len(cv.Status.History),
		IngressUID:         ingress.UID,
		IngressGeneration:  ingress.Generation,
		OperatorImage:      operatorImage,
		CRDs:               crds,
	}
	if problems := state.Validate(); len(problems) > 0 {
		t.Fatalf("setup recorded incomplete state:\n%s", strings.Join(problems, "\n"))
	}
	writeGatewayAPIUnmanagedUpgradeArtifact(t, "gatewayapi-unmanaged-upgrade-setup-state.json", state)
	require.NoError(t, gatewayapiupgrade.WriteState(stateFile, state), "failed to write the state for the verify phase")

	t.Logf("Gateway API is Unmanaged on source release %s with ingress operator image %s; recorded %d Gateway API CRDs in %s",
		source.Version, operatorImage, len(crds), stateFile)
}

// testGatewayAPIUnmanagedUpgradeVerify checks, after the upgrade and without
// writing to the cluster, that Unmanaged mode and the Gateway API CRDs that
// setup recorded were preserved.
func testGatewayAPIUnmanagedUpgradeVerify(t *testing.T) {
	ctx := t.Context()
	stateFile, target := gatewayAPIUnmanagedUpgradeConfig(t)

	state, err := gatewayapiupgrade.ReadState(stateFile)
	if err != nil {
		t.Fatalf("failed to read the state that the setup phase records; setup must run and pass on the cluster before the upgrade: %v", err)
	}
	if problems := state.Validate(); len(problems) > 0 {
		t.Fatalf("the state in %s is incomplete:\n%s", stateFile, strings.Join(problems, "\n"))
	}
	if !gatewayapiupgrade.ReleaseImagesMatch(state.TargetReleaseImage, target) {
		t.Fatalf("setup expected the upgrade to reach %s, but verify expects %s", state.TargetReleaseImage, target)
	}

	t.Logf("Waiting for the upgrade from %s to %s to be complete", state.Source.Image, target)
	cv := &configv1.ClusterVersion{}
	waitForGatewayAPIUnmanagedUpgradeCheck(t, ctx, 10*time.Minute, "the cluster did not complete the upgrade to the target release", func(ctx context.Context) []string {
		if err := kclient.Get(ctx, types.NamespacedName{Name: "version"}, cv); err != nil {
			return []string{"failed to get ClusterVersion: " + err.Error()}
		}
		return gatewayapiupgrade.UpgradeProblems(cv, state)
	})
	targetVersion := cv.Status.Desired.Version
	t.Logf("The cluster completed the upgrade from %s to %s", state.Source.Version, targetVersion)

	// Every check below runs only after the cluster has completed the upgrade
	// to the exact target.  The checks report failures and continue, so that
	// one failure does not hide another.
	t.Logf("Waiting for the ingress ClusterOperator to report the target version")
	if err := pollGatewayAPIUnmanagedUpgradeCheck(ctx, 5*time.Minute, gatewayAPIUnmanagedUpgradeClusterOperatorCheck(targetVersion)); err != nil {
		t.Errorf("the ingress ClusterOperator did not settle at the target version: %v", err)
	}
	operatorImage, err := getIngressOperatorDeploymentImage(t, kclient, time.Minute)
	if err != nil {
		t.Errorf("failed to get the ingress operator image: %v", err)
	}

	t.Logf("Checking that the cluster still supports Gateway API management mode")
	if problems := gatewayAPIManagementModeSupportProblems(t); len(problems) > 0 {
		t.Errorf("the cluster does not support Gateway API management mode after the upgrade:\n%s", strings.Join(problems, "\n"))
	}

	t.Logf("Checking that Gateway API management mode is still Unmanaged and reported as Unmanaged")
	ingress := &operatorv1.Ingress{}
	if err := pollGatewayAPIUnmanagedUpgradeCheck(ctx, 2*time.Minute, gatewayAPIUnmanagedUpgradeIngressCheck(ingress, gatewayapiupgrade.UnmanagedProblems)); err != nil {
		t.Errorf("Gateway API Unmanaged mode was not preserved across the upgrade: %v", err)
	}
	if len(ingress.UID) != 0 && ingress.UID != state.IngressUID {
		t.Errorf("Ingress %s was deleted and created again during the upgrade (uid %s, now %s)", ingressCRName, state.IngressUID, ingress.UID)
	}
	if len(ingress.UID) != 0 && ingress.Generation != state.IngressGeneration {
		t.Logf("Ingress %s generation changed during the upgrade from %d to %d; its spec was written, but it is still Unmanaged", ingressCRName, state.IngressGeneration, ingress.Generation)
	}

	t.Logf("Checking that the Gateway API CRD admission policy was not reinstated")
	if problems := gatewayAPICRDAdmissionPolicyProblems(ctx); len(problems) > 0 {
		t.Errorf("Gateway API CRD admission policy is present in Unmanaged mode after the upgrade:\n%s", strings.Join(problems, "\n"))
	}

	t.Logf("Comparing the Gateway API CRDs with the CRDs recorded before the upgrade")
	var failures, writes []string
	if after, err := recordGatewayAPICRDs(t, ctx, time.Minute, nil, "after-upgrade"); err != nil {
		t.Errorf("failed to record the Gateway API CRDs after the upgrade: %v", err)
	} else {
		failures, writes = gatewayapiupgrade.CompareCRDs(state.CRDs, after)
	}
	for _, write := range writes {
		t.Logf("%s", write)
	}
	for _, failure := range failures {
		t.Errorf("%s", failure)
	}

	writeGatewayAPIUnmanagedUpgradeArtifact(t, "gatewayapi-unmanaged-upgrade-verify-summary.json", map[string]interface{}{
		"clusterID":             state.ClusterID,
		"sourceRelease":         state.Source,
		"targetReleaseImage":    target,
		"targetVersion":         targetVersion,
		"sourceOperatorImage":   state.OperatorImage,
		"targetOperatorImage":   operatorImage,
		"ingressGeneration":     ingress.Generation,
		"crdFailures":           failures,
		"crdWritesWithoutDrift": writes,
	})
	t.Logf("Upgrade from %s (ingress operator image %s) to %s (ingress operator image %s) checked", state.Source.Version, state.OperatorImage, targetVersion, operatorImage)
}

// gatewayAPIUnmanagedUpgradeConfig returns the state file path and the target
// release image, failing the test if either is not set.
func gatewayAPIUnmanagedUpgradeConfig(t *testing.T) (string, string) {
	t.Helper()
	stateFile := os.Getenv(gatewayAPIUnmanagedUpgradeStateFileEnv)
	if len(stateFile) == 0 {
		t.Fatalf("%s must be set to the path of the state file that the setup phase writes and the verify phase reads", gatewayAPIUnmanagedUpgradeStateFileEnv)
	}
	target := os.Getenv(gatewayAPIUnmanagedUpgradeTargetEnv)
	if len(target) == 0 {
		t.Fatalf("%s must be set to the release image that the cluster is upgraded to", gatewayAPIUnmanagedUpgradeTargetEnv)
	}
	return stateFile, target
}

// gatewayAPIManagementModeSupportProblems returns the reasons why the cluster
// does not have the GatewayAPIManagementMode feature gate and the operator
// Ingress CRD, or nil if there are none.
func gatewayAPIManagementModeSupportProblems(t *testing.T) []string {
	t.Helper()
	var problems []string
	if enabled, err := isFeatureGateEnabled(features.FeatureGateGatewayAPIManagementMode); err != nil {
		problems = append(problems, fmt.Sprintf("failed to check the %s feature gate: %v", features.FeatureGateGatewayAPIManagementMode, err))
	} else if !enabled {
		problems = append(problems, fmt.Sprintf("the %s feature gate is not enabled", features.FeatureGateGatewayAPIManagementMode))
	}
	if exists, err := crdExists(t, apiExtensionClient, ingressCRDName); err != nil {
		problems = append(problems, fmt.Sprintf("failed to check CRD %s: %v", ingressCRDName, err))
	} else if !exists {
		problems = append(problems, fmt.Sprintf("CRD %s does not exist", ingressCRDName))
	}
	return problems
}

// pollGatewayAPIUnmanagedUpgradeCheck polls check until it returns no
// problems.  If timeout expires first, it returns an error with the last
// problems.
func pollGatewayAPIUnmanagedUpgradeCheck(ctx context.Context, timeout time.Duration, check func(context.Context) []string) error {
	var problems []string
	err := wait.PollUntilContextTimeout(ctx, gatewayAPIUnmanagedUpgradePollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		problems = check(ctx)
		return len(problems) == 0, nil
	})
	if err != nil {
		return fmt.Errorf("not satisfied within %s: %w\n%s", timeout, err, strings.Join(problems, "\n"))
	}
	return nil
}

// waitForGatewayAPIUnmanagedUpgradeCheck polls check until it returns no
// problems, and fails the test with the last problems if timeout expires.
func waitForGatewayAPIUnmanagedUpgradeCheck(t *testing.T, ctx context.Context, timeout time.Duration, failure string, check func(context.Context) []string) {
	t.Helper()
	if err := pollGatewayAPIUnmanagedUpgradeCheck(ctx, timeout, check); err != nil {
		t.Fatalf("%s: %v", failure, err)
	}
}

// gatewayAPIUnmanagedUpgradeIngressCheck returns a check that reads the
// operator Ingress object into ingress and returns the problems that check
// reports with it.
func gatewayAPIUnmanagedUpgradeIngressCheck(ingress *operatorv1.Ingress, check func(*operatorv1.Ingress) []string) func(context.Context) []string {
	return func(ctx context.Context) []string {
		if err := kclient.Get(ctx, types.NamespacedName{Name: ingressCRName}, ingress); err != nil {
			return []string{"failed to get Ingress " + ingressCRName + ": " + err.Error()}
		}
		return check(ingress)
	}
}

// gatewayAPIUnmanagedUpgradeClusterOperatorCheck returns a check that the
// ingress ClusterOperator reports version and is available, not progressing,
// and not degraded.
func gatewayAPIUnmanagedUpgradeClusterOperatorCheck(version string) func(context.Context) []string {
	return func(ctx context.Context) []string {
		co := &configv1.ClusterOperator{}
		if err := kclient.Get(ctx, operatorcontroller.IngressClusterOperatorName(), co); err != nil {
			return []string{"failed to get the ingress ClusterOperator: " + err.Error()}
		}
		return gatewayapiupgrade.ClusterOperatorProblems(co, version)
	}
}

// gatewayAPICRDAdmissionPolicyProblems returns the reasons why the Gateway API
// CRD admission policy or its binding is not absent.
func gatewayAPICRDAdmissionPolicyProblems(ctx context.Context) []string {
	var problems []string
	for _, policy := range []struct {
		kind string
		obj  client.Object
	}{
		{"ValidatingAdmissionPolicy", &admissionregistrationv1.ValidatingAdmissionPolicy{}},
		{"ValidatingAdmissionPolicyBinding", &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}},
	} {
		err := kclient.Get(ctx, types.NamespacedName{Name: gwapiCRDVAPName}, policy.obj)
		switch {
		case errors.IsNotFound(err):
		case err != nil:
			problems = append(problems, "failed to get "+policy.kind+" "+gwapiCRDVAPName+": "+err.Error())
		default:
			problems = append(problems, policy.kind+" "+gwapiCRDVAPName+" exists")
		}
	}
	return problems
}

// recordGatewayAPICRDs lists the CRDs until a single list succeeds and, if check
// is not nil, check reports no problems with the records of the CRDs in the
// Gateway API group.  It returns those records and saves the CRDs as an
// artifact with artifactSuffix.
func recordGatewayAPICRDs(t *testing.T, ctx context.Context, timeout time.Duration, check func(map[string]gatewayapiupgrade.CRDRecord) []string, artifactSuffix string) (map[string]gatewayapiupgrade.CRDRecord, error) {
	t.Helper()
	var records map[string]gatewayapiupgrade.CRDRecord
	var crds []apiextensionsv1.CustomResourceDefinition
	err := pollGatewayAPIUnmanagedUpgradeCheck(ctx, timeout, func(ctx context.Context) []string {
		list := &apiextensionsv1.CustomResourceDefinitionList{}
		if err := kclient.List(ctx, list); err != nil {
			return []string{"failed to list CRDs: " + err.Error()}
		}
		crds = nil
		for i := range list.Items {
			if list.Items[i].Spec.Group == gatewayapiv1.GroupName {
				crds = append(crds, list.Items[i])
			}
		}
		var err error
		if records, err = gatewayapiupgrade.RecordCRDs(crds); err != nil {
			return []string{err.Error()}
		}
		if check == nil {
			return nil
		}
		return check(records)
	})
	// The CRDs are saved even if check failed, to help diagnose the failure.
	writeGatewayAPIUnmanagedUpgradeArtifact(t, "gatewayapi-unmanaged-upgrade-crds-"+artifactSuffix+".json", crds)
	if err != nil {
		return nil, err
	}
	return records, nil
}

// writeGatewayAPIUnmanagedUpgradeArtifact writes v as JSON to name in
// ARTIFACT_DIR, if ARTIFACT_DIR is set.  Artifacts are diagnostic, so a failure
// to write one is logged and does not fail the test.
func writeGatewayAPIUnmanagedUpgradeArtifact(t *testing.T, name string, v interface{}) {
	t.Helper()
	dir := os.Getenv("ARTIFACT_DIR")
	if len(dir) == 0 {
		return
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, name), data, 0o644)
	}
	if err != nil {
		t.Logf("failed to write artifact %s: %v", name, err)
	}
}
