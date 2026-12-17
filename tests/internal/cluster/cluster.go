package cluster

import (
	"errors"
	"io"
	"regexp"
	"slices"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/infrastructure"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/route"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

// IsSNOCluster checks if the cluster is a Single Node OpenShift (SNO) cluster.
func IsSNOCluster(apiClient *clients.Settings) (bool, error) {
	klog.V(90).Infof("Checking if cluster is SNO (Single Node OpenShift)")

	infraConfig, err := infrastructure.Pull(apiClient)
	if err != nil {
		return false, fmt.Errorf("failed to pull infrastructure configuration: %w", err)
	}

	return infraConfig.Object.Status.ControlPlaneTopology == configv1.SingleReplicaTopologyMode, nil
}

// PullTestImageOnNodes pulls given image on range of relevant nodes based on nodeSelector.
func PullTestImageOnNodes(apiClient *clients.Settings, nodeSelector, image string, pullTimeout int) error {
	klog.V(90).Infof("Pulling image %s to nodes with the following label %v", image, nodeSelector)

	nodesList, err := nodes.List(
		apiClient,
		metav1.ListOptions{LabelSelector: labels.Set(map[string]string{nodeSelector: ""}).String()},
	)
	if err != nil {
		return err
	}

	for _, node := range nodesList {
		klog.V(90).Infof("Pulling image %s to node %s", image, node.Object.Name)
		podBuilder := pod.NewBuilder(
			apiClient, fmt.Sprintf("pullpod-%s", node.Object.Name), "default", image)

		err := podBuilder.PullImage(time.Duration(pullTimeout)*time.Second, []string{
			"/bin/sh", "-c", "echo image Pulled && exit 0"})
		if err != nil {
			return err
		}

		// PullImage deletes the pod without waiting. The next pull reuses this name and
		// would skip creation while the old pod is still terminating.
		err = podBuilder.WaitUntilDeleted(time.Duration(pullTimeout) * time.Second)
		if err != nil {
			return err
		}
	}

	return nil
}

// ExecCmd runc cmd on all nodes that match nodeSelector.
func ExecCmd(apiClient *clients.Settings, nodeSelector string, shellCmd string) error {
	klog.V(90).Infof("Executing cmd: %v on nodes based on label: %v using mcp pods", shellCmd, nodeSelector)

	nodeList, err := nodes.List(
		apiClient,
		metav1.ListOptions{LabelSelector: labels.Set(map[string]string{nodeSelector: ""}).String()},
	)
	if err != nil {
		return err
	}

	for _, node := range nodeList {
		listOptions := metav1.ListOptions{
			FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": node.Definition.Name}).String(),
			LabelSelector: labels.SelectorFromSet(labels.Set{"k8s-app": GeneralConfig.MCOConfigDaemonName}).String(),
		}

		mcPodList, err := pod.List(apiClient, GeneralConfig.MCONamespace, listOptions)
		if err != nil {
			return err
		}

		for _, mcPod := range mcPodList {
			err = mcPod.WaitUntilRunning(300 * time.Second)
			if err != nil {
				return err
			}

			cmdToExec := []string{"sh", "-c", fmt.Sprintf("nsenter --mount=/proc/1/ns/mnt -- sh -c '%s'", shellCmd)}

			klog.V(90).Infof("Exec cmd %v on pod %s", cmdToExec, mcPod.Definition.Name)

			buf, err := mcPod.ExecCommandWithTimeout(cmdToExec, 1*time.Minute)
			if err != nil {
				return fmt.Errorf("%w\n%s", err, buf.String())
			}
		}
	}

	return nil
}

// ExecCmdWithStdout runs cmd on all selected nodes and returns their stdout.
//
//nolint:funlen
func ExecCmdWithStdout(
	apiClient *clients.Settings, shellCmd string, options ...metav1.ListOptions) (map[string]string, error) {
	klog.V(90).Infof("Executing command '%s' with stdout and options ('%v')", shellCmd, options)

	if GeneralConfig.MCOConfigDaemonName == "" {
		return nil, fmt.Errorf("error: mco config daemon pod name cannot be empty")
	}

	if GeneralConfig.MCONamespace == "" {
		return nil, fmt.Errorf("error: mco namespace cannot be empty")
	}

	logMessage := fmt.Sprintf("Executing cmd: %v on nodes", shellCmd)

	passedOptions := metav1.ListOptions{}

	if len(options) > 1 {
		klog.V(90).Infof("'options' parameter must be empty or single-valued")

		return nil, fmt.Errorf("error: more than one ListOptions was passed")
	}

	if len(options) == 1 {
		passedOptions = options[0]
		logMessage += fmt.Sprintf(" with the options %v", passedOptions)
	}

	klog.V(90).Info(logMessage)

	nodeList, err := nodes.List(
		apiClient,
		passedOptions,
	)
	if err != nil {
		return nil, err
	}

	klog.V(90).Infof("Found %d nodes matching selector", len(nodeList))

	outputMap := make(map[string]string)

	for _, node := range nodeList {
		listOptions := metav1.ListOptions{
			FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": node.Definition.Name}).String(),
			LabelSelector: labels.SelectorFromSet(labels.Set{"k8s-app": GeneralConfig.MCOConfigDaemonName}).String(),
		}

		mcPodList, err := pod.List(apiClient, GeneralConfig.MCONamespace, listOptions)
		if err != nil {
			return nil, err
		}

		for _, mcPod := range mcPodList {
			err = mcPod.WaitUntilRunning(300 * time.Second)
			if err != nil {
				return nil, err
			}

			hostnameCmd := []string{"sh", "-c", "nsenter --mount=/proc/1/ns/mnt -- sh -c 'printf $(hostname)'"}

			hostnameBuf, err := mcPod.ExecCommand(hostnameCmd)
			if err != nil {
				return nil, fmt.Errorf("failed gathering node hostname: %w", err)
			}

			cmdToExec := []string{"sh", "-c", fmt.Sprintf("nsenter --mount=/proc/1/ns/mnt -- sh -c '%s'", shellCmd)}

			klog.V(90).Infof("Exec cmd %v on pod %s", cmdToExec, mcPod.Definition.Name)

			commandBuf, err := mcPod.ExecCommand(cmdToExec)
			if err != nil {
				return nil, fmt.Errorf("failed executing command '%s' on node %s\noutput: %q\nerror: %w",
					shellCmd, hostnameBuf.String(), commandBuf.String(), err)
			}

			hostname := regexp.MustCompile(`\r`).ReplaceAllString(hostnameBuf.String(), "")
			output := regexp.MustCompile(`\r`).ReplaceAllString(commandBuf.String(), "")

			outputMap[hostname] = output
		}
	}

	return outputMap, nil
}

// ExecCmdOnNodeHost runs a shell command on one node through its machine-config-daemon pod and returns stdout.
func ExecCmdOnNodeHost(apiClient *clients.Settings, nodeName, command string) (string, error) {
	klog.V(90).Infof("Executing command %q on node %s", command, nodeName)

	// ExecCmdWithStdout embeds the command in a single-quoted argument to the host shell.
	escaped := strings.ReplaceAll(command, `'`, `'\''`)

	output, err := ExecCmdWithStdout(apiClient, escaped, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", nodeName).String(),
	})
	if err != nil {
		return "", fmt.Errorf("command %q on %s: %w", command, nodeName, err)
	}

	if len(output) == 1 {
		for _, stdout := range output {
			return stdout, nil
		}
	}

	return "", fmt.Errorf("command %q on %s returned %d node results", command, nodeName, len(output))
}

