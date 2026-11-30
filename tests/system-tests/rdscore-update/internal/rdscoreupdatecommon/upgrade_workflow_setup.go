package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VerifyUpgradePrerequisites checks CGU order and verifies the configured hub and spoke identities.
// It skips an empty upgrade list and fails the current Ginkgo spec if a prerequisite is not met.
func VerifyUpgradePrerequisites(ctx SpecContext) {
	By("Checking that the RDS Core update configuration is available")
	Expect(RDSCoreUpdateConfig).NotTo(BeNil(), "RDS Core update configuration must be available")

	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	By("Checking that the hub and spoke clients are available")
	Expect(HubAPIClient).NotTo(BeNil(), "KUBECONFIG must provide access to the hub")
	Expect(SpokeAPIClient).NotTo(BeNil(), "ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE must provide access to the spoke")

	By("Checking the configured CGU order and blocking references")
	Expect(validateUpgradeOrder(RDSCoreUpdateConfig.Upgrades)).To(Succeed(),
		"Configured CGU order, policies, or blocking references are invalid")

	By("Resolving the configured spoke ManagedCluster name")

	clusterName, err := configuredSpokeName(RDSCoreUpdateConfig)
	Expect(err).NotTo(HaveOccurred(), "Failed to determine the configured spoke ManagedCluster name")

	By(fmt.Sprintf("Verifying the identity of spoke ManagedCluster %q", clusterName))
	Expect(validateSpokeIdentity(ctx, HubAPIClient, SpokeAPIClient, clusterName)).To(Succeed(),
		"Failed to verify the hub and spoke identity for ManagedCluster %q", clusterName)

	klog.Infof("Upgrade prerequisites verified for spoke %q and %d configured CGUs",
		clusterName, len(RDSCoreUpdateConfig.Upgrades))
}

// configuredSpokeName returns the explicit spoke name or the sole configured managed cluster name.
// It requires a non-nil config and returns an error when neither choice identifies one spoke.
func configuredSpokeName(cfg *rdscoreupdateconfig.Config) (string, error) {
	if cfg.SpokeManagedCluster != "" {
		klog.Infof("Using explicitly configured spoke ManagedCluster %q", cfg.SpokeManagedCluster)

		return cfg.SpokeManagedCluster, nil
	}

	if len(cfg.ManagedClusters) == 1 && cfg.ManagedClusters[0] != "" {
		klog.Infof("Using the sole configured ManagedCluster %q as the spoke", cfg.ManagedClusters[0])

		return cfg.ManagedClusters[0], nil
	}

	klog.Warningf("Cannot determine the spoke: no explicit spoke and %d configured ManagedClusters",
		len(cfg.ManagedClusters))

	return "", fmt.Errorf("set rdscoreupdate_spoke_managed_cluster when exactly one managed cluster is not configured")
}

// validateSpokeIdentity compares the hub ManagedCluster's ID claim with the spoke ClusterVersion ID.
// It requires clients for both clusters and returns an error for a mismatch, missing nodes, or failed API read.
func validateSpokeIdentity(ctx context.Context, hub, spoke *clients.Settings, clusterName string) error {
	klog.Infof("Checking hub and spoke identity for ManagedCluster %q", clusterName)

	builder := ocm.NewManagedClusterBuilder(hub, clusterName)
	if err := builder.GetError(); err != nil {
		return fmt.Errorf("initializing ManagedCluster %q: %w", clusterName, err)
	}

	var managed *clusterv1.ManagedCluster

	err := retryAPIRead(ctx, fmt.Sprintf("reading ManagedCluster %q on the hub", clusterName),
		func(requestCtx context.Context) error {
			current := &clusterv1.ManagedCluster{}
			if readErr := builder.GetClient().Get(requestCtx, client.ObjectKey{Name: clusterName}, current); readErr != nil {
				return readErr
			}

			managed = current

			return nil
		})
	if err != nil {
		return err
	}

	var clusterID string

	for _, claim := range managed.Status.ClusterClaims {
		if claim.Name == "id.openshift.io" {
			clusterID = claim.Value

			break
		}
	}

	if clusterID == "" {
		return fmt.Errorf("ManagedCluster %q has no id.openshift.io claim", clusterName)
	}

	klog.V(90).Infof("Read hub cluster ID claim for ManagedCluster %q; checking spoke ClusterVersion", clusterName)

	var spokeClusterID string

	err = retryAPIRead(ctx, "reading ClusterVersion on the spoke", func(requestCtx context.Context) error {
		version, readErr := spoke.ConfigV1Interface.ClusterVersions().Get(requestCtx, "version", metav1.GetOptions{})
		if readErr == nil {
			spokeClusterID = string(version.Spec.ClusterID)
		}

		return readErr
	})
	if err != nil {
		return err
	}

	if spokeClusterID != clusterID {
		return fmt.Errorf("spoke cluster ID %q does not match ManagedCluster %q ID %q",
			spokeClusterID, clusterName, clusterID)
	}

	nodes, err := listSpokeNodes(ctx, spoke)
	if err != nil {
		return fmt.Errorf("checking nodes on spoke %q: %w", clusterName, err)
	}

	klog.Infof("Verified spoke ManagedCluster %q (cluster ID %s), with %d nodes", clusterName, clusterID, len(nodes))

	return nil
}

