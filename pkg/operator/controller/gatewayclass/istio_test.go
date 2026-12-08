package gatewayclass

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sailv1 "github.com/istio-ecosystem/sail-operator/api/v1"
	"github.com/istio-ecosystem/sail-operator/pkg/config"
	"github.com/istio-ecosystem/sail-operator/pkg/install"
	"github.com/istio-ecosystem/sail-operator/pkg/istiovalues"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	operatorcontroller "github.com/openshift/cluster-ingress-operator/pkg/operator/controller"
	testutil "github.com/openshift/cluster-ingress-operator/pkg/operator/controller/test/util"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeIstioInstaller implements the Istio methods for installation
// We care for now just about Apply, Uninstall and Status for the reconciliation tests
type fakeIstioInstaller struct {
	notifyCh        chan struct{}
	internalOpts    install.Options
	status          install.Status
	uninstallCalled bool
	uninstallError  error

	// applyStarted, when non-nil, receives a signal as soon as Apply is
	// invoked (after istioLifecycleMu has been acquired by the caller).
	// applyRelease, when non-nil, blocks Apply until it is closed. Together
	// they let a test hold an Apply in flight inside the critical section to
	// exercise istioLifecycleMu serialization against a concurrent Uninstall.
	applyStarted chan struct{}
	applyRelease chan struct{}
}

// Test if implementation adheres the interface
var _ IstioInstaller = &fakeIstioInstaller{}

func (i *fakeIstioInstaller) Start(ctx context.Context) (<-chan struct{}, error) {
	i.notifyCh = make(chan struct{})
	return i.notifyCh, nil
}

func (i *fakeIstioInstaller) Apply(opts install.Options) error {
	if i.applyStarted != nil {
		i.applyStarted <- struct{}{}
	}
	if i.applyRelease != nil {
		<-i.applyRelease
	}
	i.internalOpts = opts // Capture the options passed in

	// Simulate successful installation with CRDs in unknown state
	i.status.Installed = true
	i.status.Version = opts.Version
	i.status.CRDState = install.CRDManagementStateUnknown
	return nil
}

func (i *fakeIstioInstaller) Uninstall(ctx context.Context, namespace, revision string) error {
	i.uninstallCalled = true
	return i.uninstallError
}

func (i *fakeIstioInstaller) Status() install.Status {
	return i.status
}

func (i *fakeIstioInstaller) Enqueue() {}

// updateGatewayClassStatusBeforeFirstPatchWriter simulates another controller
// updating an externally-owned GatewayClass condition between the live read
// and the first status patch.
type updateGatewayClassStatusBeforeFirstPatchWriter struct {
	client.StatusWriter
	client     client.Client
	updated    bool
	patchCalls int
}

func (w *updateGatewayClassStatusBeforeFirstPatchWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	w.patchCalls++
	if !w.updated {
		w.updated = true
		gatewayClass := &gatewayapiv1.GatewayClass{}
		if err := w.client.Get(ctx, client.ObjectKeyFromObject(obj), gatewayClass); err != nil {
			return err
		}
		meta.SetStatusCondition(&gatewayClass.Status.Conditions, metav1.Condition{
			Type:    "Accepted",
			Status:  metav1.ConditionFalse,
			Reason:  "ExternalControllerUpdate",
			Message: "updated by another controller",
		})
		if err := w.StatusWriter.Update(ctx, gatewayClass); err != nil {
			return err
		}
	}
	return w.StatusWriter.Patch(ctx, obj, patch, opts...)
}

type statusWriterClient struct {
	client.Client
	statusWriter client.StatusWriter
}

func (c *statusWriterClient) Status() client.StatusWriter {
	return c.statusWriter
}

