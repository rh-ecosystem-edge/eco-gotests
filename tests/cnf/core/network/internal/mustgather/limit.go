package mustgather

import (
	"os"
	"strconv"
	"sync"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
)

const (
	envMustGatherMaxPerSuite = "ECO_CNF_CORE_NET_MUST_GATHER_MAX_PER_SUITE"
	defaultMaxGatherPerSuite = 10
	unlimitedGatherPerSuite  = 0
)

var (
	gatherRunsMu sync.Mutex
	gatherRuns   = map[string]int{}
)

// maxGatherRunsPerSuite returns how many must-gather attempts are allowed per suite process.
// Zero means unlimited. Default is 10 from netconfig when the env var is unset.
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
// Success and failure/timeout each consume one attempt via recordGatherAttempt.
func gatherAllowed(feature string) bool {
	limit := maxGatherRunsPerSuite()
	if limit == unlimitedGatherPerSuite {
		return true
	}

	gatherRunsMu.Lock()
	defer gatherRunsMu.Unlock()

	return gatherRuns[feature] < limit
}

func recordGatherAttempt(feature string) {
	if maxGatherRunsPerSuite() == unlimitedGatherPerSuite {
		return
	}

	gatherRunsMu.Lock()
	defer gatherRunsMu.Unlock()

	gatherRuns[feature]++
}
