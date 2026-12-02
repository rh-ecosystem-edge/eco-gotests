package helper

import (
	"fmt"
	"time"

	"github.com/openshift-kni/cluster-group-upgrades-operator/pkg/api/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/tsparams"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// CreateValidatedCgu creates a disabled CGU for one upgrade phase and waits for TALM to resolve
// its managed policies.
//
// The phase label must already be present on the ManagedCluster before this is called. TALM
// resolves managedPolicies by looking for policies propagated into the managed cluster's
// namespace, and the upgrade placements only select a cluster once it carries the phase label.
// Relying on actions.beforeEnable is not enough: that does not fire until spec.enable flips to
// true, by which point TALM has already validated and reported NotAllManagedPoliciesExist.
//
// The CGU is created disabled so the Validated condition can be asserted before anything is
// remediated. A resolution failure then surfaces immediately rather than as a CGU that enables
// and sits idle until it times out.
func CreateValidatedCgu(
	apiClient *clients.Settings,
	cguName, clusterName, phaseLabel string,
	policies []string,
) (*cgu.CguBuilder, error) {
	cguBuilder := cgu.NewCguBuilder(apiClient, cguName, tsparams.CguNamespace, tsparams.CguMaxConcurrency).
		WithCluster(clusterName)

	for _, policy := range policies {
		cguBuilder = cguBuilder.WithManagedPolicy(policy)
	}

	cguBuilder.Definition.Spec.RemediationStrategy.Timeout = tsparams.CguTimeoutMinutes
	cguBuilder.Definition.Spec.Enable = ptr.To(false)
	cguBuilder.Definition.Spec.Actions = v1alpha1.Actions{
		BeforeEnable: &v1alpha1.BeforeEnable{
			// Redundant given the label is applied beforehand, but keeps the CGU
			// self-describing and is a no-op when the label is already present.
			AddClusterLabels: map[string]string{phaseLabel: ""},
		},
		AfterCompletion: &v1alpha1.AfterCompletion{
			RemoveClusterLabels: []string{phaseLabel},
			DeleteObjects:       ptr.To(true),
		},
	}

	cguBuilder, err := cguBuilder.Create()
	if err != nil {
		return nil, fmt.Errorf("failed to create cgu %s: %w", cguName, err)
	}

	validated := metav1.Condition{Type: tsparams.ValidatedType, Status: metav1.ConditionTrue}

	cguBuilder, err = cguBuilder.WaitForCondition(validated, tsparams.CguValidationTimeout)
	if err != nil {
		return nil, fmt.Errorf("cgu %s was not validated, TALM could not resolve policies %v: %w",
			cguName, policies, err)
	}

	return cguBuilder, nil
}

// EnableCguAndWait enables a validated CGU and waits for it to complete.
func EnableCguAndWait(cguBuilder *cgu.CguBuilder, timeout time.Duration) error {
	cguBuilder.Definition.Spec.Enable = ptr.To(true)

	cguBuilder, err := cguBuilder.Update(true)
	if err != nil {
		return fmt.Errorf("failed to enable cgu %s: %w", cguBuilder.Definition.Name, err)
	}

	cguBuilder, err = cguBuilder.WaitUntilComplete(timeout)
	if err != nil {
		return fmt.Errorf("cgu %s did not complete: %w", cguBuilder.Definition.Name, err)
	}

	if cguBuilder.Object.Status.Status.CompletedAt.IsZero() {
		return fmt.Errorf("cgu %s reported complete but CompletedAt is unset", cguBuilder.Definition.Name)
	}

	return nil
}
