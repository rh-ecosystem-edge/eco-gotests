//go:build unit_test

package scenario

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRevertNeeds(t *testing.T) {
	original := map[string]string{"ProcCStates": "Enabled", "ProcC1E": "Enabled"}

	for _, testCase := range []struct {
		name                    string
		gitCStates, biosC1E     string
		restoreGit, scaleWorker bool
	}{
		{"Git changed before scale-out", "Disabled", "Enabled", true, false},
		{"only BIOS needs restoring", "Enabled", "Disabled", false, true},
		{"both need restoring", "Disabled", "Disabled", true, true},
		{"both already restored", "Enabled", "Enabled", false, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			declared := map[string]string{
				"ProcCStates": testCase.gitCStates, "ProcC1E": "Enabled", "BootMode": "Uefi",
			}
			bios := map[string]string{"ProcCStates": "Enabled", "ProcC1E": testCase.biosC1E}
			restoreGit, scaleWorker := revertNeeds(declared, bios, original)
			require.Equal(t, testCase.restoreGit, restoreGit, "restore Git")
			require.Equal(t, testCase.scaleWorker, scaleWorker, "cycle the worker")
		})
	}
}
