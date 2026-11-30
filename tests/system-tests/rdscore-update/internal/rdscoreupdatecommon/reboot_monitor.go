package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

type policyTransition struct {
	CGU        string
	Policy     string
	ObservedAt time.Time
	Status     string
	Reason     string
}

type rebootMonitor struct {
	cluster   string
	spoke     *clients.Settings
	nodes     []corev1.Node
	baselines map[string]nodeBootSnapshot
	events    chan policyTransition
	done      chan struct{}
	cancel    context.CancelFunc
	results   []RebootObservation
	mutex     sync.Mutex
	notices   []string
}

// startRebootMonitor captures boot baselines for all spoke nodes and starts a background observation worker.
// It returns the monitor or an error if nodes cannot be listed or any baseline cannot be captured.
func startRebootMonitor(ctx context.Context, spoke *clients.Settings, cluster string) (*rebootMonitor, error) {
	klog.Infof("Listing nodes on spoke %q before capturing reboot baselines", cluster)

	requestCtx, cancel := context.WithTimeout(ctx, bootRequestTimeout)
	nodes, err := listSpokeNodes(requestCtx, spoke)

	cancel()

	if err != nil {
		return nil, err
	}

	klog.Infof("Capturing reboot baseline for %d nodes on spoke %q", len(nodes), cluster)
	initial := captureNodeBoots(ctx, spoke, nodes)
	baselines := make(map[string]nodeBootSnapshot, len(nodes))

	for _, node := range nodes {
		result := initial[node.Name]
		if result.err != nil {
			return nil, fmt.Errorf("reboot baseline for node %q: %w", node.Name, result.err)
		}

		klog.V(90).Infof("Recorded reboot baseline for node %q on spoke %q", node.Name, cluster)

		baselines[node.Name] = result.snapshot
	}

	monitorCtx, monitorCancel := context.WithCancel(ctx)
	monitor := &rebootMonitor{
		cluster: cluster, spoke: spoke, nodes: nodes, baselines: baselines,
		events: make(chan policyTransition, 4096), done: make(chan struct{}), cancel: monitorCancel,
	}

	go monitor.collect(monitorCtx)

	klog.Infof("Started reboot monitor for spoke %q", cluster)

	return monitor, nil
}

// enqueue submits a policy transition for observation, recording a notice if the queue is full.
func (monitor *rebootMonitor) enqueue(event policyTransition) {
	select {
	case monitor.events <- event:
		klog.Infof("Queued reboot observation for CGU %q policy %q (%s)", event.CGU, event.Policy, event.Status)
	default:
		monitor.notice(fmt.Sprintf("reboot observation queue is full for CGU %s policy %s", event.CGU, event.Policy))
	}
}

// notice logs message as a warning and records it for the workflow report.
func (monitor *rebootMonitor) notice(message string) {
	klog.Warning(message)
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.notices = append(monitor.notices, message)
}

// collect processes queued transitions until the event channel closes, capturing spoke node histories as needed.
// It records skipped or unknown transitions without taking snapshots and signals completion when it exits.
func (monitor *rebootMonitor) collect(ctx context.Context) {
	defer close(monitor.done)

	for event := range monitor.events {
		klog.Infof("Collecting reboot observation for CGU %q policy %q (%s)", event.CGU, event.Policy, event.Status)

		if event.Status == "skipped" || event.Status == "unknown" {
			monitor.recordUnobserved(event)

			continue
		}

		monitor.recordSnapshots(event, captureNodeBoots(ctx, monitor.spoke, monitor.nodes))
	}
}

// recordUnobserved records a skipped or unknown policy transition for every monitored node.
func (monitor *rebootMonitor) recordUnobserved(event policyTransition) {
	klog.Infof("Recording %s reboot observations for %d nodes for CGU %q policy %q: %s",
		event.Status, len(monitor.nodes), event.CGU, event.Policy, event.Reason)

	for _, node := range monitor.nodes {
		monitor.results = append(monitor.results, RebootObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: event.Status, Confidence: "unknown", PolicyObserved: event.ObservedAt, Error: event.Reason,
		})
	}

	if event.Status == "unknown" {
		monitor.notice(fmt.Sprintf("Policy %s on CGU %s was not observed: %s", event.Policy, event.CGU, event.Reason))
	}
}

// recordSnapshots compares per-node snapshots with monitor baselines for event and records the observations.
// It updates baselines for successful captures and marks failed captures as unknown.
func (monitor *rebootMonitor) recordSnapshots(event policyTransition, snapshots map[string]nodeBootResult) {
	klog.V(90).Infof("Comparing %d node snapshots for CGU %q policy %q",
		len(snapshots), event.CGU, event.Policy)

	for _, node := range monitor.nodes {
		before := monitor.baselines[node.Name]
		result := snapshots[node.Name]
		observation := RebootObservation{
			Cluster: monitor.cluster, CGU: event.CGU, Policy: event.Policy, Node: node.Name,
			Status: "ok", Confidence: "approximate", From: before.CapturedAt, PolicyObserved: event.ObservedAt,
		}

		if result.err != nil {
			observation.Status = "unknown"
			observation.Confidence = "unknown"
			observation.Error = result.err.Error()
			monitor.notice(fmt.Sprintf("Reboot count for node %s, CGU %s, policy %s is unknown: %v",
				node.Name, event.CGU, event.Policy, result.err))
		} else {
			monitor.applySnapshot(&observation, before, result.snapshot)
			monitor.baselines[node.Name] = result.snapshot
		}

		monitor.results = append(monitor.results, observation)
	}
}

// applySnapshot populates observation with the reboot count between before and after snapshots.
// It marks missing history as unknown and more than one observed reboot as a warning.
func (monitor *rebootMonitor) applySnapshot(
	observation *RebootObservation, before, after nodeBootSnapshot) {
	observation.To = after.CapturedAt

	count, err := countNodeReboots(before, after)
	if err != nil {
		observation.Status = "unknown"
		observation.Confidence = "unknown"
		observation.Error = err.Error()
		monitor.notice(fmt.Sprintf("Reboot count for node %s, CGU %s, policy %s is unknown: %v",
			observation.Node, observation.CGU, observation.Policy, err))

		return
	}

	observation.Count = &count
	if count > 0 {
		observation.BootIDs = append([]string(nil), after.BootIDs[len(after.BootIDs)-count:]...)
	}

	if count > 1 {
		observation.Status = "warning"
		klog.Warningf("MULTIPLE REBOOTS: node %q observed %d reboots around policy %q of CGU %q; attribution is approximate",
			observation.Node, count, observation.Policy, observation.CGU)

		return
	}

	klog.Infof("Node %q observed %d reboots around policy %q of CGU %q (approximate attribution)",
		observation.Node, count, observation.Policy, observation.CGU)
}

// finish closes the observation queue after its producers stop and waits for the worker, bounded by ctx.
// It returns the collected observations and notices, including a notice if the wait times out.
func (monitor *rebootMonitor) finish(ctx context.Context) ([]RebootObservation, []string) {
	klog.Infof("Finishing reboot monitoring for spoke %q", monitor.cluster)

	close(monitor.events)
	defer monitor.cancel()

	select {
	case <-monitor.done:
	case <-ctx.Done():
		monitor.notice(fmt.Sprintf("Timed out waiting for reboot observations: %v", ctx.Err()))
		monitor.cancel()
		<-monitor.done
	}

	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	klog.Infof("Finished reboot monitoring for spoke %q: %d observations, %d notices",
		monitor.cluster, len(monitor.results), len(monitor.notices))

	return monitor.results, append([]string(nil), monitor.notices...)
}
