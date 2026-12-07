# RDS Core Hub system tests

System tests that exercise hub-side lifecycle operations for an RDS Core (Telco Core)
spoke cluster managed through the SiteConfig `ClusterInstance` and Argo CD. The suite runs
against the **hub** cluster API, using the default (spoke) API client only to verify spoke
health.

Currently covered:

- **Cluster redeploy** (CNF-24973 / Polarion `OCP-91190`): delete the `ClusterInstance` to
  detach the running spoke from the hub, confirm the spoke keeps running, then recreate the
  `ClusterInstance` to reinstall and re-attach it.

## Environment variables

| Variable | Description |
| --- | --- |
| `ECO_RDSCORE_HUB_KUBECONFIG` | Path to the hub cluster kubeconfig (ClusterInstance, ManagedCluster, Argo CD). |
| `ECO_RDSCORE_HUB_SPOKE_NAME` | Name (and namespace) of the spoke `ClusterInstance` on the hub. |
| `ECO_RDSCORE_HUB_CLUSTERS_APP_NAME` | Name of the clusters Argo CD application that manages the spoke. Defaults to `clusters`. |
| `ECO_RDSCORE_HUB_GITOPS_NS` | Namespace of the OpenShift GitOps (Argo CD) applications. Defaults to `openshift-gitops`. |

The default cluster `KUBECONFIG` must point at the spoke (RDS Core) cluster, which the suite
uses for spoke health checks and refreshes automatically after a reinstall.
