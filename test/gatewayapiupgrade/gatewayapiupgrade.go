// Package gatewayapiupgrade holds the decision logic of the Gateway API
// Unmanaged upgrade e2e test, TestGatewayAPIUnmanagedUpgrade in test/e2e.
//
// That test runs in two phases in separate CI steps: setup on the cluster
// before the upgrade, and verify after the upgrade.  This package defines the
// state that setup records for verify and the checks that both phases apply to
// the objects that they read, so that the checks can be unit tested without a
// cluster.
package gatewayapiupgrade

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// StateVersion is the version of the State schema.
	StateVersion = 1

	// bundleVersionAnnotation is the annotation in which a Gateway API CRD
	// records the version of the Gateway API bundle that it belongs to.
	bundleVersionAnnotation = "gateway.networking.k8s.io/bundle-version"

	// conditionTypeCRDsManaged, conditionTypeCRDsPresent, and
	// conditionTypeCRDsCompliant are the Gateway API condition types that
	// the ingress operator reports on the operator Ingress object.
	conditionTypeCRDsManaged   = "GatewayAPICRDsManaged"
	conditionTypeCRDsPresent   = "GatewayAPICRDsPresent"
	conditionTypeCRDsCompliant = "GatewayAPICRDsCompliant"

	// reasonManagedByIngressOperator and reasonUnmanaged are the reasons of
	// the GatewayAPICRDsManaged condition in Managed and Unmanaged mode.
	reasonManagedByIngressOperator = "ManagedByIngressOperator"
	reasonUnmanaged                = "Unmanaged"

	// clusterVersionFailing is the ClusterVersion condition type that
	// reports a failure to apply the desired release.
	clusterVersionFailing configv1.ClusterStatusConditionType = "Failing"

	// operatorVersionName is the name of the ClusterOperator version entry
	// in which an operator reports the release version that it runs, by
	// ClusterVersion operator convention.
	operatorVersionName = "operator"
)

// State is what the setup phase records, before the upgrade, for the verify
// phase.
type State struct {
	// Version is the schema version of the state, StateVersion.
	Version int `json:"version"`
	// ClusterID is spec.clusterID of the ClusterVersion of the cluster on
	// which setup ran.
	ClusterID configv1.ClusterID `json:"clusterID"`
	// TargetReleaseImage is the release image that the upgrade is expected
	// to reach.
	TargetReleaseImage string `json:"targetReleaseImage"`
	// Source is the most recent ClusterVersion history entry when setup
	// ran: the completed update to the release that the cluster is
	// upgraded from.
	Source configv1.UpdateHistory `json:"source"`
	// HistoryLength is the length of the ClusterVersion history when setup
	// ran.
	HistoryLength int `json:"historyLength"`
	// IngressUID is the UID of the operator Ingress object.
	IngressUID types.UID `json:"ingressUID"`
	// IngressGeneration is the generation of the operator Ingress object
	// after setup set Unmanaged mode.
	IngressGeneration int64 `json:"ingressGeneration"`
	// OperatorImage is the image of the ingress operator when setup ran.
	// It is recorded for provenance and is not compared.
	OperatorImage string `json:"operatorImage"`
	// CRDs are all of the CRDs in the Gateway API group, by name, after
	// setup set Unmanaged mode.  Setup records them only after the ingress
	// operator of the source release reported its own CRDs as present and
	// compliant.
	CRDs map[string]CRDRecord `json:"crds"`
}

// CRDRecord records the parts of a CRD that Unmanaged mode must preserve.
type CRDRecord struct {
	// UID is the UID of the CRD.  A different UID means that the CRD was
	// deleted and created again.
	UID types.UID `json:"uid"`
	// ResourceVersion is the resource version of the CRD.
	ResourceVersion string `json:"resourceVersion"`
	// BundleVersion is the value of the bundle-version annotation.
	BundleVersion string `json:"bundleVersion"`
	// SpecSHA256 is the hex-encoded SHA-256 digest of the JSON encoding of
	// the CRD's spec.  A digest is recorded instead of the spec because
	// the state must stay small enough to share between CI steps.
	SpecSHA256 string `json:"specSHA256"`
	// Established is whether the CRD has the Established condition with
	// status True.
	Established bool `json:"established"`
}

// ReleaseImagesMatch reports whether a and b refer to the same release image,
// either because they are the same pull spec or because they have the same
// sha256 digest.
func ReleaseImagesMatch(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if a == b {
		return true
	}
	digestA, digestB := imageDigest(a), imageDigest(b)
	return len(digestA) != 0 && digestA == digestB
}

