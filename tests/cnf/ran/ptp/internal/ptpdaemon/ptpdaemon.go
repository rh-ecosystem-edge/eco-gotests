package ptpdaemon

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ptp"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranparam"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// ListPtpDaemonNodes lists the nodes that the PTP daemon is deployed on. It uses the PtpOperatorConfig
// spec.daemonNodeSelector.
func ListPtpDaemonNodes(client *clients.Settings) ([]*nodes.Builder, error) {
	ptpOperatorConfig, err := ptp.PullPtpOperatorConfig(client)
	if err != nil {
		return nil, fmt.Errorf("failed to pull PtpOperatorConfig: %w", err)
	}

	// Selector is a set of labels where matching nodes will have the PTP daemon deployed. A nil or empty selector
	// will match all nodes.
	selector := ptpOperatorConfig.Definition.Spec.DaemonNodeSelector

	nodeList, err := nodes.List(client, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(selector).String(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list nodes matching PtpOperatorConfig spec.daemonNodeSelector: %w", err)
	}

	if len(nodeList) == 0 {
		return nil, fmt.Errorf("no nodes match PtpOperatorConfig spec.daemonNodeSelector %v", selector)
	}

	return nodeList, nil
}

// GetPtpDaemonPodOnNode retrieves the PTP daemon pod running on the specified node. It returns an error if it cannot
// find exactly one PTP daemon pod on the node.
func GetPtpDaemonPodOnNode(client *clients.Settings, nodeName string) (*pod.Builder, error) {
	daemonPods, err := pod.List(client, ranparam.PtpOperatorNamespace, metav1.ListOptions{
		LabelSelector: ranparam.PtpDaemonsetLabelSelector,
		FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": nodeName}).String(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list PTP daemon pods on node %s: %w", nodeName, err)
	}

	if len(daemonPods) != 1 {
		return nil, fmt.Errorf("expected exactly one PTP daemon pod on node %s, found %d", nodeName, len(daemonPods))
	}

	return daemonPods[0], nil
}

// EnsurePtpDaemonPodExistsOnNode waits until exactly one linuxptp-daemon pod exists on the given node
// and returns it. It retries until the provided timeout elapses.
func EnsurePtpDaemonPodExistsOnNode(
	client *clients.Settings,
	nodeName string,
	timeout time.Duration) (*pod.Builder, error) {
	var daemonPod *pod.Builder

	err := wait.PollUntilContextTimeout(
		context.TODO(), 1*time.Second, timeout, true, func(
			ctx context.Context) (bool, error) {
			var err error

			daemonPod, err = GetPtpDaemonPodOnNode(client, nodeName)
			if err == nil {
				return true, nil
			}

			return false, nil
		})
	if err != nil {
		return nil, fmt.Errorf("timed out ensuring PTP daemon pod exists on node %s: %w", nodeName, err)
	}

	return daemonPod, nil
}

// ValidatePtpDaemonPodRunning ensures the linuxptp-daemon pod exists on the given node and
// validates it remains in Running state continuously for 45 seconds.
func ValidatePtpDaemonPodRunning(client *clients.Settings, nodeName string) error {
	daemonPod, err := EnsurePtpDaemonPodExistsOnNode(client, nodeName, 5*time.Minute)
	if err != nil {
		return err
	}

	// First, wait until the pod reaches Running.
	if err := daemonPod.WaitUntilRunning(5 * time.Minute); err != nil {
		return fmt.Errorf("PTP daemon pod on node %s did not reach Running: %w", nodeName, err)
	}

	// Then, validate it remains in Running state continuously for 45 seconds.
	err = wait.PollUntilContextTimeout(
		context.TODO(), 1*time.Second, 45*time.Second, true, func(ctx context.Context) (bool, error) {
			err := daemonPod.WaitUntilInStatus(corev1.PodRunning, 1*time.Second)
			if err != nil {
				return false, fmt.Errorf("PTP daemon pod on node %s was not Running continuously for 45s: %w", nodeName, err)
			}

			return false, nil
		})

	if wait.Interrupted(err) {
		return nil
	}

	return err
}

// binaryNameRegex and binaryPathRegex restrict the values interpolated into shell commands by the binary mode
// functions.
var (
	binaryNameRegex = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	binaryPathRegex = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
)

// fileModeRegex matches the octal mode printed by stat -c %a.
var fileModeRegex = regexp.MustCompile(`^[0-7]{3,4}$`)

// GetBinaryMode resolves the path of a binary in the linuxptp daemon container on a node and returns that path along
// with the binary's current octal mode, for example "755".
//
// It must be called before [DisableBinary], since command -v only reports files that are still executable, so the
// path and mode could not be recovered afterwards.
func GetBinaryMode(client *clients.Settings, nodeName string, binary string) (path, mode string, err error) {
	if !binaryNameRegex.MatchString(binary) {
		return "", "", fmt.Errorf("invalid binary name %q", binary)
	}

	path, err = execTrimmed(client, nodeName, fmt.Sprintf("command -v %s", binary))
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve path of %s on node %s: %w", binary, nodeName, err)
	}

	if !binaryPathRegex.MatchString(path) {
		return "", "", fmt.Errorf("resolved unexpected path %q for %s on node %s", path, binary, nodeName)
	}

	mode, err = execTrimmed(client, nodeName, fmt.Sprintf("stat -c %%a %s", path))
	if err != nil {
		return "", "", fmt.Errorf("failed to read mode of %s on node %s: %w", path, nodeName, err)
	}

	if !fileModeRegex.MatchString(mode) {
		return "", "", fmt.Errorf("read unexpected mode %q for %s on node %s", mode, path, nodeName)
	}

	return path, mode, nil
}

