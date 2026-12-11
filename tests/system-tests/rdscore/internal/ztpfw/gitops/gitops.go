// Package gitops provides the runtime git drive for the ZTP firmware scale-out
// scenarios: clone the site-config repository the ArgoCD application tracks, apply
// assertion-guarded transforms, commit and push, and wait for ArgoCD to observe the
// pushed revision. It replaces the manual campaign's worktree/rd/wr/forgejo-doctor
// dance: pushing over the repository's smart HTTP endpoint updates the served refs
// atomically, so no post-push surgery is needed.
package gitops

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// remoteName is the git remote the scenarios push to.
const remoteName = "origin"

// SiteRepo is a temporary clone of the site-config repository tracked by an ArgoCD
// application, with the credentials and metadata needed to commit and push.
type SiteRepo struct {
	// Repository is the go-git handle of the clone.
	Repository *git.Repository
	// Dir is the local directory of the clone (inside a temporary root the caller owns).
	Dir string
	// SiteDir is the repository-relative directory of the spoke's site config
	// (ArgoCD application path + spoke cluster name).
	SiteDir string
	// remoteURL is the HTTP(S) URL the clone came from.
	remoteURL string
	// branch is the tracked branch.
	branch string
	// auth is used for authenticated reads and pushes.
	auth *githttp.BasicAuth
	// identity is the commit signature.
	identity *object.Signature
	// lastPushed is the last commit confirmed by a push response or by reading the remote branch.
	lastPushed plumbing.Hash
	// uncertainPush is a failed push for which the remote tip could not be read.
	uncertainPush plumbing.Hash
}

// CloneSiteRepo clones the site-config repository tracked by the given ArgoCD
// application into a subdirectory of root. The repository URL, branch and path are
// discovered from the application's source on the hub.
func CloneSiteRepo(
	apiClient *clients.Settings,
	appName, gitOpsNamespace, spokeName, root string,
	gitUser, gitToken, commitName, commitEmail string,
) (*SiteRepo, error) {
	app, err := argocd.PullApplication(apiClient, appName, gitOpsNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to pull ArgoCD application %s/%s: %w", gitOpsNamespace, appName, err)
	}

	if app.Definition.Spec.Source == nil {
		return nil, fmt.Errorf("ArgoCD application %s has no source", appName)
	}

	source := app.Definition.Spec.Source

	dir := filepath.Join(root, "site-repo")
	auth := &githttp.BasicAuth{Username: gitUser, Password: gitToken}

	klog.V(4).Infof("cloning %s (branch %s, path %s) into %s",
		source.RepoURL, source.TargetRevision, source.Path, dir)

	// A full (non-shallow) clone is required: go-git pushes from shallow clones can
	// produce packfiles the server cannot index ("unable to migrate objects to
	// permanent storage"), because objects beyond the shallow boundary are missing.
	repo, err := git.PlainClone(dir, false, &git.CloneOptions{
		URL:           source.RepoURL,
		Auth:          auth,
		Tags:          git.NoTags,
		ReferenceName: plumbing.ReferenceName("refs/heads/" + source.TargetRevision),
		SingleBranch:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to clone %s: %w", source.RepoURL, err)
	}

	return &SiteRepo{
		Repository: repo,
		Dir:        dir,
		SiteDir:    filepath.Join(source.Path, spokeName),
		remoteURL:  source.RepoURL,
		branch:     source.TargetRevision,
		auth:       auth,
		identity: &object.Signature{
			Name:  commitName,
			Email: commitEmail,
			When:  time.Now(),
		},
	}, nil
}

// ReadFile reads a file from the site directory of the clone.
func (s *SiteRepo) ReadFile(name string) (string, error) {
	content, err := os.ReadFile(filepath.Join(s.Dir, s.SiteDir, name))
	if err != nil {
		return "", fmt.Errorf("failed to read %s from the site repo clone: %w", name, err)
	}

	return string(content), nil
}

// WriteFile writes a file into the site directory of the clone.
func (s *SiteRepo) WriteFile(name, content string) error {
	path := filepath.Join(s.Dir, s.SiteDir, name)

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("failed to write %s into the site repo clone: %w", name, err)
	}

	return nil
}

