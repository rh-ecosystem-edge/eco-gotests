package rdscorecommon

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	observabilityv1 "github.com/openshift/cluster-logging-operator/api/observability/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterlogging"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/internal/apiobjectshelper"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
)

// TC2 marker generation settings. These are initial defaults for the manual test
// and should be adjusted if the CLO FT owners agree on a different rate/window.
const (
	logContinuityNamespace   = "default"
	logContinuityInfraPrefix = "LOGCONTINUITY"
	logContinuityCMPrefix    = "logcontinuity"

	// The marker generators run a shell loop, so the image must provide a
	// shell. Common kcat images are minimal/scratch without one.
	logContinuityMarkerImage = "registry.access.redhat.com/ubi9/ubi-minimal:latest"

	logContinuityPreWindow  = 20 * time.Second
	logContinuityOutage     = 60 * time.Second
	logContinuityPostWindow = 20 * time.Second
	logContinuityMarkerRate = 1 * time.Second
)

// retrieveKafkaEndpoint returns the broker host and topic configured for the
// Kafka output used by a pipeline that forwards both audit and infrastructure logs.
func retrieveKafkaEndpoint() (host, topic string) {
	By("Ensuring the Cluster Logging Operator is deployed")

	err := apiobjectshelper.VerifyNamespaceExists(APIClient, rdscoreparams.CLONamespace, time.Second)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to pull namespace %q: %v",
		rdscoreparams.CLONamespace, err))

	clusterLogForwarder, err := clusterlogging.PullClusterLogForwarder(
		APIClient, rdscoreparams.CLOInstanceName, rdscoreparams.CLONamespace)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
		"Failed to retrieve ClusterLogForwarder %s from namespace %q: %v",
		rdscoreparams.CLOInstanceName, rdscoreparams.CLONamespace, err))

	readyConditionFound := false
	ready := false

	for _, condition := range clusterLogForwarder.Object.Status.Conditions {
		if condition.Type == "Ready" {
			readyConditionFound = true
			ready = condition.Status == "True"

			break
		}
	}

	Expect(readyConditionFound).To(BeTrue(), "ClusterLogForwarder has no Ready condition")
	Expect(ready).To(BeTrue(), "ClusterLogForwarder is not Ready")

	var kafkaOutputName string

	// Select the Kafka output through its pipeline: the first Kafka output in
	// the list may belong to a pipeline that does not forward audit logs.
	pipelineFound := false

	for _, pipeline := range clusterLogForwarder.Object.Spec.Pipelines {
		hasAudit := false
		hasInfrastructure := false

		for _, inputRef := range pipeline.InputRefs {
			hasAudit = hasAudit || inputRef == "audit"
			hasInfrastructure = hasInfrastructure || inputRef == "infrastructure"
		}

		if !hasAudit || !hasInfrastructure {
			continue
		}

		for _, outputRef := range pipeline.OutputRefs {
			for _, output := range clusterLogForwarder.Object.Spec.Outputs {
				if output.Name != outputRef || output.Type != "kafka" {
					continue
				}

				host, topic = kafkaOutputEndpoint(output)
				kafkaOutputName = output.Name

				break
			}

			if kafkaOutputName != "" {
				break
			}
		}

		if kafkaOutputName != "" {
			pipelineFound = true

			break
		}
	}

	Expect(pipelineFound).To(BeTrue(), "no CLF pipeline sends both audit and infrastructure logs to Kafka")
	Expect(host).ToNot(BeEmpty(), "the Kafka output does not declare a broker endpoint")
	Expect(topic).ToNot(BeEmpty(), "the Kafka output does not declare a topic")

	return host, topic
}

// kafkaOutputEndpoint resolves the broker endpoint and topic of a Kafka
// output. The endpoint comes from the first entry of the brokers list and
// falls back to the URL when no brokers are configured; the topic comes from
// the dedicated field or from the URL path.
func kafkaOutputEndpoint(output observabilityv1.OutputSpec) (host, topic string) {
	endpoint := output.Kafka.URL

	if len(output.Kafka.Brokers) > 0 {
		endpoint = string(output.Kafka.Brokers[0])
	}

	parsedURL, parseErr := url.Parse(endpoint)
	Expect(parseErr).ToNot(HaveOccurred(), fmt.Sprintf("Invalid Kafka output endpoint %q: %v", endpoint, parseErr))

	host = parsedURL.Host
	if host == "" {
		// Older ClusterLogForwarders may carry a bare host:port without a scheme.
		host = endpoint
	}

	topic = output.Kafka.Topic
	if topic == "" {
		topic = strings.TrimPrefix(parsedURL.Path, "/")
	}

	return host, topic
}

// parseInfraMarkers extracts unique marker IDs from infrastructure log messages.
// The marker ID follows "<prefix> <runID> infra ", for example "during 7".
func parseInfraMarkers(text, runID string) map[string]struct{} {
	prefix := fmt.Sprintf("%s %s infra ", logContinuityInfraPrefix, runID)
	markers := make(map[string]struct{})

	for _, line := range strings.Split(text, "\n") {
		idx := strings.Index(line, prefix)
		if idx < 0 {
			continue
		}

		if marker := strings.TrimSpace(line[idx+len(prefix):]); marker != "" {
			markers[marker] = struct{}{}
		}
	}

	return markers
}

func countMissingStr(expected, observed map[string]struct{}) int {
	missing := 0

	for key := range expected {
		if _, found := observed[key]; !found {
			missing++
		}
	}

	return missing
}
