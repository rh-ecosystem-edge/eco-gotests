package ocloudcommon

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type poolSnapshot struct {
	request *provisioning.ProvisioningRequest
	groups  map[string]string // requested hostname -> named MachineConfigPool
	pools   map[string]*mcv1.MachineConfigPool
	hosts   map[string]*corev1.Node
}

// VerifyMultipleMCPs validates the fulfilled request against live hub allocations and spoke pools.
func VerifyMultipleMCPs(ctx SpecContext) {
	spoke := poolSpoke()

	By("Matching the current request generation to allocated hosts and converged spoke pools")

	baseline, err := readPoolSnapshot(spoke)
	Expect(err).NotTo(HaveOccurred())
	Expect(baseline.validate()).To(Succeed())
	AddReportEntry("verified request generation", baseline.request.Generation)

	if OCloudConfig.MCPTransition != "" {
		observePoolTransition(ctx, spoke, baseline)
	}
}

func poolSpoke() *clients.Settings {
	if OCloudConfig.MCPPRName == "" && OCloudConfig.MCPSpokeKubeconfig == "" {
		Skip("Set ECO_OCLOUD_MCP_PR_NAME and ECO_OCLOUD_MCP_SPOKE_KUBECONFIG to verify multiple MCPs")
	}

	Expect(OCloudConfig.MCPPRName).NotTo(BeEmpty())
	Expect(OCloudConfig.MCPSpokeKubeconfig).NotTo(BeEmpty())
	Expect(HubAPIClient).NotTo(BeNil())

	spoke := clients.New(OCloudConfig.MCPSpokeKubeconfig)
	Expect(spoke).NotTo(BeNil(), "cannot initialize the MCP spoke client")

	return spoke
}

func readPoolSnapshot(spoke *clients.Settings) (*poolSnapshot, error) {
	request, err := oran.PullPR(HubAPIClient, OCloudConfig.MCPPRName)
	if err != nil {
		return nil, fmt.Errorf("read provisioning request: %w", err)
	}

	groups, err := requestedPools(request.Object.Spec.TemplateParameters.Raw)
	if err != nil {
		return nil, err
	}

	pools, err := mco.ListMCP(spoke)
	if err != nil {
		return nil, fmt.Errorf("list spoke pools: %w", err)
	}

	hosts, err := nodes.List(spoke)
	if err != nil {
		return nil, fmt.Errorf("list spoke nodes: %w", err)
	}

	sample := &poolSnapshot{request: request.Object, groups: groups,
		hosts: make(map[string]*corev1.Node), pools: make(map[string]*mcv1.MachineConfigPool)}

	for _, pool := range pools {
		sample.pools[pool.Object.Name] = pool.Object
	}

	for _, host := range hosts {
		sample.hosts[host.Object.Name] = host.Object
	}

	return sample, nil
}

func requestedPools(raw []byte) (map[string]string, error) {
	var parameters struct {
		ClusterInstanceParameters struct {
			NodeGroups []struct {
				Name  string
				Nodes []struct{ HostName string }
			}
		}
	}
	if err := json.Unmarshal(raw, &parameters); err != nil {
		return nil, fmt.Errorf("decode requested groups: %w", err)
	}

	groups := map[string]bool{}
	hosts := map[string]string{}

	for _, group := range parameters.ClusterInstanceParameters.NodeGroups {
		if group.Name == "" || groups[group.Name] || len(group.Nodes) == 0 {
			return nil, fmt.Errorf("empty or repeated group %q", group.Name)
		}

		groups[group.Name] = true
		for _, node := range group.Nodes {
			if node.HostName == "" || hosts[node.HostName] != "" {
				return nil, fmt.Errorf("empty or repeated hostname")
			}

			hosts[node.HostName] = group.Name
		}
	}

	if !groups["master"] || len(groups) < 3 {
		return nil, fmt.Errorf("require master and at least two worker groups")
	}

	return hosts, nil
}

func (sample *poolSnapshot) validate() error {
	request := sample.request
	if request.DeletionTimestamp != nil || request.Status.ObservedGeneration != request.Generation ||
		request.Status.ProvisioningStatus.ProvisioningPhase != provisioning.StateFulfilled {
		return fmt.Errorf("generation %d is not fulfilled", request.Generation)
	}

	if err := sample.validateMembership(); err != nil {
		return err
	}

	profiles, err := requestedProfiles(request.Spec.TemplateParameters.Raw)
	if err != nil {
		return err
	}

	allocated := map[string]string{}

	for _, resource := range request.Status.Extensions.InfrastructureResourceStatuses {
		allocation, err := oran.PullAllocatedNode(HubAPIClient, resource.ResourceId, ocloudparams.OranO2ImsNamespace)
		if err != nil {
			return fmt.Errorf("read allocation %s: %w", resource.ResourceId, err)
		}

		node := allocation.Object

		host := node.Status.Hostname
		if host == "" {
			host = request.Status.Extensions.AllocatedNodeHostMap[node.Name]
		}

		if host == "" || allocated[host] != "" || node.DeletionTimestamp != nil ||
			node.Spec.NodeAllocationRequest != request.Name {
			return fmt.Errorf("invalid allocation %s for %s", node.Name, host)
		}

		if profile := profiles[node.Spec.GroupName]; profile != "" &&
			(node.Spec.HwProfile != profile || node.Status.HwProfile != profile) {
			return fmt.Errorf("hardware profile for %s has not converged", host)
		}

		allocated[host] = node.Spec.GroupName
	}

	if !maps.Equal(allocated, sample.groups) {
		return fmt.Errorf("allocated host groups differ from the request")
	}

	return nil
}

