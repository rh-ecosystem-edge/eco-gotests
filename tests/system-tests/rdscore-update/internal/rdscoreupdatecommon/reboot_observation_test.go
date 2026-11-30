//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/config"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestApplicationAutoSyncTransitions checks disabling, restoring settings, and explicitly enabling an application.
func TestApplicationAutoSyncTransitions(t *testing.T) {
	t.Run("disable and enable preserves policy", func(t *testing.T) {
		state := newTestArgoCDAutoSyncState(t, map[string]interface{}{
			"enabled": true, "prune": true, "selfHeal": true,
		})

		require.NoError(t, updateApplicationAutoSync(t.Context(), state, argoCDAutoSyncDisabled))
		application, err := getApplication(t.Context(), state.builder)
		require.NoError(t, err)
		_, enabled, err := applicationAutoSync(application)
		require.NoError(t, err)
		require.False(t, enabled)
		require.True(t, state.restoreRequired)

		require.NoError(t, updateApplicationAutoSync(t.Context(), state, argoCDAutoSyncEnabled))
		application, err = getApplication(t.Context(), state.builder)
		require.NoError(t, err)
		policy, enabled, err := applicationAutoSync(application)
		require.NoError(t, err)
		require.True(t, enabled)
		require.Equal(t, true, policy["prune"])
		require.Equal(t, true, policy["selfHeal"])
	})

	t.Run("enable an initially disabled application", func(t *testing.T) {
		state := newTestArgoCDAutoSyncState(t, nil)
		require.NoError(t, updateApplicationAutoSync(t.Context(), state, argoCDAutoSyncEnabled))

		application, err := getApplication(t.Context(), state.builder)
		require.NoError(t, err)
		_, enabled, err := applicationAutoSync(application)
		require.NoError(t, err)
		require.True(t, enabled)
	})
}

// newTestArgoCDAutoSyncState creates a fake application with the supplied automated sync policy.
func newTestArgoCDAutoSyncState(t *testing.T, automated map[string]interface{}) *ArgoCDAutoSyncState {
	t.Helper()

	application := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]interface{}{"name": "clusters", "namespace": "openshift-gitops"},
		"spec":     map[string]interface{}{"project": "default"},
	}}
	if automated != nil {
		require.NoError(t, unstructured.SetNestedMap(application.Object, automated, "spec", "syncPolicy", "automated"))
	}

	hub := clients.GetTestClients(clients.TestClientParams{
		K8sMockObjects: []runtime.Object{application}, SchemeAttachers: []clients.SchemeAttacher{argocdtypes.AddToScheme},
	})
	require.NotNil(t, hub)

	builder := argocd.NewApplicationBuilder(hub, "clusters", "openshift-gitops")
	require.NoError(t, builder.GetError())

	return &ArgoCDAutoSyncState{builder: builder, initialized: true}
}

// TestImageInventoryComparison checks image IDs, digest differences, and pin changes with equal pinned counts.
func TestImageInventoryComparison(t *testing.T) {
	before, err := parseCachedImages(`{"images":[
		{"id":"image-a","repoDigests":["mirror-a/repo@sha256:a"],"pinned":true},
		{"id":"image-b","repoDigests":["mirror-a/repo@sha256:b"],"pinned":false},
		{"id":"image-c","repoTags":["local:test"],"pinned":false}]}`)
	require.NoError(t, err)

	after, err := parseCachedImages(`{"images":[
		{"id":"image-a","repoDigests":["mirror-b/repo@sha256:a"],"pinned":false},
		{"id":"image-d","repoDigests":["mirror-a/repo@sha256:d"],"pinned":true},
		{"id":"image-c","repoTags":["local:test"],"pinned":false}]}`)
	require.NoError(t, err)

	observation := ImageCacheObservation{}
	err = compareImageSnapshots(&observation,
		nodeImageSnapshot{Node: "node-a", UID: "same-node", Images: before},
		nodeImageSnapshot{Node: "node-a", UID: "same-node", Images: after})
	require.NoError(t, err)
	require.Equal(t, 3, *observation.TotalBefore)
	require.Equal(t, 3, *observation.TotalAfter)
	require.Equal(t, 1, *observation.PinnedBefore)
	require.Equal(t, 1, *observation.PinnedAfter)
	require.Equal(t, "image-d", observation.Added[0].ID)
	require.Equal(t, "image-b", observation.Removed[0].ID)
	require.Equal(t, []string{"sha256:d"}, observation.AddedDigests)
	require.Equal(t, []string{"sha256:b"}, observation.RemovedDigests)
	require.Equal(t, []imagePinChange{{ID: "image-a", Before: true, After: false}}, observation.PinChanges)
	require.True(t, hasPinnedImageChanges(observation))
}

