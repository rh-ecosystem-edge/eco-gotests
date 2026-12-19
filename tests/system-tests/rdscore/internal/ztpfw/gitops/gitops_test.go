//go:build unit_test

package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A confirmed push rejection after a synced setup commit leaves the remote
// already at the baseline; go-git reports the healthy no-op as already
// up-to-date and rollback must treat it as success.
func TestRollbackAtBaselineIsNoOpSuccess(t *testing.T) {
	if _, err := exec.LookPath("git-receive-pack"); err != nil {
		t.Skip("local Git transport requires git-receive-pack")
	}

	root := t.TempDir()
	remotePath := filepath.Join(root, "remote.git")

	remote, err := git.PlainInit(remotePath, true)
	if err != nil {
		t.Fatal(err)
	}

	seedDir := filepath.Join(root, "seed")

	seed, err := git.PlainInit(seedDir, false)
	if err != nil {
		t.Fatal(err)
	}

	remoteConfig := &config.RemoteConfig{Name: remoteName, URLs: []string{remotePath}}
	if _, err := seed.CreateRemote(remoteConfig); err != nil {
		t.Fatal(err)
	}

	identity := &object.Signature{Name: "test", Email: "test@example.test", When: time.Now()}
	seedRepo := &SiteRepo{Repository: seed, Dir: seedDir, branch: "master", identity: identity}
	pushTestFile(t, seedRepo, "baseline")

	dir := filepath.Join(root, "scenario")

	clone, err := git.PlainClone(dir, false, &git.CloneOptions{URL: remotePath})
	if err != nil {
		t.Fatal(err)
	}

	scenario := &SiteRepo{Repository: clone, Dir: dir, branch: "master", identity: identity}
	setup := pushTestFile(t, scenario, "confirmed setup commit")

	needsSync, err := scenario.Rollback(setup)
	if err != nil {
		t.Fatalf("rollback at the baseline reported failure: %v", err)
	}

	if !needsSync {
		t.Fatal("rollback at the baseline must still request a baseline sync")
	}

	tip, err := remote.Reference(plumbing.Master, true)
	if err != nil || tip.Hash().String() != setup {
		t.Fatalf("remote tip = %v, %v; want the setup commit %s", tip, err, setup)
	}
}

func TestKustomizationFileResolution(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		files   []string
		dirs    []string
		links   map[string]string
		want    string
		wantErr string
	}{
		{name: "yaml", files: []string{"kustomization.yaml"}, want: "kustomization.yaml"},
		{name: "yml", files: []string{"kustomization.yml"}, want: "kustomization.yml"},
		{name: "capitalized", files: []string{"Kustomization"}, want: "Kustomization"},
		{name: "none", wantErr: "no kustomization file"},
		{name: "ambiguous", files: []string{"kustomization.yaml", "Kustomization"}, wantErr: "ambiguous kustomization"},
		// Only loadable regular files count, like Kustomize's loader.
		{name: "directory candidate is not ambiguous", files: []string{"kustomization.yaml"}, dirs: []string{"Kustomization"},
			want: "kustomization.yaml"},
		{name: "symlinked candidate is ignored", files: []string{"kustomization.yml"},
			links: map[string]string{"kustomization.yaml": "kustomization.yml"}, want: "kustomization.yml"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			site := filepath.Join(dir, "clusters", "spoke")

			writeKustomizationCandidates(t, site, testCase.files, testCase.dirs, testCase.links)

			repo := &SiteRepo{Dir: dir, SiteDir: filepath.Join("clusters", "spoke")}

			got, err := repo.KustomizationFile()
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("KustomizationFile() = %q, %v; want error containing %q", got, err, testCase.wantErr)
				}

				return
			}

			if err != nil || got != testCase.want {
				t.Fatalf("KustomizationFile() = %q, %v; want %q", got, err, testCase.want)
			}
		})
	}
}

