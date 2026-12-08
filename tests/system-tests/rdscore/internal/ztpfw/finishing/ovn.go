package finishing

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const chassisAnnotation = "k8s.ovn.org/node-chassis-id"

// OVNRepair tracks the original crash-looping pod across join polls after a successful Node patch.
// Use one zero-valued OVNRepair per worker join.
type OVNRepair struct {
	pendingPod *corev1.ObjectReference
}

// RepairOVNChassisConflict clears stale annotations and restarts the affected pod.
// It reports completion only after the original pod's deletion is accepted or it is gone.
func (repair *OVNRepair) RepairOVNChassisConflict(apiClient *clients.Settings, nodeName string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	node := &corev1.Node{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return false, err
	}

	if node.DeletionTimestamp != nil {
		return false, nil
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
			return false, nil
		}
	}

	if repair.pendingPod != nil {
		return repair.deletePendingPod(ctx, apiClient)
	}

	if node.Annotations[chassisAnnotation] == "" {
		return false, nil
	}

	pods := apiClient.Pods(tsparams.OvnKubernetesNamespace)

	list, err := pods.List(ctx, metav1.ListOptions{
		LabelSelector: tsparams.OvnKubeNodePodLabel, FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return false, err
	}

	for i := range list.Items {
		pod := &list.Items[i]
		if pod.Spec.NodeName != nodeName || !ovnControllerCrashLooping(pod) {
			continue
		}

		logs, err := pods.GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: "ovnkube-controller", Previous: true, LimitBytes: ptr.To[int64](64 << 10),
		}).DoRaw(ctx)
		if err != nil {
			return false, fmt.Errorf("read previous ovnkube-controller log for %s: %w", pod.Name, err)
		}

		if !hasChassisConflict(string(logs)) {
			continue
		}

		updated := node.DeepCopy()
		for _, key := range tsparams.OVNNodeAnnotationKeys {
			delete(updated.Annotations, key)
		}

		patch := client.MergeFromWithOptions(node, client.MergeFromWithOptimisticLock{})
		if err := apiClient.Patch(ctx, updated, patch); err != nil {
			return false, fmt.Errorf("clear stale OVN annotations on %s: %w", nodeName, err)
		}

		repair.pendingPod = &corev1.ObjectReference{Name: pod.Name, UID: pod.UID}

		return repair.deletePendingPod(ctx, apiClient)
	}

	return false, nil
}

func (repair *OVNRepair) deletePendingPod(ctx context.Context, apiClient *clients.Settings) (bool, error) {
	pod := repair.pendingPod
	pods := apiClient.Pods(tsparams.OvnKubernetesNamespace)

	err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &pod.UID}, GracePeriodSeconds: ptr.To[int64](0),
	})
	if apierrors.IsConflict(err) {
		// A pod with the same name might already have replaced the original.
		current, readErr := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		switch {
		case readErr != nil:
			err = readErr
		case current.UID != pod.UID:
			err = nil
		}
	}

	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("deleting original OVN pod %s: %w", pod.Name, err)
	}

	repair.pendingPod = nil

	return true, nil
}

func ovnControllerCrashLooping(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.UID == "" {
		return false
	}

	for _, status := range pod.Status.ContainerStatuses {
		waiting := status.State.Waiting

		if status.Name == "ovnkube-controller" && waiting != nil && waiting.Reason == "CrashLoopBackOff" {
			return true
		}
	}

	return false
}

func hasChassisConflict(logs string) bool {
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, chassisAnnotation) && strings.Contains(line, "cannot be changed once set") {
			return true
		}
	}

	return false
}