// TestPinnedDigestReplacement checks a changed pinned digest even when the image ID and pin count stay the same.
func TestPinnedDigestReplacement(t *testing.T) {
	pinned := true
	before := nodeImageSnapshot{Node: "node-a", UID: "same-node", Images: []cachedImage{
		{ID: "image-a", RepoDigests: []string{"registry/repo@sha256:old"}, Pinned: &pinned},
	}}
	after := nodeImageSnapshot{Node: "node-a", UID: "same-node", Images: []cachedImage{
		{ID: "image-a", RepoDigests: []string{"registry/repo@sha256:new"}, Pinned: &pinned},
	}}

	observation := ImageCacheObservation{}
	require.NoError(t, compareImageSnapshots(&observation, before, after))
	require.Empty(t, observation.Added)
	require.Empty(t, observation.Removed)
	require.Equal(t, []string{"sha256:new"}, observation.PinnedAddedDigests)
	require.Equal(t, []string{"sha256:old"}, observation.PinnedRemovedDigests)
	require.True(t, hasPinnedImageChanges(observation))
}

// TestImageInventoryValidation checks malformed, duplicate, and missing pin-state handling.
func TestImageInventoryValidation(t *testing.T) {
	_, err := parseCachedImages(`{"images":[{"id":"same"},{"id":"same"}]}`)
	require.ErrorContains(t, err, "duplicate image ID")

	_, err = parseCachedImages(`{"unexpected":[]}`)
	require.ErrorContains(t, err, "no images field")

	images, err := parseCachedImages(`{"images":[{"id":"unknown-pin"}]}`)
	require.NoError(t, err)

	_, known := countPinnedImages(images)
	require.False(t, known)

	observation := ImageCacheObservation{}
	err = compareImageSnapshots(&observation,
		nodeImageSnapshot{Node: "node-a", UID: "same-node", Images: images},
		nodeImageSnapshot{Node: "node-a", UID: "same-node", Images: images})
	require.ErrorContains(t, err, "pin state")
	require.Nil(t, observation.PinnedBefore)
}

// TestImageCaptureRetryClassification checks temporary failures and permanent command errors.
func TestImageCaptureRetryClassification(t *testing.T) {
	require.True(t, isRetryableImageCaptureError(apierrors.NewServiceUnavailable("temporarily unavailable")))
	require.True(t, isRetryableImageCaptureError(errNodeDaemonUnavailable))
	require.True(t, isRetryableImageCaptureError(errors.New("rpc error: code = Unavailable desc = CRI is restarting")))
	require.False(t, isRetryableImageCaptureError(apierrors.NewForbidden(
		schema.GroupResource{Resource: "pods"}, "daemon", errors.New("access denied"))))
	require.False(t, isRetryableImageCaptureError(errors.New("crictl: command not found")))
}

// TestPolicyMonitorFanout checks that both monitors receive transitions and image monitoring tracks watch gaps.
func TestPolicyMonitorFanout(t *testing.T) {
	reboots := &rebootMonitor{events: make(chan policyTransition, 1)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 2)}
	monitors := &policyObservationMonitors{reboots: reboots, images: images}
	event := policyTransition{CGU: "default/upgrade", Policy: "policy-a", Status: "observed"}

	monitors.enqueue(event)
	require.Equal(t, event, <-reboots.events)
	require.Equal(t, event, (<-images.events).transition)

	markPolicyObservationGap(monitors, event.CGU, "watch interrupted")

	gap := (<-images.events).transition
	require.Equal(t, "gap", gap.Status)
	require.Equal(t, event.CGU, gap.CGU)
}

