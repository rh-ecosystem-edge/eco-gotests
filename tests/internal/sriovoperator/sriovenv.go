package sriovoperator

import (
	"context"
	"fmt"
	"time"

	srIovV1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/daemonset"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/sriov"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/cluster"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// SriovStabilizationDelay represents the delay before checking SR-IOV and MCP stability.
	SriovStabilizationDelay = 10 * time.Second
	// PollingInterval represents polling interval for wait operations.
	PollingInterval = 2 * time.Second
	// sriovOperatorConfigName is the name of the singleton SriovOperatorConfig of a deployment.
	sriovOperatorConfigName = "default"
)

var (
	// OperatorConfigDaemon defaults SR-IOV network config daemonset.
	OperatorConfigDaemon = "sriov-network-config-daemon"
	// OperatorWebhook defaults SR-IOV webhook daemonset.
	OperatorWebhook = "operator-webhook"
	// OperatorResourceInjector defaults SR-IOV network resource injector daemonset.
	OperatorResourceInjector = "network-resources-injector"
	// OperatorSriovDaemonsets represents all default SR-IOV operator daemonset names.
	OperatorSriovDaemonsets = []string{OperatorConfigDaemon, OperatorWebhook, OperatorResourceInjector}
)

// IsSriovDeployed verifies that the sriov operator is deployed.
// The namespace and the three operator daemonsets must be ready. When the installed CRD publishes
// SriovOperatorConfig status.conditions, generation-fresh Ready=True with reason
// OperatorConfigReady is required as well. Releases without that field (4.22 and older), and
// clusters deployed without a SriovOperatorConfig object (below 4.16), are accepted on the
// namespace and daemonset checks alone. Daemonset Ready checks are kept as an additional
// requirement until callers are proven not to need them.
func IsSriovDeployed(apiClient *clients.Settings, sriovOperatorNamespace string) error {
	klog.V(90).Infof("Checking if SriovOperator is deployed")

	sriovNS := namespace.NewBuilder(apiClient, sriovOperatorNamespace)
	if !sriovNS.Exists() {
		return fmt.Errorf("error SR-IOV namespace %s doesn't exist", sriovNS.Definition.Name)
	}

	for _, sriovDaemonsetName := range OperatorSriovDaemonsets {
		sriovDaemonset, err := daemonset.Pull(
			apiClient, sriovDaemonsetName, sriovOperatorNamespace)
		if err != nil {
			return fmt.Errorf("error to pull SR-IOV daemonset %s from the cluster", sriovDaemonsetName)
		}

		if !sriovDaemonset.IsReady(30 * time.Second) {
			return fmt.Errorf("error SR-IOV daemonset %s is not in ready/ready state",
				sriovDaemonsetName)
		}
	}

	operatorConfig, err := sriov.PullOperatorConfig(apiClient, sriovOperatorNamespace)
	if err != nil {
		// Clusters below 4.16 are deployed without a SriovOperatorConfig object: the deploy script
		// creates it only from 4.16, and older operators do not create it themselves. Absence is
		// therefore not a readiness failure once the namespace and the daemonsets above are ready.
		if isSriovOperatorConfigAbsent(apiClient, sriovOperatorNamespace) {
			klog.V(90).Infof("SriovOperatorConfig is absent in namespace %s, gating on daemonsets only",
				sriovOperatorNamespace)

			return nil
		}

		return fmt.Errorf("error to pull SriovOperatorConfig from namespace %s: %w",
			sriovOperatorNamespace, err)
	}

	// SriovOperatorConfigStatus publishes conditions from operator 5.0 on; releases up to and
	// including 4.22 have no conditions field in the CRD at all. The installed schema decides, so
	// an unreconciled object cannot be mistaken for an operator without the field.
	operatorConfigHasConditions := operatorConfig.Object != nil &&
		len(operatorConfig.Object.Status.Conditions) > 0
	operatorConfigSupport := statusConditionsSupportFor(apiClient, sriovOperatorConfigCRDName)

	if !usesConditionGate(operatorConfigSupport, operatorConfigHasConditions) {
		klog.V(90).Infof("SriovOperatorConfig %s/%s cannot publish status.conditions (support=%d), "+
			"gating on daemonsets only", sriovOperatorNamespace, operatorConfig.Definition.Name, operatorConfigSupport)

		return nil
	}

	// WaitUntilReady does not enforce Reason; require OperatorConfigReady explicitly.
	err = operatorConfig.WaitForCondition(metav1.Condition{
		Type:   srIovV1.ConditionReady,
		Status: metav1.ConditionTrue,
		Reason: srIovV1.ReasonOperatorConfigReady,
	}, 30*time.Second)
	if err != nil {
		return fmt.Errorf("SriovOperatorConfig not Ready/OperatorConfigReady in namespace %s: %w",
			sriovOperatorNamespace, err)
	}

	klog.V(90).Infof("SriovOperator deploy check path=conditions+daemonsets")

	return nil
}

