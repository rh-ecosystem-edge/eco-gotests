//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/config"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type gapTestClock struct {
	mutex   sync.Mutex
	current time.Time
}

// Now returns the current test time safely while the collector is running.
func (clock *gapTestClock) Now() time.Time {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()

	return clock.current
}

// Step advances the test time.
func (clock *gapTestClock) Step(duration time.Duration) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()

	clock.current = clock.current.Add(duration)
}

// gapTestSnapshot returns a stable node capture with the last supplied ID as its current boot.
func gapTestSnapshot(node string, uid types.UID, started, captured time.Time, boots ...string) nodeBootSnapshot {
	return nodeBootSnapshot{
		Node: node, UID: uid, BootID: boots[len(boots)-1], BootIDs: boots,
		CaptureStartedAt: started, CapturedAt: captured, JournalReadStartedAt: started,
	}
}

// TestRebootGapRecovery verifies queued captures, rolling checkpoints, rotation, and unchanged policy uncertainty.
func TestRebootGapRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	const (
		older     = "3e29efe3b4bf4b4ea77395a7faa40c86"
		baseline  = "64d30796e3ad42e8946d5295847cf963"
		bootOne   = "ee5fd550fed14923bb5e7e4928671e5f"
		bootTwo   = "e52519be9ba04cf686bcf73b92fb57c4"
		bootThree = "3705541bb8d8447583944c947c3fa41b"
		bootFour  = "b1f6336bebaf494da3e24eb4f949b233"
	)

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, older, baseline)
	monitor := &rebootMonitor{
		cluster: "spoke", nodes: []corev1.Node{node}, baselines: map[string]nodeBootSnapshot{node.Name: initial},
		initialBaselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 8),
		done: make(chan struct{}), cancel: cancel,
	}

	var captures int

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++
		started := time.Now().UTC()
		boots := [][]string{{older, baseline, bootOne}, {baseline, bootOne, bootTwo},
			{bootOne, bootTwo, bootThree, bootFour}}[captures-1]
		snapshot := gapTestSnapshot(node.Name, node.UID, started, time.Now().UTC(), boots...)

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}

	go monitor.collect(ctx, capture)

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"}
	monitor.enqueue(gap)
	require.NoError(t, monitor.flush(ctx))

	monitor.enqueue(policyTransition{CGU: gap.CGU, Policy: "policy-a", Status: "observed", ObservedAt: time.Now().UTC()})
	require.NoError(t, monitor.flush(ctx))

	monitor.finishCGU(gap.CGU)
	results, _ := monitor.finish(ctx)

	require.Equal(t, 3, captures)
	require.Equal(t, "unknown", results[0].Status, "the watch gap must remain an incomplete policy observation")
	require.Equal(t, "unknown", results[1].Status, "the policy interval spanning the gap must remain unknown")
	require.Len(t, monitor.gapObservations, 1)

	got := monitor.gapObservations[0]
	require.Equal(t, "observed", got.Status)
	require.Equal(t, "unknown", got.Attribution)
	require.Equal(t, baseline, got.PreviousBoot)
	require.Equal(t, bootFour, got.CurrentBoot)
	require.Equal(t, 4, *got.Count)
	require.Equal(t, []string{bootOne, bootTwo, bootThree, bootFour}, got.BootIDs)
	require.Equal(t, []string{"watch interrupted"}, got.Reasons)
}

// TestRebootGapEvidence checks zero, missing history, replacement nodes, and captures spanning the gap endpoint.
func TestRebootGapEvidence(t *testing.T) {
	start := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")

	for _, test := range []struct {
		name      string
		uid       types.UID
		boots     []string
		started   time.Time
		wantCount *int
		wantError string
	}{
		{name: "same boot", uid: node.UID, boots: []string{"boot-a"}, started: start.Add(5 * time.Second), wantCount: new(0)},
		{name: "one reboot", uid: node.UID, boots: []string{"boot-a", "boot-b"},
			started: start.Add(5 * time.Second), wantCount: new(1)},
		{name: "previous boot rotated", uid: node.UID, boots: []string{"boot-b"},
			started: start.Add(5 * time.Second), wantError: "baseline boot is missing"},
		{name: "node replaced", uid: "replacement", boots: []string{"boot-a", "boot-b"},
			started: start.Add(5 * time.Second), wantError: "was replaced"},
		{name: "capture overlaps completion", uid: node.UID, boots: []string{"boot-a", "boot-b"},
			started: start.Add(3 * time.Second), wantError: "no successful checkpoint was captured after"},
	} {
		t.Run(test.name, func(t *testing.T) {
			monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
				baselines: map[string]nodeBootSnapshot{node.Name: initial},
				gapEvents: []policyTransition{{CGU: "default/upgrade", ObservedAt: start.Add(2 * time.Second), Reason: "gap"}},
				gapEnds:   map[string]time.Time{"default/upgrade": start.Add(4 * time.Second)}}
			snapshot := gapTestSnapshot(node.Name, test.uid, test.started, start.Add(6*time.Second), test.boots...)
			monitor.recordBootCheckpoint(node.Name, snapshot)

			observations := monitor.summarizeRebootGaps()
			require.Len(t, observations, 1)
			require.Equal(t, test.wantCount, observations[0].Count)

			if test.wantError != "" {
				require.Equal(t, "unknown", observations[0].Status)
				require.ErrorContains(t, errors.New(observations[0].Error), test.wantError)
			} else {
				require.Equal(t, "observed", observations[0].Status)
			}
		})
	}
}

