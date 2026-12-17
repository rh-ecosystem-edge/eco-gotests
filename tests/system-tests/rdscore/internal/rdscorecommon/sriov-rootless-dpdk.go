package rdscorecommon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/internal/link"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/deployment"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/internal/apiobjectshelper"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
)

const (
	serverDPDKDeploymentName = "rootless-dpdk-server"
	dpdkServerMac            = "60:00:00:00:00:04"
	serverPodLabel           = "rds-app=rootless-dpdk-server"
	maxMulticastNoiseRate    = 5000
	minimumExpectedDPDKRate  = 1000000
	hugePages                = "2Gi"
	memory                   = "1Gi"
	cpu                      = 4

	tapOneInterfaceName            = "ext0"
	tapTwoInterfaceName            = "ext1"
	tapThreeInterfaceName          = "ext2"
	firstInterfaceBasedOnTapTwo    = "ext1.1"
	secondInterfaceBasedOnTapTwo   = "ext1.2"
	firstInterfaceBasedOnTapThree  = "ext2.1"
	secondInterfaceBasedOnTapThree = "ext2.2"

	dpdkTestpmdTimeout = 20 * time.Second
	clientRxCmdTimeout = dpdkTestpmdTimeout + 10*time.Second
	getLinkRxTimeout   = 3 * time.Second

	// SR-IOV interface MTU matches policy configuration (9000 bytes jumbo frames).
	sriovInterfaceMTU = 9000
	// Maximum packet length includes MTU plus Ethernet headers.
	// MTU (9000) + Ethernet header (14) + CRC (4) + VLAN tag (4) = 9022.
	maxPktLen = sriovInterfaceMTU + 22
	// Mbuf size must be large enough to hold maximum packet plus headroom.
	// Using 10240 bytes (10KB) for single-segment jumbo frame support.
	mbufSize = 10240
)

var (
	deploymentNamespace          = RDSCoreConfig.RootlessDPDKNamespace
	dpdkVlanID                   = RDSCoreConfig.RootlessDPDKVlanID
	dummyVlanID                  = RDSCoreConfig.RootlessDPDKDummyVlanID
	dpdkDeploymentSAName         = RDSCoreConfig.RootlessDPDKDeploymentSA
	firstInterfaceBasedOnTapOne  = fmt.Sprintf("%s.%s", tapOneInterfaceName, dpdkVlanID)
	secondInterfaceBasedOnTapOne = fmt.Sprintf("%s.%s", tapOneInterfaceName, dummyVlanID)
	dpdkNetworkOne               = RDSCoreConfig.RootlessDPDKNetworkOne
	dpdkNetworkTwo               = RDSCoreConfig.RootlessDPDKNetworkTwo
	dpdkPolicyTwo                = RDSCoreConfig.RootlessDPDKPolicyTwo
	dpdkClientDeploymentName     = RDSCoreConfig.RootlessDPDKClientDeploymentName
	dpdkClientVlanMac            = RDSCoreConfig.RootlessDPDKClientVlanMac
	dpdkClientMacVlanMac         = RDSCoreConfig.RootlessDPDKClientMacVlanMac
	dpdkClientIPVlanMac          = RDSCoreConfig.RootlessDPDKClientIPVlanMac
	dpdkClientIPVlanIP           = RDSCoreConfig.RootlessDPDKClientIPVlanIPv4
	dpdkClientIPVlanIPDummy      = RDSCoreConfig.RootlessDPDKClientIPVlanIPv4Dummy

	rootUser         = int64(0)
	waitTimeout      = 3 * time.Minute
	psiWaitTimeout   = 10 * time.Second
	psiRetryInterval = time.Second

	serverDeploymentLabelMap = map[string]string{
		strings.Split(serverPodLabel, "=")[0]: strings.Split(serverPodLabel, "=")[1]}

	serverSC = corev1.SecurityContext{
		RunAsUser: &rootUser,
		Capabilities: &corev1.Capabilities{
			Add: []corev1.Capability{"IPC_LOCK", "SYS_RESOURCE", "NET_ADMIN", "NET_RAW"},
		},
	}
)

func createRootlessDPDKServerDeployment(
	apiClient *clients.Settings,
	serverSRIOVNetworkName,
	clientMac,
	sriovNodePolicyName,
	serverDeploymentHost,
	txIPs string) error {
	klog.V(100).Infof("Ensuring server deployment %q doesn't exist in %q namespace",
		serverDPDKDeploymentName, deploymentNamespace)

	err := cleanUpRootlessDPDKDeployment(apiClient, serverDPDKDeploymentName, deploymentNamespace, serverPodLabel)
	if err != nil {
		klog.V(100).Infof("Failed to cleanup deployment %s from the namespace %s: %v",
			serverDPDKDeploymentName, deploymentNamespace, err)

		return fmt.Errorf("failed to cleanup deployment %s from the namespace %s: %w",
			serverDPDKDeploymentName, deploymentNamespace, err)
	}

	klog.V(100).Infof("Creating server DPDK deployment %s in namespace %s",
		serverDPDKDeploymentName, deploymentNamespace)

	serverPodNetConfig := pod.StaticIPAnnotationWithMacAndNamespace(
		serverSRIOVNetworkName, deploymentNamespace, dpdkServerMac)
	if len(serverPodNetConfig) == 0 {
		klog.V(100).Infof("Failed to build rootless DPDK server pod network configuration for the "+
			"network %s from the namespace %s with the MAC address %s",
			serverSRIOVNetworkName, deploymentNamespace, dpdkServerMac)

		return fmt.Errorf("failed to build rootless DPDK server pod network configuration for the "+
			"network %s from the namespace %s with the MAC address %s",
			serverSRIOVNetworkName, deploymentNamespace, dpdkServerMac)
	}

	err = defineAndCreateDPDKDeployment(
		apiClient,
		serverDPDKDeploymentName,
		deploymentNamespace,
		serverDeploymentHost,
		dpdkDeploymentSAName,
		serverSC,
		nil,
		serverPodNetConfig,
		defineTestServerPmdCmd(clientMac, fmt.Sprintf("${PCIDEVICE_OPENSHIFT_IO_%s}",
			strings.ToUpper(sriovNodePolicyName)), txIPs),
		serverDeploymentLabelMap)
	if err != nil {
		klog.V(100).Infof("Failed to create server deployment %s in namespace %s: %v",
			serverDPDKDeploymentName, deploymentNamespace, err)

		return fmt.Errorf("failed to create server deployment %s in namespace %s: %w",
			serverDPDKDeploymentName, deploymentNamespace, err)
	}

	return nil
}

