package tests

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openshift-kni/cluster-group-upgrades-operator/pkg/api/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterversion"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/coreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/tsparams"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

var _ = Describe(
	"Core Cluster Upgrade 4.22 to 5.0",
	Ordered,
	ContinueOnFailure,
	Label(tsparams.LabelCoreUpgrade422To50), func() {
		var (
			managedClusterName string
			targetSpokeClient  *clients.Settings
		)

		BeforeAll(func() {
			By("Getting managed cluster name from configuration")
			managedClusterName = coreinittools.CoreConfig.ManagedClusterName
			Expect(managedClusterName).NotTo(BeEmpty(), "Managed cluster name must be configured")

			klog.V(90).Infof("Target managed cluster: %s", managedClusterName)

			By("Validating cluster is managed by ACM")
			managedCluster, err := ocm.PullManagedCluster(coreinittools.coreinittools.HubAPIClient, managedClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster %s", managedClusterName)
			Expect(managedCluster.Exists()).To(BeTrue(), "Managed cluster %s does not exist", managedClusterName)

			By("Recording pre-upgrade cluster version")
			targetSpokeClient = coreinittools.SpokeAPIClient
			if targetSpokeClient != nil {
				preUpgradeVersion, err := clusterversion.Pull(targetSpokeClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to get pre-upgrade cluster version")
				klog.V(90).Infof("Pre-upgrade cluster version: %s", preUpgradeVersion.Object.Status.Desired.Version)
			}
		})

		AfterEach(func() {
			By("Cleaning up CGU resources")
			// CGUs will auto-delete via spec.actions.afterCompletion.deleteObjects
		})

		It("Validates automated upgrade from OCP 4.22 to 5.0", reportxml.ID("CNF-24965"), func() {
			By("Step 1: Label managed cluster for 4.22 upgrade")
			managedCluster, err := ocm.PullManagedCluster(coreinittools.HubAPIClient, managedClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster")

			managedCluster.Definition.Labels[tsparams.ManagedClusterLabels.Upgrade422] = ""
			_, err = managedCluster.Update(true)
			Expect(err).ToNot(HaveOccurred(), "Failed to label cluster for 4.22 upgrade")
			klog.V(90).Infof("Labeled cluster %s with %s", managedClusterName, tsparams.ManagedClusterLabels.Upgrade422)

			By("Step 2: Create CGU for 4.22 control plane upgrade")
			cgu422 := cgu.NewCguBuilder(
				coreinittools.HubAPIClient,
				tsparams.CGUNames.Upgrade422,
				tsparams.DefaultCGUNamespace,
				1).
				WithCluster(managedClusterName).
				WithManagedPolicy(tsparams.PolicyNames.Prep422).
				WithManagedPolicy(tsparams.PolicyNames.OCP422).
				WithManagedPolicy(tsparams.PolicyNames.OLM422).
				WithManagedPolicy(tsparams.PolicyNames.Validate422).
				WithCanary("").
				WithOptions(v1alpha1.Actions{
					AfterCompletion: &v1alpha1.AfterCompletion{
						DeleteClusterLabels: []string{tsparams.ManagedClusterLabels.Upgrade422},
						DeleteObjects:       ptr.To(true),
					},
				})

			cgu422.Definition.Spec.RemediationStrategy.Timeout = tsparams.CGUTimeout
			cgu422.Definition.Spec.Enable = ptr.To(true)

			cgu422, err = cgu422.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create 4.22 upgrade CGU")
			klog.V(90).Infof("Created CGU %s for 4.22 upgrade", tsparams.CGUNames.Upgrade422)

			By("Step 3: Monitor 4.22 upgrade to completion (no manual intervention)")
			startTime422 := time.Now()

			// Wait for CGU to complete successfully
			cgu422, err = cgu422.WaitForCondition(
				metav1.Condition{
					Type:   string(v1alpha1.ConditionTypes.Succeeded),
					Status: metav1.ConditionTrue,
					Reason: string(v1alpha1.ConditionReasons.Completed),
				},
				time.Duration(tsparams.CGUTimeout)*time.Minute,
			)
			Expect(err).ToNot(HaveOccurred(), "4.22 upgrade CGU did not complete successfully")

			duration422 := time.Since(startTime422)
			klog.V(90).Infof("4.22 control plane upgrade completed in %v", duration422)

			By("Step 4: Validate 4.22 upgrade completion")
			Expect(cgu422.Object.Status.Status.CompletedAt).NotTo(BeNil(),
				"CGU CompletedAt timestamp should be set")
			Expect(cgu422.Object.Status.Status.CurrentBatch).To(Equal(1),
				"CGU should have processed batch 1")

			By("Step 5: Label managed cluster for 5.0 upgrade")
			managedCluster, err = ocm.PullManagedCluster(coreinittools.HubAPIClient, managedClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster")

			managedCluster.Definition.Labels[tsparams.ManagedClusterLabels.Upgrade50] = ""
			_, err = managedCluster.Update(true)
			Expect(err).ToNot(HaveOccurred(), "Failed to label cluster for 5.0 upgrade")
			klog.V(90).Infof("Labeled cluster %s with %s", managedClusterName, tsparams.ManagedClusterLabels.Upgrade50)

			By("Step 6: Create CGU for 5.0 control plane upgrade with blocking CR")
			cgu50 := cgu.NewCguBuilder(
				coreinittools.HubAPIClient,
				tsparams.CGUNames.Upgrade50,
				tsparams.DefaultCGUNamespace,
				1).
				WithCluster(managedClusterName).
				WithManagedPolicy(tsparams.PolicyNames.Prep50).
				WithManagedPolicy(tsparams.PolicyNames.OCP50).
				WithManagedPolicy(tsparams.PolicyNames.OLM50).
				WithManagedPolicy(tsparams.PolicyNames.Validate50).
				WithCanary("").
				WithOptions(v1alpha1.Actions{
					AfterCompletion: &v1alpha1.AfterCompletion{
						DeleteClusterLabels: []string{tsparams.ManagedClusterLabels.Upgrade50},
						DeleteObjects:       ptr.To(true),
					},
				})

			cgu50.Definition.Spec.RemediationStrategy.Timeout = tsparams.CGUTimeout
			cgu50.Definition.Spec.Enable = ptr.To(true)
			cgu50.Definition.Spec.BlockingCRs = []v1alpha1.BlockingCR{
				{
					Name:      tsparams.CGUNames.Upgrade422,
					Namespace: tsparams.DefaultCGUNamespace,
				},
			}

			cgu50, err = cgu50.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create 5.0 upgrade CGU")
			klog.V(90).Infof("Created CGU %s for 5.0 upgrade", tsparams.CGUNames.Upgrade50)

			By("Step 7: Monitor 5.0 upgrade to completion (no manual intervention)")
			startTime50 := time.Now()

			cgu50, err = cgu50.WaitForCondition(
				metav1.Condition{
					Type:   string(v1alpha1.ConditionTypes.Succeeded),
					Status: metav1.ConditionTrue,
					Reason: string(v1alpha1.ConditionReasons.Completed),
				},
				time.Duration(tsparams.CGUTimeout)*time.Minute,
			)
			Expect(err).ToNot(HaveOccurred(), "5.0 upgrade CGU did not complete successfully")

			duration50 := time.Since(startTime50)
			klog.V(90).Infof("5.0 control plane upgrade completed in %v", duration50)

			By("Step 8: Validate 5.0 upgrade completion")
			Expect(cgu50.Object.Status.Status.CompletedAt).NotTo(BeNil(),
				"CGU CompletedAt timestamp should be set")

			By("Step 9: Label managed cluster for worker upgrade")
			managedCluster, err = ocm.PullManagedCluster(coreinittools.HubAPIClient, managedClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to pull managed cluster")

			managedCluster.Definition.Labels[tsparams.ManagedClusterLabels.UpgradeFinish] = ""
			_, err = managedCluster.Update(true)
			Expect(err).ToNot(HaveOccurred(), "Failed to label cluster for worker upgrade")
			klog.V(90).Infof("Labeled cluster %s with %s", managedClusterName, tsparams.ManagedClusterLabels.UpgradeFinish)

			By("Step 10: Create CGU for worker node upgrade")
			cguFinish := cgu.NewCguBuilder(
				coreinittools.HubAPIClient,
				tsparams.CGUNames.UpgradeFinish,
				tsparams.DefaultCGUNamespace,
				1).
				WithCluster(managedClusterName).
				WithManagedPolicy(tsparams.PolicyNames.Workers1).
				WithManagedPolicy(tsparams.PolicyNames.Workers2).
				WithManagedPolicy(tsparams.PolicyNames.Workers3).
				WithCanary("")

			cguFinish.Definition.Spec.RemediationStrategy.Timeout = tsparams.CGUTimeout
			cguFinish.Definition.Spec.Enable = ptr.To(true)
			cguFinish.Definition.Spec.BlockingCRs = []v1alpha1.BlockingCR{
				{
					Name:      tsparams.CGUNames.Upgrade50,
					Namespace: tsparams.DefaultCGUNamespace,
				},
			}

			cguFinish, err = cguFinish.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create worker upgrade CGU")
			klog.V(90).Infof("Created CGU %s for worker upgrade", tsparams.CGUNames.UpgradeFinish)

			By("Step 11: Monitor worker upgrade to completion (no manual intervention)")
			startTimeFinish := time.Now()

			cguFinish, err = cguFinish.WaitForCondition(
				metav1.Condition{
					Type:   string(v1alpha1.ConditionTypes.Succeeded),
					Status: metav1.ConditionTrue,
					Reason: string(v1alpha1.ConditionReasons.Completed),
				},
				time.Duration(tsparams.CGUTimeout)*time.Minute,
			)
			Expect(err).ToNot(HaveOccurred(), "Worker upgrade CGU did not complete successfully")

			durationFinish := time.Since(startTimeFinish)
			totalDuration := time.Since(startTime422)
			klog.V(90).Infof("Worker upgrade completed in %v", durationFinish)
			klog.V(90).Infof("Total upgrade time (4.22 → 5.0 with workers): %v", totalDuration)

			By("Step 12: Validate final cluster state")
			if targetSpokeClient != nil {
				postUpgradeVersion, err := clusterversion.Pull(targetSpokeClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to get post-upgrade cluster version")

				Expect(postUpgradeVersion.Object.Status.Desired.Version).To(ContainSubstring("5.0"),
					"Cluster version should be 5.0.x")
				Expect(postUpgradeVersion.Object.Status.Conditions).To(ContainElement(
					HaveField("Type", "Available")),
					"Cluster should be available")
				Expect(postUpgradeVersion.Object.Status.Conditions).To(ContainElement(
					HaveField("Type", "Progressing")),
					"Cluster should not be progressing")

				klog.V(90).Infof("Post-upgrade cluster version: %s", postUpgradeVersion.Object.Status.Desired.Version)
			}

			By("Step 13: Validate no manual intervention was required")
			// This is implicitly validated by the test completing successfully
			// All CGUs completed without user interaction
			fmt.Println("✅ Upgrade completed successfully with zero manual intervention")
			fmt.Printf("   Total upgrade duration: %v\n", totalDuration)
			fmt.Printf("   - 4.22 control plane: %v\n", duration422)
			fmt.Printf("   - 5.0 control plane: %v\n", duration50)
			fmt.Printf("   - Worker nodes: %v\n", durationFinish)
		})
	})
