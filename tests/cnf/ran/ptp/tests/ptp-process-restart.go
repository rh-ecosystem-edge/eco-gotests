package tests

import (
	"context"
	"fmt"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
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
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/gnss"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/iface"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/metrics"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/processes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/profiles"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/ptpdaemon"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	"k8s.io/klog/v2"
)

var _ = Describe("PTP Process Restart", Label(tsparams.LabelProcessRestart), func() {
	var (
		prometheusAPI        prometheusv1.API
		savedPtpConfigs      []*ptp.PtpConfigBuilder
		baseline             *processes.Baseline
		configSupported      bool
		clockClass7Supported bool
		// From 5.1, a process restarted within its processDowntimeThresholds entry must not report a sync state
		// or clock class change on a T-GM, so cases expecting one there are skipped. See ptp-process-downtime.go.
		downtimeThresholdsSupported bool
	)

	BeforeEach(func() {
		By("creating a Prometheus API client")

		var err error

		prometheusAPI, err = querier.CreatePrometheusAPIForCluster(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to create Prometheus API client")

		By("ensuring clocks are locked before testing")

		err = metrics.EnsureClocksAreLocked(prometheusAPI)
		Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked")

		By("ensuring phc2sys is running on PTP nodes before testing")

		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
			err = processes.WaitForProcessRunning(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, true, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(),
				"Failed to wait for phc2sys to be running on node %s", nodeInfo.Name)
		}

		By("saving PtpConfigs before testing")

		savedPtpConfigs, err = profiles.SavePtpConfigs(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to save PtpConfigs")

		By("recording the running PTP processes as the healthy baseline")

		baseline, err = processes.RecordBaseline(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to record the baseline PTP processes")

		// Registered from the BeforeEach so it runs after any DeferCleanup an It registers: Ginkgo runs
		// cleanup nodes after every AfterEach, in reverse registration order.
		DeferCleanup(func() {
			By("restoring PtpConfigs and waiting for the cluster to settle")

			err := profiles.RestoreAndSettle(
				RANConfig.Spoke1APIClient, prometheusAPI, savedPtpConfigs, baseline)
			Expect(err).ToNot(HaveOccurred(), "Failed to restore PtpConfigs and settle the cluster")
		})

		configSupported, err = version.IsVersionStringInRange(
			RANConfig.Spoke1OperatorVersions[ranparam.PTP], "4.21.0-0", "")
		Expect(err).ToNot(HaveOccurred(), "Failed to check PTP version range")
		clockClass7Supported, err = version.IsVersionStringInRange(
			RANConfig.Spoke1OperatorVersions[ranparam.PTP], "4.18.0-0", "")
		Expect(err).ToNot(HaveOccurred(), "Failed to check clock class 7 supported")
		downtimeThresholdsSupported, err = version.IsVersionStringInRange(
			RANConfig.Spoke1OperatorVersions[ranparam.PTP], "5.1.0-0", "")
		Expect(err).ToNot(HaveOccurred(), "Failed to check process downtime thresholds supported")
	})

	// 59862 - validate phc2sys process restart after killing that process
	It("should recover the phc2sys process after killing it", reportxml.ID("59862"), func() {
		testRanAtLeastOnce := false

		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
			// On a T-GM this kill falls within the phc2sys downtime threshold, so no FREERUN event is
			// expected. 91110 covers that case.
			isGM := nodeInfo.Counts[profiles.ProfileTypeGM] > 0 || nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] > 0
			if downtimeThresholdsSupported && isGM {
				klog.V(tsparams.LogLevel).Infof(
					"Skipping T-GM node %s because process downtime thresholds are supported", nodeInfo.Name)

				continue
			}

			testRanAtLeastOnce = true

			By("getting the event pod for the node " + nodeInfo.Name)
			eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
			Expect(err).ToNot(HaveOccurred(), "Failed to get event pod for node %s", nodeInfo.Name)

			By("getting the phc2sys PID")

			oldPhc2sysPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
			Expect(err).ToNot(HaveOccurred(), "Failed to get phc2sys PID for node %s", nodeInfo.Name)

			startTime := time.Now()

			By("killing the phc2sys process twice")

			err = processes.KillPtpProcessMultipleTimes(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, 2)
			Expect(err).ToNot(HaveOccurred(), "Failed to kill phc2sys process for node %s", nodeInfo.Name)

			By("waiting for the FREERUN event to be received for CLOCK_REALTIME")

			filter := events.All(
				events.IsType(eventptp.OsClockSyncStateChange),
				events.HasValue(events.WithSyncState(eventptp.FREERUN), events.OnInterface(iface.ClockRealtime)),
			)
			err = events.WaitForEvent(eventPod, startTime, 5*time.Minute, filter)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for free run event on node %s", nodeInfo.Name)

			By("waiting for the LOCKED event to be received for CLOCK_REALTIME")

			filter = events.All(
				events.IsType(eventptp.OsClockSyncStateChange),
				events.HasValue(events.WithSyncState(eventptp.LOCKED), events.OnInterface(iface.ClockRealtime)),
			)
			err = events.WaitForEvent(eventPod, startTime, 5*time.Minute, filter)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for locked event on node %s", nodeInfo.Name)

			By("getting the new phc2sys PID")

			newPhc2sysPID, err := processes.WaitForProcessPID(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to get phc2sys PID for node %s", nodeInfo.Name)
			Expect(newPhc2sysPID).NotTo(Equal(oldPhc2sysPID), "phc2sys PID did not change: "+oldPhc2sysPID)
		}

		if !testRanAtLeastOnce {
			Skip("No nodes to run the test on")
		}
	})

	// 57197 - Ptp4l restart - single process - Dual Nic
	It("ensures ptp4l is restarted after killing ptp4l unrelated to phc2sys", reportxml.ID("57197"), func() {
		testRanAtLeastOnce := false

		By("getting node info map")

		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
			By("checking if there are at least 2 profiles on node " + nodeInfo.Name)

			if len(nodeInfo.Profiles) < 2 {
				klog.V(tsparams.LogLevel).Infof("Skipping node %s because it has less than 2 profiles", nodeInfo.Name)

				continue
			}

			testRanAtLeastOnce = true

			By("updating the holdover timeout for all profiles on the node")

			holdoverSetTime := time.Now()
			oldHoldovers, err := profiles.SetHoldOverTimeouts(RANConfig.Spoke1APIClient, nodeInfo.Profiles, 180)
			Expect(err).ToNot(HaveOccurred(), "Failed to set holdover timeout for profiles on node %s", nodeInfo.Name)

			DeferCleanup(func() {
				By("resetting the holdover timeout for all profiles on the node")

				err = profiles.ResetHoldOverTimeouts(RANConfig.Spoke1APIClient, oldHoldovers)
				Expect(err).ToNot(HaveOccurred(), "Failed to reset holdover timeout for profiles on node %s", nodeInfo.Name)

				By("waiting for the holdover timeout to be reset to original values")

				err = profiles.WaitForOldHoldOverTimeouts(prometheusAPI, nodeInfo.Name, oldHoldovers, 5*time.Minute)
				Expect(err).ToNot(HaveOccurred(), "Failed to wait for holdover timeout to be reset to original values")
			})

			By("waiting for the new holdover timeout to show up in the metrics")

			err = profiles.WaitForHoldOverTimeouts(
				prometheusAPI, nodeInfo.Name, nodeInfo.Profiles, 180, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for holdover timeout to be set to 180 after 5 minutes")

			// The threshold metric can update before the daemon reloads the profile, and the reload flaps the
			// clock state through FREERUN. Killing ptp4l during that flap means no new FREERUN event is published
			// after the kill, so wait for the reload and for the clocks to lock first.
			By("waiting for profile load on node " + nodeInfo.Name)

			err = daemonlogs.WaitForProfileLoad(RANConfig.Spoke1APIClient, nodeInfo.Name,
				daemonlogs.WithStartTime(holdoverSetTime),
				daemonlogs.WithTimeout(5*time.Minute),
				daemonlogs.WithPTPVersion(RANConfig.Spoke1OperatorVersions[ranparam.PTP]))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for profile load on node %s", nodeInfo.Name)

			By("ensuring clocks are locked after the holdover timeout update")

			err = metrics.EnsureClocksAreLocked(prometheusAPI)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked after holdover update")

			By("getting the event pod for the node")

			eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
			Expect(err).ToNot(HaveOccurred(), "Failed to get event pod for node %s", nodeInfo.Name)

			By("getting the original ptp4l and phc2sys PIDs")

			oldPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, false)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ptp4l PIDs by related process for node %s", nodeInfo.Name)
			Expect(oldPtp4lPIDs).ToNot(BeEmpty(), "No ptp4l PIDs found for node %s", nodeInfo.Name)

			ptp4lPIDToKill := oldPtp4lPIDs[0]

			oldPhc2sysPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
			Expect(err).ToNot(HaveOccurred(), "Failed to get phc2sys PID for node %s", nodeInfo.Name)

			startTime := time.Now()

			By("killing the first ptp4l process unrelated to the phc2sys process")

			err = processes.KillProcessByPID(RANConfig.Spoke1APIClient, nodeInfo.Name, ptp4lPIDToKill)
			Expect(err).ToNot(HaveOccurred(), "Failed to kill ptp4l process for node %s", nodeInfo.Name)

			By("waiting for the FREERUN event to be received after killing the ptp4l process for 4.19-")

			filter := events.All(
				events.IsType(eventptp.PtpStateChange),
				events.HasValue(events.WithSyncState(eventptp.FREERUN), events.ContainingResource(string(iface.Master))),
			)
			err = events.WaitForEvent(
				eventPod, startTime, 3*time.Minute, filter, events.WithoutCurrentState(true))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for free run event on node %s", nodeInfo.Name)

			By("waiting for the LOCKED event to be received after killing the ptp4l process")

			filter = events.All(
				events.IsType(eventptp.PtpStateChange),
				events.HasValue(events.WithSyncState(eventptp.LOCKED), events.ContainingResource(string(iface.Master))),
			)
			err = events.WaitForEvent(
				eventPod, startTime, 3*time.Minute, filter, events.WithoutCurrentState(true))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for locked event on node %s", nodeInfo.Name)

			By("ensuring the phc2sys process is not affected by killing the ptp4l process")

			newPhc2sysPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
			Expect(err).ToNot(HaveOccurred(), "Failed to get phc2sys PID for node %s", nodeInfo.Name)
			Expect(newPhc2sysPID).To(Equal(oldPhc2sysPID), "phc2sys PID did not change: "+oldPhc2sysPID)

			By("ensuring a new ptp4l process is started")

			newPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, false)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ptp4l PIDs by related process for node %s", nodeInfo.Name)
			Expect(newPtp4lPIDs).ToNot(BeEmpty(), "No new ptp4l PIDs found for node %s", nodeInfo.Name)
			Expect(newPtp4lPIDs).ToNot(ContainElement(ptp4lPIDToKill),
				"New ptp4l PIDs contain the PID that was killed: %s", ptp4lPIDToKill)

			By("resetting the holdover timeout for all profiles on the node")

			holdoverResetTime := time.Now()
			err = profiles.ResetHoldOverTimeouts(RANConfig.Spoke1APIClient, oldHoldovers)
			Expect(err).ToNot(HaveOccurred(), "Failed to reset holdover timeout for profiles on node %s", nodeInfo.Name)

			By("waiting for the old holdover timeout to show up in the metrics")

			err = profiles.WaitForOldHoldOverTimeouts(prometheusAPI, nodeInfo.Name, oldHoldovers, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for old holdover timeout to be set after 5 minutes")

			By("waiting for profile load after resetting the holdover timeout on node " + nodeInfo.Name)

			err = daemonlogs.WaitForProfileLoad(RANConfig.Spoke1APIClient, nodeInfo.Name,
				daemonlogs.WithStartTime(holdoverResetTime),
				daemonlogs.WithTimeout(5*time.Minute),
				daemonlogs.WithPTPVersion(RANConfig.Spoke1OperatorVersions[ranparam.PTP]))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for profile load on node %s", nodeInfo.Name)

			By("ensuring clocks are locked after the holdover timeout reset")

			err = metrics.EnsureClocksAreLocked(prometheusAPI)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked after holdover reset")
		}

		if !testRanAtLeastOnce {
			Skip("No nodes with at least 2 profiles to run the test on")
		}
	})

	// 49737 - Ptp4l restart - single process
	It("verifies recovery after killing a ptp4l process related to phc2sys", reportxml.ID("49737"), func() {
		testRanAtLeastOnce := false

		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
			if nodeInfo.Counts[profiles.ProfileTypeHA] > 0 {
				klog.V(tsparams.LogLevel).Infof("Skipping node %s because it has HA configuration", nodeInfo.Name)

				continue
			}

			testRanAtLeastOnce = true

			By("updating the holdover timeout for all profiles on the node")

			holdoverSetTime := time.Now()
			oldHoldovers, err := profiles.SetHoldOverTimeouts(RANConfig.Spoke1APIClient, nodeInfo.Profiles, 180)
			Expect(err).ToNot(HaveOccurred(), "Failed to set holdover timeout for profiles on node %s", nodeInfo.Name)

			DeferCleanup(func() {
				By("resetting the holdover timeout for all profiles on the node")

				err = profiles.ResetHoldOverTimeouts(RANConfig.Spoke1APIClient, oldHoldovers)
				Expect(err).ToNot(HaveOccurred(), "Failed to reset holdover timeout for profiles on node %s", nodeInfo.Name)

				By("waiting for the holdover timeout to be reset to original values")

				err = profiles.WaitForOldHoldOverTimeouts(prometheusAPI, nodeInfo.Name, oldHoldovers, 5*time.Minute)
				Expect(err).ToNot(HaveOccurred(), "Failed to wait for holdover timeout to be reset to original values")
			})

			By("waiting for the new holdover timeout to show up in the metrics")

			err = profiles.WaitForHoldOverTimeouts(
				prometheusAPI, nodeInfo.Name, nodeInfo.Profiles, 180, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for holdover timeout to be set to 180 after 5 minutes")

			// The threshold metric can update before the daemon reloads the profile, and the reload flaps the
			// clock state through FREERUN. Killing ptp4l during that flap means no new FREERUN event is published
			// after the kill, so wait for the reload and for the clocks to lock first.
			By("waiting for profile load on node " + nodeInfo.Name)

			err = daemonlogs.WaitForProfileLoad(RANConfig.Spoke1APIClient, nodeInfo.Name,
				daemonlogs.WithStartTime(holdoverSetTime),
				daemonlogs.WithTimeout(5*time.Minute),
				daemonlogs.WithPTPVersion(RANConfig.Spoke1OperatorVersions[ranparam.PTP]))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for profile load on node %s", nodeInfo.Name)

			By("ensuring clocks are locked after the holdover timeout update")

			err = metrics.EnsureClocksAreLocked(prometheusAPI)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked after holdover update")

			By("getting the event pod for the node")

			eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
			Expect(err).ToNot(HaveOccurred(), "Failed to get event pod for node %s", nodeInfo.Name)

			By("getting ptp4l PIDs related to phc2sys on node " + nodeInfo.Name)

			oldPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, true)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ptp4l PIDs by related process for node %s", nodeInfo.Name)
			Expect(oldPtp4lPIDs).ToNot(BeEmpty(), "No ptp4l PIDs found for node %s", nodeInfo.Name)

			ptp4lPIDToKill := oldPtp4lPIDs[0]

			By("getting the phc2sys PID")

			oldPhc2sysPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
			Expect(err).ToNot(HaveOccurred(), "Failed to get phc2sys PID for node %s", nodeInfo.Name)

			By("killing the ptp4l process related to the phc2sys process")

			startTime := time.Now()

			err = processes.KillProcessByPID(RANConfig.Spoke1APIClient, nodeInfo.Name, ptp4lPIDToKill)
			Expect(err).ToNot(HaveOccurred(), "Failed to kill ptp4l process for node %s", nodeInfo.Name)

			// There is no FREERUN event, and therefore no LOCKED event, for GM profiles on /master. We
			// assume that a node which has a GM profile will have the phc2sys process configured for the GM
			// profile. This will be the reality in production use cases.
			hasGMProfile := nodeInfo.Counts[profiles.ProfileTypeGM] > 0 ||
				nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] > 0 ||
				nodeInfo.Counts[profiles.ProfileTypeNTPFallback] > 0

			if !hasGMProfile {
				By("waiting for the FREERUN event to be received after killing the ptp4l process")

				filter := events.All(
					events.IsType(eventptp.PtpStateChange),
					events.HasValue(events.WithSyncState(eventptp.FREERUN), events.ContainingResource(string(iface.Master))),
				)
				err = events.WaitForEvent(
					eventPod, startTime, 2*time.Minute, filter, events.WithoutCurrentState(true))
				Expect(err).ToNot(HaveOccurred(), "Failed to wait for free run event on node %s", nodeInfo.Name)
			}

			By("waiting for the FREERUN event to be received for CLOCK_REALTIME")

			filter := events.All(
				events.IsType(eventptp.OsClockSyncStateChange),
				events.HasValue(events.WithSyncState(eventptp.FREERUN), events.OnInterface(iface.ClockRealtime)),
			)
			err = events.WaitForEvent(eventPod, startTime, 2*time.Minute, filter, events.WithoutCurrentState(true))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for free run event on node %s", nodeInfo.Name)

			if !hasGMProfile {
				By("waiting for the LOCKED event to be received after ptp4l process recovery")

				filter = events.All(
					events.IsType(eventptp.PtpStateChange),
					events.HasValue(events.WithSyncState(eventptp.LOCKED), events.ContainingResource(string(iface.Master))),
				)
				err = events.WaitForEvent(
					eventPod, startTime, 3*time.Minute, filter, events.WithoutCurrentState(true))
				Expect(err).ToNot(HaveOccurred(), "Failed to wait for locked event on node %s", nodeInfo.Name)
			}

			By("waiting for the LOCKED event to be received for CLOCK_REALTIME")

			filter = events.All(
				events.IsType(eventptp.OsClockSyncStateChange),
				events.HasValue(events.WithSyncState(eventptp.LOCKED), events.OnInterface(iface.ClockRealtime)),
			)
			err = events.WaitForEvent(eventPod, startTime, 3*time.Minute, filter, events.WithoutCurrentState(true))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for locked event on node %s", nodeInfo.Name)

			By("ensuring the phc2sys process was not affected by killing the ptp4l process")

			newPhc2sysPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
			Expect(err).ToNot(HaveOccurred(), "Failed to get phc2sys PID for node %s", nodeInfo.Name)
			Expect(newPhc2sysPID).To(Equal(oldPhc2sysPID), "phc2sys PID changed: "+oldPhc2sysPID)

			By("ensuring a new ptp4l process is started")

			newPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys, true)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ptp4l PIDs by related process for node %s", nodeInfo.Name)
			Expect(newPtp4lPIDs).ToNot(BeEmpty(), "No new ptp4l PIDs found for node %s", nodeInfo.Name)
			Expect(newPtp4lPIDs).ToNot(ContainElement(ptp4lPIDToKill),
				"New ptp4l PIDs contain the PID that was killed: %s", ptp4lPIDToKill)

			By("ensuring all clocks are in LOCKED state in metrics")

			err = metrics.EnsureClocksAreLocked(prometheusAPI)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert all clocks are LOCKED on node %s", nodeInfo.Name)

			By("resetting the holdover timeout for all profiles on the node")

			holdoverResetTime := time.Now()
			err = profiles.ResetHoldOverTimeouts(RANConfig.Spoke1APIClient, oldHoldovers)
			Expect(err).ToNot(HaveOccurred(), "Failed to reset holdover timeout for profiles on node %s", nodeInfo.Name)

			By("waiting for the holdover timeout to be reset to original values")

			err = profiles.WaitForOldHoldOverTimeouts(prometheusAPI, nodeInfo.Name, oldHoldovers, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for holdover timeout to be reset to original values")

			By("waiting for profile load after resetting the holdover timeout on node " + nodeInfo.Name)

			err = daemonlogs.WaitForProfileLoad(RANConfig.Spoke1APIClient, nodeInfo.Name,
				daemonlogs.WithStartTime(holdoverResetTime),
				daemonlogs.WithTimeout(5*time.Minute),
				daemonlogs.WithPTPVersion(RANConfig.Spoke1OperatorVersions[ranparam.PTP]))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for profile load on node %s", nodeInfo.Name)

			By("ensuring clocks are locked after the holdover timeout reset")

			err = metrics.EnsureClocksAreLocked(prometheusAPI)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert clock state is locked after holdover reset")
		}

		if !testRanAtLeastOnce {
			Skip("No nodes without HA configuration to run the test on")
		}
	})

	Context("GM process restart", func() {
		It("validates ts2phc process recover after a ts2phc process restart",
			reportxml.ID("59863"), func() {
				// This kill falls within the ts2phc downtime threshold, so no FREERUN or clock class 248 event
				// is expected. 91107 covers that case.
				if downtimeThresholdsSupported {
					Skip("A ts2phc restart within its downtime threshold reports no state change from PTP 5.1")
				}

				testRanAtLeastOnce := false

				nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

				for _, nodeInfo := range nodeInfoMap {
					// ts2phc runs only on T-GM nodes
					if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
						nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
						continue
					}

					testRanAtLeastOnce = true

					By("getting the ts2phc PID")

					oldTS2phcPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
					Expect(err).ToNot(HaveOccurred(), "Failed to get ts2phc PID for node %s", nodeInfo.Name)

					startTime := time.Now()

					By("killing the ts2phc process twice")

					err = processes.KillPtpProcessMultipleTimes(RANConfig.Spoke1APIClient,
						nodeInfo.Name, processes.Ts2phc, 2)
					Expect(err).ToNot(HaveOccurred(), "Failed to kill ts2phc process for node %s", nodeInfo.Name)

					By("getting the event pod for the node " + nodeInfo.Name)
					eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
					Expect(err).ToNot(HaveOccurred(), "Failed to get event pod for node %s", nodeInfo.Name)

					By("waiting for the FREERUN event to be received")

					filter := events.All(
						events.IsType(eventptp.PtpStateChange),
						events.HasValue(events.WithSyncState(eventptp.FREERUN), events.ContainingResource(string(iface.Master))),
					)
					err = events.WaitForEvent(
						eventPod, startTime, 3*time.Minute, filter,
						events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(), "Failed to wait for consumer free run event on node %s", nodeInfo.Name)

					clockClassFilter := events.All(
						events.IsType(eventptp.PtpClockClassChange),
						events.HasValue(
							events.WithMetric(248),
							events.ContainingResource(string(iface.Master)),
						),
					)

					By("waiting for a event.sync.ptp-status.ptp-clock-class-change to 248")

					err = events.WaitForEvent(
						eventPod, startTime, 3*time.Minute, clockClassFilter, events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(), "Failed to wait for consumer clock class change event on node %s", nodeInfo.Name)

					By("waiting for the ts2phc clock state to transition back to LOCKED")

					lockedQuery := metrics.ClockStateQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(metrics.ProcessTS2PHC),
					}
					err = metrics.AssertQuery(
						context.TODO(),
						prometheusAPI,
						lockedQuery,
						metrics.ClockStateLocked,
						metrics.AssertWithStableDuration(10*time.Second),
						metrics.AssertWithTimeout(5*time.Minute),
						metrics.AssertWithStartTime(startTime),
					)
					Expect(err).ToNot(HaveOccurred(), "Failed to assert ts2phc LOCKED state on node %s", nodeInfo.Name)

					By("verifying the ts2phc PID has changed")

					newTS2phcPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
					Expect(err).ToNot(HaveOccurred(), "Failed to get ts2phc PID for node %s", nodeInfo.Name)
					Expect(newTS2phcPID).NotTo(Equal(oldTS2phcPID), "ts2phc PID did not change: "+oldTS2phcPID)

					filter = events.All(
						events.IsType(eventptp.PtpStateChange),
						events.HasValue(events.WithSyncState(eventptp.LOCKED), events.ContainingResource(string(iface.Master))),
					)

					By("waiting for the LOCKED event to be received")

					err = events.WaitForEvent(
						eventPod, startTime, 3*time.Minute, filter, events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(), "Failed to wait for consumer LOCKED event on node %s", nodeInfo.Name)

					clockClassFilter = events.All(
						events.IsType(eventptp.PtpClockClassChange),
						events.HasValue(
							events.WithMetric(6),
							events.ContainingResource(string(iface.Master)),
						),
					)

					By("waiting for a event.sync.ptp-status.ptp-clock-class-change to 6 on the consumer pod")

					err = events.WaitForEvent(
						eventPod, startTime, 3*time.Minute, clockClassFilter, events.WithoutCurrentState(true))
					Expect(err).ToNot(HaveOccurred(), "Failed to wait for consumer clock class change event on node %s", nodeInfo.Name)

					var configFile string
					if configSupported {
						configFile, err = processes.GetPtp4lConfigByRelatedProcess(
							RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
						Expect(err).ToNot(HaveOccurred(), "Failed to determine ptp4l config for node %s", nodeInfo.Name)
					}

					By("waiting for the ptp4l clock class to transition to 6 on metrics")

					clockClassQuery := metrics.ClockClassQuery{
						Node:    metrics.Equals(nodeInfo.Name),
						Process: metrics.Equals(metrics.ProcessPTP4L),
						Config:  metrics.Equals(configFile),
					}
					err = metrics.AssertQuery(
						context.TODO(),
						prometheusAPI,
						clockClassQuery,
						metrics.ClockClass6,
						metrics.AssertWithStableDuration(10*time.Second),
						metrics.AssertWithTimeout(5*time.Minute),
						metrics.AssertWithStartTime(startTime),
					)
					Expect(err).ToNot(HaveOccurred(), "Failed to assert clock class 6 state on node %s", nodeInfo.Name)
				}

				if !testRanAtLeastOnce {
					Skip("No GM nodes found")
				}
			})
	})

	Context("sidecar container recovery", func() {
		// 84297 - should verify events are logged during sidecar recovery
		It("should verify events are logged during sidecar recovery", reportxml.ID("84297"), func() {
			testRanAtLeastOnce := false

			nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

			for _, nodeInfo := range nodeInfoMap {
				if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
					nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
					klog.V(tsparams.LogLevel).Infof("Skipping node %s because it has no GM profiles", nodeInfo.Name)

					continue
				}

				testRanAtLeastOnce = true

				gmProfiles := nodeInfo.GetProfilesByTypes(profiles.ProfileTypeGM, profiles.ProfileTypeMultiNICGM)
				Expect(gmProfiles).ToNot(BeEmpty(), "No GM profile found for node %s", nodeInfo.Name)

				gmProfile, err := gmProfiles[0].PullProfile(RANConfig.Spoke1APIClient)
				Expect(err).ToNot(HaveOccurred(), "Failed to pull GM profile for node %s", nodeInfo.Name)

				protocolVersion, err := gnss.GetUbloxProtocolVersion(gmProfile, gmProfiles[0].HardwareConfig)
				Expect(err).ToNot(HaveOccurred(), "Failed to get u-blox protocol version for node %s", nodeInfo.Name)

				By("restarting sidecar container in linuxptp-daemon")

				sidecarRestartTime := time.Now()

				killCommand := fmt.Sprintf("pkill %s", processes.CloudEventProxy)

				_, err = ptpdaemon.ExecuteCommandInPtpDaemonPod(RANConfig.Spoke1APIClient,
					nodeInfo.Name,
					killCommand,
					ptpdaemon.WithContainerName(ranparam.CloudEventProxyContainerName),
					ptpdaemon.WithRetries(3),
					ptpdaemon.WithRetryOnError(true))
				Expect(err).ToNot(HaveOccurred(), "Failed to kill cloud-event-proxy process on node %s", nodeInfo.Name)

				protocolVer := protocolVersion
				nodeName := nodeInfo.Name

				By("simulating GNSS lost to generate events while sidecar is recovering")
				DeferCleanup(func() {
					_ = gnss.SimulateSyncRecovery(RANConfig.Spoke1APIClient, nodeName, protocolVer)
				})

				gpsRebootTime := time.Now()
				err = gnss.SimulateSyncLoss(RANConfig.Spoke1APIClient, nodeInfo.Name, protocolVersion)
				Expect(err).ToNot(HaveOccurred(), "Failed to simulate GNSS sync loss for node %s", nodeInfo.Name)

				By("restore GNSS via node " + nodeInfo.Name)
				err = gnss.SimulateSyncRecovery(RANConfig.Spoke1APIClient, nodeInfo.Name, protocolVersion)
				Expect(err).ToNot(HaveOccurred(), "Failed to restore GNSS sync for node %s", nodeInfo.Name)

				By("getting the event pod for the node " + nodeInfo.Name)
				eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
				Expect(err).ToNot(HaveOccurred(), "Failed to get event pod for node %s", nodeInfo.Name)

				timeout := 3 * time.Minute

				By("waiting for GNSS sync event to confirm recovery")

				gnssSyncFilter := events.All(
					events.IsType(eventptp.GnssStateChange),
					events.HasValue(
						events.WithSyncState(eventptp.SYNCHRONIZED),
						events.ContainingResource(string(iface.Master)),
					),
				)

				err = events.WaitForEvent(
					eventPod,
					gpsRebootTime,
					timeout,
					gnssSyncFilter,
					events.WithoutCurrentState(true),
				)
				Expect(err).ToNot(HaveOccurred(), "Failed to wait for GNSS sync event on node %s", nodeInfo.Name)

				By("waiting for clock class change to 6 event after sidecar restart")

				clockClass6Filter := events.All(
					events.IsType(eventptp.PtpClockClassChange),
					events.HasValue(
						events.WithMetric(6),
						events.ContainingResource(string(iface.Master)),
					),
				)
				err = events.WaitForEvent(
					eventPod,
					sidecarRestartTime,
					timeout,
					clockClass6Filter,
					events.WithoutCurrentState(true),
				)
				Expect(err).ToNot(HaveOccurred(), "Failed to wait for clock class 6 event on node %s", nodeInfo.Name)
			}

			if !testRanAtLeastOnce {
				Skip("Test requires Grandmaster configuration")
			}
		})
	})

	It("Validates T-GM config ptp4l process recover after restart that process", reportxml.ID("59864"), func() {
		testRanAtLeastOnce := false
		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
			// Checks only ptp4l process related to ts2phc on T-GM nodes
			if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
				nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
				continue
			}

			testRanAtLeastOnce = true

			By("getting the ptp4l PIDs by related to T-GM config")

			oldPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, true)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ptp4l PIDs by related process for node %s", nodeInfo.Name)
			Expect(oldPtp4lPIDs).ToNot(BeEmpty(), "No ptp4l PIDs found for node %s", nodeInfo.Name)
			Expect(len(oldPtp4lPIDs)).To(Equal(1), "Expected 1 ptp4l PID related to ts2phc for node %s", nodeInfo.Name)

			ptp4lPIDToKill := oldPtp4lPIDs[0]

			By("killing ptp4l process related to T-GM config")

			err = processes.KillProcessByPID(RANConfig.Spoke1APIClient, nodeInfo.Name, ptp4lPIDToKill)
			Expect(err).ToNot(HaveOccurred(), "Failed to kill ptp4l process for node %s", nodeInfo.Name)

			By("waiting for the all clocks state to transition back to LOCKED")

			err = metrics.EnsureClocksAreLocked(prometheusAPI)
			Expect(err).ToNot(HaveOccurred(), "Failed to ensure clocks are LOCKED on node %s", nodeInfo.Name)

			By("validate a new ptp4l process is started")

			newPtp4lPIDs, err := processes.GetPtp4lPIDsByRelatedProcess(
				RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc, true)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ptp4l PIDs by related process for node %s", nodeInfo.Name)
			Expect(newPtp4lPIDs).ToNot(BeEmpty(), "No ptp4l PIDs found for node %s", nodeInfo.Name)
			Expect(len(newPtp4lPIDs)).To(Equal(1), "Expected 1 ptp4l PID related to ts2phc for node %s", nodeInfo.Name)
			Expect(newPtp4lPIDs).NotTo(Equal(oldPtp4lPIDs), "ptp4l PID did not change: "+oldPtp4lPIDs[0])
		}

		if !testRanAtLeastOnce {
			Skip("No GM nodes found")
		}
	})

	It("Validates gpsd process recovery after restart that process", reportxml.ID("64777"), func() {
		testRanAtLeastOnce := false

		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
			// checks only gpsd process on GM nodes
			if nodeInfo.Counts[profiles.ProfileTypeMultiNICGM] == 0 &&
				nodeInfo.Counts[profiles.ProfileTypeGM] == 0 {
				continue
			}

			testRanAtLeastOnce = true

			By("getting the gpsd PID")

			oldGpsdPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Gpsd)
			Expect(err).ToNot(HaveOccurred(), "Failed to get gpsd PID for node %s", nodeInfo.Name)

			startTime := time.Now()

			By("killing the gpsd process twice")

			err = processes.KillPtpProcessMultipleTimes(RANConfig.Spoke1APIClient,
				nodeInfo.Name, processes.Gpsd, 2)
			Expect(err).ToNot(HaveOccurred(), "Failed to kill gpsd process for node %s", nodeInfo.Name)

			var clockClassFilter events.EventFilter

			clockClassValue := int64(7)
			if !clockClass7Supported {
				clockClassValue = int64(248)
			}

			clockClassFilter = events.All(
				events.IsType(eventptp.PtpClockClassChange),
				events.HasValue(
					events.WithMetric(clockClassValue),
					events.ContainingResource(string(iface.Master)),
				),
			)

			By("waiting for a event.sync.ptp-status.ptp-clock-class-change to " +
				strconv.FormatInt(clockClassValue, 10) + " on the consumer pod")

			eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)

			Expect(err).ToNot(HaveOccurred(), "Failed to get event pod for node %s", nodeInfo.Name)
			err = events.WaitForEvent(
				eventPod, startTime, 3*time.Minute, clockClassFilter, events.WithoutCurrentState(true))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for consumer clock class change event on node %s", nodeInfo.Name)

			By("waiting for the all clocks state to transition back to LOCKED")

			lockedQuery := metrics.ClockStateQuery{
				Node: metrics.Equals(nodeInfo.Name),
			}
			err = metrics.AssertQuery(
				context.TODO(),
				prometheusAPI,
				lockedQuery,
				metrics.ClockStateLocked,
				metrics.AssertWithStableDuration(10*time.Second),
				metrics.AssertWithTimeout(5*time.Minute),
				metrics.AssertWithStartTime(startTime),
			)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert all clocks are LOCKED on node %s", nodeInfo.Name)

			By("getting the new gpsd PID")

			newGpsdPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Gpsd)
			Expect(err).ToNot(HaveOccurred(), "Failed to get gpsd PID for node %s", nodeInfo.Name)
			Expect(newGpsdPID).NotTo(Equal(oldGpsdPID), "gpsd PID did not change: "+oldGpsdPID)

			clockClassFilter = events.All(
				events.IsType(eventptp.PtpClockClassChange),
				events.HasValue(
					events.WithMetric(6),
					events.ContainingResource(string(iface.Master)),
				),
			)

			By("waiting for event.sync.ptp-status.ptp-clock-class-change to 6")

			err = events.WaitForEvent(
				eventPod, startTime, 3*time.Minute, clockClassFilter, events.WithoutCurrentState(true))
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for consumer clock class change event on node %s", nodeInfo.Name)

			var configFile string
			if configSupported {
				configFile, err = processes.GetPtp4lConfigByRelatedProcess(
					RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
				Expect(err).ToNot(HaveOccurred(), "Failed to determine ptp4l config for node %s", nodeInfo.Name)
			}

			By("waiting for the ptp4l clock class to transition to 6 on metrics")

			clockClassQuery := metrics.ClockClassQuery{
				Node:    metrics.Equals(nodeInfo.Name),
				Process: metrics.Equals(metrics.ProcessPTP4L),
				Config:  metrics.Equals(configFile),
			}
			err = metrics.AssertQuery(
				context.TODO(),
				prometheusAPI,
				clockClassQuery,
				metrics.ClockClass6,
				metrics.AssertWithStableDuration(10*time.Second),
				metrics.AssertWithTimeout(5*time.Minute),
				metrics.AssertWithStartTime(startTime),
			)
			Expect(err).ToNot(HaveOccurred(), "Failed to assert clock class 6 state on node %s", nodeInfo.Name)
		}

		if !testRanAtLeastOnce {
			Skip("No GM nodes found")
		}
	})
})
