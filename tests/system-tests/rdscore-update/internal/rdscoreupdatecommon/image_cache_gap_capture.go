package rdscoreupdatecommon

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// signalImageGap wakes a worker or waiter without blocking the CGU watcher.
func signalImageGap(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}

// policyQueued gives a real policy capture priority over an in-flight diagnostic capture.
func (monitor *imageGapMonitor) policyQueued() {
	monitor.mutex.Lock()
	monitor.policyPending++

	cancel := monitor.cancelCapture
	if cancel != nil {
		monitor.preempted = true
	}
	monitor.mutex.Unlock()

	if cancel != nil {
		cancel()
	}
}

// policyFinished lets deferred diagnostics run after policy observations have drained.
func (monitor *imageGapMonitor) policyFinished() {
	monitor.mutex.Lock()
	if monitor.policyPending > 0 {
		monitor.policyPending--
	}
	monitor.mutex.Unlock()

	signalImageGap(monitor.wake)
	signalImageGap(monitor.changed)
}

// requestCheckpoint coalesces repeated watch errors and limits retries by actual capture start time.
// The first gap and the post-CGU checkpoint are exceptions to the retry cooldown.
func (monitor *imageGapMonitor) requestCheckpoint(cgu string, completion bool) {
	monitor.mutex.Lock()
	if monitor.closing {
		monitor.mutex.Unlock()

		return
	}

	now := monitor.now()

	kind := "gap"
	if completion {
		kind = "gap-completion"
	} else if monitor.requested[cgu] {
		kind = "gap-retry"
	}

	if !completion {
		monitor.requested[cgu] = true
		if (monitor.running && monitor.runningCGU == cgu) ||
			(kind == "gap-retry" && !monitor.lastStarted.IsZero() && now.Sub(monitor.lastStarted) < gapCaptureInterval) {
			monitor.mutex.Unlock()

			return
		}
	}

	previous, exists := monitor.requests[cgu]
	if exists && (!completion || previous.kind == "gap-completion") {
		monitor.mutex.Unlock()

		return
	}

	monitor.sequence++
	monitor.requests[cgu] = imageGapRequest{cgu: cgu, kind: kind, requestedAt: now.UTC(), sequence: monitor.sequence}
	monitor.mutex.Unlock()

	signalImageGap(monitor.wake)
	signalImageGap(monitor.changed)
}

// finishCGU records the watch boundary and requests a capture that starts after it.
func (monitor *imageGapMonitor) finishCGU(cgu string) {
	monitor.mutex.Lock()

	window := monitor.windows[cgu]
	if window == nil {
		monitor.mutex.Unlock()

		return
	}

	window.finishedAt = monitor.now().UTC()
	monitor.mutex.Unlock()
	monitor.requestCheckpoint(cgu, true)
}

// captureBatch serializes image batches, so policy and diagnostic reads share the existing node concurrency limit.
// Each successful per-node result is indexed before the gate is released.
func (monitor *imageGapMonitor) captureBatch(
	ctx context.Context, cgu, kind string, requestedAt time.Time,
) (map[string]nodeImageResult, map[string]*imageGapSample) {
	select {
	case monitor.gate <- struct{}{}:
	case <-ctx.Done():
		results := failedImageBatch(monitor.owner.nodes, ctx.Err())

		return results, monitor.recordBatch(cgu, kind, requestedAt, results)
	}

	defer func() { <-monitor.gate }()

	monitor.mutex.Lock()

	batchStarted := monitor.now()
	if kind != "policy" {
		monitor.lastStarted = batchStarted
	}
	monitor.mutex.Unlock()

	capture := monitor.owner.captureImages
	if capture == nil {
		capture = captureNodeImages
	}

	results := capture(ctx, monitor.owner.spoke, monitor.owner.nodes)
	samples := monitor.recordBatch(cgu, kind, requestedAt, results)

	monitor.mutex.Lock()
	for _, sample := range samples {
		sample.AttemptedAt = batchStarted.UTC()
	}
	monitor.mutex.Unlock()

	return results, samples
}

// failedImageBatch gives every node a cancellation or gate-wait error.
func failedImageBatch(nodes []corev1.Node, err error) map[string]nodeImageResult {
	results := make(map[string]nodeImageResult, len(nodes))
	for _, node := range nodes {
		results[node.Name] = nodeImageResult{err: err}
	}

	return results
}

// nextRequest selects one coalesced checkpoint only when required policy captures are clear.
func (monitor *imageGapMonitor) nextRequest(
	parent context.Context,
) (imageGapRequest, context.Context, context.CancelFunc, bool) {
	monitor.mutex.Lock()
	defer monitor.mutex.Unlock()

	if monitor.stopping || monitor.policyPending > 0 || monitor.running || len(monitor.requests) == 0 {
		return imageGapRequest{}, nil, nil, false
	}

	for len(monitor.requests) > 0 {
		var selected imageGapRequest
		for _, request := range monitor.requests {
			if selected.cgu == "" || (request.kind == "gap-completion" && selected.kind != "gap-completion") ||
				(request.kind == selected.kind && request.sequence < selected.sequence) {
				selected = request
			}
		}

		delete(monitor.requests, selected.cgu)

		if selected.kind == "gap-retry" && !monitor.lastStarted.IsZero() &&
			monitor.now().Sub(monitor.lastStarted) < gapCaptureInterval {
			signalImageGap(monitor.changed)

			continue
		}

		ctx, cancel := context.WithTimeout(parent, imageCaptureTimeout)
		monitor.running, monitor.runningCGU, monitor.cancelCapture, monitor.preempted = true, selected.cgu, cancel, false

		return selected, ctx, cancel, true
	}

	return imageGapRequest{}, nil, nil, false
}

