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
	steps   *workflowStepReporter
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

// predeclareTransitions makes buffered boundaries and gaps visible before events are released.
func (monitors *policyObservationMonitors) predeclareTransitions(events []policyTransition) {
	monitors.reboots.mutex.Lock()
	for _, event := range events {
		switch event.Status {
		case "observed":
			monitors.reboots.transitions = append(monitors.reboots.transitions, event)
		case "gap":
			monitors.reboots.watchGaps = append(monitors.reboots.watchGaps, event.ObservedAt)
			monitors.reboots.recordGapEventLocked(event)
		}
	}
	monitors.reboots.mutex.Unlock()

	if monitors.images == nil {
		return
	}

	monitors.images.mutex.Lock()
	defer monitors.images.mutex.Unlock()

	for _, event := range events {
		switch event.Status {
		case "observed":
			monitors.images.transitions = append(monitors.images.transitions, event)
		case "gap":
			monitors.images.watchGaps = append(monitors.images.watchGaps, event.ObservedAt)
		}
	}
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

// requestGapCheckpoint refreshes reboot history during a prolonged watch interruption when supported.
func requestGapCheckpoint(monitor policyTransitionMonitor, cgu string) {
	if gapMonitor, ok := monitor.(interface{ requestGapCheckpoint(string) }); ok {
		gapMonitor.requestGapCheckpoint(cgu)
	}
}

// requestGapCheckpoint forwards a retry capture without recording a new policy gap.
func (monitors *policyObservationMonitors) requestGapCheckpoint(cgu string) {
	monitors.reboots.enqueueGapCheckpoint(cgu)
}

// pendingPolicyMonitor buffers watch events until the corresponding CGU has been enabled.
type pendingPolicyMonitor struct {
	target             policyTransitionMonitor
	mutex              sync.Mutex
	pending            []func(policyTransitionMonitor)
	pendingTransitions []policyTransition
	committed          bool
	discarded          bool
}

// dispatch forwards an event after commit, or buffers it until the enable operation is resolved.
func (monitor *pendingPolicyMonitor) dispatch(event func(policyTransitionMonitor), transition *policyTransition) {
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
	if transition != nil {
		monitor.pendingTransitions = append(monitor.pendingTransitions, *transition)
	}
}

// enqueue buffers or forwards a policy transition.
func (monitor *pendingPolicyMonitor) enqueue(event policyTransition) {
	monitor.dispatch(func(target policyTransitionMonitor) { target.enqueue(event) }, &event)
}

// notice buffers or forwards a watch notice.
func (monitor *pendingPolicyMonitor) notice(message string) {
	monitor.dispatch(func(target policyTransitionMonitor) { target.notice(message) }, nil)
}

// policyStarted buffers a policy-start step until the enable operation is resolved.
func (monitor *pendingPolicyMonitor) policyStarted(policy string, report func(string)) {
	monitor.dispatch(func(policyTransitionMonitor) { report(policy) }, nil)
}

// watchGap buffers or forwards a missed-policy observation.
func (monitor *pendingPolicyMonitor) watchGap(cgu, reason string) {
	observedAt := time.Now().UTC()
	transition := policyTransition{CGU: cgu, Policy: "watch-gap", ObservedAt: observedAt, Status: "gap", Reason: reason}

	monitor.dispatch(func(target policyTransitionMonitor) {
		if timed, ok := target.(interface {
			watchGapAt(string, string, time.Time)
		}); ok {
			timed.watchGapAt(cgu, reason, observedAt)

			return
		}

		markPolicyObservationGap(target, cgu, reason)
	}, &transition)
}

// requestGapCheckpoint buffers retry captures until the enable attempt is committed.
func (monitor *pendingPolicyMonitor) requestGapCheckpoint(cgu string) {
	monitor.dispatch(func(target policyTransitionMonitor) { requestGapCheckpoint(target, cgu) }, nil)
}

// commit forwards buffered events in order and sends future events directly to the target.
func (monitor *pendingPolicyMonitor) commit() {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	if target, ok := monitor.target.(interface{ predeclareTransitions([]policyTransition) }); ok {
		target.predeclareTransitions(monitor.pendingTransitions)
	}

	for _, event := range monitor.pending {
		event(monitor.target)
	}

	monitor.pending = nil
	monitor.pendingTransitions = nil
	monitor.committed = true
}

// discard ignores events from a watch whose CGU changed before enablement.
func (monitor *pendingPolicyMonitor) discard() {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	monitor.pending = nil
	monitor.pendingTransitions = nil
	monitor.discarded = true
}
