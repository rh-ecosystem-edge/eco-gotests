// Package helpers provides the shared query and wait logic of the ZTP firmware
// scenarios: HostFirmwareSettings state, BMC credentials from the hub secret, and the
// node-join wait loop with symptom-driven RE-IMAGE finishing.
package helpers

import (
	"context"
	"fmt"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/assisted"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusteroperator"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/finishing"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GetHFS returns the live HostFirmwareSettings object of the worker.
func GetHFS(apiClient *clients.Settings, name, nsname string) (*bmhv1alpha1.HostFirmwareSettings, error) {
	if apiClient == nil || name == "" || nsname == "" {
		return nil, fmt.Errorf("getting HostFirmwareSettings requires a client, name and namespace")
	}

	if err := apiClient.AttachScheme(bmhv1alpha1.AddToScheme); err != nil {
		return nil, err
	}

	key := client.ObjectKey{Name: name, Namespace: nsname}
	hfs := &bmhv1alpha1.HostFirmwareSettings{}

	if err := apiClient.Client.Get(context.Background(), key, hfs); err != nil {
		return nil, fmt.Errorf("failed to get HFS %s/%s: %w", nsname, name, err)
	}

	return hfs, nil
}

// HFSCondition returns the status of the given HFS status condition ("" when absent).
func HFSCondition(hfs *bmhv1alpha1.HostFirmwareSettings, conditionType string) string {
	for _, condition := range hfs.Status.Conditions {
		if condition.Type == conditionType {
			return string(condition.Status)
		}
	}

	return ""
}

// WaitHFSCondition polls the HFS until the given condition reaches the wanted status.
func WaitHFSCondition(
	apiClient *clients.Settings, name, nsname, conditionType, wanted string, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		hfs, err := GetHFS(apiClient, name, nsname)
		if err == nil {
			if value := HFSCondition(hfs, conditionType); value == wanted {
				klog.V(4).Infof("HFS %s/%s condition %s=%s", nsname, name, conditionType, wanted)

				return nil
			}

			klog.V(4).Infof("waiting for HFS %s condition %s=%s (currently %q)",
				name, conditionType, wanted, HFSCondition(hfs, conditionType))
		}

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("HFS %s/%s condition %s did not reach %s within %s",
		nsname, name, conditionType, wanted, timeout)
}

// GetSpokeBMCredentials reads the BMC (Redfish) credentials of the worker from the hub
// secret referenced by its ClusterInstance node block.
func GetSpokeBMCredentials(apiClient *clients.Settings, secretName, nsname string) (string, string, error) {
	ctx := context.TODO()

	secret, err := apiClient.Secrets(nsname).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("failed to get BMC secret %s/%s: %w", nsname, secretName, err)
	}

	username, found := secret.Data["username"]
	if !found {
		return "", "", fmt.Errorf("BMC secret %s/%s has no username key", nsname, secretName)
	}

	password, found := secret.Data["password"]
	if !found {
		return "", "", fmt.Errorf("BMC secret %s/%s has no password key", nsname, secretName)
	}

	return string(username), string(password), nil
}

// readWorkerNode returns nil while the worker has no Node object.
func readWorkerNode(apiClient *clients.Settings, nodeName string) (*corev1.Node, error) {
	node := &corev1.Node{}

	err := apiClient.Get(context.TODO(), client.ObjectKey{Name: nodeName}, node)
	if apierrors.IsNotFound(err) {
		return nil, nil //nolint:nilnil // NotFound is an expected state between worker registrations.
	}

	if err != nil {
		return nil, fmt.Errorf("failed to read node %s: %w", nodeName, err)
	}

	return node, nil
}

