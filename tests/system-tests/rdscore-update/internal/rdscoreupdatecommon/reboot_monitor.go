package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

type policyTransition struct {
	CGU        string
	Policy     string
	ObservedAt time.Time
	Status     string
	Reason     string
	Uncertain  bool
}

type rebootEvent struct {
	transition policyTransition
	barrier    chan struct{}
	captureGap bool
}

type rebootMonitor struct {
	cluster          string
	spoke            *clients.Settings
	steps            *workflowStepReporter
	nodes            []corev1.Node
	baselines        map[string]nodeBootSnapshot
	initialBaselines map[string]nodeBootSnapshot
	gaps             map[string]bool
	overlaps         map[string]*rebootOverlap
	events           chan rebootEvent
	done             chan struct{}
	cancel           context.CancelFunc
	activeCapture    context.CancelFunc
	activeCaptureAt  time.Time
	results          []RebootObservation
	mutex            sync.Mutex
	notices          []string
	watchGaps        []time.Time
	transitions      []policyTransition
	dropped          []policyTransition
	gapEvents        []policyTransition
	gapEnds          map[string]time.Time
	gapCaptureQueued map[string]bool
	gapCaptureLast   map[string]time.Time
	gapCaptureNow    func() time.Time
	checkpoints      map[string][]rebootCheckpoint
	gapCaptureErrors map[rebootGapCaptureKey][]string
	gapObservations  []RebootGapObservation
}

// startRebootMonitor records available baselines and preserves unavailable ones as unknown observations.
func startRebootMonitor(
	ctx context.Context, spoke *clients.Settings, cluster string, steps *workflowStepReporter,
	timeout time.Duration) *rebootMonitor {
	klog.Infof("Listing nodes on spoke %q before capturing reboot baselines", cluster)

	nodes, err := listSpokeNodes(ctx, spoke)
	monitorCtx, monitorCancel := context.WithCancel(ctx)
	monitor := &rebootMonitor{
		cluster: cluster, spoke: spoke, steps: steps, nodes: nodes, baselines: make(map[string]nodeBootSnapshot),
		gaps:   make(map[string]bool),
		events: make(chan rebootEvent, 4096), done: make(chan struct{}), cancel: monitorCancel,
	}

	if err != nil {
		monitor.recordBaselineFailure("", fmt.Errorf("listing spoke nodes: %w", err))
	} else {
		klog.Infof("Capturing reboot baseline for %d nodes on spoke %q", len(nodes), cluster)

		baselineCtx, cancel := context.WithTimeout(ctx, min(timeout, baselineCaptureTimeout))
		initial := captureNodeBootsWithTimeout(baselineCtx, spoke, nodes, timeout)

		cancel()

		for _, node := range nodes {
			result, found := initial[node.Name]
			if !found {
				result.err = fmt.Errorf("no reboot baseline result")
			}

			if result.err != nil {
				monitor.recordBaselineFailure(node.Name, result.err)

				continue
			}

			monitor.baselines[node.Name] = result.snapshot
			klog.Infof("Recorded reboot baseline for node %q on spoke %q", node.Name, cluster)
		}
	}

	monitor.initialBaselines = maps.Clone(monitor.baselines)
	go monitor.collect(monitorCtx, func(
		ctx context.Context, spoke *clients.Settings, nodes []corev1.Node) map[string]nodeBootResult {
		return captureNodeBootsWithTimeout(ctx, spoke, nodes, timeout)
	})

	klog.Infof("Started reboot monitor for spoke %q", cluster)

	return monitor
}

// recordBaselineFailure preserves a missing initial observation without stopping the upgrade.
func (monitor *rebootMonitor) recordBaselineFailure(node string, err error) {
	message := fmt.Sprintf("Reboot baseline for node %q is unavailable: %v", node, err)

	monitor.results = append(monitor.results, RebootObservation{
		Cluster: monitor.cluster, CGU: "workflow", Policy: "baseline", Node: node,
		Status: "unknown", Confidence: "unknown", Error: message,
	})
	if node != "" {
		monitor.markGap(node)
	}

	monitor.notice(message)
}

