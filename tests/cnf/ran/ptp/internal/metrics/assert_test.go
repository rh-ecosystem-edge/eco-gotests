//go:build unit_test

package metrics

import (
	"context"
	"testing"
	"time"

	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
)

// fakeQueryAPI implements the Query method of prometheusv1.API, returning a single sample whose value is chosen by
// valueAt for the query time. Calling any other method panics.
type fakeQueryAPI struct {
	prometheusv1.API
	valueAt func(time.Time) float64
	calls   int
}

func (api *fakeQueryAPI) Query(
	_ context.Context, _ string, ts time.Time, _ ...prometheusv1.Option) (model.Value, prometheusv1.Warnings, error) {
	api.calls++

	return model.Vector{&model.Sample{
		Value:     model.SampleValue(api.valueAt(ts)),
		Timestamp: model.TimeFromUnixNano(ts.UnixNano()),
	}}, nil, nil
}

func TestAssertQueryStrictStability(t *testing.T) {
	const (
		pollInterval   = 5 * time.Second
		stableDuration = 20 * time.Second
	)

	// The window lies entirely in the past so every poll runs immediately.
	startTime := time.Now().Add(-time.Minute).Truncate(time.Second)
	badAt := startTime.Add(pollInterval)

	valueWithBlip := func(ts time.Time) float64 {
		if ts.Equal(badAt) {
			return float64(ClockStateFreerun)
		}

		return float64(ClockStateLocked)
	}

	testCases := []struct {
		name          string
		valueAt       func(time.Time) float64
		strict        bool
		expectError   bool
		expectedCalls int
	}{
		{
			name:          "strict fails at the first failed poll",
			valueAt:       valueWithBlip,
			strict:        true,
			expectError:   true,
			expectedCalls: 2,
		},
		{
			name:          "non-strict recovers after a failed poll",
			valueAt:       valueWithBlip,
			strict:        false,
			expectError:   false,
			expectedCalls: 7,
		},
		{
			name:          "strict passes when every poll in the window holds",
			valueAt:       func(time.Time) float64 { return float64(ClockStateLocked) },
			strict:        true,
			expectError:   false,
			expectedCalls: 5,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			client := &fakeQueryAPI{valueAt: testCase.valueAt}

			options := []QueryAssertOption{
				AssertWithStartTime(startTime),
				AssertWithPollInterval(pollInterval),
				AssertWithStableDuration(stableDuration),
				AssertWithTimeout(2 * time.Minute),
			}
			if testCase.strict {
				options = append(options, AssertWithStrictStability())
			}

			err := AssertQuery(context.TODO(), client, ClockStateQuery{Node: Equals("worker-0")},
				ClockStateLocked, options...)

			if testCase.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, testCase.expectedCalls, client.calls)
		})
	}
}
