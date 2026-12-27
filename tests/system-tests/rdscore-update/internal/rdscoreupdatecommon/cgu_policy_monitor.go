package rdscoreupdatecommon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
)

const (
	cguWatchRetryInterval       = 5 * time.Second
	allClustersAlreadyCompliant = "All clusters already compliant with the specified managed policies"
)

type cguWatchResult struct {
	CGU     string `json:"cgu"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`

	targetsVerified bool
}

type policyTracker struct {
	key               string
	cluster           string
	uid               types.UID
	policies          []string
	active            string
	activeIndex       *int
	activeBatch       int
	activePlan        []cguv1alpha1.ManagedPolicyForUpgrade
	planChanged       bool
	reported          map[string]bool
	monitor           policyTransitionMonitor
	lastMessage       string
	onPolicyStarted   func(string)
	targetsVerified   bool
	observationGap    bool
	remediationSeen   bool
	lastObjectVersion string
	catchUpVersion    string
	catchingUp        bool
	needsRelist       bool
	disconnectedAt    time.Time
}

// startCGUWatch starts monitoring initial on the hub for clusterName and queues policy transitions on monitor.
// It returns a result channel, or an error if a valid initial watch boundary cannot be established.
func startCGUWatch(
	ctx context.Context, hub *clients.Settings, initial *cguv1alpha1.ClusterGroupUpgrade,
	clusterName string, monitor policyTransitionMonitor, onPolicyStarted func(string)) (<-chan cguWatchResult, error) {
	result := make(chan cguWatchResult, 1)
	resource := hub.Interface.Resource(cguv1alpha1.SchemeGroupVersion.WithResource("clustergroupupgrades")).
		Namespace(initial.Namespace)

	tracker := &policyTracker{
		key: initial.Namespace + "/" + initial.Name, cluster: clusterName, uid: initial.UID,
		policies: append([]string(nil), initial.Spec.ManagedPolicies...), reported: make(map[string]bool), monitor: monitor,
		onPolicyStarted: onPolicyStarted,
	}

	var (
		snapshot *unstructured.Unstructured
		version  string
	)

	operation := fmt.Sprintf("listing CGU %s for its watch", tracker.key)

	err := retryAPIRead(ctx, operation, func(requestCtx context.Context) error {
		var listErr error

		snapshot, version, listErr = listCGUWatchSnapshot(requestCtx, resource, initial.Name)

		return listErr
	})
	if err != nil {
		return nil, err
	}

	if snapshot.GetUID() != initial.UID {
		return nil, fmt.Errorf("CGU %s: %w", tracker.key, errCGURequiresRevalidation)
	}

	options := metav1.ListOptions{
		FieldSelector:       fields.OneTermEqualSelector("metadata.name", initial.Name).String(),
		ResourceVersion:     version,
		AllowWatchBookmarks: true,
	}
	tracker.lastObjectVersion = snapshot.GetResourceVersion()

	klog.Infof("Starting CGU watch for %s at resource version %q for spoke %q",
		tracker.key, options.ResourceVersion, clusterName)

	watcher, err := resource.Watch(ctx, options)
	switch {
	case err != nil:
		if watcher != nil {
			watcher.Stop()
			watcher = nil
		}

		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("starting CGU %s watch: %w", tracker.key, err)
		}

		detail := describeCGUWatchError(err)
		monitor.notice(fmt.Sprintf("Could not watch CGU %s at resource version %q: %s", tracker.key, version, detail))
		tracker.startDisconnection()

		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
			tracker.expireWatch("CGU watch could not be started: " + detail)
		}
	case watcher == nil:
		return nil, fmt.Errorf("starting CGU %s watch: no watcher was returned", tracker.key)
	default:
		klog.V(90).Infof("Started watch for CGU %s", tracker.key)
	}

	go func() {
		result <- followCGU(ctx, resource, initial.Name, options, watcher, tracker)

		close(result)
	}()

	return result, nil
}

// followCGU consumes watch events for name, reconnecting with options when necessary and updating tracker.
// It returns the final CGU result when the CGU finishes, monitoring fails, or ctx ends.
func followCGU(
	ctx context.Context, resource dynamic.ResourceInterface, name string, options metav1.ListOptions,
	watcher watch.Interface, tracker *policyTracker) cguWatchResult {
	return followCGUWithRetry(ctx, resource, name, options, watcher, tracker, cguWatchRetryInterval)
}

