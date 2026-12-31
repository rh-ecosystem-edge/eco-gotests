package rdscorecommon

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	observabilityv1 "github.com/openshift/cluster-logging-operator/api/observability/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterlogging"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	. "github.com/onsi/ginkgo/v2"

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
// Kafka output used by a pipeline that forwards both audit and infrastructure
// logs. The scenario requires a cluster that forwards logs to Kafka; when the
// forwarding stack is not deployed or not configured for Kafka the spec is
// skipped with a clear reason rather than failed, because its absence is an
// environment property, not a defect this test is meant to catch. A
// ClusterLogForwarder that exists but never reaches Ready is a real defect,
// so that case fails the spec.
func retrieveKafkaEndpoint() (host, topic string) {
	By("Ensuring the Cluster Logging Operator is deployed")

	// Distinguish "namespace absent" (the cluster does not forward logs to
	// Kafka - skip) from a lookup failure such as an authorization or
	// transport error (a real problem - fail), instead of treating every
	// error as a missing prerequisite.
	if _, err := namespace.Pull(APIClient, rdscoreparams.CLONamespace); err != nil {
		if apierrors.IsNotFound(err) {
			Skip(fmt.Sprintf("Cluster Logging namespace %q is not present; "+
				"the cluster does not forward logs to Kafka", rdscoreparams.CLONamespace))
		}

		Fail(fmt.Sprintf("Failed to check for the Cluster Logging namespace %q: %v",
			rdscoreparams.CLONamespace, err))
	}

	clusterLogForwarder, err := clusterlogging.PullClusterLogForwarder(
		APIClient, rdscoreparams.CLOInstanceName, rdscoreparams.CLONamespace)
	if err != nil {
		// A missing ClusterLogForwarder means the cluster does not forward
		// logs to Kafka - skip. Any other lookup failure is a real problem.
		if apierrors.IsNotFound(err) {
			Skip(fmt.Sprintf("No ClusterLogForwarder %s in namespace %q; "+
				"the cluster does not forward logs to Kafka",
				rdscoreparams.CLOInstanceName, rdscoreparams.CLONamespace))
		}

		Fail(fmt.Sprintf("Failed to retrieve ClusterLogForwarder %s from namespace %q: %v",
			rdscoreparams.CLOInstanceName, rdscoreparams.CLONamespace, err))
	}

	readyConditionFound := false
	ready := false

	for _, condition := range clusterLogForwarder.Object.Status.Conditions {
		if condition.Type == "Ready" {
			readyConditionFound = true
			ready = condition.Status == "True"

			break
		}
	}

	// A deployed forwarder that never reaches Ready is a real defect - a
	// broken forwarding pipeline can silently lose logs. Fail rather than
	// skip, so a misconfigured cluster cannot pass unnoticed.
	if !readyConditionFound || !ready {
		Fail(fmt.Sprintf("ClusterLogForwarder %s in namespace %q exists but is not Ready; "+
			"the cluster is not forwarding logs", rdscoreparams.CLOInstanceName, rdscoreparams.CLONamespace))
	}

	kafkaOutputName, host, topic := selectKafkaOutputForAuditInfra(clusterLogForwarder)

	if kafkaOutputName == "" {
		Skip("No ClusterLogForwarder pipeline forwards both audit and infrastructure logs to Kafka; " +
			"the scenario does not apply to this cluster")
	}

	if host == "" || topic == "" {
		Skip(fmt.Sprintf("The Kafka output %q does not declare both a broker endpoint and a topic; "+
			"the scenario does not apply to this cluster", kafkaOutputName))
	}

	return host, topic
}

// selectKafkaOutputForAuditInfra returns the name, broker host and topic of the
// first Kafka output referenced by a pipeline that forwards both audit and
// infrastructure logs. It returns an empty name when no such output exists; the
// first Kafka output in the list may belong to a pipeline that does not forward
// audit logs, so selection goes through the pipeline rather than by position.
func selectKafkaOutputForAuditInfra(
	clusterLogForwarder *clusterlogging.ClusterLogForwarderBuilder,
) (name, host, topic string) {
	for _, pipeline := range clusterLogForwarder.Object.Spec.Pipelines {
		if !pipelineForwardsAuditAndInfra(pipeline) {
			continue
		}

		for _, outputRef := range pipeline.OutputRefs {
			for _, output := range clusterLogForwarder.Object.Spec.Outputs {
				if output.Name != outputRef || output.Type != "kafka" {
					continue
				}

				host, topic = kafkaOutputEndpoint(output)

				return output.Name, host, topic
			}
		}
	}

	return "", "", ""
}

// pipelineForwardsAuditAndInfra reports whether the pipeline consumes both the
// audit and infrastructure inputs.
func pipelineForwardsAuditAndInfra(pipeline observabilityv1.PipelineSpec) bool {
	hasAudit := false
	hasInfrastructure := false

	for _, inputRef := range pipeline.InputRefs {
		hasAudit = hasAudit || inputRef == "audit"
		hasInfrastructure = hasInfrastructure || inputRef == "infrastructure"
	}

	return hasAudit && hasInfrastructure
}

// kafkaOutputEndpoint resolves the broker endpoint and topic of a Kafka
// output. The endpoint comes from the first entry of the brokers list and
// falls back to the URL when no brokers are configured; the topic comes from
// the dedicated field or from the URL path. A malformed endpoint skips the
// scenario rather than failing it, since it reflects the cluster's log
// configuration rather than a defect under test.
func kafkaOutputEndpoint(output observabilityv1.OutputSpec) (host, topic string) {
	endpoint := output.Kafka.URL

	if len(output.Kafka.Brokers) > 0 {
		endpoint = string(output.Kafka.Brokers[0])
	}

	parsedURL, parseErr := url.Parse(endpoint)
	if parseErr != nil {
		Skip(fmt.Sprintf("The Kafka output endpoint %q is not a valid URL; "+
			"the scenario does not apply to this cluster: %v", endpoint, parseErr))
	}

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
