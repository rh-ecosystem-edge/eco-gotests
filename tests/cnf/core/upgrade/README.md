# Core Cluster Upgrade Tests

This test suite validates automated OCP Core cluster upgrades from 4.22 to 5.0 using ACM policies and TALM (Topology Aware Lifecycle Manager).

## Test Overview

### Test ID: CNF-24965

**Purpose:** Validate that Core cluster upgrades complete with zero manual intervention using the official upgrade procedure defined in [telco-reference](https://github.com/openshift-kni/telco-reference/tree/main/telco-core/configuration).

**What it validates:**
1. Upgrade completes without user/manual intervention
2. Upgrade procedure uses both start (4.22) and end (5.0) configuration policies
3. ClusterGroupUpgrade (CGU) orchestration works correctly
4. Policies are enforced in correct order via blocking CRs
5. Final cluster state is correct after upgrade

**Upgrade flow:**
1. Control plane upgrades to 4.22 (workers paused)
2. Control plane upgrades to 5.0 (workers remain paused)
3. Workers upgrade to 5.0
4. All steps automated via CGU - no manual `oc` commands needed

## Prerequisites

### Infrastructure

- **Hub cluster:** ACM + TALM operator installed
- **Spoke cluster:** Multi-Node OpenShift (MNO) bare metal
  - 3 control plane nodes
  - 2+ worker nodes
  - Multiple MachineConfigPools for worker partitioning
  - Currently at version < 4.22

### Policies

The upgrade policies must be deployed to the hub cluster. These are defined in the [telco-reference](https://github.com/openshift-kni/telco-reference) repository:

```
telco-core/configuration/
├── core-upgrade-4-22.yaml           # 4.22 upgrade policies
├── core-upgrade-precache-4-22.yaml  # 4.22 pre-cache (optional)
├── core-upgrade.yaml                # 5.0 upgrade policies
├── core-upgrade-precache.yaml       # 5.0 pre-cache (optional)
└── core-upgrade-finish.yaml         # Worker upgrade policies
```

Deploy these to your hub cluster via GitOps or direct apply.

### Configuration

The test requires the following configuration in your test config YAML:

```yaml
# Managed cluster configuration
managedClusterName: "spoke-cluster-name"  # Name of the managed cluster in ACM
spokeKubeconfig: "/path/to/spoke/kubeconfig"  # Path to spoke cluster kubeconfig (optional)
```

## Running the Test

### Option 1: Run directly with go test

```bash
cd tests/cnf/core/upgrade

# Set environment variables or use config file
export ECO_CNF_CORE_MANAGED_CLUSTER_NAME="my-spoke-cluster"

# Run the test
go test -v -ginkgo.v -ginkgo.focus="Core Cluster Upgrade 4.22 to 5.0" \
  -kubeconfig=/path/to/hub/kubeconfig \
  -ginkgo.timeout=10h
```

### Option 2: Run via test suite

```bash
# From repo root
make run-tests TESTS="tests/cnf/core/upgrade" \
  KUBECONFIG=/path/to/hub/kubeconfig
```

### Option 3: Run in CI

The test is designed to run on a regular cadence in CI/CD pipelines. Configure your pipeline to:

1. Deploy a fresh cluster at version < 4.22
2. Deploy upgrade policies to hub
3. Run the test suite
4. Collect reports and logs

## Test Execution Flow

```
1. Label managed cluster: upgrade-version-4-22=""
2. Create CGU: upgrade-4-22
   └── Policies: prep-4-22, ocp-4-22, olm-4-22, validate-4-22
3. Monitor CGU to completion (no manual steps)
4. Label managed cluster: upgrade-version-5-0=""
5. Create CGU: upgrade-5-0 (blocks on upgrade-4-22)
   └── Policies: prep-5-0, ocp-5-0, olm-5-0, validate-5-0
6. Monitor CGU to completion (no manual steps)
7. Label managed cluster: upgrade-finish=""
8. Create CGU: upgrade-finish (blocks on upgrade-5-0)
   └── Policies: workers-1, workers-2, workers-3
9. Monitor CGU to completion (no manual steps)
10. Validate final cluster at 5.0
```

## Expected Results

**Success criteria:**
- All three CGUs complete with status "Succeeded"
- No errors or manual intervention required
- Cluster version is 5.0.x
- All ClusterOperators are available and not progressing
- All policies are compliant
- Total upgrade time recorded and logged

**Test output:**
```
✅ Upgrade completed successfully with zero manual intervention
   Total upgrade duration: 2h30m15s
   - 4.22 control plane: 45m30s
   - 5.0 control plane: 50m20s
   - Worker nodes: 54m25s
```

## Troubleshooting

### CGU stuck or failing

Check CGU status and conditions:
```bash
oc get cgu -A
oc describe cgu core-upgrade-4-22 -n default
```

### Policy non-compliant

Check policy status on hub:
```bash
oc get policies -n ztp-core-policies
oc describe policy core-upgrade-prep-4-22 -n ztp-core-policies
```

### Cluster not upgrading

Check ClusterVersion on spoke:
```bash
oc get clusterversion
oc describe clusterversion
```

### Logs and debugging

Test artifacts are collected in:
- JUnit XML report: `<report-path>/junit_<timestamp>.xml`
- Detailed report: `<report-path>/cnf_test_report.xml`
- Hub cluster logs: Namespaces defined in `tsparams.ReporterNamespacesToDump`

## Integration with CI/CD

### Example Jenkins Pipeline

```groovy
pipeline {
    agent any
    
    stages {
        stage('Setup') {
            steps {
                // Deploy cluster, install ACM, deploy policies
            }
        }
        
        stage('Run Upgrade Test') {
            steps {
                sh '''
                    cd eco-gotests
                    export ECO_CNF_CORE_MANAGED_CLUSTER_NAME="${CLUSTER_NAME}"
                    make run-tests TESTS="tests/cnf/core/upgrade"
                '''
            }
        }
        
        stage('Collect Results') {
            steps {
                junit 'reports/junit_*.xml'
                archiveArtifacts 'reports/**'
            }
        }
    }
}
```

### Example DCI Integration

Run the test as part of DCI Core validation:

```bash
# In DCI job definition
- name: Run Core Upgrade Test
  shell: |
    cd /path/to/eco-gotests
    go test -v tests/cnf/core/upgrade \
      -kubeconfig={{ kubeconfig_hub }} \
      -ginkgo.timeout=10h \
      -ginkgo.junit-report=reports/upgrade-test.xml
```

## Related Documentation

- [Telco Core Upgrade Procedure](https://github.com/openshift-kni/telco-reference/blob/main/telco-core/configuration/examples/UPGRADE-4-22-TO-5-0.md)
- [TALM Operator Documentation](https://docs.redhat.com/en/documentation/openshift_container_platform/5.0/html/scalability_and_performance/using-topology-aware-lifecycle-manager)
- [ACM Policy Generator](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes/2.14/html/governance/policy-deployment#policy-generator)
- [Jira: CNF-24965](https://redhat.atlassian.net/browse/CNF-24965)

## Maintenance

This test should be updated when:
- New OCP versions are released (update version numbers)
- Upgrade policies change in telco-reference
- New validation criteria are added
- CGU API changes

## Contact

For questions or issues:
- File bugs in the eco-gotests repo
- Contact the RDS Core QE team
- Reference Jira: CNF-24965
