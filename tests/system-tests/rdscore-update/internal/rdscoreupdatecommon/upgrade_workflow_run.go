package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"errors"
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

const (
	cguTimeoutGrace       = 3 * time.Minute
	cguValidationAttempts = 3
)

type upgradeWorkflowReport struct {
	Cluster                string                     `json:"cluster"`
	StartedAt              time.Time                  `json:"started_at"`
	FinishedAt             time.Time                  `json:"finished_at"`
	CGUs                   []cguWatchResult           `json:"cgus"`
	Observations           []RebootObservation        `json:"reboot_observations"`
	GapObservations        []RebootGapObservation     `json:"reboot_gap_observations,omitempty"`
	Notices                []string                   `json:"notices,omitempty"`
	ImageCacheEnabled      bool                       `json:"image_cache_enabled,omitempty"`
	ImageCacheObservations []ImageCacheObservation    `json:"image_cache_observations,omitempty"`
	ImageCacheGaps         []ImageCacheGapObservation `json:"image_cache_gap_observations,omitempty"`
	ImageCacheNotices      []string                   `json:"image_cache_notices,omitempty"`
	ImageCacheIncomplete   bool                       `json:"image_cache_incomplete,omitempty"`
}

// RunConfiguredClusterGroupUpgrades monitors spoke nodes and enables the configured CGUs in order.
// It writes a report and applies the configured failure policy to incomplete image observations.
func RunConfiguredClusterGroupUpgrades(ctx SpecContext) {
	By("Checking that the RDS Core update configuration is available")
	Expect(RDSCoreUpdateConfig).NotTo(BeNil(), "RDS Core update configuration must be available")

	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	By("Checking that the hub and spoke clients are available")
	Expect(HubAPIClient).NotTo(BeNil(), "KUBECONFIG must provide access to the hub")
	Expect(SpokeAPIClient).NotTo(BeNil(), "ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE must provide access to the spoke")

	By("Resolving the configured spoke ManagedCluster name")

	clusterName, err := configuredSpokeName(RDSCoreUpdateConfig)
	Expect(err).NotTo(HaveOccurred(), "Failed to determine the configured spoke ManagedCluster name")

	By(fmt.Sprintf("Verifying the identity of spoke ManagedCluster %q", clusterName))
	Expect(validateSpokeIdentity(ctx, HubAPIClient, SpokeAPIClient, clusterName)).To(Succeed(),
		"Failed to verify the hub and spoke identity for ManagedCluster %q", clusterName)

	steps := newWorkflowStepReporter(emitWorkflowStep)
	defer steps.finish()

	report := upgradeWorkflowReport{Cluster: clusterName, StartedAt: time.Now().UTC()}
	steps.reportf("Capturing the node reboot baseline for spoke %q", clusterName)

	captureTimeout := RDSCoreUpdateConfig.RebootCaptureTimeout()
	monitor := startRebootMonitor(ctx, SpokeAPIClient, clusterName, steps, captureTimeout)

	monitors := startWorkflowMonitors(ctx, clusterName, monitor, steps, &report)

	report.CGUs, err = runConfiguredCGUs(ctx, clusterName, monitors, RDSCoreUpdateConfig.Upgrades)
	steps.reportf("Collecting final node observations for spoke %q", clusterName)

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), captureTimeout)
	if observationErr := enqueueFinalObservations(finishCtx, monitors, nil); observationErr != nil {
		monitor.notice(fmt.Sprintf("Final reboot observations are incomplete: %v", observationErr))
	}

	report.Observations, report.Notices = monitor.finish(finishCtx)
	report.GapObservations = monitor.gapObservations

	cancel()

	if monitors.images != nil {
		finishCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), cguTimeoutGrace)

		report.ImageCacheObservations, report.ImageCacheNotices, report.ImageCacheIncomplete =
			monitors.images.finish(finishCtx)
		if monitors.images.imageGaps != nil {
			report.ImageCacheGaps = monitors.images.imageGaps.results
		}

		cancel()
	}

	report.FinishedAt = time.Now().UTC()

	steps.finish()

	klog.Infof("Collected %d reboot observations and %d notices for spoke %q",
		len(report.Observations), len(report.Notices), clusterName)

	reportAndVerifyUpgradeWorkflow(report, err, RDSCoreUpdateConfig.Upgrades)
}

