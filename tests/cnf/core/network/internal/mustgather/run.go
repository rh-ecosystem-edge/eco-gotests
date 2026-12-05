package mustgather

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2/types"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/rbac"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/serviceaccount"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
)

const (
	mustGatherServiceAccountName = "must-gather-admin"
	gatherContainerName          = "gather"
	copyContainerName            = "copy"
	mustGatherOutputPath         = "/must-gather"
	mustGatherCommand            = "/usr/bin/gather"
	mustGatherPodTimeout         = 10 * time.Minute
	copyTimeout                  = 10 * time.Minute
	copyAttempts                 = 3
)

// imageProvider resolves the image for a must-gather run.
type imageProvider func(client *clients.Settings) (string, error)

// collectImage runs one must-gather and saves it under dumpDir.
// command is the gather container command. An empty command runs /usr/bin/gather.
func collectImage(
	report types.SpecReport,
	dumpDir string,
	client *clients.Settings,
	name string,
	provider imageProvider,
	command string,
) {
	if !report.State.Is(types.SpecStateFailureStates) {
		return
	}

	if client == nil {
		klog.V(logLevel).Infof("Client is nil, skipping %s must-gather", name)

		return
	}

	if dumpDir == "" {
		klog.V(logLevel).Infof("No dump directory configured, skipping %s must-gather", name)

		return
	}

	if command == "" {
		command = mustGatherCommand
	}

	if provider == nil {
		klog.V(logLevel).Infof("No image provider configured, skipping %s must-gather", name)

		return
	}

	image, err := provider(client)
	if err != nil {
		klog.V(logLevel).Infof(
			"Failed to get %s must-gather image: %v, skipping must-gather", name, err)

		return
	}

	if image == "" {
		klog.V(logLevel).Infof("Must-gather image is empty, skipping %s must-gather", name)

		return
	}

	klog.V(logLevel).Infof("Running %s must-gather with image: %s", name, image)

	testCaseReportFolderName := strings.ReplaceAll(report.FullText(), " ", "_")
	mustGatherDir := filepath.Join(dumpDir, testCaseReportFolderName)

	if err := os.MkdirAll(mustGatherDir, 0o755); err != nil {
		klog.V(logLevel).Infof("Failed to create must-gather directory: %v", err)

		return
	}

	tarballPath := filepath.Join(mustGatherDir, fmt.Sprintf("%s-must-gather.tar", name))

	if err := runMustGather(client, image, tarballPath, name, command); err != nil {
		klog.V(logLevel).Infof("Failed to run %s must-gather: %v", name, err)

		return
	}

	klog.V(logLevel).Infof(
		"%s must-gather completed successfully, output saved to: %s", name, tarballPath)
}

// runMustGather creates the required resources, runs the must-gather pod, and downloads its output.
func runMustGather(client *clients.Settings, image, tarballPath, name, command string) error {
	runID := time.Now().UnixNano()
	namespaceName, clusterRoleBindingName := resourceNames(name, runID)

	_, err := createMustGatherNamespace(client, namespaceName)
	if err != nil {
		return fmt.Errorf("failed to create must-gather namespace: %w", err)
	}

	defer func() {
		cleanupErr := cleanupMustGatherResources(client, namespaceName, clusterRoleBindingName)
		if cleanupErr != nil {
			klog.V(logLevel).Infof("Failed to cleanup must-gather resources: %v", cleanupErr)
		}
	}()

	_, err = serviceaccount.NewBuilder(client, mustGatherServiceAccountName, namespaceName).Create()
	if err != nil {
		return fmt.Errorf("failed to create service account: %w", err)
	}

	serviceAccountSubject := rbacv1.Subject{
		Kind:      "ServiceAccount",
		Name:      mustGatherServiceAccountName,
		Namespace: namespaceName,
	}

	clusterRoleBindingBuilder := rbac.NewClusterRoleBindingBuilder(
		client, clusterRoleBindingName, "cluster-admin", serviceAccountSubject)

	_, err = clusterRoleBindingBuilder.Create()
	if err != nil {
		return fmt.Errorf("failed to create cluster role binding: %w", err)
	}

	podBuilder, err := createMustGatherPod(client, namespaceName, image, name, command)
	if err != nil {
		return fmt.Errorf("failed to create must-gather pod: %w", err)
	}

	if err := waitForGatherComplete(podBuilder); err != nil {
		savePartialMustGather(podBuilder, tarballPath)

		return fmt.Errorf("failed waiting for must-gather to complete: %w", err)
	}

	if err := downloadMustGatherOutput(podBuilder, tarballPath); err != nil {
		return fmt.Errorf("failed to download must-gather output: %w", err)
	}

	return nil
}

