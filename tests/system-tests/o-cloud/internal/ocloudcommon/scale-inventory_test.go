//go:build unit_test

package ocloudcommon

import (
	"testing"

	metal3 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestScaleOwnership(t *testing.T) {
	t.Parallel()

	baseline := &provisioning.ProvisioningRequest{ObjectMeta: metav1.ObjectMeta{
		UID: "original", Generation: 2, ResourceVersion: "10",
	}}
	live := baseline.DeepCopy()
	live.ResourceVersion = "11"
	live.Status.ObservedGeneration = 2
	require.NoError(t, checkScaleOwnership(baseline, live), "status-only updates are safe")

	for name, change := range map[string]func(*provisioning.ProvisioningRequest){
		"replaced":         func(request *provisioning.ProvisioningRequest) { request.UID = "other" },
		"concurrent edit":  func(request *provisioning.ProvisioningRequest) { request.Generation++ },
		"changed template": func(request *provisioning.ProvisioningRequest) { request.Spec.TemplateVersion = "different" },
		"deleting": func(request *provisioning.ProvisioningRequest) {
			now := metav1.Now()
			request.DeletionTimestamp = &now
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := baseline.DeepCopy()
			change(changed)
			require.ErrorContains(t, checkScaleOwnership(baseline, changed), "refusing")
		})
	}
}

func TestScaleAllocationLifecycle(t *testing.T) {
	t.Parallel()

	before := scaleInventory{"a": {uid: "uid-a", group: "blue"}, "b": {uid: "uid-b", group: "green"}}
	current := scaleInventory{"a": before["a"]}
	selected := scaleHostnameSet([]string{"b"})

	require.NoError(t, before.checkAllocations(current, selected, false))
	require.Error(t, before.checkAllocations(before, selected, false))
	require.Error(t, before.checkAllocations(before, selected, true))

	current["b"] = scaleAllocation{uid: "replacement", group: "blue"}
	require.Error(t, before.checkAllocations(current, selected, true))
	current["b"] = scaleAllocation{uid: "replacement", group: "green"}
	require.NoError(t, before.checkAllocations(current, selected, true))
	current["a"] = scaleAllocation{uid: "changed", group: "blue"}
	require.Error(t, before.checkAllocations(current, selected, true))
}

func TestScaleHardwareRelease(t *testing.T) {
	t.Parallel()

	server := &metal3.BareMetalHost{}
	server.Status.Provisioning.State = metal3.StateAvailable
	require.NoError(t, checkReleasedHardware(server))
	server.Labels = map[string]string{allocationLabel: "stale"}
	require.Error(t, checkReleasedHardware(server))
	delete(server.Labels, allocationLabel)
	server.Spec.Online = true
	require.Error(t, checkReleasedHardware(server))
	server.Spec.Online = false
	server.Spec.ConsumerRef = &corev1.ObjectReference{Name: "consumer"}
	require.Error(t, checkReleasedHardware(server))
	server.Spec.ConsumerRef = nil
	server.Status.Provisioning.State = metal3.StateProvisioned
	require.Error(t, checkReleasedHardware(server))
}

func TestScaleRetainedNodeIdentities(t *testing.T) {
	t.Parallel()

	original := scaleTestSpokeNodes()
	original["node-a"].Object.UID = "original"
	live := scaleTestSpokeNodes()
	node := live["node-a"].Object
	node.UID = "original"
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}

	require.NoError(t, verifyScaleIdentities(original, live, nil))

	selected := scaleHostnameSet([]string{"node-a"})
	require.Error(t, verifyScaleIdentities(original, live, selected))

	node.UID = "new"

	require.NoError(t, verifyScaleIdentities(original, live, selected))
	require.Error(t, verifyScaleIdentities(original, live, nil))

	node.Spec.Unschedulable = true

	assert.False(t, scaleNodeReady(live["node-a"]))
}

func TestStaleScaleHostMap(t *testing.T) {
	t.Parallel()

	request := &provisioning.ProvisioningRequest{}
	ext := &request.Status.Extensions
	ext.AllocatedNodeHostMap = map[string]string{"one": "a"}
	ext.InfrastructureResourceStatuses = []provisioning.InfrastructureResourceStatus{{ResourceId: "one"}}

	require.NoError(t, checkScaleReferences(request, map[string]string{"one": "a"}, []string{"a"}))

	ext.AllocatedNodeHostMap["two"] = "b"

	require.ErrorContains(t, checkScaleReferences(request, map[string]string{"one": "a"}, []string{"a"}), "host map")
	delete(ext.AllocatedNodeHostMap, "two")
	ext.InfrastructureResourceStatuses[0].ResourceId = "old"

	require.ErrorContains(t, checkScaleReferences(request, map[string]string{"one": "a"}, []string{"a"}), "infrastructure")
}

func TestScaleDrainSequence(t *testing.T) {
	t.Parallel()

	probe := scaleProbe{pods: map[types.UID]bool{"old": true}}
	original := []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: "old"}}}

	assert.True(t, probe.drained(true, nil), "cordon and probe removal can be observed together")
	assert.False(t, probe.drained(false, original))
	assert.False(t, probe.drained(true, original))
	assert.False(t, probe.drained(false, nil))
	assert.True(t, probe.drained(true, nil))
}

func TestScaleGroupReservation(t *testing.T) {
	t.Parallel()

	requested := []scaleRequestedNode{
		{hostname: "a", group: "blue"}, {hostname: "b", group: "green"},
		{hostname: "c", group: "blue"}, {hostname: "d", group: "red"},
	}
	assert.Equal(t, []string{"c"}, removableScaleWorkers(requested, []string{"a", "b", "c", "d"}))
	assert.Equal(t, []string{"b", "c"}, removableScaleWorkers(nil, []string{"a", "b", "c"}))
}

func TestScaleNodeNamesMembership(t *testing.T) {
	t.Parallel()

	allocations := map[string]string{"new-a": "worker-a", "keep-b": "worker-b"}
	require.NoError(t, checkScaleNodeNames([]string{"keep-b", "new-a"}, allocations))

	for name, names := range map[string][]string{
		"stale identity": {"old-a", "keep-b"},
		"duplicate":      {"new-a", "new-a"},
		"missing":        {"new-a"},
		"extra":          {"new-a", "keep-b", "extra"},
	} {
		t.Run(name, func(t *testing.T) { require.ErrorContains(t, checkScaleNodeNames(names, allocations), "nodeNames") })
	}
}
