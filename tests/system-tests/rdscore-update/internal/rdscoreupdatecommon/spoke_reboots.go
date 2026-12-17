package rdscoreupdatecommon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
)

const (
	baselineCaptureTimeout      = 2 * time.Minute
	imageCaptureTimeout         = 2 * time.Minute
	defaultRebootCaptureTimeout = 15 * time.Minute
	bootRequestTimeout          = 30 * time.Second
	bootRetryInterval           = 5 * time.Second
	bootParallelism             = 4
)

var errNodeDaemonUnavailable = errors.New("no running machine-config-daemon pod")

type nodeBootSnapshot struct {
	Node                 string    `json:"node"`
	UID                  types.UID `json:"node_uid"`
	BootID               string    `json:"boot_id"`
	BootIDs              []string  `json:"boot_history"`
	CaptureStartedAt     time.Time `json:"capture_started_at"`
	CapturedAt           time.Time `json:"captured_at"`
	JournalReadStartedAt time.Time `json:"journal_read_started_at"`
}

// RebootObservation describes boots observed between two node snapshots.
type RebootObservation struct {
	Cluster                   string     `json:"cluster"`
	CGU                       string     `json:"cgu"`
	Policy                    string     `json:"policy"`
	Node                      string     `json:"node"`
	Count                     *int       `json:"observed_reboots,omitempty"`
	RebootsSinceBaseline      *int       `json:"reboots_since_baseline,omitempty"`
	RebootsSinceBaselineError string     `json:"reboots_since_baseline_error,omitempty"`
	RebootsAcrossPolicies     *int       `json:"reboots_across_policies,omitempty"`
	BootIDs                   []string   `json:"observed_boot_ids,omitempty"`
	Status                    string     `json:"status"`
	Confidence                string     `json:"confidence"`
	From                      time.Time  `json:"snapshot_from"`
	PolicyObserved            time.Time  `json:"policy_transition_observed,omitzero"`
	ObservationRecorded       *time.Time `json:"observation_recorded,omitempty"`
	To                        time.Time  `json:"snapshot_to,omitempty"`
	Error                     string     `json:"error,omitempty"`
}

type nodeBootResult struct {
	snapshot nodeBootSnapshot
	err      error
}

// listSpokeNodes returns all nodes from the spoke client, retrying transient errors.
// It returns an error if the list fails or contains no nodes.
func listSpokeNodes(ctx context.Context, spoke *clients.Settings) ([]corev1.Node, error) {
	klog.V(90).Infof("Listing nodes on the spoke cluster")

	var nodes *corev1.NodeList

	err := retryAPIRead(ctx, "listing spoke nodes", func(requestCtx context.Context) error {
		var readErr error

		nodes, readErr = spoke.K8sClient.CoreV1().Nodes().List(requestCtx, metav1.ListOptions{})

		return readErr
	})
	if err != nil {
		return nil, err
	}

	if len(nodes.Items) == 0 {
		return nil, fmt.Errorf("no spoke nodes were found")
	}

	klog.Infof("Found %d nodes on the spoke cluster", len(nodes.Items))

	return nodes.Items, nil
}

// captureNodeBoots captures boot histories for nodes concurrently using the spoke client.
// It returns a result keyed by node name, including per-node capture or context errors.
func captureNodeBoots(ctx context.Context, spoke *clients.Settings, nodes []corev1.Node) map[string]nodeBootResult {
	return captureNodeBootsWithTimeout(ctx, spoke, nodes, defaultRebootCaptureTimeout)
}

// captureNodeBootsWithTimeout gives each node a retry budget while sharing a limit on active requests.
func captureNodeBootsWithTimeout(
	ctx context.Context, spoke *clients.Settings, nodes []corev1.Node, timeout time.Duration) map[string]nodeBootResult {
	klog.V(90).Infof("Capturing boot histories for %d spoke nodes with parallelism %d", len(nodes), bootParallelism)

	results := make(map[string]nodeBootResult, len(nodes))

	var (
		mutex   sync.Mutex
		workers sync.WaitGroup
	)

	semaphore := make(chan struct{}, bootParallelism)

	for _, node := range nodes {
		workers.Add(1)

		go func(node corev1.Node) {
			defer workers.Done()

			snapshot, err := captureNodeBootWithRetry(ctx, spoke, node.Name, node.UID, timeout, semaphore)

			mutex.Lock()
			results[node.Name] = nodeBootResult{snapshot: snapshot, err: err}
			mutex.Unlock()
		}(node)
	}

	workers.Wait()

	klog.V(90).Infof("Finished boot history collection for %d spoke nodes", len(results))

	return results
}

