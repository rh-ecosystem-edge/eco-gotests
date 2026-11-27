package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/argocd"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ArgoCDAutoSyncState keeps the application's auto-sync settings for restoration after the workflow.
type ArgoCDAutoSyncState struct {
	builder           *argocd.ApplicationBuilder
	originalAutomated map[string]interface{}
	initialized       bool
	restoreRequired   bool
}

// DisableArgoCDAutoSync disables auto-sync and records whether it needs to be restored.
func DisableArgoCDAutoSync(ctx SpecContext, syncState *ArgoCDAutoSyncState) {
	Expect(syncState).NotTo(BeNil(), "Auto-sync state must be provided")
	Expect(RDSCoreUpdateConfig).NotTo(BeNil())
	Expect(RDSCoreUpdateConfig.ClustersAppName).NotTo(BeEmpty(), "Configure the clusters application name")
	Expect(RDSCoreUpdateConfig.ClustersAppNamespace).NotTo(BeEmpty(), "Configure the clusters application namespace")

	states := RDSCoreUpdateConfig.ClustersAppAutoSyncStates
	Expect(len(states)).To(BeNumerically(">=", 2), "Configure disable and enable states")
	Expect(states[len(states)-1]).To(BeTrue(), "The final state must enable auto-sync")

	for _, enabled := range states[:len(states)-1] {
		Expect(enabled).To(BeFalse(), "Auto-sync must stay disabled until the final workflow step")
	}

	builder := argocd.NewApplicationBuilder(HubAPIClient,
		RDSCoreUpdateConfig.ClustersAppName, RDSCoreUpdateConfig.ClustersAppNamespace)
	Expect(builder.GetError()).NotTo(HaveOccurred(), "Failed to initialize the clusters application")

	Eventually(func() error {
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		application, err := getApplication(requestCtx, builder)
		if err != nil {
			return err
		}

		syncState.originalAutomated, syncState.restoreRequired, err = applicationAutoSync(application)

		return err
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(5*time.Second).
		Should(Succeed(), "Failed to read the clusters application")

	syncState.builder = builder
	syncState.initialized = true
	ensureApplicationAutoSync(ctx, syncState, false)
}

// EnableArgoCDAutoSync restores auto-sync when the disable step changed it.
func EnableArgoCDAutoSync(ctx SpecContext, syncState *ArgoCDAutoSyncState) {
	Expect(syncState).NotTo(BeNil(), "Auto-sync state must be provided")
	Expect(syncState.initialized).To(BeTrue(), "Run the auto-sync disable step first")

	if !syncState.restoreRequired {
		klog.Infof("No auto-sync restoration is needed for the clusters application")

		return
	}

	RestoreArgoCDAutoSync(ctx, syncState)
}

// RestoreArgoCDAutoSync restores auto-sync if it was disabled by the workflow.
func RestoreArgoCDAutoSync(ctx SpecContext, syncState *ArgoCDAutoSyncState) {
	klog.Infof("Restoring auto-sync for the clusters application")

	if syncState == nil || !syncState.initialized || !syncState.restoreRequired {
		return
	}

	ensureApplicationAutoSync(ctx, syncState, true)
	syncState.restoreRequired = false
}

func ensureApplicationAutoSync(ctx context.Context, syncState *ArgoCDAutoSyncState, enabled bool) {
	GinkgoHelper()

	application := syncState.builder.GetDefinition()
	By(fmt.Sprintf("Setting auto-sync to %t for Argo CD Application %s/%s",
		enabled, application.Namespace, application.Name))
	klog.Infof("Setting auto-sync to %t for Argo CD Application %q in namespace %q",
		enabled, application.Name, application.Namespace)

	Eventually(func() error {
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		return updateApplicationAutoSync(requestCtx, syncState, enabled)
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(5*time.Second).
		Should(Succeed(), "Failed to set auto-sync to %t for Application %s/%s",
			enabled, application.Namespace, application.Name)
}

func updateApplicationAutoSync(ctx context.Context, syncState *ArgoCDAutoSyncState, enabled bool) error {
	application, err := getApplication(ctx, syncState.builder)
	if err != nil {
		return err
	}

	automated, current, err := applicationAutoSync(application)
	if err != nil || current == enabled {
		return err
	}

	original := application.DeepCopy()

	if enabled {
		syncPolicy, exists, err := unstructured.NestedFieldNoCopy(application.Object, "spec", "syncPolicy")
		if err != nil {
			return fmt.Errorf("failed to read sync policy: %w", err)
		}

		if exists && syncPolicy == nil {
			unstructured.RemoveNestedField(application.Object, "spec", "syncPolicy")
		}

		if automated == nil {
			automated = runtime.DeepCopyJSON(syncState.originalAutomated)
			if automated == nil {
				automated = map[string]interface{}{}
			}
		}

		if value, exists := automated["enabled"]; exists && value != nil {
			automated["enabled"] = true
		}

		if err := unstructured.SetNestedMap(application.Object, automated, "spec", "syncPolicy", "automated"); err != nil {
			return fmt.Errorf("failed to set auto-sync policy: %w", err)
		}
	} else {
		syncState.originalAutomated = runtime.DeepCopyJSON(automated)
		syncState.restoreRequired = true

		unstructured.RemoveNestedField(application.Object, "spec", "syncPolicy", "automated")
	}

	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})

	klog.V(90).Infof("Patching auto-sync for Argo CD Application %q in namespace %q at resource version %q",
		application.GetName(), application.GetNamespace(), application.GetResourceVersion())

	if err := syncState.builder.GetClient().Patch(ctx, application, patch); err != nil {
		return fmt.Errorf("failed to patch application auto-sync: %w", err)
	}

	application, err = getApplication(ctx, syncState.builder)
	if err != nil {
		return err
	}

	_, current, err = applicationAutoSync(application)
	if err != nil {
		return err
	}

	if current != enabled {
		return fmt.Errorf("application auto-sync is %t, expected %t", current, enabled)
	}

	return nil
}

func getApplication(ctx context.Context, builder *argocd.ApplicationBuilder) (*unstructured.Unstructured, error) {
	application := &unstructured.Unstructured{}
	application.SetGroupVersionKind(builder.GetGVK())
	key := client.ObjectKeyFromObject(builder.GetDefinition())

	klog.V(90).Infof("Fetching Argo CD Application %q in namespace %q", key.Name, key.Namespace)

	if err := builder.GetClient().Get(ctx, key, application); err != nil {
		klog.V(90).Infof("Failed to fetch Argo CD Application %q in namespace %q: %v", key.Name, key.Namespace, err)

		return nil, fmt.Errorf("failed to get Argo CD Application: %w", err)
	}

	return application, nil
}

func applicationAutoSync(application *unstructured.Unstructured) (map[string]interface{}, bool, error) {
	value, exists, err := unstructured.NestedFieldCopy(application.Object, "spec", "syncPolicy", "automated")
	if err != nil {
		return nil, false, fmt.Errorf("failed to read auto-sync policy: %w", err)
	}

	if !exists || value == nil {
		return nil, false, nil
	}

	automated, valid := value.(map[string]interface{})
	if !valid {
		return nil, false, fmt.Errorf("application auto-sync policy has unexpected type %T", value)
	}

	enabled, exists := automated["enabled"]
	if !exists || enabled == nil {
		return automated, true, nil
	}

	state, valid := enabled.(bool)
	if !valid {
		return nil, false, fmt.Errorf("application auto-sync enabled field has unexpected type %T", enabled)
	}

	return automated, state, nil
}
