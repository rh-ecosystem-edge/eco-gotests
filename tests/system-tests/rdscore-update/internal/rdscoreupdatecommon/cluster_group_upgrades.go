package rdscoreupdatecommon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	cguRetryInterval = 5 * time.Second
	cguRetryTimeout  = 2 * time.Minute
)

var (
	errCGURequiresRevalidation = errors.New("CGU identity or spec changed after validation")
	errCGUEnableNotApplied     = errors.New("CGU enable patch was rejected")
)

type cguCandidateValidator func(
	context.Context, *cguv1alpha1.ClusterGroupUpgrade, *cguv1alpha1.ClusterGroupUpgrade) error

// ApplyClusterGroupUpgrade creates a CGU or updates configured fields on an existing disabled CGU.
// Unspecified fields are preserved, except that configured cluster targeting replaces all existing selectors.
// It requires a context, hub client, and valid upgrade configuration; it retries transient errors and returns
// the final error if validation, an API operation, or the retry deadline fails.
func ApplyClusterGroupUpgrade(
	ctx context.Context, hubClient *clients.Settings, upgrade rdscoreupdateconfig.Upgrade) error {
	return applyClusterGroupUpgrade(ctx, hubClient, upgrade, cguRetryInterval, cguRetryTimeout)
}

// applyClusterGroupUpgrade validates and applies an upgrade through hubClient using the supplied retry settings.
// It returns the operation error, including the last retryable error when retries expire or the context ends.
func applyClusterGroupUpgrade(
	ctx context.Context, hubClient *clients.Settings, upgrade rdscoreupdateconfig.Upgrade,
	interval, timeout time.Duration) error {
	return applyClusterGroupUpgradeValidated(ctx, hubClient, upgrade, interval, timeout, nil)
}

// applyClusterGroupUpgradeValidated applies upgrade and validates each proposed object immediately before writing it.
// A nil validator preserves the general apply behavior; API conflicts and transient errors are retried.
func applyClusterGroupUpgradeValidated(
	ctx context.Context, hubClient *clients.Settings, upgrade rdscoreupdateconfig.Upgrade,
	interval, timeout time.Duration, validate cguCandidateValidator) error {
	klog.V(90).Infof("Validating inputs for ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name)

	if ctx == nil {
		return fmt.Errorf("cannot apply ClusterGroupUpgrade: context is nil")
	}

	if hubClient == nil || hubClient.Client == nil {
		return fmt.Errorf("cannot apply ClusterGroupUpgrade: hub client is nil")
	}

	if err := upgrade.Validate(); err != nil {
		return fmt.Errorf("invalid ClusterGroupUpgrade %q/%q: %w", upgrade.Namespace, upgrade.Name, err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cannot apply ClusterGroupUpgrade %q/%q: %w", upgrade.Namespace, upgrade.Name, err)
	}

	builder, err := newConfiguredCGUBuilder(hubClient, upgrade)
	if err != nil {
		return err
	}

	klog.Infof("Applying ClusterGroupUpgrade %q/%q; retry interval %s, timeout %s",
		upgrade.Namespace, upgrade.Name, interval, timeout)

	var (
		lastRetryableErr error
		attempts         int
		started          = time.Now()
	)

	err = wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(attemptCtx context.Context) (bool, error) {
		if err := attemptCtx.Err(); err != nil {
			return false, err
		}

		attempts++

		klog.V(90).Infof("Starting apply attempt %d for ClusterGroupUpgrade %s/%s",
			attempts, upgrade.Namespace, upgrade.Name)

		operation, err := applyCGUOnce(attemptCtx, builder, upgrade, validate)
		if err == nil {
			klog.Infof("ClusterGroupUpgrade %q/%q %s after %d attempt(s) in %s",
				upgrade.Namespace, upgrade.Name, operation, attempts, time.Since(started))

			return true, nil
		}

		if attemptCtx.Err() != nil {
			return false, attemptCtx.Err()
		}

		if !apierrors.IsAlreadyExists(err) && !isRetryableAPIError(err) {
			return false, err
		}

		lastRetryableErr = err
		klog.Warningf("ClusterGroupUpgrade %q/%q attempt %d failed; retry interval %s: %v",
			upgrade.Namespace, upgrade.Name, attempts, interval, err)

		return false, nil
	})
	if err != nil {
		if lastRetryableErr != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			err = fmt.Errorf("%w; last retryable error: %w", err, lastRetryableErr)
		}

		klog.Warningf("Failed to apply ClusterGroupUpgrade %q/%q after %d attempt(s) in %s: %v",
			upgrade.Namespace, upgrade.Name, attempts, time.Since(started), err)

		return fmt.Errorf("failed to apply ClusterGroupUpgrade %q/%q: %w", upgrade.Namespace, upgrade.Name, err)
	}

	return nil
}