// TestEnsureIstio_UninstallIstio_ConcurrentSafety is a regression test for
// a race between ensureIstio's Apply() call (driven by the gatewayclass
// controller's own watches) and UninstallIstio's Uninstall() call (driven
// by the gatewayapi controller when transitioning to Unmanaged). These
// run on independent goroutines with no synchronization other than
// istioLifecycleMu.
//
// With AllowDependents()==false (steady-state Unmanaged), ensureIstio
// must never call Apply(), no matter how it interleaves with concurrent
// UninstallIstio calls. fakeIstioInstaller has no internal synchronization
// of its own, so if istioLifecycleMu were missing or incorrectly scoped,
// concurrent access to its fields would also be caught by `go test -race`.
func TestEnsureIstio_UninstallIstio_ConcurrentSafety(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.Install(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, gatewayapiv1.Install(scheme))

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&gatewayapiv1.GatewayClass{}, operatorcontroller.GatewayClassIndexFieldName, func(o client.Object) []string {
			gc := o.(*gatewayapiv1.GatewayClass)
			return []string{string(gc.Spec.ControllerName)}
		}).
		Build()
	informer := informertest.FakeInformers{Scheme: scheme}
	fakeCache := &testutil.FakeCache{Informers: &informer, Reader: fakeClient}

	installer := &fakeIstioInstaller{}
	modeAccessor := operatorcontroller.NewGatewayAPIModeAccessor(true)
	// managed=false => AllowDependents() is false, simulating
	// steady-state Unmanaged.
	modeAccessor.Update(operatorv1.GatewayAPIManagementModeUnmanaged, false, true, true)

	r := &reconciler{
		client:         fakeClient,
		cache:          fakeCache,
		istioInstaller: installer,
		modeAccessor:   modeAccessor,
		config:         Config{OperandNamespace: "test-ns"},
	}

	const iterations = 100
	errs := make(chan error, iterations*2)
	var wg sync.WaitGroup
	wg.Add(iterations * 2)
	for i := 0; i < iterations; i++ {
		go func() {
			defer wg.Done()
			if err := r.ensureIstio(context.Background(), "v1.0", nil, &configv1.Infrastructure{}); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if err := r.UninstallIstio(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		assert.NoError(t, err, "ensureIstio/UninstallIstio must not error in this fixture")
	}
	assert.False(t, installer.status.Installed,
		"Apply must never install while AllowDependents is false, even under concurrent access")
	assert.True(t, installer.uninstallCalled, "UninstallIstio should have been called")
}

// TestUninstallIstio_WaitsForInFlightApply is a deterministic regression
// test for the istioLifecycleMu serialization between ensureIstio's Apply()
// (driven by the gatewayclass controller) and UninstallIstio's Uninstall()
// (driven by the gatewayapi controller when transitioning to Unmanaged).
//
// It starts in Managed mode so AllowDependents()==true, lets ensureIstio
// enter its critical section and block inside Apply while still holding
// istioLifecycleMu, transitions the mode to Unmanaged, then invokes
// UninstallIstio. UninstallIstio must block until the in-flight Apply
// releases the lock: this proves an Apply that already passed the
// AllowDependents check cannot land after Uninstall completes, and that
// Uninstall waits for it rather than running concurrently.
func TestUninstallIstio_WaitsForInFlightApply(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.Install(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, gatewayapiv1.Install(scheme))

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&gatewayapiv1.GatewayClass{}, operatorcontroller.GatewayClassIndexFieldName, func(o client.Object) []string {
			gc := o.(*gatewayapiv1.GatewayClass)
			return []string{string(gc.Spec.ControllerName)}
		}).
		Build()
	informer := informertest.FakeInformers{Scheme: scheme}
	fakeCache := &testutil.FakeCache{Informers: &informer, Reader: fakeClient}

	applyStarted := make(chan struct{})
	applyRelease := make(chan struct{})
	installer := &fakeIstioInstaller{
		applyStarted: applyStarted,
		applyRelease: applyRelease,
	}

	modeAccessor := operatorcontroller.NewGatewayAPIModeAccessor(true)
	// managed && present && compliant => AllowDependents() is true, so
	// ensureIstio proceeds all the way to Apply.
	modeAccessor.Update(operatorv1.GatewayAPIManagementModeManaged, true, true, true)

	r := &reconciler{
		client:         fakeClient,
		cache:          fakeCache,
		istioInstaller: installer,
		modeAccessor:   modeAccessor,
		config:         Config{OperandNamespace: "test-ns"},
	}

	ensureDone := make(chan error, 1)
	go func() {
		ensureDone <- r.ensureIstio(context.Background(), "v1.0", nil, &configv1.Infrastructure{})
	}()

	// Wait until Apply is in flight; at this point ensureIstio holds
	// istioLifecycleMu.
	select {
	case <-applyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Apply to start")
	}

	// Simulate the transition to Unmanaged. The in-flight Apply already
	// passed its AllowDependents check, so this must not affect it.
	modeAccessor.Update(operatorv1.GatewayAPIManagementModeUnmanaged, false, true, true)

	uninstallDone := make(chan error, 1)
	go func() {
		uninstallDone <- r.UninstallIstio(context.Background())
	}()

	// UninstallIstio must block on istioLifecycleMu while Apply holds it: it
	// must not complete during this window. (We rely on the channel not
	// firing rather than reading installer fields, to stay race-free.)
	select {
	case <-uninstallDone:
		t.Fatal("UninstallIstio returned while Apply still held istioLifecycleMu")
	case <-time.After(100 * time.Millisecond):
	}

	// Release the in-flight Apply; ensureIstio completes and frees the lock.
	close(applyRelease)
	require.NoError(t, <-ensureDone)

	// UninstallIstio can now acquire the lock and complete.
	select {
	case err := <-uninstallDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("UninstallIstio did not complete after Apply released the lock")
	}
	assert.True(t, installer.uninstallCalled,
		"Uninstall must run once the in-flight Apply releases istioLifecycleMu")
}

