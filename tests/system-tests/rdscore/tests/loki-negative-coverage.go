package rds_core_system_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterlogging"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/route"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/secret"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	tsparams "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const lokiPodSelector = "app.kubernetes.io/instance=logging-loki"

// The gateway probes below require dedicated reader tokens. They use the cluster's
// published default ingress certificate chain as their trust source. Skips are not
// conformance passes.
var _ = Describe("Loki negative and resilience checks", Label(tsparams.LabelLokiLogStorage), func() {
	Context("Log scope", Label("scope"), func() {
		It("Excludes application inputs from the local Loki pipeline", reportxml.ID("91417"), func() {
			clf, err := clusterlogging.PullClusterLogForwarder(APIClient,
				tsparams.CLFName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred())

			localOutputs := map[string]bool{}

			for _, output := range clf.Object.Spec.Outputs {
				if output.Type == "lokiStack" {
					localOutputs[output.Name] = true
				}
			}

			Expect(localOutputs).ToNot(BeEmpty(), "no local Loki output found")

			localPipelineFound := false

			for _, pipeline := range clf.Object.Spec.Pipelines {
				for _, output := range pipeline.OutputRefs {
					if !localOutputs[output] {
						continue
					}

					localPipelineFound = true

					Expect(pipeline.InputRefs).To(ConsistOf("audit", "infrastructure"),
						fmt.Sprintf("local pipeline %s has unexpected inputs", pipeline.Name))
				}
			}

			Expect(localPipelineFound).To(BeTrue(), "no pipeline sends audit/infrastructure to Loki")
		})
	})

	Context("Pod health and topology", Label("resilience"), func() {
		It("Detects new Loki container restarts during the observation window",
			reportxml.ID("91373"), func(ctx SpecContext) {
				before := lokiPodRestarts()

				// Observe rather than reject historical restarts. The interval can be
				// lengthened for a maintenance run, but does not replace TC19.
				interval := 30 * time.Second

				if value := os.Getenv("LOKI_TEST_RESTART_OBSERVATION"); value != "" {
					parsed, err := time.ParseDuration(value)
					Expect(err).ToNot(HaveOccurred(), "invalid restart observation interval")
					Expect(parsed).To(BeNumerically(">=", interval))
					Expect(parsed).To(BeNumerically("<=", 10*time.Minute))
					interval = parsed
				}

				timer := time.NewTimer(interval)
				defer timer.Stop()

				select {
				case <-timer.C:
				case <-ctx.Done():
					Fail(fmt.Sprintf("restart observation was interrupted: %v", ctx.Err()))
				}

				after := lokiPodRestarts()

				for name, count := range before {
					newCount, exists := after[name]
					Expect(exists).To(BeTrue(), fmt.Sprintf("Loki container %s disappeared", name))
					Expect(newCount).To(BeNumerically("<=", count),
						fmt.Sprintf("Loki container %s restarted during observation", name))
				}
			}, SpecTimeout(11*time.Minute))

		It("Requires zone spread when Loki workloads declare topology spread constraints",
			reportxml.ID("91434"), func() {
				pods := listLokiPods()

				for _, item := range pods {
					constraints := item.Object.Spec.TopologySpreadConstraints
					if len(constraints) == 0 {
						continue
					}

					zoneFound := false

					for _, constraint := range constraints {
						if constraint.TopologyKey == corev1.LabelTopologyZone {
							zoneFound = true
						}
					}

					Expect(zoneFound).To(BeTrue(),
						fmt.Sprintf("Loki pod %s has spread constraints without zone topology", item.Object.Name))
				}
			})

		It("Finds no recent Loki component rate-limit or ingestion errors",
			reportxml.ID("91391"), func() {
				// Avoid a generic 'error' match: startup messages can contain that
				// word without indicating an active ingestion failure.
				failure := regexp.MustCompile(`(?i)(\b429\b|rate.?limit(ed|ing)?|events? dropped|` +
					`ingest(ion)? failed|s3.*(access denied|timeout|unavailable))`)
				since := metav1.NewTime(time.Now().Add(-5 * time.Minute))

				for _, item := range listLokiPods() {
					for _, container := range item.Object.Spec.Containers {
						logs, err := item.GetLogsWithOptions(&corev1.PodLogOptions{
							Container: container.Name, SinceTime: &since,
						})
						Expect(err).ToNot(HaveOccurred(),
							fmt.Sprintf("cannot read recent %s/%s logs", item.Object.Name, container.Name))
						Expect(failure.Match(logs)).To(BeFalse(),
							fmt.Sprintf("%s/%s reported a recent ingestion or rate-limit failure; inspect private logs",
								item.Object.Name, container.Name))
					}
				}
			})
	})

	Context("Gateway access", Label("security"), func() {
		It("Rejects unauthenticated and unprivileged tenant queries",
			reportxml.ID("91423"), func() {
				client, endpoint := lokiGatewayClient()
				reader := requiredLokiEnv("LOKI_TEST_READER_TOKEN")
				unprivileged := requiredLokiEnv("LOKI_TEST_UNPRIVILEGED_TOKEN")

				for _, tenant := range []string{"infrastructure", "audit"} {
					path := "/api/logs/v1/" + tenant + "/loki/api/v1/query_range"
					params := map[string]string{"query": `{log_type="` + tenant + `"}`, "limit": "1"}
					code, payload := lokiRequest(client, endpoint, http.MethodGet, path, reader, nil, params)
					Expect(code).To(Equal(http.StatusOK), "authorized "+tenant+" query did not succeed")
					Expect(lokiQueryOK(payload)).To(BeTrue(), "authorized "+tenant+" query returned an unsuccessful result")

					for _, token := range []string{"", unprivileged} {
						code, _ = lokiRequest(client, endpoint, http.MethodGet, path, token, nil, params)
						Expect(code).To(BeElementOf(http.StatusUnauthorized, http.StatusForbidden),
							"gateway did not reject a "+tenant+" query without tenant read permission")
					}
				}
			})

		It("Rejects an unauthenticated Loki push", reportxml.ID("91424"), func() {
			if os.Getenv("LOKI_TEST_ALLOW_UNAUTH_PUSH") != "1" {
				Skip("requires an approved gateway write-security window")
			}

			client, endpoint := lokiGatewayClient()
			// One synthetic marker only; a failure may write it, which is why
			// this probe requires explicit approval.
			body, err := json.Marshal(map[string]any{"streams": []any{map[string]any{
				"stream": map[string]string{"job": "cnf14592-unauth-probe"},
				"values": [][]string{{strconv.FormatInt(time.Now().UnixNano(), 10), "cnf14592-auth-probe"}},
			}}})
			Expect(err).ToNot(HaveOccurred())

			code, _ := lokiRequest(client, endpoint, http.MethodPost,
				"/api/logs/v1/infrastructure/loki/api/v1/push", "", body, nil)
			Expect(code).To(BeElementOf(http.StatusUnauthorized, http.StatusForbidden),
				"gateway did not reject an unauthenticated write")
		})

		It("Excludes a confirmed application marker from the application tenant",
			reportxml.ID("91418"), func() {
				if os.Getenv("LOKI_TEST_APP_SOURCE_CONFIRMED") != "1" {
					Skip("requires an independently confirmed application log marker")
				}

				client, endpoint := lokiGatewayClient()
				reader := requiredLokiEnv("LOKI_TEST_APPLICATION_TOKEN")
				marker := requiredLokiEnv("LOKI_TEST_APP_MARKER")
				Expect(marker).To(MatchRegexp(`^[a-zA-Z0-9_-]+$`), "marker must be a non-sensitive identifier")

				code, payload := lokiRequest(client, endpoint, http.MethodGet,
					"/api/logs/v1/application/loki/api/v1/query_range", reader, nil,
					map[string]string{"query": `{log_type="application"} |= "` + marker + `"`, "limit": "1"})
				Expect(code).To(Equal(http.StatusOK), "application reader cannot verify exclusion")
				Expect(lokiQueryOK(payload)).To(BeTrue())
				Expect(lokiStreams(payload)).To(BeEmpty(), "application marker appeared in local Loki")
			})

		It("Handles a bounded large audit query without failing", reportxml.ID("91431"), func() {
			if os.Getenv("LOKI_TEST_LARGE_QUERY") != "1" {
				Skip("requires an approved large-query window and representative audit load")
			}

			client, endpoint := lokiGatewayClient()
			reader := requiredLokiEnv("LOKI_TEST_READER_TOKEN")
			end := time.Now()

			code, payload := lokiRequest(client, endpoint, http.MethodGet,
				"/api/logs/v1/audit/loki/api/v1/query_range", reader, nil,
				map[string]string{
					"query": `{log_type="audit"}`, "limit": "5000",
					"start": strconv.FormatInt(end.Add(-time.Hour).UnixNano(), 10),
					"end":   strconv.FormatInt(end.UnixNano(), 10),
				})
			Expect(code).To(Equal(http.StatusOK), "bounded audit query failed")
			Expect(lokiQueryOK(payload)).To(BeTrue(), "bounded audit query returned an unsuccessful result")
		})
	})
})

