package tests

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openshift-kni/cluster-group-upgrades-operator/pkg/api/clustergroupupgrades/v1alpha1"
	configv1 "github.com/openshift/api/config/v1"
	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterversion"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/coreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/tsparams"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

const (
	// targetVersion is the release this upgrade lands on. 4.22.22 cannot reach 5.0.0 --
	// the published edges into it are 4.22.17-4.22.21 -- so the policies target 5.0.1,
	// which is a direct edge from 4.22.22 in fast-5.0.
	targetVersion = "5.0.1"
	// workerMCPName is the single default worker pool on this spoke. The telco-reference
	// design partitions workers into custom worker-1/2/3 pools; this cluster has neither.
	workerMCPName = "worker"
)

var _ = Describe(
	"Core Cluster Upgrade 4.22 to 5.0",
	Ordered,
	ContinueOnFailure,
	Label(tsparams.LabelCoreUpgrade422To50), func() {
		var managedClusterName string

		BeforeAll(func() {
			By("Getting managed cluster name from configuration")
			managedClusterName = coreinittools.ManagedClusterName
			Expect(managedClusterName).NotTo(BeEmpty(),
				"ECO_CNF_CORE_MANAGED_CLUSTER_NAME must be set to the ManagedCluster to upgrade")

			By("Validating the cluster is managed by ACM")
			managedCluster, err := ocm.PullManagedCluster(coreinittools.HubAPIClient, managedClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster %s", managedClusterName)
			Expect(managedCluster.Exists()).To(BeTrue(), "Managed cluster %s does not exist", managedClusterName)

			By("Recording pre-upgrade cluster version")

			if coreinittools.SpokeAPIClient == nil {
				klog.V(90).Info("No spoke API client configured, skipping pre-upgrade version check")

				return
			}

			preUpgradeVersion, err := clusterversion.Pull(coreinittools.SpokeAPIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get pre-upgrade cluster version")
			klog.V(90).Infof("Pre-upgrade cluster version: %s", preUpgradeVersion.Object.Status.Desired.Version)
		})

		It("Validates automated upgrade from OCP 4.22 to 5.0", reportxml.ID("CNF-24965"), func() {
			By("Creating the CGU for the 5.0 control plane upgrade")
			// TALM applies upgrade-version-5-0 before enabling and removes it afterwards, so
			// the test never edits ManagedCluster labels itself. The placements also select
			// on common=core, which the ClusterInstance sets permanently.
			cgu50 := cgu.NewCguBuilder(
				coreinittools.HubAPIClient,
				tsparams.CGUNames.Upgrade50,
				tsparams.DefaultCGUNamespace,
				tsparams.CGUMaxConcurrency).
				WithCluster(managedClusterName).
				WithManagedPolicy(tsparams.PolicyNames.Prep50).
				WithManagedPolicy(tsparams.PolicyNames.OCP50).
				WithManagedPolicy(tsparams.PolicyNames.OLM50).
				WithManagedPolicy(tsparams.PolicyNames.Validate50)

			cgu50.Definition.Spec.RemediationStrategy.Timeout = tsparams.CGUTimeoutMinutes
			cgu50.Definition.Spec.Enable = ptr.To(true)
			cgu50.Definition.Spec.Actions = v1alpha1.Actions{
				BeforeEnable: &v1alpha1.BeforeEnable{
					AddClusterLabels: map[string]string{tsparams.ManagedClusterLabels.Upgrade50: ""},
				},
				AfterCompletion: &v1alpha1.AfterCompletion{
					RemoveClusterLabels: []string{tsparams.ManagedClusterLabels.Upgrade50},
					DeleteObjects:       ptr.To(true),
				},
			}

			cgu50, err := cgu50.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create the 5.0 upgrade CGU")

			By("Waiting for the 5.0 control plane upgrade to complete")
			startTime50 := time.Now()

			cgu50, err = cgu50.WaitUntilComplete(time.Duration(tsparams.CGUTimeoutMinutes) * time.Minute)
			Expect(err).ToNot(HaveOccurred(), "The 5.0 upgrade CGU did not complete successfully")

			duration50 := time.Since(startTime50)
			klog.V(90).Infof("5.0 control plane upgrade completed in %v", duration50)

			Expect(cgu50.Object.Status.Status.CompletedAt).NotTo(BeNil(),
				"CGU CompletedAt timestamp should be set")

			By("Verifying the control plane is on the target version with workers still paused")
			verifyControlPlaneUpgraded()

			By("Creating the CGU for the worker node upgrade")
			cguFinish := cgu.NewCguBuilder(
				coreinittools.HubAPIClient,
				tsparams.CGUNames.UpgradeFinish,
				tsparams.DefaultCGUNamespace,
				tsparams.CGUMaxConcurrency).
				WithCluster(managedClusterName).
				WithManagedPolicy(tsparams.PolicyNames.Workers1).
				WithManagedPolicy(tsparams.PolicyNames.PrecacheCleanup50)

			cguFinish.Definition.Spec.RemediationStrategy.Timeout = tsparams.CGUTimeoutMinutes
			cguFinish.Definition.Spec.Enable = ptr.To(true)
			cguFinish.Definition.Spec.BlockingCRs = []v1alpha1.BlockingCR{{
				Name:      tsparams.CGUNames.Upgrade50,
				Namespace: tsparams.DefaultCGUNamespace,
			}}
			cguFinish.Definition.Spec.Actions = v1alpha1.Actions{
				BeforeEnable: &v1alpha1.BeforeEnable{
					AddClusterLabels: map[string]string{tsparams.ManagedClusterLabels.UpgradeFinish: ""},
				},
				AfterCompletion: &v1alpha1.AfterCompletion{
					RemoveClusterLabels: []string{tsparams.ManagedClusterLabels.UpgradeFinish},
					DeleteObjects:       ptr.To(true),
				},
			}

			cguFinish, err = cguFinish.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create the worker upgrade CGU")

			By("Waiting for the worker node upgrade to complete")
			startTimeFinish := time.Now()

			cguFinish, err = cguFinish.WaitUntilComplete(time.Duration(tsparams.CGUTimeoutMinutes) * time.Minute)
			Expect(err).ToNot(HaveOccurred(), "The worker upgrade CGU did not complete successfully")

			durationFinish := time.Since(startTimeFinish)
			klog.V(90).Infof("Worker upgrade completed in %v", durationFinish)

			Expect(cguFinish.Object.Status.Status.CompletedAt).NotTo(BeNil(),
				"CGU CompletedAt timestamp should be set")

			By("Verifying the worker pool is unpaused and updated")
			verifyWorkersUpgraded()

			klog.V(90).Infof("Total upgrade time: %v (control plane %v, workers %v)",
				duration50+durationFinish, duration50, durationFinish)
		})
	})

// verifyControlPlaneUpgraded asserts the spoke reports the target version and that the worker
// pool is still paused, i.e. the control plane upgraded without taking workers with it.
func verifyControlPlaneUpgraded() {
	if coreinittools.SpokeAPIClient == nil {
		klog.V(90).Info("No spoke API client configured, relying on CGU completion alone")

		return
	}

	clusterVersion, err := clusterversion.Pull(coreinittools.SpokeAPIClient)
	Expect(err).ToNot(HaveOccurred(), "Failed to get the post-upgrade cluster version")
	Expect(clusterVersion.Object.Status.Desired.Version).To(Equal(targetVersion),
		"Cluster should report the target version")

	workerMCP, err := mco.Pull(coreinittools.SpokeAPIClient, workerMCPName)
	Expect(err).ToNot(HaveOccurred(), "Failed to pull the %s MachineConfigPool", workerMCPName)
	Expect(workerMCP.Object.Spec.Paused).To(BeTrue(),
		"The %s pool should still be paused after the control plane upgrade", workerMCPName)
}

// verifyWorkersUpgraded asserts the worker pool is unpaused, finished updating and that the
// cluster as a whole is available and no longer progressing.
func verifyWorkersUpgraded() {
	if coreinittools.SpokeAPIClient == nil {
		klog.V(90).Info("No spoke API client configured, relying on CGU completion alone")

		return
	}

	workerMCP, err := mco.Pull(coreinittools.SpokeAPIClient, workerMCPName)
	Expect(err).ToNot(HaveOccurred(), "Failed to pull the %s MachineConfigPool", workerMCPName)
	Expect(workerMCP.Object.Spec.Paused).To(BeFalse(),
		"The %s pool should be unpaused after the finish CGU", workerMCPName)

	err = workerMCP.WaitToBeInCondition(
		mcv1.MachineConfigPoolUpdated, corev1.ConditionTrue, 30*time.Minute)
	Expect(err).ToNot(HaveOccurred(), "The %s pool did not reach Updated=True", workerMCPName)

	clusterVersion, err := clusterversion.Pull(coreinittools.SpokeAPIClient)
	Expect(err).ToNot(HaveOccurred(), "Failed to get the post-upgrade cluster version")
	Expect(clusterVersion.Object.Status.Desired.Version).To(Equal(targetVersion),
		"Cluster should report the target version")

	// Assert on the condition statuses, not merely that the conditions are present.
	Expect(clusterVersion.Object.Status.Conditions).To(ContainElement(SatisfyAll(
		HaveField("Type", configv1.OperatorAvailable),
		HaveField("Status", configv1.ConditionTrue),
	)), "Cluster should be Available=True")
	Expect(clusterVersion.Object.Status.Conditions).To(ContainElement(SatisfyAll(
		HaveField("Type", configv1.OperatorProgressing),
		HaveField("Status", configv1.ConditionFalse),
	)), "Cluster should be Progressing=False")
}
