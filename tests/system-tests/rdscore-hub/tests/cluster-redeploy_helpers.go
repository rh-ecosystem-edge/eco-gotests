package tests

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	ginkgotypes "github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	hiveV1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/hive/api/v1"
	ocmclusterv1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/ocm/clusterv1"
	siteconfigv1alpha1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/siteconfig/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/siteconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-hub/internal/rdscorehubparams"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	goclient "sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-hub/internal/rdscorehubinittools"
)

const siteConfigOperatorConfigMapName = "siteconfig-operator-configuration"

// recordSpokeBaseline validates the spoke-side preconditions and records the baseline the redeploy
// must preserve: the OpenShift version and the Ready node count. It skips the suite for a
// single-node spoke. It only talks to the spoke API, so it also works for a detached spoke, letting
// the reinstall test case start from the state the detach test case leaves behind.
func recordSpokeBaseline(version *string, nodeCount *int) {
	By("checking the spoke is a multi-node cluster and recording its baseline")

	// Count the nodes without a readiness requirement first, so a single-node spoke is
	// skipped even when its only node is not Ready yet.
	nodeList, err := nodes.List(APIClient, metav1.ListOptions{})
	Expect(err).ToNot(HaveOccurred(), "Failed to list spoke nodes")

	if len(nodeList) < 2 {
		Skip("CNF-24973 applies only to a multi-node spoke")
	}

	count, err := readySpokeNodeCount()
	Expect(err).ToNot(HaveOccurred(), "Spoke nodes are not all Ready")

	ocpVersion, err := spokeOCPVersion(APIClient)
	Expect(err).ToNot(HaveOccurred(), "Spoke API is unavailable")
	waitSpokeNodesReady()

	*version = ocpVersion
	*nodeCount = count

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Baseline recorded for spoke %q: OCP version %s, %d nodes Ready",
		RDSCoreHubConfig.SpokeName, ocpVersion, count)
}

