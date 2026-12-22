//go:build unit_test

package ocloudcommon

import (
	"testing"

	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestRequestedPools(t *testing.T) {
	t.Parallel()

	const prefix = `{"clusterInstanceParameters":{"nodeGroups":[
        {"name":"master","nodes":[{"hostName":"m"}]},
        {"name":"blue","nodes":[{"hostName":"a"}]}`

	groups, err := requestedPools([]byte(prefix + `,{"name":"green","nodes":[{"hostName":"b"}]}]}}`))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"m": "master", "a": "blue", "b": "green"}, groups)

	for _, suffix := range []string{
		`]}}`,
		`,{"name":"green","nodes":[]}]}}`,
		`,{"name":"green","nodes":[{"hostName":"m"}]}]}}`,
		`,{"name":"blue","nodes":[{"hostName":"b"}]}]}}`,
	} {
		_, err := requestedPools([]byte(prefix + suffix))
		require.Error(t, err)
	}
}

func TestMultiplePoolConvergence(t *testing.T) {
	t.Parallel()
	require.NoError(t, poolFixture().validateMembership())

	for name, change := range map[string]func(*poolSnapshot){
		"wrong worker pool":  func(s *poolSnapshot) { s.hosts["a"].Labels["pool"] = "green" },
		"ambiguous selector": func(s *poolSnapshot) { s.pools["green"].Spec.NodeSelector.MatchLabels["pool"] = "blue" },
		"stale generation":   func(s *poolSnapshot) { s.pools["green"].Generation++ },
		"missing pool":       func(s *poolSnapshot) { delete(s.pools, "green") },
		"unavailable":        func(s *poolSnapshot) { s.pools["blue"].Status.UnavailableMachineCount = 1 },
		"paused":             func(s *poolSnapshot) { s.pools["green"].Spec.Paused = true },
		"missing condition":  func(s *poolSnapshot) { s.pools["master"].Status.Conditions = nil },
		"stale render":       func(s *poolSnapshot) { s.pools["blue"].Status.Configuration.Name = "old" },
		"cordoned":           func(s *poolSnapshot) { s.hosts["a"].Spec.Unschedulable = true },
		"unexpected node":    func(s *poolSnapshot) { s.hosts["c"] = &corev1.Node{} },
		"wrong config":       func(s *poolSnapshot) { s.hosts["b"].Annotations = nil },
		"insufficient ready": func(s *poolSnapshot) { s.pools["green"].Status.ReadyMachineCount = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			sample := poolFixture()
			change(sample)
			require.Error(t, sample.validateMembership())
		})
	}
}

func TestPoolTopologyChanges(t *testing.T) {
	t.Parallel()

	baseline := poolFixture().groups
	bigger := poolFixture().groups
	bigger["a2"] = "blue"
	require.Error(t, verifyPoolDelta(baseline, bigger, "scale"))
	bigger["b2"] = "green"
	require.NoError(t, verifyPoolDelta(baseline, bigger, "scale"))
	require.NoError(t, verifyPoolDelta(bigger, baseline, "restore"))
	bigger["a.example"] = "green"
	require.Error(t, verifyPoolDelta(baseline, bigger, "scale"))

	added := poolFixture().groups
	added["c"] = "yellow"
	require.NoError(t, verifyPoolDelta(baseline, added, "add-pool"))
	require.Error(t, verifyPoolDelta(baseline, added, "scale"))
}

func TestParallelWorkerRollout(t *testing.T) {
	t.Parallel()

	sample := poolFixture()
	rollout := poolRollout{paused: map[string]bool{}, updated: map[string]bool{}}
	sample.pools["green"].Spec.Paused = true
	sample.pools["blue"].Spec.Paused = true
	sample.hosts["m"].Spec.Unschedulable = true
	require.NoError(t, rollout.record(sample))
	sample.hosts["m"].Spec.Unschedulable = false
	require.NoError(t, rollout.record(sample))

	sample.pools["green"].Spec.Paused = false
	sample.pools["blue"].Spec.Paused = false
	sample.hosts["a"].Spec.Unschedulable = true
	require.NoError(t, rollout.record(sample))
	require.Error(t, rollout.complete(poolSizes(sample.groups), "parallel-upgrade"))

	sample.hosts["b"].Spec.Unschedulable = true
	require.NoError(t, rollout.record(sample))
	require.NoError(t, rollout.complete(poolSizes(sample.groups), "parallel-upgrade"))
}

