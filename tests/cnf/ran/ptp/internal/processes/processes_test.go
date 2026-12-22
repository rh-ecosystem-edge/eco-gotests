//go:build unit_test

package processes

import (
	"errors"
	"strings"
	"testing"
	"time"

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

//nolint:funlen // A table-driven test over the ps output shapes the daemon actually produces.
func TestParseProcessLine(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		line        string
		expectedOK  bool
		expectedKey string
		expectedPID string
		expectedAge time.Duration
	}{
		{
			name:        "ptp4l started directly",
			line:        "   4242      317 /usr/sbin/ptp4l -f /var/run/ptp4l.0.config -2 --summary_interval -4",
			expectedOK:  true,
			expectedKey: "ptp4l.0",
			expectedPID: "4242",
			expectedAge: 317 * time.Second,
		},
		{
			name: "ptp4l started through the chrt wrapper",
			line: "   4243      316 /bin/chrt -f 10 /usr/sbin/ptp4l -f /var/run/ptp4l.0.config " +
				"-2 --summary_interval -4",
			expectedOK:  true,
			expectedKey: "ptp4l.0",
			expectedPID: "4243",
			expectedAge: 316 * time.Second,
		},
		{
			name: "second ptp4l on a different config index",
			line: "   4244      315 /bin/chrt -f 10 /usr/sbin/ptp4l -f /var/run/ptp4l.1.config " +
				"-2 --summary_interval -4",
			expectedOK:  true,
			expectedKey: "ptp4l.1",
			expectedPID: "4244",
			expectedAge: 315 * time.Second,
		},
		{
			name: "multi-digit config index",
			line: "   4245      314 /bin/chrt -f 10 /usr/sbin/ptp4l -f /var/run/ptp4l.12.config " +
				"-2 --summary_interval -4",
			expectedOK:  true,
			expectedKey: "ptp4l.12",
			expectedPID: "4245",
			expectedAge: 314 * time.Second,
		},
		{
			name: "ts2phc through the chrt wrapper",
			line: "   4246      313 /bin/chrt -f 10 /usr/sbin/ts2phc -f /var/run/ts2phc.0.config " +
				"-s nmea -m",
			expectedOK:  true,
			expectedKey: "ts2phc.0",
			expectedPID: "4246",
			expectedAge: 313 * time.Second,
		},
		{
			name: "non-HA phc2sys keyed by its own config index",
			line: "   4247      312 /bin/chrt -f 10 /usr/sbin/phc2sys -a -r -rr -n 24 " +
				"-f /var/run/phc2sys.0.config",
			expectedOK:  true,
			expectedKey: "phc2sys.0",
			expectedPID: "4247",
			expectedAge: 312 * time.Second,
		},
		{
			// On HA nodes the first /var/run path on the phc2sys command line is a ptp4l socket, so the
			// key carries that socket's index rather than the phc2sys config index. That is still stable
			// across restarts, which is all the key is required to be.
			name: "HA phc2sys keyed by the first ptp4l socket index",
			line: "   4248      311 /bin/chrt -f 10 /usr/sbin/phc2sys -a -r -z /var/run/ptp4l.1.socket " +
				"-z /var/run/ptp4l.2.socket -f /var/run/phc2sys.0.config",
			expectedOK:  true,
			expectedKey: "phc2sys.1",
			expectedPID: "4248",
			expectedAge: 311 * time.Second,
		},
		{
			name:        "process with no config path falls back to the bare executable name",
			line:        "   4249      310 /usr/sbin/phc2sys -a -r",
			expectedOK:  true,
			expectedKey: "phc2sys",
			expectedPID: "4249",
			expectedAge: 310 * time.Second,
		},
		{
			name:        "zero age is still a usable entry",
			line:        "   4250        0 /usr/sbin/ptp4l -f /var/run/ptp4l.0.config",
			expectedOK:  true,
			expectedKey: "ptp4l.0",
			expectedPID: "4250",
			expectedAge: 0,
		},
		{
			name:       "process the daemon does not manage",
			line:       "   4251      309 /usr/sbin/gpsd -n -s 115200 /dev/gnss0",
			expectedOK: false,
		},
		{
			name:       "cloud-event-proxy is not daemon managed",
			line:       "   4252      308 /usr/local/bin/cloud-event-proxy --metrics-addr=:9091",
			expectedOK: false,
		},
		{
			name:       "chronyd is not daemon managed",
			line:       "   4253      307 /usr/sbin/chronyd -n -f /etc/chrony.conf",
			expectedOK: false,
		},
		{
			name:       "empty line",
			line:       "",
			expectedOK: false,
		},
		{
			name:       "whitespace only line",
			line:       "   \t  ",
			expectedOK: false,
		},
		{
			name:       "too few fields",
			line:       "   4254      306",
			expectedOK: false,
		},
		{
			name:       "non-numeric age",
			line:       "   4255    notanage /usr/sbin/ptp4l -f /var/run/ptp4l.0.config",
			expectedOK: false,
		},
		{
			name:       "exec output prefix noise",
			line:       `Defaulted container "linuxptp-daemon-container" out of: linuxptp-daemon-container, cloud-event-proxy`,
			expectedOK: false,
		},
		{
			name:       "ps header line",
			line:       "  PID ELAPSED COMMAND",
			expectedOK: false,
		},
		{
			// A process that merely references another process's config must not be mistaken for it.
			name:       "unmanaged process referencing a ptp4l config",
			line:       "   4256      305 /usr/bin/cat /var/run/ptp4l.0.config",
			expectedOK: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			key, process, matched := parseProcessLine(testCase.line)

			if !testCase.expectedOK {
				assert.False(t, matched)
				assert.Empty(t, key)
				assert.Equal(t, RunningProcess{}, process)

				return
			}

			require.True(t, matched)
			assert.Equal(t, testCase.expectedKey, key)
			assert.Equal(t, testCase.expectedPID, process.PID)
			assert.Equal(t, testCase.expectedAge, process.Age)
		})
	}
}