// Head returns the currently checked-out commit hash.
func (s *SiteRepo) Head() (string, error) {
	head, err := s.Repository.Head()
	if err != nil {
		return "", fmt.Errorf("failed to resolve HEAD of the site repo clone: %w", err)
	}

	return head.Hash().String(), nil
}

// CommitAndPush stages the given site files, commits them with the configured identity
// and pushes to the tracked branch. It returns the pushed commit hash.
func (s *SiteRepo) CommitAndPush(message string, files ...string) (string, error) {
	worktree, err := s.Repository.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to open the site repo worktree: %w", err)
	}

	s.logDiffPreview(files)

	for _, file := range files {
		if _, err := worktree.Add(filepath.Join(s.SiteDir, file)); err != nil {
			return "", fmt.Errorf("failed to stage %s: %w", file, err)
		}
	}

	hash, err := worktree.Commit(message, &git.CommitOptions{
		Author: s.identity,
	})
	if err != nil {
		return "", fmt.Errorf("failed to commit %q: %w", message, err)
	}

	klog.V(2).Infof("commit %q -> %s (branch %s)", message, hash.String(), s.branch)

	err = s.Repository.Push(&git.PushOptions{
		RemoteName: remoteName,
		Auth:       s.auth,
		RefSpecs:   []config.RefSpec{config.RefSpec("refs/heads/" + s.branch + ":refs/heads/" + s.branch)},
	})
	if err != nil {
		return "", s.checkFailedPush(hash, err)
	}

	s.lastPushed = hash
	s.uncertainPush = plumbing.ZeroHash
	klog.V(2).Infof("pushed %s to %s; waiting for ArgoCD to observe it", hash.String(), s.remoteURL)

	return hash.String(), nil
}

// A lost reply is indistinguishable from rejection until the remote branch is read.
// Preserve the push error either way; only a confirmed match arms cleanup for this commit.
func (s *SiteRepo) checkFailedPush(attempted plumbing.Hash, pushErr error) error {
	failure := fmt.Errorf("push %s to %s: %w", attempted, s.branch, pushErr)

	tip, err := s.remoteBranchTip()
	if err != nil {
		s.uncertainPush = attempted

		return fmt.Errorf("%w; remote tip unknown, cannot confirm this push for rollback: %w", failure, err)
	}

	if tip == attempted {
		s.lastPushed = attempted

		return fmt.Errorf("%w; remote tip confirms this commit, rollback is armed", failure)
	}

	return fmt.Errorf("%w; remote tip is %s", failure, tip)
}

func (s *SiteRepo) remoteBranchTip() (plumbing.Hash, error) {
	remote, err := s.Repository.Remote(remoteName)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	refs, err := remote.ListContext(ctx, &git.ListOptions{Auth: s.auth})
	if err != nil {
		return plumbing.ZeroHash, err
	}

	for _, ref := range refs {
		if ref.Name() == plumbing.NewBranchReferenceName(s.branch) {
			return ref.Hash(), nil
		}
	}

	return plumbing.ZeroHash, fmt.Errorf("branch %s was not advertised by the remote", s.branch)
}

// logDiffPreview logs the added and removed lines of the files about to be committed,
// mirroring the manual campaign's staged diff-review discipline.
func (s *SiteRepo) logDiffPreview(files []string) {
	for _, file := range files {
		after, err := os.ReadFile(filepath.Join(s.Dir, s.SiteDir, file))
		if err != nil {
			continue
		}

		preview := diffPreview(s.headFileContent(file), string(after))
		if preview == "" {
			klog.V(2).Infof("commit preview %s: no line-level changes", file)

			continue
		}

		klog.V(2).Infof("commit preview %s:\n%s", file, preview)
	}
}

