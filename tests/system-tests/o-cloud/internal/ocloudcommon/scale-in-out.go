package ocloudcommon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudinittools"
)

const (
	defaultScaleTimeout       = 90 * time.Minute
	scaleAgentRemovalTimeout  = 2 * time.Minute
	scalePRPollInterval       = 10 * time.Second
	scaleSpokePollInterval    = 15 * time.Second
	masterRoleLabel           = "node-role.kubernetes.io/master"
	controlPlaneRoleLabel     = "node-role.kubernetes.io/control-plane"
	clusterInstanceParamsName = "clusterInstanceParameters"
)

type scaleRequestedNode struct {
	hostname string
	role     string
	group    string
}

var (
	errScaleUpdatePending   = errors.New("scale-in update may still commit")
	errScaleUpdateUnchanged = errors.New("scale-in update did not commit")
)

// VerifyScaleOneWorker removes one discovered worker and verifies it is restored.
func VerifyScaleOneWorker(ctx SpecContext) {
	verifyScaleWorkers(ctx, 1)
}

// VerifyScaleTwoWorkers removes two discovered workers and verifies they are restored.
func VerifyScaleTwoWorkers(ctx SpecContext) {
	verifyScaleWorkers(ctx, 2)
}

func verifyScaleWorkers(ctx SpecContext, workersToRemove int) {
	validateScaleConfiguration()

	timeout := scaleOperationTimeout()
	baseline, templateParameters := loadScalePRTemplateParameters()

	requestedNodes, err := parseScaleRequestedNodes(templateParameters)
	if err != nil {
		Skip(fmt.Sprintf("Scale test requires a supported nodes or nodeGroups layout: %v", err))
	}

	spokeNodes := readScaleBaselineNodes(requestedNodes)
	selectedWorkers := selectScaleWorkers(requestedNodes, spokeNodes, workersToRemove)
	selectedSet := scaleHostnameSet(selectedWorkers)

	originalHostnames := scaleRequestedHostnames(requestedNodes)
	retainedHostnames := withoutHostnames(originalHostnames, selectedSet)

	inventory, err := readScaleInventory(baseline, originalHostnames)
	Expect(err).NotTo(HaveOccurred(), "cannot establish baseline allocation ownership")

	Expect(baseline.Status.Extensions.ClusterDetails).NotTo(BeNil(), "missing cluster identity")
	installations, err := captureScaleInstallations(ctx, HubAPIClient, inventory, selectedWorkers,
		baseline.Status.Extensions.ClusterDetails.Name)
	Expect(err).NotTo(HaveOccurred(), "cannot establish installation Agent ownership")

	drain := prepareScaleDrain(ctx, selectedWorkers, inventory)

	By(fmt.Sprintf("Scaling in worker nodes %v", selectedWorkers))

	scaledParameters, err := removeScaleRequestedNodes(templateParameters, selectedSet)
	Expect(err).NotTo(HaveOccurred(), "Failed to remove selected worker nodes from the ProvisioningRequest")

	scaled := baseline.DeepCopy()
	scaled.Spec.TemplateParameters.Raw, err = json.Marshal(scaledParameters)
	Expect(err).NotTo(HaveOccurred())

	// Submit the resourceVersion read during preflight. Refreshing it here could overwrite a concurrent edit.
	updatedAfter := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	intended := scaled.DeepCopy()

	var updateErr error

	DeferCleanup(func(cleanupCtx SpecContext) {
		By("Restoring the original request only if this test still owns the change")

		ownedChange := waitForScaleChange(cleanupCtx, baseline, intended, updateErr, timeout)
		if ownedChange == nil {
			return
		}

		waitForScaleRelease(cleanupCtx, ownedChange, inventory, selectedSet, updatedAfter, timeout)

		// Do not let a stale completed Agent cause adoption of a cleaned disk during restoration.
		// A failed scale-in assertion remains failed even when this recovery succeeds.
		if len(installations) > 0 {
			By("Checking installation Agent cleanup before restoring the original request")
			Eventually(func() error {
				return installations.retireReleased(cleanupCtx, HubAPIClient, ScaleSpokeAPIClient, ownedChange)
			}).WithContext(cleanupCtx).WithTimeout(timeout).WithPolling(scaleSpokePollInterval).Should(Succeed())
		}

		restored := restoreScaleProvisioningRequest(cleanupCtx, baseline, ownedChange, timeout)
		expectScalePRHostnames(restored, originalHostnames)
		waitForScaleSpokeNodes(cleanupCtx, originalHostnames, nil, timeout)
		inventory.verify(cleanupCtx, restored.Object, originalHostnames, selectedSet, spokeNodes, true, timeout)
	}, NodeTimeout(6*timeout+time.Minute))

	updateErr = HubAPIClient.Update(ctx, scaled)
	Expect(updateErr).NotTo(HaveOccurred(), "scale-in update failed")

	if len(drain) > 0 {
		drain.observe(ctx, timeout)
	}

	updatedPR := waitForScaleProvisioningRequest(ctx, scaled.Name, scaled.Generation, updatedAfter, timeout)
	Expect(checkScaleOwnership(scaled, updatedPR.Object)).To(Succeed())
	expectScalePRHostnames(updatedPR, retainedHostnames)
	waitForScaleSpokeNodes(ctx, retainedHostnames, selectedWorkers, timeout)
	inventory.verify(ctx, updatedPR.Object, retainedHostnames, selectedSet, spokeNodes, false, timeout)

	if len(installations) > 0 {
		By("Checking that released workers no longer have installation Agents")
		Eventually(func() error {
			return installations.removed(ctx, HubAPIClient)
		}).WithContext(ctx).WithTimeout(min(timeout, scaleAgentRemovalTimeout)).WithPolling(scaleSpokePollInterval).
			Should(Succeed(),
				"stale installation Agent after scale-in; recovery must not turn this failure into a pass")
	}
}

