package coreinittools

import (
	"os"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/internal/coreconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"k8s.io/klog/v2"
)

var (
	// HubAPIClient provides API access to the ACM hub cluster.
	HubAPIClient *clients.Settings
	// SpokeAPIClient provides API access to the managed spoke cluster. Nil when
	// ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG is unset; the upgrade test then skips the spoke-side
	// assertions and relies on CGU completion alone.
	SpokeAPIClient *clients.Settings
	// ManagedClusterName is the ACM ManagedCluster to upgrade, from
	// ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME.
	ManagedClusterName string
	// CoreConfig provides access to core test configuration.
	CoreConfig *coreconfig.CoreConfig
)

func init() {
	CoreConfig = coreconfig.NewCoreConfig()
	HubAPIClient = inittools.APIClient
	ManagedClusterName = os.Getenv("ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME")

	if spokeKubeconfig := os.Getenv("ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG"); spokeKubeconfig != "" {
		klog.V(90).Infof("Creating spoke api client from %s", spokeKubeconfig)

		if SpokeAPIClient = clients.New(spokeKubeconfig); SpokeAPIClient == nil {
			klog.V(90).Info("Failed to load the provided spoke kubeconfig")
		}
	}
}
