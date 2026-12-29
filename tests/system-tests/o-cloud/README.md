# O-Cloud

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `ECO_OCLOUD_IBI_GENERATE_SEED_IMAGE` | `true` | Generate the seed image for Image Based Install |
| `ECO_OCLOUD_IBI_BASE_IMAGE_PATH` | _(empty)_ | Local path to the IBI base image |
| `ECO_OCLOUD_IBI_BASE_IMAGE_URL` | _(empty)_ | URL to the IBI base image |
| `ECO_OCLOUD_VIRTUAL_MEDIA_ID` | _(empty)_ | Virtual media ID for BMC boot |
| `ECO_OCLOUD_LOCAL_REGISTRY_AUTH` | _(empty)_ | Authentication credentials for the local registry |
| `ECO_OCLOUD_SEED_IMAGE` | _(empty)_ | Seed container image reference |
| `ECO_OCLOUD_SEED_VERSION` | _(empty)_ | Version of the seed image |
| `ECO_OCLOUD_REGISTRY_5000` | _(empty)_ | URL for registry on port 5000 |
| `ECO_OCLOUD_REGISTRY_5005` | _(empty)_ | URL for registry on port 5005 |
| `ECO_OCLOUD_SSH_KEY` | _(empty)_ | SSH public key for cluster node access |
| `ECO_OCLOUD_PULL_SECRET` | _(empty)_ | Pull secret for container image registries |
| `ECO_OCLOUD_BASE_IMAGE_NAME` | _(empty)_ | Name of the base image |
| `ECO_OCLOUD_INTERFACE_NAME` | _(empty)_ | Network interface name on the spoke nodes |
| `ECO_OCLOUD_INTERFACE_IPV6_1` | _(empty)_ | IPv6 address of the interface for the first cluster |
| `ECO_OCLOUD_INTERFACE_IPV6_2` | _(empty)_ | IPv6 address of the interface for the second cluster |
| `ECO_OCLOUD_DNS_IPV6` | _(empty)_ | IPv6 address of the DNS server |
| `ECO_OCLOUD_NEXT_HOP_IPV6` | _(empty)_ | IPv6 address of the next hop gateway |
| `ECO_OCLOUD_NEXT_HOP_INTERFACE` | _(empty)_ | Network interface for the next hop route |
| `ECO_OCLOUD_SPOKE1_BMC_USERNAME` | _(empty)_ | BMC username for spoke 1 |
| `ECO_OCLOUD_SPOKE1_BMC_PASSWORD` | _(empty)_ | BMC password for spoke 1 |
| `ECO_OCLOUD_SPOKE1_BMC_HOST` | _(empty)_ | BMC IP address for spoke 1 |
| `ECO_OCLOUD_SPOKE1_BMC_TIMEOUT` | `15s` | BMC operation timeout for spoke 1 |
| `ECO_OCLOUD_SPOKE2_BMC_USERNAME` | _(empty)_ | BMC username for spoke 2 |
| `ECO_OCLOUD_SPOKE2_BMC_PASSWORD` | _(empty)_ | BMC password for spoke 2 |
| `ECO_OCLOUD_SPOKE2_BMC_HOST` | _(empty)_ | BMC IP address for spoke 2 |
| `ECO_OCLOUD_SPOKE2_BMC_TIMEOUT` | `15s` | BMC operation timeout for spoke 2 |
| `ECO_OCLOUD_INVENTORY_POOL_NAMESPACE` | _(empty)_ | Namespace of the inventory pool |
| `ECO_OCLOUD_BMH_SPOKE1` | _(empty)_ | BareMetalHost resource name for spoke 1 |
| `ECO_OCLOUD_BMH_SPOKE2` | _(empty)_ | BareMetalHost resource name for spoke 2 |
| `ECO_OCLOUD_TEMPLATE_NAME` | _(empty)_ | `namespace~name` reference used as ProvisioningRequest `spec.templateName` for SNO provisioning. All SNO template versions use this reference. |
| `ECO_OCLOUD_TEMPLATE_VERSION_AI_SUCCESS` | _(empty)_ | ClusterTemplate version for successful AI-based SNO provisioning |
| `ECO_OCLOUD_TEMPLATE_VERSION_AI_FAILURE` | _(empty)_ | ClusterTemplate version for failing AI-based SNO provisioning |
| `ECO_OCLOUD_TEMPLATE_VERSION_SIMULTANEOUS_1` | _(empty)_ | First ClusterTemplate version for multi-cluster provisioning |
| `ECO_OCLOUD_TEMPLATE_VERSION_SIMULTANEOUS_2` | _(empty)_ | Second ClusterTemplate version for multi-cluster provisioning |
| `ECO_OCLOUD_TEMPLATE_VERSION_IBI_SUCCESS` | _(empty)_ | ClusterTemplate version for successful IBI-based SNO provisioning |
| `ECO_OCLOUD_TEMPLATE_VERSION_IBI_FAILURE` | _(empty)_ | ClusterTemplate version for failing IBI-based SNO provisioning |
| `ECO_OCLOUD_TEMPLATE_VERSION_DAY2` | _(empty)_ | ClusterTemplate version for Day 2 operations |
| `ECO_OCLOUD_TEMPLATE_VERSION_SEED` | _(empty)_ | ClusterTemplate version for IBI seed cluster provisioning |
| `ECO_OCLOUD_TEMPLATE_NAME_MNO_UPGRADE` | _(empty)_ | Required `namespace~name` reference for the target ClusterTemplate of an MNO upgrade |
| `ECO_OCLOUD_TEMPLATE_VERSION_MNO_UPGRADE` | _(empty)_ | ClusterTemplate version used to trigger an MNO upgrade |
| `ECO_OCLOUD_MNO_UPGRADE_TARGET_VERSION` | _(empty)_ | Expected spoke OpenShift version after the MNO upgrade |
| `ECO_OCLOUD_MNO_UPGRADE_TARGET_IMAGE` | _(empty)_ | Optional payload image pull spec written to PR upgradeParameters |
| `ECO_OCLOUD_MNO_UPGRADE_TIMEOUT` | `4h` | Timeout waiting for ProvisioningRequest UpgradeCompleted |
| `ECO_OCLOUD_NODE_CLUSTER_NAME_1` | _(empty)_ | Name of the first ORAN Node Cluster |
| `ECO_OCLOUD_NODE_CLUSTER_NAME_2` | _(empty)_ | Name of the second ORAN Node Cluster |
| `ECO_OCLOUD_OCLOUD_SITE_ID` | _(empty)_ | ID of the ORAN O-Cloud Site |
| `ECO_OCLOUD_CLUSTER_NAME_1` | _(empty)_ | Name of the first cluster |
| `ECO_OCLOUD_CLUSTER_NAME_2` | _(empty)_ | Name of the second cluster |
| `ECO_OCLOUD_SSH_CLUSTER_2` | _(empty)_ | SSH address for the second cluster |
| `ECO_OCLOUD_HOSTNAME_1` | _(empty)_ | Hostname of the first cluster node |
| `ECO_OCLOUD_HOSTNAME_2` | _(empty)_ | Hostname of the second cluster node |
| `ECO_OCLOUD_AUTHFILE_PATH` | `/kubeconfig/docker/config.json` | Path to the auth file for Skopeo commands |
| `ECO_OCLOUD_MOCK_SMO_BASE_URL` | _(empty)_ | Base URL of the mock SMO used for alarm subscription callbacks |
| `ECO_OCLOUD_O2IMS_BASE_URL` | _(empty)_ | Base URL for the O2IMS API |
| `ECO_OCLOUD_SCALE_PR_NAME` | _(empty)_ | Existing hub ProvisioningRequest to scale in and out |
| `ECO_OCLOUD_SCALE_SPOKE_KUBECONFIG` | _(empty)_ | Kubeconfig path for the target spoke; regular `KUBECONFIG` remains the hub |
| `ECO_OCLOUD_SCALE_DRAIN_NAMESPACE` | _(empty)_ | Optional namespace of disposable running pods on each selected worker |
| `ECO_OCLOUD_SCALE_TIMEOUT` | `90m` | Timeout for each scale-in/out controller operation and node-state wait |

