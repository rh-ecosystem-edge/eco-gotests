package profiles

import (
	"context"
	"fmt"
	"time"

	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/daemonlogs"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/metrics"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/processes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

// DefaultProcessDowntimeThreshold mirrors the kubebuilder default on ptpv1.ProcessDowntimeThresholds for the
// linuxptp processes. It is what the daemon applies for a process whose threshold a profile leaves unset.
const DefaultProcessDowntimeThreshold = 5 * time.Second

// TestProcessDowntimeThreshold is the threshold that the downtime threshold tests set for ptp4l, phc2sys and ts2phc,
// so the profile's existing configuration cannot interfere with them. It is well above the API default so a process
// killed twice still restarts within it, and short enough that a process kept down exceeds it well within the tests'
// timeouts.
const TestProcessDowntimeThreshold = 30 * time.Second

// HasProcessDowntimeThresholds reports whether a profile configures
// ptpClockThreshold.processDowntimeThresholds at all.
//
// Tests that exercise the downtime thresholds use this to tell a profile that opts into the feature from one
// that does not mention it, rather than silently assuming the API defaults apply.
func HasProcessDowntimeThresholds(profile *ptpv1.PtpProfile) bool {
	return profile != nil &&
		profile.PtpClockThreshold != nil &&
		profile.PtpClockThreshold.ProcessDowntimeThresholds != nil
}

// GetProcessDowntimeThresholds reads ptpClockThreshold.processDowntimeThresholds for the linuxptp processes.
// A process the profile leaves unset falls back to [DefaultProcessDowntimeThreshold], which is what the daemon
// applies for it.
//
// Callers that need to know whether the profile configures the section at all should check
// [HasProcessDowntimeThresholds] first, since a profile without it is indistinguishable here from one that
// sets every process to the default.
func GetProcessDowntimeThresholds(profile *ptpv1.PtpProfile) map[processes.PtpProcess]time.Duration {
	thresholds := map[processes.PtpProcess]time.Duration{
		processes.Ptp4l:   DefaultProcessDowntimeThreshold,
		processes.Phc2sys: DefaultProcessDowntimeThreshold,
		processes.Ts2phc:  DefaultProcessDowntimeThreshold,
	}

	if !HasProcessDowntimeThresholds(profile) {
		return thresholds
	}

	configured := profile.PtpClockThreshold.ProcessDowntimeThresholds

	for process, seconds := range map[processes.PtpProcess]*int{
		processes.Ptp4l:   configured.Ptp4l,
		processes.Phc2sys: configured.Phc2sys,
		processes.Ts2phc:  configured.Ts2phc,
	} {
		if seconds != nil {
			thresholds[process] = time.Duration(*seconds) * time.Second
		}
	}

	return thresholds
}

// SetProcessDowntimeThresholds sets ptpClockThreshold.processDowntimeThresholds for ptp4l, phc2sys and ts2phc on the
// referenced profile to the provided threshold. The API stores whole seconds, so the threshold must be a non-negative
// whole number of seconds. Other processes are left unset. Restoring the original profile is left to the caller, for
// example through [RestorePtpConfigs].
func SetProcessDowntimeThresholds(
	client *clients.Settings, reference ProfileReference, threshold time.Duration) error {
	if threshold < 0 || threshold%time.Second != 0 {
		return fmt.Errorf("invalid process downtime threshold %s: must be a non-negative whole number of seconds",
			threshold)
	}

	seconds := int(threshold / time.Second)

	ptpConfig, err := reference.PullPtpConfig(client)
	if err != nil {
		return fmt.Errorf("failed to pull PtpConfig for profile %s: %w", reference.ProfileName, err)
	}

	profileIndex := reference.ProfileIndex
	if profileIndex < 0 || profileIndex >= len(ptpConfig.Definition.Spec.Profile) {
		return fmt.Errorf("failed to set downtime thresholds for profile %s at index %d: index out of bounds",
			reference.ProfileName, profileIndex)
	}

	profile := &ptpConfig.Definition.Spec.Profile[profileIndex]
	if profile.PtpClockThreshold == nil {
		profile.PtpClockThreshold = &ptpv1.PtpClockThreshold{}
	}

	profile.PtpClockThreshold.ProcessDowntimeThresholds = &ptpv1.ProcessDowntimeThresholds{
		Ptp4l:   ptr.To(seconds),
		Phc2sys: ptr.To(seconds),
		Ts2phc:  ptr.To(seconds),
	}

	_, err = ptpConfig.Update()
	if err != nil {
		return fmt.Errorf("failed to update PtpConfig for profile %s: %w", reference.ProfileName, err)
	}

	return nil
}

// EnsureProcessDowntimeThresholds makes sure the referenced profile sets processDowntimeThresholds for ptp4l, phc2sys
// and ts2phc to exactly the provided threshold. If it already does, nothing is changed. Otherwise the three processes
// are set through [SetProcessDowntimeThresholds], replacing any existing values, and it waits up to timeout for the
// profile to load on the node and then again up to timeout for the node's clocks to lock, since loading the profile
// restarts the PTP processes.
//
// The ptpVersion is passed to [daemonlogs.WithPTPVersion] to pick the right profile load message. Restoring the
// original profile is left to the caller, for example through [RestorePtpConfigs].
func EnsureProcessDowntimeThresholds(
	client *clients.Settings,
	prometheusAPI prometheusv1.API,
	nodeName string,
	profileInfo *ProfileInfo,
	threshold time.Duration,
	ptpVersion string,
	timeout time.Duration) error {
	profile, err := profileInfo.PullProfile(client)
	if err != nil {
		return err
	}

	if processDowntimeThresholdsMatch(profile, threshold) {
		klog.V(tsparams.LogLevel).Infof("Profile %s for node %s already sets processDowntimeThresholds to %s",
			profileInfo.Reference.ProfileName, nodeName, threshold)

		return nil
	}

	klog.V(tsparams.LogLevel).Infof("Setting processDowntimeThresholds to %s on profile %s for node %s",
		threshold, profileInfo.Reference.ProfileName, nodeName)

	setTime := time.Now()

	err = SetProcessDowntimeThresholds(client, profileInfo.Reference, threshold)
	if err != nil {
		return err
	}

	err = daemonlogs.WaitForProfileLoad(client, nodeName,
		daemonlogs.WithStartTime(setTime),
		daemonlogs.WithTimeout(timeout),
		daemonlogs.WithPTPVersion(ptpVersion))
	if err != nil {
		return err
	}

	err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
		Node:    metrics.Equals(nodeName),
		Process: metrics.DoesNotEqual(metrics.ProcessChronyd),
	}, metrics.ClockStateLocked,
		metrics.AssertWithStableDuration(10*time.Second),
		metrics.AssertWithTimeout(timeout))
	if err != nil {
		return fmt.Errorf("clocks did not lock on node %s after setting processDowntimeThresholds: %w", nodeName, err)
	}

	return nil
}

// processDowntimeThresholdsMatch reports whether a profile explicitly sets processDowntimeThresholds for ptp4l, phc2sys
// and ts2phc all to threshold. A process left unset does not match, even when the threshold equals the API default,
// so the result does not depend on how the daemon treats unset values.
func processDowntimeThresholdsMatch(profile *ptpv1.PtpProfile, threshold time.Duration) bool {
	if !HasProcessDowntimeThresholds(profile) {
		return false
	}

	configured := profile.PtpClockThreshold.ProcessDowntimeThresholds

	for _, seconds := range []*int{configured.Ptp4l, configured.Phc2sys, configured.Ts2phc} {
		if seconds == nil || time.Duration(*seconds)*time.Second != threshold {
			return false
		}
	}

	return true
}
