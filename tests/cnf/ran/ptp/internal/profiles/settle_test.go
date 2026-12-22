//go:build unit_test

package profiles

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// managedFieldsEntry builds a managedFields entry for manager, with the given write time. A nil time produces an
// entry without a timestamp, which is what the API server records for some legacy writers.
func managedFieldsEntry(manager string, writeTime *time.Time) metav1.ManagedFieldsEntry {
	entry := metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate}

	if writeTime != nil {
		entry.Time = &metav1.Time{Time: *writeTime}
	}

	return entry
}

func TestLatestManagedFieldsTime(t *testing.T) {
	t.Parallel()

	var (
		oldest = time.Date(2026, time.March, 1, 10, 0, 0, 0, time.UTC)
		middle = time.Date(2026, time.March, 1, 10, 5, 0, 0, time.UTC)
		latest = time.Date(2026, time.March, 1, 10, 9, 30, 0, time.UTC)
	)

	testCases := []struct {
		name          string
		managedFields []metav1.ManagedFieldsEntry
		expected      time.Time
	}{
		{
			name:          "nil managedFields",
			managedFields: nil,
			expected:      time.Time{},
		},
		{
			name:          "empty managedFields",
			managedFields: []metav1.ManagedFieldsEntry{},
			expected:      time.Time{},
		},
		{
			name: "every entry missing a timestamp",
			managedFields: []metav1.ManagedFieldsEntry{
				managedFieldsEntry("ptp-operator", nil),
				managedFieldsEntry("kubectl", nil),
			},
			expected: time.Time{},
		},
		{
			name:          "single entry with a timestamp",
			managedFields: []metav1.ManagedFieldsEntry{managedFieldsEntry("ptp-operator", &middle)},
			expected:      middle,
		},
		{
			name: "mixed entries with and without timestamps",
			managedFields: []metav1.ManagedFieldsEntry{
				managedFieldsEntry("legacy-writer", nil),
				managedFieldsEntry("ptp-operator", &middle),
				managedFieldsEntry("another-legacy-writer", nil),
			},
			expected: middle,
		},
		{
			name: "multiple timestamps returns the latest",
			managedFields: []metav1.ManagedFieldsEntry{
				managedFieldsEntry("ptp-operator", &oldest),
				managedFieldsEntry("eco-gotests", &latest),
				managedFieldsEntry("kubectl", &middle),
			},
			expected: latest,
		},
		{
			name: "latest first is still returned",
			managedFields: []metav1.ManagedFieldsEntry{
				managedFieldsEntry("eco-gotests", &latest),
				managedFieldsEntry("ptp-operator", &oldest),
			},
			expected: latest,
		},
		{
			name: "duplicate latest timestamps",
			managedFields: []metav1.ManagedFieldsEntry{
				managedFieldsEntry("ptp-operator", &latest),
				managedFieldsEntry("eco-gotests", &latest),
			},
			expected: latest,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := latestManagedFieldsTime(testCase.managedFields)

			assert.True(t, testCase.expected.Equal(actual),
				"expected %s but got %s", testCase.expected, actual)
		})
	}
}

// TestLatestManagedFieldsTimeZeroIsDetectable covers the contract Settle relies on: an object whose managedFields
// carry no timestamp yields a zero time, which Settle uses to skip the reconciliation check rather than compare
// process ages against a meaningless baseline.
func TestLatestManagedFieldsTimeZeroIsDetectable(t *testing.T) {
	t.Parallel()

	assert.True(t, latestManagedFieldsTime(nil).IsZero())

	writeTime := time.Date(2026, time.March, 1, 10, 0, 0, 0, time.UTC)
	assert.False(t, latestManagedFieldsTime(
		[]metav1.ManagedFieldsEntry{managedFieldsEntry("ptp-operator", &writeTime)}).IsZero())
}
