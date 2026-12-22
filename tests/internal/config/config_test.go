//go:build unit_test

package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneralConfigGetJunitReportPath(t *testing.T) {
	t.Parallel()

	reportsDir := filepath.Join(t.TempDir(), "reports")
	cfg := GeneralConfig{ReportsDirAbsPath: reportsDir}
	tests := []struct {
		name         string
		input        string
		expectedFile string
	}{
		{name: "path with extension", input: "tests/system/test.go", expectedFile: "test_junit.xml"},
		{name: "without extension", input: "test", expectedFile: "test_junit.xml"},
		{name: "different basename", input: "tests/system/other.go", expectedFile: "other_junit.xml"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, filepath.Join(reportsDir, test.expectedFile), cfg.GetJunitReportPath(test.input))
		})
	}
}

func TestGeneralConfigGetReportPath(t *testing.T) {
	t.Parallel()

	reportsDir := filepath.Join(t.TempDir(), "reports")
	tests := []struct {
		name         string
		enableReport bool
		reportsDir   string
		expectedPath string
	}{
		{
			name:         "enabled",
			enableReport: true,
			reportsDir:   reportsDir,
			expectedPath: filepath.Join(reportsDir, "report_testrun.xml"),
		},
		{
			name:       "disabled",
			reportsDir: reportsDir,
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
	}{
		{
			name:            "enabled creates report directory",
			dumpFailedTests: true,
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
			if !test.dumpFailedTests {
				assert.Empty(t, location)
				assert.NoDirExists(t, reportsDir)

				return
			}

			require.DirExists(t, reportsDir)
			assert.Equal(t, filepath.Join(reportsDir, "failed_test"), location)
		})
	}
}
