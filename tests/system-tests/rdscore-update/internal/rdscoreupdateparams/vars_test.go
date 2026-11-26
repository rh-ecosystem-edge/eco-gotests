//go:build unit_test

package rdscoreupdateparams

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	"github.com/stretchr/testify/require"
)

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
