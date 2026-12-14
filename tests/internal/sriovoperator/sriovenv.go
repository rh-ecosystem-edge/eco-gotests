package sriovoperator

import (
	"fmt"
	"strings"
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
)

const (
	// SriovStabilizationDelay represents the delay before checking SR-IOV and MCP stability.
	SriovStabilizationDelay = 10 * time.Second
	// PollingInterval represents polling interval for wait operations.
	PollingInterval = 2 * time.Second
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
// On builds that expose SriovOperatorConfig status.conditions, also requires
// generation-fresh Ready=True with reason OperatorConfigReady. Daemonset Ready
// checks are kept as an additional requirement until callers are proven not to
// need them.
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
		if apierrors.IsNotFound(err) || strings.Contains(err.Error(), "does not exist") {
			klog.V(90).Infof("SriovOperatorConfig is absent in namespace %s, gating on daemonsets only",
				sriovOperatorNamespace)

			return nil
		}

		return fmt.Errorf("error to pull SriovOperatorConfig from namespace %s: %w",
			sriovOperatorNamespace, err)
	}

	// Operators up to and including OCP 4.22 do not publish
	// SriovOperatorConfig.status.conditions at all, so the OperatorConfigReady gate can never
	// succeed there. The daemonset checks above are the whole contract on those clusters.
	if operatorConfig.Object == nil || len(operatorConfig.Object.Status.Conditions) == 0 {
		klog.V(90).Infof("SriovOperatorConfig %s/%s has no status.conditions, gating on daemonsets only",
			sriovOperatorNamespace, operatorConfig.Definition.Name)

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

	for _, nodeState := range networkNodeStateList {
		// Operators up to and including OCP 5.0 do not publish
		// SriovNetworkNodeState.status.conditions at all (the field is added in 5.1), so a
		// Ready-condition gate can never succeed there. Fall back to the syncStatus gate this
		// helper used before the condition gate existed.
		if !nodeStateHasConditions(nodeState) {
			klog.V(90).Infof("SriovNetworkNodeState %s has no status.conditions, gating on syncStatus instead",
				nodeState.Objects.Name)

			err = nodeState.WaitUntilSyncStatus("Succeeded", waitingTime)
			if err != nil {
				return fmt.Errorf("SriovNetworkNodeState %s syncStatus not Succeeded: %w",
					nodeState.Objects.Name, err)
			}

			continue
		}

		err = nodeState.WaitForCondition(metav1.Condition{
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
	}

	poolConfigs, err := sriov.ListPoolConfigs(apiClient, sriovOperatorNamespace)
	if err != nil {
		return fmt.Errorf("failed to fetch SriovNetworkPoolConfigs %w", err)
	}

	for _, poolConfig := range poolConfigs {
		// Same version guard as for node states: pre-5.1 status has no conditions, so
		// WaitUntilStable (which requires a generation-fresh Ready condition) cannot succeed.
		if poolConfig.Object == nil || len(poolConfig.Object.Status.Conditions) == 0 {
			klog.V(90).Infof("SriovNetworkPoolConfig %s has no status.conditions, skipping stability gate",
				poolConfig.Definition.Name)

			continue
		}

		err = poolConfig.WaitUntilStable(waitingTime)
		if err != nil {
			name := poolConfig.Definition.Name
			if poolConfig.Object != nil {
				name = poolConfig.Object.Name
			}

			return fmt.Errorf("SriovNetworkPoolConfig %s not stable: %w", name, err)
		}
	}

	return nil
}

// nodeStateHasConditions reports whether the operator publishes status.conditions for a
// SriovNetworkNodeState. Streams before 5.1 leave the field absent (and the CRD prunes it).
func nodeStateHasConditions(nodeState *sriov.NetworkNodeStateBuilder) bool {
	return nodeState != nil && nodeState.Objects != nil && len(nodeState.Objects.Status.Conditions) > 0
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