// headFileContent returns the site file content at HEAD ("" when unreadable or new).
func (s *SiteRepo) headFileContent(name string) string {
	head, err := s.Repository.Head()
	if err != nil {
		return ""
	}

	commit, err := s.Repository.CommitObject(head.Hash())
	if err != nil {
		return ""
	}

	tree, err := commit.Tree()
	if err != nil {
		return ""
	}

	treeFile, err := tree.File(filepath.ToSlash(filepath.Join(s.SiteDir, name)))
	if err != nil {
		return ""
	}

	reader, err := treeFile.Blob.Reader()
	if err != nil {
		return ""
	}

	defer func() {
		_ = reader.Close()
	}()

	content, err := io.ReadAll(reader)
	if err != nil {
		return ""
	}

	return string(content)
}

// diffPreview renders a coarse unified-diff-style preview of the changes (added lines
// prefixed with "+", removed lines with "-"; order of added lines preserved).
func diffPreview(before, after string) string {
	beforeCounts := make(map[string]int)

	for _, line := range strings.Split(before, "\n") {
		beforeCounts[line]++
	}

	var preview []string

	for _, line := range strings.Split(after, "\n") {
		if beforeCounts[line] > 0 {
			beforeCounts[line]--

			continue
		}

		preview = append(preview, "+"+line)
	}

	for _, line := range strings.Split(before, "\n") {
		if beforeCounts[line] > 0 {
			beforeCounts[line]--

			preview = append(preview, "-"+line)
		}
	}

	if len(preview) > 60 {
		preview = append(preview[:60], fmt.Sprintf("... (%d more changed lines)", len(preview)-60))
	}

	return strings.Join(preview, "\n")
}

// Rollback restores the baseline only from a confirmed scenario commit. It returns
// whether ArgoCD needs a baseline sync. With no published changes it does nothing.
func (s *SiteRepo) Rollback(sha string) (bool, error) {
	if !plumbing.IsHash(sha) || plumbing.NewHash(sha).IsZero() {
		return false, fmt.Errorf("rollback requires a valid baseline SHA")
	}

	if !s.uncertainPush.IsZero() {
		tip, err := s.remoteBranchTip()
		if err != nil {
			return false, fmt.Errorf("rollback: unable to confirm push %s on %s: %w", s.uncertainPush, s.branch, err)
		}

		switch tip {
		case s.uncertainPush:
			s.lastPushed = tip
		case plumbing.NewHash(sha):
			needsSync := !s.lastPushed.IsZero()
			s.uncertainPush, s.lastPushed = plumbing.ZeroHash, plumbing.ZeroHash

			return needsSync, nil
		case s.lastPushed:
			// The latest attempt did not advance the branch; keep the previous lease.
		default:
			return false, fmt.Errorf("rollback refused: %s points to unrelated commit %s", s.branch, tip)
		}

		s.uncertainPush = plumbing.ZeroHash
	}

	if s.lastPushed.IsZero() {
		return false, nil
	}

	ref := "refs/heads/" + s.branch

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := s.Repository.PushContext(ctx, &git.PushOptions{
		RemoteName:        remoteName,
		Auth:              s.auth,
		RefSpecs:          []config.RefSpec{config.RefSpec("+" + sha + ":" + ref)},
		RequireRemoteRefs: []config.RefSpec{config.RefSpec(s.lastPushed.String() + ":" + ref)},
	})
	if err != nil {
		return false, fmt.Errorf("rollback of %s to %s refused or failed (expected remote tip %s): %w",
			s.branch, sha, s.lastPushed, err)
	}

	s.lastPushed = plumbing.ZeroHash

	return true, nil
}

const syncRequestKey = "ztpfw-request-id"

