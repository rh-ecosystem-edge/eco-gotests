//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ginkgotypes "github.com/onsi/ginkgo/v2/types"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// imageGapTestSnapshot constructs a stable inventory with explicit node identity and capture boundaries.
func imageGapTestSnapshot(node string, uid types.UID, at time.Time, images ...cachedImage) nodeImageSnapshot {
	return nodeImageSnapshot{
		Node: node, UID: uid, BootID: "boot-a", StartedAt: at, CapturedAt: at, Images: images,
	}
}

// newImageGapTestMonitor prepares an image worker without accessing a cluster.
func newImageGapTestMonitor(
	t *testing.T, clock *gapTestClock, nodes []corev1.Node, saveSnapshots bool) (*imageCacheMonitor, context.Context) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	monitor := &imageCacheMonitor{
		cluster: "spoke", nodes: nodes, baselines: make(map[string]nodeImageSnapshot), gaps: make(map[string]bool),
		events: make(chan imageCacheEvent, 32), done: make(chan struct{}), cancel: cancel, saveSnapshots: saveSnapshots,
	}
	if saveSnapshots {
		monitor.snapshotDir = t.TempDir()
	}

	monitor.imageGaps = newImageGapMonitor(monitor)
	monitor.imageGaps.now = clock.Now

	return monitor, ctx
}

// waitImageGapIdle waits for an already requested diagnostic batch without advancing the fake clock.
func waitImageGapIdle(t *testing.T, monitor *imageGapMonitor) {
	t.Helper()

	require.Eventually(t, func() bool {
		monitor.mutex.Lock()
		defer monitor.mutex.Unlock()

		return !monitor.running && len(monitor.requests) == 0
	}, 2*time.Second, time.Millisecond)
}

