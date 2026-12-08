//go:build unit_test

package gitops

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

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

	if err := waitForRevisionSynced(apiClient, key, "target", 100*time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("expected a timeout while the competing operation remains queued")
	}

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
