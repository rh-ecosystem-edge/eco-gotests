//go:build unit_test

package metrics

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/iface"
	"github.com/stretchr/testify/assert"
)

func TestClockStateQueryInterfaceLabel(t *testing.T) {
	testCases := []struct {
		name     string
		query    ClockStateQuery
		expected string
	}{
		{
			name: "multiple aliases preserve balanced regex",
			query: ClockStateQuery{
				Interface: Includes(iface.Alias("ens1fx"), iface.Alias("ens2fx")),
			},
			expected: `=~"(ens1fx|ens2fx)"`,
		},
		{
			name: "canonical alias remains exact",
			query: ClockStateQuery{
				Interface: Equals(iface.Alias("ens1fx")),
			},
			expected: `="ens1fx"`,
		},
		{
			name: "clock realtime remains exact",
			query: ClockStateQuery{
				Interface: Equals(iface.ClockRealtime),
			},
			expected: `="CLOCK_REALTIME"`,
		},
		{
			name:     "unset interface excludes master",
			query:    ClockStateQuery{},
			expected: `!="master"`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			label := testCase.query.ToMetricQuery().Labels[KeyInterface]

			assert.Equal(t, testCase.expected, label.String())
		})
	}
}

func TestProcessRestartCountQuery(t *testing.T) {
	testCases := []struct {
		name     string
		query    ProcessRestartCountQuery
		expected map[PtpMetricKey]string
	}{
		{
			name: "all labels set",
			query: ProcessRestartCountQuery{
				Process: Equals(ProcessTS2PHC),
				Node:    Equals("worker-0"),
				Config:  Equals("ptp4l.0.config"),
			},
			expected: map[PtpMetricKey]string{
				KeyProcess: `="ts2phc"`,
				KeyNode:    `="worker-0"`,
				KeyConfig:  `="ptp4l.0.config"`,
			},
		},
		{
			name: "process label matches multiple processes",
			query: ProcessRestartCountQuery{
				Process: Includes(ProcessPTP4L, ProcessPHC2SYS),
				Node:    Equals("worker-0"),
			},
			expected: map[PtpMetricKey]string{
				KeyProcess: `=~"(ptp4l|phc2sys)"`,
				KeyNode:    `="worker-0"`,
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			metricQuery := testCase.query.ToMetricQuery()

			assert.Equal(t, MetricProcessRestartCount, metricQuery.Metric)

			for key, expected := range testCase.expected {
				assert.Equal(t, expected, metricQuery.Labels[key].String(), "label %s", key)
			}
		})
	}
}

// TestProcessRestartCountQueryOmitsUnsetLabels ensures an unset Config label does not appear in the rendered PromQL,
// so the query matches every config on the node rather than one with an empty config label.
func TestProcessRestartCountQueryOmitsUnsetLabels(t *testing.T) {
	query := ProcessRestartCountQuery{
		Process: Equals(ProcessPTP4L),
		Node:    Equals("worker-0"),
	}

	assert.True(t, query.ToMetricQuery().Labels[KeyConfig].IsZero())
	assert.NotContains(t, query.ToMetricQuery().String(), string(KeyConfig))
}