// TestImageMonitorReestablishesBaselines checks that failed and missed observations do not become zero changes.
func TestImageMonitorReestablishesBaselines(t *testing.T) {
	monitor := &imageCacheMonitor{
		cluster: "spoke", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}},
		baselines: make(map[string]nodeImageSnapshot), gaps: make(map[string]bool),
	}
	baselineEvent := policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: time.Now(), Status: "baseline"}
	monitor.recordBaselines(baselineEvent, map[string]nodeImageResult{"node-a": {err: errors.New("unavailable")}})
	require.Equal(t, "unknown", monitor.results[0].Status)

	pinned := false
	snapshot := nodeImageSnapshot{Node: "node-a", UID: "node-uid", CapturedAt: time.Now(),
		Images: []cachedImage{{ID: "image-a", Pinned: &pinned}}}
	policy := policyTransition{CGU: "default/upgrade", Policy: "policy-a", ObservedAt: time.Now(), Status: "observed"}
	monitor.recordSnapshots(policy, map[string]nodeImageResult{"node-a": {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[1].Status)
	require.Contains(t, monitor.results[1].Error, "baseline was unavailable")

	policy.Policy = "policy-b"
	monitor.recordSnapshots(policy, map[string]nodeImageResult{"node-a": {snapshot: snapshot}})
	require.Equal(t, "ok", monitor.results[2].Status)

	monitor.recordUnobserved(policyTransition{CGU: policy.CGU, Policy: "missed", Status: "unknown", Reason: "watch gap"})
	policy.Policy = "policy-c"

	snapshot.Images = append(snapshot.Images, cachedImage{ID: "image-b", Pinned: &pinned})
	monitor.recordSnapshots(policy, map[string]nodeImageResult{"node-a": {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[4].Status)
	require.Len(t, monitor.results[4].Added, 1)

	policy.Policy = "policy-d"
	monitor.recordSnapshots(policy, map[string]nodeImageResult{"node-a": {snapshot: snapshot}})
	require.Equal(t, "ok", monitor.results[5].Status)
}

// TestImageMonitorTransitionOverlap checks that delayed snapshots do not claim policy-specific results.
func TestImageMonitorTransitionOverlap(t *testing.T) {
	first := time.Now().UTC()
	second := first.Add(time.Second)
	pinned := false
	monitor := &imageCacheMonitor{
		cluster: "spoke", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}},
		baselines: map[string]nodeImageSnapshot{"node-a": {Node: "node-a", UID: "node-uid", CapturedAt: first,
			Images: []cachedImage{{ID: "image-a", Pinned: &pinned}}}}, gaps: make(map[string]bool),
		transitions: []policyTransition{{Policy: "policy-a", Status: "observed", ObservedAt: first},
			{Policy: "policy-b", Status: "observed", ObservedAt: second}},
	}
	snapshot := monitor.baselines["node-a"]
	snapshot.CapturedAt = second.Add(time.Second)

	monitor.recordSnapshots(monitor.transitions[0], map[string]nodeImageResult{"node-a": {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Contains(t, monitor.results[0].Error, "overlaps")

	monitor.recordSnapshots(monitor.transitions[1], map[string]nodeImageResult{"node-a": {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[1].Status)
	require.Contains(t, monitor.results[1].Error, "missed")
}

// TestImageMonitorQueueOverflow checks that overflowed and queued policies are recorded as unknown.
func TestImageMonitorQueueOverflow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	monitor := &imageCacheMonitor{
		cluster: "spoke", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}},
		baselines: make(map[string]nodeImageSnapshot), gaps: make(map[string]bool),
		events: make(chan imageCacheEvent, 1), done: make(chan struct{}), cancel: cancel,
	}
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "one", Status: "observed"})
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "two", Status: "observed"})
	require.True(t, monitor.isAbandoned())

	go monitor.collect(ctx)

	results, _, incomplete := monitor.finish(t.Context())
	require.True(t, incomplete)
	require.Len(t, results, 2)
	require.Equal(t, "unknown", results[0].Status)
	require.Equal(t, "unknown", results[1].Status)
}