func validateScaleConfiguration() {
	if OCloudConfig.ScalePRName == "" && OCloudConfig.ScaleSpokeKubeconfig == "" {
		Skip("set the scale request and spoke kubeconfig to enable disruptive worker scaling")
	}

	Expect(OCloudConfig.ScalePRName).NotTo(BeEmpty(),
		"ECO_OCLOUD_SCALE_PR_NAME must identify the existing ProvisioningRequest")
	Expect(HubAPIClient).NotTo(BeNil(), "hub API client is not initialized")
	Expect(ScaleSpokeAPIClient).NotTo(BeNil(),
		"ECO_OCLOUD_SCALE_SPOKE_KUBECONFIG must point to the target spoke kubeconfig")
}

func scaleOperationTimeout() time.Duration {
	timeout := OCloudConfig.ScaleTimeout
	if timeout <= 0 {
		return defaultScaleTimeout
	}

	return timeout
}

func loadScalePRTemplateParameters() (*provisioningv1alpha1.ProvisioningRequest, map[string]any) {
	By(fmt.Sprintf("Reading ProvisioningRequest %s and the target spoke node inventory", OCloudConfig.ScalePRName))
	provisioningRequest, err := oran.PullPR(HubAPIClient, OCloudConfig.ScalePRName)
	Expect(err).NotTo(HaveOccurred(), "Failed to pull ProvisioningRequest %s", OCloudConfig.ScalePRName)

	request := provisioningRequest.Object
	Expect(request.Status.ProvisioningStatus.ProvisioningPhase).
		To(Equal(provisioningv1alpha1.StateFulfilled), "ProvisioningRequest must be fulfilled before scaling")
	Expect(request.Status.ObservedGeneration).To(BeNumerically(">=", request.Generation),
		"ProvisioningRequest status has not observed generation %d", request.Generation)

	Expect(request.DeletionTimestamp).To(BeNil())
	Expect(request.Spec.TemplateParameters.Raw).NotTo(BeEmpty(), "ProvisioningRequest has empty templateParameters")

	var templateParameters map[string]any

	decoder := json.NewDecoder(bytes.NewReader(request.Spec.TemplateParameters.Raw))
	decoder.UseNumber()
	err = decoder.Decode(&templateParameters)
	Expect(err).NotTo(HaveOccurred(), "Failed to read ProvisioningRequest templateParameters")

	return request.DeepCopy(), templateParameters
}

