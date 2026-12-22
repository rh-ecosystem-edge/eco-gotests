package tsparams

import (
	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	nmstatev1 "github.com/nmstate/kubernetes-nmstate/api/v1"
	nmstatev1beta1 "github.com/nmstate/kubernetes-nmstate/api/v1beta1"
	"github.com/openshift-kni/k8sreporter"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netparam"
)

var (
	// TestNamespaceName day1day2 namespace where all test cases are performed.
	TestNamespaceName = "day1day2-tests"

	// Labels represents the range of labels that can be used for test cases selection.
	Labels = append(netparam.Labels, LabelSuite)

	// ReporterCRDsToDump tells to the reporter what CRs to dump.
	ReporterCRDsToDump = []k8sreporter.CRData{
		{Cr: &mcfgv1.MachineConfigPoolList{}},
		{Cr: &nmstatev1.NMStateList{}},
		{Cr: &nmstatev1.NodeNetworkConfigurationPolicyList{}},
		{Cr: &nmstatev1beta1.NodeNetworkConfigurationEnactmentList{}},
		{Cr: &nmstatev1beta1.NodeNetworkStateList{}},
		{Cr: &sriovv1.SriovNetworkNodePolicyList{}},
		{Cr: &sriovv1.SriovNetworkNodeStateList{}},
	}

	// ReporterNamespacesToDump tells to the reporter what namespaces to dump.
	ReporterNamespacesToDump = map[string]string{
		NetConfig.NMStateOperatorNamespace: "nmstate",
		NetConfig.SriovOperatorNamespace:   "sriov",
		NetConfig.MCONamespace:             "machine-config",
		TestNamespaceName:                  "other",
		"openshift-nmstate":                "nmstate operator",
	}
)