// imageDigest returns the sha256 digest of a pull spec that refers to an image
// by digest, or the empty string.
func imageDigest(pullSpec string) string {
	i := strings.LastIndex(pullSpec, "@")
	if i < 0 {
		return ""
	}
	if digest := pullSpec[i+1:]; strings.HasPrefix(digest, "sha256:") {
		return digest
	}
	return ""
}

// SourceReleaseProblems returns the reasons why cv does not show a settled
// cluster that has completed an update to a release other than target.  It
// returns nil if there are none.
func SourceReleaseProblems(cv *configv1.ClusterVersion, target string) []string {
	var problems []string
	if len(cv.Spec.ClusterID) == 0 {
		problems = append(problems, "ClusterVersion has no spec.clusterID")
	}
	if len(cv.Status.History) == 0 {
		return append(problems, "ClusterVersion has no update history")
	}
	latest := cv.Status.History[0]
	if latest.State != configv1.CompletedUpdate {
		problems = append(problems, fmt.Sprintf("the most recent ClusterVersion history entry, %s, is in state %q, not %q", describeHistory(latest), latest.State, configv1.CompletedUpdate))
	}
	if len(latest.Image) == 0 {
		problems = append(problems, "the most recent ClusterVersion history entry has no image")
	} else if !ReleaseImagesMatch(cv.Status.Desired.Image, latest.Image) {
		problems = append(problems, fmt.Sprintf("ClusterVersion status.desired.image is %q, not the image of the most recent history entry, %q", cv.Status.Desired.Image, latest.Image))
	}
	if ReleaseImagesMatch(latest.Image, target) {
		problems = append(problems, fmt.Sprintf("the cluster already runs the target release image %q, so an upgrade to it cannot be tested", target))
	}
	if cv.Status.ObservedGeneration != cv.Generation {
		problems = append(problems, fmt.Sprintf("ClusterVersion status.observedGeneration is %d, not generation %d", cv.Status.ObservedGeneration, cv.Generation))
	}
	return append(problems, clusterVersionConditionProblems(cv)...)
}

// UpgradeProblems returns the reasons why cv does not show that the cluster on
// which setup recorded state has completed exactly one update since then, from
// the recorded source release to the recorded target release, and is settled.
// It returns nil if there are none.
func UpgradeProblems(cv *configv1.ClusterVersion, state *State) []string {
	var problems []string
	if cv.Spec.ClusterID != state.ClusterID {
		problems = append(problems, fmt.Sprintf("ClusterVersion spec.clusterID is %q, not %q, which setup recorded before the upgrade; this is not the cluster that setup ran on", cv.Spec.ClusterID, state.ClusterID))
	}
	if cv.Status.ObservedGeneration != cv.Generation {
		problems = append(problems, fmt.Sprintf("ClusterVersion status.observedGeneration is %d, not generation %d", cv.Status.ObservedGeneration, cv.Generation))
	}
	if !ReleaseImagesMatch(cv.Status.Desired.Image, state.TargetReleaseImage) {
		problems = append(problems, fmt.Sprintf("ClusterVersion status.desired.image is %q, not the target release image %q", cv.Status.Desired.Image, state.TargetReleaseImage))
	}

	history := cv.Status.History
	if want := state.HistoryLength + 1; len(history) != want {
		problems = append(problems, fmt.Sprintf("ClusterVersion has %d history entries, not %d: exactly one update must follow the %d entries that setup recorded (entries: %s)", len(history), want, state.HistoryLength, describeHistories(history)))
	}
	if len(history) > 0 {
		latest := history[0]
		if latest.State != configv1.CompletedUpdate || !ReleaseImagesMatch(latest.Image, state.TargetReleaseImage) || latest.CompletionTime == nil {
			problems = append(problems, fmt.Sprintf("the most recent ClusterVersion history entry is %s, not a completed update to the target release image %q", describeHistory(latest), state.TargetReleaseImage))
		}
	}
	if len(history) > 1 {
		previous := history[1]
		if !sameHistoryEntry(previous, state.Source) || previous.State != configv1.CompletedUpdate {
			problems = append(problems, fmt.Sprintf("the ClusterVersion history entry before the most recent one is %s, not the completed source release that setup recorded, %s", describeHistory(previous), describeHistory(state.Source)))
		}
	}
	return append(problems, clusterVersionConditionProblems(cv)...)
}