// startWorkflowMonitors starts optional image monitoring after the reboot baseline has been captured.
func startWorkflowMonitors(
	ctx context.Context, clusterName string, reboots *rebootMonitor, steps *workflowStepReporter,
	report *upgradeWorkflowReport) *policyObservationMonitors {
	monitors := &policyObservationMonitors{reboots: reboots, steps: steps}
	if !RDSCoreUpdateConfig.ImageCacheMonitoring.Enabled {
		steps.reportf("Pinned-image monitoring is disabled for spoke %q", clusterName)

		return monitors
	}

	steps.reportf("Capturing the pinned-image inventory baseline for spoke %q", clusterName)

	report.ImageCacheEnabled = true
	monitors.images = startImageCacheMonitor(ctx, SpokeAPIClient, clusterName, reboots.nodes,
		RDSCoreUpdateConfig.ImageCacheMonitoring.SaveSnapshots, steps)

	if RDSCoreUpdateConfig.ImageCacheMonitoring.FailOnIncomplete {
		monitors.images.warning("Image fail_on_incomplete is deprecated; observation failures do not fail successful CGUs")
	}

	if len(reboots.nodes) == 0 {
		monitors.images.notice("Image inventory is unavailable because the spoke node list could not be collected")
	}

	return monitors
}

// enqueueFinalObservations waits for reboot captures before queuing the final node observation.
// It preserves workflowErr and returns an additional error without queuing the final event if waiting fails.
func enqueueFinalObservations(ctx context.Context, monitors *policyObservationMonitors, workflowErr error) error {
	if err := monitors.reboots.flush(ctx); err != nil {
		err = fmt.Errorf("waiting to collect final node observations: %w", err)
		monitors.reboots.notice(fmt.Sprintf("Final node observation was not queued: %v", err))
		monitors.reboots.cancel()

		return errors.Join(workflowErr, err)
	}

	monitors.enqueue(policyTransition{
		CGU: "workflow", Policy: "post-upgrade", ObservedAt: time.Now().UTC(), Status: "observed",
	})

	return workflowErr
}

// runConfiguredCGUs runs upgrades in order and drains image observations between CGUs.
// It returns CGU results and the first workflow error, marking later CGUs as not started.
func runConfiguredCGUs(
	ctx SpecContext, clusterName string, monitors *policyObservationMonitors,
	upgrades []rdscoreupdateconfig.Upgrade) ([]cguWatchResult, error) {
	var results []cguWatchResult

	klog.Infof("Running %d configured CGUs for spoke %q", len(upgrades), clusterName)

	for index, upgrade := range upgrades {
		monitors.steps.reportf("Processing ClusterGroupUpgrade %s/%s (%d of %d)",
			upgrade.Namespace, upgrade.Name, index+1, len(upgrades))

		result, err := runOneConfiguredCGU(ctx, HubAPIClient, upgrade, clusterName, monitors, monitors.steps)
		monitors.reboots.finishCGU(upgrade.Namespace + "/" + upgrade.Name)

		if monitors.images != nil && monitors.images.imageGaps != nil {
			monitors.images.imageGaps.finishCGU(upgrade.Namespace + "/" + upgrade.Name)
		}

		results = append(results, result)

		if err != nil {
			monitors.steps.reportf("ClusterGroupUpgrade %s/%s workflow failed: %v", upgrade.Namespace, upgrade.Name, err)
		} else {
			monitors.steps.reportf("ClusterGroupUpgrade %s/%s completed successfully", upgrade.Namespace, upgrade.Name)
		}

		if monitors.images != nil {
			flushCtx, cancel := context.WithTimeout(ctx, cguTimeoutGrace)
			flushErr := monitors.images.flush(flushCtx)

			cancel()

			if flushErr != nil {
				klog.Warningf("Image observations for CGU %s/%s are incomplete: %v", upgrade.Namespace, upgrade.Name, flushErr)
			}
		}

		if err != nil {
			klog.Errorf("CGU %s/%s failed; remaining CGUs will not start: %v", upgrade.Namespace, upgrade.Name, err)

			return appendNotStartedCGUs(results, upgrades[index+1:], "An earlier CGU failed"), err
		}
	}

	return results, nil
}

