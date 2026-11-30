package rdscoreupdatecommon

import "time"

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

// watchGap marks an image observation gap for cgu when watcher progress may have been missed.
func (monitors *policyObservationMonitors) watchGap(cgu, reason string) {
	if monitors.images != nil {
		monitors.images.enqueue(policyTransition{
			CGU: cgu, Policy: "watch-gap", ObservedAt: time.Now().UTC(), Status: "gap", Reason: reason,
		})
	}
}

// markPolicyObservationGap informs a gap-aware monitor that transitions for cgu may have been missed.
func markPolicyObservationGap(monitor policyTransitionMonitor, cgu, reason string) {
	if gapMonitor, ok := monitor.(interface{ watchGap(string, string) }); ok {
		gapMonitor.watchGap(cgu, reason)
	}
}
