package scenario

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/gitops"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/scalecycle"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type workerCycle struct {
	originalNode, originalInfraEnv types.UID
	gitops.WorkerEdits
}

// Rehearse the actual edits before the first push; Git-only revert does not need them.
func (env *target) prepareWorkerCycle(firmware string) workerCycle {
	By("validating the staged worker edits and recording the original resource identities")

	var cycle workerCycle

	node, err := SpokeAPIClient.CoreV1Interface.Nodes().Get(context.Background(), env.worker, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())

	cycle.originalNode = node.UID
	cycle.originalInfraEnv, err = scalecycle.InfraEnvUID(HubAPIClient, env.worker, env.spokeName)
	Expect(err).NotTo(HaveOccurred())

	cycle.WorkerEdits, err = env.renderGuard.PlanWorkerCycle(env.sourceManifest, firmware, cycle.originalInfraEnv != "")
	Expect(err).NotTo(HaveOccurred(), "rendered worker scale cycle is unsafe")

	return cycle
}

// pruneInfraEnv runs after confirmed BMH and Agent deletion, before removing the worker block.
func (env *target) pruneInfraEnv(cycle workerCycle) {
	if cycle.originalInfraEnv == "" {
		return
	}

	By("pruning the per-worker InfraEnv while the worker is still declared")

	current, err := scalecycle.InfraEnvUID(HubAPIClient, env.worker, env.spokeName)
	Expect(err).NotTo(HaveOccurred())

	if current == "" {
		return
	}

	Expect(current).To(Equal(cycle.originalInfraEnv), "worker InfraEnv was replaced before its prune")
	Expect(env.siteRepo.WriteFile(env.siteRepo.ClusterInstanceFile, cycle.InfraEnvPruned)).To(Succeed())
	sha, err := env.siteRepo.CommitAndPush("ztpfw scale-in: prune worker InfraEnv", env.siteRepo.ClusterInstanceFile)
	Expect(err).NotTo(HaveOccurred())
	Expect(gitops.WaitForRevisionSynced(HubAPIClient, ZTPFWConfig.ArgoCDApp, tsparams.OpenshiftGitOpsNamespace,
		sha, tsparams.ArgoCDSyncTimeout, tsparams.ArgoCDSyncPollInterval)).To(Succeed())

	key := client.ObjectKey{Name: env.worker, Namespace: env.spokeName}
	Expect(scalecycle.WaitForInfraEnvPruned(HubAPIClient.Client, key, current, tsparams.SiteConfigSettleTime)).
		To(Succeed(), "worker InfraEnv did not disappear")
}
