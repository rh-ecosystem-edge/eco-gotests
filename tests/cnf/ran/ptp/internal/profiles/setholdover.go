package profiles

import (
	"context"
	"fmt"
	"strings"
	"time"

	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ptp"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/daemonlogs"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/metrics"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// HoldOverMap is a map of profile references to the previous holdover timeout values in seconds.
// For PtpConfig-backed profiles the value is nil when there was no PtpClockThreshold; otherwise it is
// the prior HoldOverTimeout. For HardwareConfig-backed profiles it is the prior LocalHoldoverTimeout.
type HoldOverMap map[ProfileReference]*int64

func (h HoldOverMap) String() string {
	var stringBuilder strings.Builder

	stringBuilder.WriteString("HoldOverMap: {\n")

	for reference, holdover := range h {
		if holdover == nil {
			fmt.Fprintf(&stringBuilder, "  %s: nil\n", reference.ProfileName)

			continue
		}

		fmt.Fprintf(&stringBuilder, "  %s: %d\n", reference.ProfileName, *holdover)
	}

	stringBuilder.WriteString("}")

	return stringBuilder.String()
}

// HoldoverProfilesForChange returns the profiles whose holdover timeout should be mutated for a
// config-change probe. HC receivers that publish LocalHoldoverTimeout are preferred. When preferred is
// an HC transmitter (or any non-receiver), sibling HC receivers are selected so GNR-D T-BC picks such as
// ptp4l.0.config still drive an observable holdover change.
func HoldoverProfilesForChange(preferred *ProfileInfo, nodeProfiles []*ProfileInfo) []*ProfileInfo {
	if preferred == nil {
		return nil
	}

	if isHardwareConfigHoldoverReceiver(preferred) {
		return []*ProfileInfo{preferred}
	}

	var hcReceivers []*ProfileInfo

	for _, profile := range nodeProfiles {
		if isHardwareConfigHoldoverReceiver(profile) {
			hcReceivers = append(hcReceivers, profile)
		}
	}

	if len(hcReceivers) > 0 {
		return hcReceivers
	}

	return []*ProfileInfo{preferred}
}

// SetHoldOverTimeouts sets the holdover timeout for the provided profiles. HardwareConfig-backed
// profiles update LocalHoldoverTimeout; others update PtpClockThreshold.HoldOverTimeout. It returns
// the prior values and a since timestamp taken before the first update (for daemon reload waits).
//
// Each profile provided must be unique, otherwise the function may return the wrong original values.
// Shared HardwareConfig builders are updated once and all associated profiles share the same prior value.
func SetHoldOverTimeouts(
	client *clients.Settings, profiles []*ProfileInfo, holdoverTimeout int64,
) (HoldOverMap, time.Time, error) {
	since := time.Now()
	oldHoldovers := make(HoldOverMap, len(profiles))
	hwOriginals := make(map[*ptp.HardwareConfigBuilder]*int64)

	fail := func(err error) (HoldOverMap, time.Time, error) {
		if len(oldHoldovers) > 0 {
			if _, resetErr := ResetHoldOverTimeouts(client, profiles, oldHoldovers); resetErr != nil {
				klog.V(tsparams.LogLevel).Infof(
					"failed to roll back holdover changes after set error: %v", resetErr)
			}
		}

		return nil, since, err
	}

	for _, profile := range profiles {
		if usesHardwareConfigHoldover(profile) {
			if original, ok := hwOriginals[profile.HardwareConfig]; ok {
				oldHoldovers[profile.Reference] = original

				continue
			}

			settings, err := GetHoldoverHardwareConfigSettings(profile.HardwareConfig)
			if err != nil {
				return fail(fmt.Errorf("failed to read HardwareConfig holdover for profile %s: %w",
					profile.Reference.ProfileName, err))
			}

			original := int64(settings.LocalHoldoverTimeout)
			oldHoldovers[profile.Reference] = &original
			hwOriginals[profile.HardwareConfig] = &original

			desired := *settings
			desired.LocalHoldoverTimeout = uint(holdoverTimeout)

			if err = SetHoldoverHardwareConfigSettings(profile.HardwareConfig, desired); err != nil {
				return fail(fmt.Errorf("failed to apply HardwareConfig holdover for profile %s: %w",
					profile.Reference.ProfileName, err))
			}

			continue
		}

		ptpConfig, err := profile.Reference.PullPtpConfig(client)
		if err != nil {
			return fail(fmt.Errorf("failed to pull PtpConfig for profile %s: %w", profile.Reference.ProfileName, err))
		}

		profileIndex := profile.Reference.ProfileIndex
		if profileIndex < 0 || profileIndex >= len(ptpConfig.Definition.Spec.Profile) {
			return fail(fmt.Errorf("failed to reset profile %s at index %d: index out of bounds",
				profile.Reference.ProfileName, profileIndex))
		}

		if ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold == nil {
			oldHoldovers[profile.Reference] = nil
			ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold = &ptpv1.PtpClockThreshold{}
		} else {
			copiedHoldover := ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold.HoldOverTimeout
			oldHoldovers[profile.Reference] = &copiedHoldover
		}

		ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold.HoldOverTimeout = holdoverTimeout

		_, err = ptpConfig.Update()
		if err != nil {
			return fail(fmt.Errorf("failed to update PtpConfig for profile %s: %w", profile.Reference.ProfileName, err))
		}
	}

	klog.V(tsparams.LogLevel).Infof(
		"Set holdover timeout to %d seconds while saving original values: %v", holdoverTimeout, oldHoldovers)

	return oldHoldovers, since, nil
}

// WaitForHoldOverTimeouts waits for the holdover timeout for the provided profiles to reach the
// provided value. HardwareConfig-backed profiles are verified via daemon logs (reload +
// "Using holdover parameters from HardwareConfig … Timeout=<N>s"), which both 5.0 and 5.1 emit.
// Legacy PtpConfig profiles are verified via Prometheus HoldOverTimeout. Reload, log, and metric
// polling share the same overall deadline.
func WaitForHoldOverTimeouts(
	client *clients.Settings,
	prometheusAPI prometheusv1.API,
	nodeName string,
	profiles []*ProfileInfo,
	holdoverTimeout int64,
	since time.Time,
	timeout time.Duration,
	ptpVersion string,
) error {
	klog.V(tsparams.LogLevel).Infof(
		"Waiting for holdover timeout to be set to %d seconds for profiles on node %s",
		holdoverTimeout, nodeName)

	deadline := time.Now().Add(timeout)

	if err := waitForHardwareHoldoverReloads(
		client, nodeName, profiles, since, time.Until(deadline), ptpVersion); err != nil {
		return err
	}

	if err := waitForHardwareConfigHoldoverTimeouts(
		client, nodeName, profiles, holdoverTimeout, since, time.Until(deadline)); err != nil {
		return err
	}

	legacyProfiles := legacyHoldoverProfiles(profiles)
	if len(legacyProfiles) == 0 {
		return nil
	}

	metricProfiles := profilesPublishingHoldoverMetric(legacyProfiles)
	if len(metricProfiles) == 0 {
		return fmt.Errorf(
			"no profiles publish holdover timeout metrics among %d legacy profiles on node %s",
			len(legacyProfiles), nodeName)
	}

	expected := make(map[string]ptpv1.PtpClockThreshold, len(metricProfiles))
	for _, profile := range metricProfiles {
		expected[profile.Reference.ProfileName] = ptpv1.PtpClockThreshold{
			HoldOverTimeout: holdoverTimeout,
		}
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("timed out waiting for holdover timeout to be set to %d for profiles on node %s",
			holdoverTimeout, nodeName)
	}

	thresholdQuery := metrics.ThresholdQuery{Node: metrics.Equals(nodeName)}
	normalizer := daemonNameNormalizer(metricProfiles)

	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, remaining, true, func(ctx context.Context) (bool, error) {
			err := metrics.AssertThresholds(ctx, prometheusAPI, thresholdQuery, expected,
				metrics.WithKeyNormalizer(normalizer))
			if err != nil {
				klog.V(tsparams.LogLevel).Infof("Holdover timeout assertion failed: %v", err)

				return false, nil
			}

			return true, nil
		})
}

