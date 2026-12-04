//go:build unit_test

package processes

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidatePtpProcess(t *testing.T) {
	t.Parallel()

	assert.NoError(t, validatePtpProcess(Ptp4l))
	assert.NoError(t, validatePtpProcess(Phc2sys))
	assert.NoError(t, validatePtpProcess(Ts2phc))
	assert.NoError(t, validatePtpProcess(Gpsd))
	assert.NoError(t, validatePtpProcess(CloudEventProxy))
	assert.NoError(t, validatePtpProcess(Chronyd))
	assert.NoError(t, validatePtpProcess("chronyd"))
	assert.Error(t, validatePtpProcess("ptp4l; rm -rf /"))
	assert.Error(t, validatePtpProcess(""))
	assert.Error(t, validatePtpProcess("unknown"))
}

func TestClassifyPhc2sysSocketLookup(t *testing.T) {
	t.Parallel()

	t.Run("HA sockets", func(t *testing.T) {
		t.Parallel()

		useIndices, fallback, err := classifyPhc2sysSocketLookup([]string{"0", "1"}, nil)
		require.NoError(t, err)
		assert.False(t, fallback)
		assert.Equal(t, []string{"0", "1"}, useIndices)
	})

	t.Run("non-HA empty cmdline", func(t *testing.T) {
		t.Parallel()

		useIndices, fallback, err := classifyPhc2sysSocketLookup(nil, nil)
		require.NoError(t, err)
		assert.True(t, fallback)
		assert.Nil(t, useIndices)
	})

	t.Run("lookup failure does not fall back", func(t *testing.T) {
		t.Parallel()

		lookupErr := errors.New("failed to read phc2sys cmdline")
		useIndices, fallback, err := classifyPhc2sysSocketLookup(nil, lookupErr)
		require.ErrorIs(t, err, lookupErr)
		assert.False(t, fallback)
		assert.Nil(t, useIndices)
	})
}

func TestPtp4lSocketIndicesFromCmdline(t *testing.T) {
	t.Parallel()

	t.Run("HA phc2sys sockets", func(t *testing.T) {
		t.Parallel()

		cmdline := "phc2sys -a -r -z /var/run/ptp4l.0.socket -z /var/run/ptp4l.1.socket " +
			"-f /var/run/phc2sys.2.config"
		assert.Equal(t, []string{"0", "1"}, ptp4lSocketIndicesFromCmdline(cmdline))
	})

	t.Run("single socket still uses socket indices", func(t *testing.T) {
		t.Parallel()

		cmdline := "phc2sys -a -r -z /var/run/ptp4l.0.socket -f /var/run/phc2sys.0.config"
		assert.Equal(t, []string{"0"}, ptp4lSocketIndicesFromCmdline(cmdline))
	})

	t.Run("deduplicates repeated sockets", func(t *testing.T) {
		t.Parallel()

		cmdline := "-z /var/run/ptp4l.1.socket -z /var/run/ptp4l.1.socket -z /var/run/ptp4l.0.socket"
		assert.Equal(t, []string{"1", "0"}, ptp4lSocketIndicesFromCmdline(cmdline))
	})

	t.Run("no sockets indicates non-HA", func(t *testing.T) {
		t.Parallel()

		indices := ptp4lSocketIndicesFromCmdline("phc2sys -f /var/run/phc2sys.0.config")
		assert.Nil(t, indices)

		_, fallback, err := classifyPhc2sysSocketLookup(indices, nil)
		require.NoError(t, err)
		assert.True(t, fallback)
	})
}