func nodeReady(node *corev1.Node) bool {
	if node == nil {
		return false
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

// WaitForNodeJoin waits for the scale-out to fully complete: the BMH provisioned, the
// worker's agent reporting Installed, and the node Ready on the spoke. The RE-IMAGE
// finishing fixes are applied on symptom detection while waiting:
//
//   - a verified bootstrap CSR blocked by a pre-created Node may need approval
//   - a NotReady node with a confirmed OVN chassis-ID crash loop gets one repair
//   - a node missing the MCD currentConfig/desiredConfig annotations gets them set from
//     the worker pool's rendered configuration
//
//nolint:gocognit // symptom-driven supervision of an externally driven re-install
func WaitForNodeJoin(
	hubClient, spokeClient *clients.Settings,
	bmhName, nodeName, nsname string,
	bootstrap finishing.BootstrapFallback,
	timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	bmhProvisioned := false
	ovnRepaired := false

	var ovnRepair finishing.OVNRepair

	for time.Now().Before(deadline) {
		if !bmhProvisioned {
			bmhBuilder, err := bmh.Pull(hubClient, bmhName, nsname)
			if err == nil && bmhBuilder.Exists() {
				state := string(bmhBuilder.Definition.Status.Provisioning.State)

				if state == tsparams.BMHProvisionedState || state == tsparams.BMHDetachedState {
					bmhProvisioned = true

					klog.V(4).Infof("BMH %s/%s is %s", nsname, bmhName, state)
				} else {
					klog.V(4).Infof("waiting for BMH %s (state %s)", bmhName, state)
				}
			}
		}

		node, err := readWorkerNode(spokeClient, nodeName)
		if err != nil {
			return err
		}

		if bmhProvisioned {
			if err := bootstrap.ApproveIfBlocked(spokeClient, node); err != nil && !apierrors.IsConflict(err) {
				return fmt.Errorf("check worker bootstrap CSR: %w", err)
			}
		}

		if node != nil && finishing.HasKubeletStatus(node) {
			if !nodeReady(node) && !ovnRepaired {
				ovnRepaired, err = ovnRepair.RepairOVNChassisConflict(spokeClient, nodeName)
				if err != nil {
					klog.V(4).Infof("OVN repair on %s will be retried: %v", nodeName, err)
				}
			}

			// MCD bootstrap: set the config annotations so the daemon leaves bootstrap mode.
			if err := finishing.FixMCDBootstrapAnnotations(spokeClient, node); err != nil {
				klog.V(4).Infof("MCD annotation fix not applicable yet: %v", err)
			}
		}

		agentDone := false

		if agentDone, err = agentInstalledForBMH(hubClient, bmhName, nsname); err != nil {
			klog.V(4).Infof("could not check the worker agent yet: %v", err)
		}

		if bmhProvisioned && agentDone {
			// Re-read the Node: the Ready observation above predates the Agent check,
			// and the old-OS registration can lose the object at any moment.
			node, err = readWorkerNode(spokeClient, nodeName)
			if err != nil {
				return err
			}

			if nodeReady(node) {
				klog.V(4).Infof("worker %s fully joined (BMH provisioned, agent installed, node Ready)",
					nodeName)

				return nil
			}
		}

		time.Sleep(30 * time.Second)
	}

	return fmt.Errorf("worker %s did not fully join within %s", nodeName, timeout)
}

// agentInstalledForBMH reports whether the agent bound to the given BMH carries the
// Installed condition.
func agentInstalledForBMH(apiClient *clients.Settings, bmhName, nsname string) (bool, error) {
	agents, err := assisted.ListAgents(apiClient,
		client.InNamespace(nsname),
		client.MatchingLabels{tsparams.AgentBMHLabel: bmhName})
	if err != nil {
		return false, fmt.Errorf("failed to list agents labeled with BMH %s: %w", bmhName, err)
	}

	for _, agent := range agents {
		agentObject, err := agent.Get()
		if err != nil {
			continue
		}

		for _, condition := range agentObject.Status.Conditions {
			if string(condition.Type) == "Installed" && string(condition.Status) == "True" {
				return true, nil
			}
		}
	}

	return false, nil
}

// WaitForNumberOfReadyNodes waits until exactly the expected number of nodes report
// Ready AND the target worker matches nodeReady: present and Ready, or absent /
// NotReady. The count alone cannot show which node left the Ready set, so scale-in
// also requires the target to be non-Ready (an absent object or the lab's enforce-mode
// NotReady placeholder both satisfy this) and scale-out requires the target Ready.
func WaitForNumberOfReadyNodes(
	apiClient *clients.Settings, nodeName string, expected int, nodeReady bool, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		nodeList, err := nodes.List(apiClient)
		if err != nil {
			return fmt.Errorf("failed to list nodes: %w", err)
		}

		ready := 0
		targetReady := false

		for _, node := range nodeList {
			nodeReadyNow := false

			for _, condition := range node.Definition.Status.Conditions {
				if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
					nodeReadyNow = true

					break
				}
			}

			if nodeReadyNow {
				ready++
			}

			if node.Definition.Name == nodeName {
				targetReady = nodeReadyNow
			}
		}

		if ready == expected && targetReady == nodeReady {
			klog.V(4).Infof("%d nodes are Ready (worker %s Ready=%t)", ready, nodeName, targetReady)

			return nil
		}

		klog.V(4).Infof("waiting for %d Ready nodes with worker %s Ready=%t, currently %d Ready (worker %t, %d objects)",
			expected, nodeName, nodeReady, ready, targetReady, len(nodeList))

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("did not reach %d Ready nodes with worker %s Ready=%t within %s",
		expected, nodeName, nodeReady, timeout)
}

// WaitForCrioMetricsPod waits until the crio metrics pod of the worker node runs (the
// regression check for a fully finished join).
func WaitForCrioMetricsPod(apiClient *clients.Settings, nodeName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	ctx := context.TODO()

	podName := tsparams.CrioMetricsPodPrefix + nodeName

	for time.Now().Before(deadline) {
		pod, err := apiClient.Pods(tsparams.CrioMetricsPodNamespace).Get(ctx, podName, metav1.GetOptions{})
		if err == nil && pod.Status.Phase == corev1.PodRunning {
			klog.V(4).Infof("crio metrics pod %s is Running", podName)

			return nil
		}

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("crio metrics pod %s did not reach Running within %s", podName, timeout)
}

// AgentInstalledCount returns the count of agents in the namespace whose Installed
// condition is true (the oc table's "Done" stage).
func AgentInstalledCount(apiClient *clients.Settings, nsname string) (int, error) {
	agents, err := assisted.ListAgents(apiClient, client.InNamespace(nsname))
	if err != nil {
		return 0, fmt.Errorf("failed to list agents in %s: %w", nsname, err)
	}

	installed := 0

	for _, agent := range agents {
		agentObject, err := agent.Get()
		if err != nil {
			return 0, fmt.Errorf("failed to get agent %s: %w", agent.Definition.Name, err)
		}

		if conditionIsTrue(agentObject.Status.Conditions, "Installed") {
			installed++
		}
	}

	return installed, nil
}

// conditionIsTrue reports whether the condition list carries the type with status True.
func conditionIsTrue(conditions []conditionsv1.Condition, conditionType string) bool {
	for _, condition := range conditions {
		if string(condition.Type) == conditionType && string(condition.Status) == "True" {
			return true
		}
	}

	return false
}

// NoPendingCSRs returns an error when the cluster still has pending CSRs.
func NoPendingCSRs(apiClient *clients.Settings) error {
	ctx := context.TODO()

	csrList, err := apiClient.K8sClient.CertificatesV1().CertificateSigningRequests().
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list CSRs: %w", err)
	}

	for _, csr := range csrList.Items {
		decided := false

		for _, condition := range csr.Status.Conditions {
			if condition.Status == corev1.ConditionTrue &&
				(condition.Type == certificatesv1.CertificateApproved || condition.Type == certificatesv1.CertificateDenied) {
				decided = true

				break
			}
		}

		if !decided {
			return fmt.Errorf("CSR %s is still pending", csr.Name)
		}
	}

	return nil
}

// ClusterOperatorsHealthy returns an error when any spoke cluster operator is not
// Available or is Degraded. The known single-worker noise (monitoring, ingress) is only
// tolerated while the cluster is in steady state B; in steady state A it is a failure.
func ClusterOperatorsHealthy(apiClient *clients.Settings) error {
	ctx := context.TODO()

	coList, err := apiClient.ClusterOperators().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list cluster operators: %w", err)
	}

	for i := range coList.Items {
		clusterOperator := &coList.Items[i]

		builder, err := clusteroperator.Pull(apiClient, clusterOperator.Name)
		if err != nil {
			return fmt.Errorf("failed to pull cluster operator %s: %w", clusterOperator.Name, err)
		}

		if !builder.IsAvailable() {
			return fmt.Errorf("cluster operator %s is not Available", clusterOperator.Name)
		}

		if builder.IsDegraded() {
			return fmt.Errorf("cluster operator %s is Degraded", clusterOperator.Name)
		}
	}

	return nil
}

