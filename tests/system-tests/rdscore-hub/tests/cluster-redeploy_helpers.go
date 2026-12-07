package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterversion"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/hive"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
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

// spokeOCPVersion returns the spoke cluster's desired OpenShift version via the ClusterVersion CR.
func spokeOCPVersion(apiClient *clients.Settings) (string, error) {
	clusterVersion, err := clusterversion.Pull(apiClient)
	if err != nil {
		return "", fmt.Errorf("pull spoke ClusterVersion: %w", err)
	}

	return clusterVersion.Object.Status.Desired.Version, nil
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
			return 0, fmt.Errorf("spoke node %s is not Ready", node.Object.Name)
		}
	}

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
		return originalValue, originallySet, false, nil
	}

	config.Definition.Data["allowReinstalls"] = "true"
	if _, err = config.Update(); err != nil {
		return originalValue, originallySet, true, fmt.Errorf("enable SiteConfig reinstallation: %w", err)
	}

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

// syncClustersApplication triggers an Argo CD sync of the clusters application and waits for the
// spoke to be fully (re)deployed: the ClusterInstance is recreated, reports ClusterProvisioned/
// Completed, and the ManagedCluster becomes Available.
func syncClustersApplication(timeout time.Duration) error {
	if err := HubAPIClient.AttachScheme(siteconfigv1alpha1.AddToScheme); err != nil {
		return err
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"Triggering Argo CD syncs of %q until ClusterInstance %q is recreated",
		RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.SpokeName)

	// Re-trigger the sync until the ClusterInstance reappears. A single sync can fail transiently
	// (for example the spoke namespace is still terminating from the delete), and with automated sync
	// paused Argo CD does not retry on its own, so re-request the sync on each poll until the
	// ClusterInstance exists. The long reprovision is then tracked through the ClusterInstance
	// conditions and the ManagedCluster status below; the app stays OutOfSync for the whole ~1h
	// reinstall, so its Synced status is intentionally not used as a gate.
	syncErr := wait.PollUntilContextTimeout(context.Background(), time.Minute, timeout, true,
		func(_ context.Context) (bool, error) {
			if _, pullErr := siteconfig.PullClusterInstance(
				HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName); pullErr == nil {
				return true, nil
			}

			app, pullErr := argocd.PullApplication(
				HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
			if pullErr != nil {
				return false, nil
			}

			app.Definition.Operation = &argocdtypes.Operation{Sync: &argocdtypes.SyncOperation{Prune: false}}
			_, _ = app.Update(false)

			return false, nil
		})
	if syncErr != nil {
		logClusterRedeployDiagnostics("ClusterInstance was not recreated by Argo CD")

		return fmt.Errorf("wait for ClusterInstance %s to be recreated: %w", RDSCoreHubConfig.SpokeName, syncErr)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"ClusterInstance %q recreated; waiting for ClusterProvisioned/Completed (reinstall, up to %s)",
		RDSCoreHubConfig.SpokeName, timeout)

	clusterInstance, err := siteconfig.PullClusterInstance(
		HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
	if err != nil {
		return fmt.Errorf("get ClusterInstance %s: %w", RDSCoreHubConfig.SpokeName, err)
	}

	_, err = clusterInstance.WaitForCondition(metav1.Condition{
		Type:   string(siteconfigv1alpha1.ClusterProvisioned),
		Status: metav1.ConditionTrue,
		Reason: string(siteconfigv1alpha1.Completed),
	}, timeout)
	if err != nil {
		logClusterRedeployDiagnostics("ClusterInstance did not report ClusterProvisioned/Completed")

		return fmt.Errorf("wait for ClusterInstance %s to report ClusterProvisioned/Completed: %w",
			RDSCoreHubConfig.SpokeName, err)
	}

	klog.V(rdscorehubparams.RDSCoreHubLogLevel).Infof(
		"ClusterInstance %q provisioned; waiting for the ManagedCluster to be recreated and become Available",
		RDSCoreHubConfig.SpokeName)

	if err = waitForManagedCluster(RDSCoreHubConfig.SpokeName, true, timeout); err != nil {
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

	pollErr := wait.PollUntilContextTimeout(context.Background(), 15*time.Second, 10*time.Minute, true,
		func(ctx context.Context) (bool, error) {
			lastErr = tryRefreshSpokeAPIClientFromClusterDeployment()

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

func tryRefreshSpokeAPIClientFromClusterDeployment() error {
	clusterDeployment, err := hive.PullClusterDeployment(
		HubAPIClient, RDSCoreHubConfig.SpokeName, RDSCoreHubConfig.SpokeName)
	if err != nil {
		return fmt.Errorf("get spoke ClusterDeployment: %w", err)
	}

	secretName := clusterDeployment.Object.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name
	if secretName == "" {
		return fmt.Errorf("spoke ClusterDeployment has no admin kubeconfig Secret reference")
	}

	kubeconfigSecret := &corev1.Secret{}

	secretKey := types.NamespacedName{Name: secretName, Namespace: clusterDeployment.Object.Namespace}
	if err = HubAPIClient.Get(context.Background(), secretKey, kubeconfigSecret); err != nil {
		return fmt.Errorf("get spoke admin kubeconfig Secret %s/%s: %w", secretKey.Namespace, secretKey.Name, err)
	}

	kubeconfig, found := kubeconfigSecret.Data["kubeconfig"]
	if !found || len(kubeconfig) == 0 {
		return fmt.Errorf("spoke admin kubeconfig Secret %s/%s has no kubeconfig data", secretKey.Namespace, secretKey.Name)
	}

	kubeconfigPath := os.Getenv("KUBECONFIG")
	if err = replaceKubeconfigFile(kubeconfigPath, kubeconfig); err != nil {
		return fmt.Errorf("refresh spoke kubeconfig at %s: %w", kubeconfigPath, err)
	}

	spokeClient := clients.New(kubeconfigPath)
	if spokeClient == nil {
		return fmt.Errorf("create spoke API client from ClusterDeployment kubeconfig")
	}

	if _, err = spokeOCPVersion(spokeClient); err != nil {
		return fmt.Errorf("validate refreshed spoke API client: %w", err)
	}

	// Point the suite's spoke client at the fresh spoke so later health checks target the new cluster.
	SetAPIClient(spokeClient)

	return nil
}

func replaceKubeconfigFile(path string, data []byte) error {
	paths := filepath.SplitList(path)
	if len(paths) != 1 || paths[0] == "" {
		return fmt.Errorf("expected one kubeconfig file path, got %q", path)
	}

	resolvedPath, err := filepath.EvalSymlinks(paths[0])
	if err != nil {
		return fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	fileInfo, err := os.Stat(resolvedPath)
	if err != nil {
		return fmt.Errorf("stat kubeconfig: %w", err)
	}

	fileOwner, ok := fileInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("read kubeconfig file ownership")
	}

	temporaryFile, err := os.CreateTemp(filepath.Dir(resolvedPath), ".kubeconfig-*")
	if err != nil {
		return fmt.Errorf("create temporary kubeconfig: %w", err)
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

		return fmt.Errorf("write temporary kubeconfig: %w", err)
	}

	if err = temporaryFile.Chown(int(fileOwner.Uid), int(fileOwner.Gid)); err != nil {
		_ = temporaryFile.Close()

		return fmt.Errorf("preserve kubeconfig ownership: %w", err)
	}

	if err = temporaryFile.Chmod(fileInfo.Mode().Perm()); err != nil {
		_ = temporaryFile.Close()

		return fmt.Errorf("preserve kubeconfig permissions: %w", err)
	}

	if err = temporaryFile.Sync(); err != nil {
		_ = temporaryFile.Close()

		return fmt.Errorf("sync temporary kubeconfig: %w", err)
	}

	if err = temporaryFile.Close(); err != nil {
		return fmt.Errorf("close temporary kubeconfig: %w", err)
	}

	if err = os.Rename(temporaryPath, resolvedPath); err != nil {
		return fmt.Errorf("replace kubeconfig: %w", err)
	}

	keepTemporaryFile = true

	return nil
}

func setClustersSyncPolicy(policy *argocdtypes.SyncPolicy) error {
	app, err := argocd.PullApplication(
		HubAPIClient, RDSCoreHubConfig.ClustersAppName, RDSCoreHubConfig.GitOpsNamespace)
	if err != nil {
		return err
	}

	if policy == nil {
		app.Definition.Spec.SyncPolicy = nil
	} else {
		app.Definition.Spec.SyncPolicy = policy.DeepCopy()
	}

	if _, err = app.Update(false); err != nil {
		return err
	}

	return app.WaitForSourceUpdate(true, 10*time.Minute)
}

func waitForClusterInstance(name, namespace string, present bool, timeout time.Duration) error {
	if err := HubAPIClient.AttachScheme(siteconfigv1alpha1.AddToScheme); err != nil {
		return err
	}

	return waitForHubObject(
		&siteconfigv1alpha1.ClusterInstance{},
		types.NamespacedName{Name: name, Namespace: namespace}, present, timeout)
}

func waitForManagedCluster(name string, present bool, timeout time.Duration) error {
	if err := HubAPIClient.AttachScheme(ocmclusterv1.Install); err != nil {
		return err
	}

	return waitForHubObject(
		&ocmclusterv1.ManagedCluster{},
		types.NamespacedName{Name: name}, present, timeout)
}

func waitForHubObject(object goclient.Object, key types.NamespacedName, present bool, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(context.Background(), 5*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			err := HubAPIClient.Get(ctx, key, object)
			if apierrors.IsNotFound(err) {
				return !present, nil
			}

			if err != nil {
				return false, err
			}

			return present, nil
		})
}