// TestImageGapSamplesAndArtifacts checks endpoint and intermediate differences and saves every successful capture.
func TestImageGapSamplesAndArtifacts(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, true)

	var steps []string

	monitor.steps = newWorkflowStepReporter(func(message string) { steps = append(steps, message) })
	t.Cleanup(monitor.steps.finish)

	pinned := true
	imageA := cachedImage{ID: "a", RepoDigests: []string{"repo@sha256:a"}, Pinned: &pinned}
	imageB := cachedImage{ID: "b", RepoDigests: []string{"repo@sha256:b"}, Pinned: &pinned}
	imageC := cachedImage{ID: "c", RepoDigests: []string{"repo@sha256:c"}, Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), imageA, imageB)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	var captures atomic.Int32

	monitor.captureImages = func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeImageResult {
		index := captures.Add(1)
		images := [][]cachedImage{{imageA, imageB}, {imageA, imageC}, {imageA, imageB}}[index-1]
		snapshot := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(time.Millisecond), images...)

		return map[string]nodeImageResult{node.Name: {snapshot: snapshot}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: clock.Now(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	waitImageGapIdle(t, monitor.imageGaps)

	clock.Step(time.Minute)
	monitor.imageGaps.requestCheckpoint(gap.CGU, false)
	waitImageGapIdle(t, monitor.imageGaps)

	clock.Step(time.Minute)
	monitor.imageGaps.finishCGU(gap.CGU)
	observations, _, incomplete := monitor.finish(ctx)
	monitor.steps.finish()
	require.True(t, incomplete)
	require.Equal(t, "unknown", observations[1].Status)
	require.EqualValues(t, 3, captures.Load())
	require.Contains(t, strings.Join(steps, "\n"), "Gathering image inventory checkpoints")
	require.Contains(t, strings.Join(steps, "\n"), "policy attribution unknown")

	require.Len(t, monitor.imageGaps.results, 1)
	checkImageGapSampleChanges(t, monitor.imageGaps.results[0])
	checkImageGapArtifacts(t, monitor.snapshotDir, monitor.imageGaps.results)
}

// checkImageGapSampleChanges verifies transient changes even when the endpoints are identical.
func checkImageGapSampleChanges(t *testing.T, gapResult ImageCacheGapObservation) {
	t.Helper()

	require.Equal(t, "observed", gapResult.Status)
	require.Equal(t, "unknown", gapResult.Attribution)
	require.Equal(t, "sampled", gapResult.Coverage)
	require.Equal(t, 2, *gapResult.Comparison.PinnedBefore)
	require.Equal(t, 2, *gapResult.Comparison.PinnedAfter)
	require.Empty(t, gapResult.Comparison.Added)
	require.Empty(t, gapResult.Comparison.Removed)
	require.Len(t, gapResult.Samples, 4)
	require.Equal(t, "gap-retry", gapResult.Samples[2].Kind)
	require.Equal(t, "c", gapResult.Samples[2].Difference.Added[0].ID)
	require.Equal(t, "b", gapResult.Samples[2].Difference.Removed[0].ID)
	require.Equal(t, "b", gapResult.Samples[3].Difference.Added[0].ID)
	require.Equal(t, "c", gapResult.Samples[3].Difference.Removed[0].ID)
}

// checkImageGapArtifacts verifies saved inventories, human output and the additive workflow JSON.
func checkImageGapArtifacts(t *testing.T, directory string, gapResults []ImageCacheGapObservation) {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(directory, "snapshot-*.json"))
	require.NoError(t, err)
	require.Len(t, files, 4, "the baseline and every successful gap checkpoint have full artifacts")

	for _, sample := range gapResults[0].Samples {
		require.NotEmpty(t, sample.SnapshotFile)
		contents, readErr := os.ReadFile(sample.SnapshotFile)
		require.NoError(t, readErr)

		var artifact map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(contents, &artifact))
		require.Contains(t, artifact, "snapshot")

		if sample.Kind != "baseline" {
			require.Contains(t, artifact, "sample_kind")
			require.NotContains(t, artifact, "policy")
		}
	}

	formatted := imageGapReport(gapResults).String()
	require.Contains(t, formatted, "Policy attribution: unknown")
	require.Contains(t, formatted, "Net endpoint comparison: observed")
	require.Contains(t, formatted, "Change since previous successful sample: observed")
	require.Contains(t, formatted, "sha256:c")

	encoded, err := json.Marshal(upgradeWorkflowReport{ImageCacheGaps: gapResults})
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"image_cache_gap_observations"`)

	entry, err := json.Marshal(ginkgotypes.WrapEntryValue(imageGapReport(gapResults)))
	require.NoError(t, err)

	var value ginkgotypes.ReportEntryValue
	require.NoError(t, json.Unmarshal(entry, &value))

	var structured []ImageCacheGapObservation
	require.NoError(t, json.Unmarshal([]byte(value.AsJSON), &structured))
	require.Equal(t, gapResults, structured)
}

// TestImageGapRetryRate checks many reconnects against the one-minute capture limit and forced final capture.
func TestImageGapRetryRate(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, false)
	pinned := false
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), image)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	var captures atomic.Int32

	monitor.captureImages = func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeImageResult {
		captures.Add(1)

		return map[string]nodeImageResult{node.Name: {
			snapshot: imageGapTestSnapshot(node.Name, node.UID, clock.Now(), image),
		}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: clock.Now(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	waitImageGapIdle(t, monitor.imageGaps)

	for range 321 {
		clock.Step(5 * time.Second)
		monitor.imageGaps.requestCheckpoint(gap.CGU, false)
		waitImageGapIdle(t, monitor.imageGaps)
	}

	require.EqualValues(t, 27, captures.Load())

	monitor.imageGaps.finishCGU(gap.CGU)
	_, _, incomplete := monitor.finish(ctx)
	require.True(t, incomplete)
	require.EqualValues(t, 28, captures.Load(), "the CGU completion capture bypasses the cooldown")
	require.Len(t, monitor.imageGaps.results, 1)

	for _, sample := range monitor.imageGaps.results[0].Samples {
		require.Empty(t, sample.SnapshotFile)
	}
}

// TestImageGapEvidence keeps inventory, pin-state and individual-node failures distinct.
func TestImageGapEvidence(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b", UID: "uid-b"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-c", UID: "uid-c"}},
	}
	monitor, _ := newImageGapTestMonitor(t, &gapTestClock{current: start}, nodes, false)
	pinned := true
	beforeImage := cachedImage{ID: "old", RepoDigests: []string{"repo@sha256:old"}, Pinned: &pinned}
	monitor.imageGaps.recordBatch("workflow", "baseline", start, map[string]nodeImageResult{
		"node-a": {snapshot: imageGapTestSnapshot("node-a", "uid-a", start, beforeImage)},
		"node-b": {snapshot: imageGapTestSnapshot("node-b", "uid-b", start, beforeImage)},
		"node-c": {err: errors.New("baseline unavailable")},
	})
	monitor.imageGaps.recordGap(policyTransition{CGU: "default/upgrade", Status: "gap",
		ObservedAt: start.Add(time.Second), Reason: "watch expired"})
	monitor.imageGaps.recordBatch("default/upgrade", "gap-retry", start.Add(2*time.Second),
		map[string]nodeImageResult{
			"node-a": {err: errors.New("temporary CRI outage")},
			"node-b": {err: errors.New("temporary CRI outage")},
			"node-c": {err: errors.New("temporary CRI outage")},
		})

	monitor.imageGaps.mutex.Lock()
	monitor.imageGaps.windows["default/upgrade"].finishedAt = start.Add(3 * time.Second)
	monitor.imageGaps.mutex.Unlock()

	unknownPin := cachedImage{ID: "new", RepoDigests: []string{"repo@sha256:new"}}
	monitor.imageGaps.recordBatch("default/upgrade", "gap-completion", start.Add(4*time.Second),
		map[string]nodeImageResult{
			"node-a": {snapshot: imageGapTestSnapshot("node-a", "uid-a", start.Add(4*time.Second), unknownPin)},
			"node-b": {snapshot: imageGapTestSnapshot("node-b", "replacement", start.Add(4*time.Second), beforeImage)},
			"node-c": {snapshot: imageGapTestSnapshot("node-c", "uid-c", start.Add(4*time.Second), beforeImage)},
		})

	results := monitor.imageGaps.summarize()
	require.Len(t, results, 3)
	require.Equal(t, "observed", results[0].Status, "valid endpoints still establish image IDs")
	require.Equal(t, "unknown", results[0].Comparison.PinComparisonStatus)
	require.True(t, results[0].SamplingIncomplete)
	require.Equal(t, 1, results[0].FailedSamples)
	require.Equal(t, []string{"sha256:new"}, results[0].Comparison.AddedDigests)
	require.Nil(t, results[0].Comparison.PinnedAfter)
	require.Empty(t, results[0].Comparison.PinChanges)
	require.Contains(t, imageGapReport{results[0]}.String(), "temporary CRI outage")
	require.Contains(t, imageGapReport{results[0]}.String(), "Pin-state changes: unknown")
	require.Equal(t, "unknown", results[1].Status)
	require.Contains(t, results[1].Error, "was replaced")
	require.Equal(t, "unknown", results[2].Status)
	require.Contains(t, results[2].Error, "before the gap")
}

// TestImagePinUnknownReport prevents incomplete pin data from appearing as zero changes.
func TestImagePinUnknownReport(t *testing.T) {
	pinned, unpinned := true, false
	at := time.Now().UTC()
	before := imageGapTestSnapshot("node-a", "uid-a", at,
		cachedImage{ID: "known", Pinned: &pinned}, cachedImage{ID: "unknown"})
	after := imageGapTestSnapshot("node-a", "uid-a", at.Add(time.Second),
		cachedImage{ID: "known", Pinned: &unpinned}, cachedImage{ID: "unknown"})
	observation := ImageCacheObservation{Node: "node-a", Status: "unknown", Confidence: "unknown"}
	require.ErrorIs(t, compareImageSnapshots(&observation, before, after), errImagePinStateUnknown)
	require.Equal(t, "unknown", observation.PinComparisonStatus)
	require.Empty(t, observation.PinChanges, "known subsets must not be presented as complete pin changes")
	require.Contains(t, imageCacheReport{observation}.String(), "Pin state changes: unknown")
	require.NotContains(t, imageCacheReport{observation}.String(), "0 pinned, 0 unpinned")

	encoded, err := json.Marshal(observation)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"pin_comparison_status":"unknown"`)
}

