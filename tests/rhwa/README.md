# RHWA tests

The RHWA test suites validate the Red Hat Workload Availability operators. See the
[NHC operator guide](nhc-operator/README.md) for cluster prerequisites, setup, and
instructions for running the sudden-node-loss scenario.

## Inputs

The following environment variables configure the NHC sudden-node-loss test:

| Variable | Description |
| --- | --- |
| `ECO_RHWA_NHC_TARGET_WORKER` | FQDN of the worker node to power off. |
| `ECO_RHWA_NHC_FAILOVER_WORKERS` | Comma-separated FQDNs of workers eligible for pod rescheduling. |
| `ECO_RHWA_NHC_STORAGE_CLASS` | StorageClass used to provision the test PVC. |
| `ECO_RHWA_NHC_APP_IMAGE` | Container image used by the stateful test application. |
| `ECO_RHWA_NHC_TARGET_WORKER_BMC` | JSON object containing the target worker's BMC/Redfish `address`, `username`, and `password`. |

See the [NHC operator guide](nhc-operator/README.md#inputs) for examples and
additional details. For global test inputs, see the project [How to run](../../README.md#how-to-run) guide.
