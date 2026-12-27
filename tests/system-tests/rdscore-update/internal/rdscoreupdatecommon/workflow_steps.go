package rdscoreupdatecommon

import (
	"fmt"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	"k8s.io/klog/v2"
)

// workflowStepReporter serializes steps from the CGU watcher and the observation workers.
// Enqueuing does not wait for the Ginkgo reporter or the log output.
type workflowStepReporter struct {
	mutex  sync.Mutex
	ready  *sync.Cond
	steps  []string
	closed bool
	done   chan struct{}
	once   sync.Once
	emit   func(string)
}

// newWorkflowStepReporter starts a worker which emits steps until finish is called.
func newWorkflowStepReporter(emit func(string)) *workflowStepReporter {
	reporter := &workflowStepReporter{done: make(chan struct{}), emit: emit}
	reporter.ready = sync.NewCond(&reporter.mutex)

	go reporter.run()

	return reporter
}

// reportf queues one step without blocking on output. A nil reporter disables step reporting.
func (reporter *workflowStepReporter) reportf(format string, args ...interface{}) {
	if reporter == nil {
		return
	}

	message := fmt.Sprintf(format, args...)

	reporter.mutex.Lock()
	defer reporter.mutex.Unlock()

	if reporter.closed {
		return
	}

	reporter.steps = append(reporter.steps, message)
	reporter.ready.Signal()
}

// run emits queued steps in order and stops only after the queue has been drained.
func (reporter *workflowStepReporter) run() {
	defer close(reporter.done)
	defer GinkgoRecover()

	for {
		reporter.mutex.Lock()
		for len(reporter.steps) == 0 && !reporter.closed {
			reporter.ready.Wait()
		}

		steps := reporter.steps
		reporter.steps = nil
		closed := reporter.closed
		reporter.mutex.Unlock()

		for _, step := range steps {
			reporter.emit(step)
		}

		if closed {
			return
		}
	}
}

// finish prevents further steps and waits for all previously queued steps to be emitted.
func (reporter *workflowStepReporter) finish() {
	if reporter == nil {
		return
	}

	reporter.once.Do(func() {
		reporter.mutex.Lock()
		reporter.closed = true
		reporter.ready.Signal()
		reporter.mutex.Unlock()
	})

	<-reporter.done
}

// emitWorkflowStep records a Ginkgo step and mirrors it to the live log when Ginkgo is not verbose.
func emitWorkflowStep(message string) {
	By(message)

	_, reporterConfig := GinkgoConfiguration()
	if !reporterConfig.Verbose && !reporterConfig.VeryVerbose {
		klog.Infof("STEP: %s", message)
	}
}
