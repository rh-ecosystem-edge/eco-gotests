package upgrade_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ibguv1alpha1 "github.com/openshift-kni/cluster-group-upgrades-operator/pkg/api/imagebasedgroupupgrades/v1alpha1"
	lcabcv1 "github.com/openshift-kni/lifecycle-agent/api/backupcontent/v1"
	lcav1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/lca"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/internal/cnfclusterinfo"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/internal/cnfhelper"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/internal/cnfinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/upgrade-talm/internal/tsparams"
	goclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe(
	"Validating abort at IBU upgrade stage",
	Label(tsparams.LabelUpgradeAbortFlow), func() {
		var (
			originalBackupContent  *lcabcv1.BackupContent
			oadpConfigMap          *configmap.Builder
			originalManagedCluster *ocm.ManagedClusterBuilder
		)

		BeforeEach(func() {
			originalBackupContent = nil
			oadpConfigMap = nil
			originalManagedCluster = nil

			By("Ensuring the spoke IBU is Idle and ready for Prep")

			Expect(cnfhelper.EnsureSpokeReadyForNextIbgu()).To(Succeed(),
				"spoke IBU was not Idle with Prep in validNextStages before upgrade abort")

			By("Fetching target sno cluster name")

			err := cnfclusterinfo.PreUpgradeClusterInfo.SaveClusterInfo()
			Expect(err).ToNot(HaveOccurred(), "Failed to extract target sno cluster name")

			tsparams.TargetSnoClusterName = cnfclusterinfo.PreUpgradeClusterInfo.Name
		})

		AfterEach(func() {
			// Attempt every cleanup before reporting failures.
			cleanupErr := cleanupIbgus()
			backupErr := restoreBackupConfiguration(originalBackupContent, oadpConfigMap)
			acmErr := restoreACMAutoImport(originalManagedCluster)

			Expect(errors.Join(cleanupErr, backupErr, acmErr)).To(Succeed())
		})

		// 69055 - Aborts an upgrade at IBU upgrade stage, before pivot.
		// A second Abort IBGU is required: the CRD does not allow appending
		// Abort after Prep+Upgrade. Delete the original IBGU before Abort
		// so the failed rollout cannot re-apply Upgrade during recovery.
		It("Aborts an upgrade at IBU upgrade stage", reportxml.ID("69055"), func() {
			By("Creating Prep-only IBGU")

			prepIbgu, err := cnfhelper.NewIbgu(tsparams.IbguName).
				WithPlan([]string{ibguv1alpha1.Prep}, 20, 20).
				Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create IBGU")

			By("Waiting until spoke IBU Prep completes")

			Expect(cnfhelper.WaitForSpokeIBU(cnfhelper.SpokePrepCompleted, 20*time.Minute)).To(Succeed(),
				"Prep did not complete on the spoke IBU")

			By("Waiting until hub Prep IBGU completes")

			Expect(cnfhelper.WaitForIbgu(prepIbgu, cnfhelper.IbguCompleted, 10*time.Minute)).To(Succeed(),
				"Prep IBGU did not complete")

			By("Waiting until Prep ManifestWorks are removed")

			Expect(cnfhelper.WaitForPrepManifestWorksDeleted(prepIbgu, 2*time.Minute)).To(Succeed(),
				"Prep ManifestWorks were not removed")

			// Inject the fault after Prep has copied the backup configuration
			// and before Upgrade starts the backup, preventing pivot before Abort.
			By("Injecting a backup fault on the spoke")

			var backupName string

			if cnfinittools.CNFConfig.IbguUseBackupContent {
				originalBackupContent = getFirstBackupContent(prepIbgu.Definition.Spec.IBUSpec.BackupContent)
				backupName = originalBackupContent.Name

				injectBackupContentFault(originalBackupContent.DeepCopy())
			} else {
				oadpConfigMap = getOADPConfigMap()
				backupName = tsparams.AbortBackupName

				injectOADPFault(oadpConfigMap)
			}

			// A failed Upgrade can leave ACM auto-import disabled on the managed cluster.
			originalManagedCluster, err = ocm.PullManagedCluster(
				cnfinittools.TargetHubAPIClient, tsparams.TargetSnoClusterName)
			Expect(err).ToNot(HaveOccurred(), "Failed to fetch managed cluster")

			By("Appending Upgrade to the existing IBGU")

			prepIbgu.Definition, err = prepIbgu.Get()
			Expect(err).ToNot(HaveOccurred(), "Failed to fetch Prep IBGU")

			prepIbgu.WithPlan([]string{ibguv1alpha1.Upgrade}, 20, 20)

			Expect(cnfinittools.TargetHubAPIClient.Update(context.TODO(), prepIbgu.Definition)).To(Succeed(),
				"Failed to append Upgrade to IBGU")

			By("Waiting until spoke IBU Upgrade fails")

			Expect(cnfhelper.WaitForSpokeIBU(
				cnfhelper.SpokeUpgradeFailed, 10*time.Minute)).To(Succeed(),
				"Upgrade did not fail after backup fault injection")

			By("Verifying the expected backup failure")

			spokeIBU, err := lca.PullImageBasedUpgrade(cnfinittools.TargetSNOAPIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to fetch spoke IBU")
			Expect(spokeIBU.Object).ToNot(BeNil())

			Expect(spokeIBU.Object.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", "UpgradeInProgress"),
				HaveField("Reason", "Failed"),
				HaveField("Message", SatisfyAll(
					ContainSubstring("backup"),
					ContainSubstring(backupName),
				)),
			)))

			By("Deleting original Prep+Upgrade IBGU")

			Expect(cnfhelper.DeleteIbgus(tsparams.IbguName)).To(Succeed(),
				"Failed to delete original IBGU before Abort")

			upgradeCguName := tsparams.IbguName + "-upgrade-1"
			upgradeCgu := cgu.NewCguBuilder(
				cnfinittools.TargetHubAPIClient, upgradeCguName, cnfhelper.IbguNamespace, 20)
			Expect(upgradeCgu.WaitUntilDeleted(2*time.Minute)).To(Succeed(), "Upgrade CGU was not removed")

			Expect(cnfhelper.WaitForCguManifestWorksDeleted(
				upgradeCguName, cnfhelper.IbguNamespace, 2*time.Minute,
			)).To(Succeed(), "Upgrade ManifestWorks were not removed")

			By("Creating abort IBGU")

			Expect(spokeIBU.Object.Status.ValidNextStages).
				To(ContainElement(lcav1.Stages.Idle), "Abort is not allowed")

			abortIbgu, err := cnfhelper.NewIbgu(tsparams.AbortIbguName).
				WithPlan([]string{ibguv1alpha1.Abort}, 20, 20).
				Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create abort IBGU")

			By("Waiting until spoke IBU returns to Idle")

			Expect(cnfhelper.WaitForSpokeIBU(cnfhelper.SpokeIdle, 10*time.Minute)).To(Succeed(),
				"spoke IBU did not return to Idle after Abort")

			By("Waiting until abort IBGU completes")

			Expect(cnfhelper.WaitForIbgu(abortIbgu, cnfhelper.IbguCompleted, 10*time.Minute)).To(Succeed(),
				"Abort IBGU did not complete")

			By("Waiting until the spoke is healthy after upgrade abort")

			Expect(cnfhelper.WaitUntilHealthy(cnfhelper.DefaultHealthTimeout)).To(Succeed(),
				"spoke cluster was not healthy after upgrade abort")
		})
	})