func writeKustomizationCandidates(t *testing.T, site string, files, dirs []string, links map[string]string) {
	t.Helper()

	if err := os.MkdirAll(site, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, name := range files {
		if err := os.WriteFile(filepath.Join(site, name), []byte("kind: Kustomization\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range dirs {
		if err := os.Mkdir(filepath.Join(site, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for link, target := range links {
		if err := os.Symlink(target, filepath.Join(site, link)); err != nil {
			t.Fatal(err)
		}
	}
}

// Setup must never follow a symlink out of the clone: a dangling link is a
// hard error, not a missing file whose target the suite would create.
func TestRegularFileGuardsRejectSymlinks(t *testing.T) {
	dir := t.TempDir()
	site := filepath.Join(dir, "site")

	if err := os.MkdirAll(site, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(dir, "outside-the-clone.yaml"),
		filepath.Join(site, "host-firmware-settings.yaml")); err != nil {
		t.Fatal(err)
	}

	repo := &SiteRepo{Dir: dir, SiteDir: "site"}

	if _, err := repo.ReadRegularFile("host-firmware-settings.yaml"); err == nil ||
		!strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("ReadRegularFile() = %v; want a regular-file rejection", err)
	}

	if err := repo.WriteFile("host-firmware-settings.yaml", "content"); err == nil ||
		!strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("WriteFile() = %v; want a regular-file rejection", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "outside-the-clone.yaml")); !os.IsNotExist(err) {
		t.Fatal("the write must not create the symlink target outside the clone")
	}
}

func TestRollbackRequiresLastPushedTip(t *testing.T) {
	if _, err := exec.LookPath("git-receive-pack"); err != nil {
		t.Skip("local Git transport requires git-receive-pack")
	}

	for _, competingWriter := range []bool{false, true} {
		t.Run(fmt.Sprintf("competing writer=%t", competingWriter), func(t *testing.T) {
			root := t.TempDir()
			remotePath := filepath.Join(root, "remote.git")

			remote, err := git.PlainInit(remotePath, true)
			if err != nil {
				t.Fatal(err)
			}

			seedDir := filepath.Join(root, "seed")

			seed, err := git.PlainInit(seedDir, false)
			if err != nil {
				t.Fatal(err)
			}

			remoteConfig := &config.RemoteConfig{Name: remoteName, URLs: []string{remotePath}}
			if _, err := seed.CreateRemote(remoteConfig); err != nil {
				t.Fatal(err)
			}

			identity := &object.Signature{Name: "test", Email: "test@example.test", When: time.Now()}
			seedRepo := &SiteRepo{Repository: seed, Dir: seedDir, branch: "master", identity: identity}
			baseline := pushTestFile(t, seedRepo, "baseline")
			clone := func(name string) *SiteRepo {
				dir := filepath.Join(root, name)

				repo, err := git.PlainClone(dir, false, &git.CloneOptions{URL: remotePath})
				if err != nil {
					t.Fatal(err)
				}

				return &SiteRepo{Repository: repo, Dir: dir, branch: "master", identity: identity}
			}

			scenario := clone("scenario")
			if synced, err := scenario.Rollback(baseline); synced || err != nil {
				t.Fatalf("unexpected cleanup before any push: %t, %v", synced, err)
			}

			pushTestFile(t, scenario, "scenario update")
			pushTestFile(t, scenario, "second scenario update")

			wantTip := baseline
			if competingWriter {
				wantTip = pushTestFile(t, clone("other-writer"), "unrelated update")
			}

			needsSync, err := scenario.Rollback(baseline)
			if (err != nil) != competingWriter || needsSync == competingWriter {
				t.Fatalf("rollback error = %v, competing writer = %t", err, competingWriter)
			}

			tip, err := remote.Reference(plumbing.Master, true)
			if err != nil || tip.Hash().String() != wantTip {
				t.Fatalf("remote tip = %v, %v; want %s", tip, err, wantTip)
			}
		})
	}
}

func pushTestFile(t *testing.T, repo *SiteRepo, value string) string {
	t.Helper()

	if err := repo.WriteFile("site.yaml", value); err != nil {
		t.Fatal(err)
	}

	sha, err := repo.CommitAndPush(value, "site.yaml")
	if err != nil {
		t.Fatal(err)
	}

	return sha
}

func TestSyncRequiresResultAtRequestedRevision(t *testing.T) {
	app := testApplication()

	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)
	patched := false
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithStatusSubresource(app).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, withWatch client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			patched = true

			if err := withWatch.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}

			live := &argocdtypes.Application{}
			if err := withWatch.Get(ctx, key, live); err != nil {
				return err
			}

			if live.Operation == nil || live.Operation.Sync == nil || live.Operation.Sync.Revision != "target" {
				return fmt.Errorf("one-shot sync targets the wrong revision: %+v", live.Operation)
			}

			if live.Spec.SyncPolicy == nil || live.Spec.SyncPolicy.Automated != nil ||
				!slices.Equal(live.Spec.SyncPolicy.SyncOptions, app.Spec.SyncPolicy.SyncOptions) {
				return fmt.Errorf("one-shot sync changed the Application's sync policy")
			}

			if !slices.Equal(live.Operation.Sync.SyncOptions, app.Spec.SyncPolicy.SyncOptions) {
				return fmt.Errorf("one-shot sync omitted configured options: %v", live.Operation.Sync.SyncOptions)
			}

			request := live.Operation

			live.Operation = nil
			if err := withWatch.Update(ctx, live); err != nil {
				return err
			}

			live.Status.OperationState.Operation = *request
			live.Status.OperationState.SyncResult.Revision = "target"

			return withWatch.Status().Update(ctx, live)
		},
	}).Build()

	if err := waitForRevisionSynced(apiClient, key, "target", time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}

	if !patched {
		t.Fatal("stale successful operation was accepted without requesting a sync")
	}
}

