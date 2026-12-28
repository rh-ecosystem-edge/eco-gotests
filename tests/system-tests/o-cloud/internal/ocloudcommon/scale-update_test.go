//go:build unit_test

package ocloudcommon

import (
	"context"
	"errors"
	"testing"

	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func scaleChangeFixture() (*provisioning.ProvisioningRequest, *provisioning.ProvisioningRequest) {
	baseline := &provisioning.ProvisioningRequest{ObjectMeta: metav1.ObjectMeta{
		Name: "request", UID: "original", Generation: 8, ResourceVersion: "1",
	}}
	baseline.Spec.TemplateVersion = "before"
	intended := baseline.DeepCopy()
	intended.Spec.TemplateVersion = "after"

	return baseline, intended
}

func TestScaleLostUpdateResponse(t *testing.T) {
	t.Parallel()

	baseline, intended := scaleChangeFixture()
	scheme := runtime.NewScheme()
	require.NoError(t, provisioning.AddToScheme(scheme))
	hub := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline).Build()
	lost := errors.New("simulated lost update response")
	committing := interceptor.NewClient(hub, interceptor.Funcs{Update: func(
		ctx context.Context, client runtimeclient.WithWatch,
		object runtimeclient.Object, opts ...runtimeclient.UpdateOption) error {
		accepted := intended.DeepCopy()

		accepted.Generation = baseline.Generation + 1
		if err := client.Update(ctx, accepted, opts...); err != nil {
			return err
		}

		return lost
	}})
	submitted := intended.DeepCopy()
	updateErr := committing.Update(t.Context(), submitted)
	require.ErrorIs(t, updateErr, lost)
	require.Equal(t, baseline.Generation, submitted.Generation, "the lost response leaves the client generation stale")

	live := &provisioning.ProvisioningRequest{}
	require.NoError(t, hub.Get(t.Context(), runtimeclient.ObjectKeyFromObject(baseline), live))
	needed, err := scaleChangeNeedsCleanup(baseline, intended, live, updateErr)
	require.NoError(t, err)
	require.True(t, needed)
	require.Equal(t, baseline.Generation+1, live.Generation)
	require.Equal(t, intended.Spec, live.Spec)
}

func TestScaleUnchangedUpdate(t *testing.T) {
	t.Parallel()

	baseline, intended := scaleChangeFixture()
	live := baseline.DeepCopy()
	live.ResourceVersion = "new-status-version"
	needed, err := scaleChangeNeedsCleanup(baseline, intended, live, errors.New("connection failed"))
	require.NoError(t, err)
	require.False(t, needed, "an unchanged request needs no restoration")
}

func TestScaleAmbiguousUpdateOwnership(t *testing.T) {
	t.Parallel()

	baseline, intended := scaleChangeFixture()
	accepted := intended.DeepCopy()
	accepted.Generation = baseline.Generation + 1
	needed, err := scaleChangeNeedsCleanup(baseline, intended, accepted, nil)
	require.NoError(t, err)
	require.True(t, needed)

	for name, change := range map[string]func(*provisioning.ProvisioningRequest){
		"replaced request":     func(live *provisioning.ProvisioningRequest) { live.UID = "other" },
		"later generation":     func(live *provisioning.ProvisioningRequest) { live.Generation++ },
		"unchanged generation": func(live *provisioning.ProvisioningRequest) { live.Generation = baseline.Generation },
		"different spec":       func(live *provisioning.ProvisioningRequest) { live.Spec.TemplateVersion = "other" },
		"deleting": func(live *provisioning.ProvisioningRequest) {
			now := metav1.Now()
			live.DeletionTimestamp = &now
		},
	} {
		t.Run(name, func(t *testing.T) {
			live := accepted.DeepCopy()
			change(live)
			needed, err := scaleChangeNeedsCleanup(baseline, intended, live, errors.New("response lost"))
			require.Error(t, err)
			require.False(t, needed)
		})
	}
}

func TestScaleRejectedUpdateOwnership(t *testing.T) {
	t.Parallel()

	baseline, intended := scaleChangeFixture()
	// Another actor submits the same spec after the test loses the preflight resource-version race.
	foreign := intended.DeepCopy()
	foreign.Generation = baseline.Generation + 1

	for _, reason := range []metav1.StatusReason{metav1.StatusReasonConflict, metav1.StatusReasonInvalid,
		metav1.StatusReasonForbidden, metav1.StatusReasonBadRequest} {
		t.Run(string(reason), func(t *testing.T) {
			rejected := &apierrors.StatusError{ErrStatus: metav1.Status{Reason: reason}}
			needed, err := scaleChangeNeedsCleanup(baseline, intended, foreign, rejected)
			require.NoError(t, err)
			require.False(t, needed, "a rejected write must not undo another actor's matching edit")
		})
	}
}
