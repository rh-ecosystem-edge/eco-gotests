//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2/types"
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
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestWorkflowReportFormatting checks readable reboot counts and preserves structured Ginkgo report data.
func TestWorkflowReportFormatting(t *testing.T) {
	zero, two := 0, 2
	transition := time.Date(2026, 12, 2, 16, 0, 52, 778303990, time.UTC)
	report := upgradeWorkflowReport{
		Cluster: "ecore", StartedAt: transition.Add(-time.Minute), FinishedAt: transition.Add(time.Minute),
		CGUs: []cguWatchResult{{CGU: "ztp/upgrade", Status: "succeeded", Reason: "Completed"}},
		Observations: []RebootObservation{
			{CGU: "ztp/upgrade", Policy: "policy-a", Node: "node-a", Count: &zero,
				RebootsSinceBaseline: &zero, Status: "ok",
				Confidence: "approximate", PolicyObserved: transition, From: transition.Add(-time.Minute),
				To: transition.Add(time.Second)},
			{CGU: "ztp/upgrade", Policy: "policy-a", Node: "node-b", Count: &two,
				RebootsSinceBaseline: &two, Status: "warning",
				Confidence: "approximate", PolicyObserved: transition, BootIDs: []string{"boot-a", "boot-b"}},
			{CGU: "ztp/upgrade", Policy: "policy-b", Node: "node-a", Status: "skipped",
				Confidence: "unknown", PolicyObserved: transition, Error: "policy was already compliant"},
			{CGU: "ztp/upgrade", Policy: "policy-c", Node: "node-b", RebootsSinceBaseline: &two, Status: "unknown",
				Confidence: "unknown", PolicyObserved: transition, Error: "comparison spans a missed observation"},
			{CGU: "ztp/upgrade", Policy: "policy-c", Node: "node-c", Count: &zero, Status: "ok",
				RebootsSinceBaselineError: "initial boot rotated", Confidence: "approximate", PolicyObserved: transition},
		},
		Notices: []string{"capture incomplete"}, ImageCacheEnabled: true,
		ImageCacheNotices: []string{"image baseline incomplete"},
	}

	entry := types.WrapEntryValue(report)
	formatted := entry.String()
	require.Contains(t, formatted, "Cluster: ecore")
	require.Contains(t, formatted, "REBOOTS IN INTERVAL")
	require.Contains(t, formatted, "REBOOTS SINCE BASELINE")
	require.Contains(t, formatted, "ztp/upgrade: succeeded")
	require.Contains(t, formatted, "Reason: Completed")
	require.Equal(t, 1, strings.Count(formatted, "Policy: policy-a"))
	require.Contains(t, formatted, "Transition observed: 2026-12-02T16:00:52.77830399Z")
	require.Regexp(t, `node-a\s+0\s+0\s+OK\s+approximate`, formatted)
	require.Regexp(t, `node-b\s+2\s+2\s+WARNING\s+approximate`, formatted)
	require.Regexp(t, `node-a\s+-\s+-\s+SKIPPED\s+unknown`, formatted)
	require.Regexp(t, `node-b\s+-\s+2\s+UNKNOWN\s+unknown`, formatted)
	require.Regexp(t, `node-c\s+0\s+-\s+OK\s+approximate`, formatted)
	require.Contains(t, formatted, "Boot IDs: boot-a, boot-b")
	require.Contains(t, formatted, "policy was already compliant")
	require.Contains(t, formatted, "comparison spans a missed observation")
	require.Contains(t, formatted, "Since-baseline count unavailable: initial boot rotated")
	require.Contains(t, formatted, "capture incomplete")
	require.Contains(t, formatted, "image baseline incomplete")

	encoded, err := json.Marshal(entry)
	require.NoError(t, err)

	var decoded types.ReportEntryValue
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, formatted, decoded.String())

	var structured upgradeWorkflowReport
	require.NoError(t, json.Unmarshal([]byte(decoded.AsJSON), &structured))
	require.Equal(t, report, structured)
}

// TestImageCacheReportFormatting checks node counts, pinned changes and Ginkgo's structured report data.
func TestImageCacheReportFormatting(t *testing.T) {
	zero, two, four := 0, 2, 4
	pinned, unpinned := true, false
	transition := time.Date(2026, 12, 2, 16, 24, 21, 790611474, time.UTC)
	baselineTime := transition.Add(-time.Minute)
	captureTime := transition.Add(time.Second)
	observations := []ImageCacheObservation{
		{Cluster: "ecore", CGU: "workflow", Policy: "baseline", Node: "node-a", Status: "baseline",
			Confidence: "approximate", PolicyObserved: baselineTime, To: &baselineTime,
			TotalAfter: &four, PinnedAfter: &two, SnapshotFile: "/tmp/baseline.json"},
		{Cluster: "ecore", CGU: "workflow", Policy: "baseline", Node: "node-b", Status: "baseline",
			Confidence: "approximate", PolicyObserved: baselineTime, To: &baselineTime,
			TotalAfter: &zero, PinnedAfter: &zero},
		{Cluster: "ecore", CGU: "ztp/upgrade", Policy: "policy-a", Node: "node-a", Status: "warning",
			Confidence: "approximate", PolicyObserved: transition, From: &baselineTime, To: &captureTime,
			TotalBefore: &four, TotalAfter: &four, PinnedBefore: &two, PinnedAfter: &two,
			Added: []cachedImage{
				{ID: "image-new", Pinned: &pinned, RepoTags: []string{"repo:new"},
					RepoDigests: []string{"repo@sha256:new", "mirror@sha256:new"}},
				{ID: "unpinned-new", Pinned: &unpinned, RepoDigests: []string{"repo@sha256:unpinned-new"}},
			},
			Removed: []cachedImage{
				{ID: "image-old", Pinned: &pinned, RepoDigests: []string{"repo@sha256:old"}},
				{ID: "unpinned-old", Pinned: &unpinned, RepoDigests: []string{"repo@sha256:unpinned-old"}},
			},
			AddedDigests:         []string{"sha256:new", "sha256:unpinned-new"},
			RemovedDigests:       []string{"sha256:old", "sha256:unpinned-old"},
			PinnedAddedDigests:   []string{"sha256:new", "sha256:pin-only"},
			PinnedRemovedDigests: []string{"sha256:old", "sha256:unpin-only"},
			PinChanges: []imagePinChange{
				{ID: "pin-only", Before: false, After: true}, {ID: "unpin-only", Before: true, After: false},
			}},
		{Cluster: "ecore", CGU: "ztp/upgrade", Policy: "policy-a", Node: "node-b", Status: "unknown",
			Confidence: "unknown", PolicyObserved: transition, Error: "capture failed"},
		{Cluster: "ecore", CGU: "ztp/upgrade", Policy: "policy-a", Node: "node-c", Status: "skipped",
			Confidence: "unknown", PolicyObserved: transition, Error: "policy was already compliant"},
	}

	entry := types.WrapEntryValue(imageCacheReport(observations))
	formatted := entry.String()
	require.Contains(t, formatted, "Cluster: ecore")
	require.Equal(t, 1, strings.Count(formatted, "CGU: ztp/upgrade"))
	require.Contains(t, formatted, "Transition observed: 2026-12-02T16:24:21.790611474Z")
	require.Regexp(t, `node-a\s+BASELINE\s+approximate\s+-\s+4\s+-\s+2`, formatted)
	require.Regexp(t, `node-b\s+BASELINE\s+approximate\s+-\s+0\s+-\s+0`, formatted)
	require.Regexp(t, `node-a\s+WARNING\s+approximate\s+4\s+4\s+2\s+2`, formatted)
	require.Regexp(t, `node-b\s+UNKNOWN\s+unknown\s+-\s+-\s+-\s+-`, formatted)
	require.Regexp(t, `node-c\s+SKIPPED\s+unknown\s+-\s+-\s+-\s+-`, formatted)
	require.Contains(t, formatted, "Capture: - -> 2026-12-02T16:23:21.790611474Z")
	require.Contains(t, formatted, "Snapshot: /tmp/baseline.json")
	require.Contains(t, formatted, "Explanation: capture failed")
	require.Contains(t, formatted, "Explanation: policy was already compliant")
	require.Contains(t, formatted, "Digests of pinned images added (1):\n      sha256:new")
	require.Contains(t, formatted, "Digests of pinned images removed (1):\n      sha256:old")
	require.Contains(t, formatted, "Pin state changes: 1 pinned, 1 unpinned")
	require.Contains(t, formatted, "Pinned images added: 1, removed: 1")
	require.Contains(t, formatted, "Pinned digest set changes: 2 added, 2 removed")
	require.NotContains(t, formatted, "pin-only")
	require.NotContains(t, formatted, "unpinned-new")
	require.NotContains(t, formatted, "unpinned-old")
	require.NotContains(t, formatted, "repo:new")
	require.NotContains(t, formatted, "image-new")
	require.Equal(t, "No image cache observations", imageCacheReport(nil).String())

	encoded, err := json.Marshal(entry)
	require.NoError(t, err)

	var decoded types.ReportEntryValue
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, formatted, decoded.String())

	var structured []ImageCacheObservation
	require.NoError(t, json.Unmarshal([]byte(decoded.AsJSON), &structured))
	require.Equal(t, observations, structured)
}

// TestImageCacheReportPinOnlyChanges verifies that pin/unpin operations do not list existing image digests.
func TestImageCacheReportPinOnlyChanges(t *testing.T) {
	pinned, unpinned := true, false
	before := nodeImageSnapshot{Node: "node-a", UID: "same-node", CapturedAt: time.Now(), Images: []cachedImage{
		{ID: "image-a", RepoDigests: []string{"repo@sha256:a"}, Pinned: &unpinned},
		{ID: "image-b", RepoDigests: []string{"repo@sha256:b"}, Pinned: &pinned},
	}}
	after := nodeImageSnapshot{Node: "node-a", UID: "same-node", CapturedAt: before.CapturedAt.Add(time.Second),
		Images: []cachedImage{
			{ID: "image-a", RepoDigests: []string{"repo@sha256:a"}, Pinned: &pinned},
			{ID: "image-b", RepoDigests: []string{"repo@sha256:b"}, Pinned: &unpinned},
		}}

	observation := ImageCacheObservation{Node: "node-a", Status: "warning", Confidence: "approximate"}
	require.NoError(t, compareImageSnapshots(&observation, before, after))
	require.Equal(t, []string{"sha256:a"}, observation.PinnedAddedDigests)
	require.Equal(t, []string{"sha256:b"}, observation.PinnedRemovedDigests)

	formatted := imageCacheReport{observation}.String()
	require.Contains(t, formatted, "Pin state changes: 1 pinned, 1 unpinned")
	require.Contains(t, formatted, "Pinned images added: 0, removed: 0")
	require.NotContains(t, formatted, "sha256:")
	require.NotContains(t, formatted, "image-a")
	require.NotContains(t, formatted, "image-b")
}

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

	formatted := imageCacheReport{observation}.String()
	require.Contains(t, formatted, "Pinned images added: 0, removed: 0")
	require.Contains(t, formatted, "Pinned digest set changes: 1 added, 1 removed")
	require.NotContains(t, formatted, "sha256:")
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