// CleanupRootlessDPDKServerDeployment cleans up the rootless DPDK server deployment
// with retry logic to handle transient infrastructure issues during cleanup.
func CleanupRootlessDPDKServerDeployment(ctx SpecContext) {
	By("Ensuring rootless DPDK server deployment was deleted")

	// When the rootless DPDK namespace is not configured (non-DPDK runs), no
	// DPDK deployment exists and there is nothing to clean up.
	if deploymentNamespace == "" {
		By("Rootless DPDK namespace is not configured, skipping the cleanup")

		return
	}

	// Use Eventually to handle transient errors during cleanup (etcd timeouts, connection issues)
	// Retries every 5 seconds for up to 5 minutes with fresh timeout starting from cleanup phase
	Eventually(func() error {
		return cleanUpRootlessDPDKDeployment(
			APIClient,
			serverDPDKDeploymentName,
			deploymentNamespace,
			serverPodLabel)
	}).WithContext(ctx).
		WithTimeout(5*time.Minute).
		WithPolling(5*time.Second).
		Should(Succeed(),
			"Failed to cleanup deployment %s from namespace %s after retries",
			serverDPDKDeploymentName, deploymentNamespace)
}

// CleanupRootlessDPDKClientPods removes stale client pods from the DPDK namespace
// to prevent interference with subsequent test runs.
// Cleans up both Failed and Succeeded pods to match getDPDKPod() filtering logic.
func CleanupRootlessDPDKClientPods(ctx SpecContext) {
	By("Ensuring rootless DPDK client pods are cleaned up")

	// Use Eventually to handle transient errors during cleanup
	Eventually(func() error {
		allPods, err := pod.List(APIClient, deploymentNamespace, metav1.ListOptions{})
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Failed to list pods in namespace %s: %v",
				deploymentNamespace, err)

			return fmt.Errorf("failed to list pods: %w", err)
		}

		var stalePods []*pod.Builder

		for _, _pod := range allPods {
			// Only clean up DPDK client pods (deployment-generated pods have format: name-hash-hash)
			if strings.HasPrefix(_pod.Definition.Name, dpdkClientDeploymentName+"-") {
				// Clean up pods that are Failed or Succeeded (not Running, not Terminating)
				if (_pod.Object.Status.Phase == corev1.PodFailed || _pod.Object.Status.Phase == corev1.PodSucceeded) &&
					_pod.Object.DeletionTimestamp == nil {
					stalePods = append(stalePods, _pod)
				}
			}
		}

		if len(stalePods) == 0 {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("No stale DPDK client pods found in namespace %s",
				deploymentNamespace)

			return nil
		}

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Found %d stale DPDK client pod(s) in namespace %s",
			len(stalePods), deploymentNamespace)

		for _, stalePod := range stalePods {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Deleting stale DPDK client pod %q in phase %s",
				stalePod.Definition.Name, stalePod.Object.Status.Phase)

			_, err := stalePod.DeleteAndWait(30 * time.Second)
			if err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Failed to delete pod %q: %v",
					stalePod.Definition.Name, err)

				return fmt.Errorf("failed to delete pod %s: %w", stalePod.Definition.Name, err)
			}

			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Successfully deleted stale pod %q",
				stalePod.Definition.Name)
		}

		return nil
	}).WithContext(ctx).
		WithTimeout(2*time.Minute).
		WithPolling(5*time.Second).
		Should(Succeed(),
			"Failed to cleanup DPDK client pods from namespace %s", deploymentNamespace)
}

func cleanUpRootlessDPDKDeployment(
	apiClient *clients.Settings,
	deploymentName,
	nsName,
	podLabel string) error {
	if deploymentName == "" {
		klog.V(100).Infof("The rootless DPDK deployment name has to be provided")

		return fmt.Errorf("the rootless DPDK deployment name has to be provided")
	}

	if nsName == "" {
		klog.V(100).Infof("The rootless DPDK deployment namespace has to be provided")

		return fmt.Errorf("the rootless DPDK deployment namespace has to be provided")
	}

	deploymentObj, err := deployment.Pull(apiClient, deploymentName, nsName)

	// If Pull failed with error other than NotFound, return error for retry
	// isNotFoundError checks k8s NotFound errors (with unwrapping) and eco-goinfra's "does not exist"
	if err != nil && !isNotFoundError(err) {
		klog.V(100).Infof("Error pulling deployment %s from namespace %s: %v",
			deploymentName, nsName, err)

		return fmt.Errorf("failed to pull deployment %s from namespace %s: %w",
			deploymentName, nsName, err)
	}

	// At this point: either deployment exists (err == nil) or NotFound (already cleaned up)
	if err == nil {
		klog.V(100).Infof("Deleting deployment %s from namespace %s", deploymentName, nsName)

		// Use shorter timeout (30s) since Eventually() provides outer retry layer
		// This allows faster retry on transient errors (etcd timeouts, connection issues)
		err = deploymentObj.DeleteAndWait(30 * time.Second)
		if err != nil {
			klog.V(100).Infof("Failed to delete deployment %s from namespace %s: %v",
				deploymentName, nsName, err)

			return fmt.Errorf("failed to delete deployment %s from namespace %s: %w",
				deploymentName, nsName, err)
		}

		klog.V(100).Infof("Successfully deleted deployment %s from namespace %s",
			deploymentName, nsName)
	} else {
		// err is NotFound - deployment doesn't exist, already cleaned up
		klog.V(100).Infof("Deployment %s not found in namespace %s, already cleaned up",
			deploymentName, nsName)
	}

	err = apiobjectshelper.EnsureAllPodsRemoved(apiClient, nsName, podLabel)
	if err != nil {
		klog.V(100).Infof("Failed to delete pods in namespace %s with the label %s: %v", nsName, podLabel, err)

		return fmt.Errorf("failed to delete pods in namespace %s with the label %s: %w", nsName, podLabel, err)
	}

	return nil
}

