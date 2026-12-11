//go:build unit_test

package finishing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"testing"
	"testing/synctest"
	"time"

	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	"github.com/stretchr/testify/require"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestWorkerBootstrapCSRIdentity(t *testing.T) {
	const worker = "worker.example.test"

	clientCSR := newTestCSR(t, "client", worker, "")
	servingCSR := newTestCSR(t, "serving", worker, "192.0.2.5")
	unrelated := newTestCSR(t, "unrelated", "another.example.test", "")
	wrongRequester := clientCSR.DeepCopy()
	wrongRequester.Name = "wrong-requester"
	wrongRequester.Spec.Username = "system:node:another.example.test"
	wrongSigner := clientCSR.DeepCopy()
	wrongSigner.Name = "wrong-signer"
	wrongSigner.Spec.SignerName = certificatesv1.KubeAPIServerClientSignerName
	wrongUsage := clientCSR.DeepCopy()
	wrongUsage.Name = "wrong-usage"
	wrongUsage.Spec.Usages = append(wrongUsage.Spec.Usages, certificatesv1.UsageCertSign)
	malformed := clientCSR.DeepCopy()
	malformed.Name = "malformed"
	malformed.Spec.Request = []byte("invalid PEM")
	denied := clientCSR.DeepCopy()
	denied.Name = "denied"
	denied.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
		{Type: certificatesv1.CertificateDenied, Status: "True"},
	}

	require.True(t, isWorkerBootstrapCSR(clientCSR, worker))

	for _, csr := range []*certificatesv1.CertificateSigningRequest{servingCSR, unrelated, wrongRequester,
		wrongSigner, wrongUsage, malformed, denied} {
		require.False(t, isWorkerBootstrapCSR(csr, worker), csr.Name)
	}
}

func TestBootstrapFallback(t *testing.T) {
	const worker = "worker.example.test"

	for _, testCase := range []struct {
		name                           string
		placeholder, adopted, replaced bool
		want                           []string
	}{
		{name: "node absent before re-add"},
		{name: "unregistered placeholder", placeholder: true, want: []string{"client"}},
		{name: "placeholder adopted", placeholder: true, adopted: true},
		{name: "placeholder replaced", placeholder: true, replaced: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: worker, UID: "placeholder"}}

				builder := controllerfake.NewClientBuilder()
				if testCase.placeholder {
					builder.WithObjects(node)
				}

				api := &clients.Settings{Client: builder.Build()}
				stale := newTestCSR(t, "previous-cycle", worker, "")

				time.Sleep(time.Second)

				fallback, err := ObserveBeforeReadd(api.Client, worker, "original")
				require.NoError(t, err)
				time.Sleep(time.Hour) // installation takes longer than the approval grace

				kube := fake.NewClientset(stale, newTestCSR(t, "client", worker, ""),
					newTestCSR(t, "serving", worker, "192.0.2.5"))
				api.K8sClient = kube
				require.NoError(t, fallback.ApproveIfBlocked(api, node))
				require.Empty(t, approvals(t, kube.Actions()), "new CSR must get its own grace period")
				time.Sleep(tsparams.BootstrapCSRGrace)

				if testCase.adopted {
					node.Status.NodeInfo.KubeletVersion = "v1.test"
				}

				if testCase.replaced {
					node.UID = "different"
				}

				require.NoError(t, fallback.ApproveIfBlocked(api, node))
				require.NoError(t, fallback.ApproveIfBlocked(api, node))
				require.Equal(t, testCase.want, approvals(t, kube.Actions()))
			})
		})
	}
}

func TestFixMCDBootstrapAnnotationsReturnsMCPReadError(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker.example.test", UID: "node-uid"}}
	patched := false

	api := clients.GetTestClients(clients.TestClientParams{
		SchemeAttachers: []clients.SchemeAttacher{mcv1.Install},
		InterceptorFuncs: interceptor.Funcs{
			Get: func(ctx context.Context, withWatch client.WithWatch,
				key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				switch obj.(type) {
				case *mcv1.MachineConfigPool:
					return &apierrors.StatusError{ErrStatus: metav1.Status{
						Code:   503,
						Reason: metav1.StatusReasonServiceUnavailable,
					}}
				default:
					return withWatch.Get(ctx, key, obj, opts...)
				}
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch,
				_ ...client.PatchOption) error {
				patched = true

				return nil
			},
		},
	})
	require.NotNil(t, api)

	err := FixMCDBootstrapAnnotations(api, node)
	require.ErrorContains(t, err, "failed to pull the worker MachineConfigPool")
	require.False(t, patched, "a failed MCP read must not patch the worker Node")
}

func approvals(t *testing.T, actions []ktesting.Action) []string {
	t.Helper()

	var names []string

	for _, action := range actions {
		if action.GetVerb() == "list" {
			continue
		}

		require.Equal(t, "approval", action.GetSubresource())
		update, ok := action.(ktesting.UpdateAction)
		require.True(t, ok)
		csr, ok := update.GetObject().(*certificatesv1.CertificateSigningRequest)
		require.True(t, ok)
		require.Len(t, csr.Status.Conditions, 1)
		require.Equal(t, certificatesv1.CertificateApproved, csr.Status.Conditions[0].Type)
		names = append(names, csr.Name)
	}

	return names
}
func newTestCSR(t *testing.T, name, worker, servingIP string) *certificatesv1.CertificateSigningRequest {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	identity := "system:node:" + worker
	request := x509.CertificateRequest{Subject: pkix.Name{CommonName: identity, Organization: []string{"system:nodes"}}}
	spec := certificatesv1.CertificateSigningRequestSpec{
		SignerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
		Username:   nodeBootstrapper,
		Groups:     []string{"system:serviceaccounts:openshift-machine-config-operator"},
		Usages:     []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
	}

	if servingIP != "" {
		request.DNSNames = []string{worker}
		request.IPAddresses = []net.IP{net.ParseIP(servingIP)}
		spec.SignerName = certificatesv1.KubeletServingSignerName
		spec.Username = identity
		spec.Groups = []string{"system:nodes"}
		spec.Usages[1] = certificatesv1.UsageServerAuth
	}

	der, err := x509.CreateCertificateRequest(rand.Reader, &request, key)
	if err != nil {
		t.Fatal(err)
	}

	spec.Request = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})

	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.Now()},
		Spec:       spec,
	}
}