// TestUninstallIstio_MarksControllerUninstalled verifies that after the Istio
// control plane is torn down (transition to Unmanaged mode), UninstallIstio
// flips the CIO-managed GatewayClass's ControllerInstalled condition to False
// with reason Unmanaged, so the status no longer reports a stale
// "installed" control plane.
func TestUninstallIstio_MarksControllerUninstalled(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.Install(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, gatewayapiv1.Install(scheme))

	gwc := &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "openshift-default"},
		Spec: gatewayapiv1.GatewayClassSpec{
			ControllerName: operatorcontroller.OpenShiftGatewayClassControllerName,
		},
		Status: gatewayapiv1.GatewayClassStatus{
			Conditions: []metav1.Condition{
				{
					Type:    ControllerInstalledConditionType,
					Status:  metav1.ConditionTrue,
					Reason:  "Installed",
					Message: "istiod installed",
				},
				{
					Type:    CRDsReadyConditionType,
					Status:  metav1.ConditionTrue,
					Reason:  "ManagedByCIO",
					Message: "CRDs installed by cluster-ingress-operator",
				},
				{
					Type:    "Accepted",
					Status:  metav1.ConditionTrue,
					Reason:  "Accepted",
					Message: "owned by another controller",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gwc).
		WithStatusSubresource(gwc).
		WithIndex(&gatewayapiv1.GatewayClass{}, operatorcontroller.GatewayClassIndexFieldName, func(o client.Object) []string {
			return []string{string(o.(*gatewayapiv1.GatewayClass).Spec.ControllerName)}
		}).
		Build()
	informer := informertest.FakeInformers{Scheme: scheme}
	fakeCache := &testutil.FakeCache{Informers: &informer, Reader: fakeClient}

	r := &reconciler{
		client:         fakeClient,
		cache:          fakeCache,
		istioInstaller: &fakeIstioInstaller{},
		modeAccessor:   operatorcontroller.NewGatewayAPIModeAccessor(true),
		config:         Config{OperandNamespace: "test-ns"},
	}

	require.NoError(t, r.UninstallIstio(context.Background()))

	got := &gatewayapiv1.GatewayClass{}
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "openshift-default"}, got))
	cond := meta.FindStatusCondition(got.Status.Conditions, ControllerInstalledConditionType)
	require.NotNil(t, cond, "ControllerInstalled condition must be present")
	assert.Equal(t, metav1.ConditionFalse, cond.Status, "ControllerInstalled must be False after uninstall")
	assert.Equal(t, "Unmanaged", cond.Reason, "ControllerInstalled reason must be Unmanaged")
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, CRDsReadyConditionType),
		"the stale CIO-owned CRDsReady condition must be removed after uninstall")
	accepted := meta.FindStatusCondition(got.Status.Conditions, "Accepted")
	require.NotNil(t, accepted, "conditions owned by other controllers must be preserved")
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
}

