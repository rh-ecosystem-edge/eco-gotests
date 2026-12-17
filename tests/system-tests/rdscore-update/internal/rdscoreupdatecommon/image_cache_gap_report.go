package rdscoreupdatecommon

import (
	"fmt"
	"strings"
)

// imageGapReport supplies a readable Ginkgo entry while preserving structured gap observations.
type imageGapReport []ImageCacheGapObservation

// String distinguishes endpoint changes from the individual sampled differences.
func (report imageGapReport) String() string {
	if len(report) == 0 {
		return "No image inventory gap observations"
	}

	var output strings.Builder
	for _, observation := range report {
		fmt.Fprintf(&output, "\nCluster: %s\nCGUs: %s\nNode: %s\n", observation.Cluster,
			strings.Join(observation.CGUs, ", "), observation.Node)
		fmt.Fprintf(&output, "  Gap detected: %s\n  CGU monitoring finished: %s\n",
			reportTime(observation.GapDetectedAt), reportTime(observation.CGUFinishedAt))
		fmt.Fprintf(&output, "  Checkpoints: %s -> %s\n  Boot IDs: %s -> %s\n",
			reportTime(observation.From), reportTime(observation.To),
			imageGapValue(observation.PreviousBoot), imageGapValue(observation.CurrentBoot))
		fmt.Fprintf(&output, "  Node UIDs: %s -> %s\n",
			imageGapValue(string(observation.NodeUID)), imageGapValue(string(observation.CurrentUID)))
		fmt.Fprintf(&output, "  Status: %s\n  Policy attribution: %s\n  Coverage: %s\n",
			observation.Status, observation.Attribution, observation.Coverage)

		if observation.SamplingIncomplete {
			fmt.Fprintf(&output, "  Sampling incomplete; failed captures: %d\n", observation.FailedSamples)
		}

		if len(observation.Reasons) > 0 {
			fmt.Fprintf(&output, "  Gap reasons: %s\n", strings.Join(observation.Reasons, "; "))
		}

		if observation.Error != "" {
			fmt.Fprintf(&output, "  Explanation: %s\n", observation.Error)
		}

		if observation.Comparison != nil {
			writeImageGapDelta(&output, "  ", "Net endpoint comparison", observation.Comparison)
		}

		for _, sample := range observation.Samples {
			fmt.Fprintf(&output, "  Sample %s: %s -> %s (%s)\n", sample.Kind,
				reportTime(sample.StartedAt), reportTime(sample.CapturedAt), sample.Status)

			if sample.OutsideWindow {
				output.WriteString("    Outside the net comparison window\n")
			}

			if sample.Status == "unknown" {
				fmt.Fprintf(&output, "    Batch started: %s; requested: %s\n",
					reportTime(sample.AttemptedAt), reportTime(sample.RequestedAt))
			}

			fmt.Fprintf(&output, "    Images: %s; pinned: %s\n", imageReportCount(sample.Total), imageReportCount(sample.Pinned))

			if sample.SnapshotFile != "" {
				fmt.Fprintf(&output, "    Snapshot: %s\n", sample.SnapshotFile)
			}

			if sample.ArtifactError != "" {
				fmt.Fprintf(&output, "    Snapshot error: %s\n", sample.ArtifactError)
			}

			if sample.Error != "" {
				fmt.Fprintf(&output, "    Explanation: %s\n", sample.Error)
			}

			if sample.Difference != nil {
				writeImageGapDelta(&output, "    ", "Change since previous successful sample", sample.Difference)
			}
		}
	}

	return strings.Trim(output.String(), "\n")
}

// writeImageGapDelta displays known image changes and explicitly marks incomplete pin comparisons.
func writeImageGapDelta(output *strings.Builder, indent, label string, delta *imageInventoryDelta) {
	fmt.Fprintf(output, "%s%s: %s\n", indent, label, delta.Status)

	if delta.Status != "observed" {
		if delta.Error != "" {
			fmt.Fprintf(output, "%s  Explanation: %s\n", indent, delta.Error)
		}

		return
	}

	fmt.Fprintf(output, "%s  Images: %s -> %s; added: %d; removed: %d\n", indent,
		imageReportCount(delta.TotalBefore), imageReportCount(delta.TotalAfter), len(delta.Added), len(delta.Removed))
	fmt.Fprintf(output, "%s  Pinned: %s -> %s\n", indent,
		imageReportCount(delta.PinnedBefore), imageReportCount(delta.PinnedAfter))
	writeImageReportList(output, indent+"  ", "Image IDs added", imageGapIDs(delta.Added))
	writeImageReportList(output, indent+"  ", "Image IDs removed", imageGapIDs(delta.Removed))
	writeImageReportList(output, indent+"  ", "Digests added", delta.AddedDigests)
	writeImageReportList(output, indent+"  ", "Digests removed", delta.RemovedDigests)

	if delta.PinComparisonStatus != "observed" {
		fmt.Fprintf(output, "%s  Pin-state changes: unknown\n", indent)

		if delta.Error != "" {
			fmt.Fprintf(output, "%s  Explanation: %s\n", indent, delta.Error)
		}

		return
	}

	pinned, unpinned := countPinChanges(delta.PinChanges)
	fmt.Fprintf(output, "%s  Pin-state changes: %d pinned, %d unpinned; pinned images added: %d, removed: %d\n",
		indent, pinned, unpinned, len(pinnedImages(delta.Added)), len(pinnedImages(delta.Removed)))
	writeImageReportList(output, indent+"  ", "Pinned digests added", delta.PinnedAddedDigests)
	writeImageReportList(output, indent+"  ", "Pinned digests removed", delta.PinnedRemovedDigests)
}

// imageGapIDs returns the IDs of a deterministically sorted comparison result.
func imageGapIDs(images []cachedImage) []string {
	ids := make([]string, 0, len(images))
	for _, image := range images {
		ids = append(ids, image.ID)
	}

	return ids
}

// imageGapValue displays a dash when a boot ID was not captured.
func imageGapValue(value string) string {
	if value == "" {
		return "-"
	}

	return value
}
