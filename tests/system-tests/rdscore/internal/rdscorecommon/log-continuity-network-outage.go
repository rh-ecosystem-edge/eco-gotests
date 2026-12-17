package rdscorecommon

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/daemonset"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apimachinerytypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
)

const (
	networkOutageMarkerDeployment = "log-continuity-network-marker"
	networkOutagePhaseFile        = "/tmp/log-continuity-phase"
	collectorDaemonSetName        = rdscoreparams.CLOInstanceName
	collectorNamespace            = rdscoreparams.CLONamespace

	// Leave a short safety margin for automatic removal if the test process stalls.
	networkOutagePolicySafetyMargin = 15 * time.Second
	networkOutagePollingInterval    = 15 * time.Second

	// Restoration deletes the outage policy, retrying transient API errors.
	networkOutageRestoreTimeout       = 2 * time.Minute
	networkOutageRestoreRetryInterval = 5 * time.Second

	// Outage policies older than this threshold are leftovers from crashed
	// runs: a live run restores its policy well inside the threshold.
	networkOutageStalePolicyAge = 10 * time.Minute

	// A stalled expiry job (unschedulable pod, image pull failure) must
	// reach a terminal state for its TTL to start running, so it gets an
	// active deadline.
	networkOutageExpiryJobDeadline = 3 * time.Minute

	// End offsets may grow by this much per outage poll without failing the
	// broker-side outage check: the growth absorbs records that were in
	// flight when the policy was installed, while a real forwarding leak
	// grows the offsets by orders of magnitude more.
	networkOutageEndOffsetTolerance = int64(1024)
)

const (
	// networkOutagePolicyLabel marks the temporary outage policy as owned by
	// the log-continuity scenario, so the stale sweep never touches policies
	// created by other tests.
	networkOutagePolicyLabel = "cnf-24983.test/component"
	// networkOutagePolicyLabelValue is the value of networkOutagePolicyLabel.
	networkOutagePolicyLabelValue = "kafka-outage"
	// networkOutagePolicyNamePrefix is the name prefix of outage policies.
	networkOutagePolicyNamePrefix = "log-continuity-outage-"
)

type networkOutageAuditGenerator struct {
	runID   string
	mu      sync.Mutex
	phase   string
	created []string
	stopCh  chan struct{}
	doneCh  chan struct{}
	stop    sync.Once
}

