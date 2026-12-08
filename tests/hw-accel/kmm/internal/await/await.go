package await

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/kmm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/resource"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/define"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/get"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/kmmparams"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"
)

var buildPod = make(map[string]string)

const readinessAttemptTimeout = 15 * time.Second

// BuildPodCompleted awaits kmm build pods to finish build.
func BuildPodCompleted(apiClient *clients.Settings, nsname string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			var err error

			if buildPod[nsname] == "" {
				pods, err := pod.List(apiClient, nsname, metav1.ListOptions{})
				if err != nil {
					klog.V(kmmparams.KmmLogLevel).Infof("build list error: %s", err)
				}

				for _, podObj := range pods {
					if strings.Contains(podObj.Object.Name, "-build") {
						buildPod[nsname] = podObj.Object.Name
						klog.V(kmmparams.KmmLogLevel).Infof("Build pod '%s' found\n", podObj.Object.Name)
					}
				}
			}

			if buildPod[nsname] != "" {
				fieldSelector := fmt.Sprintf("metadata.name=%s", buildPod[nsname])
				pods, _ := pod.List(apiClient, nsname, metav1.ListOptions{FieldSelector: fieldSelector})

				if len(pods) == 0 {
					klog.V(kmmparams.KmmLogLevel).Infof("BuildPod %s no longer in namespace", buildPod)
					buildPod[nsname] = ""

					return true, nil
				}

				for _, podObj := range pods {
					if strings.Contains(string(podObj.Object.Status.Phase), "Failed") {
						err = fmt.Errorf("BuildPod %s has failed", podObj.Object.Name)
						klog.V(kmmparams.KmmLogLevel).Info(err)

						buildPod[nsname] = ""

						return false, err
					}

					if strings.Contains(string(podObj.Object.Status.Phase), "Succeeded") {
						klog.V(kmmparams.KmmLogLevel).Infof("BuildPod %s is in phase Succeeded",
							podObj.Object.Name)

						buildPod[nsname] = ""

						return true, nil
					}
				}
			}

			return false, err
		})
}

// APIStable waits for a client to complete several consecutive discovery
// requests. This prevents the MCM tests from starting while a hub or spoke
// control plane is still recovering from an API outage.
func APIStable(apiClient *clients.Settings, timeout time.Duration) error {
	const consecutiveSuccesses = 3

	successes := 0

	var lastErr error

	err := wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			requestCtx, cancel := context.WithTimeout(ctx, readinessAttemptTimeout)
			defer cancel()

			_, err := apiClient.K8sClient.Discovery().RESTClient().Get().
				AbsPath("/version").Do(requestCtx).Raw()
			if err != nil {
				successes = 0
				lastErr = err
				klog.V(kmmparams.KmmLogLevel).Infof("API health check failed: %v", err)

				return false, nil
			}

			successes++
			klog.V(kmmparams.KmmLogLevel).Infof("API health check succeeded (%d/%d)",
				successes, consecutiveSuccesses)

			return successes >= consecutiveSuccesses, nil
		})
	if err != nil && lastErr != nil {
		return fmt.Errorf("API did not remain available for %d consecutive checks: %w",
			consecutiveSuccesses, lastErr)
	}

	return err
}

// ManagedClusterModuleReady waits until the Hub has observed the built image,
// created the spoke ManifestWork, and the spoke has received the Module CR.
// The returned error includes the last observed state so a deployment timeout
// can be classified as an image-publication, Hub reconciliation, or spoke
// deployment problem instead of only reporting context deadline exceeded.
func ManagedClusterModuleReady(hubClient, spokeClient *clients.Settings, moduleName, clusterName,
	hubNamespace, spokeNamespace string, timeout time.Duration) error {
	micName := fmt.Sprintf("%s-%s", moduleName, clusterName)

	var lastState string

	err := wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			imagesExist, imageState := moduleImagesConfigReady(ctx, hubClient, micName, hubNamespace)
			manifestWorkExists, manifestWorkState := manifestWorkReady(ctx, hubClient, moduleName, clusterName)
			moduleExists, moduleState := spokeModuleExists(ctx, spokeClient, moduleName, spokeNamespace)

			lastState = fmt.Sprintf("MIC %s/%s: %s; ManifestWork %s/%s: %s; spoke Module %s/%s: %s",
				hubNamespace, micName, imageState, clusterName, moduleName, manifestWorkState,
				spokeNamespace, moduleName, moduleState)
			klog.V(kmmparams.KmmLogLevel).Info(lastState)

			return imagesExist && manifestWorkExists && moduleExists, nil
		})
	if err != nil {
		return fmt.Errorf("managed cluster module %s was not ready: %w; last observed state: %s",
			moduleName, err, lastState)
	}

	return nil
}

