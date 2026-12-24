package processes

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/ptpdaemon"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/execoutput"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// PtpProcess represents one of the linuxptp processes used by the PTP daemon.
type PtpProcess string

const (
	// Ptp4l represents the ptp4l process, which is the main process implementing the PTP protocol.
	Ptp4l PtpProcess = "ptp4l"
	// Phc2sys represents the phc2sys process, which is what sends time from the precision hardware clock (PHC) to
	// the system clock.
	Phc2sys PtpProcess = "phc2sys"
	// Ts2phc represents the ts2phc process, which is what takes timestamps from a GNSS receiver and sends them to
	// the precision hardware clock (PHC).
	//nolint:staticcheck // These executable names are all being treated as single words for constant names.
	Ts2phc PtpProcess = "ts2phc"
	// Gpsd represents the gpsd process, which is what receives time from a GNSS receiver and sends it to the system clock.
	Gpsd PtpProcess = "gpsd"
	// CloudEventProxy represents the cloud-event-proxy process.
	CloudEventProxy PtpProcess = "cloud-event-pro"
	// Chronyd represents the chronyd process used for NTP fallback when PTP sync is unavailable.
	Chronyd PtpProcess = "chronyd"
)

// knownPtpProcesses is the allowlist of process names that may be interpolated into daemon-pod shell commands.
var knownPtpProcesses = map[PtpProcess]struct{}{
	Ptp4l:           {},
	Phc2sys:         {},
	Ts2phc:          {},
	Gpsd:            {},
	CloudEventProxy: {},
	Chronyd:         {},
}

// ptpProcessRegex is a regular expression that matches the name of any socket or config file in the ptp daemon pod. It
// is setup so that the first capture group is the process name, the second is the config index, and the third is config
// or socket.
var ptpProcessRegex = regexp.MustCompile(`/var/run/(ptp4l|ts2phc|phc2sys)\.(\d+)\.(config|socket)`)

// ptp4lSocketIndexRegex matches HA phc2sys -z paths such as "/var/run/ptp4l.0.socket".
var ptp4lSocketIndexRegex = regexp.MustCompile(`/var/run/ptp4l\.(\d+)\.socket`)

// daemonManagedProcesses are the linuxptp processes the PTP daemon starts and stops itself. A PtpConfig reload tears
// down and restarts every one of them on the affected node, regardless of which profile changed, so watching this set
// is enough to decide whether the daemon has reconciled a configuration change.
var daemonManagedProcesses = []PtpProcess{Ptp4l, Phc2sys, Ts2phc}

// listProcessesCommand lists every process with its PID, age in seconds, and full command line. Age is read on the
// node rather than derived from a timestamp so that comparisons are between two durations, which cancels any constant
// clock offset between the node and the test runner. That matters here because clock correctness is what the suite is
// testing.
const listProcessesCommand = "ps -eo pid=,etimes=,args="

// RunningProcess describes one running linuxptp process.
type RunningProcess struct {
	// PID is the process ID, which changes every time the daemon restarts the process.
	PID string
	// Age is how long the process has been running, as measured on the node.
	Age time.Duration
}

// NodeProcesses maps a process key to the linuxptp process running under it on one node. The key is the executable
// name joined with the config index it was started with, for example "ptp4l.0" or "phc2sys.0". Unlike the PID, the key
// is stable across restarts, which makes it usable for comparing the set of processes before and after a reload.
type NodeProcesses map[string]RunningProcess

// Keys returns the sorted process keys running on the node.
func (nodeProcesses NodeProcesses) Keys() []string {
	return slices.Sorted(maps.Keys(nodeProcesses))
}

// Baseline is the set of linuxptp processes that were running across the cluster when it was last known to be healthy.
// It is recorded by [RecordBaseline] in a BeforeEach and consumed by [WaitForProcessesReconciled], usually through
// profiles.Settle, in the matching AfterEach.
type Baseline struct {
	// RecordedAt is when the baseline was recorded, used to decide which PtpConfigs were written during the spec.
	RecordedAt time.Time
	// Nodes maps each node name to the linuxptp processes that were running on it.
	Nodes map[string]NodeProcesses
}

// validatePtpProcess rejects values that are not known process constants before they are used in shell commands.
func validatePtpProcess(process PtpProcess) error {
	if _, known := knownPtpProcesses[process]; !known {
		return fmt.Errorf("unsupported PTP process %q", process)
	}

	return nil
}