// enqueue submits a policy transition and preserves dropped events as unknown if the queue is full.
func (monitor *rebootMonitor) enqueue(event policyTransition) {
	monitor.mutex.Lock()
	if event.Status == "observed" {
		monitor.transitions = append(monitor.transitions, event)
		if monitor.activeCapture != nil && event.ObservedAt.After(monitor.activeCaptureAt) {
			monitor.activeCapture()
		}
	}

	if event.Status == "gap" {
		monitor.watchGaps = append(monitor.watchGaps, event.ObservedAt)
		monitor.recordGapEventLocked(event)
	}

	var captureTime time.Time

	captureGap := false

	if event.Status == "gap" {
		captureTime = monitor.gapCaptureTime()
		captureGap = monitor.canQueueGapCaptureLocked(event.CGU, captureTime)
	}

	select {
	case monitor.events <- rebootEvent{transition: event, captureGap: captureGap}:
		if captureGap {
			monitor.markGapCaptureQueuedLocked(event.CGU, captureTime)
		}

		monitor.mutex.Unlock()
		klog.Infof("Queued reboot observation for CGU %q policy %q (%s)", event.CGU, event.Policy, event.Status)
	default:
		if captureGap {
			monitor.markGapCaptureAttemptLocked(event.CGU, captureTime)
		}

		if event.Status != "gap" {
			monitor.watchGaps = append(monitor.watchGaps, event.ObservedAt)
		}

		monitor.recordGapEventLocked(policyTransition{
			CGU: event.CGU, Policy: "watch-gap", Status: "gap", ObservedAt: event.ObservedAt,
			Reason: "reboot observation queue was full",
		})

		event.Status = "unknown"
		if event.Reason == "" {
			event.Reason = "reboot observation queue was full"
		} else {
			event.Reason += "; reboot observation queue was full"
		}

		monitor.dropped = append(monitor.dropped, event)
		monitor.mutex.Unlock()
		monitor.notice(fmt.Sprintf("reboot observation queue is full for CGU %s policy %s", event.CGU, event.Policy))
	}
}

// flush waits for all previously queued reboot observations to finish or for ctx to expire.
func (monitor *rebootMonitor) flush(ctx context.Context) error {
	klog.Infof("Waiting for queued reboot observations for spoke %q", monitor.cluster)

	barrier := make(chan struct{})
	select {
	case monitor.events <- rebootEvent{barrier: barrier}:
	case <-monitor.done:
		return fmt.Errorf("reboot monitor stopped before the observation barrier was queued")
	case <-ctx.Done():
		return fmt.Errorf("queueing reboot observation barrier: %w", ctx.Err())
	}

	select {
	case <-barrier:
		klog.Infof("Completed queued reboot observations for spoke %q", monitor.cluster)

		return nil
	case <-monitor.done:
		return fmt.Errorf("reboot monitor stopped before the observation barrier completed")
	case <-ctx.Done():
		return fmt.Errorf("waiting for reboot observations: %w", ctx.Err())
	}
}

// notice logs message as a warning and records it for the workflow report.
func (monitor *rebootMonitor) notice(message string) {
	klog.Warning(message)
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.notices = append(monitor.notices, message)
}

// collect processes queued transitions and barriers until the event channel closes.
// It records skipped, unknown, or gap transitions and signals completion when it exits.
func (monitor *rebootMonitor) collect(
	ctx context.Context, capture func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult) {
	defer close(monitor.done)

	for event := range monitor.events {
		if event.barrier != nil {
			close(event.barrier)

			continue
		}

		transition := event.transition
		if transition.Status == "gap-recovery" {
			captureCtx, cancel := monitor.captureContext(ctx, transition.ObservedAt)
			monitor.captureGapCheckpoint(captureCtx, capture, transition)
			monitor.endCapture(cancel)

			continue
		}

		if transition.Status == "gap-checkpoint" {
			captureCtx, cancel := monitor.captureContext(ctx, transition.ObservedAt)
			monitor.collectGapCheckpoint(captureCtx, capture, transition)
			monitor.endCapture(cancel)

			continue
		}

		klog.Infof("Collecting reboot observation for CGU %q policy %q (%s)",
			transition.CGU, transition.Policy, transition.Status)

		if transition.Status == "skipped" || transition.Status == "unknown" || transition.Status == "gap" {
			monitor.recordUnobserved(transition)

			if event.captureGap {
				captureCtx, cancel := monitor.captureContext(ctx, transition.ObservedAt)
				monitor.collectGapCheckpoint(captureCtx, capture, transition)
				monitor.endCapture(cancel)
			}

			continue
		}

		if transition.CGU == "workflow" && transition.Policy == "post-upgrade" {
			monitor.steps.reportf("Gathering final reboot counts for spoke %q", monitor.cluster)
		} else {
			monitor.steps.reportf("Gathering reboot counts for policy %q in CGU %s on spoke %q",
				transition.Policy, transition.CGU, monitor.cluster)
		}

		captureCtx, cancel := monitor.captureContext(ctx, transition.ObservedAt)
		monitor.recordSnapshots(transition, capture(captureCtx, monitor.spoke, monitor.nodes))
		monitor.endCapture(cancel)
	}
}

