package rdscoreupdatecommon

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// ImageCacheGapObservation describes sampled CRI inventory changes spanning one or more observation gaps.
// The comparison does not attribute changes to policies or establish the history between samples.
type ImageCacheGapObservation struct {
	Cluster            string               `json:"cluster"`
	CGUs               []string             `json:"cgus"`
	Node               string               `json:"node"`
	NodeUID            types.UID            `json:"node_uid,omitempty"`
	CurrentUID         types.UID            `json:"current_node_uid,omitempty"`
	GapDetectedAt      time.Time            `json:"gap_detected_at,omitzero"`
	CGUFinishedAt      time.Time            `json:"cgu_monitoring_finished_at,omitzero"`
	FromStartedAt      time.Time            `json:"snapshot_from_started_at,omitzero"`
	From               time.Time            `json:"snapshot_from,omitzero"`
	ToStartedAt        time.Time            `json:"snapshot_to_started_at,omitzero"`
	To                 time.Time            `json:"snapshot_to,omitzero"`
	PreviousBoot       string               `json:"previous_boot_id,omitempty"`
	CurrentBoot        string               `json:"current_boot_id,omitempty"`
	Status             string               `json:"status"`
	Attribution        string               `json:"policy_attribution"`
	Coverage           string               `json:"coverage"`
	SamplingIncomplete bool                 `json:"sampling_incomplete,omitempty"`
	FailedSamples      int                  `json:"failed_samples,omitempty"`
	Reasons            []string             `json:"gap_reasons,omitempty"`
	Comparison         *imageInventoryDelta `json:"comparison,omitempty"`
	Samples            []imageGapSample     `json:"samples,omitempty"`
	Error              string               `json:"error,omitempty"`
}

// imageInventoryDelta separates inventory completeness from pin-state completeness.
type imageInventoryDelta struct {
	Status               string           `json:"status"`
	PinComparisonStatus  string           `json:"pin_comparison_status"`
	From                 *time.Time       `json:"snapshot_from,omitempty"`
	To                   *time.Time       `json:"snapshot_to,omitempty"`
	TotalBefore          *int             `json:"total_before,omitempty"`
	TotalAfter           *int             `json:"total_after,omitempty"`
	PinnedBefore         *int             `json:"pinned_before,omitempty"`
	PinnedAfter          *int             `json:"pinned_after,omitempty"`
	Added                []cachedImage    `json:"added,omitempty"`
	Removed              []cachedImage    `json:"removed,omitempty"`
	AddedDigests         []string         `json:"added_digests,omitempty"`
	RemovedDigests       []string         `json:"removed_digests,omitempty"`
	PinnedAddedDigests   []string         `json:"pinned_added_digests,omitempty"`
	PinnedRemovedDigests []string         `json:"pinned_removed_digests,omitempty"`
	PinChanges           []imagePinChange `json:"pin_changes,omitempty"`
	Error                string           `json:"error,omitempty"`
}

// imageGapSample records one node's inventory or failure and, when available, its preceding sampled difference.
type imageGapSample struct {
	CGU           string               `json:"cgu,omitempty"`
	Kind          string               `json:"kind"`
	RequestedAt   time.Time            `json:"requested_at,omitzero"`
	AttemptedAt   time.Time            `json:"batch_started_at,omitzero"`
	StartedAt     time.Time            `json:"started_at,omitzero"`
	CapturedAt    time.Time            `json:"captured_at,omitzero"`
	NodeUID       types.UID            `json:"node_uid,omitempty"`
	BootID        string               `json:"boot_id,omitempty"`
	Total         *int                 `json:"total,omitempty"`
	Pinned        *int                 `json:"pinned,omitempty"`
	Status        string               `json:"status"`
	Difference    *imageInventoryDelta `json:"difference_from_previous_successful,omitempty"`
	SnapshotFile  string               `json:"snapshot_file,omitempty"`
	ArtifactError string               `json:"artifact_error,omitempty"`
	OutsideWindow bool                 `json:"outside_comparison_window,omitempty"`
	Error         string               `json:"error,omitempty"`
}

type imageGapCheckpoint struct {
	snapshot nodeImageSnapshot
	sample   *imageGapSample
}

type imageGapWindow struct {
	cgu        string
	detectedAt time.Time
	finishedAt time.Time
	reasons    []string
	before     map[string]*imageGapCheckpoint
	after      map[string]*imageGapCheckpoint
}

// pendingImageGap retains an anchor without publishing a gap from an uncommitted enable attempt.
type pendingImageGap struct {
	event  policyTransition
	before map[string]*imageGapCheckpoint
}

