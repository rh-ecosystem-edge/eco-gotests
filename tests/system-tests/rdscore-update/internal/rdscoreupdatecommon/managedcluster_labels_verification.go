package rdscoreupdatecommon

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VerifyManagedClusterLabels applies and verifies configured label changes on the selected ManagedClusters.
// It uses the hub client and fails the current Ginkgo spec if configuration, updates, or verification fail.
func VerifyManagedClusterLabels(ctx SpecContext) {
	By("Checking the ManagedCluster label configuration")
	Expect(RDSCoreUpdateConfig).NotTo(BeNil(), "RDS Core update configuration must be available")
	Expect(RDSCoreUpdateConfig.ManagedClusters).NotTo(BeEmpty(), "Configure at least one ManagedCluster")
	Expect(len(RDSCoreUpdateConfig.LabelsToAdd)+len(RDSCoreUpdateConfig.LabelsToRemove)).To(BeNumerically(">", 0),
		"Configure at least one label to add or remove")

	changes := LabelChanges{Set: RDSCoreUpdateConfig.LabelsToAdd, Remove: RDSCoreUpdateConfig.LabelsToRemove}

	klog.Infof("Applying configured label changes to %d ManagedClusters", len(RDSCoreUpdateConfig.ManagedClusters))

	for _, clusterName := range RDSCoreUpdateConfig.ManagedClusters {
		By("Applying configured labels to ManagedCluster " + clusterName)
		Expect(UpdateManagedClusterLabels(ctx, HubAPIClient, clusterName, changes)).To(Succeed(),
			"Failed to update labels on ManagedCluster %s", clusterName)

		builder := ocm.NewManagedClusterBuilder(HubAPIClient, clusterName)
		Expect(builder.GetError()).NotTo(HaveOccurred(), "Failed to initialize ManagedCluster %s", clusterName)

		By("Verifying configured labels on ManagedCluster " + clusterName)
		Eventually(func(gomega Gomega) {
			requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()

			cluster := builder.GetDefinition().DeepCopy()
			gomega.Expect(builder.GetClient().Get(requestCtx, client.ObjectKey{Name: clusterName}, cluster)).To(Succeed(),
				"Failed to read ManagedCluster %s while verifying labels", clusterName)

			for key, value := range RDSCoreUpdateConfig.LabelsToAdd {
				gomega.Expect(cluster.GetLabels()).To(HaveKeyWithValue(key, value),
					"ManagedCluster %s does not have the requested value for label %q", clusterName, key)
			}

			for _, key := range RDSCoreUpdateConfig.LabelsToRemove {
				gomega.Expect(cluster.GetLabels()).NotTo(HaveKey(key),
					"ManagedCluster %s still has label %q", clusterName, key)
			}
		}).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(5*time.Second).
			Should(Succeed(), "Failed to verify labels on ManagedCluster %s", clusterName)

		klog.Infof("Verified configured label changes on ManagedCluster %q", clusterName)
	}
}