// TestImageGapBoundaryAndOverlap uses completed-before and started-after boundaries and merges overlapping windows.
func TestImageGapBoundaryAndOverlap(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, _ := newImageGapTestMonitor(t, &gapTestClock{current: start}, []corev1.Node{node}, false)
	pinned := true
	imageA := cachedImage{ID: "a", Pinned: &pinned}
	imageB := cachedImage{ID: "b", Pinned: &pinned}

	monitor.imageGaps.recordBatch("workflow", "baseline", start,
		map[string]nodeImageResult{node.Name: {snapshot: imageGapTestSnapshot(node.Name, node.UID, start, imageA)}})
	monitor.imageGaps.recordGap(policyTransition{CGU: "default/first", Status: "gap",
		ObservedAt: start.Add(2 * time.Second), Reason: "watch interrupted"})
	overlap := imageGapTestSnapshot(node.Name, node.UID, start.Add(3*time.Second), imageB)
	overlap.StartedAt = start.Add(time.Second)
	monitor.imageGaps.recordBatch("default/first", "policy", start.Add(time.Second),
		map[string]nodeImageResult{node.Name: {snapshot: overlap}})
	monitor.imageGaps.mutex.Lock()
	monitor.imageGaps.windows["default/first"].finishedAt = start.Add(4 * time.Second)
	monitor.imageGaps.mutex.Unlock()

	monitor.imageGaps.recordGap(policyTransition{CGU: "default/second", Status: "gap",
		ObservedAt: start.Add(5 * time.Second), Reason: "watch expired"})
	straddlingFinish := imageGapTestSnapshot(node.Name, node.UID, start.Add(7*time.Second), imageB)
	straddlingFinish.StartedAt = start.Add(3 * time.Second)

	monitor.imageGaps.mutex.Lock()
	monitor.imageGaps.windows["default/second"].finishedAt = start.Add(6 * time.Second)
	monitor.imageGaps.mutex.Unlock()
	monitor.imageGaps.recordBatch("default/second", "policy", start.Add(3*time.Second),
		map[string]nodeImageResult{node.Name: {snapshot: straddlingFinish}})
	after := imageGapTestSnapshot(node.Name, node.UID, start.Add(8*time.Second), imageB)
	after.BootID = "boot-b"
	monitor.imageGaps.recordBatch("default/second", "gap-completion", start.Add(8*time.Second),
		map[string]nodeImageResult{node.Name: {snapshot: after}})

	results := monitor.imageGaps.summarize()
	require.Len(t, results, 1)
	require.Equal(t, []string{"default/first", "default/second"}, results[0].CGUs)
	require.Equal(t, start, results[0].From)
	require.Equal(t, start.Add(8*time.Second), results[0].To)
	require.Equal(t, "boot-a", results[0].PreviousBoot)
	require.Equal(t, "boot-b", results[0].CurrentBoot)
	require.Equal(t, "a", results[0].Comparison.Removed[0].ID)
	require.Equal(t, "b", results[0].Comparison.Added[0].ID)
}