// appendNotStartedCGUs appends report entries explaining why upgrades were not started.
func appendNotStartedCGUs(
	results []cguWatchResult, upgrades []rdscoreupdateconfig.Upgrade, reason string) []cguWatchResult {
	for _, upgrade := range upgrades {
		results = append(results, cguWatchResult{
			CGU: upgrade.Namespace + "/" + upgrade.Name, Status: "not_started", Reason: reason,
		})
	}

	return results
}

// reportAndVerifyUpgradeWorkflow reports diagnostic uncertainty and verifies all configured CGUs succeeded.
func reportAndVerifyUpgradeWorkflow(
	report upgradeWorkflowReport, runErr error, upgrades []rdscoreupdateconfig.Upgrade) {
	GinkgoHelper()

	if runErr != nil {
		report.Notices = append(report.Notices, fmt.Sprintf("CGU workflow reported: %v", runErr))
	}

	By("Saving the CGU and node observation report")

	path, reportErr := writeUpgradeReport(report)
	if reportErr == nil {
		klog.Infof("Wrote CGU and reboot report to %s", path)
	} else {
		notice := fmt.Sprintf("Could not write the CGU and reboot report: %v", reportErr)
		report.Notices = append(report.Notices, notice)
		klog.Warning(notice)
	}

	AddReportEntry("RDS Core update reboot observations", report)

	if report.ImageCacheEnabled {
		AddReportEntry("RDS Core update image cache observations", imageCacheReport(report.ImageCacheObservations))

		if len(report.ImageCacheGaps) > 0 {
			AddReportEntry("RDS Core update image cache gap observations", imageGapReport(report.ImageCacheGaps))
		}
	}

	Expect(validateCompletedCGUs(report.CGUs, upgrades)).To(Succeed(),
		"Not all configured ClusterGroupUpgrades completed successfully for spoke %q: %v", report.Cluster, runErr)
}

// validateCompletedCGUs requires one successful result for every configured upgrade.
func validateCompletedCGUs(results []cguWatchResult, upgrades []rdscoreupdateconfig.Upgrade) error {
	if len(upgrades) == 0 || len(results) != len(upgrades) {
		return fmt.Errorf("received %d CGU results for %d configured upgrades", len(results), len(upgrades))
	}

	for index, upgrade := range upgrades {
		name := upgrade.Namespace + "/" + upgrade.Name
		if results[index].CGU != name || results[index].Status != "succeeded" {
			return fmt.Errorf("CGU %s has result %s (%s)", name, results[index].Status, results[index].CGU)
		}
	}

	return nil
}

// runOneConfiguredCGU validates and enables an unstarted CGU, then watches its progress and records policy transitions.
// It requires hub and monitor clients and returns the CGU result and any validation, enablement, or monitoring error.
func runOneConfiguredCGU(
	ctx context.Context, hub *clients.Settings, upgrade rdscoreupdateconfig.Upgrade,
	clusterName string, monitor policyTransitionMonitor, steps *workflowStepReporter) (cguWatchResult, error) {
	for attempt := 1; attempt <= cguValidationAttempts; attempt++ {
		result, err := runConfiguredCGUAttempt(ctx, hub, upgrade, clusterName, monitor, steps)
		if !errors.Is(err, errCGURequiresRevalidation) {
			return result, err
		}

		klog.Warningf("CGU %s/%s changed during validation; revalidating targets and blockers (attempt %d of %d)",
			upgrade.Namespace, upgrade.Name, attempt, cguValidationAttempts)
	}

	err := fmt.Errorf("CGU %s/%s changed repeatedly while validating; refusing to enable it",
		upgrade.Namespace, upgrade.Name)

	return cguWatchResult{CGU: upgrade.Namespace + "/" + upgrade.Name, Status: "failed", Error: err.Error()}, err
}