// resourceNames returns unique names for a must-gather namespace and cluster role binding.
func resourceNames(name string, runID int64) (string, string) {
	return fmt.Sprintf("%s-must-gather-%d", name, runID), fmt.Sprintf("%s-must-gather-admin-%d", name, runID)
}

// createMustGatherNamespace creates a privileged namespace for the must-gather pod.
func createMustGatherNamespace(client *clients.Settings, name string) (*namespace.Builder, error) {
	namespaceBuilder := namespace.NewBuilder(client, name).
		WithLabel("openshift.io/run-level", "0").
		WithLabel("pod-security.kubernetes.io/enforce", "privileged").
		WithLabel("pod-security.kubernetes.io/audit", "privileged").
		WithLabel("pod-security.kubernetes.io/warn", "privileged").
		WithLabel("security.openshift.io/scc.podSecurityLabelSync", "false")

	return namespaceBuilder.Create()
}

// createMustGatherPod creates gather and copy containers based on the pod created by oc adm must-gather.
// See https://github.com/openshift/oc/blob/main/pkg/cli/admin/mustgather/mustgather.go.
func createMustGatherPod(client *clients.Settings, namespaceName, image, name, command string) (*pod.Builder, error) {
	gatherContainer, err := pod.NewContainerBuilder(gatherContainerName, image, []string{
		"/bin/bash", "-c", command,
	}).
		WithSecurityCapabilities([]string{"ALL"}, true).
		WithVolumeMount(corev1.VolumeMount{
			Name:      "must-gather-output",
			MountPath: mustGatherOutputPath,
		}).
		GetContainerCfg()
	if err != nil {
		return nil, fmt.Errorf("failed to build gather container: %w", err)
	}

	copyContainer, err := pod.NewContainerBuilder(copyContainerName, image, []string{
		"/bin/bash", "-c", "trap : TERM INT; sleep infinity & wait",
	}).
		WithSecurityCapabilities([]string{"ALL"}, true).
		WithVolumeMount(corev1.VolumeMount{
			Name:      "must-gather-output",
			MountPath: mustGatherOutputPath,
		}).
		GetContainerCfg()
	if err != nil {
		return nil, fmt.Errorf("failed to build copy container: %w", err)
	}

	podBuilder := pod.NewBuilder(client, fmt.Sprintf("%s-must-gather", name), namespaceName, image)

	podBuilder.Definition.Spec.Containers = []corev1.Container{*gatherContainer, *copyContainer}
	podBuilder.Definition.Spec.ServiceAccountName = mustGatherServiceAccountName
	podBuilder.Definition.Spec.RestartPolicy = corev1.RestartPolicyNever
	podBuilder.Definition.Spec.PriorityClassName = "system-cluster-critical"
	podBuilder.Definition.Spec.TerminationGracePeriodSeconds = new(int64(0))
	podBuilder.Definition.Spec.NodeSelector = map[string]string{corev1.LabelOSStable: "linux"}
	podBuilder.Definition.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	podBuilder.Definition.Spec.Volumes = []corev1.Volume{
		{
			Name: "must-gather-output",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	}

	podBuilder, err = podBuilder.Create()
	if err != nil {
		return nil, fmt.Errorf("failed to create pod: %w", err)
	}

	return podBuilder, nil
}

// waitForGatherComplete waits for the gather container to terminate successfully.
func waitForGatherComplete(podBuilder *pod.Builder) error {
	klog.V(logLevel).Info("Waiting for must-gather to complete...")

	if err := podBuilder.WaitUntilRunning(mustGatherPodTimeout); err != nil {
		return fmt.Errorf("pod failed to start running: %w", err)
	}

	return wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, mustGatherPodTimeout, true,
		func(ctx context.Context) (bool, error) {
			if !podBuilder.Exists() {
				return false, fmt.Errorf("pod no longer exists")
			}

			// Some errors may cause Exists to return true but the pod object to be nil. Often, these are
			// transient issues that will resolve themselves.
			if podBuilder.Object == nil {
				klog.V(logLevel).Infof("Pod object is nil, retrying")

				return false, nil
			}

			for _, containerStatus := range podBuilder.Object.Status.ContainerStatuses {
				if containerStatus.Name != gatherContainerName || containerStatus.State.Terminated == nil {
					continue
				}

				if containerStatus.State.Terminated.ExitCode != 0 {
					return true, fmt.Errorf(
						"gather container terminated with non-zero exit code %d: %s",
						containerStatus.State.Terminated.ExitCode,
						containerStatus.State.Terminated.Message,
					)
				}

				return true, nil
			}

			return false, nil
		})
}