// verifyAttachedSpokeBaseline checks the hub-side preconditions of the detach test case and records
// the ClusterDeployment identity baseline: a provisioned ClusterInstance, bare-metal hosts, and an
// Available ManagedCluster. These hub objects only exist while the spoke is attached, so they are
// skipped when the suite starts from an already-detached spoke.
func verifyAttachedSpokeBaseline(clusterID, infraID *string) {
	By("checking the ClusterInstance is provisioned on the hub")

	clusterInstance, err := siteconfig.PullClusterInstance(
		HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
	Expect(err).ToNot(HaveOccurred(), "Failed to find spoke ClusterInstance")
	_, err = clusterInstance.WaitForCondition(metav1.Condition{
		Type: string(siteconfigv1alpha1.ClusterProvisioned), Reason: string(siteconfigv1alpha1.Completed),
	}, 5*time.Minute)
	Expect(err).ToNot(HaveOccurred(), "Spoke ClusterInstance is not provisioned")

	By("checking the spoke uses bare-metal hosts")

	hosts, err := bmh.List(HubAPIClient, RDSCoreHubConfig.SpokeName)
	Expect(err).ToNot(HaveOccurred(), "Failed to list spoke BareMetalHosts")
	Expect(hosts).ToNot(BeEmpty(), "CNF-24973 requires bare-metal hosts")

	clusterDeployment, err := pullSpokeClusterDeployment()
	Expect(err).ToNot(HaveOccurred(), "Failed to find spoke ClusterDeployment")

	// Hive populates ClusterMetadata only once provisioning starts; guard the optional pointer
	// so a missing value is reported instead of panicking.
	clusterMetadata := clusterDeployment.Spec.ClusterMetadata
	Expect(clusterMetadata).ToNot(BeNil(), "Spoke ClusterDeployment has no ClusterMetadata")

	*clusterID = clusterMetadata.ClusterID
	*infraID = clusterMetadata.InfraID

	Expect(*clusterID).ToNot(BeEmpty(), "ClusterDeployment has no cluster ID")
	Expect(*infraID).ToNot(BeEmpty(), "ClusterDeployment has no infra ID")

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Baseline ClusterDeployment identity: ClusterID=%s InfraID=%s", *clusterID, *infraID)

	managedCluster, err := ocm.PullManagedCluster(HubAPIClient, RDSCoreHubConfig.SpokeName)
	Expect(err).ToNot(HaveOccurred(), "Failed to find the spoke ManagedCluster")
	_, err = managedCluster.WaitForCondition(metav1.Condition{
		Type: "ManagedClusterConditionAvailable", Status: metav1.ConditionTrue,
	}, 5*time.Minute)
	Expect(err).ToNot(HaveOccurred(), "Spoke ManagedCluster is not Available before the redeploy")
}

// spokeClusterInstancePresent reports whether the spoke ClusterInstance currently exists on the
// hub, distinguishing an attached spoke from one left detached by a previous detach run. The
// lookup goes through the typed API client so a missing object surfaces as a NotFound status
// error (siteconfig.PullClusterInstance wraps it in a plain error, which cannot be classified).
// Only NotFound selects the detached path; any other lookup error is returned so a transient
// failure is not mistaken for an absent ClusterInstance.
func spokeClusterInstancePresent() (bool, error) {
	_, err := pullSpokeClusterInstance()
	if err == nil {
		return true, nil
	}

	if apierrors.IsNotFound(err) {
		return false, nil
	}

	return false, fmt.Errorf("look up ClusterInstance %s: %w", RDSCoreHubConfig.SpokeName, err)
}

// pullSpokeClusterInstance returns the spoke ClusterInstance from the hub via a typed GET, so a
// missing object surfaces as a NotFound status error and transient API errors are returned to
// the caller (the pinned siteconfig helpers wrap both in plain errors).
func pullSpokeClusterInstance() (*siteconfigv1alpha1.ClusterInstance, error) {
	if err := HubAPIClient.AttachScheme(siteconfigv1alpha1.AddToScheme); err != nil {
		return nil, fmt.Errorf("attach siteconfig scheme: %w", err)
	}

	clusterInstance := &siteconfigv1alpha1.ClusterInstance{}

	if err := HubAPIClient.Get(context.Background(),
		types.NamespacedName{Name: RDSCoreHubConfig.SpokeName, Namespace: RDSCoreHubConfig.SpokeName},
		clusterInstance); err != nil {
		return nil, err
	}

	return clusterInstance, nil
}

// pauseClustersAutoSync disables automated sync on the live clusters application so Argo CD does
// not immediately recreate a deleted ClusterInstance. It changes only the Automated field, so
// unrelated live sync-policy settings (for example Retry) survive both the pause and the later
// restore. It returns the original Automated setting (for the later restore) and whether the
// pause was applied; automated sync that is already disabled reports applied=false with no
// error. The update and its observation are tracked separately: if the write succeeds but the
// read-back fails, the original setting is still returned with applied=true, so the caller
// keeps its restoration obligation for cleanup.
func pauseClustersAutoSync() (*argocdtypes.SyncPolicyAutomated, bool, error) {
	app, err := argocd.PullApplication(
		HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
	if err != nil {
		return nil, false, fmt.Errorf("get clusters application to pause auto-sync: %w", err)
	}

	policy := app.Definition.Spec.SyncPolicy
	if policy == nil || policy.Automated == nil {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"Clusters application automated sync is already disabled; nothing to pause")

		return nil, false, nil
	}

	original := policy.Automated.DeepCopy()

	policy.Automated = nil

	if _, err = app.Update(false); err != nil {
		return nil, false, fmt.Errorf("pause clusters app auto-sync: %w", err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Paused clusters application automated sync (was: prune=%t selfHeal=%t)",
		original.Prune, original.SelfHeal)

	if err = verifyClustersAutoSync(nil); err != nil {
		// The write was applied; keep reporting it so cleanup still restores automated sync.
		return original, true, fmt.Errorf("verify the clusters app auto-sync pause: %w", err)
	}

	return original, true, nil
}

// restoreClustersAutoSync restores the Automated sync setting previously removed by
// pauseClustersAutoSync, changing only that field on the live policy so unrelated changes made
// while automation was paused survive the restore.
func restoreClustersAutoSync(original *argocdtypes.SyncPolicyAutomated) error {
	app, err := argocd.PullApplication(
		HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
	if err != nil {
		return fmt.Errorf("get clusters application to restore auto-sync: %w", err)
	}

	if app.Definition.Spec.SyncPolicy == nil {
		app.Definition.Spec.SyncPolicy = &argocdtypes.SyncPolicy{Automated: original.DeepCopy()}
	} else {
		app.Definition.Spec.SyncPolicy.Automated = original.DeepCopy()
	}

	if _, err = app.Update(false); err != nil {
		return fmt.Errorf("restore clusters app auto-sync: %w", err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Restored clusters application automated sync (prune=%t selfHeal=%t)",
		original.Prune, original.SelfHeal)

	return verifyClustersAutoSync(original)
}

// verifyClustersAutoSync reads back the live clusters application and confirms its automated
// sync setting matches the expected one (nil means disabled). A read-back is used instead of
// the application builder's WaitForSourceUpdate because that helper compares spec.source,
// which is unrelated to the sync policy and never converges for multi-source applications.
func verifyClustersAutoSync(expected *argocdtypes.SyncPolicyAutomated) error {
	app, err := argocd.PullApplication(
		HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
	if err != nil {
		return fmt.Errorf("get clusters application to verify auto-sync: %w", err)
	}

	var live *argocdtypes.SyncPolicyAutomated

	if app.Definition.Spec.SyncPolicy != nil {
		live = app.Definition.Spec.SyncPolicy.Automated
	}

	if !reflect.DeepEqual(live, expected) {
		return fmt.Errorf("clusters application automated sync is %+v, expected %+v", live, expected)
	}

	return nil
}

// reinstallSpecFocused reports whether the reinstall test case is part of the effective spec
// selection, approximating Ginkgo's focus and skip strings against the spec text. Label filters
// matching is evaluated separately by the caller. File-based focus (-g.focus=file.go:line)
// cannot be evaluated here and is assumed to select the spec.
func reinstallSpecFocused(config ginkgotypes.SuiteConfig) bool {
	const specText = "reinstalls and redeploys the MNO spoke"

	for _, skip := range config.SkipStrings {
		if strings.Contains(specText, skip) {
			return false
		}
	}

	if len(config.FocusStrings) == 0 {
		return true
	}

	for _, focus := range config.FocusStrings {
		if strings.Contains(specText, focus) {
			return true
		}
	}

	return false
}

// spokeOCPVersion returns the spoke cluster's desired OpenShift version via the ClusterVersion CR.
// The read is a typed GET rather than clusterversion.Pull because the pinned helper reports a
// transient API failure as "exists" and returns an empty object without an error, which would
// panic on the status read below.
func spokeOCPVersion(apiClient *clients.Settings) (string, error) {
	if err := apiClient.AttachScheme(configv1.Install); err != nil {
		return "", fmt.Errorf("attach config scheme: %w", err)
	}

	clusterVersion := &configv1.ClusterVersion{}

	if err := apiClient.Get(context.Background(),
		goclient.ObjectKey{Name: "version"}, clusterVersion); err != nil {
		return "", fmt.Errorf("get spoke ClusterVersion: %w", err)
	}

	return clusterVersion.Status.Desired.Version, nil
}

// pullSpokeClusterDeployment returns the spoke ClusterDeployment from the hub via a typed GET.
// This is used instead of hive.PullClusterDeployment because the pinned helper reports a
// transient API failure as "exists" and returns an empty object without an error, which would
// panic when the caller reads Spec.ClusterMetadata.
func pullSpokeClusterDeployment() (*hiveV1.ClusterDeployment, error) {
	if err := HubAPIClient.AttachScheme(hiveV1.AddToScheme); err != nil {
		return nil, fmt.Errorf("attach hive scheme: %w", err)
	}

	clusterDeployment := &hiveV1.ClusterDeployment{}

	if err := HubAPIClient.Get(context.Background(),
		types.NamespacedName{Name: RDSCoreHubConfig.SpokeName, Namespace: RDSCoreHubConfig.SpokeName},
		clusterDeployment); err != nil {
		return nil, fmt.Errorf("get spoke ClusterDeployment: %w", err)
	}

	return clusterDeployment, nil
}

// readySpokeNodeCount returns the number of spoke nodes, failing if any node is not Ready.
func readySpokeNodeCount() (int, error) {
	nodeList, err := nodes.List(APIClient, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}

	if len(nodeList) == 0 {
		return 0, fmt.Errorf("spoke has no nodes")
	}

	for _, node := range nodeList {
		ready := false

		for _, condition := range node.Object.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready = true

				break
			}
		}

		if !ready {
			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Spoke node %s is not Ready; waiting for it to become Ready", node.Object.Name)

			return 0, fmt.Errorf("spoke node %s is not Ready", node.Object.Name)
		}
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Checked spoke nodes: %d nodes, all Ready", len(nodeList))

	return len(nodeList), nil
}

// findSiteConfigOperatorConfigMapNamespace locates the namespace that holds the SiteConfig operator
// configuration ConfigMap, where the reinstall feature (allowReinstalls) is toggled.
func findSiteConfigOperatorConfigMapNamespace() (string, error) {
	var configMaps corev1.ConfigMapList
	if err := HubAPIClient.List(context.Background(), &configMaps); err != nil {
		return "", fmt.Errorf("list ConfigMaps to locate %s: %w", siteConfigOperatorConfigMapName, err)
	}

	var namespaces []string

	for _, cfgMap := range configMaps.Items {
		if cfgMap.Name == siteConfigOperatorConfigMapName {
			namespaces = append(namespaces, cfgMap.Namespace)
		}
	}

	switch len(namespaces) {
	case 0:
		return "", fmt.Errorf("ConfigMap %s was not found in any namespace", siteConfigOperatorConfigMapName)
	case 1:
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"SiteConfig operator configuration ConfigMap %s found in namespace %s",
			siteConfigOperatorConfigMapName, namespaces[0])

		return namespaces[0], nil
	default:
		return "", fmt.Errorf("found %s in multiple namespaces: %v", siteConfigOperatorConfigMapName, namespaces)
	}
}

// enableSiteConfigReinstalls turns on the SiteConfig reinstall feature. It returns the original
// value, whether it was originally set, and whether this call changed it, so the test can restore it.
func enableSiteConfigReinstalls(namespace string) (string, bool, bool, error) {
	config, err := configmap.Pull(HubAPIClient, siteConfigOperatorConfigMapName, namespace)
	if err != nil {
		return "", false, false, fmt.Errorf("get SiteConfig operator configuration in namespace %s: %w", namespace, err)
	}

	if config.Definition.Data == nil {
		config.Definition.Data = make(map[string]string)
	}

	originalValue, originallySet := config.Definition.Data["allowReinstalls"]
	if originalValue == "true" {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"SiteConfig allowReinstalls already enabled in namespace %s", namespace)

		return originalValue, originallySet, false, nil
	}

	config.Definition.Data["allowReinstalls"] = "true"
	if _, err = config.Update(); err != nil {
		return originalValue, originallySet, true, fmt.Errorf("enable SiteConfig reinstallation: %w", err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"SiteConfig allowReinstalls enabled in namespace %s (originally set=%t, value=%q)",
		namespace, originallySet, originalValue)

	return originalValue, originallySet, true, nil
}

// restoreSiteConfigReinstalls restores the allowReinstalls setting to its original value.
func restoreSiteConfigReinstalls(namespace, originalValue string, originallySet bool) error {
	config, err := configmap.Pull(HubAPIClient, siteConfigOperatorConfigMapName, namespace)
	if err != nil {
		return fmt.Errorf("get SiteConfig operator configuration in namespace %s for restore: %w", namespace, err)
	}

	if config.Definition.Data == nil {
		config.Definition.Data = make(map[string]string)
	}

	if originallySet {
		config.Definition.Data["allowReinstalls"] = originalValue
	} else {
		delete(config.Definition.Data, "allowReinstalls")
	}

	if _, err = config.Update(); err != nil {
		return fmt.Errorf("restore SiteConfig allowReinstalls setting: %w", err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"SiteConfig allowReinstalls restored in namespace %s (value=%q, originally set=%t)",
		namespace, originalValue, originallySet)

	return nil
}

// deleteSpokeClusterInstance deletes the spoke ClusterInstance from the hub and waits until it is
// gone. Automated Argo CD sync must be paused first, otherwise Argo CD recreates it immediately.
func deleteSpokeClusterInstance(timeout time.Duration) error {
	if err := HubAPIClient.AttachScheme(siteconfigv1alpha1.AddToScheme); err != nil {
		return err
	}

	clusterInstance, err := siteconfig.PullClusterInstance(
		HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
	if err != nil {
		return fmt.Errorf("get ClusterInstance %s to delete: %w", RDSCoreHubConfig.SpokeName, err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Deleting ClusterInstance %s/%s to detach the spoke",
		RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)

	if err = HubAPIClient.Delete(context.Background(), clusterInstance.Object); err != nil &&
		!apierrors.IsNotFound(err) {
		return fmt.Errorf("delete ClusterInstance %s: %w", RDSCoreHubConfig.SpokeName, err)
	}

	if err = waitForClusterInstance(RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName, false, timeout); err != nil {
		logClusterRedeployDiagnostics("ClusterInstance was not deleted")

		return fmt.Errorf("wait for ClusterInstance %s to be deleted: %w", RDSCoreHubConfig.SpokeName, err)
	}

	return nil
}

// resourceRef identifies a hub-side resource in the spoke namespace by kind and name.
type resourceRef struct {
	kind string // "secret" or "configmap"
	name string
}

// backedUpResource holds a deep copy of a hub-side resource in the spoke namespace that is
// created out-of-band (not from the GitOps repo), so the test can recreate it after the
// ClusterInstance is deleted. Removing the spoke's hub-side namespace takes such resources with
// it, Argo CD cannot recreate them from Git, and without them the recreated ClusterInstance
// fails SiteConfig validation (for example "failed to validate Pull Secret").
type backedUpResource struct {
	resourceRef
	object goclient.Object
}

// parseBackupResources parses a comma-separated "kind/name" list (kinds: secret, configmap) into
// resource references. Empty entries are ignored.
func parseBackupResources(spec string) ([]resourceRef, error) {
	var refs []resourceRef

	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		kind, name, found := strings.Cut(entry, "/")
		if !found {
			return nil, fmt.Errorf("invalid backup resource %q: expected kind/name", entry)
		}

		kind, name = strings.TrimSpace(kind), strings.TrimSpace(name)
		if kind == "" || name == "" {
			return nil, fmt.Errorf("invalid backup resource %q: empty kind or name", entry)
		}

		kind = strings.ToLower(kind)
		if kind != "secret" && kind != "configmap" {
			return nil, fmt.Errorf(
				"invalid backup resource %q: unsupported kind %q (want secret or configmap)", entry, kind)
		}

		refs = append(refs, resourceRef{kind: kind, name: name})
	}

	return refs, nil
}

// newSpokeNamespaceObject returns an empty object of the given kind to fetch from or create in
// the spoke namespace.
func newSpokeNamespaceObject(kind string) goclient.Object {
	if kind == "configmap" {
		return &corev1.ConfigMap{}
	}

	return &corev1.Secret{}
}

// backupSpokePrerequisites deep-copies the out-of-band resources the recreated ClusterInstance
// needs but Argo CD cannot recreate from the GitOps repo: the pull secret referenced by the
// ClusterInstance (discovered automatically - this is the resource SiteConfig validation checks
// before provisioning) plus any extra resources the user listed in
// ECO_RDSCORE_HUB_BACKUP_RESOURCES.
func backupSpokePrerequisites(extraResourcesSpec string) ([]backedUpResource, error) {
	var refs []resourceRef

	clusterInstance, err := siteconfig.PullClusterInstance(
		HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
	if err != nil {
		return nil, fmt.Errorf("get ClusterInstance %s to discover its pull secret: %w",
			RDSCoreHubConfig.SpokeName, err)
	}

	if pullSecretName := clusterInstance.Object.Spec.PullSecretRef.Name; pullSecretName != "" {
		refs = append(refs, resourceRef{kind: "secret", name: pullSecretName})
	}

	extraRefs, err := parseBackupResources(extraResourcesSpec)
	if err != nil {
		return nil, err
	}

	refs = append(refs, extraRefs...)

	spokeNamespace := RDSCoreHubConfig.SpokeName

	var backups []backedUpResource

	for _, ref := range refs {
		duplicate := false

		for _, backup := range backups {
			if backup.resourceRef == ref {
				duplicate = true

				break
			}
		}

		if duplicate {
			continue
		}

		object := newSpokeNamespaceObject(ref.kind)
		if err = HubAPIClient.Get(context.Background(),
			types.NamespacedName{Name: ref.name, Namespace: spokeNamespace}, object); err != nil {
			return nil, fmt.Errorf("back up %s %s/%s: %w", ref.kind, spokeNamespace, ref.name, err)
		}

		backups = append(backups, backedUpResource{resourceRef: ref, object: object})

		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"Backed up out-of-band spoke prerequisite %s %s/%s for recreation after the redeploy",
			ref.kind, spokeNamespace, ref.name)
	}

	if len(backups) == 0 {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"No out-of-band spoke prerequisites to back up (ClusterInstance has no pull secret "+
				"reference and %q is unset)", "ECO_RDSCORE_HUB_BACKUP_RESOURCES")
	}

	return backups, nil
}

// resetResourceMetadata strips the fields the API server owns from a copied object so it can be
// re-created as a new object. Owner references are cleared as well: they point at owners by UID,
// and after the spoke namespace is recreated those owners have new UIDs, so a restored object
// keeping the old references would be garbage-collected.
func resetResourceMetadata(object goclient.Object) {
	object.SetResourceVersion("")
	object.SetUID("")
	object.SetGeneration(0)
	object.SetCreationTimestamp(metav1.Time{})
	object.SetManagedFields(nil)
	object.SetOwnerReferences(nil)
}

// ensureBackedUpResources recreates the backed-up out-of-band resources in the spoke namespace if
// they are missing. It is idempotent: resources that still exist are left untouched.
func ensureBackedUpResources(backups []backedUpResource) error {
	spokeNamespace := RDSCoreHubConfig.SpokeName

	for _, backup := range backups {
		live := newSpokeNamespaceObject(backup.kind)

		err := HubAPIClient.Get(context.Background(),
			types.NamespacedName{Name: backup.name, Namespace: spokeNamespace}, live)
		if err == nil {
			continue
		}

		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check %s %s/%s: %w", backup.kind, spokeNamespace, backup.name, err)
		}

		recreated, ok := backup.object.DeepCopyObject().(goclient.Object)
		if !ok {
			return fmt.Errorf("deep copy %s %s/%s for recreation", backup.kind, spokeNamespace, backup.name)
		}

		resetResourceMetadata(recreated)

		if err = HubAPIClient.Create(context.Background(), recreated); err != nil &&
			!apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("recreate %s %s/%s: %w", backup.kind, spokeNamespace, backup.name, err)
		}

		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"Recreated out-of-band spoke prerequisite %s %s/%s (Argo CD cannot recreate it from Git)",
			backup.kind, spokeNamespace, backup.name)
	}

	return nil
}

// retriggerClustersAppSync re-triggers Argo CD syncs of the clusters application until the
// ClusterInstance reappears, recreating the out-of-band prerequisites along the way. A single
// sync can fail transiently (for example the spoke namespace is still terminating from the
// delete), and with automated sync paused Argo CD does not retry on its own, so the sync is
// re-requested on each poll until the ClusterInstance exists. The app stays OutOfSync for the
// whole ~1h reinstall, so its Synced status is intentionally not used as a gate.
func retriggerClustersAppSync(timeout time.Duration, backups []backedUpResource) error {
	syncAttempts := 0

	syncErr := wait.PollUntilContextTimeout(
		context.Background(), clustersAppSyncRetryInterval, timeout, true,
		func(_ context.Context) (bool, error) {
			// Recreate the out-of-band prerequisites (pull secret, ...) as soon as the spoke
			// namespace accepts them: Argo CD cannot recreate them from Git, and without them the
			// recreated ClusterInstance fails SiteConfig validation. Failures are tolerated here
			// (the namespace may still be terminating from the delete) and retried on the next poll.
			if ensureErr := ensureBackedUpResources(backups); ensureErr != nil {
				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Out-of-band spoke prerequisites not recreatable yet: %v", ensureErr)
			}

			if _, pullErr := siteconfig.PullClusterInstance(
				HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName); pullErr == nil {
				return true, nil
			}

			syncAttempts++

			app, pullErr := argocd.PullApplication(
				HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
			if pullErr != nil {
				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"ClusterInstance %q not present in namespace %q yet, but the clusters application "+
						"cannot be pulled to re-trigger a sync (attempt %d): %v",
					RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName, syncAttempts, pullErr)

				return false, nil
			}

			app.Definition.Operation = &argocdtypes.Operation{Sync: &argocdtypes.SyncOperation{Prune: false}}
			_, _ = app.Update(false)

			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"ClusterInstance %q not present in namespace %q yet; re-triggered Argo CD sync of "+
					"%q (attempt %d, polling every minute)",
				RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName,
				RDSCoreHubConfig.ClustersAppName, syncAttempts)

			return false, nil
		})
	if syncErr != nil {
		logClusterRedeployDiagnostics("ClusterInstance was not recreated by Argo CD")

		return fmt.Errorf("wait for ClusterInstance %s to be recreated: %w", RDSCoreHubConfig.SpokeName, syncErr)
	}

	return nil
}

