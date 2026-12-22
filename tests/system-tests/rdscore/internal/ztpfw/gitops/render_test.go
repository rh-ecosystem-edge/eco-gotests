//go:build unit_test

package gitops

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"github.com/stretchr/testify/require"
)

func TestWorkerRenderGuardsParentPatches(t *testing.T) {
	for _, testCase := range []struct{ name, path, value, wantError string }{
		{"patch shifts to peer on removal", "/spec/nodes/1/bmcAddress", "redfish://example.test",
			"remove worker: rendered edit changes a non-target node"},
		{"patch masks target annotation", "/spec/nodes/1/extraAnnotations", "{BareMetalHost: {existing: value}}",
			"annotate worker: rendered spec.nodes does not match"},
		{"unchanging overlay on master is allowed", "/spec/nodes/0/bmcAddress", "redfish://example.test", ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			repo := &SiteRepo{Dir: t.TempDir(), sourcePath: "app"}
			root := fmt.Sprintf(`resources: [base]
patches:
- target: {kind: ClusterInstance, name: ecore}
  patch: |-
    - op: add
      path: %s
      value: %s
`, testCase.path, testCase.value)
			writeLayoutFile(t, repo.Dir, "app/kustomization.yaml", root)
			writeLayoutFile(t, repo.Dir, "app/base/site.yaml", testInstance)

			kust, err := transform.EnsureFirmwareGenerator("resources: [site.yaml]", "ecore", true)
			require.NoError(t, err)
			writeLayoutFile(t, repo.Dir, "app/base/kustomization.yaml", kust)
			writeLayoutFile(t, repo.Dir, "app/base/"+transform.HostFirmwareSettingsFile, "baseline")
			require.NoError(t, repo.ResolveClusterInstance("ecore", "worker"))
			guard, err := repo.NewRenderGuard("ecore", "worker")
			require.NoError(t, err)

			edits, err := guard.PlanWorkerCycle(testInstance, "flipped", true)
			if testCase.wantError != "" {
				require.ErrorContains(t, err, testCase.wantError)
				require.Zero(t, edits)
			} else {
				require.NoError(t, err)
				require.NotEmpty(t, edits.InfraEnvPruned)
				require.NotEmpty(t, edits.Restored)
			}

			// Even an identical defect in both the source and expected transforms
			// cannot authorize editing a peer.
			peerEdit := strings.Replace(testInstance, "hostName: peer", "hostName: different", 1)
			require.ErrorContains(t, guard.check("bad edit", peerEdit, peerEdit, "flipped"), "non-target node")

			source, err := repo.ReadFile(repo.ClusterInstanceFile)
			require.NoError(t, err)
			require.Equal(t, testInstance, source)

			template, err := repo.ReadFile(transform.HostFirmwareSettingsFile)
			require.NoError(t, err)
			require.Equal(t, "baseline", template)
		})
	}
}
