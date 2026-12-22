package ocloudcommon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	hardware "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudparams"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type scaleProbe struct {
	allocation scaleAllocation
	pods       map[types.UID]bool
	cordoned   bool
	nodeUID    types.UID
	nodeWatch  watch.Interface
	podWatch   watch.Interface
}

type scaleDrain map[string]*scaleProbe

func prepareScaleDrain(ctx context.Context, hosts []string, inventory scaleInventory) scaleDrain {
	if OCloudConfig.ScaleDrainNamespace == "" {
		AddReportEntry("Drain observation", "No probe namespace configured. Eviction ordering is unverified.")

		return nil
	}

	probes := scaleDrain{}

	DeferCleanup(func() {
		for _, probe := range probes {
			probe.stop()
		}
	})

	for _, host := range hosts {
		probe, err := newScaleProbe(ctx, host, inventory[host])
		Expect(err).NotTo(HaveOccurred(), "cannot start drain observation before scaling %s", host)
		probes[host] = probe
	}

	return probes
}

func newScaleProbe(ctx context.Context, host string, allocation scaleAllocation) (*scaleProbe, error) {
	node, err := ScaleSpokeAPIClient.K8sClient.CoreV1().Nodes().Get(ctx, host, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	pods, err := ScaleSpokeAPIClient.K8sClient.CoreV1().Pods(OCloudConfig.ScaleDrainNamespace).List(ctx,
		metav1.ListOptions{FieldSelector: "spec.nodeName=" + host})
	if err != nil {
		return nil, err
	}

	probe := &scaleProbe{allocation: allocation, pods: map[types.UID]bool{}, nodeUID: node.UID}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
			probe.pods[pod.UID] = true
		}
	}

	if len(probe.pods) == 0 || node.Spec.Unschedulable || node.UID == "" {
		return nil, fmt.Errorf("missing running probes or schedulable node for %s", host)
	}
	// Start both streams at their snapshots before the request changes. Fast drains can occur between polls.
	probe.nodeWatch, err = ScaleSpokeAPIClient.K8sClient.CoreV1().Nodes().Watch(ctx,
		metav1.ListOptions{FieldSelector: "metadata.name=" + host, ResourceVersion: node.ResourceVersion})
	if err != nil {
		return nil, err
	}

	probe.podWatch, err = ScaleSpokeAPIClient.K8sClient.CoreV1().Pods(OCloudConfig.ScaleDrainNamespace).Watch(ctx,
		metav1.ListOptions{FieldSelector: "spec.nodeName=" + host, ResourceVersion: pods.ResourceVersion})
	if err != nil {
		probe.stop()

		return nil, err
	}

	return probe, nil
}

func (probe *scaleProbe) stop() {
	if probe.nodeWatch != nil {
		probe.nodeWatch.Stop()
	}

	if probe.podWatch != nil {
		probe.podWatch.Stop()
	}
}

// Observe each selected worker concurrently so a second worker's drain cannot finish while waiting for the first.
func (probes scaleDrain) observe(ctx SpecContext, timeout time.Duration) {
	By("Observing cordon and drain while each target allocation still exists")

	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type result struct {
		host string
		err  error
	}

	results := make(chan result, len(probes))
	for host, probe := range probes {
		go func() { results <- result{host: host, err: probe.wait(watchCtx, host, HubAPIClient)} }()
	}

	var failures []error

	for range probes {
		observed := <-results
		if observed.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", observed.host, observed.err))

			cancel()
		} else {
			AddReportEntry("drained", fmt.Sprintf("%s before allocation release", observed.host))
		}
	}

	Expect(errors.Join(failures...)).To(Succeed(), "drain ordering was not observed")
}

func (probe *scaleProbe) wait(ctx context.Context, host string, hub runtimeclient.Client) error {
	defer probe.stop()

	remaining := maps.Clone(probe.pods)
	cordoned := false

	for {
		pods := make([]corev1.Pod, 0, len(remaining))
		for uid := range remaining {
			pods = append(pods, corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: uid}})
		}

		if probe.drained(cordoned, pods) {
			return probe.checkAllocation(ctx, hub)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, open := <-probe.nodeWatch.ResultChan():
			var err error

			cordoned, err = probe.readCordon(event, open, host, cordoned)
			if err != nil {
				return err
			}
		case event, open := <-probe.podWatch.ResultChan():
			if err := readProbeDeletion(event, open, remaining); err != nil {
				return err
			}
		}
	}
}

func (probe *scaleProbe) checkAllocation(ctx context.Context, hub runtimeclient.Client) error {
	allocation := &hardware.AllocatedNode{}

	key := types.NamespacedName{Name: probe.allocation.name, Namespace: ocloudparams.OranO2ImsNamespace}
	if err := hub.Get(ctx, key, allocation); err != nil {
		return fmt.Errorf("allocation unavailable before observed drain: %w", err)
	}

	if allocation.UID != probe.allocation.uid || allocation.DeletionTimestamp != nil {
		return fmt.Errorf("allocation release preceded observed drain")
	}

	return nil
}

func (probe *scaleProbe) readCordon(event watch.Event, open bool, host string, current bool) (bool, error) {
	if !open {
		return false, fmt.Errorf("node watch closed before observed drain")
	}

	if event.Type == watch.Bookmark {
		return current, nil
	}

	if event.Type == watch.Error {
		return false, apierrors.FromObject(event.Object)
	}

	node, valid := event.Object.(*corev1.Node)
	if !valid || node.Name != host || node.UID != probe.nodeUID {
		return false, fmt.Errorf("unexpected node identity in drain watch")
	}

	if event.Type == watch.Deleted && !node.Spec.Unschedulable {
		return false, fmt.Errorf("node disappeared before an observed cordon")
	}

	return node.Spec.Unschedulable, nil
}

func readProbeDeletion(event watch.Event, open bool, remaining map[types.UID]bool) error {
	if !open {
		return fmt.Errorf("pod watch closed before observed drain")
	}

	if event.Type == watch.Bookmark {
		return nil
	}

	if event.Type == watch.Error {
		return apierrors.FromObject(event.Object)
	}

	pod, valid := event.Object.(*corev1.Pod)
	if !valid {
		return fmt.Errorf("unexpected pod object in drain watch")
	}

	if event.Type == watch.Deleted {
		delete(remaining, pod.UID)
	}

	return nil
}

func (probe *scaleProbe) drained(cordoned bool, pods []corev1.Pod) bool {
	probe.cordoned = probe.cordoned || cordoned
	for _, pod := range pods {
		if probe.pods[pod.UID] {
			return false
		}
	}

	return probe.cordoned && cordoned
}
