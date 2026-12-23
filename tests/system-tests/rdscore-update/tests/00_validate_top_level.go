package tests

import (
	. "github.com/onsi/ginkgo/v2"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdatecommon"
)

var _ = Describe(
	"RDS Core Update Top Level Suite",
	Ordered,
	Label("rdscore-update-workflow"), func() {
		var syncState *rdscoreupdatecommon.ArgoCDAutoSyncState

		BeforeAll(func() {
			syncState = &rdscoreupdatecommon.ArgoCDAutoSyncState{}

			// DeferCleanup(func(ctx SpecContext) {
			// 	rdscoreupdatecommon.RestoreArgoCDAutoSync(ctx, syncState)
			// }, NodeTimeout(90*time.Second))
		})

		It("validates the hub and spoke upgrade prerequisites", Label("cluster-group-upgrade"),
			rdscoreupdatecommon.VerifyUpgradePrerequisites)

		It("disables Argo CD application auto-sync", Label("argocd-auto-sync", "argocd-auto-sync-disable"),
			func(ctx SpecContext) {
				rdscoreupdatecommon.DisableArgoCDAutoSync(ctx, syncState)
			})

		It("sets and removes the configured ManagedCluster labels", Label("managed-cluster-labels"),
			rdscoreupdatecommon.VerifyManagedClusterLabels)

		It("creates or updates disabled ClusterGroupUpgrades", Label("cluster-group-upgrade"),
			rdscoreupdatecommon.StageConfiguredClusterGroupUpgrades)

		It("monitors node reboots and runs ClusterGroupUpgrades in order", Label("cluster-group-upgrade"),
			rdscoreupdatecommon.RunConfiguredClusterGroupUpgrades)

		// It("re-enables Argo CD application auto-sync if needed", Label("argocd-auto-sync", "argocd-auto-sync-enable"),
		//	func(ctx SpecContext) {
		//		rdscoreupdatecommon.RestoreArgoCDAutoSync(ctx, syncState)
		//	})
	})