// TestImageGapRequiresAfterBoundary rejects an inventory whose collection began before monitoring finished.
func TestImageGapRequiresAfterBoundary(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, _ := newImageGapTestMonitor(t, &gapTestClock{current: start}, []corev1.Node{node}, false)
	pinned := false
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, start, image)
	monitor.imageGaps.recordBatch("workflow", "baseline", start,
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})
	monitor.imageGaps.recordGap(policyTransition{
		CGU: "default/upgrade", Status: "gap", ObservedAt: start.Add(time.Second),
	})
	monitor.imageGaps.mutex.Lock()
	monitor.imageGaps.windows["default/upgrade"].finishedAt = start.Add(3 * time.Second)
	monitor.imageGaps.mutex.Unlock()

	straddling := imageGapTestSnapshot(node.Name, node.UID, start.Add(4*time.Second), image)
	straddling.StartedAt = start.Add(2 * time.Second)
	monitor.imageGaps.recordBatch("default/upgrade", "policy", straddling.StartedAt,
		map[string]nodeImageResult{node.Name: {snapshot: straddling}})
	results := monitor.imageGaps.summarize()
	require.Len(t, results, 1)
	require.Equal(t, "unknown", results[0].Status)
	require.Nil(t, results[0].Comparison)
	require.Contains(t, results[0].Error, "started after CGU monitoring finished")

	after := imageGapTestSnapshot(node.Name, node.UID, start.Add(5*time.Second), image)
	monitor.imageGaps.recordBatch("default/upgrade", "gap-completion", after.StartedAt,
		map[string]nodeImageResult{node.Name: {snapshot: after}})
	results = monitor.imageGaps.summarize()
	require.Equal(t, "observed", results[0].Status)
	require.Equal(t, after.CapturedAt, results[0].To)
}