func readScaleBaselineNodes(requestedNodes []scaleRequestedNode) map[string]*nodes.Builder {
	spokeNodes, err := listScaleSpokeNodes()
	Expect(err).NotTo(HaveOccurred(), "Failed to list nodes from the configured spoke")

	Expect(len(spokeNodes)).To(Equal(len(requestedNodes)), "spoke contains unexpected hosts")

	for _, requestedNode := range requestedNodes {
		spokeNode, found := spokeNodes[requestedNode.hostname]
		if !found {
			Skip(fmt.Sprintf("PR host %q does not match a node on the configured spoke", requestedNode.hostname))
		}

		if !scaleNodeReady(spokeNode) || spokeNode.Object.UID == "" {
			Skip(fmt.Sprintf("PR host %q is not Ready on the configured spoke", requestedNode.hostname))
		}
	}

	return spokeNodes
}

func selectScaleWorkers(
	requestedNodes []scaleRequestedNode,
	spokeNodes map[string]*nodes.Builder,
	workersToRemove int) []string {
	workerHostnames, err := scaleWorkerHostnames(requestedNodes, spokeNodes)
	if err != nil {
		Skip(fmt.Sprintf("Cannot safely identify worker-only nodes: %v", err))
	}

	minimumWorkers := workersToRemove + 1
	if len(workerHostnames) < minimumWorkers {
		Skip(fmt.Sprintf("This case removes %d worker(s) and requires at least %d worker-only nodes; found %d",
			workersToRemove, minimumWorkers, len(workerHostnames)))
	}

	removable := removableScaleWorkers(requestedNodes, workerHostnames)
	if len(removable) < workersToRemove {
		Skip("insufficient capacity to retain at least one worker per requested group")
	}

	return removable[len(removable)-workersToRemove:]
}

// Reserve one worker in each group so ordinary scale-in never deletes a group or tests scale-to-zero.
func removableScaleWorkers(requested []scaleRequestedNode, workers []string) []string {
	groups := map[string]string{}
	for _, node := range requested {
		groups[node.hostname] = node.group
	}

	reserved := map[string]bool{}

	var removable []string

	for _, host := range workers {
		group := groups[host]
		if !reserved[group] {
			reserved[group] = true

			continue
		}

		removable = append(removable, host)
	}

	return removable
}

func scaleHostnameSet(hostnames []string) map[string]struct{} {
	selected := make(map[string]struct{}, len(hostnames))
	for _, hostname := range hostnames {
		selected[hostname] = struct{}{}
	}

	return selected
}

func expectScalePRHostnames(provisioningRequest *oran.ProvisioningRequestBuilder, expectedHostnames []string) {
	Expect(provisioningRequest).NotTo(BeNil(), "ProvisioningRequest builder is nil")
	templateParameters, err := provisioningRequest.GetTemplateParameters()
	Expect(err).NotTo(HaveOccurred(), "Failed to read updated ProvisioningRequest templateParameters")
	requestedNodes, err := parseScaleRequestedNodes(templateParameters)
	Expect(err).NotTo(HaveOccurred(), "Failed to parse updated ProvisioningRequest node layout")

	actualHostnames := scaleRequestedHostnames(requestedNodes)
	sort.Strings(actualHostnames)

	expected := append([]string(nil), expectedHostnames...)
	sort.Strings(expected)
	Expect(actualHostnames).To(Equal(expected),
		"ProvisioningRequest node list does not match the requested scale topology")
}