const (
	firstBoot  = "14fc566dfadd4f51aa3ff1111b329897"
	secondBoot = "824a9c3553ee45a690a4db7b862fb70c"
	thirdBoot  = "0c23cc1756dd445aab0cb0c620dab0d3"
)

// TestRetryAPIRead checks recovery, permanent errors, and cancellation without contacting a cluster.
func TestRetryAPIRead(t *testing.T) {
	t.Run("recovers from transient errors", func(t *testing.T) {
		attempts := 0
		err := retryAPIReadWithTiming(t.Context(), "reading CGU", time.Millisecond, time.Second, time.Second,
			func(ctx context.Context) error {
				attempts++
				if attempts < 3 {
					return apierrors.NewServiceUnavailable("temporarily unavailable")
				}

				return nil
			})
		require.NoError(t, err)
		require.Equal(t, 3, attempts)
	})

	t.Run("preserves not found without retry", func(t *testing.T) {
		attempts := 0
		notFound := apierrors.NewNotFound(schema.GroupResource{Resource: "clustergroupupgrades"}, "upgrade")
		err := retryAPIReadWithTiming(t.Context(), "reading CGU", time.Millisecond, time.Second, time.Second,
			func(ctx context.Context) error {
				attempts++

				return notFound
			})
		require.True(t, apierrors.IsNotFound(err))
		require.Equal(t, 1, attempts)
	})

	t.Run("retains the last error on timeout", func(t *testing.T) {
		err := retryAPIReadWithTiming(t.Context(), "reading CGU", time.Millisecond, 25*time.Millisecond, time.Second,
			func(ctx context.Context) error { return io.ErrUnexpectedEOF })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})

	t.Run("stops when the context is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		attempts := 0
		err := retryAPIReadWithTiming(ctx, "reading CGU", time.Second, time.Second, time.Second,
			func(requestCtx context.Context) error {
				attempts++

				cancel()

				return io.EOF
			})
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, 1, attempts)
	})
}

// TestJournalBootHistoryAndRebootCounts checks journal parsing, reboot counts, and missing or replaced baselines.
func TestJournalBootHistoryAndRebootCounts(t *testing.T) {
	output := "IDX BOOT ID FIRST ENTRY LAST ENTRY\n" +
		" -2 " + firstBoot + " first last\n" +
		" -1 " + secondBoot + " first last\n" +
		" 0 " + thirdBoot + " first last\n"

	boots, err := parseJournalBootIDs(output)
	require.NoError(t, err)
	require.Equal(t, []string{firstBoot, secondBoot, thirdBoot}, boots)

	before := nodeBootSnapshot{Node: "node-a", UID: "same-node", BootID: firstBoot}
	after := nodeBootSnapshot{Node: "node-a", UID: "same-node", BootID: thirdBoot, BootIDs: boots}
	count, err := countNodeReboots(before, after)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	after.BootIDs = boots[1:]
	_, err = countNodeReboots(before, after)
	require.ErrorContains(t, err, "baseline boot is missing")

	after.UID = "replacement"
	_, err = countNodeReboots(before, after)
	require.ErrorContains(t, err, "was replaced")
}

// TestJournalRejectsMissingCurrentBootAndDuplicateEntries checks that invalid journal histories are rejected.
func TestJournalRejectsMissingCurrentBootAndDuplicateEntries(t *testing.T) {
	_, err := parseJournalBootIDs("-1 " + firstBoot + " first last\n")
	require.ErrorContains(t, err, "current boot")

	_, err = parseJournalBootIDs("-1 " + firstBoot + " first last\n0 " + firstBoot + " first last\n")
	require.ErrorContains(t, err, "duplicate")
}

// TestMoreThanOneRebootIsReportedAsWarning checks that two observed reboots produce a warning and retain boot IDs.
func TestMoreThanOneRebootIsReportedAsWarning(t *testing.T) {
	monitor := &rebootMonitor{}
	observation := RebootObservation{Node: "node-a", CGU: "default/upgrade", Policy: "policy-a"}
	monitor.applySnapshot(&observation,
		nodeBootSnapshot{Node: "node-a", UID: "same-node", BootID: firstBoot},
		nodeBootSnapshot{
			Node: "node-a", UID: "same-node", BootID: thirdBoot, BootIDs: []string{firstBoot, secondBoot, thirdBoot},
		})

	require.Equal(t, "warning", observation.Status)
	require.Equal(t, 2, *observation.Count)
	require.Equal(t, []string{secondBoot, thirdBoot}, observation.BootIDs)
	require.Empty(t, monitor.notices)
}