func TestMatchDaemonManagedProcess(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		args            string
		expectedProcess PtpProcess
		expectedOK      bool
	}{
		{
			name:            "absolute path to ptp4l",
			args:            "/usr/sbin/ptp4l -f /var/run/ptp4l.0.config",
			expectedProcess: Ptp4l,
			expectedOK:      true,
		},
		{
			name:            "bare executable name",
			args:            "ptp4l -f /var/run/ptp4l.0.config",
			expectedProcess: Ptp4l,
			expectedOK:      true,
		},
		{
			name:            "found past the chrt wrapper",
			args:            "/bin/chrt -f 10 /usr/sbin/ts2phc -f /var/run/ts2phc.0.config -s nmea",
			expectedProcess: Ts2phc,
			expectedOK:      true,
		},
		{
			name:            "phc2sys wins over a ptp4l socket argument",
			args:            "/usr/sbin/phc2sys -a -r -z /var/run/ptp4l.0.socket",
			expectedProcess: Phc2sys,
			expectedOK:      true,
		},
		{
			name:       "config and socket paths alone do not match",
			args:       "/usr/bin/cat /var/run/ptp4l.0.config /var/run/ptp4l.0.socket",
			expectedOK: false,
		},
		{
			name:       "gpsd is not daemon managed",
			args:       "/usr/sbin/gpsd -n /dev/gnss0",
			expectedOK: false,
		},
		{
			name:       "chronyd is not daemon managed",
			args:       "/usr/sbin/chronyd -n",
			expectedOK: false,
		},
		{
			name:       "cloud-event-proxy is not daemon managed",
			args:       "/usr/local/bin/cloud-event-proxy --metrics-addr=:9091",
			expectedOK: false,
		},
		{
			name:       "a name that merely contains a managed process name",
			args:       "/usr/sbin/ptp4lx -f /var/run/ptp4l.0.config",
			expectedOK: false,
		},
		{
			name:       "no arguments",
			args:       "",
			expectedOK: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			process, ok := matchDaemonManagedProcess(strings.Fields(testCase.args))

			assert.Equal(t, testCase.expectedOK, ok)
			assert.Equal(t, testCase.expectedProcess, process)
		})
	}
}

func TestNodeProcessesKeys(t *testing.T) {
	t.Parallel()

	t.Run("sorted", func(t *testing.T) {
		t.Parallel()

		nodeProcesses := NodeProcesses{
			"ts2phc.0":  {PID: "3", Age: time.Second},
			"ptp4l.1":   {PID: "2", Age: time.Second},
			"ptp4l.0":   {PID: "1", Age: time.Second},
			"phc2sys.0": {PID: "4", Age: time.Second},
		}

		assert.Equal(t, []string{"phc2sys.0", "ptp4l.0", "ptp4l.1", "ts2phc.0"}, nodeProcesses.Keys())
	})

	t.Run("empty", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, NodeProcesses{}.Keys())
	})
}
