package tsparams

import "time"

const (
	// LabelSuite is the label for all the tests in this suite.
	LabelSuite = "core-upgrade"
	// LabelCoreUpgradeTestCases is the label for the core upgrade test cases.
	LabelCoreUpgradeTestCases = "core-upgrade-tests"
	// LabelPreCacheTestCases is the label for the optional pre-caching test case. Pre-caching
	// adds roughly 40 minutes and ~40GB per node, so it is selectable rather than always-on.
	LabelPreCacheTestCases = "core-upgrade-precache"

	// UpgradeFinishClusterLabel selects a cluster for the worker upgrade policies. Unlike the
	// control plane label this carries no version, so it is a constant rather than derived.
	UpgradeFinishClusterLabel = "upgrade-finish"
	// UpgradePrecacheClusterLabel selects a cluster for the pre-caching policies.
	UpgradePrecacheClusterLabel = "upgrade-precache"

	// CguMaxConcurrency is the number of clusters a CGU remediates at once.
	CguMaxConcurrency = 1
	// CguTimeoutMinutes is the TALM-side timeout for a CGU to complete, in minutes.
	CguTimeoutMinutes = 480
	// CguCompletionTimeout bounds how long the test waits for a CGU to complete.
	CguCompletionTimeout = 8 * time.Hour
	// CguValidationTimeout bounds how long TALM gets to resolve the managed policies once the
	// phase label is applied and the policies propagate to the managed cluster's namespace.
	CguValidationTimeout = 10 * time.Minute
	// McpUpdatedTimeout bounds a worker pool reaching Updated=True after being unpaused.
	McpUpdatedTimeout = 60 * time.Minute

	// ValidatedType is the CGU condition type reporting managed policy resolution.
	ValidatedType = "Validated"
)
