//go:build unit_test

package events

import (
	"testing"
	"time"

	"github.com/redhat-cne/sdk-go/pkg/event"
	"github.com/redhat-cne/sdk-go/pkg/types"
	"github.com/stretchr/testify/assert"
)

func TestBefore(t *testing.T) {
	cutoff := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)

	testCases := []struct {
		name      string
		eventTime *types.Timestamp
		expected  bool
	}{
		{name: "event without a time", eventTime: nil, expected: false},
		{name: "event before the cutoff", eventTime: &types.Timestamp{Time: cutoff.Add(-time.Second)}, expected: true},
		{name: "event at the cutoff", eventTime: &types.Timestamp{Time: cutoff}, expected: false},
		{name: "event after the cutoff", eventTime: &types.Timestamp{Time: cutoff.Add(time.Second)}, expected: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, Before(cutoff).Filter(event.Event{Time: testCase.eventTime}))
		})
	}
}
