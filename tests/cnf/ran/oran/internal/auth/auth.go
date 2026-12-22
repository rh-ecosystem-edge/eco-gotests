// Package auth provides functionality for authenticating with the O2IMS API at the O2IMS base URL. It supports two
// modes: OAuth client credentials from a Keycloak instance in the cluster, with mTLS, and a bearer token, such as a
// Kubernetes service account token, which O2IMS authorizes through Kubernetes RBAC when there is no Keycloak.
package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	oranapi "github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran/api"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/secret"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/rancluster"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/tsparams"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"k8s.io/klog/v2"
)

// oAuthScopes are the OAuth scopes required for the O2IMS API. These are specific to the Keycloak configuration; what
// is required is that the access token has the o2ims-admin role and the audience is o2ims-client.
var oAuthScopes = []string{"openid", "roles", "role:o2ims-admin", "o2ims-audience"}

// ReaderOAuthScopes are the OAuth scopes for an o2ims-reader client. These are specific to the Keycloak configuration;
// what is required is that the access token has the o2ims-reader role and the audience is o2ims-client.
var ReaderOAuthScopes = []string{"openid", "roles", "role:o2ims-reader", "o2ims-audience"}

// NewClientBuilderForConfig creates a new ClientBuilder for the O2IMS API using the provided configuration with
// o2ims-admin scopes.
func NewClientBuilderForConfig(config *ranconfig.RANConfig) (*oranapi.ClientBuilder, error) {
	return NewClientBuilderForConfigWithScopes(config, oAuthScopes)
}

// NewClientBuilderForToken creates a new ClientBuilder for the O2IMS API that authenticates with the provided bearer
// token, such as a Kubernetes service account token. O2IMS authorizes such tokens through Kubernetes RBAC on its
// nonResourceURLs, so the token's service account bindings decide what the client may do. The O2IMS server
// certificate is verified against the system roots and the hub's router CA, so the token is never sent to an
// unverified endpoint.
func NewClientBuilderForToken(config *ranconfig.RANConfig, token string) (*oranapi.ClientBuilder, error) {
	tlsConfig, err := routerCATLSConfig(config.HubAPIClient)
	if err != nil {
		return nil, err
	}

	return oranapi.NewClientBuilder("https://" + config.GetAppsURL("o2ims")).
		WithToken(token).
		WithTLSConfig(tlsConfig), nil
}

// routerCATLSConfig returns a TLS config that trusts the system roots plus the hub's default router CA, which signs
// the O2IMS route. It fails when the router CA cannot be read, rather than falling back to skipping verification.
func routerCATLSConfig(hubClient *clients.Settings) (*tls.Config, error) {
	pool, err := rancluster.GetClusterDefaultRouterCAPool(hubClient)
	if err != nil {
		return nil, fmt.Errorf("failed to get the hub's default router CA: %w", err)
	}

	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}, nil
}

// NewClientBuilderForConfigWithScopes creates a new ClientBuilder for the O2IMS API using the provided configuration
// and OAuth scopes. If the OAuth client id and client secret are not provided, the builder will use the bearer token
// provided. Otherwise, the builder will attempt to use mTLS and OAuth for authentication and authorization and verify
// that the returned token contains exactly the requested O2IMS role scopes.
func NewClientBuilderForConfigWithScopes(
	config *ranconfig.RANConfig, scopes []string) (*oranapi.ClientBuilder, error) {
	o2imsBaseURL := "https://" + config.GetAppsURL("o2ims")
	oAuthURL := "https://" + config.GetAppsURL("keycloak") + "/realms/oran/protocol/openid-connect/token"

	if config.O2IMSOAuthClientID == "" || config.O2IMSOAuthClientSecret == "" {
		if config.O2IMSToken == "" {
			klog.V(tsparams.LogLevel).Info("No OAuth credentials or token found for O2IMS API")

			return nil, fmt.Errorf("no OAuth credentials or token found for O2IMS API")
		}

		return NewClientBuilderForToken(config, config.O2IMSToken)
	}

	tlsConfig, err := getTLSConfigFromCertificateSecret(
		config.HubAPIClient, config.O2IMSClientCertSecret, config.O2IMSClientCertSecretNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get TLS config from certificate secret: %w", err)
	}

	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}
	oAuthConfig := clientcredentials.Config{
		ClientID:     config.O2IMSOAuthClientID,
		ClientSecret: config.O2IMSOAuthClientSecret,
		TokenURL:     oAuthURL,
		Scopes:       scopes,
	}

	ctx := context.WithValue(context.TODO(), oauth2.HTTPClient, httpClient)
	tokenSource := oAuthConfig.TokenSource(ctx)

	token, err := tokenSource.Token()
	if err != nil {
		return nil, fmt.Errorf("failed to get OAuth token: %w", err)
	}

	if err := validateO2IMSRoleScopes(token.AccessToken, scopes); err != nil {
		return nil, err
	}

	httpClient = oauth2.NewClient(ctx, tokenSource)

	clientBuilder := oranapi.NewClientBuilder(o2imsBaseURL).
		WithHTTPClient(httpClient)

	return clientBuilder, nil
}

