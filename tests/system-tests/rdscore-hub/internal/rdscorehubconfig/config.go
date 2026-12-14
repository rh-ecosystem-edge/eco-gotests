package rdscorehubconfig

import (
	"log"

	"github.com/kelseyhightower/envconfig"
)

// HubConfig holds the configuration for the rdscore-hub suite. These tests run against the hub
// cluster API (ClusterInstance, ManagedCluster, Argo CD) while using the default spoke APIClient
// for spoke health checks.
type HubConfig struct {
	// HubKubeconfig is the path to the hub cluster kubeconfig.
	HubKubeconfig string `envconfig:"ECO_RDSCORE_HUB_KUBECONFIG"`
	// SpokeName is the name (and namespace) of the spoke ClusterInstance on the hub.
	SpokeName string `envconfig:"ECO_RDSCORE_HUB_SPOKE_NAME"`
	// ClustersAppName is the name of the clusters Argo CD application that manages the spoke.
	ClustersAppName string `envconfig:"ECO_RDSCORE_HUB_CLUSTERS_APP_NAME" default:"clusters"`
	// GitOpsNamespace is the namespace of the OpenShift GitOps (Argo CD) applications.
	GitOpsNamespace string `envconfig:"ECO_RDSCORE_HUB_GITOPS_NS" default:"openshift-gitops"`
	// BackupResources lists extra hub-side resources in the spoke namespace that are created
	// out-of-band (not managed by Argo CD), as a comma-separated "kind/name" list with kind
	// being "secret" or "configmap". The test backs them up before deleting the ClusterInstance
	// and recreates them after, because Argo CD cannot recreate them from the GitOps repo.
	BackupResources string `envconfig:"ECO_RDSCORE_HUB_BACKUP_RESOURCES"`
}

// NewHubConfig returns a new HubConfig populated from environment variables.
func NewHubConfig() *HubConfig {
	config := &HubConfig{}

	if err := envconfig.Process("", config); err != nil {
		log.Printf("failed to process rdscore-hub configuration: %v", err)

		return nil
	}

	return config
}
