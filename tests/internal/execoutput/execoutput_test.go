//go:build unit_test

package execoutput

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeStripsANSIAndISOPrefix(t *testing.T) {
	t.Parallel()

	raw := "\x1b[1;31m2026-09-02T22:29:13.122647Z: driver: ice\n" +
		"version: 5.14.0-687.42.1.el9_8.x86_64+rt\n" +
		"firmware-version: 1.22 0x8001873d 1.3909.0\n" +
		"supports-register-dump: yes\nsup\x1b[0m\n" +
		"\x1b[1;31m2026-09-02T22:29:13.122701Z: ports-priv-flags: yes\n\x1b[0m\n"

	normalized := Normalize(raw)
	assert.True(t, hasTrimmedLine(normalized, "driver: ice"), "normalized output: %q", normalized)
	assert.True(t, hasTrimmedLine(normalized, "ports-priv-flags: yes"), "normalized output: %q", normalized)
	assert.NotContains(t, normalized, "\x1b")
	assert.NotContains(t, normalized, "2026-09-02T")
}

func TestNormalizeStripsCarriageReturns(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "119854\n120001\n", Normalize("119854\r\n120001\r\n"))
}

func TestLeadingPIDFromPgrepNoise(t *testing.T) {
	t.Parallel()

	raw := "\x1b[1;31m2026-08-29T22:47:25.064767Z: 119854 ptp4l -f /var/run/ptp4l.1.config\n"

	pid, ok := LeadingPID(raw)
	require.True(t, ok)
	assert.Equal(t, "119854", pid)
}

func TestLeadingPIDRejectsNonPID(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"ptp4l log noise", "", "0", "00 noise"} {
		_, found := LeadingPID(input)
		assert.False(t, found, "input %q", input)
	}
}

func TestLinesAsPIDsSkipsNonPIDLines(t *testing.T) {
	t.Parallel()

	raw := "\x1b[1;31m2026-08-29T22:47:25Z: 119854 ptp4l -f /var/run/ptp4l.1.config\n" +
		"ptp4l log noise\n" +
		"120001 ptp4l -f /var/run/ptp4l.0.config\n"

	pids := LinesAsPIDs(raw)
	assert.Equal(t, []string{"119854", "120001"}, pids)
}

func TestIsNumericPID(t *testing.T) {
	t.Parallel()

	assert.True(t, IsNumericPID("119854"))
	assert.True(t, IsNumericPID(" 42 "))
	assert.False(t, IsNumericPID(""))
	assert.False(t, IsNumericPID("0"))
	assert.False(t, IsNumericPID("00"))
	assert.False(t, IsNumericPID("119854 ptp4l"))
	assert.False(t, IsNumericPID("pid=119854"))
}

func hasTrimmedLine(output, want string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}

	return false
}