## Scale-in / scale-out tests

The scale tests discover worker-only nodes from the configured PR and spoke. The one-worker case requires at least two worker-only nodes; the two-worker case requires at least three. Master/control-plane nodes are never selected, even if they also carry a worker label. Each case reserves a worker per group and skips when the remaining capacity is insufficient. Use a dedicated Metal3 spoke with matching PR and Node hostnames. The test checks the rendered ClusterInstance, NodeAllocationRequest, AllocatedNodes, host map, infrastructure status and backing BareMetalHosts before and after scaling.

When a drain namespace is set, CI must place running, evictable probe pods on each target and own their cleanup. The test opens node and pod watches at their snapshot resource versions before changing the request. It observes each selected worker concurrently and confirms that its original allocation still exists after cordon and probe deletion. Missing that interval fails the observation. Without probes, the report explicitly records that eviction ordering was unverified.

The test waits for available, offline, unclaimed hardware before normal scale-out. For Assisted installations,
it captures the selected hosts' Agent and InfraEnv identities before changing the request. After hardware release,
the controller has up to two minutes to remove the old Agents. A surviving Agent fails the test because it can
cause the installer to adopt a cleaned disk as an already installed host.

Before restoring the request, cleanup may delete only a captured Agent whose worker is absent and whose original
hardware is still available, offline and unclaimed. It checks request ownership, the hardware UID and boot MAC,
the InfraEnv UID and cluster reference, and the Agent's UID, labels, owner and boot interface. Normal deletion
uses UID and resource-version preconditions and waits for controller finalization. Identity drift or an unknown
Agent blocks restoration and requires inspection. A recovery does not clear an earlier failure. The hub account
therefore needs get/list access to Agents and InfraEnvs and delete access to Agents. No hardware spec, status or
finalizer is edited by this recovery.