// TestPendingImageGapAnchor retains a delayed event's pre-gap inventory only for committed attempts.
func TestPendingImageGapAnchor(t *testing.T) {
	start := time.Now().UTC()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, _ := newImageGapTestMonitor(t, &gapTestClock{current: start}, []corev1.Node{node}, false)
	pinned := true
	baseline := imageGapTestSnapshot(node.Name, node.UID, start.Add(-time.Minute), cachedImage{ID: "old", Pinned: &pinned})
	monitor.imageGaps.recordBatch("workflow", "baseline", baseline.CapturedAt,
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	reboots := &rebootMonitor{events: make(chan rebootEvent, 8)}
	target := &policyObservationMonitors{reboots: reboots, images: monitor}
	attempt := &pendingPolicyMonitor{target: target}
	attempt.watchGap("default/upgrade", "watch interrupted")

	later := imageGapTestSnapshot(node.Name, node.UID, time.Now().UTC().Add(time.Second),
		cachedImage{ID: "new", Pinned: &pinned})
	monitor.imageGaps.recordBatch("other", "gap-completion", later.CapturedAt,
		map[string]nodeImageResult{node.Name: {snapshot: later}})
	attempt.commit()

	window := monitor.imageGaps.windows["default/upgrade"]
	require.NotNil(t, window)
	require.Equal(t, "old", window.before[node.Name].snapshot.Images[0].ID)
	require.Empty(t, monitor.imageGaps.pending)

	other, _ := newImageGapTestMonitor(t, &gapTestClock{current: start}, []corev1.Node{node}, false)
	other.imageGaps.recordBatch("workflow", "baseline", baseline.CapturedAt,
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})
	discarded := &pendingPolicyMonitor{target: &policyObservationMonitors{reboots: reboots, images: other}}
	discarded.watchGap("default/retry", "watch interrupted")
	discarded.discard()
	require.Empty(t, other.imageGaps.pending)
	require.Empty(t, other.imageGaps.windows)
	require.Empty(t, other.imageGaps.requests)
	require.Empty(t, other.events)
}

