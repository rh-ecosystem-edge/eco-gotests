//go:build unit_test

package daemonlogs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHardwareConfigHoldoverTimeoutMatcher(t *testing.T) {
	t.Parallel()

	matcher := HardwareConfigHoldoverTimeoutMatcher(180)
	hcFmt := "Using holdover parameters from HardwareConfig for clock 0xabc: " +
		"MaxInSpec=100ns, LocalMaxOffset=1500ns, Timeout=%s"
	pluginLine := "Using holdover parameters from profile/plugin for clock 0xabc: " +
		"MaxInSpec=100ns, LocalMaxOffset=1500ns, Timeout=180s"

	assert.True(t, matcher(fmt.Sprintf(hcFmt, "180s")))
	assert.False(t, matcher(fmt.Sprintf(hcFmt, "14400s")))
	assert.False(t, matcher(pluginLine))
	assert.False(t, matcher(fmt.Sprintf(hcFmt, "1800s")))
}

func TestHardwareConfigHoldoverTimeoutMatcherZeroUsesDaemonDefaultLog(t *testing.T) {
	t.Parallel()

	matcher := HardwareConfigHoldoverTimeoutMatcher(0)
	hcFmt := "Using holdover parameters from HardwareConfig for clock 0xabc: " +
		"MaxInSpec=100ns, LocalMaxOffset=500ns, Timeout=%s"
	pluginLine := "Using holdover parameters from profile/plugin for clock 0xabc: " +
		"MaxInSpec=100ns, LocalMaxOffset=500ns, Timeout=14400s"

	assert.True(t, matcher(fmt.Sprintf(hcFmt, "14400s")))
	assert.True(t, matcher(fmt.Sprintf(hcFmt, "60s")))
	assert.False(t, matcher(pluginLine))
}
