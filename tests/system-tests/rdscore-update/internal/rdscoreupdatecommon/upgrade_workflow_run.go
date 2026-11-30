package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const cguTimeoutGrace = 3 * time.Minute

type upgradeWorkflowReport struct {
	Cluster      string              `json:"cluster"`
	StartedAt    time.Time           `json:"started_at"`
	FinishedAt   time.Time           `json:"finished_at"`
	CGUs         []cguWatchResult    `json:"cgus"`
	Observations []RebootObservation `json:"reboot_observations"`
	Notices      []string            `json:"notices,omitempty"`
}

// RunConfiguredClusterGroupUpgrades monitors spoke reboots and enables the configured CGUs in order.
// It writes a report and fails the current Ginkgo spec on workflow errors or unknown reboot observations.
func RunConfiguredClusterGroupUpgrades(ctx SpecContext) {
	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	clusterName, err := configuredSpokeName(RDSCoreUpdateConfig)
	Expect(err).NotTo(HaveOccurred())
	Expect(validateSpokeIdentity(ctx, HubAPIClient, SpokeAPIClient, clusterName)).To(Succeed())

	report := upgradeWorkflowReport{Cluster: clusterName, StartedAt: time.Now().UTC()}
	monitor, err := startRebootMonitor(ctx, SpokeAPIClient, clusterName)
	Expect(err).NotTo(HaveOccurred(), "Failed to establish the node reboot baseline")

	var runErr error

	for index, upgrade := range RDSCoreUpdateConfig.Upgrades {
		By(fmt.Sprintf("Processing ClusterGroupUpgrade %s/%s (%d of %d)",
			upgrade.Namespace, upgrade.Name, index+1, len(RDSCoreUpdateConfig.Upgrades)))

		var result cguWatchResult

		result, runErr = runOneConfiguredCGU(ctx, HubAPIClient, upgrade, clusterName, monitor)
		report.CGUs = append(report.CGUs, result)

		if runErr != nil {
			for _, remaining := range RDSCoreUpdateConfig.Upgrades[index+1:] {
				report.CGUs = append(report.CGUs, cguWatchResult{
					CGU: remaining.Namespace + "/" + remaining.Name, Status: "not_started",
					Reason: "An earlier CGU failed",
				})
			}

			break
		}
	}

	monitor.enqueue(policyTransition{
		CGU: "workflow", Policy: "post-upgrade", ObservedAt: time.Now().UTC(), Status: "observed",
	})

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cguTimeoutGrace)
	report.Observations, report.Notices = monitor.finish(finishCtx)

	cancel()

	report.FinishedAt = time.Now().UTC()

	AddReportEntry("RDS Core update reboot observations", report)

	path, reportErr := writeUpgradeReport(report)
	if reportErr == nil {
		klog.Infof("Wrote CGU and reboot report to %s", path)
	}

	Expect(reportErr).NotTo(HaveOccurred(), "Failed to write the CGU and reboot report")
	Expect(runErr).NotTo(HaveOccurred(), "ClusterGroupUpgrade workflow failed")

	for _, observation := range report.Observations {
		Expect(observation.Status).NotTo(Equal("unknown"),
			"Reboot observation is incomplete for CGU %s, policy %s, node %s: %s",
			observation.CGU, observation.Policy, observation.Node, observation.Error)
	}
}