// getFirstBackupContent fetches the first spoke BackupContent referenced by the Prep IBGU.
func getFirstBackupContent(backups []lcav1.BackupContentRef) *lcabcv1.BackupContent {
	Expect(backups).ToNot(BeEmpty(), "Prep IBGU has no BackupContent references")

	Expect(cnfinittools.TargetSNOAPIClient.AttachScheme(lcabcv1.AddToScheme)).To(Succeed())

	// Use the first reference to avoid relying on environment-specific backup names.
	backupContent := &lcabcv1.BackupContent{}
	Expect(cnfinittools.TargetSNOAPIClient.Get(context.TODO(),
		goclient.ObjectKey{
			Name:      backups[0].Name,
			Namespace: lcav1.DefaultNamespace,
		}, backupContent)).To(Succeed(), "Failed to fetch spoke BackupContent")

	return backupContent
}

// injectBackupContentFault adds a nonexistent namespace to the referenced spoke BackupContent.
func injectBackupContentFault(backupContent *lcabcv1.BackupContent) {
	// Add a valid namespaced resource for cluster-only backups so the missing namespace is the sole injected fault.
	if len(backupContent.Spec.NamespacedResources) == 0 {
		backupContent.Spec.NamespacedResources = []lcabcv1.ResourceSelector{
			{Kind: "configmaps"},
		}
	}

	backupContent.Spec.Namespaces = append(backupContent.Spec.Namespaces, tsparams.NonexistentNamespace)

	Expect(cnfinittools.TargetSNOAPIClient.Update(context.TODO(), backupContent)).To(Succeed(),
		"Failed to update spoke BackupContent")
}

