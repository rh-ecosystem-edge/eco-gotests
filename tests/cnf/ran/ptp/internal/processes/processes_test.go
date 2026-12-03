//go:build unit_test

package processes

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidatePtpProcess(t *testing.T) {
	t.Parallel()

	assert.NoError(t, validatePtpProcess(Ptp4l))
	assert.NoError(t, validatePtpProcess(Phc2sys))
	assert.NoError(t, validatePtpProcess(Ts2phc))
	assert.NoError(t, validatePtpProcess(Gpsd))
	assert.NoError(t, validatePtpProcess(CloudEventProxy))
	assert.Error(t, validatePtpProcess("ptp4l; rm -rf /"))
	assert.Error(t, validatePtpProcess(""))
	assert.Error(t, validatePtpProcess("unknown"))
}

func TestPtp4lSocketIndicesFromCmdline(t *testing.T) {
	t.Parallel()

	t.Run("HA phc2sys sockets", func(t *testing.T) {
		t.Parallel()

		cmdline := "phc2sys -a -r -z /var/run/ptp4l.0.socket -z /var/run/ptp4l.1.socket " +
			"-f /var/run/phc2sys.2.config"
		assert.Equal(t, []string{"0", "1"}, ptp4lSocketIndicesFromCmdline(cmdline))
	})

	t.Run("non-HA single socket", func(t *testing.T) {
		t.Parallel()

		cmdline := "phc2sys -a -r -z /var/run/ptp4l.0.socket -f /var/run/phc2sys.0.config"
		assert.Equal(t, []string{"0"}, ptp4lSocketIndicesFromCmdline(cmdline))
	})

	t.Run("deduplicates repeated sockets", func(t *testing.T) {
		t.Parallel()

		cmdline := "-z /var/run/ptp4l.1.socket -z /var/run/ptp4l.1.socket -z /var/run/ptp4l.0.socket"
		assert.Equal(t, []string{"1", "0"}, ptp4lSocketIndicesFromCmdline(cmdline))
	})

	t.Run("no sockets", func(t *testing.T) {
		t.Parallel()

		assert.Nil(t, ptp4lSocketIndicesFromCmdline("phc2sys -f /var/run/phc2sys.0.config"))
	})
}