// validateUpgradeOrder checks managed policies and the ordering of blockers within the supplied CGU list.
// It returns an error for duplicate policies, missing blocker namespaces, or blockers listed too late.
func validateUpgradeOrder(upgrades []rdscoreupdateconfig.Upgrade) error {
	klog.V(90).Infof("Checking policy uniqueness and blocker order for %d CGUs", len(upgrades))

	positions := make(map[client.ObjectKey]int, len(upgrades))
	for index, upgrade := range upgrades {
		klog.V(90).Infof("Checking CGU %s/%s at position %d: %d policies, %d blockers",
			upgrade.Namespace, upgrade.Name, index+1, len(upgrade.ManagedPolicies), len(upgrade.BlockingCRs))

		positions[client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}] = index
	}

	for index, upgrade := range upgrades {
		seenPolicies := make(map[string]bool, len(upgrade.ManagedPolicies))
		for _, policy := range upgrade.ManagedPolicies {
			if seenPolicies[policy] {
				return fmt.Errorf("CGU %s/%s lists managed policy %q more than once",
					upgrade.Namespace, upgrade.Name, policy)
			}

			seenPolicies[policy] = true
		}

		for _, blocker := range upgrade.BlockingCRs {
			if blocker.Namespace == "" {
				return fmt.Errorf("blocking CGU %q for %s/%s must specify its namespace",
					blocker.Name, upgrade.Namespace, upgrade.Name)
			}

			key := client.ObjectKey{Namespace: blocker.Namespace, Name: blocker.Name}
			if position, found := positions[key]; found && position >= index {
				return fmt.Errorf("CGU %s/%s must appear after its blocking CGU %s/%s",
					upgrade.Namespace, upgrade.Name, blocker.Namespace, blocker.Name)
			}
		}
	}

	klog.V(90).Infof("Validated policy and blocker order for %d CGUs", len(upgrades))

	return nil
}

