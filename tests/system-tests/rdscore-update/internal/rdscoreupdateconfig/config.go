package rdscoreupdateconfig

import (
	_ "embed"
	"fmt"
	"os"

	"github.com/kelseyhightower/envconfig"
	"gopkg.in/yaml.v2"
)

const configFileEnv = "ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH"

//go:embed default.yaml
var defaultConfig []byte

// Config contains settings for the RDS Core update suite.
type Config struct {
	// SpokeKubeconfig selects the spoke client and is supplied through the environment.
	SpokeKubeconfig string `yaml:"-" envconfig:"ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE"`
	// SpokeManagedCluster identifies the spoke on the hub when it cannot be inferred.
	//nolint:lll // Keep the environment variable name consistent with the suite prefix.
	SpokeManagedCluster string `yaml:"rdscoreupdate_spoke_managed_cluster" envconfig:"ECO_RDSCORE_UPDATE_SPOKE_MANAGED_CLUSTER"`
	ClustersAppName     string `yaml:"rdscoreupdate_clusters_app_name" envconfig:"ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAME"`
	//nolint:lll // Keep the environment variable name consistent with the suite prefix.
	ClustersAppNamespace string `yaml:"rdscoreupdate_clusters_app_namespace" envconfig:"ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAMESPACE"`
	// ClustersAppAutoSyncStates contains the auto-sync states to apply in order.
	ClustersAppAutoSyncStates []bool `yaml:"rdscoreupdate_clusters_app_auto_sync_states" ignored:"true"`
	// ManagedClusters lists the clusters to relabel.
	ManagedClusters []string `yaml:"rdscoreupdate_managed_clusters" envconfig:"ECO_RDSCORE_UPDATE_MANAGED_CLUSTERS"`
	// LabelsToAdd contains labels to add or update.
	LabelsToAdd map[string]string `yaml:"rdscoreupdate_labels_to_add" envconfig:"ECO_RDSCORE_UPDATE_LABELS_TO_ADD"`
	// LabelsToRemove contains label keys to remove.
	LabelsToRemove []string `yaml:"rdscoreupdate_labels_to_remove" envconfig:"ECO_RDSCORE_UPDATE_LABELS_TO_REMOVE"`
	// Upgrades describes the ClusterGroupUpgrades for the workflow.
	Upgrades []Upgrade `yaml:"rdscoreupdate_upgrades" ignored:"true"`
	// ImageCacheMonitoring controls optional spoke-node image observations.
	//nolint:lll // Keep the environment variable name consistent with the suite prefix.
	ImageCacheMonitoring ImageCacheMonitoring `yaml:"rdscoreupdate_image_cache_monitoring" envconfig:"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING"`
}

// ImageCacheMonitoring configures image inventory collection during the update.
type ImageCacheMonitoring struct {
	Enabled          bool `yaml:"enabled" envconfig:"ENABLED"`
	FailOnIncomplete bool `yaml:"fail_on_incomplete" envconfig:"FAIL_ON_INCOMPLETE"`
	SaveSnapshots    bool `yaml:"save_snapshots" envconfig:"SAVE_SNAPSHOTS"`
}

// Upgrade describes one ClusterGroupUpgrade in the update workflow.
type Upgrade struct {
	Name                  string          `yaml:"name"`
	Namespace             string          `yaml:"namespace"`
	Enable                *bool           `yaml:"enable"`
	Clusters              []string        `yaml:"clusters"`
	ClusterLabelSelectors []LabelSelector `yaml:"cluster_label_selectors"`
	ManagedPolicies       []string        `yaml:"managed_policies"`
	MaxConcurrency        int             `yaml:"max_concurrency"`
	TimeoutMinutes        int             `yaml:"timeout_minutes"`
	Timeout               *int            `yaml:"timeout"`
	Actions               Actions         `yaml:"actions"`
	BlockingCRs           []ResourceRef   `yaml:"blocking_crs"`
}

// LabelSelector describes the labels and expressions used to select managed clusters.
type LabelSelector struct {
	MatchLabels      map[string]string          `yaml:"match_labels"`
	MatchExpressions []LabelSelectorRequirement `yaml:"match_expressions"`
}

// LabelSelectorRequirement describes one label selector expression.
type LabelSelectorRequirement struct {
	Key      string   `yaml:"key"`
	Operator string   `yaml:"operator"`
	Values   []string `yaml:"values"`
}

// ResourceRef identifies a blocking ClusterGroupUpgrade.
type ResourceRef struct {
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace"`
}

// Actions describes operations to perform before and after the upgrade.
type Actions struct {
	BeforeEnable    *BeforeEnable    `yaml:"before_enable"`
	AfterCompletion *AfterCompletion `yaml:"after_completion"`
}

// BeforeEnable describes label actions before an upgrade starts.
type BeforeEnable struct {
	AddClusterLabels    map[string]string `yaml:"add_cluster_labels"`
	RemoveClusterLabels []string          `yaml:"remove_cluster_labels"`
}

// AfterCompletion describes label actions and cleanup after an upgrade finishes.
type AfterCompletion struct {
	AddClusterLabels    map[string]string `yaml:"add_cluster_labels"`
	RemoveClusterLabels []string          `yaml:"remove_cluster_labels"`
	DeleteObjects       *bool             `yaml:"delete_objects"`
}

// NewConfig loads the default YAML, an optional YAML file, and environment overrides, in that order.
func NewConfig() (*Config, error) {
	var cfg Config

	if err := yaml.UnmarshalStrict(defaultConfig, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse default RDS Core update config: %w", err)
	}

	if filename, exists := os.LookupEnv(configFileEnv); exists {
		data, err := os.ReadFile(filename)
		if err != nil {
			return nil, fmt.Errorf("failed to read RDS Core update config %q: %w", filename, err)
		}

		if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
			return nil, fmt.Errorf("failed to parse RDS Core update config %q: %w", filename, err)
		}
	}

	if err := envconfig.Process("", &cfg); err != nil {
		return nil, fmt.Errorf("failed to read RDS Core update environment: %w", err)
	}

	if err := validateConfig(&cfg); err != nil {
		return nil, fmt.Errorf("invalid RDS Core update config: %w", err)
	}

	return &cfg, nil
}