// requireTestEvent receives a synchronously produced event and fails if the channel is empty or closed.
func requireTestEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()

	select {
	case event, open := <-events:
		require.True(t, open, "event channel closed unexpectedly")

		return event
	default:
		t.Fatal("expected event was not produced")

		var zero T

		return zero
	}
}

// awaitTestResult waits for an asynchronous result until ctx expires and fails if the channel closes early.
func awaitTestResult[T any](t *testing.T, ctx context.Context, results <-chan T, description string) T {
	t.Helper()

	select {
	case result, open := <-results:
		require.True(t, open, "%s channel closed unexpectedly", description)

		return result
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", description, ctx.Err())

		var zero T

		return zero
	}
}

// awaitTestSignal waits for a signal until ctx expires and fails if it does not arrive.
func awaitTestSignal(t *testing.T, ctx context.Context, signal <-chan struct{}, description string) {
	t.Helper()

	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", description, ctx.Err())
	}
}

// TestPolicyMonitorFanout checks transition and watch-gap delivery with and without image monitoring.
func TestPolicyMonitorFanout(t *testing.T) {
	reboots := &rebootMonitor{events: make(chan rebootEvent, 1)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 2)}
	monitors := &policyObservationMonitors{reboots: reboots, images: images}
	event := policyTransition{CGU: "default/upgrade", Policy: "policy-a", Status: "observed"}

	monitors.enqueue(event)
	require.Equal(t, event, requireTestEvent(t, reboots.events).transition)
	require.Equal(t, event, requireTestEvent(t, images.events).transition)

	markPolicyObservationGap(monitors, event.CGU, "watch interrupted")

	rebootGap := requireTestEvent(t, reboots.events).transition
	gap := requireTestEvent(t, images.events).transition
	require.Equal(t, "gap", gap.Status)
	require.Equal(t, event.CGU, gap.CGU)
	require.Equal(t, gap, rebootGap)

	monitors.images = nil
	markPolicyObservationGap(monitors, event.CGU, "watch interrupted again")
	require.Equal(t, "gap", requireTestEvent(t, reboots.events).transition.Status)
}

// TestPendingPolicyMonitor checks that events from stale watches are discarded and committed events retain order.
func TestPendingPolicyMonitor(t *testing.T) {
	reboots := &rebootMonitor{events: make(chan rebootEvent, 3)}
	target := &policyObservationMonitors{reboots: reboots}

	var started []string

	reportStart := func(policy string) { started = append(started, policy) }

	discarded := &pendingPolicyMonitor{target: target}
	discarded.policyStarted("stale", reportStart)
	discarded.enqueue(policyTransition{Policy: "stale", Status: "observed"})
	discarded.watchGap("default/stale", "stale watch")
	discarded.discard()
	discarded.policyStarted("also-stale", reportStart)
	discarded.enqueue(policyTransition{Policy: "also-stale", Status: "unknown"})
	require.Empty(t, reboots.events)
	require.Empty(t, started)

	committed := &pendingPolicyMonitor{target: target}
	committed.policyStarted("first", reportStart)
	committed.enqueue(policyTransition{Policy: "first", Status: "observed"})
	committed.watchGap("default/upgrade", "watch interrupted")
	require.Empty(t, started, "policy starts must wait until the enable outcome is known")
	committed.commit()
	committed.policyStarted("second", reportStart)
	committed.enqueue(policyTransition{Policy: "second", Status: "observed"})
	require.Equal(t, []string{"first", "second"}, started)
	require.Equal(t, "first", requireTestEvent(t, reboots.events).transition.Policy)
	require.Equal(t, "gap", requireTestEvent(t, reboots.events).transition.Status)
	require.Equal(t, "second", requireTestEvent(t, reboots.events).transition.Policy)
}

// TestRebootWatchGap checks unknown intervals and baseline recovery after a missed watch transition.
func TestRebootWatchGap(t *testing.T) {
	start := time.Now().UTC()
	baseline := nodeBootSnapshot{Node: "node-a", UID: "node-uid", BootID: "boot-a",
		BootIDs: []string{"boot-a"}, CapturedAt: start}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}},
		baselines: map[string]nodeBootSnapshot{"node-a": baseline}, events: make(chan rebootEvent, 1)}
	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: start.Add(time.Second), Reason: "watch interrupted"}
	monitor.enqueue(gap)

	after := nodeBootSnapshot{Node: "node-a", UID: "node-uid", BootID: "boot-b",
		BootIDs: []string{"boot-a", "boot-b"}, CapturedAt: start.Add(2 * time.Second)}
	transition := policyTransition{CGU: gap.CGU, Policy: "policy-a", Status: "observed", ObservedAt: start}
	monitor.recordSnapshots(transition, map[string]nodeBootResult{"node-a": {snapshot: after}})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Nil(t, monitor.results[0].Count)

	monitor.recordUnobserved(requireTestEvent(t, monitor.events).transition)

	transition.Policy = "policy-b"
	transition.ObservedAt = start.Add(2500 * time.Millisecond)
	after.CapturedAt = start.Add(3 * time.Second)
	monitor.recordSnapshots(transition, map[string]nodeBootResult{"node-a": {snapshot: after}})
	require.Equal(t, "unknown", monitor.results[2].Status)
	require.Nil(t, monitor.results[2].Count)

	transition.Policy = "policy-c"
	transition.ObservedAt = start.Add(3500 * time.Millisecond)
	after.CapturedAt = start.Add(4 * time.Second)
	monitor.recordSnapshots(transition, map[string]nodeBootResult{"node-a": {snapshot: after}})
	require.Equal(t, "ok", monitor.results[3].Status)
	require.Equal(t, 0, *monitor.results[3].Count)
}

// TestRebootsSinceBaseline tracks cumulative counts independently of policy attribution across a watch gap.
func TestRebootsSinceBaseline(t *testing.T) {
	start := time.Now().UTC()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	baseline := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a",
		BootIDs: []string{"boot-a"}, CapturedAt: start}
	monitor := &rebootMonitor{nodes: []corev1.Node{node},
		baselines:        map[string]nodeBootSnapshot{node.Name: baseline},
		initialBaselines: map[string]nodeBootSnapshot{node.Name: baseline}, gaps: make(map[string]bool)}

	event := policyTransition{CGU: "default/upgrade", Policy: "policy-a", ObservedAt: start.Add(time.Second)}
	snapshot := baseline
	snapshot.CapturedAt = start.Add(2 * time.Second)
	monitor.recordSnapshots(event, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, 0, *monitor.results[0].Count)
	require.Equal(t, 0, *monitor.results[0].RebootsSinceBaseline)

	monitor.recordUnobserved(policyTransition{CGU: event.CGU, Policy: "watch-gap", Status: "gap"})
	require.Nil(t, monitor.results[1].RebootsSinceBaseline)

	event.Policy, event.ObservedAt = "policy-b", start.Add(3*time.Second)
	snapshot.BootID, snapshot.BootIDs = "boot-b", []string{"boot-a", "boot-b"}
	snapshot.CapturedAt = start.Add(4 * time.Second)
	monitor.recordSnapshots(event, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[2].Status)
	require.Nil(t, monitor.results[2].Count)
	require.Equal(t, 1, *monitor.results[2].RebootsSinceBaseline)

	event.Policy, event.ObservedAt = "policy-c", start.Add(5*time.Second)
	snapshot.CapturedAt = start.Add(6 * time.Second)
	monitor.recordSnapshots(event, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, 0, *monitor.results[3].Count)
	require.Equal(t, 1, *monitor.results[3].RebootsSinceBaseline)

	event.Policy, event.ObservedAt = "policy-d", start.Add(7*time.Second)
	snapshot.BootID, snapshot.BootIDs = "boot-c", []string{"boot-a", "boot-b", "boot-c"}
	snapshot.CapturedAt = start.Add(8 * time.Second)
	monitor.recordSnapshots(event, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, 1, *monitor.results[4].Count)
	require.Equal(t, 2, *monitor.results[4].RebootsSinceBaseline)

	event.Policy, event.ObservedAt = "policy-e", start.Add(9*time.Second)
	monitor.recordSnapshots(event, map[string]nodeBootResult{node.Name: {err: errors.New("capture failed")}})
	require.Equal(t, "unknown", monitor.results[5].Status)
	require.Nil(t, monitor.results[5].RebootsSinceBaseline)
}

// TestRebootsSinceBaselineUnavailable preserves interval counts when the initial boot is no longer retained.
func TestRebootsSinceBaselineUnavailable(t *testing.T) {
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	initial := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a"}
	previous := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-b"}
	current := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-b", BootIDs: []string{"boot-b"}}
	monitor := &rebootMonitor{nodes: []corev1.Node{node},
		baselines:        map[string]nodeBootSnapshot{node.Name: previous},
		initialBaselines: map[string]nodeBootSnapshot{node.Name: initial}}

	monitor.recordSnapshots(policyTransition{Policy: "policy-a"},
		map[string]nodeBootResult{node.Name: {snapshot: current}})
	require.Equal(t, "ok", monitor.results[0].Status)
	require.Equal(t, 0, *monitor.results[0].Count)
	require.Nil(t, monitor.results[0].RebootsSinceBaseline)
	require.Contains(t, monitor.results[0].RebootsSinceBaselineError, "baseline boot is missing")
}

// TestRebootWatchGapQueueOverflow checks that a dropped gap is still reported as unknown.
func TestRebootWatchGapQueueOverflow(t *testing.T) {
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}},
		events: make(chan rebootEvent, 1), done: make(chan struct{}), cancel: func() {}}
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "skipped", Status: "skipped"})
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap", ObservedAt: time.Now()})

	go monitor.collect(t.Context(), captureNodeBoots)

	results, _ := monitor.finish(t.Context())
	require.Len(t, results, 2)
	require.Equal(t, "unknown", results[1].Status)
	require.Equal(t, "watch-gap", results[1].Policy)
}

