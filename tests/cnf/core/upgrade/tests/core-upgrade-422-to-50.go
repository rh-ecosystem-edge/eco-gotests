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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// validationTimeout bounds how long TALM gets to resolve the managed policies once
	// the phase label is applied and the policies propagate to the cluster namespace.
	validationTimeout = 10 * time.Minute
	// mcpUpdatedTimeout bounds the worker pool reaching Updated=True after being unpaused.
	mcpUpdatedTimeout = 60 * time.Minute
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

		// Pre-caching is optional and adds roughly 40 minutes plus ~40GB per node. It is a
		// separate spec so it can be selected or skipped with --label-filter.
		It("Pre-caches the target release payload", reportxml.ID("CNF-24965"),
			Label(tsparams.LabelCoreUpgradePrecache), func() {
				runCGU(
					managedClusterName,
					tsparams.CGUNames.Precache,
					tsparams.ManagedClusterLabels.UpgradePrecache,
					[]string{
						tsparams.PolicyNames.PrecacheControlplane50,
						tsparams.PolicyNames.PrecacheWorker50,
						tsparams.PolicyNames.PrecacheValidator50,
					},
				)
			})

		It("Validates automated upgrade from OCP 4.22 to 5.0", reportxml.ID("CNF-24965"), func() {
			By("Running the control plane upgrade CGU")
			startTime50 := time.Now()

			runCGU(
				managedClusterName,
				tsparams.CGUNames.Upgrade50,
				tsparams.ManagedClusterLabels.Upgrade50,
				[]string{
					tsparams.PolicyNames.Prep50,
					tsparams.PolicyNames.OCP50,
					tsparams.PolicyNames.OLM50,
					tsparams.PolicyNames.Validate50,
				},
			)

			duration50 := time.Since(startTime50)
			klog.V(90).Infof("5.0 control plane upgrade completed in %v", duration50)

			By("Verifying the control plane is on the target version with workers still paused")
			verifyControlPlaneUpgraded()

			By("Running the worker upgrade CGU")
			startTimeFinish := time.Now()

			// No blockingCRs on this one: the control plane CGU is already Completed by the
			// time we get here, so a blocking reference would only add a failure mode.
			runCGU(
				managedClusterName,
				tsparams.CGUNames.UpgradeFinish,
				tsparams.ManagedClusterLabels.UpgradeFinish,
				[]string{
					tsparams.PolicyNames.Workers1,
					tsparams.PolicyNames.PrecacheCleanup50,
				},
			)

			durationFinish := time.Since(startTimeFinish)
			klog.V(90).Infof("Worker upgrade completed in %v", durationFinish)

			By("Verifying the worker pool is unpaused and updated")
			verifyWorkersUpgraded()

			klog.V(90).Infof("Total upgrade time: %v (control plane %v, workers %v)",
				duration50+durationFinish, duration50, durationFinish)
		})
	})

// runCGU drives one phase of the upgrade end to end: label, create disabled, wait for TALM to
// validate, enable, wait for completion.
//
// The label must be applied BEFORE the CGU is created. TALM resolves managedPolicies by looking
// for policies propagated into the managed cluster's namespace, and the upgrade placements only
// select a cluster once it carries the phase label. Relying on actions.beforeEnable is not
// enough -- that does not fire until spec.enable flips to true, by which point TALM has already
// validated and reported NotAllManagedPoliciesExist.
func runCGU(managedClusterName, cguName, phaseLabel string, policies []string) {
	By("Labeling the managed cluster with " + phaseLabel)
	addClusterLabel(managedClusterName, phaseLabel)

	By("Creating CGU " + cguName + " in a disabled state")

	cguBuilder := cgu.NewCguBuilder(
		coreinittools.HubAPIClient,
		cguName,
		tsparams.DefaultCGUNamespace,
		tsparams.CGUMaxConcurrency).
		WithCluster(managedClusterName)

	for _, policy := range policies {
		cguBuilder = cguBuilder.WithManagedPolicy(policy)
	}

	cguBuilder.Definition.Spec.RemediationStrategy.Timeout = tsparams.CGUTimeoutMinutes
	cguBuilder.Definition.Spec.Enable = ptr.To(false)
	cguBuilder.Definition.Spec.Actions = v1alpha1.Actions{
		BeforeEnable: &v1alpha1.BeforeEnable{
			// Redundant given the label above, but keeps the CGU self-describing and is a
			// no-op when the label is already present.
			AddClusterLabels: map[string]string{phaseLabel: ""},
		},
		AfterCompletion: &v1alpha1.AfterCompletion{
			RemoveClusterLabels: []string{phaseLabel},
			DeleteObjects:       ptr.To(true),
		},
	}

	cguBuilder, err := cguBuilder.Create()
	Expect(err).ToNot(HaveOccurred(), "Failed to create CGU %s", cguName)

	By("Waiting for TALM to validate CGU " + cguName)
	// Asserted explicitly rather than enabling blind: a NotAllManagedPoliciesExist failure
	// here means the policies never reached the cluster namespace, which is a far clearer
	// signal than a CGU that enables and then sits doing nothing until it times out.
	_, err = cguBuilder.WaitForCondition(metav1.Condition{
		Type:   "Validated",
		Status: metav1.ConditionTrue,
	}, validationTimeout)
	Expect(err).ToNot(HaveOccurred(),
		"CGU %s was not validated; TALM could not resolve managed policies %v", cguName, policies)

	By("Enabling CGU " + cguName)
	cguBuilder.Definition.Spec.Enable = ptr.To(true)
	cguBuilder, err = cguBuilder.Update(true)
	Expect(err).ToNot(HaveOccurred(), "Failed to enable CGU %s", cguName)

	By("Waiting for CGU " + cguName + " to complete")
	cguBuilder, err = cguBuilder.WaitUntilComplete(time.Duration(tsparams.CGUTimeoutMinutes) * time.Minute)
	Expect(err).ToNot(HaveOccurred(), "CGU %s did not complete successfully", cguName)
	Expect(cguBuilder.Object.Status.Status.CompletedAt).NotTo(BeNil(),
		"CGU %s CompletedAt timestamp should be set", cguName)
}

// addClusterLabel adds a phase label to the ManagedCluster. TALM removes it again via
// actions.afterCompletion once the CGU finishes.
func addClusterLabel(managedClusterName, label string) {
	managedCluster, err := ocm.PullManagedCluster(coreinittools.HubAPIClient, managedClusterName)
	Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster %s", managedClusterName)

	if managedCluster.Definition.Labels == nil {
		managedCluster.Definition.Labels = map[string]string{}
	}

	managedCluster.Definition.Labels[label] = ""

	_, err = managedCluster.Update()
	Expect(err).ToNot(HaveOccurred(), "Failed to label cluster %s with %s", managedClusterName, label)
}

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

	// A paused pool can report Updated=True while a new rendered config sits pending, so
	// this is only meaningful once Paused is confirmed false above.
	err = workerMCP.WaitToBeInCondition(mcv1.MachineConfigPoolUpdated, corev1.ConditionTrue, mcpUpdatedTimeout)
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