type imageGapRequest struct {
	cgu         string
	kind        string
	requestedAt time.Time
	sequence    uint64
}

// imageGapMonitor owns gap evidence and a separately scheduled diagnostic worker.
// Raw inventories are retained only for the latest snapshot and active gap boundaries.
type imageGapMonitor struct {
	owner *imageCacheMonitor
	mutex sync.Mutex

	latest  map[string]*imageGapCheckpoint
	samples map[string][]*imageGapSample
	windows map[string]*imageGapWindow
	pending map[*pendingPolicyMonitor]*pendingImageGap
	results []ImageCacheGapObservation

	gate          chan struct{}
	wake          chan struct{}
	changed       chan struct{}
	stop          chan struct{}
	done          chan struct{}
	requests      map[string]imageGapRequest
	requested     map[string]bool
	running       bool
	runningCGU    string
	cancelCapture func()
	preempted     bool
	policyPending int
	lastStarted   time.Time
	sequence      uint64
	now           func() time.Time
	closing       bool
	stopping      bool
}

// newImageGapMonitor creates independent, bounded scheduling state for image diagnostics.
func newImageGapMonitor(owner *imageCacheMonitor) *imageGapMonitor {
	return &imageGapMonitor{
		owner: owner, latest: make(map[string]*imageGapCheckpoint), samples: make(map[string][]*imageGapSample),
		windows: make(map[string]*imageGapWindow), pending: make(map[*pendingPolicyMonitor]*pendingImageGap),
		gate: make(chan struct{}, 1), wake: make(chan struct{}, 1), changed: make(chan struct{}, 1),
		stop: make(chan struct{}), done: make(chan struct{}), requests: make(map[string]imageGapRequest),
		requested: make(map[string]bool), now: time.Now,
	}
}

// recordGap preserves the earliest detection time and any available pre-gap inventory.
func (monitor *imageGapMonitor) recordGap(event policyTransition) {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.recordGapLocked(event)
}

// recordGapLocked updates the CGU window without starting a capture. The caller holds monitor.mutex.
func (monitor *imageGapMonitor) recordGapLocked(event policyTransition) *imageGapWindow {
	window := monitor.windows[event.CGU]
	if window == nil {
		window = &imageGapWindow{
			cgu: event.CGU, detectedAt: event.ObservedAt,
			before: make(map[string]*imageGapCheckpoint), after: make(map[string]*imageGapCheckpoint),
		}
		monitor.windows[event.CGU] = window
	} else if event.ObservedAt.IsZero() || (!window.detectedAt.IsZero() && event.ObservedAt.Before(window.detectedAt)) {
		window.detectedAt = event.ObservedAt
		for node, checkpoint := range window.before {
			if event.ObservedAt.IsZero() || checkpoint.snapshot.CapturedAt.After(event.ObservedAt) {
				delete(window.before, node)
			}
		}
	}

	window.reasons = appendUniqueString(window.reasons, event.Reason)
	for node, checkpoint := range monitor.latest {
		updateImageGapBefore(window.before, node, checkpoint, window.detectedAt)
	}

	return window
}

// holdPendingGap retains an anchor while an enable attempt's events are still tentative.
func (monitor *imageGapMonitor) holdPendingGap(attempt *pendingPolicyMonitor, event policyTransition) {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	hold := monitor.pending[attempt]
	if hold == nil || event.ObservedAt.Before(hold.event.ObservedAt) {
		hold = &pendingImageGap{event: event, before: make(map[string]*imageGapCheckpoint)}
		monitor.pending[attempt] = hold
	}

	for node, checkpoint := range monitor.latest {
		updateImageGapBefore(hold.before, node, checkpoint, hold.event.ObservedAt)
	}
}

// resolvePendingGap promotes an enabled attempt's anchor or discards a stale attempt.
func (monitor *imageGapMonitor) resolvePendingGap(attempt *pendingPolicyMonitor, commit bool) {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	hold := monitor.pending[attempt]
	delete(monitor.pending, attempt)

	if hold == nil || !commit {
		return
	}

	window := monitor.recordGapLocked(hold.event)
	for node, checkpoint := range hold.before {
		updateImageGapBefore(window.before, node, checkpoint, window.detectedAt)
	}
}

