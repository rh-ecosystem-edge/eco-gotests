package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VerifyUpgradePrerequisites checks the configured order and both cluster identities.
func VerifyUpgradePrerequisites(ctx SpecContext) {
	Expect(RDSCoreUpdateConfig).NotTo(BeNil())

	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	Expect(HubAPIClient).NotTo(BeNil(), "KUBECONFIG must provide access to the hub")
	Expect(SpokeAPIClient).NotTo(BeNil(), "ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE must provide access to the spoke")
	Expect(validateUpgradeOrder(RDSCoreUpdateConfig.Upgrades)).To(Succeed())

	clusterName, err := configuredSpokeName(RDSCoreUpdateConfig)
	Expect(err).NotTo(HaveOccurred())
	Expect(validateSpokeIdentity(ctx, HubAPIClient, SpokeAPIClient, clusterName)).To(Succeed())
}

func configuredSpokeName(cfg *rdscoreupdateconfig.Config) (string, error) {
	if cfg.SpokeManagedCluster != "" {
		return cfg.SpokeManagedCluster, nil
	}

	if len(cfg.ManagedClusters) == 1 && cfg.ManagedClusters[0] != "" {
		return cfg.ManagedClusters[0], nil
	}

	return "", fmt.Errorf("set rdscoreupdate_spoke_managed_cluster when exactly one managed cluster is not configured")
}

func validateSpokeIdentity(ctx context.Context, hub, spoke *clients.Settings, clusterName string) error {
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	builder := ocm.NewManagedClusterBuilder(hub, clusterName)
	if err := builder.GetError(); err != nil {
		return fmt.Errorf("initializing ManagedCluster %q: %w", clusterName, err)
	}

	managed := &clusterv1.ManagedCluster{}
	if err := builder.GetClient().Get(requestCtx, client.ObjectKey{Name: clusterName}, managed); err != nil {
		return fmt.Errorf("reading ManagedCluster %q on the hub: %w", clusterName, err)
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

	version, err := spoke.ConfigV1Interface.ClusterVersions().Get(requestCtx, "version", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading ClusterVersion on the spoke: %w", err)
	}

	if string(version.Spec.ClusterID) != clusterID {
		return fmt.Errorf("spoke cluster ID %q does not match ManagedCluster %q ID %q",
			version.Spec.ClusterID, clusterName, clusterID)
	}

	nodes, err := spoke.K8sClient.CoreV1().Nodes().List(requestCtx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing spoke nodes: %w", err)
	}

	if len(nodes.Items) == 0 {
		return fmt.Errorf("spoke %q has no nodes", clusterName)
	}

	klog.Infof("Verified spoke ManagedCluster %q (cluster ID %s), with %d nodes", clusterName, clusterID, len(nodes.Items))

	return nil
}

func validateUpgradeOrder(upgrades []rdscoreupdateconfig.Upgrade) error {
	positions := make(map[client.ObjectKey]int, len(upgrades))
	for index, upgrade := range upgrades {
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

	return nil
}

// StageConfiguredClusterGroupUpgrades creates or updates all CGUs with enable set to false.
func StageConfiguredClusterGroupUpgrades(ctx SpecContext) {
	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	for _, upgrade := range RDSCoreUpdateConfig.Upgrades {
		By(fmt.Sprintf("Staging disabled ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name))
		Expect(stageCGU(ctx, HubAPIClient, upgrade)).To(Succeed())
	}

	clusterName, err := configuredSpokeName(RDSCoreUpdateConfig)
	Expect(err).NotTo(HaveOccurred())
	Expect(validateCGUTargets(ctx, HubAPIClient, RDSCoreUpdateConfig.Upgrades, clusterName)).To(Succeed())
	Expect(validateStagedCGUOrder(ctx, HubAPIClient, RDSCoreUpdateConfig.Upgrades)).To(Succeed())
}

func validateStagedCGUOrder(
	ctx context.Context, hub *clients.Settings, upgrades []rdscoreupdateconfig.Upgrade) error {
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

func stageCGU(ctx context.Context, hub *clients.Settings, upgrade rdscoreupdateconfig.Upgrade) error {
	builder, err := newConfiguredCGUBuilder(hub, upgrade)
	if err != nil {
		return err
	}

	current := &cguv1alpha1.ClusterGroupUpgrade{}
	key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}

	err = builder.GetClient().Get(ctx, key, current)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("reading existing CGU %s: %w", key, err)
	}

	if err == nil {
		if err := validateCGUNotStarted(current); err != nil {
			return err
		}
	}

	disabled := false

	upgrade.Enable = &disabled
	if err := ApplyClusterGroupUpgrade(ctx, hub, upgrade); err != nil {
		return err
	}

	return wait.PollUntilContextTimeout(ctx, 5*time.Second, 30*time.Second, true,
		func(requestCtx context.Context) (bool, error) {
			if err := verifyCGUFields(requestCtx, builder, upgrade); err != nil {
				klog.V(90).Infof("Waiting for CGU %s to match its staged configuration: %v", key, err)

				return false, nil
			}

			return true, nil
		})
}

func validateCGUNotStarted(current *cguv1alpha1.ClusterGroupUpgrade) error {
	condition := meta.FindStatusCondition(current.Status.Conditions, "Succeeded")
	if current.Spec.Enable == nil || *current.Spec.Enable || !current.Status.Status.StartedAt.IsZero() ||
		!current.Status.Status.CompletedAt.IsZero() || (condition != nil && condition.Status != metav1.ConditionUnknown) {
		return fmt.Errorf("CGU %s/%s has been enabled or started, or has a terminal status; use a new disabled CGU",
			current.Namespace, current.Name)
	}

	return nil
}

func validateCGUTargets(
	ctx context.Context, hub *clients.Settings, upgrades []rdscoreupdateconfig.Upgrade, clusterName string) error {
	managedBuilder := ocm.NewManagedClusterBuilder(hub, clusterName)
	if err := managedBuilder.GetError(); err != nil {
		return err
	}

	managed := &clusterv1.ManagedClusterList{}
	if err := managedBuilder.GetClient().List(ctx, managed); err != nil {
		return fmt.Errorf("listing managed clusters for CGU target validation: %w", err)
	}

	for _, upgrade := range upgrades {
		builder := cgu.NewCguBuilder(hub, upgrade.Name, upgrade.Namespace, 1)
		if err := builder.GetError(); err != nil {
			return err
		}

		current := &cguv1alpha1.ClusterGroupUpgrade{}

		key := client.ObjectKey{Namespace: upgrade.Namespace, Name: upgrade.Name}
		if err := builder.GetClient().Get(ctx, key, current); err != nil {
			return fmt.Errorf("reading staged CGU %s: %w", key, err)
		}

		targets, err := selectedCGUClusters(current, managed.Items)
		if err != nil {
			return fmt.Errorf("checking targets of CGU %s: %w", key, err)
		}

		if len(targets) != 1 || !targets[clusterName] {
			return fmt.Errorf("CGU %s selects %v; this workflow requires only spoke %q", key, targets, clusterName)
		}

		klog.Infof("CGU %s targets only the configured spoke %q", key, clusterName)
	}

	return nil
}

func selectedCGUClusters(
	cguObj *cguv1alpha1.ClusterGroupUpgrade, clusters []clusterv1.ManagedCluster) (map[string]bool, error) {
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

	return targets, nil
}
