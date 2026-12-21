package deploy

import (
	"fmt"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/rbac"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/klog/v2"
)

// KMM v2.5.5/v2.7.3/v2.8.1+ (CVE-2026-155139) ships a cluster-scoped ValidatingAdmissionPolicy
// ("kmm-resource-access", CVE-2026-155139) that denies create/update of
// Module and BootModuleConfig resources unless the requester holds the
// matching custom verb on the target Namespace object:
//
//   - Module             -> manage-kmm-modules
//   - BootModuleConfig   -> manage-kmm-bootmoduleconfigs
//
// The policy is enforced by the API server, so the failure surfaces as a
// bare admission denial on the writer's side, not in KMM's logs. The grant
// below is additive and harmless on clusters running older KMM versions,
// which do not check the verb.
//
// See Red Hat solution 7151436 and KMM documentation "Permission to manage
// modules" (docs/mkdocs/documentation/configure.md).
const (
	// kmmModuleManageVerb is the custom verb required on the namespace for Module writes.
	kmmModuleManageVerb = "manage-kmm-modules"
	// ManageKMMModulesRolePrefix prefixes the ClusterRole/ClusterRoleBinding created by this helper.
	ManageKMMModulesRolePrefix = "manage-kmm-modules-"
)

// KMMModuleAccessGrantName returns the name of the ClusterRole and
// ClusterRoleBinding created by EnsureKMMModuleAccessGrant for the given namespace.
func KMMModuleAccessGrantName(namespace string) string {
	return ManageKMMModulesRolePrefix + namespace
}

// EnsureKMMModuleAccessGrant ensures the given service account holds the
// manage-kmm-modules verb on the given namespace object. This is required
// for operators (e.g. AWS Neuron Operator) that create KMM Modules via OLM
// on KMM v2.5.5/v2.7.3/v2.8.1+ (CVE-2026-155139). The operation is idempotent: existing ClusterRole and
// ClusterRoleBinding are left untouched.
func EnsureKMMModuleAccessGrant(apiClient *clients.Settings, namespace, serviceAccount string) error {
	name := KMMModuleAccessGrantName(namespace)

	roleBuilder := rbac.NewClusterRoleBuilder(apiClient, name, rbacv1.PolicyRule{
		APIGroups:     []string{""},
		Resources:     []string{"namespaces"},
		ResourceNames: []string{namespace},
		Verbs:         []string{kmmModuleManageVerb},
	})
	if roleBuilder == nil {
		return fmt.Errorf("failed to build ClusterRole %s: no api client or empty name", name)
	}

	if _, err := roleBuilder.Create(); err != nil {
		return fmt.Errorf("failed to create ClusterRole %s: %w", name, err)
	}

	bindingBuilder := rbac.NewClusterRoleBindingBuilder(apiClient, name, name, rbacv1.Subject{
		Kind:      "ServiceAccount",
		Name:      serviceAccount,
		Namespace: namespace,
	})
	if bindingBuilder == nil {
		return fmt.Errorf("failed to build ClusterRoleBinding %s: no api client or empty name", name)
	}

	if _, err := bindingBuilder.Create(); err != nil {
		return fmt.Errorf("failed to create ClusterRoleBinding %s: %w", name, err)
	}

	klog.Infof("Ensured KMM module access grant %s for service account %s/%s", name, namespace, serviceAccount)

	return nil
}

// DeleteKMMModuleAccessGrant removes the ClusterRoleBinding and ClusterRole
// created by EnsureKMMModuleAccessGrant. It is a no-op when they do not exist.
func DeleteKMMModuleAccessGrant(apiClient *clients.Settings, namespace string) error {
	name := KMMModuleAccessGrantName(namespace)

	bindingBuilder := rbac.NewClusterRoleBindingBuilder(apiClient, name, name, rbacv1.Subject{})
	if bindingBuilder == nil {
		return fmt.Errorf("failed to build ClusterRoleBinding %s for deletion", name)
	}

	if err := bindingBuilder.Delete(); err != nil {
		return fmt.Errorf("failed to delete ClusterRoleBinding %s: %w", name, err)
	}

	roleBuilder := rbac.NewClusterRoleBuilder(apiClient, name, rbacv1.PolicyRule{
		APIGroups: []string{""},
		Resources: []string{"namespaces"},
		Verbs:     []string{kmmModuleManageVerb},
	})
	if roleBuilder == nil {
		return fmt.Errorf("failed to build ClusterRole %s for deletion", name)
	}

	if err := roleBuilder.Delete(); err != nil {
		return fmt.Errorf("failed to delete ClusterRole %s: %w", name, err)
	}

	klog.Infof("Deleted KMM module access grant %s", name)

	return nil
}
