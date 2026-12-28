package helper

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"time"

	hardware "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	siteconfig "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/siteconfig/v1alpha1"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/tsparams"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// Only decode the fields used for correlation. Avoid including raw inventory or network values in failures.
type groupedInput struct {
	ClusterName string
	NodeGroups  []struct {
		Name  string
		Nodes []struct {
			HostName    string
			NodeNetwork struct{ Interfaces []requestedNIC }
		}
	}
}

type requestedNIC struct {
	Name      string
	Addresses map[string][]string
}

type groupDefaults struct {
	Name        string
	Role        string
	NodeNetwork struct {
		Interfaces []struct{ Name, Label string }
	} `yaml:"nodeNetwork"`
}

type renderedHost struct {
	Name                                       json.RawMessage
	HostName, Role, BootMACAddress, BMCAddress string
	BMCCredentialsName                         struct{ Name string }
	NodeNetwork                                struct {
		Interfaces []struct {
			Name, MACAddress string
			Addresses, Label json.RawMessage
		}
		Config struct{ Interfaces []networkConfig }
	}
}

type networkConfig struct {
	Name       string
	IPv4, IPv6 struct {
		Address []struct {
			IP     string
			Prefix int `json:"prefix-length"`
		}
	}
}

func verifyGroupedInput(request *oran.ProvisioningRequestBuilder, template *oran.ClusterTemplateBuilder,
	allocations map[string]*oran.AllocatedNodeBuilder) error {
	var parameters struct{ ClusterInstanceParameters groupedInput }

	if err := json.Unmarshal(request.Object.Spec.TemplateParameters.Raw, &parameters); err != nil {
		return fmt.Errorf("decode clusterInstanceParameters: %w", err)
	}

	input := parameters.ClusterInstanceParameters
	if input.NodeGroups == nil {
		return nil // Legacy flat requests have no group expansion to inspect.
	}

	defaults, err := configmap.Pull(HubAPIClient, template.Object.Spec.TemplateDefaults.ClusterInstanceDefaults,
		template.Object.Namespace)
	if err != nil {
		return fmt.Errorf("read ClusterInstance defaults: %w", err)
	}

	var shared struct {
		Groups []groupDefaults `yaml:"nodeGroups"`
	}

	if err := yaml.Unmarshal([]byte(defaults.Object.Data[tsparams.ClusterInstanceDefaultsKey]), &shared); err != nil {
		return fmt.Errorf("invalid ClusterInstance group defaults")
	}

	// Read the raw object so a typed client cannot silently discard leaked O-Cloud fields.
	instance := &unstructured.Unstructured{}
	instance.SetGroupVersionKind(siteconfig.GroupVersion.WithKind("ClusterInstance"))

	key := types.NamespacedName{Name: input.ClusterName, Namespace: input.ClusterName}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	if err := HubAPIClient.Get(ctx, key, instance); err != nil {
		return fmt.Errorf("read ClusterInstance %s: %w", key, err)
	}

	spec, err := json.Marshal(instance.Object["spec"])
	if err != nil {
		return fmt.Errorf("read rendered spec: %w", err)
	}

	return checkGroupedHosts(input, shared.Groups, spec, allocations)
}

func checkGroupedHosts(input groupedInput, defaults []groupDefaults, spec []byte,
	allocations map[string]*oran.AllocatedNodeBuilder) error {
	var rendered struct {
		NodeGroups json.RawMessage
		Nodes      []renderedHost
	}

	if err := json.Unmarshal(spec, &rendered); err != nil {
		return fmt.Errorf("decode rendered hosts: %w", err)
	}

	if rendered.NodeGroups != nil || len(rendered.Nodes) == 0 {
		return fmt.Errorf("expected flat ClusterInstance nodes")
	}

	hosts := make(map[string]renderedHost)
	for _, node := range rendered.Nodes {
		if _, duplicate := hosts[node.HostName]; duplicate || node.HostName == "" || node.Name != nil {
			return fmt.Errorf("invalid or repeated rendered host %q", node.HostName)
		}

		hosts[node.HostName] = node
	}

	byMAC, err := indexBootInterfaces(allocations)
	if err != nil {
		return err
	}

	groups := make(map[string]groupDefaults)
	for _, group := range defaults {
		if _, duplicate := groups[group.Name]; duplicate || group.Name == "" || group.Role == "" {
			return fmt.Errorf("invalid defaults for group %q", group.Name)
		}

		groups[group.Name] = group
	}

	for _, group := range input.NodeGroups {
		shared, found := groups[group.Name]
		if !found {
			return fmt.Errorf("missing or repeated group %q", group.Name)
		}

		delete(groups, group.Name)

		for _, host := range group.Nodes {
			node, found := hosts[host.HostName]
			if !found {
				return fmt.Errorf("missing or repeated request host %q", host.HostName)
			}

			delete(hosts, host.HostName)

			key := strings.ToLower(node.BootMACAddress)
			if err := checkRenderedHost(node, shared, host.NodeNetwork.Interfaces, byMAC[key]); err != nil {
				return fmt.Errorf("host %s: %w", host.HostName, err)
			}

			delete(byMAC, key)
		}
	}

	if len(hosts)+len(byMAC) > 0 {
		return fmt.Errorf("unexpected rendered hosts or allocations")
	}

	return nil
}

