//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/config"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/stretchr/testify/require"
)

// TestSpokeImageGapReadOnly uses a synthetic gap with real node inventories and never changes the spoke.
func TestSpokeImageGapReadOnly(t *testing.T) {
	if os.Getenv("ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS") != "true" {
		t.Skip("Set ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS=true to check the spoke")
	}

	spokePath := os.Getenv("ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE")
	require.NotEmpty(t, spokePath)

	spoke := clients.New(spokePath)
	require.NotNil(t, spoke)

	previousConfig := inittools.GeneralConfig
	inittools.GeneralConfig = &config.GeneralConfig{
		MCONamespace: "openshift-machine-config-operator", MCOConfigDaemonName: "machine-config-daemon",
		ReportsDirAbsPath: t.TempDir(),
	}
	t.Cleanup(func() { inittools.GeneralConfig = previousConfig })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	nodes, err := listSpokeNodes(ctx, spoke)
	require.NoError(t, err)

	monitor := startImageCacheMonitor(ctx, spoke, "spoke", nodes, true, nil)
	finished := false

	t.Cleanup(func() {
		if !finished {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanupCancel()

			monitor.finish(cleanupCtx)
		}
	})
	require.False(t, monitor.isIncomplete(), "image baselines must be complete")

	gap := policyTransition{
		CGU: "read-only/image-gap", Policy: "watch-gap", ObservedAt: time.Now().UTC(),
		Status: "gap", Reason: "synthetic read-only watch gap",
	}
	monitor.enqueue(gap)
	require.Eventually(t, func() bool {
		monitor.imageGaps.mutex.Lock()
		defer monitor.imageGaps.mutex.Unlock()

		return !monitor.imageGaps.running && len(monitor.imageGaps.requests) == 0
	}, 2*time.Minute, 200*time.Millisecond, "gap checkpoint must finish")

	monitor.imageGaps.finishCGU(gap.CGU)
	observations, notices, incomplete := monitor.finish(ctx)
	finished = true

	require.True(t, incomplete, "the synthetic policy observation remains incomplete")
	require.Len(t, observations, 2*len(nodes), "notices: %v", notices)
	require.Len(t, monitor.imageGaps.results, len(nodes))
	verifySpokeImageGapObservations(t, monitor.imageGaps.results)
}

// verifySpokeImageGapObservations checks the real node boundaries and all saved checkpoint files.
func verifySpokeImageGapObservations(t *testing.T, observations []ImageCacheGapObservation) {
	t.Helper()

	for _, observation := range observations {
		require.Equal(t, "observed", observation.Status, "node %s: %s", observation.Node, observation.Error)
		require.Equal(t, "unknown", observation.Attribution)
		require.Equal(t, "sampled", observation.Coverage)
		require.Equal(t, "observed", observation.Comparison.PinComparisonStatus)
		require.NotEmpty(t, observation.NodeUID)
		require.Equal(t, observation.NodeUID, observation.CurrentUID)
		require.False(t, observation.From.After(observation.GapDetectedAt))
		require.False(t, observation.ToStartedAt.Before(observation.CGUFinishedAt))
		require.GreaterOrEqual(t, len(observation.Samples), 3)

		for _, sample := range observation.Samples {
			require.Equal(t, "observed", sample.Status, "node %s: %s", observation.Node, sample.Error)
			require.NotEmpty(t, sample.SnapshotFile)
			require.FileExists(t, sample.SnapshotFile)
		}

		t.Logf("node %s: images %d -> %d, pinned %d -> %d, %d checkpoint files",
			observation.Node, *observation.Comparison.TotalBefore, *observation.Comparison.TotalAfter,
			*observation.Comparison.PinnedBefore, *observation.Comparison.PinnedAfter, len(observation.Samples))
	}
}
