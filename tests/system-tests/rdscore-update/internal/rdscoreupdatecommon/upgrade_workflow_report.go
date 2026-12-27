package rdscoreupdatecommon

import (
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// String formats the workflow report for Ginkgo while keeping its structured JSON representation unchanged.
func (report upgradeWorkflowReport) String() string {
	var output strings.Builder

	fmt.Fprintf(&output, "Cluster: %s\nStarted: %s\nFinished: %s\n",
		report.Cluster, reportTime(report.StartedAt), reportTime(report.FinishedAt))

	writeCGUResults(&output, report.CGUs)
	writeRebootObservations(&output, report.Observations)
	writeRebootGapObservations(&output, report.GapObservations)

	if len(report.Notices) > 0 {
		output.WriteString("\nReboot monitoring notices:\n")

		for _, notice := range report.Notices {
			fmt.Fprintf(&output, "  - %s\n", notice)
		}
	}

	if len(report.ImageCacheNotices) > 0 {
		output.WriteString("\nImage monitoring notices:\n")

		for _, notice := range report.ImageCacheNotices {
			fmt.Fprintf(&output, "  - %s\n", notice)
		}
	}

	return strings.TrimSuffix(output.String(), "\n")
}

// writeRebootGapObservations appends journal counts for checkpoint intervals spanning observation gaps.
func writeRebootGapObservations(output *strings.Builder, observations []RebootGapObservation) {
	if len(observations) == 0 {
		return
	}

	output.WriteString("\nReboot observations spanning gaps:\n")

	for _, observation := range observations {
		count := "-"
		if observation.Count != nil {
			count = strconv.Itoa(*observation.Count)
		}

		fmt.Fprintf(output, "\n  Node: %s\n  CGUs: %s\n  Gap detected: %s\n  CGU monitoring finished: %s\n",
			observation.Node, strings.Join(observation.CGUs, ", "), reportTime(observation.GapDetectedAt),
			reportTime(observation.CGUFinishedAt))

		if observation.NodeUID != "" {
			fmt.Fprintf(output, "  Node UID: %s\n", observation.NodeUID)
		}

		before, after := observation.PreviousBoot, observation.CurrentBoot
		if before == "" {
			before = "-"
		}

		if after == "" {
			after = "-"
		}

		fmt.Fprintf(output, "  Checkpoints: %s -> %s\n  Boot IDs: %s -> %s\n",
			reportTime(observation.From), reportTime(observation.To), before, after)
		fmt.Fprintf(output, "  Journal-observed reboots: %s (%s)\n  Policy attribution: %s\n",
			count, observation.Status, observation.Attribution)

		if len(observation.BootIDs) > 0 {
			fmt.Fprintf(output, "  Observed boot IDs: %s\n", strings.Join(observation.BootIDs, ", "))
		}

		if len(observation.Reasons) > 0 {
			fmt.Fprintf(output, "  Gap reasons: %s\n", strings.Join(observation.Reasons, "; "))
		}

		if observation.Error != "" {
			fmt.Fprintf(output, "  Explanation: %s\n", observation.Error)
		}
	}
}

// writeCGUResults appends CGU statuses and any explanations to the human-readable report.
func writeCGUResults(output *strings.Builder, results []cguWatchResult) {
	output.WriteString("\nClusterGroupUpgrades:\n")

	if len(results) == 0 {
		output.WriteString("  None\n")
	}

	for _, result := range results {
		fmt.Fprintf(output, "  %s: %s\n", result.CGU, result.Status)

		if result.Reason != "" {
			fmt.Fprintf(output, "    Reason: %s\n", result.Reason)
		}

		if result.Message != "" {
			fmt.Fprintf(output, "    Message: %s\n", result.Message)
		}

		if result.Error != "" {
			fmt.Fprintf(output, "    Error: %s\n", result.Error)
		}
	}
}

// writeRebootObservations groups consecutive observations by CGU, policy and transition time.
func writeRebootObservations(output *strings.Builder, observations []RebootObservation) {
	output.WriteString("\nReboot observations:\n")

	if len(observations) == 0 {
		output.WriteString("  None\n")
	}

	for start := 0; start < len(observations); {
		end := start + 1
		first := observations[start]

		for end < len(observations) && observations[end].CGU == first.CGU &&
			observations[end].Policy == first.Policy && observations[end].PolicyObserved.Equal(first.PolicyObserved) &&
			sameObservationTime(observations[end].ObservationRecorded, first.ObservationRecorded) {
			end++
		}

		writeRebootObservationGroup(output, observations[start:end])
		start = end
	}
}

// writeRebootObservationGroup appends the node results for one observed policy transition.
// The supplied observations must be nonempty and share the same CGU, policy and transition time.
func writeRebootObservationGroup(output *strings.Builder, observations []RebootObservation) {
	first := observations[0]
	label, timestamp := observationTimestamp(first.PolicyObserved, first.ObservationRecorded)
	fmt.Fprintf(output, "\n  CGU: %s\n  Policy: %s\n  %s: %s\n", first.CGU, first.Policy, label, timestamp)

	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "    NODE\tREBOOTS IN INTERVAL\tREBOOTS SINCE BASELINE\tSTATUS\tCONFIDENCE\t"+
		"SNAPSHOT FROM\tSNAPSHOT TO\tDETAILS")

	for _, observation := range observations {
		count := "-"
		if observation.Count != nil {
			count = strconv.Itoa(*observation.Count)
		}

		sinceBaseline := "-"
		if observation.RebootsSinceBaseline != nil {
			sinceBaseline = strconv.Itoa(*observation.RebootsSinceBaseline)
		}

		details := observation.Error
		if observation.RebootsSinceBaselineError != "" {
			if details != "" {
				details += "; "
			}

			details += "Since-baseline count unavailable: " + observation.RebootsSinceBaselineError
		}

		if observation.RebootsAcrossPolicies != nil {
			if details != "" {
				details += "; "
			}

			details += fmt.Sprintf("Reboots across overlapping policies: %d", *observation.RebootsAcrossPolicies)
		}

		if len(observation.BootIDs) > 0 {
			if details != "" {
				details += "; "
			}

			details += "Boot IDs: " + strings.Join(observation.BootIDs, ", ")
		}

		fmt.Fprintf(writer, "    %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", observation.Node, count, sinceBaseline,
			strings.ToUpper(observation.Status), observation.Confidence, reportTime(observation.From),
			reportTime(observation.To), details)
	}

	// The underlying strings.Builder cannot return a write error.
	_ = writer.Flush()
}

// observationTimestamp distinguishes a policy transition from a synthetic observation recorded later.
func observationTimestamp(transition time.Time, recorded *time.Time) (string, string) {
	if recorded != nil {
		return "Observation recorded", reportTime(*recorded)
	}

	return "Transition observed", reportTime(transition)
}

// sameObservationTime reports whether two optional recorded timestamps refer to the same observation.
func sameObservationTime(first, second *time.Time) bool {
	if first == nil || second == nil {
		return first == nil && second == nil
	}

	return first.Equal(*second)
}

// reportTime formats a timestamp in UTC and returns a dash when no timestamp is available.
func reportTime(timestamp time.Time) string {
	if timestamp.IsZero() {
		return "-"
	}

	return timestamp.UTC().Format(time.RFC3339Nano)
}