// GetPtp4lConfigByRelatedProcess returns the ptp4l.<index>.config associated with the provided related process
// (e.g., ts2phc).
// When relatedProcess is Ptp4l, it returns an error.
func GetPtp4lConfigByRelatedProcess(
	client *clients.Settings, nodeName string, relatedProcess PtpProcess) (string, error) {
	if err := validatePtpProcess(relatedProcess); err != nil {
		return "", err
	}

	if relatedProcess == Ptp4l {
		return "", fmt.Errorf("cannot get ptp4l config related to ptp4l itself")
	}

	indices, err := getRelatedIndices(client, nodeName, relatedProcess)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("%s.%s.config", Ptp4l, indices[0]), nil
}

// GetPID returns the PID of a PTP process on a node by executing a pgrep command in the ptp daemon pod. This function
// will return an error if the process is not running or the output cannot be parsed as a numeric PID.
func GetPID(client *clients.Settings, nodeName string, process PtpProcess) (string, error) {
	if err := validatePtpProcess(process); err != nil {
		return "", err
	}

	command := fmt.Sprintf("pgrep %s", process)

	output, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, command,
		ptpdaemon.WithRetries(3),
		ptpdaemon.WithRetryOnEmptyOutput(true),
		ptpdaemon.WithRetryOnError(true),
		ptpdaemon.WithRetryDelay(3*time.Second))
	if err != nil {
		return "", err
	}

	pid, ok := execoutput.LeadingPID(output)
	if !ok {
		return "", fmt.Errorf("failed to parse PID for process %s on node %s from output %q", process, nodeName, output)
	}

	return pid, nil
}

// WaitForProcessPID waits up to timeout for a PTP process to start running on a node by executing a pgrep command in
// the ptp daemon pod, polling every 3 seconds.
func WaitForProcessPID(
	client *clients.Settings, nodeName string, process PtpProcess, timeout time.Duration) (string, error) {
	var (
		pid string
		err error
	)

	err = wait.PollUntilContextTimeout(
		context.TODO(), 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			// Since GetPID returns an error when the process is not running, we just loop until it does not
			// return an error, or the timeout is reached.
			pid, err = GetPID(client, nodeName, process)

			return err == nil, nil
		})
	if err != nil {
		return "", err
	}

	return pid, nil
}

// GMProcessPIDs records the PIDs of the processes on a T-GM node at a point in time, so that after disrupting one of
// them a test can tell which processes were actually restarted.
type GMProcessPIDs struct {
	TS2phc  string
	Phc2sys string
	// Ptp4l holds the PIDs of the ptp4l processes related to ts2phc.
	Ptp4l []string
}

// GetGMProcessPIDs returns the current PIDs of the ts2phc, phc2sys and related ptp4l processes on a T-GM node.
func GetGMProcessPIDs(client *clients.Settings, nodeName string) (GMProcessPIDs, error) {
	ts2phcPID, err := GetPID(client, nodeName, Ts2phc)
	if err != nil {
		return GMProcessPIDs{}, fmt.Errorf("failed to get ts2phc PID on node %s: %w", nodeName, err)
	}

	phc2sysPID, err := GetPID(client, nodeName, Phc2sys)
	if err != nil {
		return GMProcessPIDs{}, fmt.Errorf("failed to get phc2sys PID on node %s: %w", nodeName, err)
	}

	ptp4lPIDs, err := GetPtp4lPIDsByRelatedProcess(client, nodeName, Ts2phc, true)
	if err != nil {
		return GMProcessPIDs{}, fmt.Errorf("failed to get ptp4l PIDs on node %s: %w", nodeName, err)
	}

	return GMProcessPIDs{TS2phc: ts2phcPID, Phc2sys: phc2sysPID, Ptp4l: ptp4lPIDs}, nil
}