// VerifyLogContinuityAcrossNetworkOutage verifies audit and infrastructure log
// continuity across a one-minute Kafka forwarding outage (CNF-24983 TC2).
//
//nolint:funlen
func VerifyLogContinuityAcrossNetworkOutage() {
	runID := fmt.Sprintf("%d", time.Now().UnixNano())
	By(fmt.Sprintf("Starting log-continuity run %s (network-outage scenario)", runID))

	// Leftover policies from crashed runs block collector egress and would
	// fail the baseline before the test reaches its own policy handling.
	By("Removing stale outage policies from previous crashed runs")
	removeStaleKafkaOutageNetworkPolicies()

	kafkaHost, kafkaTopic := retrieveKafkaEndpoint()

	By("Deploying the in-cluster Kafka marker consumer with its continuous marker stream")

	consumerPod := deployNetworkOutageConsumer(runID, kafkaHost, kafkaTopic)

	By("Starting the infrastructure marker generator (one DaemonSet pod per node)")

	markerDaemonSet := startNetworkOutageInfraMarkerGenerator(runID)

	By("Starting the audit marker generator")

	auditGenerator := startNetworkOutageAuditMarkerGenerator(runID)

	DeferCleanup(func() {
		By("Stopping the audit marker generator and deleting its ConfigMaps")
		auditGenerator.stopAndWait()
		auditGenerator.cleanup()
	})

	// The expected infrastructure set is the union of everything collected
	// throughout the run, so a generator pod that is replaced or restarted
	// mid-run cannot erase markers it already emitted.
	expectedInfra := make(map[string]struct{})
	seenPodIdentities := make(map[string]networkOutageMarkerPodIdentity)

	collectInfra := func() {
		collected, identities := collectNetworkOutageInfraMarkers(runID, markerDaemonSet)

		for name, identity := range identities {
			if previous, found := seenPodIdentities[name]; found {
				Expect(identity.uid).To(Equal(previous.uid), fmt.Sprintf(
					"Marker pod %s was replaced during the run; markers emitted before the replacement cannot be reconstructed",
					name))
				Expect(identity.restarts).To(Equal(previous.restarts), fmt.Sprintf(
					"Marker pod %s restarted during the run; markers emitted before the restart cannot be reconstructed",
					name))
			}

			seenPodIdentities[name] = identity
		}

		for name := range seenPodIdentities {
			if _, found := identities[name]; !found {
				Fail(fmt.Sprintf(
					"Marker pod %s disappeared during the run; its expected markers cannot be reconstructed", name))
			}
		}

		for marker := range collected {
			expectedInfra[marker] = struct{}{}
		}
	}

	By("Generating baseline audit and infrastructure markers")
	time.Sleep(logContinuityPreWindow)

	collectInfra()

	beforeAudit := networkOutageAuditMarkersForPhase(auditGenerator, runID, "before")
	beforeInfra := networkOutageInfraMarkersForPhase(expectedInfra, "before")

	Expect(len(beforeAudit)).To(BeNumerically(">", 0), "no baseline audit markers were generated")
	Expect(len(beforeInfra)).To(BeNumerically(">", 0), "no baseline infrastructure markers were generated")
	verifyNetworkOutageMarkersPresent(consumerPod, runID, beforeAudit, beforeInfra, "baseline")

	By("Installing a temporary NetworkPolicy that blocks CLO collector traffic to the dedicated Kafka broker")

	restorePolicy := createKafkaOutageNetworkPolicy(kafkaHost, logContinuityOutage, runID)

	// Start the measured window immediately. If any marker reaches Kafka while
	// the outage policy is active, the test fails and its cleanup removes the policy.
	outageStarted := time.Now()

	setNetworkOutageInfraPhase("during", markerDaemonSet)
	auditGenerator.setPhase("during")

	// Broker-side evidence for the outage: the partition end offsets are
	// queried through the consumer pod, which the outage policy does not
	// select, and must stay flat while the policy is active. Consumer lag
	// could otherwise hide markers even while collectors keep publishing.
	lastEndOffsets, offsetsErr := networkOutagePartitionEndOffsets(consumerPod, kafkaHost, kafkaTopic)
	Expect(offsetsErr).ToNot(HaveOccurred(), fmt.Sprintf(
		"Failed to query the partition end offsets at the start of the outage: %v", offsetsErr))

	By("Checking that the Kafka route stays blocked during the one-minute outage")

	// Poll the whole outage window, including its final interval, so a marker
	// that leaks to Kafka late in the window still fails this check.
	checks := int(logContinuityOutage / networkOutagePollingInterval)
	for check := 1; check <= checks; check++ {
		if wait := time.Until(outageStarted.Add(time.Duration(check) * networkOutagePollingInterval)); wait > 0 {
			time.Sleep(wait)
		}

		endOffsets, pollOffsetsErr := networkOutagePartitionEndOffsets(consumerPod, kafkaHost, kafkaTopic)
		Expect(pollOffsetsErr).ToNot(HaveOccurred(), fmt.Sprintf(
			"Failed to query the partition end offsets during the outage: %v", pollOffsetsErr))
		Expect(endOffsets-lastEndOffsets).To(BeNumerically("<=", networkOutageEndOffsetTolerance),
			"collectors kept publishing to Kafka while the outage policy was active: "+
				"the partition end offsets advanced during the outage window")
		lastEndOffsets = endOffsets

		collectInfra()

		duringAudit := networkOutageAuditMarkersForPhase(auditGenerator, runID, "during")
		duringInfra := networkOutageInfraMarkersForPhase(expectedInfra, "during")

		Expect(len(duringAudit)).To(BeNumerically(">", 0), "no audit markers were generated during the outage")
		Expect(len(duringInfra)).To(BeNumerically(">", 0), "no infrastructure markers were generated during the outage")

		records, consumeErr := readNetworkOutageConsumedMarkers(consumerPod)
		Expect(consumeErr).ToNot(HaveOccurred(), fmt.Sprintf(
			"Failed to read collected markers during outage: %v", consumeErr))

		observedAudit, observedInfra := networkOutageObservedMarkers(records, runID)
		Expect(countPresentNetworkOutageMarkers(duringAudit, observedAudit)).To(Equal(0),
			"audit markers generated during the outage reached Kafka before connectivity was restored")
		Expect(countPresentNetworkOutageMarkers(duringInfra, observedInfra)).To(Equal(0),
			"infrastructure markers generated during the outage reached Kafka before connectivity was restored")
	}

	if wait := time.Until(outageStarted.Add(logContinuityOutage)); wait > 0 {
		time.Sleep(wait)
	}

	By("Restoring the Kafka route after one minute")
	Expect(restorePolicy()).To(Succeed())
	waitForKafkaOutageNetworkPolicyRemoval(runID)

	By("Generating post-outage audit and infrastructure markers")
	setNetworkOutageInfraPhase("after", markerDaemonSet)
	auditGenerator.setPhase("after")
	time.Sleep(logContinuityPostWindow)

	By("Stopping marker generation and collecting the complete expected set")
	auditGenerator.stopAndWait()
	collectInfra()

	expectedAudit := networkOutageExpectedAuditMarkers(auditGenerator.emitted())

	for _, phase := range []string{"before", "during", "after"} {
		Expect(countNetworkOutagePhase(expectedAudit, runID, phase)).To(BeNumerically(">", 0),
			fmt.Sprintf("no audit markers were emitted in phase %q", phase))
		Expect(countNetworkOutageInfraPhase(expectedInfra, phase)).To(BeNumerically(">", 0),
			fmt.Sprintf("no infrastructure markers were emitted in phase %q", phase))
	}

	By("Reconciling all generated markers against the collected Kafka stream")
	verifyNetworkOutageMarkersPresent(consumerPod, runID,
		expectedAudit, expectedInfra, "all phases")
}

