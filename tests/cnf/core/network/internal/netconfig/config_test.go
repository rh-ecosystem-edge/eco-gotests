//go:build unit_test

package netconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewNetConfigMalformedMustGatherMaxPerSuite(t *testing.T) {
	t.Setenv("ECO_CNF_CORE_NET_MUST_GATHER_MAX_PER_SUITE", "not-a-number")

	cfg := NewNetConfig()
	require.NotNil(t, cfg)
	assert.Equal(t, 3, cfg.MustGatherMaxPerSuite)
}

func TestNewNetConfigMustGatherMaxPerSuiteOverride(t *testing.T) {
	t.Setenv("ECO_CNF_CORE_NET_MUST_GATHER_MAX_PER_SUITE", "5")

	cfg := NewNetConfig()
	require.NotNil(t, cfg)
	assert.Equal(t, 5, cfg.MustGatherMaxPerSuite)
}