// GetPtp4lPIDsByRelatedProcess returns the PIDs of all ptp4l processes on a node that are related (or not) to a
// specific PTP process.
//
// The assumption is that there will be potentially multiple ptp4l processes running on a node, but for other PTP
// processes, there can be at most one per node. When related is true, this function finds the single ptp4l process that
// is related to the specified PTP process. When related is false, this function finds all ptp4l processes that are not
// related to the specified PTP process.
//
// This means that in environments with only one PTP profile (and therefore only one ptp4l process), this function
// always returns an empty slice if related is false. This is because then the processes must be related to the one
// ptp4l process.
func GetPtp4lPIDsByRelatedProcess(
	client *clients.Settings, nodeName string, relatedProcess PtpProcess, related bool) ([]string, error) {
	if err := validatePtpProcess(relatedProcess); err != nil {
		return nil, err
	}

	if relatedProcess == Ptp4l {
		return nil, fmt.Errorf("cannot get ptp4l PIDs related or not related to itself")
	}

	if _, err := GetPID(client, nodeName, relatedProcess); err != nil {
		return nil, fmt.Errorf("related process %s is not running on node %s: %w", relatedProcess, nodeName, err)
	}

	indices, err := getRelatedIndices(client, nodeName, relatedProcess)
	if err != nil {
		return nil, err
	}

	indicesPattern := strings.Join(indices, "|")

	// Resolve PIDs via ptp4l -f /var/run/ptp4l.<index>.config and execoutput.LinesAsPIDs instead of
	// pgrep -a | grep | cut. MCO-prefixed pod exec output can make that pipeline exit successfully while
	// yielding non-numeric tokens (or missing a process that never started), so we match the ptp4l
	// executable plus config path explicitly and parse PIDs from noise.
	var getPIDsCommand string
	if related {
		getPIDsCommand = fmt.Sprintf(
			"pgrep -f 'ptp4l -f /var/run/ptp4l\\.(%s)\\.config'", indicesPattern)
	} else {
		// Treat pgrep "no match" (exit 1) as success so a missing process on the last config does not
		// fail the whole loop and discard PIDs found for earlier configs.
		getPIDsCommand = fmt.Sprintf(
			"ls -1 /var/run/ptp4l.*.config 2>/dev/null | grep -vE 'ptp4l\\.(%s)\\.config$' | "+
				"while read -r cfg; do pgrep -f \"ptp4l -f $cfg\" || [ $? -eq 1 ]; done",
			indicesPattern)
	}

	execOpts := []ptpdaemon.ExecCommandOption{ptpdaemon.WithRetries(3)}
	// Unrelated lookup legitimately returns no output on single-profile nodes. Related lookup retries on
	// empty output and on pgrep exit 1 (no match / transient miss) so a process that is about to appear
	// is not treated as a hard failure on the first attempt.
	if related {
		execOpts = append(execOpts,
			ptpdaemon.WithRetryOnEmptyOutput(true),
			ptpdaemon.WithRetryOnError(true),
			ptpdaemon.WithRetryDelay(3*time.Second),
		)
	}

	output, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, getPIDsCommand, execOpts...)
	if err != nil {
		return nil, err
	}

	pids := execoutput.LinesAsPIDs(output)
	if related && len(pids) == 0 {
		return nil, fmt.Errorf(
			"no ptp4l PIDs related to %s found on node %s from output %q", relatedProcess, nodeName, output)
	}

	return pids, nil
}

// KillProcessByPID kills a process on a node by executing a kill -9 command in the ptp daemon pod. Unlike
// [KillPtpProcess] this function accepts the PID, not the process name.
func KillProcessByPID(client *clients.Settings, nodeName string, pid string) error {
	pid = strings.TrimSpace(pid)
	if !execoutput.IsNumericPID(pid) {
		return fmt.Errorf("invalid PID %q for kill on node %s", pid, nodeName)
	}

	command := fmt.Sprintf("kill -9 %s", pid)

	_, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, command)
	if err != nil {
		return err
	}

	return nil
}

// KillPtpProcess kills a PTP process on a node by executing a kill command in the ptp daemon pod.
func KillPtpProcess(client *clients.Settings, nodeName string, process PtpProcess) error {
	if err := validatePtpProcess(process); err != nil {
		return err
	}

	command := fmt.Sprintf("pkill %s", string(process))

	_, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, command)
	if err != nil {
		return err
	}

	return nil
}

// KillPtpProcessMultipleTimes kills a PTP process on a node multiple times by executing a pkill command in the ptp
// daemon pod. It waits for 1 second after failed attempts before trying again.
func KillPtpProcessMultipleTimes(client *clients.Settings, nodeName string, process PtpProcess, times int) error {
	for i := 0; i < times; i++ {
		err := KillPtpProcess(client, nodeName, process)
		if err != nil {
			klog.V(tsparams.LogLevel).Infof("Failed to kill process %s: %v", process, err)

			time.Sleep(1 * time.Second)
		}
	}

	return nil
}

