package tsparams

import (
	"time"

	"k8s.io/klog/v2"
)

const (
	// LabelSuite is the label for all the tests in this suite.
	LabelSuite = "ztpfirmware"
	// OpenshiftGitOpsNamespace is the namespace of the ArgoCD applications on the hub.
	OpenshiftGitOpsNamespace = "openshift-gitops"
	// LabelApplyTests is the label for the firmware apply (scale-out) test cases.
	LabelApplyTests = "ztpfw-apply"
	// LabelRevertTests is the label for the firmware revert (TC5) test cases.
	LabelRevertTests = "ztpfw-revert"

	// LogLevel is the verbosity of glog statements in this test suite.
	LogLevel klog.Level = 90

	// SteadyStateSettleTime is how long the spoke node count must stay unchanged
	// (with every node Ready) before it is accepted as the steady state the
	// scenarios start from. The expected counts are derived from that state
	// instead of being pinned to a fixed cluster size.
	SteadyStateSettleTime = 2 * time.Minute

	// HostFirmwareSettingsFile is the site-config repo path fragment of the HFS template.
	HostFirmwareSettingsFile = "host-firmware-settings.yaml"
	// ClusterInstanceFile is the site-config repo path fragment of the ClusterInstance.
	ClusterInstanceFile = "clusterinstance.yaml"

	// InspectSkipAnnotation is rendered from the worker's ironicInspect field.
	InspectSkipAnnotation = "inspect.metal3.io"
	// InspectSkipAnnotationValue is the value of the inspection skip annotation.
	InspectSkipAnnotationValue = "disabled"
	// RemoveAgentAnnotation is the BMAC annotation added by the scale-in prep commit.
	RemoveAgentAnnotation = "bmac.agent-install.openshift.io/remove-agent-and-node-on-delete"
	// AgentBMHLabel is the Agent CR label pointing at the BMH the agent belongs to.
	AgentBMHLabel = "agent-install.openshift.io/bmh"

	// HFSConditionValid is the HostFirmwareSettings condition for schema validity.
	HFSConditionValid = "Valid"
	// HFSConditionChangeDetected is the HostFirmwareSettings condition for pending changes.
	HFSConditionChangeDetected = "ChangeDetected"

	// BMHRegisteringState is the initial BareMetalHost provisioning state.
	BMHRegisteringState = "registering"
	// BMHPreparingState is the provisioning state that applies firmware settings.
	BMHPreparingState = "preparing"
	// BMHProvisioningState is the provisioning state while the OS is installed.
	BMHProvisioningState = "provisioning"
	// BMHProvisionedState is the state of a fully installed host.
	BMHProvisionedState = "provisioned"
	// BMHDetachedState marks a provisioned BMH detached by assisted-service (normal steady state).
	BMHDetachedState = "detached"

	// ArgoCDSyncTimeout is the budget for ArgoCD to observe a pushed commit and sync it.
	ArgoCDSyncTimeout = 10 * time.Minute
	// ArgoCDSyncPollInterval is the poll interval for ArgoCD sync state.
	ArgoCDSyncPollInterval = 15 * time.Second
	// SiteConfigSettleTime is the extra time for SiteConfig reconciliation after a sync.
	SiteConfigSettleTime = 5 * time.Minute
	// BMHAppearTimeout is the budget for the re-created BMH object to appear after a sync.
	BMHAppearTimeout = 10 * time.Minute
	// BMHAppearPollInterval is the interval between hub resource checks.
	BMHAppearPollInterval = 5 * time.Second
	// BMHPruneTimeout is the budget for pruneManifests to delete the BMH at the prune
	// commit (scale-in commit B of the documented flow). The deletion goes through
	// ironic node cleaning (the host boots a cleaning ISO over slow iDRAC virtual
	// media), measured at ~18 minutes live; the campaign's ISO-streaming upper bound
	// (45 min) leaves ample headroom.
	BMHPruneTimeout = 30 * time.Minute
	// BMHAnnotationTimeout is the budget for the scale-in commit-A annotation to land
	// on the live BMH (sync + SiteConfig render + BMH update) - the documented
	// verification step between the two scale-in commits.
	BMHAnnotationTimeout = 10 * time.Minute
	// AgentGoneTimeout is the budget for BMAC to delete the Agent automatically after
	// the annotated BMH is pruned (the docs' verification promise; the manual agent
	// deletion kicks in only after this expires).
	AgentGoneTimeout = 5 * time.Minute
	// AgentCascadeTimeout is the budget for the agent-deletion cleanup cascade.
	AgentCascadeTimeout = 10 * time.Minute
	// PreparingWithFirmwareTimeout is the budget for the preparing phase while BMO pushes
	// the BIOS settings (1-2 reboots, ~10 minutes observed).
	PreparingWithFirmwareTimeout = 30 * time.Minute
	// PreparingWithoutFirmwareTimeout is the budget for preparing without a firmware apply.
	PreparingWithoutFirmwareTimeout = 5 * time.Minute
	// ScaleOutReadyTimeout is the budget for the node to become Ready after the re-add
	// commit (REJOIN ~20-50 min, RE-IMAGE up to ~90 min).
	ScaleOutReadyTimeout = 90 * time.Minute
	// ScaleInSteadyTimeout is the budget to reach steady state B (4 nodes).
	ScaleInSteadyTimeout = 15 * time.Minute
	// BootstrapCSRGrace is measured from request creation, even for a slow re-image.
	BootstrapCSRGrace = 10 * time.Minute
	// CSRSettleTimeout allows the cluster approver to finish after registration.
	CSRSettleTimeout = 5 * time.Minute
	// OVNRecoveryTimeout is the budget for the node to become Ready after the OVN/MCD fixes.
	OVNRecoveryTimeout = 15 * time.Minute
	// CrioMetricsPodTimeout is the budget for the crio metrics pod to run after CSR approval.
	CrioMetricsPodTimeout = 10 * time.Minute

	// CrioMetricsPodPrefix is the prefix of the crio metrics pod on a joined worker node.
	CrioMetricsPodPrefix = "kube-rbac-proxy-crio-"
	// CrioMetricsPodNamespace is the namespace of the crio metrics pod.
	CrioMetricsPodNamespace = "openshift-machine-config-operator"

	// MachineAPINamespace is the spoke namespace of the machine API objects.
	MachineAPINamespace = "openshift-machine-api"
	// OvnKubernetesNamespace is the spoke namespace of the ovnkube-node pods.
	OvnKubernetesNamespace = "openshift-ovn-kubernetes"
	// OvnKubeNodePodLabel is the label selector of the ovnkube-node daemonset pods.
	OvnKubeNodePodLabel = "app=ovnkube-node"
	// WorkerMachineConfigPoolName is the spoke worker MachineConfigPool name.
	WorkerMachineConfigPoolName = "worker"
	// MCDCurrentConfigAnnotation is the node annotation holding the MachineConfigDaemon's
	// current configuration (the bootstrap-mode fix sets it from the rendered pool config).
	MCDCurrentConfigAnnotation = "machineconfiguration.openshift.io/currentConfig"
	// MCDDesiredConfigAnnotation is the node annotation holding the MachineConfigDaemon's
	// desired configuration; a re-imaged node needs it to leave bootstrap mode.
	MCDDesiredConfigAnnotation = "machineconfiguration.openshift.io/desiredConfig"
)

// OVNNodeAnnotationKeys are the nine stale OVN annotations that must be removed from a
// re-imaged node object before ovnkube-node can start ("k8s.ovn.org/node-chassis-id cannot
// be changed once set" crash loop otherwise).
var OVNNodeAnnotationKeys = []string{
	"k8s.ovn.org/node-chassis-id",
	"k8s.ovn.org/node-primary-ifaddr",
	"k8s.ovn.org/node-masquerade-subnet",
	"k8s.ovn.org/node-id",
	"k8s.ovn.org/node-subnets",
	"k8s.ovn.org/l3-gateway-config",
	"k8s.ovn.org/node-transit-switch-port-ifaddr",
	"k8s.ovn.org/host-cidrs",
	"k8s.ovn.org/node-encap-ips",
}
