//go:build unit_test

package ocloudcommon

import (
	"context"
	"testing"

	metal3 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	assisted "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/assisted/api/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func scaleAgentFixture(t *testing.T) (runtimeclient.WithWatch, runtimeclient.WithWatch,
	scaleInstallations, *provisioning.ProvisioningRequest) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, metal3.AddToScheme(scheme))
	require.NoError(t, assisted.AddToScheme(scheme))
	require.NoError(t, provisioning.AddToScheme(scheme))

	server := &metal3.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
		Name: "hardware", Namespace: "pool", UID: "hardware-uid",
		Labels: map[string]string{allocationLabel: "allocation", scaleInfraEnvLabel: "iso"},
	}}
	server.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	server.Spec.Online = true
	server.Status.Provisioning.State = metal3.StateProvisioned
	infraenv := &assisted.InfraEnv{ObjectMeta: metav1.ObjectMeta{Name: "iso", Namespace: "pool", UID: "infraenv-uid"}}
	infraenv.Spec.ClusterRef = &assisted.ClusterReference{Name: "spoke", Namespace: "spoke"}
	agent := &assisted.Agent{ObjectMeta: metav1.ObjectMeta{
		Name: "agent", Namespace: "pool", UID: "agent-uid", Labels: map[string]string{scaleAgentBMHLabel: "hardware"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "agent-install.openshift.io/v1beta1", Kind: "InfraEnv", Name: "iso", UID: infraenv.UID,
		}},
	}}
	agent.Spec.ClusterDeploymentName = &assisted.ClusterReference{Name: "spoke", Namespace: "spoke"}
	agent.Status.Inventory.Interfaces = []assisted.HostInterface{{MacAddress: "AA:BB:CC:DD:EE:FF"}}
	request := &provisioning.ProvisioningRequest{ObjectMeta: metav1.ObjectMeta{
		Name: "request", UID: "request-uid", Generation: 3,
	}}
	hub := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server, infraenv, agent, request).Build()
	spoke := fake.NewClientBuilder().WithScheme(scheme).Build()
	inventory := scaleInventory{"worker": {
		name: "allocation", hardware: types.NamespacedName{Name: server.Name, Namespace: server.Namespace},
	}}
	installations, err := captureScaleInstallations(t.Context(), hub, inventory, []string{"worker"}, "spoke")
	require.NoError(t, err)
	require.Len(t, installations, 1)
	// Model completed scale-in. Only this host becomes unclaimed, available and offline.
	delete(server.Labels, allocationLabel)
	delete(server.Labels, scaleInfraEnvLabel)
	server.Spec.Online = false
	server.Status.Provisioning.State = metal3.StateAvailable
	key := runtimeclient.ObjectKeyFromObject(server)
	live := &metal3.BareMetalHost{}
	require.NoError(t, hub.Get(t.Context(), key, live))
	require.NoError(t, hub.Delete(t.Context(), live))

	server.ResourceVersion = ""
	require.NoError(t, hub.Create(t.Context(), server))

	return hub, spoke, installations, request
}

func TestScaleStaleAgentRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	hub, spoke, installations, request := scaleAgentFixture(t)
	retained := &assisted.Agent{ObjectMeta: metav1.ObjectMeta{
		Name: "retained", Namespace: "pool", UID: "retained-uid", Labels: map[string]string{scaleAgentBMHLabel: "other-host"},
	}}
	require.NoError(t, hub.Create(ctx, retained))
	require.ErrorContains(t, installations.removed(ctx, hub), "still exists",
		"scale-in must fail before stale Agent recovery")

	observedDelete := false
	guarded := interceptor.NewClient(hub, interceptor.Funcs{Delete: func(
		ctx context.Context, apiClient runtimeclient.WithWatch,
		obj runtimeclient.Object, opts ...runtimeclient.DeleteOption) error {
		observedDelete = true
		options := &runtimeclient.DeleteOptions{}
		options.ApplyOptions(opts)
		require.NotNil(t, options.Preconditions)
		assert.Equal(t, obj.GetUID(), *options.Preconditions.UID)
		assert.Equal(t, obj.GetResourceVersion(), *options.Preconditions.ResourceVersion)

		return apiClient.Delete(ctx, obj, opts...)
	}})
	require.NoError(t, installations.retireReleased(ctx, guarded, spoke, request))
	assert.True(t, observedDelete)

	untouched := &assisted.Agent{}
	require.NoError(t, hub.Get(ctx, runtimeclient.ObjectKeyFromObject(retained), untouched))
	assert.Equal(t, retained.UID, untouched.UID)
	require.NoError(t, installations.removed(ctx, hub))
	// Once finalization completes, hardware may advance independently. No Agent is left to delete.
	server := &metal3.BareMetalHost{}
	require.NoError(t, hub.Get(ctx, runtimeclient.ObjectKeyFromObject(installations["worker"].hardware), server))
	server.Spec.Online = true
	server.Labels = map[string]string{allocationLabel: "replacement"}
	require.NoError(t, hub.Update(ctx, server))
	require.NoError(t, installations.retireReleased(ctx, hub, spoke, request))

	liveRequest := &provisioning.ProvisioningRequest{}
	require.NoError(t, hub.Get(ctx, runtimeclient.ObjectKeyFromObject(request), liveRequest))
	require.NoError(t, checkScaleOwnership(request, liveRequest))
}