// ResetHoldOverTimeouts restores holdover timeouts using the provided profiles' HardwareConfig
// pointers when present, otherwise PtpConfig. Returns a since timestamp taken before the first restore.
func ResetHoldOverTimeouts(
	client *clients.Settings, profiles []*ProfileInfo, oldHoldovers HoldOverMap,
) (time.Time, error) {
	klog.V(tsparams.LogLevel).Infof("Resetting holdover timeout to original values: %v", oldHoldovers)

	since := time.Now()
	profileByRef := make(map[ProfileReference]*ProfileInfo, len(profiles))

	for _, profile := range profiles {
		profileByRef[profile.Reference] = profile
	}

	updatedHW := make(map[*ptp.HardwareConfigBuilder]bool)

	for reference, oldHoldover := range oldHoldovers {
		profile := profileByRef[reference]
		if usesHardwareConfigHoldover(profile) {
			if updatedHW[profile.HardwareConfig] || oldHoldover == nil {
				continue
			}

			updatedHW[profile.HardwareConfig] = true

			settings, err := GetHoldoverHardwareConfigSettings(profile.HardwareConfig)
			if err != nil {
				return since, fmt.Errorf("failed to read HardwareConfig holdover for profile %s: %w",
					reference.ProfileName, err)
			}

			desired := *settings
			desired.LocalHoldoverTimeout = uint(*oldHoldover)

			if err = SetHoldoverHardwareConfigSettings(profile.HardwareConfig, desired); err != nil {
				return since, fmt.Errorf("failed to restore HardwareConfig holdover for profile %s: %w",
					reference.ProfileName, err)
			}

			continue
		}

		ptpConfig, err := reference.PullPtpConfig(client)
		if err != nil {
			return since, fmt.Errorf("failed to pull PtpConfig for profile %s: %w", reference.ProfileName, err)
		}

		profileIndex := reference.ProfileIndex
		if profileIndex < 0 || profileIndex >= len(ptpConfig.Definition.Spec.Profile) {
			return since, fmt.Errorf("failed to reset profile %s at index %d: index out of bounds",
				reference.ProfileName, profileIndex)
		}

		if oldHoldover == nil {
			ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold = nil
		} else {
			if ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold == nil {
				ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold = &ptpv1.PtpClockThreshold{}
			}

			ptpConfig.Definition.Spec.Profile[profileIndex].PtpClockThreshold.HoldOverTimeout = *oldHoldover
		}

		_, err = ptpConfig.Update()
		if err != nil {
			return since, fmt.Errorf("failed to update PtpConfig for profile %s: %w", reference.ProfileName, err)
		}
	}

	return since, nil
}