// isNotFoundError checks if an error indicates a resource was not found.
// This handles both Kubernetes NotFound errors and eco-goinfra's wrapped "does not exist" errors.
func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}

	// Check if it's a Kubernetes NotFound error (handles unwrapping)
	if k8serrors.IsNotFound(err) {
		return true
	}

	// Fallback: check error message for eco-goinfra's "does not exist" pattern
	errMsg := strings.ToLower(err.Error())

	return strings.Contains(errMsg, "does not exist")
}

func defineAndCreateDPDKDeployment(
	apiClient *clients.Settings,
	deploymentName,
	deploymentNamespace,
	scheduleOnHost,
	saName string,
	securityContext corev1.SecurityContext,
	podSC *corev1.PodSecurityContext,
	podNetConfig []*types.NetworkSelectionElement,
	containerCmd []string,
	deployLabels map[string]string) error {
	klog.V(100).Infof("Creating container %s definition", deploymentName)

	nodeSelector := map[string]string{"kubernetes.io/hostname": scheduleOnHost}

	dpdkContainerCfg, err := defineDPDKContainer(deploymentName, containerCmd, securityContext)
	if err != nil {
		klog.V(100).Infof("Failed to set DPDK container %s due to %v", deploymentName, err)

		return fmt.Errorf("failed to set DPDK container %s due to %w", deploymentName, err)
	}

	dpdkDeployment := deployment.NewBuilder(
		apiClient,
		deploymentName,
		deploymentNamespace,
		deployLabels,
		*dpdkContainerCfg).WithSecondaryNetwork(podNetConfig).
		WithNodeSelector(nodeSelector).WithHugePages()

	if podSC != nil {
		dpdkDeployment = dpdkDeployment.WithSecurityContext(podSC)
	}

	if saName != "" {
		dpdkDeployment = dpdkDeployment.WithServiceAccountName(saName)
	}

	_, err = dpdkDeployment.CreateAndWaitUntilReady(waitTimeout)
	if err != nil {
		klog.V(100).Infof("Failed to create DPDK deployment %s in namespace %s due to %v",
			deploymentName, deploymentNamespace, err)

		return fmt.Errorf("failed to create DPDK deployment %s in namespace %s: %w",
			deploymentName, deploymentNamespace, err)
	}

	klog.V(100).Infof("Wait for the Running pod status for the deployment %s in namespace %s",
		deploymentName, deploymentNamespace)

	_pod, err := getDPDKPod(apiClient, deploymentName, deploymentNamespace)

	if err != nil || _pod == nil {
		klog.V(100).Infof("no running pods found for the deployment %s in namespace %s: %v",
			deploymentName, deploymentNamespace, err)

		return fmt.Errorf("no running pods found for the deployment %s in namespace %s: %w",
			deploymentName, deploymentNamespace, err)
	}

	return nil
}

func defineDPDKContainer(
	cName string,
	containerCmd []string,
	securityContext corev1.SecurityContext) (*corev1.Container, error) {
	deploymentContainer := pod.NewContainerBuilder(
		cName,
		RDSCoreConfig.DpdkTestContainer,
		containerCmd)

	dpdkContainerCfg, err := deploymentContainer.WithSecurityContext(&securityContext).
		WithResourceLimit(hugePages, memory, cpu).
		WithResourceRequest(hugePages, memory, cpu).WithEnvVar("RUN_TYPE", "testcmd").
		GetContainerCfg()
	if err != nil {
		klog.V(100).Infof("Failed to define server container %s due to %v", cName, err)

		return nil, fmt.Errorf("failed to define server container %s due to %w", cName, err)
	}

	return dpdkContainerCfg, nil
}

func retrieveClientDPDKPod(apiClient *clients.Settings, podNamePattern, podNamespace string) (*pod.Builder, error) {
	klog.V(100).Infof("Retrieve client DPDK pod %s in namespace %s", podNamePattern, podNamespace)

	podObj, err := getDPDKPod(apiClient, podNamePattern, podNamespace)
	if err != nil {
		klog.V(100).Infof("Failed to retrieve client pod %q in namespace %q: %v",
			podNamePattern, podNamespace, err)

		return nil, fmt.Errorf("failed to retrieve client pod %q in namespace %q: %w",
			podNamePattern, podNamespace, err)
	}

	err = podObj.WaitUntilReady(150 * time.Second)
	if err != nil {
		klog.V(100).Infof("The rootless DPDK client pod %s in namespace %s is not in Ready condition: %v",
			podNamePattern, podNamespace, err)

		return nil, fmt.Errorf("the rootless DPDK client pod %s in namespace %s is not in Ready condition: %w",
			podNamePattern, podNamespace, err)
	}

	return podObj, nil
}

// filterDPDKPodsByStatus separates pods into running and non-running categories.
// Returns two slices: runningPods and nonRunningPods (stale/terminal pods only).
func filterDPDKPodsByStatus(podList []*pod.Builder) (runningPods, nonRunningPods []*pod.Builder) {
	for _, _pod := range podList {
		switch {
		case _pod.Object.Status.Phase == corev1.PodRunning && _pod.Object.DeletionTimestamp == nil:
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pod %q is active (running and not marked for deletion)",
				_pod.Definition.Name)

			runningPods = append(runningPods, _pod)

		case _pod.Object.DeletionTimestamp != nil:
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pod %q is marked for deletion (phase: %s), skipping",
				_pod.Definition.Name, _pod.Object.Status.Phase)

		case _pod.Object.Status.Phase == corev1.PodPending:
			// Pending pods are transient and may become Running - don't delete them
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pod %q is in Pending phase (transient), skipping",
				_pod.Definition.Name)

		case _pod.Object.Status.Phase == corev1.PodFailed ||
			_pod.Object.Status.Phase == corev1.PodSucceeded ||
			_pod.Object.Status.Phase == corev1.PodUnknown:
			// Only terminal/failed phases are considered stale
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pod %q is in %s phase (terminal), will attempt cleanup",
				_pod.Definition.Name, _pod.Object.Status.Phase)

			nonRunningPods = append(nonRunningPods, _pod)

		default:
			// Catch any unexpected phases and log them
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pod %q is in unexpected phase %s, skipping",
				_pod.Definition.Name, _pod.Object.Status.Phase)
		}
	}

	return runningPods, nonRunningPods
}

