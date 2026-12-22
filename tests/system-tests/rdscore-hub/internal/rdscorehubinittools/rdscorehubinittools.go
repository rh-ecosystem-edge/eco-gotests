package rdscorehubinittools

import (
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-hub/internal/rdscorehubconfig"
)

var (
	// APIClient provides API access to the spoke (RDS Core) cluster. It is the default cluster
	// client (from KUBECONFIG), which lets the suite reuse the rdscore health-check helpers.
	APIClient *clients.Settings
	// HubAPIClient provides API access to the hub cluster (ClusterInstance, ManagedCluster, Argo CD).
	HubAPIClient *clients.Settings
	// RDSCoreHubConfig provides access to the rdscore-hub suite configuration.
	RDSCoreHubConfig *rdscorehubconfig.HubConfig
)

// init loads configuration and API clients when this package is imported.
func init() {
	RDSCoreHubConfig = rdscorehubconfig.NewHubConfig()
	APIClient = inittools.APIClient

	if RDSCoreHubConfig != nil && RDSCoreHubConfig.HubKubeconfig != "" {
		HubAPIClient = clients.New(RDSCoreHubConfig.HubKubeconfig)
	}
}

// SetAPIClient replaces the spoke API client. It is used after a redeploy, when the spoke API
// server certificate has rotated and the client must be rebuilt from the fresh admin kubeconfig.
func SetAPIClient(apiClient *clients.Settings) {
	APIClient = apiClient
}
