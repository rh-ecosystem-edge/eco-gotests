//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"errors"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestBootRetryReleasesConcurrencySlot checks an unavailable node does not prevent another node from being captured.
func TestBootRetryReleasesConcurrencySlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	semaphore := make(chan struct{}, 1)
	slowStarted := make(chan struct{}, 1)
	slowDone := make(chan struct{})

	capture := func(_ context.Context, _ *clients.Settings, node string, _ types.UID) (nodeBootSnapshot, error) {
		if node == "slow" {
			select {
			case slowStarted <- struct{}{}:
			default:
			}

			return nodeBootSnapshot{}, errors.New("node is rebooting")
		}

		return nodeBootSnapshot{Node: node}, nil
	}

	go func() {
		defer close(slowDone)

		_, _ = captureNodeBootWithTiming(ctx, nil, "slow", "uid", time.Second, 50*time.Millisecond,
			50*time.Millisecond, semaphore, capture)
	}()

	awaitTestSignal(t, ctx, slowStarted, "slow node attempt")
	result, err := captureNodeBootWithTiming(ctx, nil, "healthy", "uid", 200*time.Millisecond, time.Millisecond,
		50*time.Millisecond, semaphore, capture)
	require.NoError(t, err)
	require.Equal(t, "healthy", result.Node)
	cancel()
	awaitTestSignal(t, t.Context(), slowDone, "canceled slow node")
}

// TestBootRetryWaitsForRecovery checks repeated temporary errors can recover within the configured budget.
func TestBootRetryWaitsForRecovery(t *testing.T) {
	attempts := 0
	capture := func(_ context.Context, _ *clients.Settings, node string, _ types.UID) (nodeBootSnapshot, error) {
		attempts++
		if attempts < 4 {
			return nodeBootSnapshot{}, errors.New("node is rebooting")
		}

		return nodeBootSnapshot{Node: node}, nil
	}

	result, err := captureNodeBootWithTiming(t.Context(), nil, "node-a", "uid", time.Second,
		time.Millisecond, 50*time.Millisecond, make(chan struct{}, 1), capture)
	require.NoError(t, err)
	require.Equal(t, "node-a", result.Node)
	require.Equal(t, 4, attempts)
}

// TestRebootCollectorPreemptsSlowCapture verifies later policy snapshots are not blocked by a rebooting node.
func TestRebootCollectorPreemptsSlowCapture(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	started := make(chan struct{})
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "healthy", UID: "healthy-uid"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "slow", UID: "slow-uid"}},
	}
	initialTime := time.Now().UTC().Add(-time.Minute)

	baselines := make(map[string]nodeBootSnapshot)
	for _, node := range nodes {
		baselines[node.Name] = gapTestSnapshot(node.Name, node.UID, initialTime, initialTime, "boot-a")
	}

	monitor := &rebootMonitor{cluster: "spoke", nodes: nodes, baselines: baselines,
		initialBaselines: maps.Clone(baselines), events: make(chan rebootEvent, 8), done: make(chan struct{}), cancel: cancel}

	var captures atomic.Int32

	capture := func(ctx context.Context, _ *clients.Settings, nodes []corev1.Node) map[string]nodeBootResult {
		at := time.Now().UTC()

		results := make(map[string]nodeBootResult)
		for _, node := range nodes {
			results[node.Name] = nodeBootResult{snapshot: gapTestSnapshot(node.Name, node.UID, at, at, "boot-a")}
		}

		if captures.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			results["slow"] = nodeBootResult{err: ctx.Err()}
		}

		return results
	}
	go monitor.collect(ctx, capture)

	monitor.enqueue(policyTransition{
		CGU: "default/upgrade", Policy: "first", Status: "observed", ObservedAt: time.Now().UTC(),
	})
	awaitTestSignal(t, ctx, started, "first capture")
	monitor.enqueue(policyTransition{
		CGU: "default/upgrade", Policy: "second", Status: "observed", ObservedAt: time.Now().UTC(),
	})
	require.NoError(t, monitor.flush(ctx))
	results, _ := monitor.finish(ctx)

	require.EqualValues(t, 2, captures.Load())
	require.Len(t, results, 4)
	require.Equal(t, "ok", results[0].Status)
	require.Equal(t, "unknown", results[1].Status)
	require.Equal(t, "ok", results[2].Status)
}

// TestReplayedBoundaryKeepsNodeAttributionUnknown retains the independent since-baseline reboot count.
func TestReplayedBoundaryKeepsNodeAttributionUnknown(t *testing.T) {
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	before := time.Now().UTC().Add(-time.Minute)
	baseline := gapTestSnapshot(node.Name, node.UID, before, before, "boot-a")
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines:        map[string]nodeBootSnapshot{node.Name: baseline},
		initialBaselines: map[string]nodeBootSnapshot{node.Name: baseline},
		overlaps:         map[string]*rebootOverlap{node.Name: {baseline: baseline}}}
	after := time.Now().UTC()
	snapshot := gapTestSnapshot(node.Name, node.UID, after, after, "boot-a", "boot-b")
	monitor.recordSnapshots(policyTransition{CGU: "default/upgrade", Policy: "policy-a", ObservedAt: after,
		Uncertain: true, Reason: "replayed policy boundary"}, map[string]nodeBootResult{node.Name: {snapshot: snapshot}})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Nil(t, monitor.results[0].Count)
	require.Equal(t, 1, *monitor.results[0].RebootsSinceBaseline)
	require.Contains(t, monitor.results[0].Error, "replayed policy boundary")
	require.Empty(t, monitor.overlaps)
}