func moduleImagesConfigReady(ctx context.Context, apiClient *clients.Settings, name, namespace string) (bool, string) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "kmm.sigs.x-k8s.io", Version: "v1beta1", Kind: "ModuleImagesConfig",
	})

	requestCtx, cancel := context.WithTimeout(ctx, readinessAttemptTimeout)
	defer cancel()

	err := apiClient.Get(requestCtx, runtimeClient.ObjectKey{Name: name, Namespace: namespace}, obj)

	if apierrors.IsNotFound(err) {
		return false, "not found"
	}

	if err != nil {
		return false, fmt.Sprintf("get error: %v", err)
	}

	states, found, err := unstructured.NestedSlice(obj.Object, "status", "imagesStates")
	if err != nil {
		return false, fmt.Sprintf("invalid status.imagesStates: %v", err)
	}

	if !found || len(states) == 0 {
		return false, "status.imagesStates is empty"
	}

	stateStrings := make([]string, 0, len(states))
	allExist := true

	for _, state := range states {
		stateMap, ok := state.(map[string]interface{})
		if !ok {
			allExist = false

			stateStrings = append(stateStrings, "invalid-image-state")

			continue
		}

		image, _, _ := unstructured.NestedString(stateMap, "image")
		status, _, _ := unstructured.NestedString(stateMap, "status")
		stateStrings = append(stateStrings, fmt.Sprintf("%s=%s", image, status))
		allExist = allExist && status == "Exists"
	}

	return allExist, strings.Join(stateStrings, ", ")
}

func manifestWorkReady(ctx context.Context, apiClient *clients.Settings, name, namespace string) (bool, string) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "work.open-cluster-management.io", Version: "v1", Kind: "ManifestWork",
	})

	requestCtx, cancel := context.WithTimeout(ctx, readinessAttemptTimeout)
	defer cancel()

	err := apiClient.Get(requestCtx, runtimeClient.ObjectKey{Name: name, Namespace: namespace}, obj)

	if apierrors.IsNotFound(err) {
		return false, "not found"
	}

	if err != nil {
		return false, fmt.Sprintf("get error: %v", err)
	}

	return true, "exists"
}

func spokeModuleExists(ctx context.Context, apiClient *clients.Settings, name, namespace string) (bool, string) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "kmm.sigs.x-k8s.io", Version: "v1beta1", Kind: "Module",
	})

	requestCtx, cancel := context.WithTimeout(ctx, readinessAttemptTimeout)
	defer cancel()

	err := apiClient.Get(requestCtx, runtimeClient.ObjectKey{Name: name, Namespace: namespace}, obj)

	if apierrors.IsNotFound(err) {
		return false, "not found"
	}

	if err != nil {
		return false, fmt.Sprintf("get error: %v", err)
	}

	return true, "exists"
}

// NewBuildPodCompleted awaits a NEW build pod (not in excludePods) to finish.
// Use this when calling BuildPodCompleted a second time for the same namespace,
// e.g. after setting imageRebuildTriggerGeneration. The old Succeeded build pod
// may still exist briefly, so we must ignore it and wait for a fresh one.
//
//nolint:gocognit
func NewBuildPodCompleted(apiClient *clients.Settings, nsname string,
	excludePods []string, timeout time.Duration) error {
	excludeSet := make(map[string]bool, len(excludePods))
	for _, name := range excludePods {
		excludeSet[name] = true
	}

	var trackedPod string

	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			if trackedPod == "" {
				pods, err := pod.List(apiClient, nsname, metav1.ListOptions{})
				if err != nil {
					klog.V(kmmparams.KmmLogLevel).Infof("pod list error: %s", err)

					return false, nil
				}

				for _, podObj := range pods {
					if strings.Contains(podObj.Object.Name, "-build") && !excludeSet[podObj.Object.Name] {
						trackedPod = podObj.Object.Name
						klog.V(kmmparams.KmmLogLevel).Infof("New build pod '%s' found (excluding %v)",
							trackedPod, excludePods)
					}
				}
			}

			if trackedPod != "" {
				fieldSelector := fmt.Sprintf("metadata.name=%s", trackedPod)

				pods, err := pod.List(apiClient, nsname, metav1.ListOptions{FieldSelector: fieldSelector})
				if err != nil {
					klog.V(kmmparams.KmmLogLevel).Infof("tracked build pod lookup error for %s: %s", trackedPod, err)

					return false, nil
				}

				if len(pods) == 0 {
					klog.V(kmmparams.KmmLogLevel).Infof("New build pod %s no longer in namespace", trackedPod)
					trackedPod = ""

					return true, nil
				}

				for _, podObj := range pods {
					if strings.Contains(string(podObj.Object.Status.Phase), "Failed") {
						err := fmt.Errorf("new build pod %s has failed", podObj.Object.Name)
						klog.V(kmmparams.KmmLogLevel).Info(err)

						return false, err
					}

					if strings.Contains(string(podObj.Object.Status.Phase), "Succeeded") {
						klog.V(kmmparams.KmmLogLevel).Infof("New build pod %s is in phase Succeeded",
							podObj.Object.Name)

						return true, nil
					}
				}
			}

			return false, nil
		})
}