func TestInvalidPoolTransitions(t *testing.T) {
	t.Parallel()

	baseline := poolFixture()
	sample := poolFixture()
	rollout := poolRollout{paused: map[string]bool{}, updated: map[string]bool{}}
	sample.hosts["a"].Spec.Unschedulable = true
	require.ErrorContains(t, rollout.record(sample), "before master")
	sample.pools["blue"].Status.UnavailableMachineCount = 2
	require.ErrorContains(t, rollout.record(sample), "limit")

	sample = poolFixture()
	sample.request.Generation += 2
	_, err := rollout.observe(baseline, sample, "hardware")
	require.ErrorContains(t, err, "unexpected request generation")

	sample.request.Generation--
	sample.request.Status.ObservedGeneration = sample.request.Generation
	sample.request.Status.ProvisioningStatus.ProvisioningPhase = provisioning.StateFulfilled
	sample.hosts["b"].UID = "replacement"
	_, err = rollout.observe(baseline, sample, "hardware")
	require.ErrorContains(t, err, "changed identity")
}

func poolFixture() *poolSnapshot {
	sample := &poolSnapshot{
		request: &provisioning.ProvisioningRequest{ObjectMeta: metav1.ObjectMeta{Generation: 1}},
		groups:  map[string]string{"m": "master", "a.example": "blue", "b": "green"},
		pools:   map[string]*mcv1.MachineConfigPool{},
		hosts:   map[string]*corev1.Node{},
	}

	for host, name := range map[string]string{"m": "master", "a": "blue", "b": "green"} {
		pool := &mcv1.MachineConfigPool{}
		pool.Name = name
		pool.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"pool": name}}
		pool.Spec.Configuration.Name = "rendered-" + name
		pool.Status.Configuration = pool.Spec.Configuration
		pool.Status.MachineCount = 1
		pool.Status.ReadyMachineCount = 1
		pool.Status.UpdatedMachineCount = 1
		pool.Status.Conditions = []mcv1.MachineConfigPoolCondition{
			{Type: mcv1.MachineConfigPoolUpdated, Status: corev1.ConditionTrue},
			{Type: mcv1.MachineConfigPoolUpdating, Status: corev1.ConditionFalse},
			{Type: mcv1.MachineConfigPoolDegraded, Status: corev1.ConditionFalse},
		}
		sample.pools[name] = pool
		sample.hosts[host] = &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: host, UID: types.UID(host), Labels: map[string]string{"pool": name},
				Annotations: map[string]string{
					"machineconfiguration.openshift.io/currentConfig": pool.Spec.Configuration.Name,
					"machineconfiguration.openshift.io/desiredConfig": pool.Spec.Configuration.Name,
				},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
	}

	return sample
}

func TestPoolProfileTargets(t *testing.T) {
	t.Parallel()

	before := poolFixture()
	after := poolFixture()
	before.request.Spec.TemplateParameters.Raw = []byte(`{"hwMgmtParameters":{"nodeGroupData":[
		{"name":"master","hwProfile":"old"},{"name":"blue","hwProfile":"old"},{"name":"green","hwProfile":"old"}]}}`)

	after.request.Spec.TemplateParameters.Raw = []byte(`{"hwMgmtParameters":{"nodeGroupData":[
		{"name":"green","hwProfile":"new"},{"name":"master","hwProfile":"new"},{"name":"blue","hwProfile":"new"}]}}`)
	require.NoError(t, verifyProfileChange(before, after))

	after.request.Spec.TemplateParameters.Raw = []byte(`{"hwMgmtParameters":{"nodeGroupData":[
		{"name":"master","hwProfile":"new"},{"name":"blue","hwProfile":"old"},{"name":"green","hwProfile":"new"}]}}`)
	require.ErrorContains(t, verifyProfileChange(before, after), "blue")

	after.request.Spec.TemplateParameters.Raw = []byte(`{"hwMgmtParameters":{"nodeGroupData":[
		{"name":"green","hwProfile":"new"},{"name":"green","hwProfile":"old"}]}}`)
	require.ErrorContains(t, verifyProfileChange(before, after), "duplicate")
}

func TestPoolGenerationMustBeObserved(t *testing.T) {
	t.Parallel()

	before := poolFixture()
	after := poolFixture()
	after.groups["c"] = "yellow"
	after.request.Generation++
	after.request.Status.ProvisioningStatus.ProvisioningPhase = provisioning.StateFulfilled
	after.request.Status.ObservedGeneration = before.request.Generation

	rollout := poolRollout{}
	done, err := rollout.observe(before, after, "add-pool")
	require.NoError(t, err)
	assert.False(t, done)

	after.request.Status.ObservedGeneration = after.request.Generation
	done, err = rollout.observe(before, after, "add-pool")
	require.NoError(t, err)
	assert.True(t, done)
	require.ErrorContains(t, after.validate(), "yellow", "fulfillment without the new pool must fail")
}
