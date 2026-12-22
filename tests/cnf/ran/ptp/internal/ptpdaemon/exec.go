// Package ptpdaemon provides functions for executing commands in the PTP daemon pod.
package ptpdaemon

import (
	"fmt"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranparam"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/execoutput"
	"k8s.io/klog/v2"
)

// execCommandOptions is a struct that contains the options for the execCommand function. It should not be used directly
// since the ExecCommandOption type is used to set the options.
type execCommandOptions struct {
	attempts           uint
	retryOnError       bool
	retryOnEmptyOutput bool
	retryDelay         time.Duration
	containerName      string
}

// ExecCommandOption is a function type that can be used to set the options for the execCommand function. It should not
// be implemented outside of the functions provided by this package.
type ExecCommandOption func(*execCommandOptions)

// WithRetries sets the number of attempts to execute the command. The number of attempts is the number of retries plus
// one, since the first attempt is not a retry. It defaults to 1 attempt and 0 retries.
func WithRetries(retries uint) ExecCommandOption {
	return func(o *execCommandOptions) {
		o.attempts = retries + 1
	}
}

// WithRetryOnError sets whether to retry the command if it returns an error. It defaults to false.
func WithRetryOnError(retryOnError bool) ExecCommandOption {
	return func(o *execCommandOptions) {
		o.retryOnError = retryOnError
	}
}

// WithRetryOnEmptyOutput sets whether to retry the command if it returns an empty output. It defaults to false.
func WithRetryOnEmptyOutput(retryOnEmptyOutput bool) ExecCommandOption {
	return func(o *execCommandOptions) {
		o.retryOnEmptyOutput = retryOnEmptyOutput
	}
}

// WithRetryDelay sets the delay between retries. It defaults to 1 minute.
func WithRetryDelay(retryDelay time.Duration) ExecCommandOption {
	return func(o *execCommandOptions) {
		o.retryDelay = retryDelay
	}
}

// WithContainerName sets the container name to execute the command in. It defaults to linuxptp-daemon-container.
func WithContainerName(containerName string) ExecCommandOption {
	if containerName == "" {
		return func(o *execCommandOptions) {
			o.containerName = ranparam.PtpContainerName
		}
	}

	return func(o *execCommandOptions) {
		o.containerName = containerName
	}
}

// ExecuteCommandInPtpDaemonPod executes a command in the PTP daemon pod running on the specified node, optionally with
// the provided options. Note that retries will lookup the PTP daemon pod on each retry to account for the pod being
// deleted and recreated.
func ExecuteCommandInPtpDaemonPod(
	client *clients.Settings, nodeName string, command string, options ...ExecCommandOption) (string, error) {
	execOptions := &execCommandOptions{
		attempts:           1,
		retryOnError:       false,
		retryOnEmptyOutput: false,
		retryDelay:         time.Minute,
		containerName:      ranparam.PtpContainerName,
	}

	for _, option := range options {
		option(execOptions)
	}

	// This loop handles all the retries. After the first attempt, we wait for the retry delay before retrying.
	// Failed attempts to get the PTP daemon pod will always be retried when there are remaining attempts.
	for retry := range execOptions.attempts {
		if retry > 0 {
			time.Sleep(execOptions.retryDelay)
		}

		// We always handle the error by attempting to retry here since there is no option for whether to retry
		// the daemon pod lookup or not.
		daemonPod, err := GetPtpDaemonPodOnNode(client, nodeName)
		if err != nil {
			klog.V(tsparams.LogLevel).Infof("Failed to get PTP daemon pod on node %s: %v", nodeName, err)

			continue
		}

		// If there is the option to retry on error, we only log the error before continuing to retry.
		// Otherwise, we return the error immediately since we do not retry on it.
		output, err := daemonPod.ExecCommand([]string{"sh", "-c", command}, execOptions.containerName)
		if execOptions.retryOnError && err != nil {
			klog.V(tsparams.LogLevel).Infof("Failed to execute command %q in PTP daemon pod on node %s\nerror: %v\noutput: %s",
				command, nodeName, err, output.String())

			continue
		} else if err != nil {
			klog.V(tsparams.LogLevel).Infof("Failed to execute command %q in PTP daemon pod on node %s\nerror: %v\noutput: %s",
				command, nodeName, err, output.String())

			return "", fmt.Errorf("failed to execute command %q in PTP daemon pod on node %s: %w", command, nodeName, err)
		}

		// Normalize before the empty-output check so ANSI-only / prefix-only stdout is treated as empty when
		// retrying on empty output.
		normalized := execoutput.Normalize(output.String())
		if execOptions.retryOnEmptyOutput && strings.TrimSpace(normalized) == "" {
			klog.V(tsparams.LogLevel).Infof("Failed to execute command %q in PTP daemon pod on node %s: no output returned",
				command, nodeName)

			continue
		}

		// In the success case, we do not need to retry and we can return the output.
		return normalized, nil
	}

	return "", fmt.Errorf(
		"failed to execute command %q in PTP daemon pod on node %s after %d attempts: ran out of attempts",
		command, nodeName, execOptions.attempts)
}