// ModuleDeployment awaits module to de deployed.
func ModuleDeployment(apiClient *clients.Settings, moduleName, nsname string,
	timeout time.Duration, selector map[string]string) error {
	label := fmt.Sprintf(kmmparams.ModuleNodeLabelTemplate, nsname, moduleName)

	return deploymentPerLabel(apiClient, moduleName, label, timeout, selector)
}

// ModuleVersionDeployment awaits module with version to be deployed.
func ModuleVersionDeployment(apiClient *clients.Settings, moduleName, nsName string,
	timeout time.Duration, selector map[string]string, labelValue string) error {
	label := fmt.Sprintf(kmmparams.ModuleVersionNodeLabelTemplate, nsName, moduleName)

	return deploymentPerLabel(apiClient, moduleName, label, timeout, selector, labelValue)
}

// DeviceDriverDeployment awaits device driver pods to de deployed.
func DeviceDriverDeployment(apiClient *clients.Settings, moduleName, nsname string,
	timeout time.Duration, selector map[string]string) error {
	label := fmt.Sprintf(kmmparams.DevicePluginNodeLabelTemplate, nsname, moduleName)

	return deploymentPerLabel(apiClient, moduleName, label, timeout, selector)
}

// ModuleUndeployed awaits module pods to be undeployed.
func ModuleUndeployed(apiClient *clients.Settings, nsName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			pods, err := pod.List(apiClient, nsName, metav1.ListOptions{})
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("pod list error: %s\n", err)

				return false, err
			}

			klog.V(kmmparams.KmmLogLevel).Infof("current number of pods: %v\n", len(pods))

			return len(pods) == 0, nil
		})
}

// ModuleObjectDeleted awaits module object to be deleted.
func ModuleObjectDeleted(apiClient *clients.Settings, moduleName, nsName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "kmm.sigs.x-k8s.io",
				Version: "v1beta1",
				Kind:    "Module",
			})

			err := apiClient.Get(context.TODO(), runtimeClient.ObjectKey{
				Name:      moduleName,
				Namespace: nsName,
			}, obj)
			if apierrors.IsNotFound(err) {
				return true, nil
			}

			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("error checking module %s/%s: %v", nsName, moduleName, err)

				return false, nil
			}

			return false, nil
		})
}

// BootModuleConfigObjectDeleted awaits BootModuleConfig object to be deleted.
func BootModuleConfigObjectDeleted(apiClient *clients.Settings, bmcName, nsName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			_, err := kmm.PullBootModuleConfig(apiClient, bmcName, nsName)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("error while pulling the BootModuleConfig; most likely it is deleted")
			}

			return err != nil, nil
		})
}

// PreflightStageDone awaits preflightvalidationocp to be in stage Done.
func PreflightStageDone(apiClient *clients.Settings, preflight, module, nsname string,
	timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			pre, err := kmm.PullPreflightValidationOCP(apiClient, preflight,
				nsname)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("error pulling preflightvalidationocp")
			}

			preflightValidationOCP, err := pre.Get()
			if err != nil {
				return false, err
			}

			// Search for the module in the new Modules array structure
			for _, moduleStatus := range preflightValidationOCP.Status.Modules {
				if moduleStatus.Name == module && moduleStatus.Namespace == nsname {
					status := moduleStatus.VerificationStage
					klog.V(kmmparams.KmmLogLevel).Infof("Stage: %s", status)

					return status == kmmparams.McoStateDone, nil
				}
			}

			klog.V(kmmparams.KmmLogLevel).Infof("module %s not found in preflight validation status", module)

			return false, nil
		})
}

