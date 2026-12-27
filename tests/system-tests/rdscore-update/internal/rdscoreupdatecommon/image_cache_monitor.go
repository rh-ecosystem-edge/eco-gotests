package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

type imageCacheEvent struct {
	transition policyTransition
	barrier    chan struct{}
}

type imageCacheMonitor struct {
	cluster       string
	spoke         *clients.Settings
	steps         *workflowStepReporter
	nodes         []corev1.Node
	baselines     map[string]nodeImageSnapshot
	gaps          map[string]bool
	saveSnapshots bool
	snapshotDir   string
	events        chan imageCacheEvent
	done          chan struct{}
	cancel        context.CancelFunc
	results       []ImageCacheObservation
	mutex         sync.Mutex
	notices       []string
	incomplete    bool
	abandoned     bool
	dropped       []policyTransition
	transitions   []policyTransition
	watchGaps     []time.Time
	imageGaps     *imageGapMonitor
	captureImages func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeImageResult
}

// startImageCacheMonitor captures initial spoke-node image inventories and starts an independent observation worker.
// It returns a monitor even when baseline collection fails so the configured error policy can be applied.
func startImageCacheMonitor(
	ctx context.Context, spoke *clients.Settings, cluster string, nodes []corev1.Node,
	saveSnapshots bool, steps *workflowStepReporter) *imageCacheMonitor {
	monitorCtx, cancel := context.WithCancel(ctx)
	monitor := &imageCacheMonitor{
		cluster: cluster, spoke: spoke, steps: steps, nodes: nodes, baselines: make(map[string]nodeImageSnapshot),
		gaps: make(map[string]bool), saveSnapshots: saveSnapshots, events: make(chan imageCacheEvent, 4096),
		done: make(chan struct{}), cancel: cancel, captureImages: captureNodeImages,
	}
	monitor.imageGaps = newImageGapMonitor(monitor)

	if saveSnapshots {
		monitor.prepareSnapshotDirectory()
	}

	klog.Infof("Capturing image inventory baseline for %d nodes on spoke %q", len(nodes), cluster)

	baseline := policyTransition{CGU: "workflow", Policy: "baseline", ObservedAt: time.Now().UTC(), Status: "baseline"}
	monitor.recordBaselines(baseline, monitor.captureImages(ctx, spoke, nodes))

	go monitor.collect(monitorCtx)
	go monitor.imageGaps.run(monitorCtx)

	return monitor
}

// prepareSnapshotDirectory creates a unique directory under the configured report directory.
// It records an incomplete-observation warning if snapshot persistence cannot be initialized.
func (monitor *imageCacheMonitor) prepareSnapshotDirectory() {
	if inittools.GeneralConfig == nil || inittools.GeneralConfig.ReportsDirAbsPath == "" {
		monitor.notice("Cannot save image snapshots: report directory is not configured")

		return
	}

	path, err := os.MkdirTemp(inittools.GeneralConfig.ReportsDirAbsPath, "rdscore-update-images-*")
	if err != nil {
		monitor.notice(fmt.Sprintf("Cannot create image snapshot directory: %v", err))

		return
	}

	monitor.snapshotDir = path
	klog.Infof("Saving image inventory snapshots in %s", path)
}

// notice records and logs an incomplete image observation for the workflow report.
func (monitor *imageCacheMonitor) notice(message string) {
	klog.Warning(message)
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.incomplete = true
	monitor.notices = append(monitor.notices, message)
}

// warning records a notice that does not indicate missing image evidence.
func (monitor *imageCacheMonitor) warning(message string) {
	klog.Warning(message)
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.notices = append(monitor.notices, message)
}

// isIncomplete reports whether collection or snapshot persistence has produced an incomplete observation.
func (monitor *imageCacheMonitor) isIncomplete() bool {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	return monitor.incomplete
}

// isAbandoned reports whether the image worker stopped making comparisons after a queue or drain failure.
func (monitor *imageCacheMonitor) isAbandoned() bool {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	return monitor.abandoned
}