// TestFinalRebootObservationWaitsForPolicy verifies that the final checkpoint cannot overlap the last policy capture.
func TestFinalRebootObservationWaitsForPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	baseline := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a",
		BootIDs: []string{"boot-a"}, CapturedAt: time.Now().UTC()}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: baseline}, gaps: make(map[string]bool),
		events: make(chan rebootEvent, 4), done: make(chan struct{}), cancel: cancel}
	started := make(chan struct{})
	release := make(chan struct{})
	captures := 0

	capture := func(ctx context.Context, _ *clients.Settings, _ []corev1.Node) map[string]nodeBootResult {
		captures++
		if captures == 1 {
			close(started)

			select {
			case <-release:
			case <-ctx.Done():
				return map[string]nodeBootResult{node.Name: {err: ctx.Err()}}
			}
		}

		snapshot := baseline
		snapshot.CapturedAt = time.Now().UTC()

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}

	go monitor.collect(ctx, capture)

	monitors := &policyObservationMonitors{reboots: monitor}
	monitors.enqueue(policyTransition{
		CGU: "default/upgrade", Policy: "validator", Status: "observed", ObservedAt: time.Now().UTC(),
	})

	awaitTestSignal(t, ctx, started, "reboot capture start")

	queued := make(chan error, 1)
	go func() { queued <- enqueueFinalObservations(ctx, monitors, nil) }()

	require.Eventually(t, func() bool { return len(monitor.events) == 1 }, time.Second, time.Millisecond)

	monitor.mutex.Lock()
	transitions := len(monitor.transitions)
	monitor.mutex.Unlock()
	require.Equal(t, 1, transitions, "final observation must wait for the policy capture")

	close(release)
	require.NoError(t, awaitTestResult(t, ctx, queued, "final reboot observation"))

	results, notices := monitor.finish(ctx)
	require.Empty(t, notices)
	require.Len(t, results, 2)
	require.Equal(t, []string{"validator", "post-upgrade"}, []string{results[0].Policy, results[1].Policy})
	require.Equal(t, "ok", results[0].Status)
	require.Equal(t, 0, *results[0].Count)
	require.Equal(t, "ok", results[1].Status)
	require.False(t, results[1].PolicyObserved.Before(results[0].To))
}

// TestFinalRebootObservationTimeout verifies that an unfinished capture does not queue the final checkpoint.
func TestFinalRebootObservationTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		events: make(chan rebootEvent, 4), done: make(chan struct{}), cancel: cancel}
	started := make(chan struct{})
	capture := func(ctx context.Context, _ *clients.Settings, _ []corev1.Node) map[string]nodeBootResult {
		close(started)
		<-ctx.Done()

		return map[string]nodeBootResult{node.Name: {err: ctx.Err()}}
	}

	go monitor.collect(ctx, capture)

	monitors := &policyObservationMonitors{reboots: monitor}
	monitors.enqueue(policyTransition{
		CGU: "default/upgrade", Policy: "validator", Status: "observed", ObservedAt: time.Now().UTC(),
	})

	awaitTestSignal(t, ctx, started, "reboot capture start")

	flushCtx, cancelFlush := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelFlush()

	workflowErr := errors.New("CGU failed")
	err := enqueueFinalObservations(flushCtx, monitors, workflowErr)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, workflowErr)

	monitor.mutex.Lock()
	transitions := len(monitor.transitions)
	monitor.mutex.Unlock()
	require.Equal(t, 1, transitions, "timed-out final observation must not be queued")

	finishCtx, cancelFinish := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelFinish()

	results, _ := monitor.finish(finishCtx)
	require.Len(t, results, 1)
	require.Equal(t, "validator", results[0].Policy)
	require.Equal(t, "unknown", results[0].Status)
}

// TestRebootCaptureFailureRecovery checks per-node recovery without penalizing healthy nodes or skipped policies.
func TestRebootCaptureFailureRecovery(t *testing.T) {
	start := time.Now().UTC()
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}, {ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
	}

	monitor := &rebootMonitor{cluster: "spoke", nodes: nodes, baselines: make(map[string]nodeBootSnapshot)}
	for _, node := range nodes {
		monitor.baselines[node.Name] = nodeBootSnapshot{Node: node.Name, UID: "uid", BootID: "boot-a",
			BootIDs: []string{"boot-a"}, CapturedAt: start}
	}

	after := nodeBootSnapshot{UID: "uid", BootID: "boot-b", BootIDs: []string{"boot-a", "boot-b"},
		CapturedAt: start.Add(2 * time.Second)}
	transition := policyTransition{CGU: "default/upgrade", Policy: "policy-a", ObservedAt: start.Add(time.Second)}
	monitor.recordSnapshots(transition, map[string]nodeBootResult{
		"node-a": {err: errors.New("temporary node failure")}, "node-b": {snapshot: after},
	})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Equal(t, "ok", monitor.results[1].Status)

	transition.Policy = "policy-b"
	transition.ObservedAt = start.Add(3 * time.Second)
	after.CapturedAt = start.Add(4 * time.Second)
	monitor.recordSnapshots(transition, map[string]nodeBootResult{
		"node-a": {snapshot: after}, "node-b": {snapshot: after},
	})
	require.Equal(t, "unknown", monitor.results[2].Status)
	require.Nil(t, monitor.results[2].Count)
	require.Equal(t, "ok", monitor.results[3].Status)

	monitor.recordUnobserved(policyTransition{CGU: transition.CGU, Policy: "already-compliant", Status: "skipped"})

	transition.Policy = "policy-c"
	transition.ObservedAt = start.Add(5 * time.Second)
	after.CapturedAt = start.Add(6 * time.Second)
	monitor.recordSnapshots(transition, map[string]nodeBootResult{
		"node-a": {snapshot: after}, "node-b": {snapshot: after},
	})
	require.Equal(t, "ok", monitor.results[6].Status)
	require.Equal(t, "ok", monitor.results[7].Status)
}

// TestRebootCaptureTransitionOverlap checks that both affected comparisons are unknown only for affected nodes.
func TestRebootCaptureTransitionOverlap(t *testing.T) {
	start := time.Now().UTC()
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}, {ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
	}

	monitor := &rebootMonitor{cluster: "spoke", nodes: nodes, baselines: make(map[string]nodeBootSnapshot),
		events: make(chan rebootEvent, 3)}
	for _, node := range nodes {
		monitor.baselines[node.Name] = nodeBootSnapshot{Node: node.Name, UID: "uid", BootID: "boot-a",
			BootIDs: []string{"boot-a"}, CapturedAt: start}
	}

	first := policyTransition{CGU: "default/upgrade", Policy: "policy-a", Status: "observed",
		ObservedAt: start.Add(time.Second)}
	second := policyTransition{CGU: first.CGU, Policy: "policy-b", Status: "observed",
		ObservedAt: start.Add(2 * time.Second)}
	monitor.enqueue(first)
	monitor.enqueue(second)

	snapshot := nodeBootSnapshot{UID: "uid", BootID: "boot-b", BootIDs: []string{"boot-a", "boot-b"},
		CapturedAt: start.Add(3 * time.Second), JournalReadStartedAt: start.Add(2500 * time.Millisecond)}
	earlier := snapshot
	earlier.CapturedAt = start.Add(1500 * time.Millisecond)
	monitor.recordSnapshots(first, map[string]nodeBootResult{
		"node-a": {snapshot: snapshot}, "node-b": {snapshot: earlier},
	})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Nil(t, monitor.results[0].Count)
	require.Equal(t, "ok", monitor.results[1].Status)

	snapshot.CapturedAt = start.Add(4 * time.Second)
	snapshot.JournalReadStartedAt = start.Add(3500 * time.Millisecond)
	monitor.recordSnapshots(second, map[string]nodeBootResult{
		"node-a": {snapshot: snapshot}, "node-b": {snapshot: snapshot},
	})
	require.Equal(t, "unknown", monitor.results[2].Status)
	require.Nil(t, monitor.results[2].Count)
	require.Equal(t, "ok", monitor.results[3].Status)

	third := policyTransition{CGU: first.CGU, Policy: "policy-c", Status: "observed",
		ObservedAt: start.Add(5 * time.Second)}
	snapshot.CapturedAt = start.Add(6 * time.Second)
	snapshot.JournalReadStartedAt = start.Add(5500 * time.Millisecond)
	monitor.recordSnapshots(third, map[string]nodeBootResult{
		"node-a": {snapshot: snapshot}, "node-b": {snapshot: snapshot},
	})
	require.Equal(t, "unknown", monitor.results[4].Status)
	require.Equal(t, "ok", monitor.results[5].Status)

	third.Policy, third.ObservedAt = "policy-d", start.Add(7*time.Second)
	snapshot.CapturedAt = start.Add(8 * time.Second)
	monitor.recordSnapshots(third, map[string]nodeBootResult{
		"node-a": {snapshot: snapshot}, "node-b": {snapshot: snapshot},
	})
	require.Equal(t, "ok", monitor.results[6].Status)
}

// TestOverlappingRebootEvidence verifies zero, nonzero, and missing journal evidence across fast policies.
func TestOverlappingRebootEvidence(t *testing.T) {
	for _, test := range []struct {
		name      string
		bootIDs   []string
		replaced  bool
		wantZero  bool
		wantCount *int
	}{
		{name: "no reboot", bootIDs: []string{"boot-a"}, wantZero: true},
		{name: "one reboot", bootIDs: []string{"boot-a", "boot-b"}, wantCount: new(1)},
		{name: "multiple reboots", bootIDs: []string{"boot-a", "boot-b", "boot-c"}, wantCount: new(2)},
		{name: "baseline missing", bootIDs: []string{"boot-b"}},
		{name: "node replaced", bootIDs: []string{"boot-a"}, replaced: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			start := time.Now().UTC()
			node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid"}}
			baseline := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a",
				BootIDs: []string{"boot-a"}, CapturedAt: start}
			monitor := &rebootMonitor{nodes: []corev1.Node{node}, baselines: map[string]nodeBootSnapshot{node.Name: baseline},
				initialBaselines: map[string]nodeBootSnapshot{node.Name: baseline}, events: make(chan rebootEvent, 2)}
			first := policyTransition{CGU: "default/upgrade", Policy: "first", Status: "observed",
				ObservedAt: start.Add(time.Second)}
			second := policyTransition{CGU: first.CGU, Policy: "second", Status: "observed",
				ObservedAt: start.Add(2 * time.Second)}
			monitor.enqueue(first)
			monitor.enqueue(second)

			snapshot := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: test.bootIDs[len(test.bootIDs)-1],
				BootIDs: test.bootIDs, JournalReadStartedAt: start.Add(1500 * time.Millisecond),
				CapturedAt: start.Add(3 * time.Second)}
			if test.replaced {
				snapshot.UID = "replacement"
			}

			monitor.recordSnapshots(first, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
			require.Equal(t, "unknown", monitor.results[0].Status)
			require.Nil(t, monitor.results[0].Count)

			snapshot.JournalReadStartedAt = start.Add(3500 * time.Millisecond)
			snapshot.CapturedAt = start.Add(4 * time.Second)
			monitor.recordSnapshots(second, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})

			for _, observation := range monitor.results {
				if test.wantZero {
					require.Equal(t, "ok", observation.Status)
					require.Equal(t, 0, *observation.Count)
					require.Equal(t, "approximate", observation.Confidence)
				} else {
					require.Equal(t, "unknown", observation.Status)
					require.Nil(t, observation.Count)
					require.Equal(t, test.wantCount, observation.RebootsAcrossPolicies)
				}
			}
		})
	}
}