// WaitForOldHoldOverTimeouts waits for holdover timeouts to return to the values in oldHoldovers.
// HardwareConfig-backed profiles are verified via daemon Timeout=<N>s logs; legacy profiles via
// Prometheus HoldOverTimeout. Reload, log, and metric polling share the same overall deadline.
func WaitForOldHoldOverTimeouts(
	client *clients.Settings,
	prometheusAPI prometheusv1.API,
	nodeName string,
	profiles []*ProfileInfo,
	oldHoldovers HoldOverMap,
	since time.Time,
	timeout time.Duration,
	ptpVersion string,
) error {
	klog.V(tsparams.LogLevel).Infof(
		"Waiting for holdover timeout to be set to original values %v for profiles on node %s",
		oldHoldovers, nodeName)

	deadline := time.Now().Add(timeout)

	if err := waitForHardwareHoldoverReloads(
		client, nodeName, profiles, since, time.Until(deadline), ptpVersion); err != nil {
		return err
	}

	if err := waitForHardwareConfigHoldoverTimeoutsFromMap(
		client, nodeName, profiles, oldHoldovers, since, time.Until(deadline)); err != nil {
		return err
	}

	legacyProfiles := legacyHoldoverProfiles(profiles)
	metricProfiles := profilesPublishingHoldoverMetric(legacyProfiles)
	metricExpected := make(map[string]ptpv1.PtpClockThreshold, len(metricProfiles))

	for _, profile := range metricProfiles {
		oldHoldover, ok := oldHoldovers[profile.Reference]
		if !ok || oldHoldover == nil {
			continue
		}

		metricExpected[profile.Reference.ProfileName] = ptpv1.PtpClockThreshold{
			HoldOverTimeout: *oldHoldover,
		}
	}

	if len(metricExpected) == 0 {
		return nil
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("timed out waiting for holdover timeout to reset for profiles on node %s", nodeName)
	}

	thresholdQuery := metrics.ThresholdQuery{Node: metrics.Equals(nodeName)}
	normalizer := daemonNameNormalizer(metricProfiles)

	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, remaining, true, func(ctx context.Context) (bool, error) {
			err := metrics.AssertThresholds(ctx, prometheusAPI, thresholdQuery, metricExpected,
				metrics.WithKeyNormalizer(normalizer))
			if err != nil {
				klog.V(tsparams.LogLevel).Infof("Holdover timeout assertion failed: %v", err)

				return false, nil
			}

			return true, nil
		})
}