func listLokiPods() []*pod.Builder {
	pods, err := pod.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{LabelSelector: lokiPodSelector})
	Expect(err).ToNot(HaveOccurred(), "failed to list Loki pods")
	Expect(pods).ToNot(BeEmpty(), "no Loki pods found")

	return pods
}

func lokiPodRestarts() map[string]int32 {
	restarts := map[string]int32{}

	for _, item := range listLokiPods() {
		for _, status := range item.Object.Status.ContainerStatuses {
			key := item.Object.Name + "/" + status.Name
			restarts[key] = status.RestartCount
			Expect(status.Ready).To(BeTrue(), fmt.Sprintf("Loki container %s is not ready", key))
		}
	}

	Expect(restarts).ToNot(BeEmpty(), "no Loki container statuses found")

	return restarts
}

func requiredLokiEnv(name string) string {
	value := os.Getenv(name)
	if value == "" {
		Skip(name + " is not configured; no gateway conformance claim")
	}

	return value
}

func lokiGatewayClient() (*http.Client, *url.URL) {
	address := requiredLokiEnv("LOKI_TEST_ROUTE_URL")

	endpoint, err := url.Parse(address)
	if err != nil {
		Fail("LOKI_TEST_ROUTE_URL is invalid")

		return nil, nil
	}

	Expect(endpoint.Scheme).To(Equal("https"), "gateway probe requires HTTPS")
	Expect(endpoint.Host).ToNot(BeEmpty(), "gateway route host is empty")
	Expect(endpoint.User == nil).To(BeTrue(), "gateway URL must not contain credentials")
	Expect(endpoint.Port()).To(BeElementOf("", "443"), "gateway URL must use HTTPS port 443")
	Expect(endpoint.RawQuery == "").To(BeTrue(), "gateway URL must not contain query parameters")
	Expect(endpoint.Path == "").To(BeTrue(), "gateway URL must not contain a path")
	Expect(endpoint.Fragment == "").To(BeTrue(), "gateway URL must not contain a fragment")

	gatewayRoute, err := route.Pull(APIClient, tsparams.LokiStackName, tsparams.LoggingNamespace)
	Expect(err).ToNot(HaveOccurred(), "cannot verify Loki gateway route on target cluster")
	Expect(strings.EqualFold(endpoint.Hostname(), gatewayRoute.Object.Spec.Host)).To(BeTrue(),
		"gateway URL does not match the Loki route on the target cluster")

	pool := systemAndClusterIngressCAPool()

	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, endpoint
}

func systemAndClusterIngressCAPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	Expect(err).ToNot(HaveOccurred(), "cannot load system TLS roots")

	if pool == nil {
		pool = x509.NewCertPool()
	}

	ingressSecret, err := secret.Pull(APIClient, "router-certs-default", "openshift-ingress")
	Expect(err).ToNot(HaveOccurred(), "cannot read the cluster's default ingress certificate chain")

	chain, found := ingressSecret.Object.Data["tls.crt"]
	Expect(found).To(BeTrue(), "default ingress certificate Secret has no tls.crt data")

	remaining := bytes.TrimSpace(chain)
	certificateFound := false

	for len(remaining) > 0 {
		block, rest := pem.Decode(remaining)
		Expect(block).ToNot(BeNil(), "default ingress tls.crt contains invalid PEM data")

		remaining = bytes.TrimSpace(rest)

		if block.Type != "CERTIFICATE" {
			continue
		}

		certificate, err := x509.ParseCertificate(block.Bytes)
		Expect(err).ToNot(HaveOccurred(), "cannot parse a certificate from the default ingress chain")

		certificateFound = true

		if certificate.IsCA {
			pool.AddCert(certificate)
		}
	}

	Expect(certificateFound).To(BeTrue(), "default ingress certificate chain contains no certificates")

	return pool
}

func lokiRequest(client *http.Client, endpoint *url.URL, method, path, token string,
	body []byte, params map[string]string) (int, []byte) {
	requestURL := *endpoint
	requestURL.Path = path
	query := requestURL.Query()

	for name, value := range params {
		query.Set(name, value)
	}

	requestURL.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(context.Background(), method, requestURL.String(), bytes.NewReader(body))
	Expect(err).ToNot(HaveOccurred(), "cannot construct gateway request")

	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := client.Do(request)
	Expect(err).ToNot(HaveOccurred(), "gateway request failed; check route and trusted CA")

	defer response.Body.Close()

	result, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	Expect(err).ToNot(HaveOccurred(), "cannot read gateway response")

	return response.StatusCode, result
}

func lokiQueryOK(payload []byte) bool {
	var result struct {
		Status string `json:"status"`
	}

	return json.Unmarshal(payload, &result) == nil && result.Status == "success"
}

func lokiStreams(payload []byte) []json.RawMessage {
	var result struct {
		Data struct {
			Result []json.RawMessage `json:"result"`
		} `json:"data"`
	}

	if json.Unmarshal(payload, &result) != nil {
		return nil
	}

	return result.Data.Result
}