// WaitForSriovStable waits until SriovNetworkNodeStates and SriovNetworkPoolConfigs in the
// namespace are stable: NodeState Ready=True then WaitUntilStable; each PoolConfig WaitUntilStable.
// The installed CRD schema decides whether those condition gates are usable at all: where the
// CRDs publish no status.conditions (node state and pool config before 5.1), node states are gated
// on syncStatus=Succeeded instead and pool configs are not waited on.
// No-op for pools when none exist.
func WaitForSriovStable(apiClient *clients.Settings, waitingTime time.Duration, sriovOperatorNamespace string) error {
	klog.V(90).Infof("Waiting for SR-IOV become stable.")

	networkNodeStateList, err := sriov.ListNetworkNodeState(apiClient, sriovOperatorNamespace)
	if err != nil {
		return fmt.Errorf("failed to fetch nodes state %w", err)
	}

	if len(networkNodeStateList) == 0 {
		return nil
	}

	nodeStateSupport := statusConditionsSupportFor(apiClient, sriovNodeStateCRDName)

	for _, nodeState := range networkNodeStateList {
		if err := waitForNodeStateStable(nodeState, nodeStateSupport, waitingTime); err != nil {
			return err
		}
	}

	poolConfigs, err := sriov.ListPoolConfigs(apiClient, sriovOperatorNamespace)
	if err != nil {
		return fmt.Errorf("failed to fetch SriovNetworkPoolConfigs %w", err)
	}

	poolConfigSupport := statusConditionsSupportFor(apiClient, sriovPoolConfigCRDName)

	for _, poolConfig := range poolConfigs {
		if err := waitForPoolConfigStable(poolConfig, poolConfigSupport, waitingTime); err != nil {
			return err
		}
	}

	return nil
}

// waitForNodeStateStable waits until one SriovNetworkNodeState is stable, using the condition gate
// the installed CRD supports.
func waitForNodeStateStable(
	nodeState *sriov.NetworkNodeStateBuilder,
	support statusConditionsSupport,
	waitingTime time.Duration) error {
	if nodeState == nil || nodeState.Objects == nil {
		return fmt.Errorf("SriovNetworkNodeState object is empty")
	}

	// SriovNetworkNodeStateStatus publishes conditions from operator 5.1 on. Releases up to and
	// including 5.0 have no conditions field in the CRD, so a Ready-condition gate can never
	// succeed there. Fall back to the syncStatus gate this helper used before the condition gate
	// existed.
	if !usesConditionGate(support, nodeStateHasConditions(nodeState)) {
		klog.V(90).Infof("SriovNetworkNodeState %s cannot publish status.conditions (support=%d), "+
			"gating on syncStatus instead", nodeState.Objects.Name, support)

		err := nodeState.WaitUntilSyncStatus("Succeeded", waitingTime)
		if err != nil {
			return fmt.Errorf("SriovNetworkNodeState %s syncStatus not Succeeded: %w",
				nodeState.Objects.Name, err)
		}

		return nil
	}

	err := nodeState.WaitForCondition(metav1.Condition{
		Type:   srIovV1.ConditionReady,
		Status: metav1.ConditionTrue,
	}, waitingTime)
	if err != nil {
		if cond := nodeState.GetCondition(srIovV1.ConditionReady); cond != nil {
			return fmt.Errorf("SriovNetworkNodeState %s not Ready (status=%s reason=%s): %w",
				nodeState.Objects.Name, cond.Status, cond.Reason, err)
		}

		return fmt.Errorf("SriovNetworkNodeState %s Ready condition not met: %w",
			nodeState.Objects.Name, err)
	}

	err = nodeState.WaitUntilStable(waitingTime)
	if err != nil {
		return err
	}

	return nil
}