// TestPolicyIndexTracksManagedPoliciesForUpgrade checks policy transitions against CGU remediation progress.
func TestPolicyIndexTracksManagedPoliciesForUpgrade(t *testing.T) {
	monitor := &rebootMonitor{events: make(chan policyTransition, 4)}
	tracker := &policyTracker{
		key: "default/upgrade", cluster: "spoke", uid: "cgu-uid", policies: []string{"policy-a", "policy-b"},
		reported: make(map[string]bool), monitor: monitor,
	}
	index := 0
	cguObj := &cguv1alpha1.ClusterGroupUpgrade{
		ObjectMeta: metav1.ObjectMeta{UID: "cgu-uid"},
		Status: cguv1alpha1.ClusterGroupUpgradeStatus{
			ManagedPoliciesForUpgrade: []cguv1alpha1.ManagedPolicyForUpgrade{{Name: "policy-a"}, {Name: "policy-b"}},
			Status: cguv1alpha1.UpgradeStatus{
				CurrentBatchRemediationProgress: map[string]*cguv1alpha1.ClusterRemediationProgress{
					"spoke": {State: cguv1alpha1.InProgress, PolicyIndex: &index},
				},
			},
		},
	}

	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cguObj)
	require.NoError(t, err)

	_, done := tracker.observeObject(object)
	require.False(t, done)

	index = 1
	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(cguObj)
	require.NoError(t, err)

	_, done = tracker.observeObject(object)
	require.False(t, done)
	require.Equal(t, "policy-a", (<-monitor.events).Policy)

	cguObj.Status.Status.CurrentBatchRemediationProgress["spoke"].State = cguv1alpha1.Completed
	cguObj.Status.Status.CompletedAt = metav1.Now()
	cguObj.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue, Reason: "Completed"}}
	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(cguObj)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)
	require.Equal(t, "policy-b", (<-monitor.events).Policy)
}

// TestCGUWatchWaitsForCompletionAndTracksPolicies checks policy tracking and completed-at handling with a fake hub.
func TestCGUWatchWaitsForCompletionAndTracksPolicies(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, cguv1alpha1.AddToScheme(scheme))

	disabled := false
	initial := &cguv1alpha1.ClusterGroupUpgrade{
		TypeMeta: metav1.TypeMeta{APIVersion: "ran.openshift.io/v1alpha1", Kind: "ClusterGroupUpgrade"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "upgrade", Namespace: "default", UID: "cgu-uid", ResourceVersion: "1",
		},
		Spec: cguv1alpha1.ClusterGroupUpgradeSpec{Enable: &disabled, ManagedPolicies: []string{"policy-a", "policy-b"}},
	}

	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme, initial)
	hub := &clients.Settings{Interface: dynamicClient}
	monitor := &rebootMonitor{events: make(chan policyTransition, 4)}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	resultChannel := startCGUWatch(ctx, hub, initial, "spoke", monitor, nil)
	resource := dynamicClient.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace("default")

	index := 0
	initial.Status.ManagedPoliciesForUpgrade = []cguv1alpha1.ManagedPolicyForUpgrade{
		{Name: "policy-a"}, {Name: "policy-b"},
	}
	initial.Status.Status.CurrentBatchRemediationProgress = map[string]*cguv1alpha1.ClusterRemediationProgress{
		"spoke": {State: cguv1alpha1.InProgress, PolicyIndex: &index},
	}
	updateFakeCGU(t, ctx, resource, initial)

	index = 1

	updateFakeCGU(t, ctx, resource, initial)

	initial.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue, Reason: "Completed"}}
	initial.Status.Status.CurrentBatchRemediationProgress["spoke"].State = cguv1alpha1.Completed
	updateFakeCGU(t, ctx, resource, initial)

	select {
	case result := <-resultChannel:
		t.Fatalf("CGU finished before post-completion actions: %+v", result)
	case <-time.After(50 * time.Millisecond):
	}

	initial.Status.Status.CompletedAt = metav1.Now()
	updateFakeCGU(t, ctx, resource, initial)

	select {
	case result := <-resultChannel:
		require.Equal(t, "succeeded", result.Status)
	case <-ctx.Done():
		t.Fatal("CGU watch did not report completion")
	}

	require.Equal(t, "policy-a", (<-monitor.events).Policy)
	require.Equal(t, "policy-b", (<-monitor.events).Policy)
}

