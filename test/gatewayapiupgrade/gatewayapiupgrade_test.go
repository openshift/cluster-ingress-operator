package gatewayapiupgrade

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	sourceImage = "registry.example.com/ci/release@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	targetImage = "registry.example.com/ci/release@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

var (
	installTime  = metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	installDone  = metav1.NewTime(time.Date(2026, 12, 1, 10, 40, 0, 0, time.UTC))
	upgradeStart = metav1.NewTime(time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
	upgradeDone  = metav1.NewTime(time.Date(2026, 12, 1, 11, 45, 0, 0, time.UTC))
)

func sourceEntry() configv1.UpdateHistory {
	return configv1.UpdateHistory{State: configv1.CompletedUpdate, StartedTime: installTime, CompletionTime: &installDone, Version: "5.2.0-0.ci-source", Image: sourceImage}
}

func targetEntry() configv1.UpdateHistory {
	return configv1.UpdateHistory{State: configv1.CompletedUpdate, StartedTime: upgradeStart, CompletionTime: &upgradeDone, Version: "5.2.0-0.ci-target", Image: targetImage}
}

func settledConditions() []configv1.ClusterOperatorStatusCondition {
	return []configv1.ClusterOperatorStatusCondition{
		{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue},
		{Type: configv1.OperatorProgressing, Status: configv1.ConditionFalse},
		{Type: clusterVersionFailing, Status: configv1.ConditionFalse},
	}
}

func clusterVersion(desired string, history ...configv1.UpdateHistory) *configv1.ClusterVersion {
	return &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "version", Generation: 2},
		Spec:       configv1.ClusterVersionSpec{ClusterID: "cluster-a"},
		Status: configv1.ClusterVersionStatus{
			ObservedGeneration: 2,
			Desired:            configv1.Release{Image: desired},
			History:            history,
			Conditions:         settledConditions(),
		},
	}
}

func setupState() *State {
	return &State{
		Version:            StateVersion,
		ClusterID:          "cluster-a",
		TargetReleaseImage: targetImage,
		Source:             sourceEntry(),
		HistoryLength:      1,
		IngressUID:         "ingress-uid",
		IngressGeneration:  2,
		CRDs: map[string]CRDRecord{
			"gateways.gateway.networking.k8s.io": {UID: "uid-gateways", ResourceVersion: "10", BundleVersion: "v1.4.0", SpecSHA256: "aaaa", Established: true},
		},
	}
}

func setCVCondition(cv *configv1.ClusterVersion, conditionType configv1.ClusterStatusConditionType, status configv1.ConditionStatus) {
	for i := range cv.Status.Conditions {
		if cv.Status.Conditions[i].Type == conditionType {
			cv.Status.Conditions[i].Status = status
			return
		}
	}
	cv.Status.Conditions = append(cv.Status.Conditions, configv1.ClusterOperatorStatusCondition{Type: conditionType, Status: status})
}

// assertProblems asserts that problems is empty when want is empty, and
// otherwise that some problem contains want.
func assertProblems(t *testing.T, problems []string, want string) {
	t.Helper()
	if len(want) == 0 {
		assert.Empty(t, problems)
		return
	}
	for _, problem := range problems {
		if strings.Contains(problem, want) {
			return
		}
	}
	t.Errorf("expected a problem containing %q, got %q", want, problems)
}

