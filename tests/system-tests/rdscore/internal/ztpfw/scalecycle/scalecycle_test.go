//go:build unit_test

package scalecycle

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	assistedv1beta1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/assisted/api/v1beta1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestInspectionSkipRequiresFreshRenderedAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, bmhv1alpha1.AddToScheme(scheme))

	host := &bmhv1alpha1.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "spoke", UID: "fresh"}}
	getClient := func() client.Reader { return fake.NewClientBuilder().WithScheme(scheme).WithObjects(host).Build() }
	key := client.ObjectKeyFromObject(host)
	require.ErrorContains(t, waitForInspectionSkip(getClient(), key, "old", time.Minute), "did not render")

	host.Annotations = map[string]string{tsparams.InspectSkipAnnotation: "disabled"}

	require.NoError(t, waitForInspectionSkip(getClient(), key, "old", time.Minute))
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, waitForInspectionSkip(getClient(), key, host.UID, time.Minute), context.DeadlineExceeded)
	})
}
func TestWaitForBMHDeletedDistinguishesReadFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bmhv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKey{Name: "worker", Namespace: "spoke"}
	if err := waitForBMHDeleted(fake.NewClientBuilder().WithScheme(scheme).Build(), key, time.Second); err != nil {
		t.Fatalf("confirmed NotFound should succeed: %v", err)
	}

	readFailure := errors.New("hub unreachable")

	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readFailure
		},
	}).Build()
	if err := waitForBMHDeleted(apiClient, key, time.Second); !errors.Is(err, readFailure) {
		t.Fatalf("read failure should not count as deletion, got %v", err)
	}
}

func TestReleaseOldImage(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, bmhv1alpha1.AddToScheme(scheme))

	key := client.ObjectKey{Name: "worker", Namespace: "spoke"}
	old := metav1.NewTime(time.Now().Add(-2 * imageDeletionGrace))

	recent := metav1.Now()
	for _, testCase := range []struct {
		name      string
		owner     types.UID
		deleting  *metav1.Time
		wait, fix bool
	}{
		{"old host, stuck", "old", &old, false, true},
		{"old host, normal deletion", "old", &recent, true, false},
		{"old host, not deleting", "old", nil, false, false},
		{"replacement host", "new", &old, false, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			image := &bmhv1alpha1.PreprovisioningImage{ObjectMeta: metav1.ObjectMeta{
				Name: key.Name, Namespace: key.Namespace, DeletionTimestamp: testCase.deleting,
				OwnerReferences: []metav1.OwnerReference{{APIVersion: bmhv1alpha1.GroupVersion.String(),
					Kind: "BareMetalHost", Name: key.Name, UID: testCase.owner}},
				Finalizers: []string{bmhv1alpha1.PreprovisioningImageFinalizer, "example.org/other"},
			}}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(image).Build()
			done, err := releaseOldImage(t.Context(), fakeClient, key, "old")
			require.NoError(t, err)
			require.Equal(t, !testCase.wait, done)

			got := &bmhv1alpha1.PreprovisioningImage{}
			require.NoError(t, fakeClient.Get(t.Context(), key, got))

			if testCase.fix {
				require.Equal(t, []string{"example.org/other"}, got.Finalizers)
			} else {
				require.Equal(t, image.Finalizers, got.Finalizers)
			}
		})
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	done, err := releaseOldImage(t.Context(), fakeClient, key, "old")
	require.NoError(t, err)
	require.True(t, done)

	readErr := errors.New("hub unreachable")
	fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	}).Build()
	_, err = releaseOldImage(t.Context(), fakeClient, key, "old")
	require.ErrorIs(t, err, readErr)
}

