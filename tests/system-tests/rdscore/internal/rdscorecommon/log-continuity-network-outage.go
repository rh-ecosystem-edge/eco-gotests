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
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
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

	kafkaHost, kafkaTopic := retrieveKafkaEndpoint()

	By("Deploying the in-cluster Kafka marker consumer with its continuous marker stream")

	consumerPod := deployNetworkOutageConsumer(runID, kafkaHost, kafkaTopic)

	By("Starting the infrastructure marker generator (one DaemonSet pod per node)")

	startNetworkOutageInfraMarkerGenerator(runID)

	By("Starting the audit marker generator")

	auditGenerator := startNetworkOutageAuditMarkerGenerator(runID)

	DeferCleanup(func() {
		By("Stopping the audit marker generator and deleting its ConfigMaps")
		auditGenerator.stopAndWait()
		auditGenerator.cleanup()
	})

	By("Generating baseline audit and infrastructure markers")
	time.Sleep(logContinuityPreWindow)

	beforeAudit, beforeInfra := networkOutageMarkersForPhase(runID, auditGenerator, "before")
	Expect(len(beforeAudit)).To(BeNumerically(">", 0), "no baseline audit markers were generated")
	Expect(len(beforeInfra)).To(BeNumerically(">", 0), "no baseline infrastructure markers were generated")
	verifyNetworkOutageMarkersPresent(consumerPod, runID, beforeAudit, beforeInfra, "baseline")

	By("Installing a temporary NetworkPolicy that blocks CLO collector traffic to the dedicated Kafka broker")

	restorePolicy := createKafkaOutageNetworkPolicy(kafkaHost, logContinuityOutage, runID)

	// Start the measured window immediately. If any marker reaches Kafka while
	// the outage policy is active, the test fails and its cleanup removes the policy.
	outageStarted := time.Now()

	setNetworkOutageInfraPhase("during")
	auditGenerator.setPhase("during")

	By("Checking that the Kafka route stays blocked during the one-minute outage")

	// Poll the whole outage window, including its final interval, so a marker
	// that leaks to Kafka late in the window still fails this check.
	checks := int(logContinuityOutage / networkOutagePollingInterval)
	for check := 1; check <= checks; check++ {
		if wait := time.Until(outageStarted.Add(time.Duration(check) * networkOutagePollingInterval)); wait > 0 {
			time.Sleep(wait)
		}

		duringAudit, duringInfra := networkOutageMarkersForPhase(runID, auditGenerator, "during")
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
	setNetworkOutageInfraPhase("after")
	auditGenerator.setPhase("after")
	time.Sleep(logContinuityPostWindow)

	By("Stopping marker generation and collecting the complete expected set")
	auditGenerator.stopAndWait()
	expectedAudit := networkOutageExpectedAuditMarkers(auditGenerator.emitted())

	expectedInfra := collectNetworkOutageInfraMarkers(runID)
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

func networkOutageMarkersForPhase(
	runID string, auditGenerator *networkOutageAuditGenerator, phase string,
) (map[string]struct{}, map[string]struct{}) {
	audit := make(map[string]struct{})

	for name := range auditGenerator.emitted() {
		if networkOutageAuditPhase(name, runID) == phase {
			audit["create "+name] = struct{}{}
			audit["delete "+name] = struct{}{}
		}
	}

	infra := make(map[string]struct{})

	for marker := range collectNetworkOutageInfraMarkers(runID) {
		if strings.HasPrefix(marker, phase+" ") {
			infra[marker] = struct{}{}
		}
	}

	return audit, infra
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
	script := fmt.Sprintf(
		"i=0; while true; do phase=$(cat %s 2>/dev/null || echo before); "+
			"echo \"%s %s infra $phase $(hostname) $i\"; i=$((i+1)); sleep 1; done",
		networkOutagePhaseFile, logContinuityInfraPrefix, runID)
	container := pod.NewContainerBuilder(networkOutageMarkerDeployment, logContinuityMarkerImage,
		[]string{"/bin/sh", "-c", script})
	containerConfig, err := container.GetContainerCfg()
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to create infrastructure marker container config: %v", err))

	// Remove a leftover generator from a previous failed run: Create would
	// adopt it and its pods would keep printing the previous run ID.
	if leftover, pullErr := daemonset.Pull(
		APIClient, networkOutageMarkerDeployment, logContinuityNamespace); pullErr == nil {
		By("Removing a leftover infrastructure marker generator from a previous run")

		Expect(leftover.DeleteAndWait(2 * time.Minute)).To(Succeed())
	}

	markerDaemonSet := daemonset.NewBuilder(APIClient, networkOutageMarkerDeployment, logContinuityNamespace,
		map[string]string{"app": networkOutageMarkerDeployment}, *containerConfig)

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

// listNetworkOutageInfraMarkerPods returns all running marker pods (one per node).
func listNetworkOutageInfraMarkerPods() []*pod.Builder {
	podList, err := pod.ListByNamePattern(APIClient, networkOutageMarkerDeployment, logContinuityNamespace)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to list infrastructure marker pods: %v", err))
	Expect(podList).ToNot(BeEmpty(), "no infrastructure marker pods found")

	return podList
}

func setNetworkOutageInfraPhase(phase string) {
	command := []string{"/bin/sh", "-c", fmt.Sprintf("printf '%s\\n' > %s", phase, networkOutagePhaseFile)}
	for _, markerPod := range listNetworkOutageInfraMarkerPods() {
		_, err := markerPod.ExecCommand(command, markerPod.Object.Spec.Containers[0].Name)
		Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
			"Failed to set infrastructure marker phase to %q on pod %s: %v",
			phase, markerPod.Object.Name, err))
	}
}