func Test_ReleaseImagesMatch(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "same pull spec", a: targetImage, b: targetImage, want: true},
		{name: "same digest in different repositories", a: targetImage, b: "quay.example.com/other/release@sha256:2222222222222222222222222222222222222222222222222222222222222222", want: true},
		{name: "different digests", a: sourceImage, b: targetImage, want: false},
		{name: "same tag", a: "registry.example.com/ci/release:latest", b: "registry.example.com/ci/release:latest", want: true},
		{name: "tag and digest", a: "registry.example.com/ci/release:latest", b: targetImage, want: false},
		{name: "tag and digest with the same digest", a: "registry.example.com/ci/release:latest@sha256:2222222222222222222222222222222222222222222222222222222222222222", b: targetImage, want: true},
		{name: "same non-sha256 digest in different repositories", a: "registry.example.com/a/release@sha512:abcd", b: "registry.example.com/b/release@sha512:abcd", want: false},
		{name: "empty", a: "", b: "", want: false},
		{name: "one empty", a: targetImage, b: "", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ReleaseImagesMatch(tc.a, tc.b))
		})
	}
}

func Test_SourceReleaseProblems(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*configv1.ClusterVersion)
		want   string
	}{
		{name: "settled install of the source release", mutate: func(*configv1.ClusterVersion) {}},
		{
			name:   "no cluster ID",
			mutate: func(cv *configv1.ClusterVersion) { cv.Spec.ClusterID = "" },
			want:   "no spec.clusterID",
		},
		{
			name:   "no history",
			mutate: func(cv *configv1.ClusterVersion) { cv.Status.History = nil },
			want:   "no update history",
		},
		{
			name:   "install still in progress",
			mutate: func(cv *configv1.ClusterVersion) { cv.Status.History[0].State = configv1.PartialUpdate },
			want:   `in state "Partial"`,
		},
		{
			name:   "history entry without image",
			mutate: func(cv *configv1.ClusterVersion) { cv.Status.History[0].Image = "" },
			want:   "most recent ClusterVersion history entry has no image",
		},
		{
			name:   "update to another release requested",
			mutate: func(cv *configv1.ClusterVersion) { cv.Status.Desired.Image = targetImage },
			want:   "not the image of the most recent history entry",
		},
		{
			name: "cluster already runs the target",
			mutate: func(cv *configv1.ClusterVersion) {
				cv.Status.Desired.Image = targetImage
				cv.Status.History[0].Image = targetImage
			},
			want: "already runs the target release image",
		},
		{
			name: "progressing",
			mutate: func(cv *configv1.ClusterVersion) {
				setCVCondition(cv, configv1.OperatorProgressing, configv1.ConditionTrue)
			},
			want: "condition Progressing is True",
		},
		{
			name:   "failing",
			mutate: func(cv *configv1.ClusterVersion) { setCVCondition(cv, clusterVersionFailing, configv1.ConditionTrue) },
			want:   "condition Failing is True",
		},
		{
			name:   "unobserved spec",
			mutate: func(cv *configv1.ClusterVersion) { cv.Generation = 3 },
			want:   "observedGeneration is 2, not generation 3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cv := clusterVersion(sourceImage, sourceEntry())
			tc.mutate(cv)
			assertProblems(t, SourceReleaseProblems(cv, targetImage), tc.want)
		})
	}
}

