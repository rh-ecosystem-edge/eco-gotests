package tsparams

import (
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/openshift-kni/k8sreporter"
	agentInstallV1Beta1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/assisted/api/v1beta1"
	siteconfigv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/siteconfig/v1alpha1"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
)

var (
	// ReporterHubNamespacesToDump tells to the reporter which namespaces on the hub to collect pod logs from.
	ReporterHubNamespacesToDump = map[string]string{
		SpokeName:                "",
		OpenshiftGitOpsNamespace: "",
	}

	// ReporterSpokeNamespacesToDump tells to the reporter which namespaces on the spoke to collect pod logs from.
	ReporterSpokeNamespacesToDump = map[string]string{
		MachineAPINamespace:     "",
		CrioMetricsPodNamespace: "",
		OvnKubernetesNamespace:  "",
	}

	// ReporterHubCRsToDump is the CRs the reporter should dump on the hub.
	ReporterHubCRsToDump = []k8sreporter.CRData{
		{Cr: &corev1.NamespaceList{}},
		{Cr: &corev1.PodList{}},
		{Cr: &bmhv1alpha1.BareMetalHostList{}, Namespace: ptr.To(SpokeName)},
		{Cr: &bmhv1alpha1.HostFirmwareSettingsList{}, Namespace: ptr.To(SpokeName)},
		{Cr: &bmhv1alpha1.PreprovisioningImageList{}, Namespace: ptr.To(SpokeName)},
		{Cr: &agentInstallV1Beta1.AgentList{}, Namespace: ptr.To(SpokeName)},
		{Cr: &siteconfigv1alpha1.ClusterInstanceList{}, Namespace: ptr.To(SpokeName)},
	}

	// ReporterSpokeCRsToDump is the CRs the reporter should dump on the spoke.
	ReporterSpokeCRsToDump = []k8sreporter.CRData{
		{Cr: &corev1.NamespaceList{}},
		{Cr: &corev1.PodList{}},
		{Cr: &corev1.NodeList{}},
		{Cr: &certificatesv1.CertificateSigningRequestList{}},
	}
)
