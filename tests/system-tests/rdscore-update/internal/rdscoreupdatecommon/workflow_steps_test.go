//go:build unit_test

package rdscoreupdatecommon

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	"github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// TestWorkflowStepsDoNotBlockCollectors checks that slow output does not hold up producers and that steps are drained.
func TestWorkflowStepsDoNotBlockCollectors(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	started := make(chan struct{})
	release := make(chan struct{})

	var releaseOnce sync.Once

	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	var emitted []string

	steps := newWorkflowStepReporter(func(message string) {
		if message == "first" {
			close(started)
			<-release
		}

		emitted = append(emitted, message)
	})

	t.Cleanup(func() {
		unblock()
		steps.finish()
	})

	steps.reportf("first")
	awaitTestSignal(t, ctx, started, "first step to reach the output")

	queued := make(chan struct{})

	go func() {
		steps.reportf("second")
		close(queued)
	}()

	awaitTestSignal(t, ctx, queued, "second step to be queued while output is blocked")

	unblock()
	steps.finish()
	require.Equal(t, []string{"first", "second"}, emitted)
}

// TestObservationSteps checks that only actual captures produce policy and final-observation steps.
func TestObservationSteps(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var emitted []string

	steps := newWorkflowStepReporter(func(message string) { emitted = append(emitted, message) })
	defer steps.finish()

	reboots := &rebootMonitor{cluster: "spoke", steps: steps, events: make(chan rebootEvent, 4), done: make(chan struct{})}
	images := &imageCacheMonitor{
		cluster: "spoke", steps: steps, events: make(chan imageCacheEvent, 4), done: make(chan struct{}),
	}
	captures := 0

	go reboots.collect(ctx, func(context.Context, *clients.Settings, []corev1.Node) map[string]nodeBootResult {
		captures++

		return nil
	})
	go images.collect(ctx)

	for _, event := range []policyTransition{
		{CGU: "default/upgrade", Policy: "skipped", Status: "skipped"},
		{CGU: "default/upgrade", Policy: "unknown", Status: "unknown"},
		{CGU: "default/upgrade", Policy: "policy-a", Status: "observed"},
		{CGU: "workflow", Policy: "post-upgrade", Status: "observed"},
	} {
		reboots.events <- rebootEvent{transition: event}

		images.events <- imageCacheEvent{transition: event}
	}

	close(reboots.events)
	close(images.events)
	awaitTestSignal(t, ctx, reboots.done, "reboot collector")
	awaitTestSignal(t, ctx, images.done, "image collector")
	steps.finish()

	require.Equal(t, 2, captures)
	require.ElementsMatch(t, []string{
		`Gathering reboot counts for policy "policy-a" in CGU default/upgrade on spoke "spoke"`,
		`Gathering pinned-image counts for policy "policy-a" in CGU default/upgrade on spoke "spoke"`,
		`Gathering final reboot counts for spoke "spoke"`,
		`Gathering final pinned-image counts for spoke "spoke"`,
	}, emitted)
}

// TestWorkflowStepVisibleWithoutVerbose checks live output before a Ginkgo spec returns and its recorded By event.
func TestWorkflowStepVisibleWithoutVerbose(t *testing.T) {
	const marker = "RDS workflow step is visible"

	if os.Getenv("RDSCORE_STEP_SUBPROCESS") == "1" {
		ginkgo.Describe("workflow step output", func() {
			ginkgo.It("records a step while the spec is running", func() {
				steps := newWorkflowStepReporter(emitWorkflowStep)
				defer steps.finish()

				steps.reportf(marker)

				var acknowledgement [1]byte

				_, err := os.Stdin.Read(acknowledgement[:])
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				found := false

				for _, event := range ginkgo.CurrentSpecReport().SpecEvents {
					if event.SpecEventType == types.SpecEventByStart && event.Message == marker {
						found = true
					}
				}

				gomega.Expect(found).To(gomega.BeTrue(), "the step must be recorded in the Ginkgo timeline")
			})
		})
		gomega.RegisterFailHandler(ginkgo.Fail)
		ginkgo.RunSpecs(t, "workflow step output")

		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkflowStepVisibleWithoutVerbose$")

	cmd.Env = append(os.Environ(), "RDSCORE_STEP_SUBPROCESS=1")
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)

	cmd.Stderr = cmd.Stdout
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	lines := make(chan string)
	go func() {
		defer close(lines)

		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		select {
		case line, open := <-lines:
			require.True(t, open, "the Ginkgo spec exited before the step was logged")

			if strings.Contains(line, "STEP: "+marker) {
				_, err = io.WriteString(input, "x")
				require.NoError(t, err)
				require.NoError(t, input.Close())
				require.NoError(t, cmd.Wait())

				return
			}
		case <-ctx.Done():
			t.Fatalf("the step was not logged while the spec was running: %v", ctx.Err())
		}
	}
}
