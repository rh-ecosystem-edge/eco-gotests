package rdscoreupdatecommon

import (
	"fmt"
	"time"

	"k8s.io/klog/v2"
)

// rebootOverlap holds one node's unresolved policy boundaries and their last reliable boot baseline.
type rebootOverlap struct {
	baseline     nodeBootSnapshot
	through      time.Time
	observations []int
}

// processRebootSnapshot compares a node capture and tracks overlapping policy boundaries separately from gaps.
func (monitor *rebootMonitor) processRebootSnapshot(
	observation *RebootObservation, event policyTransition, before, snapshot nodeBootSnapshot) {
	node := observation.Node
	group := monitor.overlaps[node]
	gap := monitor.crossesWatchGap(before.CapturedAt, snapshot.CapturedAt)
	later := monitor.latestTransition(event, snapshot.CapturedAt)

	if group != nil {
		gap = gap || monitor.crossesWatchGap(group.baseline.CapturedAt, snapshot.CapturedAt)
	}

	if gap || (monitor.gaps[node] && group == nil) {
		delete(monitor.overlaps, node)
		monitor.markIncompleteSnapshot(observation, snapshot, "comparison spans a missed or overlapping observation")

		monitor.baselines[node] = snapshot

		if later.IsZero() {
			delete(monitor.gaps, node)
		} else {
			monitor.markGap(node)
		}

		return
	}

	if group != nil || !later.IsZero() {
		monitor.processOverlappingReboots(observation, event, before, snapshot, later)

		return
	}

	monitor.applySnapshot(observation, before, snapshot)
	monitor.baselines[node] = snapshot
}

// processOverlappingReboots retains the original baseline until every overlapping boundary is covered.
func (monitor *rebootMonitor) processOverlappingReboots(
	observation *RebootObservation, event policyTransition, before, snapshot nodeBootSnapshot, later time.Time) {
	node := observation.Node
	group := monitor.overlaps[node]

	if group == nil {
		if before.CapturedAt.IsZero() || before.CapturedAt.After(event.ObservedAt) {
			monitor.markIncompleteSnapshot(observation, snapshot, "capture overlaps a later policy transition")
			monitor.baselines[node] = snapshot
			monitor.markGap(node)

			return
		}

		if monitor.overlaps == nil {
			monitor.overlaps = make(map[string]*rebootOverlap)
		}

		group = &rebootOverlap{baseline: before}
		monitor.overlaps[node] = group
	}

	if later.After(group.through) {
		group.through = later
	}

	observation.To = snapshot.CapturedAt
	observation.Status, observation.Confidence = "unknown", "unknown"
	observation.Error = "capture overlaps a later policy transition"
	monitor.baselines[node] = snapshot
	monitor.markGap(node)

	if !event.ObservedAt.Before(group.through) && snapshot.JournalReadStartedAt.After(group.through) {
		monitor.resolveRebootOverlap(observation, group, snapshot)
		delete(monitor.overlaps, node)

		return
	}

	group.observations = append(group.observations, len(monitor.results))
}

// resolveRebootOverlap reports zero only when the retained boot history covers the whole overlapping window.
// Reboots in that window remain unattributed and are reported as a combined count.
func (monitor *rebootMonitor) resolveRebootOverlap(
	current *RebootObservation, group *rebootOverlap, snapshot nodeBootSnapshot) {
	count, err := countNodeReboots(group.baseline, snapshot)
	if err != nil {
		monitor.notice(fmt.Sprintf("Cannot compare overlapping reboot observations for node %s: %v", current.Node, err))

		return
	}

	for _, index := range group.observations {
		setOverlapResult(&monitor.results[index], group.baseline, snapshot, count)
		monitor.results[index].RebootsSinceBaseline = current.RebootsSinceBaseline
		monitor.results[index].RebootsSinceBaselineError = current.RebootsSinceBaselineError
	}

	setOverlapResult(current, group.baseline, snapshot, count)

	if count == 0 {
		delete(monitor.gaps, current.Node)
		klog.Infof("Node %q observed no reboots across %d overlapping policy observations (%s to %s)",
			current.Node, len(group.observations)+1, group.baseline.CapturedAt, snapshot.CapturedAt)

		return
	}

	monitor.notice(fmt.Sprintf("Node %s observed %d reboots across overlapping policy capture windows; "+
		"attribution is unknown", current.Node, count))

	if count > 1 {
		klog.Warningf("MULTIPLE REBOOTS: node %q observed %d reboots across overlapping policy capture windows",
			current.Node, count)
	}
}

// setOverlapResult attaches a combined count or a verified zero to one overlapping policy observation.
func setOverlapResult(observation *RebootObservation, before, after nodeBootSnapshot, count int) {
	observation.From, observation.To = before.CapturedAt, after.CapturedAt
	if count == 0 {
		observation.Count = &count
		observation.Status, observation.Confidence, observation.Error = "ok", "approximate", ""

		return
	}

	observation.RebootsAcrossPolicies = &count
	observation.Error = "reboots could not be attributed to a single policy"
}