func TestAgentFallbackVerifiesCurrentIdentity(t *testing.T) {
	const worker, namespace = "worker", "spoke"

	scheme := runtime.NewScheme()
	if err := assistedv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	newAgent := func(name, host string) *assistedv1beta1.Agent {
		return &assistedv1beta1.Agent{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: types.UID(name), ResourceVersion: "1",
			Labels: map[string]string{tsparams.AgentBMHLabel: host},
		}}
	}

	readFailure := errors.New("hub unreachable")
	for _, testCase := range []struct {
		name                               string
		agents                             []client.Object
		listErr                            error
		wantTimeout, wantDelete, wantError bool
	}{
		{name: "one confirmed Agent", agents: []client.Object{newAgent("target", worker), newAgent("other", "another")},
			wantTimeout: true, wantDelete: true},
		{name: "ambiguous Agents", agents: []client.Object{newAgent("first", worker), newAgent("second", worker)},
			wantError: true},
		{name: "failed read", listErr: readFailure, wantError: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deletes := 0

			apiClient := &clients.Settings{Client: fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(testCase.agents...).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, withWatch client.WithWatch, list client.ObjectList,
					opts ...client.ListOption) error {
					if testCase.listErr != nil {
						return testCase.listErr
					}

					return withWatch.List(ctx, list, opts...)
				},
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object,
					opts ...client.DeleteOption) error {
					deletes++

					preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					if obj.GetName() != "target" || preconditions == nil || preconditions.UID == nil ||
						*preconditions.UID != obj.GetUID() || preconditions.ResourceVersion == nil ||
						*preconditions.ResourceVersion != obj.GetResourceVersion() {
						t.Fatal("delete did not target the verified Agent and its resource version")
					}

					return nil
				},
			}).Build()}

			leftover, waitErr := WaitForAgentDeleted(apiClient, worker, namespace, 0)
			if errors.Is(waitErr, ErrAgentStillPresent) != testCase.wantTimeout ||
				(testCase.wantError && waitErr == nil) {
				t.Fatalf("unexpected waiter result: %v", waitErr)
			}

			err := DeleteAgentByBMHLabel(apiClient, worker, namespace, leftover)
			if (err != nil) != testCase.wantError {
				t.Fatalf("unexpected fallback result: %v", err)
			}

			if (deletes == 1) != testCase.wantDelete || deletes > 1 {
				t.Errorf("delete calls = %d; want one = %t", deletes, testCase.wantDelete)
			}
		})
	}
}

// The timed-out fallback must refuse a replacement Agent carrying the same label.
func TestAgentFallbackRefusesReplacement(t *testing.T) {
	const worker, namespace = "worker", "spoke"

	scheme := runtime.NewScheme()
	require.NoError(t, assistedv1beta1.AddToScheme(scheme))

	replacement := &assistedv1beta1.Agent{ObjectMeta: metav1.ObjectMeta{
		Name: "replacement", Namespace: namespace, UID: "replacement-uid", ResourceVersion: "1",
		Labels: map[string]string{tsparams.AgentBMHLabel: worker},
	}}
	apiClient := &clients.Settings{Client: fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(replacement).Build()}

	err := DeleteAgentByBMHLabel(apiClient, worker, namespace, "observed-uid")
	require.ErrorContains(t, err, "leaving the replacement alone")
}

// The observed Agent disappearing before the fallback counts as achieved cleanup.
func TestAgentFallbackObservedAgentGone(t *testing.T) {
	const worker, namespace = "worker", "spoke"

	scheme := runtime.NewScheme()
	require.NoError(t, assistedv1beta1.AddToScheme(scheme))

	apiClient := &clients.Settings{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	require.NoError(t, DeleteAgentByBMHLabel(apiClient, worker, namespace, "observed-uid"))
}

func TestWaitForInfraEnvPruned(t *testing.T) {
	const namespace = "spoke"

	scheme := runtime.NewScheme()
	require.NoError(t, assistedv1beta1.AddToScheme(scheme))

	infraEnv := &assistedv1beta1.InfraEnv{ObjectMeta: metav1.ObjectMeta{
		Name: "worker", Namespace: namespace, UID: "infraenv-uid", ResourceVersion: "1",
	}}

	key := client.ObjectKeyFromObject(infraEnv)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		deletes := 0
		api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(infraEnv).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, backend client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++

				require.GreaterOrEqual(t, time.Since(start), time.Minute)

				preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
				require.Equal(t, &infraEnv.UID, preconditions.UID)

				return backend.Delete(ctx, obj, opts...)
			},
		}).Build()
		require.ErrorContains(t, WaitForInfraEnvPruned(api, key, "replaced", time.Minute), "unexpected InfraEnv UID")
		require.NoError(t, WaitForInfraEnvPruned(api, key, infraEnv.UID, time.Minute))
		require.NoError(t, WaitForInfraEnvPruned(api, key, infraEnv.UID, time.Minute))
		require.Equal(t, 1, deletes)
	})
}

func TestInfraEnvControllerCleanupNeedsNoFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, assistedv1beta1.AddToScheme(scheme))

		env := &assistedv1beta1.InfraEnv{ObjectMeta: metav1.ObjectMeta{
			Name: "worker", Namespace: "spoke", UID: "original",
		}}
		backend := fake.NewClientBuilder().WithScheme(scheme).WithObjects(env).Build()
		// The controller removes the object one poll into its grace period.
		time.AfterFunc(tsparams.BMHAppearPollInterval, func() { _ = backend.Delete(t.Context(), env) })

		api := interceptor.NewClient(backend, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("unexpected fallback deletion")
			},
		})
		require.NoError(t, WaitForInfraEnvPruned(api, client.ObjectKeyFromObject(env), env.UID, time.Minute))
	})
}
