//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// testCGUWatchClient returns the current object with an independently chosen collection resource version.
func testCGUWatchClient(
	t *testing.T, current *cguv1alpha1.ClusterGroupUpgrade, collectionVersion string) *dynamicfake.FakeDynamicClient {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, cguv1alpha1.AddToScheme(scheme))

	fake := dynamicfake.NewSimpleDynamicClient(scheme, current.DeepCopy())
	fake.PrependReactor("list", "clustergroupupgrades", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, err := fake.Tracker().Get(action.GetResource(), action.GetNamespace(), current.Name)
		if err != nil {
			return true, nil, err
		}

		item, ok := object.(*unstructured.Unstructured)
		if !ok {
			return true, nil, fmt.Errorf("unexpected fake CGU type %T", object)
		}

		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(cguv1alpha1.SchemeGroupVersion.WithKind("ClusterGroupUpgradeList"))
		list.SetResourceVersion(collectionVersion)
		list.Items = []unstructured.Unstructured{*item.DeepCopy()}

		return true, list, nil
	})

	return fake
}

// testWatchReactor records watch restrictions and returns the supplied fake watcher.
func testWatchReactor(
	restrictions chan<- clienttesting.WatchRestrictions, watcher watch.Interface) clienttesting.WatchReactionFunc {
	return func(action clienttesting.Action) (bool, watch.Interface, error) {
		watchAction, ok := action.(clienttesting.WatchAction)
		if !ok {
			return true, nil, fmt.Errorf("unexpected fake watch action %T", action)
		}

		restrictions <- watchAction.GetWatchRestrictions()

		return true, watcher, nil
	}
}

// TestCGUWatchStartsFromCollectionVersion verifies startup uses a list boundary instead of the object's old version.
func TestCGUWatchStartsFromCollectionVersion(t *testing.T) {
	current := testValidatedCGU()
	current.ResourceVersion = "724055"
	fake := testCGUWatchClient(t, current, "935377")
	restrictions := make(chan clienttesting.WatchRestrictions, 1)
	watcher := watch.NewRaceFreeFake()

	fake.PrependWatchReactor("clustergroupupgrades", testWatchReactor(restrictions, watcher))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	monitor := &rebootMonitor{events: make(chan rebootEvent, 4)}
	results, err := startCGUWatch(ctx, &clients.Settings{Interface: fake}, current, "spoke", monitor, nil)
	require.NoError(t, err)

	started := awaitTestResult(t, ctx, restrictions, "initial watch")
	require.Equal(t, "935377", started.ResourceVersion)
	require.Equal(t, "metadata.name=upgrade", started.Fields.String())

	cancel()

	completionCtx, completionCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer completionCancel()

	result := awaitTestResult(t, completionCtx, results, "canceled watch")
	require.Equal(t, "failed", result.Status)
}

// TestCGUWatchRecoversExpiredEvent verifies the logged status, relist, and resumed watch boundary.
func TestCGUWatchRecoversExpiredEvent(t *testing.T) {
	current := testValidatedCGU()
	current.ResourceVersion = "724055"
	fake := testCGUWatchClient(t, current, "935377")
	resource := fake.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(current.Namespace)
	first := watch.NewRaceFreeFake()
	resumed := watch.NewRaceFreeFake()
	restrictions := make(chan clienttesting.WatchRestrictions, 1)

	fake.PrependWatchReactor("clustergroupupgrades", testWatchReactor(restrictions, resumed))

	reboots := &rebootMonitor{events: make(chan rebootEvent, 8)}
	monitor := &policyObservationMonitors{reboots: reboots}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool), monitor: monitor}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	results := make(chan cguWatchResult, 1)
	go func() {
		results <- followCGUWithRetry(ctx, resource, current.Name, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("metadata.name", current.Name).String(), ResourceVersion: "678660",
		}, first, tracker, time.Millisecond)
	}()

	first.Error(&metav1.Status{Status: metav1.StatusFailure, Code: 410,
		Reason: metav1.StatusReasonExpired, Message: "too old resource version: 678660"})

	started := awaitTestResult(t, ctx, restrictions, "resumed watch")
	require.Equal(t, "935377", started.ResourceVersion)
	require.Equal(t, "metadata.name=upgrade", started.Fields.String())

	finished := current.DeepCopy()
	finished.Status.Status.CompletedAt = metav1.Now()
	finished.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue}}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(finished)
	require.NoError(t, err)
	resumed.Modify(&unstructured.Unstructured{Object: object})

	result := awaitTestResult(t, ctx, results, "CGU completion")
	require.Equal(t, "succeeded", result.Status)
	require.True(t, tracker.observationGap)
	require.Contains(t, strings.Join(reboots.notices, "\n"), `code=410 reason=Expired`)
	require.Contains(t, strings.Join(reboots.notices, "\n"), `too old resource version: 678660`)
	require.Equal(t, "gap", requireTestEvent(t, reboots.events).transition.Status)
	require.Equal(t, "unknown", requireTestEvent(t, reboots.events).transition.Status)
}