func Test_UpgradeProblems(t *testing.T) {
	tests := []struct {
		name string
		cv   func() *configv1.ClusterVersion
		want string
	}{
		{
			name: "completed upgrade from the recorded source to the target",
			cv:   func() *configv1.ClusterVersion { return clusterVersion(targetImage, targetEntry(), sourceEntry()) },
		},
		{
			name: "different cluster",
			cv: func() *configv1.ClusterVersion {
				cv := clusterVersion(targetImage, targetEntry(), sourceEntry())
				cv.Spec.ClusterID = "cluster-b"
				return cv
			},
			want: "not the cluster that setup ran on",
		},
		{
			name: "fresh install of the target",
			cv: func() *configv1.ClusterVersion {
				target := targetEntry()
				target.StartedTime = installTime
				return clusterVersion(targetImage, target)
			},
			want: "has 1 history entries, not 2",
		},
		{
			name: "no upgrade",
			cv:   func() *configv1.ClusterVersion { return clusterVersion(sourceImage, sourceEntry()) },
			want: "not a completed update to the target release image",
		},
		{
			name: "upgrade in progress",
			cv: func() *configv1.ClusterVersion {
				target := targetEntry()
				target.State = configv1.PartialUpdate
				target.CompletionTime = nil
				cv := clusterVersion(targetImage, target, sourceEntry())
				setCVCondition(cv, configv1.OperatorProgressing, configv1.ConditionTrue)
				return cv
			},
			want: "not a completed update to the target release image",
		},
		{
			name: "upgrade rolled back to the source",
			cv: func() *configv1.ClusterVersion {
				target := targetEntry()
				target.State = configv1.PartialUpdate
				rollback := sourceEntry()
				rollback.StartedTime = upgradeDone
				return clusterVersion(sourceImage, rollback, target, sourceEntry())
			},
			want: "not the target release image",
		},
		{
			name: "upgrade to another release",
			cv: func() *configv1.ClusterVersion {
				other := targetEntry()
				other.Image = "registry.example.com/ci/release@sha256:3333333333333333333333333333333333333333333333333333333333333333"
				return clusterVersion(other.Image, other, sourceEntry())
			},
			want: "status.desired.image",
		},
		{
			name: "two upgrades",
			cv: func() *configv1.ClusterVersion {
				intermediate := targetEntry()
				intermediate.Image = "registry.example.com/ci/release@sha256:3333333333333333333333333333333333333333333333333333333333333333"
				return clusterVersion(targetImage, targetEntry(), intermediate, sourceEntry())
			},
			want: "has 3 history entries, not 2",
		},
		{
			name: "completed entry without completion time",
			cv: func() *configv1.ClusterVersion {
				target := targetEntry()
				target.CompletionTime = nil
				return clusterVersion(targetImage, target, sourceEntry())
			},
			want: "not a completed update to the target release image",
		},
		{
			name: "source entry no longer completed",
			cv: func() *configv1.ClusterVersion {
				source := sourceEntry()
				source.State = configv1.PartialUpdate
				return clusterVersion(targetImage, targetEntry(), source)
			},
			want: "not the completed source release that setup recorded",
		},
		{
			name: "source entry differs from the recorded one",
			cv: func() *configv1.ClusterVersion {
				source := sourceEntry()
				source.StartedTime = metav1.NewTime(installTime.Add(time.Minute))
				return clusterVersion(targetImage, targetEntry(), source)
			},
			want: "not the completed source release that setup recorded",
		},
		{
			name: "completed but not settled",
			cv: func() *configv1.ClusterVersion {
				cv := clusterVersion(targetImage, targetEntry(), sourceEntry())
				setCVCondition(cv, configv1.OperatorAvailable, configv1.ConditionFalse)
				return cv
			},
			want: "condition Available is False",
		},
		{
			name: "unobserved spec",
			cv: func() *configv1.ClusterVersion {
				cv := clusterVersion(targetImage, targetEntry(), sourceEntry())
				cv.Generation = 3
				return cv
			},
			want: "observedGeneration is 2, not generation 3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, UpgradeProblems(tc.cv(), setupState()), tc.want)
		})
	}
}

func TestUpgradeProblemsSourceStartTimePrecision(t *testing.T) {
	state := setupState()
	state.Source.StartedTime = metav1.NewTime(installTime.Add(500 * time.Millisecond))
	assert.Empty(t, UpgradeProblems(clusterVersion(targetImage, targetEntry(), sourceEntry()), state))
}

