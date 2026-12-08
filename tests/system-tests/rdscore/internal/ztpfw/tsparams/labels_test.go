//go:build unit_test

package tsparams

import (
	"testing"

	"github.com/onsi/ginkgo/v2/types"
	"github.com/stretchr/testify/require"
)

func TestWithFirmwareOptIn(t *testing.T) {
	for _, testCase := range []struct {
		filter                  string
		ordinary, apply, revert bool
	}{
		{"", true, false, false},
		{"!ztpfw-apply", true, false, false},
		{"!(ztpfw-apply)", true, false, false},
		{"!(other || (ztpfw-revert))", true, false, false},
		{"ztpfw-apply", false, true, false},
		{"ztpfw-revert", false, false, true},
		{"ztpfirmware", false, true, true},
		{"ztpfirmware && !(ztpfw-apply)", false, false, true},
		{"!( !ZTPFW-APPLY )", false, true, false},
		{"ztpfw-apply,ztpfw-revert", false, true, true},
		{"storage || (rdscore && ztpfw-apply)", true, true, false},
		{"rdscore || ztpfw-apply-extra", true, false, false},
		{"rdscore || ztpfw-apply", true, false, false},
		{"rdscore || (other && ztpfw-apply)", true, false, false},
		{"/ztpfw-apply|storage/", true, false, false},
		{"tier: containsAny {storage,ztpfw-apply,other}", true, false, false},
	} {
		t.Run(testCase.filter, func(t *testing.T) {
			matches, err := types.ParseLabelFilter(WithFirmwareOptIn(testCase.filter))
			require.NoError(t, err)

			require.Equal(t, testCase.ordinary, matches([]string{"rdscore", "storage", "tier:storage"}), "ordinary spec")
			require.Equal(t, testCase.apply, matches([]string{"rdscore", LabelSuite, LabelApplyTests}), "apply spec")
			require.Equal(t, testCase.revert, matches([]string{"rdscore", LabelSuite, LabelRevertTests}), "revert spec")
		})
	}
}
