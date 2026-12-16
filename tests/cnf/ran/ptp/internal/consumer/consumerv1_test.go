//go:build unit_test

package consumer

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranparam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateV1ConsumerDeploymentUsesPTPVersion(t *testing.T) {
	originalConfig := raninittools.RANConfig.Spoke1Config
	raninittools.RANConfig.Spoke1Config = &ranconfig.Spoke1Config{
		Spoke1OCPVersion: "4.20.0",
		Spoke1OperatorVersions: map[ranparam.SpokeOperatorName]string{
			ranparam.PTP: "not-a-version",
		},
	}

	t.Cleanup(func() { raninittools.RANConfig.Spoke1Config = originalConfig })

	err := createV1ConsumerDeploymentOnNode(nil, "worker-0.example.com", &eventImages{cloudEventProxy: "proxy-image"})
	require.ErrorContains(t, err, "invalid PTP operator version")
}

func TestDefineSidecarContainerAPIVersionArg(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		ptpVersion string
		wantAPIArg bool
		wantError  bool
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
			name:      "unavailable PTP version returns an error",
			wantError: true,
		},
		{
			name:       "whitespace PTP version returns an error",
			ptpVersion: "   ",
			wantError:  true,
		},
		{
			name:       "malformed PTP version returns an error",
			ptpVersion: "not-a-version",
			wantError:  true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			container, err := defineSidecarContainer("worker-0.example.com", "proxy-image", testCase.ptpVersion)
			if testCase.wantError {
				require.Error(t, err)
				assert.Nil(t, container)

				return
			}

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
