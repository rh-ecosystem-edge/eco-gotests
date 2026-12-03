package tests

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterversion"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/helper"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/tsparams"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/upgradeinittools"
	"k8s.io/klog/v2"
)

var _ = Describe(
	"Core Cluster Upgrade",
	Ordered,
	ContinueOnFailure,
	Label(tsparams.LabelCoreUpgradeTestCases), func() {
		var (
			upgradeConfig      = upgradeinittools.UpgradeConfig
			managedClusterName string
		)

		BeforeAll(func() {
			By("Getting the managed cluster name from configuration")

			managedClusterName = upgradeConfig.ManagedClusterName
			Expect(managedClusterName).NotTo(BeEmpty(),
				"ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME must be set to the ManagedCluster to upgrade")

			By("Validating the upgrade target is configured")

			Expect(upgradeConfig.TargetVersion).NotTo(BeEmpty(), "target_version must be configured")
			Expect(upgradeConfig.VersionSuffix()).NotTo(BeEmpty(),
				"target_version %q is not in x.y.z form, so the policy names cannot be derived",
				upgradeConfig.TargetVersion)
			Expect(upgradeConfig.WorkerMcps).NotTo(BeEmpty(), "at least one worker MCP must be configured")
			Expect(upgradeConfig.WorkerPolicies).To(HaveLen(len(upgradeConfig.WorkerMcps)),
				"worker_policies and worker_mcps must be the same length, one policy unpauses each pool")

			By("Validating the cluster is managed by ACM")

			managedCluster, err := ocm.PullManagedCluster(upgradeinittools.HubAPIClient, managedClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster %s", managedClusterName)
			Expect(managedCluster.Exists()).To(BeTrue(), "Managed cluster %s does not exist", managedClusterName)

			By("Recording the pre-upgrade cluster version")

			if upgradeinittools.SpokeAPIClient == nil {
				klog.V(90).Info("No spoke API client configured, skipping the pre-upgrade version check")

				return
			}

			preUpgradeVersion, err := clusterversion.Pull(upgradeinittools.SpokeAPIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get the pre-upgrade cluster version")
			klog.V(90).Infof("Pre-upgrade cluster version: %s", preUpgradeVersion.Object.Status.Desired.Version)
		})

		// Pre-caching is optional. Select it with --label-filter='core-upgrade-precache' or skip
		// it with --label-filter='!core-upgrade-precache'.
		It("Pre-caches the target release payload", reportxml.ID("CNF-24965"),
			Label(tsparams.LabelPreCacheTestCases), func() {
				runUpgradePhase(managedClusterName,
					upgradeConfig.PrecacheCguName(),
					tsparams.UpgradePrecacheClusterLabel,
					upgradeConfig.PrecachePolicies())
			})

		It("Validates an automated Core cluster upgrade", reportxml.ID("CNF-24965"), func() {
			By("Upgrading the control plane")
			runUpgradePhase(managedClusterName,
				upgradeConfig.UpgradeCguName(),
				upgradeConfig.UpgradeVersionLabel(),
				upgradeConfig.UpgradePolicies())

			By("Verifying the control plane is upgraded and the workers are still paused")
			verifyControlPlaneUpgraded()

			// No blockingCRs on this phase: the control plane CGU is already complete by now,
			// so a blocking reference would only add a failure mode.
			By("Upgrading the worker nodes")
			runUpgradePhase(managedClusterName,
				upgradeConfig.UpgradeFinishCguName(),
				tsparams.UpgradeFinishClusterLabel,
				upgradeConfig.FinishPolicies())

			By("Verifying the worker pools are unpaused and updated")
			verifyWorkersUpgraded()
		})
	})

// runUpgradePhase drives one phase of the upgrade: label the cluster, create the CGU disabled,
// wait for TALM to validate it, then enable it and wait for completion.
func runUpgradePhase(managedClusterName, cguName, phaseLabel string, policies []string) {
	upgradeConfig := upgradeinittools.UpgradeConfig

	By("Labeling the managed cluster with " + phaseLabel)

	err := helper.AddClusterLabel(upgradeinittools.HubAPIClient, managedClusterName, phaseLabel)
	Expect(err).ToNot(HaveOccurred(), "Failed to label the managed cluster with %s", phaseLabel)

	By("Creating and validating CGU " + cguName)

	cguBuilder, err := helper.CreateValidatedCgu(upgradeinittools.HubAPIClient,
		cguName, upgradeConfig.CguNamespace, managedClusterName, phaseLabel, policies)
	Expect(err).ToNot(HaveOccurred(), "Failed to create and validate CGU %s", cguName)

	By("Enabling CGU " + cguName + " and waiting for it to complete")

	err = helper.EnableCguAndWait(cguBuilder, tsparams.CguCompletionTimeout)
	Expect(err).ToNot(HaveOccurred(), "CGU %s did not complete successfully", cguName)
}

// verifyControlPlaneUpgraded asserts the spoke reports the target version while the worker
// pools are still paused, i.e. the control plane upgraded without taking the workers with it.
func verifyControlPlaneUpgraded() {
	upgradeConfig := upgradeinittools.UpgradeConfig

	if upgradeinittools.SpokeAPIClient == nil {
		klog.V(90).Info("No spoke API client configured, relying on CGU completion alone")

		return
	}

	err := helper.VerifyClusterVersion(upgradeinittools.SpokeAPIClient, upgradeConfig.TargetVersion)
	Expect(err).ToNot(HaveOccurred(), "Control plane is not on the target version")

	err = helper.VerifyWorkerMcpsPaused(upgradeinittools.SpokeAPIClient, upgradeConfig.WorkerMcps, true)
	Expect(err).ToNot(HaveOccurred(), "Worker pools should still be paused after the control plane upgrade")
}

// verifyWorkersUpgraded asserts every worker pool is unpaused and updated, and that the
// cluster as a whole is available and no longer progressing.
func verifyWorkersUpgraded() {
	upgradeConfig := upgradeinittools.UpgradeConfig

	if upgradeinittools.SpokeAPIClient == nil {
		klog.V(90).Info("No spoke API client configured, relying on CGU completion alone")

		return
	}

	err := helper.VerifyWorkerMcpsPaused(upgradeinittools.SpokeAPIClient, upgradeConfig.WorkerMcps, false)
	Expect(err).ToNot(HaveOccurred(), "Worker pools should be unpaused after the finish CGU")

	err = helper.WaitForWorkerMcpsUpdated(
		upgradeinittools.SpokeAPIClient, upgradeConfig.WorkerMcps, tsparams.McpUpdatedTimeout)
	Expect(err).ToNot(HaveOccurred(), "Worker pools did not finish updating")

	err = helper.VerifyClusterVersion(upgradeinittools.SpokeAPIClient, upgradeConfig.TargetVersion)
	Expect(err).ToNot(HaveOccurred(), "Cluster is not on the target version")

	err = helper.VerifyClusterVersionSettled(upgradeinittools.SpokeAPIClient)
	Expect(err).ToNot(HaveOccurred(), "Cluster did not settle after the upgrade")
}