// DisableBinary makes the binary at binaryPath in the linuxptp daemon container on a node non-executable, so the
// daemon's attempts to restart that process fail and it stays down. Use [GetBinaryMode] first to get the path and the
// mode to pass to [RestoreBinaryMode].
func DisableBinary(client *clients.Settings, nodeName string, binaryPath string) error {
	if !binaryPathRegex.MatchString(binaryPath) {
		return fmt.Errorf("invalid binary path %q", binaryPath)
	}

	_, err := ExecuteCommandInPtpDaemonPod(client, nodeName, fmt.Sprintf("chmod 000 %s", binaryPath))
	if err != nil {
		return fmt.Errorf("failed to disable %s on node %s: %w", binaryPath, nodeName, err)
	}

	return nil
}

// RestoreBinaryMode sets the binary at binaryPath in the linuxptp daemon container on a node back to mode. If that
// fails, it deletes the daemon pod so the container filesystem is recreated, then waits for the new pod to be running.
// It does not wait for the process itself to start again.
func RestoreBinaryMode(client *clients.Settings, nodeName string, binaryPath string, mode string) error {
	if !binaryPathRegex.MatchString(binaryPath) {
		return fmt.Errorf("invalid binary path %q", binaryPath)
	}

	if !fileModeRegex.MatchString(mode) {
		return fmt.Errorf("invalid mode %q", mode)
	}

	_, err := ExecuteCommandInPtpDaemonPod(client, nodeName, fmt.Sprintf("chmod %s %s", mode, binaryPath),
		WithRetries(3), WithRetryOnError(true), WithRetryDelay(3*time.Second))
	if err == nil {
		return nil
	}

	klog.V(tsparams.LogLevel).Infof(
		"Failed to restore %s on node %s, deleting the daemon pod to recreate it: %v", binaryPath, nodeName, err)

	daemonPod, err := GetPtpDaemonPodOnNode(client, nodeName)
	if err != nil {
		return fmt.Errorf("failed to get PTP daemon pod on node %s to recreate it: %w", nodeName, err)
	}

	_, err = daemonPod.Delete()
	if err != nil {
		return fmt.Errorf("failed to delete PTP daemon pod on node %s: %w", nodeName, err)
	}

	return ValidatePtpDaemonPodRunning(client, nodeName)
}

// execTrimmed runs a command in the linuxptp daemon container, retrying on errors and empty output, and returns its
// trimmed output. Empty output after the retries is treated as an error.
func execTrimmed(client *clients.Settings, nodeName string, command string) (string, error) {
	output, err := ExecuteCommandInPtpDaemonPod(client, nodeName, command,
		WithRetries(3), WithRetryOnError(true), WithRetryOnEmptyOutput(true), WithRetryDelay(3*time.Second))
	if err != nil {
		return "", err
	}

	output = strings.TrimSpace(output)
	if output == "" {
		return "", fmt.Errorf("command %q returned no output", command)
	}

	return output, nil
}
