// Package scenario implements the ZTP firmware scale-out scenarios of the RDS Core
// suite: the shared environment verification that both scenarios run before any
// change (replacing the retired standalone preflight), and the apply/revert scale
// cycles built on it.
package scenario

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/cluster"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/biosverify"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/gitops"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/helpers"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
)

// target bundles the verified environment of a ZTP firmware scenario run: the
// clone of the site-config repository, the target worker with its saved git node
// block, the worker's BMC access, the derived steady-state node count and the
// configured payload. Everything is verified by verifyReadiness before the
// scenario makes any change.
type target struct {
	siteRepo       *gitops.SiteRepo
	spokeName      string
	worker         string
	sourceManifest string
	renderGuard    *gitops.RenderGuard
	// hasFirmwareRef records the wiring before the scale cycle starts.
	hasFirmwareRef bool
	// An empty UID means the worker had no HFS at readiness.
	hfsUID  types.UID
	hfsSpec map[string]string
	bmcHost string
	// bmcSystem is the Redfish system named by the worker's bmcAddress, or "" when
	// the BMC exposes exactly one system.
	bmcSystem string
	bmcUser   string
	bmcPass   string
	// biosAttributes contains the hardware values of only the keys under test.
	biosAttributes map[string]string
	// steadyNodes is the node count of the verified steady state the scenario
	// starts from; the scale cycle expects steadyNodes -> steadyNodes-1 -> steadyNodes.
	steadyNodes int
	// payload contains the intended values for this run (applied or restored).
	payload map[string]string
}