func TestMarkControllerUninstalled_RetriesAndPreservesConcurrentExternalConditions(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, gatewayapiv1.Install(scheme))

	gwc := &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "openshift-default"},
		Spec: gatewayapiv1.GatewayClassSpec{
			ControllerName: operatorcontroller.OpenShiftGatewayClassControllerName,
		},
		Status: gatewayapiv1.GatewayClassStatus{
			Conditions: []metav1.Condition{
				{Type: ControllerInstalledConditionType, Status: metav1.ConditionTrue, Reason: "Installed"},
				{Type: CRDsReadyConditionType, Status: metav1.ConditionTrue, Reason: "ManagedByCIO"},
				{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", Message: "owned by another controller"},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gwc).
		WithStatusSubresource(gwc).
		WithIndex(&gatewayapiv1.GatewayClass{}, operatorcontroller.GatewayClassIndexFieldName, func(o client.Object) []string {
			return []string{string(o.(*gatewayapiv1.GatewayClass).Spec.ControllerName)}
		}).
		Build()
	statusWriter := &updateGatewayClassStatusBeforeFirstPatchWriter{StatusWriter: fakeClient.Status(), client: fakeClient}
	informer := informertest.FakeInformers{Scheme: scheme}
	r := &reconciler{
		client: &statusWriterClient{Client: fakeClient, statusWriter: statusWriter},
		cache:  &testutil.FakeCache{Informers: &informer, Reader: fakeClient},
	}

	require.NoError(t, r.markControllerUninstalled(context.Background()))
	assert.Equal(t, 2, statusWriter.patchCalls, "the stale patch must conflict and retry")

	got := &gatewayapiv1.GatewayClass{}
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: gwc.Name}, got))
	accepted := meta.FindStatusCondition(got.Status.Conditions, "Accepted")
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, "ExternalControllerUpdate", accepted.Reason)
	assert.Equal(t, "updated by another controller", accepted.Message)
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, CRDsReadyConditionType))
	installed := meta.FindStatusCondition(got.Status.Conditions, ControllerInstalledConditionType)
	require.NotNil(t, installed)
	assert.Equal(t, metav1.ConditionFalse, installed.Status)
	assert.Equal(t, "Unmanaged", installed.Reason)
}

