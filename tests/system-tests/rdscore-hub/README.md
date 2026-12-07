# RDS Core Hub system tests

System tests that exercise hub-side lifecycle operations for an RDS Core (Telco Core)
spoke cluster managed through the SiteConfig `ClusterInstance` and Argo CD. The suite runs
against the **hub** cluster API, using the default (spoke) API client only to verify spoke
health.

Currently covered:

- **Cluster redeploy** (CNF-24973 / Polarion `OCP-91190`): delete the `ClusterInstance` to
  detach the running spoke from the hub, confirm the spoke keeps running, then recreate the
  `ClusterInstance` to reinstall and re-attach it. The default run executes both test cases in
  order; each can also run on its own via its label (`rdscore-hub-cluster-detach` /
  `rdscore-hub-cluster-reinstall`). A standalone reinstall deletes a still-existing
  `ClusterInstance` first and can also start from an already-detached spoke; a detach-only run
  deliberately leaves the spoke detached with automated sync paused.

## Environment variables

| Variable | Description |
| --- | --- |
| `ECO_RDSCORE_HUB_KUBECONFIG` | Path to the hub cluster kubeconfig (ClusterInstance, ManagedCluster, Argo CD). |
| `ECO_RDSCORE_HUB_SPOKE_NAME` | Name (and namespace) of the spoke `ClusterInstance` on the hub. |
| `ECO_RDSCORE_HUB_CLUSTERS_APP_NAME` | Name of the clusters Argo CD application that manages the spoke. Defaults to `clusters`. |
| `ECO_RDSCORE_HUB_GITOPS_NS` | Namespace of the OpenShift GitOps (Argo CD) applications. Defaults to `openshift-gitops`. |
| `ECO_RDSCORE_HUB_BACKUP_RESOURCES` | Optional comma-separated list of extra out-of-band hub-side resources in the spoke namespace to back up before the redeploy and recreate after, as `kind/name` with kind `secret` or `configmap` (for example `secret/spoke00-pull-secret,configmap/my-cm`). The pull secret referenced by the `ClusterInstance` is always backed up automatically. |

The default cluster `KUBECONFIG` must point at the spoke (RDS Core) cluster, which the suite
uses for spoke health checks and refreshes automatically after a reinstall.