// updateImageGapBefore retains the latest successful checkpoint completed no later than boundary.
func updateImageGapBefore(
	before map[string]*imageGapCheckpoint, node string, checkpoint *imageGapCheckpoint, boundary time.Time) {
	if checkpoint == nil || boundary.IsZero() || checkpoint.snapshot.CapturedAt.After(boundary) {
		return
	}

	previous := before[node]
	if previous == nil || checkpoint.snapshot.CapturedAt.After(previous.snapshot.CapturedAt) {
		before[node] = checkpoint
	}
}

// recordBatch indexes successful snapshots and failed node samples independently.
// Calls from capture workers are serialized by the image capture gate.
func (monitor *imageGapMonitor) recordBatch(
	cgu, kind string, requestedAt time.Time, results map[string]nodeImageResult) map[string]*imageGapSample {
	samples := make(map[string]*imageGapSample, len(monitor.owner.nodes))
	for _, node := range monitor.owner.nodes {
		result, found := results[node.Name]
		if !found {
			result.err = fmt.Errorf("no image capture result for node %q", node.Name)
		}

		sample := &imageGapSample{CGU: cgu, Kind: kind, RequestedAt: requestedAt, Status: "unknown"}
		samples[node.Name] = sample

		if result.err == nil {
			result.err = validImageCheckpoint(node.Name, result.snapshot)
		}

		if result.err != nil {
			sample.Error = result.err.Error()

			monitor.mutex.Lock()
			monitor.samples[node.Name] = append(monitor.samples[node.Name], sample)
			monitor.mutex.Unlock()

			continue
		}

		monitor.recordCheckpoint(node.Name, result.snapshot, sample)
	}

	return samples
}

// validImageCheckpoint rejects inventories that cannot establish a reliable node or time boundary.
func validImageCheckpoint(node string, snapshot nodeImageSnapshot) error {
	switch {
	case snapshot.Node != node:
		return fmt.Errorf("image checkpoint is for node %q, expected %q", snapshot.Node, node)
	case snapshot.UID == "":
		return fmt.Errorf("image checkpoint for node %q has no UID", node)
	case snapshot.BootID == "":
		return fmt.Errorf("image checkpoint for node %q has no boot ID", node)
	case snapshot.StartedAt.IsZero() || snapshot.CapturedAt.IsZero() || snapshot.CapturedAt.Before(snapshot.StartedAt):
		return fmt.Errorf("image checkpoint for node %q has invalid capture times", node)
	default:
		return nil
	}
}

// recordCheckpoint saves compact sampled differences while retaining only boundary inventories.
func (monitor *imageGapMonitor) recordCheckpoint(node string, snapshot nodeImageSnapshot, sample *imageGapSample) {
	sample.Status, sample.StartedAt, sample.CapturedAt = "observed", snapshot.StartedAt, snapshot.CapturedAt
	sample.NodeUID, sample.BootID = snapshot.UID, snapshot.BootID
	total := len(snapshot.Images)

	sample.Total = &total
	if pinned, known := countPinnedImages(snapshot.Images); known {
		sample.Pinned = &pinned
	}

	monitor.mutex.Lock()
	previous := monitor.latest[node]
	monitor.mutex.Unlock()

	if previous != nil {
		if snapshot.StartedAt.Before(previous.snapshot.CapturedAt) {
			sample.Difference = &imageInventoryDelta{
				Status: "unknown", PinComparisonStatus: "unknown", Error: "image captures overlap",
			}
		} else {
			sample.Difference = compareGapImageInventories(previous.snapshot, snapshot)
		}
	}

	checkpoint := &imageGapCheckpoint{snapshot: snapshot, sample: sample}

	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.samples[node] = append(monitor.samples[node], sample)
	if previous == nil || snapshot.CapturedAt.After(previous.snapshot.CapturedAt) {
		monitor.latest[node] = checkpoint
	}

	for _, window := range monitor.windows {
		updateImageGapBefore(window.before, node, checkpoint, window.detectedAt)

		if !window.finishedAt.IsZero() && !snapshot.StartedAt.Before(window.finishedAt) {
			after := window.after[node]
			if after == nil || snapshot.StartedAt.Before(after.snapshot.StartedAt) ||
				(sample.Kind == "gap-completion" && sample.CGU == window.cgu &&
					(after.sample.Kind != "gap-completion" || after.sample.CGU != window.cgu)) {
				window.after[node] = checkpoint
			}
		}
	}

	for _, hold := range monitor.pending {
		updateImageGapBefore(hold.before, node, checkpoint, hold.event.ObservedAt)
	}
}

// recordArtifact links a persisted file or persistence error to an indexed sample.
func (monitor *imageGapMonitor) recordArtifact(sample *imageGapSample, path, explanation string) {
	if sample == nil || !monitor.owner.saveSnapshots {
		return
	}

	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	sample.SnapshotFile = path
	if path == "" {
		sample.ArtifactError = explanation
	}
}