func Test_overwriteOLMManagedCRDFunc(t *testing.T) {
	crd := func(name string, labels map[string]string) *apiextensionsv1.CustomResourceDefinition {
		return &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: labels,
			},
		}
	}

	subscription := func(name, namespace, label string) *operatorsv1alpha1.Subscription {
		sub := &operatorsv1alpha1.Subscription{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}
		if label != "" {
			sub.Labels = map[string]string{label: ""}
		}
		return sub
	}

	installPlan := func(label string) *operatorsv1alpha1.InstallPlan {
		return &operatorsv1alpha1.InstallPlan{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "install-plan-1",
				Namespace: "openshift-operators",
				Labels:    map[string]string{label: ""},
			},
		}
	}

	tests := []struct {
		name            string
		crd             *apiextensionsv1.CustomResourceDefinition
		existingObjects []client.Object
		expectedResult  bool
	}{
		{
			name:           "nil CRD returns false",
			crd:            nil,
			expectedResult: false,
		},
		{
			name:           "CRD with no labels can be overwritten",
			crd:            crd("test-crd", nil),
			expectedResult: true,
		},
		{
			name: "CRD without olm.managed label can be overwritten",
			crd: crd("test-crd", map[string]string{
				"some-other-label": "value",
			}),
			expectedResult: true,
		},
		{
			name: "CRD with olm.managed=false can be overwritten",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "false",
			}),
			expectedResult: true,
		},
		{
			name: "CRD with olm.managed but no subscription label can be overwritten",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
			}),
			expectedResult: true,
		},
		{
			name: "CRD with olm.managed and invalid subscription label can be overwritten",
			crd: crd("test-crd", map[string]string{
				"olm.managed":                        "true",
				"operators.coreos.com/invalid":       "",
				"operators.coreos.com/too.many.dots": "",
			}),
			expectedResult: true,
		},
		{
			name: "CRD with active InstallPlans cannot be overwritten",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/servicemeshoperator.openshift-operators": "",
			}),
			existingObjects: []client.Object{
				installPlan("operators.coreos.com/servicemeshoperator.openshift-operators"),
			},
			expectedResult: false,
		},
		{
			name: "CRD with subscription but no InstallPlans cannot be overwritten",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/servicemeshoperator.openshift-operators": "",
			}),
			existingObjects: []client.Object{
				subscription("servicemeshoperator", "openshift-operators", "operators.coreos.com/servicemeshoperator.openshift-operators"),
			},
			expectedResult: false,
		},
		{
			name: "CRD without subscription can be overwritten",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/servicemeshoperator.openshift-operators": "",
			}),
			existingObjects: []client.Object{},
			expectedResult:  true,
		},
		{
			name: "CRD with subscription name containing dots - parses correctly",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/my.service.operator.openshift-operators": "",
			}),
			existingObjects: []client.Object{
				subscription("my.service.operator", "openshift-operators", "operators.coreos.com/my.service.operator.openshift-operators"),
			},
			expectedResult: false,
		},
		{
			name: "CRD with subscription name containing dots - subscription deleted",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/my.service.operator.openshift-operators": "",
			}),
			existingObjects: []client.Object{},
			expectedResult:  true,
		},
		{
			name: "CRD with multiple subscription labels - one active subscription exists",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/operator-one.openshift-operators": "",
				"operators.coreos.com/operator-two.openshift-operators": "",
			}),
			existingObjects: []client.Object{
				subscription("operator-two", "openshift-operators", "operators.coreos.com/operator-two.openshift-operators"),
			},
			expectedResult: false,
		},
		{
			name: "CRD with multiple subscription labels - all subscriptions deleted",
			crd: crd("test-crd", map[string]string{
				"olm.managed": "true",
				"operators.coreos.com/operator-one.openshift-operators": "",
				"operators.coreos.com/operator-two.openshift-operators": "",
			}),
			existingObjects: []client.Object{},
			expectedResult:  true,
		},
	}

	scheme := runtime.NewScheme()
	operatorsv1alpha1.AddToScheme(scheme)
	apiextensionsv1.AddToScheme(scheme)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.existingObjects...).
				Build()
			informer := informertest.FakeInformers{Scheme: scheme}
			cache := &testutil.FakeCache{Informers: &informer, Reader: fakeClient}

			reconciler := &reconciler{
				cache: cache,
			}

			result := reconciler.overwriteOLMManagedCRDFunc(context.Background(), tc.crd)
			assert.Equal(t, tc.expectedResult, result)
		})
	}
}