func Test_ClusterOperatorProblems(t *testing.T) {
	settled := func() *configv1.ClusterOperator {
		return &configv1.ClusterOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "ingress"},
			Status: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{{Name: "operator", Version: "5.2.0-0.ci-target"}, {Name: "ingress-controller", Version: "router"}},
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue},
					{Type: configv1.OperatorProgressing, Status: configv1.ConditionFalse},
					{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
				},
			},
		}
	}
	tests := []struct {
		name    string
		mutate  func(*configv1.ClusterOperator)
		version string
		want    string
	}{
		{name: "settled at the target version", mutate: func(*configv1.ClusterOperator) {}, version: "5.2.0-0.ci-target"},
		{name: "old operator version", mutate: func(*configv1.ClusterOperator) {}, version: "5.2.0-0.ci-other", want: `reports operator version "5.2.0-0.ci-target", not "5.2.0-0.ci-other"`},
		{name: "empty expected version", mutate: func(*configv1.ClusterOperator) {}, version: "", want: "expected operator version is empty"},
		{
			name:    "degraded",
			mutate:  func(co *configv1.ClusterOperator) { co.Status.Conditions[2].Status = configv1.ConditionTrue },
			version: "5.2.0-0.ci-target",
			want:    "condition Degraded is True",
		},
		{
			name:    "progressing condition missing",
			mutate:  func(co *configv1.ClusterOperator) { co.Status.Conditions = co.Status.Conditions[:1] },
			version: "5.2.0-0.ci-target",
			want:    "condition Progressing is missing",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			co := settled()
			tc.mutate(co)
			assertProblems(t, ClusterOperatorProblems(co, tc.version), tc.want)
		})
	}
}

func ingressWithConditions(mode operatorv1.GatewayAPIManagementMode, conditions ...metav1.Condition) *operatorv1.Ingress {
	ingress := &operatorv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Generation: 4},
		Spec:       operatorv1.IngressSpec{GatewayAPI: operatorv1.GatewayAPIIngressConfig{ManagementMode: mode}},
	}
	for _, c := range conditions {
		if c.ObservedGeneration == 0 {
			c.ObservedGeneration = 4
		}
		ingress.Status.Conditions = append(ingress.Status.Conditions, c)
	}
	return ingress
}

func Test_ManagedProblems(t *testing.T) {
	managed := metav1.Condition{Type: conditionTypeCRDsManaged, Status: metav1.ConditionTrue, Reason: reasonManagedByIngressOperator}
	present := metav1.Condition{Type: conditionTypeCRDsPresent, Status: metav1.ConditionTrue, Reason: "CRDsFound"}
	compliant := metav1.Condition{Type: conditionTypeCRDsCompliant, Status: metav1.ConditionTrue, Reason: "VersionMatch"}
	tests := []struct {
		name    string
		ingress *operatorv1.Ingress
		want    string
	}{
		{name: "Managed", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeManaged, managed, present, compliant)},
		{name: "unset mode defaults to Managed", ingress: ingressWithConditions("", managed, present, compliant)},
		{name: "Unmanaged spec", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeUnmanaged, managed, present, compliant), want: `managementMode is "Unmanaged"`},
		{
			name:    "CRDs not compliant",
			ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeManaged, managed, present, metav1.Condition{Type: conditionTypeCRDsCompliant, Status: metav1.ConditionFalse, Reason: "VersionMismatch"}),
			want:    "GatewayAPICRDsCompliant condition is False",
		},
		{name: "present condition missing", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeManaged, managed, compliant), want: "no GatewayAPICRDsPresent condition"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, ManagedProblems(tc.ingress), tc.want)
		})
	}
}

