package rdscoreupdateinittools

import (
	"strings"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
)

var (
	config, configError = rdscoreupdateconfig.NewConfig()

	// HubAPIClient provides access to the hub selected by KUBECONFIG.
	HubAPIClient = inittools.APIClient
	// SpokeAPIClient provides access to the explicitly configured spoke.
	SpokeAPIClient = newSpokeAPIClient(config)
	// RDSCoreUpdateConfig contains the suite configuration.
	RDSCoreUpdateConfig = config
	// ErrConfigLoad records any configuration loading error.
	ErrConfigLoad = configError
)

func newSpokeAPIClient(cfg *rdscoreupdateconfig.Config) *clients.Settings {
	if cfg == nil || strings.TrimSpace(cfg.SpokeKubeconfig) == "" {
		return nil
	}

	return clients.New(cfg.SpokeKubeconfig)
}
