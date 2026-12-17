# RDS Core Update System Tests

This suite runs a ZTP-based RDS Core update on one managed spoke cluster. Its ordered workflow disables auto-sync on the
configured clusters application, applies ManagedCluster label changes, stages the configured ClusterGroupUpgrades with
`enable: false`, then enables and waits for them one at a time in the order given. Label and CGU changes remain on the
cluster after the test.
The workflow stops on failure. Its auto-sync restore step and cleanup are currently commented out in the top-level suite,
so a run can leave auto-sync disabled.

`KUBECONFIG` must point to the hub. `ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE` must point to the spoke. The suite compares
the spoke's cluster ID with the hub ManagedCluster claim and monitors the boot history of all nodes on that spoke.

## Configuration

The suite loads the YAML file named by `ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH` if set; otherwise it loads
`internal/rdscoreupdateconfig/default.yaml`. It then applies environment variables. A custom file replaces the default
file, so it must include all settings needed by the workflow. Unknown YAML fields are rejected. Top-level YAML keys use
the `rdscoreupdate_` prefix; nested upgrade fields do not.
The default file targets the `clusters` application in `openshift-gitops` and contains no cluster or upgrade targets.
The auto-sync helpers provide separate enable and disable operations. The disable operation saves the original policy
so the restore operation can re-enable auto-sync if the workflow disabled it.
For applications managed by an ApplicationSet, direct auto-sync changes can be overwritten by the ApplicationSet
controller; see the [Argo CD documentation](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/).

| Environment variable | Purpose |
| --- | --- |
| `ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH` | Path to an optional YAML configuration file. |
| `ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAME` | Argo CD clusters application name. |
| `ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAMESPACE` | Namespace of the clusters application on the hub. |
| `ECO_RDSCORE_UPDATE_MANAGED_CLUSTERS` | Comma-separated managed cluster names to relabel. |
| `ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE` | Path to the kubeconfig for the spoke being upgraded. |
| `ECO_RDSCORE_UPDATE_SPOKE_MANAGED_CLUSTER` | ManagedCluster name for the spoke; optional if exactly one managed cluster is configured. |
| `ECO_RDSCORE_UPDATE_LABELS_TO_ADD` | Comma-separated `key:value` labels to add or update. |
| `ECO_RDSCORE_UPDATE_LABELS_TO_REMOVE` | Comma-separated label keys to remove. |
| `ECO_RDSCORE_UPDATE_REBOOT_CAPTURE_TIMEOUT_MINUTES` | Per-node reboot capture retry budget and final observation grace, in minutes; defaults to 15. |
| `ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_ENABLED` | Enable optional spoke-node image inventory monitoring. |
| `ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_FAIL_ON_INCOMPLETE` | Deprecated; accepted for compatibility and does not fail successful CGUs. |
| `ECO_RDSCORE_UPDATE_IMAGE_CACHE_MONITORING_SAVE_SNAPSHOTS` | Save full image inventories; set to `true` in a custom file if needed. |

Configure upgrades in YAML. Each entry can use explicit `clusters`, `cluster_label_selectors`, or both. `enable` and
`delete_objects` are optional booleans; `timeout` and `timeout_minutes` both specify minutes and nonzero values must
agree if both are provided. A zero or omitted timeout leaves the existing value unchanged, or uses the API default on
creation. A new CGU requires at least one cluster or selector and one managed policy. Its `max_concurrency` defaults to
1 when omitted or zero. This workflow stages every CGU as disabled regardless of the configured `enable` value, then
enables it after the previous CGU finishes. A CGU already enabled or previously started cannot be reused.
CGUs using `manifestWorkTemplates` or `preCaching: true` are not supported by this policy-based workflow. Existing
pre-caching may already have started before the suite inspects a reused CGU.

Configured CGUs must be in execution order: a CGU listed as a blocker must appear earlier in the list. All staged CGUs
must select only the configured spoke. Each CGU has its own remediation timeout plus a three-minute observation grace
period; the grace period does not change TALM's timeout.
The workflow validates proposed targets before staging, then checks them again after waiting for blockers and immediately
before enablement. After enablement, it checks TALM's recorded targets when available and otherwise checks the live
selector. If the live selector no longer matches the spoke and a configured CGU action may have changed it, the workflow
waits for recorded targets and checks them during the watch; if targets remain unverifiable at completion, the workflow
fails. It revalidates targets and blockers if the CGU identity or spec changes. Post-enable checks detect changes but
cannot prevent or roll back remediation that may already have started. Cluster selectors use ManagedCluster labels,
which can change between checks. Use explicit cluster names when selectors are not needed.