func indexBootInterfaces(
	allocations map[string]*oran.AllocatedNodeBuilder) (map[string]*hardware.AllocatedNode, error) {
	byMAC := make(map[string]*hardware.AllocatedNode)

	for _, allocation := range allocations {
		macs, err := physicalMACs(allocation.Object)
		if err != nil {
			return nil, err
		}

		boot := macs["boot-interface"]
		if boot == "" || byMAC[boot] != nil {
			return nil, fmt.Errorf("missing or duplicate allocated boot interface")
		}

		byMAC[boot] = allocation.Object
	}

	return byMAC, nil
}

func physicalMACs(node *hardware.AllocatedNode) (map[string]string, error) {
	macs := make(map[string]string)

	for _, nic := range node.Status.Interfaces {
		if nic == nil || nic.Label == "" {
			continue
		}

		if nic.MACAddress == "" || macs[nic.Label] != "" {
			return nil, fmt.Errorf("ambiguous physical interface label")
		}

		macs[nic.Label] = strings.ToLower(nic.MACAddress)
	}

	return macs, nil
}

func checkRenderedHost(node renderedHost, group groupDefaults, requested []requestedNIC,
	allocation *hardware.AllocatedNode) error {
	if allocation == nil || allocation.Spec.GroupName != group.Name || node.Role != group.Role {
		return fmt.Errorf("incorrect allocation, group or installer role")
	}

	// Single-node allocations can omit hostname. Never override a supplied hostname with a MAC match.
	if name := allocation.Status.Hostname; name != "" && name != node.HostName {
		return fmt.Errorf("allocation hostname mismatch")
	}

	bmc := allocation.Status.BMC
	if bmc == nil || bmc.Address == "" || bmc.CredentialsName == "" || node.BMCAddress != bmc.Address ||
		node.BMCCredentialsName.Name != bmc.CredentialsName {
		return fmt.Errorf("BMC or credential reference mismatch")
	}

	physical, err := physicalMACs(allocation)
	if err != nil {
		return err
	}

	expected := make(map[string]string)
	for _, nic := range group.NodeNetwork.Interfaces {
		if physical[nic.Label] == "" || expected[nic.Name] != "" {
			return fmt.Errorf("missing or ambiguous interface mapping")
		}

		expected[nic.Name] = physical[nic.Label]
	}

	for _, nic := range node.NodeNetwork.Interfaces {
		if nic.Addresses != nil || nic.Label != nil || nic.MACAddress == "" ||
			strings.ToLower(nic.MACAddress) != expected[nic.Name] {
			return fmt.Errorf("incorrect rendered interface %q", nic.Name)
		}

		delete(expected, nic.Name)
	}

	if len(expected) != 0 {
		return fmt.Errorf("missing rendered interface")
	}

	return checkAddresses(requested, node.NodeNetwork.Config.Interfaces)
}

func checkAddresses(requested []requestedNIC, rendered []networkConfig) error {
	configs := make(map[string]networkConfig)
	for _, nic := range rendered {
		if _, found := configs[nic.Name]; found {
			return fmt.Errorf("duplicate network config for %q", nic.Name)
		}

		configs[nic.Name] = nic
	}

	for _, nic := range requested {
		if len(nic.Addresses) == 0 {
			continue
		}

		config, found := configs[nic.Name]
		if !found {
			return fmt.Errorf("missing or repeated network config for %q", nic.Name)
		}

		delete(configs, nic.Name)

		for family, cidrs := range nic.Addresses {
			addresses := config.IPv4.Address
			if family == "ipv6" {
				addresses = config.IPv6.Address
			}

			if (family != "ipv4" && family != "ipv6") || len(cidrs) != len(addresses) {
				return fmt.Errorf("wrong address family or count on %q", nic.Name)
			}

			for index, cidr := range cidrs {
				prefix, err := netip.ParsePrefix(cidr)

				actual, parseErr := netip.ParseAddr(addresses[index].IP)
				if err != nil || parseErr != nil || actual.Is4() != (family == "ipv4") ||
					prefix.Addr() != actual || prefix.Bits() != addresses[index].Prefix {
					return fmt.Errorf("address or prefix mismatch on %q", nic.Name)
				}
			}
		}
	}

	return nil
}

// ProvisionedHostRoles resolves named groups using installer roles from the active ClusterTemplate.
// An empty mapping selects the existing flat-node role checks.
func ProvisionedHostRoles(request *oran.ProvisioningRequestBuilder) (map[string]string, error) {
	var parameters struct{ ClusterInstanceParameters groupedInput }
	if err := json.Unmarshal(request.Object.Spec.TemplateParameters.Raw, &parameters); err != nil {
		return nil, err
	}

	input := parameters.ClusterInstanceParameters
	if input.NodeGroups == nil {
		return map[string]string{}, nil
	}

	roles, err := NodeGroupRolesByName(request)
	if err != nil {
		return nil, err
	}

	return hostRoles(input, roles)
}

func hostRoles(input groupedInput, roles map[string]string) (map[string]string, error) {
	hosts := map[string]string{}

	for _, group := range input.NodeGroups {
		role := roles[group.Name]
		if role != "master" && role != "worker" {
			return nil, fmt.Errorf("unknown installer role for group %s", group.Name)
		}

		for _, node := range group.Nodes {
			if node.HostName == "" || hosts[node.HostName] != "" {
				return nil, fmt.Errorf("empty or repeated host")
			}

			hosts[node.HostName] = role
		}
	}

	return hosts, nil
}
