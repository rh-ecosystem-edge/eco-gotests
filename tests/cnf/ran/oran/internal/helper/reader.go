package helper

import (
	"errors"
	"fmt"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/rbac"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/serviceaccount"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/tsparams"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/klog/v2"
)

// CreateO2IMSReaderToken creates a service account in the O2IMS namespace, binds it only to the O2IMS reader
// ClusterRole, and returns a token for it. This gives a reader identity without OAuth, since O2IMS authorizes
// Kubernetes tokens through RBAC. Each call uses its own name, so runs that overlap on one hub do not share or
// delete each other's identity. The returned cleanup function deletes the binding and service account; it is
// non-nil whenever anything was created, including when an error is also returned.
func CreateO2IMSReaderToken(client *clients.Settings, duration time.Duration) (string, func() error, error) {
	name := tsparams.O2IMSReaderServiceAccount + "-" + rand.String(5)

	serviceAccount, err := serviceaccount.NewBuilder(client, name, tsparams.O2IMSNamespace).Create()
	if err != nil {
		return "", nil, fmt.Errorf("failed to create reader service account: %w", err)
	}

	subject := rbacv1.Subject{
		Kind:      rbacv1.ServiceAccountKind,
		Name:      name,
		Namespace: tsparams.O2IMSNamespace,
	}

	binding, err := rbac.NewClusterRoleBindingBuilder(client, name, tsparams.O2IMSReaderClusterRole, subject).Create()

	cleanup := func() error {
		var errs []error

		if binding != nil {
			if err := binding.Delete(); err != nil {
				errs = append(errs, fmt.Errorf("failed to delete reader clusterrolebinding: %w", err))
			}
		}

		if err := serviceAccount.Delete(); err != nil {
			errs = append(errs, fmt.Errorf("failed to delete reader service account: %w", err))
		}

		return errors.Join(errs...)
	}

	if err != nil {
		return "", cleanup, fmt.Errorf("failed to bind reader service account to %s: %w",
			tsparams.O2IMSReaderClusterRole, err)
	}

	token, err := serviceAccount.CreateToken(duration)
	if err != nil {
		return "", cleanup, fmt.Errorf("failed to create reader service account token: %w", err)
	}

	klog.V(tsparams.LogLevel).Infof("Created O2IMS reader identity %s/%s bound to %s",
		tsparams.O2IMSNamespace, name, tsparams.O2IMSReaderClusterRole)

	return token, cleanup, nil
}
