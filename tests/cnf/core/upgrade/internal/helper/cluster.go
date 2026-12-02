package helper

import (
	"fmt"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterversion"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/tsparams"
	corev1 "k8s.io/api/core/v1"
)

// AddClusterLabel adds a phase label to the ManagedCluster. TALM removes it again via
// actions.afterCompletion once the corresponding CGU finishes.
func AddClusterLabel(apiClient *clients.Settings, clusterName, label string) error {
	managedCluster, err := ocm.PullManagedCluster(apiClient, clusterName)
	if err != nil {
		return fmt.Errorf("failed to pull managed cluster %s: %w", clusterName, err)
	}

	if managedCluster.Definition.Labels == nil {
		managedCluster.Definition.Labels = map[string]string{}
	}

	managedCluster.Definition.Labels[label] = ""

	_, err = managedCluster.Update()
	if err != nil {
		return fmt.Errorf("failed to label cluster %s with %s: %w", clusterName, label, err)
	}

	return nil
}

// VerifyClusterVersion checks the spoke reports the expected desired version.
func VerifyClusterVersion(apiClient *clients.Settings, expected string) error {
	clusterVersion, err := clusterversion.Pull(apiClient)
	if err != nil {
		return fmt.Errorf("failed to pull clusterversion: %w", err)
	}

	if actual := clusterVersion.Object.Status.Desired.Version; actual != expected {
		return fmt.Errorf("cluster version is %s, expected %s", actual, expected)
	}

	return nil
}

// VerifyClusterVersionSettled checks the spoke is Available and no longer Progressing. The
// condition statuses are checked, not merely the presence of the conditions.
func VerifyClusterVersionSettled(apiClient *clients.Settings) error {
	clusterVersion, err := clusterversion.Pull(apiClient)
	if err != nil {
		return fmt.Errorf("failed to pull clusterversion: %w", err)
	}

	expected := map[configv1.ClusterStatusConditionType]configv1.ConditionStatus{
		configv1.OperatorAvailable:   configv1.ConditionTrue,
		configv1.OperatorProgressing: configv1.ConditionFalse,
	}

	for conditionType, wantStatus := range expected {
		found := false

		for _, condition := range clusterVersion.Object.Status.Conditions {
			if condition.Type != conditionType {
				continue
			}

			found = true

			if condition.Status != wantStatus {
				return fmt.Errorf("clusterversion condition %s is %s, expected %s",
					conditionType, condition.Status, wantStatus)
			}
		}

		if !found {
			return fmt.Errorf("clusterversion condition %s not found", conditionType)
		}
	}

	return nil
}

// VerifyWorkerMcpPaused checks the worker MachineConfigPool pause state matches wantPaused.
//
// This must be confirmed before trusting the pool's Updated condition: a paused pool reports
// Updated=True while a newly rendered config sits pending, so Updated alone does not mean the
// nodes are on the new config.
func VerifyWorkerMcpPaused(apiClient *clients.Settings, wantPaused bool) error {
	workerMcp, err := mco.Pull(apiClient, tsparams.WorkerMcpName)
	if err != nil {
		return fmt.Errorf("failed to pull the %s machineconfigpool: %w", tsparams.WorkerMcpName, err)
	}

	if paused := workerMcp.Object.Spec.Paused; paused != wantPaused {
		return fmt.Errorf("the %s pool has paused=%t, expected %t", tsparams.WorkerMcpName, paused, wantPaused)
	}

	return nil
}

// WaitForWorkerMcpUpdated waits for the worker MachineConfigPool to reach Updated=True.
func WaitForWorkerMcpUpdated(apiClient *clients.Settings, timeout time.Duration) error {
	workerMcp, err := mco.Pull(apiClient, tsparams.WorkerMcpName)
	if err != nil {
		return fmt.Errorf("failed to pull the %s machineconfigpool: %w", tsparams.WorkerMcpName, err)
	}

	err = workerMcp.WaitToBeInCondition(mcv1.MachineConfigPoolUpdated, corev1.ConditionTrue, timeout)
	if err != nil {
		return fmt.Errorf("the %s pool did not reach Updated=True: %w", tsparams.WorkerMcpName, err)
	}

	return nil
}