// validateO2IMSRoleScopes verifies that a JWT contains exactly the requested O2IMS role scopes.
func validateO2IMSRoleScopes(accessToken string, requestedScopes []string) error {
	tokenParts := strings.Split(accessToken, ".")
	if len(tokenParts) != 3 {
		return fmt.Errorf("OAuth access token is not a JWT")
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(tokenParts[1])
	if err != nil {
		return fmt.Errorf("failed to decode OAuth access token claims: %w", err)
	}

	var claims struct {
		Scope string `json:"scope"`
	}

	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		return fmt.Errorf("failed to parse OAuth access token claims: %w", err)
	}

	tokenScopes := strings.Fields(claims.Scope)
	for _, scope := range requestedScopes {
		if strings.HasPrefix(scope, "role:o2ims-") && !slices.Contains(tokenScopes, scope) {
			return fmt.Errorf("OAuth access token is missing requested scope %q", scope)
		}
	}

	for _, scope := range tokenScopes {
		if strings.HasPrefix(scope, "role:o2ims-") && !slices.Contains(requestedScopes, scope) {
			return fmt.Errorf("OAuth access token contains unexpected scope %q", scope)
		}
	}

	return nil
}

// NewUnauthenticatedClientBuilderForConfig creates a ClientBuilder that can reach the O2IMS API over TLS/mTLS but does
// not attach an Authorization header or OAuth token. Use this to verify that unauthenticated requests are rejected.
func NewUnauthenticatedClientBuilderForConfig(config *ranconfig.RANConfig) (*oranapi.ClientBuilder, error) {
	o2imsBaseURL := "https://" + config.GetAppsURL("o2ims")

	if config.O2IMSOAuthClientID == "" || config.O2IMSOAuthClientSecret == "" {
		tlsConfig, err := routerCATLSConfig(config.HubAPIClient)
		if err != nil {
			return nil, err
		}

		return oranapi.NewClientBuilder(o2imsBaseURL).WithTLSConfig(tlsConfig), nil
	}

	tlsConfig, err := getTLSConfigFromCertificateSecret(
		config.HubAPIClient, config.O2IMSClientCertSecret, config.O2IMSClientCertSecretNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get TLS config from certificate secret: %w", err)
	}

	return oranapi.NewClientBuilder(o2imsBaseURL).
		WithHTTPClient(&http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}), nil
}

func getTLSConfigFromCertificateSecret(
	hubClient *clients.Settings, certSecretName string, certSecretNamespace string) (*tls.Config, error) {
	certSecret, err := secret.Pull(hubClient, certSecretName, certSecretNamespace)
	if err != nil {
		return nil, err
	}

	if len(certSecret.Definition.Data["tls.crt"]) == 0 || len(certSecret.Definition.Data["tls.key"]) == 0 {
		return nil, fmt.Errorf("tls.crt or tls.key not found in certificate secret %q", certSecretName)
	}

	cert, err := tls.X509KeyPair(certSecret.Definition.Data["tls.crt"], certSecret.Definition.Data["tls.key"])
	if err != nil {
		return nil, fmt.Errorf("failed to load client certificate from secret %q: %w", certSecretName, err)
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}

	if len(certSecret.Definition.Data["ca.crt"]) > 0 {
		klog.V(tsparams.LogLevel).Infof("Adding CA certificate to certificate pool from secret %q", certSecretName)

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(certSecret.Definition.Data["ca.crt"]) {
			return nil, fmt.Errorf("failed to append CA certificate to certificate pool from secret %q", certSecretName)
		}

		tlsConfig.RootCAs = caCertPool
	}

	return tlsConfig, nil
}