// updateFakeCGU updates cguObj through a fake dynamic resource and fails t if conversion or update fails.
func updateFakeCGU(
	t *testing.T, ctx context.Context, resource dynamic.ResourceInterface, cguObj *cguv1alpha1.ClusterGroupUpgrade) {
	t.Helper()

	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cguObj)
	require.NoError(t, err)
	_, err = resource.Update(ctx, &unstructured.Unstructured{Object: object}, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// TestUpgradeOrderRejectsDependentBeforeBlocker checks that a configured blocker must precede its dependent CGU.
func TestUpgradeOrderRejectsDependentBeforeBlocker(t *testing.T) {
	upgrades := []rdscoreupdateconfig.Upgrade{
		{Name: "second", Namespace: "default", BlockingCRs: []rdscoreupdateconfig.ResourceRef{
			{Name: "first", Namespace: "default"},
		}},
		{Name: "first", Namespace: "default"},
	}

	require.ErrorContains(t, validateUpgradeOrder(upgrades), "must appear after")

	upgrades[0], upgrades[1] = upgrades[1], upgrades[0]
	require.NoError(t, validateUpgradeOrder(upgrades))
}

// TestCGUSelectionIncludesExplicitClustersAndLabelSelectors checks that explicit and selector targets are combined.
func TestCGUSelectionIncludesExplicitClustersAndLabelSelectors(t *testing.T) {
	cguObj := &cguv1alpha1.ClusterGroupUpgrade{Spec: cguv1alpha1.ClusterGroupUpgradeSpec{
		Clusters: []string{"cluster-a"},
		ClusterLabelSelectors: []metav1.LabelSelector{{
			MatchLabels: map[string]string{"group": "core"},
		}},
	}}
	clusters := []clusterv1.ManagedCluster{
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b", Labels: map[string]string{"group": "core"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c", Labels: map[string]string{"group": "other"}}},
	}

	selected, err := selectedCGUClusters(cguObj, clusters)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"cluster-a": true, "cluster-b": true}, selected)
}

// TestStageCGUDisabledThenEnableWithoutChangingItsConfiguration checks staging after a transient read error,
// enablement, and reuse rejection.
func TestStageCGUDisabledThenEnableWithoutChangingItsConfiguration(t *testing.T) {
	transientFailures := 0
	hub := clients.GetTestClients(clients.TestClientParams{
		SchemeAttachers: []clients.SchemeAttacher{cguv1alpha1.AddToScheme},
		InterceptorFuncs: interceptor.Funcs{Get: func(
			ctx context.Context, fakeClient client.WithWatch, key client.ObjectKey,
			object client.Object, opts ...client.GetOption) error {
			if key.Name == "upgrade" && transientFailures == 0 {
				transientFailures++

				return apierrors.NewServiceUnavailable("temporary hub outage")
			}

			return fakeClient.Get(ctx, key, object, opts...)
		}},
	})
	require.NotNil(t, hub)

	enabled := true
	upgrade := rdscoreupdateconfig.Upgrade{
		Name: "upgrade", Namespace: "default", Enable: &enabled, Clusters: []string{"spoke"},
		ManagedPolicies: []string{"policy-a"}, TimeoutMinutes: 10,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	require.NoError(t, stageCGU(ctx, hub, upgrade))
	require.Equal(t, 1, transientFailures)

	key := client.ObjectKey{Namespace: "default", Name: "upgrade"}
	staged, err := getWorkflowCGU(ctx, hub, key)
	require.NoError(t, err)
	require.NotNil(t, staged.Spec.Enable)
	require.False(t, *staged.Spec.Enable)
	require.Equal(t, []string{"policy-a"}, staged.Spec.ManagedPolicies)

	enableOnly := rdscoreupdateconfig.Upgrade{Name: "upgrade", Namespace: "default", Enable: &enabled}
	require.NoError(t, ApplyClusterGroupUpgrade(ctx, hub, enableOnly))
	updated, err := getWorkflowCGU(ctx, hub, key)
	require.NoError(t, err)
	require.True(t, *updated.Spec.Enable)
	require.Equal(t, staged.Spec.ManagedPolicies, updated.Spec.ManagedPolicies)
	require.Equal(t, staged.Spec.Clusters, updated.Spec.Clusters)
	require.Equal(t, 10, updated.Spec.RemediationStrategy.Timeout)
	require.ErrorContains(t, stageCGU(ctx, hub, upgrade), "enabled or started")
}

// TestStagedCGUWithTerminalFailureCannotBeReused checks that a disabled CGU with terminal failure is rejected.
func TestStagedCGUWithTerminalFailureCannotBeReused(t *testing.T) {
	disabled := false
	current := &cguv1alpha1.ClusterGroupUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: "default"},
		Spec:       cguv1alpha1.ClusterGroupUpgradeSpec{Enable: &disabled},
		Status: cguv1alpha1.ClusterGroupUpgradeStatus{Conditions: []metav1.Condition{
			{Type: "Succeeded", Status: metav1.ConditionFalse, Reason: "Failed"},
		}},
	}

	require.ErrorContains(t, validateCGUNotStarted(current), "terminal status")
}