// waitForPoolConfigStable waits until one SriovNetworkPoolConfig is stable, using the condition
// gate the installed CRD supports.
func waitForPoolConfigStable(
	poolConfig *sriov.PoolConfigBuilder,
	support statusConditionsSupport,
	waitingTime time.Duration) error {
	if poolConfig == nil {
		return fmt.Errorf("SriovNetworkPoolConfig object is empty")
	}

	// Same schema guard as for node states: pre-5.1 SriovNetworkPoolConfig status has no
	// conditions, so WaitUntilStable (which requires a generation-fresh Ready condition) cannot
	// succeed there. A pool the installed operator does publish conditions for is still waited on,
	// even before it has reported its first one.
	poolConfigHasConditions := poolConfig.Object != nil && len(poolConfig.Object.Status.Conditions) > 0
	if !usesConditionGate(support, poolConfigHasConditions) {
		klog.V(90).Infof("SriovNetworkPoolConfig %s cannot publish status.conditions (support=%d), "+
			"skipping stability gate", poolConfig.Definition.Name, support)

		return nil
	}

	err := poolConfig.WaitUntilStable(waitingTime)
	if err != nil {
		name := poolConfig.Definition.Name
		if poolConfig.Object != nil {
			name = poolConfig.Object.Name
		}

		return fmt.Errorf("SriovNetworkPoolConfig %s not stable: %w", name, err)
	}

	return nil
}

// nodeStateHasConditions reports whether a SriovNetworkNodeState has already published any status
// condition. It is only consulted when the CRD schema could not be read: an empty list on its own
// does not prove the operator cannot publish conditions, since a freshly created node state has
// none until it is reconciled.
func nodeStateHasConditions(nodeState *sriov.NetworkNodeStateBuilder) bool {
	return nodeState != nil && nodeState.Objects != nil && len(nodeState.Objects.Status.Conditions) > 0
}

// isSriovOperatorConfigAbsent reports whether the default SriovOperatorConfig object is missing
// from the namespace. PullOperatorConfig collapses the API NotFound error into a plain string, so
// existence has to be checked separately to tell an old cluster without the object apart from a
// real pull failure.
func isSriovOperatorConfigAbsent(apiClient *clients.Settings, sriovOperatorNamespace string) bool {
	operatorConfig := &srIovV1.SriovOperatorConfig{}
	err := apiClient.Get(context.TODO(), runtimeClient.ObjectKey{
		Name:      sriovOperatorConfigName,
		Namespace: sriovOperatorNamespace,
	}, operatorConfig)

	return apierrors.IsNotFound(err)
}

// WaitForSriovAndMCPStable waits until SR-IOV and MCP stable.
func WaitForSriovAndMCPStable(
	apiClient *clients.Settings,
	waitingTime,
	stableDuration time.Duration,
	mcpName,
	sriovOperatorNamespace string) error {
	klog.V(90).Infof("Waiting for SR-IOV and MCP become stable.")
	time.Sleep(SriovStabilizationDelay)

	err := WaitForSriovStable(apiClient, waitingTime, sriovOperatorNamespace)
	if err != nil {
		return err
	}

	err = cluster.WaitForMcpStable(apiClient, waitingTime, stableDuration, mcpName)
	if err != nil {
		return err
	}

	return nil
}

