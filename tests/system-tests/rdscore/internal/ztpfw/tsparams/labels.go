package tsparams

import (
	"regexp"
	"strings"
)

// Match Ginkgo operands, keeping /regexps/ and set operations with braced,
// comma-separated arguments intact. Boolean operators are left to Ginkgo.
var filterOperands = regexp.MustCompile(`(?i)/[^/]*/?|` +
	`[^&|!,()/]+?: +(?:containsAny|containsAll|consistsOf|isSubsetOf) +\{[^}]*\}|[^&|!,()/]+`)

// WithFirmwareOptIn keeps a firmware spec only if matching the user's filter
// depends on an exact firmware label. Non-firmware specs use the original filter.
func WithFirmwareOptIn(filter string) string {
	exclude := "!" + LabelSuite

	if strings.TrimSpace(filter) == "" {
		return exclude
	}

	// Ask Ginkgo the same question with the three firmware operands set to
	// false. If the spec still matches (e.g. the revert spec for !(apply)),
	// the user didn't need a firmware label to select it. Using Ginkgo for
	// both expressions preserves its precedence and nested negation rules.
	withoutFirmware := filterOperands.ReplaceAllStringFunc(filter, func(operand string) string {
		switch strings.ToLower(strings.TrimSpace(operand)) {
		case LabelSuite, LabelApplyTests, LabelRevertTests:
			return "(" + LabelSuite + " && !" + LabelSuite + ")"
		default:
			return operand
		}
	})
	if withoutFirmware != filter {
		exclude = "(" + exclude + " || !(" + withoutFirmware + "))"
	}

	return "(" + filter + ") && " + exclude
}