// networkOutagePartitionEndOffsets returns the sum of the latest offsets of
// the topic partitions, queried broker-side through the consumer pod. The
// consumer is not selected by the outage policy, so the offsets stay
// readable while the collectors' egress is blocked, and the broker-side
// numbers prove whether anything is still being published regardless of
// consumer lag.
func networkOutagePartitionEndOffsets(
	consumerPod *pod.Builder, kafkaHost, kafkaTopic string,
) (int64, error) {
	output, err := consumerPod.ExecCommand([]string{
		"/bin/sh", "-c",
		"total=0; " +
			"for p in $(kcat -b \"$1\" -L -t \"$2\" | grep -o 'partition [0-9]*,' | grep -oE '[0-9]+'); do " +
			"off=$(kcat -b \"$1\" -Q -t \"$2:$p:-1\" 2>/dev/null | awk '{print $NF}'); " +
			"case $off in (*[!0-9]*|'') off=0;; esac; " +
			"total=$((total + off)); done; echo $total",
		"offsets", kafkaHost, kafkaTopic,
	}, consumerPod.Object.Spec.Containers[0].Name)
	if err != nil {
		return 0, fmt.Errorf("failed to query the partition end offsets: %w", err)
	}

	parsed, convErr := strconv.ParseInt(strings.TrimSpace(output.String()), 10, 64)
	if convErr != nil {
		return 0, fmt.Errorf("invalid partition end offset output %q: %w", output.String(), convErr)
	}

	return parsed, nil
}

func verifyNetworkOutageMarkersPresent(
	consumerPod *pod.Builder, runID string,
	expectedAudit, expectedInfra map[string]struct{}, description string,
) {
	Eventually(func(gomega Gomega) {
		records, err := readNetworkOutageConsumedMarkers(consumerPod)
		gomega.Expect(err).ToNot(HaveOccurred(), "failed to read the collected markers")

		observedAudit, observedInfra := networkOutageObservedMarkers(records, runID)
		missingAudit := countMissingStr(expectedAudit, observedAudit)
		missingInfra := countMissingStr(expectedInfra, observedInfra)
		// The collected-records count separates a dead stream (count stays 0)
		// from collector delivery lag (count grows, markers still missing).
		gomega.Expect(missingAudit).To(Equal(0), fmt.Sprintf(
			"%s: %d of %d audit markers are missing from the collected Kafka stream (collected records: %d)",
			description, missingAudit, len(expectedAudit), len(records)))
		gomega.Expect(missingInfra).To(Equal(0), fmt.Sprintf(
			"%s: %d of %d infrastructure markers are missing from the collected Kafka stream (collected records: %d)",
			description, missingInfra, len(expectedInfra), len(records)))
	}).WithPolling(15 * time.Second).WithTimeout(10 * time.Minute).Should(Succeed())
}

func networkOutageObservedMarkers(
	records []networkOutageCollectedMarker, _ string,
) (map[string]struct{}, map[string]struct{}) {
	audit := make(map[string]struct{})
	infra := make(map[string]struct{})

	for _, record := range records {
		switch record.Kind {
		case "infrastructure":
			infra[record.Name] = struct{}{}
		case "audit":
			audit[record.Name] = struct{}{}
		}
	}

	return audit, infra
}

// networkOutageMarkerPodIdentity captures the runtime identity of one marker
// pod, used to detect replacements and restarts that could erase markers the
// pod already emitted.
type networkOutageMarkerPodIdentity struct {
	uid      apimachinerytypes.UID
	restarts int32
}

func networkOutageAuditMarkersForPhase(
	auditGenerator *networkOutageAuditGenerator, runID, phase string,
) map[string]struct{} {
	audit := make(map[string]struct{})

	for name := range auditGenerator.emitted() {
		if networkOutageAuditPhase(name, runID) == phase {
			audit["create "+name] = struct{}{}
			audit["delete "+name] = struct{}{}
		}
	}

	return audit
}

func networkOutageInfraMarkersForPhase(infra map[string]struct{}, phase string) map[string]struct{} {
	phaseMarkers := make(map[string]struct{})

	for marker := range infra {
		if strings.HasPrefix(marker, phase+" ") {
			phaseMarkers[marker] = struct{}{}
		}
	}

	return phaseMarkers
}

