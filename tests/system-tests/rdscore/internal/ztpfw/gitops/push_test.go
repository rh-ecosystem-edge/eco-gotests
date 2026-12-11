//go:build unit_test

package gitops

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
	"k8s.io/apimachinery/pkg/runtime"
)

func seedPrivateSite(t *testing.T, root string) (*git.Repository, string) {
	t.Helper()

	remotePath := filepath.Join(root, "site.git")
	remote, err := git.PlainInit(remotePath, true)
	require.NoError(t, err)

	dir := t.TempDir()
	seed, err := git.PlainInit(dir, false)
	require.NoError(t, err)
	_, err = seed.CreateRemote(&config.RemoteConfig{Name: remoteName, URLs: []string{remotePath}})
	require.NoError(t, err)

	repo := &SiteRepo{Repository: seed, Dir: dir, SiteDir: "clusters/spoke", branch: "master",
		identity: &object.Signature{Name: "test", Email: "test@example.test", When: time.Now()}}
	require.NoError(t, os.MkdirAll(filepath.Join(dir, repo.SiteDir), 0o700))

	return remote, pushTestFile(t, repo, "unchanged line\noriginal value")
}

// Fail one receive-pack reply before or after publication, optionally taking
// the server offline until the test restores connectivity for cleanup.
type pushFault struct {
	armed, offline    atomic.Bool
	publish, loseRead bool
}

func privateGitServer(t *testing.T, root string, fault *pushFault) *httptest.Server {
	t.Helper()

	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)

	backend := &cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Dir: root,
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=test"}}

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		username, password, ok := request.BasicAuth()
		if !ok || username != "test" || password != "unit-test" {
			response.Header().Set("WWW-Authenticate", `Basic realm="site"`)
			response.WriteHeader(http.StatusUnauthorized)

			return
		}

		if fault.offline.Load() {
			response.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		if strings.HasSuffix(request.URL.Path, "/git-receive-pack") && fault.armed.CompareAndSwap(true, false) {
			if fault.publish {
				backend.ServeHTTP(httptest.NewRecorder(), request)
			}

			fault.offline.Store(fault.loseRead)
			response.WriteHeader(http.StatusBadGateway)

			return
		}

		backend.ServeHTTP(response, request)
	}))
	t.Cleanup(server.Close)

	return server
}

func clonePrivateSite(t *testing.T, url string) *SiteRepo {
	t.Helper()

	app := testApplication()
	app.Spec.Source = &argocdtypes.ApplicationSource{
		RepoURL: url + "/site.git", TargetRevision: "master", Path: "clusters",
	}
	hub := clients.GetTestClients(clients.TestClientParams{
		K8sMockObjects: []runtime.Object{app}, SchemeAttachers: []clients.SchemeAttacher{argocdtypes.AddToScheme},
	})
	repo, err := CloneSiteRepo(hub, app.Name, app.Namespace, "spoke", t.TempDir(), "test", "unit-test", "test", "a@b.test")
	require.NoError(t, err)

	return repo
}

func TestFailedPushChecksPrivateRemoteBeforeRollback(t *testing.T) {
	if _, err := exec.LookPath("git-receive-pack"); err != nil {
		t.Skip("local Git transport requires git-receive-pack")
	}

	for _, testCase := range []struct {
		name                                   string
		publish, loseRead, previous, competing bool
	}{
		{name: "accepted", publish: true},
		{name: "rejected after previous push", previous: true},
		{name: "first push accepted during outage", publish: true, loseRead: true},
		{name: "first push rejected during outage", loseRead: true},
		{name: "later push rejected during outage", previous: true, loseRead: true},
		{name: "later push accepted during outage", publish: true, previous: true, loseRead: true},
		{name: "unrelated tip after outage", publish: true, loseRead: true, competing: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			remote, baseline := seedPrivateSite(t, root)

			fault := &pushFault{publish: testCase.publish, loseRead: testCase.loseRead}
			server := privateGitServer(t, root, fault)
			repo := clonePrivateSite(t, server.URL)
			require.Equal(t, "+new value\n-original value",
				diffPreview(repo.headFileContent("site.yaml"), "unchanged line\nnew value"))

			var previous plumbing.Hash
			if testCase.previous {
				previous = plumbing.NewHash(pushTestFile(t, repo, "previous confirmed change"))
			}

			fault.armed.Store(true)
			require.NoError(t, repo.WriteFile("site.yaml", "attempted change"))
			_, err := repo.CommitAndPush("change", "site.yaml")
			require.Error(t, err)

			attempted, headErr := repo.Head()
			require.NoError(t, headErr)
			require.ErrorContains(t, err, attempted)

			if testCase.loseRead {
				require.ErrorContains(t, err, "remote tip unknown")
				require.Equal(t, attempted, repo.uncertainPush.String())
				require.Equal(t, previous, repo.lastPushed)

				needsSync, err := repo.Rollback(baseline)
				require.Error(t, err)
				require.False(t, needsSync)
				fault.offline.Store(false)
			}

			wantTip := baseline
			if testCase.competing {
				wantTip = pushTestFile(t, clonePrivateSite(t, server.URL), "another writer")
			}

			needsSync, err := repo.Rollback(baseline)
			require.Equal(t, testCase.competing, err != nil)
			require.Equal(t, !testCase.competing && (testCase.publish || testCase.previous), needsSync)

			tip, err := remote.Reference(plumbing.Master, true)
			require.NoError(t, err)
			require.Equal(t, wantTip, tip.Hash().String())
		})
	}
}
