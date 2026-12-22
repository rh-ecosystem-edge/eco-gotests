package ocloudcommon

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type scaleProbe struct {
	allocation scaleAllocation
	pods       map[types.UID]bool
	cordoned   bool
}

type scaleDrain map[string]*scaleProbe

func prepareScaleDrain(ctx context.Context, hosts []string, inventory scaleInventory) scaleDrain {
	if OCloudConfig.ScaleDrainNamespace == "" {
		AddReportEntry("Drain observation", "No probe namespace configured. Eviction ordering is unverified.")

		return nil
	}

	probes := scaleDrain{}

	for _, host := range hosts {
		pods, err := scalePods(ctx, host)
		Expect(err).NotTo(HaveOccurred())

		probe := &scaleProbe{allocation: inventory[host], pods: map[types.UID]bool{}}
		for _, pod := range pods {
			if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
				probe.pods[pod.UID] = true
			}
		}

		Expect(len(probe.pods)).To(BeNumerically(">", 0), "missing running probe pods on %s", host)
		probes[host] = probe
	}

	return probes
}

func scalePods(ctx context.Context, host string) ([]corev1.Pod, error) {
	pods, err := ScaleSpokeAPIClient.K8sClient.CoreV1().Pods(OCloudConfig.ScaleDrainNamespace).List(ctx,
		metav1.ListOptions{FieldSelector: "spec.nodeName=" + host})
	if err != nil {
		return nil, err
	}

	return pods.Items, nil
}

// Require an observed cordon and disappearance of the original probe UIDs before allocation deletion.
// If polling misses that interval, the test must not claim evidence of ordered drain.
func (probes scaleDrain) observe(ctx SpecContext, timeout time.Duration) {
	By("Observing cordon and drain while each target allocation still exists")
	Eventually(func(pollCtx context.Context) (bool, error) {
		for host, probe := range probes {
			node, err := ScaleSpokeAPIClient.K8sClient.CoreV1().Nodes().Get(pollCtx, host, metav1.GetOptions{})
			if err != nil {
				return false, err
			}

			pods, err := scalePods(pollCtx, host)
			if err != nil {
				return false, err
			}

			allocation, err := oran.PullAllocatedNode(HubAPIClient, probe.allocation.name, ocloudparams.OranO2ImsNamespace)
			if err != nil {
				return false, err
			}

			if allocation.Object.UID != probe.allocation.uid || allocation.Object.DeletionTimestamp != nil {
				return false, StopTrying("allocation release preceded observed drain for " + host)
			}

			if probe.drained(node.Spec.Unschedulable, pods) {
				AddReportEntry("drained", fmt.Sprintf("%s before allocation release", host))
				delete(probes, host)
			}
		}

		return len(probes) == 0, nil
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(2 * time.Second).Should(BeTrue())
}

func (probe *scaleProbe) drained(cordoned bool, pods []corev1.Pod) bool {
	for _, pod := range pods {
		if probe.pods[pod.UID] {
			probe.cordoned = probe.cordoned || cordoned

			return false
		}
	}

	return probe.cordoned && cordoned
}
