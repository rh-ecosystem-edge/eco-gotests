package tests

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/hive"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	siteconfigv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/siteconfig/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/siteconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-hub/internal/rdscorehubparams"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-hub/internal/rdscorehubinittools"
)

const (
	// clusterRedeployTimeout bounds the full bare-metal reinstall and reprovision of the spoke, as
	// well as recreation of the ClusterInstance (which can lag while the prior one cleans up).
	clusterRedeployTimeout = 90 * time.Minute
	// clusterDetachTimeout bounds removal of the spoke's hub-side objects after the ClusterInstance
	// is deleted. Detaching only removes hub management and must be quick.
	clusterDetachTimeout = 30 * time.Minute
	// spokeHealthTimeout bounds how long to wait for all spoke nodes to be Ready.
	spokeHealthTimeout = 25 * time.Minute
)

// waitSpokeNodesReady polls until every spoke node reports Ready, equivalent to the rdscore
// WaitAllNodesAreReady health check (reimplemented here because Go's internal-package rule prevents
// importing rdscore/internal from this sibling suite).
func waitSpokeNodesReady() {
	Eventually(func() error {
		_, err := readySpokeNodeCount()

		return err
	}).WithTimeout(spokeHealthTimeout).WithPolling(15*time.Second).Should(Succeed(),
		"Some spoke nodes are not Ready")
}