// newConfiguredCGUBuilder builds a CGU definition from upgrade using hubClient.
// It returns the configured builder or an error if the builder or upgrade fields are invalid.
func newConfiguredCGUBuilder(
	hubClient *clients.Settings, upgrade rdscoreupdateconfig.Upgrade) (*cgu.CguBuilder, error) {
	maxConcurrency := upgrade.MaxConcurrency
	if maxConcurrency == 0 {
		maxConcurrency = 1
	}

	klog.V(90).Infof("Preparing CGU builder for %s/%s with max concurrency %d",
		upgrade.Namespace, upgrade.Name, maxConcurrency)

	builder := cgu.NewCguBuilder(hubClient, upgrade.Name, upgrade.Namespace, maxConcurrency)
	for _, cluster := range upgrade.Clusters {
		builder.WithCluster(cluster)
	}

	for _, policy := range upgrade.ManagedPolicies {
		builder.WithManagedPolicy(policy)
	}

	if err := builder.GetError(); err != nil {
		return nil, fmt.Errorf("failed to initialize ClusterGroupUpgrade %q/%q: %w", upgrade.Namespace, upgrade.Name, err)
	}

	if err := applyCGUFields(builder.GetDefinition(), upgrade); err != nil {
		return nil, fmt.Errorf("failed to configure ClusterGroupUpgrade %q/%q: %w", upgrade.Namespace, upgrade.Name, err)
	}

	return builder, nil
}

// applyCGUOnce creates the configured CGU or patches its disabled existing definition through builder.
// It returns a description of the operation or an error; a new CGU requires targets and managed policies.
func applyCGUOnce(
	ctx context.Context, builder *cgu.CguBuilder, upgrade rdscoreupdateconfig.Upgrade,
	validate cguCandidateValidator) (string, error) {
	key := client.ObjectKey{Name: upgrade.Name, Namespace: upgrade.Namespace}
	current := &cguv1alpha1.ClusterGroupUpgrade{}

	klog.V(90).Infof("Fetching ClusterGroupUpgrade %q/%q", upgrade.Namespace, upgrade.Name)

	err := builder.GetClient().Get(ctx, key, current)
	if apierrors.IsNotFound(err) {
		klog.Infof("ClusterGroupUpgrade %s does not exist; preparing to create it", key)

		if len(upgrade.Clusters) == 0 && len(upgrade.ClusterLabelSelectors) == 0 {
			return "", fmt.Errorf("a new CGU requires at least one cluster or cluster label selector")
		}

		if len(upgrade.ManagedPolicies) == 0 {
			return "", fmt.Errorf("a new CGU requires at least one managed policy")
		}

		proposed := builder.GetDefinition().DeepCopy()
		if validate != nil {
			if err := validate(ctx, nil, proposed); err != nil {
				return "", fmt.Errorf("invalid proposed CGU: %w", err)
			}
		}

		if err := builder.GetClient().Create(ctx, proposed); err != nil {
			return "", fmt.Errorf("failed to create CGU: %w", err)
		}

		return "created", nil
	}

	if err != nil {
		return "", fmt.Errorf("failed to get CGU: %w", err)
	}

	updated := current.DeepCopy()
	if err := applyCGUFields(updated, upgrade); err != nil {
		return "", fmt.Errorf("failed to configure CGU: %w", err)
	}

	if validate != nil {
		if err := validate(ctx, current, updated); err != nil {
			return "", fmt.Errorf("invalid proposed CGU: %w", err)
		}
	}

	changed, err := cguSpecChanged(current, updated)
	if err != nil {
		return "", err
	}

	if !changed {
		klog.V(90).Infof("ClusterGroupUpgrade %s already matches the configured fields", key)

		return "already matches the requested fields", nil
	}

	if current.Spec.Enable == nil || *current.Spec.Enable {
		return "", fmt.Errorf("cannot modify an enabled CGU; TALM does not apply spec changes after it starts")
	}

	klog.V(90).Infof("Patching ClusterGroupUpgrade %q/%q with resource version %q",
		upgrade.Namespace, upgrade.Name, current.ResourceVersion)

	patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
	if err := builder.GetClient().Patch(ctx, updated, patch); err != nil {
		return "", fmt.Errorf("failed to patch CGU: %w", err)
	}

	return "updated", nil
}

