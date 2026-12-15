//go:build unit_test

package helper

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplitClusterTemplateName(t *testing.T) {
	t.Parallel()

	const formatError = "spec.templateName must use the required namespace~name format"

	tests := []struct {
		label         string
		reference     string
		wantNamespace string
		wantName      string
		wantError     string
	}{
		{label: "valid", reference: "ns~name", wantNamespace: "ns", wantName: "name"},
		{label: "missing separator", reference: "name", wantError: formatError},
		{label: "empty namespace", reference: "~name", wantError: formatError},
		{label: "empty name", reference: "ns~", wantError: formatError},
		{label: "extra separator", reference: "ns~name~extra", wantError: formatError},
		{label: "invalid namespace", reference: "ns.example~name", wantError: `invalid namespace "ns.example"`},
		{label: "invalid name", reference: "ns~Name", wantError: `invalid template name "Name"`},
	}

	for _, testCase := range tests {
		t.Run(testCase.label, func(t *testing.T) {
			t.Parallel()

			namespace, name, err := SplitClusterTemplateName(testCase.reference)
			if testCase.wantError != "" {
				assert.ErrorContains(t, err, testCase.wantError)
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, testCase.wantNamespace, namespace)
			assert.Equal(t, testCase.wantName, name)
		})
	}
}

func TestParseProvisioningRequestYAML(t *testing.T) {
	t.Parallel()

	valid := []byte("spec:\n  templateName: ns~name\n  templateParameters: {}\n")
	parsed, err := parseProvisioningRequestYAML(valid, "pr.yaml")

	if assert.NoError(t, err) {
		assert.Equal(t, "ns~name", parsed.Spec.TemplateName)
	}

	stale := []byte("spec:\n  templateName: name\n  templateParameters: {}\n")
	_, err = parseProvisioningRequestYAML(stale, "pr.yaml")
	assert.EqualError(t, err,
		"ProvisioningRequest from pr.yaml: spec.templateName must use the required namespace~name format")
}
