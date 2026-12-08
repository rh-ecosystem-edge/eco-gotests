//go:build unit_test

package ztpfwinittools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSpokeNameUsesAPIHostname(t *testing.T) {
	require.Equal(t, "spoke-b", clusterNameFromServer("https://api.spoke-b.example.org:6443"))
	require.Equal(t, "spoke-a", clusterNameFromServer("https://api-int.spoke-a.example.org:6443"))
	require.Empty(t, clusterNameFromServer("https://192.0.2.15:6443"))
	require.Empty(t, clusterNameFromServer("https://proxy.example.org/api.spoke-a.example.org"))
}