// TestReplayedBoundaryKeepsImageAttributionUnknown checks the same uncertainty applies to image snapshots.
func TestReplayedBoundaryKeepsImageAttributionUnknown(t *testing.T) {
	pinned := false
	before := time.Now().UTC().Add(-time.Minute)
	baseline := nodeImageSnapshot{Node: "node-a", UID: "node-uid", CapturedAt: before,
		Images: []cachedImage{{ID: "image-a", Pinned: &pinned}}}
	monitor := &imageCacheMonitor{cluster: "spoke", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}},
		baselines: map[string]nodeImageSnapshot{"node-a": baseline}, gaps: make(map[string]bool)}
	after := baseline
	after.CapturedAt = time.Now().UTC()
	monitor.recordSnapshots(policyTransition{CGU: "default/upgrade", Policy: "policy-a", Status: "observed",
		ObservedAt: after.CapturedAt, Uncertain: true, Reason: "replayed policy boundary"},
		map[string]nodeImageResult{"node-a": {snapshot: after}})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Contains(t, monitor.results[0].Error, "replayed policy boundary")
}

// TestMissingBaselineStaysUnknown ensures later snapshots never invent a count since the original baseline.
func TestMissingBaselineStaysUnknown(t *testing.T) {
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: make(map[string]nodeBootSnapshot), initialBaselines: make(map[string]nodeBootSnapshot)}
	monitor.recordBaselineFailure(node.Name, errors.New("node unavailable"))

	now := time.Now().UTC()
	first := gapTestSnapshot(node.Name, node.UID, now, now, "boot-a")
	monitor.recordSnapshots(policyTransition{CGU: "default/upgrade", Policy: "first", ObservedAt: now},
		map[string]nodeBootResult{node.Name: {snapshot: first}})
	require.Equal(t, "unknown", monitor.results[0].Status)
	require.Equal(t, "unknown", monitor.results[1].Status)

	later := now.Add(time.Second)
	second := gapTestSnapshot(node.Name, node.UID, later, later, "boot-a", "boot-b")
	monitor.recordSnapshots(policyTransition{CGU: "default/upgrade", Policy: "second", ObservedAt: later},
		map[string]nodeBootResult{node.Name: {snapshot: second}})
	require.Equal(t, "ok", monitor.results[2].Status)
	require.Equal(t, 1, *monitor.results[2].Count)
	require.Nil(t, monitor.results[2].RebootsSinceBaseline)
}

// TestCompletedCGUResults checks that every configured upgrade has exactly one successful ordered result.
func TestCompletedCGUResults(t *testing.T) {
	upgrades := []rdscoreupdateconfig.Upgrade{
		{Namespace: "default", Name: "first"}, {Namespace: "default", Name: "second"},
	}
	success := []cguWatchResult{{CGU: "default/first", Status: "succeeded"}, {CGU: "default/second", Status: "succeeded"}}
	require.NoError(t, validateCompletedCGUs(success, upgrades))
	require.Error(t, validateCompletedCGUs(success[:1], upgrades))
	require.Error(t, validateCompletedCGUs([]cguWatchResult{success[1], success[0]}, upgrades))
	failed := []cguWatchResult{success[0], {CGU: "default/second", Status: "failed"}}
	require.Error(t, validateCompletedCGUs(failed, upgrades))
	require.Error(t, validateCompletedCGUs(nil, nil))
}

// TestIncompleteImageBaselineDoesNotBlockCGUs checks the deprecated strict setting remains non-blocking.
func TestIncompleteImageBaselineDoesNotBlockCGUs(t *testing.T) {
	previous := rdscoreupdateinittools.RDSCoreUpdateConfig

	t.Cleanup(func() { rdscoreupdateinittools.RDSCoreUpdateConfig = previous })

	rdscoreupdateinittools.RDSCoreUpdateConfig = &rdscoreupdateconfig.Config{
		ImageCacheMonitoring: rdscoreupdateconfig.ImageCacheMonitoring{Enabled: true, FailOnIncomplete: true},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	steps := newWorkflowStepReporter(func(string) {})
	defer steps.finish()

	report := &upgradeWorkflowReport{}
	monitors := startWorkflowMonitors(ctx, "spoke", &rebootMonitor{}, steps, report)
	require.NotNil(t, monitors.images)
	require.True(t, report.ImageCacheEnabled)

	_, notices, incomplete := monitors.images.finish(ctx)
	require.True(t, incomplete)
	require.Contains(t, notices,
		"Image fail_on_incomplete is deprecated; observation failures do not fail successful CGUs")
}
