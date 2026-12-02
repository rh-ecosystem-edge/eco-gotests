package tsparams

import "time"

const (
	// LabelSuite is the label for all the tests in this suite.
	LabelSuite = "core-upgrade"
	// LabelCoreUpgradeTestCases is the label for the core upgrade test cases.
	LabelCoreUpgradeTestCases = "core-upgrade-4-22-to-5-0"
	// LabelPreCacheTestCases is the label for the optional pre-caching test case. Pre-caching
	// adds roughly 40 minutes and ~40GB per node, so it is selectable rather than always-on.
	LabelPreCacheTestCases = "core-upgrade-precache"

	// ZtpPoliciesNamespace is the namespace the upgrade policies are generated into. The
	// telco-reference default is ztp-core-policies, but the oai-mano hub keeps its
	// ManagedClusterSetBinding in ztp-policies and a Placement selects nothing without one.
	ZtpPoliciesNamespace = "ztp-policies"
	// CguNamespace is the namespace the upgrade CGUs are created in.
	CguNamespace = "default"

	// TargetVersion is the release this upgrade lands on. 4.22.22 cannot reach 5.0.0, since
	// the published edges into it are 4.22.17-4.22.21, so the policies target 5.0.1, which is
	// a direct edge from 4.22.22 in the fast-5.0 channel.
	TargetVersion = "5.0.1"
	// WorkerMcpName is the single default worker pool on the spoke. The telco-reference design
	// partitions workers into custom worker-1/2/3 pools; this cluster uses neither.
	WorkerMcpName = "worker"

	// UpgradeVersionClusterLabel selects a cluster for the control plane upgrade policies.
	UpgradeVersionClusterLabel = "upgrade-version-5-0"
	// UpgradeFinishClusterLabel selects a cluster for the worker upgrade policies.
	UpgradeFinishClusterLabel = "upgrade-finish"
	// UpgradePrecacheClusterLabel selects a cluster for the pre-caching policies.
	UpgradePrecacheClusterLabel = "upgrade-precache"

	// PrepPolicyName pauses the worker MachineConfigPool ahead of the control plane upgrade.
	PrepPolicyName = "core-upgrade-prep-5-0"
	// OcpPolicyName drives the ClusterVersion to the target release.
	OcpPolicyName = "core-upgrade-ocp-5-0"
	// OlmPolicyName confirms the day-2 operator subscriptions are at their latest version.
	OlmPolicyName = "core-upgrade-olm-5-0"
	// ValidatePolicyName confirms every subscription on the cluster is at its latest version.
	ValidatePolicyName = "core-upgrade-validate-5-0"
	// WorkersPolicyName unpauses the worker MachineConfigPool and waits for it to update. The
	// telco-reference ships three of these, one per custom worker MCP; this spoke has one.
	WorkersPolicyName = "core-upgrade-workers-1"
	// PrecacheControlplanePolicyName pins the target release images on the control plane nodes.
	PrecacheControlplanePolicyName = "core-upgrade-precache-controlplane-5-0"
	// PrecacheWorkerPolicyName pins the target release images on the worker nodes.
	PrecacheWorkerPolicyName = "core-upgrade-precache-worker-5-0"
	// PrecacheValidatorPolicyName confirms pre-caching finished on every node.
	PrecacheValidatorPolicyName = "core-upgrade-precache-validator-5-0"
	// PrecacheCleanupPolicyName removes the PinnedImageSets once the upgrade is done.
	PrecacheCleanupPolicyName = "core-upgrade-precache-cleanup-5-0"

	// PrecacheCguName is the name of the pre-caching CGU.
	PrecacheCguName = "core-upgrade-precache"
	// UpgradeCguName is the name of the control plane upgrade CGU.
	UpgradeCguName = "core-upgrade-5-0"
	// UpgradeFinishCguName is the name of the worker upgrade CGU.
	UpgradeFinishCguName = "core-upgrade-finish"

	// CguMaxConcurrency is the number of clusters a CGU remediates at once.
	CguMaxConcurrency = 1
	// CguTimeoutMinutes is the TALM-side timeout for a CGU to complete, in minutes.
	CguTimeoutMinutes = 480
	// CguCompletionTimeout bounds how long the test waits for a CGU to complete.
	CguCompletionTimeout = 8 * time.Hour
	// CguValidationTimeout bounds how long TALM gets to resolve the managed policies once the
	// phase label is applied and the policies propagate to the managed cluster's namespace.
	CguValidationTimeout = 10 * time.Minute
	// McpUpdatedTimeout bounds the worker pool reaching Updated=True after being unpaused.
	McpUpdatedTimeout = 60 * time.Minute

	// ValidatedType is the CGU condition type reporting managed policy resolution.
	ValidatedType = "Validated"
)