// syncRevision requests one operation without changing the app's sync policy.
// The resource-version precondition prevents stealing a concurrently queued operation.
func syncRevision(
	ctx context.Context, apiClient client.Client, app *argocdtypes.Application, sha, requestID string,
) error {
	updated := app.DeepCopy()

	updated.Operation = &argocdtypes.Operation{
		Info: []*argocdtypes.Info{{Name: syncRequestKey, Value: requestID}},
		Sync: &argocdtypes.SyncOperation{Revision: sha},
	}
	if policy := updated.Spec.SyncPolicy; policy != nil {
		updated.Operation.Sync.SyncOptions = policy.SyncOptions
	}

	return apiClient.Patch(ctx, updated, client.MergeFromWithOptions(app, client.MergeFromWithOptimisticLock{}))
}

func revisionSynced(app *argocdtypes.Application, sha string) bool {
	op := app.Status.OperationState

	return app.Operation == nil && app.Status.Sync.Revision == sha && app.Status.Sync.Status == "Synced" &&
		op != nil && op.Phase == "Succeeded" && op.SyncResult != nil && op.SyncResult.Revision == sha
}

// WaitForRevisionSynced requests a sync of sha when the application is idle, and waits
// for that revision's successful operation and Synced comparison status.
func WaitForRevisionSynced(
	apiClient *clients.Settings,
	appName, gitOpsNamespace, sha string,
	timeout, interval time.Duration,
) error {
	if err := apiClient.AttachScheme(argocdtypes.AddToScheme); err != nil {
		return fmt.Errorf("register ArgoCD Application API: %w", err)
	}

	return waitForRevisionSynced(apiClient.Client, client.ObjectKey{Namespace: gitOpsNamespace, Name: appName},
		sha, timeout, interval)
}

func waitForRevisionSynced(
	apiClient client.Client, key client.ObjectKey, sha string, timeout, interval time.Duration,
) error {
	requestID := ""

	lastState := "application not read"

	poll := func(ctx context.Context) (bool, error) {
		app := &argocdtypes.Application{}

		if err := apiClient.Get(ctx, key, app); err != nil {
			return false, fmt.Errorf("read Application: %w", err)
		}

		operationState := app.Status.OperationState

		ourResult := requestID != "" && operationState != nil &&
			slices.ContainsFunc(operationState.Operation.Info, func(info *argocdtypes.Info) bool {
				return info != nil && info.Name == syncRequestKey && info.Value == requestID
			})
		if (requestID == "" || ourResult) && revisionSynced(app, sha) {
			return true, nil
		}

		lastState = fmt.Sprintf("comparison revision %s, status %s", app.Status.Sync.Revision, app.Status.Sync.Status)

		if operationState != nil {
			lastState += fmt.Sprintf(", operation phase %s", operationState.Phase)

			if ourResult && (operationState.Phase == "Failed" || operationState.Phase == "Error") {
				return false, fmt.Errorf("sync operation %s: %s", operationState.Phase, operationState.Message)
			}
		}

		if requestID != "" || app.Operation != nil ||
			(operationState != nil && (operationState.Phase == "Running" || operationState.Phase == "Terminating")) {
			return false, nil
		}

		newRequestID := rand.Text()
		if err := syncRevision(ctx, apiClient, app, sha, newRequestID); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil // Re-read the app, including any newly queued operation.
			}

			return false, fmt.Errorf("request one-shot sync: %w", err)
		}

		requestID = newRequestID

		return false, nil
	}

	err := wait.PollUntilContextTimeout(context.Background(), interval, timeout, true, poll)
	if err != nil {
		return fmt.Errorf("ArgoCD application %s did not sync %s (%s): %w", key, sha, lastState, err)
	}

	return nil
}

// CurrentAppRevision returns the revision the ArgoCD application currently reports as
// synced, together with its sync and health status.
func CurrentAppRevision(
	apiClient *clients.Settings, appName, gitOpsNamespace string,
) (revision, syncStatus, healthStatus string, err error) {
	app, err := argocd.PullApplication(apiClient, appName, gitOpsNamespace)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to pull ArgoCD application %s/%s: %w", gitOpsNamespace, appName, err)
	}

	return app.Definition.Status.Sync.Revision,
		string(app.Definition.Status.Sync.Status),
		string(app.Definition.Status.Health.Status),
		nil
}
