package rdscoreupdatecommon

import (
	"maps"
	"slices"

	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// applyCGUFields copies the supplied upgrade fields into target, preserving unspecified fields.
// It replaces existing cluster selectors when targeting is supplied and returns an error for an invalid timeout.
func applyCGUFields(target *cguv1alpha1.ClusterGroupUpgrade, upgrade rdscoreupdateconfig.Upgrade) error {
	klog.V(90).Infof("Applying CGU fields to %s/%s: %d clusters, %d selectors, %d policies, %d blockers",
		target.Namespace, target.Name, len(upgrade.Clusters), len(upgrade.ClusterLabelSelectors),
		len(upgrade.ManagedPolicies), len(upgrade.BlockingCRs))

	if err := validatePolicyBasedCGU(target); err != nil {
		return err
	}

	if upgrade.Enable != nil {
		enabled := *upgrade.Enable
		target.Spec.Enable = &enabled
	}

	if upgrade.Clusters != nil || upgrade.ClusterLabelSelectors != nil {
		target.Spec.Clusters = slices.Clone(upgrade.Clusters)
		target.Spec.ClusterLabelSelectors = nil

		//nolint:staticcheck // Replace legacy selectors when an explicit target selection is supplied.
		target.Spec.ClusterSelector = nil

		if upgrade.ClusterLabelSelectors != nil {
			target.Spec.ClusterLabelSelectors = make([]metav1.LabelSelector, 0, len(upgrade.ClusterLabelSelectors))
			for _, selector := range upgrade.ClusterLabelSelectors {
				target.Spec.ClusterLabelSelectors = append(target.Spec.ClusterLabelSelectors, selector.KubernetesSelector())
			}
		}
	}

	if upgrade.ManagedPolicies != nil {
		target.Spec.ManagedPolicies = slices.Clone(upgrade.ManagedPolicies)
	}

	if upgrade.BlockingCRs != nil {
		target.Spec.BlockingCRs = make([]cguv1alpha1.BlockingCR, 0, len(upgrade.BlockingCRs))
		for _, reference := range upgrade.BlockingCRs {
			target.Spec.BlockingCRs = append(target.Spec.BlockingCRs, cguv1alpha1.BlockingCR{
				Name: reference.Name, Namespace: reference.Namespace,
			})
		}
	}

	timeout, err := upgrade.ResolvedTimeoutMinutes()
	if err != nil {
		return err
	}

	if upgrade.MaxConcurrency > 0 || timeout > 0 {
		if target.Spec.RemediationStrategy == nil {
			target.Spec.RemediationStrategy = &cguv1alpha1.RemediationStrategySpec{MaxConcurrency: 1}
		}

		if upgrade.MaxConcurrency > 0 {
			target.Spec.RemediationStrategy.MaxConcurrency = upgrade.MaxConcurrency
		}

		if timeout > 0 {
			target.Spec.RemediationStrategy.Timeout = timeout
		}
	}

	applyCGUActions(target, upgrade.Actions)

	return nil
}

// applyCGUActions copies the supplied before-enable and after-completion actions into target.
// Unspecified action fields are left unchanged.
func applyCGUActions(target *cguv1alpha1.ClusterGroupUpgrade, actions rdscoreupdateconfig.Actions) {
	klog.V(90).Infof("Applying actions to CGU %s/%s: before-enable configured=%t, after-completion configured=%t",
		target.Namespace, target.Name, actions.BeforeEnable != nil, actions.AfterCompletion != nil)

	if actions.BeforeEnable != nil {
		if target.Spec.Actions.BeforeEnable == nil {
			target.Spec.Actions.BeforeEnable = &cguv1alpha1.BeforeEnable{}
		}

		if actions.BeforeEnable.AddClusterLabels != nil {
			target.Spec.Actions.BeforeEnable.AddClusterLabels = maps.Clone(actions.BeforeEnable.AddClusterLabels)
		}

		if actions.BeforeEnable.RemoveClusterLabels != nil {
			target.Spec.Actions.BeforeEnable.RemoveClusterLabels = slices.Clone(actions.BeforeEnable.RemoveClusterLabels)
		}
	}

	if actions.AfterCompletion != nil {
		if target.Spec.Actions.AfterCompletion == nil {
			target.Spec.Actions.AfterCompletion = &cguv1alpha1.AfterCompletion{}
		}

		if actions.AfterCompletion.AddClusterLabels != nil {
			target.Spec.Actions.AfterCompletion.AddClusterLabels = maps.Clone(actions.AfterCompletion.AddClusterLabels)
		}

		if actions.AfterCompletion.RemoveClusterLabels != nil {
			target.Spec.Actions.AfterCompletion.RemoveClusterLabels = slices.Clone(actions.AfterCompletion.RemoveClusterLabels)
		}

		if actions.AfterCompletion.DeleteObjects != nil {
			deleteObjects := *actions.AfterCompletion.DeleteObjects
			target.Spec.Actions.AfterCompletion.DeleteObjects = &deleteObjects
		}
	}
}