func deploymentPerLabel(apiClient *clients.Settings, moduleName, label string,
	timeout time.Duration, selector map[string]string, expectedLabelValue ...string) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			var err error

			nodeBuilder, err := nodes.List(apiClient, metav1.ListOptions{LabelSelector: labels.Set(selector).String()})
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("could not discover %v nodes", selector)
			}

			nodesForSelector, err := get.NumberOfNodesForSelector(apiClient, selector)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("nodes list error: %s", err)

				return false, err
			}

			foundLabels := 0

			for _, node := range nodeBuilder {
				klog.V(kmmparams.KmmLogLevel).Infof("Existing labels: %v", node.Object.Labels)

				value, ok := node.Object.Labels[label]
				if ok {
					klog.V(kmmparams.KmmLogLevel).Infof("Found label %v that contains %v on node %v",
						label, moduleName, node.Object.Name)

					if len(expectedLabelValue) > 0 {
						klog.V(kmmparams.KmmLogLevel).Infof("Checking label value is: %s", expectedLabelValue[0])
						klog.V(kmmparams.KmmLogLevel).Infof("Current node label value is: %s", value)

						if expectedLabelValue[0] == value {
							klog.V(kmmparams.KmmLogLevel).Infof("Label value: %s matches the expected value: %s",
								node.Object.Labels[label],
								expectedLabelValue[0],
							)
						} else {
							return false, fmt.Errorf("label value '%s' does not match the expected value: '%s'",
								node.Object.Labels[label], expectedLabelValue[0])
						}
					}

					foundLabels++
					klog.V(kmmparams.KmmLogLevel).Infof("Number of nodes: %v, Number of nodes with '%v' label: %v\n",
						nodesForSelector, label, foundLabels)

					if foundLabels == len(nodeBuilder) {
						return true, nil
					}
				}
			}

			return false, err
		})
}

// DRADeployment awaits DRA DaemonSet to be deployed by checking DRA readiness node labels.
func DRADeployment(apiClient *clients.Settings, moduleName, nsname string,
	timeout time.Duration, selector map[string]string) error {
	label := fmt.Sprintf(kmmparams.DRANodeLabelTemplate, nsname, moduleName)

	return deploymentPerLabel(apiClient, moduleName, label, timeout, selector)
}

// DRADaemonSetGone awaits DRA-labeled pods to be removed from the namespace.
func DRADaemonSetGone(apiClient *clients.Settings, nsName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			pods, err := pod.List(apiClient, nsName, metav1.ListOptions{
				LabelSelector: "kmm.node.kubernetes.io/role=dra",
			})
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("error listing DRA pods: %s", err)

				return false, nil
			}

			klog.V(kmmparams.KmmLogLevel).Infof("DRA pods remaining: %d", len(pods))

			return len(pods) == 0, nil
		})
}

// DeviceClassDeleted awaits a DeviceClass to be deleted.
func DeviceClassDeleted(apiClient *clients.Settings, name string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			_, err := apiClient.K8sClient.ResourceV1().DeviceClasses().Get(
				context.TODO(), name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}

			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("error checking DeviceClass %s: %v", name, err)
			}

			return false, nil
		})
}