func Test_mapStatusToConditions(t *testing.T) {
	tests := []struct {
		name               string
		status             install.Status
		generation         int64
		initialConditions  []metav1.Condition
		expectedConditions []metav1.Condition
		expectedChanged    bool
	}{
		{
			name: "Installed with CRDs managed by CIO",
			status: install.Status{
				Installed: true,
				Version:   "v1.24.4",
				CRDState:  install.CRDManagementStateReady,
				CRDs: []install.CRDInfo{
					{Name: "wasmplugins.extensions.istio.io", Managed: true, Ready: true},
					{Name: "destinationrules.networking.istio.io", Managed: true, Ready: true},
				},
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "ManagedByCIO",
					Message:            "CRDs installed by cluster-ingress-operator",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "Installed with CRDs managed by OLM",
			status: install.Status{
				Installed: true,
				Version:   "v1.24.4",
				CRDState:  install.CRDManagementStateReady,
				CRDs: []install.CRDInfo{
					{Name: "wasmplugins.extensions.istio.io", Managed: false, Ready: true},
					{Name: "destinationrules.networking.istio.io", Managed: false, Ready: true},
				},
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "ManagedByOLM",
					Message:            "CRDs managed by OLM",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "Installed with no CRDs",
			status: install.Status{
				Installed: true,
				Version:   "v1.24.4",
				CRDState:  install.CRDManagementStateUnknown,
			},
			generation: 2,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 2,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionUnknown,
					Reason:             "NoneExist",
					Message:            "CRDs not yet installed",
					ObservedGeneration: 2,
				},
			},
			expectedChanged: true,
		},
		{
			name: "Installed with mixed CRD ownership",
			status: install.Status{
				Installed:  true,
				Version:    "v1.24.4",
				CRDState:   install.CRDManagementStateReady,
				CRDMessage: "Mixed ownership detected",
				CRDs: []install.CRDInfo{
					{Name: "gateways.gateway.networking.k8s.io", Managed: false, Ready: true},
					{Name: "httproutes.gateway.networking.k8s.io", Managed: true, Ready: true},
				},
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "MixedOwnership",
					Message:            "Mixed ownership detected\n- gateways.gateway.networking.k8s.io: ManagedByOLM\n- httproutes.gateway.networking.k8s.io: ManagedByCIO",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "CRDs not ready",
			status: install.Status{
				Installed:  true,
				Version:    "v1.24.4",
				CRDState:   install.CRDManagementStateNotReady,
				CRDMessage: "not all CRDs are ready",
				CRDs: []install.CRDInfo{
					{Name: "wasmplugins.extensions.istio.io", Managed: true, Ready: false},
					{Name: "destinationrules.networking.istio.io", Managed: true, Ready: false},
				},
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionFalse,
					Reason:             "NotReady",
					Message:            "not all CRDs are ready\n- wasmplugins.extensions.istio.io: ManagedByCIO (not ready)\n- destinationrules.networking.istio.io: ManagedByCIO (not ready)",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "Install failed",
			status: install.Status{
				Installed: false,
				Error:     fmt.Errorf("failed to apply helm chart"),
				CRDState:  install.CRDManagementStateError,
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionFalse,
					Reason:             "InstallFailed",
					Message:            "failed to apply helm chart",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionFalse,
					Reason:             "Error",
					Message:            "unable to determine CRD ownership",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "Pending installation",
			status: install.Status{
				Installed: false,
				CRDState:  install.CRDManagementStateUnknown,
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionUnknown,
					Reason:             "Pending",
					Message:            "waiting for first reconciliation",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionUnknown,
					Reason:             "NoneExist",
					Message:            "CRDs not yet installed",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "Installed with warning",
			status: install.Status{
				Installed: true,
				Version:   "v1.24.4",
				Error:     fmt.Errorf("drift detected in deployment"),
				CRDState:  install.CRDManagementStateReady,
				CRDs: []install.CRDInfo{
					{Name: "wasmplugins.extensions.istio.io", Managed: true, Ready: true},
				},
			},
			generation: 3,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed (with warning: drift detected in deployment)",
					ObservedGeneration: 3,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "ManagedByCIO",
					Message:            "CRDs installed by cluster-ingress-operator",
					ObservedGeneration: 3,
				},
			},
			expectedChanged: true,
		},
		{
			name: "CRD error state",
			status: install.Status{
				Installed:  true,
				Version:    "v1.24.4",
				CRDState:   install.CRDManagementStateError,
				CRDMessage: "failed to reconcile CRDs",
				CRDs: []install.CRDInfo{
					{Name: "wasmplugins.extensions.istio.io", Managed: true, Ready: true},
					{Name: "destinationrules.networking.istio.io", Managed: true, Ready: false},
				},
			},
			generation: 1,
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionFalse,
					Reason:             "Error",
					Message:            "failed to reconcile CRDs\n- wasmplugins.extensions.istio.io: ManagedByCIO\n- destinationrules.networking.istio.io: ManagedByCIO (not ready)",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: true,
		},
		{
			name: "No change when conditions already set",
			status: install.Status{
				Installed: true,
				Version:   "v1.24.4",
				CRDState:  install.CRDManagementStateReady,
			},
			generation: 1,
			initialConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
					LastTransitionTime: metav1.Now(),
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "ManagedByCIO",
					Message:            "CRDs installed by cluster-ingress-operator",
					ObservedGeneration: 1,
					LastTransitionTime: metav1.Now(),
				},
			},
			expectedConditions: []metav1.Condition{
				{
					Type:               ControllerInstalledConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "Installed",
					Message:            "istiod v1.24.4 installed",
					ObservedGeneration: 1,
				},
				{
					Type:               CRDsReadyConditionType,
					Status:             metav1.ConditionTrue,
					Reason:             "ManagedByCIO",
					Message:            "CRDs installed by cluster-ingress-operator",
					ObservedGeneration: 1,
				},
			},
			expectedChanged: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conditions := tc.initialConditions
			if conditions == nil {
				conditions = []metav1.Condition{}
			}
			changed := mapStatusToConditions(tc.status, tc.generation, &conditions)
			if changed != tc.expectedChanged {
				t.Errorf("expected changed=%v, got changed=%v", tc.expectedChanged, changed)
			}

			cmpOpts := []cmp.Option{
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
				cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
			}
			if diff := cmp.Diff(tc.expectedConditions, conditions, cmpOpts...); diff != "" {
				t.Fatalf("found diff between expected and actual conditions: %s", diff)
			}
		})
	}
}