// cleanupStaleDPDKPods removes terminal/failed pods (Failed, Succeeded, Unknown) from a namespace.
// Pending pods are NOT cleaned up as they are transient and may become Running.
// Returns true if cleanup succeeded, false if cleanup should be retried.
func cleanupStaleDPDKPods(stalePods []*pod.Builder, podNamespace string) bool {
	if len(stalePods) == 0 {
		return true
	}

	for _, staleP := range stalePods {
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Deleting stale pod %q in phase %s from namespace %q",
			staleP.Definition.Name, staleP.Object.Status.Phase, podNamespace)

		// Use DeleteAndWait with shorter timeout since we have retry logic in outer loop
		_, err := staleP.DeleteAndWait(30 * time.Second)
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Failed to delete stale pod %q: %v (will retry)",
				staleP.Definition.Name, err)

			// Don't fail - return false so the outer retry will try again
			return false
		}

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Successfully deleted stale pod %q", staleP.Definition.Name)
	}

	return true
}

func getDPDKPod(apiClient *clients.Settings, podNamePattern, podNamespace string) (*pod.Builder, error) {
	var podObj *pod.Builder

	// Use exponential backoff for better resilience when retrieving pods
	backoff := wait.Backoff{
		Duration: 5 * time.Second,
		Factor:   1.5,
		Steps:    10,
		Cap:      20 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 2*time.Minute)
	defer cancel()

	err := wait.ExponentialBackoffWithContext(
		ctx,
		backoff,
		func(ctx context.Context) (bool, error) {
			podObjList, err := pod.ListByNamePattern(apiClient, podNamePattern, podNamespace)
			if err != nil {
				klog.V(100).Infof("Error getting pod object by name pattern %q in namespace %q: %v",
					podNamePattern, podNamespace, err)

				return false, nil
			}

			if len(podObjList) == 0 {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("No pods %s were found in namespace %q", podNamePattern, podNamespace)

				return false, nil
			}

			// Filter out pods that are not running or marked for deletion
			runningPods, nonRunningPods := filterDPDKPodsByStatus(podObjList)

			// Clean up non-running pods (Failed, Succeeded, etc.)
			if !cleanupStaleDPDKPods(nonRunningPods, podNamespace) {
				// Cleanup failed, retry
				return false, nil
			}

			switch {
			case len(runningPods) == 0:
				// If we just deleted some pods, wait for the new one to appear
				if len(nonRunningPods) > 0 {
					klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleaned up %d stale pod(s), waiting for new pod %s to appear",
						len(nonRunningPods), podNamePattern)
				} else {
					klog.V(rdscoreparams.RDSCoreLogLevel).Infof("No running pods %s were found in namespace %q",
						podNamePattern, podNamespace)
				}

				return false, nil

			case len(runningPods) > 1:
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Multiple running pods %s found in namespace %q (count: %d)",
					podNamePattern, podNamespace, len(runningPods))

				runningPodNames := make([]string, 0, len(runningPods))
				for _, _pod := range runningPods {
					runningPodNames = append(runningPodNames, _pod.Definition.Name)
				}

				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Running pods: %v", runningPodNames)

				// This indicates a deployment scaling issue or duplicate tests running
				// Retry to see if one terminates naturally
				return false, nil
			}

			podObj = runningPods[0]

			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Selected pod %q in namespace %q",
				podObj.Definition.Name, podObj.Definition.Namespace)

			return true, nil
		})
	if err != nil {
		klog.V(100).Infof("Failed to retrieve pod %q in namespace %q: %v",
			podNamePattern, podNamespace, err)

		return nil, fmt.Errorf("failed to retrieve pod %q in namespace %q: %w",
			podNamePattern, podNamespace, err)
	}

	return podObj, nil
}

func rxTrafficOnClientPod(clientPod *pod.Builder, clientRxCmd string) error {
	timeoutError := "command terminated with exit code 137"

	klog.V(90).Infof("Checking dpdk-pmd traffic command %s from the client pod %s",
		clientRxCmd, clientPod.Definition.Name)

	var clientOut bytes.Buffer

	var err error

	// Use exponential backoff for better resilience against transient network issues
	// Starting at 5s, increasing by factor of 1.5, capped at 60s, for up to 10 attempts
	backoff := wait.Backoff{
		Duration: 5 * time.Second,
		Factor:   1.5,
		Steps:    10,
		Cap:      60 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Minute)
	defer cancel()

	err = wait.ExponentialBackoffWithContext(
		ctx,
		backoff,
		func(ctx context.Context) (bool, error) {
			clientOut, err = clientPod.ExecCommandWithTimeout([]string{"/bin/bash", "-c", clientRxCmd}, clientRxCmdTimeout)
			if err != nil {
				klog.V(100).Infof("Error running command: %v", err)

				if err.Error() != timeoutError {
					klog.V(100).Infof("Failed to run the dpdk-pmd command %s; retrying with backoff", clientRxCmd)

					return false, nil
				}
			}

			return true, nil
		})
	if err != nil {
		if err.Error() != timeoutError {
			klog.V(100).Infof("Failed to run the dpdk-pmd command %s on the client pod %s in namespace %s; %v",
				clientRxCmd, clientPod.Definition.Name, clientPod.Definition.Namespace, err)

			return fmt.Errorf("failed to run the dpdk-pmd command %s on the client pod %s in namespace %s; %w",
				clientRxCmd, clientPod.Definition.Name, clientPod.Definition.Namespace, err)
		}

		klog.V(100).Infof("expected error message received: %v", err)
	}

	klog.V(90).Infof("Processing testpmd output from client pod \n%s", clientOut.String())

	outPutTrue := checkRxOnly(clientOut.String())

	if !outPutTrue {
		klog.V(100).Infof("Failed to parse the dpdk-pmd command execution output \n%s", clientOut.String())

		return fmt.Errorf("failed to parse the output from RxTrafficOnClientPod \n%s", clientOut.String())
	}

	return nil
}

