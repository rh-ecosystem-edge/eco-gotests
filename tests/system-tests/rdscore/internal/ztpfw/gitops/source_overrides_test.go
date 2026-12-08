//go:build unit_test

package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/require"
)

const positionalSourcePatch = `kustomize:
  patches:
    - target: {kind: ClusterInstance, name: ecore}
      patch: |-
        - op: add
          path: /spec/nodes/1/bmcAddress
          value: redfish://example.test
`

func TestCloneRejectsPositionalSourceOverride(t *testing.T) {
	if _, err := exec.LookPath("git-receive-pack"); err != nil {
		t.Skip("local Git transport requires git-receive-pack")
	}

	root := t.TempDir()
	remote, _ := seedPrivateSite(t, root)
	server := privateGitServer(t, root, &pushFault{})
	seed := clonePrivateSite(t, server.URL)
	seed.SiteDir = seed.sourcePath
	name := ".argocd-source-" + testApplication().Name + ".yaml"
	require.NoError(t, seed.WriteFile(name, positionalSourcePatch))
	originalTip, err := seed.CommitAndPush("fixture: add application override", name)
	require.NoError(t, err)

	repo, err := tryClonePrivateSite(t, server.URL)
	require.ErrorContains(t, err, "cannot rehearse Argo CD source override clusters/"+name)
	require.Nil(t, repo)

	tip, err := remote.Reference(plumbing.Master, true)
	require.NoError(t, err)
	require.Equal(t, originalTip, tip.Hash().String())
}

func TestSourceOverrideScope(t *testing.T) {
	for _, testCase := range []struct {
		name, file, content string
		reject              bool
	}{
		{"shared", "app/.argocd-source.yaml", positionalSourcePatch, true},
		{"application", "app/.argocd-source-clusters.yaml", positionalSourcePatch, true},
		{"namespaced application", "app/.argocd-source-gitops_clusters.yaml", positionalSourcePatch, true},
		{"other application", "app/.argocd-source-policies.yaml", positionalSourcePatch, false},
		{"other namespace", "app/.argocd-source-other_clusters.yaml", positionalSourcePatch, false},
		{"nested kustomization", "app/base/.argocd-source.yaml", positionalSourcePatch, false},
		{"repository root outside app", ".argocd-source.yaml", positionalSourcePatch, false},
		{"no overrides", "app/.argocd-source.yaml", "# comment\n", false},
		{"no render options", "app/.argocd-source.yaml", "path: elsewhere\nkustomize: {}", false},
		{"malformed override", "app/.argocd-source.yaml", "kustomize: [", true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLayoutFile(t, dir, testCase.file, testCase.content)

			err := checkSourceOverrides(dir, "app", "gitops", "clusters")
			if testCase.reject {
				require.ErrorContains(t, err, testCase.file)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUnverifiableSourceOverride(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink("missing-target", filepath.Join(dir, ".argocd-source.yaml")))
	require.ErrorContains(t, checkSourceOverrides(dir, ".", "gitops", "clusters"), "not a regular file")
}