func parseScaleRequestedNodes(templateParameters map[string]any) ([]scaleRequestedNode, error) {
	clusterInstanceParametersRaw, found := templateParameters[clusterInstanceParamsName]
	if !found {
		return nil, fmt.Errorf("templateParameters has no %q", clusterInstanceParamsName)
	}

	clusterInstanceParameters, ok := clusterInstanceParametersRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q is not an object", clusterInstanceParamsName)
	}

	flatNodes, hasFlatNodes := clusterInstanceParameters["nodes"]

	nodeGroups, hasNodeGroups := clusterInstanceParameters["nodeGroups"]
	if hasFlatNodes == hasNodeGroups {
		return nil, fmt.Errorf("expected exactly one of nodes or nodeGroups")
	}

	var requestedNodes []scaleRequestedNode
	if hasFlatNodes {
		if err := appendScaleRequestedNodes(&requestedNodes, flatNodes, ""); err != nil {
			return nil, err
		}
	} else {
		var err error

		requestedNodes, err = parseScaleNodeGroups(nodeGroups)
		if err != nil {
			return nil, err
		}
	}

	if len(requestedNodes) == 0 {
		return nil, fmt.Errorf("node layout contains no nodes")
	}

	if err := validateUniqueScaleHostnames(requestedNodes); err != nil {
		return nil, err
	}

	return requestedNodes, nil
}

func parseScaleNodeGroups(nodeGroupsRaw any) ([]scaleRequestedNode, error) {
	groups, ok := nodeGroupsRaw.([]any)
	if !ok {
		return nil, fmt.Errorf("nodeGroups is not a list")
	}

	var requestedNodes []scaleRequestedNode

	for groupIndex, groupRaw := range groups {
		group, ok := groupRaw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("nodeGroups[%d] is not an object", groupIndex)
		}

		groupRole := normalizeScaleRole(group["role"])
		if groupRole == "" {
			groupRole = normalizeScaleRole(group["name"])
		}

		if groupRole != "master" && groupRole != "worker" && groupRole != "control-plane" {
			groupRole = ""
		}

		groupNodes, found := group["nodes"]
		if !found {
			return nil, fmt.Errorf("nodeGroups[%d] has no nodes list", groupIndex)
		}

		groupName, _ := group["name"].(string)
		if groupName == "" {
			return nil, fmt.Errorf("nodeGroups[%d] has no name", groupIndex)
		}

		first := len(requestedNodes)
		if err := appendScaleRequestedNodes(&requestedNodes, groupNodes, groupRole); err != nil {
			return nil, fmt.Errorf("nodeGroups[%d]: %w", groupIndex, err)
		}

		for index := first; index < len(requestedNodes); index++ {
			requestedNodes[index].group = groupName
		}
	}

	return requestedNodes, nil
}

func validateUniqueScaleHostnames(requestedNodes []scaleRequestedNode) error {
	seenHostnames := make(map[string]struct{}, len(requestedNodes))
	for _, requestedNode := range requestedNodes {
		if _, found := seenHostnames[requestedNode.hostname]; found {
			return fmt.Errorf("duplicate requested hostname %q", requestedNode.hostname)
		}

		seenHostnames[requestedNode.hostname] = struct{}{}
	}

	return nil
}

func appendScaleRequestedNodes(
	requestedNodes *[]scaleRequestedNode,
	nodesRaw any,
	inheritedRole string) error {
	nodeList, ok := nodesRaw.([]any)
	if !ok {
		return fmt.Errorf("nodes is not a list")
	}

	for nodeIndex, nodeRaw := range nodeList {
		node, isObject := nodeRaw.(map[string]any)
		if !isObject {
			return fmt.Errorf("nodes[%d] is not an object", nodeIndex)
		}

		hostname, ok := node["hostName"].(string)
		if !ok || strings.TrimSpace(hostname) == "" {
			return fmt.Errorf("nodes[%d] has no hostName", nodeIndex)
		}

		nodeRole := normalizeScaleRole(node["role"])

		role := inheritedRole
		if nodeRole == "master" || nodeRole == "control-plane" {
			role = nodeRole
		} else if role != "master" && role != "control-plane" && nodeRole != "" {
			role = nodeRole
		}

		*requestedNodes = append(*requestedNodes, scaleRequestedNode{hostname: hostname, role: role})
	}

	return nil
}