// TestOverlapWithWatchGap keeps policy counts unknown even when the boot history shows no reboot.
func TestOverlapWithWatchGap(t *testing.T) {
	start := time.Now().UTC()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid"}}
	baseline := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a",
		BootIDs: []string{"boot-a"}, CapturedAt: start}
	monitor := &rebootMonitor{nodes: []corev1.Node{node}, baselines: map[string]nodeBootSnapshot{node.Name: baseline},
		events: make(chan rebootEvent, 3)}
	first := policyTransition{Policy: "first", Status: "observed", ObservedAt: start.Add(time.Second)}
	second := policyTransition{Policy: "second", Status: "observed", ObservedAt: start.Add(2 * time.Second)}

	monitor.enqueue(first)
	monitor.enqueue(second)
	monitor.enqueue(policyTransition{Policy: "watch-gap", Status: "gap", ObservedAt: start.Add(2500 * time.Millisecond)})

	snapshot := baseline
	snapshot.JournalReadStartedAt = start.Add(3 * time.Second)
	snapshot.CapturedAt = start.Add(4 * time.Second)
	monitor.recordSnapshots(first, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Nil(t, monitor.results[0].Count)
}

// TestOverlapWithFailedCapture does not resolve an earlier overlap using a later successful capture.
func TestOverlapWithFailedCapture(t *testing.T) {
	start := time.Now().UTC()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid"}}
	baseline := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a",
		BootIDs: []string{"boot-a"}, CapturedAt: start}
	monitor := &rebootMonitor{nodes: []corev1.Node{node}, baselines: map[string]nodeBootSnapshot{node.Name: baseline},
		events: make(chan rebootEvent, 2)}
	first := policyTransition{Policy: "first", Status: "observed", ObservedAt: start.Add(time.Second)}
	second := policyTransition{Policy: "second", Status: "observed", ObservedAt: start.Add(2 * time.Second)}

	monitor.enqueue(first)
	monitor.enqueue(second)

	snapshot := baseline
	snapshot.JournalReadStartedAt = start.Add(2500 * time.Millisecond)
	snapshot.CapturedAt = start.Add(3 * time.Second)
	monitor.recordSnapshots(first, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	monitor.recordSnapshots(second, map[string]nodeBootResult{node.Name: {err: errors.New("capture failed")}})

	third := policyTransition{Policy: "third", Status: "observed", ObservedAt: start.Add(4 * time.Second)}
	snapshot.JournalReadStartedAt = start.Add(5 * time.Second)
	snapshot.CapturedAt = start.Add(6 * time.Second)
	monitor.recordSnapshots(third, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})

	for _, observation := range monitor.results {
		require.Equal(t, "unknown", observation.Status)
		require.Nil(t, observation.Count)
	}
}

// TestGapFollowedByOverlap keeps both affected policy counts unknown until a fresh baseline is established.
func TestGapFollowedByOverlap(t *testing.T) {
	start := time.Now().UTC()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid"}}
	baseline := nodeBootSnapshot{Node: node.Name, UID: node.UID, BootID: "boot-a",
		BootIDs: []string{"boot-a"}, CapturedAt: start}
	monitor := &rebootMonitor{nodes: []corev1.Node{node}, baselines: map[string]nodeBootSnapshot{node.Name: baseline},
		events: make(chan rebootEvent, 2)}
	first := policyTransition{Policy: "first", Status: "observed", ObservedAt: start.Add(time.Second)}
	second := policyTransition{Policy: "second", Status: "observed", ObservedAt: start.Add(2 * time.Second)}

	monitor.recordUnobserved(policyTransition{Policy: "watch-gap", Status: "gap"})
	monitor.enqueue(first)
	monitor.enqueue(second)

	snapshot := baseline
	snapshot.CapturedAt = start.Add(3 * time.Second)
	monitor.recordSnapshots(first, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})

	snapshot.CapturedAt = start.Add(4 * time.Second)
	monitor.recordSnapshots(second, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[1].Status)
	require.Equal(t, "unknown", monitor.results[2].Status)

	third := policyTransition{Policy: "third", Status: "observed", ObservedAt: start.Add(5 * time.Second)}
	snapshot.CapturedAt = start.Add(6 * time.Second)
	monitor.recordSnapshots(third, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, "ok", monitor.results[3].Status)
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
	monitor := &rebootMonitor{events: make(chan rebootEvent, 4)}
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
	require.Equal(t, "policy-a", requireTestEvent(t, monitor.events).transition.Policy)

	cguObj.Status.Status.CurrentBatchRemediationProgress["spoke"].State = cguv1alpha1.Completed
	cguObj.Status.Status.CompletedAt = metav1.Now()
	cguObj.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue, Reason: "Completed"}}
	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(cguObj)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)
	require.Equal(t, "policy-b", requireTestEvent(t, monitor.events).transition.Policy)
}

// TestPolicyIndexJump distinguishes a continuous TALM skip from gaps or a changed remediation plan.
func TestPolicyIndexJump(t *testing.T) {
	for _, test := range []struct {
		name        string
		gap         bool
		changePlan  bool
		changeSpec  bool
		changeBatch bool
		duplicate   bool
		revertPlan  bool
		wantStatus  string
	}{
		{name: "continuous", wantStatus: "skipped"},
		{name: "watch gap", gap: true, wantStatus: "unknown"},
		{name: "changed plan", changePlan: true},
		{name: "changed spec", changeSpec: true},
		{name: "changed batch", changeBatch: true},
		{name: "duplicate name", duplicate: true},
		{name: "plan changed and restored", revertPlan: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			monitor := &rebootMonitor{events: make(chan rebootEvent, 4)}
			policies := []string{"policy-a", "policy-b", "policy-c"}
			tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", policies: policies,
				reported: make(map[string]bool), monitor: monitor}
			index := 0

			current := &cguv1alpha1.ClusterGroupUpgrade{
				Spec: cguv1alpha1.ClusterGroupUpgradeSpec{ManagedPolicies: policies},
				Status: cguv1alpha1.ClusterGroupUpgradeStatus{
					ManagedPoliciesForUpgrade: []cguv1alpha1.ManagedPolicyForUpgrade{
						{Name: "policy-a"}, {Name: "policy-b"}, {Name: "policy-c"},
					},
					Status: cguv1alpha1.UpgradeStatus{CurrentBatch: 1,
						CurrentBatchRemediationProgress: map[string]*cguv1alpha1.ClusterRemediationProgress{
							"spoke": {State: cguv1alpha1.InProgress, PolicyIndex: &index},
						}},
				},
			}
			if test.duplicate {
				current.Status.ManagedPoliciesForUpgrade[1].Name = "policy-a"
			}

			tracker.observePolicy(current)
			tracker.observationGap = test.gap

			if test.revertPlan {
				current.Status.ManagedPoliciesForUpgrade[1].Namespace = "changed"
				tracker.observePolicy(current)
				current.Status.ManagedPoliciesForUpgrade[1].Namespace = ""
			}

			index = 2

			if test.changePlan {
				current.Status.ManagedPoliciesForUpgrade[1].Namespace = "changed"
			}

			if test.changeSpec {
				current.Spec.ManagedPolicies = []string{"policy-a", "another-policy", "policy-c"}
			}

			if test.changeBatch {
				current.Status.Status.CurrentBatch = 2
			}

			tracker.observePolicy(current)
			require.Equal(t, "policy-a", requireTestEvent(t, monitor.events).transition.Policy)

			if test.wantStatus == "" {
				require.Empty(t, monitor.events)
				require.False(t, tracker.reported["policy-b"])

				return
			}

			passed := requireTestEvent(t, monitor.events).transition
			require.Equal(t, "policy-b", passed.Policy)
			require.Equal(t, test.wantStatus, passed.Status)
			require.NotContains(t, passed.Reason, "already compliant")
		})
	}
}

// TestPolicyPlanChangeSignalsBothMonitors preserves uncertainty when an active remediation plan changes.
func TestPolicyPlanChangeSignalsBothMonitors(t *testing.T) {
	reboots := &rebootMonitor{events: make(chan rebootEvent, 1)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 1)}
	policies := []string{"policy-a", "policy-b"}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", policies: policies,
		reported: make(map[string]bool), monitor: &policyObservationMonitors{reboots: reboots, images: images}}
	index := 0
	progress := map[string]*cguv1alpha1.ClusterRemediationProgress{
		"spoke": {State: cguv1alpha1.InProgress, PolicyIndex: &index},
	}

	current := &cguv1alpha1.ClusterGroupUpgrade{
		Spec: cguv1alpha1.ClusterGroupUpgradeSpec{ManagedPolicies: policies},
		Status: cguv1alpha1.ClusterGroupUpgradeStatus{
			ManagedPoliciesForUpgrade: []cguv1alpha1.ManagedPolicyForUpgrade{{Name: "policy-a"}, {Name: "policy-b"}},
			Status:                    cguv1alpha1.UpgradeStatus{CurrentBatchRemediationProgress: progress},
		},
	}
	tracker.observePolicy(current)
	current.Status.ManagedPoliciesForUpgrade[1].Namespace = "changed"
	tracker.observePolicy(current)

	require.True(t, tracker.observationGap)
	require.Equal(t, "gap", requireTestEvent(t, reboots.events).transition.Status)
	require.Equal(t, "gap", requireTestEvent(t, images.events).transition.Status)
}

// TestUnobservedPolicyIsNotLaterBoundary keeps synthetic unknown timestamps out of both overlap checks.
func TestUnobservedPolicyIsNotLaterBoundary(t *testing.T) {
	start := time.Now().UTC()
	first := policyTransition{Policy: "validator", Status: "observed", ObservedAt: start}
	unknown := policyTransition{Policy: "unobserved", Status: "unknown", ObservedAt: start.Add(time.Second)}
	nodes := []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}}
	reboots := &rebootMonitor{nodes: nodes, events: make(chan rebootEvent, 2)}
	images := &imageCacheMonitor{nodes: nodes, gaps: make(map[string]bool), events: make(chan imageCacheEvent, 2)}

	reboots.enqueue(first)
	reboots.enqueue(unknown)
	images.enqueue(first)
	images.enqueue(unknown)

	require.True(t, reboots.latestTransition(first, start.Add(2*time.Second)).IsZero())
	require.False(t, images.crossesTransition(first, start.Add(2*time.Second)))

	reboots.recordUnobserved(unknown)
	images.recordUnobserved(unknown)
	require.True(t, reboots.results[0].PolicyObserved.IsZero())
	require.True(t, images.results[0].PolicyObserved.IsZero())
	require.Equal(t, &unknown.ObservedAt, reboots.results[0].ObservationRecorded)
	require.Equal(t, &unknown.ObservedAt, images.results[0].ObservationRecorded)

	encoded, err := json.Marshal(reboots.results[0])
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "policy_transition_observed")
	require.Contains(t, string(encoded), "observation_recorded")
	require.Contains(t, imageCacheReport(images.results).String(), "Observation recorded:")
}