// TestRebootGapRangesCoalesce ensures overlapping CGU windows do not double-count the same reboot.
func TestRebootGapRangesCoalesce(t *testing.T) {
	start := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	monitor := &rebootMonitor{
		cluster: "spoke", nodes: []corev1.Node{node}, baselines: map[string]nodeBootSnapshot{node.Name: initial},
		gapEvents: []policyTransition{
			{CGU: "default/first", ObservedAt: start.Add(2 * time.Second), Reason: "watch interrupted"},
			{CGU: "default/second", ObservedAt: start.Add(4 * time.Second), Reason: "invalid policy index"},
		},
		gapEnds: map[string]time.Time{
			"default/first": start.Add(6 * time.Second), "default/second": start.Add(8 * time.Second),
		},
	}

	for index, boots := range [][]string{
		{"boot-a", "boot-b"}, {"boot-a", "boot-b", "boot-c"},
		{"boot-a", "boot-b", "boot-c", "boot-d"}, {"boot-a", "boot-b", "boot-c", "boot-d", "boot-e"},
	} {
		captured := start.Add(time.Duration(3+index*2) * time.Second)
		snapshot := gapTestSnapshot(node.Name, node.UID, captured.Add(-time.Second), captured, boots...)
		monitor.recordBootCheckpoint(node.Name, snapshot)
	}

	observations := monitor.summarizeRebootGaps()
	require.Len(t, observations, 1)
	require.Equal(t, []string{"default/first", "default/second"}, observations[0].CGUs)
	require.Equal(t, 4, *observations[0].Count)
	require.Equal(t, []string{"boot-b", "boot-c", "boot-d", "boot-e"}, observations[0].BootIDs)
}

// TestRebootGapCaptureAlreadyRunning preserves the checkpoint before a gap even when its queue event is delayed.
func TestRebootGapCaptureAlreadyRunning(t *testing.T) {
	start := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 1)}

	gap := policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: start.Add(2 * time.Second), Reason: "watch interrupted"}
	monitor.enqueue(gap)

	inFlight := gapTestSnapshot(node.Name, node.UID, start.Add(time.Second), start.Add(3*time.Second), "boot-a", "boot-b")
	monitor.recordSnapshots(policyTransition{CGU: gap.CGU, Policy: "policy-a", ObservedAt: start.Add(time.Second)},
		map[string]nodeBootResult{node.Name: {snapshot: inFlight}})
	monitor.recordUnobserved(requireTestEvent(t, monitor.events).transition)

	monitor.gapEnds = map[string]time.Time{gap.CGU: start.Add(4 * time.Second)}
	recovered := gapTestSnapshot(node.Name, node.UID, start.Add(5*time.Second), start.Add(6*time.Second),
		"boot-a", "boot-b", "boot-c")
	monitor.recordBootCheckpoint(node.Name, recovered)

	observations := monitor.summarizeRebootGaps()
	require.Len(t, observations, 1)
	require.Equal(t, "boot-a", observations[0].PreviousBoot)
	require.Equal(t, 2, *observations[0].Count)
	require.Equal(t, "unknown", monitor.results[0].Status)
}

// TestRebootGapQueueOverflow recovers from the final capture even when both gap requests are dropped.
func TestRebootGapQueueOverflow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 1),
		done: make(chan struct{}), cancel: cancel}

	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "skipped", Status: "skipped"})
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
	monitor.finishCGU("default/upgrade")

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		started := time.Now().UTC()
		snapshot := gapTestSnapshot(node.Name, node.UID, started, time.Now().UTC(), "boot-a", "boot-b")

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}
	go monitor.collect(ctx, capture)

	require.NoError(t, monitor.flush(ctx))

	monitor.enqueue(policyTransition{
		CGU: "workflow", Policy: "post-upgrade", Status: "observed", ObservedAt: time.Now().UTC(),
	})
	results, _ := monitor.finish(ctx)

	require.Len(t, monitor.gapObservations, 1)
	require.Equal(t, 1, *monitor.gapObservations[0].Count)
	require.Equal(t, "unknown", results[len(results)-1].Status, "the dropped gap must still fail completeness checks")
}

