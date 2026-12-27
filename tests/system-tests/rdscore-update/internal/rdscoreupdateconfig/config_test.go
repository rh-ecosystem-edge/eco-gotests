//go:build unit_test

package rdscoreupdateconfig

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const configFileEnv = "ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH"

func TestNewConfigLoadsDefaults(t *testing.T) {
	clearConfigEnvironment(t)

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.Equal(t, "clusters", cfg.ClustersAppName)
	require.Equal(t, "default.yaml", filepath.Base(cfg.ConfigFilePath))
	require.Equal(t, "openshift-gitops", cfg.ClustersAppNamespace)
	require.Empty(t, cfg.ManagedClusters)
	require.Empty(t, cfg.Upgrades)
	require.False(t, cfg.ImageCacheMonitoring.Enabled)
	require.False(t, cfg.ImageCacheMonitoring.FailOnIncomplete)
	require.True(t, cfg.ImageCacheMonitoring.SaveSnapshots)
}

// TestRebootCaptureTimeout checks the default, custom configuration, environment override, and validation.
func TestRebootCaptureTimeout(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv(configFileEnv, writeConfigFile(t, "rdscoreupdate_reboot_capture_timeout_minutes: 20"))

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.Equal(t, 20*time.Minute, cfg.RebootCaptureTimeout())

	t.Setenv("ECO_RDSCORE_UPDATE_REBOOT_CAPTURE_TIMEOUT_MINUTES", "25")

	cfg, err = NewConfig()
	require.NoError(t, err)
	require.Equal(t, 25*time.Minute, cfg.RebootCaptureTimeout())

	t.Setenv("ECO_RDSCORE_UPDATE_REBOOT_CAPTURE_TIMEOUT_MINUTES", "0")

	cfg, err = NewConfig()
	require.NoError(t, err)
	require.Equal(t, 15*time.Minute, cfg.RebootCaptureTimeout())

	t.Setenv("ECO_RDSCORE_UPDATE_REBOOT_CAPTURE_TIMEOUT_MINUTES", "-1")

	_, err = NewConfig()
	require.ErrorContains(t, err, "reboot capture timeout")
}

func TestImageCacheMonitoringConfiguration(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv(configFileEnv, writeConfigFile(t, `
rdscoreupdate_image_cache_monitoring:
  enabled: true
  fail_on_incomplete: true
  save_snapshots: false
`))
	t.Setenv("ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_FAIL_ON_INCOMPLETE", "false")

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.True(t, cfg.ImageCacheMonitoring.Enabled)
	require.False(t, cfg.ImageCacheMonitoring.FailOnIncomplete)
	require.False(t, cfg.ImageCacheMonitoring.SaveSnapshots)

	t.Setenv("ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_ENABLED", "false")
	t.Setenv("ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_SAVE_SNAPSHOTS", "true")

	cfg, err = NewConfig()
	require.NoError(t, err)
	require.False(t, cfg.ImageCacheMonitoring.Enabled)
	require.True(t, cfg.ImageCacheMonitoring.SaveSnapshots)
}

func TestImageCacheMonitoringIgnoresUnprefixedEnvironment(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv(configFileEnv, writeConfigFile(t, `
rdscoreupdate_image_cache_monitoring:
  save_snapshots: true
`))
	t.Setenv("ENABLED", "true")
	t.Setenv("FAIL_ON_INCOMPLETE", "true")
	t.Setenv("SAVE_SNAPSHOTS", "false")

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.False(t, cfg.ImageCacheMonitoring.Enabled)
	require.False(t, cfg.ImageCacheMonitoring.FailOnIncomplete)
	require.True(t, cfg.ImageCacheMonitoring.SaveSnapshots)
}

func TestNewConfigUsesOnlyConfiguredFile(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv(configFileEnv, writeConfigFile(t, "rdscoreupdate_managed_clusters: [cluster-a]"))

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.Equal(t, []string{"cluster-a"}, cfg.ManagedClusters)
	require.Empty(t, cfg.ClustersAppName)
	require.Empty(t, cfg.ClustersAppNamespace)
	require.False(t, cfg.ImageCacheMonitoring.SaveSnapshots)
}