// compareGapImageInventories reports known inventory changes even if some pin states are unavailable.
func compareGapImageInventories(before, after nodeImageSnapshot) *imageInventoryDelta {
	observation := ImageCacheObservation{}
	err := compareImageSnapshots(&observation, before, after)

	delta := &imageInventoryDelta{
		Status: "observed", PinComparisonStatus: observation.PinComparisonStatus,
		From: observation.From, To: observation.To, TotalBefore: observation.TotalBefore, TotalAfter: observation.TotalAfter,
		PinnedBefore: observation.PinnedBefore, PinnedAfter: observation.PinnedAfter,
		Added: observation.Added, Removed: observation.Removed,
		AddedDigests: observation.AddedDigests, RemovedDigests: observation.RemovedDigests,
		PinnedAddedDigests: observation.PinnedAddedDigests, PinnedRemovedDigests: observation.PinnedRemovedDigests,
		PinChanges: observation.PinChanges,
	}
	if err != nil {
		delta.Error = err.Error()
		if !errors.Is(err, errImagePinStateUnknown) {
			delta.Status, delta.PinComparisonStatus = "unknown", "unknown"
		}
	}

	return delta
}

type imageGapRange struct {
	cgus       []string
	detectedAt time.Time
	finishedAt time.Time
	reasons    []string
	before     *imageGapCheckpoint
	after      *imageGapCheckpoint
	err        string
}

// summarize builds one result per node and non-overlapping snapshot interval.
func (monitor *imageGapMonitor) summarize() []ImageCacheGapObservation {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	var results []ImageCacheGapObservation

	for _, node := range monitor.owner.nodes {
		var ranges []imageGapRange

		for _, window := range monitor.windows {
			interval := imageGapRange{
				cgus: []string{window.cgu}, detectedAt: window.detectedAt, finishedAt: window.finishedAt,
				reasons: append([]string(nil), window.reasons...), before: window.before[node.Name], after: window.after[node.Name],
			}
			switch {
			case interval.detectedAt.IsZero():
				interval.err = "gap detection time is unavailable"
			case interval.before == nil:
				interval.err = "no valid image checkpoint was captured before the gap"
			}

			switch {
			case interval.finishedAt.IsZero():
				interval.err = joinGapError(interval.err, "CGU monitoring did not finish")
			case !interval.detectedAt.IsZero() && interval.finishedAt.Before(interval.detectedAt):
				interval.err = joinGapError(interval.err, "CGU monitoring finished before the gap was detected")
			case interval.after == nil:
				interval.err = joinGapError(interval.err, "no successful image checkpoint started after CGU monitoring finished")
			}

			if interval.before != nil && interval.after != nil &&
				interval.after.snapshot.StartedAt.Before(interval.before.snapshot.CapturedAt) {
				interval.err = joinGapError(interval.err, "image checkpoints overlap or are out of order")
			}

			ranges = append(ranges, interval)
		}

		for _, interval := range mergeImageGapRanges(ranges) {
			results = append(results, monitor.gapObservation(node.Name, interval))
		}
	}

	return results
}

// mergeImageGapRanges joins overlapping inventory windows without claiming a policy attribution.
func mergeImageGapRanges(ranges []imageGapRange) []imageGapRange {
	sort.SliceStable(ranges, func(leftIndex, rightIndex int) bool {
		if ranges[leftIndex].before == nil || ranges[rightIndex].before == nil {
			if ranges[leftIndex].before != ranges[rightIndex].before {
				return ranges[leftIndex].before != nil
			}
		} else if !ranges[leftIndex].before.snapshot.CapturedAt.Equal(ranges[rightIndex].before.snapshot.CapturedAt) {
			return ranges[leftIndex].before.snapshot.CapturedAt.Before(ranges[rightIndex].before.snapshot.CapturedAt)
		}

		if !ranges[leftIndex].detectedAt.Equal(ranges[rightIndex].detectedAt) {
			return ranges[leftIndex].detectedAt.Before(ranges[rightIndex].detectedAt)
		}

		return ranges[leftIndex].cgus[0] < ranges[rightIndex].cgus[0]
	})

	var merged []imageGapRange
	for _, interval := range ranges {
		if len(merged) == 0 || interval.err != "" || interval.before == nil || interval.after == nil ||
			merged[len(merged)-1].err != "" || merged[len(merged)-1].after == nil ||
			!interval.before.snapshot.CapturedAt.Before(merged[len(merged)-1].after.snapshot.CapturedAt) {
			merged = append(merged, interval)

			continue
		}

		target := &merged[len(merged)-1]
		if interval.after.snapshot.CapturedAt.After(target.after.snapshot.CapturedAt) {
			target.after = interval.after
		}

		if interval.detectedAt.Before(target.detectedAt) {
			target.detectedAt = interval.detectedAt
		}

		if interval.finishedAt.After(target.finishedAt) {
			target.finishedAt = interval.finishedAt
		}

		for _, cgu := range interval.cgus {
			target.cgus = appendUniqueString(target.cgus, cgu)
		}

		for _, reason := range interval.reasons {
			target.reasons = appendUniqueString(target.reasons, reason)
		}
	}

	return merged
}

