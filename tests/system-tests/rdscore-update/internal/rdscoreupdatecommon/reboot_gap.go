package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
)

const gapCaptureInterval = time.Minute

// RebootGapObservation describes journal-observed reboots between checkpoints spanning one or more gaps.
// The count is independent of policy attribution and is unavailable when checkpoint continuity is lost.
type RebootGapObservation struct {
	Cluster       string    `json:"cluster"`
	CGUs          []string  `json:"cgus"`
	Node          string    `json:"node"`
	NodeUID       types.UID `json:"node_uid,omitempty"`
	GapDetectedAt time.Time `json:"gap_detected_at,omitzero"`
	CGUFinishedAt time.Time `json:"cgu_monitoring_finished_at,omitzero"`
	From          time.Time `json:"snapshot_from,omitzero"`
	To            time.Time `json:"snapshot_to,omitzero"`
	PreviousBoot  string    `json:"previous_boot_id,omitempty"`
	CurrentBoot   string    `json:"current_boot_id,omitempty"`
	Count         *int      `json:"journal_observed_reboots,omitempty"`
	BootIDs       []string  `json:"observed_boot_ids,omitempty"`
	Status        string    `json:"status"`
	Attribution   string    `json:"policy_attribution"`
	Reasons       []string  `json:"gap_reasons,omitempty"`
	Error         string    `json:"error,omitempty"`
}

type rebootGapCaptureKey struct {
	CGU  string
	Node string
}

// rebootCheckpoint records a verified boot ID and the journal count since the preceding checkpoint.
type rebootCheckpoint struct {
	UID       types.UID
	BootID    string
	StartedAt time.Time
	Captured  time.Time
	Delta     *int
	BootIDs   []string
	Error     string
}

// recordGapEventLocked records a detected gap once, including gaps whose queue event was dropped.
// The caller must hold monitor.mutex.
func (monitor *rebootMonitor) recordGapEventLocked(event policyTransition) {
	for _, previous := range monitor.gapEvents {
		if previous.CGU == event.CGU && previous.ObservedAt.Equal(event.ObservedAt) && previous.Reason == event.Reason {
			return
		}
	}

	monitor.gapEvents = append(monitor.gapEvents, event)
}

// gapCaptureTime supplies the clock used to limit extra gap captures.
func (monitor *rebootMonitor) gapCaptureTime() time.Time {
	if monitor.gapCaptureNow != nil {
		return monitor.gapCaptureNow()
	}

	return time.Now()
}

// canQueueGapCaptureLocked permits one pending capture and at most one attempt per interval.
// The caller must hold monitor.mutex.
func (monitor *rebootMonitor) canQueueGapCaptureLocked(cgu string, now time.Time) bool {
	if monitor.gapCaptureQueued[cgu] {
		return false
	}

	last, found := monitor.gapCaptureLast[cgu]

	return !found || now.Sub(last) >= gapCaptureInterval
}

// markGapCaptureAttemptLocked records a capture start or an unsuccessful queue attempt.
// The caller must hold monitor.mutex.
func (monitor *rebootMonitor) markGapCaptureAttemptLocked(cgu string, now time.Time) {
	if monitor.gapCaptureLast == nil {
		monitor.gapCaptureLast = make(map[string]time.Time)
	}

	monitor.gapCaptureLast[cgu] = now
}

// markGapCaptureQueuedLocked marks a pending capture and records its queue time.
// The caller must hold monitor.mutex.
func (monitor *rebootMonitor) markGapCaptureQueuedLocked(cgu string, now time.Time) {
	if monitor.gapCaptureQueued == nil {
		monitor.gapCaptureQueued = make(map[string]bool)
	}

	monitor.gapCaptureQueued[cgu] = true
	monitor.markGapCaptureAttemptLocked(cgu, now)
}

// enqueueGapCheckpoint requests an extra capture during a prolonged watch interruption without adding a gap event.
func (monitor *rebootMonitor) enqueueGapCheckpoint(cgu string) {
	monitor.mutex.Lock()

	now := monitor.gapCaptureTime()
	if !monitor.canQueueGapCaptureLocked(cgu, now) {
		monitor.mutex.Unlock()

		return
	}

	event := policyTransition{CGU: cgu, Policy: "watch-gap", Status: "gap-checkpoint", ObservedAt: now.UTC()}

	select {
	case monitor.events <- rebootEvent{transition: event, captureGap: true}:
		monitor.markGapCaptureQueuedLocked(cgu, now)
		monitor.mutex.Unlock()
	default:
		monitor.markGapCaptureAttemptLocked(cgu, now)
		monitor.mutex.Unlock()
		monitor.notice(fmt.Sprintf("Could not queue reboot gap checkpoint for CGU %s: observation queue is full", cgu))
	}
}

// collectGapCheckpoint advances the rate limit when capture starts and clears the pending flag when it finishes.
func (monitor *rebootMonitor) collectGapCheckpoint(
	ctx context.Context, capture func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult,
	event policyTransition) {
	monitor.mutex.Lock()
	monitor.markGapCaptureAttemptLocked(event.CGU, monitor.gapCaptureTime())
	monitor.mutex.Unlock()

	monitor.captureGapCheckpoint(ctx, capture, event)

	monitor.mutex.Lock()
	delete(monitor.gapCaptureQueued, event.CGU)
	monitor.mutex.Unlock()
}