// ExecCmdWithRetries executes a command on the provided client on each node matching nodeSelector,
// retrying on internal errors
// "retries" times with a "interval" duration between retries, and ignores the stdout.
func ExecCmdWithRetries(client *clients.Settings, retries uint,
	interval time.Duration, nodeSelector, command string) error {
	klog.V(90).Infof("Executing command '%s' with %d retries and interval %v. Node Selector: %v",
		command, retries, interval, nodeSelector)

	retry := 1

	return wait.PollUntilContextTimeout(
		context.TODO(), interval, time.Duration(retries-1)*interval, true, func(ctx context.Context) (bool, error) {
			err := ExecCmd(client, nodeSelector, command)
			if isErrorExecuting(err) {
				klog.V(90).Infof("Error during command execution, retry %d (%d max): %v", retry, retries, err)

				retry++

				return false, nil
			}

			if err != nil {
				return false, err
			}

			return true, nil
		})
}

// ExecCmdWithStdoutWithRetries executes a command on the provided client,
// retrying on internal errors "retries" times with a "interval"
// duration between retries, and returns the stdout for each node.
func ExecCmdWithStdoutWithRetries(
	client *clients.Settings, retries uint, interval time.Duration,
	command string, options ...metav1.ListOptions) (map[string]string, error) {
	klog.V(90).Infof("Executing command with stdout '%s' with %d retries and interval %v. Options: %v",
		command, retries, interval, options)

	var (
		outputs map[string]string
		err     error
		retry   = 1
	)

	err = wait.PollUntilContextTimeout(
		context.TODO(), interval, time.Duration(retries-1)*interval, true, func(ctx context.Context) (bool, error) {
			outputs, err = ExecCmdWithStdout(client, command, options...)
			if isErrorExecuting(err) {
				klog.V(90).Infof("Error during command execution, retry %d (%d max): %v", retry, retries, err)

				retry++

				return false, nil
			}

			if err != nil {
				return false, err
			}

			return true, nil
		})

	return outputs, err
}