// gapObservation formats one interval from retained boundary inventories and compact samples.
func (monitor *imageGapMonitor) gapObservation(node string, interval imageGapRange) ImageCacheGapObservation {
	observation := ImageCacheGapObservation{
		Cluster: monitor.owner.cluster, Node: node, CGUs: interval.cgus, GapDetectedAt: interval.detectedAt,
		CGUFinishedAt: interval.finishedAt, Reasons: interval.reasons, Status: "unknown",
		Attribution: "unknown", Coverage: "sampled", Error: interval.err,
	}
	if interval.before != nil {
		before := interval.before.snapshot
		observation.NodeUID, observation.PreviousBoot = before.UID, before.BootID
		observation.FromStartedAt, observation.From = before.StartedAt, before.CapturedAt
	}

	if interval.after != nil {
		after := interval.after.snapshot
		observation.CurrentUID, observation.CurrentBoot = after.UID, after.BootID
		observation.ToStartedAt, observation.To = after.StartedAt, after.CapturedAt
	}

	if interval.err == "" {
		observation.Comparison = compareGapImageInventories(interval.before.snapshot, interval.after.snapshot)

		observation.Status = observation.Comparison.Status
		if observation.Status == "unknown" {
			observation.Error = observation.Comparison.Error
		}
	}

	monitor.appendGapSamples(&observation, interval)

	return observation
}

// appendGapSamples attaches the relevant samples and records incomplete sampling separately from endpoint status.
func (monitor *imageGapMonitor) appendGapSamples(observation *ImageCacheGapObservation, interval imageGapRange) {
	lower := observation.From
	if lower.IsZero() {
		lower = interval.detectedAt
	}

	upper := observation.To
	if upper.IsZero() {
		upper = interval.finishedAt
	}

	for _, sample := range monitor.samples[observation.Node] {
		copySample, include := selectImageGapSample(sample, interval, lower, upper)
		if !include {
			continue
		}

		if copySample.Status == "unknown" {
			observation.FailedSamples++
			observation.SamplingIncomplete = true
		} else if copySample.Difference != nil && copySample.Difference.Status == "unknown" {
			observation.SamplingIncomplete = true
		}

		observation.Samples = append(observation.Samples, copySample)
	}

	sort.SliceStable(observation.Samples, func(leftIndex, rightIndex int) bool {
		return imageGapSampleTime(&observation.Samples[leftIndex]).Before(
			imageGapSampleTime(&observation.Samples[rightIndex]))
	})
}

// selectImageGapSample keeps relevant failed diagnostics even when no endpoint could be captured.
func selectImageGapSample(
	sample *imageGapSample, interval imageGapRange, lower, upper time.Time,
) (imageGapSample, bool) {
	sampleTime := imageGapSampleTime(sample)
	copySample := *sample

	outside := (!lower.IsZero() && sampleTime.Before(lower)) || (!upper.IsZero() && sampleTime.After(upper))
	if outside {
		isGapSample := sample.Kind == "gap" || sample.Kind == "gap-retry" || sample.Kind == "gap-completion"
		if !isGapSample || !slices.Contains(interval.cgus, sample.CGU) {
			return imageGapSample{}, false
		}

		copySample.OutsideWindow = true
	}

	if interval.before != nil && sample == interval.before.sample {
		copySample.Difference = nil
	}

	return copySample, true
}

// imageGapSampleTime returns the most accurate available timestamp for ordering and selecting samples.
func imageGapSampleTime(sample *imageGapSample) time.Time {
	if !sample.CapturedAt.IsZero() {
		return sample.CapturedAt
	}

	if !sample.AttemptedAt.IsZero() {
		return sample.AttemptedAt
	}

	return sample.RequestedAt
}
