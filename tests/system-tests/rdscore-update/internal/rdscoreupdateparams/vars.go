package rdscoreupdateparams

import (
	"github.com/openshift-kni/k8sreporter"
	argocdv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	policiesv1 "open-cluster-management.io/governance-policy-propagator/api/v1"
)

var (
	// Labels contains the suite's Ginkgo labels.
	Labels = []string{Label}

	// ReporterCRDsToDump lists hub resources to collect on failure.
	ReporterCRDsToDump = reporterCRDsToDump()
)

func reporterCRDsToDump() []k8sreporter.CRData {
	resources := []k8sreporter.CRData{
		{Cr: &corev1.PodList{}},
		{Cr: &corev1.EventList{}},
		{Cr: &argocdv1alpha1.ApplicationList{}},
		{Cr: &clusterv1.ManagedClusterList{}},
		{Cr: &policiesv1.PolicyList{}},
		{Cr: &cguv1alpha1.ClusterGroupUpgradeList{}},
	}

	for _, namespace := range []string{
		"ztp-common", "ztp-core-policies", "ztp-install", "ztp-site", "ztp-group", "ztp-update",
	} {
		// Preserve every API field, including fields not represented by the installed Go types.
		resources = append(resources,
			k8sreporter.CRData{
				Cr:        unstructuredList(policiesv1.GroupVersion.WithKind("PolicyList")),
				Namespace: &namespace,
			},
			k8sreporter.CRData{
				Cr:        unstructuredList(cguv1alpha1.SchemeGroupVersion.WithKind("ClusterGroupUpgradeList")),
				Namespace: &namespace,
			},
		)
	}

	return resources
}

func unstructuredList(kind schema.GroupVersionKind) *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kind)

	return list
}

// ReporterNamespacesToDump returns hub namespaces from which to collect pod logs.
func ReporterNamespacesToDump(cfg *rdscoreupdateconfig.Config) map[string]string {
	namespaces := map[string]string{"openshift-operators": ""}
	if cfg == nil {
		return namespaces
	}

	if cfg.ClustersAppNamespace != "" {
		namespaces[cfg.ClustersAppNamespace] = ""
	}

	for _, upgrade := range cfg.Upgrades {
		if upgrade.Namespace != "" {
			namespaces[upgrade.Namespace] = ""
		}
	}

	return namespaces
}