// abandon cancels outstanding image reads and marks future observations unknown after a queue or drain failure.
func (monitor *imageCacheMonitor) abandon(reason string) {
	monitor.mutex.Lock()
	if monitor.abandoned {
		monitor.mutex.Unlock()

		return
	}

	monitor.abandoned = true
	monitor.mutex.Unlock()

	monitor.notice(reason)
	monitor.cancel()
}

// enqueue submits a policy transition without blocking the CGU watcher.
// It preserves dropped transitions as unknown and stops comparisons if the queue is full.
func (monitor *imageCacheMonitor) enqueue(event policyTransition) {
	monitor.mutex.Lock()

	switch event.Status {
	case "observed":
		monitor.transitions = append(monitor.transitions, event)
	case "gap":
		monitor.watchGaps = append(monitor.watchGaps, event.ObservedAt)
		if monitor.imageGaps != nil {
			monitor.imageGaps.recordGap(event)
		}
	}

	if monitor.abandoned {
		monitor.dropped = append(monitor.dropped, event)
		monitor.mutex.Unlock()

		return
	}

	if event.Status == "observed" && monitor.imageGaps != nil {
		monitor.imageGaps.policyQueued()
	}

	select {
	case monitor.events <- imageCacheEvent{transition: event}:
		monitor.mutex.Unlock()
		klog.Infof("Queued image observation for CGU %q policy %q (%s)", event.CGU, event.Policy, event.Status)

		if event.Status == "gap" && monitor.imageGaps != nil {
			monitor.imageGaps.requestCheckpoint(event.CGU, false)
		}
	default:
		if event.Status == "observed" && monitor.imageGaps != nil {
			monitor.imageGaps.policyFinished()
		}

		if event.Status != "gap" && monitor.imageGaps != nil {
			monitor.imageGaps.recordGap(policyTransition{
				CGU: event.CGU, Status: "gap", ObservedAt: event.ObservedAt,
				Reason: "image observation queue was full",
			})
		}

		monitor.dropped = append(monitor.dropped, event)
		monitor.abandoned = true
		monitor.mutex.Unlock()
		monitor.notice("Image observation queue is full; remaining image observations are unknown")
		monitor.cancel()
	}
}

// crossesTransition reports whether another observed boundary occurred before capturedAt.
// It identifies snapshots that cannot be attributed to only event's policy.
func (monitor *imageCacheMonitor) crossesTransition(event policyTransition, capturedAt time.Time) bool {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	for _, next := range monitor.transitions {
		if next.Status == "observed" && next.ObservedAt.After(event.ObservedAt) && !next.ObservedAt.After(capturedAt) {
			return true
		}
	}

	return false
}

// crossesWatchGap reports whether a watch gap occurred between two image snapshots.
func (monitor *imageCacheMonitor) crossesWatchGap(from, to time.Time) bool {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	for _, gap := range monitor.watchGaps {
		if !gap.Before(from) && !gap.After(to) {
			return true
		}
	}

	return false
}

// flush waits until all previously queued image observations have been processed or ctx expires.
// It stops future comparisons on timeout so later CGUs cannot be attributed to an earlier policy.
func (monitor *imageCacheMonitor) flush(ctx context.Context) error {
	if monitor.isAbandoned() {
		return fmt.Errorf("image observations were stopped after an earlier error")
	}

	barrier := make(chan struct{})
	select {
	case monitor.events <- imageCacheEvent{barrier: barrier}:
	case <-ctx.Done():
		monitor.abandon(fmt.Sprintf("Timed out queuing image observation barrier: %v", ctx.Err()))

		return ctx.Err()
	}

	select {
	case <-barrier:
		return nil
	case <-ctx.Done():
		monitor.abandon(fmt.Sprintf("Timed out waiting for image observations: %v", ctx.Err()))

		return ctx.Err()
	}
}