// TestRepeatedWatchGapsCaptureCheckpoints bounds extra captures during repeated interruptions.
func TestRepeatedWatchGapsCaptureCheckpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	clock := &gapTestClock{current: time.Now()}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel, gapCaptureNow: clock.Now}

	var captures int

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++
		started := time.Now().UTC()
		snapshot := gapTestSnapshot(node.Name, node.UID, started, time.Now().UTC(), "boot-a")

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}
	go monitor.collect(ctx, capture)

	for range 321 {
		monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
			ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
		require.NoError(t, monitor.flush(ctx))
		clock.Step(5 * time.Second)
	}

	monitor.finishCGU("default/upgrade")
	results, _ := monitor.finish(ctx)

	require.Equal(t, 28, captures, "27 rate-limited captures plus the final CGU checkpoint")
	require.Len(t, results, 321, "each missed policy boundary remains recorded")
	require.Len(t, monitor.gapObservations, 1)
	require.Equal(t, []string{"watch interrupted"}, monitor.gapObservations[0].Reasons)
	require.Zero(t, *monitor.gapObservations[0].Count)
}

// TestGapRetryCheckpoint refreshes history after the interval without inventing another policy gap.
func TestGapRetryCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	clock := &gapTestClock{current: time.Now()}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel, gapCaptureNow: clock.Now}

	var captures int

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++
		started := time.Now().UTC()
		snapshot := gapTestSnapshot(node.Name, node.UID, started, time.Now().UTC(), "boot-a")

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}
	go monitor.collect(ctx, capture)

	monitors := &policyObservationMonitors{reboots: monitor}
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
	require.NoError(t, monitor.flush(ctx))

	clock.Step(59 * time.Second)
	requestGapCheckpoint(monitors, "default/upgrade")
	require.NoError(t, monitor.flush(ctx))
	require.Equal(t, 1, captures)

	clock.Step(time.Second)
	requestGapCheckpoint(monitors, "default/upgrade")
	require.NoError(t, monitor.flush(ctx))
	require.Equal(t, 2, captures)

	monitor.finishCGU("default/upgrade")
	results, _ := monitor.finish(ctx)

	require.Len(t, results, 1)
	require.Equal(t, "unknown", results[0].Status)
	require.Equal(t, 3, captures, "the final checkpoint bypasses the retry limit")
}

// TestGapCaptureDoesNotPileUp keeps one capture pending while an earlier node request is slow.
func TestGapCaptureDoesNotPileUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	clock := &gapTestClock{current: time.Now()}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel, gapCaptureNow: clock.Now}
	started, release := make(chan struct{}), make(chan struct{})

	var (
		captures    int
		releaseOnce sync.Once
	)

	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++
		if captures == 1 {
			close(started)
			<-release
		}

		begin := time.Now().UTC()
		snapshot := gapTestSnapshot(node.Name, node.UID, begin, time.Now().UTC(), "boot-a")

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}
	go monitor.collect(ctx, capture)

	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
	awaitTestSignal(t, ctx, started, "first gap checkpoint")

	clock.Step(2 * time.Minute)
	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted again"})
	monitor.enqueueGapCheckpoint("default/upgrade")

	unblock()
	require.NoError(t, monitor.flush(ctx))
	require.Equal(t, 1, captures, "the in-flight checkpoint must coalesce retry requests")

	monitor.enqueueGapCheckpoint("default/upgrade")
	require.NoError(t, monitor.flush(ctx))
	require.Equal(t, 2, captures)

	monitor.finishCGU("default/upgrade")
	results, _ := monitor.finish(ctx)
	require.Len(t, results, 2)
}

