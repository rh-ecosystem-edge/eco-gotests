// Package scalecycle implements the worker scale-in/scale-out cycle mechanics of the
// ZTP firmware scenarios, following the officially documented flow
// (ztp-deleting-node-using-siteconfig.adoc) plus the required live interventions
// observed during the CNF-24975 manual campaign:
//
//   - the BMAC Agent cleanup verification (the docs promise the Agent is deleted
//     automatically when the annotated BMH is pruned; the manual agent deletion is
//     kept only as a timed fallback)
//   - read-only verification of the inspection skip rendered onto the fresh BMH
//   - the stuck PreprovisioningImage finalizer left behind by the scale-in
//   - the per-node InfraEnv cleanup
package scalecycle

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/assisted"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	assistedv1beta1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/assisted/api/v1beta1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WaitForBMHDeleted waits until the BMH object is gone from the hub.
func WaitForBMHDeleted(
	apiClient *clients.Settings, name, nsname string, timeout time.Duration,
) error {
	if err := apiClient.AttachScheme(bmhv1alpha1.AddToScheme); err != nil {
		return fmt.Errorf("register BareMetalHost API: %w", err)
	}

	return waitForBMHDeleted(apiClient.Client, client.ObjectKey{Namespace: nsname, Name: name}, timeout)
}

func waitForBMHDeleted(apiClient client.Reader, key client.ObjectKey, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(context.Background(), tsparams.BMHAppearPollInterval, timeout, true,
		func(ctx context.Context) (bool, error) {
			// bmh.Pull uses Exists and does not preserve the underlying read error.
			err := apiClient.Get(ctx, key, &bmhv1alpha1.BareMetalHost{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}

			return false, err
		})
	if err != nil {
		return fmt.Errorf("could not confirm deletion of BMH %s: %w", key, err)
	}

	return nil
}

// WaitForInspectionSkip verifies the annotation as rendered, without modifying the host.
func WaitForInspectionSkip(
	apiClient *clients.Settings, name, nsname string, oldUID types.UID, timeout time.Duration,
) error {
	if err := apiClient.AttachScheme(bmhv1alpha1.AddToScheme); err != nil {
		return fmt.Errorf("register BareMetalHost API: %w", err)
	}

	return waitForInspectionSkip(apiClient.Client, client.ObjectKey{Namespace: nsname, Name: name}, oldUID, timeout)
}

func waitForInspectionSkip(
	apiClient client.Reader, key client.ObjectKey, oldUID types.UID, timeout time.Duration,
) error {
	poll := func(ctx context.Context) (bool, error) {
		host := &bmhv1alpha1.BareMetalHost{}
		if err := apiClient.Get(ctx, key, host); err != nil {
			return false, client.IgnoreNotFound(err)
		}

		if host.UID == oldUID || host.DeletionTimestamp != nil {
			return false, nil
		}

		if host.Annotations[tsparams.InspectSkipAnnotation] != tsparams.InspectSkipAnnotationValue {
			return false, fmt.Errorf("fresh BMH %s did not render %s=disabled", key, tsparams.InspectSkipAnnotation)
		}

		return true, nil
	}

	err := wait.PollUntilContextTimeout(context.Background(), tsparams.BMHAppearPollInterval, timeout, true, poll)
	if err != nil {
		return fmt.Errorf("verify inspection skip on BMH %s: %w", key, err)
	}

	return nil
}

// ErrAgentStillPresent means a successful read found an Agent until the wait expired.
var ErrAgentStillPresent = errors.New("worker Agent still present")

// WaitForAgentDeleted polls until no Agent CR labeled with the worker's BMH remains on
// the hub. With the documented scale-in sequence (annotate -> verify on the live BMH ->
// prune) BMAC deletes the Agent automatically once the annotated BMH is deleted - this
// wait verifies exactly the docs' promise. On timeout it returns the outstanding
// Agent's UID together with ErrAgentStillPresent, so the caller's fallback deletes the
// same object it observed and never a replacement that appeared in between.
func WaitForAgentDeleted(
	apiClient *clients.Settings, bmhName, nsname string, timeout time.Duration,
) (types.UID, error) {
	deadline := time.Now().Add(timeout)

	for {
		agents, err := assisted.ListAgents(apiClient,
			client.InNamespace(nsname),
			client.MatchingLabels{tsparams.AgentBMHLabel: bmhName})
		if err != nil {
			return "", fmt.Errorf("failed to list agents labeled with BMH %s: %w", bmhName, err)
		}

		if len(agents) == 0 {
			klog.V(4).Infof("no agent labeled with BMH %s/%s remains (BMAC cleanup verified)",
				nsname, bmhName)

			return "", nil
		}

		if len(agents) != 1 {
			return "", fmt.Errorf("expected at most one Agent for BMH %s/%s, found %d", nsname, bmhName, len(agents))
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return agents[0].Definition.UID,
				fmt.Errorf("%w for BMH %s/%s after %s", ErrAgentStillPresent, nsname, bmhName, timeout)
		}

		time.Sleep(min(remaining, tsparams.BMHAppearPollInterval))
	}
}

// DeleteAgentByBMHLabel deletes the leftover Agent CR observed by WaitForAgentDeleted,
// identified by its UID. If the observed Agent already disappeared (the timeout's
// cleanup goal achieved by other means), deletion succeeds; if a different Agent now
// carries the BMH label, the replacement is left alone and reported.
func DeleteAgentByBMHLabel(apiClient *clients.Settings, bmhName, nsname string, observed types.UID) error {
	agents, err := assisted.ListAgents(apiClient,
		client.InNamespace(nsname),
		client.MatchingLabels{tsparams.AgentBMHLabel: bmhName})
	if err != nil {
		return fmt.Errorf("failed to list agents labeled with BMH %s: %w", bmhName, err)
	}

	if len(agents) == 0 {
		klog.V(4).Infof("the observed agent for BMH %s/%s is already gone (nothing to delete)", nsname, bmhName)

		return nil
	}

	if len(agents) != 1 {
		return fmt.Errorf("refusing to delete any of %d Agents for BMH %s/%s", len(agents), nsname, bmhName)
	}

	agent := agents[0].Definition
	confirmed := agent.Labels[tsparams.AgentBMHLabel] == bmhName && agent.Namespace == nsname &&
		agent.UID != "" && agent.ResourceVersion != "" && (observed == "" || agent.UID == observed)

	if !confirmed {
		return fmt.Errorf(
			"the Agent observed for BMH %s/%s is gone; Agent %s has the label now - leaving the replacement alone",
			nsname, bmhName, agent.Name)
	}

	klog.V(4).Infof("deleting leftover agent %s (BMH %s)", agent.Name, bmhName)

	if err := apiClient.Delete(context.Background(), agent, client.Preconditions{
		UID: &agent.UID, ResourceVersion: &agent.ResourceVersion,
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete agent %s: %w", agent.Name, err)
	}

	return nil
}

// InfraEnvUID records the target's original per-worker InfraEnv before pruning.
func InfraEnvUID(apiClient *clients.Settings, name, nsname string) (types.UID, error) {
	if err := apiClient.AttachScheme(assistedv1beta1.AddToScheme); err != nil {
		return "", err
	}

	env := &assistedv1beta1.InfraEnv{}
	err := apiClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: nsname}, env)

	return env.UID, client.IgnoreNotFound(err)
}

