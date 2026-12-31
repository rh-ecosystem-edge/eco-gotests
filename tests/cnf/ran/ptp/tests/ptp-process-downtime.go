package tests

import (
	"context"
	"fmt"
	"math"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	eventptp "github.com/redhat-cne/sdk-go/pkg/event/ptp"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ptp"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/querier"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranparam"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/version"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/consumer"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/daemonlogs"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/events"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/iface"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/metrics"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/processes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/profiles"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/ptpdaemon"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"k8s.io/klog/v2"
)

// The process downtime threshold cases cover FUNC-TGM007. From PTP operator 5.1 the linuxptp-daemon only reports a sync
// state or clock class change when a process it restarts stays down for longer than its entry in
// spec.profile[].ptpClockThreshold.processDowntimeThresholds. Each case sets the thresholds on the GM profile so the
// existing configuration cannot interfere, and asserts the relevant events and metrics at each transition rather than
// a single signal, so an unexpected change in any of them fails the test.
//
// Note: at the time of writing the PTP operator does not implement processDowntimeThresholds yet, so these cases have
// not been run against a cluster. The 5.1 version gate reflects the planned release and may need updating once the
// feature lands.
var _ = Describe("PTP Process Downtime Thresholds", Label(tsparams.LabelProcessRestart), func() {
	var (
		prometheusAPI   prometheusv1.API
		savedPtpConfigs []*ptp.PtpConfigBuilder
	)

	// The clock classes a T-GM reports once it is no longer traceable to its primary reference: 7 for holdover in
	// spec, 140 for holdover out of spec and 248 for freerun.
	degradedClockClasses := []metrics.PtpClockClass{
		metrics.ClockClass7, metrics.ClockClass140, metrics.ClockClass248,
	}

	BeforeEach(func() {
		By("checking the PTP operator version supports process downtime thresholds")

		inRange, err := version.IsVersionStringInRange(
			RANConfig.Spoke1OperatorVersions[ranparam.PTP], "5.1.0-0", "")
		Expect(err).ToNot(HaveOccurred(), "Failed to check PTP version range")

		if !inRange {
			Skip("Process downtime thresholds are only supported from PTP operator 5.1")
		}

		By("creating a Prometheus API client")

		prometheusAPI, err = querier.CreatePrometheusAPIForCluster(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to create Prometheus API client")

		By("ensuring clocks are locked before testing")

		err = metrics.EnsureClocksAreLocked(prometheusAPI)
		Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked")

		By("saving PtpConfigs before testing")

		savedPtpConfigs, err = profiles.SavePtpConfigs(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to save PtpConfigs")
	})

	AfterEach(func() {
		if CurrentSpecReport().State == types.SpecStateSkipped {
			return
		}

		By("restoring PtpConfigs after testing")

		startTime := time.Now()
		changedProfiles, err := profiles.RestorePtpConfigs(RANConfig.Spoke1APIClient, savedPtpConfigs)
		Expect(err).ToNot(HaveOccurred(), "Failed to restore PtpConfigs")

		if len(changedProfiles) > 0 {
			By("waiting for profile load on nodes")

			err := daemonlogs.WaitForProfileLoadOnPTPNodes(RANConfig.Spoke1APIClient,
				daemonlogs.WithStartTime(startTime),
				daemonlogs.WithTimeout(5*time.Minute),
				daemonlogs.WithPTPVersion(RANConfig.Spoke1OperatorVersions[ranparam.PTP]))
			if err != nil {
				// Timeouts may occur if the profiles changed do not apply to all PTP nodes, so we make
				// this non-fatal. This only happens in certain scenarios in MNO clusters.
				klog.V(tsparams.LogLevel).Infof("Failed to wait for profile load on PTP nodes: %v", err)
			}
		}

		By("ensuring clocks are locked after testing")

		err = metrics.EnsureClocksAreLocked(prometheusAPI)
		Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked")
	})

	It("verifies no state change events when ts2phc restarts within the downtime threshold",
		reportxml.ID("91107"), func() {
			testRanAtLeastOnce := false

			restartTimeout := 2 * time.Minute
			observationMargin := 30 * time.Second
			changeTimeout := 2 * time.Minute
			metricSettle := 1 * time.Minute

			nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

			for _, nodeInfo := range nodeInfoMap {
				// These cases cover FUNC-TGM007, and the ptp4l config is resolved through
				// ts2phc, so they only apply to T-GM nodes.
				if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
					nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
					continue
				}

				gmProfiles := nodeInfo.GetProfilesByTypes(
					profiles.ProfileTypeGM, profiles.ProfileTypeMultiNICGM)

				testRanAtLeastOnce = true

				By("ensuring the GM profile configures processDowntimeThresholds on node " + nodeInfo.Name)

				// The AfterEach restores the original PtpConfigs, which undoes the thresholds set here.
				err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
					nodeInfo.Name, gmProfiles[0], profiles.TestProcessDowntimeThreshold,
					RANConfig.Spoke1OperatorVersions[ranparam.PTP], 5*time.Minute)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to ensure processDowntimeThresholds on node %s", nodeInfo.Name)

				gmProfile, err := gmProfiles[0].PullProfile(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to pull GM profile for node %s", nodeInfo.Name)

				thresholds := profiles.GetProcessDowntimeThresholds(gmProfile)

				configFile, err := processes.GetPtp4lConfigByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to determine ptp4l config for node %s", nodeInfo.Name)

				By("recording the baseline PIDs and restart counts on node " + nodeInfo.Name)

				baselinePIDs, err := processes.GetGMProcessPIDs(RANConfig.Spoke1APIClient, nodeInfo.Name)
				Expect(err).ToNot(HaveOccurred(), "Failed to get the baseline PIDs on node %s", nodeInfo.Name)

				baselineRestarts, err := metrics.GetRestartCounts(context.TODO(), prometheusAPI, nodeInfo.Name,
					metrics.ProcessTS2PHC, metrics.ProcessPTP4L, metrics.ProcessPHC2SYS)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the baseline restart counts on node %s", nodeInfo.Name)

				killTime := time.Now()

				By("killing the ts2phc process twice on node " + nodeInfo.Name)

				err = processes.KillPtpProcessMultipleTimes(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, 2)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to kill the ts2phc process on node %s", nodeInfo.Name)

				By("confirming ts2phc restarted under a new PID on node " + nodeInfo.Name)

				err = processes.WaitForProcessRunning(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, true, restartTimeout)
				Expect(err).ToNot(HaveOccurred(), "ts2phc did not restart on node %s", nodeInfo.Name)

				// This includes the kill and polling time, so it overstates the real downtime slightly.
				restartedAfter := time.Since(killTime)

				newPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(), "Failed to get the ts2phc PID on node %s", nodeInfo.Name)
				Expect(newPID).NotTo(Equal(baselinePIDs.TS2phc),
					"ts2phc PID did not change on node %s: %s", nodeInfo.Name, baselinePIDs.TS2phc)

				klog.V(tsparams.LogLevel).Infof(
					"ts2phc restarted as PID %s on node %s after %s, downtime threshold is %s",
					newPID, nodeInfo.Name, restartedAfter, thresholds[processes.Ts2phc])

				Expect(restartedAfter).To(BeNumerically("<", thresholds[processes.Ts2phc]),
					"ts2phc took %s to restart on node %s, which is not within its downtime threshold of %s",
					restartedAfter, nodeInfo.Name, thresholds[processes.Ts2phc])

				window := thresholds[processes.Ts2phc] + observationMargin

				// This replaces 59863 from 5.1, which performs the same kill but expects the FREERUN and
				// clock class 248 events that this case requires to be absent.
				eventsEnabled, err := consumer.AreEventsEnabled(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to check whether PTP events are enabled")

				if eventsEnabled {
					By("verifying no sync state or clock class event is reported on node " + nodeInfo.Name)

					eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to get the consumer pod for node %s", nodeInfo.Name)

					clockClassValues := make([]events.EventFilter, 0, len(degradedClockClasses))
					for _, clockClass := range degradedClockClasses {
						clockClassValues = append(clockClassValues,
							events.HasValue(events.WithMetric(int64(clockClass))))
					}

					forbidden := events.Any(
						events.All(
							events.IsType(eventptp.PtpStateChange),
							events.HasValue(events.WithSyncState(eventptp.FREERUN),
								events.ContainingResource(string(iface.Master))),
						),
						events.All(
							events.IsType(eventptp.PtpStateChange),
							events.HasValue(events.WithSyncState(eventptp.HOLDOVER),
								events.ContainingResource(string(iface.Master))),
						),
						events.All(events.IsType(eventptp.PtpClockClassChange), events.Any(clockClassValues...)),
					)

					err = events.WaitForEvent(
						eventPod, killTime, window, forbidden, events.WithoutCurrentState(true))
					Expect(err).To(HaveOccurred(),
						"Expected no sync state or clock class event on node %s, but one was reported",
						nodeInfo.Name)
				}

				By("verifying the clock states, clock class and process statuses held on node " +
					nodeInfo.Name)

				// The window starts at killTime, so these are normally satisfied from samples already stored
				// in Prometheus. Strict stability fails on any mismatch within the window rather than accepting
				// a later stable window, and metricSettle is the slack allowed for the latest samples to arrive.
				heldOptions := []metrics.QueryAssertOption{
					metrics.AssertWithStartTime(killTime),
					metrics.AssertWithStableDuration(window),
					metrics.AssertWithStrictStability(),
					metrics.AssertWithTimeout(window + metricSettle),
				}

				for _, process := range []metrics.PtpProcess{metrics.ProcessTS2PHC, metrics.ProcessPHC2SYS} {
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(process),
					}, metrics.ClockStateLocked, heldOptions...)
					Expect(err).ToNot(HaveOccurred(),
						"The %s clock state did not hold LOCKED on node %s", process, nodeInfo.Name)
				}

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
					Node:      metrics.Equals(nodeInfo.Name),
					Process:   metrics.Equals(metrics.ProcessPHC2SYS),
					Interface: metrics.Equals(iface.ClockRealtime),
				}, metrics.ClockStateLocked, heldOptions...)
				Expect(err).ToNot(HaveOccurred(),
					"The CLOCK_REALTIME clock state did not hold LOCKED on node %s", nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockClassQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPTP4L),
					Config:  metrics.Equals(configFile),
				}, metrics.ClockClass6, heldOptions...)
				Expect(err).ToNot(HaveOccurred(),
					"The clock class did not hold %d on node %s", metrics.ClockClass6, nodeInfo.Name)

				for _, process := range []metrics.PtpProcess{metrics.ProcessPTP4L, metrics.ProcessPHC2SYS} {
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(process),
					}, metrics.ProcessStatusUp, heldOptions...)
					Expect(err).ToNot(HaveOccurred(),
						"The %s process status did not hold up on node %s", process, nodeInfo.Name)
				}

				// The killed process may briefly report down while it restarts, so it is only required to be
				// up again rather than to hold up for the whole window.
				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessTS2PHC),
				}, metrics.ProcessStatusUp, metrics.AssertWithTimeout(metricSettle))
				Expect(err).ToNot(HaveOccurred(), "The ts2phc process status is not up on node %s", nodeInfo.Name)

				By("verifying ptp4l and phc2sys were not restarted on node " + nodeInfo.Name)

				currentPhc2sysPID, err := processes.GetPID(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the phc2sys PID on node %s", nodeInfo.Name)
				Expect(currentPhc2sysPID).To(Equal(baselinePIDs.Phc2sys),
					"phc2sys was restarted on node %s, PID went from %s to %s",
					nodeInfo.Name, baselinePIDs.Phc2sys, currentPhc2sysPID)

				currentPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, true)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the ptp4l PIDs on node %s", nodeInfo.Name)
				Expect(currentPtp4lPIDs).To(ConsistOf(baselinePIDs.Ptp4l),
					"ptp4l was restarted on node %s, PIDs went from %v to %v",
					nodeInfo.Name, baselinePIDs.Ptp4l, currentPtp4lPIDs)

				By("verifying only the ts2phc restart count incremented on node " + nodeInfo.Name)

				Eventually(func() (int64, error) {
					return metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessTS2PHC)
				}).WithTimeout(changeTimeout).WithPolling(metrics.DefaultPollInterval).
					Should(BeNumerically(">", baselineRestarts[metrics.ProcessTS2PHC]),
						"The ts2phc restart count did not increase on node %s", nodeInfo.Name)

				for _, process := range []metrics.PtpProcess{metrics.ProcessPTP4L, metrics.ProcessPHC2SYS} {
					count, err := metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, process)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to read the restart count of process %s on node %s", process, nodeInfo.Name)
					Expect(count).To(Equal(baselineRestarts[process]),
						"Process %s was restarted on node %s", process, nodeInfo.Name)
				}
			}

			if !testRanAtLeastOnce {
				Skip("No GM nodes found")
			}
		})

	It("verifies a clock class change when ptp4l downtime exceeds the threshold",
		reportxml.ID("91108"), func() {
			testRanAtLeastOnce := false

			processDownTimeout := 2 * time.Minute
			recoveryTimeout := 5 * time.Minute
			changeTimeout := 3 * time.Minute
			observationMargin := 30 * time.Second
			metricSettle := 1 * time.Minute
			pollInterval := 5 * time.Second
			// Allows for clock skew between the node and the test host, and for the metric sample boundary,
			// when checking that nothing degraded before the threshold.
			thresholdMargin := 5 * time.Second

			nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

			for _, nodeInfo := range nodeInfoMap {
				// These cases cover FUNC-TGM007, and the ptp4l config is resolved through
				// ts2phc, so they only apply to T-GM nodes.
				if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
					nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
					continue
				}

				gmProfiles := nodeInfo.GetProfilesByTypes(
					profiles.ProfileTypeGM, profiles.ProfileTypeMultiNICGM)

				testRanAtLeastOnce = true

				By("ensuring the GM profile configures processDowntimeThresholds on node " + nodeInfo.Name)

				// The AfterEach restores the original PtpConfigs, which undoes the thresholds set here.
				err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
					nodeInfo.Name, gmProfiles[0], profiles.TestProcessDowntimeThreshold,
					RANConfig.Spoke1OperatorVersions[ranparam.PTP], 5*time.Minute)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to ensure processDowntimeThresholds on node %s", nodeInfo.Name)

				gmProfile, err := gmProfiles[0].PullProfile(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to pull GM profile for node %s", nodeInfo.Name)

				thresholds := profiles.GetProcessDowntimeThresholds(gmProfile)

				configFile, err := processes.GetPtp4lConfigByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to determine ptp4l config for node %s", nodeInfo.Name)

				By("recording the baseline PIDs and restart counts on node " + nodeInfo.Name)

				baselinePIDs, err := processes.GetGMProcessPIDs(RANConfig.Spoke1APIClient, nodeInfo.Name)
				Expect(err).ToNot(HaveOccurred(), "Failed to get the baseline PIDs on node %s", nodeInfo.Name)

				baselineRestarts, err := metrics.GetRestartCounts(context.TODO(), prometheusAPI, nodeInfo.Name,
					metrics.ProcessTS2PHC, metrics.ProcessPTP4L, metrics.ProcessPHC2SYS)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the baseline restart counts on node %s", nodeInfo.Name)

				By("reading the ptp4l binary path and mode on node " + nodeInfo.Name)

				ptp4lPath, ptp4lMode, err := ptpdaemon.GetBinaryMode(
					RANConfig.Spoke1APIClient, nodeInfo.Name, string(processes.Ptp4l))
				Expect(err).ToNot(HaveOccurred(), "Failed to read the ptp4l binary mode on node %s", nodeInfo.Name)

				// Restoring happens at the end of each iteration, so the node is healthy again before the next
				// node is tested and before the AfterEach checks the whole cluster. Ginkgo runs DeferCleanup
				// registered in an It after the AfterEach, so the deferred call is only a safety net for when
				// an assertion fails partway through.
				restored := false
				restorePtp4l := func() {
					if restored {
						return
					}

					By("restoring the ptp4l binary on node " + nodeInfo.Name)

					err := ptpdaemon.RestoreBinaryMode(RANConfig.Spoke1APIClient, nodeInfo.Name, ptp4lPath, ptp4lMode)
					Expect(err).ToNot(HaveOccurred(), "Failed to restore ptp4l on node %s", nodeInfo.Name)

					err = processes.WaitForProcessRunning(
						RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ptp4l, true, recoveryTimeout)
					Expect(err).ToNot(HaveOccurred(), "ptp4l did not recover on node %s", nodeInfo.Name)

					// Scoped to this node rather than using metrics.EnsureClocksAreLocked, since on the failure
					// path other nodes' binaries may not have been restored yet. The AfterEach checks the whole
					// cluster.
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.DoesNotEqual(metrics.ProcessChronyd),
					}, metrics.ClockStateLocked,
						metrics.AssertWithStableDuration(10*time.Second),
						metrics.AssertWithTimeout(recoveryTimeout))
					Expect(err).ToNot(HaveOccurred(),
						"The clocks did not recover after restoring ptp4l on node %s", nodeInfo.Name)

					restored = true
				}

				DeferCleanup(restorePtp4l)

				By("making the ptp4l binary non-executable on node " + nodeInfo.Name)

				err = ptpdaemon.DisableBinary(RANConfig.Spoke1APIClient, nodeInfo.Name, ptp4lPath)
				Expect(err).ToNot(HaveOccurred(), "Failed to disable ptp4l on node %s", nodeInfo.Name)

				downTime := time.Now()

				By("killing the ptp4l process twice on node " + nodeInfo.Name)

				err = processes.KillPtpProcessMultipleTimes(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ptp4l, 2)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to kill the ptp4l process on node %s", nodeInfo.Name)

				By("confirming ptp4l stays down on node " + nodeInfo.Name)

				err = processes.WaitForProcessRunning(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ptp4l, false, processDownTimeout)
				Expect(err).ToNot(HaveOccurred(), "ptp4l did not stay down on node %s", nodeInfo.Name)

				timeout := thresholds[processes.Ptp4l] + changeTimeout
				earliestDegradation := downTime.Add(thresholds[processes.Ptp4l] - thresholdMargin)

				eventsEnabled, err := consumer.AreEventsEnabled(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to check whether PTP events are enabled")

				if eventsEnabled {
					By("waiting for a degraded clock class change event on node " + nodeInfo.Name)

					eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to get the consumer pod for node %s", nodeInfo.Name)

					clockClassValues := make([]events.EventFilter, 0, len(degradedClockClasses))
					for _, clockClass := range degradedClockClasses {
						clockClassValues = append(clockClassValues,
							events.HasValue(events.WithMetric(int64(clockClass))))
					}

					degradedEvent := events.All(
						events.IsType(eventptp.PtpClockClassChange), events.Any(clockClassValues...))

					err = events.WaitForEvent(eventPod, downTime, timeout, degradedEvent, events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(),
						"Failed to receive a clock class change event to one of %v on node %s",
						degradedClockClasses, nodeInfo.Name)

					By("verifying the clock class change event was not reported before the threshold on node " +
						nodeInfo.Name)

					// The logs since downTime already cover the whole period before the threshold, so a short
					// timeout is enough.
					err = events.WaitForEvent(eventPod, downTime, 10*time.Second,
						events.All(degradedEvent, events.Before(earliestDegradation)), events.WithoutCurrentState(true))
					Expect(err).To(HaveOccurred(),
						"A clock class change event was reported on node %s before the downtime threshold of %s",
						nodeInfo.Name, thresholds[processes.Ptp4l])
				}

				By("verifying the clock class did not degrade before the threshold on node " + nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockClassQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPTP4L),
					Config:  metrics.Equals(configFile),
				}, metrics.ClockClass6,
					metrics.AssertWithStartTime(downTime),
					metrics.AssertWithStableDuration(thresholds[processes.Ptp4l]-thresholdMargin),
					metrics.AssertWithStrictStability(),
					metrics.AssertWithTimeout(thresholds[processes.Ptp4l]+metricSettle))
				Expect(err).ToNot(HaveOccurred(),
					"The clock class changed from %d on node %s before the downtime threshold of %s",
					metrics.ClockClass6, nodeInfo.Name, thresholds[processes.Ptp4l])

				By("waiting for the clock class metric to degrade on node " + nodeInfo.Name)

				var observedClockClass metrics.PtpClockClass

				Eventually(func() (metrics.PtpClockClass, error) {
					result, err := metrics.ExecuteQuery(context.TODO(), prometheusAPI, metrics.ClockClassQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(metrics.ProcessPTP4L),
						Config:  metrics.Equals(configFile),
					})
					if err != nil {
						return 0, err
					}

					if len(result) == 0 {
						return 0, fmt.Errorf("no clock class samples for config %s", configFile)
					}

					observedClockClass = metrics.PtpClockClass(math.Round(float64(result[0].Value)))

					return observedClockClass, nil
				}).WithTimeout(timeout).WithPolling(pollInterval).Should(BeElementOf(degradedClockClasses),
					"The clock class for config %s on node %s did not become one of %v",
					configFile, nodeInfo.Name, degradedClockClasses)

				klog.V(tsparams.LogLevel).Infof("Clock class on node %s changed from %d to %d after "+
					"ptp4l exceeded its downtime threshold of %s", nodeInfo.Name, metrics.ClockClass6,
					observedClockClass, thresholds[processes.Ptp4l])

				By("verifying the ptp4l process status is down on node " + nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPTP4L),
				}, metrics.ProcessStatusDown, metrics.AssertWithTimeout(timeout))
				Expect(err).ToNot(HaveOccurred(), "The ptp4l process status is not down on node %s", nodeInfo.Name)

				By("verifying the ts2phc and phc2sys process statuses are up on node " + nodeInfo.Name)

				for _, process := range []metrics.PtpProcess{metrics.ProcessTS2PHC, metrics.ProcessPHC2SYS} {
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(process),
					}, metrics.ProcessStatusUp, metrics.AssertWithTimeout(timeout))
					Expect(err).ToNot(HaveOccurred(),
						"The %s process status is not up on node %s", process, nodeInfo.Name)
				}

				By("verifying the ts2phc clock state held LOCKED while ptp4l was down on node " + nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessTS2PHC),
				}, metrics.ClockStateLocked,
					metrics.AssertWithStartTime(downTime),
					metrics.AssertWithStableDuration(thresholds[processes.Ptp4l]+observationMargin),
					metrics.AssertWithStrictStability(),
					metrics.AssertWithTimeout(thresholds[processes.Ptp4l]+observationMargin+metricSettle))
				Expect(err).ToNot(HaveOccurred(),
					"ts2phc clock state did not hold LOCKED on node %s while ptp4l was down", nodeInfo.Name)

				By("verifying ts2phc and phc2sys were not restarted on node " + nodeInfo.Name)

				currentTS2phcPID, err := processes.GetPID(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the ts2phc PID on node %s", nodeInfo.Name)
				Expect(currentTS2phcPID).To(Equal(baselinePIDs.TS2phc),
					"ts2phc was restarted on node %s, PID went from %s to %s",
					nodeInfo.Name, baselinePIDs.TS2phc, currentTS2phcPID)

				currentPhc2sysPID, err := processes.GetPID(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the phc2sys PID on node %s", nodeInfo.Name)
				Expect(currentPhc2sysPID).To(Equal(baselinePIDs.Phc2sys),
					"phc2sys was restarted on node %s, PID went from %s to %s",
					nodeInfo.Name, baselinePIDs.Phc2sys, currentPhc2sysPID)

				restorePtp4l()

				By("verifying the ptp4l restart count incremented on node " + nodeInfo.Name)

				Eventually(func() (int64, error) {
					return metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessPTP4L)
				}).WithTimeout(changeTimeout).WithPolling(metrics.DefaultPollInterval).
					Should(BeNumerically(">", baselineRestarts[metrics.ProcessPTP4L]),
						"The ptp4l restart count did not increase on node %s", nodeInfo.Name)
			}

			if !testRanAtLeastOnce {
				Skip("No GM nodes found")
			}
		})

	It("verifies holdover and a clock class change when ts2phc downtime exceeds the threshold",
		reportxml.ID("91109"), func() {
			testRanAtLeastOnce := false

			processDownTimeout := 2 * time.Minute
			recoveryTimeout := 5 * time.Minute
			changeTimeout := 3 * time.Minute
			metricSettle := 1 * time.Minute
			// Allows for clock skew between the node and the test host, and for the metric sample boundary,
			// when checking that nothing degraded before the threshold.
			thresholdMargin := 5 * time.Second

			nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

			for _, nodeInfo := range nodeInfoMap {
				// These cases cover FUNC-TGM007, and the ptp4l config is resolved through
				// ts2phc, so they only apply to T-GM nodes.
				if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
					nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
					continue
				}

				gmProfiles := nodeInfo.GetProfilesByTypes(
					profiles.ProfileTypeGM, profiles.ProfileTypeMultiNICGM)

				testRanAtLeastOnce = true

				By("ensuring the GM profile configures processDowntimeThresholds on node " + nodeInfo.Name)

				// The AfterEach restores the original PtpConfigs, which undoes the thresholds set here.
				err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
					nodeInfo.Name, gmProfiles[0], profiles.TestProcessDowntimeThreshold,
					RANConfig.Spoke1OperatorVersions[ranparam.PTP], 5*time.Minute)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to ensure processDowntimeThresholds on node %s", nodeInfo.Name)

				gmProfile, err := gmProfiles[0].PullProfile(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to pull GM profile for node %s", nodeInfo.Name)

				thresholds := profiles.GetProcessDowntimeThresholds(gmProfile)

				configFile, err := processes.GetPtp4lConfigByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to determine ptp4l config for node %s", nodeInfo.Name)

				By("recording the baseline PIDs and restart counts on node " + nodeInfo.Name)

				baselinePIDs, err := processes.GetGMProcessPIDs(RANConfig.Spoke1APIClient, nodeInfo.Name)
				Expect(err).ToNot(HaveOccurred(), "Failed to get the baseline PIDs on node %s", nodeInfo.Name)

				baselineRestarts, err := metrics.GetRestartCounts(context.TODO(), prometheusAPI, nodeInfo.Name,
					metrics.ProcessTS2PHC, metrics.ProcessPTP4L, metrics.ProcessPHC2SYS)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the baseline restart counts on node %s", nodeInfo.Name)

				By("reading the ts2phc binary path and mode on node " + nodeInfo.Name)

				ts2phcPath, ts2phcMode, err := ptpdaemon.GetBinaryMode(
					RANConfig.Spoke1APIClient, nodeInfo.Name, string(processes.Ts2phc))
				Expect(err).ToNot(HaveOccurred(), "Failed to read the ts2phc binary mode on node %s", nodeInfo.Name)

				// Restored at the end of each iteration for the same reason as in the ptp4l case above.
				restored := false
				restoreTS2phc := func() {
					if restored {
						return
					}

					By("restoring the ts2phc binary on node " + nodeInfo.Name)

					err := ptpdaemon.RestoreBinaryMode(RANConfig.Spoke1APIClient, nodeInfo.Name, ts2phcPath, ts2phcMode)
					Expect(err).ToNot(HaveOccurred(), "Failed to restore ts2phc on node %s", nodeInfo.Name)

					err = processes.WaitForProcessRunning(
						RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, true, recoveryTimeout)
					Expect(err).ToNot(HaveOccurred(), "ts2phc did not recover on node %s", nodeInfo.Name)

					// Scoped to this node for the same reason as in the ptp4l case above.
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.DoesNotEqual(metrics.ProcessChronyd),
					}, metrics.ClockStateLocked,
						metrics.AssertWithStableDuration(10*time.Second),
						metrics.AssertWithTimeout(recoveryTimeout))
					Expect(err).ToNot(HaveOccurred(),
						"The clocks did not recover after restoring ts2phc on node %s", nodeInfo.Name)

					restored = true
				}

				DeferCleanup(restoreTS2phc)

				By("making the ts2phc binary non-executable on node " + nodeInfo.Name)

				err = ptpdaemon.DisableBinary(RANConfig.Spoke1APIClient, nodeInfo.Name, ts2phcPath)
				Expect(err).ToNot(HaveOccurred(), "Failed to disable ts2phc on node %s", nodeInfo.Name)

				downTime := time.Now()

				By("killing the ts2phc process twice on node " + nodeInfo.Name)

				err = processes.KillPtpProcessMultipleTimes(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, 2)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to kill the ts2phc process on node %s", nodeInfo.Name)

				By("confirming ts2phc stays down on node " + nodeInfo.Name)

				err = processes.WaitForProcessRunning(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, false, processDownTimeout)
				Expect(err).ToNot(HaveOccurred(), "ts2phc did not stay down on node %s", nodeInfo.Name)

				timeout := thresholds[processes.Ts2phc] + changeTimeout
				earliestDegradation := downTime.Add(thresholds[processes.Ts2phc] - thresholdMargin)

				eventsEnabled, err := consumer.AreEventsEnabled(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to check whether PTP events are enabled")

				if eventsEnabled {
					eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to get the consumer pod for node %s", nodeInfo.Name)

					holdoverEvent := events.All(
						events.IsType(eventptp.PtpStateChange),
						events.HasValue(events.WithSyncState(eventptp.HOLDOVER),
							events.ContainingResource(string(iface.Master))),
					)
					clockClass7Event := events.All(
						events.IsType(eventptp.PtpClockClassChange),
						events.HasValue(events.WithMetric(int64(metrics.ClockClass7)),
							events.ContainingResource(string(iface.Master))),
					)

					By("waiting for the HOLDOVER sync state event on node " + nodeInfo.Name)

					err = events.WaitForEvent(eventPod, downTime, timeout, holdoverEvent, events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(),
						"Failed to receive the HOLDOVER sync state event on node %s", nodeInfo.Name)

					By("waiting for the clock class 7 event on node " + nodeInfo.Name)

					err = events.WaitForEvent(
						eventPod, downTime, timeout, clockClass7Event, events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(),
						"Failed to receive the clock class 7 event on node %s", nodeInfo.Name)

					By("verifying neither event was reported before the threshold on node " + nodeInfo.Name)

					// The logs since downTime already cover the whole period before the threshold, so a short
					// timeout is enough.
					err = events.WaitForEvent(eventPod, downTime, 10*time.Second,
						events.All(events.Any(holdoverEvent, clockClass7Event), events.Before(earliestDegradation)),
						events.WithoutCurrentState(true))
					Expect(err).To(HaveOccurred(),
						"A HOLDOVER or clock class 7 event was reported on node %s before the downtime threshold of %s",
						nodeInfo.Name, thresholds[processes.Ts2phc])
				}

				By("verifying the clock state and clock class did not degrade before the threshold on node " +
					nodeInfo.Name)

				beforeThresholdOptions := []metrics.QueryAssertOption{
					metrics.AssertWithStartTime(downTime),
					metrics.AssertWithStableDuration(thresholds[processes.Ts2phc] - thresholdMargin),
					metrics.AssertWithStrictStability(),
					metrics.AssertWithTimeout(thresholds[processes.Ts2phc] + metricSettle),
				}

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessTS2PHC),
				}, metrics.ClockStateLocked, beforeThresholdOptions...)
				Expect(err).ToNot(HaveOccurred(),
					"The ts2phc clock state left LOCKED on node %s before the downtime threshold of %s",
					nodeInfo.Name, thresholds[processes.Ts2phc])

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockClassQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPTP4L),
					Config:  metrics.Equals(configFile),
				}, metrics.ClockClass6, beforeThresholdOptions...)
				Expect(err).ToNot(HaveOccurred(),
					"The clock class changed from %d on node %s before the downtime threshold of %s",
					metrics.ClockClass6, nodeInfo.Name, thresholds[processes.Ts2phc])

				By("verifying the ts2phc clock state is HOLDOVER on node " + nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessTS2PHC),
				}, metrics.ClockStateHoldover, metrics.AssertWithTimeout(timeout))
				Expect(err).ToNot(HaveOccurred(),
					"The ts2phc clock state is not HOLDOVER on node %s", nodeInfo.Name)

				By("verifying the clock class is 7 on node " + nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockClassQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPTP4L),
					Config:  metrics.Equals(configFile),
				}, metrics.ClockClass7, metrics.AssertWithTimeout(timeout))
				Expect(err).ToNot(HaveOccurred(), "The clock class is not 7 on node %s", nodeInfo.Name)

				By("verifying the ts2phc process status is down on node " + nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessTS2PHC),
				}, metrics.ProcessStatusDown, metrics.AssertWithTimeout(timeout))
				Expect(err).ToNot(HaveOccurred(), "The ts2phc process status is not down on node %s", nodeInfo.Name)

				By("verifying the ptp4l and phc2sys process statuses are up on node " + nodeInfo.Name)

				for _, process := range []metrics.PtpProcess{metrics.ProcessPTP4L, metrics.ProcessPHC2SYS} {
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(process),
					}, metrics.ProcessStatusUp, metrics.AssertWithTimeout(timeout))
					Expect(err).ToNot(HaveOccurred(),
						"The %s process status is not up on node %s", process, nodeInfo.Name)
				}

				By("verifying phc2sys was not restarted on node " + nodeInfo.Name)

				currentPhc2sysPID, err := processes.GetPID(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the phc2sys PID on node %s", nodeInfo.Name)
				Expect(currentPhc2sysPID).To(Equal(baselinePIDs.Phc2sys),
					"phc2sys was restarted on node %s, PID went from %s to %s",
					nodeInfo.Name, baselinePIDs.Phc2sys, currentPhc2sysPID)

				// The ptp4l PIDs are not compared because looking them up requires ts2phc to be running,
				// which is exactly what this case prevents. The restart count shows ptp4l was not restarted.
				By("verifying ptp4l was not restarted on node " + nodeInfo.Name)

				ptp4lRestarts, err := metrics.GetRestartCount(
					context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessPTP4L)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to read the ptp4l restart count on node %s", nodeInfo.Name)
				Expect(ptp4lRestarts).To(Equal(baselineRestarts[metrics.ProcessPTP4L]),
					"ptp4l was restarted on node %s", nodeInfo.Name)

				restoreTS2phc()

				By("verifying the ts2phc restart count incremented on node " + nodeInfo.Name)

				Eventually(func() (int64, error) {
					return metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessTS2PHC)
				}).WithTimeout(changeTimeout).WithPolling(metrics.DefaultPollInterval).
					Should(BeNumerically(">", baselineRestarts[metrics.ProcessTS2PHC]),
						"The ts2phc restart count did not increase on node %s", nodeInfo.Name)
			}

			if !testRanAtLeastOnce {
				Skip("No GM nodes found")
			}
		})

	It("verifies no os clock sync state change when phc2sys restarts within the downtime threshold",
		reportxml.ID("91110"), func() {
			testRanAtLeastOnce := false

			restartTimeout := 2 * time.Minute
			observationMargin := 30 * time.Second
			changeTimeout := 2 * time.Minute
			metricSettle := 1 * time.Minute

			nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

			for _, nodeInfo := range nodeInfoMap {
				// These cases cover FUNC-TGM007, and the ptp4l config is resolved through
				// ts2phc, so they only apply to T-GM nodes.
				if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
					nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
					continue
				}

				gmProfiles := nodeInfo.GetProfilesByTypes(
					profiles.ProfileTypeGM, profiles.ProfileTypeMultiNICGM)

				testRanAtLeastOnce = true

				By("ensuring the GM profile configures processDowntimeThresholds on node " + nodeInfo.Name)

				// The AfterEach restores the original PtpConfigs, which undoes the thresholds set here.
				err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
					nodeInfo.Name, gmProfiles[0], profiles.TestProcessDowntimeThreshold,
					RANConfig.Spoke1OperatorVersions[ranparam.PTP], 5*time.Minute)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to ensure processDowntimeThresholds on node %s", nodeInfo.Name)

				gmProfile, err := gmProfiles[0].PullProfile(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to pull GM profile for node %s", nodeInfo.Name)

				thresholds := profiles.GetProcessDowntimeThresholds(gmProfile)

				configFile, err := processes.GetPtp4lConfigByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to determine ptp4l config for node %s", nodeInfo.Name)

				By("recording the baseline PIDs and restart counts on node " + nodeInfo.Name)

				baselinePIDs, err := processes.GetGMProcessPIDs(RANConfig.Spoke1APIClient, nodeInfo.Name)
				Expect(err).ToNot(HaveOccurred(), "Failed to get the baseline PIDs on node %s", nodeInfo.Name)

				baselineRestarts, err := metrics.GetRestartCounts(context.TODO(), prometheusAPI, nodeInfo.Name,
					metrics.ProcessTS2PHC, metrics.ProcessPTP4L, metrics.ProcessPHC2SYS)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the baseline restart counts on node %s", nodeInfo.Name)

				killTime := time.Now()

				By("killing the phc2sys process twice on node " + nodeInfo.Name)

				err = processes.KillPtpProcessMultipleTimes(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, 2)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to kill the phc2sys process on node %s", nodeInfo.Name)

				By("confirming phc2sys restarted under a new PID on node " + nodeInfo.Name)

				err = processes.WaitForProcessRunning(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, true, restartTimeout)
				Expect(err).ToNot(HaveOccurred(), "phc2sys did not restart on node %s", nodeInfo.Name)

				// This includes the kill and polling time, so it overstates the real downtime slightly.
				restartedAfter := time.Since(killTime)

				newPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
				Expect(err).ToNot(HaveOccurred(), "Failed to get the phc2sys PID on node %s", nodeInfo.Name)
				Expect(newPID).NotTo(Equal(baselinePIDs.Phc2sys),
					"phc2sys PID did not change on node %s: %s", nodeInfo.Name, baselinePIDs.Phc2sys)

				klog.V(tsparams.LogLevel).Infof(
					"phc2sys restarted as PID %s on node %s after %s, downtime threshold is %s",
					newPID, nodeInfo.Name, restartedAfter, thresholds[processes.Phc2sys])

				Expect(restartedAfter).To(BeNumerically("<", thresholds[processes.Phc2sys]),
					"phc2sys took %s to restart on node %s, which is not within its downtime threshold of %s",
					restartedAfter, nodeInfo.Name, thresholds[processes.Phc2sys])

				window := thresholds[processes.Phc2sys] + observationMargin

				eventsEnabled, err := consumer.AreEventsEnabled(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to check whether PTP events are enabled")

				if eventsEnabled {
					By("verifying no os clock sync state, sync state or clock class event is reported on node " +
						nodeInfo.Name)

					eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to get the consumer pod for node %s", nodeInfo.Name)

					clockClassValues := make([]events.EventFilter, 0, len(degradedClockClasses))
					for _, clockClass := range degradedClockClasses {
						clockClassValues = append(clockClassValues,
							events.HasValue(events.WithMetric(int64(clockClass))))
					}

					forbidden := events.Any(
						events.All(
							events.IsType(eventptp.OsClockSyncStateChange),
							events.HasValue(events.WithSyncState(eventptp.FREERUN),
								events.OnInterface(iface.ClockRealtime)),
						),
						events.All(
							events.IsType(eventptp.PtpStateChange),
							events.HasValue(events.WithSyncState(eventptp.FREERUN),
								events.ContainingResource(string(iface.Master))),
						),
						events.All(
							events.IsType(eventptp.PtpStateChange),
							events.HasValue(events.WithSyncState(eventptp.HOLDOVER),
								events.ContainingResource(string(iface.Master))),
						),
						events.All(events.IsType(eventptp.PtpClockClassChange), events.Any(clockClassValues...)),
					)

					err = events.WaitForEvent(
						eventPod, killTime, window, forbidden, events.WithoutCurrentState(true))
					Expect(err).To(HaveOccurred(),
						"Expected no os clock sync state, sync state or clock class event on node %s, "+
							"but one was reported", nodeInfo.Name)
				}

				By("verifying the clock states, clock class and process statuses held on node " +
					nodeInfo.Name)

				// The window starts at killTime, so these are normally satisfied from samples already stored
				// in Prometheus. Strict stability fails on any mismatch within the window rather than accepting
				// a later stable window, and metricSettle is the slack allowed for the latest samples to arrive.
				heldOptions := []metrics.QueryAssertOption{
					metrics.AssertWithStartTime(killTime),
					metrics.AssertWithStableDuration(window),
					metrics.AssertWithStrictStability(),
					metrics.AssertWithTimeout(window + metricSettle),
				}

				for _, process := range []metrics.PtpProcess{metrics.ProcessTS2PHC, metrics.ProcessPHC2SYS} {
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(process),
					}, metrics.ClockStateLocked, heldOptions...)
					Expect(err).ToNot(HaveOccurred(),
						"The %s clock state did not hold LOCKED on node %s", process, nodeInfo.Name)
				}

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockStateQuery{
					Node:      metrics.Equals(nodeInfo.Name),
					Process:   metrics.Equals(metrics.ProcessPHC2SYS),
					Interface: metrics.Equals(iface.ClockRealtime),
				}, metrics.ClockStateLocked, heldOptions...)
				Expect(err).ToNot(HaveOccurred(),
					"The CLOCK_REALTIME clock state did not hold LOCKED on node %s", nodeInfo.Name)

				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ClockClassQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPTP4L),
					Config:  metrics.Equals(configFile),
				}, metrics.ClockClass6, heldOptions...)
				Expect(err).ToNot(HaveOccurred(),
					"The clock class did not hold %d on node %s", metrics.ClockClass6, nodeInfo.Name)

				for _, process := range []metrics.PtpProcess{metrics.ProcessTS2PHC, metrics.ProcessPTP4L} {
					err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(process),
					}, metrics.ProcessStatusUp, heldOptions...)
					Expect(err).ToNot(HaveOccurred(),
						"The %s process status did not hold up on node %s", process, nodeInfo.Name)
				}

				// The killed process may briefly report down while it restarts, so it is only required to be
				// up again rather than to hold up for the whole window.
				err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
					Node:    metrics.Equals(nodeInfo.Name),
					Process: metrics.Equals(metrics.ProcessPHC2SYS),
				}, metrics.ProcessStatusUp, metrics.AssertWithTimeout(metricSettle))
				Expect(err).ToNot(HaveOccurred(), "The phc2sys process status is not up on node %s", nodeInfo.Name)

				By("verifying ts2phc and ptp4l were not restarted on node " + nodeInfo.Name)

				currentTS2phcPID, err := processes.GetPID(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the ts2phc PID on node %s", nodeInfo.Name)
				Expect(currentTS2phcPID).To(Equal(baselinePIDs.TS2phc),
					"ts2phc was restarted on node %s, PID went from %s to %s",
					nodeInfo.Name, baselinePIDs.TS2phc, currentTS2phcPID)

				currentPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, true)
				Expect(err).ToNot(HaveOccurred(),
					"Failed to get the ptp4l PIDs on node %s", nodeInfo.Name)
				Expect(currentPtp4lPIDs).To(ConsistOf(baselinePIDs.Ptp4l),
					"ptp4l was restarted on node %s, PIDs went from %v to %v",
					nodeInfo.Name, baselinePIDs.Ptp4l, currentPtp4lPIDs)

				By("verifying only the phc2sys restart count incremented on node " + nodeInfo.Name)

				Eventually(func() (int64, error) {
					return metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessPHC2SYS)
				}).WithTimeout(changeTimeout).WithPolling(metrics.DefaultPollInterval).
					Should(BeNumerically(">", baselineRestarts[metrics.ProcessPHC2SYS]),
						"The phc2sys restart count did not increase on node %s", nodeInfo.Name)

				for _, process := range []metrics.PtpProcess{metrics.ProcessPTP4L, metrics.ProcessTS2PHC} {
					count, err := metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, process)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to read the restart count of process %s on node %s", process, nodeInfo.Name)
					Expect(count).To(Equal(baselineRestarts[process]),
						"Process %s was restarted on node %s", process, nodeInfo.Name)
				}
			}

			if !testRanAtLeastOnce {
				Skip("No GM nodes found")
			}
		})
})
