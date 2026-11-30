package mustgather

import (
	"os"
	"strconv"
	"sync"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
)

const (
	envMustGatherMaxPerSuite = "ECO_CNF_CORE_NET_MUST_GATHER_MAX_PER_SUITE"
	defaultMaxGatherPerSuite = 1
	unlimitedGatherPerSuite  = 0
)

var (
	gatherRunsMu sync.Mutex
	gatherRuns   = map[string]int{}
)

// maxGatherRunsPerSuite returns how many successful must-gather runs are allowed per suite process.
// Zero means unlimited. Default is 1 from netconfig when the env var is unset.
func maxGatherRunsPerSuite() int {
	if value := os.Getenv(envMustGatherMaxPerSuite); value != "" {
		limit, err := strconv.Atoi(value)
		if err == nil && limit >= 0 {
			return limit
		}
	}

	return configuredMaxGatherPerSuite()
}

func configuredMaxGatherPerSuite() int {
	if NetConfig != nil {
		return NetConfig.MustGatherMaxPerSuite
	}

	return defaultMaxGatherPerSuite
}

// gatherAllowed reports whether feature can run another cluster must-gather.
// A failed attempt is not counted. recordGatherSuccess records one saved archive.
func gatherAllowed(feature string) bool {
	limit := maxGatherRunsPerSuite()
	if limit == unlimitedGatherPerSuite {
		return true
	}

	gatherRunsMu.Lock()
	defer gatherRunsMu.Unlock()

	return gatherRuns[feature] < limit
}

func recordGatherSuccess(feature string) {
	if maxGatherRunsPerSuite() == unlimitedGatherPerSuite {
		return
	}

	gatherRunsMu.Lock()
	defer gatherRunsMu.Unlock()

	gatherRuns[feature]++
}