// CNF-24973 validates the redeploy lifecycle of a running bare-metal MNO Telco Core spoke managed
// from the hub through a SiteConfig ClusterInstance and Argo CD.
var _ = Describe("RDS Core Hub - Cluster Redeploy",
	Label(rdscorehubparams.Label, rdscorehubparams.LabelClusterRedeploy), func() {
		var (
			clustersApp             *argocd.ApplicationBuilder
			originalSyncPolicy      *argocdtypes.SyncPolicy
			autoSyncPaused          bool
			clusterInstanceDeleted  bool
			allowReinstallsChanged  bool
			allowReinstallsExisted  bool
			originalAllowReinstalls string
			siteConfigNamespace     string
		)

		BeforeEach(func() {
			autoSyncPaused = false
			clusterInstanceDeleted = false
			allowReinstallsChanged = false
			originalSyncPolicy = nil

			Expect(HubAPIClient).ToNot(BeNil(),
				"Hub API client is not configured; set ECO_RDSCORE_HUB_KUBECONFIG")
			Expect(RDSCoreHubConfig).ToNot(BeNil(), "rdscore-hub configuration was not loaded")
			Expect(RDSCoreHubConfig.SpokeName).ToNot(BeEmpty(),
				"Spoke name is not set; set ECO_RDSCORE_HUB_SPOKE_NAME")

			var err error

			siteConfigNamespace, err = findSiteConfigOperatorConfigMapNamespace()
			Expect(err).ToNot(HaveOccurred(),
				"SiteConfig operator configuration must exist to enable the reinstall feature")

			clustersApp, err = argocd.PullApplication(
				HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
			Expect(err).ToNot(HaveOccurred(), "Failed to get clusters Argo CD application")

			// Tolerate a non-Synced start: an aborted reinstall can leave an immutable spec.reinstall
			// on the live ClusterInstance that GitOps cannot prune. This test deletes and recreates
			// the ClusterInstance, which clears such drift, so it requires Healthy but not Synced.
			if clustersApp.Object.Status.Sync.Status != argocdtypes.SyncStatusCodeSynced {
				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Clusters Argo CD application is not Synced at test start (status=%s); "+
						"recreating the ClusterInstance should resolve this.",
					clustersApp.Object.Status.Sync.Status)
			}

			Expect(string(clustersApp.Object.Status.Health.Status)).To(Equal("Healthy"),
				"Clusters Argo CD application must be Healthy before this test")

			if clustersApp.Definition.Spec.SyncPolicy != nil {
				originalSyncPolicy = clustersApp.Definition.Spec.SyncPolicy.DeepCopy()
			}
		})

		It("detaches and redeploys the running MNO spoke", reportxml.ID("91190"), func(ctx SpecContext) {
			// Register recovery in dependency order. Ginkgo executes these cleanups in reverse order.
			DeferCleanup(func() {
				if allowReinstallsChanged {
					Expect(restoreSiteConfigReinstalls(siteConfigNamespace, originalAllowReinstalls, allowReinstallsExisted)).
						To(Succeed(), "Failed to restore SiteConfig reinstall configuration")
				}
			})
			DeferCleanup(func() {
				if autoSyncPaused {
					Expect(setClustersSyncPolicy(originalSyncPolicy)).To(Succeed(),
						"Failed to restore clusters app sync policy")
				}
			})
			DeferCleanup(func() {
				// If the test deleted the ClusterInstance but did not recreate it (a failure between
				// the two phases), recreate it so the spoke is not left permanently detached.
				if clusterInstanceDeleted {
					By("recreating the ClusterInstance left deleted by a failed redeploy")
					Expect(syncClustersApplication(clusterRedeployTimeout)).To(Succeed(),
						"Failed to recreate the ClusterInstance during cleanup")
				}
			})

			By("checking the spoke is a multi-node cluster and recording its baseline")

			originalNodeCount, err := readySpokeNodeCount()
			Expect(err).ToNot(HaveOccurred(), "Spoke nodes are not all Ready")

			if originalNodeCount < 2 {
				Skip("CNF-24973 applies only to a multi-node spoke")
			}

			originalVersion, err := spokeOCPVersion(APIClient)
			Expect(err).ToNot(HaveOccurred(), "Spoke API is unavailable")
			waitSpokeNodesReady()

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Baseline recorded for spoke %q: OCP version %s, %d nodes Ready",
				RDSCoreHubConfig.SpokeName, originalVersion, originalNodeCount)

			By("checking the ClusterInstance is provisioned on the hub")

			clusterInstance, err := siteconfig.PullClusterInstance(
				HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
			Expect(err).ToNot(HaveOccurred(), "Failed to find spoke ClusterInstance")
			_, err = clusterInstance.WaitForCondition(metav1.Condition{
				Type: string(siteconfigv1alpha1.ClusterProvisioned), Reason: string(siteconfigv1alpha1.Completed),
			}, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Spoke ClusterInstance is not provisioned")

			By("checking the spoke uses bare-metal hosts")

			hosts, err := bmh.List(HubAPIClient, RDSCoreHubConfig.SpokeName)
			Expect(err).ToNot(HaveOccurred(), "Failed to list spoke BareMetalHosts")
			Expect(hosts).ToNot(BeEmpty(), "CNF-24973 requires bare-metal hosts")

			clusterDeployment, err := hive.PullClusterDeployment(
				HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
			Expect(err).ToNot(HaveOccurred(), "Failed to find spoke ClusterDeployment")

			originalClusterID := clusterDeployment.Object.Spec.ClusterMetadata.ClusterID
			originalInfraID := clusterDeployment.Object.Spec.ClusterMetadata.InfraID

			Expect(originalClusterID).ToNot(BeEmpty(), "ClusterDeployment has no cluster ID")
			Expect(originalInfraID).ToNot(BeEmpty(), "ClusterDeployment has no infra ID")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Baseline ClusterDeployment identity: ClusterID=%s InfraID=%s", originalClusterID, originalInfraID)

			managedCluster, err := ocm.PullManagedCluster(HubAPIClient, RDSCoreHubConfig.SpokeName)
			Expect(err).ToNot(HaveOccurred(), "Failed to find the spoke ManagedCluster")
			_, err = managedCluster.WaitForCondition(metav1.Condition{
				Type: "ManagedClusterConditionAvailable", Status: metav1.ConditionTrue,
			}, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Spoke ManagedCluster is not Available before the redeploy")

			By("enabling the SiteConfig reinstall feature")

			originalAllowReinstalls, allowReinstallsExisted, allowReinstallsChanged, err =
				enableSiteConfigReinstalls(siteConfigNamespace)
			Expect(err).ToNot(HaveOccurred(), "Failed to enable SiteConfig reinstallation")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"SiteConfig reinstall feature enabled in namespace %q (original allowReinstalls=%q, changed=%t)",
				siteConfigNamespace, originalAllowReinstalls, allowReinstallsChanged)

			// Phase 1: detach the spoke by deleting its ClusterInstance and confirm it keeps running.
			By("pausing automated sync so Argo CD does not immediately recreate the deleted ClusterInstance")

			if clustersApp.Definition.Spec.SyncPolicy != nil &&
				clustersApp.Definition.Spec.SyncPolicy.Automated != nil {
				pausedPolicy := clustersApp.Definition.Spec.SyncPolicy.DeepCopy()
				pausedPolicy.Automated = nil
				autoSyncPaused = true

				Expect(setClustersSyncPolicy(pausedPolicy)).To(Succeed(), "Failed to pause clusters app auto-sync")
			}

			By("deleting the ClusterInstance to detach the spoke from the hub")

			clusterInstanceDeleted = true

			Expect(deleteSpokeClusterInstance(clusterDetachTimeout)).To(Succeed(),
				"Failed to delete the spoke ClusterInstance")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"ClusterInstance %q deleted; waiting for the spoke to detach from the hub", RDSCoreHubConfig.SpokeName)

			By("confirming the ManagedCluster is removed (spoke detached from the hub)")
			Expect(waitForManagedCluster(RDSCoreHubConfig.SpokeName, false, clusterDetachTimeout)).To(Succeed(),
				"ManagedCluster was not removed after the ClusterInstance was deleted")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Spoke %q detached: ManagedCluster removed from the hub", RDSCoreHubConfig.SpokeName)

			By("confirming the spoke keeps running and healthy while detached")

			detachedVersion, err := spokeOCPVersion(APIClient)
			Expect(err).ToNot(HaveOccurred(),
				"Spoke API is unavailable after the ClusterInstance was deleted; the cluster did not stay running")
			Expect(detachedVersion).To(Equal(originalVersion),
				"Spoke version changed after the ClusterInstance was deleted")

			detachedNodeCount, err := readySpokeNodeCount()
			Expect(err).ToNot(HaveOccurred(), "Spoke nodes are not all Ready while detached")
			Expect(detachedNodeCount).To(Equal(originalNodeCount),
				"Spoke node count changed after the ClusterInstance was deleted")
			waitSpokeNodesReady()

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Spoke still operational while detached: OCP version %s, %d nodes Ready",
				detachedVersion, detachedNodeCount)

			// Phase 2: recreate the ClusterInstance to redeploy the spoke from scratch.
			By("recreating the ClusterInstance to redeploy the spoke from scratch")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Recreating ClusterInstance %q via Argo CD; waiting for reinstall and re-attach (up to %s)",
				RDSCoreHubConfig.SpokeName, clusterRedeployTimeout)
			Expect(syncClustersApplication(clusterRedeployTimeout)).To(Succeed(),
				"Failed to recreate the ClusterInstance and redeploy the spoke")

			clusterInstanceDeleted = false

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Spoke %q reinstalled and reattached (ManagedCluster Available)", RDSCoreHubConfig.SpokeName)

			By("refreshing the spoke API client after the redeploy")
			Expect(refreshSpokeAPIClientFromClusterDeployment()).To(Succeed(),
				"Failed to refresh spoke API client after the redeploy")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof("Spoke API client refreshed from the redeployed admin kubeconfig")

			By("confirming the spoke reattached and is healthy")
			waitSpokeNodesReady()

			redeployedVersion, err := spokeOCPVersion(APIClient)
			Expect(err).ToNot(HaveOccurred(), "Spoke API is unavailable after redeployment")
			Expect(redeployedVersion).To(Equal(originalVersion), "Spoke version changed after redeployment")

			redeployedNodeCount, err := readySpokeNodeCount()
			Expect(err).ToNot(HaveOccurred(), "Spoke nodes are not Ready after redeployment")
			Expect(redeployedNodeCount).To(Equal(originalNodeCount), "Spoke node count changed after redeployment")

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Spoke healthy after redeploy: OCP version %s, %d nodes Ready", redeployedVersion, redeployedNodeCount)

			clusterDeployment, err = hive.PullClusterDeployment(
				HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
			Expect(err).ToNot(HaveOccurred(), "Failed to find ClusterDeployment after redeployment")

			redeployedClusterID := clusterDeployment.Object.Spec.ClusterMetadata.ClusterID
			redeployedInfraID := clusterDeployment.Object.Spec.ClusterMetadata.InfraID

			// Per engineering (Ian Miller) and the upstream SiteConfig docs, an MNO reinstall produces
			// a new ClusterID/InfraID (identity is not preserved for MNO; same for TLS certs and the
			// kubeconfig). This is expected, so the IDs are logged for visibility but do not fail.
			// https://github.com/stolostron/siteconfig/blob/main/docs/reinstallation/README.md#cluster-identity-preservation
			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"CNF-24973 ClusterDeployment identity before/after redeployment: ClusterID %s -> %s, InfraID %s -> %s",
				originalClusterID, redeployedClusterID, originalInfraID, redeployedInfraID)

			By("restoring the clusters app automated sync policy")

			if autoSyncPaused {
				Expect(setClustersSyncPolicy(originalSyncPolicy)).To(Succeed(),
					"Failed to restore clusters app auto-sync")

				autoSyncPaused = false
			}
		})
	})
