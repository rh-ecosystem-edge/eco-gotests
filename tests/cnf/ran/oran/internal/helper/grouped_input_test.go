//go:build unit_test

package helper

import (
	"encoding/json"
	"strings"
	"testing"

	hardware "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGroupedHostMapping(t *testing.T) {
	t.Parallel()

	const spec = `{"nodes":[
        {"hostName":"b","role":"worker","bootMACAddress":"BB","bmcAddress":"bmc-b",
         "bmcCredentialsName":{"name":"ref-b"},"nodeNetwork":{"interfaces":[{"name":"eth0","macAddress":"bb"}]}},
        {"hostName":"a","role":"master","bootMACAddress":"aa","bmcAddress":"bmc-a",
         "bmcCredentialsName":{"name":"ref-a"},"nodeNetwork":{"interfaces":[{"name":"eth0","macAddress":"aa"}],
         "config":{"interfaces":[{"name":"eth0","ipv6":{"address":[{"ip":"2001:db8::1","prefix-length":64}]}}]}}}]}`

	var input groupedInput
	require.NoError(t, json.Unmarshal([]byte(`{"nodeGroups":[
        {"name":"control","nodes":[{"hostName":"a","nodeNetwork":{"interfaces":[
            {"name":"eth0","addresses":{"ipv6":["2001:0db8::1/64"]}}]}}]},
        {"name":"blue","nodes":[{"hostName":"b"}]}]}`), &input))

	roles, err := hostRoles(input, map[string]string{"control": "master", "blue": "worker"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"a": "master", "b": "worker"}, roles)

	_, err = hostRoles(input, map[string]string{"control": "master"})
	require.ErrorContains(t, err, "blue")

	var groups []groupDefaults
	require.NoError(t, yaml.Unmarshal([]byte(`
- name: blue
  role: worker
  nodeNetwork: &net
    interfaces: [{name: eth0, label: boot-interface}]
- name: control
  role: master
  nodeNetwork: *net
`), &groups))

	allocations := map[string]*oran.AllocatedNodeBuilder{
		"1": inputAllocation("a", "control", "aa"),
		"2": inputAllocation("b", "blue", "bb"),
	}

	require.NoError(t, checkGroupedHosts(input, groups, []byte(spec), allocations))

	for _, testCase := range []struct{ name, from, to string }{
		{"unknown host", `"a"`, `"c"`},
		{"duplicate host", `"b"`, `"a"`},
		{"wrong installer role", "worker", "master"},
		{"swapped boot MAC", "BB", "aa"},
		{"cross-mapped BMC", "bmc-a", "bmc-b"},
		{"wrong credential", "ref-a", "ref-b"},
		{"wrong interface", `"bb"`, `"aa"`},
		{"wrong IP", "::1", "::2"},
		{"wrong prefix", "64", "48"},
		{"leaked label", `"macAddress":"aa"`, `"macAddress":"aa","label":"boot-interface"`},
		{"leaked group", "\"nodes\"", "\"nodeGroups\":[],\"nodes\""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			raw := strings.Replace(spec, testCase.from, testCase.to, 1)
			err := checkGroupedHosts(input, groups, []byte(raw), allocations)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "ref-a")
			assert.NotContains(t, err.Error(), "2001:")
		})
	}
}

func TestGroupedSNOAllocation(t *testing.T) {
	t.Parallel()

	var input groupedInput
	require.NoError(t, json.Unmarshal([]byte(`{"nodeGroups":[{"name":"sno","nodes":[{"hostName":"a"}]}]}`), &input))

	spec := []byte(`{"nodes":[{"hostName":"a","role":"master","bootMACAddress":"aa",
        "bmcAddress":"bmc-a","bmcCredentialsName":{"name":"ref-a"}}]}`)
	groups := []groupDefaults{{Name: "sno", Role: "master"}}
	allocation := inputAllocation("a", "sno", "aa")
	allocations := map[string]*oran.AllocatedNodeBuilder{"one": allocation}

	allocation.Object.Status.Hostname = ""

	require.NoError(t, checkGroupedHosts(input, groups, spec, allocations))

	allocation.Object.Status.Hostname = "other"

	require.ErrorContains(t, checkGroupedHosts(input, groups, spec, allocations), "hostname mismatch")

	allocation.Object.Status.Hostname = ""
	allocations["two"] = inputAllocation("other", "sno", "aa")
	require.ErrorContains(t, checkGroupedHosts(input, groups, spec, allocations), "duplicate allocated")
}