// TestGapCheckpointQueueFullThrottlesRetries avoids retrying a full queue until the next interval.
func TestGapCheckpointQueueFullThrottlesRetries(t *testing.T) {
	clock := &gapTestClock{current: time.Now()}
	monitor := &rebootMonitor{events: make(chan rebootEvent, 1), gapCaptureNow: clock.Now}

	monitor.events <- rebootEvent{transition: policyTransition{CGU: "default/upgrade", Policy: "policy-a"}}

	monitor.enqueueGapCheckpoint("default/upgrade")
	monitor.enqueueGapCheckpoint("default/upgrade")
	clock.Step(59 * time.Second)
	monitor.enqueueGapCheckpoint("default/upgrade")
	require.Len(t, monitor.notices, 1)

	requireTestEvent(t, monitor.events)
	clock.Step(time.Second)
	monitor.enqueueGapCheckpoint("default/upgrade")

	event := requireTestEvent(t, monitor.events)
	require.Equal(t, "gap-checkpoint", event.transition.Status)
	require.True(t, event.captureGap)
}

// TestGapCaptureLimitUsesStartTime handles a checkpoint delayed in the observation queue.
func TestGapCaptureLimitUsesStartTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	clock := &gapTestClock{current: time.Now()}
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel, gapCaptureNow: clock.Now}

	var captures int

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++
		started := time.Now().UTC()
		snapshot := gapTestSnapshot(node.Name, node.UID, started, time.Now().UTC(), "boot-a")

		return map[string]nodeBootResult{node.Name: {snapshot: snapshot}}
	}

	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
	clock.Step(61 * time.Second)

	go monitor.collect(ctx, capture)

	require.NoError(t, monitor.flush(ctx))
	clock.Step(time.Second)
	monitor.enqueueGapCheckpoint("default/upgrade")
	require.NoError(t, monitor.flush(ctx))
	require.Equal(t, 1, captures, "the rate limit starts when the queued capture actually begins")

	clock.Step(59 * time.Second)
	monitor.enqueueGapCheckpoint("default/upgrade")
	require.NoError(t, monitor.flush(ctx))
	require.Equal(t, 2, captures)

	monitor.finishCGU("default/upgrade")
	monitor.finish(ctx)
}

// TestRebootGapCaptureFailureKeepsUnknown checks that failed recovery captures never become a zero count.
func TestRebootGapCaptureFailureKeepsUnknown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}}
	start := time.Now().UTC().Add(-time.Minute)
	initial := gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	monitor := &rebootMonitor{cluster: "spoke", nodes: []corev1.Node{node},
		baselines: map[string]nodeBootSnapshot{node.Name: initial}, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel}

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		return map[string]nodeBootResult{node.Name: {err: errors.New("node unavailable")}}
	}
	go monitor.collect(ctx, capture)

	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
	monitor.finishCGU("default/upgrade")
	monitor.finish(ctx)

	require.Len(t, monitor.gapObservations, 1)
	require.Nil(t, monitor.gapObservations[0].Count)
	require.Equal(t, "unknown", monitor.gapObservations[0].Status)
	require.Equal(t, "boot-a", monitor.gapObservations[0].PreviousBoot)
	require.Contains(t, monitor.gapObservations[0].Error, "node unavailable")
}

// TestRebootGapPerNodeResult keeps successful and failed node captures independent.
func TestRebootGapPerNodeResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b", UID: "uid-b"}},
	}
	start := time.Now().UTC().Add(-time.Minute)
	baselines := make(map[string]nodeBootSnapshot)

	for _, node := range nodes {
		baselines[node.Name] = gapTestSnapshot(node.Name, node.UID, start.Add(-time.Second), start, "boot-a")
	}

	monitor := &rebootMonitor{cluster: "spoke", nodes: nodes, baselines: baselines, events: make(chan rebootEvent, 4),
		done: make(chan struct{}), cancel: cancel}

	capture := func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		started := time.Now().UTC()
		snapshot := gapTestSnapshot(nodes[0].Name, nodes[0].UID, started, time.Now().UTC(), "boot-a", "boot-b")

		return map[string]nodeBootResult{
			nodes[0].Name: {snapshot: snapshot}, nodes[1].Name: {err: errors.New("node-b unavailable")},
		}
	}
	go monitor.collect(ctx, capture)

	monitor.enqueue(policyTransition{CGU: "default/upgrade", Policy: "watch-gap", Status: "gap",
		ObservedAt: time.Now().UTC(), Reason: "watch interrupted"})
	monitor.finishCGU("default/upgrade")
	monitor.finish(ctx)

	require.Len(t, monitor.gapObservations, 2)
	require.Equal(t, 1, *monitor.gapObservations[0].Count)
	require.Nil(t, monitor.gapObservations[1].Count)
	require.Contains(t, monitor.gapObservations[1].Error, "node-b unavailable")
}