// daemonNameNormalizer returns a function that maps daemon-level profile names to spec-level ProfileName values. This
// bridges the gap between Prometheus labels (which may be qualified on 4.22+) and expected maps keyed by ProfileName.
func daemonNameNormalizer(profiles []*ProfileInfo) func(string) string {
	return func(daemonName string) string {
		for _, p := range profiles {
			if p.Reference.MatchesDaemonName(daemonName) {
				return p.Reference.ProfileName
			}
		}

		return daemonName
	}
}

func usesHardwareConfigHoldover(profile *ProfileInfo) bool {
	return profile != nil && profile.HardwareConfig != nil
}

func isHardwareConfigHoldoverReceiver(profile *ProfileInfo) bool {
	return usesHardwareConfigHoldover(profile) &&
		(profile.ProfileType == ProfileTypeTBCReceiver || profile.ProfileType == ProfileTypeDualTBCReceiver)
}

// legacyHoldoverProfiles returns profiles that use PtpClockThreshold.HoldOverTimeout rather than
// HardwareConfig LocalHoldoverTimeout.
func legacyHoldoverProfiles(profiles []*ProfileInfo) []*ProfileInfo {
	legacy := make([]*ProfileInfo, 0, len(profiles))

	for _, profile := range profiles {
		if !usesHardwareConfigHoldover(profile) {
			legacy = append(legacy, profile)
		}
	}

	return legacy
}

// profilesPublishingHoldoverMetric returns legacy profiles whose HoldOverTimeout should be asserted
// in Prometheus. When any profile in the set is HardwareConfig-backed, only HC receivers are
// included for callers that still pass mixed lists; HardwareConfig verification itself uses daemon
// Timeout=<N>s logs (compatible with 5.0 and 5.1) rather than requiring LocalHoldoverTimeout.
// Without HardwareConfig, every profile is expected to publish HoldOverTimeout.
func profilesPublishingHoldoverMetric(profiles []*ProfileInfo) []*ProfileInfo {
	hasHardwareConfig := false

	for _, profile := range profiles {
		if usesHardwareConfigHoldover(profile) {
			hasHardwareConfig = true

			break
		}
	}

	filtered := make([]*ProfileInfo, 0, len(profiles))

	for _, profile := range profiles {
		if hasHardwareConfig {
			if isHardwareConfigHoldoverReceiver(profile) {
				filtered = append(filtered, profile)
			}

			continue
		}

		filtered = append(filtered, profile)
	}

	return filtered
}

func waitForHardwareHoldoverReloads(
	client *clients.Settings,
	nodeName string,
	profiles []*ProfileInfo,
	since time.Time,
	timeout time.Duration,
	ptpVersion string,
) error {
	if client == nil || timeout <= 0 {
		return nil
	}

	seen := make(map[*ptp.HardwareConfigBuilder]bool)
	deadline := time.Now().Add(timeout)

	for _, profile := range profiles {
		if !usesHardwareConfigHoldover(profile) {
			continue
		}

		if seen[profile.HardwareConfig] {
			continue
		}

		seen[profile.HardwareConfig] = true

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timed out waiting for HardwareConfig reload for profile %s on node %s",
				profile.Reference.ProfileName, nodeName)
		}

		err := WaitForHoldoverSettingsApplied(client, nodeName, profile, since, remaining, ptpVersion)
		if err != nil {
			return fmt.Errorf("daemon did not reload after HardwareConfig holdover change for profile %s: %w",
				profile.Reference.ProfileName, err)
		}
	}

	return nil
}

func waitForHardwareConfigHoldoverTimeouts(
	client *clients.Settings,
	nodeName string,
	profiles []*ProfileInfo,
	holdoverTimeout int64,
	since time.Time,
	timeout time.Duration,
) error {
	if client == nil || timeout <= 0 {
		return nil
	}

	seen := make(map[*ptp.HardwareConfigBuilder]bool)
	deadline := time.Now().Add(timeout)

	for _, profile := range profiles {
		if !usesHardwareConfigHoldover(profile) {
			continue
		}

		if seen[profile.HardwareConfig] {
			continue
		}

		seen[profile.HardwareConfig] = true

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf(
				"timed out waiting for HardwareConfig holdover Timeout=%ds for profile %s on node %s",
				holdoverTimeout, profile.Reference.ProfileName, nodeName)
		}

		err := daemonlogs.WaitForHardwareConfigHoldoverTimeout(
			client, nodeName, holdoverTimeout,
			daemonlogs.WithStartTime(since),
			daemonlogs.WithTimeout(remaining))
		if err != nil {
			return fmt.Errorf(
				"daemon did not apply HardwareConfig holdover Timeout=%ds for profile %s: %w",
				holdoverTimeout, profile.Reference.ProfileName, err)
		}
	}

	return nil
}

