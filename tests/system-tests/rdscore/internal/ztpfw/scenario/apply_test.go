//go:build unit_test

package scenario

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyStartingValues(t *testing.T) {
	attrs := map[string]string{"ProcCStates": "Enabled", "ProcC1E": "Disabled"}
	require.NoError(t, checkPayloadChanges(attrs, map[string]string{"ProcCStates": "Disabled"}))
	require.ErrorContains(t, checkPayloadChanges(attrs, map[string]string{
		"ProcCStates": "Disabled", "ProcC1E": "Disabled",
	}), "ProcC1E is already")
	require.ErrorContains(t, checkPayloadChanges(attrs, map[string]string{"Missing": "Enabled"}), "Missing is missing")
}