// captureContext preempts a slow capture when a later policy boundary is already known or arrives.
func (monitor *rebootMonitor) captureContext(
	ctx context.Context, observedAt time.Time) (context.Context, context.CancelFunc) {
	captureCtx, cancel := context.WithCancel(ctx)

	monitor.mutex.Lock()

	monitor.activeCapture, monitor.activeCaptureAt = cancel, observedAt
	for _, transition := range monitor.transitions {
		if transition.ObservedAt.After(observedAt) {
			cancel()

			break
		}
	}
	monitor.mutex.Unlock()

	return captureCtx, cancel
}

// endCapture clears the active capture after its worker has returned.
func (monitor *rebootMonitor) endCapture(cancel context.CancelFunc) {
	monitor.mutex.Lock()
	monitor.activeCapture = nil
	monitor.mutex.Unlock()
	cancel()
}

// recordUnobserved records a skipped or unknown policy transition and marks affected baselines as incomplete.
func (monitor *rebootMonitor) recordUnobserved(event policyTransition) {
	if event.Status == "gap" {
		event.Status = "unknown"
	}

	klog.Infof("Recording %s reboot observations for %d nodes for CGU %q policy %q: %s",
		event.Status, len(monitor.nodes), event.CGU, event.Policy, event.Reason)

	for _, node := range monitor.nodes {
		monitor.results = append(monitor.results, RebootObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: event.Status, Confidence: "unknown", ObservationRecorded: &event.ObservedAt, Error: event.Reason,
		})

		if event.Status == "unknown" {
			delete(monitor.overlaps, node.Name)
			monitor.markGap(node.Name)
		}
	}

	if event.Status == "unknown" {
		monitor.notice(fmt.Sprintf("Policy %s on CGU %s was not observed: %s", event.Policy, event.CGU, event.Reason))
	}
}

// recordSnapshots compares per-node snapshots with monitor baselines for event and records the observations.
// It updates baselines for successful captures and marks failed captures as unknown.
func (monitor *rebootMonitor) recordSnapshots(event policyTransition, snapshots map[string]nodeBootResult) {
	klog.V(90).Infof("Comparing %d node snapshots for CGU %q policy %q",
		len(snapshots), event.CGU, event.Policy)

	for _, node := range monitor.nodes {
		before := monitor.baselines[node.Name]

		result, found := snapshots[node.Name]
		if !found {
			result.err = fmt.Errorf("no reboot capture result for node %q", node.Name)
		}

		observation := RebootObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: "ok", Confidence: "approximate", From: before.CapturedAt, PolicyObserved: event.ObservedAt,
		}

		if result.err == nil {
			monitor.recordBootCheckpoint(node.Name, result.snapshot)
			monitor.recordRebootsSinceBaseline(&observation, result.snapshot)
		}

		switch {
		case result.err != nil:
			observation.Status = "unknown"
			observation.Confidence = "unknown"
			observation.Error = result.err.Error()
			monitor.notice(fmt.Sprintf("Reboot count for node %s, CGU %s, policy %s is unknown: %v",
				node.Name, event.CGU, event.Policy, result.err))
			delete(monitor.overlaps, node.Name)
			monitor.markGap(node.Name)
		case event.Uncertain:
			monitor.markIncompleteSnapshot(&observation, result.snapshot, event.Reason)
			monitor.baselines[node.Name] = result.snapshot
			delete(monitor.overlaps, node.Name)
			monitor.markGap(node.Name)
		default:
			monitor.processRebootSnapshot(&observation, event, before, result.snapshot)
		}

		monitor.results = append(monitor.results, observation)
	}
}

// recordRebootsSinceBaseline counts observed reboots from the initial node baseline to snapshot.
// It records an unavailable count when the original node or its baseline boot history is no longer available.
func (monitor *rebootMonitor) recordRebootsSinceBaseline(observation *RebootObservation, snapshot nodeBootSnapshot) {
	baseline, found := monitor.initialBaselines[observation.Node]
	if !found {
		observation.RebootsSinceBaselineError = "initial reboot baseline is unavailable"
		klog.Warningf("Cannot determine reboots since baseline for node %q: %s",
			observation.Node, observation.RebootsSinceBaselineError)

		return
	}

	count, err := countNodeReboots(baseline, snapshot)
	if err != nil {
		observation.RebootsSinceBaselineError = err.Error()
		klog.Warningf("Cannot determine reboots since baseline for node %q, CGU %q, policy %q: %v",
			observation.Node, observation.CGU, observation.Policy, err)

		return
	}

	observation.RebootsSinceBaseline = &count
	klog.Infof("Node %q has %d observed reboots since baseline at %s (CGU %q, policy %q)",
		observation.Node, count, snapshot.CapturedAt.UTC().Format(time.RFC3339Nano), observation.CGU, observation.Policy)
}

