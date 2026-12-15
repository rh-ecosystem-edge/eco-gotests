package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	cguv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/cgu/clustergroupupgrades/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateconfig"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VerifyConfiguredClusterGroupUpgrades creates or updates and verifies the configured CGUs using the hub client.
// It skips an empty configuration and fails the current Ginkgo spec on an apply or verification error.
func VerifyConfiguredClusterGroupUpgrades(ctx SpecContext) {
	By("Checking that the RDS Core update configuration is available")
	Expect(RDSCoreUpdateConfig).NotTo(BeNil(), "RDS Core update configuration must be available")

	if len(RDSCoreUpdateConfig.Upgrades) == 0 {
		Skip("No ClusterGroupUpgrades configured")
	}

	By("Checking the configured ClusterGroupUpgrades")
	Expect(rdscoreupdateconfig.ValidateUpgrades(RDSCoreUpdateConfig.Upgrades)).To(Succeed(),
		"Configured ClusterGroupUpgrades are invalid")

	klog.Infof("Applying and verifying %d configured ClusterGroupUpgrades", len(RDSCoreUpdateConfig.Upgrades))

	for _, upgrade := range RDSCoreUpdateConfig.Upgrades {
		emitWorkflowStep(fmt.Sprintf("Applying ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name))
		Expect(ApplyClusterGroupUpgrade(ctx, HubAPIClient, upgrade)).To(Succeed(),
			"Failed to apply ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name)

		builder, err := newConfiguredCGUBuilder(HubAPIClient, upgrade)
		Expect(err).NotTo(HaveOccurred(), "Failed to initialize ClusterGroupUpgrade %s/%s for verification",
			upgrade.Namespace, upgrade.Name)

		By(fmt.Sprintf("Verifying ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name))
		Eventually(func() error {
			requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()

			return verifyCGUFields(requestCtx, builder, upgrade)
		}).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(5*time.Second).
			Should(Succeed(), "Failed to verify ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name)

		klog.Infof("Verified configured fields of ClusterGroupUpgrade %s/%s", upgrade.Namespace, upgrade.Name)
	}
}

// verifyCGUFields reads the CGU identified by upgrade through builder and compares its configured fields.
// It returns an error if the read fails or the actual fields differ from the requested fields.
func verifyCGUFields(ctx context.Context, builder *cgu.CguBuilder, upgrade rdscoreupdateconfig.Upgrade) error {
	current := &cguv1alpha1.ClusterGroupUpgrade{}
	key := client.ObjectKey{Name: upgrade.Name, Namespace: upgrade.Namespace}

	klog.V(90).Infof("Reading CGU %s to verify configured fields", key)

	if err := builder.GetClient().Get(ctx, key, current); err != nil {
		return fmt.Errorf("failed to read CGU: %w", err)
	}

	expected := current.DeepCopy()
	if err := applyCGUFields(expected, upgrade); err != nil {
		return fmt.Errorf("failed to configure expected CGU: %w", err)
	}

	changed, err := cguSpecChanged(current, expected)
	if err != nil || !changed {
		return err
	}

	diff, err := client.MergeFrom(current).Data(expected)
	if err != nil {
		return fmt.Errorf("failed to compare CGU fields: %w", err)
	}

	return fmt.Errorf("CGU differs from the configured fields: %s", diff)
}
