package rdscoreupdatecommon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

var errImageCaptureUnstable = errors.New("node boot changed during image collection")

// cachedImage describes one CRI image and its reported references and pin state.
type cachedImage struct {
	ID          string   `json:"id"`
	RepoTags    []string `json:"repoTags,omitempty"`
	RepoDigests []string `json:"repoDigests,omitempty"`
	Pinned      *bool    `json:"pinned,omitempty"`
}

type nodeImageSnapshot struct {
	Node       string        `json:"node"`
	UID        types.UID     `json:"node_uid"`
	BootID     string        `json:"boot_id"`
	StartedAt  time.Time     `json:"started_at"`
	CapturedAt time.Time     `json:"captured_at"`
	Images     []cachedImage `json:"images"`
}

type nodeImageResult struct {
	snapshot nodeImageSnapshot
	err      error
}

// captureNodeImages captures CRI image inventories on nodes in parallel using the spoke client.
// It returns one result per node, including errors for failed or canceled captures.
func captureNodeImages(ctx context.Context, spoke *clients.Settings, nodes []corev1.Node) map[string]nodeImageResult {
	results := make(map[string]nodeImageResult, len(nodes))
	semaphore := make(chan struct{}, bootParallelism)

	var (
		mutex   sync.Mutex
		workers sync.WaitGroup
	)

	for _, node := range nodes {
		workers.Add(1)

		go func(node corev1.Node) {
			defer workers.Done()

			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				mutex.Lock()
				results[node.Name] = nodeImageResult{err: ctx.Err()}
				mutex.Unlock()

				return
			}

			snapshot, err := captureNodeImagesWithRetry(ctx, spoke, node.Name, node.UID)

			mutex.Lock()
			results[node.Name] = nodeImageResult{snapshot: snapshot, err: err}
			mutex.Unlock()
		}(node)
	}

	workers.Wait()

	return results
}

// captureNodeImagesWithRetry captures a node inventory, retrying transient API, pod, and network failures.
// It returns the snapshot or the final error within the caller's context and capture timeout.
func captureNodeImagesWithRetry(
	ctx context.Context, spoke *clients.Settings, nodeName string, expectedUID types.UID) (nodeImageSnapshot, error) {
	var (
		snapshot nodeImageSnapshot
		lastErr  error
		attempt  int
	)

	err := wait.PollUntilContextTimeout(ctx, bootRetryInterval, imageCaptureTimeout, true,
		func(attemptCtx context.Context) (bool, error) {
			attempt++
			requestCtx, cancel := context.WithTimeout(attemptCtx, bootRequestTimeout)

			var captureErr error

			snapshot, captureErr = captureNodeImagesOnce(requestCtx, spoke, nodeName, expectedUID)

			cancel()

			if captureErr == nil {
				klog.Infof("Captured %d cached images for node %q on attempt %d", len(snapshot.Images), nodeName, attempt)

				return true, nil
			}

			if !isRetryableImageCaptureError(captureErr) {
				return false, captureErr
			}

			lastErr = captureErr
			klog.Warningf("Image inventory collection for node %q failed on attempt %d; retrying: %v",
				nodeName, attempt, captureErr)

			return false, nil
		})
	if err != nil {
		if lastErr != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return nodeImageSnapshot{}, fmt.Errorf("capturing image inventory on %q: %w; last error: %w", nodeName, err, lastErr)
		}

		return nodeImageSnapshot{}, fmt.Errorf("capturing image inventory on %q: %w", nodeName, err)
	}

	return snapshot, nil
}

// isRetryableImageCaptureError identifies temporary API, daemon, boot, and CRI connection failures.
func isRetryableImageCaptureError(err error) bool {
	if isRetryableAPIError(err) || apierrors.IsNotFound(err) || errors.Is(err, errNodeDaemonUnavailable) ||
		errors.Is(err, errImageCaptureUnstable) {
		return true
	}

	message := strings.ToLower(err.Error())

	return strings.Contains(message, "rpc error: code = unavailable") ||
		strings.Contains(message, "connect: connection refused") ||
		strings.Contains(message, "dial unix /var/run/crio/crio.sock: connect: no such file")
}

// captureNodeImagesOnce reads a node's CRI inventory and verifies its UID and boot remain stable.
// It returns a snapshot or an error for an unavailable node, command, or invalid inventory.
func captureNodeImagesOnce(
	ctx context.Context, spoke *clients.Settings, nodeName string, expectedUID types.UID) (nodeImageSnapshot, error) {
	started := time.Now().UTC()

	node, err := spoke.K8sClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nodeImageSnapshot{}, err
	}

	if node.UID != expectedUID {
		return nodeImageSnapshot{}, fmt.Errorf("node %q was replaced (UID %s, expected %s)", nodeName, node.UID, expectedUID)
	}

	bootID := normalizeBootID(node.Status.NodeInfo.BootID)
	if bootID == "" {
		return nodeImageSnapshot{}, fmt.Errorf("node %q has no boot ID", nodeName)
	}

	output, err := execNodeCommand(ctx, spoke, nodeName, []string{"crictl", "images", "-o", "json"})
	if err != nil {
		return nodeImageSnapshot{}, err
	}

	images, err := parseCachedImages(output)
	if err != nil {
		return nodeImageSnapshot{}, fmt.Errorf("parsing image inventory on node %q: %w", nodeName, err)
	}

	latest, err := spoke.K8sClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nodeImageSnapshot{}, err
	}

	if latest.UID != node.UID {
		return nodeImageSnapshot{}, fmt.Errorf("node %q was replaced during image collection", nodeName)
	}

	if normalizeBootID(latest.Status.NodeInfo.BootID) != bootID {
		return nodeImageSnapshot{}, fmt.Errorf("%w on node %q", errImageCaptureUnstable, nodeName)
	}

	return nodeImageSnapshot{
		Node: nodeName, UID: node.UID, BootID: bootID, StartedAt: started, CapturedAt: time.Now().UTC(), Images: images,
	}, nil
}

// parseCachedImages parses crictl's JSON image list and preserves full IDs, references, and reported pin states.
// It returns sorted images or an error for invalid data, missing IDs, or duplicate IDs.
func parseCachedImages(output string) ([]cachedImage, error) {
	var response struct {
		Images json.RawMessage `json:"images"`
	}

	if err := json.Unmarshal([]byte(output), &response); err != nil {
		return nil, fmt.Errorf("invalid crictl image JSON: %w", err)
	}

	if len(response.Images) == 0 {
		return nil, errors.New("crictl image JSON has no images field")
	}

	var images []cachedImage
	if err := json.Unmarshal(response.Images, &images); err != nil {
		return nil, fmt.Errorf("invalid crictl images: %w", err)
	}

	seen := make(map[string]bool, len(images))
	for index := range images {
		image := &images[index]
		image.ID = strings.TrimSpace(image.ID)

		if image.ID == "" || seen[image.ID] {
			return nil, fmt.Errorf("missing or duplicate image ID %q", image.ID)
		}

		seen[image.ID] = true
		slices.Sort(image.RepoTags)
		image.RepoTags = slices.Compact(image.RepoTags)
		slices.Sort(image.RepoDigests)
		image.RepoDigests = slices.Compact(image.RepoDigests)
	}

	slices.SortFunc(images, func(left, right cachedImage) int { return strings.Compare(left.ID, right.ID) })

	return images, nil
}