// cguSpecChanged compares the serialized specs of two CGUs and returns whether they differ or a serialization error.
func cguSpecChanged(current, updated *cguv1alpha1.ClusterGroupUpgrade) (bool, error) {
	klog.V(90).Infof("Comparing configured fields for CGU %s/%s", current.Namespace, current.Name)

	currentSpec, err := json.Marshal(current.Spec)
	if err != nil {
		return false, fmt.Errorf("failed to encode current CGU spec: %w", err)
	}

	updatedSpec, err := json.Marshal(updated.Spec)
	if err != nil {
		return false, fmt.Errorf("failed to encode requested CGU spec: %w", err)
	}

	return !bytes.Equal(currentSpec, updatedSpec), nil
}

// enableValidatedCGU enables only the CGU whose identity and spec were validated by the workflow.
// It retries transient failures and accepts an already enabled matching CGU after an uncertain patch result.
func enableValidatedCGU(
	ctx context.Context, hub *clients.Settings, validated *cguv1alpha1.ClusterGroupUpgrade, clusterName string) error {
	key := client.ObjectKeyFromObject(validated)

	var uncertainAttempt bool

	return retryAPIReadWithTiming(ctx, fmt.Sprintf("enabling validated CGU %s", key),
		cguRetryInterval, cguRetryTimeout, apiReadRequestTimeout, func(requestCtx context.Context) error {
			return enableValidatedCGUOnce(requestCtx, hub, validated, &uncertainAttempt, clusterName)
		})
}

// enableValidatedCGUOnce checks the validated snapshot before an optimistic enable patch.
// It returns a revalidation error for a changed snapshot or an error if an uncertain patch cannot be reconciled.
func enableValidatedCGUOnce(
	ctx context.Context, hub *clients.Settings, validated *cguv1alpha1.ClusterGroupUpgrade,
	uncertainAttempt *bool, clusterName string) error {
	key := client.ObjectKeyFromObject(validated)

	current, err := getWorkflowCGUOnce(ctx, hub, key)
	if apierrors.IsNotFound(err) {
		return changedValidatedCGU(key, *uncertainAttempt)
	}

	if err != nil {
		return err
	}

	enabled := current.Spec.Enable != nil && *current.Spec.Enable

	expected := validated.DeepCopy()
	if enabled {
		expected.Spec.Enable = &enabled
	}

	changed, err := cguSpecChanged(current, expected)
	if err != nil {
		return err
	}

	if current.UID != validated.UID || changed || (enabled && !*uncertainAttempt) {
		return changedValidatedCGU(key, *uncertainAttempt)
	}

	if enabled {
		if err := validateEnabledCGUTargets(ctx, hub, current, clusterName); err != nil &&
			!errors.Is(err, errCGUTargetEvidencePending) {
			return fmt.Errorf("target validation failed after an enable request with an uncertain outcome: %w", err)
		}

		klog.Infof("Confirmed an earlier enable attempt succeeded for CGU %s", key)

		return nil
	}

	if err := validateCGUTargetsOnHub(ctx, hub, current, clusterName); err != nil {
		if *uncertainAttempt {
			return fmt.Errorf("target validation failed after an enable request with an uncertain outcome: %w", err)
		}

		return fmt.Errorf("checking CGU targets immediately before enablement: %w", err)
	}

	if err := validateCGUNotStarted(current); err != nil {
		return err
	}

	updated := current.DeepCopy()
	enabled = true
	updated.Spec.Enable = &enabled
	patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})

	klog.V(90).Infof("Enabling validated CGU %s at resource version %q", key, current.ResourceVersion)

	if err := hub.Client.Patch(ctx, updated, patch); err != nil {
		if apierrors.IsForbidden(err) && !*uncertainAttempt {
			return fmt.Errorf("%w for %s: %w", errCGUEnableNotApplied, key, err)
		}

		if isRetryableAPIError(err) && !apierrors.IsConflict(err) {
			*uncertainAttempt = true
		}

		return fmt.Errorf("patching validated CGU %s: %w", key, err)
	}

	klog.Infof("Enabled validated CGU %s", key)

	return nil
}

// changedValidatedCGU reports stale validation or an unknown result after an ambiguous enable request.
func changedValidatedCGU(key client.ObjectKey, uncertainAttempt bool) error {
	if uncertainAttempt {
		return fmt.Errorf("CGU %s changed after an enable request with an unknown outcome", key)
	}

	return fmt.Errorf("CGU %s: %w", key, errCGURequiresRevalidation)
}
