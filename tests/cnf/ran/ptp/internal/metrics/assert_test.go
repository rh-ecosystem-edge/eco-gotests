//go:build unit_test

package metrics

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildActualThresholdsMapsLocalHoldoverTimeout(t *testing.T) {
	t.Parallel()

	vector := model.Vector{
		&model.Sample{
			Metric: model.Metric{
				model.LabelName(KeyProfile):   "gnrd-bc-tr_01-bc-tr",
				model.LabelName(KeyThreshold): model.LabelValue(ThresholdLocalHoldoverTimeout),
			},
			Value: 180,
		},
	}

	actual, err := buildActualThresholds(vector, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(180), actual["gnrd-bc-tr_01-bc-tr"].HoldOverTimeout)
}

func TestBuildActualThresholdsPreferHoldOverTimeoutOverLocal(t *testing.T) {
	t.Parallel()

	vector := model.Vector{
		&model.Sample{
			Metric: model.Metric{
				model.LabelName(KeyProfile):   "profile-a",
				model.LabelName(KeyThreshold): model.LabelValue(ThresholdLocalHoldoverTimeout),
			},
			Value: 360,
		},
		&model.Sample{
			Metric: model.Metric{
				model.LabelName(KeyProfile):   "profile-a",
				model.LabelName(KeyThreshold): model.LabelValue(ThresholdHoldoverTimeout),
			},
			Value: 60,
		},
	}

	actual, err := buildActualThresholds(vector, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(60), actual["profile-a"].HoldOverTimeout)
}

func TestBuildActualThresholdsKeepsCanonicalZeroHoldOverTimeout(t *testing.T) {
	t.Parallel()

	vector := model.Vector{
		&model.Sample{
			Metric: model.Metric{
				model.LabelName(KeyProfile):   "profile-a",
				model.LabelName(KeyThreshold): model.LabelValue(ThresholdHoldoverTimeout),
			},
			Value: 0,
		},
		&model.Sample{
			Metric: model.Metric{
				model.LabelName(KeyProfile):   "profile-a",
				model.LabelName(KeyThreshold): model.LabelValue(ThresholdLocalHoldoverTimeout),
			},
			Value: 14400,
		},
	}

	actual, err := buildActualThresholds(vector, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), actual["profile-a"].HoldOverTimeout)
}