// followCGUWithRetry follows the watch and applies retryInterval before each reconnection attempt.
func followCGUWithRetry(
	ctx context.Context, resource dynamic.ResourceInterface, name string, options metav1.ListOptions,
	watcher watch.Interface, tracker *policyTracker, retryInterval time.Duration) cguWatchResult {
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

			watcher, result, done = resumeCGUWatch(ctx, resource, name, &options, tracker, retryInterval)
			if done {
				return result
			}

			continue
		}

		select {
		case <-ctx.Done():
			return tracker.fail(ctx.Err())
		case event, open := <-watcher.ResultChan():
			result, action := tracker.handleCGUWatchEvent(event, open, &options)

			switch action {
			case cguWatchContinue:
				continue
			case cguWatchReconnect:
				watcher.Stop()
				watcher = nil
			case cguWatchFinished:
				return result
			}
		}
	}
}

// resumeCGUWatch first retries from the last processed version and relists only when that version has expired.
func resumeCGUWatch(
	ctx context.Context, resource dynamic.ResourceInterface, name string, options *metav1.ListOptions,
	tracker *policyTracker, retryInterval time.Duration) (watch.Interface, cguWatchResult, bool) {
	if !waitForWatchRetry(ctx, retryInterval) {
		return nil, tracker.fail(ctx.Err()), true
	}

	relisted := false

	if tracker.needsRelist {
		result, done, ready := relistExpiredCGU(ctx, resource, name, options, tracker)
		if !ready {
			return nil, result, done
		}

		relisted = true
	}

	options.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
	options.AllowWatchBookmarks = true

	return openResumedCGUWatch(ctx, resource, name, options, tracker, relisted)
}

// relistExpiredCGU obtains a new boundary only after the previous watch history is unavailable.
func relistExpiredCGU(ctx context.Context, resource dynamic.ResourceInterface, name string,
	options *metav1.ListOptions, tracker *policyTracker) (cguWatchResult, bool, bool) {
	requestGapCheckpoint(tracker.monitor, tracker.key)

	requestCtx, cancel := context.WithTimeout(ctx, apiReadRequestTimeout)
	current, version, err := listCGUWatchSnapshot(requestCtx, resource, name)

	cancel()

	if err != nil {
		if isRetryableAPIError(err) && !apierrors.IsNotFound(err) &&
			!apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
			klog.Warningf("Cannot list CGU %s while reconnecting: %v", tracker.key, err)

			return cguWatchResult{}, false, false
		}

		return tracker.fail(fmt.Errorf("listing CGU for watch: %w", err)), true, false
	}

	options.ResourceVersion = version
	tracker.lastObjectVersion = current.GetResourceVersion()
	tracker.catchingUp = false
	tracker.catchUpVersion = ""
	tracker.needsRelist = false

	if result, done := tracker.observeObject(current.Object); done {
		return result, true, false
	}

	return cguWatchResult{}, false, true
}

// openResumedCGUWatch restarts a watch and establishes a replay boundary without advancing its cursor.
func openResumedCGUWatch(ctx context.Context, resource dynamic.ResourceInterface, name string,
	options *metav1.ListOptions, tracker *policyTracker, relisted bool) (watch.Interface, cguWatchResult, bool) {
	watcher, err := resource.Watch(ctx, *options)
	switch {
	case err != nil:
		if watcher != nil {
			watcher.Stop()
			watcher = nil
		}

		detail := describeCGUWatchError(err)
		tracker.monitor.notice(fmt.Sprintf("Cannot resume watch for CGU %s at resource version %q: %s",
			tracker.key, options.ResourceVersion, detail))

		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) {
			tracker.recordObservationGap("CGU watch cannot be resumed: " + detail)

			return nil, tracker.fail(fmt.Errorf("resuming CGU watch: %w", err)), true
		}

		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
			tracker.expireWatch("CGU watch history expired: " + detail)
		}
	case watcher == nil:
		return nil, tracker.fail(errors.New("resuming CGU watch returned no watcher")), true
	default:
		if !relisted {
			if err := tracker.setReplayBoundary(ctx, resource, name); err != nil {
				watcher.Stop()

				return nil, tracker.fail(err), true
			}
		}

		if relisted {
			tracker.disconnectedAt = time.Time{}
		}

		klog.Infof("Resumed watch for CGU %s at resource version %q", tracker.key, options.ResourceVersion)
	}

	return watcher, cguWatchResult{}, false
}