func TestNewConfigLoadsWorkflowAndEnvironmentOverrides(t *testing.T) {
	clearConfigEnvironment(t)
	configFile := writeConfigFile(t, `
rdscoreupdate_clusters_app_name: configured-app
rdscoreupdate_clusters_app_namespace: configured-gitops
rdscoreupdate_managed_clusters: [cluster-a, cluster-b]
rdscoreupdate_labels_to_add:
  upgrade-version-4-20: ""
rdscoreupdate_labels_to_remove: [old-version]
rdscoreupdate_upgrades:
  - name: upgrade-20
    namespace: default
    enable: false
    clusters: [cluster-a]
    cluster_label_selectors:
      - match_labels:
          upgrade-version-4-20: ""
        match_expressions:
          - key: site
            operator: In
            values: [site-a, site-b]
    managed_policies: [core-upgrade-prep-20, core-upgrade-ocp-20]
    max_concurrency: 1
    timeout_minutes: 480
    actions:
      before_enable:
        add_cluster_labels:
          started: "true"
        remove_cluster_labels: [queued]
      after_completion:
        remove_cluster_labels: [upgrade-version-4-20]
        delete_objects: true
    blocking_crs:
      - name: upgrade-19
        namespace: default
  - name: upgrade-21
    namespace: default
`)
	t.Setenv(configFileEnv, configFile)
	t.Setenv("ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAME", "environment-app")

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.Equal(t, configFile, cfg.ConfigFilePath)
	require.Equal(t, "environment-app", cfg.ClustersAppName)
	require.Equal(t, "configured-gitops", cfg.ClustersAppNamespace)
	require.Equal(t, []string{"cluster-a", "cluster-b"}, cfg.ManagedClusters)
	require.Equal(t, map[string]string{"upgrade-version-4-20": ""}, cfg.LabelsToAdd)
	require.Equal(t, []string{"old-version"}, cfg.LabelsToRemove)
	require.Len(t, cfg.Upgrades, 2)
	require.Equal(t, "upgrade-21", cfg.Upgrades[1].Name)
	require.Nil(t, cfg.Upgrades[1].Enable)

	upgrade := cfg.Upgrades[0]
	require.Equal(t, "upgrade-20", upgrade.Name)
	require.Equal(t, "default", upgrade.Namespace)
	require.NotNil(t, upgrade.Enable)
	require.False(t, *upgrade.Enable)
	require.Equal(t, []string{"cluster-a"}, upgrade.Clusters)
	require.Equal(t, []LabelSelector{{
		MatchLabels:      map[string]string{"upgrade-version-4-20": ""},
		MatchExpressions: []LabelSelectorRequirement{{Key: "site", Operator: "In", Values: []string{"site-a", "site-b"}}},
	}}, upgrade.ClusterLabelSelectors)
	require.Equal(t, []string{"core-upgrade-prep-20", "core-upgrade-ocp-20"}, upgrade.ManagedPolicies)
	require.Equal(t, 1, upgrade.MaxConcurrency)
	require.Equal(t, 480, upgrade.TimeoutMinutes)
	require.Equal(t, &BeforeEnable{
		AddClusterLabels:    map[string]string{"started": "true"},
		RemoveClusterLabels: []string{"queued"},
	}, upgrade.Actions.BeforeEnable)
	require.NotNil(t, upgrade.Actions.AfterCompletion)
	require.Equal(t, []string{"upgrade-version-4-20"}, upgrade.Actions.AfterCompletion.RemoveClusterLabels)
	require.NotNil(t, upgrade.Actions.AfterCompletion.DeleteObjects)
	require.True(t, *upgrade.Actions.AfterCompletion.DeleteObjects)
	require.Equal(t, []ResourceRef{{Name: "upgrade-19", Namespace: "default"}}, upgrade.BlockingCRs)
}

func TestNewConfigLoadsLabelEnvironmentOverrides(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv(configFileEnv, writeConfigFile(t, "{}"))
	t.Setenv("ECO_RDSCORE_UPDATE_MANAGED_CLUSTERS", "cluster-a,cluster-b")
	t.Setenv("ECO_RDSCORE_UPDATE_LABELS_TO_ADD", "upgrade-19:,upgrade-20:ready")
	t.Setenv("ECO_RDSCORE_UPDATE_LABELS_TO_REMOVE", "old-a,old-b")

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.Equal(t, []string{"cluster-a", "cluster-b"}, cfg.ManagedClusters)
	require.Equal(t, map[string]string{"upgrade-19": "", "upgrade-20": "ready"}, cfg.LabelsToAdd)
	require.Equal(t, []string{"old-a", "old-b"}, cfg.LabelsToRemove)
}

