package rdscorecommon

import (
	"fmt"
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

// networkOutageConsumerScript builds the container command of the consumer
// pod: one continuous kcat reader per topic partition, each filtered by awk
// so only compact marker signatures of this run are printed to the container
// log. Printing signatures instead of the full records keeps the container
// log far below the kubelet rotation threshold for the whole test - a
// rotated log would silently drop the earliest markers and break the
// verification - and it also breaks the echo loop in which the consumer's
// own output is re-collected as an infrastructure record.
// Audit signatures carry the verb ("A create <name>" / "A delete <name>") so
// reconciliation can detect a stream that drops one half of a create+delete
// pair; infrastructure signatures carry the marker text as written by the
// generator pods, which includes the emitting host and therefore preserves
// the identity of every marker.
// The readers start at the current end of every partition; markers are only
// generated after the consumer stream is verified to be running, so each
// marker record is read exactly once.
func networkOutageConsumerScript(kafkaHost, kafkaTopic, runID string) string {
	return fmt.Sprintf(
		"for p in $(kcat -b '%[1]s' -L -t '%[2]s' | grep -o 'partition [0-9]*,' | grep -oE '[0-9]+'); do "+
			"kcat -b '%[1]s' -C -t '%[2]s' -p \"$p\" -o end -q | "+
			"awk 'NR==1 { print \"%[7]s\"; fflush() } "+
			"/%[3]s %[4]s infra/ { "+
			"if (match($0, /%[3]s %[4]s infra [^\\\"]*/)) { "+
			"m = substr($0, RSTART, RLENGTH); sub(/%[3]s %[4]s infra */, \"\", m); "+
			"print \"I \" m; fflush() } } "+
			"/%[5]s-%[6]s-[a-z]+-[0-9]+/ { "+
			"if (match($0, /\\\"verb\\\":\\\"[a-z]+\\\"/)) { "+
			"verb = substr($0, RSTART+8, RLENGTH-9); "+
			"if (match($0, /%[5]s-%[6]s-[a-z]+-[0-9]+/)) { "+
			"print \"A \" verb \" \" substr($0, RSTART, RLENGTH); fflush() } } }' & "+
			"done; while :; do wait; sleep 5; done",
		kafkaHost, kafkaTopic,
		logContinuityInfraPrefix, runID,
		logContinuityCMPrefix, runID,
		networkOutageStreamStartedLine)
}

// deployNetworkOutageConsumer deploys the consumer pod with its continuous
// marker stream running as the main container command.
//

func deployNetworkOutageConsumer(runID, kafkaHost, kafkaTopic string) *pod.Builder {
	podName := fmt.Sprintf("%s-%s", networkOutageConsumerPrefix, runID)
	consumerPod := pod.NewBuilder(
		APIClient, podName, logContinuityNamespace, networkOutageConsumerImageOrDefault()).
		RedefineDefaultCMD([]string{"/bin/sh", "-c", networkOutageConsumerScript(kafkaHost, kafkaTopic, runID)})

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
		"/bin/sh", "-c", fmt.Sprintf(
			"timeout 30 kcat -b '%s' -C -t '%s' -o end -e -q >/dev/null; rc=$?; echo rc=$rc",
			kafkaHost, kafkaTopic),
	}, consumerPod.Object.Spec.Containers[0].Name)
	Expect(probeErr).ToNot(HaveOccurred(), fmt.Sprintf(
		"Failed to probe Kafka consumption: %v", probeErr))
	Expect(strings.TrimSpace(probe.String())).To(Equal("rc=0"), fmt.Sprintf(
		"Kafka probe failed for topic %q: is the broker reachable from the consumer pod? %s",
		kafkaTopic, probe.String()))

	// The stream announces itself in the container log as soon as a reader
	// delivers its first record - proving the reader connected and resolved
	// its end offset - so its absence means the stream failed.
	Eventually(func() bool {
		logs, logsErr := consumerPod.GetFullLog(consumerPod.Object.Spec.Containers[0].Name)
		if logsErr != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Failed to read consumer logs: %v", logsErr)

			return false
		}

		return strings.Contains(logs, networkOutageStreamStartedLine)
	}).WithPolling(time.Second).WithTimeout(15*time.Second).Should(BeTrue(),
		"the marker stream did not start")

	return consumerPod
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