func TestFailedSetupPrunesOnlyFirmwareConfigMap(t *testing.T) {
	app := testApplication()
	app.Status.Sync = argocdtypes.SyncStatus{Revision: "failed-setup", Status: "OutOfSync"}
	app.Status.OperationState.Phase = "Failed"
	app.Status.OperationState.SyncResult.Revision = "failed-setup"

	firmware := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "host-firmware-settings-cm", Namespace: "spoke"}}
	unrelated := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other-config", Namespace: "spoke"}}
	hub, builder := clients.GetModifiableTestClients(clients.TestClientParams{
		K8sMockObjects:  []runtime.Object{firmware, unrelated},
		SchemeAttachers: []clients.SchemeAttacher{argocdtypes.AddToScheme},
	})
	appKey := client.ObjectKeyFromObject(app)
	configMapKey := client.ObjectKeyFromObject(firmware)
	configMaps := hub.CoreV1Interface.ConfigMaps(configMapKey.Namespace)

	hub.Client = builder.WithObjects(app).WithStatusSubresource(app).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, apiClient client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			if err := apiClient.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}

			live := &argocdtypes.Application{}
			if err := apiClient.Get(ctx, appKey, live); err != nil {
				return err
			}

			filter := argocdtypes.SyncOperationResource{
				Kind: "ConfigMap", Namespace: configMapKey.Namespace, Name: configMapKey.Name,
			}

			request := live.Operation
			if request == nil || request.Sync == nil || request.Sync.Revision != "baseline" ||
				!request.Sync.Prune || !slices.Equal(request.Sync.Resources, []argocdtypes.SyncOperationResource{filter}) {
				return fmt.Errorf("expected a baseline sync pruning only the firmware ConfigMap: %+v", request)
			}

			if err := configMaps.Delete(ctx, filter.Name, metav1.DeleteOptions{}); err != nil {
				return err
			}

			live.Operation = nil
			if err := apiClient.Update(ctx, live); err != nil {
				return err
			}

			live.Status.OperationState.Operation = *request
			live.Status.OperationState.Phase = "Succeeded"
			live.Status.OperationState.SyncResult.Revision = "baseline"

			return apiClient.Status().Update(ctx, live)
		},
	}).Build()

	require.NoError(t, PruneConfigMapAtRevision(hub, appKey, configMapKey, "baseline", time.Second, time.Millisecond))

	_, err := configMaps.Get(context.Background(), configMapKey.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected the firmware ConfigMap to be absent, got %v", err)

	_, err = configMaps.Get(context.Background(), unrelated.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestSyncDoesNotOverwriteConcurrentOperation(t *testing.T) {
	app := testApplication()

	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)
	patches := 0
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, withWatch client.WithWatch, obj client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				patches++

				live := &argocdtypes.Application{}
				if err := withWatch.Get(ctx, key, live); err != nil {
					return err
				}

				live.Operation = &argocdtypes.Operation{Sync: &argocdtypes.SyncOperation{Revision: "another-writer"}}
				if err := withWatch.Update(ctx, live); err != nil {
					return err
				}

				return withWatch.Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	err := waitForRevisionSynced(apiClient, key, "target", 100*time.Millisecond, time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	if err := apiClient.Get(context.Background(), key, app); err != nil {
		t.Fatal(err)
	}

	if patches != 1 || app.Operation == nil || app.Operation.Sync.Revision != "another-writer" {
		t.Fatalf("competing operation was not preserved: patches=%d, operation=%+v", patches, app.Operation)
	}
}

func testApplication() *argocdtypes.Application {
	return &argocdtypes.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-app", Namespace: "gitops"},
		Spec: argocdtypes.ApplicationSpec{
			SyncPolicy: &argocdtypes.SyncPolicy{
				SyncOptions: argocdtypes.SyncOptions{"CreateNamespace=true", "FailOnSharedResource=true"},
			},
		},
		Status: argocdtypes.ApplicationStatus{
			Sync: argocdtypes.SyncStatus{Revision: "target", Status: "Synced"},
			OperationState: &argocdtypes.OperationState{
				Phase:      "Succeeded",
				SyncResult: &argocdtypes.SyncOperationResult{Revision: "old"},
			},
		},
	}
}

// A terminal operationState that predates the new request describes an older sync of
// the same revision; the waiter must keep waiting instead of reporting it as the new
// request's failure.
func TestSyncIgnoresStaleFailedOperation(t *testing.T) {
	app := testApplication()
	app.Status.OperationState = &argocdtypes.OperationState{
		Operation: argocdtypes.Operation{Sync: &argocdtypes.SyncOperation{Revision: "target"}},
		Phase:     "Failed", Message: "previous failure",
		FinishedAt: ptr.To(metav1.NewTime(time.Now().Add(-time.Hour))),
		SyncResult: &argocdtypes.SyncOperationResult{Revision: "target"},
	}

	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithStatusSubresource(app).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, withWatch client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			if err := withWatch.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}

			// ArgoCD accepts the request but has not produced a new result yet.
			live := &argocdtypes.Application{}
			if err := withWatch.Get(ctx, key, live); err != nil {
				return err
			}

			live.Operation = &argocdtypes.Operation{Sync: &argocdtypes.SyncOperation{Revision: "target"}}

			return withWatch.Update(ctx, live)
		},
	}).Build()

	err := waitForRevisionSynced(apiClient, key, "target", 100*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected a timeout while the new operation remains queued")
	}

	if strings.Contains(err.Error(), "previous failure") {
		t.Fatalf("stale failure was reported as the new request's result: %v", err)
	}
}

