package mustgather

import (
	"os"
	"strconv"
	"sync"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
)

const (
	envMustGatherMaxPerSuite = "ECO_CNF_CORE_NET_MUST_GATHER_MAX_PER_SUITE"
	defaultMaxGatherPerSuite = 3
	unlimitedGatherPerSuite  = 0
)

var (
	gatherRunsMu sync.Mutex
	gatherRuns   = map[string]int{}
)

// maxGatherRunsPerSuite returns how many must-gather runs are allowed per suite process.
// Zero means unlimited. Default is 3 from netconfig when the env var is unset.
func maxGatherRunsPerSuite() int {
	if value := os.Getenv(envMustGatherMaxPerSuite); value != "" {
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 0 {
			return defaultMaxGatherPerSuite
		}

		return limit
	}

	if NetConfig != nil {
		return NetConfig.MustGatherMaxPerSuite
	}

	return defaultMaxGatherPerSuite
}

// claimGatherRun reserves one must-gather attempt for feature when under the per-suite limit.
func claimGatherRun(feature string) bool {
	limit := maxGatherRunsPerSuite()
	if limit == unlimitedGatherPerSuite {
		return true
	}

	gatherRunsMu.Lock()
	defer gatherRunsMu.Unlock()

	if gatherRuns[feature] >= limit {
		return false
	}

	gatherRuns[feature]++

	return true
}

func resetGatherRunCountsForTest() {
	gatherRunsMu.Lock()
	defer gatherRunsMu.Unlock()

	gatherRuns = map[string]int{}
}