func normalizeScaleRole(raw any) string {
	role, ok := raw.(string)
	if !ok {
		return ""
	}

	return strings.ToLower(strings.TrimSpace(role))
}

func listScaleSpokeNodes() (map[string]*nodes.Builder, error) {
	nodeBuilders, err := nodes.List(ScaleSpokeAPIClient)
	if err != nil {
		return nil, err
	}

	spokeNodes := make(map[string]*nodes.Builder, len(nodeBuilders))
	for _, nodeBuilder := range nodeBuilders {
		if nodeBuilder == nil || nodeBuilder.Object == nil {
			continue
		}

		spokeNodes[nodeBuilder.Object.Name] = nodeBuilder
	}

	return spokeNodes, nil
}

func scaleNodeReady(node *nodes.Builder) bool {
	if node == nil || node.Object == nil || node.Object.DeletionTimestamp != nil || node.Object.Spec.Unschedulable {
		return false
	}

	for _, condition := range node.Object.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

func scaleWorkerHostnames(
	requestedNodes []scaleRequestedNode,
	spokeNodes map[string]*nodes.Builder) ([]string, error) {
	var workers []string

	for _, requestedNode := range requestedNodes {
		spokeNode, found := spokeNodes[requestedNode.hostname]
		if !found || spokeNode == nil || spokeNode.Object == nil {
			return nil, fmt.Errorf("requested host %q is missing from the spoke", requestedNode.hostname)
		}

		// Master/control-plane identity takes precedence when a node carries both labels.
		if scaleControlPlaneNode(requestedNode, spokeNode.Object.Labels) {
			continue
		}

		_, liveWorker := spokeNode.Object.Labels[inittools.GeneralConfig.WorkerLabel]
		if requestedNode.role == "worker" && !liveWorker {
			return nil, fmt.Errorf("PR marks host %q as worker but the spoke has no worker role label",
				requestedNode.hostname)
		}

		if requestedNode.role != "" && requestedNode.role != "worker" {
			return nil, fmt.Errorf("PR role %q for host %q conflicts with the spoke worker role label",
				requestedNode.role, requestedNode.hostname)
		}

		if liveWorker {
			workers = append(workers, requestedNode.hostname)

			continue
		}

		return nil, fmt.Errorf("role for host %q cannot be determined from the PR or spoke node labels",
			requestedNode.hostname)
	}

	sort.Strings(workers)

	return workers, nil
}

func scaleControlPlaneNode(requestedNode scaleRequestedNode, nodeLabels map[string]string) bool {
	if requestedNode.role == "master" || requestedNode.role == "control-plane" {
		return true
	}

	config := inittools.GeneralConfig
	for _, label := range []string{
		masterRoleLabel,
		controlPlaneRoleLabel,
		config.ControlPlaneLabel,
		config.KubernetesRolePrefix + "/master",
		config.KubernetesRolePrefix + "/control-plane",
	} {
		if _, found := nodeLabels[label]; found {
			return true
		}
	}

	return false
}

func scaleRequestedHostnames(requestedNodes []scaleRequestedNode) []string {
	hostnames := make([]string, 0, len(requestedNodes))
	for _, requestedNode := range requestedNodes {
		hostnames = append(hostnames, requestedNode.hostname)
	}

	return hostnames
}

func withoutHostnames(hostnames []string, removed map[string]struct{}) []string {
	retained := make([]string, 0, len(hostnames)-len(removed))
	for _, hostname := range hostnames {
		if _, found := removed[hostname]; !found {
			retained = append(retained, hostname)
		}
	}

	sort.Strings(retained)

	return retained
}

func removeScaleRequestedNodes(
	templateParameters map[string]any,
	removedHostnames map[string]struct{}) (map[string]any, error) {
	clusterInstanceParameters, ok := templateParameters[clusterInstanceParamsName].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q is not an object", clusterInstanceParamsName)
	}

	flatNodes, hasFlatNodes := clusterInstanceParameters["nodes"]

	nodeGroups, hasNodeGroups := clusterInstanceParameters["nodeGroups"]
	if hasFlatNodes == hasNodeGroups {
		return nil, fmt.Errorf("expected exactly one of nodes or nodeGroups")
	}

	var (
		removedCount int
		err          error
	)
	if hasFlatNodes {
		removedCount, err = removeScaleFlatNodes(clusterInstanceParameters, flatNodes, removedHostnames)
	} else {
		removedCount, err = removeScaleNodeGroups(clusterInstanceParameters, nodeGroups, removedHostnames)
	}

	if err != nil {
		return nil, err
	}

	if removedCount != len(removedHostnames) {
		return nil, fmt.Errorf("removed %d of %d requested hostnames", removedCount, len(removedHostnames))
	}

	return templateParameters, nil
}

