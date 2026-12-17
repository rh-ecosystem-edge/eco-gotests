package rdscoreupdatecommon

import (
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

type rebootGapGroup struct {
	CGU        string
	DetectedAt time.Time
	FinishedAt time.Time
	Reasons    []string
}

type rebootGapRange struct {
	CGUs       []string
	DetectedAt time.Time
	FinishedAt time.Time
	Reasons    []string
	Start      int
	End        int
	Error      string
}

// summarizeRebootGaps builds one result per node and non-overlapping checkpoint window.
func (monitor *rebootMonitor) summarizeRebootGaps() []RebootGapObservation {
	groups := monitor.groupRebootGaps()

	var observations []RebootGapObservation

	for _, node := range monitor.nodes {
		history := monitor.checkpoints[node.Name]
		if len(history) == 0 {
			initial, found := monitor.initialBaselines[node.Name]
			if !found {
				initial = monitor.baselines[node.Name]
			}

			monitor.recordBootCheckpoint(node.Name, initial)
			history = monitor.checkpoints[node.Name]
		}

		ranges := rebootGapRanges(groups, history)

		for _, interval := range mergeRebootGapRanges(ranges) {
			observation := monitor.rebootGapObservation(node.Name, history, interval)
			observations = append(observations, observation)
			monitor.logRebootGap(observation)
		}
	}

	return observations
}

// groupRebootGaps coalesces gap causes in one CGU until its watch finishes.
func (monitor *rebootMonitor) groupRebootGaps() []rebootGapGroup {
	monitor.mutex.Lock()
	events := append([]policyTransition(nil), monitor.gapEvents...)
	ends := make(map[string]time.Time, len(monitor.gapEnds))

	for cgu, finishedAt := range monitor.gapEnds {
		ends[cgu] = finishedAt
	}

	monitor.mutex.Unlock()

	byCGU := make(map[string]*rebootGapGroup)
	for _, event := range events {
		group, found := byCGU[event.CGU]
		if !found {
			group = &rebootGapGroup{CGU: event.CGU, DetectedAt: event.ObservedAt, FinishedAt: ends[event.CGU]}
			byCGU[event.CGU] = group
		} else if event.ObservedAt.IsZero() || (!group.DetectedAt.IsZero() && event.ObservedAt.Before(group.DetectedAt)) {
			group.DetectedAt = event.ObservedAt
		}

		group.Reasons = appendUniqueString(group.Reasons, event.Reason)
	}

	groups := make([]rebootGapGroup, 0, len(byCGU))
	for _, group := range byCGU {
		groups = append(groups, *group)
	}

	sort.Slice(groups, func(i, j int) bool {
		if groups[i].DetectedAt.Equal(groups[j].DetectedAt) {
			return groups[i].CGU < groups[j].CGU
		}

		return groups[i].DetectedAt.Before(groups[j].DetectedAt)
	})

	return groups
}

// rebootGapRanges selects checkpoints before gap detection and after the CGU watch finishes.
func rebootGapRanges(groups []rebootGapGroup, history []rebootCheckpoint) []rebootGapRange {
	ranges := make([]rebootGapRange, 0, len(groups))
	for _, group := range groups {
		interval := rebootGapRange{
			CGUs: []string{group.CGU}, DetectedAt: group.DetectedAt, FinishedAt: group.FinishedAt,
			Reasons: group.Reasons, Start: -1, End: -1,
		}

		if group.DetectedAt.IsZero() {
			interval.Error = "gap detection time is unavailable"
		} else {
			interval.Start = checkpointBefore(history, group.DetectedAt)
			if interval.Start < 0 {
				interval.Error = "no valid checkpoint was captured before the gap"
			}
		}

		if group.FinishedAt.IsZero() {
			interval.Error = joinGapError(interval.Error, "CGU monitoring did not reach a recovery checkpoint")
		} else {
			interval.End = checkpointAfter(history, group.FinishedAt, interval.Start)
			if interval.End < 0 {
				interval.Error = joinGapError(interval.Error, "no successful checkpoint was captured after CGU monitoring finished")
			}
		}

		ranges = append(ranges, interval)
	}

	return ranges
}

// checkpointBefore selects the latest capture completed no later than boundary.
func checkpointBefore(history []rebootCheckpoint, boundary time.Time) int {
	index := -1
	for candidate, checkpoint := range history {
		if !checkpoint.Captured.After(boundary) &&
			(index < 0 || checkpoint.Captured.After(history[index].Captured)) {
			index = candidate
		}
	}

	return index
}

// checkpointAfter selects the first capture started after boundary and after start in the checkpoint sequence.
func checkpointAfter(history []rebootCheckpoint, boundary time.Time, start int) int {
	for index := max(start+1, 0); index < len(history); index++ {
		if !history[index].StartedAt.IsZero() && !history[index].StartedAt.Before(boundary) {
			return index
		}
	}

	return -1
}

// mergeRebootGapRanges joins checkpoint intervals that overlap, so reboots are not counted twice.
func mergeRebootGapRanges(ranges []rebootGapRange) []rebootGapRange {
	sort.SliceStable(ranges, func(i, j int) bool {
		if ranges[i].Start < 0 || ranges[j].Start < 0 {
			return ranges[i].Start >= 0 && ranges[j].Start < 0
		}

		return ranges[i].Start < ranges[j].Start
	})

	var merged []rebootGapRange
	for _, interval := range ranges {
		if len(merged) == 0 || interval.Start < 0 || interval.End < 0 ||
			merged[len(merged)-1].End < 0 || interval.Start >= merged[len(merged)-1].End {
			merged = append(merged, interval)

			continue
		}

		mergeRebootGapRange(&merged[len(merged)-1], interval)
	}

	return merged
}

// mergeRebootGapRange extends target to cover interval and preserves its CGUs and reasons.
func mergeRebootGapRange(target *rebootGapRange, interval rebootGapRange) {
	target.End = max(target.End, interval.End)
	if interval.DetectedAt.Before(target.DetectedAt) {
		target.DetectedAt = interval.DetectedAt
	}

	if interval.FinishedAt.After(target.FinishedAt) {
		target.FinishedAt = interval.FinishedAt
	}

	for _, cgu := range interval.CGUs {
		target.CGUs = appendUniqueString(target.CGUs, cgu)
	}

	for _, reason := range interval.Reasons {
		target.Reasons = appendUniqueString(target.Reasons, reason)
	}
}

// rebootGapObservation counts disjoint checkpoint deltas without changing policy-observation status.
func (monitor *rebootMonitor) rebootGapObservation(
	node string, history []rebootCheckpoint, interval rebootGapRange) RebootGapObservation {
	observation := RebootGapObservation{
		Cluster: monitor.cluster, CGUs: interval.CGUs, Node: node, GapDetectedAt: interval.DetectedAt,
		CGUFinishedAt: interval.FinishedAt, Reasons: interval.Reasons, Status: "unknown", Attribution: "unknown",
		Error: interval.Error,
	}

	if interval.Start >= 0 {
		before := history[interval.Start]
		observation.NodeUID, observation.PreviousBoot, observation.From = before.UID, before.BootID, before.Captured
	}

	if interval.End >= 0 {
		after := history[interval.End]
		observation.CurrentBoot, observation.To = after.BootID, after.Captured
	}

	if interval.Error != "" {
		for _, cgu := range interval.CGUs {
			if errors := monitor.gapCaptureErrors[rebootGapCaptureKey{CGU: cgu, Node: node}]; len(errors) > 0 {
				observation.Error = joinGapError(observation.Error, "capture failed: "+errors[len(errors)-1])
			}
		}

		return observation
	}

	return countRebootGap(observation, history, interval)
}

// countRebootGap sums each consecutive checkpoint delta once, retaining an unknown result if any link is missing.
func countRebootGap(
	observation RebootGapObservation, history []rebootCheckpoint, interval rebootGapRange) RebootGapObservation {
	count := 0

	for index := interval.Start + 1; index <= interval.End; index++ {
		checkpoint := history[index]
		if checkpoint.Delta == nil {
			observation.BootIDs = nil
			observation.Error = joinGapError("checkpoint comparison is incomplete", checkpoint.Error)

			return observation
		}

		count += *checkpoint.Delta
		observation.BootIDs = append(observation.BootIDs, checkpoint.BootIDs...)
	}

	observation.Count, observation.Status = &count, "observed"

	return observation
}

// logRebootGap reports the combined journal count independently of policy-attribution status.
func (monitor *rebootMonitor) logRebootGap(observation RebootGapObservation) {
	if observation.Count == nil {
		klog.Warningf("Reboot count across observation gap for node %q, CGUs %v is unknown: %s",
			observation.Node, observation.CGUs, observation.Error)

		return
	}

	monitor.steps.reportf("Recovered %d journal-observed reboots between checkpoints spanning a gap for node %q",
		*observation.Count, observation.Node)
	klog.Infof("Node %q observed %d journal reboots between checkpoints %s and %s spanning a gap in CGUs %v; "+
		"policy attribution is unknown", observation.Node, *observation.Count,
		reportTime(observation.From), reportTime(observation.To), observation.CGUs)

	if *observation.Count > 1 {
		klog.Warningf("MULTIPLE REBOOTS: node %q observed %d journal reboots across a gap in CGUs %v",
			observation.Node, *observation.Count, observation.CGUs)
	}
}

// appendUniqueString adds a nonempty string only once.
func appendUniqueString(values []string, value string) []string {
	if value == "" || slices.Contains(values, value) {
		return values
	}

	return append(values, value)
}

// joinGapError appends a nonempty detail to an existing explanation.
func joinGapError(message, detail string) string {
	if message == "" {
		return detail
	}

	if detail == "" {
		return message
	}

	return strings.Join([]string{message, detail}, "; ")
}
