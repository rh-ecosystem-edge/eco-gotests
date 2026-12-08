package scenario

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/gitops"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/scalecycle"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type workerCycle struct {
	originalNode, originalInfraEnv                          types.UID
	annotated, bmhPruned, infraEnvPruned, removed, restored string
}

// Rehearse the actual edits before the first push; Git-only revert does not need them.
func (env *target) prepareWorkerCycle() workerCycle {
	By("validating the staged worker edits and recording the original resource identities")

	var cycle workerCycle

	content, err := env.siteRepo.ReadFile(tsparams.ClusterInstanceFile)
	Expect(err).NotTo(HaveOccurred())
	cycle.annotated, err = transform.PrepAnnotate(content, env.worker)
	Expect(err).NotTo(HaveOccurred())
	cycle.bmhPruned, err = transform.PrepPrune(cycle.annotated, env.worker)
	Expect(err).NotTo(HaveOccurred())
	node, err := SpokeAPIClient.CoreV1Interface.Nodes().Get(context.Background(), env.worker, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())

	cycle.originalNode = node.UID
	cycle.originalInfraEnv, err = scalecycle.InfraEnvUID(HubAPIClient, env.worker, env.spokeName)
	Expect(err).NotTo(HaveOccurred())

	last := cycle.bmhPruned
	if cycle.originalInfraEnv != "" {
		cycle.infraEnvPruned, err = transform.PrepInfraEnvPrune(last, env.worker)
		Expect(err).NotTo(HaveOccurred())

		last = cycle.infraEnvPruned
	}

	cycle.removed, err = transform.RemoveWorkerBlock(last, env.worker)
	Expect(err).NotTo(HaveOccurred())
	cycle.restored, err = transform.ReAddWorkerBlock(cycle.removed, env.savedBlock, env.worker)
	Expect(err).NotTo(HaveOccurred())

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
	Expect(env.siteRepo.WriteFile(tsparams.ClusterInstanceFile, cycle.infraEnvPruned)).To(Succeed())
	sha, err := env.siteRepo.CommitAndPush("ztpfw scale-in: prune worker InfraEnv", tsparams.ClusterInstanceFile)
	Expect(err).NotTo(HaveOccurred())
	Expect(gitops.WaitForRevisionSynced(HubAPIClient, ZTPFWConfig.ArgoCDApp, tsparams.OpenshiftGitOpsNamespace,
		sha, tsparams.ArgoCDSyncTimeout, tsparams.ArgoCDSyncPollInterval)).To(Succeed())

	key := client.ObjectKey{Name: env.worker, Namespace: env.spokeName}
	Expect(scalecycle.WaitForInfraEnvPruned(HubAPIClient.Client, key, current, tsparams.SiteConfigSettleTime)).
		To(Succeed(), "worker InfraEnv did not disappear")
}
