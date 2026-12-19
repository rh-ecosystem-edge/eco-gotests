package scenario

import (
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/biosverify"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/finishing"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/gitops"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/helpers"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/scalecycle"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VerifyApply implements the TC2/TC3 scenario: it flips the configured payload
// BIOS attributes in the site-config git repository, runs one full worker
// scale-out cycle and verifies the hardware received the applied values. The parent
// of the values-flip commit holds the original Git settings for a separate revert.
//
//nolint:funlen // one scenario phase per ginkgo By-block
func VerifyApply() {
	env := verifyReadiness("apply")
	Expect(checkPayloadChanges(env.biosAttributes, env.payload)).To(Succeed(),
		"the apply test needs a BIOS change for each configured attribute")

	hfsContent, setupFiles := env.prepareFirmware()

	By("verifying that the Git values we will restore match the worker BIOS before apply")

	declared, err := transform.FirmwareSettings(hfsContent, env.worker, env.spokeName)
	Expect(err).ToNot(HaveOccurred())
	Expect(payloadValues(declared, env.payload)).To(Equal(env.biosAttributes),
		"Git and the worker BIOS must agree on the settings under test before apply")

	env.verifyUnwiredTemplate(declared)

	flipped, err := transform.FlipFirmwareValues(hfsContent, env.payload)
	Expect(err).ToNot(HaveOccurred(), "failed to flip the HFS template values")

	Expect(env.renderGuard.CheckFirmware("firmware flip", env.sourceManifest, flipped)).To(Succeed())
	cycle := env.prepareWorkerCycle(flipped)

	By("saving the scenario baseline revision")

	baselineSHA, err := env.siteRepo.Head()
	Expect(err).ToNot(HaveOccurred(), "failed to resolve the baseline HEAD")

	siteRepo := env.siteRepo
	spokeName := env.spokeName
	worker := env.worker

	completed := false
	setupRevision, protectedReadd := "", ""
	firmwareBaselineSHA := baselineSHA

	// The guarded rollback replaces the scenario's former AfterAll: it runs
	// after the spec (success, failure or early phase stop) and only when the
	// scenario pushed something it did not complete.
	DeferCleanup(func() {
		if completed {
			return
		}

		By("rolling the site-config repository back to the scenario baseline")

		needsSync, err := siteRepo.Rollback(firmwareBaselineSHA, protectedReadd)
		Expect(err).ToNot(HaveOccurred(), "failed to roll back the scenario's Git changes")

		if !needsSync {
			return
		}

		if setupRevision != "" && setupRevision != firmwareBaselineSHA {
			By("pruning the ConfigMap that may have been created by the failed setup sync")

			app := client.ObjectKey{Namespace: tsparams.OpenshiftGitOpsNamespace, Name: ZTPFWConfig.ArgoCDApp}
			configMap := client.ObjectKey{Namespace: spokeName, Name: transform.FirmwareConfigMap}

			Expect(gitops.PruneConfigMapAtRevision(HubAPIClient, app, configMap, firmwareBaselineSHA,
				tsparams.ArgoCDSyncTimeout, tsparams.ArgoCDSyncPollInterval)).
				To(Succeed(), "failed to prune the firmware ConfigMap while restoring the original revision")
		}

		err = gitops.WaitForRevisionSynced(
			HubAPIClient,
			ZTPFWConfig.ArgoCDApp,
			tsparams.OpenshiftGitOpsNamespace,
			firmwareBaselineSHA,
			tsparams.ArgoCDSyncTimeout,
			tsparams.ArgoCDSyncPollInterval,
		)
		Expect(err).ToNot(HaveOccurred(), "failed to wait for the rollback sync")

		klog.V(tsparams.LogLevel).Info("Git rollback synced; node and BIOS recovery are not verified by this step")
	})

	if len(setupFiles) > 0 {
		By("P1: committing missing firmware artifacts with the original BIOS values")

		setupRevision, err = siteRepo.CommitAndPush("ztpfw setup: add missing firmware artifacts", setupFiles...)
		Expect(err).ToNot(HaveOccurred(), "failed to commit and push firmware setup")

		Expect(gitops.WaitForRevisionSynced(HubAPIClient, ZTPFWConfig.ArgoCDApp, tsparams.OpenshiftGitOpsNamespace,
			setupRevision, tsparams.ArgoCDSyncTimeout, tsparams.ArgoCDSyncPollInterval)).
			To(Succeed(), "ArgoCD did not sync the firmware setup")

		env.verifySetupConfigMap(hfsContent)

		firmwareBaselineSHA = setupRevision
	}

	klog.Infof("firmware pre-apply revision: spoke %s, worker %s, git %s",
		env.spokeName, env.worker, firmwareBaselineSHA)

	By("P1: committing the values flip (inert on the deployed node)")

	Expect(siteRepo.WriteFile(transform.HostFirmwareSettingsFile, flipped)).
		To(Succeed(), "failed to write the flipped HFS template")

	flipSHA, err := siteRepo.CommitAndPush(gitops.FirmwareApplyMessage(env.payload), transform.HostFirmwareSettingsFile)
	Expect(err).ToNot(HaveOccurred(), "failed to commit and push the values flip")

	Expect(gitops.WaitForRevisionSynced(
		HubAPIClient,
		ZTPFWConfig.ArgoCDApp,
		tsparams.OpenshiftGitOpsNamespace,
		flipSHA,
		tsparams.ArgoCDSyncTimeout,
		tsparams.ArgoCDSyncPollInterval,
	)).To(Succeed(), "ArgoCD did not sync the values flip")

	By("P1: verifying the ConfigMap regenerated and the live HFS spec is untouched")

	fwCM, err := configmap.Pull(HubAPIClient, transform.FirmwareConfigMap, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to pull the firmware settings ConfigMap")

	cmSettings, err := transform.FirmwareSettings(
		fwCM.Definition.Data[transform.HostFirmwareSettingsFile], worker, spokeName)
	Expect(err).ToNot(HaveOccurred())
	Expect(payloadValues(cmSettings, env.payload)).To(Equal(env.payload), "the ConfigMap must carry the applied values")

	env.verifyHFSUnchanged()

	if ZTPFWConfig.StopAfterPhase == "p1" {
		klog.V(tsparams.LogLevel).Info("stop-after-phase p1 reached; rolling back")

		return
	}

	By("P2: commit A - annotating the worker for BMAC cleanup (documented flow)")

	// The officially documented scale-in (ztp-deleting-node-using-siteconfig.adoc)
	// is a two-commit sequence with a verification between: commit A adds ONLY the
	// remove-agent-and-node-on-delete annotation, the annotation is verified on the
	// LIVE BMH, and only then commit B adds pruneManifests (which deletes the BMH).
	// The ordering is what makes BMAC clean up the Agent automatically.
	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.Annotated)).
		To(Succeed(), "failed to write the annotated ClusterInstance")

	annotateSHA, err := siteRepo.CommitAndPush("ztpfw scale-in commit A: annotate worker for BMAC cleanup",
		siteRepo.ClusterInstanceFile)
	Expect(err).ToNot(HaveOccurred(), "failed to commit and push the scale-in annotation")

	Expect(gitops.WaitForRevisionSynced(
		HubAPIClient,
		ZTPFWConfig.ArgoCDApp,
		tsparams.OpenshiftGitOpsNamespace,
		annotateSHA,
		tsparams.ArgoCDSyncTimeout,
		tsparams.ArgoCDSyncPollInterval,
	)).To(Succeed(), "ArgoCD did not sync the scale-in annotation")

	By("P2: verifying the annotation landed on the live BMH (documented step)")

	bareMetalHost, err := bmh.Pull(HubAPIClient, worker, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to pull the worker BMH")

	_, err = bareMetalHost.WaitUntilAnnotationExists(
		tsparams.RemoveAgentAnnotation, tsparams.BMHAnnotationTimeout)
	Expect(err).ToNot(HaveOccurred(),
		"the remove-agent annotation did not land on the live BMH (commit A of the documented flow)")
	Expect(bareMetalHost.Object.Annotations).To(HaveKeyWithValue(tsparams.RemoveAgentAnnotation, "true"))

	By("P2: commit B - adding pruneManifests (the BMH is pruned at this sync)")

	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.BMHPruned)).
		To(Succeed(), "failed to write the pruned ClusterInstance")

	pruneSHA, err := siteRepo.CommitAndPush("ztpfw scale-in commit B: prune worker BMH",
		siteRepo.ClusterInstanceFile)
	Expect(err).ToNot(HaveOccurred(), "failed to commit and push the scale-in prune")

	Expect(gitops.WaitForRevisionSynced(
		HubAPIClient,
		ZTPFWConfig.ArgoCDApp,
		tsparams.OpenshiftGitOpsNamespace,
		pruneSHA,
		tsparams.ArgoCDSyncTimeout,
		tsparams.ArgoCDSyncPollInterval,
	)).To(Succeed(), "ArgoCD did not sync the scale-in prune")

	By("P2: waiting for pruneManifests to delete the worker BMH")

	Expect(scalecycle.WaitForBMHDeleted(
		HubAPIClient, worker, spokeName, tsparams.BMHPruneTimeout)).
		To(Succeed(), "the worker BMH was not pruned at the prune sync")

	if env.hasFirmwareRef {
		By("P2: verifying SiteConfig patched the flipped values onto the surviving HFS")

		Eventually(func() (map[string]string, error) {
			hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
			if err != nil {
				return nil, err
			}

			return payloadValues(hfsSpecSettings(hfs.Spec.Settings), env.payload), nil
		}, tsparams.SiteConfigSettleTime, 15*time.Second).Should(Equal(env.payload),
			"SiteConfig did not patch the flipped values onto the surviving HFS at the prune sync")
	}

	By("P2: verifying the Agent cleanup (BMAC fires per the docs; manual delete is the fallback)")

	// The docs promise the Agent is deleted automatically because the annotation
	// was verified on the live BMH before the prune. Only if it lingers past the
	// budget do we fall back to the campaign's manual remediation (and log that
	// BMAC did not fire - that would be a finding, not expected behavior). The
	// fallback deletes exactly the Agent the timeout observed, never a replacement.
	var leftoverAgent types.UID

	leftoverAgent, err = scalecycle.WaitForAgentDeleted(HubAPIClient, worker, spokeName, tsparams.AgentGoneTimeout)
	if errors.Is(err, scalecycle.ErrAgentStillPresent) {
		klog.V(tsparams.LogLevel).Infof(
			"BMAC did not delete the worker agent within %s; falling back to manual deletion: %v",
			tsparams.AgentGoneTimeout, err)

		Expect(scalecycle.DeleteAgentByBMHLabel(HubAPIClient, worker, spokeName, leftoverAgent)).
			To(Succeed(), "failed to delete the leftover agent")
		_, err = scalecycle.WaitForAgentDeleted(HubAPIClient, worker, spokeName, tsparams.AgentCascadeTimeout)
		Expect(err).NotTo(HaveOccurred(), "worker Agent still present after fallback deletion")
	} else {
		Expect(err).ToNot(HaveOccurred(), "could not verify automatic Agent cleanup")
	}

	// Scale-in converged when every other node is Ready and the target worker is
	// not (an absent object or the lab's NotReady placeholder both count; a plain
	// object count would never drop).
	Expect(helpers.WaitForNumberOfReadyNodes(
		SpokeAPIClient, worker, env.steadyNodes-1, false, tsparams.ScaleInSteadyTimeout)).
		To(Succeed(), "the spoke did not converge to steady state B (%d Ready nodes, worker not Ready)",
			env.steadyNodes-1)

	env.pruneInfraEnv(cycle)

	By("P2: commit C - removing the worker node block (git consistency)")

	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.Removed)).
		To(Succeed(), "failed to write the node-less ClusterInstance")

	removeSHA, err := siteRepo.CommitAndPush("ztpfw scale-in: remove worker node",
		siteRepo.ClusterInstanceFile)
	Expect(err).ToNot(HaveOccurred(), "failed to commit and push the node removal")

	Expect(gitops.WaitForRevisionSynced(
		HubAPIClient,
		ZTPFWConfig.ArgoCDApp,
		tsparams.OpenshiftGitOpsNamespace,
		removeSHA,
		tsparams.ArgoCDSyncTimeout,
		tsparams.ArgoCDSyncPollInterval,
	)).To(Succeed(), "ArgoCD did not sync the node removal")

	if env.hasFirmwareRef {
		By("P2: verifying the HFS survives scale-in")

		hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
		Expect(err).ToNot(HaveOccurred(), "the HFS must survive the BMH deletion")
		Expect(payloadValues(hfsSpecSettings(hfs.Spec.Settings), env.payload)).To(
			Equal(env.payload),
			"the surviving HFS must carry the flipped spec for the next BMH to adopt")
	}

	if ZTPFWConfig.StopAfterPhase == "p2" {
		klog.V(tsparams.LogLevel).Info("stop-after-phase p2 reached; rolling back")

		return
	}

	By("P3: committing the worker node block re-add (carries the firmware templateRef)")

	bootstrap, err := finishing.ObserveBeforeReadd(SpokeAPIClient.Client, worker, cycle.originalNode)
	Expect(err).NotTo(HaveOccurred(), "could not observe worker Node before re-add")

	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.Restored)).
		To(Succeed(), "failed to write the re-added ClusterInstance")

	readdSHA, err := siteRepo.CommitAndPush("ztpfw scale-out: re-add worker node",
		siteRepo.ClusterInstanceFile)
	if !env.hasFirmwareRef {
		protectedReadd = readdSHA
	}

	Expect(err).ToNot(HaveOccurred(), "failed to commit and push the node re-add")

	Expect(gitops.WaitForRevisionSynced(
		HubAPIClient,
		ZTPFWConfig.ArgoCDApp,
		tsparams.OpenshiftGitOpsNamespace,
		readdSHA,
		tsparams.ArgoCDSyncTimeout,
		tsparams.ArgoCDSyncPollInterval,
	)).To(Succeed(), "ArgoCD did not sync the node re-add")

	By("P3: verifying the fresh BMH was rendered with inspection disabled")

	Expect(scalecycle.WaitForInspectionSkip(
		HubAPIClient, worker, spokeName, bareMetalHost.Object.UID, tsparams.BMHAppearTimeout)).To(Succeed())

	Expect(scalecycle.FixStuckPreprovisioningImage(
		HubAPIClient, worker, spokeName, bareMetalHost.Object.UID)).
		To(Succeed(), "failed to unblock a stuck PreprovisioningImage")

	By("P3: waiting for the firmware apply during preparing (ChangeDetected True to False)")

	// SiteConfig renders the HFS at re-add if this is the first reference;
	// otherwise the new BMH adopts the surviving HFS.
	Eventually(func() (bool, error) {
		hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
		if err != nil {
			return false, err
		}

		applied := payloadValues(hfs.Status.Settings, env.payload)

		klog.V(tsparams.LogLevel).Infof(
			"firmware apply progress: ChangeDetected=%s payload=%s",
			helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected),
			formatPayloadValues(applied))

		return mapsEqual(payloadValues(hfsSpecSettings(hfs.Spec.Settings), env.payload), env.payload) &&
			mapsEqual(applied, env.payload), nil
	}, tsparams.PreparingWithFirmwareTimeout, 15*time.Second).Should(
		BeTrue(),
		"the BIOS settings were not applied during preparing")

	By("P3: waiting for the worker to fully join (RE-IMAGE finishing on symptom detection)")

	// A deregistered worker re-images on re-add, with finishing only if needed.
	// The gate requires BMH provisioned + agent installed + node Ready, so the
	// old-OS node object (inverted join ordering) cannot satisfy it early.
	Expect(helpers.WaitForNodeJoin(
		HubAPIClient, SpokeAPIClient, worker, worker, spokeName, bootstrap,
		tsparams.ScaleOutReadyTimeout)).
		To(Succeed(), "the worker did not fully join the spoke")

	Expect(helpers.WaitForCrioMetricsPod(
		SpokeAPIClient, worker, tsparams.CrioMetricsPodTimeout)).
		To(Succeed(), "the crio metrics pod did not start running")

	if ZTPFWConfig.StopAfterPhase == "p3" {
		klog.V(tsparams.LogLevel).Info("stop-after-phase p3 reached")

		return
	}

	By("P4: verifying steady state A")

	Expect(helpers.WaitForNumberOfReadyNodes(
		SpokeAPIClient, worker, env.steadyNodes, true, 5*time.Minute)).
		To(Succeed(), "the spoke did not return to %d Ready nodes with the worker Ready", env.steadyNodes)

	Expect(helpers.WaitAgentsInstalled(
		HubAPIClient, spokeName, env.steadyNodes, 10*time.Minute)).
		To(Succeed(), "not all agents report Installed")

	Eventually(func() error { return helpers.NoPendingCSRs(SpokeAPIClient) },
		tsparams.CSRSettleTimeout, 15*time.Second).Should(Succeed(), "spoke has pending CSRs")

	// The operators need settling time after the worker rejoins (monitoring
	// reschedules its pods onto the node; ~10 min observed, campaign notes #9).
	Eventually(func() error {
		return helpers.ClusterOperatorsHealthy(SpokeAPIClient)
	}, 15*time.Minute, 30*time.Second).Should(Succeed(),
		"spoke has unhealthy cluster operators")

	By("P4: verifying the HFS end state (spec == status, valid, applied)")

	hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")

	Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionValid)).To(Equal("True"),
		"worker HFS is not Valid after the apply")

	Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected)).To(Equal("False"),
		"worker HFS still detects a pending change after the apply")

	Expect(payloadValues(hfsSpecSettings(hfs.Spec.Settings), env.payload)).To(
		Equal(env.payload),
		"HFS spec does not carry the applied payload values")

	Expect(payloadValues(hfs.Status.Settings, env.payload)).To(
		Equal(env.payload),
		"HFS status does not carry the applied payload values")

	By("P4: verifying the applied BIOS settings out-of-band")

	current, err := biosverify.GetBiosAttributes(env.bmcHost, env.bmcSystem, env.bmcUser, env.bmcPass, env.payload)
	Expect(err).ToNot(HaveOccurred(), "failed to read the BIOS attributes via Redfish")

	Expect(current).To(Equal(env.payload), "the worker BIOS does not match the applied values")

	completed = true
}

// checkPayloadChanges verifies the starting conditions for the final per-key BIOS assertion.
func checkPayloadChanges(attributes, payload map[string]string) error {
	for _, key := range sortedKeys(payload) {
		current, found := attributes[key]
		if !found {
			return fmt.Errorf("BIOS attribute %s is missing from the worker's Redfish snapshot", key)
		}

		if current == payload[key] {
			return fmt.Errorf("BIOS attribute %s is already %q; choose a different apply value", key, current)
		}
	}

	return nil
}