// CleanupModules deletes a list of Module CRs and their associated ClusterRoleBindings.
// It also removes the kmm.node.k8s.io/contains-modules label from the namespace to
// prevent the namespace-deletion webhook from blocking namespace cleanup.
// NotFound errors are ignored; all other errors are accumulated and returned.
func CleanupModules(apiClient *clients.Settings, moduleNames []string, nsName string) error {
	var errs []error

	for _, modName := range moduleNames {
		mod := define.UnstructuredModule(modName, nsName, nil)

		err := apiClient.Delete(context.TODO(), mod)

		switch {
		case err == nil:
			if waitErr := ModuleObjectDeleted(apiClient, modName, nsName, time.Minute); waitErr != nil {
				errs = append(errs, fmt.Errorf("waiting for module %s deletion: %w", modName, waitErr))
			}
		case apierrors.IsNotFound(err):
			klog.V(kmmparams.KmmLogLevel).Infof("module %s already deleted", modName)
		default:
			errs = append(errs, fmt.Errorf("deleting module %s: %w", modName, err))
		}

		crbName := fmt.Sprintf("%s-module-manager-rolebinding", modName)

		crbErr := apiClient.K8sClient.RbacV1().ClusterRoleBindings().Delete(
			context.TODO(), crbName, metav1.DeleteOptions{})
		if crbErr != nil && !apierrors.IsNotFound(crbErr) {
			errs = append(errs, fmt.Errorf("deleting CRB %s: %w", crbName, crbErr))
		}
	}

	for attempt := 0; attempt < 3; attempt++ {
		nsObj, nsErr := apiClient.K8sClient.CoreV1().Namespaces().Get(
			context.TODO(), nsName, metav1.GetOptions{})
		if nsErr != nil {
			if !apierrors.IsNotFound(nsErr) {
				errs = append(errs, fmt.Errorf("getting namespace %s: %w", nsName, nsErr))
			}

			break
		}

		if _, hasLabel := nsObj.Labels["kmm.node.k8s.io/contains-modules"]; !hasLabel {
			break
		}

		delete(nsObj.Labels, "kmm.node.k8s.io/contains-modules")

		_, updateErr := apiClient.K8sClient.CoreV1().Namespaces().Update(
			context.TODO(), nsObj, metav1.UpdateOptions{})
		if updateErr == nil {
			break
		}

		if !apierrors.IsConflict(updateErr) {
			errs = append(errs, fmt.Errorf("removing contains-modules label from namespace %s: %w",
				nsName, updateErr))

			break
		}

		klog.V(kmmparams.KmmLogLevel).Infof("conflict removing label from namespace %s, retrying (%d/3)",
			nsName, attempt+1)

		if attempt == 2 {
			errs = append(errs, fmt.Errorf("removing contains-modules label from namespace %s: %w",
				nsName, updateErr))
		}
	}

	return errors.Join(errs...)
}

// MachineConfigCreated awaits MachineConfig to be created.
func MachineConfigCreated(apiClient *clients.Settings, mcName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			mcBuilder, err := mco.PullMachineConfig(apiClient, mcName)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("MachineConfig %s not found yet: %v", mcName, err)

				return false, nil
			}

			if mcBuilder != nil && mcBuilder.Exists() {
				klog.V(kmmparams.KmmLogLevel).Infof("MachineConfig %s created", mcName)

				return true, nil
			}

			return false, nil
		})
}

// NodeDesiredConfigChange waits for MCO to render and apply a new config to disk.
func NodeDesiredConfigChange(apiClient *clients.Settings, nodeName string, timeout time.Duration) error {
	node, err := nodes.Pull(apiClient, nodeName)
	if err != nil {
		return fmt.Errorf("failed to pull node %s: %w", nodeName, err)
	}

	initialCurrentConfig := node.Object.Annotations["machineconfiguration.openshift.io/currentConfig"]
	initialDesiredConfig := node.Object.Annotations["machineconfiguration.openshift.io/desiredConfig"]
	initialState := node.Object.Annotations["machineconfiguration.openshift.io/state"]

	klog.V(kmmparams.KmmLogLevel).Infof(
		"Node %s initial state - currentConfig: %s, desiredConfig: %s, state: %s",
		nodeName, initialCurrentConfig, initialDesiredConfig, initialState)

	if initialCurrentConfig != initialDesiredConfig || initialState != kmmparams.McoStateDone {
		klog.V(kmmparams.KmmLogLevel).Infof(
			"Node %s already processing config change", nodeName)
	}

	return wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			updatedNode, err := nodes.Pull(apiClient, nodeName)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("Error pulling node %s: %v", nodeName, err)

				return false, nil
			}

			currentCfg := updatedNode.Object.Annotations["machineconfiguration.openshift.io/currentConfig"]
			desiredCfg := updatedNode.Object.Annotations["machineconfiguration.openshift.io/desiredConfig"]
			nodeState := updatedNode.Object.Annotations["machineconfiguration.openshift.io/state"]

			klog.V(kmmparams.KmmLogLevel).Infof(
				"Node %s - currentConfig: %s, desiredConfig: %s, state: %s",
				nodeName, currentCfg, desiredCfg, nodeState)

			if currentCfg != initialCurrentConfig && currentCfg == desiredCfg && nodeState == kmmparams.McoStateDone {
				klog.V(kmmparams.KmmLogLevel).Infof(
					"Node %s config updated and ready for manual reboot", nodeName)

				return true, nil
			}

			switch {
			case currentCfg == initialCurrentConfig:
				klog.V(kmmparams.KmmLogLevel).Infof(
					"Waiting for MCO to write new config to disk (currentConfig unchanged)")
			case currentCfg != desiredCfg:
				klog.V(kmmparams.KmmLogLevel).Infof(
					"MCO still processing (currentConfig != desiredConfig)")
			case nodeState != kmmparams.McoStateDone:
				klog.V(kmmparams.KmmLogLevel).Infof(
					"MCO state is %s (waiting for Done)", nodeState)
			}

			return false, nil
		})
}

