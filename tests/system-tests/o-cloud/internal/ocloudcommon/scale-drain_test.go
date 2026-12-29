//go:build unit_test

package ocloudcommon

import (
	"testing"

	hardware "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudparams"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func drainWatchFixture(t *testing.T) (*scaleProbe, *watch.RaceFreeFakeWatcher, *watch.RaceFreeFakeWatcher,
	runtimeclient.Client, *corev1.Node, *corev1.Pod) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, hardware.AddToScheme(scheme))

	allocation := &hardware.AllocatedNode{ObjectMeta: metav1.ObjectMeta{
		Name: "allocation", Namespace: ocloudparams.OranO2ImsNamespace, UID: "allocated-uid",
	}}
	hub := fake.NewClientBuilder().WithScheme(scheme).WithObjects(allocation).Build()
	nodes, pods := watch.NewRaceFreeFake(), watch.NewRaceFreeFake()
	t.Cleanup(nodes.Stop)
	t.Cleanup(pods.Stop)
	probe := &scaleProbe{nodeUID: "node-uid", allocation: scaleAllocation{name: "allocation", uid: allocation.UID},
		pods: map[types.UID]bool{}, nodeWatch: nodes, podWatch: pods}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "probe", UID: "pod-uid"}}
	probe.pods[pod.UID] = true
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: probe.nodeUID}}

	return probe, nodes, pods, hub, node, pod
}

func TestScaleDrainFastEvents(t *testing.T) {
	t.Parallel()

	for _, order := range []string{"cordon first", "pod deletion first", "node already deleted"} {
		t.Run(order, func(t *testing.T) {
			probe, nodes, pods, hub, node, pod := drainWatchFixture(t)
			// Queue the complete transition before the observer runs, as happens on a fast drain.
			node.Spec.Unschedulable = true

			if order == "pod deletion first" {
				pods.Delete(pod)
				nodes.Modify(node)
			} else {
				nodes.Modify(node)

				if order == "node already deleted" {
					nodes.Delete(node)
				}

				pods.Delete(pod)
			}

			require.NoError(t, probe.wait(t.Context(), "worker", hub))
		})
	}
}

func TestScaleDrainWatchFailures(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{"node replaced", "node deleted without cordon", "watch closed", "allocation released",
		"allocation replaced"} {
		t.Run(reason, func(t *testing.T) {
			probe, nodes, pods, hub, node, pod := drainWatchFixture(t)
			node.Spec.Unschedulable = true

			switch reason {
			case "node replaced":
				node.UID = "new-node"
				nodes.Modify(node)
			case "node deleted without cordon":
				node.Spec.Unschedulable = false
				nodes.Delete(node)
			case "watch closed":
				nodes.Stop()
			case "allocation released", "allocation replaced":
				allocation := &hardware.AllocatedNode{}
				key := runtimeclient.ObjectKey{Name: "allocation", Namespace: ocloudparams.OranO2ImsNamespace}
				require.NoError(t, hub.Get(t.Context(), key, allocation))
				require.NoError(t, hub.Delete(t.Context(), allocation))

				if reason == "allocation replaced" {
					allocation.UID = "new-allocation"
					allocation.ResourceVersion = ""
					require.NoError(t, hub.Create(t.Context(), allocation))
				}

				nodes.Modify(node)
				pods.Delete(pod)
			}

			require.Error(t, probe.wait(t.Context(), "worker", hub))
		})
	}
}

func TestScaleTerminatingProbeDeletion(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "original", DeletionTimestamp: &now}}
	remaining := map[types.UID]bool{"original": true, "other": true}
	require.NoError(t, readProbeDeletion(watch.Event{Type: watch.Modified, Object: pod}, true, remaining))
	require.True(t, remaining["original"], "a terminating pod is still present")
	require.Len(t, remaining, 2)
	require.NoError(t, readProbeDeletion(watch.Event{Type: watch.Deleted, Object: pod}, true, remaining))
	require.NotContains(t, remaining, pod.UID)
	require.True(t, remaining["other"], "unrelated probes must remain tracked")
}
