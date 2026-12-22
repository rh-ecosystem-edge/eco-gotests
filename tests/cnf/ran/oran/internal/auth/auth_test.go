//go:build unit_test

package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranparam"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func hubWithRouterCA(bundle *string) *clients.Settings {
	var objects []runtime.Object

	if bundle != nil {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: ranparam.IngressDefaultRouterCASecret, Namespace: ranparam.OpenshiftIngressNamespace,
			},
			Data: map[string][]byte{ranparam.IngressDefaultRouterCAKey: []byte(*bundle)},
		})
	}

	return clients.GetTestClients(clients.TestClientParams{
		K8sMockObjects:  objects,
		SchemeAttachers: []clients.SchemeAttacher{corev1.AddToScheme},
	})
}

// selfSignedServer serves a certificate for example.com that no CA but its own signs, unlike httptest's shared
// built-in certificate.
func selfSignedServer(t *testing.T) *httptest.Server {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "example.com"},
		DNSNames:     []string{"example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	srv.StartTLS()

	return srv
}

// handshake connects to srv with tlsConfig and reports the TLS error, if any.
func handshake(t *testing.T, srv *httptest.Server, tlsConfig *tls.Config) error {
	t.Helper()

	conn, err := tls.Dial("tcp", strings.TrimPrefix(srv.URL, "https://"), tlsConfig)
	if err == nil {
		_ = conn.Close()
	}

	return err
}

func TestRouterCATLSConfig(t *testing.T) {
	signed := httptest.NewTLSServer(http.NotFoundHandler())
	defer signed.Close()

	other := selfSignedServer(t)
	defer other.Close()

	routerCA := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed.Certificate().Raw}))

	tlsConfig, err := routerCATLSConfig(hubWithRouterCA(&routerCA))
	if err != nil {
		t.Fatalf("routerCATLSConfig: %v", err)
	}

	if tlsConfig.InsecureSkipVerify {
		t.Fatal("verification is skipped")
	}

	// httptest certificates are issued for example.com.
	tlsConfig.ServerName = "example.com"

	if err := handshake(t, signed, tlsConfig); err != nil {
		t.Errorf("a server signed by the router CA is rejected: %v", err)
	}

	if err := handshake(t, other, tlsConfig); err == nil {
		t.Error("a server the router CA did not sign is trusted")
	}
}

func TestRouterCATLSConfigFailsClosed(t *testing.T) {
	if _, err := routerCATLSConfig(hubWithRouterCA(nil)); err == nil ||
		!strings.Contains(err.Error(), "failed to get the hub's default router CA") {
		t.Errorf("missing router CA secret: %v", err)
	}

	notPEM := "not a certificate"
	if _, err := routerCATLSConfig(hubWithRouterCA(&notPEM)); err == nil ||
		!strings.Contains(err.Error(), "failed to append default router CA") {
		t.Errorf("bundle without certificates: %v", err)
	}
}
