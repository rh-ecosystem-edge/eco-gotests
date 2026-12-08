//go:build unit_test

package helpers

import (
	"testing"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/stretchr/testify/require"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestNoPendingCSRs(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		kind    certificatesv1.RequestConditionType
		status  corev1.ConditionStatus
		pending bool
	}{
		{"approved", certificatesv1.CertificateApproved, corev1.ConditionTrue, false},
		{"denied", certificatesv1.CertificateDenied, corev1.ConditionTrue, false},
		{"not decided", "", "", true},
		{"denial not true", certificatesv1.CertificateDenied, corev1.ConditionFalse, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			csr := &certificatesv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
			if testCase.kind != "" {
				csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
					{Type: testCase.kind, Status: testCase.status},
				}
			}

			err := NoPendingCSRs(&clients.Settings{K8sClient: fake.NewClientset(csr)})
			if testCase.pending {
				require.ErrorContains(t, err, "worker is still pending")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