// clusterVersionConditionProblems returns the reasons why the conditions of cv
// do not show a settled cluster.
func clusterVersionConditionProblems(cv *configv1.ClusterVersion) []string {
	var problems []string
	if c := findClusterOperatorCondition(cv.Status.Conditions, configv1.OperatorAvailable); c == nil || c.Status != configv1.ConditionTrue {
		problems = append(problems, fmt.Sprintf("ClusterVersion condition %s is %s, expected True", configv1.OperatorAvailable, describeClusterOperatorCondition(c)))
	}
	if c := findClusterOperatorCondition(cv.Status.Conditions, configv1.OperatorProgressing); c == nil || c.Status != configv1.ConditionFalse {
		problems = append(problems, fmt.Sprintf("ClusterVersion condition %s is %s, expected False", configv1.OperatorProgressing, describeClusterOperatorCondition(c)))
	}
	if c := findClusterOperatorCondition(cv.Status.Conditions, clusterVersionFailing); c != nil && c.Status == configv1.ConditionTrue {
		problems = append(problems, fmt.Sprintf("ClusterVersion condition %s is %s", clusterVersionFailing, describeClusterOperatorCondition(c)))
	}
	return problems
}

// ClusterOperatorProblems returns the reasons why co does not report that the
// operator runs version and is available, not progressing, and not degraded.
// It returns nil if there are none.
func ClusterOperatorProblems(co *configv1.ClusterOperator, version string) []string {
	var problems []string
	if len(version) == 0 {
		problems = append(problems, "the expected operator version is empty")
	}
	reported := ""
	for _, v := range co.Status.Versions {
		if v.Name == operatorVersionName {
			reported = v.Version
			break
		}
	}
	if reported != version {
		problems = append(problems, fmt.Sprintf("ClusterOperator %s reports %s version %q, not %q", co.Name, operatorVersionName, reported, version))
	}
	expected := []struct {
		conditionType configv1.ClusterStatusConditionType
		status        configv1.ConditionStatus
	}{
		{configv1.OperatorAvailable, configv1.ConditionTrue},
		{configv1.OperatorProgressing, configv1.ConditionFalse},
		{configv1.OperatorDegraded, configv1.ConditionFalse},
	}
	for _, e := range expected {
		if c := findClusterOperatorCondition(co.Status.Conditions, e.conditionType); c == nil || c.Status != e.status {
			problems = append(problems, fmt.Sprintf("ClusterOperator %s condition %s is %s, expected %s", co.Name, e.conditionType, describeClusterOperatorCondition(c), e.status))
		}
	}
	return problems
}

// ManagedProblems returns the reasons why ingress does not show Gateway API in
// Managed mode, with the ingress operator managing CRDs that are present and
// compliant, for the current generation.  It returns nil if there are none.
func ManagedProblems(ingress *operatorv1.Ingress) []string {
	var problems []string
	if mode := ingress.Spec.GatewayAPI.ManagementMode; len(mode) != 0 && mode != operatorv1.GatewayAPIManagementModeManaged {
		problems = append(problems, fmt.Sprintf("spec.gatewayAPI.managementMode is %q, expected %q or unset", mode, operatorv1.GatewayAPIManagementModeManaged))
	}
	problems = append(problems, conditionProblems(ingress, conditionTypeCRDsManaged, metav1.ConditionTrue, reasonManagedByIngressOperator)...)
	problems = append(problems, conditionProblems(ingress, conditionTypeCRDsPresent, metav1.ConditionTrue, "")...)
	return append(problems, conditionProblems(ingress, conditionTypeCRDsCompliant, metav1.ConditionTrue, "")...)
}

// UnmanagedProblems returns the reasons why ingress does not show Gateway API
// in Unmanaged mode, both as persisted in spec and as reported by the ingress
// operator for the current generation.  It returns nil if there are none.
func UnmanagedProblems(ingress *operatorv1.Ingress) []string {
	var problems []string
	if mode := ingress.Spec.GatewayAPI.ManagementMode; mode != operatorv1.GatewayAPIManagementModeUnmanaged {
		problems = append(problems, fmt.Sprintf("spec.gatewayAPI.managementMode is %q, expected %q", mode, operatorv1.GatewayAPIManagementModeUnmanaged))
	}
	return append(problems, conditionProblems(ingress, conditionTypeCRDsManaged, metav1.ConditionFalse, reasonUnmanaged)...)
}

