//go:build unit_test

package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"github.com/stretchr/testify/require"
)

//nolint:funlen // one linear walk through the git history scenarios
func TestOriginalFirmwareValues(t *testing.T) {
	const (
		worker, file = "worker-a", "hfs.yaml"
		original     = `apiVersion: metal3.io/v1alpha1
kind: HostFirmwareSettings
metadata:
  name: worker-a
  annotations:
    CustomMode: Leave metadata alone
spec:
  settings:
    ProcCStates: "Enabled"
    CustomMode: "Auto"
    Unrelated: "Keep"
`
	)

	dir := t.TempDir()
	repository, err := git.PlainInit(dir, false)
	require.NoError(t, err)

	repo := &SiteRepo{Repository: repository, Dir: dir, SiteDir: "site-a"}
	require.NoError(t, os.Mkdir(filepath.Join(dir, repo.SiteDir), 0o700))

	worktree, err := repository.Worktree()
	require.NoError(t, err)

	commit := func(path, content, msg string) string {
		t.Helper()
		require.NoError(t, repo.WriteFile(path, content))

		_, err := worktree.Add(filepath.Join(repo.SiteDir, path))
		require.NoError(t, err)

		identity := &object.Signature{Name: "test", Email: "a@b.test", When: time.Now()}
		hash, err := worktree.Commit(msg, &git.CommitOptions{Author: identity})
		require.NoError(t, err)

		return hash.String()
	}
	initial := commit(file, original, "initial settings")
	_, err = repo.OriginalFirmwareValues(file, worker, "", nil)
	require.Error(t, err)

	// After an apply rollback, recovery reads values at the printed SHA even if
	// both targeted and unrelated values have since changed on the branch.
	manual := strings.NewReplacer(
		`CustomMode: "Auto"`, `CustomMode: "Fast"`,
		`Unrelated: "Keep"`, `Unrelated: "Later"`).Replace(original)
	commit(file, manual, "operator adjusts profile")

	keys := map[string]string{"CustomMode": "Manual"}
	values, err := repo.OriginalFirmwareValues(file, worker, initial, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"CustomMode": "Auto"}, values)

	uppercaseValues, err := repo.OriginalFirmwareValues(file, worker, strings.ToUpper(initial), keys)
	require.NoError(t, err)
	require.Equal(t, values, uppercaseValues)

	_, err = repo.OriginalFirmwareValues(file, worker, strings.Repeat("e", 40), keys)
	require.ErrorContains(t, err, "not found")
	_, err = repo.OriginalFirmwareValues(file, worker, initial, map[string]string{"Absent": "X"})
	require.ErrorContains(t, err, "no value for Absent")

	applied := strings.NewReplacer("Enabled", "Disabled", "Fast", "Manual").Replace(manual)
	// This is the subject used by existing apply runs, including custom payloads.
	commit(file, applied, "ztpfw apply: set CustomMode, ProcCStates to their applied values")
	commit("clusterinstance.yaml", "re-added worker", "scale out")
	commit("other-site.yaml", "other change", "unrelated commit")

	values, err = repo.OriginalFirmwareValues(file, worker, "", nil)
	require.NoError(t, err)

	want := map[string]string{"ProcCStates": "Enabled", "CustomMode": "Fast"}
	require.Equal(t, want, values)

	_, err = repo.OriginalFirmwareValues(file, "worker-b", "", nil)
	require.Error(t, err)

	later := strings.Replace(applied, `Unrelated: "Later"`, "Unrelated: \"New\"\n    Added: \"Keep\"", 1)
	commit(file, later, "change unrelated setting and add one")
	later = strings.Replace(later, `CustomMode: "Manual"`, `CustomMode:   "Tuned"  # operator note`, 1)
	commit(file, later, "edit a setting previously changed by apply")
	values, err = repo.OriginalFirmwareValues(file, worker, "", nil)
	require.NoError(t, err)
	require.Equal(t, want, values)
	restored, err := transform.FlipFirmwareValues(later, values)
	require.NoError(t, err)

	wantRestored := strings.NewReplacer(
		`States: "Disabled"`, `States: "Enabled"`,
		`   "Tuned"  #`, `   "Fast"  #`).Replace(later)
	require.Equal(t, wantRestored, restored)

	_, err = repo.OriginalFirmwareValues(file, worker, initial, keys)
	require.ErrorContains(t, err, "newer firmware apply")

	commit(file, restored, "ztpfw revert: restore original Git values for CustomMode, ProcCStates")
	commit(file, strings.Replace(restored, `Added: "Keep"`, `Added: "Later"`, 1), "edit after revert")
	_, err = repo.OriginalFirmwareValues(file, worker, "", nil)
	require.ErrorContains(t, err, "already been reverted")
}