// TestCGUWatchRetriesTheList verifies a failed relist never starts a watch using an old version.
func TestCGUWatchRetriesTheList(t *testing.T) {
	current := testValidatedCGU()
	fake := testCGUWatchClient(t, current, "935378")
	resource := fake.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(current.Namespace)
	attempts := 0

	fake.PrependReactor("list", "clustergroupupgrades", func(clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			return true, nil, apierrors.NewServiceUnavailable("hub unavailable")
		}

		return false, nil, nil
	})

	restrictions := make(chan clienttesting.WatchRestrictions, 1)
	resumed := watch.NewRaceFreeFake()

	fake.PrependWatchReactor("clustergroupupgrades", testWatchReactor(restrictions, resumed))

	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool),
		monitor: &rebootMonitor{events: make(chan rebootEvent, 4)}}
	options := metav1.ListOptions{ResourceVersion: "678660"}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	watcher, _, done := resumeCGUWatch(ctx, resource, current.Name, &options, tracker, time.Millisecond)
	require.False(t, done)
	require.Nil(t, watcher)
	require.Empty(t, restrictions, "a failed list must not retry the stale watch")

	watcher, _, done = resumeCGUWatch(ctx, resource, current.Name, &options, tracker, time.Millisecond)
	require.False(t, done)
	require.NotNil(t, watcher)

	defer watcher.Stop()

	started := awaitTestResult(t, ctx, restrictions, "watch after successful relist")
	require.Equal(t, "935378", started.ResourceVersion)
}

// TestCGUWatchRetryRefreshesGapCheckpoint covers a long outage even when no new gap event is emitted.
func TestCGUWatchRetryRefreshesGapCheckpoint(t *testing.T) {
	current := testValidatedCGU()
	fake := testCGUWatchClient(t, current, "935377")
	fake.PrependReactor("list", "clustergroupupgrades", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("hub unavailable")
	})

	resource := fake.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(current.Namespace)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	clock := &gapTestClock{current: time.Now()}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	reboots := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel, gapCaptureNow: clock.Now}

	var captures int

	go reboots.collect(ctx, func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++
		started := time.Now().UTC()
		snapshot := gapTestSnapshot(node.Name, node.UID, started, time.Now().UTC(), "boot-a")

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	})

	monitor := &policyObservationMonitors{reboots: reboots}
	monitor.watchGap("default/upgrade", "watch interrupted")
	require.NoError(t, reboots.flush(ctx))

	clock.Step(time.Minute)

	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool), monitor: monitor}
	options := metav1.ListOptions{ResourceVersion: "678660"}

	watcher, _, done := resumeCGUWatch(ctx, resource, current.Name, &options, tracker, time.Millisecond)
	require.False(t, done)
	require.Nil(t, watcher)
	require.NoError(t, reboots.flush(ctx))
	require.Equal(t, 2, captures)

	reboots.finishCGU("default/upgrade")
	results, _ := reboots.finish(ctx)
	require.Len(t, results, 1)
	require.Equal(t, "unknown", results[0].Status)
}