func TestNewConfigLoadsUpgradeTimeoutAlias(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv(configFileEnv, writeConfigFile(t, `
rdscoreupdate_upgrades:
  - name: upgrade-4.18-to-4.19
    namespace: ztp-core-policies
    timeout: 180
`))

	cfg, err := NewConfig()
	require.NoError(t, err)
	require.Len(t, cfg.Upgrades, 1)
	timeout, err := cfg.Upgrades[0].ResolvedTimeoutMinutes()
	require.NoError(t, err)
	require.Equal(t, 180, timeout)
}

func TestUpgradeTimeoutResolution(t *testing.T) {
	zero := 0
	upgrade := Upgrade{TimeoutMinutes: 180, Timeout: &zero}

	timeout, err := upgrade.ResolvedTimeoutMinutes()
	require.NoError(t, err)
	require.Equal(t, 180, timeout)
}

func TestNewConfigReportsFileAndEnvironmentErrors(t *testing.T) {
	clearConfigEnvironment(t)
	t.Run("invalid image monitoring environment", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, "{}"))
		t.Setenv("ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_ENABLED", "invalid")

		_, err := NewConfig()
		require.ErrorContains(t, err, "failed to read RDS Core update environment")
	})

	t.Run("missing config file", func(t *testing.T) {
		t.Setenv(configFileEnv, filepath.Join(t.TempDir(), "missing.yaml"))

		_, err := NewConfig()
		require.ErrorContains(t, err, "failed to read RDS Core update config")
	})

	t.Run("empty config file path", func(t *testing.T) {
		t.Setenv(configFileEnv, "")

		_, err := NewConfig()
		require.ErrorContains(t, err, "failed to read RDS Core update config")
	})

	t.Run("unknown YAML field", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, "unknown_field: value"))

		_, err := NewConfig()
		require.ErrorContains(t, err, "failed to parse RDS Core update config")
	})

	t.Run("unprefixed YAML field", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, "managed_clusters: [cluster-a]"))

		_, err := NewConfig()
		require.ErrorContains(t, err, "failed to parse RDS Core update config")
	})

	t.Run("invalid label map", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, "{}"))
		t.Setenv("ECO_RDSCORE_UPDATE_LABELS_TO_ADD", "invalid")

		_, err := NewConfig()
		require.ErrorContains(t, err, "failed to read RDS Core update environment")
	})

	t.Run("conflicting upgrade timeouts", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, `
rdscoreupdate_upgrades:
  - name: upgrade
    namespace: default
    timeout: 180
    timeout_minutes: 240
`))

		_, err := NewConfig()
		require.ErrorContains(t, err, "timeout and timeout_minutes must match")
	})

	t.Run("duplicate upgrade names", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, `
rdscoreupdate_upgrades:
  - name: upgrade
    namespace: default
  - name: upgrade
    namespace: default
`))

		_, err := NewConfig()
		require.ErrorContains(t, err, "duplicate ClusterGroupUpgrade")
	})

	t.Run("invalid upgrade selector", func(t *testing.T) {
		t.Setenv(configFileEnv, writeConfigFile(t, `
rdscoreupdate_upgrades:
  - name: upgrade
    namespace: default
    cluster_label_selectors:
      - match_expressions:
          - key: site
            operator: invalid
`))

		_, err := NewConfig()
		require.ErrorContains(t, err, "invalid cluster selector")
	})
}

func clearConfigEnvironment(t *testing.T) {
	t.Helper()

	for _, name := range []string{
		configFileEnv,
		"ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAME",
		"ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAMESPACE",
		"ECO_RDSCORE_UPDATE_MANAGED_CLUSTERS",
		"ECO_RDSCORE_UPDATE_LABELS_TO_ADD",
		"ECO_RDSCORE_UPDATE_LABELS_TO_REMOVE",
		"ECO_RDSCORE_UPDATE_REBOOT_CAPTURE_TIMEOUT_MINUTES",
		"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_ENABLED",
		"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_FAIL_ON_INCOMPLETE",
		"ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_SAVE_SNAPSHOTS",
	} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
}

func writeConfigFile(t *testing.T, contents string) string {
	t.Helper()

	filename := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte(contents), 0600))

	return filename
}
