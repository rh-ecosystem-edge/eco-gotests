//go:build unit_test

package finishing

import (
	"errors"
	"testing"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestOVNRepairRequiresChassisCrashLoop(t *testing.T) {
	const conflict = "k8s.ovn.org/node-chassis-id cannot be changed once set"
	for _, testCase := range []struct {
		name, reason, log string
		repair            bool
	}{
		{"normal startup", "ContainerCreating", "", false},
		{"unrelated crash", "CrashLoopBackOff", "failed to start controller", false},
		{"stale chassis", "CrashLoopBackOff", conflict, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Annotations: map[string]string{
				chassisAnnotation: "old", "example.org/keep": "yes",
			}}}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "ovn-worker", Namespace: tsparams.OvnKubernetesNamespace,
					UID: "old-pod", Labels: map[string]string{"app": "ovnkube-node"}},
				Spec: corev1.PodSpec{NodeName: node.Name},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "ovnkube-controller",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: testCase.reason}}}}},
			}
			kube := kubefake.NewClientset(pod)
			kube.PrependReactor("get", "pods/log", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, &runtime.Unknown{Raw: []byte(testCase.log)}, nil
			})
			api := &clients.Settings{Client: fake.NewClientBuilder().WithObjects(node).Build(), CoreV1Interface: kube.CoreV1()}

			var repair OVNRepair
			if testCase.repair {
				// The first delete fails after the patch. A second pass must still restart this pod.
				firstDelete := true

				kube.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
					deletion, ok := action.(ktesting.DeleteAction)
					require.True(t, ok)
					require.Equal(t, pod.UID, *deletion.GetDeleteOptions().Preconditions.UID)

					if !firstDelete {
						return false, nil, nil
					}

					firstDelete = false

					return true, nil, errors.New("temporary delete failure")
				})

				done, err := repair.RepairOVNChassisConflict(api, node.Name)
				require.ErrorContains(t, err, "temporary delete failure")
				require.False(t, done)
			}

			patched, err := repair.RepairOVNChassisConflict(api, node.Name)
			require.NoError(t, err)
			require.Equal(t, testCase.repair, patched)

			got := &corev1.Node{}
			require.NoError(t, api.Get(t.Context(), client.ObjectKeyFromObject(node), got))
			require.Equal(t, "yes", got.Annotations["example.org/keep"])

			_, err = api.Pods(pod.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
			if testCase.repair {
				require.NotContains(t, got.Annotations, chassisAnnotation)
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.Equal(t, "old", got.Annotations[chassisAnnotation])
				require.NoError(t, err)
			}
		})
	}
}

func TestPendingOVNDeleteLeavesReplacementAlone(t *testing.T) {
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: tsparams.OvnKubernetesNamespace, Name: "ovn-worker", UID: "replacement",
	}}
	kube := kubefake.NewClientset(replacement)
	kube.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		deletion, ok := action.(ktesting.DeleteAction)
		require.True(t, ok)
		require.Equal(t, "original", string(*deletion.GetDeleteOptions().Preconditions.UID))

		return true, nil, apierrors.NewConflict(corev1.Resource("pods"), replacement.Name, errors.New("UID changed"))
	})

	repair := OVNRepair{pendingPod: &corev1.ObjectReference{Name: replacement.Name, UID: "original"}}
	done, err := repair.deletePendingPod(t.Context(), &clients.Settings{CoreV1Interface: kube.CoreV1()})
	require.NoError(t, err)
	require.True(t, done)
	require.Nil(t, repair.pendingPod)
}
