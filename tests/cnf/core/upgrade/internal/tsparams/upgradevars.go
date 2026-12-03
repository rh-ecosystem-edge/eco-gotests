package tsparams

import (
	"github.com/openshift-kni/k8sreporter"
	corev1 "k8s.io/api/core/v1"
	policiesv1 "open-cluster-management.io/governance-policy-propagator/api/v1"
)

var (
	// Labels represents the range of labels that can be used for test cases selection.
	Labels = []string{LabelSuite, LabelCoreUpgradeTestCases}

	// ReporterCRsToDump is the CRs the reporter should dump.
	ReporterCRsToDump = []k8sreporter.CRData{
		{Cr: &corev1.NamespaceList{}},
		{Cr: &corev1.PodList{}},
		{Cr: &policiesv1.PolicyList{}},
	}
)

// ReporterNamespacesToDump tells the reporter which namespaces to collect pod logs from. The
// policy and CGU namespaces are configurable, so they are passed in rather than hardcoded.
func ReporterNamespacesToDump(policiesNamespace, cguNamespace string) map[string]string {
	return map[string]string{
		policiesNamespace:     "ztp-policies",
		cguNamespace:          "cgu",
		"openshift-operators": "operators",
	}
}