func removeScaleFlatNodes(
	clusterInstanceParameters map[string]any,
	nodesRaw any,
	removedHostnames map[string]struct{}) (int, error) {
	nodeList, ok := nodesRaw.([]any)
	if !ok {
		return 0, fmt.Errorf("nodes is not a list")
	}

	retainedNodes, removedCount, err := filterScaleNodeList(nodeList, removedHostnames)
	if err != nil {
		return 0, err
	}

	clusterInstanceParameters["nodes"] = retainedNodes

	return removedCount, nil
}

func removeScaleNodeGroups(
	clusterInstanceParameters map[string]any,
	nodeGroupsRaw any,
	removedHostnames map[string]struct{}) (int, error) {
	groups, ok := nodeGroupsRaw.([]any)
	if !ok {
		return 0, fmt.Errorf("nodeGroups is not a list")
	}

	var removedCount int

	retainedGroups := make([]any, 0, len(groups))
	for groupIndex, groupRaw := range groups {
		group, isObject := groupRaw.(map[string]any)
		if !isObject {
			return 0, fmt.Errorf("nodeGroups[%d] is not an object", groupIndex)
		}

		groupNodes, ok := group["nodes"].([]any)
		if !ok {
			return 0, fmt.Errorf("nodeGroups[%d].nodes is not a list", groupIndex)
		}

		retainedNodes, count, err := filterScaleNodeList(groupNodes, removedHostnames)
		if err != nil {
			return 0, fmt.Errorf("nodeGroups[%d]: %w", groupIndex, err)
		}

		removedCount += count

		if count > 0 && len(retainedNodes) == 0 {
			return 0, fmt.Errorf("scale-in would remove the last member of nodeGroups[%d]", groupIndex)
		}

		group["nodes"] = retainedNodes

		retainedGroups = append(retainedGroups, groupRaw)
	}

	clusterInstanceParameters["nodeGroups"] = retainedGroups

	return removedCount, nil
}

func filterScaleNodeList(
	nodeList []any,
	removedHostnames map[string]struct{}) ([]any, int, error) {
	retainedNodes := make([]any, 0, len(nodeList))

	var removedCount int

	for _, nodeRaw := range nodeList {
		node, isObject := nodeRaw.(map[string]any)
		if !isObject {
			return nil, 0, fmt.Errorf("node entry is not an object")
		}

		hostname, _ := node["hostName"].(string)
		if _, remove := removedHostnames[hostname]; remove {
			removedCount++

			continue
		}

		retainedNodes = append(retainedNodes, nodeRaw)
	}

	return retainedNodes, removedCount, nil
}