// ExecCommandOnSNOWithRetries executes a command on the provided single node client,
// retrying on internal errors "retries" times
// waits with a "interval" duration between retries, and returns the stdout.
func ExecCommandOnSNOWithRetries(client *clients.Settings, retries uint,
	interval time.Duration, command string) (string, error) {
	klog.V(90).Infof("Executing command on SNO '%s' with %d retries and interval %v", command, retries, interval)

	outputs, err := ExecCmdWithStdoutWithRetries(client, retries, interval, command)
	if err != nil {
		return "", err
	}

	if len(outputs) != 1 {
		return "", fmt.Errorf("expected results from one node, found %d nodes", len(outputs))
	}

	for _, output := range outputs {
		return output, nil
	}

	return "", fmt.Errorf("found unreachable code in ExecCommandOnSNO")
}

// WaitForRecover waits up to timeout for all pods in namespaces on a provided node to recover.
func WaitForRecover(client *clients.Settings, namespaces []string, timeout time.Duration) error {
	klog.V(90).Infof("Wait for cluster to recover for namespaces: %v timeout: %v", namespaces, timeout)

	err := WaitForReachable(client, timeout)
	if err != nil {
		return err
	}

	err = pod.WaitForPodsInNamespacesHealthy(client, namespaces, timeout)
	if err != nil {
		return err
	}

	return nil
}

// WaitForRouteAPIAvailable waits up to timeout for the given Route to be readable.
func WaitForRouteAPIAvailable(
	client *clients.Settings, routeName, routeNamespace string, timeout time.Duration) error {
	klog.V(90).Infof("Wait for route.openshift.io API available with timeout: %v", timeout)

	return wait.PollUntilContextTimeout(
		context.TODO(), 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			_, err := route.Pull(client, routeName, routeNamespace)
			if err != nil {
				klog.V(90).Infof(
					"route API not ready yet (route %s/%s): %v", routeNamespace, routeName, err)

				return false, nil
			}

			return true, nil
		})
}

// SoftRebootNodes executes systemctl reboot on provided node names.
func SoftRebootNodes(apiClient *clients.Settings, nodeNames []string) error {
	if len(nodeNames) == 0 {
		return fmt.Errorf("at least one node name is required")
	}

	rebootCmd := "sudo systemctl reboot"

	klog.V(90).Infof("Rebooting nodes %v", nodeNames)

	nodeList, err := nodes.List(
		apiClient,
	)
	if err != nil {
		return err
	}

	var nodeListNames []string
	for _, node := range nodeList {
		nodeListNames = append(nodeListNames, node.Object.Name)
	}

	for _, node := range nodeNames {
		if !slices.Contains(nodeListNames, node) {
			return fmt.Errorf("node %s not found in list of nodes names %v", node, nodeListNames)
		}
	}

	for _, node := range nodeNames {
		listOptions := metav1.ListOptions{
			FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": node}).String(),
			LabelSelector: labels.SelectorFromSet(labels.Set{"k8s-app": GeneralConfig.MCOConfigDaemonName}).String(),
		}

		mcPodList, err := pod.List(apiClient, GeneralConfig.MCONamespace, listOptions)
		if err != nil {
			return err
		}

		for _, mcPod := range mcPodList {
			err = mcPod.WaitUntilRunning(300 * time.Second)
			if err != nil {
				return err
			}

			cmdToExec := []string{"sh", "-c", fmt.Sprintf("nsenter --mount=/proc/1/ns/mnt -- sh -c '%s'", rebootCmd)}

			klog.V(90).Infof("Exec cmd %v on pod %s", cmdToExec, mcPod.Definition.Name)

			buf, err := mcPod.ExecCommand(cmdToExec)
			// Allow unexpected EOF, due to reboot SSH conncetions could be distrupted before
			// the graceful exit of the command causing a 'Unexpected EOF'.
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("soft reboot failed: %w\n%s", err, buf.String())
			}
		}
	}

	return nil
}

