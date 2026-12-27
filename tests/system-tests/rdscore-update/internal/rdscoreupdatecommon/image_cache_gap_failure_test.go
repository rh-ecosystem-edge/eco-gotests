//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/config"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/stretchr/testify/require"
)

// TestImageGapFailurePolicy checks CGU results and persistence independently of incomplete observations.
func TestImageGapFailurePolicy(t *testing.T) {
	const (
		modeEnv      = "RDSCORE_IMAGE_GAP_FAILURE_MODE"
		directoryEnv = "RDSCORE_IMAGE_GAP_FAILURE_DIRECTORY"
	)

	if mode := os.Getenv(modeEnv); mode != "" {
		inittools.GeneralConfig = &config.GeneralConfig{ReportsDirAbsPath: os.Getenv(directoryEnv)}
		if mode == "report-error" {
			inittools.GeneralConfig.ReportsDirAbsPath = filepath.Join(os.Getenv(directoryEnv), "missing")
		}

		ginkgo.Describe("image gap failure policy", func() {
			ginkgo.It("honors incomplete image and reboot observations", func() {
				report := upgradeWorkflowReport{
					Cluster: "spoke", ImageCacheEnabled: true, ImageCacheIncomplete: true,
					CGUs:              []cguWatchResult{{CGU: "default/upgrade", Status: "succeeded"}},
					ImageCacheNotices: []string{"watch interrupted"},
					ImageCacheGaps: []ImageCacheGapObservation{{Node: "node-a", Status: "observed",
						Attribution: "unknown", Coverage: "sampled"}},
				}
				if mode == "reboot" {
					report.Observations = []RebootObservation{{
						CGU: "default/upgrade", Policy: "watch-gap", Node: "node-a", Status: "unknown",
					}}
				}

				if mode == "failed" {
					report.CGUs[0].Status = "failed"
				}

				var runErr error
				if mode == "workflow-error" {
					runErr = errors.New("CGU workflow failed")
				}

				reportAndVerifyUpgradeWorkflow(report, runErr,
					[]rdscoreupdateconfig.Upgrade{{Namespace: "default", Name: "upgrade"}})
			})
		})
		gomega.RegisterFailHandler(ginkgo.Fail)
		ginkgo.RunSpecs(t, "image gap failure policy")

		return
	}

	for _, mode := range []string{"warn", "reboot", "failed", "workflow-error", "report-error"} {
		t.Run(mode, func(t *testing.T) {
			directory := t.TempDir()

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImageGapFailurePolicy$")

			cmd.Env = append(os.Environ(), modeEnv+"="+mode, directoryEnv+"="+directory)
			output, err := cmd.CombinedOutput()

			if mode == "failed" {
				require.Error(t, err)
			} else {
				require.NoError(t, err, string(output))
			}

			if mode == "report-error" {
				require.Contains(t, string(output), "Could not write the CGU and reboot report")

				return
			}

			paths, err := filepath.Glob(filepath.Join(directory, "rdscore-update-reboots-*.json"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			data, err := os.ReadFile(paths[0])
			require.NoError(t, err)

			var report upgradeWorkflowReport
			require.NoError(t, json.Unmarshal(data, &report))
			require.True(t, report.ImageCacheIncomplete)
			require.Equal(t, "observed", report.ImageCacheGaps[0].Status)
			require.Equal(t, "unknown", report.ImageCacheGaps[0].Attribution)

			if mode == "reboot" {
				require.Equal(t, "unknown", report.Observations[0].Status)
			}
		})
	}
}
