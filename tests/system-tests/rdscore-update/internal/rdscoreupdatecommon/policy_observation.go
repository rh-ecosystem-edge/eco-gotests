package rdscoreupdatecommon

import (
	"sync"
	"time"
)

type policyTransitionMonitor interface {
	enqueue(policyTransition)
	notice(string)
}

type policyObservationMonitors struct {
	reboots *rebootMonitor
	images  *imageCacheMonitor
}

// enqueue sends event independently to the reboot monitor and the optional image monitor.
func (monitors *policyObservationMonitors) enqueue(event policyTransition) {
	monitors.reboots.enqueue(event)

	if monitors.images != nil {
		monitors.images.enqueue(event)
	}
}

// notice records a CGU watcher notice in the existing workflow report.
func (monitors *policyObservationMonitors) notice(message string) {
	monitors.reboots.notice(message)
}

// watchGap marks reboot and image observations incomplete when watcher progress may have been missed.
func (monitors *policyObservationMonitors) watchGap(cgu, reason string) {
	monitors.watchGapAt(cgu, reason, time.Now().UTC())
}

// watchGapAt marks both monitors using the original time at which a watch gap was detected.
func (monitors *policyObservationMonitors) watchGapAt(cgu, reason string, observedAt time.Time) {
	event := policyTransition{CGU: cgu, Policy: "watch-gap", ObservedAt: observedAt, Status: "gap", Reason: reason}
	monitors.reboots.enqueue(event)

	if monitors.images != nil {
		monitors.images.enqueue(event)
	}
}

// markPolicyObservationGap informs a gap-aware monitor that transitions for cgu may have been missed.
func markPolicyObservationGap(monitor policyTransitionMonitor, cgu, reason string) {
	if gapMonitor, ok := monitor.(interface{ watchGap(string, string) }); ok {
		gapMonitor.watchGap(cgu, reason)
	}
}

// pendingPolicyMonitor buffers watch events until the corresponding CGU has been enabled.
type pendingPolicyMonitor struct {
	target    policyTransitionMonitor
	mutex     sync.Mutex
	pending   []func(policyTransitionMonitor)
	committed bool
	discarded bool
}

// dispatch forwards an event after commit, or buffers it until the enable operation is resolved.
func (monitor *pendingPolicyMonitor) dispatch(event func(policyTransitionMonitor)) {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	if monitor.discarded {
		return
	}

	if monitor.committed {
		event(monitor.target)

		return
	}

	monitor.pending = append(monitor.pending, event)
}

// enqueue buffers or forwards a policy transition.
func (monitor *pendingPolicyMonitor) enqueue(event policyTransition) {
	monitor.dispatch(func(target policyTransitionMonitor) { target.enqueue(event) })
}

// notice buffers or forwards a watch notice.
func (monitor *pendingPolicyMonitor) notice(message string) {
	monitor.dispatch(func(target policyTransitionMonitor) { target.notice(message) })
}

// watchGap buffers or forwards a missed-policy observation.
func (monitor *pendingPolicyMonitor) watchGap(cgu, reason string) {
	observedAt := time.Now().UTC()

	monitor.dispatch(func(target policyTransitionMonitor) {
		if timed, ok := target.(interface {
			watchGapAt(string, string, time.Time)
		}); ok {
			timed.watchGapAt(cgu, reason, observedAt)

			return
		}

		markPolicyObservationGap(target, cgu, reason)
	})
}

// commit forwards buffered events in order and sends future events directly to the target.
func (monitor *pendingPolicyMonitor) commit() {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	for _, event := range monitor.pending {
		event(monitor.target)
	}

	monitor.pending = nil
	monitor.committed = true
}

// discard ignores events from a watch whose CGU changed before enablement.
func (monitor *pendingPolicyMonitor) discard() {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.pending = nil
	monitor.discarded = true
}
