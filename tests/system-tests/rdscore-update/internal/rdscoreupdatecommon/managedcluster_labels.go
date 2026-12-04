package rdscoreupdatecommon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	managedClusterLabelRetryInterval = 5 * time.Second
	managedClusterLabelRetryTimeout  = 2 * time.Minute
)

// LabelChanges contains label values to set and label keys to remove.
type LabelChanges struct {
	Set    map[string]string
	Remove []string
}

// SetManagedClusterLabels adds or updates labels on the named ManagedCluster through hubClient.
// It returns an error if validation or the update fails.
func SetManagedClusterLabels(
	ctx context.Context, hubClient *clients.Settings, clusterName string, labels map[string]string) error {
	return UpdateManagedClusterLabels(ctx, hubClient, clusterName, LabelChanges{Set: labels})
}

// RemoveManagedClusterLabels removes label keys from the named ManagedCluster through hubClient.
// Missing keys are ignored; validation or update failures are returned as errors.
func RemoveManagedClusterLabels(
	ctx context.Context, hubClient *clients.Settings, clusterName string, keys []string) error {
	return UpdateManagedClusterLabels(ctx, hubClient, clusterName, LabelChanges{Remove: keys})
}

// UpdateManagedClusterLabels applies label additions, updates, and removals in a single optimistic-locking patch.
// Transient errors and conflicts are retried for up to two minutes or until ctx is canceled, whichever occurs first.
// Empty changes succeed without querying the cluster. Label values may be empty, but keys may not appear in both lists.
// It requires a valid context, hub client, and cluster name, and returns a validation or update error if unsuccessful.
func UpdateManagedClusterLabels(
	ctx context.Context, hubClient *clients.Settings, clusterName string, changes LabelChanges) error {
	return updateManagedClusterLabels(
		ctx, hubClient, clusterName, changes, managedClusterLabelRetryInterval, managedClusterLabelRetryTimeout)
}

// updateManagedClusterLabels validates and applies changes to clusterName through hubClient with retries.
// It returns an error when validation, an API operation, or the retry deadline fails.
func updateManagedClusterLabels(
	ctx context.Context, hubClient *clients.Settings, clusterName string, changes LabelChanges,
	interval, timeout time.Duration) error {
	if err := validateManagedClusterLabelUpdate(ctx, hubClient, clusterName, changes); err != nil {
		return err
	}

	if len(changes.Set) == 0 && len(changes.Remove) == 0 {
		klog.Infof("No label changes requested for ManagedCluster %q", clusterName)

		return nil
	}

	builder := ocm.NewManagedClusterBuilder(hubClient, clusterName)
	if err := builder.GetError(); err != nil {
		klog.Warningf("Failed to initialize ManagedCluster %q for label updates: %v", clusterName, err)

		return fmt.Errorf("failed to initialize ManagedCluster %q: %w", clusterName, err)
	}

	klog.Infof("Updating labels on ManagedCluster %q: set keys %v, remove keys %v; retry interval %s, timeout %s",
		clusterName, sortedLabelKeys(changes.Set), changes.Remove, interval, timeout)

	var (
		lastRetryableErr error
		attempts         int
		started          = time.Now()
	)

	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(attemptCtx context.Context) (bool, error) {
		if err := attemptCtx.Err(); err != nil {
			return false, err
		}

		attempts++
		klog.V(90).Infof("Starting label update attempt %d for ManagedCluster %q", attempts, clusterName)

		changed, err := patchManagedClusterLabels(attemptCtx, builder, changes)
		if err == nil {
			if changed {
				klog.Infof("Updated labels on ManagedCluster %q after %d attempt(s) in %s",
					clusterName, attempts, time.Since(started))
			} else {
				klog.Infof("ManagedCluster %q already has the requested labels after %d attempt(s) in %s",
					clusterName, attempts, time.Since(started))
			}

			return true, nil
		}

		if attemptCtx.Err() != nil {
			return false, attemptCtx.Err()
		}

		if !isRetryableAPIError(err) {
			klog.V(90).Infof("Non-retryable error on label update attempt %d for ManagedCluster %q: %v",
				attempts, clusterName, err)

			return false, err
		}

		lastRetryableErr = err
		klog.Warningf("Label update attempt %d for ManagedCluster %q failed; retry interval %s: %v",
			attempts, clusterName, interval, err)

		return false, nil
	})
	if err != nil {
		if lastRetryableErr != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			err = fmt.Errorf("%w; last retryable error: %w", err, lastRetryableErr)
		}

		klog.Warningf("Failed to update labels on ManagedCluster %q after %d attempt(s) in %s: %v",
			clusterName, attempts, time.Since(started), err)

		return fmt.Errorf("failed to update labels on ManagedCluster %q: %w", clusterName, err)
	}

	return nil
}