// markGap records that nodeName needs a new baseline before policy-specific counts can resume.
func (monitor *rebootMonitor) markGap(nodeName string) {
	if monitor.gaps == nil {
		monitor.gaps = make(map[string]bool)
	}

	monitor.gaps[nodeName] = true
}

// markIncompleteSnapshot records why observation cannot be attributed to one policy.
func (monitor *rebootMonitor) markIncompleteSnapshot(
	observation *RebootObservation, snapshot nodeBootSnapshot, reason string) {
	observation.To = snapshot.CapturedAt
	observation.Status = "unknown"
	observation.Confidence = "unknown"
	observation.Error = reason
	monitor.notice(fmt.Sprintf("Reboot observation for node %s, CGU %s, policy %s is unknown: %s",
		observation.Node, observation.CGU, observation.Policy, reason))
}

// latestTransition returns the latest observed boundary after event and no later than capturedAt.
func (monitor *rebootMonitor) latestTransition(event policyTransition, capturedAt time.Time) time.Time {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	var latest time.Time
	for _, next := range monitor.transitions {
		if next.Status == "observed" && next.ObservedAt.After(event.ObservedAt) &&
			!next.ObservedAt.After(capturedAt) && next.ObservedAt.After(latest) {
			latest = next.ObservedAt
		}
	}

	return latest
}

// crossesWatchGap reports whether a watch or queue gap occurred between two node snapshots.
func (monitor *rebootMonitor) crossesWatchGap(from, to time.Time) bool {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	for _, gap := range monitor.watchGaps {
		if !gap.Before(from) && !gap.After(to) {
			return true
		}
	}

	return false
}

// applySnapshot populates observation with the reboot count between before and after snapshots.
// It marks missing history as unknown and more than one observed reboot as a warning.
func (monitor *rebootMonitor) applySnapshot(
	observation *RebootObservation, before, after nodeBootSnapshot) {
	observation.To = after.CapturedAt

	count, err := countNodeReboots(before, after)
	if err != nil {
		observation.Status = "unknown"
		observation.Confidence = "unknown"
		observation.Error = err.Error()
		monitor.notice(fmt.Sprintf("Reboot count for node %s, CGU %s, policy %s is unknown: %v",
			observation.Node, observation.CGU, observation.Policy, err))

		return
	}

	observation.Count = &count
	if count > 0 {
		observation.BootIDs = append([]string(nil), after.BootIDs[len(after.BootIDs)-count:]...)
	}

	if count > 1 {
		observation.Status = "warning"
		klog.Warningf("MULTIPLE REBOOTS: node %q observed %d reboots around policy %q of CGU %q; attribution is approximate",
			observation.Node, count, observation.Policy, observation.CGU)

		return
	}

	klog.Infof("Node %q observed %d reboots around policy %q of CGU %q (approximate attribution)",
		observation.Node, count, observation.Policy, observation.CGU)
}

// finish closes the observation queue after its producers stop and waits for the worker, bounded by ctx.
// It returns the collected observations and notices, including a notice if the wait times out.
func (monitor *rebootMonitor) finish(ctx context.Context) ([]RebootObservation, []string) {
	klog.Infof("Finishing reboot monitoring for spoke %q", monitor.cluster)

	close(monitor.events)
	defer monitor.cancel()

	select {
	case <-monitor.done:
	case <-ctx.Done():
		monitor.notice(fmt.Sprintf("Timed out waiting for reboot observations: %v", ctx.Err()))
		monitor.cancel()
		<-monitor.done
	}

	monitor.mutex.Lock()
	dropped := append([]policyTransition(nil), monitor.dropped...)
	monitor.mutex.Unlock()

	for _, event := range dropped {
		monitor.recordUnobserved(event)
	}

	monitor.gapObservations = monitor.summarizeRebootGaps()

	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	klog.Infof("Finished reboot monitoring for spoke %q: %d observations, %d notices",
		monitor.cluster, len(monitor.results), len(monitor.notices))

	return monitor.results, append([]string(nil), monitor.notices...)
}