// TestSailLibraryImageDigestsAreDownstream verifies that the istiod and
// proxy images for all configured Istio versions use a downstream (Red Hat)
// registry. The sail library silently defaults to upstream images
// (registry.istio.io) via images.gen.go, which must be patched to use
// registry.redhat.io during the downstream build. Without this test,
// upstream images slip through undetected and only surface as failures
// in CI or production.
func TestSailLibraryImageDigestsAreDownstream(t *testing.T) {
	require.NotEmpty(t, config.Config.ImageDigests, "config.Config.ImageDigests must not be empty")

	for version, images := range config.Config.ImageDigests {
		t.Run(version, func(t *testing.T) {
			assert.True(t, strings.HasPrefix(images.IstiodImage, "registry.redhat.io/"),
				"IstiodImage %q is not from registry.redhat.io", images.IstiodImage)
			assert.True(t, strings.HasPrefix(images.ProxyImage, "registry.redhat.io/"),
				"ProxyImage %q is not from registry.redhat.io", images.ProxyImage)
		})
	}
}

// TestSailLibraryCipherForTLS verifies that the sail library is properly parsing the TLS
// options, removing any cipher suite from "modern" profiles and adding properly ECDH curves.
// Because Envoy does not support passing a CipherSuite when TLS is v1.3, we need to
// guarantee that the ApplyTLSConfig is properly patched.
// This is implemented on the commit https://github.com/openshift-service-mesh/sail-operator/commit/3666a74d8bfae662bcb32a948b6c02a6dd53461b
// and we have added it to the vendored library while it is not bumped to v3.4.1 or up
func TestSailLibraryCipherForTLS(t *testing.T) {
	istioVersion := "1.29.0"
	t.Run("intermediate profile must return ciphersuite and TLS 1.2", func(t *testing.T) {
		tlsconfig := expectedTLSConfig(t, configv1.TLSProfileIntermediateType, configv1.TLSAdherencePolicyStrictAllComponents)
		istioTLS := config.NewTLSConfigForOpenShift(
			tlsconfig.TLSProfileSpec,
			tlsconfig.TLSAdherencePolicy,
			logr.Discard(),
		)
		values := &sailv1.Values{}
		istiovalues.ApplyTLSConfig(istioTLS, istioVersion, values)
		require.NotNil(t, values.MeshConfig)
		require.NotNil(t, values.MeshConfig.TlsDefaults)
		assert.Equal(t, sailv1.MeshConfigTLSConfigTLSProtocolTlsv12, values.MeshConfig.TlsDefaults.MinProtocolVersion)
		assert.Greater(t, len(values.MeshConfig.TlsDefaults.CipherSuites), 0)
	})

	t.Run("modern profile must return a null ciphersuite and TLS 1.3", func(t *testing.T) {
		tlsconfig := expectedTLSConfig(t, configv1.TLSProfileModernType, configv1.TLSAdherencePolicyStrictAllComponents)
		istioTLS := config.NewTLSConfigForOpenShift(
			tlsconfig.TLSProfileSpec,
			tlsconfig.TLSAdherencePolicy,
			logr.Discard(),
		)
		values := &sailv1.Values{}
		istiovalues.ApplyTLSConfig(istioTLS, istioVersion, values)
		require.NotNil(t, values.MeshConfig)
		require.NotNil(t, values.MeshConfig.TlsDefaults)
		assert.Equal(t, sailv1.MeshConfigTLSConfigTLSProtocolTlsv13, values.MeshConfig.TlsDefaults.MinProtocolVersion)
		assert.Greater(t, len(values.MeshConfig.TlsDefaults.EcdhCurves), 0)
		assert.Nil(t, values.MeshConfig.TlsDefaults.CipherSuites)
	})

}

