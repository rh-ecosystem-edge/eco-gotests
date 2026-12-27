package rdscoreupdateconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/kelseyhightower/envconfig"
	"gopkg.in/yaml.v2"
	"k8s.io/klog/v2"
)

const defaultConfigFile = "default.yaml"

// Config contains settings for the RDS Core update suite.
type Config struct {
	// ConfigFilePath records the selected configuration file.
	ConfigFilePath string `yaml:"-" envconfig:"ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH"`
	// SpokeKubeconfig selects the spoke client and is supplied through the environment.
	SpokeKubeconfig string `yaml:"-" envconfig:"ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE"`
	// SpokeManagedCluster identifies the spoke on the hub when it cannot be inferred.
	//nolint:lll // Keep the environment variable name consistent with the suite prefix.
	SpokeManagedCluster string `yaml:"rdscoreupdate_spoke_managed_cluster" envconfig:"ECO_RDSCORE_UPDATE_SPOKE_MANAGED_CLUSTER"`
	ClustersAppName     string `yaml:"rdscoreupdate_clusters_app_name" envconfig:"ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAME"`
	//nolint:lll // Keep the environment variable name consistent with the suite prefix.
	ClustersAppNamespace string `yaml:"rdscoreupdate_clusters_app_namespace" envconfig:"ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAMESPACE"`
	// ManagedClusters lists the clusters to relabel.
	ManagedClusters []string `yaml:"rdscoreupdate_managed_clusters" envconfig:"ECO_RDSCORE_UPDATE_MANAGED_CLUSTERS"`
	// LabelsToAdd contains labels to add or update.
	LabelsToAdd map[string]string `yaml:"rdscoreupdate_labels_to_add" envconfig:"ECO_RDSCORE_UPDATE_LABELS_TO_ADD"`
	// LabelsToRemove contains label keys to remove.
	LabelsToRemove []string `yaml:"rdscoreupdate_labels_to_remove" envconfig:"ECO_RDSCORE_UPDATE_LABELS_TO_REMOVE"`
	// Upgrades describes the ClusterGroupUpgrades for the workflow.
	Upgrades []Upgrade `yaml:"rdscoreupdate_upgrades" ignored:"true"`
	//nolint:lll // Keep the environment variable name consistent with the suite prefix.
	RebootCaptureTimeoutMinutes int `yaml:"rdscoreupdate_reboot_capture_timeout_minutes" envconfig:"ECO_RDSCORE_UPDATE_REBOOT_CAPTURE_TIMEOUT_MINUTES"`
	// ImageCacheMonitoring controls optional spoke-node image observations.
	ImageCacheMonitoring `yaml:"rdscoreupdate_image_cache_monitoring"`
}

// RebootCaptureTimeout returns the configured per-node reboot collection limit.
// A zero value uses the default so custom configuration files remain backwards compatible.
func (cfg *Config) RebootCaptureTimeout() time.Duration {
	if cfg.RebootCaptureTimeoutMinutes == 0 {
		return 15 * time.Minute
	}

	return time.Duration(cfg.RebootCaptureTimeoutMinutes) * time.Minute
}

// ImageCacheMonitoring configures image inventory collection during the update.
type ImageCacheMonitoring struct {
	Enabled bool `yaml:"enabled" envconfig:"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_ENABLED"`
	//nolint:lll // Keep environment variable names consistent with the suite prefix.
	FailOnIncomplete bool `yaml:"fail_on_incomplete" envconfig:"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_FAIL_ON_INCOMPLETE"`
	SaveSnapshots    bool `yaml:"save_snapshots" envconfig:"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_SAVE_SNAPSHOTS"`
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

// NewConfig loads either the default YAML or the configured file, followed by environment overrides.
func NewConfig() (*Config, error) {
	var cfg Config

	var filename string

	if fileFromEnv, exists := os.LookupEnv("ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH"); !exists {
		_, sourceFile, _, ok := runtime.Caller(0)
		if !ok {
			return nil, fmt.Errorf("failed to locate default RDS Core update config")
		}

		filename = filepath.Join(filepath.Dir(sourceFile), defaultConfigFile)
	} else {
		filename = fileFromEnv
	}

	klog.Infof("Loading RDS Core update configuration from %q", filename)

	if err := readConfigFile(&cfg, filename); err != nil {
		return nil, err
	}

	cfg.ConfigFilePath = filename

	if err := envconfig.Process("", &cfg); err != nil {
		return nil, fmt.Errorf("failed to read RDS Core update environment: %w", err)
	}

	if err := validateConfig(&cfg); err != nil {
		return nil, fmt.Errorf("invalid RDS Core update config: %w", err)
	}

	return &cfg, nil
}

// readConfigFile decodes the selected YAML file into cfg and rejects unknown fields.
func readConfigFile(cfg *Config, filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		return fmt.Errorf("failed to read RDS Core update config %q: %w", filename, err)
	}

	defer func() { _ = file.Close() }()

	decoder := yaml.NewDecoder(file)
	decoder.SetStrict(true)

	if err := decoder.Decode(cfg); err != nil {
		return fmt.Errorf("failed to parse RDS Core update config %q: %w", filename, err)
	}

	return nil
}