// runOneConfiguredCGU validates and enables an unstarted CGU, then watches its progress and records policy transitions.
// It requires hub and monitor clients and returns the CGU result and any validation, enablement, or monitoring error.
func runOneConfiguredCGU(
	ctx context.Context, hub *clients.Settings, upgrade rdscoreupdateconfig.Upgrade,
	clusterName string, monitor *rebootMonitor) (cguWatchResult, error) {
	key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}
	result := cguWatchResult{CGU: key.String(), Status: "failed"}

	if err := validateCGUTargets(ctx, hub, []rdscoreupdateconfig.Upgrade{upgrade}, clusterName); err != nil {
		result.Error = err.Error()

		return result, err
	}

	current, err := getWorkflowCGU(ctx, hub, key)
	if err != nil {
		result.Error = err.Error()

		return result, err
	}

	if err := validateCGUNotStarted(current); err != nil {
		result.Error = err.Error()

		return result, err
	}

	if current.Spec.RemediationStrategy == nil || current.Spec.RemediationStrategy.Timeout <= 0 {
		err := fmt.Errorf("CGU %s has no positive remediation timeout", key)
		result.Error = err.Error()

		return result, err
	}

	timeout := time.Duration(current.Spec.RemediationStrategy.Timeout)*time.Minute + cguTimeoutGrace
	if err := waitForCGUBlockers(ctx, hub, current, timeout); err != nil {
		result.Error = err.Error()

		return result, err
	}

	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resultChannel := startCGUWatch(watchCtx, hub, current, clusterName, monitor, func(policy string) {
		By(fmt.Sprintf("Processing policy %q for ClusterGroupUpgrade %s on cluster %q", policy, key, clusterName))
	})
	enabled := true
	enableOnly := rdscoreupdateconfig.Upgrade{Name: upgrade.Name, Namespace: upgrade.Namespace, Enable: &enabled}

	klog.Infof("Enabling CGU %s; waiting up to %s (including %s grace)", key, timeout, cguTimeoutGrace)

	if err := ApplyClusterGroupUpgrade(watchCtx, hub, enableOnly); err != nil {
		cancel()
		<-resultChannel

		result.Error = err.Error()

		return result, err
	}

	result = <-resultChannel
	if result.Status != "succeeded" {
		return result, fmt.Errorf("CGU %s did not succeed: %s (%s): %s", key, result.Error, result.Reason, result.Message)
	}

	return result, nil
}

// getWorkflowCGU reads the CGU identified by namespace and name in key using the hub client.
// It returns the CGU or an error if the builder cannot be initialized or the resource cannot be read.
func getWorkflowCGU(
	ctx context.Context, hub *clients.Settings, key client.ObjectKey) (*cguv1alpha1.ClusterGroupUpgrade, error) {
	builder := cgu.NewCguBuilder(hub, key.Name, key.Namespace, 1)
	if err := builder.GetError(); err != nil {
		return nil, err
	}

	current := &cguv1alpha1.ClusterGroupUpgrade{}
	if err := builder.GetClient().Get(ctx, key, current); err != nil {
		return nil, fmt.Errorf("reading CGU %s: %w", key, err)
	}

	return current, nil
}

// waitForCGUBlockers waits for every blocker referenced by current to succeed and complete on the hub.
// It applies timeout to each blocker and returns an error for a failed blocker, API error, or expired context.
func waitForCGUBlockers(
	ctx context.Context, hub *clients.Settings, current *cguv1alpha1.ClusterGroupUpgrade, timeout time.Duration) error {
	for _, blocker := range current.Spec.BlockingCRs {
		key := client.ObjectKey{Namespace: blocker.Namespace, Name: blocker.Name}
		klog.Infof("Waiting for blocking CGU %s before enabling %s/%s", key, current.Namespace, current.Name)

		err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true,
			func(requestCtx context.Context) (bool, error) {
				blocking, err := getWorkflowCGU(requestCtx, hub, key)
				if err != nil {
					if isRetryableAPIError(err) {
						klog.Warningf("Could not read blocking CGU %s; retrying: %v", key, err)

						return false, nil
					}

					return false, err
				}

				condition := meta.FindStatusCondition(blocking.Status.Conditions, "Succeeded")
				if condition == nil || condition.Status == metav1.ConditionUnknown {
					return false, nil
				}

				if condition.Status == metav1.ConditionFalse {
					return false, fmt.Errorf("blocking CGU %s failed: %s", key, condition.Message)
				}

				return !blocking.Status.Status.CompletedAt.IsZero(), nil
			})
		if err != nil {
			return fmt.Errorf("waiting for blocking CGU %s: %w", key, err)
		}
	}

	return nil
}

// writeUpgradeReport saves report as a uniquely named JSON file in the configured report directory.
// It returns the file path or an error if the directory is not configured or the file cannot be written.
func writeUpgradeReport(report upgradeWorkflowReport) (string, error) {
	if inittools.GeneralConfig == nil || inittools.GeneralConfig.ReportsDirAbsPath == "" {
		return "", fmt.Errorf("report directory is not configured")
	}

	file, err := os.CreateTemp(inittools.GeneralConfig.ReportsDirAbsPath, "rdscore-update-reboots-*.json")
	if err != nil {
		return "", fmt.Errorf("creating reboot report: %w", err)
	}

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")

	if err := encoder.Encode(report); err != nil {
		_ = file.Close()

		return "", fmt.Errorf("writing reboot report %q: %w", file.Name(), err)
	}

	if err := file.Close(); err != nil {
		return "", fmt.Errorf("closing reboot report %q: %w", file.Name(), err)
	}

	return file.Name(), nil
}