// verifyReadiness performs the checks both scenarios require before any change:
// the ztpfw environment and clients, the ArgoCD application state, a clone at the
// synced revision, the ClusterInstance and HFS templates, the spoke and hub
// steady state, the worker HostFirmwareSettings, and BMC access. It returns the
// verified target the scenario operates on.
//
//nolint:funlen // one readiness check per ginkgo By-block
func verifyReadiness(scenario string) *target {
	By("validating the scenario configuration and cluster clients")

	configured, err := checkScenarioConfig(scenario)
	Expect(err).ToNot(HaveOccurred(), "invalid ZTP firmware %s configuration", scenario)

	if !configured {
		Skip("ZTP firmware environment is not configured")
	}

	spokeName := SpokeName
	Expect(spokeName).ToNot(BeEmpty(), "spoke name could not be derived from KUBECONFIG")

	worker := ZTPFWConfig.WorkerHostname

	klog.V(tsparams.LogLevel).Infof("%s readiness: spoke %s, worker %s", scenario, spokeName, worker)

	By("checking that the ArgoCD application is synced and healthy")

	appName := ZTPFWConfig.ArgoCDApp

	revision, syncStatus, healthStatus, err := gitops.CurrentAppRevision(
		HubAPIClient, appName, tsparams.OpenshiftGitOpsNamespace)
	Expect(err).ToNot(HaveOccurred(), "failed to read the ArgoCD application state")

	Expect(syncStatus).To(Equal("Synced"), "ArgoCD application %s is not Synced", appName)
	Expect(healthStatus).To(Equal("Healthy"), "ArgoCD application %s is not Healthy", appName)

	By("cloning the site-config repository and comparing HEAD with the synced revision")

	siteRepo, err := gitops.CloneSiteRepo(
		HubAPIClient, appName, tsparams.OpenshiftGitOpsNamespace,
		GinkgoT().TempDir(), ZTPFWConfig.GitUser, ZTPFWConfig.GitToken,
		ZTPFWConfig.GitCommitName, ZTPFWConfig.GitCommitEmail)
	Expect(err).ToNot(HaveOccurred(), "failed to clone the site-config repository")

	head, err := siteRepo.Head()
	Expect(err).ToNot(HaveOccurred(), "failed to resolve the clone HEAD")

	Expect(head).To(Equal(revision),
		"git HEAD %s does not match the ArgoCD synced revision %s", head, revision)

	By("reading the worker node block and checking its firmware reference")

	Expect(siteRepo.ResolveClusterInstance(spokeName, worker)).To(Succeed())
	ciContent, err := siteRepo.ReadFile(siteRepo.ClusterInstanceFile)
	Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance from the clone")

	renderGuard, err := siteRepo.NewRenderGuard(spokeName, worker)
	Expect(err).NotTo(HaveOccurred())

	rendered := renderGuard.Manifest()
	renderedBlock, err := transform.ExtractWorkerBlock(rendered, worker)
	Expect(err).ToNot(HaveOccurred(), "failed to extract the rendered worker block")

	wired, err := transform.EnsureFirmwareReference(ciContent, worker, spokeName)
	Expect(err).ToNot(HaveOccurred(), "invalid firmware templateRefs")

	hasFirmwareRef := ciContent == wired
	renderedWired, err := transform.EnsureFirmwareReference(rendered, worker, spokeName)
	Expect(err).NotTo(HaveOccurred())
	Expect(renderedWired == rendered).To(Equal(hasFirmwareRef), "overlay changes the worker's initial firmware wiring")

	if scenario == "revert" {
		Expect(hasFirmwareRef).To(BeTrue(), "the worker is not wired for firmware; run apply first")
	}

	payload, err := firmwareTarget(scenario, siteRepo, worker)
	Expect(err).ToNot(HaveOccurred(), "cannot determine the BIOS settings to %s", scenario)

	By("checking that the ClusterInstance imageSet matches the live spoke version")

	imageSetRef, err := transform.ImageSetFromClusterInstance(rendered)
	Expect(err).ToNot(HaveOccurred(), "failed to read the imageSet from the ClusterInstance")

	imageSetVersion, err := transform.ImageSetVersion(imageSetRef)
	Expect(err).ToNot(HaveOccurred(), "failed to parse the version of imageSet %s", imageSetRef)

	clusterVersion, err := cluster.GetOCPClusterVersion(SpokeAPIClient)
	Expect(err).ToNot(HaveOccurred(), "failed to read the spoke clusterversion")

	liveVersion := clusterVersion.Object.Status.Desired.Version

	imageSetMajorMinor, err := transform.MajorMinor(imageSetVersion)
	Expect(err).ToNot(HaveOccurred(), "failed to reduce the imageSet version %s", imageSetVersion)

	liveMajorMinor, err := transform.MajorMinor(liveVersion)
	Expect(err).ToNot(HaveOccurred(), "failed to reduce the live version %s", liveVersion)

	Expect(imageSetMajorMinor).To(Equal(liveMajorMinor),
		"ClusterInstance imageSet %s (%s) does not match the live spoke version %s: "+
			"a scale-out would install %s on the re-imaged worker. Bump "+
			"spec.clusterImageSetNameRef in git to the live version's imageSet.",
		imageSetRef, imageSetVersion, liveVersion, imageSetVersion)

	klog.V(tsparams.LogLevel).Infof("imageSet %s matches the live spoke version %s",
		imageSetRef, liveVersion)

	By("checking the spoke steady state")

	steadyNodes, err := waitForStableNodeCount(
		SpokeAPIClient, tsparams.SteadyStateSettleTime, 15*time.Second)
	Expect(err).ToNot(HaveOccurred(), "the spoke node count did not settle")

	klog.V(tsparams.LogLevel).Infof("%s readiness: steady state is %d nodes", scenario, steadyNodes)

	stable, err := helpers.IsClusterStable(SpokeAPIClient)
	Expect(err).ToNot(HaveOccurred(), "failed to check spoke stability")
	Expect(stable).To(BeTrue(), "spoke has unschedulable nodes")

	By("checking the hub steady state (BMH, agents)")

	bmhList, err := bmh.List(HubAPIClient, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to list BMHs on the hub")
	Expect(bmhList).To(HaveLen(steadyNodes),
		"expected %d BMHs in %s", steadyNodes, spokeName)

	for _, host := range bmhList {
		Expect(string(host.Definition.Status.Provisioning.State)).To(
			Or(Equal(tsparams.BMHProvisionedState), Equal(tsparams.BMHDetachedState)),
			"BMH %s is not provisioned", host.Definition.Name)
	}

	installedAgents, err := helpers.AgentInstalledCount(HubAPIClient, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to count installed agents on the hub")
	Expect(installedAgents).To(Equal(steadyNodes),
		"expected %d installed agents in %s", steadyNodes, spokeName)

	By("checking that no CSRs are pending and all spoke operators are healthy")

	Expect(helpers.NoPendingCSRs(SpokeAPIClient)).To(Succeed(), "spoke has pending CSRs")

	Expect(helpers.ClusterOperatorsHealthy(SpokeAPIClient)).To(Succeed(),
		"spoke has unhealthy cluster operators")

	By("checking the worker HostFirmwareSettings state")

	hfsUID, hfsSpec := verifyInitialHFS(worker, spokeName, hasFirmwareRef, payload)

	By("checking that the worker BMC answers Redfish")

	bmcHost, bmcSystem, err := transform.RedfishAddress(renderedBlock.Text, ZTPFWConfig.BMCHost)
	Expect(err).ToNot(HaveOccurred(), "failed to resolve the worker BMC address")

	bmcSecret := ZTPFWConfig.BMCSecretName
	if bmcSecret == "" {
		bmcSecret = spokeName + "-bmc-secret"
	}

	bmcUser, bmcPass, err := helpers.GetSpokeBMCredentials(HubAPIClient, bmcSecret, spokeName)
	Expect(err).ToNot(HaveOccurred(), "failed to read the BMC credentials from the hub secret")

	biosAttributes, err := biosverify.GetBiosAttributes(bmcHost, bmcSystem, bmcUser, bmcPass, payload)
	Expect(err).ToNot(HaveOccurred(), "failed to read the BIOS attributes via Redfish")

	klog.V(tsparams.LogLevel).Infof("%s readiness: %d BIOS attributes read from %s (system %q)",
		scenario, len(biosAttributes), bmcHost, bmcSystem)

	return &target{
		siteRepo:       siteRepo,
		spokeName:      spokeName,
		worker:         worker,
		sourceManifest: ciContent,
		renderGuard:    renderGuard,
		hasFirmwareRef: hasFirmwareRef,
		hfsUID:         hfsUID,
		hfsSpec:        hfsSpec,
		bmcHost:        bmcHost,
		bmcSystem:      bmcSystem,
		bmcUser:        bmcUser,
		bmcPass:        bmcPass,
		biosAttributes: biosAttributes,
		steadyNodes:    steadyNodes,
		payload:        payload,
	}
}

// verifyInitialHFS records the worker's initial HFS UID and spec settings.
// A fresh worker can have an empty BMO-created HFS or none at all; a wired
// one must be Valid with the payload applied.
func verifyInitialHFS(
	worker, spokeName string, hasFirmwareRef bool, payload map[string]string,
) (types.UID, map[string]string) {
	hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
	if apierrors.IsNotFound(err) {
		Expect(hasFirmwareRef).To(BeFalse(), "a wired worker must have an HFS object")

		return "", nil
	}

	Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")
	Expect(hfs.UID).NotTo(BeEmpty(), "worker HFS is missing its UID")

	if !hasFirmwareRef {
		Expect(hfs.Spec.Settings).To(BeEmpty(), "worker HFS already has desired settings without the suite's templateRef")

		return hfs.UID, hfsSpecSettings(hfs.Spec.Settings)
	}

	Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionValid)).To(Equal("True"), "worker HFS is not Valid")
	Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected)).To(Equal("False"),
		"worker HFS still detects a pending change")

	for key := range payload {
		Expect(hfs.Spec.Settings).To(HaveKey(key), "worker HFS spec does not declare %s", key)
		Expect(hfs.Status.Settings).To(HaveKeyWithValue(key, intStrValue(hfs.Spec.Settings[key])),
			"worker HFS spec and status disagree on %s", key)
	}

	return hfs.UID, hfsSpecSettings(hfs.Spec.Settings)
}

