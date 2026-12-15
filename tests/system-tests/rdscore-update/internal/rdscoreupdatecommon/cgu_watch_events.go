package rdscoreupdatecommon

import (
	"fmt"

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
			"CGU %s watch closed at resource version %q; policy transitions may have been missed",
			tracker.key, options.ResourceVersion))
		tracker.recordObservationGap("CGU watch was interrupted")

		return cguWatchResult{}, cguWatchReconnect
	}

	if event.Type == watch.Error {
		watchErr := cguWatchEventError(event.Object)
		detail := describeCGUWatchError(watchErr)
		tracker.monitor.notice(fmt.Sprintf("CGU %s watch error at resource version %q: %s",
			tracker.key, options.ResourceVersion, detail))
		tracker.recordObservationGap("CGU watch error: " + detail)

		if apierrors.IsForbidden(watchErr) || apierrors.IsUnauthorized(watchErr) {
			return tracker.fail(fmt.Errorf("watching CGU: %w", watchErr)), cguWatchFinished
		}

		return cguWatchResult{}, cguWatchReconnect
	}

	if event.Type == watch.Bookmark {
		metadata, metadataErr := meta.Accessor(event.Object)
		if metadataErr != nil || metadata.GetResourceVersion() == "" {
			return tracker.fail(fmt.Errorf("CGU watch bookmark has no resource version")), cguWatchFinished
		}

		options.ResourceVersion = metadata.GetResourceVersion()

		return cguWatchResult{}, cguWatchContinue
	}

	if event.Type == watch.Deleted {
		klog.Warningf("CGU %s was deleted during monitoring", tracker.key)

		return tracker.fail(fmt.Errorf("CGU was deleted while being monitored")), cguWatchFinished
	}

	object, ok := event.Object.(interface{ UnstructuredContent() map[string]interface{} })
	if !ok {
		return tracker.fail(fmt.Errorf("unexpected CGU watch event %T", event.Object)), cguWatchFinished
	}

	if result, done := tracker.observeObject(object.UnstructuredContent()); done {
		return result, cguWatchFinished
	}

	if metadata, metadataErr := meta.Accessor(event.Object); metadataErr == nil {
		options.ResourceVersion = metadata.GetResourceVersion()
	}

	return cguWatchResult{}, cguWatchContinue
}