// TestCGUWatchStartExpiration records an expired watch request before retrying.
func TestCGUWatchStartExpiration(t *testing.T) {
	current := testValidatedCGU()
	fake := testCGUWatchClient(t, current, "935377")
	fake.PrependWatchReactor("clustergroupupgrades", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, nil, apierrors.NewResourceExpired("too old resource version")
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	reboots := &rebootMonitor{events: make(chan rebootEvent, 4)}
	results, err := startCGUWatch(ctx, &clients.Settings{Interface: fake}, current, "spoke",
		&policyObservationMonitors{reboots: reboots}, nil)
	require.NoError(t, err)

	gap := requireTestEvent(t, reboots.events).transition
	require.Equal(t, "gap", gap.Status)
	require.Contains(t, gap.Reason, "code=410 reason=Expired")

	cancel()

	completionCtx, completionCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer completionCancel()

	require.Equal(t, "failed", awaitTestResult(t, completionCtx, results, "canceled watch").Status)
}

// TestCGUWatchListForbiddenDoesNotEnable ensures the new list permission is checked before the enable patch.
func TestCGUWatchListForbiddenDoesNotEnable(t *testing.T) {
	current := testValidatedCGU()
	patches := 0
	hub := testCGUHub(current.DeepCopy(), interceptor.Funcs{Patch: func(
		ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		patches++

		return fakeClient.Patch(ctx, object, patch, opts...)
	}})
	fake := testCGUWatchClient(t, current, "935377")
	fake.PrependReactor("list", "clustergroupupgrades", func(clienttesting.Action) (bool, runtime.Object, error) {
		resource := schema.GroupResource{Group: "ran.openshift.io", Resource: "clustergroupupgrades"}

		return true, nil, apierrors.NewForbidden(resource, current.Name, errors.New("list denied"))
	})
	hub.Interface = fake
	monitor := &rebootMonitor{events: make(chan rebootEvent, 4)}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, err := runConfiguredCGUAttempt(ctx, hub,
		rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace}, "spoke",
		&policyObservationMonitors{reboots: monitor}, nil)
	require.True(t, apierrors.IsForbidden(err))
	require.Zero(t, patches)
	require.Empty(t, monitor.events)
}

// TestCGUWatchRejectsReplacedCGU prevents a fresh list from adopting another CGU with the same name.
func TestCGUWatchRejectsReplacedCGU(t *testing.T) {
	current := testValidatedCGU()
	replacement := current.DeepCopy()
	replacement.UID = "replacement-uid"
	fake := testCGUWatchClient(t, replacement, "935377")
	watchCalls := 0

	fake.PrependWatchReactor("clustergroupupgrades", func(clienttesting.Action) (bool, watch.Interface, error) {
		watchCalls++

		return true, watch.NewRaceFreeFake(), nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	monitor := &rebootMonitor{events: make(chan rebootEvent, 4)}
	results, err := startCGUWatch(ctx, &clients.Settings{Interface: fake}, current, "spoke", monitor, nil)
	require.ErrorIs(t, err, errCGURequiresRevalidation)
	require.Nil(t, results)
	require.Zero(t, watchCalls)

	resource := fake.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(current.Namespace)
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool), monitor: monitor}
	options := metav1.ListOptions{ResourceVersion: "678660"}

	watcher, result, done := resumeCGUWatch(ctx, resource, current.Name, &options, tracker, time.Millisecond)
	require.True(t, done)
	require.Nil(t, watcher)
	require.Equal(t, "failed", result.Status)
	require.Contains(t, result.Error, "was replaced")
	require.Zero(t, watchCalls)
}

// TestCGUWatchRejectsIncompleteLists avoids starting from an ambiguous or missing collection version.
func TestCGUWatchRejectsIncompleteLists(t *testing.T) {
	current := testValidatedCGU()
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	item := unstructured.Unstructured{Object: object}
	wrong := item.DeepCopy()
	wrong.SetName("another-upgrade")

	for _, test := range []struct {
		name    string
		items   []unstructured.Unstructured
		version string
		message string
	}{
		{name: "missing CGU", version: "935377", message: "not found"},
		{name: "wrong CGU", items: []unstructured.Unstructured{*wrong}, version: "935377", message: "unexpected selection"},
		{name: "multiple CGUs", items: []unstructured.Unstructured{item, *wrong}, version: "935377",
			message: "unexpected selection"},
		{name: "missing collection version", items: []unstructured.Unstructured{item},
			message: "collection resource version"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := testCGUWatchClient(t, current, "935377")
			fake.PrependReactor("list", "clustergroupupgrades", func(clienttesting.Action) (bool, runtime.Object, error) {
				list := &unstructured.UnstructuredList{Items: test.items}
				list.SetGroupVersionKind(cguv1alpha1.SchemeGroupVersion.WithKind("ClusterGroupUpgradeList"))
				list.SetResourceVersion(test.version)

				return true, list, nil
			})
			resource := fake.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
				Namespace(current.Namespace)

			_, _, err := listCGUWatchSnapshot(t.Context(), resource, current.Name)
			require.ErrorContains(t, err, test.message)
		})
	}
}