// TestStagedCGUOrderIncludesPreservedBlockers checks blocker ordering against the staged CGUs on the fake hub.
func TestStagedCGUOrderIncludesPreservedBlockers(t *testing.T) {
	first := &cguv1alpha1.ClusterGroupUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "default"},
		Spec: cguv1alpha1.ClusterGroupUpgradeSpec{BlockingCRs: []cguv1alpha1.BlockingCR{
			{Name: "second", Namespace: "default"},
		}},
	}
	second := &cguv1alpha1.ClusterGroupUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "default"}}
	hub := clients.GetTestClients(clients.TestClientParams{
		K8sMockObjects:  []runtime.Object{first, second},
		SchemeAttachers: []clients.SchemeAttacher{cguv1alpha1.AddToScheme},
	})

	require.NotNil(t, hub)

	configured := []rdscoreupdateconfig.Upgrade{{Name: "first", Namespace: "default"},
		{Name: "second", Namespace: "default"}}
	require.ErrorContains(t, validateStagedCGUOrder(t.Context(), hub, configured), "must appear after")
}

// TestSpokeRebootBaselineReadOnly checks boot-history collection on a spoke when read-only checks are enabled.
// It requires ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE and otherwise skips when the checks are disabled.
func TestSpokeRebootBaselineReadOnly(t *testing.T) {
	if os.Getenv("ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS") != "true" {
		t.Skip("Set ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS=true to check the spoke")
	}

	spokePath := os.Getenv("ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE")
	require.NotEmpty(t, spokePath)
	spoke := clients.New(spokePath)
	require.NotNil(t, spoke)

	previousConfig := inittools.GeneralConfig
	inittools.GeneralConfig = &config.GeneralConfig{
		MCONamespace: "openshift-machine-config-operator", MCOConfigDaemonName: "machine-config-daemon",
	}

	t.Cleanup(func() { inittools.GeneralConfig = previousConfig })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	nodes, err := listSpokeNodes(ctx, spoke)
	require.NoError(t, err)

	results := captureNodeBoots(ctx, spoke, nodes)
	require.Len(t, results, len(nodes))

	for _, node := range nodes {
		require.NoError(t, results[node.Name].err, "node %s", node.Name)
		require.NotEmpty(t, results[node.Name].snapshot.BootIDs, "node %s", node.Name)
		t.Logf("node %s: %d retained boot entries", node.Name, len(results[node.Name].snapshot.BootIDs))
	}
}

