// Package ztpfwinittools provides the initialized clients and configuration of the
// ZTP firmware suite: the spoke client from $KUBECONFIG, the hub client from
// ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB, and the suite configuration. Import it with a
// dot import so the globals are directly available in the specs.
package ztpfwinittools

import (
	"net/url"
	"os"
	"strings"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwconfig"
	"k8s.io/klog/v2"
)

var (
	// HubAPIClient provides API access to the hub cluster (ArgoCD, SiteConfig, BMO).
	HubAPIClient *clients.Settings
	// SpokeAPIClient provides API access to the spoke cluster under test.
	SpokeAPIClient *clients.Settings
	// SpokeName is the spoke cluster name, parsed from the kubeconfig server URL.
	SpokeName string
	// ZTPFWConfig provides access to the suite configuration.
	ZTPFWConfig *ztpfwconfig.ZTPFirmwareConfig
)

func init() {
	if core := rdscoreinittools.RDSCoreConfig; core != nil {
		ZTPFWConfig = ztpfwconfig.NewZTPFirmwareConfig(core.ZTPFWPayloadApplied)
	}

	// Skip cluster access when running unit tests.
	if os.Getenv("UNIT_TEST") == "true" {
		return
	}

	SpokeAPIClient = inittools.APIClient

	if ZTPFWConfig != nil && ZTPFWConfig.HubKubeconfig != "" {
		HubAPIClient = clients.New(ZTPFWConfig.HubKubeconfig)
	}

	if SpokeAPIClient != nil && SpokeAPIClient.Config != nil {
		SpokeName = clusterNameFromServer(SpokeAPIClient.Config.Host)
	}

	klog.V(4).Infof("ztpfw init: spoke=%q (client=%v) hub-client=%v",
		SpokeName, SpokeAPIClient != nil, HubAPIClient != nil)
}

// clusterNameFromServer uses the endpoint selected by the spoke client's active context.
func clusterNameFromServer(server string) string {
	endpoint, err := url.Parse(server)
	if err != nil {
		return ""
	}

	parts := strings.SplitN(strings.ToLower(endpoint.Hostname()), ".", 3)
	if len(parts) != 3 || (parts[0] != "api" && parts[0] != "api-int") || parts[2] == "" {
		return ""
	}

	return parts[1]
}