// CreateSriovPolicyAndWaitUntilItsApplied creates SriovNetworkNodePolicy and waits until
// it's successfully applied.
func CreateSriovPolicyAndWaitUntilItsApplied(
	apiClient *clients.Settings,
	workerLabel,
	sriovOperatorNamespace string,
	sriovPolicy *sriov.PolicyBuilder,
	timeout,
	stableDuration time.Duration) error {
	klog.V(90).Infof("Creating SriovNetworkNodePolicy %s and waiting until it's successfully applied.",
		sriovPolicy.Definition.Name)

	_, err := sriovPolicy.Create()
	if err != nil {
		return err
	}

	err = WaitForSriovAndMCPStable(
		apiClient, timeout, stableDuration, workerLabel, sriovOperatorNamespace)
	if err != nil {
		return err
	}

	return nil
}

// RemoveSriovConfigurationAndWaitForSriovAndMCPStable removes all SR-IOV networks
// and policies in SR-IOV operator namespace.
func RemoveSriovConfigurationAndWaitForSriovAndMCPStable(
	apiClient *clients.Settings,
	workerLabel,
	sriovOperatorNamespace string,
	mcoTimeout,
	timeout time.Duration) error {
	klog.V(90).Infof("Removing all SR-IOV networks and policies")

	err := RemoveAllSriovNetworks(apiClient, sriovOperatorNamespace, timeout)
	if err != nil {
		klog.V(90).Infof("Failed to remove all SR-IOV networks")

		return err
	}

	err = RemoveAllPoliciesAndWaitForSriovAndMCPStable(apiClient, workerLabel, sriovOperatorNamespace, mcoTimeout)
	if err != nil {
		klog.V(90).Infof("Failed to remove all SR-IOV policies")

		return err
	}

	return nil
}

// RemoveAllSriovNetworks removes all SR-IOV networks.
func RemoveAllSriovNetworks(apiClient *clients.Settings, sriovOperatorNamespace string, timeout time.Duration) error {
	klog.V(90).Infof("Removing all SR-IOV networks")

	sriovNs, err := namespace.Pull(apiClient, sriovOperatorNamespace)
	if err != nil {
		klog.V(90).Infof("Failed to pull SR-IOV operator namespace")

		return err
	}

	err = sriovNs.CleanObjects(
		timeout,
		sriov.GetSriovNetworksGVR())
	if err != nil {
		klog.V(90).Infof("Failed to remove SR-IOV networks from SR-IOV operator namespace")

		return err
	}

	return nil
}

// RemoveAllPoliciesAndWaitForSriovAndMCPStable removes all  SriovNetworkNodePolicies and waits until
// SR-IOV and MCP become stable.
func RemoveAllPoliciesAndWaitForSriovAndMCPStable(
	apiClient *clients.Settings,
	workerLabel,
	sriovOperatorNamespace string,
	timeout time.Duration) error {
	klog.V(90).Infof("Deleting all SriovNetworkNodePolicies and waiting for SR-IOV and MCP become stable.")

	err := sriov.CleanAllNetworkNodePolicies(apiClient, sriovOperatorNamespace)
	if err != nil {
		return err
	}

	return WaitForSriovAndMCPStable(
		apiClient, timeout, time.Minute,
		workerLabel, sriovOperatorNamespace)
}

// DiscoverInterfaceUnderTestVendorID discovers vendor ID for a given SR-IOV interface.
func DiscoverInterfaceUnderTestVendorID(
	apiClient *clients.Settings,
	sriovOperatorNamespace,
	srIovInterfaceUnderTest,
	workerNodeName string) (string, error) {
	sriovInterfaces, err := sriov.NewNetworkNodeStateBuilder(
		apiClient, workerNodeName, sriovOperatorNamespace).GetUpNICs()
	if err != nil {
		return "", err
	}

	for _, srIovInterface := range sriovInterfaces {
		if srIovInterface.Name == srIovInterfaceUnderTest {
			return srIovInterface.Vendor, nil
		}
	}

	return "", fmt.Errorf("interface %s not found", srIovInterfaceUnderTest)
}