// IsProcessRunning checks if a PTP process is running on a node by executing a pgrep command in the ptp daemon pod. It
// returns true if the process is running, false if it is not, and an error if the command fails. It will retry the
// command up to 3 times.
func IsProcessRunning(client *clients.Settings, nodeName string, process PtpProcess) (bool, error) {
	if err := validatePtpProcess(process); err != nil {
		return false, err
	}

	const notFoundOutput = "not found"

	command := fmt.Sprintf("pgrep %s || echo \"%s\"", process, notFoundOutput)

	output, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, command,
		ptpdaemon.WithRetries(3), ptpdaemon.WithRetryOnError(true))
	if err != nil {
		return false, fmt.Errorf("failed to check if process %s is running: %w", process, err)
	}

	klog.V(tsparams.LogLevel).Infof("Output from pgrep %s on node %s: %q", process, nodeName, output)

	if strings.Contains(output, notFoundOutput) {
		return false, nil
	}

	return true, nil
}

// WaitForProcessRunning waits up to timeout for a PTP process to start running on a node by executing a pgrep command
// in the ptp daemon pod, polling every 3 seconds.
func WaitForProcessRunning(
	client *clients.Settings, nodeName string, process PtpProcess, running bool, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(
		context.TODO(), 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			isRunning, err := IsProcessRunning(client, nodeName, process)
			if err != nil {
				return false, fmt.Errorf("failed to check if process %s is running: %w", process, err)
			}

			return isRunning == running, nil
		})
	if err != nil {
		return fmt.Errorf("failed to wait for process %s to be running=%t on node %s: %w", process, running, nodeName, err)
	}

	return nil
}

// RecordBaseline records the linuxptp processes running on every node that runs a PTP daemon, together with the time
// of the recording.
//
// It must be called once the cluster is known to be healthy, which in practice means after the BeforeEach lock check.
// A baseline recorded while the daemon is midway through a reload holds only the processes that happen to be up at
// that moment, and would then be an unreachable target for [WaitForProcessesReconciled].
func RecordBaseline(client *clients.Settings) (*Baseline, error) {
	nodes, err := ptpdaemon.ListPtpDaemonNodes(client)
	if err != nil {
		return nil, fmt.Errorf("failed to list PTP daemon nodes to record the process baseline: %w", err)
	}

	baseline := &Baseline{RecordedAt: time.Now(), Nodes: make(map[string]NodeProcesses, len(nodes))}

	for _, node := range nodes {
		nodeName := node.Definition.Name

		nodeProcesses, err := recordNodeProcesses(client, nodeName)
		if err != nil {
			return nil, err
		}

		baseline.Nodes[nodeName] = nodeProcesses
	}

	return baseline, nil
}

// WaitForProcessesReconciled waits until every provided node is running exactly the processes recorded in the
// baseline and all of them were started after the given time. It polls every 10 seconds until the timeout.
//
// Both conditions are needed. Requiring the processes to be newer than the write proves the daemon has acted on it,
// which neither the process status metric nor the clock state metric can show while a reload is still queued.
// Requiring the key set to match proves the reconciliation finished: the daemon stops every process before starting
// any, and it staggers the restarts by several seconds, so a check that only looked at the processes currently up
// would pass during that window while most of them were still missing.
func WaitForProcessesReconciled(
	client *clients.Settings,
	nodeNames []string,
	baseline *Baseline,
	since time.Time,
	timeout time.Duration) error {
	if baseline == nil {
		return fmt.Errorf("cannot wait for processes to reconcile without a baseline recorded by RecordBaseline")
	}

	if len(nodeNames) == 0 {
		return nil
	}

	var lastErr error

	err := wait.PollUntilContextTimeout(
		context.TODO(), 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			lastErr = checkProcessesReconciled(client, nodeNames, baseline, since)
			if lastErr != nil {
				klog.V(tsparams.LogLevel).Infof("Daemon has not reconciled its processes yet: %v", lastErr)

				return false, nil
			}

			return true, nil
		})
	if err != nil {
		// The error from the last check says which node and process blocked reconciliation, which is far more
		// useful than the bare timeout, so prefer it when there is one.
		if lastErr != nil {
			return fmt.Errorf("failed to wait for the daemon to reconcile its processes after %s: %w", timeout, lastErr)
		}

		return fmt.Errorf("failed to wait for the daemon to reconcile its processes after %s: %w", timeout, err)
	}

	return nil
}