func Test_UnmanagedProblems(t *testing.T) {
	unmanaged := metav1.Condition{Type: conditionTypeCRDsManaged, Status: metav1.ConditionFalse, Reason: reasonUnmanaged}
	staleUnmanaged := unmanaged
	staleUnmanaged.ObservedGeneration = 3
	tests := []struct {
		name    string
		ingress *operatorv1.Ingress
		want    string
	}{
		{name: "Unmanaged persisted and reported", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeUnmanaged, unmanaged)},
		{name: "Managed spec", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeManaged, unmanaged), want: `managementMode is "Managed", expected "Unmanaged"`},
		{name: "unset spec", ingress: ingressWithConditions("", unmanaged), want: `managementMode is "", expected "Unmanaged"`},
		{name: "reported for an older generation", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeUnmanaged, staleUnmanaged), want: "observedGeneration 3, not generation 4"},
		{
			name:    "takeover blocked",
			ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeUnmanaged, metav1.Condition{Type: conditionTypeCRDsManaged, Status: metav1.ConditionFalse, Reason: "TakeoverBlocked"}),
			want:    "expected False with reason Unmanaged",
		},
		{
			name:    "still managed",
			ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeUnmanaged, metav1.Condition{Type: conditionTypeCRDsManaged, Status: metav1.ConditionTrue, Reason: reasonManagedByIngressOperator}),
			want:    "GatewayAPICRDsManaged condition is True",
		},
		{name: "condition missing", ingress: ingressWithConditions(operatorv1.GatewayAPIManagementModeUnmanaged), want: "no GatewayAPICRDsManaged condition"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, UnmanagedProblems(tc.ingress), tc.want)
		})
	}
}

func testCRD(name, group, bundleVersion string, established bool) apiextensionsv1.CustomResourceDefinition {
	status := apiextensionsv1.ConditionFalse
	if established {
		status = apiextensionsv1.ConditionTrue
	}
	return apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			UID:             types.UID("uid-" + name),
			ResourceVersion: "1",
			Annotations:     map[string]string{bundleVersionAnnotation: bundleVersion},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: strings.SplitN(name, ".", 2)[0], Kind: "Test"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type:       "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object"}, "status": {Type: "object"}},
				}},
			}},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
				{Type: apiextensionsv1.NamesAccepted, Status: apiextensionsv1.ConditionTrue},
				{Type: apiextensionsv1.Established, Status: status},
			},
		},
	}
}

func Test_RecordCRDs(t *testing.T) {
	crds := []apiextensionsv1.CustomResourceDefinition{
		testCRD("gateways.gateway.networking.k8s.io", "gateway.networking.k8s.io", "v1.4.0", true),
		testCRD("httproutes.gateway.networking.k8s.io", "gateway.networking.k8s.io", "v1.4.0", false),
	}
	records, err := RecordCRDs(crds)
	require.NoError(t, err)
	require.Len(t, records, 2)

	gateways := records["gateways.gateway.networking.k8s.io"]
	assert.Equal(t, "uid-gateways.gateway.networking.k8s.io", string(gateways.UID))
	assert.Equal(t, "1", gateways.ResourceVersion)
	assert.Equal(t, "v1.4.0", gateways.BundleVersion)
	assert.True(t, gateways.Established)
	assert.Len(t, gateways.SpecSHA256, 64)
	assert.False(t, records["httproutes.gateway.networking.k8s.io"].Established)

	again, err := RecordCRDs(crds)
	require.NoError(t, err)
	assert.Equal(t, records, again, "records of unchanged CRDs must be identical")

	changed := crds[0].DeepCopy()
	changed.ResourceVersion = "2"
	changed.Status.Conditions = nil
	changed.Annotations["unrelated"] = "value"
	unchangedSpec, err := NewCRDRecord(changed)
	require.NoError(t, err)
	assert.Equal(t, gateways.SpecSHA256, unchangedSpec.SpecSHA256, "the spec digest must not depend on metadata or status")
	assert.False(t, unchangedSpec.Established, "a CRD without an Established condition is not Established")

	changed.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["extra"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	changedSpec, err := NewCRDRecord(changed)
	require.NoError(t, err)
	assert.NotEqual(t, gateways.SpecSHA256, changedSpec.SpecSHA256, "the spec digest must change with the spec")
}

func Test_CRDRecordProblems(t *testing.T) {
	complete := CRDRecord{UID: "uid-1", ResourceVersion: "1", BundleVersion: "v1.4.0", SpecSHA256: "aaaa", Established: true}
	tests := []struct {
		name    string
		records map[string]CRDRecord
		want    []string
	}{
		{name: "complete Established records", records: map[string]CRDRecord{"gateways.gateway.networking.k8s.io": complete}},
		{name: "no records", records: map[string]CRDRecord{}, want: []string{"no Gateway API CRDs are recorded"}},
		{
			name: "not Established and incomplete",
			records: map[string]CRDRecord{
				"gateways.gateway.networking.k8s.io":   complete,
				"httproutes.gateway.networking.k8s.io": {UID: "uid-2", SpecSHA256: "bbbb"},
				"grpcroutes.gateway.networking.k8s.io": {UID: "uid-3", Established: true},
				"tlsroutes.gateway.networking.k8s.io":  {SpecSHA256: "cccc", Established: true},
			},
			want: []string{
				"CRD grpcroutes.gateway.networking.k8s.io has an incomplete record",
				"CRD httproutes.gateway.networking.k8s.io is not Established",
				"CRD tlsroutes.gateway.networking.k8s.io has an incomplete record",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CRDRecordProblems(tc.records))
		})
	}
}

