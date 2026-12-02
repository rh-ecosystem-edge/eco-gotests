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
			report[end].Policy == first.Policy && report[end].PolicyObserved.Equal(first.PolicyObserved) {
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
	fmt.Fprintf(output, "\nCluster: %s\nCGU: %s\nPolicy: %s\nTransition observed: %s\n",
		first.Cluster, first.CGU, first.Policy, reportTime(first.PolicyObserved))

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

	writeImageReportList(output, "    ", "Pinned digests added", observation.PinnedAddedDigests)
	writeImageReportList(output, "    ", "Pinned digests removed", observation.PinnedRemovedDigests)

	if len(observation.PinChanges) > 0 {
		fmt.Fprintf(output, "    Pin state changes (%d):\n", len(observation.PinChanges))

		for _, change := range observation.PinChanges {
			fmt.Fprintf(output, "      %s: %t -> %t\n", change.ID, change.Before, change.After)
		}
	}

	writeImageReportImages(output, "Images added", observation.Added)
	writeImageReportImages(output, "Images removed", observation.Removed)
	writeImageReportList(output, "    ", "Image digests added", observation.AddedDigests)
	writeImageReportList(output, "    ", "Image digests removed", observation.RemovedDigests)
}

// writeImageReportImages appends image IDs, pin states and available repository references.
func writeImageReportImages(output *strings.Builder, label string, images []cachedImage) {
	if len(images) == 0 {
		return
	}

	fmt.Fprintf(output, "    %s (%d):\n", label, len(images))

	for _, image := range images {
		pinned := "unknown"
		if image.Pinned != nil {
			pinned = strconv.FormatBool(*image.Pinned)
		}

		fmt.Fprintf(output, "      %s (pinned: %s)\n", image.ID, pinned)
		writeImageReportList(output, "        ", "Repository tags", image.RepoTags)
		writeImageReportList(output, "        ", "Repository digests", image.RepoDigests)
	}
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