// getRelatedIndices returns the ptp4l config index numbers associated with relatedProcess on a node.
// For phc2sys, HA profiles reference related ptp4l instances via -z /var/run/ptp4l.<n>.socket on the cmdline; those
// socket indices are preferred. Same-index /var/run/phc2sys.*.config fallback is used only when the cmdline was
// successfully read and contains no -z sockets (non-HA). Cmdline/pgrep failures are returned so HA nodes are not
// silently remapped to the wrong ptp4l index. Other processes always use the same-index config lookup.
func getRelatedIndices(client *clients.Settings, nodeName string, relatedProcess PtpProcess) ([]string, error) {
	if err := validatePtpProcess(relatedProcess); err != nil {
		return nil, err
	}

	if relatedProcess == Phc2sys {
		indices, err := getPhc2sysRelatedPtp4lIndicesFromSockets(client, nodeName)

		useIndices, fallbackToConfig, err := classifyPhc2sysSocketLookup(indices, err)
		if err != nil {
			return nil, err
		}

		if !fallbackToConfig {
			return useIndices, nil
		}

		klog.V(tsparams.LogLevel).Infof(
			"phc2sys cmdline on node %s has no -z ptp4l sockets; using same-index config fallback",
			nodeName)
	}

	return getRelatedIndicesFromConfig(client, nodeName, relatedProcess)
}

// classifyPhc2sysSocketLookup distinguishes HA socket indices, confirmed non-HA (empty successful lookup), and hard
// failures that must not fall back to same-index config.
func classifyPhc2sysSocketLookup(
	indices []string, err error) (useIndices []string, fallbackToConfig bool, outErr error) {
	if err != nil {
		return nil, false, err
	}

	if len(indices) == 0 {
		return nil, true, nil
	}

	return indices, false, nil
}

// getPhc2sysRelatedPtp4lIndicesFromSockets reads the phc2sys cmdline and returns ptp4l indices from -z socket paths.
// A successful read with no socket paths returns an empty slice and a nil error (non-HA). Exec or cmdline read
// failures return an error and must not be treated as non-HA.
func getPhc2sysRelatedPtp4lIndicesFromSockets(client *clients.Settings, nodeName string) ([]string, error) {
	// Read /proc/<pid>/cmdline after resolving PID with pgrep -n so we avoid pgrep -a pipelines that MCO log
	// prefixes can pollute, while still seeing HA socket arguments on the process command line.
	getCmdlineCommand := `pid=$(pgrep -n phc2sys) && tr '\0' ' ' < /proc/$pid/cmdline`

	output, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, getCmdlineCommand,
		ptpdaemon.WithRetries(3),
		ptpdaemon.WithRetryOnEmptyOutput(true),
		ptpdaemon.WithRetryOnError(true),
		ptpdaemon.WithRetryDelay(3*time.Second))
	if err != nil {
		return nil, fmt.Errorf("failed to read phc2sys cmdline on node %s: %w", nodeName, err)
	}

	return ptp4lSocketIndicesFromCmdline(output), nil
}

// ptp4lSocketIndicesFromCmdline returns unique ptp4l config indices referenced by /var/run/ptp4l.<n>.socket paths.
func ptp4lSocketIndicesFromCmdline(cmdline string) []string {
	matches := ptp4lSocketIndexRegex.FindAllStringSubmatch(cmdline, -1)
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(matches))
	indices := make([]string, 0, len(matches))

	for _, match := range matches {
		if len(match) < 2 {
			continue
		}

		index := match[1]
		if _, exists := seen[index]; exists {
			continue
		}

		seen[index] = struct{}{}
		indices = append(indices, index)
	}

	return indices
}

// getRelatedIndicesFromConfig returns the config index from /var/run/<process>.*.config (same-index relation).
func getRelatedIndicesFromConfig(
	client *clients.Settings, nodeName string, relatedProcess PtpProcess) ([]string, error) {
	getIndexCommand := fmt.Sprintf("ls -1 /var/run/%s.*.config 2>/dev/null | head -n 1", relatedProcess)

	output, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, getIndexCommand,
		ptpdaemon.WithRetries(3), ptpdaemon.WithRetryOnEmptyOutput(true))
	if err != nil {
		return nil, fmt.Errorf("failed to get index for process %s: %w", relatedProcess, err)
	}

	matches := ptpProcessRegex.FindAllStringSubmatch(output, -1)
	if len(matches) < 1 {
		return nil, fmt.Errorf("failed to get index for process %s: no matches found: %q", relatedProcess, output)
	}

	var indices []string

	for _, match := range matches {
		if len(match) > 2 {
			// Index 0 is the entire match, index 1 is the process name, and index 2 is the config index.
			indices = append(indices, match[2])
		}
	}

	if len(indices) == 0 {
		return nil, fmt.Errorf("failed to derive indices for process %s from output %q", relatedProcess, output)
	}

	return indices, nil
}