// runConfiguredCGUAttempt validates one CGU snapshot, waits for its blockers, and enables and watches it.
// It returns a revalidation error without enabling when the snapshot is replaced or its spec changes.
func runConfiguredCGUAttempt(
	ctx context.Context, hub *clients.Settings, upgrade rdscoreupdateconfig.Upgrade,
	clusterName string, monitor policyTransitionMonitor, steps *workflowStepReporter) (cguWatchResult, error) {
	key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}
	result := cguWatchResult{CGU: key.String(), Status: "failed"}

	klog.Infof("Checking CGU %s and its target spoke %q before enabling", key, clusterName)

	current, timeout, err := prepareConfiguredCGU(ctx, hub, key, clusterName)
	if err != nil {
		result.Error = err.Error()

		return result, err
	}

	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pending, resultChannel, err := startConfiguredCGUWatch(watchCtx, hub, current, clusterName, monitor, steps)
	if err != nil {
		result.Error = err.Error()

		return result, err
	}

	steps.reportf("Enabling CGU %s on spoke %q; waiting up to %s (including %s grace)",
		key, clusterName, timeout, cguTimeoutGrace)

	if err := enableValidatedCGU(watchCtx, hub, current, clusterName); err != nil {
		finishFailedCGUEnable(pending, cancel, resultChannel, err)

		result.Error = err.Error()

		return result, err
	}

	validationErr := validateEnabledCGU(watchCtx, hub, current, clusterName)
	if validationErr != nil && !errors.Is(validationErr, errCGUTargetEvidencePending) {
		pending.commit()
		cancel()
		<-resultChannel

		err = fmt.Errorf("CGU %s was enabled, but post-enable validation failed; remediation may have started: %w",
			key, validationErr)
		result.Error = err.Error()
		klog.Error(err)

		return result, err
	}

	pending.commit()

	result = <-resultChannel
	if result.Status != "succeeded" {
		return result, fmt.Errorf("CGU %s did not succeed: %s (%s): %s", key, result.Error, result.Reason, result.Message)
	}

	if errors.Is(validationErr, errCGUTargetEvidencePending) && !result.targetsVerified {
		if err := validateEnabledCGU(watchCtx, hub, current, clusterName); err != nil {
			err = fmt.Errorf("CGU %s succeeded, but its targets could not be verified: %w", key, err)
			result.Status = "failed"
			result.Error = err.Error()

			return result, err
		}
	}

	klog.Infof("CGU %s completed successfully for spoke %q", key, clusterName)

	return result, nil
}

// startConfiguredCGUWatch buffers watch events until the validated CGU is enabled.
func startConfiguredCGUWatch(
	ctx context.Context, hub *clients.Settings, current *cguv1alpha1.ClusterGroupUpgrade, clusterName string,
	monitor policyTransitionMonitor, steps *workflowStepReporter) (*pendingPolicyMonitor, <-chan cguWatchResult, error) {
	pending := &pendingPolicyMonitor{target: monitor}
	key := client.ObjectKeyFromObject(current)

	results, err := startCGUWatch(ctx, hub, current, clusterName, pending, func(policy string) {
		pending.policyStarted(policy, func(name string) {
			steps.reportf("Policy %q is now progressing in CGU %s on spoke %q", name, key, clusterName)
		})
	})
	if err != nil {
		pending.discard()

		return nil, nil, err
	}

	return pending, results, nil
}

// finishFailedCGUEnable preserves observations only when the enable outcome might be uncertain.
func finishFailedCGUEnable(
	pending *pendingPolicyMonitor, cancel context.CancelFunc, results <-chan cguWatchResult, enableErr error) {
	if errors.Is(enableErr, errCGURequiresRevalidation) || errors.Is(enableErr, errCGUEnableNotApplied) {
		pending.discard()
	} else {
		pending.commit()
	}

	cancel()
	<-results
}