// StageConfiguredClusterGroupUpgrades creates or updates configured CGUs with enable set to false.
// It skips an empty upgrade list and fails the Ginkgo spec if staging, target selection, or ordering fails.
func StageConfiguredClusterGroupUpgrades(ctx SpecContext) {
	By("Checking that the RDS Core update configuration is available")
	Expect(RDSCoreUpdateConfig).NotTo(BeNil(), "RDS Core update configuration must be available")

	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	By("Checking that the hub client is available")
	Expect(HubAPIClient).NotTo(BeNil(), "KUBECONFIG must provide access to the hub")

	By("Resolving the configured spoke ManagedCluster name")

	clusterName, err := configuredSpokeName(RDSCoreUpdateConfig)
	Expect(err).NotTo(HaveOccurred(), "Failed to determine the configured spoke ManagedCluster name")

	klog.Infof("Staging %d configured ClusterGroupUpgrades in disabled state", len(RDSCoreUpdateConfig.Upgrades))

	for _, upgrade := range RDSCoreUpdateConfig.Upgrades {
		By(fmt.Sprintf("Staging disabled ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name))
		Expect(stageCGU(ctx, HubAPIClient, upgrade, clusterName)).To(Succeed(),
			"Failed to stage disabled ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name)
	}

	By(fmt.Sprintf("Checking that staged CGUs target only spoke %q", clusterName))
	Expect(validateCGUTargets(ctx, HubAPIClient, RDSCoreUpdateConfig.Upgrades, clusterName)).To(Succeed(),
		"Failed to validate staged CGU targets for spoke %q", clusterName)

	By("Checking the order and blockers of the staged CGUs")
	Expect(validateStagedCGUOrder(ctx, HubAPIClient, RDSCoreUpdateConfig.Upgrades)).To(Succeed(),
		"Staged CGU order, policies, or blocking references are invalid")

	klog.Infof("Staged and validated %d CGUs for spoke %q", len(RDSCoreUpdateConfig.Upgrades), clusterName)
}

// validateStagedCGUOrder reads the supplied CGUs from the hub and checks their actual policies and blocker order.
// It returns an error if a CGU cannot be read or its order is invalid.
func validateStagedCGUOrder(
	ctx context.Context, hub *clients.Settings, upgrades []rdscoreupdateconfig.Upgrade) error {
	klog.V(90).Infof("Reading blocker and policy order from %d staged CGUs", len(upgrades))

	actual := make([]rdscoreupdateconfig.Upgrade, 0, len(upgrades))
	for _, upgrade := range upgrades {
		key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}

		current, err := getWorkflowCGU(ctx, hub, key)
		if err != nil {
			return err
		}

		staged := rdscoreupdateconfig.Upgrade{
			Name: current.Name, Namespace: current.Namespace, ManagedPolicies: current.Spec.ManagedPolicies,
		}
		for _, blocker := range current.Spec.BlockingCRs {
			staged.BlockingCRs = append(staged.BlockingCRs, rdscoreupdateconfig.ResourceRef{
				Name: blocker.Name, Namespace: blocker.Namespace,
			})
		}

		actual = append(actual, staged)
	}

	return validateUpgradeOrder(actual)
}

// stageCGU creates or updates an unstarted CGU as disabled, then waits for its fields to match upgrade.
// It returns an error if the existing CGU cannot be reused or staging or verification fails.
func stageCGU(
	ctx context.Context, hub *clients.Settings, upgrade rdscoreupdateconfig.Upgrade, clusterName string) error {
	klog.Infof("Preparing disabled ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name)

	builder, err := newConfiguredCGUBuilder(hub, upgrade)
	if err != nil {
		return err
	}

	key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}

	disabled := false

	upgrade.Enable = &disabled
	validate := func(ctx context.Context, current, proposed *cguv1alpha1.ClusterGroupUpgrade) error {
		return validateStagedCGUCandidate(ctx, hub, current, proposed, clusterName)
	}

	err = applyClusterGroupUpgradeValidated(ctx, hub, upgrade, cguRetryInterval, cguRetryTimeout, validate)
	if err != nil {
		return err
	}

	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 30*time.Second, true,
		func(requestCtx context.Context) (bool, error) {
			if err := verifyCGUFields(requestCtx, builder, upgrade); err != nil {
				klog.V(90).Infof("Waiting for CGU %s to match its staged configuration: %v", key, err)

				return false, nil
			}

			return true, nil
		})
	if err != nil {
		return fmt.Errorf("verifying staged CGU %s: %w", key, err)
	}

	klog.Infof("Verified disabled ClusterGroupUpgrade %s matches the staged configuration", key)

	return nil
}

// validateStagedCGUCandidate rejects pre-caching and checks the exact proposed targets before every staging write.
// Existing CGUs must also be disabled and unstarted; target selection is resolved from a fresh hub read.
func validateStagedCGUCandidate(
	ctx context.Context, hub *clients.Settings, current, proposed *cguv1alpha1.ClusterGroupUpgrade,
	clusterName string) error {
	if err := validateNoCGUPreCaching(proposed); err != nil {
		return err
	}

	if current != nil {
		if err := validateCGUNotStarted(current); err != nil {
			return err
		}
	}

	return validateCGUTargetsOnHub(ctx, hub, proposed, clusterName)
}

// validateNoCGUPreCaching rejects CGUs that can start pre-caching before policy enablement.
func validateNoCGUPreCaching(current *cguv1alpha1.ClusterGroupUpgrade) error {
	if current.Spec.PreCaching {
		return fmt.Errorf("CGU %s/%s has preCaching enabled; pre-caching CGUs are not supported by this workflow",
			current.Namespace, current.Name)
	}

	return nil
}

// validatePolicyBasedCGU rejects manifest-work rollouts, which this workflow cannot monitor by policy.
func validatePolicyBasedCGU(current *cguv1alpha1.ClusterGroupUpgrade) error {
	if len(current.Spec.ManifestWorkTemplates) > 0 {
		return fmt.Errorf("CGU %s/%s uses manifest work templates; this workflow requires managed policies",
			current.Namespace, current.Name)
	}

	return nil
}

// validateCGUNotStarted returns an error if current is enabled, has started or completed, or has terminal status.
// It requires a non-nil CGU and permits only disabled CGUs that have not started.
func validateCGUNotStarted(current *cguv1alpha1.ClusterGroupUpgrade) error {
	klog.V(90).Infof("Checking whether CGU %s/%s is disabled and has not started", current.Namespace, current.Name)

	condition := meta.FindStatusCondition(current.Status.Conditions, "Succeeded")
	if current.Spec.Enable == nil || *current.Spec.Enable || !current.Status.Status.StartedAt.IsZero() ||
		!current.Status.Status.CompletedAt.IsZero() || (condition != nil && condition.Status != metav1.ConditionUnknown) {
		return fmt.Errorf("CGU %s/%s has been enabled or started, or has a terminal status; use a new disabled CGU",
			current.Namespace, current.Name)
	}

	return nil
}

// validateCGUTargets reads the listed CGUs and hub ManagedClusters and checks that each selects only clusterName.
// It returns an error on an API failure, invalid selector, or unexpected target selection.
func validateCGUTargets(
	ctx context.Context, hub *clients.Settings, upgrades []rdscoreupdateconfig.Upgrade, clusterName string) error {
	klog.Infof("Checking targets of %d CGUs against spoke %q", len(upgrades), clusterName)

	for _, upgrade := range upgrades {
		key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}

		current, err := getWorkflowCGU(ctx, hub, key)
		if err != nil {
			return fmt.Errorf("reading staged CGU %s: %w", key, err)
		}

		if err := validateCGUTargetsOnHub(ctx, hub, current, clusterName); err != nil {
			return err
		}
	}

	return nil
}

