//go:build unit_test

package upgradeconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNewUpgradeConfigDefaults checks default.yaml parses and populates every field the test
// relies on. A typo in a yaml key fails silently at runtime otherwise, leaving an empty value
// that only surfaces as a confusing policy-not-found error against a live hub.
func TestNewUpgradeConfigDefaults(t *testing.T) {
	upgradeConfig := NewUpgradeConfig()

	assert.NotNil(t, upgradeConfig)
	assert.Equal(t, "5.0.1", upgradeConfig.TargetVersion)
	assert.Equal(t, "core-upgrade", upgradeConfig.PolicyNamePrefix)
	assert.Equal(t, "ztp-policies", upgradeConfig.PoliciesNamespace)
	assert.Equal(t, "default", upgradeConfig.CguNamespace)
	assert.Equal(t, []string{"worker"}, upgradeConfig.WorkerMcps)
	assert.Equal(t, []string{"core-upgrade-workers-1"}, upgradeConfig.WorkerPolicies)

	// The test asserts this invariant too, but a broken default.yaml should fail here rather
	// than against a cluster.
	assert.Len(t, upgradeConfig.WorkerPolicies, len(upgradeConfig.WorkerMcps))
}

func TestVersionSuffix(t *testing.T) {
	testCases := []struct {
		targetVersion string
		expected      string
	}{
		{targetVersion: "5.0.1", expected: "5-0"},
		{targetVersion: "4.22.24", expected: "4-22"},
		{targetVersion: "5.1.0-rc.2", expected: "5-1"},
		{targetVersion: "5.0", expected: "5-0"},
		{targetVersion: "5", expected: ""},
		{targetVersion: "", expected: ""},
	}

	for _, testCase := range testCases {
		upgradeConfig := &UpgradeConfig{TargetVersion: testCase.targetVersion}
		assert.Equal(t, testCase.expected, upgradeConfig.VersionSuffix(),
			"target version %q", testCase.targetVersion)
	}
}

func TestDerivedNames(t *testing.T) {
	upgradeConfig := &UpgradeConfig{
		TargetVersion:    "5.0.1",
		PolicyNamePrefix: "core-upgrade",
		WorkerPolicies:   []string{"core-upgrade-workers-1", "core-upgrade-workers-2"},
	}

	assert.Equal(t, "core-upgrade-ocp-5-0", upgradeConfig.PolicyName("ocp"))
	assert.Equal(t, "upgrade-version-5-0", upgradeConfig.UpgradeVersionLabel())
	assert.Equal(t, "core-upgrade-5-0", upgradeConfig.UpgradeCguName())
	assert.Equal(t, "core-upgrade-precache", upgradeConfig.PrecacheCguName())
	assert.Equal(t, "core-upgrade-finish", upgradeConfig.UpgradeFinishCguName())

	assert.Equal(t, []string{
		"core-upgrade-prep-5-0",
		"core-upgrade-ocp-5-0",
		"core-upgrade-olm-5-0",
		"core-upgrade-validate-5-0",
	}, upgradeConfig.UpgradePolicies())

	assert.Equal(t, []string{
		"core-upgrade-precache-controlplane-5-0",
		"core-upgrade-precache-worker-5-0",
		"core-upgrade-precache-validator-5-0",
	}, upgradeConfig.PrecachePolicies())

	// Every worker policy, then the cleanup, and the configured slice is left untouched.
	assert.Equal(t, []string{
		"core-upgrade-workers-1",
		"core-upgrade-workers-2",
		"core-upgrade-precache-cleanup-5-0",
	}, upgradeConfig.FinishPolicies())
	assert.Equal(t, []string{"core-upgrade-workers-1", "core-upgrade-workers-2"}, upgradeConfig.WorkerPolicies)
}
