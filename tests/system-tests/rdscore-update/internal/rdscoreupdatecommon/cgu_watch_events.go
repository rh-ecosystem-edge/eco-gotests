package rdscoreupdatecommon

import (
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/klog/v2"
)

type cguWatchAction int

const (
	cguWatchContinue cguWatchAction = iota
	cguWatchReconnect
	cguWatchFinished
)

// handleCGUWatchEvent records watch errors and returns the action needed by the watch loop.
func (tracker *policyTracker) handleCGUWatchEvent(
	event watch.Event, open bool, options *metav1.ListOptions) (cguWatchResult, cguWatchAction) {
	if !open {
		tracker.monitor.notice(fmt.Sprintf(
			"CGU %s watch closed at resource version %q; attempting to resume",
			tracker.key, options.ResourceVersion))
		tracker.startDisconnection()

		return cguWatchResult{}, cguWatchReconnect
	}

	if event.Type == watch.Error {
		return tracker.handleCGUWatchError(event, options)
	}

	if event.Type == watch.Bookmark {
		metadata, metadataErr := meta.Accessor(event.Object)
		if metadataErr != nil || metadata.GetResourceVersion() == "" {
			return tracker.fail(fmt.Errorf("CGU watch bookmark has no resource version")), cguWatchFinished
		}

		options.ResourceVersion = metadata.GetResourceVersion()

		if !tracker.catchingUp {
			tracker.disconnectedAt = time.Time{}
		}

		return cguWatchResult{}, cguWatchContinue
	}

	if event.Type == watch.Deleted {
		klog.Warningf("CGU %s was deleted during monitoring", tracker.key)

		return tracker.fail(fmt.Errorf("CGU was deleted while being monitored")), cguWatchFinished
	}

	return tracker.handleCGUWatchObject(event, options)
}

// handleCGUWatchError distinguishes expired history from a recoverable connection failure.
func (tracker *policyTracker) handleCGUWatchError(
	event watch.Event, options *metav1.ListOptions) (cguWatchResult, cguWatchAction) {
	watchErr := cguWatchEventError(event.Object)
	detail := describeCGUWatchError(watchErr)
	tracker.monitor.notice(fmt.Sprintf("CGU %s watch error at resource version %q: %s",
		tracker.key, options.ResourceVersion, detail))
	tracker.startDisconnection()

	if apierrors.IsForbidden(watchErr) || apierrors.IsUnauthorized(watchErr) {
		tracker.recordObservationGap("CGU watch error: " + detail)

		return tracker.fail(fmt.Errorf("watching CGU: %w", watchErr)), cguWatchFinished
	}

	if apierrors.IsResourceExpired(watchErr) || apierrors.IsGone(watchErr) {
		tracker.expireWatch("CGU watch error: " + detail)
	}

	return cguWatchResult{}, cguWatchReconnect
}

// handleCGUWatchObject processes an object before advancing the cursor and replay boundary.
func (tracker *policyTracker) handleCGUWatchObject(
	event watch.Event, options *metav1.ListOptions) (cguWatchResult, cguWatchAction) {
	object, ok := event.Object.(interface{ UnstructuredContent() map[string]interface{} })
	if !ok {
		return tracker.fail(fmt.Errorf("unexpected CGU watch event %T", event.Object)), cguWatchFinished
	}

	metadata, metadataErr := meta.Accessor(event.Object)
	if metadataErr != nil || metadata.GetResourceVersion() == "" {
		tracker.recordObservationGap("CGU watch event has no resource version")

		return tracker.fail(fmt.Errorf("CGU watch event has no resource version")), cguWatchFinished
	}

	result, done := tracker.observeObject(object.UnstructuredContent())
	options.ResourceVersion = metadata.GetResourceVersion()

	tracker.lastObjectVersion = metadata.GetResourceVersion()
	if tracker.catchingUp && tracker.catchUpVersion != "" && tracker.catchUpVersion == tracker.lastObjectVersion {
		tracker.catchingUp = false
	}

	if !tracker.catchingUp {
		tracker.disconnectedAt = time.Time{}
	}

	if done {
		return result, cguWatchFinished
	}

	return cguWatchResult{}, cguWatchContinue
}
