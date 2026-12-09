//go:build unit_test

package profiles

import (
	"testing"
	"time"

	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/processes"
	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"
)

func TestHasProcessDowntimeThresholds(t *testing.T) {
	testCases := []struct {
		name     string
		profile  *ptpv1.PtpProfile
		expected bool
	}{
		{name: "nil profile", profile: nil, expected: false},
		{name: "no clock threshold", profile: &ptpv1.PtpProfile{}, expected: false},
		{
			name: "clock threshold without downtime thresholds",
			profile: &ptpv1.PtpProfile{
				PtpClockThreshold: &ptpv1.PtpClockThreshold{HoldOverTimeout: 30},
			},
			expected: false,
		},
		{
			name: "empty downtime thresholds still counts as configured",
			profile: &ptpv1.PtpProfile{
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					ProcessDowntimeThresholds: &ptpv1.ProcessDowntimeThresholds{},
				},
			},
			expected: true,
		},
		{
			name: "configured downtime thresholds",
			profile: &ptpv1.PtpProfile{
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					ProcessDowntimeThresholds: &ptpv1.ProcessDowntimeThresholds{Ts2phc: ptr.To(12)},
				},
			},
			expected: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, HasProcessDowntimeThresholds(testCase.profile))
		})
	}
}

func TestProcessDowntimeThresholdsMatch(t *testing.T) {
	withThresholds := func(thresholds *ptpv1.ProcessDowntimeThresholds) *ptpv1.PtpProfile {
		return &ptpv1.PtpProfile{
			PtpClockThreshold: &ptpv1.PtpClockThreshold{ProcessDowntimeThresholds: thresholds},
		}
	}

	testCases := []struct {
		name      string
		profile   *ptpv1.PtpProfile
		threshold time.Duration
		expected  bool
	}{
		{name: "nil profile", profile: nil, threshold: 30 * time.Second, expected: false},
		{name: "no downtime thresholds", profile: &ptpv1.PtpProfile{}, threshold: 30 * time.Second, expected: false},
		{
			name: "all three match",
			profile: withThresholds(&ptpv1.ProcessDowntimeThresholds{
				Ptp4l: ptr.To(30), Phc2sys: ptr.To(30), Ts2phc: ptr.To(30),
			}),
			threshold: 30 * time.Second,
			expected:  true,
		},
		{
			name: "zero matches zero",
			profile: withThresholds(&ptpv1.ProcessDowntimeThresholds{
				Ptp4l: ptr.To(0), Phc2sys: ptr.To(0), Ts2phc: ptr.To(0),
			}),
			threshold: 0,
			expected:  true,
		},
		{
			name: "one process differs",
			profile: withThresholds(&ptpv1.ProcessDowntimeThresholds{
				Ptp4l: ptr.To(30), Phc2sys: ptr.To(1), Ts2phc: ptr.To(30),
			}),
			threshold: 30 * time.Second,
			expected:  false,
		},
		{
			name: "unset process does not match even at the API default",
			profile: withThresholds(&ptpv1.ProcessDowntimeThresholds{
				Ptp4l: ptr.To(5), Phc2sys: ptr.To(5),
			}),
			threshold: DefaultProcessDowntimeThreshold,
			expected:  false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, processDowntimeThresholdsMatch(testCase.profile, testCase.threshold))
		})
	}
}

func TestGetProcessDowntimeThresholds(t *testing.T) {
	testCases := []struct {
		name     string
		profile  *ptpv1.PtpProfile
		expected map[processes.PtpProcess]time.Duration
	}{
		{
			name:    "nil profile falls back to the API defaults",
			profile: nil,
			expected: map[processes.PtpProcess]time.Duration{
				processes.Ptp4l:   DefaultProcessDowntimeThreshold,
				processes.Phc2sys: DefaultProcessDowntimeThreshold,
				processes.Ts2phc:  DefaultProcessDowntimeThreshold,
			},
		},
		{
			name:    "profile without a clock threshold falls back to the API defaults",
			profile: &ptpv1.PtpProfile{},
			expected: map[processes.PtpProcess]time.Duration{
				processes.Ptp4l:   DefaultProcessDowntimeThreshold,
				processes.Phc2sys: DefaultProcessDowntimeThreshold,
				processes.Ts2phc:  DefaultProcessDowntimeThreshold,
			},
		},
		{
			name: "clock threshold without downtime thresholds falls back to the API defaults",
			profile: &ptpv1.PtpProfile{
				PtpClockThreshold: &ptpv1.PtpClockThreshold{HoldOverTimeout: 30},
			},
			expected: map[processes.PtpProcess]time.Duration{
				processes.Ptp4l:   DefaultProcessDowntimeThreshold,
				processes.Phc2sys: DefaultProcessDowntimeThreshold,
				processes.Ts2phc:  DefaultProcessDowntimeThreshold,
			},
		},
		{
			name: "configured processes override the defaults and unset ones keep them",
			profile: &ptpv1.PtpProfile{
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					ProcessDowntimeThresholds: &ptpv1.ProcessDowntimeThresholds{
						Ts2phc: ptr.To(12),
						Ptp4l:  ptr.To(0),
					},
				},
			},
			expected: map[processes.PtpProcess]time.Duration{
				processes.Ptp4l:   0,
				processes.Phc2sys: DefaultProcessDowntimeThreshold,
				processes.Ts2phc:  12 * time.Second,
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, GetProcessDowntimeThresholds(testCase.profile))
		})
	}
}