func collectNetworkOutageInfraMarkers(runID string) map[string]struct{} {
	markers := make(map[string]struct{})

	for _, markerPod := range listNetworkOutageInfraMarkerPods() {
		logs, err := markerPod.GetFullLog(markerPod.Object.Spec.Containers[0].Name)
		Expect(err).ToNot(HaveOccurred(), fmt.Sprintf(
			"Failed to read infrastructure marker logs of pod %s: %v", markerPod.Object.Name, err))

		for marker := range parseInfraMarkers(logs, runID) {
			markers[marker] = struct{}{}
		}
	}

	return markers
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

	policyName := fmt.Sprintf("log-continuity-outage-%s", runID)
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      policyName,
			Namespace: collectorNamespace,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "eco-gotests"},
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

	pods, err := APIClient.Pods(collectorNamespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to inspect pods in %s: %v", collectorNamespace, err))

	collectorPods := make([]corev1.Pod, 0)

	for _, candidate := range pods.Items {
		if strings.HasPrefix(candidate.Name, collectorDaemonSetName+"-") {
			if candidate.Spec.HostNetwork {
				Skip(fmt.Sprintf("collector pod %s/%s uses host networking; "+
					"a pod NetworkPolicy would not block its Kafka connection",
					candidate.Namespace, candidate.Name))
			}

			collectorPods = append(collectorPods, candidate)
		}
	}

	Expect(collectorPods).ToNot(BeEmpty(), fmt.Sprintf("No CLO collector pods named %s-* found in %s",
		collectorDaemonSetName, collectorNamespace))

	daemonSet, err := APIClient.DaemonSets(collectorNamespace).
		Get(context.TODO(), collectorDaemonSetName, metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Failed to retrieve CLO collector DaemonSet: %v", err))

	selector := daemonSet.Spec.Selector
	Expect(selector).ToNot(BeNil(), "CLO collector DaemonSet has no pod selector")
	parsedSelector, err := metav1.LabelSelectorAsSelector(selector)
	Expect(err).ToNot(HaveOccurred(), fmt.Sprintf("Invalid CLO collector selector: %v", err))

	for _, collectorPod := range collectorPods {
		Expect(parsedSelector.Matches(labels.Set(collectorPod.Labels))).To(BeTrue(),
			fmt.Sprintf("CLO collector selector does not match pod %s", collectorPod.Name))
	}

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