func getCurrentLinkRx(runningPod *pod.Builder) (map[string]int, error) {
	var (
		linksRawInfo  bytes.Buffer
		linksInfoList []link.Link
		err           error
	)

	linksInfoMap := make(map[string]int)

	// Use exponential backoff for better resilience against transient network issues
	backoff := wait.Backoff{
		Duration: 5 * time.Second,
		Factor:   1.5,
		Steps:    8,
		Cap:      30 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 3*time.Minute)
	defer cancel()

	err = wait.ExponentialBackoffWithContext(
		ctx,
		backoff,
		func(ctx context.Context) (bool, error) {
			linksRawInfo, err = runningPod.ExecCommandWithTimeout(
				[]string{"/bin/bash", "-c", "ip --json -s link show"}, getLinkRxTimeout)
			if err != nil {
				klog.V(100).Infof("The links info is not available for the pod %s in namespace %s with error %v",
					runningPod.Definition.Name, runningPod.Definition.Namespace, err)

				return false, nil
			}

			tmpLinksInfoList, err := link.NewListBuilder(linksRawInfo)
			if err != nil {
				klog.V(100).Infof("Failed to build a links object list for %q due to %v",
					linksRawInfo.String(), err)

				return false, nil
			}

			linksInfoList = tmpLinksInfoList

			return true, nil
		})
	if err != nil {
		klog.V(100).Infof("Failed to get links info from pod %s in namespace %s with error %v",
			runningPod.Definition.Name, runningPod.Definition.Namespace, err)

		return nil, fmt.Errorf("failed to get links info from pod %s in namespace %s with error %w",
			runningPod.Definition.Name, runningPod.Definition.Namespace, err)
	}

	for _, linkInfo := range linksInfoList {
		klog.V(100).Infof("Found RxByte for interface %s: %d",
			linkInfo.Ifname, linkInfo.GetRxByte())

		linksInfoMap[linkInfo.Ifname] = linkInfo.GetRxByte()
	}

	return linksInfoMap, nil
}

func checkRxOnly(out string) bool {
	lines := strings.Split(out, "\n")
	for index, line := range lines {
		if strings.Contains(line, "NIC statistics for port") {
			if len(lines[index+1]) < 3 {
				klog.V(90).Info("Fail: line list contains less than 3 elements")

				return false
			}

			if len(lines) > index && getNumberOfPackets(lines[index+1], "RX") > 0 {
				return true
			}
		}
	}

	return false
}

func getNumberOfPackets(line, firstFieldSubstr string) int {
	klog.V(100).Infof("Parsing line %s", line)

	splitLine := strings.Fields(line)

	klog.V(100).Infof("Parsing field %s", splitLine)

	if !strings.Contains(splitLine[0], firstFieldSubstr) {
		klog.V(90).Infof("Failed to find expected substring %s", firstFieldSubstr)

		return 0
	}

	if len(splitLine) != 6 {
		klog.V(90).Info("the slice doesn't contain 6 elements")

		return 0
	}

	numberOfPackets, err := strconv.Atoi(splitLine[1])
	if err != nil {
		klog.V(90).Infof("failed to convert string to integer %s", err)

		return 0
	}

	return numberOfPackets
}

func defineTestServerPmdCmd(ethPeer, pciAddress, txIPs string) []string {
	// Build a bash script that detects NIC vendor and applies correct device arguments.
	// Mellanox NICs (15b3) require txq_mem_algn=0 to disable contiguous UMEM layout.
	// Intel NICs (8086) don't need this parameter.
	script := fmt.Sprintf(`# Detect if the allocated SR-IOV device belongs to Mellanox (15b3) or Intel (8086)
PCI_ADDR=%s
VENDOR_ID=$(lspci -n -s ${PCI_ADDR} | cut -d' ' -f3 | cut -d':' -f1)

if [ -z "$VENDOR_ID" ]; then
    echo "ERROR: Failed to detect vendor ID for PCI device ${PCI_ADDR}"
    exit 1
fi

DEV_ARGS=""
if [ "$VENDOR_ID" == "15b3" ]; then
    echo "Mellanox NIC detected (vendor ID: ${VENDOR_ID}). Applying txq_mem_algn workaround."
    DEV_ARGS=",txq_mem_algn=0"
elif [ "$VENDOR_ID" == "8086" ]; then
    echo "Intel NIC detected (vendor ID: ${VENDOR_ID}). No extra devargs needed."
else
    echo "ERROR: Unsupported NIC vendor ID: ${VENDOR_ID} for PCI device ${PCI_ADDR}"
    exit 1
fi

dpdk-testpmd -R -a ${PCI_ADDR}${DEV_ARGS} -- \
  --mbuf-size=%d \
  --forward-mode txonly \
  --eth-peer=0,%s \
  --max-pkt-len=%d`, pciAddress, mbufSize, ethPeer, maxPktLen)

	if txIPs != "" {
		script += fmt.Sprintf(" \\\n  --tx-ip=%s", txIPs)
	}

	script += " \\\n  --stats-period 5"

	return []string{"/bin/bash", "-c", script}
}