// syncClustersApplication triggers an Argo CD sync of the clusters application and waits for the
// spoke to be fully (re)deployed: the ClusterInstance is recreated, reports ClusterProvisioned/
// Completed, and the ManagedCluster becomes Available.
func syncClustersApplication(timeout time.Duration, backups []backedUpResource) error {
	if err := HubAPIClient.AttachScheme(siteconfigv1alpha1.AddToScheme); err != nil {
		return err
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Triggering Argo CD syncs of %q until ClusterInstance %q is recreated",
		RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.SpokeName)

	if err := retriggerClustersAppSync(timeout, backups); err != nil {
		return err
	}

	// The spoke namespace exists again (the ClusterInstance is in it), so any out-of-band
	// prerequisite that is still missing must be recreated now: without it the reinstall never
	// passes validation and never provisions.
	if err := ensureBackedUpResources(backups); err != nil {
		logClusterRedeployDiagnostics("Out-of-band spoke prerequisites could not be recreated")

		return fmt.Errorf("recreate out-of-band spoke prerequisites after the ClusterInstance: %w", err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"ClusterInstance %q recreated; waiting for ClusterProvisioned/Completed "+
			"(reinstall, polling every %s, up to %s)",
		RDSCoreHubConfig.SpokeName, hubPollInterval, timeout)

	// The pinned builder's WaitForCondition polls every 3 seconds and floods the log through its
	// internal klog calls for the whole reinstall; poll at the suite interval and read the
	// conditions directly instead.
	provisionedErr := wait.PollUntilContextTimeout(context.Background(), hubPollInterval, timeout, true,
		func(context.Context) (bool, error) {
			clusterInstance, err := pullSpokeClusterInstance()
			if err != nil {
				if apierrors.IsNotFound(err) {
					// The ClusterInstance was just recreated by Argo CD; a rare late read may
					// race the deletion that preceded it, so keep polling.
					return false, nil
				}

				return false, err
			}

			for _, condition := range clusterInstance.Status.Conditions {
				if condition.Type == string(siteconfigv1alpha1.ClusterProvisioned) &&
					condition.Status == metav1.ConditionTrue &&
					condition.Reason == string(siteconfigv1alpha1.Completed) {
					return true, nil
				}
			}

			return false, nil
		})
	if provisionedErr != nil {
		logClusterRedeployDiagnostics("ClusterInstance did not report ClusterProvisioned/Completed")

		return fmt.Errorf("wait for ClusterInstance %s to report ClusterProvisioned/Completed: %w",
			RDSCoreHubConfig.SpokeName, provisionedErr)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"ClusterInstance %q provisioned; waiting for the ManagedCluster to be recreated and become Available",
		RDSCoreHubConfig.SpokeName)

	if err := waitForManagedCluster(RDSCoreHubConfig.SpokeName, true, timeout); err != nil {
		return fmt.Errorf("wait for ManagedCluster %s to be created: %w", RDSCoreHubConfig.SpokeName, err)
	}

	managedCluster, err := ocm.PullManagedCluster(HubAPIClient, RDSCoreHubConfig.SpokeName)
	if err != nil {
		return fmt.Errorf("get ManagedCluster %s: %w", RDSCoreHubConfig.SpokeName, err)
	}

	_, err = managedCluster.WaitForCondition(metav1.Condition{
		Type: "ManagedClusterConditionAvailable", Status: metav1.ConditionTrue,
	}, timeout)
	if err != nil {
		logClusterRedeployDiagnostics("ManagedCluster did not become Available")

		return fmt.Errorf("wait for ManagedCluster %s to become Available: %w", RDSCoreHubConfig.SpokeName, err)
	}

	return nil
}

// logClusterRedeployDiagnostics logs the live clusters Argo CD application and ClusterInstance
// state via klog so a redeploy timeout is actionable instead of an opaque deadline.
func logClusterRedeployDiagnostics(stage string) {
	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof("CLUSTER REDEPLOY DIAGNOSTICS (%s):", stage)

	app, err := argocd.PullApplication(
		HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
	if err != nil {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof("  clusters Argo CD application unavailable: %v", err)
	} else if appObject, getErr := app.Get(); getErr != nil {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"  clusters Argo CD application status unavailable: %v", getErr)
	} else {
		operation := "<none>"
		if appObject.Status.OperationState != nil {
			operation = fmt.Sprintf("%s: %s",
				appObject.Status.OperationState.Phase, appObject.Status.OperationState.Message)
		}

		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"  clusters Argo CD application: sync=%s health=%s operation=%s",
			appObject.Status.Sync.Status, appObject.Status.Health.Status, operation)
	}

	clusterInstance, err := siteconfig.PullClusterInstance(
		HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
	if err != nil {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"  ClusterInstance %s unavailable: %v", RDSCoreHubConfig.SpokeName, err)

		return
	}

	for _, condition := range clusterInstance.Object.Status.Conditions {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"  ClusterInstance condition %s=%s reason=%s message=%s",
			condition.Type, condition.Status, condition.Reason, condition.Message)
	}
}

