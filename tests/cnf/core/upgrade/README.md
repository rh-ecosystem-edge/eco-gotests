# Core Cluster Upgrade

Validates an automated OCP Core cluster upgrade driven entirely by ACM policies and TALM, with
no manual intervention on the spoke.

The suite does not define the upgrade. The hub's GitOps repo does, via the telco-reference
PolicyGenerator set. The test only drives the phases TALM expects: label the cluster, create a
ClusterGroupUpgrade, wait, assert.

It ships configured for `4.22.x -> 5.0.1`, but nothing about that pair is compiled in. The
target release, the namespaces, and the worker pools all come from configuration.

## Configuration

Defaults live in `internal/upgradeconfig/default.yaml` and any of them can be overridden by
environment variable.

```yaml
target_version: 5.0.1
policy_name_prefix: core-upgrade
policies_namespace: ztp-policies
cgu_namespace: default
worker_mcps:
  - worker
worker_policies:
  - core-upgrade-workers-1
```

**`target_version` drives everything version-specific.** Policy names and the upgrade-version
cluster label are derived from its major.minor, so `5.0.1` yields `core-upgrade-ocp-5-0`,
`core-upgrade-prep-5-0`, the `upgrade-version-5-0` label, and so on. Retargeting a different
z-stream is a one-value change; a different minor works the same way, provided the hub renders
policies under the matching suffix.

**`worker_mcps` and `worker_policies` are positional.** Entry *i* of `worker_policies`
unpauses pool *i*. A cluster using the single default pool lists one of each; the
telco-reference partitioned design lists `worker-1/2/3` against `core-upgrade-workers-1/2/3`.
The test asserts the two lists are the same length before doing anything.

| Variable | Required | Purpose |
|----------|----------|---------|
| `KUBECONFIG` | Yes | Hub kubeconfig |
| `ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME` | Yes | ManagedCluster to upgrade |
| `ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG` | No | Spoke kubeconfig. Without it the spoke-side assertions (ClusterVersion, MCP state) are skipped and the test trusts CGU completion alone. |
| `ECO_CNF_CORE_UPGRADE_TARGET_VERSION` | No | Overrides `target_version` |
| `ECO_CNF_CORE_UPGRADE_POLICY_NAME_PREFIX` | No | Overrides `policy_name_prefix` |
| `ECO_CNF_CORE_UPGRADE_POLICIES_NAMESPACE` | No | Overrides `policies_namespace` |
| `ECO_CNF_CORE_UPGRADE_CGU_NAMESPACE` | No | Overrides `cgu_namespace` |
| `ECO_CNF_CORE_UPGRADE_WORKER_MCPS` | No | Comma-separated, overrides `worker_mcps` |
| `ECO_CNF_CORE_UPGRADE_WORKER_POLICIES` | No | Comma-separated, overrides `worker_policies` |

## Prerequisites

**Hub:** ACM and TALM installed. The upgrade policies rendered into `policies_namespace`, with
a `ManagedClusterSetBinding` in that namespace — a Placement selects nothing without one.

**Spoke:** Multi-node OCP registered to the hub, on a release with a published upgrade edge to
`target_version`. The suite does not check the starting version.

```bash
export KUBECONFIG=/path/to/hub/kubeconfig
export ECO_CNF_CORE_UPGRADE_MANAGED_CLUSTER_NAME=my-spoke
export ECO_CNF_CORE_UPGRADE_SPOKE_KUBECONFIG=/path/to/spoke/kubeconfig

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
Names below are shown as rendered for a 5.0.1 target.

**1. Pre-cache** (optional) — label `upgrade-precache`, CGU `core-upgrade-precache`, policies
`precache-controlplane-5-0`, `precache-worker-5-0`, `precache-validator-5-0`. Pins the target
release images onto every node via PinnedImageSet so the upgrade does not wait on pulls.

**2. Control plane** — label `upgrade-version-5-0`, CGU `core-upgrade-5-0`, policies
`prep-5-0`, `ocp-5-0`, `olm-5-0`, `validate-5-0`.

`prep-5-0` pauses the worker pools first, so the control plane can move to the new release
while the workers stay on their old RHCOS image. The kubelet ships inside that image, so worker
kubelet version is a property of the pool, not of the cluster — this is what keeps the workers
from rebooting alongside the control plane.

**3. Workers** — label `upgrade-finish`, CGU `core-upgrade-finish`, policies from
`worker_policies` plus `precache-cleanup-5-0`. Unpauses the pools and lets them roll, then
removes the PinnedImageSets.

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
- After the control plane phase: the spoke reports `target_version`, and every pool in
  `worker_mcps` is still `paused=true`.
- After the worker phase: every pool is unpaused and reaches `Updated=True`, the spoke reports
  the target version, and the cluster is `Available=True` / `Progressing=False`.

Checking the pause state matters before trusting `Updated`: a paused pool reports
`Updated=True` while a newly rendered config sits pending, so `Updated` alone does not mean the
nodes rebooted onto the new image.

## Layout

```
upgrade_suite_test.go                 Suite bootstrap and reporting.

tests/
  core-upgrade.go                     The two It blocks: pre-cache and the upgrade itself.
                                        runUpgradePhase()            label -> create -> validate -> enable -> wait
                                        verifyControlPlaneUpgraded() target version reached, workers still paused
                                        verifyWorkersUpgraded()      pools unpaused and updated, cluster settled

internal/
  upgradeconfig/config.go             UpgradeConfig: embeds CoreConfig, reads default.yaml and
                                      the env overrides, builds the spoke client. Derives the
                                      policy, CGU and label names from target_version via
                                      VersionSuffix(), PolicyName(), UpgradePolicies(),
                                      PrecachePolicies(), FinishPolicies().
  upgradeconfig/default.yaml          The defaults above.

  upgradeinittools/                   HubAPIClient, SpokeAPIClient, UpgradeConfig.
                                      SpokeAPIClient is nil when no spoke kubeconfig is set,
                                      which is what makes the spoke assertions optional.

  helper/cgu.go                       CreateValidatedCgu()  create disabled, wait for Validated=True
                                      EnableCguAndWait()    flip enable, wait for completedAt

  helper/cluster.go                   AddClusterLabel()             apply a phase label to the ManagedCluster
                                      VerifyClusterVersion()        spoke is on an expected version
                                      VerifyClusterVersionSettled() Available=True, Progressing=False
                                      VerifyWorkerMcpsPaused()      every pool's pause state matches
                                      WaitForWorkerMcpsUpdated()    every pool reaches Updated=True

  tsparams/                           Ginkgo labels, timeouts, the two unversioned cluster
                                      labels, and the reporter config.
```

- [Telco Core upgrade procedure](https://github.com/openshift-kni/telco-reference/tree/main/telco-core/configuration)
- [Jira: CNF-24965](https://redhat.atlassian.net/browse/CNF-24965)