The suite preserves fields omitted from an existing CGU. An omitted `managed_policies` inherits a nonempty existing
list; an explicit empty list is rejected. When either target selection field is supplied, it replaces
the entire cluster selection, including any legacy `clusterSelector`, with the configured clusters and selectors.
It does not change the spec of an enabled CGU; use a disabled CGU for changes. Duplicate names in the same namespace
are rejected. For example:

```yaml
rdscoreupdate_clusters_app_name: clusters
rdscoreupdate_clusters_app_namespace: openshift-gitops
rdscoreupdate_spoke_managed_cluster: test-cluster
rdscoreupdate_managed_clusters: [test-cluster]
rdscoreupdate_labels_to_add:
  upgrade-version-4-20: ""
rdscoreupdate_labels_to_remove: [old-upgrade-label]
rdscoreupdate_reboot_capture_timeout_minutes: 15
rdscoreupdate_image_cache_monitoring:
  enabled: true
  fail_on_incomplete: false
  save_snapshots: true
rdscoreupdate_upgrades:
  - name: upgrade-20
    namespace: default
    enable: false
    clusters: [test-cluster]
    cluster_label_selectors:
      - match_labels:
          upgrade-version-4-20: ""
        match_expressions:
          - key: site
            operator: In
            values: [site-a, site-b]
    managed_policies:
      - core-upgrade-prep-20
      - core-upgrade-ocp-20
      - core-upgrade-olm-20
      - core-upgrade-validate-20
    max_concurrency: 1
    timeout_minutes: 480
    actions:
      before_enable:
        add_cluster_labels:
          upgrade-phase: in-progress
        remove_cluster_labels: [upgrade-queued]
      after_completion:
        add_cluster_labels:
          upgrade-version: "4.20"
        remove_cluster_labels: [upgrade-version-4-20, upgrade-phase]
        delete_objects: true
    blocking_crs:
      - name: upgrade-19
        namespace: default
```

The selector matches clusters with `upgrade-version-4-20: ""` and a `site` label of `site-a` or `site-b`.

## Running

Configure at least one managed cluster and one label to add or remove, then run the workflow:

```bash
export KUBECONFIG=/path/to/hub-kubeconfig
export ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE=/path/to/spoke-kubeconfig
export ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH=/path/to/update-config.yaml
export ECO_TEST_FEATURES=rdscore-update
make run-tests
```

The suite records Ginkgo steps for staging and enabling each CGU, observed policy starts, and reboot and pinned-image
collection. In the normal serial runner these steps also appear live in the log when `ECO_TEST_VERBOSE` is unset.
With `ECO_TEST_VERBOSE=true`, Ginkgo prints the steps. Policy and node observations run asynchronously, so their steps
can interleave. Policy starts are reported only when the CGU watch observes them; a start does not indicate success.
Ginkgo may buffer output when the suite is run in parallel.

To run only the currently enabled Argo CD step, set `ECO_TEST_LABELS=argocd-auto-sync` before running the test runner.
Selecting only `managed-cluster-labels` skips both Argo CD steps, so the suite does not disable auto-sync for that run.
Selecting only `cluster-group-upgrade` stages **and runs** the configured CGUs without running the Argo CD or label steps.

Hub ManagedCluster and CGU reads used during preflight, staging, and target validation, and spoke ClusterVersion and
node-list reads, retry transient API and network errors every five seconds for up to two minutes, with a 30-second limit
per request. A canceled context or permanent error ends the retry; a missing CGU is handled immediately so it can be
created during staging.

