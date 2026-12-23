package rdscorecommon

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"k8s.io/klog/v2"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
)

// The log-continuity consumer is deployed by the test itself and runs inside
// the cluster: the container's own command continuously consumes the Kafka
// topic, discovers the partitions by itself and keeps only marker records.
// The full cluster log stream therefore never crosses the pod or exec
// boundary. Matching marker records are printed to the container log, which
// the test reads through the Kubernetes log API - a path without a
// pseudo-terminal, so records of any size survive intact. BusyBox utilities
// are assumed: awk is used for the marker filter because BusyBox grep lacks
// --line-buffered, and the fflush call flushes every marker line immediately.
const (
	// networkOutageConsumerPrefix is the name prefix of the consumer pod.
	networkOutageConsumerPrefix = "log-continuity-consumer"

	// networkOutageStreamStartedLine is printed to the container log when a
	// reader receives its first record. Since the topic carries a continuous
	// stream, this proves the reader is connected and its end offset is
	// resolved before any markers are generated.
	networkOutageStreamStartedLine = "LOGCONTINUITY-STREAM-STARTED"

	// defaultNetworkOutageConsumerImage carries the kcat binary and a POSIX
	// shell with BusyBox utilities. It is used when neither the
	// ECO_RDSCORE_KCAT_CONSUMER_IMAGE environment variable nor the
	// rdscore_kcat_consumer_image configuration key is set.
	defaultNetworkOutageConsumerImage = "quay-registry.apps.blueprint-cwl.nokia-stamp705.bos2.lab/" +
		"nokiacoreslcm/ocp-edge-qe/kcat:latest"
)

// networkOutageConsumerImageOrDefault returns the image used for the
// in-cluster Kafka consumer.
func networkOutageConsumerImageOrDefault() string {
	if RDSCoreConfig != nil && strings.TrimSpace(RDSCoreConfig.KcatConsumerImage) != "" {
		return strings.TrimSpace(RDSCoreConfig.KcatConsumerImage)
	}

	return defaultNetworkOutageConsumerImage
}

// networkOutageConsumerScript returns the fixed container command of the
// consumer pod: one continuous kcat reader per topic partition, each filtered
// by awk so only compact marker signatures of this run are printed to the
// container log. The broker, topic and run ID arrive as quoted positional
// parameters - never interpolated into the program - so endpoint values
// cannot alter the shell or awk parsing.
// Printing signatures instead of the full records keeps the container log far
// below the kubelet rotation threshold for the whole test - a rotated log
// would silently drop the earliest markers and break the verification - and
// it also breaks the echo loop in which the consumer's own output is
// re-collected as an infrastructure record.
// Audit signatures carry the verb ("A create <name>" / "A delete <name>") so
// reconciliation can detect a stream that drops one half of a create+delete
// pair; infrastructure signatures carry the marker text as written by the
// generator pods, which includes the emitting pod and therefore preserves
// the identity of every marker.
// Each reader announces itself with its partition ID when it delivers its
// first record, proving it connected and resolved its end offset; markers
// are only generated after every reader is verified running, so each marker
// record is read exactly once.
func networkOutageConsumerScript() string {
	return fmt.Sprintf(`[ "$#" -eq 3 ] || { echo "usage: consumer broker topic runid"; exit 1; }
for p in $(kcat -b "$1" -L -t "$2" | grep -o 'partition [0-9]*,' | grep -oE '[0-9]+'); do
	kcat -b "$1" -C -t "$2" -p "$p" -o end -q |
		awk -v part="$p" -v rid="$3" 'NR==1 { print "%s part=" part; fflush() }
			index($0, "LOGCONTINUITY " rid " infra") > 0 {
				if (match($0, "LOGCONTINUITY " rid " infra [^\"]*")) {
					m = substr($0, RSTART, RLENGTH); sub("LOGCONTINUITY " rid " infra *", "", m)
					print "I " m; fflush() } }
			index($0, "logcontinuity-" rid "-") > 0 {
				if (match($0, /"verb":"[a-z]+"/)) {
					verb = substr($0, RSTART+8, RLENGTH-9)
					if (match($0, "logcontinuity-" rid "-[a-z]+-[0-9]+")) {
						print "A " verb " " substr($0, RSTART, RLENGTH); fflush() } } }' &
done
while :; do wait; sleep 5; done`, networkOutageStreamStartedLine)
}

// networkOutageValidateKafkaEndpoint rejects broker and topic values the
// reader script does not support. The values are passed as quoted positional
// parameters; the validation is defense in depth against endpoint strings
// that could still alter the shell program.
func networkOutageValidateKafkaEndpoint(kafkaHost, kafkaTopic string) {
	Expect(kafkaHost).To(MatchRegexp(`^[a-zA-Z0-9.\[\]:-]+$`),
		fmt.Sprintf("Unsupported Kafka broker endpoint %q", kafkaHost))
	Expect(kafkaTopic).To(MatchRegexp(`^[a-zA-Z0-9._-]+$`),
		fmt.Sprintf("Unsupported Kafka topic name %q", kafkaTopic))
}