// TestImageGapCaptureYieldsToPolicy ensures diagnostic work cannot block policy observation or its drain.
func TestImageGapCaptureYieldsToPolicy(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, false)
	pinned := false
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), image)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	started := make(chan struct{})

	var calls atomic.Int32

	monitor.captureImages = func(
		captureCtx context.Context, _ *clients.Settings, _ []corev1.Node,
	) map[string]nodeImageResult {
		if calls.Add(1) == 1 {
			close(started)
			<-captureCtx.Done()

			return map[string]nodeImageResult{node.Name: {err: captureCtx.Err()}}
		}

		return map[string]nodeImageResult{node.Name: {
			snapshot: imageGapTestSnapshot(node.Name, node.UID, clock.Now(), image),
		}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: clock.Now(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	awaitTestSignal(t, ctx, started, "gap checkpoint")

	for range 1000 {
		monitor.imageGaps.requestCheckpoint(gap.CGU, false)
	}

	monitor.imageGaps.mutex.Lock()
	pendingRequests := len(monitor.imageGaps.requests)
	monitor.imageGaps.mutex.Unlock()
	require.LessOrEqual(t, pendingRequests, 1)

	clock.Step(time.Second)
	monitor.enqueue(policyTransition{CGU: gap.CGU, Policy: "policy-a", Status: "observed", ObservedAt: clock.Now()})
	require.NoError(t, monitor.flush(ctx))
	require.False(t, monitor.isAbandoned())

	clock.Step(time.Second)
	monitor.imageGaps.finishCGU(gap.CGU)
	observations, notices, incomplete := monitor.finish(ctx)
	require.True(t, incomplete)
	require.GreaterOrEqual(t, len(observations), 3)
	require.Equal(t, "unknown", observations[1].Status)
	require.Equal(t, "unknown", observations[2].Status)
	require.True(t, strings.Contains(strings.Join(notices, " "), "context canceled"), fmt.Sprint(notices))
	require.Len(t, monitor.imageGaps.results, 1)
	require.Equal(t, "observed", monitor.imageGaps.results[0].Status)
}

// TestImageGapCompletionIsRetriedAfterPreemption preserves the mandatory post-CGU capture.
func TestImageGapCompletionIsRetriedAfterPreemption(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, false)
	pinned := false
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), image)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	completionStarted := make(chan struct{})

	var calls atomic.Int32

	monitor.captureImages = func(
		captureCtx context.Context, _ *clients.Settings, _ []corev1.Node,
	) map[string]nodeImageResult {
		if calls.Add(1) == 2 {
			close(completionStarted)
			<-captureCtx.Done()

			return map[string]nodeImageResult{node.Name: {err: captureCtx.Err()}}
		}

		return map[string]nodeImageResult{node.Name: {
			snapshot: imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(time.Millisecond), image),
		}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	gap := policyTransition{CGU: "default/first", Policy: "watch-gap", Status: "gap",
		ObservedAt: clock.Now(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	waitImageGapIdle(t, monitor.imageGaps)
	clock.Step(time.Second)
	monitor.imageGaps.finishCGU(gap.CGU)
	awaitTestSignal(t, ctx, completionStarted, "completion checkpoint")

	clock.Step(time.Second)
	monitor.enqueue(policyTransition{
		CGU: "default/second", Policy: "policy-a", Status: "observed", ObservedAt: clock.Now(),
	})
	require.NoError(t, monitor.flush(ctx))
	clock.Step(time.Second)
	monitor.finish(ctx)

	require.EqualValues(t, 4, calls.Load(), "the interrupted completion capture is retried after the policy")
	require.Len(t, monitor.imageGaps.results, 1)
	require.Equal(t, "observed", monitor.imageGaps.results[0].Status)
	require.False(t, monitor.imageGaps.results[0].ToStartedAt.Before(monitor.imageGaps.results[0].CGUFinishedAt))
}

// TestImageGapSnapshotWriteFailure retains an observed comparison while reporting failed artifacts.
func TestImageGapSnapshotWriteFailure(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, true)
	pinned := true
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), image)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})
	monitor.snapshotDir = filepath.Join(t.TempDir(), "missing-directory")

	monitor.captureImages = func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeImageResult {
		return map[string]nodeImageResult{node.Name: {
			snapshot: imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(time.Millisecond), image),
		}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: clock.Now(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	waitImageGapIdle(t, monitor.imageGaps)
	clock.Step(time.Second)
	monitor.imageGaps.finishCGU(gap.CGU)
	_, notices, incomplete := monitor.finish(ctx)
	require.True(t, incomplete)
	require.Contains(t, strings.Join(notices, " "), "Cannot save image gap checkpoint")
	require.Len(t, monitor.imageGaps.results, 1)
	require.Equal(t, "observed", monitor.imageGaps.results[0].Status)
	require.NotEmpty(t, monitor.imageGaps.results[0].Samples[1].ArtifactError)
	require.Empty(t, monitor.imageGaps.results[0].Samples[1].SnapshotFile)
}

// TestImageSnapshotSavedAfterAbandon retains a successful capture even when policy monitoring is stopped.
func TestImageSnapshotSavedAfterAbandon(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, _ := newImageGapTestMonitor(t, clock, []corev1.Node{node}, true)
	pinned := false
	snapshot := imageGapTestSnapshot(node.Name, node.UID, clock.Now(), cachedImage{ID: "a", Pinned: &pinned})
	results := map[string]nodeImageResult{node.Name: {snapshot: snapshot}}
	event := policyTransition{CGU: "default/upgrade", Policy: "policy-a", Status: "observed", ObservedAt: clock.Now()}
	samples := monitor.imageGaps.recordBatch(event.CGU, "policy", event.ObservedAt, results)
	monitor.abandoned = true

	monitor.recordSnapshotsWithSamples(event, results, samples)

	require.Equal(t, "unknown", monitor.results[0].Status)
	require.NotEmpty(t, monitor.results[0].SnapshotFile)
	require.FileExists(t, monitor.results[0].SnapshotFile)
	require.Equal(t, monitor.results[0].SnapshotFile, samples[node.Name].SnapshotFile)
}

// TestImageGapReportsFailedCompletion includes a failed post-CGU sample even without a final inventory.
func TestImageGapReportsFailedCompletion(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, false)
	pinned := false
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), image)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	var calls atomic.Int32

	monitor.captureImages = func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeImageResult {
		if calls.Add(1) == 2 {
			return map[string]nodeImageResult{node.Name: {err: errors.New("CRI unavailable after CGU")}}
		}

		return map[string]nodeImageResult{node.Name: {
			snapshot: imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(time.Millisecond), image),
		}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: clock.Now(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	waitImageGapIdle(t, monitor.imageGaps)
	clock.Step(time.Second)
	monitor.imageGaps.policyQueued()
	monitor.imageGaps.finishCGU(gap.CGU)
	clock.Step(time.Second)
	monitor.imageGaps.policyFinished()
	monitor.finish(ctx)

	require.Len(t, monitor.imageGaps.results, 1)
	result := monitor.imageGaps.results[0]
	require.Equal(t, "unknown", result.Status)
	require.True(t, result.SamplingIncomplete)
	require.Equal(t, 1, result.FailedSamples)
	require.Contains(t, result.Error, "no successful image checkpoint")
	require.Contains(t, imageGapReport{result}.String(), "CRI unavailable after CGU")
	require.Equal(t, "gap-completion", result.Samples[len(result.Samples)-1].Kind)
	require.True(t, result.Samples[len(result.Samples)-1].OutsideWindow)
}

// TestImageGapRetryFanout exercises the shared watch's checkpoint requests and the disabled-image path.
func TestImageGapRetryFanout(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, ctx := newImageGapTestMonitor(t, clock, []corev1.Node{node}, false)
	pinned := false
	image := cachedImage{ID: "a", Pinned: &pinned}
	baseline := imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(-time.Minute), image)
	monitor.recordBaselines(policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: baseline.CapturedAt},
		map[string]nodeImageResult{node.Name: {snapshot: baseline}})

	var calls atomic.Int32

	monitor.captureImages = func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeImageResult {
		calls.Add(1)

		return map[string]nodeImageResult{node.Name: {
			snapshot: imageGapTestSnapshot(node.Name, node.UID, clock.Now().Add(time.Millisecond), image),
		}}
	}
	go monitor.collect(ctx)
	go monitor.imageGaps.run(ctx)

	reboots := &rebootMonitor{events: make(chan rebootEvent, 8)}
	monitors := &policyObservationMonitors{reboots: reboots, images: monitor}
	monitors.watchGapAt("default/upgrade", "watch expired", clock.Now())
	waitImageGapIdle(t, monitor.imageGaps)
	clock.Step(time.Minute)
	requestGapCheckpoint(monitors, "default/upgrade")
	waitImageGapIdle(t, monitor.imageGaps)
	require.EqualValues(t, 2, calls.Load())

	clock.Step(time.Second)
	monitor.imageGaps.finishCGU("default/upgrade")
	monitor.finish(ctx)
	require.EqualValues(t, 3, calls.Load())

	disabled := &policyObservationMonitors{reboots: &rebootMonitor{events: make(chan rebootEvent, 4)}}
	disabled.watchGapAt("default/disabled", "watch expired", clock.Now())
	requestGapCheckpoint(disabled, "default/disabled")
	require.EqualValues(t, 3, calls.Load(), "disabled image monitoring does not capture images")
}

// TestImageGapRecordsImageQueueLoss keeps image-side queue failures separate from reboot gaps.
func TestImageGapRecordsImageQueueLoss(t *testing.T) {
	clock := &gapTestClock{current: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}}
	monitor, _ := newImageGapTestMonitor(t, clock, []corev1.Node{node}, false)
	monitor.events = make(chan imageCacheEvent, 1)

	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "one", Status: "observed", ObservedAt: clock.Now()})
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "two", Status: "observed", ObservedAt: clock.Now()})

	require.True(t, monitor.isAbandoned())
	require.Equal(t, []string{"image observation queue was full"},
		monitor.imageGaps.windows["default/upgrade"].reasons)
}
