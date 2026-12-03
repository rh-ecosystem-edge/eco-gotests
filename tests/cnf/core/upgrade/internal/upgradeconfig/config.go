package upgradeconfig

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kelseyhightower/envconfig"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/internal/coreconfig"
	"gopkg.in/yaml.v2"
	"k8s.io/klog/v2"
)

const (
	// PathToDefaultUpgradeParamsFile path to config file with default upgrade parameters.
	PathToDefaultUpgradeParamsFile = "./default.yaml"
)

// UpgradeConfig type keeps the core upgrade configuration.
//
// Everything here is environment-specific: the release being upgraded to, the namespaces the
// hub renders policies into, and the worker pools the spoke happens to have. Policy names,
// CGU names and cluster labels are derived from these rather than configured, since they
// follow the telco-reference naming scheme.
type UpgradeConfig struct {
	*coreconfig.CoreConfig
	// ManagedClusterName is the ACM ManagedCluster to upgrade.
	ManagedClusterName string `envconfig:"ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME"`
	// SpokeKubeConfig is an optional kubeconfig for the spoke. Without it the spoke-side
	// assertions are skipped and the test trusts CGU completion alone.
	SpokeKubeConfig string `envconfig:"ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG"`
	// TargetVersion is the release the upgrade lands on, e.g. 5.0.1.
	TargetVersion string `yaml:"target_version" envconfig:"ECO_CNF_CORE_UPGRADE_TARGET_VERSION"`
	// PolicyNamePrefix is the common prefix of the rendered upgrade policies.
	PolicyNamePrefix string `yaml:"policy_name_prefix" envconfig:"ECO_CNF_CORE_UPGRADE_POLICY_NAME_PREFIX"`
	// PoliciesNamespace is the namespace the hub renders the upgrade policies into.
	PoliciesNamespace string `yaml:"policies_namespace" envconfig:"ECO_CNF_CORE_UPGRADE_POLICIES_NAMESPACE"`
	// CguNamespace is the namespace the upgrade CGUs are created in.
	CguNamespace string `yaml:"cgu_namespace" envconfig:"ECO_CNF_CORE_UPGRADE_CGU_NAMESPACE"`
	// WorkerMcps are the worker MachineConfigPools the upgrade rolls.
	WorkerMcps []string `yaml:"worker_mcps" envconfig:"ECO_CNF_CORE_UPGRADE_WORKER_MCPS"`
	// WorkerPolicies unpause the worker pools, positionally matched to WorkerMcps.
	WorkerPolicies []string `yaml:"worker_policies" envconfig:"ECO_CNF_CORE_UPGRADE_WORKER_POLICIES"`
	// SpokeAPIClient provides API access to the spoke. Nil when SpokeKubeConfig is unset.
	SpokeAPIClient *clients.Settings
}

// NewUpgradeConfig returns an instance of the UpgradeConfig config type.
func NewUpgradeConfig() *UpgradeConfig {
	log.Print("Creating new UpgradeConfig struct")

	var upgradeConf UpgradeConfig

	upgradeConf.CoreConfig = coreconfig.NewCoreConfig()

	_, filename, _, _ := runtime.Caller(0)
	baseDir := filepath.Dir(filename)
	confFile := filepath.Join(baseDir, PathToDefaultUpgradeParamsFile)

	err := readFile(&upgradeConf, confFile)
	if err != nil {
		log.Printf("Error to read config file %s", confFile)

		return nil
	}

	err = readEnv(&upgradeConf)
	if err != nil {
		log.Print("Error to read environment variables")

		return nil
	}

	if upgradeConf.SpokeKubeConfig != "" {
		klog.V(90).Infof("Creating spoke api client from %s", upgradeConf.SpokeKubeConfig)

		if upgradeConf.SpokeAPIClient = clients.New(upgradeConf.SpokeKubeConfig); upgradeConf.SpokeAPIClient == nil {
			klog.V(90).Info("Failed to load the provided spoke kubeconfig")
		}
	}

	return &upgradeConf
}

// VersionSuffix is the target version's major.minor rendered the way the policies name it,
// e.g. 5.0.1 becomes 5-0. Returns an empty string if TargetVersion is not in x.y.z form.
func (upgradeConfig *UpgradeConfig) VersionSuffix() string {
	parts := strings.Split(upgradeConfig.TargetVersion, ".")
	if len(parts) < 2 {
		return ""
	}

	return parts[0] + "-" + parts[1]
}

// PolicyName returns the rendered name of a versioned upgrade policy, so the "ocp" component
// of a 5.0.1 upgrade becomes core-upgrade-ocp-5-0.
func (upgradeConfig *UpgradeConfig) PolicyName(component string) string {
	return fmt.Sprintf("%s-%s-%s", upgradeConfig.PolicyNamePrefix, component, upgradeConfig.VersionSuffix())
}

// UpgradePolicies are the control plane upgrade policies, in the order TALM remediates them.
func (upgradeConfig *UpgradeConfig) UpgradePolicies() []string {
	return []string{
		upgradeConfig.PolicyName("prep"),
		upgradeConfig.PolicyName("ocp"),
		upgradeConfig.PolicyName("olm"),
		upgradeConfig.PolicyName("validate"),
	}
}

// PrecachePolicies are the pre-caching policies.
func (upgradeConfig *UpgradeConfig) PrecachePolicies() []string {
	return []string{
		upgradeConfig.PolicyName("precache-controlplane"),
		upgradeConfig.PolicyName("precache-worker"),
		upgradeConfig.PolicyName("precache-validator"),
	}
}

// FinishPolicies are the worker upgrade policies plus the pre-cache cleanup. One worker
// policy per pool, so a cluster with partitioned pools unpauses each of them in this phase.
func (upgradeConfig *UpgradeConfig) FinishPolicies() []string {
	return append(append([]string{}, upgradeConfig.WorkerPolicies...),
		upgradeConfig.PolicyName("precache-cleanup"))
}

// UpgradeVersionLabel selects a cluster for the control plane upgrade policies.
func (upgradeConfig *UpgradeConfig) UpgradeVersionLabel() string {
	return "upgrade-version-" + upgradeConfig.VersionSuffix()
}

// UpgradeCguName is the name of the control plane upgrade CGU.
func (upgradeConfig *UpgradeConfig) UpgradeCguName() string {
	return fmt.Sprintf("%s-%s", upgradeConfig.PolicyNamePrefix, upgradeConfig.VersionSuffix())
}

// PrecacheCguName is the name of the pre-caching CGU.
func (upgradeConfig *UpgradeConfig) PrecacheCguName() string {
	return upgradeConfig.PolicyNamePrefix + "-precache"
}

// UpgradeFinishCguName is the name of the worker upgrade CGU.
func (upgradeConfig *UpgradeConfig) UpgradeFinishCguName() string {
	return upgradeConfig.PolicyNamePrefix + "-finish"
}

func readFile(upgradeConfig *UpgradeConfig, cfgFile string) error {
	openedCfgFile, err := os.Open(cfgFile)
	if err != nil {
		return err
	}

	defer func() {
		_ = openedCfgFile.Close()
	}()

	decoder := yaml.NewDecoder(openedCfgFile)

	err = decoder.Decode(&upgradeConfig)
	if err != nil {
		return err
	}

	return nil
}

func readEnv(upgradeConfig *UpgradeConfig) error {
	return envconfig.Process("", upgradeConfig)
}