// prepareConfiguredCGU validates a CGU snapshot and waits for its blockers before enablement.
// It returns that snapshot and its observation timeout, or an error if validation or a blocker fails.
func prepareConfiguredCGU(
	ctx context.Context, hub *clients.Settings, key client.ObjectKey,
	clusterName string) (*cguv1alpha1.ClusterGroupUpgrade, time.Duration, error) {
	current, err := getWorkflowCGU(ctx, hub, key)
	if err != nil {
		return nil, 0, err
	}

	if err := validatePolicyBasedCGU(current); err != nil {
		return nil, 0, err
	}

	if err := validateNoCGUPreCaching(current); err != nil {
		return nil, 0, err
	}

	if err := validateCGUNotStarted(current); err != nil {
		return nil, 0, err
	}

	if len(current.Spec.ManagedPolicies) == 0 {
		return nil, 0, fmt.Errorf("CGU %s has no managed policies to monitor", key)
	}

	if current.Spec.RemediationStrategy == nil || current.Spec.RemediationStrategy.Timeout <= 0 {
		return nil, 0, fmt.Errorf("CGU %s has no positive remediation timeout", key)
	}

	timeout := time.Duration(current.Spec.RemediationStrategy.Timeout)*time.Minute + cguTimeoutGrace
	klog.Infof("CGU %s has %d blocking references and a %s observation timeout",
		key, len(current.Spec.BlockingCRs), timeout)

	if err := waitForCGUBlockers(ctx, hub, current, timeout); err != nil {
		return nil, 0, err
	}

	if err := validateCGUTargetsOnHub(ctx, hub, current, clusterName); err != nil {
		return nil, 0, err
	}

	return current, timeout, nil
}

// validateEnabledCGU checks the enabled object's identity, spec, and available target evidence after the enable write.
// It reports an error when the object or targets changed; the check cannot prevent remediation already started.
func validateEnabledCGU(
	ctx context.Context, hub *clients.Settings, validated *cguv1alpha1.ClusterGroupUpgrade, clusterName string) error {
	key := client.ObjectKeyFromObject(validated)

	current, err := getWorkflowCGU(ctx, hub, key)
	if err != nil {
		return err
	}

	enabled := true
	expected := validated.DeepCopy()
	expected.Spec.Enable = &enabled

	changed, err := cguSpecChanged(current, expected)
	if err != nil {
		return err
	}

	if current.UID != validated.UID || changed {
		return fmt.Errorf("enabled CGU %s no longer matches its validated identity or spec", key)
	}

	return validateEnabledCGUTargets(ctx, hub, current, clusterName)
}

// getWorkflowCGU reads the CGU identified by key from the hub, retrying transient errors.
// It returns the CGU or a contextual error if the read fails or the retry budget expires.
func getWorkflowCGU(
	ctx context.Context, hub *clients.Settings, key client.ObjectKey) (*cguv1alpha1.ClusterGroupUpgrade, error) {
	var current *cguv1alpha1.ClusterGroupUpgrade

	err := retryAPIRead(ctx, fmt.Sprintf("reading CGU %s", key), func(requestCtx context.Context) error {
		var readErr error

		current, readErr = getWorkflowCGUOnce(requestCtx, hub, key)

		return readErr
	})
	if err != nil {
		return nil, err
	}

	return current, nil
}

// getWorkflowCGUOnce reads the CGU identified by key from the hub without an outer retry loop.
// It returns the CGU or the underlying builder or API error.
func getWorkflowCGUOnce(
	ctx context.Context, hub *clients.Settings, key client.ObjectKey) (*cguv1alpha1.ClusterGroupUpgrade, error) {
	klog.V(90).Infof("Reading workflow CGU %s from the hub", key)

	builder := cgu.NewCguBuilder(hub, key.Name, key.Namespace, 1)
	if err := builder.GetError(); err != nil {
		return nil, err
	}

	current := &cguv1alpha1.ClusterGroupUpgrade{}
	if err := builder.GetClient().Get(ctx, key, current); err != nil {
		return nil, err
	}

	klog.V(90).Infof("Read workflow CGU %s at resource version %q", key, current.ResourceVersion)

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
				blocking, err := getWorkflowCGUOnce(requestCtx, hub, key)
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

		klog.Infof("Blocking CGU %s completed successfully for %s/%s", key, current.Namespace, current.Name)
	}

	return nil
}

// writeUpgradeReport saves report as a uniquely named JSON file in the configured report directory.
// It returns the file path or an error if the directory is not configured or the file cannot be written.
func writeUpgradeReport(report upgradeWorkflowReport) (string, error) {
	if inittools.GeneralConfig == nil || inittools.GeneralConfig.ReportsDirAbsPath == "" {
		return "", fmt.Errorf("report directory is not configured")
	}

	klog.V(90).Infof("Writing CGU and reboot report for spoke %q to directory %q",
		report.Cluster, inittools.GeneralConfig.ReportsDirAbsPath)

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