// refreshSpokeAPIClientFromClusterDeployment replaces the spoke API clients with ones built from the
// redeployed spoke's admin kubeconfig. A fresh reinstall rotates the spoke API server certificate,
// so it retries until the new kubeconfig is published and validates. It updates both the local spoke
// client and the shared rdscoreinittools.APIClient so reused rdscore health checks target the fresh
// spoke.
func refreshSpokeAPIClientFromClusterDeployment() error {
	var lastErr error

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Waiting for the redeployed spoke admin kubeconfig Secret to be published and valid " +
			"(polling every 15s, up to 10m); the reinstall rotates the spoke CA so the old client fails")

	pollErr := wait.PollUntilContextTimeout(
		context.Background(), hubPollInterval, spokeKubeconfigRefreshTimeout, true,
		func(ctx context.Context) (bool, error) {
			lastErr = tryRefreshSpokeAPIClientFromClusterDeployment(ctx)

			return lastErr == nil, nil
		})
	if pollErr != nil {
		if lastErr != nil {
			return fmt.Errorf("spoke API client did not stabilize after redeployment: %w", lastErr)
		}

		return fmt.Errorf("spoke API client did not stabilize after redeployment: %w", pollErr)
	}

	return nil
}

// tryRefreshSpokeAPIClientFromClusterDeployment performs one refresh attempt. The context is
// the poll's deadline-aware context, so hub reads are bounded by the remaining poll budget.
// The spoke validation client (clusterversion.Pull) does not accept a context and relies on
// the client's own request timeout.
func tryRefreshSpokeAPIClientFromClusterDeployment(ctx context.Context) error {
	clusterDeployment, err := pullSpokeClusterDeployment()
	if err != nil {
		return err
	}

	// Hive declares ClusterMetadata as an optional pointer and populates it only once
	// provisioning starts; treat a missing value as retryable instead of dereferencing it.
	clusterMetadata := clusterDeployment.Spec.ClusterMetadata
	if clusterMetadata == nil {
		return fmt.Errorf("spoke ClusterDeployment has no ClusterMetadata yet; retrying")
	}

	secretName := clusterMetadata.AdminKubeconfigSecretRef.Name
	if secretName == "" {
		return fmt.Errorf("spoke ClusterDeployment has no admin kubeconfig Secret reference")
	}

	kubeconfigSecret := &corev1.Secret{}

	secretKey := types.NamespacedName{Name: secretName, Namespace: clusterDeployment.Namespace}
	if err = HubAPIClient.Get(ctx, secretKey, kubeconfigSecret); err != nil {
		return fmt.Errorf("get spoke admin kubeconfig Secret %s/%s: %w", secretKey.Namespace, secretKey.Name, err)
	}

	kubeconfig, found := kubeconfigSecret.Data["kubeconfig"]
	if !found || len(kubeconfig) == 0 {
		return fmt.Errorf("spoke admin kubeconfig Secret %s/%s has no kubeconfig data", secretKey.Namespace, secretKey.Name)
	}

	kubeconfigPath := os.Getenv("KUBECONFIG")

	// Stage the candidate and validate it before publishing it, so a kubeconfig that fails
	// validation never replaces the working one.
	stagingPath, publish, err := stageKubeconfig(kubeconfigPath, kubeconfig)
	if err != nil {
		return fmt.Errorf("refresh spoke kubeconfig at %s: %w", kubeconfigPath, err)
	}

	spokeClient := clients.New(stagingPath)
	if spokeClient == nil {
		_ = os.Remove(stagingPath)

		return fmt.Errorf("create spoke API client from the staged kubeconfig")
	}

	if _, err = spokeOCPVersion(spokeClient); err != nil {
		_ = os.Remove(stagingPath)

		return fmt.Errorf("validate refreshed spoke API client: %w", err)
	}

	if err = publish(); err != nil {
		_ = os.Remove(stagingPath)

		return fmt.Errorf("publish refreshed spoke kubeconfig: %w", err)
	}

	// Point the suite's spoke client at the fresh spoke so later health checks target the new cluster.
	SetAPIClient(spokeClient)

	return nil
}