func networkOutageAuditPhase(marker, runID string) string {
	// Marker signatures carry the audit verb ("create logcontinuity-..." or
	// "delete logcontinuity-..."); strip it before parsing the name.
	name := strings.TrimPrefix(marker, "create ")
	name = strings.TrimPrefix(name, "delete ")

	parts := strings.Split(name, "-")
	if len(parts) < 4 || parts[0] != logContinuityCMPrefix || parts[1] != runID {
		return ""
	}

	return parts[2]
}

// networkOutageExpectedAuditMarkers expands every emitted ConfigMap name into
// its two audit records (create + delete), so reconciliation detects a stream
// that drops one half of a pair.
func networkOutageExpectedAuditMarkers(names map[string]struct{}) map[string]struct{} {
	expected := make(map[string]struct{}, len(names)*2)

	for name := range names {
		expected["create "+name] = struct{}{}
		expected["delete "+name] = struct{}{}
	}

	return expected
}

func countNetworkOutagePhase(markers map[string]struct{}, runID, phase string) int {
	count := 0

	for marker := range markers {
		if networkOutageAuditPhase(marker, runID) == phase {
			count++
		}
	}

	return count
}

func countNetworkOutageInfraPhase(markers map[string]struct{}, phase string) int {
	count := 0

	for marker := range markers {
		if strings.HasPrefix(marker, phase+" ") {
			count++
		}
	}

	return count
}

func countPresentNetworkOutageMarkers(expected, observed map[string]struct{}) int {
	count := 0

	for marker := range expected {
		if _, found := observed[marker]; found {
			count++
		}
	}

	return count
}

func startNetworkOutageInfraMarkerGenerator(runID string) *daemonset.Builder {
	// A run-specific name keeps concurrent runs from adopting or deleting
	// each other's generators.
	generatorName := fmt.Sprintf("%s-%s", networkOutageMarkerDeployment, runID)
	script := fmt.Sprintf(
		"i=0; [ -n \"$MARKER_POD_NAME\" ] || { echo \"marker pod identity is empty\"; exit 1; }; "+
			"while true; do phase=$(cat %s 2>/dev/null || echo before); "+
			"echo \"%s %s infra $phase $MARKER_POD_NAME $i\"; i=$((i+1)); sleep 1; done",
		networkOutagePhaseFile, logContinuityInfraPrefix, runID)
	container := pod.NewContainerBuilder(generatorName, logContinuityMarkerImage,
		[]string{"/bin/sh", "-c", script})
	containerConfig, err := container.GetContainerCfg()
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to create infrastructure marker container config: %v", err))

	// The per-pod identity comes from the Downward API: minimal images do not
	// ship a hostname binary, and without a unique identity two pods can emit
	// colliding marker IDs that hide lost records.
	containerConfig.Env = append(containerConfig.Env, corev1.EnvVar{
		Name: "MARKER_POD_NAME",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
		},
	})

	markerDaemonSet := daemonset.NewBuilder(APIClient, generatorName, logContinuityNamespace,
		map[string]string{"app": generatorName}, *containerConfig)

	// Register the cleanup before creating the DaemonSet, so a readiness
	// timeout still removes it instead of leaking it into the next run.
	DeferCleanup(func() {
		By("Removing the infrastructure marker generator")

		err := markerDaemonSet.DeleteAndWait(2 * time.Minute)
		Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue(), fmt.Sprintf(
			"Failed to delete the infrastructure marker generator: %v", err))
	})

	// Keep the original builder for the deferred cleanup: a readiness timeout
	// makes CreateAndWaitUntilReady return a nil builder, and the cleanup
	// closure must still be able to delete the DaemonSet it created.
	readyDaemonSet, err := markerDaemonSet.CreateAndWaitUntilReady(3 * time.Minute)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to start infrastructure marker generator: %v", err))

	return readyDaemonSet
}

// listNetworkOutageInfraMarkerPods returns the marker pods owned by this
// run's generator DaemonSet. Pods are matched by the DaemonSet's exact
// selector and verified against its controller UID, so unrelated pods can
// never leak into phase updates or marker collection.
func listNetworkOutageInfraMarkerPods(markerDaemonSet *daemonset.Builder) []*pod.Builder {
	selector, err := metav1.LabelSelectorAsSelector(markerDaemonSet.Object.Spec.Selector)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Invalid generator selector: %v", err))

	allPods, err := pod.List(APIClient, logContinuityNamespace,
		metav1.ListOptions{LabelSelector: selector.String()})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to list infrastructure marker pods: %v", err))

	markerPods := make([]*pod.Builder, 0, len(allPods))

	for _, candidate := range allPods {
		ownedByGenerator := false

		for _, owner := range candidate.Object.OwnerReferences {
			if owner.Kind == "DaemonSet" && owner.UID == markerDaemonSet.Object.UID {
				ownedByGenerator = true
			}
		}

		Expect(ownedByGenerator).To(BeTrue(), fmt.Sprintf(
			"Pod %s matches the generator selector but is not owned by this run's DaemonSet",
			candidate.Object.Name))

		markerPods = append(markerPods, candidate)
	}

	Expect(markerPods).ToNot(BeEmpty(), "no infrastructure marker pods found")

	return markerPods
}