// ArgoCD can record identical timestamps and messages for two requests for the same SHA.
func TestSyncReportsSameSecondFailure(t *testing.T) {
	const failure = "manifest generation failed"

	stamp := metav1.NewTime(time.Now().Truncate(time.Second))
	app := testApplication()
	app.Status.OperationState = &argocdtypes.OperationState{
		Operation: argocdtypes.Operation{
			Sync: &argocdtypes.SyncOperation{Revision: "target", SyncOptions: app.Spec.SyncPolicy.SyncOptions},
			Info: []*argocdtypes.Info{{Name: syncRequestKey, Value: "older-request"}},
		},
		Phase: "Failed", Message: failure,
		StartedAt:  stamp,
		FinishedAt: &stamp,
		SyncResult: &argocdtypes.SyncOperationResult{Revision: "target"},
	}

	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)
	queuedReads := 0
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithStatusSubresource(app).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, backend client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if err := backend.Get(ctx, key, obj, opts...); err != nil {
				return err
			}

			live, ok := obj.(*argocdtypes.Application)
			if !ok || live.Operation == nil {
				return nil
			}

			queuedReads++
			if queuedReads == 1 {
				return nil // The queued operation still has the older failure in status.
			}

			if len(live.Operation.Info) != 1 || live.Operation.Info[0].Value == "" ||
				live.Operation.Info[0].Value == "older-request" {
				return fmt.Errorf("new sync has no distinct request ID")
			}

			live.Status.OperationState.Operation = *live.Operation
			live.Operation = nil

			return nil
		},
	}).Build()

	err := waitForRevisionSynced(apiClient, key, "target", time.Second, 10*time.Millisecond)
	if queuedReads != 2 || err == nil || !strings.Contains(err.Error(), failure) {
		t.Fatalf("expected the new failure on the second read, got %d reads and %v", queuedReads, err)
	}
}

// A throttled read must not abort the wait: the waiter keeps polling until the
// application reports the requested revision.
func TestSyncToleratesTransientReadError(t *testing.T) {
	app := testApplication()
	app.Status.OperationState.SyncResult.Revision = "target"

	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)

	var readFailures atomic.Int32
	readFailures.Store(2)

	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, withWatch client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption,
			) error {
				if readFailures.Add(-1) >= 0 {
					return errors.New("rate: Wait(n=1) would exceed context deadline")
				}

				return withWatch.Get(ctx, key, obj, opts...)
			},
		}).Build()

	if err := waitForRevisionSynced(apiClient, key, "target", time.Second, 10*time.Millisecond); err != nil {
		t.Fatalf("transient read errors must not abort the wait: %v", err)
	}
}

// A transient one-shot sync request must not abort the wait either: the next
// poll requests a fresh sync with a new request ID and completes normally.
func TestSyncToleratesTransientSyncRequest(t *testing.T) {
	app := testApplication()

	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)

	var requestFailures atomic.Int32
	requestFailures.Store(1)

	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, withWatch client.WithWatch, obj client.Object, patch client.Patch,
				opts ...client.PatchOption,
			) error {
				if requestFailures.Add(-1) >= 0 {
					return errors.New("rate: Wait(n=1) would exceed context deadline")
				}

				if err := withWatch.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}

				// Play the controller: adopt the queued one-shot operation and
				// mark it done at the requested revision.
				live := &argocdtypes.Application{}
				if err := withWatch.Get(ctx, key, live); err != nil {
					return err
				}

				live.Status.OperationState.Operation = *live.Operation
				live.Operation = nil
				live.Status.OperationState.Phase = "Succeeded"
				live.Status.OperationState.SyncResult = &argocdtypes.SyncOperationResult{Revision: "target"}

				return withWatch.Update(ctx, live)
			},
		}).Build()

	if err := waitForRevisionSynced(apiClient, key, "target", time.Second, 10*time.Millisecond); err != nil {
		t.Fatalf("transient sync request must not abort the wait: %v", err)
	}
}