// fallbackKubeconfigPath records the temporary kubeconfig published when the original kubeconfig
// location is not writable, so suite cleanup can remove it once the run ends.
var fallbackKubeconfigPath string

// removeFallbackKubeconfig removes the temporary fallback kubeconfig published by stageKubeconfig,
// if any. The original (for example mounted) kubeconfig is never removed.
func removeFallbackKubeconfig() {
	if fallbackKubeconfigPath == "" {
		return
	}

	if err := os.Remove(fallbackKubeconfigPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
			"Failed to remove the temporary fallback kubeconfig %s: %v", fallbackKubeconfigPath, err)
	}

	fallbackKubeconfigPath = ""
}

// stageKubeconfig writes the candidate kubeconfig to a staging file and returns the staging path
// together with a publish function. The caller validates the candidate before publish runs, so a
// broken kubeconfig never replaces the working one. Publishing either renames the staging file
// over the original kubeconfig (atomic in-place replacement) or, when the kubeconfig directory is
// not writable (for example a read-only mount in the test pod), records the staging file as the
// fallback kubeconfig and repoints KUBECONFIG at it, so anything resolving the kubeconfig through
// the environment picks up the refreshed credentials. When publish is not called, the caller owns
// removing the staging file.
func stageKubeconfig(path string, data []byte) (string, func() error, error) {
	paths := filepath.SplitList(path)
	if len(paths) != 1 || paths[0] == "" {
		return "", nil, fmt.Errorf("expected one kubeconfig file path, got %q", path)
	}

	resolvedPath, err := filepath.EvalSymlinks(paths[0])
	if err != nil {
		return "", nil, fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	stagingPath, err := writeStagedKubeconfig(filepath.Dir(resolvedPath), data, resolvedPath)
	if err == nil {
		return stagingPath, func() error {
			if renameErr := os.Rename(stagingPath, resolvedPath); renameErr != nil {
				return fmt.Errorf("replace kubeconfig: %w", renameErr)
			}

			return nil
		}, nil
	}

	if !isPermissionOrReadOnlyError(err) {
		return "", nil, err
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Kubeconfig directory %s is not writable (%v); staging the refreshed kubeconfig in a "+
			"temporary file and repointing KUBECONFIG at it",
		filepath.Dir(resolvedPath), err)

	stagingPath, err = writeStagedKubeconfig("", data, "")
	if err != nil {
		return "", nil, err
	}

	return stagingPath, func() error {
		if setErr := os.Setenv("KUBECONFIG", stagingPath); setErr != nil {
			return fmt.Errorf("repoint KUBECONFIG at %s: %w", stagingPath, setErr)
		}

		fallbackKubeconfigPath = stagingPath

		return nil
	}, nil
}

// writeStagedKubeconfig writes data to a new staging file in dir (the system temporary directory
// when empty) and returns its path. When mirrorPath is set, the staging file copies its
// permissions and ownership so it can atomically replace that file.
func writeStagedKubeconfig(dir string, data []byte, mirrorPath string) (string, error) {
	var fileInfo os.FileInfo

	if mirrorPath != "" {
		var err error

		fileInfo, err = os.Stat(mirrorPath)
		if err != nil {
			return "", fmt.Errorf("stat kubeconfig: %w", err)
		}
	}

	temporaryFile, err := os.CreateTemp(dir, ".kubeconfig-*")
	if err != nil {
		return "", fmt.Errorf("create staging kubeconfig: %w", err)
	}

	temporaryPath := temporaryFile.Name()

	keepTemporaryFile := false
	defer func() {
		if !keepTemporaryFile {
			_ = os.Remove(temporaryPath)
		}
	}()

	if _, err = temporaryFile.Write(data); err != nil {
		_ = temporaryFile.Close()

		return "", fmt.Errorf("write staging kubeconfig: %w", err)
	}

	if mirrorPath != "" {
		fileOwner, ok := fileInfo.Sys().(*syscall.Stat_t)
		if !ok {
			_ = temporaryFile.Close()

			return "", fmt.Errorf("read kubeconfig file ownership")
		}

		if err = temporaryFile.Chown(int(fileOwner.Uid), int(fileOwner.Gid)); err != nil {
			_ = temporaryFile.Close()

			return "", fmt.Errorf("preserve kubeconfig ownership: %w", err)
		}

		if err = temporaryFile.Chmod(fileInfo.Mode().Perm()); err != nil {
			_ = temporaryFile.Close()

			return "", fmt.Errorf("preserve kubeconfig permissions: %w", err)
		}
	}

	// The kubeconfig grants admin access to the spoke. os.CreateTemp already creates the file
	// with 0600, and a mirrored path keeps its own (typically identical) mode.

	if err = temporaryFile.Sync(); err != nil {
		_ = temporaryFile.Close()

		return "", fmt.Errorf("sync staging kubeconfig: %w", err)
	}

	if err = temporaryFile.Close(); err != nil {
		return "", fmt.Errorf("close staging kubeconfig: %w", err)
	}

	keepTemporaryFile = true

	return temporaryPath, nil
}

// isPermissionOrReadOnlyError reports whether err indicates the filesystem rejected the
// operation because of permissions or a read-only mount.
func isPermissionOrReadOnlyError(err error) bool {
	return err != nil && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS))
}

