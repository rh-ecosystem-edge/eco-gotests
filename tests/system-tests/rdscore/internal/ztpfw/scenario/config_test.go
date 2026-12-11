//go:build unit_test

package scenario

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
	"github.com/stretchr/testify/require"
)

// The fixture below is constructed directly instead of reloaded from the
// environment, so recovery settings exported in a developer's shell (for
// example ECO_RDSCORE_ZTPFW_PRE_APPLY_REVISION) cannot change the outcome.
func TestPartialConfigWithMissingHubClientFails(t *testing.T) {
	t.Setenv("ECO_RDSCORE_ZTPFW_WORKER_HOSTNAME", "worker")
	t.Setenv("ECO_RDSCORE_ZTPFW_PRE_APPLY_REVISION", "polluted-shell-value")

	original := ztpfwinittools.ZTPFWConfig

	t.Cleanup(func() { ztpfwinittools.ZTPFWConfig = original })

	fixture := &ztpfwconfig.ZTPFirmwareConfig{
		WorkerHostname: "worker",
		GitUser:        "user",
		GitToken:       "test",
	}
	ztpfwinittools.ZTPFWConfig = fixture

	configured, err := checkScenarioConfig("apply")
	require.True(t, configured)
	require.ErrorContains(t, err, "ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB")

	fixture.HubKubeconfig = "unreadable-kubeconfig"
	configured, err = checkScenarioConfig("apply")
	require.True(t, configured)
	require.ErrorContains(t, err, "could not initialize the hub client")
}