// WaitAgentsInstalled waits until the expected number of agents reports Installed.
func WaitAgentsInstalled(
	apiClient *clients.Settings, nsname string, expected int, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	count := -1

	for time.Now().Before(deadline) {
		var err error

		count, err = AgentInstalledCount(apiClient, nsname)
		if err == nil && count == expected {
			return nil
		}

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("%d/%d agents did not report Installed within %s", count, expected, timeout)
}

// AreClustersPresent reports whether all provided clients are initialized.
func AreClustersPresent(clients ...*clients.Settings) bool {
	for _, cluster := range clients {
		if cluster == nil {
			return false
		}
	}

	return true
}

// WaitForNumberOfNodes waits until the cluster reports the expected number of nodes.
func WaitForNumberOfNodes(
	apiClient *clients.Settings, expected int, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		nodeList, err := nodes.List(apiClient)
		if err == nil && len(nodeList) == expected {
			return nil
		}

		time.Sleep(5 * time.Second)
	}

	return fmt.Errorf("cluster did not report %d nodes within %s", expected, timeout)
}

// IsClusterStable reports whether the cluster has no unschedulable nodes.
func IsClusterStable(apiClient *clients.Settings) (bool, error) {
	nodeList, err := nodes.List(apiClient)
	if err != nil {
		return false, err
	}

	for _, node := range nodeList {
		if node.Definition.Spec.Unschedulable {
			return false, nil
		}
	}

	return true, nil
}