// validateCGUTargetsOnHub resolves the supplied CGU against freshly read ManagedClusters.
// It returns an error if the CGU does not select exactly clusterName or the hub read fails.
func validateCGUTargetsOnHub(
	ctx context.Context, hub *clients.Settings, current *cguv1alpha1.ClusterGroupUpgrade, clusterName string) error {
	managed, err := listManagedClustersForCGU(ctx, hub, clusterName)
	if err != nil {
		return err
	}

	return validateCGUSelectedTargets(current, managed.Items, clusterName)
}

// listManagedClustersForCGU returns the managed clusters used to resolve a CGU's target selectors.
func listManagedClustersForCGU(
	ctx context.Context, hub *clients.Settings, clusterName string) (*clusterv1.ManagedClusterList, error) {
	managedBuilder := ocm.NewManagedClusterBuilder(hub, clusterName)
	if err := managedBuilder.GetError(); err != nil {
		return nil, err
	}

	var managed *clusterv1.ManagedClusterList

	err := retryAPIRead(ctx, "listing managed clusters for CGU target validation", func(requestCtx context.Context) error {
		current := &clusterv1.ManagedClusterList{}
		if readErr := managedBuilder.GetClient().List(requestCtx, current); readErr != nil {
			return readErr
		}

		managed = current

		return nil
	})
	if err != nil {
		return nil, err
	}

	klog.V(90).Infof("Read %d ManagedClusters for CGU target selection", len(managed.Items))

	return managed, nil
}

// validateCGUSelectedTargets checks that current selects only clusterName from the given managed clusters.
func validateCGUSelectedTargets(
	current *cguv1alpha1.ClusterGroupUpgrade, managed []clusterv1.ManagedCluster, clusterName string) error {
	key := client.ObjectKeyFromObject(current)

	targets, err := selectedCGUClusters(current, managed)
	if err != nil {
		return fmt.Errorf("checking targets of CGU %s: %w", key, err)
	}

	if len(targets) != 1 || !targets[clusterName] {
		return fmt.Errorf("CGU %s selects %v; this workflow requires only spoke %q", key, targets, clusterName)
	}

	klog.Infof("CGU %s targets only the configured spoke %q", key, clusterName)

	return nil
}

// selectedCGUClusters resolves a CGU's explicit names and selectors against the supplied ManagedClusters.
// It returns a set of selected names or an error for an invalid selector.
func selectedCGUClusters(
	cguObj *cguv1alpha1.ClusterGroupUpgrade, clusters []clusterv1.ManagedCluster) (map[string]bool, error) {
	klog.V(90).Infof("Resolving targets for CGU %s/%s among %d ManagedClusters",
		cguObj.Namespace, cguObj.Name, len(clusters))

	targets := make(map[string]bool)
	for _, name := range cguObj.Spec.Clusters {
		targets[name] = true
	}

	for _, selector := range cguObj.Spec.ClusterLabelSelectors {
		match, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			return nil, err
		}

		for _, cluster := range clusters {
			if match.Matches(labels.Set(cluster.Labels)) {
				targets[cluster.Name] = true
			}
		}
	}

	//nolint:staticcheck // Existing CGUs may still use the legacy cluster selector.
	for _, expression := range cguObj.Spec.ClusterSelector {
		parts := strings.Split(expression, "=")
		if len(parts) > 2 {
			return nil, fmt.Errorf("invalid legacy cluster selector %q", expression)
		}

		value := ""
		if len(parts) == 2 {
			value = parts[1]
		}

		for _, cluster := range clusters {
			if label, exists := cluster.Labels[parts[0]]; exists && label == value {
				targets[cluster.Name] = true
			}
		}
	}

	klog.V(90).Infof("CGU %s/%s selected %d clusters", cguObj.Namespace, cguObj.Name, len(targets))

	return targets, nil
}
