package tsparams

// Constants used to inject a backup failure during the upgrade-abort test.
const (
	AbortBackupName      = "ibu-69055-backup"
	NonexistentNamespace = "ibu-69055-nonexistent-namespace"
	OADPFaultKey         = "abort-test.yaml"

	// AbortTestBackup defines a dedicated backup and restore pair for fault injection.
	// Using a dedicated backup avoids parsing and rewriting existing backup
	// definitions and checking whether their resource filters include namespaces.
	// Legacy Velero needs to collect Namespace objects to trigger the failure,
	// while new LCA also requires a namespace-scoped resource type.
	AbortTestBackup = `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: ` + AbortBackupName + `
  namespace: openshift-adp
spec:
  includedNamespaces:
  - ` + NonexistentNamespace + `
  includedNamespaceScopedResources:
  - configmaps
  includedClusterScopedResources:
  - namespaces
---
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: ` + AbortBackupName + `
  namespace: openshift-adp
spec:
  backupName: ` + AbortBackupName
)