// downloadMustGatherOutput copies the must-gather output from the pod to the local filesystem.
// pod.Copy attaches os.Stdin. A closed stdin tears the exec websocket down, which drops or truncates a long tar.
func downloadMustGatherOutput(podBuilder *pod.Builder, tarballPath string) error {
	klog.V(logLevel).Infof("Downloading must-gather output to %s", tarballPath)

	var err error
	for attempt := 1; attempt <= copyAttempts; attempt++ {
		err = copyMustGatherTar(podBuilder, tarballPath)
		if err == nil {
			return nil
		}

		klog.V(logLevel).Infof("Download attempt %d failed: %v", attempt, err)

		_ = os.Remove(tarballPath)
	}

	return err
}

func copyMustGatherTar(podBuilder *pod.Builder, tarballPath string) error {
	file, err := os.Create(tarballPath)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), copyTimeout)
	defer cancel()

	var stderr bytes.Buffer

	err = podBuilder.ExecCommandWithContext(ctx, corev1.PodExecOptions{
		Container: copyContainerName,
		Command:   []string{"tar", "cf", "-", mustGatherOutputPath},
		Stdout:    true,
		Stderr:    true,
	}, remotecommand.StreamOptions{
		Stdout: file,
		Stderr: &stderr,
	})
	closeErr := file.Close()

	if err != nil {
		return fmt.Errorf("copy from pod: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	if closeErr != nil {
		return closeErr
	}

	if err = validateTar(tarballPath); err != nil {
		return fmt.Errorf("downloaded archive is truncated: %w", err)
	}

	return nil
}

func validateTar(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}

	defer file.Close()

	reader := tar.NewReader(file)
	for {
		_, err = reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}
	}
}

// savePartialMustGather keeps whatever the gather container wrote when it does not finish.
// The original gather error is returned by the caller.
func savePartialMustGather(podBuilder *pod.Builder, tarballPath string) {
	if !copyContainerReady(podBuilder) {
		return
	}

	if err := downloadMustGatherOutput(podBuilder, tarballPath); err != nil {
		klog.V(logLevel).Infof("Partial must-gather download failed: %v", err)
	}
}

func copyContainerReady(podBuilder *pod.Builder) bool {
	if !podBuilder.Exists() || podBuilder.Object == nil {
		return false
	}

	for _, status := range podBuilder.Object.Status.ContainerStatuses {
		if status.Name == copyContainerName && status.State.Running != nil {
			return true
		}
	}

	return false
}

// isMustGatherResourceNotFound reports whether a pull failed because the object is already gone.
func isMustGatherResourceNotFound(err error) bool {
	if err == nil {
		return false
	}

	if k8serrors.IsNotFound(err) {
		return true
	}

	// PullClusterRoleBinding returns a plain error when the binding does not exist.
	return strings.Contains(err.Error(), "does not exist")
}

// cleanupMustGatherResources deletes the must-gather namespace and cluster role binding.
func cleanupMustGatherResources(client *clients.Settings, namespaceName, clusterRoleBindingName string) error {
	klog.V(logLevel).Infof("Cleaning up must-gather resources in namespace %s", namespaceName)

	var cleanupErrs []error

	clusterRoleBindingBuilder, err := rbac.PullClusterRoleBinding(client, clusterRoleBindingName)
	switch {
	case err == nil:
		if deleteErr := clusterRoleBindingBuilder.Delete(); deleteErr != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to delete cluster role binding: %w", deleteErr))
		}
	case isMustGatherResourceNotFound(err):
	default:
		cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to look up cluster role binding: %w", err))
	}

	namespaceBuilder, err := namespace.Pull(client, namespaceName)
	switch {
	case err == nil:
		if deleteErr := namespaceBuilder.DeleteAndWait(2 * time.Minute); deleteErr != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to delete namespace: %w", deleteErr))
		}
	case isMustGatherResourceNotFound(err):
	default:
		cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to look up namespace: %w", err))
	}

	return errors.Join(cleanupErrs...)
}