// waitForStableNodeCount waits until the spoke's Ready-node count stays unchanged
// for the settle duration with every node object Ready, and returns that count.
// The steady state the scenarios start from is defined by this measurement
// instead of a pinned cluster size.
func waitForStableNodeCount(apiClient *clients.Settings, settle, interval time.Duration) (int, error) {
	const overallBudget = 15 * time.Minute

	deadline := time.Now().Add(overallBudget)

	lastCount := -1

	stableSince := time.Time{}

	for time.Now().Before(deadline) {
		nodeList, err := nodes.List(apiClient)
		if err != nil {
			return 0, fmt.Errorf("failed to list nodes: %w", err)
		}

		ready := 0

		for _, node := range nodeList {
			if node.Definition.DeletionTimestamp != nil {
				continue
			}

			for _, condition := range node.Definition.Status.Conditions {
				if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
					ready++

					break
				}
			}
		}

		now := time.Now()

		switch {
		case ready == 0 || ready != len(nodeList):
			// Not every node object is Ready: not a steady state.
			lastCount, stableSince = -1, time.Time{}
		case ready != lastCount:
			lastCount, stableSince = ready, now
		default:
			if now.Sub(stableSince) >= settle {
				return ready, nil
			}
		}

		time.Sleep(interval)
	}

	return 0, fmt.Errorf("the spoke node count did not settle within %s", overallBudget)
}