// finishCGU records the end of monitoring and queues one recovery capture if that CGU encountered a gap.
// Queueing never blocks the CGU workflow; the final capture can still recover a dropped request.
func (monitor *rebootMonitor) finishCGU(cgu string) {
	monitor.mutex.Lock()

	hasGap := false

	for _, event := range monitor.gapEvents {
		if event.CGU == cgu {
			hasGap = true

			break
		}
	}

	if !hasGap {
		monitor.mutex.Unlock()

		return
	}

	finishedAt := time.Now().UTC()

	if monitor.gapEnds == nil {
		monitor.gapEnds = make(map[string]time.Time)
	}

	monitor.gapEnds[cgu] = finishedAt
	event := policyTransition{CGU: cgu, Policy: "watch-gap", Status: "gap-recovery", ObservedAt: finishedAt}

	select {
	case monitor.events <- rebootEvent{transition: event}:
		monitor.mutex.Unlock()
	default:
		monitor.mutex.Unlock()
		monitor.notice(fmt.Sprintf("Could not queue reboot gap recovery for CGU %s: observation queue is full", cgu))
	}
}

// captureGapCheckpoint records node boot checkpoints without changing policy-specific baselines.
func (monitor *rebootMonitor) captureGapCheckpoint(
	ctx context.Context, capture func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult,
	event policyTransition) {
	monitor.steps.reportf("Gathering reboot checkpoints for observation gap in CGU %s on spoke %q",
		event.CGU, monitor.cluster)

	snapshots := capture(ctx, monitor.spoke, monitor.nodes)
	for _, node := range monitor.nodes {
		result, found := snapshots[node.Name]
		if !found {
			result.err = fmt.Errorf("no reboot capture result for node %q", node.Name)
		}

		if result.err != nil {
			if monitor.gapCaptureErrors == nil {
				monitor.gapCaptureErrors = make(map[rebootGapCaptureKey][]string)
			}

			key := rebootGapCaptureKey{CGU: event.CGU, Node: node.Name}
			monitor.gapCaptureErrors[key] = append(monitor.gapCaptureErrors[key], result.err.Error())
			klog.Warningf("Cannot capture reboot checkpoint for node %q, CGU %s: %v", node.Name, event.CGU, result.err)

			continue
		}

		monitor.recordBootCheckpoint(node.Name, result.snapshot)

		history := monitor.checkpoints[node.Name]
		if len(history) > 0 && history[len(history)-1].Delta != nil {
			checkpoint := history[len(history)-1]
			klog.Infof("Node %q observed %d journal reboots since its previous checkpoint while checking CGU %s",
				node.Name, *checkpoint.Delta, event.CGU)
		}
	}
}

// recordBootCheckpoint preserves the prior boot ID and its journal-observed delta before advancing the checkpoint.
func (monitor *rebootMonitor) recordBootCheckpoint(node string, snapshot nodeBootSnapshot) {
	if monitor.checkpoints == nil {
		monitor.checkpoints = make(map[string][]rebootCheckpoint)
	}

	history := monitor.checkpoints[node]
	if len(history) == 0 {
		initial, found := monitor.initialBaselines[node]
		if !found {
			initial, found = monitor.baselines[node]
		}

		if found && initial.BootID != "" && initial.UID != "" && !initial.CapturedAt.IsZero() {
			history = append(history, checkpointFromSnapshot(initial))
		}
	}

	if snapshot.BootID == "" || snapshot.UID == "" || snapshot.CapturedAt.IsZero() {
		monitor.checkpoints[node] = history

		return
	}

	checkpoint := checkpointFromSnapshot(snapshot)

	if len(history) > 0 {
		previous := history[len(history)-1]
		if previous.BootID == checkpoint.BootID && previous.UID == checkpoint.UID &&
			previous.Captured.Equal(checkpoint.Captured) {
			monitor.checkpoints[node] = history

			return
		}

		setCheckpointDelta(&checkpoint, node, previous, snapshot)
	}

	monitor.checkpoints[node] = append(history, checkpoint)
}

// checkpointFromSnapshot keeps the node identity and capture bounds without retaining the complete journal.
func checkpointFromSnapshot(snapshot nodeBootSnapshot) rebootCheckpoint {
	return rebootCheckpoint{
		UID: snapshot.UID, BootID: snapshot.BootID, StartedAt: snapshot.CaptureStartedAt, Captured: snapshot.CapturedAt,
	}
}

// setCheckpointDelta records the journal-observed boots since previous, or why the interval is unknown.
func setCheckpointDelta(
	checkpoint *rebootCheckpoint, node string, previous rebootCheckpoint, snapshot nodeBootSnapshot) {
	if !checkpoint.StartedAt.IsZero() && checkpoint.StartedAt.Before(previous.Captured) {
		checkpoint.Error = "node captures overlap or have inconsistent timestamps"

		return
	}

	before := nodeBootSnapshot{Node: node, UID: previous.UID, BootID: previous.BootID}

	count, err := countNodeReboots(before, snapshot)
	if err != nil {
		checkpoint.Error = err.Error()

		return
	}

	checkpoint.Delta = &count
	if count > 0 {
		checkpoint.BootIDs = append([]string(nil), snapshot.BootIDs[len(snapshot.BootIDs)-count:]...)
	}
}