// collect consumes policy transitions in order and captures node images without blocking the CGU watcher.
// It marks missed transitions as unknown and closes the completion channel after the queue closes.
func (monitor *imageCacheMonitor) collect(ctx context.Context) {
	defer close(monitor.done)

	for event := range monitor.events {
		if event.barrier != nil {
			close(event.barrier)

			continue
		}

		transition := event.transition

		capturePolicy := transition.Status == "observed"
		if monitor.isAbandoned() {
			transition.Status = "unknown"
			transition.Reason = "image monitoring stopped before this observation"
		}

		if transition.Status == "skipped" || transition.Status == "unknown" || transition.Status == "gap" {
			monitor.recordUnobserved(transition)

			if capturePolicy && monitor.imageGaps != nil {
				monitor.imageGaps.policyFinished()
			}

			continue
		}

		if transition.CGU == "workflow" && transition.Policy == "post-upgrade" {
			monitor.steps.reportf("Gathering final pinned-image counts for spoke %q", monitor.cluster)
		} else {
			monitor.steps.reportf("Gathering pinned-image counts for policy %q in CGU %s on spoke %q",
				transition.Policy, transition.CGU, monitor.cluster)
		}

		klog.Infof("Collecting image observations for CGU %q policy %q", transition.CGU, transition.Policy)

		if monitor.imageGaps == nil {
			monitor.recordSnapshots(transition, captureNodeImages(ctx, monitor.spoke, monitor.nodes))
		} else {
			snapshots, samples := monitor.imageGaps.captureBatch(ctx, transition.CGU, "policy", transition.ObservedAt)
			monitor.recordSnapshotsWithSamples(transition, snapshots, samples)

			if capturePolicy {
				monitor.imageGaps.policyFinished()
			}
		}
	}
}

// recordUnobserved records an unknown or skipped policy for every node and tracks gaps between image snapshots.
func (monitor *imageCacheMonitor) recordUnobserved(event policyTransition) {
	status := event.Status
	if status == "gap" {
		status = "unknown"
	}

	for _, node := range monitor.nodes {
		monitor.results = append(monitor.results, ImageCacheObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: status, Confidence: "unknown", ObservationRecorded: &event.ObservedAt, Error: event.Reason,
		})

		if status == "unknown" {
			monitor.gaps[node.Name] = true
		}
	}

	if status == "unknown" {
		monitor.notice(fmt.Sprintf("Image observation for CGU %s policy %s is unknown: %s",
			event.CGU, event.Policy, event.Reason))
	}
}

// recordBaselines records initial snapshots and marks unavailable or unsupported node inventories as unknown.
func (monitor *imageCacheMonitor) recordBaselines(event policyTransition, snapshots map[string]nodeImageResult) {
	var samples map[string]*imageGapSample
	if monitor.imageGaps != nil {
		samples = monitor.imageGaps.recordBatch(event.CGU, "baseline", event.ObservedAt, snapshots)
	}

	for _, node := range monitor.nodes {
		result, found := snapshots[node.Name]
		if !found {
			result.err = fmt.Errorf("no image capture result for node %q", node.Name)
		}

		observation := ImageCacheObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: "baseline", Confidence: "approximate", PolicyObserved: event.ObservedAt,
		}

		if result.err != nil {
			monitor.markUnknown(&observation, result.err)
			monitor.gaps[node.Name] = true
		} else {
			monitor.baselines[node.Name] = result.snapshot
			observation.To = &result.snapshot.CapturedAt
			total := len(result.snapshot.Images)
			observation.TotalAfter = &total

			pinned, known := countPinnedImages(result.snapshot.Images)
			if known {
				observation.PinnedAfter = &pinned
			} else {
				monitor.markUnknown(&observation, fmt.Errorf("CRI did not report every image's pin state"))
			}

			monitor.saveObservationSnapshot(&observation, result.snapshot)

			if monitor.imageGaps != nil {
				monitor.imageGaps.recordArtifact(samples[node.Name], observation.SnapshotFile, observation.Error)
			}
		}

		monitor.results = append(monitor.results, observation)
	}
}

// recordSnapshots compares new per-node inventories with baselines and records policy observations.
// A missing baseline or earlier gap is reported as unknown while a successful capture establishes a new baseline.
func (monitor *imageCacheMonitor) recordSnapshots(event policyTransition, snapshots map[string]nodeImageResult) {
	var samples map[string]*imageGapSample
	if monitor.imageGaps != nil {
		samples = monitor.imageGaps.recordBatch(event.CGU, "policy", event.ObservedAt, snapshots)
	}

	monitor.recordSnapshotsWithSamples(event, snapshots, samples)
}