// Skip only an entirely unconfigured environment. Defaults in ZTPFWConfig do not indicate opt-in.
func checkScenarioConfig(scenario string) (bool, error) {
	configured := slices.ContainsFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "ECO_RDSCORE_ZTPFW_")
	})
	if !configured && !helpers.AreClustersPresent(HubAPIClient, SpokeAPIClient) {
		return false, nil
	}

	if err := ZTPFWConfig.ValidateMandatory(scenario); err != nil {
		return true, err
	}

	if HubAPIClient == nil {
		return true, fmt.Errorf("could not initialize the hub client from ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB")
	}

	if SpokeAPIClient == nil {
		return true, fmt.Errorf("could not initialize the spoke client from KUBECONFIG")
	}

	return true, nil
}

// intStrValue renders an HFS desired-setting value (IntOrString) as a plain string.
func intStrValue(value intstr.IntOrString) string {
	if value.Type == intstr.String {
		return value.StrVal
	}

	return strconv.Itoa(value.IntValue())
}

// firmwareTarget resolves a normal revert from history. After a branch rewind the
// flip commit is no longer reachable, so require the exact pre-apply revision.
func firmwareTarget(scenario string, repo *gitops.SiteRepo, worker string) (map[string]string, error) {
	if scenario == "apply" {
		return ZTPFWConfig.AppliedPayload()
	}

	var keys map[string]string

	if ZTPFWConfig.PreApplyRevision != "" {
		var err error

		keys, err = ZTPFWConfig.AppliedPayload()
		if err != nil {
			return nil, err
		}
	}

	return repo.OriginalFirmwareValues(transform.HostFirmwareSettingsFile, worker, ZTPFWConfig.PreApplyRevision, keys)
}

// hfsSpecSettings renders an HFS spec settings block as plain string values.
func hfsSpecSettings(settings map[string]intstr.IntOrString) map[string]string {
	rendered := make(map[string]string, len(settings))

	for key, value := range settings {
		rendered[key] = intStrValue(value)
	}

	return rendered
}

// payloadValues projects the payload keys out of a settings map.
func payloadValues(settings, payload map[string]string) map[string]string {
	values := make(map[string]string, len(payload))

	for key := range payload {
		if value, ok := settings[key]; ok {
			values[key] = value
		}
	}

	return values
}

// sortedKeys returns the map keys in a deterministic order.
func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))

	for key := range values {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}

// formatPayloadValues renders a payload projection for logs.
func formatPayloadValues(values map[string]string) string {
	parts := make([]string, 0, len(values))

	for _, key := range sortedKeys(values) {
		parts = append(parts, fmt.Sprintf("%s=%q", key, values[key]))
	}

	return strings.Join(parts, " ")
}

// mapsEqual compares two string maps.
func mapsEqual(first, second map[string]string) bool {
	if len(first) != len(second) {
		return false
	}

	for key, value := range first {
		if second[key] != value {
			return false
		}
	}

	return true
}