// NodeConfigApplied waits for the node to have applied the new config after reboot.
func NodeConfigApplied(apiClient *clients.Settings, nodeName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			updatedNode, err := nodes.Pull(apiClient, nodeName)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("Error pulling node %s: %v", nodeName, err)

				return false, nil
			}

			currentCfg := updatedNode.Object.Annotations["machineconfiguration.openshift.io/currentConfig"]
			desiredCfg := updatedNode.Object.Annotations["machineconfiguration.openshift.io/desiredConfig"]
			nodeState := updatedNode.Object.Annotations["machineconfiguration.openshift.io/state"]

			klog.V(kmmparams.KmmLogLevel).Infof(
				"Node %s - currentConfig: %s, desiredConfig: %s, state: %s",
				nodeName, currentCfg, desiredCfg, nodeState)

			if currentCfg == desiredCfg && nodeState == kmmparams.McoStateDone {
				klog.V(kmmparams.KmmLogLevel).Infof(
					"Node %s has applied new config successfully", nodeName)

				return true, nil
			}

			return false, nil
		})
}

// ReadyHelperPod waits for a ready helper pod on the specified node.
func ReadyHelperPod(apiClient *clients.Settings, namespace, nodeName string,
	timeout time.Duration) (*pod.Builder, error) {
	var foundPod *pod.Builder

	err := wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			helperPods, err := pod.List(apiClient, namespace, metav1.ListOptions{
				LabelSelector: kmmparams.KmmTestHelperLabelName,
			})
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof(
					"Error listing helper pods on node %s: %v", nodeName, err)

				return false, nil
			}

			for _, helperPodCandidate := range helperPods {
				if helperPodCandidate.Object.Spec.NodeName != nodeName {
					continue
				}

				if helperPodCandidate.Object.Status.Phase != corev1.PodRunning {
					klog.V(kmmparams.KmmLogLevel).Infof(
						"Helper pod %s on node %s is in phase %s, waiting...",
						helperPodCandidate.Object.Name, nodeName, helperPodCandidate.Object.Status.Phase)

					continue
				}

				for _, cs := range helperPodCandidate.Object.Status.ContainerStatuses {
					if cs.Name == "test" && cs.Ready {
						klog.V(kmmparams.KmmLogLevel).Infof(
							"Helper pod %s container ready on node %s",
							helperPodCandidate.Object.Name, nodeName)

						foundPod = helperPodCandidate

						return true, nil
					}
				}

				klog.V(kmmparams.KmmLogLevel).Infof(
					"Helper pod %s on node %s container not ready yet",
					helperPodCandidate.Object.Name, nodeName)
			}

			return false, nil
		})
	if err != nil {
		return nil, fmt.Errorf("timeout waiting for ready helper pod on node %s: %w", nodeName, err)
	}

	return foundPod, nil
}

// MachineConfigDeleted waits for a MachineConfig to be deleted.
func MachineConfigDeleted(apiClient *clients.Settings, mcName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			_, err := mco.PullMachineConfig(apiClient, mcName)
			if err != nil && strings.Contains(err.Error(), "does not exist") {
				klog.V(kmmparams.KmmLogLevel).Infof("MachineConfig %s successfully deleted", mcName)

				return true, nil
			}

			return false, nil
		})
}

// ResourceSlicesPublished awaits ResourceSlices published by the given DRA driver.
func ResourceSlicesPublished(apiClient *clients.Settings, driverName string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			slices, err := resource.ListResourceSlicesByDriver(apiClient, driverName)
			if err != nil {
				klog.V(kmmparams.KmmLogLevel).Infof("error listing ResourceSlices: %v", err)

				return false, nil
			}

			klog.V(kmmparams.KmmLogLevel).Infof("ResourceSlices for driver %s: %d", driverName, len(slices))

			return len(slices) > 0, nil
		})
}