// recordSnapshotsWithSamples records policy comparisons for an already indexed image capture.
func (monitor *imageCacheMonitor) recordSnapshotsWithSamples(
	event policyTransition, snapshots map[string]nodeImageResult, samples map[string]*imageGapSample) {
	for _, node := range monitor.nodes {
		observation := ImageCacheObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: "ok", Confidence: "approximate", PolicyObserved: event.ObservedAt,
		}

		result, found := snapshots[node.Name]
		if !found {
			result.err = fmt.Errorf("no image capture result for node %q", node.Name)
		}

		switch {
		case monitor.isAbandoned():
			monitor.markUnknown(&observation, fmt.Errorf("image monitoring stopped during collection"))

			monitor.gaps[node.Name] = true
			if result.err == nil {
				monitor.saveObservationSnapshot(&observation, result.snapshot)

				if monitor.imageGaps != nil {
					monitor.imageGaps.recordArtifact(samples[node.Name], observation.SnapshotFile, observation.Error)
				}
			}
		case result.err != nil:
			monitor.markUnknown(&observation, result.err)
			monitor.gaps[node.Name] = true
		default:
			monitor.compareAndRecord(&observation, event, result.snapshot)

			if monitor.imageGaps != nil {
				monitor.imageGaps.recordArtifact(samples[node.Name], observation.SnapshotFile, observation.Error)
			}
		}

		monitor.results = append(monitor.results, observation)
	}
}

// compareAndRecord compares a successful snapshot with its node baseline and advances that baseline.
// It marks comparisons spanning missed observations as unknown and saves the snapshot when configured.
func (monitor *imageCacheMonitor) compareAndRecord(
	observation *ImageCacheObservation, event policyTransition, snapshot nodeImageSnapshot) {
	before, found := monitor.baselines[snapshot.Node]

	overlaps := monitor.crossesTransition(event, snapshot.CapturedAt)
	watchGap := found && monitor.crossesWatchGap(before.CapturedAt, snapshot.CapturedAt)

	var comparisonErr error
	if found {
		comparisonErr = compareImageSnapshots(observation, before, snapshot)
	}

	switch {
	case !found:
		observation.To = &snapshot.CapturedAt
		total := len(snapshot.Images)
		observation.TotalAfter = &total

		if pinned, known := countPinnedImages(snapshot.Images); known {
			observation.PinnedAfter = &pinned
		}

		monitor.markUnknown(observation,
			fmt.Errorf("image baseline was unavailable; this snapshot establishes a new baseline"))
	case comparisonErr != nil:
		monitor.markUnknown(observation, comparisonErr)
	case event.Uncertain:
		monitor.markUnknown(observation, fmt.Errorf("%s", event.Reason))
	case overlaps:
		monitor.markUnknown(observation, fmt.Errorf("snapshot overlaps a later policy transition"))
	case watchGap:
		monitor.markUnknown(observation, fmt.Errorf("comparison spans a policy watch gap"))
	case monitor.gaps[snapshot.Node]:
		monitor.markUnknown(observation, fmt.Errorf("comparison spans one or more missed image observations"))
	}

	if found && comparisonErr == nil {
		monitor.logImageChanges(observation)
	}

	monitor.baselines[snapshot.Node] = snapshot
	monitor.gaps[snapshot.Node] = overlaps || watchGap || event.Uncertain
	monitor.saveObservationSnapshot(observation, snapshot)
}

// markUnknown records err on observation and adds a warning without interrupting the upgrade.
func (monitor *imageCacheMonitor) markUnknown(observation *ImageCacheObservation, err error) {
	observation.Status = "unknown"
	observation.Confidence = "unknown"

	if observation.Error != "" {
		observation.Error += "; "
	}

	observation.Error += err.Error()
	monitor.notice(fmt.Sprintf("Image observation for node %s, CGU %s, policy %s is unknown: %v",
		observation.Node, observation.CGU, observation.Policy, err))
}