func waitForScaleProvisioningRequest(
	ctx SpecContext,
	prName string,
	minimumGeneration int64,
	updatedAfter time.Time,
	timeout time.Duration) *oran.ProvisioningRequestBuilder {
	var fulfilledPR *oran.ProvisioningRequestBuilder

	Eventually(func(ctx context.Context) bool {
		currentPR, err := oran.PullPR(HubAPIClient, prName)
		if err != nil || currentPR == nil || currentPR.Object == nil {
			return false
		}

		fulfilledPR = currentPR

		return scalePRFulfilledAfter(currentPR.Object, minimumGeneration, updatedAfter)
	}).WithTimeout(timeout).WithPolling(scalePRPollInterval).WithContext(ctx).Should(BeTrue(),
		"ProvisioningRequest %s did not observe generation %d and return to Fulfilled after %s within %s",
		prName, minimumGeneration, updatedAfter, timeout)

	return fulfilledPR
}

func scalePRFulfilledAfter(
	request *provisioningv1alpha1.ProvisioningRequest, minimumGeneration int64, updatedAfter time.Time) bool {
	status := request.Status

	return request.Generation >= minimumGeneration &&
		status.ObservedGeneration >= request.Generation &&
		status.ProvisioningStatus.ProvisioningPhase == provisioningv1alpha1.StateFulfilled &&
		(updatedAfter.IsZero() || status.ProvisioningStatus.UpdateTime.After(updatedAfter))
}

func waitForScaleSpokeNodes(
	ctx SpecContext,
	expectedHostnames []string,
	absentHostnames []string,
	timeout time.Duration) {
	expected := append([]string(nil), expectedHostnames...)
	absent := append([]string(nil), absentHostnames...)
	Eventually(func(ctx context.Context) bool {
		spokeNodes, err := listScaleSpokeNodes()
		if err != nil {
			return false
		}

		for _, hostname := range expected {
			if !scaleNodeReady(spokeNodes[hostname]) {
				return false
			}
		}

		for _, hostname := range absent {
			if _, found := spokeNodes[hostname]; found {
				return false
			}
		}

		return true
	}).WithTimeout(timeout).WithPolling(scaleSpokePollInterval).WithContext(ctx).Should(BeTrue(),
		"Spoke did not reach expected node state within %s; expected Ready nodes %v and absent nodes %v",
		timeout, expected, absent)
}

func checkScaleOwnership(expected, live *provisioningv1alpha1.ProvisioningRequest) error {
	if expected.UID == "" || live.UID != expected.UID || live.DeletionTimestamp != nil ||
		live.Generation != expected.Generation || !reflect.DeepEqual(live.Spec, expected.Spec) {
		return fmt.Errorf("request %s changed outside the test, refusing to overwrite it", expected.Name)
	}

	return nil
}

func restoreScaleProvisioningRequest(
	ctx SpecContext, baseline, scaled *provisioningv1alpha1.ProvisioningRequest, timeout time.Duration,
) *oran.ProvisioningRequestBuilder {
	current, err := oran.PullPR(HubAPIClient, baseline.Name)
	Expect(err).NotTo(HaveOccurred(), "read request for restoration")
	Expect(checkScaleOwnership(scaled, current.Object)).To(Succeed())

	restore := current.Object.DeepCopy()
	restore.Spec.TemplateParameters = baseline.Spec.TemplateParameters
	updatedAfter := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	err = HubAPIClient.Update(ctx, restore)
	Expect(err).NotTo(HaveOccurred(), "restore request parameters")

	restored := waitForScaleProvisioningRequest(ctx, restore.Name, restore.Generation, updatedAfter, timeout)
	Expect(checkScaleOwnership(restore, restored.Object)).To(Succeed())

	return restored
}