func inputAllocation(host, group, mac string) *oran.AllocatedNodeBuilder {
	return &oran.AllocatedNodeBuilder{Object: &hardware.AllocatedNode{
		Spec: hardware.AllocatedNodeSpec{GroupName: group},
		Status: hardware.AllocatedNodeStatus{
			Hostname:   host,
			BMC:        &hardware.BMC{Address: "bmc-" + host, CredentialsName: "ref-" + host},
			Interfaces: []*hardware.Interface{{Label: "boot-interface", MACAddress: mac}},
		},
	}}
}

func TestUniqueLiveTemplate(t *testing.T) {
	t.Parallel()

	template := func(namespace, version string) *oran.ClusterTemplateBuilder {
		return &oran.ClusterTemplateBuilder{Object: &provisioning.ClusterTemplate{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "edge." + version},
			Spec:       provisioning.ClusterTemplateSpec{Name: "edge", Version: version},
		}}
	}

	current := template("a", "v2")
	candidates := []*oran.ClusterTemplateBuilder{template("a", "v1"), current}
	selected, err := uniqueLiveTemplate(candidates, "edge", "v2")
	require.NoError(t, err)
	assert.Same(t, current, selected)

	_, err = uniqueLiveTemplate(candidates, "edge", "v3")
	require.ErrorContains(t, err, "no active")

	_, err = uniqueLiveTemplate(append(candidates, template("b", "v2")), "edge", "v2")
	require.ErrorContains(t, err, "ambiguous")

	now := metav1.Now()
	current.Object.DeletionTimestamp = &now
	_, err = uniqueLiveTemplate(candidates, "edge", "v2")
	require.ErrorContains(t, err, "no active")
}

func TestGroupedProfiles(t *testing.T) {
	t.Parallel()

	template := &oran.ClusterTemplateBuilder{Object: &provisioning.ClusterTemplate{}}
	template.Object.Spec.TemplateDefaults.HwMgmtDefaults.NodeGroupData = []hardware.NodeGroupData{
		{Name: "blue", Role: "worker", HwProfile: "first"},
		{Name: "green", Role: "worker", HwProfile: "second"},
		{Name: "master", Role: "master"},
	}

	const input = `{"clusterInstanceParameters":{"nodeGroups":[
 {"name":"master","nodes":[{}]},{"name":"blue","nodes":[{}]},{"name":"green","nodes":[{}]}]},
 "hwMgmtParameters":{"nodeGroupData":`

	profiles, err := expectedHwProfilesByGroup(template, []byte(input+`[
 {"name":"green","hwProfile":"override"},{"name":"master","hwProfile":"control"}]}}`))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"blue": "first", "green": "override", "master": "control"}, profiles)

	_, err = expectedHwProfilesByGroup(template, []byte(input+`[]}}`))
	require.ErrorContains(t, err, "master")
	_, err = expectedHwProfilesByGroup(template, []byte(input+`[{"name":"blue"},{"name":"blue"}]}}`))
	require.ErrorContains(t, err, "duplicate")

	_, err = expectedHwProfilesByGroup(template, []byte(input))
	require.ErrorContains(t, err, "decode")
	profiles, err = expectedHwProfilesByGroup(template, []byte(`{"clusterInstanceParameters":{"nodes":[{}]}}`))
	require.NoError(t, err)
	assert.Equal(t, "first", profiles["blue"])
}