// RebootWorker drains the worker, waits for a new boot ID and Ready, then uncordons it.
func RebootWorker(
	ctx context.Context, apiClient *clients.Settings, nodeName string, bootTimeout time.Duration,
) (err error) {
	klog.V(90).Infof("Rebooting worker %s", nodeName)

	node, err := nodes.Pull(apiClient, nodeName)
	if err != nil {
		return err
	}

	if err = node.Cordon(); err != nil {
		return fmt.Errorf("cordon %s: %w", nodeName, err)
	}

	defer func() {
		uncordonErr := node.Uncordon()
		if uncordonErr != nil {
			err = errors.Join(err, fmt.Errorf("uncordon %s: %w", nodeName, uncordonErr))
		}
	}()

	if err = node.Drain(); err != nil {
		return fmt.Errorf("drain %s: %w", nodeName, err)
	}

	const readBootID = "cat /proc/sys/kernel/random/boot_id"

	bootID, err := ExecCmdOnNodeHost(apiClient, nodeName, readBootID)
	if err != nil {
		return err
	}

	bootID = strings.TrimSpace(bootID)

	if err = SoftRebootNodes(apiClient, []string{nodeName}); err != nil {
		return fmt.Errorf("reboot %s: %w", nodeName, err)
	}

	err = pollUntilSuccess(ctx, bootTimeout, func() error {
		nextBootID, execErr := ExecCmdOnNodeHost(apiClient, nodeName, readBootID)
		if execErr != nil {
			return execErr
		}

		nextBootID = strings.TrimSpace(nextBootID)
		if nextBootID == "" || nextBootID == bootID {
			return fmt.Errorf("waiting for a new boot ID on %s", nodeName)
		}

		return nil
	})
	if err != nil {
		return err
	}

	return node.WaitUntilReady(10 * time.Minute)
}

// SoftRebootSNO executes systemctl reboot on a node.
func SoftRebootSNO(apiClient *clients.Settings, retries uint, interval time.Duration) error {
	klog.V(90).Infof("Rebooting SNO node with %d retries interval %v", retries, interval)

	cmdToExec := "sudo systemctl reboot"

	_, err := ExecCommandOnSNOWithRetries(apiClient, retries, interval, cmdToExec)

	// Allow unexpected EOF, due to reboot SSH conncetions could be distrupted before
	// the graceful exit of the command causing a 'Unexpected EOF'.
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}

	return err
}

// WaitForUnreachable waits up to timeout for the cluster to become unavailable by attempting to list nodes in the
// cluster.
func WaitForUnreachable(client *clients.Settings, timeout time.Duration) error {
	klog.V(90).Infof("Wait for cluster unreachable with timeout: %v", timeout)

	const intervalSeconds = 3

	return wait.PollUntilContextTimeout(
		context.TODO(), intervalSeconds*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			_, err := nodes.List(client, metav1.ListOptions{TimeoutSeconds: new(int64(intervalSeconds))})
			if err != nil {
				return true, nil
			}

			return false, nil
		})
}

// WaitForMcpStable waits for the stability of the MCP with the given name.
func WaitForMcpStable(apiClient *clients.Settings, waitingTime, stableDuration time.Duration, mcpName string) error {
	klog.V(90).Infof("Waiting up to %v for mcp %s stable to be ready", waitingTime, mcpName)

	mcp, err := mco.Pull(apiClient, mcpName)
	if err != nil {
		return fmt.Errorf("fail to pull mcp %s from cluster due to: %s", mcpName, err.Error())
	}

	err = mcp.WaitToBeStableFor(stableDuration, waitingTime)
	if err != nil {
		return fmt.Errorf("cluster is not stable: %s", err.Error())
	}

	return nil
}

// WaitForReachable waits up to timeout for the cluster to become available by attempting to list nodes in the cluster.
func WaitForReachable(client *clients.Settings, timeout time.Duration) error {
	klog.V(90).Infof("Wait for cluster reachable with timeout: %v", timeout)

	const intervalSeconds = 3

	return wait.PollUntilContextTimeout(
		context.TODO(), intervalSeconds*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			_, err := nodes.List(client, metav1.ListOptions{TimeoutSeconds: new(int64(intervalSeconds))})
			if err != nil {
				return false, nil
			}

			return true, nil
		})
}

// isErrorExecuting matches errors that contain the message "error executing command in container".
func isErrorExecuting(err error) bool {
	if err == nil {
		return false
	}

	return strings.Contains(err.Error(), "error executing command in container") ||
		strings.Contains(err.Error(), "container not found")
}

func pollUntilSuccess(ctx context.Context, timeout time.Duration, check func() error) error {
	var lastErr error

	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, true, func(context.Context) (bool, error) {
		lastErr = check()

		return lastErr == nil, nil
	})

	return errors.Join(err, lastErr)
}
