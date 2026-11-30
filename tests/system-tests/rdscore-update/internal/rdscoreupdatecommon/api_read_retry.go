package rdscoreupdatecommon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	apiReadRetryInterval  = 5 * time.Second
	apiReadRetryTimeout   = 2 * time.Minute
	apiReadRequestTimeout = 30 * time.Second
)

// retryAPIRead retries a read after transient API or network errors within the context and configured time limits.
// It returns permanent errors immediately and preserves the last retryable error if the retry budget expires.
func retryAPIRead(ctx context.Context, operation string, read func(context.Context) error) error {
	return retryAPIReadWithTiming(ctx, operation, apiReadRetryInterval, apiReadRetryTimeout, apiReadRequestTimeout, read)
}

// retryAPIReadWithTiming runs read with a timeout per attempt and retries classified errors at the supplied interval.
// It returns nil on success, or a wrapped error identifying the operation and its failure.
func retryAPIReadWithTiming(
	ctx context.Context, operation string, interval, timeout, requestTimeout time.Duration,
	read func(context.Context) error) error {
	if ctx == nil {
		return fmt.Errorf("%s: context is nil", operation)
	}

	var (
		attempts int
		lastErr  error
	)

	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(pollCtx context.Context) (bool, error) {
		if err := pollCtx.Err(); err != nil {
			return false, err
		}

		attempts++
		requestCtx, cancel := context.WithTimeout(pollCtx, requestTimeout)
		readErr := read(requestCtx)

		cancel()

		if readErr == nil {
			if attempts > 1 {
				klog.Infof("%s succeeded after %d attempts", operation, attempts)
			}

			return true, nil
		}

		if err := pollCtx.Err(); err != nil {
			if isRetryableAPIError(readErr) {
				lastErr = readErr
			}

			return false, err
		}

		if !isRetryableAPIError(readErr) {
			return false, readErr
		}

		lastErr = readErr
		klog.Warningf("%s failed on attempt %d; retrying in %s: %v", operation, attempts, interval, readErr)

		return false, nil
	})
	if err == nil {
		return nil
	}

	if lastErr != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		return fmt.Errorf("%s: %w; last retryable error: %w", operation, err, lastErr)
	}

	return fmt.Errorf("%s: %w", operation, err)
}