// conditionProblems returns the reasons why ingress does not have a condition
// of the given type, status, and, if reason is not empty, reason that the
// ingress operator reported for the current generation.
func conditionProblems(ingress *operatorv1.Ingress, conditionType string, status metav1.ConditionStatus, reason string) []string {
	c := meta.FindStatusCondition(ingress.Status.Conditions, conditionType)
	if c == nil {
		return []string{fmt.Sprintf("status.conditions has no %s condition", conditionType)}
	}
	var problems []string
	if c.ObservedGeneration != ingress.Generation {
		problems = append(problems, fmt.Sprintf("%s condition has observedGeneration %d, not generation %d", conditionType, c.ObservedGeneration, ingress.Generation))
	}
	if c.Status != status || (len(reason) != 0 && c.Reason != reason) {
		want := string(status)
		if len(reason) != 0 {
			want += " with reason " + reason
		}
		problems = append(problems, fmt.Sprintf("%s condition is %s with reason %s (message: %q), expected %s", conditionType, c.Status, c.Reason, c.Message, want))
	}
	return problems
}

// NewCRDRecord returns the record of crd.
func NewCRDRecord(crd *apiextensionsv1.CustomResourceDefinition) (CRDRecord, error) {
	spec, err := json.Marshal(crd.Spec)
	if err != nil {
		return CRDRecord{}, fmt.Errorf("failed to encode the spec of CRD %s: %w", crd.Name, err)
	}
	digest := sha256.Sum256(spec)
	return CRDRecord{
		UID:             crd.UID,
		ResourceVersion: crd.ResourceVersion,
		BundleVersion:   crd.Annotations[bundleVersionAnnotation],
		SpecSHA256:      hex.EncodeToString(digest[:]),
		Established:     crdEstablished(crd),
	}, nil
}

// RecordCRDs returns the records of crds, by name.
func RecordCRDs(crds []apiextensionsv1.CustomResourceDefinition) (map[string]CRDRecord, error) {
	records := map[string]CRDRecord{}
	for i := range crds {
		record, err := NewCRDRecord(&crds[i])
		if err != nil {
			return nil, err
		}
		records[crds[i].Name] = record
	}
	return records, nil
}

// CRDRecordProblems returns the reasons why records is not a non-empty set of
// complete records of Established CRDs.  It returns nil if there are none.
func CRDRecordProblems(records map[string]CRDRecord) []string {
	if len(records) == 0 {
		return []string{"no Gateway API CRDs are recorded"}
	}
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(records)) {
		record := records[name]
		switch {
		case len(record.UID) == 0 || len(record.SpecSHA256) == 0:
			problems = append(problems, fmt.Sprintf("CRD %s has an incomplete record", name))
		case !record.Established:
			problems = append(problems, fmt.Sprintf("CRD %s is not Established", name))
		}
	}
	return problems
}

