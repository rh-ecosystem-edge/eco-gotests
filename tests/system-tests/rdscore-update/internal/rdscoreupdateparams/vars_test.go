//go:build unit_test

package rdscoreupdateparams

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/stretchr/testify/require"
)

func TestReporterCRDsToDumpIncludesZTPNamespaces(t *testing.T) {
	resources := make(map[string][]string)

	for _, entry := range ReporterCRDsToDump {
		if entry.Namespace == nil {
			continue
		}

		kind := entry.Cr.GetObjectKind().GroupVersionKind().String()
		resources[*entry.Namespace] = append(resources[*entry.Namespace], kind)
	}

	expected := []string{
		"policy.open-cluster-management.io/v1, Kind=PolicyList",
		"ran.openshift.io/v1alpha1, Kind=ClusterGroupUpgradeList",
	}
	require.Equal(t, map[string][]string{
		"ztp-common":        expected,
		"ztp-core-policies": expected,
		"ztp-install":       expected,
		"ztp-site":          expected,
		"ztp-group":         expected,
		"ztp-update":        expected,
	}, resources)
}

func TestReporterNamespacesToDump(t *testing.T) {
	cfg := &rdscoreupdateconfig.Config{
		ClustersAppNamespace: "openshift-gitops",
		Upgrades: []rdscoreupdateconfig.Upgrade{
			{Namespace: "default"},
			{Namespace: "other"},
			{Namespace: ""},
		},
	}

	require.Equal(t, map[string]string{
		"openshift-operators": "", "openshift-gitops": "", "default": "", "other": "",
	}, ReporterNamespacesToDump(cfg))
	require.Equal(t, map[string]string{"openshift-operators": ""}, ReporterNamespacesToDump(nil))
}
