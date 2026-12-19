//go:build unit_test

package ztpfwconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreconfig"
	"github.com/stretchr/testify/require"
)

func TestAppliedPayloadFromCoreFile(t *testing.T) {
	const envKey = "ECO_RDSCORE_ZTPFW_PAYLOAD_APPLIED"

	configPath := filepath.Join(t.TempDir(), "rdscore.yaml")
	t.Setenv("ECO_RDS_CORE_CONFIG_FILE_PATH", configPath)
	t.Setenv(envKey, "")
	require.NoError(t, os.Unsetenv(envKey))

	load := func(content string) *ZTPFirmwareConfig {
		t.Helper()
		require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))

		core := rdscoreconfig.NewCoreConfig()
		require.NotNil(t, core)

		return NewZTPFirmwareConfig(core.ZTPFWPayloadApplied)
	}

	const file = "rdscore_ztpfw_payload_applied:\n  PowerProfile: \"Custom\"\n"

	payload, err := load(file).AppliedPayload()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"PowerProfile": "Custom"}, payload)

	for _, inherit := range []string{"{}", "rdscore_ztpfw_payload_applied:", "rdscore_ztpfw_payload_applied: null"} {
		payload, err = load(inherit).AppliedPayload()
		require.NoError(t, err)
		require.Equal(t, map[string]string{"ProcCStates": "Disabled", "ProcC1E": "Disabled"}, payload)
	}

	_, err = load("rdscore_ztpfw_payload_applied: {}").AppliedPayload()
	require.ErrorContains(t, err, "at least one")
	_, err = load("rdscore_ztpfw_payload_applied: {PowerProfile: ''}").AppliedPayload()
	require.ErrorContains(t, err, "non-empty")

	t.Setenv(envKey, `{"AnotherSetting":"On"}`)

	for _, content := range []string{file, "{}", "rdscore_ztpfw_payload_applied:"} {
		payload, err = load(content).AppliedPayload()
		require.NoError(t, err)
		require.Equal(t, map[string]string{"AnotherSetting": "On"}, payload)
	}

	t.Setenv(envKey, "{}")

	_, err = load(file).AppliedPayload()
	require.ErrorContains(t, err, "at least one")

	t.Setenv(envKey, "")

	_, err = load(file).AppliedPayload()
	require.ErrorContains(t, err, "invalid "+envKey+" JSON")
}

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