func setNetworkOutageInfraPhase(phase string, markerDaemonSet *daemonset.Builder) {
	command := []string{"/bin/sh", "-c", fmt.Sprintf("printf '%s\\n' > %s", phase, networkOutagePhaseFile)}
	for _, markerPod := range listNetworkOutageInfraMarkerPods(markerDaemonSet) {
		_, err := markerPod.ExecCommand(command, markerPod.Object.Spec.Containers[0].Name)
		Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
			"Failed to set infrastructure marker phase to %q on pod %s: %v",
			phase, markerPod.Object.Name, err))
	}
}

// collectNetworkOutageInfraMarkers gathers the markers emitted so far by every
// generator pod, and records the identity (UID and restart count) of each
// pod so the caller can detect replacements and restarts that could erase
// expected markers.
func collectNetworkOutageInfraMarkers(
	runID string, markerDaemonSet *daemonset.Builder,
) (map[string]struct{}, map[string]networkOutageMarkerPodIdentity) {
	markers := make(map[string]struct{})
	identities := make(map[string]networkOutageMarkerPodIdentity)

	for _, markerPod := range listNetworkOutageInfraMarkerPods(markerDaemonSet) {
		logs, err := markerPod.GetFullLog(markerPod.Object.Spec.Containers[0].Name)
		Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
			"Failed to read infrastructure marker logs of pod %s: %v", markerPod.Object.Name, err))

		for marker := range parseInfraMarkers(logs, runID) {
			markers[marker] = struct{}{}
		}

		identities[markerPod.Object.Name] = networkOutageMarkerPodIdentity{
			uid:      markerPod.Object.UID,
			restarts: 0,
		}

		for _, status := range markerPod.Object.Status.ContainerStatuses {
			if status.Name == markerPod.Object.Spec.Containers[0].Name {
				identities[markerPod.Object.Name] = networkOutageMarkerPodIdentity{
					uid:      markerPod.Object.UID,
					restarts: status.RestartCount,
				}
			}
		}
	}

	return markers, identities
}

func startNetworkOutageAuditMarkerGenerator(runID string) *networkOutageAuditGenerator {
	generator := &networkOutageAuditGenerator{
		runID:  runID,
		phase:  "before",
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	go generator.run()

	return generator
}

func (generator *networkOutageAuditGenerator) run() {
	defer close(generator.doneCh)

	ticker := time.NewTicker(logContinuityMarkerRate)
	defer ticker.Stop()

	sequence := 0

	for {
		select {
		case <-generator.stopCh:
			return
		case <-ticker.C:
			generator.mu.Lock()
			phase := generator.phase
			generator.mu.Unlock()
			name := fmt.Sprintf("%s-%s-%s-%d", logContinuityCMPrefix, generator.runID, phase, sequence)
			sequence++

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: logContinuityNamespace},
				Data:       map[string]string{"runID": generator.runID, "phase": phase},
			}
			if _, err := APIClient.ConfigMaps(logContinuityNamespace).
				Create(context.TODO(), configMap, metav1.CreateOptions{}); err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("audit marker create %s failed: %v", name, err)

				continue
			}

			generator.mu.Lock()
			generator.created = append(generator.created, name)
			generator.mu.Unlock()

			// Each marker is a create+delete pair, so every ConfigMap name yields
			// two audit records carrying it (OCP-91225 step 2).
			if err := APIClient.ConfigMaps(logContinuityNamespace).
				Delete(context.TODO(), name, metav1.DeleteOptions{}); err != nil &&
				!apierrors.IsNotFound(err) {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("audit marker delete %s failed: %v", name, err)
			}
		}
	}
}

func (generator *networkOutageAuditGenerator) setPhase(phase string) {
	generator.mu.Lock()
	generator.phase = phase
	generator.mu.Unlock()
}

func (generator *networkOutageAuditGenerator) stopAndWait() {
	generator.stop.Do(func() { close(generator.stopCh) })
	<-generator.doneCh
}

func (generator *networkOutageAuditGenerator) emitted() map[string]struct{} {
	generator.mu.Lock()
	defer generator.mu.Unlock()

	markers := make(map[string]struct{}, len(generator.created))
	for _, name := range generator.created {
		markers[name] = struct{}{}
	}

	return markers
}

func (generator *networkOutageAuditGenerator) cleanup() {
	for name := range generator.emitted() {
		if err := APIClient.ConfigMaps(logContinuityNamespace).
			Delete(context.TODO(), name, metav1.DeleteOptions{}); err != nil &&
			!apierrors.IsNotFound(err) {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("audit marker cleanup %s failed: %v", name, err)
		}
	}
}