// TestSpokeImageInventoryReadOnly captures and compares node image inventories when read-only checks are enabled.
// It requires ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE and does not change the spoke or its images.
func TestSpokeImageInventoryReadOnly(t *testing.T) {
	if os.Getenv("ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS") != "true" {
		t.Skip("Set ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS=true to check the spoke")
	}

	spokePath := os.Getenv("ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE")
	require.NotEmpty(t, spokePath)
	spoke := clients.New(spokePath)
	require.NotNil(t, spoke)

	previousConfig := inittools.GeneralConfig
	inittools.GeneralConfig = &config.GeneralConfig{
		MCONamespace: "openshift-machine-config-operator", MCOConfigDaemonName: "machine-config-daemon",
		ReportsDirAbsPath: t.TempDir(),
	}

	t.Cleanup(func() { inittools.GeneralConfig = previousConfig })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	nodes, err := listSpokeNodes(ctx, spoke)
	require.NoError(t, err)

	monitor := startImageCacheMonitor(ctx, spoke, "spoke", nodes, true)
	require.False(t, monitor.isIncomplete(), "image baselines must be complete")

	monitor.enqueue(policyTransition{
		CGU: "read-only", Policy: "inventory-check", ObservedAt: time.Now().UTC(), Status: "observed",
	})
	require.NoError(t, monitor.flush(ctx))
	observations, notices, incomplete := monitor.finish(ctx)
	require.False(t, incomplete, "incomplete image observations: %v", notices)
	require.Len(t, observations, 2*len(nodes))

	for _, observation := range observations {
		require.Contains(t, []string{"baseline", "ok", "warning"}, observation.Status)
		require.NotEmpty(t, observation.SnapshotFile)
		_, err := os.Stat(observation.SnapshotFile)
		require.NoError(t, err)

		if observation.Status != "baseline" {
			t.Logf("node %s: %d images, %d pinned; %d added and %d removed",
				observation.Node, *observation.TotalAfter, *observation.PinnedAfter,
				len(observation.Added), len(observation.Removed))
		}
	}
}

// TestWorkflowPreflightReadOnly checks hub and spoke identity, staged CGUs, and watch access when enabled.
// It requires hub and spoke kubeconfigs and configured upgrades, and skips when read-only checks are disabled.
func TestWorkflowPreflightReadOnly(t *testing.T) {
	if os.Getenv("ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS") != "true" {
		t.Skip("Set ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS=true to check the hub and spoke")
	}

	hubPath := os.Getenv("KUBECONFIG")
	spokePath := os.Getenv("ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE")

	require.NotEmpty(t, hubPath)
	require.NotEmpty(t, spokePath)

	hub := clients.New(hubPath)
	spoke := clients.New(spokePath)

	require.NotNil(t, hub)
	require.NotNil(t, spoke)

	cfg, err := rdscoreupdateconfig.NewConfig()
	require.NoError(t, err)
	require.NotEmpty(t, cfg.Upgrades)
	clusterName, err := configuredSpokeName(cfg)
	require.NoError(t, err)
	require.NoError(t, validateUpgradeOrder(cfg.Upgrades))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	require.NoError(t, validateSpokeIdentity(ctx, hub, spoke, clusterName))
	require.NoError(t, validateCGUTargets(ctx, hub, cfg.Upgrades, clusterName))
	require.NoError(t, validateStagedCGUOrder(ctx, hub, cfg.Upgrades))

	for _, upgrade := range cfg.Upgrades {
		current, getErr := getWorkflowCGU(ctx, hub, client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name})
		require.NoError(t, getErr)
		require.NotNil(t, current.Spec.Enable)
		require.False(t, *current.Spec.Enable, "CGU %s/%s must remain disabled", upgrade.Namespace, upgrade.Name)
		require.True(t, current.Status.Status.StartedAt.IsZero())
		require.Positive(t, current.Spec.RemediationStrategy.Timeout)

		resource := hub.Interface.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
			Namespace(upgrade.Namespace)
		watcher, watchErr := resource.Watch(ctx, metav1.ListOptions{
			FieldSelector:   fields.OneTermEqualSelector("metadata.name", upgrade.Name).String(),
			ResourceVersion: current.ResourceVersion,
		})
		require.NoError(t, watchErr)
		watcher.Stop()
		t.Logf("CGU %s/%s: disabled, timeout %d minutes, watch available",
			upgrade.Namespace, upgrade.Name, current.Spec.RemediationStrategy.Timeout)
	}
}