// setReplayBoundary uses a current object version only to identify replayed events; it never advances the watch cursor.
func (tracker *policyTracker) setReplayBoundary(
	ctx context.Context, resource dynamic.ResourceInterface, name string) error {
	tracker.catchingUp = true
	tracker.catchUpVersion = ""
	requestCtx, cancel := context.WithTimeout(ctx, apiReadRequestTimeout)
	current, _, err := listCGUWatchSnapshot(requestCtx, resource, name)

	cancel()

	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("checking CGU replay boundary: %w", err)
		}

		tracker.monitor.notice(fmt.Sprintf("Cannot determine CGU %s replay boundary: %v", tracker.key, err))

		return nil
	}

	if current.GetUID() != tracker.uid {
		return fmt.Errorf("CGU was replaced while being monitored")
	}

	tracker.catchUpVersion = current.GetResourceVersion()
	if tracker.catchUpVersion != "" && tracker.catchUpVersion == tracker.lastObjectVersion {
		tracker.catchingUp = false
	}

	return nil
}

// startDisconnection records the first detected interruption until watch history is resumed or relisted.
func (tracker *policyTracker) startDisconnection() {
	if tracker.disconnectedAt.IsZero() {
		tracker.disconnectedAt = time.Now().UTC()
	}
}

// expireWatch marks history as incomplete and requests a fresh list before the next watch.
func (tracker *policyTracker) expireWatch(reason string) {
	tracker.startDisconnection()
	tracker.observationGap = true
	tracker.needsRelist = true
	markPolicyObservationGapAt(tracker.monitor, tracker.key, reason, tracker.disconnectedAt)
}

