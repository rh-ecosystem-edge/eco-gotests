# RDS Core Update System Tests

This is the scaffold for a ZTP-based RDS Core update suite. It currently registers no test specifications and does not
modify a cluster. A successful run with zero specifications does not validate an upgrade.

`KUBECONFIG` must point to the hub when the workflow is implemented and run. Suite initialization uses the shared
`inittools.APIClient`; no separate spoke client is configured yet.

## Configuration

The suite loads its embedded `internal/rdscoreupdateconfig/default.yaml`, overlays the YAML file named by
`ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH` if set, and then applies environment variables. Unknown YAML fields are rejected.
The default configuration targets the `clusters` application in `openshift-gitops` and contains no cluster or upgrade
targets.

| Environment variable | Purpose |
| --- | --- |
| `ECO_RDSCORE_UPDATE_CONFIG_FILE_PATH` | Path to an optional YAML configuration file. |
| `ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAME` | Argo CD clusters application name. |
| `ECO_RDSCORE_UPDATE_CLUSTERS_APP_NAMESPACE` | Namespace of the clusters application on the hub. |
| `ECO_RDSCORE_UPDATE_MANAGED_CLUSTERS` | Comma-separated managed cluster names to relabel. |
| `ECO_RDSCORE_UPDATE_LABELS_TO_ADD` | Comma-separated `key:value` labels to add or update. |
| `ECO_RDSCORE_UPDATE_LABELS_TO_REMOVE` | Comma-separated label keys to remove. |

Configure upgrades in YAML. Each entry can use explicit `clusters`, `cluster_label_selectors`, or both. `enable` and
`delete_objects` are optional booleans; `timeout_minutes` is expressed in minutes. For example:

```yaml
managed_clusters: [test-cluster]
labels_to_add:
  upgrade-version-4-20: ""
labels_to_remove: [old-upgrade-label]
upgrades:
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

Use the normal test runner after workflow specifications have been added:

```bash
export KUBECONFIG=/path/to/hub-kubeconfig
export ECO_TEST_FEATURES=rdscore-update
make run-tests
```

The suite uses separate JUnit, reportxml and failure-dump names so its reports do not collide with the existing RDS Core
suite. The scaffold can be checked without a cluster using `ECO_DRY_RUN=true` and the runner's `--dry-run` flag.