func waitForClusterInstance(name, namespace string, present bool, timeout time.Duration) error {
	if err := HubAPIClient.AttachScheme(siteconfigv1alpha1.AddToScheme); err != nil {
		return err
	}

	return waitForHubObject(
		"ClusterInstance",
		&siteconfigv1alpha1.ClusterInstance{},
		types.NamespacedName{Name: name, Namespace: namespace}, present, timeout)
}

func waitForManagedCluster(name string, present bool, timeout time.Duration) error {
	if err := HubAPIClient.AttachScheme(ocmclusterv1.Install); err != nil {
		return err
	}

	return waitForHubObject(
		"ManagedCluster",
		&ocmclusterv1.ManagedCluster{},
		types.NamespacedName{Name: name}, present, timeout)
}

// waitForHubObject polls the hub API until the object is present or absent, logging what object
// and state is being waited for on every check so a timeout is actionable. Transient API
// failures (timeouts, throttling, temporary unavailability) are retried within the existing
// deadline; permanent errors such as Forbidden fail the wait immediately.
func waitForHubObject(
	objectKind string, object goclient.Object, key types.NamespacedName, present bool, timeout time.Duration) error {
	expectedState := "absent"
	if present {
		expectedState = "present"
	}

	objectScope := fmt.Sprintf("namespace %s", key.Namespace)
	if key.Namespace == "" {
		objectScope = "cluster scope"
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Waiting for %s %s in %s to be %s (polling every %s, timeout %s)",
		objectKind, key.Name, objectScope, expectedState, hubPollInterval, timeout)

	var lastErr error

	pollErr := wait.PollUntilContextTimeout(context.Background(), hubPollInterval, timeout, true,
		func(ctx context.Context) (bool, error) {
			klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
				"Checking %s %s in %s is %s", objectKind, key.Name, objectScope, expectedState)

			err := HubAPIClient.Get(ctx, key, object)
			if apierrors.IsNotFound(err) {
				return !present, nil
			}

			if err != nil {
				if !isTransientAPIError(err) {
					return false, fmt.Errorf("get %s %s: %w", objectKind, key.Name, err)
				}

				lastErr = err

				klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
					"Transient error while checking %s %s (will retry): %v", objectKind, key.Name, err)

				return false, nil
			}

			return present, nil
		})
	if pollErr != nil {
		// A permanent callback error stops the poll and is returned as-is; the last transient
		// error is only supplementary context for a deadline expiry, never a replacement for
		// the error that actually stopped the wait.
		if lastErr != nil && wait.Interrupted(pollErr) {
			return fmt.Errorf("wait for %s %s to be %s: last transient error: %w",
				objectKind, key.Name, expectedState, lastErr)
		}

		return pollErr
	}

	return nil
}

// isTransientAPIError reports whether a hub API error is worth retrying within an existing wait
// budget instead of failing the wait immediately.
func isTransientAPIError(err error) bool {
	return apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err)
}
