package metrics

import (
	"context"
	"fmt"

	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
)

// GetRestartCount returns the total openshift_ptp_process_restart_count for a process on a node, summed over every
// config the counter is published for. A process the daemon has never restarted may not publish the counter at all,
// which reads as zero so the value can still serve as a baseline.
func GetRestartCount(
	ctx context.Context, client prometheusv1.API, nodeName string, process PtpProcess) (int64, error) {
	result, err := ExecuteQuery(ctx, client, ProcessRestartCountQuery{
		Node:    Equals(nodeName),
		Process: Equals(process),
	})
	if err != nil {
		return 0, fmt.Errorf("failed to query restart count of process %s on node %s: %w", process, nodeName, err)
	}

	var count int64

	for _, sample := range result {
		if sample != nil {
			count += convertSampleValueToInt64(sample.Value)
		}
	}

	return count, nil
}

// GetRestartCounts returns the restart count of each provided process on a node, as returned by [GetRestartCount].
func GetRestartCounts(
	ctx context.Context, client prometheusv1.API, nodeName string, processes ...PtpProcess,
) (map[PtpProcess]int64, error) {
	counts := make(map[PtpProcess]int64, len(processes))

	for _, process := range processes {
		count, err := GetRestartCount(ctx, client, nodeName, process)
		if err != nil {
			return nil, err
		}

		counts[process] = count
	}

	return counts, nil
}