func defineTestPmdCmd(interfaceName string, pciAddress string) string {
	return fmt.Sprintf("timeout -s SIGKILL %d dpdk-testpmd "+
		"-R "+
		"--vdev=virtio_user0,path=/dev/vhost-net,queues=2,queue_size=1024,iface=%s "+
		"-a %s "+
		"-- "+
		"--mbuf-size=%d "+
		"--max-pkt-len=%d "+
		"--stats-period 5",
		int(dpdkTestpmdTimeout.Seconds()), interfaceName, pciAddress, mbufSize, maxPktLen)
}

func checkRxOutputRateForInterfaces(
	clientPod *pod.Builder,
	origInterfaceTrafficRateMap,
	interfaceTrafficRateMap map[string]int) error {
	for interfaceName, TrafficRate := range interfaceTrafficRateMap {
		originalRate := origInterfaceTrafficRateMap[interfaceName]

		klog.V(100).Infof("Original Rate for the interface %s: %d", interfaceName, originalRate)

		currentRate, err := getLinkRx(clientPod, interfaceName)
		if err != nil {
			klog.V(100).Infof("Failed to collect link %s info from pod %s in namespace %s with error %v",
				interfaceName, clientPod.Definition.Name, clientPod.Definition.Namespace, err)

			return fmt.Errorf("failed to get link %s info from pod %s in namespace %s with error %w",
				interfaceName, clientPod.Definition.Name, clientPod.Definition.Namespace, err)
		}

		klog.V(100).Infof("Current Rate for the interface %s: %d", interfaceName, currentRate)

		currentRate -= originalRate

		klog.V(100).Infof("Current run Rate for the interface %s: %d", interfaceName, currentRate)

		if TrafficRate == maxMulticastNoiseRate && currentRate > TrafficRate ||
			TrafficRate != maxMulticastNoiseRate && currentRate < TrafficRate {
			klog.V(100).Infof("Failed traffic rate is not in expected range; "+
				"current rate is %d, TrafficRate is %d, interfaceName is %s", currentRate, TrafficRate, interfaceName)

			return fmt.Errorf("failed traffic rate is not in expected range; "+
				"current rate is %d, TrafficRate is %d, interfaceName is %s", currentRate, TrafficRate, interfaceName)
		}
	}

	return nil
}

func getLinkRx(runningPod *pod.Builder, linkName string) (int, error) {
	var (
		linkRawInfo bytes.Buffer
		err         error
	)

	// Use exponential backoff for better resilience against transient network issues
	backoff := wait.Backoff{
		Duration: 5 * time.Second,
		Factor:   1.5,
		Steps:    6,
		Cap:      30 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 2*time.Minute)
	defer cancel()

	err = wait.ExponentialBackoffWithContext(
		ctx,
		backoff,
		func(ctx context.Context) (bool, error) {
			linkRawInfo, err = runningPod.ExecCommandWithTimeout(
				[]string{"/bin/bash", "-c", fmt.Sprintf("ip --json -s link show dev %s", linkName)}, getLinkRxTimeout)
			if err != nil {
				klog.V(100).Infof("The link %s info is not available for the pod %s in namespace %s "+
					"with error %v",
					linkName, runningPod.Definition.Name, runningPod.Definition.Namespace, err)

				return false, nil
			}

			klog.V(100).Infof("Validating output of link %s info from pod %s in namespace %s",
				linkName, runningPod.Definition.Name, runningPod.Definition.Namespace)

			_, err = link.NewBuilder(linkRawInfo)
			if err != nil {
				klog.V(100).Infof("Failed to parse %q link's info from pod %s in namespace %s with error %v",
					linkName, runningPod.Definition.Name, runningPod.Definition.Namespace, err)

				return false, nil
			}

			return true, nil
		})
	if err != nil {
		klog.V(100).Infof("Failed to get link %s info from pod %s in namespace %s with error %v",
			linkName, runningPod.Definition.Name, runningPod.Definition.Namespace, err)

		return 0, fmt.Errorf("failed to get link %s info from pod %s in namespace %s with error %w",
			linkName, runningPod.Definition.Name, runningPod.Definition.Namespace, err)
	}

	linkInfo, err := link.NewBuilder(linkRawInfo)
	if err != nil {
		klog.V(100).Infof("Failed to collect link %s info from pod %s in namespace %s with error %v",
			linkName, runningPod.Definition.Name, runningPod.Definition.Namespace, err)

		return 0, fmt.Errorf("failed to collect link %s info from pod %s in namespace %s with error %w",
			linkName, runningPod.Definition.Name, runningPod.Definition.Namespace, err)
	}

	return linkInfo.GetRxByte(), nil
}

func getPCIAddressListFromSrIovNetworkName(podNetworkStatus, networkName string) ([]string, error) {
	var podNetworkStatusType []podNetworkAnnotation

	err := json.Unmarshal([]byte(podNetworkStatus), &podNetworkStatusType)
	if err != nil {
		klog.V(100).Infof("Failed to unmarshal pod network status %s with error %v", podNetworkStatus, err)

		return nil, err
	}

	var pciAddressList []string

	for _, networkAnnotation := range podNetworkStatusType {
		if strings.Contains(networkAnnotation.Name, networkName) {
			pciAddressList = append(pciAddressList, networkAnnotation.DeviceInfo.Pci.PciAddress)
		}
	}

	klog.V(100).Infof("PCI address list: %v", pciAddressList)

	return pciAddressList, nil
}

func isPCIAddressAvailable(clientPod *pod.Builder) bool {
	networkStatusAnnotation := "k8s.v1.cni.cncf.io/network-status"

	if !clientPod.Exists() {
		klog.V(100).Infof("Pod %s doesn't exist in namespace %s",
			clientPod.Definition.Name, clientPod.Definition.Namespace)

		return false
	}

	podNetAnnotation := clientPod.Object.Annotations[networkStatusAnnotation]
	if podNetAnnotation == "" {
		klog.V(100).Infof("Pod %s from namespace %s network annotation field %s is not available",
			clientPod.Object.Name, clientPod.Object.Namespace, networkStatusAnnotation)

		return false
	}

	var err error

	pciAddressList, err := getPCIAddressListFromSrIovNetworkName(podNetAnnotation, dpdkNetworkOne)
	if err != nil {
		klog.V(100).Infof("Failed to get PCI address list from pod %s in namespace %s with error %v",
			clientPod.Definition.Name, clientPod.Definition.Namespace, err)

		return false
	}

	if len(pciAddressList) < 1 {
		klog.V(100).Infof("Pod %s from namespace %s network annotation field %s not found",
			clientPod.Definition.Name, clientPod.Definition.Namespace, networkStatusAnnotation)

		return false
	}

	return true
}