Before enabling the first CGU, the suite captures each node's retained journal boot IDs through the existing
machine-config-daemon pod, for up to two minutes. If a baseline is unavailable, its observation remains unknown and
the CGUs can still run; a later successful capture establishes a new baseline without inventing earlier counts.
The suite watches CGU policy progress on the hub and collects node boot histories after observed
policy transitions. Hub credentials need `get`, `list`, and `watch` access to CGUs in their namespaces. The watch starts
from a fresh CGU list resource version, requests bookmarks and resumes from the last processed version after an
interruption. If that version has expired, it records a gap and re-lists. The spoke credentials need node and
machine-config-daemon pod read access and
`pods/exec` access.

Reboot collection waits for a node to be Ready and retries for up to 15 minutes by default, with a 30-second request
limit and five-second retry interval. Set `rdscoreupdate_reboot_capture_timeout_minutes` or its environment equivalent
to change the budget. Request slots are released between retries. A later policy transition can preempt an unfinished
capture; completed node captures are retained, and unavailable results are unknown.

The suite records a warning when more than one reboot is observed for a node around a policy; that warning does not
stop the upgrade. A policy can advance before collection finishes, so per-policy attribution is approximate. Missing
or rotated boot history, replaced nodes, and unobserved policy transitions are reported as unknown rather than zero.
Watch gaps also mark affected reboot observations unknown. Replayed policy transitions are marked unknown when their
snapshot timing cannot be established, even when watch history was recovered. Failed node captures mark affected
comparisons unknown until a fresh baseline is established.
For a watch gap, the suite also reports journal-observed reboots between the last successful node checkpoint before
the gap was detected and a checkpoint after CGU monitoring finishes. It queues extra captures at gap detection and
CGU completion, and preserves successful boot checkpoints in memory throughout the run. During repeated reconnects,
extra gap captures start at most once per minute per CGU; policy and completion captures are not subject to this limit.
Consecutive checkpoint counts are combined, allowing recovery even when an older boot ID has since rotated out of the
journal. Overlapping checkpoint windows are combined to avoid counting the same reboot twice. These windows may include
time before or after the watch gap; they do not identify which policy caused a reboot. A missing previous boot ID,
replaced node, or unavailable checkpoint leaves the count unknown. The count includes only boots retained in the
journal, so lost journal entries may make it incomplete even when the endpoints are available. Recovered counts do not
change unknown policy attribution. The separate gap results are included in the log, Ginkgo report,
and the JSON report's `reboot_gap_observations` field; checkpoints do not persist across runs.
When policy transitions overlap, the suite compares the retained boot history across the complete overlapping window.
If no reboot is observed, each covered policy is reported as zero with approximate confidence. If reboots are observed,
their combined count is reported for the window and per-policy counts remain unknown. A count above one is highlighted.
Skipped policies do not invalidate the baseline.
When an uninterrupted watch shows TALM advancing past a policy in an unchanged remediation plan, the suite reports it as
skipped without assuming why. A watch gap or a changed plan prevents this inference.
When TALM explicitly reports that all clusters were already compliant and no remediation or watch gap was observed,
the suite skips an unobserved policy in `status.managedPoliciesForUpgrade` even if it is absent from the prior-compliant
list. Policies absent from both lists remain unknown. After a watch gap, a policy in both lists is unknown because its
prior compliance conflicts with the upgrade status.
The final reboot observation and queued captures share the configured reboot capture grace. If it expires, the final
observation can be skipped and the collection failure is reported as a warning.

The results are logged, attached to the Ginkgo JUnit report, and saved in a unique
`rdscore-update-reboots-*.json` file under `ECO_REPORTS_DUMP_DIR`. The log and Ginkgo report group reboot observations
by CGU and policy, showing each node's count, status, confidence, capture times, and any explanation. A dash means the
count or timestamp is unavailable. The interval count is the number of reboots observed between the node's snapshots:
zero means none were observed, one is shown as one, and more than one is highlighted. The since-baseline count shows
reboots observed from the initial snapshot up to the latest snapshot; it is not a node lifetime count. If the initial
boot is no longer retained or the node was replaced, the since-baseline count is unavailable. The suite reports
incomplete observations after the configured CGUs finish. The workflow passes when every configured CGU has succeeded;
incomplete observations and report-write failures are warnings. A failed or unverified CGU still fails the workflow.
The custom reportxml output does not include the structured reboot observations.

