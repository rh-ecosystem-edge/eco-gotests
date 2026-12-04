//go:build unit_test

package reporter

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestReporterSchemeIncludesManagedClusters(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, setReporterSchemes(scheme))
	require.True(t, scheme.Recognizes(schema.GroupVersionKind{
		Group: clusterv1.GroupName, Version: "v1", Kind: "ManagedClusterList",
	}))
}