// Early observation failures still wait for completed removal before requesting restoration.
func waitForScaleRelease(ctx SpecContext, expected *provisioningv1alpha1.ProvisioningRequest,
	inventory scaleInventory, selected map[string]struct{}, updatedAfter time.Time, timeout time.Duration) {
	By("Waiting for the selected workers and hardware to be fully released before restoration")
	Eventually(func() error {
		current, err := oran.PullPR(HubAPIClient, expected.Name)
		if err != nil {
			return err
		}

		if err := checkScaleOwnership(expected, current.Object); err != nil {
			return StopTrying("request changed").Wrap(err)
		}

		if !scalePRFulfilledAfter(current.Object, expected.Generation, updatedAfter) {
			return fmt.Errorf("scale-in is not fulfilled")
		}

		spoke, err := listScaleSpokeNodes()
		if err != nil {
			return err
		}

		for host := range selected {
			if _, present := spoke[host]; present {
				return fmt.Errorf("worker %s is still present", host)
			}
		}

		return inventory.verifyRelease(selected)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(scaleSpokePollInterval).Should(Succeed())
}

// Resolve a lost update response from authoritative state, without trusting the mutated client object.
func scaleChangeNeedsCleanup(baseline, intended, live *provisioningv1alpha1.ProvisioningRequest, updateErr error,
) (bool, error) {
	if scaleUpdateRejected(updateErr) {
		return false, nil
	}

	if checkScaleOwnership(baseline, live) == nil {
		if baseline.ResourceVersion == "" || live.ResourceVersion == "" {
			return false, fmt.Errorf("cannot settle scale-in without request resource versions")
		}

		// A later resource version fences the original conditional write, even after a status-only change.
		if live.ResourceVersion == baseline.ResourceVersion {
			return false, errScaleUpdatePending
		}

		return false, nil
	}

	expected := intended.DeepCopy()

	expected.Generation = baseline.Generation + 1
	if err := checkScaleOwnership(expected, live); err != nil {
		return false, err
	}

	return true, nil
}

// A rejected write cannot own a concurrent edit, even if another actor submitted the same desired spec.
func scaleUpdateRejected(err error) bool {
	return slices.Contains([]metav1.StatusReason{
		metav1.StatusReasonBadRequest, metav1.StatusReasonUnauthorized, metav1.StatusReasonForbidden,
		metav1.StatusReasonNotFound, metav1.StatusReasonAlreadyExists, metav1.StatusReasonConflict,
		metav1.StatusReasonInvalid, metav1.StatusReasonMethodNotAllowed, metav1.StatusReasonRequestEntityTooLarge,
	}, apierrors.ReasonForError(err))
}

func waitForScaleChange(ctx SpecContext, baseline, intended *provisioningv1alpha1.ProvisioningRequest,
	updateErr error, timeout time.Duration) *provisioningv1alpha1.ProvisioningRequest {
	var owned *provisioningv1alpha1.ProvisioningRequest

	Eventually(func() error {
		current, err := settleScaleChange(ctx, HubAPIClient, baseline, intended, updateErr)
		owned = current

		if errors.Is(err, errScaleUpdateUnchanged) {
			return nil
		}

		return err
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(scalePRPollInterval).Should(Succeed())

	return owned
}

// Replaying the original conditional write settles an in-flight update without permitting a second scale-in.
func settleScaleChange(ctx context.Context, hub runtimeclient.Client,
	baseline, intended *provisioningv1alpha1.ProvisioningRequest, updateErr error,
) (*provisioningv1alpha1.ProvisioningRequest, error) {
	if scaleUpdateRejected(updateErr) {
		return nil, errScaleUpdateUnchanged
	}

	live := &provisioningv1alpha1.ProvisioningRequest{}
	if err := hub.Get(ctx, runtimeclient.ObjectKeyFromObject(baseline), live); err != nil {
		return nil, err
	}

	needed, err := scaleChangeNeedsCleanup(baseline, intended, live, updateErr)
	if errors.Is(err, errScaleUpdatePending) {
		// Never refresh this version. Whichever copy commits first invalidates every other in-flight copy.
		replay := intended.DeepCopy()
		replay.ResourceVersion = baseline.ResourceVersion

		if err := hub.Update(ctx, replay); err != nil {
			return nil, fmt.Errorf("settle scale-in update: %w", err)
		}

		// Verify authoritative identity, spec and generation on the next read, even after a successful replay.
		return nil, errScaleUpdatePending
	}

	if err != nil {
		return nil, StopTrying("request changed").Wrap(err)
	}

	if needed {
		return live, nil
	}

	return nil, errScaleUpdateUnchanged
}