func TestScaleAgentRecoveryGuards(t *testing.T) {
	t.Parallel()

	type changeAgent func(*testing.T, context.Context, runtimeclient.Client, runtimeclient.Client, scaleInstallations)

	for name, change := range map[string]changeAgent{
		"request edited": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			live := &provisioning.ProvisioningRequest{}
			require.NoError(t, hub.Get(ctx, types.NamespacedName{Name: "request"}, live))
			live.Generation++
			require.NoError(t, hub.Update(ctx, live))
		},
		"worker still exists": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()
			require.NoError(t, spoke.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}))
		},
		"hardware replaced": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			i["worker"].hardware.UID = "original-host-uid"
		},
		"hardware not available": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			b := &metal3.BareMetalHost{}
			require.NoError(t, hub.Get(ctx, runtimeclient.ObjectKeyFromObject(i["worker"].hardware), b))
			b.Spec.Online = true
			require.NoError(t, hub.Update(ctx, b))
		},
		"infraenv rebound": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			server := &metal3.BareMetalHost{}
			require.NoError(t, hub.Get(ctx, runtimeclient.ObjectKeyFromObject(i["worker"].hardware), server))
			server.Labels = map[string]string{scaleInfraEnvLabel: "other-infraenv"}
			require.NoError(t, hub.Update(ctx, server))
		},
		"infraenv replaced": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			i["worker"].infraenv.UID = "original-iso-uid"
		},
		"agent replaced": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			i["worker"].agent.UID = "original-agent-uid"
		},
		"foreign agent": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			a := i["worker"].agent.DeepCopy()
			a.Name = "foreign"
			a.UID = "foreign-uid"
			a.ResourceVersion = ""
			require.NoError(t, hub.Create(ctx, a))
		},
		"agent relabeled": func(
			t *testing.T, ctx context.Context, hub, spoke runtimeclient.Client, i scaleInstallations) {
			t.Helper()

			a := &assisted.Agent{}
			require.NoError(t, hub.Get(ctx, runtimeclient.ObjectKeyFromObject(i["worker"].agent), a))
			delete(a.Labels, scaleAgentBMHLabel)
			require.NoError(t, hub.Update(ctx, a))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke, installations, request := scaleAgentFixture(t)
			change(t, ctx, hub, spoke, installations)
			require.Error(t, installations.retireReleased(ctx, hub, spoke, request))

			agent := &assisted.Agent{}
			require.NoError(t, hub.Get(ctx, types.NamespacedName{Name: "agent", Namespace: "pool"}, agent),
				"guard must prevent deletion")
		})
	}
}

func TestScaleAgentFinalization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	hub, spoke, installations, request := scaleAgentFixture(t)
	agent := &assisted.Agent{}
	key := runtimeclient.ObjectKeyFromObject(installations["worker"].agent)
	require.NoError(t, hub.Get(ctx, key, agent))
	agent.Finalizers = []string{"agent.agent-install.openshift.io/ai-deprovision"}
	require.NoError(t, hub.Update(ctx, agent))
	require.ErrorContains(t, installations.retireReleased(ctx, hub, spoke, request), "still exists")
	require.NoError(t, hub.Get(ctx, key, agent))
	assert.NotNil(t, agent.DeletionTimestamp)
	assert.Equal(t, []string{"agent.agent-install.openshift.io/ai-deprovision"}, agent.Finalizers)
	require.ErrorContains(t, installations.retireReleased(ctx, hub, spoke, request), "still exists")
	// Simulate the controller's normal finalization.
	agent.Finalizers = nil
	require.NoError(t, hub.Update(ctx, agent))
	require.True(t, apierrors.IsNotFound(hub.Get(ctx, key, agent)))
	require.NoError(t, installations.retireReleased(ctx, hub, spoke, request))
}

func TestScaleAgentOwnership(t *testing.T) {
	t.Parallel()
	_, _, installations, _ := scaleAgentFixture(t)
	installation := installations["worker"]
	require.NoError(t, installation.checkAgent(installation.agent))

	for name, change := range map[string]func(*assisted.Agent){
		"new identity":      func(agent *assisted.Agent) { agent.UID = "new" },
		"other cluster":     func(agent *assisted.Agent) { agent.Spec.ClusterDeploymentName.Name = "other" },
		"unbound":           func(agent *assisted.Agent) { agent.Spec.ClusterDeploymentName = nil },
		"foreign owner":     func(agent *assisted.Agent) { agent.OwnerReferences[0].UID = "other" },
		"foreign interface": func(agent *assisted.Agent) { agent.Status.Inventory.Interfaces[0].MacAddress = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			agent := installation.agent.DeepCopy()
			change(agent)
			require.Error(t, installation.checkAgent(agent))
		})
	}
}

func TestScaleAgentDeleteConflict(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	hub, spoke, installations, request := scaleAgentFixture(t)
	guarded := interceptor.NewClient(hub, interceptor.Funcs{Delete: func(
		ctx context.Context, apiClient runtimeclient.WithWatch,
		obj runtimeclient.Object, opts ...runtimeclient.DeleteOption) error {
		return apierrors.NewConflict(assisted.GroupVersion.WithResource("agents").GroupResource(), obj.GetName(), nil)
	}})
	err := installations.retireReleased(ctx, guarded, spoke, request)
	require.True(t, apierrors.IsConflict(err))
	require.ErrorContains(t, installations.removed(ctx, hub), "still exists")
}

func TestScaleRecoveryWithRetainedInfraEnvLabel(t *testing.T) {
	t.Parallel()
	hub, spoke, installations, request := scaleAgentFixture(t)
	server := &metal3.BareMetalHost{}
	require.NoError(t, hub.Get(t.Context(), runtimeclient.ObjectKeyFromObject(installations["worker"].hardware), server))
	server.Labels = map[string]string{scaleInfraEnvLabel: "iso"}
	require.NoError(t, hub.Update(t.Context(), server))
	require.NoError(t, installations.retireReleased(t.Context(), hub, spoke, request))
}