// removeStaleKafkaOutageNetworkPolicies deletes outage policies left behind
// by crashed runs. A leftover policy keeps blocking collector egress to Kafka
// indefinitely and would fail this run's baseline verification before the
// test reaches its own policy handling. Only policies carrying the
// scenario-specific label, the expected name prefix and older than the stale
// threshold are removed; younger policies may belong to a concurrently
// running test and are left alone.
func removeStaleKafkaOutageNetworkPolicies() {
	stalePolicies, err := APIClient.NetworkPolicies(collectorNamespace).List(context.TODO(),
		metav1.ListOptions{LabelSelector: fmt.Sprintf("%s=%s", networkOutagePolicyLabel, networkOutagePolicyLabelValue)})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to list existing outage policies: %v", err))

	for idx := range stalePolicies.Items {
		stale := stalePolicies.Items[idx]
		if time.Since(stale.CreationTimestamp.Time) < networkOutageStalePolicyAge {
			continue
		}

		if !strings.HasPrefix(stale.Name, networkOutagePolicyNamePrefix) {
			continue
		}

		By(fmt.Sprintf("Deleting stale outage policy %s from a previous crashed run", stale.Name))

		staleUID := stale.UID
		delErr := APIClient.NetworkPolicies(collectorNamespace).Delete(context.TODO(), stale.Name,
			metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &staleUID}})
		Expect(delErr == nil || apierrors.IsNotFound(delErr)).To(BeTrue(), fmt.Sprintf(
			"Failed to delete stale outage policy %s: %v", stale.Name, delErr))
	}
}

// createKafkaOutageExpiryJob creates the cluster-side expiry for the outage
// policy: a Job that finishes immediately and is deleted by the TTL
// controller after the deadline. The policy is owned by this Job, so the
// garbage collector removes the policy together with the Job even when the
// test process has already died.
// The Job's lifecycle is left to the TTL controller: deleting it from the
// test would orphan the policy (the batch/v1 default orphans dependents) and
// strip it of its cluster-side expiry while it may still be installed.
// The function only returns once the Job reached a terminal state, because
// the TTL clock starts running only then, and a stalled Job would otherwise
// leave the expiry disarmed.
func createKafkaOutageExpiryJob(duration time.Duration, runID string) *batchv1.Job {
	ttlSeconds := int32((duration + networkOutagePolicySafetyMargin + networkOutageRestoreTimeout).Seconds())
	deadlineSeconds := int64(networkOutageExpiryJobDeadline.Seconds())
	expiryJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%sexpiry-%s", networkOutagePolicyNamePrefix, runID),
			Namespace: collectorNamespace,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "eco-gotests"},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: &ttlSeconds,
			ActiveDeadlineSeconds:   &deadlineSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app.kubernetes.io/managed-by": "eco-gotests"},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:    "expiry",
						Image:   logContinuityMarkerImage,
						Command: []string{"/bin/sh", "-c", "exit 0"},
					}},
				},
			},
		},
	}

	createdJob, err := APIClient.K8sClient.BatchV1().Jobs(collectorNamespace).
		Create(context.TODO(), expiryJob, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to create the outage expiry job: %v", err))

	// The TTL controller only starts counting once the Job reaches a
	// terminal state, so wait for it before arming the policy's expiry.
	Eventually(func() (bool, error) {
		job, getErr := APIClient.K8sClient.BatchV1().Jobs(collectorNamespace).
			Get(context.TODO(), createdJob.Name, metav1.GetOptions{})
		if getErr != nil {
			return false, getErr
		}

		for _, condition := range job.Status.Conditions {
			if condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed {
				return true, nil
			}
		}

		return false, nil
	}).WithPolling(2*time.Second).WithTimeout(networkOutageExpiryJobDeadline+time.Minute).Should(BeTrue(),
		"the outage expiry job did not reach a terminal state")

	return createdJob
}