// getOADPConfigMap fetches the spoke ConfigMap and checks that the fault key is available.
func getOADPConfigMap() *configmap.Builder {
	oadpConfigMap, err := configmap.Pull(
		cnfinittools.TargetSNOAPIClient,
		cnfinittools.CNFConfig.IbguOadpCmName,
		cnfinittools.CNFConfig.IbguOadpCmNamespace,
	)
	Expect(err).ToNot(HaveOccurred(), "Failed to fetch spoke OADP ConfigMap")
	Expect(oadpConfigMap).ToNot(BeNil())
	Expect(oadpConfigMap.Definition.Data).ToNot(BeEmpty(),
		"Expected OADP ConfigMap Data to contain Backup and Restore definitions")

	Expect(oadpConfigMap.Definition.Data).ToNot(HaveKey(tsparams.OADPFaultKey))

	return oadpConfigMap
}

// injectOADPFault adds a backup and restore pair for a nonexistent namespace to the spoke ConfigMap.
func injectOADPFault(oadpConfigMap *configmap.Builder) {
	oadpConfigMap.Definition.Data[tsparams.OADPFaultKey] = tsparams.AbortTestBackup

	_, err := oadpConfigMap.Update()
	Expect(err).ToNot(HaveOccurred(), "Failed to update spoke OADP ConfigMap")
}

// restoreACMAutoImport restores the original auto-import annotation on the managed cluster.
func restoreACMAutoImport(original *ocm.ManagedClusterBuilder) error {
	if original == nil {
		return nil
	}

	By("Restoring ACM auto-import")

	const annotation = "import.open-cluster-management.io/disable-auto-import"

	originalValue, annotationExisted := original.Object.Annotations[annotation]

	current, err := ocm.PullManagedCluster(
		cnfinittools.TargetHubAPIClient, original.Object.Name)
	if err != nil {
		return fmt.Errorf("failed to fetch managed cluster: %w", err)
	}

	if annotationExisted {
		if current.Definition.Annotations == nil {
			current.Definition.Annotations = make(map[string]string)
		}

		current.Definition.Annotations[annotation] = originalValue
	} else {
		delete(current.Definition.Annotations, annotation)
	}

	_, err = current.Update()
	if err != nil {
		return fmt.Errorf("failed to restore ACM auto-import: %w", err)
	}

	return nil
}

// restoreBackupConfiguration undoes the backup fault on the spoke.
func restoreBackupConfiguration(
	originalBackupContent *lcabcv1.BackupContent,
	oadpConfigMap *configmap.Builder,
) error {
	return errors.Join(
		restoreBackupContent(originalBackupContent),
		restoreOADPConfigMap(oadpConfigMap),
	)
}

// restoreBackupContent restores the original spoke BackupContent spec after fault injection.
func restoreBackupContent(original *lcabcv1.BackupContent) error {
	if original == nil {
		return nil
	}

	current := &lcabcv1.BackupContent{}

	err := cnfinittools.TargetSNOAPIClient.Get(context.TODO(),
		goclient.ObjectKey{
			Name:      original.Name,
			Namespace: original.Namespace,
		}, current)
	if err != nil {
		return fmt.Errorf("failed to fetch BackupContent: %w", err)
	}

	current.Spec = original.Spec

	err = cnfinittools.TargetSNOAPIClient.Update(context.TODO(), current)
	if err != nil {
		return fmt.Errorf("failed to restore BackupContent: %w", err)
	}

	return nil
}

// restoreOADPConfigMap removes the injected backup and restore pair from the spoke ConfigMap.
func restoreOADPConfigMap(oadpConfigMap *configmap.Builder) error {
	if oadpConfigMap == nil {
		return nil
	}

	current, err := configmap.Pull(
		cnfinittools.TargetSNOAPIClient,
		oadpConfigMap.Definition.Name,
		oadpConfigMap.Definition.Namespace,
	)
	if err != nil {
		return fmt.Errorf("failed to fetch OADP ConfigMap: %w", err)
	}

	delete(current.Definition.Data, tsparams.OADPFaultKey)

	_, err = current.Update()
	if err != nil {
		return fmt.Errorf("failed to remove injected backup: %w", err)
	}

	return nil
}
