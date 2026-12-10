package tsparams

import (
	"github.com/openshift-kni/k8sreporter"
	mcmV1Beta1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/kmm-hub/v1beta1"
	kmmV1Beta1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/kmm/v1beta1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/kmmparams"
)

var (
	// Labels represents the range of labels that can be used for test cases selection.
	Labels = append(kmmparams.Labels, LabelSuite)

	// ReporterNamespacesToDump configures reporter namespaces to dump.
	ReporterNamespacesToDump = map[string]string{
		kmmparams.KmmHubOperatorNamespace: "kmm-hub",
	}

	// ReporterCRDsToDump configures the CRs to dump.
	ReporterCRDsToDump = []k8sreporter.CRData{
		{Cr: &mcmV1Beta1.ManagedClusterModuleList{}},
		{Cr: &clusterv1.ManagedClusterList{}},
		{Cr: &kmmV1Beta1.ModuleImagesConfigList{}},
		{Cr: &kmmV1Beta1.ModuleBuildSignConfigList{}},
	}

	// ReporterNamespacesToDumpSpoke configures the spoke cluster namespaces to dump on failure.
	// NodeModulesConfigs and events in these namespaces are covered as well; nodes from all
	// namespaces are always dumped by the reporter.
	ReporterNamespacesToDumpSpoke = map[string]string{
		kmmparams.KmmOperatorNamespace:        "openshift-kmm",
		"open-cluster-management-agent":       "acm-agent",
		"open-cluster-management-agent-addon": "acm-agent-addon",
	}

	// ReporterCRDsToDumpSpoke configures the spoke cluster CRs to dump on failure.
	// NodeModulesConfigs are cluster-scoped; they are dumped without a namespace filter.
	ReporterCRDsToDumpSpoke = []k8sreporter.CRData{
		{Cr: &kmmV1Beta1.ModuleList{}},
		{Cr: &kmmV1Beta1.ModuleImagesConfigList{}},
		{Cr: &kmmV1Beta1.ModuleBuildSignConfigList{}},
		{Cr: &kmmV1Beta1.NodeModulesConfigList{}},
	}
)
