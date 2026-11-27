package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
)

const cguWatchRetryInterval = 5 * time.Second

type cguWatchResult struct {
	CGU     string `json:"cgu"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

type policyTracker struct {
	key         string
	cluster     string
	uid         types.UID
	policies    []string
	active      string
	reported    map[string]bool
	monitor     *rebootMonitor
	lastMessage string
}

func startCGUWatch(
	ctx context.Context, hub *clients.Settings, initial *cguv1alpha1.ClusterGroupUpgrade,
	clusterName string, monitor *rebootMonitor) <-chan cguWatchResult {
	result := make(chan cguWatchResult, 1)
	resource := hub.Interface.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(initial.Namespace)

	tracker := &policyTracker{
		key: initial.Namespace + "/" + initial.Name, cluster: clusterName, uid: initial.UID,
		policies: append([]string(nil), initial.Spec.ManagedPolicies...), reported: make(map[string]bool), monitor: monitor,
	}

	options := metav1.ListOptions{
		FieldSelector:   fields.OneTermEqualSelector("metadata.name", initial.Name).String(),
		ResourceVersion: initial.ResourceVersion,
	}

	watcher, err := resource.Watch(ctx, options)
	if err != nil {
		monitor.notice(fmt.Sprintf("Could not watch CGU %s; polling instead: %v", tracker.key, err))
	}

	go func() {
		result <- followCGU(ctx, resource, initial.Name, options, watcher, tracker)

		close(result)
	}()

	return result
}

func followCGU(
	ctx context.Context, resource dynamic.ResourceInterface, name string, options metav1.ListOptions,
	watcher watch.Interface, tracker *policyTracker) cguWatchResult {
	defer func() {
		if watcher != nil {
			watcher.Stop()
		}
	}()

	for {
		if watcher == nil {
			var (
				result cguWatchResult
				done   bool
			)

			watcher, result, done = resumeCGUWatch(ctx, resource, name, &options, tracker)
			if done {
				return result
			}

			continue
		}

		select {
		case <-ctx.Done():
			return tracker.fail(ctx.Err())
		case event, open := <-watcher.ResultChan():
			if !open || event.Type == watch.Error {
				watcher.Stop()
				watcher = nil

				tracker.monitor.notice(fmt.Sprintf(
					"CGU %s watch was interrupted; policy transitions may have been missed", tracker.key))

				continue
			}

			if event.Type == watch.Deleted {
				return tracker.fail(fmt.Errorf("CGU was deleted while being monitored"))
			}

			object, ok := event.Object.(interface{ UnstructuredContent() map[string]interface{} })
			if !ok {
				return tracker.fail(fmt.Errorf("unexpected CGU watch event %T", event.Object))
			}

			if result, done := tracker.observeObject(object.UnstructuredContent()); done {
				return result
			}

			if metadata, metadataErr := meta.Accessor(event.Object); metadataErr == nil {
				options.ResourceVersion = metadata.GetResourceVersion()
			}
		}
	}
}

func resumeCGUWatch(
	ctx context.Context, resource dynamic.ResourceInterface, name string, options *metav1.ListOptions,
	tracker *policyTracker) (watch.Interface, cguWatchResult, bool) {
	current, err := resource.Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		options.ResourceVersion = current.GetResourceVersion()
		if result, done := tracker.observeObject(current.Object); done {
			return nil, result, true
		}
	case apierrors.IsNotFound(err), apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return nil, tracker.fail(fmt.Errorf("reading CGU: %w", err)), true
	default:
		klog.Warningf("Cannot read CGU %s while reconnecting: %v", tracker.key, err)
	}

	if !waitForWatchRetry(ctx) {
		return nil, tracker.fail(ctx.Err()), true
	}

	watcher, err := resource.Watch(ctx, *options)
	if err != nil {
		klog.Warningf("Cannot resume watch for CGU %s: %v", tracker.key, err)
	}

	return watcher, cguWatchResult{}, false
}

func waitForWatchRetry(ctx context.Context) bool {
	timer := time.NewTimer(cguWatchRetryInterval)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (tracker *policyTracker) observeObject(object map[string]interface{}) (cguWatchResult, bool) {
	current := &cguv1alpha1.ClusterGroupUpgrade{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object, current); err != nil {
		return tracker.fail(fmt.Errorf("decoding CGU status: %w", err)), true
	}

	if current.UID != tracker.uid {
		return tracker.fail(fmt.Errorf("CGU was replaced while being monitored")), true
	}

	tracker.logProgress(current)
	tracker.observePolicy(current)

	condition := meta.FindStatusCondition(current.Status.Conditions, "Succeeded")
	if condition == nil || condition.Status == metav1.ConditionUnknown {
		return cguWatchResult{}, false
	}

	if condition.Status == metav1.ConditionTrue && current.Status.Status.CompletedAt.IsZero() {
		return cguWatchResult{}, false
	}

	tracker.finishPolicies(current)

	result := cguWatchResult{CGU: tracker.key, Reason: condition.Reason, Message: condition.Message}
	if condition.Status == metav1.ConditionTrue {
		result.Status = "succeeded"
	} else {
		result.Status = "failed"
		result.Error = condition.Message
	}

	klog.Infof("CGU %s finished: %s (%s): %s", tracker.key, result.Status, result.Reason, result.Message)

	return result, true
}

func (tracker *policyTracker) logProgress(current *cguv1alpha1.ClusterGroupUpgrade) {
	var descriptions []string

	for _, conditionType := range []string{"Validated", "Progressing"} {
		condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
		if condition != nil {
			descriptions = append(descriptions, fmt.Sprintf("%s=%s (%s): %s",
				condition.Type, condition.Status, condition.Reason, condition.Message))
		}
	}

	if len(descriptions) == 0 {
		return
	}

	message := strings.Join(descriptions, "; ")
	if message != tracker.lastMessage {
		klog.Infof("CGU %s progress: %s", tracker.key, message)
		tracker.lastMessage = message
	}
}

func (tracker *policyTracker) observePolicy(current *cguv1alpha1.ClusterGroupUpgrade) {
	var next string

	progress := current.Status.Status.CurrentBatchRemediationProgress[tracker.cluster]
	if progress != nil && progress.State == cguv1alpha1.InProgress && progress.PolicyIndex != nil {
		index := *progress.PolicyIndex
		if index >= 0 && index < len(current.Status.ManagedPoliciesForUpgrade) {
			next = current.Status.ManagedPoliciesForUpgrade[index].Name
		} else {
			tracker.monitor.notice(fmt.Sprintf("CGU %s has an invalid policy index %d for cluster %s",
				tracker.key, index, tracker.cluster))
		}
	}

	if tracker.active != "" && next != tracker.active {
		tracker.reportPolicy(tracker.active)
	}

	if next != "" && next != tracker.active {
		klog.Infof("CGU %s is applying policy %q to cluster %q", tracker.key, next, tracker.cluster)
	}

	tracker.active = next
}

func (tracker *policyTracker) reportPolicy(policy string) {
	if tracker.reported[policy] {
		return
	}

	tracker.reported[policy] = true
	tracker.monitor.enqueue(policyTransition{
		CGU: tracker.key, Policy: policy, ObservedAt: time.Now().UTC(), Status: "observed",
	})
}

func (tracker *policyTracker) finishPolicies(current *cguv1alpha1.ClusterGroupUpgrade) {
	if tracker.active != "" {
		tracker.reportPolicy(tracker.active)
	}

	compliant := make(map[string]bool, len(current.Status.ManagedPoliciesCompliantBeforeUpgrade))
	for _, name := range current.Status.ManagedPoliciesCompliantBeforeUpgrade {
		compliant[name] = true
	}

	for _, name := range tracker.policies {
		if tracker.reported[name] {
			continue
		}

		status, reason := "unknown", "policy transition was not observed"
		if compliant[name] {
			status, reason = "skipped", "policy was already compliant before the upgrade"
		}

		tracker.monitor.enqueue(policyTransition{
			CGU: tracker.key, Policy: name, ObservedAt: time.Now().UTC(), Status: status, Reason: reason,
		})
		tracker.reported[name] = true
	}
}

func (tracker *policyTracker) fail(err error) cguWatchResult {
	if tracker.active != "" {
		tracker.reportPolicy(tracker.active)
	}

	for _, name := range tracker.policies {
		if !tracker.reported[name] {
			tracker.monitor.enqueue(policyTransition{
				CGU: tracker.key, Policy: name, ObservedAt: time.Now().UTC(), Status: "unknown",
				Reason: "CGU monitoring ended before the policy was observed",
			})
		}
	}

	return cguWatchResult{CGU: tracker.key, Status: "failed", Message: tracker.lastMessage, Error: err.Error()}
}
