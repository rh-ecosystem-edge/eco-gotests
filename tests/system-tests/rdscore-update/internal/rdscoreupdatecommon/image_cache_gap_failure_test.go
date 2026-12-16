//go:build unit_test

package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/config"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/stretchr/testify/require"
)

// TestImageGapFailurePolicy checks actual Ginkgo results and saved reports for both image settings.
func TestImageGapFailurePolicy(t *testing.T) {
	const (
		modeEnv      = "RDSCORE_IMAGE_GAP_FAILURE_MODE"
		directoryEnv = "RDSCORE_IMAGE_GAP_FAILURE_DIRECTORY"
	)

	if mode := os.Getenv(modeEnv); mode != "" {
		inittools.GeneralConfig = &config.GeneralConfig{ReportsDirAbsPath: os.Getenv(directoryEnv)}

		ginkgo.Describe("image gap failure policy", func() {
			ginkgo.It("honors incomplete image and reboot observations", func() {
				report := upgradeWorkflowReport{
					Cluster: "spoke", ImageCacheEnabled: true, ImageCacheIncomplete: true,
					ImageCacheNotices: []string{"watch interrupted"},
					ImageCacheGaps: []ImageCacheGapObservation{{Node: "node-a", Status: "observed",
						Attribution: "unknown", Coverage: "sampled"}},
				}
				if mode == "reboot" {
					report.Observations = []RebootObservation{{
						CGU: "default/upgrade", Policy: "watch-gap", Node: "node-a", Status: "unknown",
					}}
				}

				reportAndVerifyUpgradeWorkflow(report, nil, mode == "strict")
			})
		})
		gomega.RegisterFailHandler(ginkgo.Fail)
		ginkgo.RunSpecs(t, "image gap failure policy")

		return
	}

	for _, mode := range []string{"warn", "strict", "reboot"} {
		t.Run(mode, func(t *testing.T) {
			directory := t.TempDir()

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImageGapFailurePolicy$")

			cmd.Env = append(os.Environ(), modeEnv+"="+mode, directoryEnv+"="+directory)
			output, err := cmd.CombinedOutput()

			switch mode {
			case "warn":
				require.NoError(t, err, string(output))
			case "strict":
				require.Error(t, err)
				require.Contains(t, string(output), "Image cache observations are incomplete")
			case "reboot":
				require.Error(t, err)
				require.Contains(t, string(output), "Reboot observation is incomplete")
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
		})
	}
}
