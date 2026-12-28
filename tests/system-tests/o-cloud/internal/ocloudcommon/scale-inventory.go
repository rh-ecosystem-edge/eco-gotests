package ocloudcommon

import (
	"fmt"
	"maps"
	"slices"
	"time"

	metal3 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/siteconfig"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudparams"
	"k8s.io/apimachinery/pkg/types"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const allocationLabel = "clcm.openshift.io/allocated-node"

type scaleAllocation struct {
	name     string
	uid      types.UID
	hardware types.NamespacedName
	group    string
}

type scaleInventory map[string]scaleAllocation

func readScaleInventory(request *provisioning.ProvisioningRequest, hosts []string) (scaleInventory, error) {
	if err := checkScaleRendering(request, hosts); err != nil {
		return nil, err
	}

	namespace := ocloudparams.OranO2ImsNamespace

	nar, err := oran.PullNodeAllocationRequest(HubAPIClient, request.Name, namespace)
	if err != nil {
		return nil, fmt.Errorf("read node allocation request: %w", err)
	}

	allocations, err := oran.ListAllocatedNodes(HubAPIClient, runtimeclient.ListOptions{Namespace: namespace})
	if err != nil {
		return nil, fmt.Errorf("list allocations: %w", err)
	}

	inventory := scaleInventory{}
	names := map[string]string{}

	for _, entry := range allocations {
		node := entry.Object
		if node.Spec.NodeAllocationRequest != nar.Object.Name {
			continue
		}

		host := node.Status.Hostname
		if host == "" {
			host = request.Status.Extensions.AllocatedNodeHostMap[node.Name]
		}

		if _, exists := inventory[host]; exists || node.DeletionTimestamp != nil || !slices.Contains(hosts, host) {
			return nil, fmt.Errorf("duplicate, deleting or unexpected allocation %s", node.Name)
		}

		hardware := types.NamespacedName{Name: node.Spec.HwMgrNodeId, Namespace: node.Spec.HwMgrNodeNs}

		server, err := bmh.Pull(HubAPIClient, hardware.Name, hardware.Namespace)
		if err != nil {
			return nil, fmt.Errorf("read hardware for %s: %w", host, err)
		}

		if server.Object.Labels[allocationLabel] != node.Name ||
			server.Object.Status.Provisioning.State != metal3.StateProvisioned {
			return nil, fmt.Errorf("hardware for %s is not provisioned under allocation %s", host, node.Name)
		}

		inventory[host] = scaleAllocation{
			name: node.Name, uid: node.UID, hardware: hardware, group: node.Spec.GroupName,
		}
		names[node.Name] = host
	}

	if len(inventory) != len(hosts) {
		return nil, fmt.Errorf("expected %d nodes in NAR and allocation inventory", len(hosts))
	}

	if err := checkScaleNodeNames(nar.Object.Status.Properties.NodeNames, names); err != nil {
		return nil, err
	}

	if err := checkScaleReferences(request, names, hosts); err != nil {
		return nil, err
	}

	return inventory, nil
}

func checkScaleReferences(request *provisioning.ProvisioningRequest,
	allocations map[string]string, hosts []string) error {
	extensions := request.Status.Extensions
	for id, host := range extensions.AllocatedNodeHostMap {
		if allocations[id] == "" || allocations[id] != host {
			return fmt.Errorf("unexpected host map entry for %s", id)
		}
	}

	resources := map[string]struct{}{}
	for _, entry := range extensions.InfrastructureResourceStatuses {
		resources[entry.ResourceId] = struct{}{}
	}

	if len(extensions.InfrastructureResourceStatuses) != len(hosts) ||
		!maps.Equal(resources, scaleHostnameSet(slices.Collect(maps.Keys(allocations)))) {
		return fmt.Errorf("infrastructure resources do not match allocations")
	}

	return nil
}

func checkScaleRendering(request *provisioning.ProvisioningRequest, hosts []string) error {
	details := request.Status.Extensions.ClusterDetails
	if details == nil || details.Name == "" {
		return fmt.Errorf("missing cluster identity")
	}

	instance, err := siteconfig.PullClusterInstance(HubAPIClient, details.Name, details.Name)
	if err != nil {
		return fmt.Errorf("read ClusterInstance: %w", err)
	}

	rendered := map[string]struct{}{}
	for _, node := range instance.Object.Spec.Nodes {
		rendered[node.HostName] = struct{}{}
	}

	if len(instance.Object.Spec.Nodes) != len(hosts) || !maps.Equal(rendered, scaleHostnameSet(hosts)) {
		return fmt.Errorf("rendered hosts differ from scale target")
	}

	return nil
}

func (baseline scaleInventory) verify(ctx SpecContext, request *provisioning.ProvisioningRequest, hosts []string,
	selected map[string]struct{}, original map[string]*nodes.Builder, restored bool, timeout time.Duration) {
	By("Checking rendered hosts, allocation ownership and retained identities")
	Eventually(func() error {
		live, err := oran.PullPR(HubAPIClient, request.Name)
		if err != nil {
			return err
		}

		if err := checkScaleOwnership(request, live.Object); err != nil {
			return StopTrying("request changed").Wrap(err)
		}

		current, err := readScaleInventory(live.Object, hosts)
		if err != nil {
			return err
		}

		spoke, err := listScaleSpokeNodes()
		if err != nil {
			return err
		}

		if len(spoke) != len(hosts) {
			return fmt.Errorf("unexpected spoke node count")
		}

		if err := verifyScaleIdentities(original, spoke, selected); err != nil {
			return err
		}

		if err := baseline.checkAllocations(current, selected, restored); err != nil {
			return err
		}

		if !restored {
			return baseline.verifyRelease(selected)
		}

		return nil
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(scaleSpokePollInterval).Should(Succeed())
}

func verifyScaleIdentities(before, after map[string]*nodes.Builder, selected map[string]struct{}) error {
	for name, original := range before {
		current := after[name]

		_, target := selected[name]
		if target && current == nil {
			continue
		}

		if !scaleNodeReady(current) || current.Object.UID == "" {
			return fmt.Errorf("node %s is missing or not ready", name)
		}

		sameIdentity := current.Object.UID == original.Object.UID
		if target && sameIdentity {
			return fmt.Errorf("worker %s still has its original UID after reinstallation", name)
		}

		if !target && !sameIdentity {
			return fmt.Errorf("unexpected node identity for %s after scaling", name)
		}
	}

	return nil
}

func (baseline scaleInventory) checkAllocations(current scaleInventory,
	selected map[string]struct{}, restored bool) error {
	for host, previous := range baseline {
		live, found := current[host]
		if _, target := selected[host]; !target {
			if !found || live != previous {
				return fmt.Errorf("retained allocation for %s changed", host)
			}

			continue
		}

		if found != restored || (found && (live.uid == previous.uid || live.group != previous.group)) {
			return fmt.Errorf("expected a released or freshly allocated target in the same group for %s", host)
		}
	}

	return nil
}

func (baseline scaleInventory) verifyRelease(selected map[string]struct{}) error {
	for host := range selected {
		key := baseline[host].hardware

		server, err := bmh.Pull(HubAPIClient, key.Name, key.Namespace)
		if err != nil {
			return fmt.Errorf("read released hardware for %s: %w", host, err)
		}

		if err := checkReleasedHardware(server.Object); err != nil {
			return fmt.Errorf("%s: %w", host, err)
		}
	}

	return nil
}

func checkReleasedHardware(server *metal3.BareMetalHost) error {
	if server.Status.Provisioning.State != metal3.StateAvailable || server.Spec.Online ||
		server.Spec.ConsumerRef != nil || server.Labels[allocationLabel] != "" {
		return fmt.Errorf("hardware is not available, offline and unclaimed")
	}

	return nil
}

func checkScaleNodeNames(nodeNames []string, allocations map[string]string) error {
	if len(nodeNames) != len(allocations) ||
		!maps.Equal(scaleHostnameSet(nodeNames), scaleHostnameSet(slices.Collect(maps.Keys(allocations)))) {
		return fmt.Errorf("NAR nodeNames do not match live allocations")
	}

	return nil
}
