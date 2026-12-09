package tests

import (
	"context"
	"fmt"
	"math"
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
		configSupported      bool
		clockClass7Supported bool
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

		configSupported, err = version.IsVersionStringInRange(
			RANConfig.Spoke1OperatorVersions[ranparam.PTP], "4.21.0-0", "")
		Expect(err).ToNot(HaveOccurred(), "Failed to check PTP version range")
		clockClass7Supported, err = version.IsVersionStringInRange(
			RANConfig.Spoke1OperatorVersions[ranparam.PTP], "4.18.0-0", "")
		Expect(err).ToNot(HaveOccurred(), "Failed to check clock class 7 supported")
	})

	AfterEach(func() {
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

	// 59862 - validate phc2sys process restart after killing that process
	It("should recover the phc2sys process after killing it", reportxml.ID("59862"), func() {
		testRanAtLeastOnce := false

		nodeInfoMap, err := profiles.GetNodeInfoMap(RANConfig.Spoke1APIClient)
		Expect(err).ToNot(HaveOccurred(), "Failed to get node info map")

		for _, nodeInfo := range nodeInfoMap {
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

			err = profiles.ResetHoldOverTimeouts(RANConfig.Spoke1APIClient, oldHoldovers)
			Expect(err).ToNot(HaveOccurred(), "Failed to reset holdover timeout for profiles on node %s", nodeInfo.Name)

			By("waiting for the old holdover timeout to show up in the metrics")

			err = profiles.WaitForOldHoldOverTimeouts(prometheusAPI, nodeInfo.Name, oldHoldovers, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for old holdover timeout to be set after 5 minutes")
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

			err = profiles.ResetHoldOverTimeouts(RANConfig.Spoke1APIClient, oldHoldovers)
			Expect(err).ToNot(HaveOccurred(), "Failed to reset holdover timeout for profiles on node %s", nodeInfo.Name)

			By("waiting for the holdover timeout to be reset to original values")

			err = profiles.WaitForOldHoldOverTimeouts(prometheusAPI, nodeInfo.Name, oldHoldovers, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for holdover timeout to be reset to original values")
		}

		if !testRanAtLeastOnce {
			Skip("No nodes without HA configuration to run the test on")
		}
	})

	Context("GM process restart", func() {
		It("validates ts2phc process recover after a ts2phc process restart",
			reportxml.ID("59863"), func() {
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

	// The process downtime threshold cases cover FUNC-TGM007. From PTP operator 5.1 the linuxptp-daemon only
	// reports a sync state or clock class change when a process it restarts stays down for longer than its entry
	// in spec.profile[].ptpClockThreshold.processDowntimeThresholds. Every case asserts the complete set of
	// relevant events and metrics at each transition rather than a single signal, so an unexpected change in any
	// of them fails the test.
	Context("process downtime thresholds", func() {
		// The clock classes a T-GM reports once it is no longer traceable to its primary
		// reference: 7 for holdover in spec, 140 for holdover out of spec and 248 for freerun.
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

					// The AfterEach restores the original PtpConfigs, which removes any thresholds set here.
					err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
						nodeInfo.Name, gmProfiles[0], profiles.FallbackProcessDowntimeThreshold,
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

					newPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Ts2phc)
					Expect(err).ToNot(HaveOccurred(), "Failed to get the ts2phc PID on node %s", nodeInfo.Name)
					Expect(newPID).NotTo(Equal(baselinePIDs.TS2phc),
						"ts2phc PID did not change on node %s: %s", nodeInfo.Name, baselinePIDs.TS2phc)

					klog.V(tsparams.LogLevel).Infof(
						"ts2phc restarted as PID %s on node %s after %s, downtime threshold is %s",
						newPID, nodeInfo.Name, time.Since(killTime), thresholds[processes.Ts2phc])

					window := thresholds[processes.Ts2phc] + observationMargin

					// 59863 performs the same kill but predates processDowntimeThresholds, so it expects
					// the FREERUN and clock class 248 events that this case requires to be absent.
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
					// in Prometheus. The timeout is never shorter than the stable duration, so metricSettle is
					// the extra time allowed for the latest samples to arrive.
					heldOptions := []metrics.QueryAssertOption{
						metrics.AssertWithStartTime(killTime),
						metrics.AssertWithStableDuration(window),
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

					for _, process := range []metrics.PtpProcess{
						metrics.ProcessTS2PHC, metrics.ProcessPTP4L, metrics.ProcessPHC2SYS,
					} {
						err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
							Node:    metrics.Equals(nodeInfo.Name),
							Process: metrics.Equals(process),
						}, metrics.ProcessStatusUp, heldOptions...)
						Expect(err).ToNot(HaveOccurred(),
							"The %s process status did not hold up on node %s", process, nodeInfo.Name)
					}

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

					// The AfterEach restores the original PtpConfigs, which removes any thresholds set here.
					err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
						nodeInfo.Name, gmProfiles[0], profiles.FallbackProcessDowntimeThreshold,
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

					// Restoring is the final step of each iteration, so the node is healthy again before the next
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

						err = events.WaitForEvent(eventPod, downTime, timeout,
							events.All(events.IsType(eventptp.PtpClockClassChange), events.Any(clockClassValues...)),
							events.WithoutCurrentState(true))
						Expect(err).ToNot(HaveOccurred(),
							"Failed to receive a clock class change event to one of %v on node %s",
							degradedClockClasses, nodeInfo.Name)
					}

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

					By("verifying the ptp4l restart count incremented on node " + nodeInfo.Name)

					Eventually(func() (int64, error) {
						return metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessPTP4L)
					}).WithTimeout(changeTimeout).WithPolling(metrics.DefaultPollInterval).
						Should(BeNumerically(">", baselineRestarts[metrics.ProcessPTP4L]),
							"The ptp4l restart count did not increase on node %s", nodeInfo.Name)

					restorePtp4l()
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

					// The AfterEach restores the original PtpConfigs, which removes any thresholds set here.
					err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
						nodeInfo.Name, gmProfiles[0], profiles.FallbackProcessDowntimeThreshold,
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

					// Restored as the final step of each iteration for the same reason as in the ptp4l case above.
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

					eventsEnabled, err := consumer.AreEventsEnabled(RANConfig.Spoke1APIClient)
					Expect(err).ToNot(HaveOccurred(), "Failed to check whether PTP events are enabled")

					if eventsEnabled {
						eventPod, err := consumer.GetConsumerPodforNode(RANConfig.Spoke1APIClient, nodeInfo.Name)
						Expect(err).ToNot(HaveOccurred(),
							"Failed to get the consumer pod for node %s", nodeInfo.Name)

						By("waiting for the HOLDOVER sync state event on node " + nodeInfo.Name)

						err = events.WaitForEvent(eventPod, downTime, timeout,
							events.All(
								events.IsType(eventptp.PtpStateChange),
								events.HasValue(events.WithSyncState(eventptp.HOLDOVER),
									events.ContainingResource(string(iface.Master))),
							),
							events.WithoutCurrentState(true))
						Expect(err).ToNot(HaveOccurred(),
							"Failed to receive the HOLDOVER sync state event on node %s", nodeInfo.Name)

						By("waiting for the clock class 7 event on node " + nodeInfo.Name)

						err = events.WaitForEvent(eventPod, downTime, timeout,
							events.All(
								events.IsType(eventptp.PtpClockClassChange),
								events.HasValue(events.WithMetric(int64(metrics.ClockClass7)),
									events.ContainingResource(string(iface.Master))),
							),
							events.WithoutCurrentState(true))
						Expect(err).ToNot(HaveOccurred(),
							"Failed to receive the clock class 7 event on node %s", nodeInfo.Name)
					}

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

					// The ptp4l PIDs are not compared here because looking them up requires ts2phc to be
					// running, which is exactly what this case prevents. ptp4l is covered by its process
					// status assertion above instead.
					By("verifying phc2sys was not restarted on node " + nodeInfo.Name)

					currentPhc2sysPID, err := processes.GetPID(
						RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
					Expect(err).ToNot(HaveOccurred(),
						"Failed to get the phc2sys PID on node %s", nodeInfo.Name)
					Expect(currentPhc2sysPID).To(Equal(baselinePIDs.Phc2sys),
						"phc2sys was restarted on node %s, PID went from %s to %s",
						nodeInfo.Name, baselinePIDs.Phc2sys, currentPhc2sysPID)

					By("verifying the ts2phc restart count incremented on node " + nodeInfo.Name)

					Eventually(func() (int64, error) {
						return metrics.GetRestartCount(context.TODO(), prometheusAPI, nodeInfo.Name, metrics.ProcessTS2PHC)
					}).WithTimeout(changeTimeout).WithPolling(metrics.DefaultPollInterval).
						Should(BeNumerically(">", baselineRestarts[metrics.ProcessTS2PHC]),
							"The ts2phc restart count did not increase on node %s", nodeInfo.Name)

					restoreTS2phc()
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

					// The AfterEach restores the original PtpConfigs, which removes any thresholds set here.
					err = profiles.EnsureProcessDowntimeThresholds(RANConfig.Spoke1APIClient, prometheusAPI,
						nodeInfo.Name, gmProfiles[0], profiles.FallbackProcessDowntimeThreshold,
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

					newPID, err := processes.GetPID(RANConfig.Spoke1APIClient, nodeInfo.Name, processes.Phc2sys)
					Expect(err).ToNot(HaveOccurred(), "Failed to get the phc2sys PID on node %s", nodeInfo.Name)
					Expect(newPID).NotTo(Equal(baselinePIDs.Phc2sys),
						"phc2sys PID did not change on node %s: %s", nodeInfo.Name, baselinePIDs.Phc2sys)

					klog.V(tsparams.LogLevel).Infof(
						"phc2sys restarted as PID %s on node %s after %s, downtime threshold is %s",
						newPID, nodeInfo.Name, time.Since(killTime), thresholds[processes.Phc2sys])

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
					// in Prometheus. The timeout is never shorter than the stable duration, so metricSettle is
					// the extra time allowed for the latest samples to arrive.
					heldOptions := []metrics.QueryAssertOption{
						metrics.AssertWithStartTime(killTime),
						metrics.AssertWithStableDuration(window),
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

					for _, process := range []metrics.PtpProcess{
						metrics.ProcessTS2PHC, metrics.ProcessPTP4L, metrics.ProcessPHC2SYS,
					} {
						err = metrics.AssertQuery(context.TODO(), prometheusAPI, metrics.ProcessStatusQuery{
							Node:    metrics.Equals(nodeInfo.Name),
							Process: metrics.Equals(process),
						}, metrics.ProcessStatusUp, heldOptions...)
						Expect(err).ToNot(HaveOccurred(),
							"The %s process status did not hold up on node %s", process, nodeInfo.Name)
					}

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
})