// captureNodeBootWithRetry captures nodeName's boot history, requiring its UID to match expectedUID.
// It returns a snapshot or an error after authorization failure, context cancellation, or retry timeout.
func captureNodeBootWithRetry(
	ctx context.Context, spoke *clients.Settings, nodeName string, expectedUID types.UID,
	timeout time.Duration, semaphore chan struct{}) (nodeBootSnapshot, error) {
	return captureNodeBootWithTiming(ctx, spoke, nodeName, expectedUID, timeout, bootRetryInterval,
		bootRequestTimeout, semaphore, captureNodeBootOnce)
}

// captureNodeBootWithTiming retries individual requests without holding a concurrency slot between attempts.
func captureNodeBootWithTiming(
	ctx context.Context, spoke *clients.Settings, nodeName string, expectedUID types.UID,
	timeout, interval, requestTimeout time.Duration, semaphore chan struct{},
	capture func(context.Context, *clients.Settings, string, types.UID) (nodeBootSnapshot, error),
) (nodeBootSnapshot, error) {
	klog.V(90).Infof("Capturing boot history for node %q with retry timeout %s", nodeName, timeout)

	var (
		snapshot nodeBootSnapshot
		lastErr  error
	)

	attempt := 0

	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true,
		func(attemptCtx context.Context) (bool, error) {
			attempt++

			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-attemptCtx.Done():
				return false, attemptCtx.Err()
			}

			requestCtx, cancel := context.WithTimeout(attemptCtx, requestTimeout)
			defer cancel()

			var captureErr error

			snapshot, captureErr = capture(requestCtx, spoke, nodeName, expectedUID)
			if captureErr == nil {
				klog.Infof("Captured boot history for node %q: boot ID %s, %d retained boots, attempt %d",
					nodeName, snapshot.BootID, len(snapshot.BootIDs), attempt)

				return true, nil
			}

			lastErr = captureErr
			if apierrors.IsForbidden(captureErr) || apierrors.IsUnauthorized(captureErr) {
				return false, captureErr
			}

			klog.Warningf("Boot history collection for node %q failed on attempt %d; retrying: %v",
				nodeName, attempt, captureErr)

			return false, nil
		})
	if err != nil {
		if lastErr != nil {
			return nodeBootSnapshot{}, fmt.Errorf("capturing node %q boot history: %w; last error: %w", nodeName, err, lastErr)
		}

		return nodeBootSnapshot{}, fmt.Errorf("capturing node %q boot history: %w", nodeName, err)
	}

	return snapshot, nil
}

// captureNodeBootOnce reads nodeName and its journal through the spoke client and verifies a stable UID and boot ID.
// It returns a boot snapshot or an error if collection fails or the node changes during the read.
func captureNodeBootOnce(
	ctx context.Context, spoke *clients.Settings, nodeName string, expectedUID types.UID) (nodeBootSnapshot, error) {
	klog.V(90).Infof("Reading node %q and its boot journal", nodeName)

	captureStartedAt := time.Now().UTC()

	node, err := spoke.K8sClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nodeBootSnapshot{}, err
	}

	if node.UID != expectedUID {
		return nodeBootSnapshot{}, fmt.Errorf("node %q was replaced (UID %s, expected %s)", nodeName, node.UID, expectedUID)
	}

	if !nodeReady(node) {
		return nodeBootSnapshot{}, fmt.Errorf("node %q is not Ready", nodeName)
	}

	bootID := normalizeBootID(node.Status.NodeInfo.BootID)
	if bootID == "" {
		return nodeBootSnapshot{}, fmt.Errorf("node %q has no boot ID", nodeName)
	}

	journalReadStartedAt := time.Now().UTC()

	output, err := readNodeBootJournal(ctx, spoke, nodeName)
	if err != nil {
		return nodeBootSnapshot{}, err
	}

	bootIDs, err := parseJournalBootIDs(output)
	if err != nil {
		return nodeBootSnapshot{}, fmt.Errorf("parsing boot journal for node %q: %w", nodeName, err)
	}

	latest, err := spoke.K8sClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nodeBootSnapshot{}, err
	}

	if latest.UID != node.UID || !nodeReady(latest) || normalizeBootID(latest.Status.NodeInfo.BootID) != bootID ||
		bootIDs[len(bootIDs)-1] != bootID {
		return nodeBootSnapshot{}, fmt.Errorf("node %q is not Ready, its boot ID changed, "+
			"or its latest boot is not in the journal", nodeName)
	}

	return nodeBootSnapshot{
		Node: nodeName, UID: node.UID, BootID: bootID, BootIDs: bootIDs,
		CaptureStartedAt: captureStartedAt, CapturedAt: time.Now().UTC(),
		JournalReadStartedAt: journalReadStartedAt,
	}, nil
}

// nodeReady reports whether the API currently considers node ready for host commands.
func nodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

