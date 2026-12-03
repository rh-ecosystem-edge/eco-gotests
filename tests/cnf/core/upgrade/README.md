# Core Cluster Upgrade

Validates an automated OCP Core cluster upgrade from 4.22 to 5.0 driven entirely by ACM
policies and TALM, with no manual intervention on the spoke.

The suite does not define the upgrade. The hub's GitOps repo does, via the telco-reference
PolicyGenerator set. The test only drives the phases TALM expects: label the cluster, create a
ClusterGroupUpgrade, wait, assert.

Single hop, `4.22.22 -> 5.0.1`. 5.0.0 is not reachable from 4.22.22 — the published edges into
it are 4.22.17 through 4.22.21 — so the target is 5.0.1, a direct edge in the `fast-5.0`
channel. The intermediate z-stream bump the telco-reference example performs buys nothing here
and is skipped.

## Prerequisites

**Hub:** ACM and TALM installed. The upgrade policies rendered into the `ztp-policies`
namespace (`tsparams.ZtpPoliciesNamespace`), with a `ManagedClusterSetBinding` in that
namespace — a Placement selects nothing without one.

**Spoke:** Multi-node OCP on 4.22.22, registered to the hub. This suite assumes the single
default `worker` pool (`tsparams.WorkerMcpName`), not the partitioned worker-1/2/3 pools the
telco-reference design uses.

| Variable | Required | Purpose |
|----------|----------|---------|
| `KUBECONFIG` | Yes | Hub kubeconfig |
| `ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME` | Yes | Name of the ManagedCluster to upgrade |
| `ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG` | No | Spoke kubeconfig. Without it the spoke-side assertions (ClusterVersion, MCP state) are skipped and the test trusts CGU completion alone. |

```bash
export ECO_TEST_FEATURES="core/upgrade"
export ECO_TEST_LABELS="core-upgrade"
make run-tests
```

Pre-caching is a separate `It` labelled `core-upgrade-precache`. It adds roughly 40 minutes and
~40GB per node, so it is opt-in: filter it out with `"core-upgrade && !core-upgrade-precache"`,
or run it alone ahead of a maintenance window with `"core-upgrade-precache"`. Set a Ginkgo
timeout covering the whole run; a validated 3+2 node run took ~38m pre-cache, ~60m control
plane, ~29m workers.

## Test steps

Each phase is one CGU over one set of policies, selected onto the cluster by a phase label.
Policy names below omit their `core-upgrade-` prefix; see `tsparams/consts.go`.

**1. Pre-cache** (optional) — label `upgrade-precache`, CGU `core-upgrade-precache`, policies
`precache-controlplane-5-0`, `precache-worker-5-0`, `precache-validator-5-0`. Pins the 5.0.1
release images onto every node via PinnedImageSet so the upgrade itself does not wait on pulls.

**2. Control plane** — label `upgrade-version-5-0`, CGU `core-upgrade-5-0`, policies `prep-5-0`,
`ocp-5-0`, `olm-5-0`, `validate-5-0`.

`prep-5-0` pauses the worker MachineConfigPool first, so the control plane can move to 5.0
while the workers stay on their 4.22 RHCOS image. The kubelet ships inside that image, so
worker kubelet version is a property of the pool, not of the cluster — this is what keeps the
workers from rebooting alongside the control plane.

**3. Workers** — label `upgrade-finish`, CGU `core-upgrade-finish`, policies `workers-1`,
`precache-cleanup-5-0`. Unpauses the pool and lets it roll, then removes the PinnedImageSets.

TALM removes each phase label via `actions.afterCompletion` once its CGU finishes.

### Why the label is applied before each CGU is created

`actions.beforeEnable.addClusterLabels` does not fire until `spec.enable` flips to `true`, and
TALM resolves `managedPolicies` before that. Creating the CGU first yields
`NotAllManagedPoliciesExist`, because the upgrade Placements only select the cluster once it
carries the phase label and the policies have propagated into its namespace.

`helper.CreateValidatedCgu` therefore creates each CGU disabled and asserts `Validated=True`
before `helper.EnableCguAndWait` enables it, so a resolution failure surfaces immediately
instead of as a CGU that sits idle until its 8-hour timeout.

## Expected results

- Each CGU reaches `Validated=True`, then completes with `status.status.completedAt` set.
- After the control plane phase: the spoke reports `tsparams.TargetVersion`, and the worker
  pool is still `paused=true`.
- After the worker phase: the pool is unpaused and reaches `Updated=True`, the spoke reports
  the target version, and the cluster is `Available=True` / `Progressing=False`.

Checking the pause state matters before trusting `Updated`: a paused pool reports
`Updated=True` while a newly rendered config sits pending, so `Updated` alone does not mean the
nodes rebooted onto the new image.

## Layout

```
upgrade_suite_test.go                 Suite bootstrap and reporting.

tests/
  core-upgrade-422-to-50.go           The two It blocks, both CNF-24965: pre-cache and the
                                      upgrade itself.
                                        runUpgradePhase()            label -> create -> validate -> enable -> wait
                                        verifyControlPlaneUpgraded() target version reached, workers still paused
                                        verifyWorkersUpgraded()      pool unpaused and updated, cluster settled

internal/
  coreinittools/coreinittools.go      HubAPIClient, SpokeAPIClient, ManagedClusterName.
                                      SpokeAPIClient is nil when ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG
                                      is unset, which is what makes the spoke assertions
                                      optional.

  helper/cgu.go                       CreateValidatedCgu()  create disabled, wait for Validated=True
                                      EnableCguAndWait()    flip enable, wait for completedAt

  helper/cluster.go                   AddClusterLabel()            apply a phase label to the ManagedCluster
                                      VerifyClusterVersion()       spoke is on an expected version
                                      VerifyClusterVersionSettled() Available=True, Progressing=False
                                      VerifyWorkerMcpPaused()      pool pause state matches expectation
                                      WaitForWorkerMcpUpdated()    pool reaches Updated=True

  tsparams/consts.go                  Every version, namespace, policy name, CGU name, cluster
                                      label and timeout the suite uses.
  tsparams/upgradevars.go             Ginkgo labels and the failure reporter config.
```

`TargetVersion` and the `5-0` suffixes in `tsparams/consts.go` are tied to the policy names the
hub renders. Changing the target release means changing both, in step with the GitOps repo.

- [Telco Core upgrade procedure](https://github.com/openshift-kni/telco-reference/tree/main/telco-core/configuration)
- [Jira: CNF-24965](https://redhat.atlassian.net/browse/CNF-24965)