// VerifyRootlessDPDKOnTheSameNodeSingleVFMultipleVlans deploy workloads with Rootless DPDK pods
// on the same node using single VF with multiple VLANs.
func VerifyRootlessDPDKOnTheSameNodeSingleVFMultipleVlans(ctx SpecContext) {
	By("Create Rootless DPDK server deployment on the same node")

	DeferCleanup(CleanupRootlessDPDKServerDeployment)

	err := createRootlessDPDKServerDeployment(
		APIClient,
		dpdkNetworkTwo,
		dpdkClientVlanMac,
		dpdkPolicyTwo,
		RDSCoreConfig.RootlessDPDKNodeOne,
		"")
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to create rootless DPDK deployment in namespace %s: %v", deploymentNamespace, err))

	By("Retrieve client rootless DPDK pod object")

	clientPod, err := retrieveClientDPDKPod(
		APIClient,
		dpdkClientDeploymentName,
		deploymentNamespace)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to retrieve client rootless DPDK pod %s from namespace %s: %v",
			dpdkClientDeploymentName, deploymentNamespace, err))

	By("Collecting PCI Address")
	Eventually(
		isPCIAddressAvailable, psiWaitTimeout, psiRetryInterval).WithArguments(clientPod).Should(BeTrue())

	pciAddressList, err := getPCIAddressListFromSrIovNetworkName(
		clientPod.Object.Annotations["k8s.v1.cni.cncf.io/network-status"], dpdkNetworkOne)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Fail to collect PCI addresses for the pod %s in namespace %s: %v",
			clientPod.Definition.Name, clientPod.Definition.Namespace, err))

	klog.V(90).Infof("Getting original link network devices rate values")

	originalLinksRxRateMap, err := getCurrentLinkRx(clientPod)
	Expect(err).ToNot(HaveOccurred(),
		"Failed to retrieve current link interfaces rate values; %v", err)

	By("Running client dpdk-testpmd")

	err = rxTrafficOnClientPod(clientPod, defineTestPmdCmd(tapOneInterfaceName, pciAddressList[0]))
	Expect(err).ToNot(HaveOccurred(),
		"The Receive traffic test on the client pod failed; %v", err)

	By("Checking the rx output of tap ext0 device")

	err = checkRxOutputRateForInterfaces(
		clientPod,
		originalLinksRxRateMap,
		map[string]int{
			tapOneInterfaceName:          minimumExpectedDPDKRate,
			firstInterfaceBasedOnTapOne:  minimumExpectedDPDKRate,
			secondInterfaceBasedOnTapOne: maxMulticastNoiseRate},
	)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("The Receive traffic test on the client pod %s in namespace %s failed: %v",
			clientPod.Definition.Name, clientPod.Definition.Namespace, err))
}

// VerifyRootlessDPDKWorkloadsOnDifferentNodesMultipleVlans deploy workloads with Rootless DPDK pods
// on the different nodes with multiple VLANs.
func VerifyRootlessDPDKWorkloadsOnDifferentNodesMultipleVlans(ctx SpecContext) {
	By("Create Rootless DPDK server deployment on different node with multiple VLANs")

	DeferCleanup(CleanupRootlessDPDKServerDeployment)

	err := createRootlessDPDKServerDeployment(
		APIClient,
		dpdkNetworkTwo,
		dpdkClientVlanMac,
		dpdkPolicyTwo,
		RDSCoreConfig.RootlessDPDKNodeTwo,
		"")
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to create rootless DPDK deployment in namespace %s: %v", deploymentNamespace, err))

	By("Retrieve client rootless DPDK pod object")

	clientPod, err := retrieveClientDPDKPod(
		APIClient,
		dpdkClientDeploymentName,
		deploymentNamespace)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to retrieve client rootless DPDK pod %s from namespace %s: %v",
			dpdkClientDeploymentName, deploymentNamespace, err))

	By("Collecting PCI Address")
	Eventually(
		isPCIAddressAvailable, psiWaitTimeout, psiRetryInterval).WithArguments(clientPod).Should(BeTrue())

	pciAddressList, err := getPCIAddressListFromSrIovNetworkName(
		clientPod.Object.Annotations["k8s.v1.cni.cncf.io/network-status"], dpdkNetworkOne)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Fail to collect PCI addresses for the pod %s in namespace %s: %v",
			clientPod.Definition.Name, clientPod.Definition.Namespace, err))

	klog.V(90).Infof("Getting original link network devices rate values")

	originalLinksRxRateMap, err := getCurrentLinkRx(clientPod)
	Expect(err).ToNot(HaveOccurred(),
		"Failed to retrieve current link interfaces rate values; %v", err)

	By("Running client dpdk-testpmd")

	err = rxTrafficOnClientPod(clientPod, defineTestPmdCmd(tapOneInterfaceName, pciAddressList[0]))
	Expect(err).ToNot(HaveOccurred(),
		"The Receive traffic test on the client pod failed")

	By("Checking the rx output of tap ext0 device")

	err = checkRxOutputRateForInterfaces(
		clientPod,
		originalLinksRxRateMap,
		map[string]int{
			tapOneInterfaceName:          minimumExpectedDPDKRate,
			firstInterfaceBasedOnTapOne:  minimumExpectedDPDKRate,
			secondInterfaceBasedOnTapOne: maxMulticastNoiseRate},
	)
	Expect(err).ToNot(HaveOccurred(),
		"The Receive traffic test on the client pod %s in namespace %s failed: %v",
		clientPod.Definition.Name, clientPod.Definition.Namespace, err)
}