Replacement workers must have fresh node and allocation UIDs in the same groups. Retained nodes and allocations must keep their identities. The update uses the original resource version. Recovery is registered before submitting scale-in. If the response is lost, cleanup rereads the request and accepts only the same UID, intended specification and next generation. An unchanged request at the original resource version remains unresolved: cleanup replays the intended update with that original version and rereads the result. At most one copy can commit, and a later unchanged resource version proves the original write can no longer commit. Explicit rejection of the original write needs no restoration; rejection of a replay does not settle the original write. Cleanup refuses to overwrite a concurrent edit or replacement. If ownership cannot be established or the API remains unavailable, cleanup fails and the live request needs inspection before restoring capacity manually.

Role detection uses the existing `ECO_KUBERNETES_ROLE_PREFIX`, `ECO_WORKER_LABEL`, and `ECO_CONTROL_PLANE_LABEL` settings documented in the [general configuration](../../README.md). Standard master/control-plane labels remain protected when custom labels are configured.

Each scale update must reach an observed generation and a Fulfilled status updated after the operation began, using the same timestamp allowance as the MNO upgrade tests. Restoration cleanup has a separate deadline of six times `ECO_OCLOUD_SCALE_TIMEOUT` plus one minute, covering resolution of the submitted update, completion of scale-in, Agent cleanup, the controller, node readiness and hardware checks when cleanup starts after a suite timeout or interruption.

```bash
export KUBECONFIG=/path/to/hub-kubeconfig
export ECO_OCLOUD_SCALE_SPOKE_KUBECONFIG=/path/to/spoke-kubeconfig
export ECO_OCLOUD_SCALE_PR_NAME='<existing-pr-name>'
export ECO_TEST_FEATURES=o-cloud
export ECO_TEST_LABELS=scale-in-out
make run-tests
```
