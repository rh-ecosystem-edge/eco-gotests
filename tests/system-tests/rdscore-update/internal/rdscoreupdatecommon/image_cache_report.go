package rdscoreupdatecommon

import (
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// imageCacheReport supplies a readable Ginkgo representation while retaining the observation array in JSON.
type imageCacheReport []ImageCacheObservation

// String groups the observations by cluster, CGU, policy and transition time for Ginkgo output.
func (report imageCacheReport) String() string {
	if len(report) == 0 {
		return "No image cache observations"
	}

	var output strings.Builder

	for start := 0; start < len(report); {
		end := start + 1
		first := report[start]

		for end < len(report) && report[end].Cluster == first.Cluster && report[end].CGU == first.CGU &&
			report[end].Policy == first.Policy && report[end].PolicyObserved.Equal(first.PolicyObserved) &&
			sameObservationTime(report[end].ObservationRecorded, first.ObservationRecorded) {
			end++
		}

		writeImageCacheGroup(&output, report[start:end])
		start = end
	}

	return strings.Trim(output.String(), "\n")
}

// writeImageCacheGroup appends a node summary and details for a nonempty group of one policy transition.
func writeImageCacheGroup(output *strings.Builder, observations []ImageCacheObservation) {
	first := observations[0]
	label, timestamp := observationTimestamp(first.PolicyObserved, first.ObservationRecorded)
	fmt.Fprintf(output, "\nCluster: %s\nCGU: %s\nPolicy: %s\n%s: %s\n",
		first.Cluster, first.CGU, first.Policy, label, timestamp)

	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "  NODE\tSTATUS\tCONFIDENCE\tIMAGES BEFORE\tIMAGES AFTER\tPINNED BEFORE\tPINNED AFTER")

	for _, observation := range observations {
		fmt.Fprintf(writer, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n", observation.Node,
			strings.ToUpper(observation.Status), observation.Confidence,
			imageReportCount(observation.TotalBefore), imageReportCount(observation.TotalAfter),
			imageReportCount(observation.PinnedBefore), imageReportCount(observation.PinnedAfter))
	}

	// The underlying strings.Builder cannot return a write error.
	_ = writer.Flush()

	for _, observation := range observations {
		writeImageCacheDetails(output, observation)
	}
}

// writeImageCacheDetails appends capture details and image changes for one node observation.
func writeImageCacheDetails(output *strings.Builder, observation ImageCacheObservation) {
	fmt.Fprintf(output, "\n  Node: %s\n    Capture: %s -> %s\n", observation.Node,
		imageReportTime(observation.From), imageReportTime(observation.To))

	if observation.SnapshotFile != "" {
		fmt.Fprintf(output, "    Snapshot: %s\n", observation.SnapshotFile)
	}

	if observation.Error != "" {
		fmt.Fprintf(output, "    Explanation: %s\n", observation.Error)
	}

	if observation.From != nil && observation.To != nil {
		writePinnedImageChanges(output, observation)
	}
}

// writePinnedImageChanges summarizes pin operations and lists digests of pinned images added or removed.
// observation must represent a comparison between two snapshots.
func writePinnedImageChanges(output *strings.Builder, observation ImageCacheObservation) {
	if observation.PinComparisonStatus == "unknown" || observation.PinnedBefore == nil || observation.PinnedAfter == nil {
		fmt.Fprintln(output, "    Pin state changes: unknown")

		return
	}

	added, removed := pinnedImages(observation.Added), pinnedImages(observation.Removed)
	pinned, unpinned := countPinChanges(observation.PinChanges)
	fmt.Fprintf(output, "    Pin state changes: %d pinned, %d unpinned\n", pinned, unpinned)
	fmt.Fprintf(output, "    Pinned images added: %d, removed: %d\n", len(added), len(removed))
	fmt.Fprintf(output, "    Pinned digest set changes: %d added, %d removed\n",
		len(observation.PinnedAddedDigests), len(observation.PinnedRemovedDigests))

	addedDigests, _ := compareImageDigests(nil, added)
	removedDigests, _ := compareImageDigests(nil, removed)

	writeImageReportList(output, "    ", "Digests of pinned images added", addedDigests)
	writeImageReportList(output, "    ", "Digests of pinned images removed", removedDigests)
}

// writeImageReportList appends nonempty values one per line under the supplied label and indentation.
func writeImageReportList(output *strings.Builder, indent, label string, values []string) {
	if len(values) == 0 {
		return
	}

	fmt.Fprintf(output, "%s%s (%d):\n", indent, label, len(values))

	for _, value := range values {
		fmt.Fprintf(output, "%s  %s\n", indent, value)
	}
}

// imageReportCount formats a known count or a dash when it was not collected.
func imageReportCount(count *int) string {
	if count == nil {
		return "-"
	}

	return strconv.Itoa(*count)
}

// imageReportTime formats a capture timestamp in UTC or a dash when it was not collected.
func imageReportTime(timestamp *time.Time) string {
	if timestamp == nil {
		return "-"
	}

	return reportTime(*timestamp)
}