// readNodeBootJournal runs journalctl through the node's machine-config-daemon pod using the spoke client.
// It returns the journal output or an error if configuration, pod lookup, or command execution fails.
func readNodeBootJournal(ctx context.Context, spoke *clients.Settings, nodeName string) (string, error) {
	return execNodeCommand(ctx, spoke, nodeName, []string{"journalctl", "--list-boots", "--no-pager"})
}

// execNodeCommand runs command in the host mount namespace through the node's machine-config-daemon pod.
// It returns stdout or an error when the pod cannot be found or the command fails.
func execNodeCommand(ctx context.Context, spoke *clients.Settings, nodeName string, command []string) (string, error) {
	if inittools.GeneralConfig == nil || inittools.GeneralConfig.MCONamespace == "" ||
		inittools.GeneralConfig.MCOConfigDaemonName == "" {
		return "", fmt.Errorf("machine-config-daemon namespace and label must be configured")
	}

	options := metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
		LabelSelector: labels.Set{"k8s-app": inittools.GeneralConfig.MCOConfigDaemonName}.String(),
	}

	pods, err := spoke.K8sClient.CoreV1().Pods(inittools.GeneralConfig.MCONamespace).List(ctx, options)
	if err != nil {
		return "", err
	}

	for _, daemon := range pods.Items {
		if daemon.Status.Phase != corev1.PodRunning || daemon.DeletionTimestamp != nil || len(daemon.Spec.Containers) == 0 {
			continue
		}

		klog.V(90).Infof("Running node command %v on %q through machine-config-daemon pod %s/%s",
			command, nodeName, daemon.Namespace, daemon.Name)

		builder := pod.NewBuilder(spoke, daemon.Name, daemon.Namespace, daemon.Spec.Containers[0].Image)
		builder.Definition = daemon.DeepCopy()

		var stdout, stderr bytes.Buffer

		options := corev1.PodExecOptions{
			Container: daemon.Spec.Containers[0].Name,
			Command:   append([]string{"nsenter", "--mount=/proc/1/ns/mnt", "--"}, command...),
			Stdout:    true,
			Stderr:    true,
		}

		err = builder.ExecCommandWithContext(ctx, options, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
		if err != nil {
			return "", fmt.Errorf("running node %q command through pod %s/%s: %w (stderr: %s)",
				nodeName, daemon.Namespace, daemon.Name, err, stderr.String())
		}

		return stdout.String(), nil
	}

	return "", fmt.Errorf("%w found on node %q", errNodeDaemonUnavailable, nodeName)
}

// normalizeBootID returns bootID trimmed, lowercased, and without hyphens.
func normalizeBootID(bootID string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(bootID), "-", ""))
}

// parseJournalBootIDs extracts ordered, normalized boot IDs from journalctl --list-boots output.
// It returns an error for invalid, duplicate, unordered, or missing current boot entries.
func parseJournalBootIDs(output string) ([]string, error) {
	var bootIDs []string

	seen := make(map[string]bool)
	lastIndex := 0

	for _, line := range strings.Split(output, "\n") {
		parts := strings.Fields(line)
		if len(parts) == 0 || parts[0] == "IDX" {
			continue
		}

		if len(parts) < 2 {
			return nil, fmt.Errorf("unexpected journal boot entry %q", line)
		}

		index, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil, fmt.Errorf("invalid journal boot index %q: %w", parts[0], err)
		}

		bootID := normalizeBootID(parts[1])
		if len(bootID) != 32 || strings.Trim(bootID, "0123456789abcdef") != "" || seen[bootID] {
			return nil, fmt.Errorf("invalid or duplicate journal boot ID %q", parts[1])
		}

		if len(bootIDs) > 0 && index <= lastIndex {
			return nil, fmt.Errorf("journal boot entries are not in order")
		}

		seen[bootID] = true
		lastIndex = index

		bootIDs = append(bootIDs, bootID)
	}

	if len(bootIDs) == 0 || lastIndex != 0 {
		return nil, fmt.Errorf("journal does not include the current boot")
	}

	klog.V(90).Infof("Parsed %d retained boot IDs from the node journal", len(bootIDs))

	return bootIDs, nil
}

// countNodeReboots returns the number of boots after before's boot ID in after's retained history.
// It returns an error if the node UID changed or the baseline boot is no longer retained.
func countNodeReboots(before, after nodeBootSnapshot) (int, error) {
	if before.UID != after.UID {
		return 0, fmt.Errorf("node %q was replaced", before.Node)
	}

	for index, bootID := range after.BootIDs {
		if bootID == before.BootID {
			return len(after.BootIDs) - index - 1, nil
		}
	}

	return 0, errors.New("the baseline boot is missing from retained journal history")
}
