package ptpdaemon

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"k8s.io/klog/v2"
)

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
// fails, it deletes the daemon pod so the container filesystem is recreated, waits for the old pod to be gone, then
// waits for the new pod to be running.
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

	// Waiting for the deletion keeps the validation below from selecting the old, terminating pod.
	_, err = daemonPod.DeleteAndWait(5 * time.Minute)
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