func Test_MissingCRDNames(t *testing.T) {
	records := map[string]CRDRecord{"gateways.gateway.networking.k8s.io": {}}
	assert.Equal(t, []string{"tcproutes.gateway.networking.k8s.io"}, MissingCRDNames(records, []string{"gateways.gateway.networking.k8s.io", "tcproutes.gateway.networking.k8s.io"}))
	assert.Empty(t, MissingCRDNames(records, []string{"gateways.gateway.networking.k8s.io"}))
}

func Test_CompareCRDs(t *testing.T) {
	before := map[string]CRDRecord{
		"gateways.gateway.networking.k8s.io":   {UID: "uid-1", ResourceVersion: "10", BundleVersion: "v1.4.0", SpecSHA256: "aaaa", Established: true},
		"httproutes.gateway.networking.k8s.io": {UID: "uid-2", ResourceVersion: "11", BundleVersion: "v1.4.0", SpecSHA256: "bbbb", Established: true},
	}
	tests := []struct {
		name         string
		mutate       func(after map[string]CRDRecord)
		wantFailures []string
		wantWrites   []string
	}{
		{name: "unchanged", mutate: func(map[string]CRDRecord) {}},
		{
			name: "written without a change",
			mutate: func(after map[string]CRDRecord) {
				r := after["gateways.gateway.networking.k8s.io"]
				r.ResourceVersion = "20"
				after["gateways.gateway.networking.k8s.io"] = r
			},
			wantWrites: []string{"CRD gateways.gateway.networking.k8s.io resourceVersion changed from 10 to 20"},
		},
		{
			name:         "deleted",
			mutate:       func(after map[string]CRDRecord) { delete(after, "httproutes.gateway.networking.k8s.io") },
			wantFailures: []string{"CRD httproutes.gateway.networking.k8s.io was deleted"},
		},
		{
			name: "created again",
			mutate: func(after map[string]CRDRecord) {
				r := after["gateways.gateway.networking.k8s.io"]
				r.UID = "uid-3"
				after["gateways.gateway.networking.k8s.io"] = r
			},
			wantFailures: []string{"CRD gateways.gateway.networking.k8s.io was deleted and created again"},
		},
		{
			name: "bundle version and spec updated",
			mutate: func(after map[string]CRDRecord) {
				r := after["gateways.gateway.networking.k8s.io"]
				r.BundleVersion = "v1.5.0"
				r.SpecSHA256 = "cccc"
				r.ResourceVersion = "30"
				after["gateways.gateway.networking.k8s.io"] = r
			},
			wantFailures: []string{
				`CRD gateways.gateway.networking.k8s.io annotation gateway.networking.k8s.io/bundle-version changed during the upgrade from "v1.4.0" to "v1.5.0"`,
				"CRD gateways.gateway.networking.k8s.io spec changed",
			},
		},
		{
			name: "no longer established",
			mutate: func(after map[string]CRDRecord) {
				r := after["httproutes.gateway.networking.k8s.io"]
				r.Established = false
				after["httproutes.gateway.networking.k8s.io"] = r
			},
			wantFailures: []string{"CRD httproutes.gateway.networking.k8s.io was Established before the upgrade but is not Established after it"},
		},
		{
			name: "created in the group",
			mutate: func(after map[string]CRDRecord) {
				after["tlsroutes.gateway.networking.k8s.io"] = CRDRecord{UID: "uid-4", BundleVersion: "v1.5.0", SpecSHA256: "dddd", Established: true}
			},
			wantFailures: []string{"CRD tlsroutes.gateway.networking.k8s.io was created during the upgrade"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			after := map[string]CRDRecord{}
			for name, record := range before {
				after[name] = record
			}
			tc.mutate(after)
			failures, writes := CompareCRDs(before, after)
			assertContainsEach(t, failures, tc.wantFailures)
			assertContainsEach(t, writes, tc.wantWrites)
		})
	}
}