Image cache monitoring is disabled by default. When enabled, the suite collects `crictl images -o json` from each spoke
node before the first CGU, after observed policy transitions, and at the end of the workflow. It compares image IDs,
repository digests and pin states, logs changes, and warns about changes to pinned images. The image inventory includes
all images known to CRI; it does not establish which images were pre-cached or why they changed.

Image observations use the same spoke credentials and machine-config-daemon access as reboot observations. The suite
retries transient collection failures and waits up to three minutes for pending image observations between CGUs. A
policy can advance before collection finishes, so attribution remains approximate. If a transition is missed or a
snapshot overlaps a later transition, affected observations are marked unknown rather than reporting zero changes.
An unavailable baseline, missing pin information, collection failure, or snapshot-write failure is also unknown. These
conditions produce warnings and the upgrade continues. `fail_on_incomplete` is deprecated and retained only for
configuration compatibility; it does not fail successful CGUs. Pinned-image changes do not fail the test.

If a policy watch has a gap, the suite also requests image checkpoints at gap detection, during repeated reconnects at
most once per minute, and after CGU monitoring finishes. These are best-effort samples; policy observations take priority
and can interrupt a diagnostic capture. The gap report compares the last successful inventory completed before the
gap with an inventory started after CGU monitoring finished. Its actual timestamps can span more than the watch outage
and may include later policies or CGUs. Overlapping windows are combined, and the report keeps policy attribution
unknown even if a net comparison succeeds. It separately shows observed differences between samples; changes that occur
and reverse between samples cannot be recovered. A missing pin state is shown as unknown, while known image ID and
digest differences remain available. Missing reboot or image observations do not change a successful CGU result.

Image results are included in the workflow JSON and a separate Ginkgo report entry. The report groups observations by
CGU and policy, showing counts before and after, pin/unpin counts, capture times, explanations, and snapshot paths.
It lists digests only for pinned images added to or removed from the node; complete comparison details remain in JSON.
A separate image gap entry reports endpoint differences, sampled differences, errors and snapshot paths. A dash indicates
that a count or timestamp is unavailable. When `save_snapshots` is true, every successful node inventory, including each
gap checkpoint, is saved in a unique `rdscore-update-images-*` directory under `ECO_REPORTS_DUMP_DIR`. A long outage can
therefore produce approximately one additional file per node per minute, plus boundary captures. Set `save_snapshots` to
`false` to keep only the comparison results.

The suite uses separate JUnit, reportxml and failure-dump names so its reports do not collide with the existing RDS Core
suite. The scaffold can be checked without a cluster using `ECO_DRY_RUN=true` and the runner's `--dry-run` flag.
The hub CGU list and watch can also be checked without changing cluster resources:

```bash
UNIT_TEST=true ECO_RDSCORE_UPDATE_TEST_HUB_KUBECONFIG=/path/to/hub-kubeconfig \
  ECO_RDSCORE_UPDATE_TEST_HUB_CGU=namespace/name \
  go test -tags=unit_test ./tests/system-tests/rdscore-update/internal/rdscoreupdatecommon \
  -run '^TestCGUWatchOnHubReadOnly$'
```

The spoke image inventory and a simulated watch gap can be checked without enabling a CGU:

```bash
UNIT_TEST=true ECO_RDSCORE_UPDATE_READ_ONLY_CHECKS=true \
  ECO_RDSCORE_UPDATE_KUBECONFIG_SPOKE=/path/to/spoke-kubeconfig \
  go test -tags=unit_test ./tests/system-tests/rdscore-update/internal/rdscoreupdatecommon \
  -run '^TestSpokeImage(Inventory|Gap)ReadOnly$'
```

On test failure, the suite dumps hub CGUs and policies separately for each of `ztp-common`, `ztp-core-policies`,
`ztp-install`, `ztp-site`, `ztp-group`, and `ztp-update`. The failure report also includes cluster-wide resources when
the hub credentials permit listing them. Files are saved under `ECO_REPORTS_DUMP_DIR/failed_rdscore-update_suite_test`
(`/tmp/reports` by default). Set `ECO_DUMP_FAILED_TESTS=false` to disable failure dumps. The shared failure reporter
does not retry its own resource-list requests.