// validateManagedClusterLabelUpdate checks the context, hub client, cluster name, and requested label changes.
// It returns an error if an input is invalid or the context has already ended.
func validateManagedClusterLabelUpdate(
	ctx context.Context, hubClient *clients.Settings, clusterName string, changes LabelChanges) error {
	klog.V(90).Infof("Checking label update inputs for ManagedCluster %q: %d keys to set, %d to remove",
		clusterName, len(changes.Set), len(changes.Remove))

	if ctx == nil {
		return fmt.Errorf("cannot update ManagedCluster labels: context is nil")
	}

	if hubClient == nil || hubClient.Client == nil {
		return fmt.Errorf("cannot update ManagedCluster labels: hub client is nil")
	}

	if problems := validation.IsDNS1123Subdomain(clusterName); len(problems) > 0 {
		return fmt.Errorf("invalid ManagedCluster name %q: %s", clusterName, strings.Join(problems, "; "))
	}

	if err := validateLabelChanges(changes); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cannot update labels on ManagedCluster %q: %w", clusterName, err)
	}

	return nil
}

// validateLabelChanges checks Kubernetes label keys and values and rejects keys requested for both setting and removal.
// It returns the first validation error, or nil for valid changes.
func validateLabelChanges(changes LabelChanges) error {
	klog.V(90).Infof("Validating %d label keys to set and %d label keys to remove", len(changes.Set), len(changes.Remove))

	for _, key := range sortedLabelKeys(changes.Set) {
		if problems := content.IsLabelKey(key); len(problems) > 0 {
			return fmt.Errorf("invalid label key %q: %s", key, strings.Join(problems, "; "))
		}

		if problems := content.IsLabelValue(changes.Set[key]); len(problems) > 0 {
			return fmt.Errorf("invalid value for label %q: %s", key, strings.Join(problems, "; "))
		}
	}

	for _, key := range changes.Remove {
		if problems := content.IsLabelKey(key); len(problems) > 0 {
			return fmt.Errorf("invalid label key %q: %s", key, strings.Join(problems, "; "))
		}

		if _, exists := changes.Set[key]; exists {
			return fmt.Errorf("label %q cannot be both set and removed", key)
		}
	}

	return nil
}

// sortedLabelKeys returns the keys of labels in alphabetical order.
func sortedLabelKeys(labels map[string]string) []string {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}

// patchManagedClusterLabels reads the ManagedCluster identified by builder and applies changes with optimistic locking.
// It returns whether a patch was applied and any read or patch error.
func patchManagedClusterLabels(
	ctx context.Context, builder *ocm.ManagedClusterBuilder, changes LabelChanges) (bool, error) {
	cluster := builder.GetDefinition().DeepCopy()
	klog.V(90).Infof("Fetching ManagedCluster %q before updating labels", cluster.Name)

	if err := builder.GetClient().Get(ctx, client.ObjectKey{Name: cluster.Name}, cluster); err != nil {
		return false, fmt.Errorf("failed to get ManagedCluster: %w", err)
	}

	original := cluster.DeepCopy()
	labels := cluster.GetLabels()
	changed := false

	klog.V(90).Infof("Fetched ManagedCluster %q with resource version %q and %d labels",
		cluster.Name, cluster.ResourceVersion, len(labels))

	if labels == nil && len(changes.Set) > 0 {
		labels = make(map[string]string)
	}

	for key, value := range changes.Set {
		if current, exists := labels[key]; !exists || current != value {
			labels[key] = value
			changed = true
		}
	}

	for _, key := range changes.Remove {
		if _, exists := labels[key]; exists {
			delete(labels, key)

			changed = true
		}
	}

	if !changed {
		return false, nil
	}

	cluster.SetLabels(labels)

	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})

	klog.V(90).Infof("Patching labels on ManagedCluster %q with resource version %q",
		cluster.Name, cluster.ResourceVersion)

	if err := builder.GetClient().Patch(ctx, cluster, patch); err != nil {
		return false, fmt.Errorf("failed to patch ManagedCluster labels: %w", err)
	}

	return true, nil
}

// isRetryableAPIError reports whether err represents a conflict, temporary API failure, or transient network error.
func isRetryableAPIError(err error) bool {
	if apierrors.IsConflict(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) {
		return true
	}

	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code

		return code >= 500 && code < 600
	}

	if utilnet.IsProbableEOF(err) || utilnet.IsHTTP2ConnectionLost(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsTemporary {
		return true
	}

	var networkErr net.Error

	return errors.As(err, &networkErr) && networkErr.Timeout()
}
