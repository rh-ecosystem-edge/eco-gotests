package tests

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/hive"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-hub/internal/rdscorehubparams"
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
	// hubPollInterval is the delay between hub API polls. A longer interval keeps the test log
	// readable during the multi-hour waits.
	hubPollInterval = 15 * time.Second
	// clustersAppSyncRetryInterval is the delay between Argo CD sync re-requests while the
	// ClusterInstance is being recreated.
	clustersAppSyncRetryInterval = time.Minute
	// spokeKubeconfigRefreshTimeout bounds the wait for the redeployed spoke admin kubeconfig to be
	// published and validate.
	spokeKubeconfigRefreshTimeout = 10 * time.Minute
	// cleanupLookupAttempts and cleanupLookupRetryDelay bound the retries of the cleanup-time
	// ClusterInstance presence lookup before the recovery decision is abandoned.
	cleanupLookupAttempts   = 3
	cleanupLookupRetryDelay = 10 * time.Second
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
// from the hub through a SiteConfig ClusterInstance and Argo CD. It is split into two test cases in
// the same suite so the default workflow executes and reports both: a detach test (removes hub
// management, leaving the spoke running) and a reinstall test (recreates the ClusterInstance and
// reprovisions the spoke). The container is Ordered so the default run detaches first and then
// reinstalls, recovering the spoke. Each test case carries its own label and can also run on its
// own: the reinstall test case deletes a still-existing ClusterInstance first (attached start) and
// also supports starting from a spoke a detach-only run left detached. A detach-only run
// deliberately leaves the spoke detached with automated sync paused.
var _ = Describe("RDS Core Hub - Cluster Redeploy", Ordered,
	Label(rdscorehubparams.Label, rdscorehubparams.LabelClusterRedeploy), func() {
		var (
			clustersApp             *argocd.ApplicationBuilder
			originalAutoSync        *argocdtypes.SyncPolicyAutomated
			siteConfigNamespace     string
			originalVersion         string
			originalNodeCount       int
			originalClusterID       string
			originalInfraID         string
			autoSyncPaused          bool
			allowReinstallsChanged  bool
			allowReinstallsExisted  bool
			originalAllowReinstalls string
			backedUpResources       []backedUpResource
		)

		BeforeAll(func() {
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

			// The reinstall test case must also start from a spoke a previous detach-only run left
			// detached, so hub-side preconditions and the prerequisites backup apply only while the
			// ClusterInstance exists (attached state).
			attached, err := spokeClusterInstancePresent()
			Expect(err).ToNot(HaveOccurred(), "Failed to determine whether the spoke ClusterInstance exists")

			// Tolerate a non-Synced start: an aborted reinstall can leave an immutable spec.reinstall
			// on the live ClusterInstance that GitOps cannot prune. This test deletes and recreates
			// the ClusterInstance, which clears such drift, so it requires Healthy but not Synced.
			// A detached spoke keeps the ClusterInstance missing from the live cluster, which also
			// shows as non-Synced (and non-Healthy), so only an attached start must be Healthy.
			if clustersApp.Object.Status.Sync.Status != argocdtypes.SyncStatusCodeSynced {
				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Clusters Argo CD application is not Synced at test start (status=%s); "+
						"recreating the ClusterInstance should resolve this.",
					clustersApp.Object.Status.Sync.Status)
			}

			if attached {
				Expect(string(clustersApp.Object.Status.Health.Status)).To(Equal("Healthy"),
					"Clusters Argo CD application must be Healthy before this test")
			} else {
				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"ClusterInstance %q is absent at suite start (detached spoke): skipping the "+
						"hub-side preconditions and the out-of-band prerequisites backup; the "+
						"reinstall test case will recreate it",
					RDSCoreHubConfig.SpokeName)
			}

			recordSpokeBaseline(&originalVersion, &originalNodeCount)

			if attached {
				verifyAttachedSpokeBaseline(&originalClusterID, &originalInfraID)

				By("backing up out-of-band spoke prerequisites (pull secret and user-specified resources)")

				backedUpResources, err = backupSpokePrerequisites(RDSCoreHubConfig.BackupResources)
				Expect(err).ToNot(HaveOccurred(), "Failed to back up out-of-band spoke prerequisites")
			}

			// Remove the temporary kubeconfig published when the original location is read-only.
			// Registered before the recovery cleanup so it runs after it (cleanups run in LIFO
			// order); AfterAll runs before container-scoped cleanups, so a fallback published
			// during recovery would otherwise never be removed.
			DeferCleanup(removeFallbackKubeconfig)

			// Register the failure recovery at container scope, before any destructive work: if the
			// detach test case deletes the ClusterInstance and the run then breaks before the
			// reinstall test case recreates it, the spoke would be left detached with automated
			// sync paused indefinitely. A detach-only selection deliberately leaves the spoke
			// detached, so it is excluded by checking whether the reinstall test case is selected
			// by the effective spec selection: both the label filter and Ginkgo's focus and skip
			// strings are consulted, so a detach-only run by name does not trigger recovery.
			ginkgoConfig, _ := GinkgoConfiguration()
			labelFilter, filterErr := types.ParseLabelFilter(ginkgoConfig.LabelFilter)
			Expect(filterErr).ToNot(HaveOccurred(), "Failed to parse the Ginkgo label filter")

			reinstallSelected := labelFilter([]string{
				rdscorehubparams.Label,
				rdscorehubparams.LabelClusterRedeploy,
				rdscorehubparams.LabelClusterReinstall,
			}) && reinstallSpecFocused(ginkgoConfig)

			DeferCleanup(func() {
				// Retry the presence lookup so a transient hub error does not abandon the
				// recovery decision; the spoke is never recreated solely because its lookup
				// failed.
				var present bool

				var presentErr error

				for attempt := 1; attempt <= cleanupLookupAttempts; attempt++ {
					present, presentErr = spokeClusterInstancePresent()
					if presentErr == nil {
						break
					}

					klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
						"ClusterInstance %s presence lookup failed during cleanup (attempt %d/%d): %v",
						RDSCoreHubConfig.SpokeName, attempt, cleanupLookupAttempts, presentErr)

					if attempt < cleanupLookupAttempts {
						time.Sleep(cleanupLookupRetryDelay)
					}
				}

				if presentErr != nil {
					klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
						"Cannot determine whether ClusterInstance %q exists during cleanup (%v); "+
							"skipping the recovery decision",
						RDSCoreHubConfig.SpokeName, presentErr)

					return
				}

				if !reinstallSelected || present {
					return
				}

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"ClusterInstance %q is still absent after a run that included the reinstall "+
						"test case; recovering the spoke (recreate + reinstall)",
					RDSCoreHubConfig.SpokeName)

				if autoSyncPaused {
					if policyErr := restoreClustersAutoSync(originalAutoSync); policyErr != nil {
						klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
							"Failed to restore the clusters app auto-sync during recovery: %v", policyErr)
					} else {
						// Clear the obligation only on success, so a later cleanup attempt
						// can still restore automated sync.
						autoSyncPaused = false
					}
				}

				if recoverErr := syncClustersApplication(clusterRedeployTimeout, backedUpResources); recoverErr != nil {
					klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
						"Failed to recover the detached spoke: %v", recoverErr)

					return
				}

				_ = refreshSpokeAPIClientFromClusterDeployment()
			})
		})

		AfterAll(func() {
			// Restore the SiteConfig reinstall feature flag. Attachment state (auto-sync) is restored
			// by the reinstall test itself so a detach-only run deliberately leaves the spoke detached.
			// The temporary fallback kubeconfig is removed by its own DeferCleanup, which runs after
			// the container-scoped recovery and independently of this assertion.
			if allowReinstallsChanged {
				Expect(restoreSiteConfigReinstalls(siteConfigNamespace, originalAllowReinstalls, allowReinstallsExisted)).
					To(Succeed(), "Failed to restore SiteConfig reinstall configuration")
			}
		})

		// Both test cases map to the existing Polarion test case OCP-91190; the split is a code-only
		// change (one spec into two), so no new Polarion test case is introduced.
		It("detaches the running MNO spoke from the hub",
			Label(rdscorehubparams.LabelClusterDetach), reportxml.ID("91190"), func(ctx SpecContext) {
				By("pausing automated sync so Argo CD does not immediately recreate the deleted ClusterInstance")

				var err error

				// The pause reports whether it was applied, so the restoration obligation is
				// kept as soon as the write succeeded, even when the read-back failed.
				originalAutoSync, autoSyncPaused, err = pauseClustersAutoSync()

				Expect(err).ToNot(HaveOccurred(), "Failed to pause clusters app auto-sync")

				By("deleting the ClusterInstance to detach the spoke from the hub")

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

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Spoke OCP version while detached: %s (baseline %s)", detachedVersion, originalVersion)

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
			})

		It("reinstalls and redeploys the MNO spoke",
			Label(rdscorehubparams.LabelClusterReinstall), reportxml.ID("91190"), func(ctx SpecContext) {
				// Restore the clusters app automated sync policy on the way out so the spoke is left
				// managed again. This runs even on failure so a failed reinstall does not leave sync
				// paused indefinitely.
				DeferCleanup(func() {
					if autoSyncPaused {
						Expect(restoreClustersAutoSync(originalAutoSync)).To(Succeed(),
							"Failed to restore clusters app auto-sync")

						autoSyncPaused = false
					}
				})

				By("enabling the SiteConfig reinstall feature")

				var err error

				originalAllowReinstalls, allowReinstallsExisted, allowReinstallsChanged, err =
					enableSiteConfigReinstalls(siteConfigNamespace)
				Expect(err).ToNot(HaveOccurred(), "Failed to enable SiteConfig reinstallation")

				// A standalone run of this test case starts from an attached spoke, so the
				// ClusterInstance still exists. Delete it first so this test case actually reinstalls
				// the spoke; in the default ordered run the detach test case has already deleted it.
				ciPresent, ciErr := spokeClusterInstancePresent()
				Expect(ciErr).ToNot(HaveOccurred(),
					"Failed to determine whether the spoke ClusterInstance exists for the standalone reinstall")

				if ciPresent {
					By("pausing automated sync for the standalone reinstall")

					originalAutoSync, autoSyncPaused, err = pauseClustersAutoSync()

					Expect(err).ToNot(HaveOccurred(), "Failed to pause clusters app auto-sync")

					By("deleting the existing ClusterInstance so the reinstall starts from scratch")

					Expect(deleteSpokeClusterInstance(clusterDetachTimeout)).To(Succeed(),
						"Failed to delete the existing ClusterInstance for the standalone reinstall")

					klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
						"Standalone reinstall: ClusterInstance %q deleted; recreating it now",
						RDSCoreHubConfig.SpokeName)
				}

				By("recreating the ClusterInstance to redeploy the spoke from scratch")

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Recreating ClusterInstance %q via Argo CD; waiting for reinstall and re-attach (up to %s)",
					RDSCoreHubConfig.SpokeName, clusterRedeployTimeout)
				Expect(syncClustersApplication(clusterRedeployTimeout, backedUpResources)).To(Succeed(),
					"Failed to recreate the ClusterInstance and redeploy the spoke")

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Spoke %q reinstalled and reattached (ManagedCluster Available)", RDSCoreHubConfig.SpokeName)

				By("refreshing the spoke API client after the redeploy")
				Expect(refreshSpokeAPIClientFromClusterDeployment()).To(Succeed(),
					"Failed to refresh spoke API client after the redeploy")

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Spoke API client refreshed from the redeployed admin kubeconfig")

				By("confirming the spoke reattached and is healthy")
				waitSpokeNodesReady()

				redeployedVersion, err := spokeOCPVersion(APIClient)
				Expect(err).ToNot(HaveOccurred(), "Spoke API is unavailable after redeployment")

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Spoke OCP version after redeploy: %s (baseline %s)", redeployedVersion, originalVersion)

				Expect(redeployedVersion).To(Equal(originalVersion), "Spoke version changed after redeployment")

				redeployedNodeCount, err := readySpokeNodeCount()
				Expect(err).ToNot(HaveOccurred(), "Spoke nodes are not Ready after redeployment")

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Spoke Ready node count after redeploy: %d (baseline %d)",
					redeployedNodeCount, originalNodeCount)

				Expect(redeployedNodeCount).To(Equal(originalNodeCount), "Spoke node count changed after redeployment")

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Spoke healthy after redeploy: OCP version %s, %d nodes Ready", redeployedVersion, redeployedNodeCount)

				clusterDeployment, err := hive.PullClusterDeployment(
					HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
				Expect(err).ToNot(HaveOccurred(), "Failed to find ClusterDeployment after redeployment")

				// Guard the optional ClusterMetadata pointer so a missing value is reported
				// instead of panicking.
				redeployedClusterMetadata := clusterDeployment.Object.Spec.ClusterMetadata
				Expect(redeployedClusterMetadata).ToNot(BeNil(),
					"ClusterDeployment has no ClusterMetadata after redeployment")

				redeployedClusterID := redeployedClusterMetadata.ClusterID
				redeployedInfraID := redeployedClusterMetadata.InfraID

				// Per engineering (Ian Miller) and the upstream SiteConfig docs, an MNO reinstall produces
				// a new ClusterID/InfraID (identity is not preserved for MNO; same for TLS certs and the
				// kubeconfig). This is expected, so the IDs are logged for visibility but do not fail.
				// https://github.com/stolostron/siteconfig/blob/main/docs/reinstallation/README.md#cluster-identity-preservation
				// The before values are empty when the suite started from an already-detached spoke
				// (no ClusterDeployment existed to record them).
				if originalClusterID == "" {
					klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
						"CNF-24973 ClusterDeployment identity after redeployment (baseline not recorded -"+
							" detached start): ClusterID %s, InfraID %s",
						redeployedClusterID, redeployedInfraID)
				} else {
					klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
						"CNF-24973 ClusterDeployment identity before/after redeployment: "+
							"ClusterID %s -> %s, InfraID %s -> %s",
						originalClusterID, redeployedClusterID, originalInfraID, redeployedInfraID)
				}
			})
	})
