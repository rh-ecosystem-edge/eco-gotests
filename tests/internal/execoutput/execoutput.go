// Package execoutput normalizes stdout from remote exec so callers can parse command
// output without ANSI color codes or log timestamp prefixes. Primary consumers are
// linuxptp-daemon pod exec helpers; MCO/nsenter callers may use the same helpers.
package execoutput

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	// ansiEscapeRegex matches CSI sequences such as "\x1b[1;31m" or "\x1b[0m".
	ansiEscapeRegex = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	// isoLogPrefixRegex matches MCO-style line prefixes such as "2026-09-02T22:29:13.122647Z: ".
	isoLogPrefixRegex = regexp.MustCompile(`(?m)^\d{4}-\d{2}-\d{2}T[\d:.]+Z: `)
	// leadingPIDRegex matches a leading decimal PID token, optionally preceded by whitespace.
	leadingPIDRegex = regexp.MustCompile(`^\s*(\d+)\b`)
	// numericPIDRegex matches a whole-string decimal PID.
	numericPIDRegex = regexp.MustCompile(`^\d+$`)
)

// Normalize strips carriage returns, ANSI CSI sequences, and ISO-8601 log prefixes injected
// around remote exec stdout.
func Normalize(output string) string {
	output = strings.ReplaceAll(output, "\r", "")
	output = ansiEscapeRegex.ReplaceAllString(output, "")
	output = isoLogPrefixRegex.ReplaceAllString(output, "")

	return output
}

// LeadingPID returns the first non-zero decimal PID token on a line after normalization.
func LeadingPID(line string) (string, bool) {
	return leadingPID(Normalize(line))
}

func leadingPID(normalizedLine string) (string, bool) {
	line := strings.TrimSpace(normalizedLine)
	match := leadingPIDRegex.FindStringSubmatch(line)

	if len(match) < 2 {
		return "", false
	}

	pid := match[1]
	if !IsNumericPID(pid) {
		return "", false
	}

	return pid, true
}

// LinesAsPIDs extracts leading PIDs from each line of command output.
func LinesAsPIDs(output string) []string {
	normalized := Normalize(output)

	var pids []string

	for line := range strings.SplitSeq(normalized, "\n") {
		pid, ok := leadingPID(line)
		if !ok {
			continue
		}

		pids = append(pids, pid)
	}

	return pids
}

// IsNumericPID reports whether s is a non-zero decimal PID (rejects 0 and 00).
func IsNumericPID(pid string) bool {
	pid = strings.TrimSpace(pid)
	if !numericPIDRegex.MatchString(pid) {
		return false
	}

	n, err := strconv.ParseUint(pid, 10, 32)

	return err == nil && n > 0
}