// waitForWatchRetry waits for the watch retry interval and returns false if ctx ends first.
func waitForWatchRetry(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// observeObject decodes a CGU watch object, tracks its policy progress, and checks its terminal condition.
// It returns a final result and true when monitoring should stop, or an empty result and false otherwise.
func (tracker *policyTracker) observeObject(object map[string]interface{}) (cguWatchResult, bool) {
	current := &cguv1alpha1.ClusterGroupUpgrade{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object, current); err != nil {
		return tracker.fail(fmt.Errorf("decoding CGU status: %w", err)), true
	}

	if current.UID != tracker.uid {
		return tracker.fail(fmt.Errorf("CGU was replaced while being monitored")), true
	}

	available, err := validateRecordedCGUTargets(current, tracker.cluster)
	if err != nil {
		return tracker.fail(err), true
	}

	tracker.targetsVerified = tracker.targetsVerified || available
	tracker.logProgress(current)
	tracker.recordRemediationProgress(current)
	tracker.observePolicy(current)

	condition := meta.FindStatusCondition(current.Status.Conditions, "Succeeded")
	if condition == nil || condition.Status == metav1.ConditionUnknown {
		return cguWatchResult{}, false
	}

	if condition.Status == metav1.ConditionTrue && current.Status.Status.CompletedAt.IsZero() {
		return cguWatchResult{}, false
	}

	tracker.finishPolicies(current)

	result := cguWatchResult{CGU: tracker.key, Reason: condition.Reason, Message: condition.Message,
		targetsVerified: tracker.targetsVerified}
	if condition.Status == metav1.ConditionTrue {
		result.Status = "succeeded"
	} else {
		result.Status = "failed"
		result.Error = condition.Message
	}

	klog.Infof("CGU %s finished: %s (%s): %s", tracker.key, result.Status, result.Reason, result.Message)

	return result, true
}

// recordObservationGap marks policy history incomplete and forwards the gap to the observation monitors.
func (tracker *policyTracker) recordObservationGap(reason string) {
	tracker.observationGap = true
	if !tracker.disconnectedAt.IsZero() {
		markPolicyObservationGapAt(tracker.monitor, tracker.key, reason, tracker.disconnectedAt)
		tracker.disconnectedAt = time.Time{}

		return
	}

	markPolicyObservationGap(tracker.monitor, tracker.key, reason)
}

// recordRemediationProgress remembers evidence of remediation even if TALM later clears its batch status.
func (tracker *policyTracker) recordRemediationProgress(current *cguv1alpha1.ClusterGroupUpgrade) {
	progress := meta.FindStatusCondition(current.Status.Conditions, "Progressing")
	if (progress != nil && progress.Status == metav1.ConditionTrue) ||
		current.Status.Status.CurrentBatch > 0 || !current.Status.Status.CurrentBatchStartedAt.IsZero() ||
		len(current.Status.Status.CurrentBatchRemediationProgress) > 0 ||
		(!current.Status.Status.StartedAt.IsZero() && len(current.Status.RemediationPlan) > 0) {
		tracker.remediationSeen = true
	}
}

// allPoliciesAlreadyCompliant reports whether TALM explicitly completed the CGU without observed remediation or gaps.
// It accepts the known TALM completion message and requires completed status and an empty remediation plan.
func (tracker *policyTracker) allPoliciesAlreadyCompliant(current *cguv1alpha1.ClusterGroupUpgrade) bool {
	condition := meta.FindStatusCondition(current.Status.Conditions, "Succeeded")

	return current.Spec.Enable != nil && *current.Spec.Enable && condition != nil &&
		condition.Status == metav1.ConditionTrue && condition.Reason == "Completed" &&
		condition.Message == allClustersAlreadyCompliant && !current.Status.Status.CompletedAt.IsZero() &&
		len(current.Status.RemediationPlan) == 0 && !tracker.remediationSeen && !tracker.observationGap
}

// logProgress logs changes to the Validated and Progressing conditions of current and remembers the last message.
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

// observePolicy reads current's remediation progress for the tracked cluster and detects changes to the active policy.
// It queues an observation for the previous policy and calls the optional start callback for the new policy.
func (tracker *policyTracker) observePolicy(current *cguv1alpha1.ClusterGroupUpgrade) {
	var (
		next      string
		nextIndex *int
	)

	progress := current.Status.Status.CurrentBatchRemediationProgress[tracker.cluster]
	if progress != nil && progress.State == cguv1alpha1.InProgress && progress.PolicyIndex != nil {
		index := *progress.PolicyIndex
		if index >= 0 && index < len(current.Status.ManagedPoliciesForUpgrade) {
			next = current.Status.ManagedPoliciesForUpgrade[index].Name
			nextIndex = &index
		} else {
			tracker.monitor.notice(fmt.Sprintf("CGU %s has an invalid policy index %d for cluster %s",
				tracker.key, index, tracker.cluster))
			tracker.recordObservationGap(fmt.Sprintf("invalid policy index %d", index))
		}
	}

	if tracker.activeIndex != nil && !tracker.planChanged &&
		(!slices.Equal(tracker.activePlan, current.Status.ManagedPoliciesForUpgrade) ||
			!slices.Equal(tracker.policies, current.Spec.ManagedPolicies)) {
		tracker.planChanged = true
		klog.Warningf("CGU %s policy plan changed during monitoring; passed policies cannot be classified as skipped",
			tracker.key)
		tracker.recordObservationGap("CGU policy plan changed during monitoring")
	}

	if tracker.active != "" && next != tracker.active {
		tracker.reportPolicy(tracker.active)
		tracker.reportPassedPolicies(current, nextIndex)
	}

	if next != "" && next != tracker.active {
		klog.Infof("CGU %s is applying policy %q to cluster %q", tracker.key, next, tracker.cluster)

		if tracker.onPolicyStarted != nil {
			tracker.onPolicyStarted(next)
		}
	}

	tracker.active = next
	tracker.activeIndex = nextIndex
	tracker.activeBatch = current.Status.Status.CurrentBatch
	tracker.activePlan = append(tracker.activePlan[:0], current.Status.ManagedPoliciesForUpgrade...)
}

// reportPassedPolicies records policies passed between two observed indices when the plan is unchanged.
// An uninterrupted watch permits a skipped classification; after a gap their outcome remains unknown.
func (tracker *policyTracker) reportPassedPolicies(current *cguv1alpha1.ClusterGroupUpgrade, nextIndex *int) {
	if tracker.planChanged || tracker.activeIndex == nil || nextIndex == nil || *nextIndex <= *tracker.activeIndex+1 ||
		tracker.activeBatch != current.Status.Status.CurrentBatch ||
		!slices.Equal(tracker.policies, current.Spec.ManagedPolicies) ||
		!slices.Equal(tracker.activePlan, current.Status.ManagedPoliciesForUpgrade) ||
		tracker.activePlan[*tracker.activeIndex].Name != tracker.active || !uniquePolicyPlan(tracker.activePlan) {
		return
	}

	for _, policy := range tracker.activePlan[*tracker.activeIndex+1 : *nextIndex] {
		if tracker.reported[policy.Name] {
			continue
		}

		status, reason := "skipped", "TALM advanced past this policy without reporting it as active"
		if tracker.observationGap {
			status, reason = "unknown", "TALM advanced past this policy after a watch gap"
		}

		klog.Infof("CGU %s policy %q on spoke %q: %s (%s)", tracker.key, policy.Name, tracker.cluster, status, reason)
		tracker.monitor.enqueue(policyTransition{
			CGU: tracker.key, Policy: policy.Name, ObservedAt: time.Now().UTC(), Status: status, Reason: reason,
		})
		tracker.reported[policy.Name] = true
	}
}

// uniquePolicyPlan reports whether each policy name in plan identifies exactly one position.
func uniquePolicyPlan(plan []cguv1alpha1.ManagedPolicyForUpgrade) bool {
	seen := make(map[string]bool, len(plan))

	for _, policy := range plan {
		if policy.Name == "" || seen[policy.Name] {
			return false
		}

		seen[policy.Name] = true
	}

	return true
}

// reportPolicy queues one reboot observation for policy unless it was already reported.
func (tracker *policyTracker) reportPolicy(policy string) {
	if tracker.reported[policy] {
		klog.V(90).Infof("Policy %q for CGU %s was already reported", policy, tracker.key)

		return
	}

	tracker.reported[policy] = true
	klog.Infof("Observed policy transition for CGU %s policy %q on spoke %q", tracker.key, policy, tracker.cluster)

	transition := policyTransition{CGU: tracker.key, Policy: policy, ObservedAt: time.Now().UTC(), Status: "observed"}
	if tracker.catchingUp {
		transition.Uncertain = true
		transition.Reason = "policy transition was replayed after a watch interruption; snapshot timing is uncertain"
	}

	tracker.monitor.enqueue(transition)
}

// finishPolicies records the active policy and marks unobserved policies as skipped or unknown using current's status.
func (tracker *policyTracker) finishPolicies(current *cguv1alpha1.ClusterGroupUpgrade) {
	klog.V(90).Infof("Finalizing policy observations for CGU %s", tracker.key)

	if tracker.active != "" {
		tracker.reportPolicy(tracker.active)
	}

	compliant := make(map[string]bool, len(current.Status.ManagedPoliciesCompliantBeforeUpgrade))
	for _, name := range current.Status.ManagedPoliciesCompliantBeforeUpgrade {
		compliant[name] = true
	}

	forUpgrade := make(map[string]bool, len(current.Status.ManagedPoliciesForUpgrade))
	for _, policy := range current.Status.ManagedPoliciesForUpgrade {
		forUpgrade[policy.Name] = true
	}

	allCompliant := tracker.allPoliciesAlreadyCompliant(current)

	for _, name := range tracker.policies {
		if tracker.reported[name] {
			continue
		}

		status, reason := "unknown", "policy transition was not observed"

		switch {
		case tracker.observationGap && compliant[name] && forUpgrade[name]:
			reason = "watch gap with conflicting prior compliance and upgrade policy status"
		case compliant[name]:
			status, reason = "skipped", "policy was already compliant before the upgrade"
		case allCompliant && forUpgrade[name]:
			status, reason = "skipped", "TALM reports all clusters were already compliant before remediation"
		}

		if status == "skipped" {
			klog.Infof("Skipping already-compliant policy %q for CGU %s on spoke %q: %s",
				name, tracker.key, tracker.cluster, reason)
		} else {
			klog.Warningf("CGU %s policy %q observation on spoke %q is unknown: %s",
				tracker.key, name, tracker.cluster, reason)
		}

		tracker.monitor.enqueue(policyTransition{
			CGU: tracker.key, Policy: name, ObservedAt: time.Now().UTC(), Status: status, Reason: reason,
		})
		tracker.reported[name] = true
	}
}

// fail records remaining policies as unknown after a monitoring error and returns a failed CGU result for err.
func (tracker *policyTracker) fail(err error) cguWatchResult {
	klog.Warningf("Stopping CGU %s monitoring after an error: %v", tracker.key, err)

	if !tracker.disconnectedAt.IsZero() && !tracker.needsRelist {
		tracker.observationGap = true
		markPolicyObservationGapAt(tracker.monitor, tracker.key,
			"CGU watch continuity was not recovered", tracker.disconnectedAt)
		tracker.disconnectedAt = time.Time{}
	}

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