// VerifyRootlessDPDKWorkloadsOnDifferentNodesMultipleMacVlans deploy workloads with Rootless DPDK pods
// on the different nodes with multiple MAC-VLANs.
func VerifyRootlessDPDKWorkloadsOnDifferentNodesMultipleMacVlans(ctx SpecContext) {
	By("Create Rootless DPDK server deployment on different node with multiple MAC-VLANs")

	DeferCleanup(CleanupRootlessDPDKServerDeployment)

	err := createRootlessDPDKServerDeployment(
		APIClient,
		dpdkNetworkTwo,
		dpdkClientMacVlanMac,
		dpdkPolicyTwo,
		RDSCoreConfig.RootlessDPDKNodeTwo,
		"")
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to create rootless DPDK deployment in namespace %s: %v", deploymentNamespace, err))

	By("Retrieve client rootless DPDK pod object")

	clientPod, err := retrieveClientDPDKPod(
		APIClient,
		dpdkClientDeploymentName,
		deploymentNamespace)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to retrieve client rootless DPDK pod %s from namespace %s: %v",
			dpdkClientDeploymentName, deploymentNamespace, err))

	By("Collecting PCI Address")
	Eventually(
		isPCIAddressAvailable, psiWaitTimeout, psiRetryInterval).WithArguments(clientPod).Should(BeTrue())

	pciAddressList, err := getPCIAddressListFromSrIovNetworkName(
		clientPod.Object.Annotations["k8s.v1.cni.cncf.io/network-status"], dpdkNetworkOne)
	Expect(err).ToNot(HaveOccurred(), "Fail to collect PCI addresses for the pod %s in namespace %s: %w",
		clientPod.Definition.Name, clientPod.Definition.Namespace, err)

	klog.V(90).Infof("Getting original link network devices rate values")

	originalLinksRxRateMap, err := getCurrentLinkRx(clientPod)
	Expect(err).ToNot(HaveOccurred(),
		"Failed to retrieve current link interfaces rate values; %v", err)

	By("Running client dpdk-testpmd")

	err = rxTrafficOnClientPod(clientPod, defineTestPmdCmd(tapTwoInterfaceName, pciAddressList[1]))
	Expect(err).ToNot(HaveOccurred(),
		"The Receive traffic test on the client pod failed")

	By("Checking the rx output of tap ext1 device")

	err = checkRxOutputRateForInterfaces(
		clientPod,
		originalLinksRxRateMap,
		map[string]int{
			tapTwoInterfaceName:          minimumExpectedDPDKRate,
			tapOneInterfaceName:          maxMulticastNoiseRate,
			firstInterfaceBasedOnTapTwo:  minimumExpectedDPDKRate,
			secondInterfaceBasedOnTapTwo: maxMulticastNoiseRate},
	)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("The Receive traffic test on the client pod %s in namespace %s failed for the "+
			"tap interface %s: %v",
			clientPod.Definition.Name, clientPod.Definition.Namespace, tapTwoInterfaceName, err))
}

// VerifyRootlessDPDKWorkloadsOnDifferentNodesMultipleIPVlans deploy workloads with Rootless DPDK pods
// on the different nodes with multiple IP-VLANs.
func VerifyRootlessDPDKWorkloadsOnDifferentNodesMultipleIPVlans(ctx SpecContext) {
	By("Create Rootless DPDK server deployment on different node with multiple IP-VLANs")

	DeferCleanup(CleanupRootlessDPDKServerDeployment)

	err := createRootlessDPDKServerDeployment(
		APIClient,
		dpdkNetworkTwo,
		dpdkClientIPVlanMac,
		dpdkPolicyTwo,
		RDSCoreConfig.RootlessDPDKNodeTwo,
		fmt.Sprintf("%s,%s", dpdkClientIPVlanIPDummy, dpdkClientIPVlanIP))
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to create rootless DPDK deployment in namespace %s: %v", deploymentNamespace, err))

	By("Retrieve client rootless DPDK pod object")

	clientPod, err := retrieveClientDPDKPod(
		APIClient,
		dpdkClientDeploymentName,
		deploymentNamespace)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to retrieve client rootless DPDK pod %s from namespace %s: %v",
			dpdkClientDeploymentName, deploymentNamespace, err))

	By("Collecting PCI Address")
	Eventually(
		isPCIAddressAvailable, psiWaitTimeout, psiRetryInterval).WithArguments(clientPod).Should(BeTrue())

	pciAddressList, err := getPCIAddressListFromSrIovNetworkName(
		clientPod.Object.Annotations["k8s.v1.cni.cncf.io/network-status"], dpdkNetworkOne)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Fail to collect PCI addresses for the pod %s in namespace %s: %v",
		clientPod.Definition.Name, clientPod.Definition.Namespace, err))

	klog.V(90).Infof("Getting original link network devices rate values")

	originalLinksRxRateMap, err := getCurrentLinkRx(clientPod)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("Failed to retrieve current link interfaces rate values; %v", err))

	By("Running client dpdk-testpmd")

	err = rxTrafficOnClientPod(clientPod, defineTestPmdCmd(tapThreeInterfaceName, pciAddressList[2]))
	Expect(err).ToNot(HaveOccurred(),
		"The Receive traffic test on the client pod failed")

	By("Checking the rx output of tap ext1 device")

	err = checkRxOutputRateForInterfaces(
		clientPod,
		originalLinksRxRateMap,
		map[string]int{
			tapThreeInterfaceName:          minimumExpectedDPDKRate,
			tapOneInterfaceName:            maxMulticastNoiseRate,
			tapTwoInterfaceName:            maxMulticastNoiseRate,
			firstInterfaceBasedOnTapThree:  minimumExpectedDPDKRate,
			secondInterfaceBasedOnTapThree: maxMulticastNoiseRate},
	)
	Expect(err).ToNot(HaveOccurred(),
		fmt.Sprintf("The Receive traffic test on the client pod %s in namespace %s failed for the "+
			"tap interface %s: %v",
			clientPod.Definition.Name, clientPod.Definition.Namespace, tapThreeInterfaceName, err))
}