// checkProcessesReconciled performs a single reconciliation check across the provided nodes. It returns nil when
// every node is running the baseline process set and every process started after the given time.
func checkProcessesReconciled(
	client *clients.Settings, nodeNames []string, baseline *Baseline, since time.Time) error {
	// Elapsed is recomputed on every check so that it is compared against a process age read at roughly the same
	// moment. A process is newer than the write when it has been running for less time than has passed since.
	elapsed := time.Since(since)

	for _, nodeName := range nodeNames {
		expected, ok := baseline.Nodes[nodeName]
		if !ok {
			return fmt.Errorf("no baseline processes recorded for node %s", nodeName)
		}

		actual, err := recordNodeProcesses(client, nodeName)
		if err != nil {
			return err
		}

		if !slices.Equal(expected.Keys(), actual.Keys()) {
			return fmt.Errorf("node %s is running processes %v but expected %v",
				nodeName, actual.Keys(), expected.Keys())
		}

		for key, process := range actual {
			if process.Age >= elapsed {
				return fmt.Errorf(
					"node %s process %s (pid %s) has been running for %s, which is longer than the %s since "+
						"the PtpConfig was written, so the daemon has not restarted it yet",
					nodeName, key, process.PID, process.Age, elapsed)
			}
		}
	}

	return nil
}

// recordNodeProcesses records the linuxptp processes running on a single node.
func recordNodeProcesses(client *clients.Settings, nodeName string) (NodeProcesses, error) {
	output, err := ptpdaemon.ExecuteCommandInPtpDaemonPod(client, nodeName, listProcessesCommand,
		ptpdaemon.WithRetries(3),
		ptpdaemon.WithRetryOnError(true),
		ptpdaemon.WithRetryOnEmptyOutput(true),
		ptpdaemon.WithRetryDelay(3*time.Second))
	if err != nil {
		return nil, fmt.Errorf("failed to list processes on node %s: %w", nodeName, err)
	}

	nodeProcesses := make(NodeProcesses)

	for line := range strings.SplitSeq(output, "\n") {
		key, process, ok := parseProcessLine(line)
		if !ok {
			continue
		}

		nodeProcesses[key] = process
	}

	return nodeProcesses, nil
}

// parseProcessLine parses one line of [listProcessesCommand] output into a [NodeProcesses] entry. It returns false
// when the line is malformed or is not one of the [daemonManagedProcesses].
func parseProcessLine(line string) (string, RunningProcess, bool) {
	fields := strings.Fields(line)

	// A usable line is the PID, the age, and at least the executable.
	if len(fields) < 3 {
		return "", RunningProcess{}, false
	}

	pid, ageSeconds, args := fields[0], fields[1], fields[2:]

	seconds, err := strconv.Atoi(ageSeconds)
	if err != nil {
		return "", RunningProcess{}, false
	}

	process, ok := matchDaemonManagedProcess(args)
	if !ok {
		return "", RunningProcess{}, false
	}

	key := string(process)

	// The daemon runs one ptp4l per profile, so the executable name alone is not unique. The config index it was
	// started with is, and unlike the PID it survives a restart.
	if matches := ptpProcessRegex.FindStringSubmatch(strings.Join(args, " ")); matches != nil {
		key = fmt.Sprintf("%s.%s", process, matches[2])
	}

	return key, RunningProcess{PID: pid, Age: time.Duration(seconds) * time.Second}, true
}

// matchDaemonManagedProcess returns the daemon-managed process the command line belongs to. The executable is located
// by scanning the arguments rather than taking the first one, because the daemon launches these processes through
// chrt.
func matchDaemonManagedProcess(args []string) (PtpProcess, bool) {
	for _, arg := range args {
		// Only the executable itself is considered, so that a process referencing another process's config or
		// socket path is not mistaken for it.
		base := arg[strings.LastIndex(arg, "/")+1:]

		for _, process := range daemonManagedProcesses {
			if base == string(process) {
				return process, true
			}
		}
	}

	return "", false
}
