package upgradeinittools

import (
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/upgradeconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
)

var (
	// HubAPIClient provides API access to the ACM hub cluster.
	HubAPIClient *clients.Settings
	// SpokeAPIClient provides API access to the managed spoke cluster. Nil when no spoke
	// kubeconfig is configured; the upgrade test then skips the spoke-side assertions and
	// relies on CGU completion alone.
	SpokeAPIClient *clients.Settings
	// UpgradeConfig provides access to the core upgrade test configuration.
	UpgradeConfig *upgradeconfig.UpgradeConfig
)

func init() {
	UpgradeConfig = upgradeconfig.NewUpgradeConfig()
	HubAPIClient = inittools.APIClient
	SpokeAPIClient = UpgradeConfig.SpokeAPIClient
}
