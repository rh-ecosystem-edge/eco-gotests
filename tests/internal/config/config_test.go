//go:build unit_test

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneralConfigGetJunitReportPath(t *testing.T) {
	t.Parallel()

	cfg := GeneralConfig{ReportsDirAbsPath: "/tmp/reports"}

	assert.Equal(t, filepath.Join("/tmp/reports", "test_junit.xml"),
		cfg.GetJunitReportPath("tests/system/test.go"))
	assert.Equal(t, filepath.Join("/tmp/reports", "test_junit.xml"),
		cfg.GetJunitReportPath("test"))
}

func TestGeneralConfigGetReportPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		enableReport bool
		reportsDir   string
		expectedPath string
	}{
		{
			name:         "enabled",
			enableReport: true,
			reportsDir:   "/tmp/reports",
			expectedPath: filepath.Join("/tmp/reports", "report_testrun.xml"),
		},
		{
			name:       "disabled",
			reportsDir: "/tmp/reports",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := GeneralConfig{
				EnableReport:      test.enableReport,
				ReportsDirAbsPath: test.reportsDir,
			}

			assert.Equal(t, test.expectedPath, cfg.GetReportPath())
		})
	}
}

func TestGeneralConfigGetDumpFailedTestReportLocation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		dumpFailedTests bool
		expectsLocation bool
	}{
		{
			name:            "enabled creates report directory",
			dumpFailedTests: true,
			expectsLocation: true,
		},
		{
			name:            "disabled does not create report directory",
			dumpFailedTests: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			reportsDir := filepath.Join(t.TempDir(), "reports")
			cfg := GeneralConfig{
				DumpFailedTests:   test.dumpFailedTests,
				ReportsDirAbsPath: reportsDir,
			}

			location := cfg.GetDumpFailedTestReportLocation("tests/system/test.go")
			if !test.expectsLocation {
				assert.Empty(t, location)
				assert.NoDirExists(t, reportsDir)

				return
			}

			require.DirExists(t, reportsDir)
			assert.Equal(t, filepath.Join(reportsDir, "failed_test"), location)
			_, err := os.Stat(reportsDir)
			require.NoError(t, err)
		})
	}
}