func (sample *poolSnapshot) validateMembership() error {
	counts := poolSizes(sample.groups)
	selectors := make(map[string]labels.Selector)

	for name, count := range counts {
		pool := sample.pools[name]
		if err := poolConverged(pool, count); err != nil {
			return fmt.Errorf("pool %s: %w", name, err)
		}

		selector, err := metav1.LabelSelectorAsSelector(pool.Spec.NodeSelector)
		if err != nil || selector.Empty() {
			return fmt.Errorf("invalid or empty selector on pool %s", name)
		}

		selectors[name] = selector
	}

	remaining := maps.Clone(sample.hosts)
	for hostname, group := range sample.groups {
		node := sample.node(hostname)
		if node == nil || remaining[node.Name] == nil {
			return fmt.Errorf("missing or ambiguous node for %s", hostname)
		}

		delete(remaining, node.Name)

		for name, selector := range selectors {
			if selector.Matches(labels.Set(node.Labels)) != (group == name) {
				return fmt.Errorf("node %s expected in %s has incorrect membership in %s", hostname, group, name)
			}
		}

		target := sample.pools[group].Spec.Configuration.Name
		if !poolNodeReady(node) || node.Annotations["machineconfiguration.openshift.io/currentConfig"] != target ||
			node.Annotations["machineconfiguration.openshift.io/desiredConfig"] != target {
			return fmt.Errorf("node %s is not ready at the target config for %s", hostname, group)
		}
	}

	if len(remaining) > 0 {
		return fmt.Errorf("unexpected nodes on the spoke")
	}

	return nil
}

func (sample *poolSnapshot) node(host string) *corev1.Node {
	if node := sample.hosts[host]; node != nil {
		return node
	}

	short, _, _ := strings.Cut(host, ".")

	return sample.hosts[short]
}

func poolSizes(groups map[string]string) map[string]int {
	counts := map[string]int{}
	for _, group := range groups {
		counts[group]++
	}

	return counts
}

func poolNodeReady(node *corev1.Node) bool {
	if node.DeletionTimestamp != nil || node.Spec.Unschedulable {
		return false
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

func poolConverged(pool *mcv1.MachineConfigPool, count int) error {
	if pool == nil || pool.DeletionTimestamp != nil || pool.Spec.Paused || pool.Spec.NodeSelector == nil {
		return fmt.Errorf("missing, deleting, paused or missing node selector")
	}

	status := pool.Status
	if status.ObservedGeneration != pool.Generation || pool.Spec.Configuration.Name == "" ||
		status.Configuration.Name != pool.Spec.Configuration.Name {
		return fmt.Errorf("stale generation or rendered configuration")
	}

	if int(status.MachineCount) != count || int(status.UpdatedMachineCount) != count ||
		int(status.ReadyMachineCount) != count || status.UnavailableMachineCount != 0 || status.DegradedMachineCount != 0 {
		return fmt.Errorf("expected %d updated, ready machines, got %d updated, %d ready",
			count, status.UpdatedMachineCount, status.ReadyMachineCount)
	}

	conditions := map[mcv1.MachineConfigPoolConditionType]corev1.ConditionStatus{}
	for _, condition := range status.Conditions {
		conditions[condition.Type] = condition.Status
	}

	if conditions[mcv1.MachineConfigPoolUpdated] != corev1.ConditionTrue ||
		conditions[mcv1.MachineConfigPoolUpdating] != corev1.ConditionFalse ||
		conditions[mcv1.MachineConfigPoolDegraded] != corev1.ConditionFalse {
		return fmt.Errorf("conditions have not converged")
	}

	return nil
}

func requestedProfiles(raw []byte) (map[string]string, error) {
	var parameters struct {
		HwMgmtParameters struct {
			NodeGroupData []struct{ Name, HwProfile string }
		}
	}
	if err := json.Unmarshal(raw, &parameters); err != nil {
		return nil, fmt.Errorf("decode profile requests: %w", err)
	}

	profiles := map[string]string{}
	for _, group := range parameters.HwMgmtParameters.NodeGroupData {
		if _, duplicate := profiles[group.Name]; duplicate {
			return nil, fmt.Errorf("duplicate hardware group %s", group.Name)
		}

		profiles[group.Name] = group.HwProfile
	}

	return profiles, nil
}
