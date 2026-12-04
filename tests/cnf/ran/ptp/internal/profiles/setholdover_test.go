//go:build unit_test

package profiles

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ptp"
	"github.com/stretchr/testify/assert"
)

func TestIsHardwareConfigHoldoverReceiver(t *testing.T) {
	t.Parallel()

	receiver := &ProfileInfo{
		ProfileType:    ProfileTypeTBCReceiver,
		HardwareConfig: &ptp.HardwareConfigBuilder{},
	}
	transmitter := &ProfileInfo{
		ProfileType:    ProfileTypeTBCTransmitter,
		HardwareConfig: &ptp.HardwareConfigBuilder{},
	}
	legacy := &ProfileInfo{ProfileType: ProfileTypeOC}

	assert.True(t, isHardwareConfigHoldoverReceiver(receiver))
	assert.False(t, isHardwareConfigHoldoverReceiver(transmitter))
	assert.False(t, isHardwareConfigHoldoverReceiver(legacy))
}

func TestProfilesPublishingHoldoverMetricWithHardwareConfigIgnoresTransmittersAndLegacy(t *testing.T) {
	t.Parallel()

	hardwareConfig := &ptp.HardwareConfigBuilder{}
	profiles := []*ProfileInfo{
		{ProfileType: ProfileTypeTBCTransmitter, Reference: ProfileReference{ProfileName: "00-bc-tt"}},
		{
			ProfileType:    ProfileTypeTBCReceiver,
			Reference:      ProfileReference{ProfileName: "01-bc-tr"},
			HardwareConfig: hardwareConfig,
		},
		{
			ProfileType: ProfileTypeTBCTransmitter, HardwareConfig: hardwareConfig,
			Reference: ProfileReference{ProfileName: "tt-hc"},
		},
	}

	filtered := profilesPublishingHoldoverMetric(profiles)
	assert.Len(t, filtered, 1)
	assert.Equal(t, "01-bc-tr", filtered[0].Reference.ProfileName)
}

func TestProfilesPublishingHoldoverMetricWithoutHardwareConfigKeepsAll(t *testing.T) {
	t.Parallel()

	profiles := []*ProfileInfo{
		{ProfileType: ProfileTypeTBCTransmitter, Reference: ProfileReference{ProfileName: "tt"}},
		{ProfileType: ProfileTypeOC, Reference: ProfileReference{ProfileName: "oc"}},
	}

	filtered := profilesPublishingHoldoverMetric(profiles)
	assert.Len(t, filtered, 2)
}

func TestProfilesPublishingHoldoverMetricHardwareConfigTransmitterOnlyIsEmpty(t *testing.T) {
	t.Parallel()

	profiles := []*ProfileInfo{
		{
			ProfileType:    ProfileTypeTBCTransmitter,
			Reference:      ProfileReference{ProfileName: "00-bc-tt"},
			HardwareConfig: &ptp.HardwareConfigBuilder{},
		},
	}

	filtered := profilesPublishingHoldoverMetric(profiles)
	assert.Empty(t, filtered)
}

func TestProfilesPublishingHoldoverMetricMixedKeepsOnlyHardwareConfigReceiver(t *testing.T) {
	t.Parallel()

	hardwareConfig := &ptp.HardwareConfigBuilder{}
	profiles := []*ProfileInfo{
		{ProfileType: ProfileTypeOC, Reference: ProfileReference{ProfileName: "legacy-oc"}},
		{
			ProfileType:    ProfileTypeTBCReceiver,
			Reference:      ProfileReference{ProfileName: "01-bc-tr"},
			HardwareConfig: hardwareConfig,
		},
		{
			ProfileType:    ProfileTypeTBCTransmitter,
			Reference:      ProfileReference{ProfileName: "00-bc-tt"},
			HardwareConfig: hardwareConfig,
		},
	}

	filtered := profilesPublishingHoldoverMetric(profiles)
	assert.Len(t, filtered, 1)
	assert.Equal(t, "01-bc-tr", filtered[0].Reference.ProfileName)
}

func TestHoldoverProfilesForChangePrefersHardwareConfigReceivers(t *testing.T) {
	t.Parallel()

	hardwareConfig := &ptp.HardwareConfigBuilder{}
	transmitter := &ProfileInfo{
		ProfileType: ProfileTypeTBCTransmitter,
		Reference:   ProfileReference{ProfileName: "00-bc-tt"},
	}
	receiver := &ProfileInfo{
		ProfileType:    ProfileTypeTBCReceiver,
		Reference:      ProfileReference{ProfileName: "01-bc-tr"},
		HardwareConfig: hardwareConfig,
	}

	selected := HoldoverProfilesForChange(transmitter, []*ProfileInfo{transmitter, receiver})
	assert.Equal(t, []*ProfileInfo{receiver}, selected)
}

func TestHoldoverProfilesForChangeRedirectsHardwareConfigTransmitter(t *testing.T) {
	t.Parallel()

	hardwareConfig := &ptp.HardwareConfigBuilder{}
	transmitter := &ProfileInfo{
		ProfileType:    ProfileTypeTBCTransmitter,
		Reference:      ProfileReference{ProfileName: "00-bc-tt"},
		HardwareConfig: hardwareConfig,
	}
	receiver := &ProfileInfo{
		ProfileType:    ProfileTypeTBCReceiver,
		Reference:      ProfileReference{ProfileName: "01-bc-tr"},
		HardwareConfig: hardwareConfig,
	}

	selected := HoldoverProfilesForChange(transmitter, []*ProfileInfo{transmitter, receiver})
	assert.Equal(t, []*ProfileInfo{receiver}, selected)
}

func TestHoldoverProfilesForChangeKeepsPreferredWithoutHardwareConfigPeers(t *testing.T) {
	t.Parallel()

	preferred := &ProfileInfo{
		ProfileType: ProfileTypeOC,
		Reference:   ProfileReference{ProfileName: "oc"},
	}

	selected := HoldoverProfilesForChange(preferred, []*ProfileInfo{preferred})
	assert.Equal(t, []*ProfileInfo{preferred}, selected)
}

func TestHoldoverProfilesForChangeKeepsPreferredWithHardwareConfig(t *testing.T) {
	t.Parallel()

	preferred := &ProfileInfo{
		ProfileType:    ProfileTypeTBCReceiver,
		Reference:      ProfileReference{ProfileName: "01-bc-tr"},
		HardwareConfig: &ptp.HardwareConfigBuilder{},
	}

	selected := HoldoverProfilesForChange(preferred, []*ProfileInfo{preferred})
	assert.Equal(t, []*ProfileInfo{preferred}, selected)
}