// deployNetworkOutageConsumer deploys the consumer pod with its continuous
// marker stream running as the main container command.
func deployNetworkOutageConsumer(runID, kafkaHost, kafkaTopic string) *pod.Builder {
	networkOutageValidateKafkaEndpoint(kafkaHost, kafkaTopic)

	podName := fmt.Sprintf("%s-%s", networkOutageConsumerPrefix, runID)
	consumerPod := pod.NewBuilder(
		APIClient, podName, logContinuityNamespace, networkOutageConsumerImageOrDefault()).
		RedefineDefaultCMD([]string{"/bin/sh", "-c", networkOutageConsumerScript(),
			"consumer", kafkaHost, kafkaTopic, runID})

	consumerPod, err := consumerPod.Create()
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to create the log-continuity consumer pod: %v", err))

	// Register the cleanup immediately after creation so the pod is removed
	// even when the readiness wait below fails.
	DeferCleanup(func() {
		By("Removing the in-cluster Kafka marker consumer")

		_, err := consumerPod.DeleteAndWait(2 * time.Minute)
		Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to delete the consumer pod: %v", err))
	})

	err = consumerPod.WaitUntilRunning(3 * time.Minute)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
		"Log-continuity consumer pod did not reach the Running state: %v", err))

	// The pod phase flips to Running before the container itself is started,
	// so log reads must wait for the Ready condition to avoid a race with the
	// container runtime.
	err = consumerPod.WaitUntilReady(2 * time.Minute)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
		"Log-continuity consumer pod did not become ready: %v", err))

	// The stream depends on these tools being present in the image.
	toolsCheck, err := consumerPod.ExecCommand([]string{
		"/bin/sh", "-c", "command -v kcat && command -v grep && command -v awk",
	}, consumerPod.Object.Spec.Containers[0].Name)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
		"Consumer image %q must provide kcat, grep and awk: %s",
		networkOutageConsumerImageOrDefault(), toolsCheck.String()))

	// Fail fast when the broker is unreachable or kcat rejects the offset
	// syntax used by the stream, instead of timing out in the verification.
	probe, probeErr := consumerPod.ExecCommand([]string{
		"/bin/sh", "-c",
		"timeout 30 kcat -b \"$1\" -C -t \"$2\" -o end -e -q >/dev/null; rc=$?; echo rc=$rc",
		"probe", kafkaHost, kafkaTopic,
	}, consumerPod.Object.Spec.Containers[0].Name)
	Expect(probeErr).ToNot(HaveOccurred(), fmt.Sprintf(
		"Failed to probe Kafka consumption: %v", probeErr))
	Expect(strings.TrimSpace(probe.String())).To(Equal("rc=0"), fmt.Sprintf(
		"Kafka probe failed for topic %q: is the broker reachable from the consumer pod? %s",
		kafkaTopic, probe.String()))

	// The outage policy blocks a single broker IP: skip topologies where that
	// would not interrupt forwarding (multi-broker, or a broker advertising
	// an address different from the configured endpoint).
	ensureNetworkOutageBrokerTopology(consumerPod, kafkaHost, kafkaTopic)

	// Discover the partitions and require a start line from every reader: a
	// reader that has not delivered its first record has not resolved its end
	// offset yet, and markers generated before that would be missed.
	partitions, partsErr := consumerPod.ExecCommand([]string{
		"/bin/sh", "-c", "kcat -b \"$1\" -L -t \"$2\" | grep -o 'partition [0-9]*,' | grep -oE '[0-9]+'",
		"partitions", kafkaHost, kafkaTopic,
	}, consumerPod.Object.Spec.Containers[0].Name)
	Expect(partsErr).ToNot(HaveOccurred(), fmt.Sprintf("Failed to list topic partitions: %v", partsErr))

	partitionIDs := strings.Fields(partitions.String())
	Expect(partitionIDs).ToNot(BeEmpty(), "the Kafka topic reports no partitions")

	// The announcement of partition 10 must not satisfy partition 1: compare
	// complete lines instead of substrings.
	Eventually(func() bool {
		logs, logsErr := consumerPod.GetFullLog(consumerPod.Object.Spec.Containers[0].Name)
		if logsErr != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Failed to read consumer logs: %v", logsErr)

			return false
		}

		announced := make(map[string]struct{})
		for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
			announced[line] = struct{}{}
		}

		for _, partition := range partitionIDs {
			want := fmt.Sprintf("%s part=%s", networkOutageStreamStartedLine, partition)
			if _, found := announced[want]; !found {
				return false
			}
		}

		return true
	}).WithPolling(time.Second).WithTimeout(30*time.Second).Should(BeTrue(),
		"the marker stream did not start on every partition")

	return consumerPod
}