func waitForHardwareConfigHoldoverTimeoutsFromMap(
	client *clients.Settings,
	nodeName string,
	profiles []*ProfileInfo,
	oldHoldovers HoldOverMap,
	since time.Time,
	timeout time.Duration,
) error {
	if client == nil || timeout <= 0 {
		return nil
	}

	seen := make(map[*ptp.HardwareConfigBuilder]bool)
	deadline := time.Now().Add(timeout)

	for _, profile := range profiles {
		if !usesHardwareConfigHoldover(profile) {
			continue
		}

		if seen[profile.HardwareConfig] {
			continue
		}

		oldHoldover, ok := oldHoldovers[profile.Reference]
		if !ok || oldHoldover == nil {
			continue
		}

		seen[profile.HardwareConfig] = true

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf(
				"timed out waiting for HardwareConfig holdover restore Timeout=%ds for profile %s on node %s",
				*oldHoldover, profile.Reference.ProfileName, nodeName)
		}

		err := daemonlogs.WaitForHardwareConfigHoldoverTimeout(
			client, nodeName, *oldHoldover,
			daemonlogs.WithStartTime(since),
			daemonlogs.WithTimeout(remaining))
		if err != nil {
			return fmt.Errorf(
				"daemon did not restore HardwareConfig holdover Timeout=%ds for profile %s: %w",
				*oldHoldover, profile.Reference.ProfileName, err)
		}
	}

	return nil
}

// GetHoldoverSettings reads holdover settings for the profile, dispatching to the HardwareConfig CR path
// (4.22+/GNR-D T-BC or T-GM) when one is associated, or the PtpConfig plugin path otherwise.
func GetHoldoverSettings(client *clients.Settings, profileInfo *ProfileInfo) (*HoldoverPluginSettings, error) {
	if profileInfo.HardwareConfig != nil {
		return GetHoldoverHardwareConfigSettings(profileInfo.HardwareConfig)
	}

	ptpProfile, err := profileInfo.PullProfile(client)
	if err != nil {
		return nil, err
	}

	return GetHoldoverPluginSettings(ptpProfile)
}

// ApplyHoldoverSettings writes holdover settings for the profile, dispatching to the HardwareConfig CR path
// (4.22+/GNR-D T-BC or T-GM) when one is associated, or the PtpConfig plugin path otherwise.
func ApplyHoldoverSettings(
	client *clients.Settings, profileInfo *ProfileInfo, settings HoldoverPluginSettings) error {
	if profileInfo.HardwareConfig != nil {
		return SetHoldoverHardwareConfigSettings(profileInfo.HardwareConfig, settings)
	}

	ptpConfig, err := profileInfo.Reference.PullPtpConfig(client)
	if err != nil {
		return err
	}

	ptpProfile := &ptpConfig.Definition.Spec.Profile[profileInfo.Reference.ProfileIndex]

	if err = SetHoldoverPluginSettings(ptpProfile, settings); err != nil {
		return err
	}

	_, err = ptpConfig.Update()

	return err
}

// WaitForHoldoverSettingsApplied waits for the daemon to acknowledge a holdover settings change.
// HardwareConfig changes emit "Successfully applied profile"; PtpConfig changes emit "All profiles applied" (4.22+)
// or "load profiles" (pre-4.22).
func WaitForHoldoverSettingsApplied(
	client *clients.Settings, nodeName string, profileInfo *ProfileInfo,
	since time.Time, timeout time.Duration, ptpVersion string) error {
	if profileInfo.HardwareConfig != nil {
		return daemonlogs.WaitForHardwareConfigLoad(client, nodeName,
			daemonlogs.WithStartTime(since),
			daemonlogs.WithTimeout(timeout))
	}

	return daemonlogs.WaitForProfileLoad(client, nodeName,
		daemonlogs.WithStartTime(since),
		daemonlogs.WithTimeout(timeout),
		daemonlogs.WithPTPVersion(ptpVersion))
}