// TestCGUWatchForbiddenEventStopsMonitoring preserves the error and incomplete policy observation.
func TestCGUWatchForbiddenEventStopsMonitoring(t *testing.T) {
	current := testValidatedCGU()
	reboots := &rebootMonitor{events: make(chan rebootEvent, 4)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool),
		monitor: &policyObservationMonitors{reboots: reboots}}
	options := metav1.ListOptions{ResourceVersion: "935377"}

	result, action := tracker.handleCGUWatchEvent(watch.Event{Type: watch.Error,
		Object: &metav1.Status{Code: 403, Reason: metav1.StatusReasonForbidden, Message: "watch denied"}}, true, &options)
	require.Equal(t, cguWatchFinished, action)
	require.Equal(t, "failed", result.Status)
	require.Contains(t, result.Error, "watch denied")
	require.Contains(t, strings.Join(reboots.notices, "\n"), "code=403 reason=Forbidden")
	require.Equal(t, "gap", requireTestEvent(t, reboots.events).transition.Status)
	require.Equal(t, "unknown", requireTestEvent(t, reboots.events).transition.Status)
}

// TestCGUWatchErrorDecoding handles the status shapes received from typed and dynamic watches.
func TestCGUWatchErrorDecoding(t *testing.T) {
	tests := []struct {
		name    string
		object  runtime.Object
		message string
		expired bool
	}{
		{name: "typed status", object: &metav1.Status{Code: 410, Reason: metav1.StatusReasonExpired, Message: "too old"},
			message: "code=410 reason=Expired", expired: true},
		{name: "unstructured status", object: &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Status", "code": int64(410), "reason": "Expired", "message": "too old",
		}}, message: "code=410 reason=Expired", expired: true},
		{name: "missing status", message: "no status object"},
		{name: "unexpected object", object: &metav1.PartialObjectMetadata{}, message: "unexpected object type"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := cguWatchEventError(test.object)
			require.Error(t, err)
			require.Contains(t, describeCGUWatchError(err), test.message)
			require.Equal(t, test.expired, apierrors.IsResourceExpired(err))
		})
	}
}

// TestCGUWatchOnHubReadOnly checks a real list/watch boundary only when explicitly configured.
func TestCGUWatchOnHubReadOnly(t *testing.T) {
	kubeconfig := os.Getenv("ECO_RDSCORE_UPDATE_TEST_HUB_KUBECONFIG")
	cgu := os.Getenv("ECO_RDSCORE_UPDATE_TEST_HUB_CGU")

	if kubeconfig == "" || cgu == "" {
		t.Skip("Set ECO_RDSCORE_UPDATE_TEST_HUB_KUBECONFIG and ECO_RDSCORE_UPDATE_TEST_HUB_CGU for read-only checks")
	}

	parts := strings.SplitN(cgu, "/", 2)
	require.Len(t, parts, 2, "CGU must be in namespace/name form")
	require.NotEmpty(t, parts[0])
	require.NotEmpty(t, parts[1])

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)

	hub, err := dynamic.NewForConfig(config)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	resource := hub.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).Namespace(parts[0])
	snapshot, version, err := listCGUWatchSnapshot(ctx, resource, parts[1])
	require.NoError(t, err)
	require.NotEmpty(t, snapshot.GetUID())
	require.NotEmpty(t, version)

	watcher, err := resource.Watch(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", parts[1]).String(), ResourceVersion: version,
	})
	require.NoError(t, err)
	require.NotNil(t, watcher)

	defer watcher.Stop()

	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			t.Logf("CGU %s: list and watch available from collection resource version %s", cgu, version)

			return
		case <-ctx.Done():
			t.Fatalf("watch did not stay open: %v", ctx.Err())
		case event, open := <-watcher.ResultChan():
			require.True(t, open, "watch closed before the read-only check finished")

			if event.Type == watch.Error {
				t.Fatalf("watch failed: %s", describeCGUWatchError(cguWatchEventError(event.Object)))
			}
		}
	}
}
