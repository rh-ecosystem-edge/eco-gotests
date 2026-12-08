package scenario

import (
	"errors"
	"fmt"
	"strings"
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
)

// VerifyRevert restores and verifies just the settings changed by apply, using their original Git values.
//
//nolint:funlen // one scenario phase per ginkgo By-block
func VerifyRevert() {
	env := verifyReadiness("revert")

	wantValues := env.payload

	By("saving the scenario baseline revision")

	baselineSHA, err := env.siteRepo.Head()
	Expect(err).ToNot(HaveOccurred(), "failed to resolve the baseline HEAD")

	klog.V(tsparams.LogLevel).Infof("scenario baseline: spoke %s, worker %s, git %s",
		env.spokeName, env.worker, baselineSHA)

	siteRepo := env.siteRepo
	spokeName := env.spokeName
	worker := env.worker

	completed := false

	// The guarded rollback replaces the scenario's former AfterAll: it runs
	// after the spec (success, failure or early phase stop) and only when the
	// scenario pushed something it did not complete.
	DeferCleanup(func() {
		if completed {
			return
		}

		By("rolling the site-config repository back to the scenario baseline")

		needsSync, err := siteRepo.Rollback(baselineSHA)
		Expect(err).ToNot(HaveOccurred(), "failed to roll back the scenario's Git changes")

		if !needsSync {
			return
		}

		err = gitops.WaitForRevisionSynced(
			HubAPIClient,
			ZTPFWConfig.ArgoCDApp,
			tsparams.OpenshiftGitOpsNamespace,
			baselineSHA,
			tsparams.ArgoCDSyncTimeout,
			tsparams.ArgoCDSyncPollInterval,
		)
		Expect(err).ToNot(HaveOccurred(), "failed to wait for the rollback sync")

		klog.V(tsparams.LogLevel).Info("Git rollback synced; node and BIOS recovery are not verified by this step")
	})

	By("P1: ensuring the git profile carries the baseline values")

	hfsContent, err := siteRepo.ReadFile(transform.HostFirmwareSettingsFile)
	Expect(err).ToNot(HaveOccurred(), "failed to read the HFS template")

	declared, err := transform.FirmwareSettings(hfsContent, worker, spokeName)
	Expect(err).ToNot(HaveOccurred())

	restoreGit, scaleWorker := revertNeeds(declared, env.biosAttributes, wantValues)
	if !restoreGit && !scaleWorker {
		Skip("Git and the worker BIOS already have the original values; no scale cycle needed")
	}

	flipped := hfsContent
	if restoreGit {
		flipped, err = transform.FlipFirmwareValues(hfsContent, wantValues)
		Expect(err).ToNot(HaveOccurred(), "failed to flip the HFS template values")
	}

	Expect(env.renderGuard.CheckFirmware("firmware restore", env.sourceManifest, flipped)).To(Succeed())

	var cycle workerCycle
	if scaleWorker {
		cycle = env.prepareWorkerCycle(flipped)
	}

	if restoreGit {
		By("P1: committing the values flip back to the baseline")

		Expect(siteRepo.WriteFile(transform.HostFirmwareSettingsFile, flipped)).
			To(Succeed(), "failed to write the flipped HFS template")

		flipSHA, err := siteRepo.CommitAndPush(
			fmt.Sprintf("ztpfw revert: restore original Git values for %s",
				strings.Join(sortedKeys(wantValues), ", ")),
			transform.HostFirmwareSettingsFile)
		Expect(err).ToNot(HaveOccurred(), "failed to commit and push the values flip")

		Expect(gitops.WaitForRevisionSynced(
			HubAPIClient,
			ZTPFWConfig.ArgoCDApp,
			tsparams.OpenshiftGitOpsNamespace,
			flipSHA,
			tsparams.ArgoCDSyncTimeout,
			tsparams.ArgoCDSyncPollInterval,
		)).To(Succeed(), "ArgoCD did not sync the values flip")
	}

	fwCM, err := configmap.Pull(HubAPIClient, transform.FirmwareConfigMap, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to pull the firmware settings ConfigMap")

	cmSettings, err := transform.FirmwareSettings(
		fwCM.Definition.Data[transform.HostFirmwareSettingsFile], worker, spokeName)
	Expect(err).ToNot(HaveOccurred())
	Expect(payloadValues(cmSettings, wantValues)).To(Equal(wantValues), "the ConfigMap must carry the original Git values")

	if !scaleWorker {
		By("finishing after Git sync: the worker BIOS already has the original values")

		completed = true

		return
	}

	hfsBefore, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to read the worker HFS before the cycle")

	klog.V(tsparams.LogLevel).Infof(
		"P1 baseline: live HFS spec payload values: %s (hardware revert pending)",
		formatPayloadValues(payloadValues(hfsSpecSettings(hfsBefore.Spec.Settings), env.payload)))

	By("P2: commit A - annotating the worker for BMAC cleanup (documented flow)")

	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.Annotated)).
		To(Succeed(), "failed to write the annotated ClusterInstance")

	annotateSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-in A: annotate worker for BMAC cleanup",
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

	pruneSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-in B: prune worker BMH",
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

	By("P2: verifying SiteConfig patched the baseline values onto the surviving HFS")

	Eventually(func() (map[string]string, error) {
		hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
		if err != nil {
			return nil, err
		}

		return payloadValues(hfsSpecSettings(hfs.Spec.Settings), env.payload), nil
	}, tsparams.SiteConfigSettleTime, 15*time.Second).Should(Equal(wantValues),
		"SiteConfig did not patch the baseline values onto the surviving HFS at the prune sync")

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
	// not (an absent object or the lab's NotReady placeholder both count).
	Expect(helpers.WaitForNumberOfReadyNodes(
		SpokeAPIClient, worker, env.steadyNodes-1, false, tsparams.ScaleInSteadyTimeout)).
		To(Succeed(), "the spoke did not converge to steady state B (%d Ready nodes, worker not Ready)",
			env.steadyNodes-1)

	env.pruneInfraEnv(cycle)

	By("P2: commit C - removing the worker node block (git consistency)")

	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.Removed)).
		To(Succeed(), "failed to write the node-less ClusterInstance")

	removeSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-in C: remove worker node",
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

	By("P2: verifying the HFS survives scale-in")

	hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
	Expect(err).ToNot(HaveOccurred(), "the HFS must survive the BMH deletion")
	Expect(payloadValues(hfsSpecSettings(hfs.Spec.Settings), env.payload)).To(
		Equal(wantValues),
		"the surviving HFS must carry the baseline spec for the next BMH to adopt")

	By("P3: committing the worker node block re-add (carries the firmware templateRef)")

	bootstrap, err := finishing.ObserveBeforeReadd(SpokeAPIClient.Client, worker, cycle.originalNode)
	Expect(err).NotTo(HaveOccurred(), "could not observe worker Node before re-add")

	Expect(siteRepo.WriteFile(siteRepo.ClusterInstanceFile, cycle.Restored)).
		To(Succeed(), "failed to write the re-added ClusterInstance")

	readdSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-out: re-add worker node",
		siteRepo.ClusterInstanceFile)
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

	Expect(scalecycle.FixStuckPreprovisioningImage(HubAPIClient, worker, spokeName, bareMetalHost.Object.UID)).
		To(Succeed(), "failed to unblock a stuck PreprovisioningImage")

	By("P3: waiting for the firmware revert during preparing (ChangeDetected True to False)")

	Eventually(func() (bool, error) {
		hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
		if err != nil {
			return false, err
		}

		live := payloadValues(hfs.Status.Settings, env.payload)

		klog.V(tsparams.LogLevel).Infof(
			"firmware revert progress: ChangeDetected=%s payload=%s",
			helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected),
			formatPayloadValues(live))

		return mapsEqual(live, wantValues), nil
	}, tsparams.PreparingWithFirmwareTimeout, 15*time.Second).Should(
		BeTrue(),
		"the BIOS settings were not reverted during preparing")

	By("P3: waiting for the worker to fully join (RE-IMAGE finishing on symptom detection)")

	Expect(helpers.WaitForNodeJoin(
		HubAPIClient, SpokeAPIClient, worker, worker, spokeName, bootstrap,
		tsparams.ScaleOutReadyTimeout)).
		To(Succeed(), "the worker did not fully join the spoke")

	Expect(helpers.WaitForCrioMetricsPod(
		SpokeAPIClient, worker, tsparams.CrioMetricsPodTimeout)).
		To(Succeed(), "the crio metrics pod did not start running")

	By("P4: verifying steady state A")

	Expect(helpers.WaitForNumberOfReadyNodes(
		SpokeAPIClient, worker, env.steadyNodes, true, 5*time.Minute)).
		To(Succeed(), "the spoke did not return to %d Ready nodes with the worker Ready", env.steadyNodes)

	Expect(helpers.WaitAgentsInstalled(
		HubAPIClient, spokeName, env.steadyNodes, 10*time.Minute)).
		To(Succeed(), "not all agents report Installed")

	Eventually(func() error { return helpers.NoPendingCSRs(SpokeAPIClient) },
		tsparams.CSRSettleTimeout, 15*time.Second).Should(Succeed(), "spoke has pending CSRs")

	// The operators need settling time after the worker rejoins.
	Eventually(func() error {
		return helpers.ClusterOperatorsHealthy(SpokeAPIClient)
	}, 15*time.Minute, 30*time.Second).Should(Succeed(),
		"spoke has unhealthy cluster operators")

	By("P4: verifying the HFS end state (spec == status at the baseline)")

	hfs, err = helpers.GetHFS(HubAPIClient, worker, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")

	Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionValid)).To(Equal("True"),
		"worker HFS is not Valid after the revert")

	Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected)).To(Equal("False"),
		"worker HFS still detects a pending change after the revert")

	Expect(payloadValues(hfsSpecSettings(hfs.Spec.Settings), wantValues)).To(
		Equal(wantValues),
		"HFS spec does not carry the reverted payload values")

	Expect(payloadValues(hfs.Status.Settings, env.payload)).To(
		Equal(wantValues),
		"HFS status does not carry the reverted payload values")

	By("P4: verifying the restored BIOS settings out-of-band")

	current, err := biosverify.GetBiosAttributes(env.bmcHost, env.bmcSystem, env.bmcUser, env.bmcPass, wantValues)
	Expect(err).ToNot(HaveOccurred(), "failed to read the BIOS attributes via Redfish")

	Expect(current).To(Equal(wantValues), "the worker BIOS does not match the pre-apply Git values")

	completed = true
}

// revertNeeds compares Git and the worker's BIOS independently for the settings changed by apply.
func revertNeeds(declared, bios, original map[string]string) (restoreGit, scaleWorker bool) {
	return !mapsEqual(payloadValues(declared, original), original), !mapsEqual(payloadValues(bios, original), original)
}