// ensureNetworkOutageBrokerTopology skips topologies the outage policy cannot
// interrupt: in a multi-broker Kafka the collectors could keep publishing
// through the remaining brokers, and even a single broker is not enough when
// it ADVERTISES an address different from the configured endpoint (proxy,
// load balancer) - the collectors publish to the advertised address while
// the policy blocks only the configured one.
func ensureNetworkOutageBrokerTopology(consumerPod *pod.Builder, kafkaHost, kafkaTopic string) {
	brokerCount, brokerErr := consumerPod.ExecCommand([]string{
		"/bin/sh", "-c", "kcat -b \"$1\" -L -t \"$2\" | grep -c 'broker [0-9]* at'",
		"brokers", kafkaHost, kafkaTopic,
	}, consumerPod.Object.Spec.Containers[0].Name)
	Expect(brokerErr).ToNot(HaveOccurred(), fmt.Sprintf("Failed to query Kafka metadata: %v", brokerErr))

	brokers, convErr := strconv.Atoi(strings.TrimSpace(brokerCount.String()))
	Expect(convErr).ToNot(HaveOccurred(), fmt.Sprintf("Invalid broker count %q", brokerCount.String()))

	if brokers > 1 {
		Skip(fmt.Sprintf(
			"The Kafka topic is served by %d brokers; the network-outage scenario requires a dedicated single-broker endpoint",
			brokers))
	}

	advertised, advertisedErr := consumerPod.ExecCommand([]string{
		"/bin/sh", "-c", "kcat -b \"$1\" -L -t \"$2\" | grep -o 'broker [0-9]* at .*' | head -1",
		"advertised", kafkaHost, kafkaTopic,
	}, consumerPod.Object.Spec.Containers[0].Name)
	Expect(advertisedErr).ToNot(HaveOccurred(), fmt.Sprintf("Failed to query the advertised broker: %v", advertisedErr))

	advertisedLine := strings.TrimSpace(advertised.String())
	advertisedHost := networkOutageAdvertisedHost(advertisedLine)

	if advertisedHost == "" || !networkOutageSameBrokerHost(kafkaHost, advertisedHost) {
		Skip(fmt.Sprintf(
			"The Kafka broker advertises %q (%s) while the configured endpoint is %q; the network-outage "+
				"scenario requires the advertised broker address to match the endpoint it blocks",
			advertisedLine, advertisedHost, kafkaHost))
	}
}

// networkOutageAdvertisedHost extracts the broker host from a kcat -L
// "broker <id> at <host:port>" line. The line has no bracketed IPv6 literals,
// so the host is everything before the final port separator.
func networkOutageAdvertisedHost(advertisedLine string) string {
	atIdx := strings.Index(advertisedLine, " at ")
	if atIdx < 0 {
		return ""
	}

	rest := advertisedLine[atIdx+len(" at "):]
	portIdx := strings.LastIndex(rest, ":")

	if portIdx < 0 {
		return ""
	}

	return strings.Trim(rest[:portIdx], "[]")
}

// networkOutageSameBrokerHost reports whether the configured endpoint and the
// advertised broker address resolve to the same host.
func networkOutageSameBrokerHost(kafkaHost, advertisedHost string) bool {
	configuredHost, _, err := net.SplitHostPort(kafkaHost)
	if err != nil {
		return false
	}

	configuredIP := net.ParseIP(strings.Trim(configuredHost, "[]"))
	advertisedIP := net.ParseIP(strings.Trim(advertisedHost, "[]"))

	return configuredIP != nil && advertisedIP != nil && configuredIP.Equal(advertisedIP)
}

// networkOutageCollectedMarker is the compact signature of one marker record
// that the continuous stream printed to the consumer container log.
type networkOutageCollectedMarker struct {
	// Kind is "audit" for audit markers or "infrastructure" for
	// infrastructure markers.
	Kind string

	// Name is the marker identity: the ConfigMap name for audit markers and
	// the marker text for infrastructure markers.
	Name string
}

// readNetworkOutageConsumedMarkers returns every marker signature that the
// continuous stream collected so far. The container log is read through the
// Kubernetes log API; the stream prints compact signatures instead of full
// records so the log stays far below the kubelet rotation threshold and no
// collected marker is lost to rotation.
func readNetworkOutageConsumedMarkers(consumerPod *pod.Builder) ([]networkOutageCollectedMarker, error) {
	logs, err := consumerPod.GetFullLog(consumerPod.Object.Spec.Containers[0].Name)
	if err != nil {
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Failed to read the consumer log: %v", err)

		return nil, err
	}

	var markers []networkOutageCollectedMarker

	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		switch {
		case strings.HasPrefix(line, "A "):
			markers = append(markers, networkOutageCollectedMarker{
				Kind: "audit", Name: strings.TrimSpace(line[2:]),
			})
		case strings.HasPrefix(line, "I "):
			markers = append(markers, networkOutageCollectedMarker{
				Kind: "infrastructure", Name: strings.TrimSpace(line[2:]),
			})
		}
	}

	return markers, nil
}