// TestPendingImageBoundariesAndGaps verifies buffered watch events are visible before capture starts.
func TestPendingImageBoundariesAndGaps(t *testing.T) {
	start := time.Now().UTC()
	reboots := &rebootMonitor{events: make(chan rebootEvent, 3)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 3)}
	monitors := &policyObservationMonitors{reboots: reboots, images: images}
	events := []policyTransition{
		{Policy: "first", Status: "observed", ObservedAt: start},
		{Policy: "second", Status: "observed", ObservedAt: start.Add(time.Second)},
		{Policy: "watch-gap", Status: "gap", ObservedAt: start.Add(2 * time.Second)},
	}
	monitors.predeclareTransitions(events)

	require.True(t, images.crossesTransition(events[0], start.Add(3*time.Second)))
	require.True(t, images.crossesWatchGap(start, start.Add(3*time.Second)))
	require.True(t, reboots.crossesWatchGap(start, start.Add(3*time.Second)))
}

// TestCGUAlreadyCompliantPolicies checks TALM's all-compliant result for policies omitted from its compliant list.
func TestCGUAlreadyCompliantPolicies(t *testing.T) {
	current := testAlreadyCompliantCGU()
	reboots := &rebootMonitor{events: make(chan rebootEvent, 3)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 3)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool),
		monitor: &policyObservationMonitors{reboots: reboots, images: images}}

	// A disabled CGU can have a speculative plan that must not count as started remediation.
	disabled := current.DeepCopy()
	enabled := false
	disabled.Spec.Enable = &enabled
	disabled.Status.Status = cguv1alpha1.UpgradeStatus{}
	disabled.Status.Conditions = nil
	disabled.Status.RemediationPlan = [][]string{{"spoke"}}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(disabled)
	require.NoError(t, err)

	_, done := tracker.observeObject(object)
	require.False(t, done)

	pending := current.DeepCopy()
	pending.Status.Status.CompletedAt = metav1.Time{}
	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(pending)
	require.NoError(t, err)

	_, done = tracker.observeObject(object)
	require.False(t, done)
	require.Empty(t, reboots.events)

	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)

	for _, policy := range current.Spec.ManagedPolicies {
		reboot := requireTestEvent(t, reboots.events).transition
		image := requireTestEvent(t, images.events).transition

		require.Equal(t, policy, reboot.Policy)
		require.Equal(t, "skipped", reboot.Status)
		require.Contains(t, reboot.Reason, "already compliant")
		require.Equal(t, reboot, image)
	}
}

// TestCGUAllCompliantRequiresPolicyEvidence keeps policies absent from both status lists unknown.
func TestCGUAllCompliantRequiresPolicyEvidence(t *testing.T) {
	current := testAlreadyCompliantCGU()
	current.Spec.ManagedPolicies = append(current.Spec.ManagedPolicies, "not-evaluated")
	reboots := &rebootMonitor{events: make(chan rebootEvent, 4)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 4)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool),
		monitor: &policyObservationMonitors{reboots: reboots, images: images}}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)

	for _, policy := range current.Spec.ManagedPolicies {
		reboot := requireTestEvent(t, reboots.events).transition
		image := requireTestEvent(t, images.events).transition
		require.Equal(t, policy, reboot.Policy)
		require.Equal(t, reboot, image)

		if policy == "not-evaluated" {
			require.Equal(t, "unknown", reboot.Status)
			require.Contains(t, reboot.Reason, "not observed")
		} else {
			require.Equal(t, "skipped", reboot.Status)
		}
	}
}

// TestCGUConflictingPolicyEvidenceAfterGap preserves unknown attribution for the affected policy only.
func TestCGUConflictingPolicyEvidenceAfterGap(t *testing.T) {
	current := testAlreadyCompliantCGU()
	current.Spec.ManagedPolicies = []string{"conflicting", "prior-only", "upgrade-only", "unlisted", "observed"}
	current.Status.ManagedPoliciesCompliantBeforeUpgrade = []string{"conflicting", "prior-only", "observed"}
	current.Status.ManagedPoliciesForUpgrade = []cguv1alpha1.ManagedPolicyForUpgrade{
		{Name: "conflicting"}, {Name: "upgrade-only"}, {Name: "observed"},
	}
	reboots := &rebootMonitor{events: make(chan rebootEvent, 5)}
	images := &imageCacheMonitor{events: make(chan imageCacheEvent, 5)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: map[string]bool{"observed": true}, remediationSeen: true,
		monitor: &policyObservationMonitors{reboots: reboots, images: images}}
	tracker.recordObservationGap("watch interrupted")

	gap := requireTestEvent(t, reboots.events).transition
	require.Equal(t, "gap", gap.Status)
	require.Equal(t, gap, requireTestEvent(t, images.events).transition)

	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)

	for _, expected := range []struct{ name, status string }{
		{"conflicting", "unknown"}, {"prior-only", "skipped"}, {"upgrade-only", "unknown"}, {"unlisted", "unknown"},
	} {
		reboot := requireTestEvent(t, reboots.events).transition
		image := requireTestEvent(t, images.events).transition
		require.Equal(t, expected.name, reboot.Policy)
		require.Equal(t, expected.status, reboot.Status)
		require.Equal(t, reboot, image)

		if expected.name == "conflicting" {
			require.Contains(t, reboot.Reason, "conflicting")
		}
	}

	require.Empty(t, reboots.events)
	require.Empty(t, images.events)
}

// TestCGUExplicitComplianceWithoutWatchGap preserves the existing skip when the watch was continuous.
func TestCGUExplicitComplianceWithoutWatchGap(t *testing.T) {
	current := testAlreadyCompliantCGU()
	current.Spec.ManagedPolicies = []string{"conflicting"}
	current.Status.ManagedPoliciesCompliantBeforeUpgrade = []string{"conflicting"}
	current.Status.ManagedPoliciesForUpgrade = []cguv1alpha1.ManagedPolicyForUpgrade{{Name: "conflicting"}}
	monitor := &rebootMonitor{events: make(chan rebootEvent, 1)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool), monitor: monitor}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)
	require.Equal(t, "skipped", requireTestEvent(t, monitor.events).transition.Status)
}

// TestCGUAlreadyCompliantNeedsEvidence preserves unknown results when completion evidence is insufficient.
func TestCGUAlreadyCompliantNeedsEvidence(t *testing.T) {
	tests := map[string]func(*cguv1alpha1.ClusterGroupUpgrade){
		"different success message": func(cgu *cguv1alpha1.ClusterGroupUpgrade) {
			cgu.Status.Conditions[0].Message = "All clusters are compliant with all the managed policies"
		},
		"different completion reason": func(cgu *cguv1alpha1.ClusterGroupUpgrade) {
			cgu.Status.Conditions[0].Reason = "Other"
		},
		"failed CGU": func(cgu *cguv1alpha1.ClusterGroupUpgrade) {
			cgu.Status.Conditions[0].Status = metav1.ConditionFalse
		},
		"disabled CGU": func(cgu *cguv1alpha1.ClusterGroupUpgrade) {
			enabled := false
			cgu.Spec.Enable = &enabled
		},
		"remediation plan": func(cgu *cguv1alpha1.ClusterGroupUpgrade) {
			cgu.Status.RemediationPlan = [][]string{{"spoke"}}
		},
	}

	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			current := testAlreadyCompliantCGU()
			current.Spec.ManagedPolicies = []string{"validator"}
			change(current)

			monitor := &rebootMonitor{events: make(chan rebootEvent, 1)}
			tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
				policies: current.Spec.ManagedPolicies, reported: make(map[string]bool), monitor: monitor}
			object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
			require.NoError(t, err)

			_, done := tracker.observeObject(object)
			require.True(t, done)
			require.Equal(t, "unknown", requireTestEvent(t, monitor.events).transition.Status)
		})
	}
}

// TestCGUAlreadyCompliantAfterRemediation keeps unobserved policies unknown after an earlier active batch.
func TestCGUAlreadyCompliantAfterRemediation(t *testing.T) {
	current := testAlreadyCompliantCGU()
	current.Spec.ManagedPolicies = []string{"validator"}
	monitor := &rebootMonitor{events: make(chan rebootEvent, 1)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool), monitor: monitor}
	progress := current.DeepCopy()
	progress.Status.Conditions = []metav1.Condition{{Type: "Progressing", Status: metav1.ConditionTrue}}
	progress.Status.Status.CompletedAt = metav1.Time{}
	progress.Status.RemediationPlan = [][]string{{"spoke"}}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(progress)
	require.NoError(t, err)

	_, done := tracker.observeObject(object)
	require.False(t, done)

	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	_, done = tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "unknown", requireTestEvent(t, monitor.events).transition.Status)
}

// TestCGUAlreadyCompliantAfterWatchGap keeps unobserved policies unknown after a watch interruption.
func TestCGUAlreadyCompliantAfterWatchGap(t *testing.T) {
	current := testAlreadyCompliantCGU()
	current.Spec.ManagedPolicies = []string{"validator"}
	dynamicClient := testCGUWatchClient(t, current, "935377")
	dynamicClient.PrependWatchReactor("clustergroupupgrades", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, nil, apierrors.NewResourceExpired("too old resource version")
	})
	resource := dynamicClient.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(current.Namespace)
	monitor := &rebootMonitor{events: make(chan rebootEvent, 2)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: current.Spec.ManagedPolicies, reported: make(map[string]bool),
		monitor: &policyObservationMonitors{reboots: monitor}}
	watcher := watch.NewRaceFreeFake()
	watcher.Stop()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	resultChannel := make(chan cguWatchResult, 1)
	go func() {
		resultChannel <- followCGUWithRetry(ctx, resource, current.Name,
			metav1.ListOptions{ResourceVersion: "old"}, watcher, tracker, time.Millisecond)
	}()

	result := awaitTestResult(t, ctx, resultChannel, "CGU watch result")
	require.Equal(t, "succeeded", result.Status)
	require.Equal(t, "gap", requireTestEvent(t, monitor.events).transition.Status)
	require.Equal(t, "unknown", requireTestEvent(t, monitor.events).transition.Status)
}

// TestCGUAlreadyCompliantAfterWatchStartFailure preserves an unknown policy when the watch cannot start.
func TestCGUAlreadyCompliantAfterWatchStartFailure(t *testing.T) {
	current := testAlreadyCompliantCGU()
	current.Spec.ManagedPolicies = []string{"validator"}
	dynamicClient := testCGUWatchClient(t, current, "935377")
	dynamicClient.PrependWatchReactor("clustergroupupgrades", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, nil, apierrors.NewResourceExpired("too old resource version")
	})

	monitor := &rebootMonitor{events: make(chan rebootEvent, 2)}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	resultChannel, err := startCGUWatch(ctx, &clients.Settings{Interface: dynamicClient},
		current, "spoke", &policyObservationMonitors{reboots: monitor}, nil)
	require.NoError(t, err)

	result := awaitTestResult(t, ctx, resultChannel, "CGU watch result")
	require.Equal(t, "succeeded", result.Status)
	require.Equal(t, "gap", requireTestEvent(t, monitor.events).transition.Status)
	require.Equal(t, "unknown", requireTestEvent(t, monitor.events).transition.Status)
}