// createKafkaOutageNetworkPolicy requires a dedicated Kafka endpoint because a
// standard NetworkPolicy blocks all ports to the broker IP during the test.
//
//nolint:funlen
func createKafkaOutageNetworkPolicy(kafkaHost string, duration time.Duration, runID string) func() error {
	host, portText, err := net.SplitHostPort(kafkaHost)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Kafka output must include a host and port: %q", kafkaHost))

	brokerIP := net.ParseIP(host)
	if brokerIP == nil {
		Skip(fmt.Sprintf("Kafka host %q is not an IP literal; "+
			"resolve it to a stable broker IP before running the test", host))
	}

	port, err := strconv.Atoi(portText)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Invalid Kafka port %q: %v", portText, err))

	if port < 1 || port > 65535 {
		Fail(fmt.Sprintf("Invalid Kafka port %d", port))
	}

	selector := validateKafkaOutageNetworkPolicyPreconditions(brokerIP)

	expiryJob := createKafkaOutageExpiryJob(duration, runID)

	brokerCIDR := fmt.Sprintf("%s/%d", brokerIP.String(), 128)
	if brokerIP.To4() != nil {
		brokerCIDR = fmt.Sprintf("%s/32", brokerIP.String())
	}

	// NetworkPolicy cannot express a destination deny rule, so this allows all
	// traffic except the dedicated Kafka broker IP. Pod-to-pod traffic remains
	// allowed; every port to the broker IP is blocked for the one-minute window.
	peers := []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: &metav1.LabelSelector{},
		PodSelector:       &metav1.LabelSelector{},
	}}
	if brokerIP.To4() != nil {
		peers = append(peers,
			networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{brokerCIDR}}},
			networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "::/0"}},
		)
	} else {
		peers = append(peers,
			networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}},
			networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: []string{brokerCIDR}}},
		)
	}

	policyName := fmt.Sprintf("%s%s", networkOutagePolicyNamePrefix, runID)
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      policyName,
			Namespace: collectorNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "eco-gotests",
				networkOutagePolicyLabel:       networkOutagePolicyLabelValue,
			},
			// The expiry job owns the policy: when the TTL controller removes
			// the finished job, the garbage collector removes the policy with
			// it - a backstop that survives the death of the test process.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1",
				Kind:       "Job",
				Name:       expiryJob.Name,
				UID:        expiryJob.UID,
			}},
			Annotations: map[string]string{
				"cnf-24983.test/run-id":         runID,
				"cnf-24983.test/kafka-endpoint": kafkaHost,
				"cnf-24983.test/kafka-port":     portText,
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: *selector,
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{To: peers}},
		},
	}

	created, err := APIClient.NetworkPolicies(collectorNamespace).Create(context.TODO(), policy, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to create temporary Kafka NetworkPolicy: %v", err))

	uid := created.UID

	var (
		timer     *time.Timer
		restoreMu sync.Mutex
	)

	// restore deletes the outage policy, retrying transient errors until the
	// deadline. It only reports success once the policy with this run's UID is
	// gone: a plain NotFound means someone else removed it, and a Conflict on
	// the UID precondition means the policy was already replaced by another
	// object - in both cases this run's policy no longer exists.
	restore := func() error {
		restoreMu.Lock()
		defer restoreMu.Unlock()

		if timer != nil {
			timer.Stop()
		}

		deadline := time.Now().Add(networkOutageRestoreTimeout)

		for {
			uidCopy := uid

			err := APIClient.NetworkPolicies(collectorNamespace).Delete(context.TODO(), policyName,
				metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uidCopy}})

			if err == nil || apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
				return nil
			}

			if time.Now().After(deadline) {
				return fmt.Errorf("failed to delete the temporary NetworkPolicy %s: %w", policyName, err)
			}

			time.Sleep(networkOutageRestoreRetryInterval)
		}
	}

	DeferCleanup(func() { Expect(restore()).To(Succeed()) })

	timer = time.AfterFunc(duration+networkOutagePolicySafetyMargin, func() {
		if err := restore(); err != nil {
			klog.Errorf("Automatic cleanup of Kafka NetworkPolicy failed: %v", err)
		}
	})

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"Created temporary NetworkPolicy %s blocking CLO collector egress to Kafka broker %s",
		policyName, kafkaHost)

	return restore
}

// ensureNoKafkaOutageAdminNetworkPolicies skips the scenario when Admin or
// Baseline Admin Network Policies exist on the cluster: the outage policy's
// allow-all-except-broker egress could broaden the restrictions they define.
// Clusters without the admin-policy API registered proceed unchecked.
func ensureNoKafkaOutageAdminNetworkPolicies() {
	resources := []schema.GroupVersionResource{
		{Group: "policy.networking.k8s.io", Version: "v1alpha1", Resource: "adminnetworkpolicies"},
		{Group: "policy.networking.k8s.io", Version: "v1alpha1", Resource: "baselineadminnetworkpolicies"},
	}

	for _, resource := range resources {
		list, err := APIClient.Resource(resource).List(context.TODO(), metav1.ListOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}

			Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
				"Failed to list %s objects: %v", resource.Resource, err))
		}

		if len(list.Items) > 0 {
			Skip(fmt.Sprintf(
				"%d %s objects exist on this cluster; the outage policy could broaden the egress "+
					"restrictions they define",
				len(list.Items), resource.Resource))
		}
	}
}

