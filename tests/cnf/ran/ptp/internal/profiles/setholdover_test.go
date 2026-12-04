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

func TestHasHardwareConfigHoldover(t *testing.T) {
	t.Parallel()

	assert.False(t, hasHardwareConfigHoldover(nil))
	assert.False(t, hasHardwareConfigHoldover([]*ProfileInfo{
		{ProfileType: ProfileTypeOC},
	}))
	assert.True(t, hasHardwareConfigHoldover([]*ProfileInfo{
		{ProfileType: ProfileTypeTBCReceiver, HardwareConfig: &ptp.HardwareConfigBuilder{}},
	}))
}

func TestPublishesLegacyHoldOverTimeoutMetric(t *testing.T) {
	t.Parallel()

	assert.False(t, publishesLegacyHoldOverTimeoutMetric(nil))
	assert.False(t, publishesLegacyHoldOverTimeoutMetric(&ProfileInfo{
		ProfileType:    ProfileTypeTBCReceiver,
		HardwareConfig: &ptp.HardwareConfigBuilder{},
	}))
	assert.False(t, publishesLegacyHoldOverTimeoutMetric(&ProfileInfo{
		ProfileType: ProfileTypeTBCTransmitter,
	}))
	assert.True(t, publishesLegacyHoldOverTimeoutMetric(&ProfileInfo{
		ProfileType: ProfileTypeOC,
	}))
	assert.True(t, publishesLegacyHoldOverTimeoutMetric(&ProfileInfo{
		ProfileType: ProfileTypeTBCReceiver,
	}))
}

func TestHoldOverProfilesForChangePrefersHardwareConfigReceivers(t *testing.T) {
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

	selected := HoldOverProfilesForChange(transmitter, []*ProfileInfo{transmitter, receiver})
	assert.Equal(t, []*ProfileInfo{receiver}, selected)
}

func TestHoldOverProfilesForChangeRedirectsHardwareConfigTransmitter(t *testing.T) {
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

	selected := HoldOverProfilesForChange(transmitter, []*ProfileInfo{transmitter, receiver})
	assert.Equal(t, []*ProfileInfo{receiver}, selected)
}

func TestHoldOverProfilesForChangeKeepsPreferredWithoutHardwareConfigPeers(t *testing.T) {
	t.Parallel()

	preferred := &ProfileInfo{
		ProfileType: ProfileTypeOC,
		Reference:   ProfileReference{ProfileName: "oc"},
	}

	selected := HoldOverProfilesForChange(preferred, []*ProfileInfo{preferred})
	assert.Equal(t, []*ProfileInfo{preferred}, selected)
}

func TestHoldOverProfilesForChangeKeepsPreferredWithHardwareConfig(t *testing.T) {
	t.Parallel()

	preferred := &ProfileInfo{
		ProfileType:    ProfileTypeTBCReceiver,
		Reference:      ProfileReference{ProfileName: "01-bc-tr"},
		HardwareConfig: &ptp.HardwareConfigBuilder{},
	}

	selected := HoldOverProfilesForChange(preferred, []*ProfileInfo{preferred})
	assert.Equal(t, []*ProfileInfo{preferred}, selected)
}
