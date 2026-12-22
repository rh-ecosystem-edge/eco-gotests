//go:build unit_test

package gitops

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"github.com/stretchr/testify/require"
)

const testInstance = `apiVersion: siteconfig.open-cluster-management.io/v1alpha1
kind: ClusterInstance
metadata:
  name: ecore
  namespace: ecore
spec:
  nodes:
    - hostName: master
      role: master
    - hostName: worker
      role: worker
    # Keep this comment with the next worker.
    - hostName: peer
      role: worker
  clusterImageSetNameRef: "5.0"
`

func writeLayoutFile(t *testing.T, root, path, text string) {
	t.Helper()

	full := filepath.Join(root, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700))
	require.NoError(t, os.WriteFile(full, []byte(text), 0o600))
}

func TestClusterInstanceLayouts(t *testing.T) {
	for _, testCase := range []struct {
		name, owner, file string
	}{
		{"existing", "ecore", "clusterinstance.yaml"},
		{"flat", ".", "ecore.yaml"},
		{"nested file", ".", "version_5.0/spoke00.yaml"},
		{"nested kustomization", "version_5.0", "ecore.yaml"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			repo := &SiteRepo{Dir: t.TempDir(), sourcePath: "siteconfig"}

			owner := filepath.Join(repo.sourcePath, testCase.owner)
			if testCase.owner != "." {
				writeLayoutFile(t, repo.Dir, "siteconfig/kustomization.yaml", "resources:\n- "+testCase.owner+"\n")
			}

			kust := "resources:\n- " + testCase.file + "\n"
			writeLayoutFile(t, repo.Dir, filepath.Join(owner, "kustomization.yaml"), kust)
			writeLayoutFile(t, repo.Dir, filepath.Join(owner, testCase.file), testInstance)

			const inactive = "siteconfig/archive/ecore.yaml"
			writeLayoutFile(t, repo.Dir, inactive, testInstance)

			require.NoError(t, repo.ResolveClusterInstance("ecore", "worker"))
			require.Equal(t, owner, repo.SiteDir)
			require.Equal(t, testCase.file, repo.ClusterInstanceFile)

			guard, err := repo.NewRenderGuard("ecore", "worker")
			require.NoError(t, err)

			withGenerator, err := transform.EnsureFirmwareGenerator(kust, "ecore", true)
			require.NoError(t, err)
			require.NoError(t, repo.WriteFile("kustomization.yaml", withGenerator))

			template, err := transform.FirmwareTemplate("worker", "ecore", map[string]string{"PowerProfile": "Custom"})
			require.NoError(t, err)
			require.NoError(t, repo.WriteFile(transform.HostFirmwareSettingsFile, template))
			require.NoError(t, guard.CheckFirmware("setup", testInstance, template))
			edits, err := guard.PlanWorkerCycle(testInstance, template, true)
			require.NoError(t, err)
			require.Contains(t, edits.Restored, transform.FirmwareConfigMap)

			untouched, err := os.ReadFile(filepath.Join(repo.Dir, inactive))
			require.NoError(t, err)
			require.Equal(t, testInstance, string(untouched))
		})
	}
}

func TestClusterInstanceDiscoveryRefusesUncertainPaths(t *testing.T) {
	repo := &SiteRepo{Dir: t.TempDir(), sourcePath: "sites"}
	writeLayoutFile(t, repo.Dir, "sites/v1.yaml", testInstance)
	writeLayoutFile(t, repo.Dir, "sites/v2.yaml", testInstance)

	for _, testCase := range []struct {
		resources, spoke, worker, wantError string
	}{
		{"[v1.yaml, v2.yaml]", "ecore", "worker", "ambiguous active ClusterInstance"},
		{"[v1.yaml]", "other", "worker", "no local ClusterInstance"},
		{"[v1.yaml]", "ecore", "absent", "not found in spec.nodes"},
		{"[.]", "ecore", "worker", "cycle"},
		{"[../../outside.yaml]", "ecore", "worker", "inside the clone"},
	} {
		writeLayoutFile(t, repo.Dir, "sites/kustomization.yaml", "resources: "+testCase.resources)
		require.ErrorContains(t, repo.ResolveClusterInstance(testCase.spoke, testCase.worker), testCase.wantError)
		require.Empty(t, repo.ClusterInstanceFile)
	}

	require.NoError(t, os.Symlink("v1.yaml", filepath.Join(repo.Dir, "sites", "linked.yaml")))
	writeLayoutFile(t, repo.Dir, "sites/kustomization.yaml", "resources: [linked.yaml]")
	require.ErrorContains(t, repo.ResolveClusterInstance("ecore", "worker"), "symlink")
}