//nolint:funlen
func validateKafkaOutageNetworkPolicyPreconditions(brokerIP net.IP) *metav1.LabelSelector {
	network, err := APIClient.ConfigV1Interface.Networks().Get(context.TODO(), "cluster", metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to read cluster network configuration: %v", err))

	for _, entry := range network.Status.ClusterNetwork {
		_, podCIDR, parseErr := net.ParseCIDR(entry.CIDR)
		Expect(parseErr).ToNot(HaveOccurred(), fmt.Sprintf("Invalid cluster pod CIDR %q: %v", entry.CIDR, parseErr))

		if podCIDR.Contains(brokerIP) {
			Skip(fmt.Sprintf("Kafka broker IP %s is inside cluster pod CIDR %s", brokerIP, entry.CIDR))
		}
	}

	for _, serviceCIDRText := range network.Status.ServiceNetwork {
		_, serviceCIDR, parseErr := net.ParseCIDR(serviceCIDRText)
		Expect(parseErr).ToNot(HaveOccurred(), fmt.Sprintf("Invalid service CIDR %q: %v", serviceCIDRText, parseErr))

		if serviceCIDR.Contains(brokerIP) {
			Skip(fmt.Sprintf("Kafka broker IP %s is inside cluster service CIDR %s", brokerIP, serviceCIDRText))
		}
	}

	// The outage policy allows every destination except the broker IP. On
	// clusters that restrict collector egress with admin network policies,
	// such an allow-all rule would broaden those restrictions for the
	// outage window, so the scenario is skipped there.
	ensureNoKafkaOutageAdminNetworkPolicies()

	daemonSet, err := APIClient.DaemonSets(collectorNamespace).
		Get(context.TODO(), collectorDaemonSetName, metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to retrieve CLO collector DaemonSet: %v", err))

	selector := daemonSet.Spec.Selector
	Expect(selector).ToNot(BeNil(), "CLO collector DaemonSet has no pod selector")
	parsedSelector, err := metav1.LabelSelectorAsSelector(selector)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Invalid CLO collector selector: %v", err))

	// Match pods with the DaemonSet's actual selector - the same selector the
	// outage policy will use - so the preflight and the policy cannot select
	// different sets of pods, and verify every selected pod belongs to the
	// collector DaemonSet before its traffic is affected.
	selectorPods, err := pod.List(APIClient, collectorNamespace,
		metav1.ListOptions{LabelSelector: parsedSelector.String()})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to list collector pods in %s: %v",
		collectorNamespace, err))

	collectorPods := make([]corev1.Pod, 0)

	for _, candidate := range selectorPods {
		ownedByCollector := false

		for _, owner := range candidate.Object.OwnerReferences {
			if owner.Kind == "DaemonSet" && owner.UID == daemonSet.UID {
				ownedByCollector = true
			}
		}

		if !ownedByCollector {
			Skip(fmt.Sprintf("Pod %s/%s matches the collector selector but is not owned by the "+
				"collector DaemonSet; the outage policy would affect an unrelated workload",
				candidate.Object.Namespace, candidate.Object.Name))
		}

		if candidate.Object.Spec.HostNetwork {
			Skip(fmt.Sprintf("collector pod %s/%s uses host networking; "+
				"a pod NetworkPolicy would not block its Kafka connection",
				candidate.Object.Namespace, candidate.Object.Name))
		}

		collectorPods = append(collectorPods, *candidate.Object)
	}

	Expect(collectorPods).ToNot(BeEmpty(), fmt.Sprintf("No pods matching the %s selector found in %s",
		collectorDaemonSetName, collectorNamespace))

	policies, err := APIClient.NetworkPolicies(collectorNamespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to inspect existing NetworkPolicies: %v", err))

	for _, existing := range policies.Items {
		existingSelector, selectorErr := metav1.LabelSelectorAsSelector(&existing.Spec.PodSelector)
		Expect(selectorErr).ToNot(HaveOccurred(), fmt.Sprintf("NetworkPolicy %s has an invalid selector: %v",
			existing.Name, selectorErr))

		selectsCollector := false

		for _, collectorPod := range collectorPods {
			if existingSelector.Matches(labels.Set(collectorPod.Labels)) {
				selectsCollector = true

				break
			}
		}

		hasEgressPolicy := len(existing.Spec.Egress) > 0
		for _, policyType := range existing.Spec.PolicyTypes {
			hasEgressPolicy = hasEgressPolicy || policyType == networkingv1.PolicyTypeEgress
		}

		if !selectsCollector || !hasEgressPolicy {
			continue
		}

		Skip(fmt.Sprintf("existing NetworkPolicy %s selects CLO collectors for egress; "+
			"the test will not change its policy behavior", existing.Name))
	}

	return selector.DeepCopy()
}

func waitForKafkaOutageNetworkPolicyRemoval(runID string) {
	policyName := fmt.Sprintf("log-continuity-outage-%s", runID)

	Eventually(func() bool {
		_, err := APIClient.NetworkPolicies(collectorNamespace).Get(context.TODO(), policyName, metav1.GetOptions{})

		return apierrors.IsNotFound(err)
	}).WithPolling(time.Second).WithTimeout(30*time.Second).Should(BeTrue(), "Kafka outage NetworkPolicy was not removed")
}