// logImageChanges reports image and pinned-image differences for a completed comparison.
func (monitor *imageCacheMonitor) logImageChanges(observation *ImageCacheObservation) {
	klog.Infof("Node %q, CGU %q policy %q: images %d -> %d, pinned %d -> %d; added %d, removed %d; attribution %s",
		observation.Node, observation.CGU, observation.Policy, *observation.TotalBefore, *observation.TotalAfter,
		*observation.PinnedBefore, *observation.PinnedAfter, len(observation.Added), len(observation.Removed),
		observation.Confidence)

	if hasPinnedImageChanges(*observation) {
		if observation.Status != "unknown" {
			observation.Status = "warning"
		}

		pinned, unpinned := countPinChanges(observation.PinChanges)
		klog.Warningf("PINNED IMAGE CHANGES: node %q, CGU %q policy %q; pin state changes: %d pinned, %d unpinned; "+
			"pinned images added %d, removed %d; pinned digest set changes: %d added, %d removed",
			observation.Node, observation.CGU, observation.Policy, pinned, unpinned,
			len(pinnedImages(observation.Added)), len(pinnedImages(observation.Removed)),
			len(observation.PinnedAddedDigests), len(observation.PinnedRemovedDigests))
	}
}

// saveObservationSnapshot writes snapshot to a uniquely named JSON artifact when persistence is enabled.
// It records persistence failures as unknown observations and leaves the upgrade running.
func (monitor *imageCacheMonitor) saveObservationSnapshot(
	observation *ImageCacheObservation, snapshot nodeImageSnapshot) {
	if !monitor.saveSnapshots {
		return
	}

	path, err := monitor.writeImageSnapshot(observation.CGU, observation.Policy, "", snapshot)
	if err != nil {
		monitor.markUnknown(observation, err)

		return
	}

	observation.SnapshotFile = path
}

// writeImageSnapshot persists one full inventory without presenting a diagnostic as a policy.
func (monitor *imageCacheMonitor) writeImageSnapshot(
	cgu, policy, kind string, snapshot nodeImageSnapshot,
) (string, error) {
	if monitor.snapshotDir == "" {
		return "", fmt.Errorf("image snapshot directory is unavailable")
	}

	file, err := os.CreateTemp(monitor.snapshotDir, "snapshot-*.json")
	if err != nil {
		return "", fmt.Errorf("creating image snapshot: %w", err)
	}

	artifact := struct {
		Cluster  string            `json:"cluster"`
		CGU      string            `json:"cgu"`
		Policy   string            `json:"policy,omitempty"`
		Kind     string            `json:"sample_kind,omitempty"`
		Snapshot nodeImageSnapshot `json:"snapshot"`
	}{monitor.cluster, cgu, policy, kind, snapshot}

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")

	if err := encoder.Encode(artifact); err != nil {
		_ = file.Close()

		return "", fmt.Errorf("writing image snapshot %q: %w", file.Name(), err)
	}

	if err := file.Close(); err != nil {
		return "", fmt.Errorf("closing image snapshot %q: %w", file.Name(), err)
	}

	return file.Name(), nil
}

// finish closes the observation queue and waits for the worker up to ctx's deadline.
// It returns observations, notices, and whether any image observation was incomplete.
func (monitor *imageCacheMonitor) finish(ctx context.Context) ([]ImageCacheObservation, []string, bool) {
	close(monitor.events)
	defer monitor.cancel()

	select {
	case <-monitor.done:
	case <-ctx.Done():
		monitor.abandon(fmt.Sprintf("Timed out waiting for final image observations: %v", ctx.Err()))
		<-monitor.done
	}

	if monitor.imageGaps != nil {
		monitor.imageGaps.finish(ctx)
	}

	monitor.mutex.Lock()
	dropped := append([]policyTransition(nil), monitor.dropped...)
	monitor.mutex.Unlock()

	for _, event := range dropped {
		event.Status = "unknown"
		event.Reason = "image monitoring stopped before this observation"
		monitor.recordUnobserved(event)
	}

	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	return monitor.results, append([]string(nil), monitor.notices...), monitor.incomplete
}
