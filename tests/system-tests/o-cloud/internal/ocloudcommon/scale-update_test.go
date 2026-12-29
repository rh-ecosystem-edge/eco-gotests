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

func scaleChangeHub(t *testing.T, baseline *provisioning.ProvisioningRequest) runtimeclient.WithWatch {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, provisioning.AddToScheme(scheme))

	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline).Build()
}

func TestScaleLostUpdateResponse(t *testing.T) {
	t.Parallel()

	baseline, intended := scaleChangeFixture()
	hub := scaleChangeHub(t, baseline)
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

func TestScalePendingUpdate(t *testing.T) {
	t.Parallel()

	for name, updateErr := range map[string]error{"lost response": errors.New("response lost"), "success": nil} {
		t.Run(name, func(t *testing.T) {
			baseline, intended := scaleChangeFixture()
			needed, err := scaleChangeNeedsCleanup(baseline, intended, baseline.DeepCopy(), updateErr)
			require.ErrorIs(t, err, errScaleUpdatePending)
			require.False(t, needed, "the original version does not prove an in-flight write cannot commit")
		})
	}
}

func TestScaleMissingUpdateResourceVersion(t *testing.T) {
	t.Parallel()

	for _, missing := range []string{"baseline", "live", "both"} {
		t.Run(missing, func(t *testing.T) {
			baseline, intended := scaleChangeFixture()
			live := baseline.DeepCopy()

			if missing != "live" {
				baseline.ResourceVersion = ""
			}

			if missing != "baseline" {
				live.ResourceVersion = ""
			}

			needed, err := scaleChangeNeedsCleanup(baseline, intended, live, errors.New("response lost"))
			require.ErrorContains(t, err, "resource versions")
			require.False(t, needed)
		})
	}
}

func TestScaleDelayedUpdateSettlement(t *testing.T) {
	t.Parallel()

	for _, outcome := range []string{"original commits first", "replay commits first", "replay response lost",
		"replay rejected before original commits", "metadata change wins", "foreign spec wins"} {
		t.Run(outcome, func(t *testing.T) {
			baseline, intended := scaleChangeFixture()
			hub := scaleChangeHub(t, baseline)
			lost := errors.New("update response lost before commit")
			attempts := 0
			readBeforeCommit := false

			client := interceptor.NewClient(hub, interceptor.Funcs{
				Get: func(ctx context.Context, client runtimeclient.WithWatch, key runtimeclient.ObjectKey,
					object runtimeclient.Object, opts ...runtimeclient.GetOption) error {
					if err := client.Get(ctx, key, object, opts...); err != nil {
						return err
					}

					if attempts == 1 {
						require.Equal(t, baseline.ResourceVersion, object.GetResourceVersion())

						readBeforeCommit = true
					}

					return nil
				},
				Update: func(ctx context.Context, client runtimeclient.WithWatch,
					object runtimeclient.Object, opts ...runtimeclient.UpdateOption) error {
					attempts++
					if attempts == 1 {
						return lost // The server is still processing this first request.
					}

					require.Equal(t, 2, attempts)
					require.True(t, readBeforeCommit, "cleanup must first observe the unchanged original version")
					require.Equal(t, baseline.ResourceVersion, object.GetResourceVersion())
					request, ok := object.(*provisioning.ProvisioningRequest)
					require.True(t, ok)
					require.Equal(t, intended.Spec, request.Spec)

					accepted := intended.DeepCopy()
					accepted.Generation = baseline.Generation + 1

					switch outcome {
					case "original commits first":
						require.NoError(t, client.Update(ctx, accepted))
					case "replay commits first", "replay response lost":
						// The fake client does not implement the API server's generation increment.
						object.SetGeneration(baseline.Generation + 1)
						require.NoError(t, client.Update(ctx, object, opts...))

						if outcome == "replay response lost" {
							return lost
						}

						return nil
					case "replay rejected before original commits":
						return &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonForbidden}}
					case "metadata change wins":
						unchanged := baseline.DeepCopy()
						unchanged.Annotations = map[string]string{"controller-progress": "observed"}
						require.NoError(t, client.Update(ctx, unchanged))
					case "foreign spec wins":
						accepted.Spec.TemplateVersion = "foreign"
						require.NoError(t, client.Update(ctx, accepted))
					}

					return client.Update(ctx, object, opts...) // The original version must now conflict.
				},
			})
			updateErr := client.Update(t.Context(), intended.DeepCopy())
			require.ErrorIs(t, updateErr, lost)

			owned, err := settleScaleChange(t.Context(), client, baseline, intended, updateErr)
			require.Error(t, err, "the first unchanged read must not silently skip restoration")
			require.Nil(t, owned)

			if outcome == "replay rejected before original commits" {
				accepted := intended.DeepCopy()
				accepted.Generation = baseline.Generation + 1
				require.NoError(t, hub.Update(t.Context(), accepted))
			}

			owned, err = settleScaleChange(t.Context(), client, baseline, intended, updateErr)
			requireScaleSettlement(t, outcome, intended, owned, err)

			require.Equal(t, 2, attempts, "settlement must not submit another scale-in with a refreshed version")
			require.True(t, apierrors.IsConflict(hub.Update(t.Context(), intended.DeepCopy())),
				"a late copy of the original request must no longer be able to commit")
			require.Equal(t, baseline.ResourceVersion, intended.ResourceVersion, "keep the original conditional write")
		})
	}
}

func requireScaleSettlement(t *testing.T, outcome string,
	intended, owned *provisioning.ProvisioningRequest, err error) {
	t.Helper()

	switch outcome {
	case "foreign spec wins":
		require.ErrorContains(t, err, "changed outside the test")
		require.Nil(t, owned)
	case "metadata change wins":
		require.ErrorIs(t, err, errScaleUpdateUnchanged)
		require.Nil(t, owned, "the newer version prevents the pending original write from committing")
	default:
		require.NoError(t, err)
		require.NotNil(t, owned)
		require.Equal(t, intended.Spec, owned.Spec)
		require.Equal(t, intended.Generation+1, owned.Generation)
		require.Equal(t, intended.UID, owned.UID)
	}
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