// run consumes diagnostic requests independently of policy events and their drain barriers.
func (monitor *imageGapMonitor) run(ctx context.Context) {
	defer close(monitor.done)

	for {
		select {
		case <-ctx.Done():
			return
		case <-monitor.stop:
			return
		case <-monitor.wake:
		}

		for {
			request, captureCtx, cancel, found := monitor.nextRequest(ctx)
			if !found {
				break
			}

			incomplete := monitor.captureCheckpoint(captureCtx, request)

			cancel()

			monitor.mutex.Lock()
			preempted := monitor.preempted && ctx.Err() == nil

			monitor.running, monitor.runningCGU, monitor.cancelCapture = false, "", nil
			if preempted && incomplete && request.kind == "gap-completion" && !monitor.stopping {
				if pending, exists := monitor.requests[request.cgu]; !exists || pending.kind != "gap-completion" {
					monitor.sequence++
					request.sequence = monitor.sequence
					monitor.requests[request.cgu] = request
				}
			}
			monitor.mutex.Unlock()
			signalImageGap(monitor.changed)
		}
	}
}

// captureCheckpoint records each node independently and persists every successful inventory when requested.
func (monitor *imageGapMonitor) captureCheckpoint(ctx context.Context, request imageGapRequest) bool {
	monitor.owner.steps.reportf("Gathering image inventory checkpoints for observation gap in CGU %s on spoke %q",
		request.cgu, monitor.owner.cluster)

	results, samples := monitor.captureBatch(ctx, request.cgu, request.kind, request.requestedAt)
	incomplete := false

	for _, node := range monitor.owner.nodes {
		result, found := results[node.Name]
		if !found {
			result.err = fmt.Errorf("no image capture result for node %q", node.Name)
		}

		if result.err != nil {
			incomplete = true

			monitor.owner.notice(fmt.Sprintf("Image gap checkpoint for node %s, CGU %s failed: %v",
				node.Name, request.cgu, result.err))

			continue
		}

		if samples[node.Name].Status != "observed" {
			incomplete = true

			monitor.owner.notice(fmt.Sprintf("Image gap checkpoint for node %s, CGU %s is invalid: %s",
				node.Name, request.cgu, samples[node.Name].Error))
		}

		if !monitor.owner.saveSnapshots {
			continue
		}

		path, err := monitor.owner.writeImageSnapshot(request.cgu, "", request.kind, result.snapshot)

		explanation := ""
		if err != nil {
			explanation = err.Error()
			monitor.owner.notice(fmt.Sprintf("Cannot save image gap checkpoint for node %s, CGU %s: %v",
				node.Name, request.cgu, err))
		}

		monitor.recordArtifact(samples[node.Name], path, explanation)
	}

	return incomplete
}

// finish waits for queued recovery captures, stops the diagnostic worker, and publishes the gap summary.
func (monitor *imageGapMonitor) finish(ctx context.Context) {
	monitor.mutex.Lock()
	monitor.closing = true
	monitor.mutex.Unlock()
	signalImageGap(monitor.wake)

	waiting := true
	for waiting {
		monitor.mutex.Lock()
		idle := !monitor.running && len(monitor.requests) == 0
		monitor.mutex.Unlock()

		if idle {
			break
		}

		select {
		case <-monitor.changed:
		case <-monitor.done:
			monitor.owner.notice("Image gap checkpoints stopped before all pending captures completed")

			waiting = false
		case <-ctx.Done():
			monitor.owner.notice(fmt.Sprintf("Timed out waiting for image gap checkpoints: %v", ctx.Err()))
			monitor.mutex.Lock()
			cancel := monitor.cancelCapture
			monitor.mutex.Unlock()

			if cancel != nil {
				cancel()
			}

			waiting = false
		}
	}

	monitor.mutex.Lock()
	monitor.stopping = true
	monitor.mutex.Unlock()
	close(monitor.stop)
	<-monitor.done

	monitor.results = monitor.summarize()
	for _, observation := range monitor.results {
		if observation.Comparison == nil || observation.Status == "unknown" {
			monitor.owner.steps.reportf("Image inventory comparison across gap for node %q is unknown: %s",
				observation.Node, observation.Error)

			continue
		}

		comparison := observation.Comparison

		pinned := fmt.Sprintf("%s to %s pinned", imageReportCount(comparison.PinnedBefore),
			imageReportCount(comparison.PinnedAfter))
		if comparison.PinComparisonStatus != "observed" {
			pinned += ", pin changes unknown"
		}

		coverage := ""
		if observation.SamplingIncomplete {
			coverage = "; sampling incomplete"
		}

		monitor.owner.steps.reportf(
			"Node %q image inventory across gap in CGUs %v: %s to %s images, %s; policy attribution unknown%s",
			observation.Node, observation.CGUs, imageReportCount(comparison.TotalBefore),
			imageReportCount(comparison.TotalAfter), pinned, coverage)
		klog.Infof("Node %q inventory gap comparison: %d image IDs added, %d removed; coverage sampled",
			observation.Node, len(comparison.Added), len(comparison.Removed))
	}
}