// WaitForInfraEnvPruned gives SiteConfig a full reconciliation window. Only a
// successful read of the original UID throughout that window permits fallback.
func WaitForInfraEnvPruned(
	apiClient client.Client, key client.ObjectKey, original types.UID, timeout time.Duration,
) error {
	fallbackAfter := time.Now().Add(timeout)
	deleteRequested := false
	poll := func(ctx context.Context) (bool, error) {
		env := &assistedv1beta1.InfraEnv{}

		err := apiClient.Get(ctx, key, env)
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		if err != nil {
			return false, fmt.Errorf("read InfraEnv %s: %w", key, err)
		}

		if original == "" || env.UID != original {
			return false, fmt.Errorf("unexpected InfraEnv UID %s for %s; expected %s", env.UID, key, original)
		}

		if !deleteRequested && env.DeletionTimestamp == nil && !time.Now().Before(fallbackAfter) {
			klog.Infof("SiteConfig did not prune InfraEnv %s; deleting original UID %s", key, original)

			err := apiClient.Delete(ctx, env, client.Preconditions{UID: &original})
			if client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("delete original InfraEnv %s: %w", key, err)
			}

			deleteRequested = true
		}

		return false, nil
	}
	// Allow another reconciliation window for finalizers after fallback deletion.
	return wait.PollUntilContextTimeout(context.Background(), tsparams.BMHAppearPollInterval, 2*timeout, true, poll)
}

// Allow one normal BMO requeue before intervening on an image still being deleted.
const imageDeletionGrace = 5 * time.Minute

// FixStuckPreprovisioningImage releases only the Metal3 image finalizer on an image
// left deleting by the confirmed, now-deleted BareMetalHost. A replacement is untouched.
func FixStuckPreprovisioningImage(apiClient *clients.Settings, name, nsname string, oldHostUID types.UID) error {
	if oldHostUID == "" {
		return fmt.Errorf("missing UID of the deleted BareMetalHost %s/%s", nsname, name)
	}

	if err := apiClient.AttachScheme(bmhv1alpha1.AddToScheme); err != nil {
		return err
	}

	key := client.ObjectKey{Namespace: nsname, Name: name}

	poll := func(ctx context.Context) (bool, error) {
		return releaseOldImage(ctx, apiClient.Client, key, oldHostUID)
	}

	err := wait.PollUntilContextTimeout(
		context.Background(), tsparams.BMHAppearPollInterval, imageDeletionGrace+time.Minute, true, poll)
	if err != nil {
		return fmt.Errorf("check stale PreprovisioningImage %s: %w", key, err)
	}

	return nil
}

func releaseOldImage(
	ctx context.Context, apiClient client.Client, key client.ObjectKey, oldHostUID types.UID,
) (bool, error) {
	image := &bmhv1alpha1.PreprovisioningImage{}
	if err := apiClient.Get(ctx, key, image); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}

	ownedByOldHost := slices.ContainsFunc(image.OwnerReferences, func(ref metav1.OwnerReference) bool {
		return ref.APIVersion == bmhv1alpha1.GroupVersion.String() && ref.Kind == "BareMetalHost" &&
			ref.Name == key.Name && ref.UID == oldHostUID
	})

	index := slices.Index(image.Finalizers, bmhv1alpha1.PreprovisioningImageFinalizer)
	if !ownedByOldHost || image.DeletionTimestamp.IsZero() || index < 0 {
		return true, nil
	}

	if time.Since(image.DeletionTimestamp.Time) < imageDeletionGrace {
		return false, nil
	}

	updated := image.DeepCopy()
	updated.Finalizers = slices.Delete(updated.Finalizers, index, index+1)
	patch := client.MergeFromWithOptions(image, client.MergeFromWithOptimisticLock{})

	err := apiClient.Patch(ctx, updated, patch)
	if apierrors.IsConflict(err) {
		return false, nil // Recheck the owner and deletion state on a fresh read.
	}

	return err == nil || apierrors.IsNotFound(err), client.IgnoreNotFound(err)
}