// assertContainsEach asserts that got has one entry per entry of want and that
// each entry of got contains the corresponding entry of want.
func assertContainsEach(t *testing.T, got, want []string) {
	t.Helper()
	if !assert.Len(t, got, len(want), "got %q", got) {
		return
	}
	for i := range want {
		assert.Contains(t, got[i], want[i])
	}
}

func Test_StateValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*State)
		want   string
	}{
		{name: "complete", mutate: func(*State) {}},
		{name: "other version", mutate: func(s *State) { s.Version = 2 }, want: "state version is 2"},
		{name: "no cluster ID", mutate: func(s *State) { s.ClusterID = "" }, want: "no cluster ID"},
		{name: "no target", mutate: func(s *State) { s.TargetReleaseImage = "" }, want: "no target release image"},
		{name: "source not completed", mutate: func(s *State) { s.Source.State = configv1.PartialUpdate }, want: "does not record a completed source release"},
		{name: "no history", mutate: func(s *State) { s.HistoryLength = 0 }, want: "0 ClusterVersion history entries"},
		{name: "no Ingress UID", mutate: func(s *State) { s.IngressUID = "" }, want: "no Ingress UID"},
		{name: "no CRDs", mutate: func(s *State) { s.CRDs = nil }, want: "no Gateway API CRDs are recorded"},
		{
			name: "CRD not Established",
			mutate: func(s *State) {
				r := s.CRDs["gateways.gateway.networking.k8s.io"]
				r.Established = false
				s.CRDs["gateways.gateway.networking.k8s.io"] = r
			},
			want: "CRD gateways.gateway.networking.k8s.io is not Established",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := setupState()
			tc.mutate(state)
			assertProblems(t, state.Validate(), tc.want)
		})
	}
}

func Test_WriteStateReadState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := setupState()
	require.NoError(t, WriteState(path, state))

	read, err := ReadState(path)
	require.NoError(t, err)
	assert.Empty(t, read.Validate())
	assert.Equal(t, state.ClusterID, read.ClusterID)
	assert.Equal(t, state.CRDs, read.CRDs)
	assert.True(t, sameHistoryEntry(state.Source, read.Source))
	assert.Empty(t, UpgradeProblems(clusterVersion(targetImage, targetEntry(), sourceEntry()), read), "state read back must verify the same upgrade")

	err = WriteState(path, state)
	require.Error(t, err, "an existing state file must not be overwritten")
	assert.ErrorIs(t, err, os.ErrExist)

	_, err = ReadState(filepath.Join(t.TempDir(), "missing.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)

	unknown := filepath.Join(t.TempDir(), "unknown.json")
	require.NoError(t, os.WriteFile(unknown, []byte(`{"version": 1, "unexpected": true}`), 0o644))
	_, err = ReadState(unknown)
	assert.ErrorContains(t, err, "unknown field")
}
