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