// testAlreadyCompliantCGU returns a CGU whose status matches the all-compliant result from TALM.
func testAlreadyCompliantCGU() *cguv1alpha1.ClusterGroupUpgrade {
	current := testValidatedCGU()
	enabled := true
	current.Spec.Enable = &enabled
	current.Spec.ManagedPolicies = []string{"controlplane", "worker", "validator"}
	current.Status.ManagedPoliciesCompliantBeforeUpgrade = []string{"controlplane", "worker"}
	current.Status.ManagedPoliciesForUpgrade = []cguv1alpha1.ManagedPolicyForUpgrade{{Name: "validator"}}
	current.Status.Clusters = []cguv1alpha1.ClusterState{{Name: "spoke", State: "complete"}}
	current.Status.Status.StartedAt = metav1.Now()
	current.Status.Status.CompletedAt = metav1.Now()
	current.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue,
		Reason: "Completed", Message: allClustersAlreadyCompliant}}

	return current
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
	monitor := &rebootMonitor{events: make(chan rebootEvent, 4)}
	started := make(chan string, 2)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	resultChannel, err := startCGUWatch(ctx, hub, initial, "spoke", monitor, func(policy string) { started <- policy })
	require.NoError(t, err)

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

	result := awaitTestResult(t, ctx, resultChannel, "CGU watch completion")
	require.Equal(t, "succeeded", result.Status)

	require.Equal(t, "policy-a", requireTestEvent(t, monitor.events).transition.Policy)
	require.Equal(t, "policy-b", requireTestEvent(t, monitor.events).transition.Policy)
	require.Equal(t, "policy-a", requireTestEvent(t, started))
	require.Equal(t, "policy-b", requireTestEvent(t, started))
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

// TestCGUManifestWorkValidation prevents patching manifest-work CGUs while preserving policy-based updates.
func TestCGUManifestWorkValidation(t *testing.T) {
	for _, configuredPolicies := range [][]string{nil, {"new-policy"}} {
		current := testValidatedCGU()
		current.Spec.ManifestWorkTemplates = []string{"work-template"}
		hub := testCGUHub(current, interceptor.Funcs{})
		upgrade := rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace,
			ManagedPolicies: configuredPolicies}

		require.ErrorContains(t, ApplyClusterGroupUpgrade(t.Context(), hub, upgrade), "manifest work templates")
		actual, err := getWorkflowCGU(t.Context(), hub, client.ObjectKeyFromObject(current))
		require.NoError(t, err)
		require.Equal(t, current.Spec, actual.Spec)
	}

	current := testValidatedCGU()
	require.NoError(t, applyCGUFields(current, rdscoreupdateconfig.Upgrade{}))
	require.Equal(t, []string{"policy-a"}, current.Spec.ManagedPolicies)
	require.NoError(t, applyCGUFields(current, rdscoreupdateconfig.Upgrade{ManagedPolicies: []string{"policy-b"}}))
	require.Equal(t, []string{"policy-b"}, current.Spec.ManagedPolicies)
}

// TestEnableValidatedCGURejectsChanges checks that changed identity and spec cannot be enabled without validation.
func TestEnableValidatedCGURejectsChanges(t *testing.T) {
	tests := map[string]func(*cguv1alpha1.ClusterGroupUpgrade){
		"replaced identity": func(current *cguv1alpha1.ClusterGroupUpgrade) { current.UID = "replacement" },
		"changed target":    func(current *cguv1alpha1.ClusterGroupUpgrade) { current.Spec.Clusters = []string{"other"} },
		"changed policy": func(current *cguv1alpha1.ClusterGroupUpgrade) {
			current.Spec.ManagedPolicies = []string{"other"}
		},
		"changed blocker": func(current *cguv1alpha1.ClusterGroupUpgrade) {
			current.Spec.BlockingCRs = []cguv1alpha1.BlockingCR{{Name: "blocker", Namespace: "default"}}
		},
		"already enabled": func(current *cguv1alpha1.ClusterGroupUpgrade) { enabled := true; current.Spec.Enable = &enabled },
	}

	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			validated := testValidatedCGU()
			current := validated.DeepCopy()
			change(current)

			patches := 0
			hub := testCGUHub(current, interceptor.Funcs{Patch: func(
				ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				patches++

				return fakeClient.Patch(ctx, object, patch, opts...)
			}})
			uncertain := false

			err := enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke")
			require.ErrorIs(t, err, errCGURequiresRevalidation)
			require.Zero(t, patches)
		})
	}
}

// TestEnableValidatedCGURecoversUncertainPatch verifies idempotent recovery after a committed patch loses its response.
func TestEnableValidatedCGURecoversUncertainPatch(t *testing.T) {
	validated := testValidatedCGU()
	patches := 0
	hub := testCGUHub(validated.DeepCopy(), interceptor.Funcs{Patch: func(
		ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		patches++

		if err := fakeClient.Patch(ctx, object, patch, opts...); err != nil {
			return err
		}

		return apierrors.NewTimeoutError("response lost", 1)
	}})
	uncertain := false
	err := enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke")
	require.True(t, apierrors.IsTimeout(err))
	require.True(t, uncertain)
	require.NoError(t, enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke"))
	require.Equal(t, 1, patches)
}

// TestCGUForbiddenEnableObservations retains observations only when an earlier enable result was uncertain.
func TestCGUForbiddenEnableObservations(t *testing.T) {
	for _, uncertainFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "forbidden", true: "uncertain then forbidden"}[uncertainFirst], func(t *testing.T) {
			current := testValidatedCGU()
			patches := 0
			hub := testCGUHub(current.DeepCopy(), interceptor.Funcs{Patch: func(
				_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				patches++
				if uncertainFirst && patches == 1 {
					return apierrors.NewTimeoutError("response lost", 1)
				}

				return apierrors.NewForbidden(schema.GroupResource{Group: "ran.openshift.io", Resource: "clustergroupupgrades"},
					current.Name, errors.New("patch denied"))
			}})
			scheme := runtime.NewScheme()
			require.NoError(t, cguv1alpha1.AddToScheme(scheme))
			hub.Interface = dynamicfake.NewSimpleDynamicClient(scheme, current.DeepCopy())
			monitor := &rebootMonitor{events: make(chan rebootEvent, 8)}

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			_, err := runConfiguredCGUAttempt(ctx, hub,
				rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace}, "spoke",
				&policyObservationMonitors{reboots: monitor}, nil)
			require.True(t, apierrors.IsForbidden(err))

			if uncertainFirst {
				require.Equal(t, 2, patches)
				require.NotEmpty(t, monitor.events, "unknown write outcome must preserve observations")
			} else {
				require.Equal(t, 1, patches)
				require.Empty(t, monitor.events, "rejected enable must discard observations")
			}
		})
	}
}

// TestEnableValidatedCGUConflictRevalidates checks a spec change between the enable read and patch.
func TestEnableValidatedCGUConflictRevalidates(t *testing.T) {
	validated := testValidatedCGU()
	patches := 0
	hub := testCGUHub(validated.DeepCopy(), interceptor.Funcs{Patch: func(
		ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		patches++

		changed := &cguv1alpha1.ClusterGroupUpgrade{}
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(object), changed); err != nil {
			return err
		}

		changed.Spec.Clusters = []string{"other"}
		if err := fakeClient.Update(ctx, changed); err != nil {
			return err
		}

		return fakeClient.Patch(ctx, object, patch, opts...)
	}})
	uncertain := false
	err := enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke")
	require.True(t, apierrors.IsConflict(err))
	require.False(t, uncertain)
	require.ErrorIs(t, enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke"),
		errCGURequiresRevalidation)
	require.Equal(t, 1, patches)
}

// TestEnableValidatedCGUStatusChanges checks that status-only updates do not invalidate a checked CGU spec.
func TestEnableValidatedCGUStatusChanges(t *testing.T) {
	validated := testValidatedCGU()
	current := validated.DeepCopy()
	current.ResourceVersion = "10"
	current.Status.Conditions = []metav1.Condition{{Type: "Validated", Status: metav1.ConditionTrue}}
	hub := testCGUHub(current, interceptor.Funcs{})
	uncertain := false

	require.NoError(t, enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke"))
	actual, err := getWorkflowCGU(t.Context(), hub, client.ObjectKeyFromObject(current))
	require.NoError(t, err)
	require.True(t, *actual.Spec.Enable)
}

// TestEnableValidatedCGUUnknownOutcome avoids retrying a changed CGU after an ambiguous enable request.
func TestEnableValidatedCGUUnknownOutcome(t *testing.T) {
	validated := testValidatedCGU()
	current := validated.DeepCopy()
	current.Spec.Clusters = []string{"other"}
	hub := testCGUHub(current, interceptor.Funcs{})
	uncertain := true

	err := enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke")
	require.ErrorContains(t, err, "unknown outcome")
	require.NotErrorIs(t, err, errCGURequiresRevalidation)
}

// TestStageCGURejectsUnsafeCandidates checks target and pre-caching validation before creation or patching.
func TestStageCGURejectsUnsafeCandidates(t *testing.T) {
	tests := map[string]struct {
		name              string
		clusters          []string
		inheritedClusters []string
		precache          bool
		errorText         string
	}{
		"new wrong target":      {name: "new", clusters: []string{"other"}, errorText: "requires only spoke"},
		"existing wrong target": {name: "upgrade", clusters: []string{"other"}, errorText: "requires only spoke"},
		"inherited wrong target": {
			name: "upgrade", inheritedClusters: []string{"spoke", "other"}, errorText: "requires only spoke",
		},
		"inherited pre-caching": {name: "upgrade", precache: true, errorText: "preCaching enabled"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			current := testValidatedCGU()

			current.Spec.PreCaching = test.precache
			if test.inheritedClusters != nil {
				current.Spec.Clusters = test.inheritedClusters
			}

			writes := 0
			hub := testCGUHub(current, interceptor.Funcs{
				Create: func(ctx context.Context, fakeClient client.WithWatch, object client.Object,
					opts ...client.CreateOption) error {
					writes++

					return fakeClient.Create(ctx, object, opts...)
				},
				Patch: func(ctx context.Context, fakeClient client.WithWatch, object client.Object,
					patch client.Patch, opts ...client.PatchOption) error {
					writes++

					return fakeClient.Patch(ctx, object, patch, opts...)
				},
			})
			upgrade := rdscoreupdateconfig.Upgrade{Name: test.name, Namespace: "default", Clusters: test.clusters,
				ManagedPolicies: []string{"policy-a"}, TimeoutMinutes: 10}

			require.ErrorContains(t, stageCGU(t.Context(), hub, upgrade, "spoke"), test.errorText)
			require.Zero(t, writes)
		})
	}
}