func expectedTLSConfig(t *testing.T, profile configv1.TLSProfileType, adherence configv1.TLSAdherencePolicy) *config.OpenShiftTLS {
	t.Helper()
	if profile == "" {
		return &config.OpenShiftTLS{}
	}
	config, err := getTLSOptions(&configv1.TLSSecurityProfile{
		Type: profile,
	}, adherence)
	require.NoError(t, err, "getting the TLSOptions should never return error on unit tests")
	return config
}

func Test_buildGatewayClassesConfig(t *testing.T) {
	defaultClass := gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: operatorcontroller.OpenShiftDefaultGatewayClassName},
	}
	clusterIPClass := *desiredManagedProfile(operatorcontroller.OpenShiftClusterIPGatewayClassName)

	// expectedGatewayClassConfig returns the gatewayclass configuration shared by
	// all GatewayClasses.
	expectedGatewayClassConfig := func(minReplicas int) map[string]any {
		return map[string]any{
			"horizontalPodAutoscaler": map[string]any{
				"spec": map[string]any{
					"minReplicas": minReplicas,
					"maxReplicas": 10,
				},
			},
			"deployment": map[string]any{
				"spec": map[string]any{
					"template": map[string]any{
						"spec": map[string]any{
							"containers": []map[string]any{
								{
									"name":                     gatewayProxyContainerName,
									"terminationMessagePolicy": corev1.TerminationMessageFallbackToLogsOnError,
								},
							},
						},
					},
				},
			},
		}
	}

	// expectedClusterIPGatewayClassConfig returns the shared configuration with the
	// ClusterIP profile's Service override.
	expectedClusterIPGatewayClassConfig := func(minReplicas int) map[string]any {
		config := expectedGatewayClassConfig(minReplicas)
		config["service"] = map[string]any{
			"spec": map[string]any{
				"type": string(corev1.ServiceTypeClusterIP),
			},
		}
		return config
	}

	tests := []struct {
		name           string
		infraConfig    *configv1.Infrastructure
		gatewayclasses []gatewayapiv1.GatewayClass
		expected       map[string]any
	}{
		{
			name:           "default replicas",
			gatewayclasses: []gatewayapiv1.GatewayClass{defaultClass},
			expected: map[string]any{
				operatorcontroller.OpenShiftDefaultGatewayClassName: expectedGatewayClassConfig(2),
			},
		},
		{
			name: "single replica topology",
			infraConfig: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{InfrastructureTopology: configv1.SingleReplicaTopologyMode},
			},
			gatewayclasses: []gatewayapiv1.GatewayClass{defaultClass},
			expected: map[string]any{
				operatorcontroller.OpenShiftDefaultGatewayClassName: expectedGatewayClassConfig(1),
			},
		},
		{
			name:           "managed profile overrides without leaking into other classes",
			gatewayclasses: []gatewayapiv1.GatewayClass{defaultClass, clusterIPClass},
			expected: map[string]any{
				operatorcontroller.OpenShiftDefaultGatewayClassName:   expectedGatewayClassConfig(2),
				operatorcontroller.OpenShiftClusterIPGatewayClassName: expectedClusterIPGatewayClassConfig(2),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			actualJSON, err := buildGatewayClassesConfig(tc.infraConfig, tc.gatewayclasses)
			require.NoError(t, err)

			// Compare through JSON so int and slice types match after decoding.
			expectedJSON, err := json.Marshal(tc.expected)
			require.NoError(t, err)
			var expected, actual any
			require.NoError(t, json.Unmarshal(expectedJSON, &expected))
			require.NoError(t, json.Unmarshal(actualJSON, &actual))

			if diff := cmp.Diff(expected, actual); diff != "" {
				t.Errorf("unexpected gatewayclasses config (-want +got):\n%s", diff)
			}
		})
	}
}
