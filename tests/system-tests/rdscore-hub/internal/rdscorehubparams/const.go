package rdscorehubparams

import (
	k8sreporter "github.com/openshift-kni/k8sreporter"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// Label is the top-level label for all rdscore-hub tests.
	Label = "rdscore-hub"
	// LabelClusterRedeploy selects both cluster redeploy test cases (detach and reinstall).
	LabelClusterRedeploy = "rdscore-hub-cluster-redeploy"
	// LabelClusterDetach selects the standalone detach test case.
	LabelClusterDetach = "rdscore-hub-cluster-detach"
	// LabelClusterReinstall selects the standalone reinstall/redeploy test case.
	LabelClusterReinstall = "rdscore-hub-cluster-reinstall"
	// RDSCoreHubLogLevel is the klog verbosity level used by the suite.
	RDSCoreHubLogLevel = 90
)

var (
	// Labels represents the range of labels that can be used for test cases selection.
	Labels = []string{Label}

	// ReporterNamespacesToDump tells the reporter from where to collect logs.
	ReporterNamespacesToDump = map[string]string{
		"openshift-gitops": "openshift-gitops",
	}

	// ReporterCRDsToDump tells the reporter which CRs to dump on failure.
	ReporterCRDsToDump = []k8sreporter.CRData{
		{Cr: &corev1.PodList{}},
		{Cr: &appsv1.DeploymentList{}},
		{Cr: &corev1.EventList{}},
	}
)