// TestUnobservedPolicyDoesNotInventGapBoundary avoids treating a late missing-policy report as a gap start.
func TestUnobservedPolicyDoesNotInventGapBoundary(t *testing.T) {
	reboots := &rebootMonitor{events: make(chan rebootEvent, 4)}
	event := policyTransition{CGU: "default/upgrade", Policy: "missing", Status: "unknown",
		ObservedAt: time.Now().UTC(), Reason: "policy transition was not observed"}
	reboots.enqueue(event)
	reboots.finishCGU(event.CGU)

	require.Empty(t, reboots.gapEvents)
	require.False(t, requireTestEvent(t, reboots.events).captureGap)
	require.Empty(t, reboots.events)
}

// TestPendingRebootGapEvents checks that only committed CGU attempts retain gap metadata.
func TestPendingRebootGapEvents(t *testing.T) {
	reboots := &rebootMonitor{events: make(chan rebootEvent, 4)}
	target := &policyObservationMonitors{reboots: reboots}

	discarded := &pendingPolicyMonitor{target: target}
	discarded.watchGap("default/upgrade", "stale watch")
	discarded.requestGapCheckpoint("default/upgrade")
	discarded.discard()
	require.Empty(t, reboots.gapEvents)
	require.Empty(t, reboots.events)

	committed := &pendingPolicyMonitor{target: target}
	committed.watchGap("default/upgrade", "watch interrupted")
	committed.requestGapCheckpoint("default/upgrade")
	committed.commit()
	require.Len(t, reboots.gapEvents, 1, "predeclared and queued copies must not duplicate gap metadata")
	require.Equal(t, "watch interrupted", reboots.gapEvents[0].Reason)
	require.Len(t, reboots.events, 1, "buffered retries must not enqueue a duplicate capture")
}

// TestRebootGapReportKeepsPolicyUncertainty checks readable and structured gap results alongside an unknown policy.
func TestRebootGapReportKeepsPolicyUncertainty(t *testing.T) {
	count := 4
	report := upgradeWorkflowReport{
		Cluster: "spoke", Observations: []RebootObservation{{Node: "node-a", Policy: "watch-gap", Status: "unknown"}},
		GapObservations: []RebootGapObservation{{Cluster: "spoke", CGUs: []string{"default/upgrade"}, Node: "node-a",
			PreviousBoot: "boot-a", CurrentBoot: "boot-e", Count: &count, Status: "observed", Attribution: "unknown",
			Reasons: []string{"watch interrupted"}}},
	}

	text := report.String()
	require.Contains(t, text, "Journal-observed reboots: 4 (observed)")
	require.Contains(t, text, "Policy attribution: unknown")
	require.Contains(t, text, "UNKNOWN")

	encoded, err := json.Marshal(report)
	require.NoError(t, err)

	var decoded upgradeWorkflowReport
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, report, decoded)
}

// TestRecoveredRebootsPreserveIncompletePolicy checks that successful CGUs pass with unknown policy attribution.
func TestRecoveredRebootsPreserveIncompletePolicy(t *testing.T) {
	const subprocessEnv = "RDSCORE_GAP_FAILURE_SUBPROCESS"

	if directory := os.Getenv(subprocessEnv); directory != "" {
		inittools.GeneralConfig = &config.GeneralConfig{ReportsDirAbsPath: directory}

		ginkgo.Describe("reboot gap failure", func() {
			ginkgo.It("passes while retaining the unknown policy observation", func() {
				count := 4
				report := upgradeWorkflowReport{Cluster: "spoke",
					CGUs: []cguWatchResult{{CGU: "default/upgrade", Status: "succeeded"}},
					Observations: []RebootObservation{{CGU: "default/upgrade", Policy: "watch-gap", Node: "node-a",
						Status: "unknown", Error: "watch interrupted"}},
					GapObservations: []RebootGapObservation{{Node: "node-a", Count: &count, Status: "observed",
						Attribution: "unknown"}},
				}
				reportAndVerifyUpgradeWorkflow(report, nil,
					[]rdscoreupdateconfig.Upgrade{{Namespace: "default", Name: "upgrade"}})
			})
		})
		gomega.RegisterFailHandler(ginkgo.Fail)
		ginkgo.RunSpecs(t, "reboot gap failure")

		return
	}

	directory := t.TempDir()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRecoveredRebootsPreserveIncompletePolicy$")

	cmd.Env = append(os.Environ(), subprocessEnv+"="+directory)

	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))

	paths, err := filepath.Glob(filepath.Join(directory, "rdscore-update-reboots-*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)

	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)

	var report upgradeWorkflowReport
	require.NoError(t, json.Unmarshal(data, &report))
	require.Equal(t, "unknown", report.Observations[0].Status)
	require.Equal(t, 4, *report.GapObservations[0].Count)
}
