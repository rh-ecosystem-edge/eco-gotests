package rdscoreupdateinittools

import (
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
)

var (
	// HubAPIClient provides access to the hub selected by KUBECONFIG.
	HubAPIClient = inittools.APIClient
	// UpdateConfig contains the suite configuration; ConfigError records any loading error.
	UpdateConfig, ConfigError = rdscoreupdateconfig.NewConfig()
)
