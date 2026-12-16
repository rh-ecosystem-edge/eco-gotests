//go:build unit_test

package consumer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefineSidecarContainerAPIVersionArg(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		ptpVersion string
		wantAPIArg bool
	}{
		{
			name:       "PTP 4.14 omits unsupported argument",
			ptpVersion: "4.14.18",
		},
		{
			name:       "PTP 4.15 omits unsupported argument",
			ptpVersion: "4.15.35",
		},
		{
			name:       "PTP 4.16 includes supported argument",
			ptpVersion: "4.16.0",
			wantAPIArg: true,
		},
		{
			name:       "PTP 4.16 pre-release includes supported argument",
			ptpVersion: "4.16.0-20240601.123456",
			wantAPIArg: true,
		},
		{
			name:       "later PTP version includes supported argument",
			ptpVersion: "v4.18.2",
			wantAPIArg: true,
		},
		{
			name:       "unavailable PTP version includes argument under legacy range behavior",
			wantAPIArg: true,
		},
		{
			name:       "whitespace PTP version includes argument under legacy range behavior",
			ptpVersion: "   ",
			wantAPIArg: true,
		},
		{
			name:       "malformed PTP version includes argument under legacy range behavior",
			ptpVersion: "not-a-version",
			wantAPIArg: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			container, err := defineSidecarContainer("worker-0.example.com", "proxy-image", testCase.ptpVersion)
			require.NoError(t, err)
			assert.Equal(t, testCase.wantAPIArg, containsArg(container.Args, "--api-version=1.0"))
		})
	}
}

func containsArg(args []string, target string) bool {
	for _, arg := range args {
		if arg == target {
			return true
		}
	}

	return false
}
