package coreinittools

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/internal/coreconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"k8s.io/klog/v2"
)

var (
	// HubAPIClient provides API access to the ACM hub cluster.
	HubAPIClient *clients.Settings
	// SpokeAPIClient provides API access to the managed spoke cluster.
	SpokeAPIClient *clients.Settings
	// CoreConfig provides access to core test configuration.
	CoreConfig *coreconfig.CoreConfig
)

func init() {
	// Configure klog to write to GinkgoWriter
	klog.LogToStderr(false)
	klog.SetOutput(ginkgo.GinkgoWriter)

	// Initialize configuration
	CoreConfig = coreconfig.NewCoreConfig()

	// Hub cluster is the primary cluster for core tests
	HubAPIClient = inittools.APIClient

	// Spoke cluster client (if configured separately)
	// This would need to be configured in coreconfig
	if CoreConfig != nil && CoreConfig.SpokeKubeconfig != "" {
		var err error
		SpokeAPIClient, err = clients.New(CoreConfig.SpokeKubeconfig)
		if err != nil {
			klog.Warningf("Failed to initialize spoke API client: %v", err)
		}
	}
}