// TestStageCGUManagedPolicies rejects empty policies while preserving or replacing nonempty inherited policies.
func TestStageCGUManagedPolicies(t *testing.T) {
	tests := map[string]struct {
		existing   []string
		configured []string
		want       []string
		wantError  bool
	}{
		"explicit empty":  {existing: []string{"policy-a"}, configured: []string{}, wantError: true},
		"empty inherited": {wantError: true},
		"inherit":         {existing: []string{"policy-a"}, want: []string{"policy-a"}},
		"replace":         {existing: []string{"policy-a"}, configured: []string{"policy-b"}, want: []string{"policy-b"}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			current := testValidatedCGU()
			current.Spec.ManagedPolicies = test.existing
			patches := 0
			hub := testCGUHub(current.DeepCopy(), interceptor.Funcs{Patch: func(
				ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				patches++

				return fakeClient.Patch(ctx, object, patch, opts...)
			}})
			upgrade := rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace,
				ManagedPolicies: test.configured, TimeoutMinutes: 11}

			err := stageCGU(t.Context(), hub, upgrade, "spoke")
			if test.wantError {
				require.ErrorContains(t, err, "must have at least one managed policy")
				require.Zero(t, patches)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, patches)
			}

			actual, err := getWorkflowCGU(t.Context(), hub, client.ObjectKeyFromObject(current))
			require.NoError(t, err)

			if test.wantError {
				require.Equal(t, current.Spec.ManagedPolicies, actual.Spec.ManagedPolicies)
			} else {
				require.Equal(t, test.want, actual.Spec.ManagedPolicies)
			}
		})
	}
}

// TestStageCGUConflictRevalidates checks that a retry rejects pre-caching introduced during a conflicting patch.
func TestStageCGUConflictRevalidates(t *testing.T) {
	current := testValidatedCGU()
	hub := testCGUHub(current.DeepCopy(), interceptor.Funcs{Patch: func(
		ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		changed := &cguv1alpha1.ClusterGroupUpgrade{}
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(object), changed); err != nil {
			return err
		}

		changed.Spec.PreCaching = true
		if err := fakeClient.Update(ctx, changed); err != nil {
			return err
		}

		return fakeClient.Patch(ctx, object, patch, opts...)
	}})
	disabled := false
	upgrade := rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace,
		ManagedPolicies: []string{"policy-b"}, Enable: &disabled}
	builder, err := newConfiguredCGUBuilder(hub, upgrade)
	require.NoError(t, err)

	validate := func(ctx context.Context, original, proposed *cguv1alpha1.ClusterGroupUpgrade) error {
		return validateStagedCGUCandidate(ctx, hub, original, proposed, "spoke")
	}

	_, err = applyCGUOnce(t.Context(), builder, upgrade, validate)
	require.True(t, apierrors.IsConflict(err))
	_, err = applyCGUOnce(t.Context(), builder, upgrade, validate)
	require.ErrorContains(t, err, "preCaching enabled")
}

// TestCGURevalidatesChanges checks targets and blockers again if the CGU changes before enablement.
func TestCGURevalidatesChanges(t *testing.T) {
	tests := map[string]struct {
		change  func(*cguv1alpha1.ClusterGroupUpgrade)
		message string
	}{
		"target": {
			change:  func(current *cguv1alpha1.ClusterGroupUpgrade) { current.Spec.Clusters = []string{"other"} },
			message: "requires only spoke",
		},
		"blocker": {
			change: func(current *cguv1alpha1.ClusterGroupUpgrade) {
				current.Spec.BlockingCRs = []cguv1alpha1.BlockingCR{{Name: "missing", Namespace: "default"}}
			},
			message: "waiting for blocking CGU",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			current := testValidatedCGU()
			hub := testChangingCGUHub(t, current, test.change)
			monitor := &rebootMonitor{events: make(chan rebootEvent, 8)}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			_, err := runOneConfiguredCGU(ctx, hub,
				rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace}, "spoke",
				&policyObservationMonitors{reboots: monitor}, nil)
			require.ErrorContains(t, err, test.message)
			actual, err := getWorkflowCGU(ctx, hub, client.ObjectKeyFromObject(current))
			require.NoError(t, err)
			require.False(t, *actual.Spec.Enable)
			require.Empty(t, monitor.events, "the discarded watch must not record false policy observations")
		})
	}
}

// TestCGUTargetsRecheckedAroundEnable checks label changes after blockers, before the patch, and after enablement.
func TestCGUTargetsRecheckedAroundEnable(t *testing.T) {
	for _, timing := range []string{"after blocker", "before enable", "after enable"} {
		t.Run(timing, func(t *testing.T) {
			current, hub, patches := testTargetCheckHub(t, timing)
			monitor := &rebootMonitor{events: make(chan rebootEvent, 8)}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			_, err := runOneConfiguredCGU(ctx, hub,
				rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace}, "spoke",
				&policyObservationMonitors{reboots: monitor}, nil)
			require.ErrorContains(t, err, "other")
			require.ErrorContains(t, err, "requires only spoke")

			if timing == "after enable" {
				require.ErrorContains(t, err, "was enabled")
				require.ErrorContains(t, err, "remediation may have started")
			}

			actual, err := getWorkflowCGU(ctx, hub, client.ObjectKeyFromObject(current))
			require.NoError(t, err)

			if timing == "after enable" {
				require.True(t, *actual.Spec.Enable)
				require.Equal(t, 1, *patches)
			} else {
				require.False(t, *actual.Spec.Enable)
				require.Zero(t, *patches)
			}
		})
	}
}

// TestEnabledCGUTargetEvidence checks target validation after CGU label actions change the live selector.
func TestEnabledCGUTargetEvidence(t *testing.T) {
	tests := map[string]struct {
		plan        [][]string
		clusters    []cguv1alpha1.ClusterState
		started     bool
		labelAction bool
		afterAction bool
		otherTarget bool
		wantError   string
		pending     bool
	}{
		"recorded plan":     {plan: [][]string{{"spoke"}}, started: true, labelAction: true},
		"already compliant": {clusters: []cguv1alpha1.ClusterState{{Name: "spoke"}}, started: true, labelAction: true},
		"plan includes another cluster": {
			plan: [][]string{{"spoke", "other"}}, started: true, labelAction: true, wantError: "other",
		},
		"awaiting target status":                  {labelAction: true, pending: true},
		"awaiting after-completion status":        {afterAction: true, pending: true},
		"other live target after action":          {labelAction: true, otherTarget: true, pending: true},
		"no matching target without label action": {started: true, wantError: "requires only spoke"},
		"disabled plan is stale":                  {plan: [][]string{{"spoke"}}, wantError: "requires only spoke"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			validated := testValidatedCGU()
			validated.Spec.Clusters = nil

			validated.Spec.ClusterLabelSelectors = []metav1.LabelSelector{{MatchLabels: map[string]string{"upgrade": "yes"}}}
			if test.labelAction {
				validated.Spec.Actions.BeforeEnable = &cguv1alpha1.BeforeEnable{RemoveClusterLabels: []string{"upgrade"}}
			}

			if test.afterAction {
				validated.Spec.Actions.AfterCompletion = &cguv1alpha1.AfterCompletion{AddClusterLabels: map[string]string{
					"upgrade": "complete",
				}}
			}

			current := validated.DeepCopy()
			enabled := true
			current.Spec.Enable = &enabled
			current.Status.RemediationPlan = test.plan

			current.Status.Clusters = test.clusters
			if test.started {
				current.Status.Status.StartedAt = metav1.Now()
			}

			hub := testCGUHub(current, interceptor.Funcs{})

			if test.otherTarget {
				other := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
					Name: "other", Labels: map[string]string{"upgrade": "yes"},
				}}
				require.NoError(t, hub.Client.Create(t.Context(), other))
			}

			err := validateEnabledCGU(t.Context(), hub, validated, "spoke")

			switch {
			case test.pending:
				require.ErrorIs(t, err, errCGUTargetEvidencePending)
			case test.wantError != "":
				require.ErrorContains(t, err, test.wantError)
			default:
				require.NoError(t, err)
			}

			if test.pending || test.wantError == "" {
				uncertain := true
				require.NoError(t, enableValidatedCGUOnce(t.Context(), hub, validated, &uncertain, "spoke"))
			}
		})
	}
}

// TestCGUSelectorCheckedBeforeEnable ensures actions cannot bypass the pre-enable target check.
func TestCGUSelectorCheckedBeforeEnable(t *testing.T) {
	current := testValidatedCGU()
	current.Spec.Clusters = nil
	current.Spec.ClusterLabelSelectors = []metav1.LabelSelector{{MatchLabels: map[string]string{"upgrade": "yes"}}}
	current.Spec.Actions.BeforeEnable = &cguv1alpha1.BeforeEnable{RemoveClusterLabels: []string{"upgrade"}}
	hub := testCGUHub(current.DeepCopy(), interceptor.Funcs{})
	uncertain := false

	err := enableValidatedCGUOnce(t.Context(), hub, current, &uncertain, "spoke")
	require.ErrorContains(t, err, "requires only spoke")
	actual, err := getWorkflowCGU(t.Context(), hub, client.ObjectKeyFromObject(current))
	require.NoError(t, err)
	require.False(t, *actual.Spec.Enable)
}

// TestEnabledCGURecordedTargetsInWatch catches extra targets that appear after the post-enable check.
func TestEnabledCGURecordedTargetsInWatch(t *testing.T) {
	current := testValidatedCGU()
	enabled := true
	current.Spec.Enable = &enabled
	current.Status.Status.StartedAt = metav1.Now()
	current.Status.RemediationPlan = [][]string{{"spoke", "other"}}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	monitor := &rebootMonitor{events: make(chan rebootEvent, 8)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: []string{"policy-a"}, reported: make(map[string]bool), monitor: monitor}
	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "failed", result.Status)
	require.Contains(t, result.Error, "other")
}

// TestCGURemembersObservedTargets preserves target evidence even if a later status omits the plan.
func TestCGURemembersObservedTargets(t *testing.T) {
	current := testValidatedCGU()
	enabled := true
	current.Spec.Enable = &enabled
	current.Status.Status.StartedAt = metav1.Now()
	current.Status.RemediationPlan = [][]string{{"spoke"}}
	monitor := &rebootMonitor{events: make(chan rebootEvent, 8)}
	tracker := &policyTracker{key: "default/upgrade", cluster: "spoke", uid: current.UID,
		policies: []string{"policy-a"}, reported: make(map[string]bool), monitor: monitor}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	_, done := tracker.observeObject(object)
	require.False(t, done)

	current.Status.RemediationPlan = nil
	current.Status.Status.CompletedAt = metav1.Now()
	current.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue}}
	object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(current)
	require.NoError(t, err)

	result, done := tracker.observeObject(object)
	require.True(t, done)
	require.Equal(t, "succeeded", result.Status)
	require.True(t, result.targetsVerified)
}

