//go:build unit_test

package ztpfwconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStopAfterPhaseValidation(t *testing.T) {
	cfg := ZTPFirmwareConfig{WorkerHostname: "worker", HubKubeconfig: "hub", GitUser: "user", GitToken: "test"}
	require.NoError(t, cfg.ValidateMandatory("revert"))

	for _, phase := range []string{"", "p1", "p2", "p3"} {
		cfg.StopAfterPhase = phase
		require.NoError(t, cfg.ValidateMandatory("apply"))
	}

	require.ErrorContains(t, cfg.ValidateMandatory("revert"), "only supported for apply")
	cfg.StopAfterPhase = "p4"
	require.ErrorContains(t, cfg.ValidateMandatory("apply"), "STOP_AFTER_PHASE")
}