// MissingCRDNames returns the names in names that records does not have.
func MissingCRDNames(records map[string]CRDRecord, names []string) []string {
	var missing []string
	for _, name := range names {
		if _, ok := records[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

// CompareCRDs compares the CRD records from before and after the upgrade.
// failures lists changes that must not happen while Gateway API is Unmanaged:
// a recorded CRD was deleted, created again, given a different spec or
// bundle-version, or stopped being Established, or a CRD was created in the
// group.  writes lists CRDs whose resource version changed without such a
// change; the API server can make such writes, so they are informational.
func CompareCRDs(before, after map[string]CRDRecord) (failures, writes []string) {
	for _, name := range slices.Sorted(maps.Keys(before)) {
		old := before[name]
		current, ok := after[name]
		if !ok {
			failures = append(failures, fmt.Sprintf("CRD %s was deleted during the upgrade", name))
			continue
		}
		if current.UID != old.UID {
			failures = append(failures, fmt.Sprintf("CRD %s was deleted and created again during the upgrade (uid %s, now %s)", name, old.UID, current.UID))
			continue
		}
		changed := false
		if current.BundleVersion != old.BundleVersion {
			failures = append(failures, fmt.Sprintf("CRD %s annotation %s changed during the upgrade from %q to %q", name, bundleVersionAnnotation, old.BundleVersion, current.BundleVersion))
			changed = true
		}
		if current.SpecSHA256 != old.SpecSHA256 {
			failures = append(failures, fmt.Sprintf("CRD %s spec changed during the upgrade (spec sha256 %s, now %s)", name, old.SpecSHA256, current.SpecSHA256))
			changed = true
		}
		if old.Established && !current.Established {
			failures = append(failures, fmt.Sprintf("CRD %s was Established before the upgrade but is not Established after it", name))
			changed = true
		}
		if !changed && current.ResourceVersion != old.ResourceVersion {
			writes = append(writes, fmt.Sprintf("CRD %s resourceVersion changed from %s to %s without a change to its uid, spec, bundle-version, or Established condition", name, old.ResourceVersion, current.ResourceVersion))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[name]; !ok {
			failures = append(failures, fmt.Sprintf("CRD %s was created during the upgrade (uid %s, %s %q)", name, after[name].UID, bundleVersionAnnotation, after[name].BundleVersion))
		}
	}
	return failures, writes
}

// Validate returns the reasons why the verify phase cannot use state, or nil
// if there are none.
func (s *State) Validate() []string {
	var problems []string
	if s.Version != StateVersion {
		problems = append(problems, fmt.Sprintf("state version is %d, expected %d", s.Version, StateVersion))
	}
	if len(s.ClusterID) == 0 {
		problems = append(problems, "state has no cluster ID")
	}
	if len(s.TargetReleaseImage) == 0 {
		problems = append(problems, "state has no target release image")
	}
	if len(s.Source.Image) == 0 || s.Source.State != configv1.CompletedUpdate {
		problems = append(problems, fmt.Sprintf("state does not record a completed source release: %s", describeHistory(s.Source)))
	}
	if s.HistoryLength < 1 {
		problems = append(problems, fmt.Sprintf("state records %d ClusterVersion history entries, expected at least 1", s.HistoryLength))
	}
	if len(s.IngressUID) == 0 {
		problems = append(problems, "state has no Ingress UID")
	}
	return append(problems, CRDRecordProblems(s.CRDs)...)
}

// WriteState writes state as JSON to a new file at path.  It fails if the file
// exists, so that a state file from an earlier run is never reused.
func WriteState(path string, state *State) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode state: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("failed to create state file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(fmt.Errorf("failed to write state file %s: %w", path, err), f.Close(), os.Remove(path))
	}
	if err := f.Close(); err != nil {
		return errors.Join(fmt.Errorf("failed to close state file %s: %w", path, err), os.Remove(path))
	}
	return nil
}

// ReadState reads the state that WriteState wrote to path.  It rejects unknown
// fields so that a state file in another format is not misread.
func ReadState(path string) (*State, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	state := &State{}
	if err := decoder.Decode(state); err != nil {
		return nil, fmt.Errorf("failed to decode state file %s: %w", path, err)
	}
	return state, nil
}

// crdEstablished reports whether crd has the Established condition with status
// True.
func crdEstablished(crd *apiextensionsv1.CustomResourceDefinition) bool {
	for _, c := range crd.Status.Conditions {
		if c.Type == apiextensionsv1.Established {
			return c.Status == apiextensionsv1.ConditionTrue
		}
	}
	return false
}

// sameHistoryEntry reports whether a and b are the same ClusterVersion history
// entry, which is identified by its release and its start time.  The API
// serializes the start time with a precision of seconds.
func sameHistoryEntry(a, b configv1.UpdateHistory) bool {
	return a.Image == b.Image && a.Version == b.Version && a.StartedTime.Unix() == b.StartedTime.Unix()
}

func findClusterOperatorCondition(conditions []configv1.ClusterOperatorStatusCondition, conditionType configv1.ClusterStatusConditionType) *configv1.ClusterOperatorStatusCondition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func describeClusterOperatorCondition(c *configv1.ClusterOperatorStatusCondition) string {
	if c == nil {
		return "missing"
	}
	return fmt.Sprintf("%s with reason %s (message: %q)", c.Status, c.Reason, c.Message)
}

func describeHistory(h configv1.UpdateHistory) string {
	return fmt.Sprintf("{version: %q, image: %q, state: %q, startedTime: %s}", h.Version, h.Image, h.State, h.StartedTime.UTC().Format("2006-01-02T15:04:05Z"))
}

func describeHistories(history []configv1.UpdateHistory) string {
	descriptions := make([]string, 0, len(history))
	for _, h := range history {
		descriptions = append(descriptions, describeHistory(h))
	}
	return "[" + strings.Join(descriptions, ", ") + "]"
}