// TestCGUWaitsForTargetEvidence checks that deferred target verification resolves or fails at completion.
func TestCGUWaitsForTargetEvidence(t *testing.T) {
	tests := map[string]struct{ watchEvidence, readEvidence bool }{
		"missing at completion":    {},
		"recorded during watch":    {watchEvidence: true},
		"recorded after the watch": {readEvidence: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			current, hub := testCGUDeferredTargetHub(t, test.watchEvidence, test.readEvidence)
			monitor := &rebootMonitor{events: make(chan rebootEvent, 8)}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			result, err := runConfiguredCGUAttempt(ctx, hub,
				rdscoreupdateconfig.Upgrade{Name: current.Name, Namespace: current.Namespace}, "spoke",
				&policyObservationMonitors{reboots: monitor}, nil)
			if test.watchEvidence || test.readEvidence {
				require.NoError(t, err)
				require.Equal(t, "succeeded", result.Status)
			} else {
				require.ErrorContains(t, err, "targets could not be verified")
				require.Equal(t, "failed", result.Status)
			}
		})
	}
}

// testCGUDeferredTargetHub simulates TALM removing a selector label before publishing its terminal status.
func testCGUDeferredTargetHub(
	t *testing.T, watchEvidence, readEvidence bool) (*cguv1alpha1.ClusterGroupUpgrade, *clients.Settings) {
	t.Helper()

	current := testValidatedCGU()
	current.Spec.Clusters = nil
	current.Spec.ClusterLabelSelectors = []metav1.LabelSelector{{MatchLabels: map[string]string{"upgrade": "yes"}}}
	current.Spec.Actions.BeforeEnable = &cguv1alpha1.BeforeEnable{RemoveClusterLabels: []string{"upgrade"}}
	cguReads := 0

	var hub *clients.Settings

	hub = testCGUHub(current.DeepCopy(), interceptor.Funcs{
		Get: func(ctx context.Context, fakeClient client.WithWatch, key client.ObjectKey, object client.Object,
			opts ...client.GetOption) error {
			if err := fakeClient.Get(ctx, key, object, opts...); err != nil {
				return err
			}

			if cgu, ok := object.(*cguv1alpha1.ClusterGroupUpgrade); ok {
				cguReads++
				if readEvidence && cguReads >= 4 {
					cgu.Status.Status.StartedAt = metav1.Now()
					cgu.Status.RemediationPlan = [][]string{{"spoke"}}
				}
			}

			return nil
		},
		Patch: func(ctx context.Context, fakeClient client.WithWatch, object client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			if err := fakeClient.Patch(ctx, object, patch, opts...); err != nil {
				return err
			}

			spoke := &clusterv1.ManagedCluster{}
			if err := fakeClient.Get(ctx, client.ObjectKey{Name: "spoke"}, spoke); err != nil {
				return err
			}

			spoke.Labels = nil
			if err := fakeClient.Update(ctx, spoke); err != nil {
				return err
			}

			finished := current.DeepCopy()
			enabled := true
			finished.Spec.Enable = &enabled
			finished.Status.Status.StartedAt = metav1.Now()
			finished.Status.Status.CompletedAt = metav1.Now()

			finished.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue}}
			if watchEvidence {
				finished.Status.RemediationPlan = [][]string{{"spoke"}}
			}

			contents, err := runtime.DefaultUnstructuredConverter.ToUnstructured(finished)
			if err != nil {
				return err
			}

			_, err = hub.Interface.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
				Namespace(current.Namespace).Update(ctx, &unstructured.Unstructured{Object: contents}, metav1.UpdateOptions{})

			return err
		},
	})
	scheme := runtime.NewScheme()
	require.NoError(t, cguv1alpha1.AddToScheme(scheme))
	hub.Interface = dynamicfake.NewSimpleDynamicClient(scheme, current.DeepCopy())
	spoke := &clusterv1.ManagedCluster{}
	require.NoError(t, hub.Client.Get(t.Context(), client.ObjectKey{Name: "spoke"}, spoke))
	spoke.Labels = map[string]string{"upgrade": "yes"}
	require.NoError(t, hub.Client.Update(t.Context(), spoke))

	return current, hub
}

// testTargetCheckHub changes another ManagedCluster's labels at the selected phase of enablement.
func testTargetCheckHub(
	t *testing.T, timing string) (*cguv1alpha1.ClusterGroupUpgrade, *clients.Settings, *int) {
	t.Helper()

	current := testValidatedCGU()
	current.Spec.Clusters = nil
	current.Spec.ClusterLabelSelectors = []metav1.LabelSelector{{MatchLabels: map[string]string{"upgrade": "yes"}}}
	blocker := testValidatedCGU()
	blocker.Name = "blocker"
	blocker.Status.Conditions = []metav1.Condition{{Type: "Succeeded", Status: metav1.ConditionTrue}}
	blocker.Status.Status.CompletedAt = metav1.Now()

	if timing == "after blocker" {
		current.Spec.BlockingCRs = []cguv1alpha1.BlockingCR{{Name: blocker.Name, Namespace: blocker.Namespace}}
	}

	spoke := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "spoke", Labels: map[string]string{"upgrade": "yes"},
	}}
	other := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	lists, patches := 0, 0
	changeOther := func(ctx context.Context, fakeClient client.WithWatch) error {
		changed := &clusterv1.ManagedCluster{}
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: "other"}, changed); err != nil {
			return err
		}

		changed.Labels = map[string]string{"upgrade": "yes"}

		return fakeClient.Update(ctx, changed)
	}

	hub := clients.GetTestClients(clients.TestClientParams{
		K8sMockObjects:  []runtime.Object{current.DeepCopy(), blocker, spoke, other},
		SchemeAttachers: []clients.SchemeAttacher{cguv1alpha1.AddToScheme, clusterv1.Install},
		InterceptorFuncs: interceptor.Funcs{
			Get: func(ctx context.Context, fakeClient client.WithWatch, key client.ObjectKey,
				object client.Object, opts ...client.GetOption) error {
				if timing == "after blocker" && key.Name == "blocker" {
					if err := changeOther(ctx, fakeClient); err != nil {
						return err
					}
				}

				return fakeClient.Get(ctx, key, object, opts...)
			},
			List: func(ctx context.Context, fakeClient client.WithWatch, list client.ObjectList,
				opts ...client.ListOption) error {
				lists++
				if timing == "before enable" && lists == 2 {
					if err := changeOther(ctx, fakeClient); err != nil {
						return err
					}
				}

				return fakeClient.List(ctx, list, opts...)
			},
			Patch: func(ctx context.Context, fakeClient client.WithWatch, object client.Object,
				patch client.Patch, opts ...client.PatchOption) error {
				patches++

				if err := fakeClient.Patch(ctx, object, patch, opts...); err != nil {
					return err
				}

				if timing == "after enable" {
					return changeOther(ctx, fakeClient)
				}

				return nil
			},
		},
	})
	scheme := runtime.NewScheme()
	require.NoError(t, cguv1alpha1.AddToScheme(scheme))
	hub.Interface = dynamicfake.NewSimpleDynamicClient(scheme, current.DeepCopy())

	return current, hub, &patches
}

// testChangingCGUHub changes a CGU on its second read, after its first target validation.
func testChangingCGUHub(
	t *testing.T, current *cguv1alpha1.ClusterGroupUpgrade,
	change func(*cguv1alpha1.ClusterGroupUpgrade)) *clients.Settings {
	t.Helper()

	reads := 0
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "spoke"}}
	hub := clients.GetTestClients(clients.TestClientParams{
		K8sMockObjects:  []runtime.Object{current.DeepCopy(), cluster},
		SchemeAttachers: []clients.SchemeAttacher{cguv1alpha1.AddToScheme, clusterv1.Install},
		InterceptorFuncs: interceptor.Funcs{Get: func(
			ctx context.Context, fakeClient client.WithWatch, key client.ObjectKey,
			object client.Object, opts ...client.GetOption) error {
			if key.Name == current.Name {
				reads++
				if reads == 2 {
					changed := &cguv1alpha1.ClusterGroupUpgrade{}
					if err := fakeClient.Get(ctx, key, changed); err != nil {
						return err
					}

					change(changed)

					if err := fakeClient.Update(ctx, changed); err != nil {
						return err
					}
				}
			}

			return fakeClient.Get(ctx, key, object, opts...)
		}},
	})
	scheme := runtime.NewScheme()
	require.NoError(t, cguv1alpha1.AddToScheme(scheme))
	hub.Interface = dynamicfake.NewSimpleDynamicClient(scheme, current.DeepCopy())

	return hub
}

// testValidatedCGU returns a disabled policy-based CGU used by the workflow validation tests.
func testValidatedCGU() *cguv1alpha1.ClusterGroupUpgrade {
	disabled := false

	return &cguv1alpha1.ClusterGroupUpgrade{
		TypeMeta:   metav1.TypeMeta{APIVersion: "ran.openshift.io/v1alpha1", Kind: "ClusterGroupUpgrade"},
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: "default", UID: "cgu-uid", ResourceVersion: "1"},
		Spec: cguv1alpha1.ClusterGroupUpgradeSpec{Enable: &disabled, Clusters: []string{"spoke"},
			ManagedPolicies: []string{"policy-a"}, RemediationStrategy: &cguv1alpha1.RemediationStrategySpec{Timeout: 10}},
	}
}

// testCGUHub creates a fake hub containing current and the requested client interceptors.
func testCGUHub(current *cguv1alpha1.ClusterGroupUpgrade, interceptors interceptor.Funcs) *clients.Settings {
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "spoke"}}

	return clients.GetTestClients(clients.TestClientParams{K8sMockObjects: []runtime.Object{current, cluster},
		SchemeAttachers:  []clients.SchemeAttacher{cguv1alpha1.AddToScheme, clusterv1.Install},
		InterceptorFuncs: interceptors})
}

// TestStageCGUDisabledThenEnableWithoutChangingItsConfiguration checks staging after a transient read error,
// enablement, and reuse rejection.
func TestStageCGUDisabledThenEnableWithoutChangingItsConfiguration(t *testing.T) {
	transientFailures := 0
	hub := clients.GetTestClients(clients.TestClientParams{
		SchemeAttachers: []clients.SchemeAttacher{cguv1alpha1.AddToScheme, clusterv1.Install},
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

	require.NoError(t, stageCGU(ctx, hub, upgrade, "spoke"))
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
	require.ErrorContains(t, stageCGU(ctx, hub, upgrade, "spoke"), "enabled or started")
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

	monitor := startImageCacheMonitor(ctx, spoke, "spoke", nodes, true, nil)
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
		listed, version, listErr := listCGUWatchSnapshot(ctx, resource, upgrade.Name)
		require.NoError(t, listErr)
		require.Equal(t, current.UID, listed.GetUID())

		watcher, watchErr := resource.Watch(ctx, metav1.ListOptions{
			FieldSelector:   fields.OneTermEqualSelector("metadata.name", upgrade.Name).String(),
			ResourceVersion: version,
		})
		require.NoError(t, watchErr)
		watcher.Stop()
		t.Logf("CGU %s/%s: disabled, timeout %d minutes, watch available",
			upgrade.Namespace, upgrade.Name, current.Spec.RemediationStrategy.Timeout)
	}
}
