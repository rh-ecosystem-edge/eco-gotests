//go:build unit_test

package processes

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPtp4lConfigSupport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		ptpVersion string
		wantError  bool
	}{
		{name: "version before config labels", ptpVersion: "4.19.0-0"},
		{name: "version with config labels", ptpVersion: "4.20.0-0", wantError: true},
		{name: "next version with config labels", ptpVersion: "4.21.0-0", wantError: true},
		{name: "version after config labels", ptpVersion: "4.22.0-0", wantError: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			gotConfig, err := GetPtp4lConfigByRelatedProcessIfSupported(nil, "node", testCase.ptpVersion, Ptp4l)
			if testCase.wantError {
				require.ErrorContains(t, err, "cannot get ptp4l config related to ptp4l itself")
			} else {
				require.NoError(t, err)
			}

			assert.Empty(t, gotConfig)
		})
	}
}
