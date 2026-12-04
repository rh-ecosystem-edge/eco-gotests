package tests

import (
	"sync"

	. "github.com/onsi/gomega"
	alertmanagerv2 "github.com/prometheus/alertmanager/api/v2/client"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/alert"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/tsparams"
	"k8s.io/klog/v2"
)

// mockSMOBaseURL is the base URL of the mock SMO, including the scheme.
var mockSMOBaseURL = "https://" + RANConfig.GetAppsURL(RANConfig.MockSMOSubdomain)

// concurrentlySendAlerts sends a given number of alerts to the Alertmanager API for a given cluster ID concurrently.
// Each alert is sent in its own goroutine with retry logic.
//
// The function returns a map of tracker values to booleans, where the value is always true. It is guaranteed to be of
// length numAlerts, otherwise a Gomega assertion will fail.
func concurrentlySendAlerts(
	alertsClient *alertmanagerv2.AlertmanagerAPI, clusterID string, numAlerts uint) map[string]bool {
	// We create a buffered channel with space for every possible tracker so that we can read them back and create
	// the returned map synchronously.
	trackerChan := make(chan string, numAlerts)
	waitGroup := sync.WaitGroup{}

	for range numAlerts {
		waitGroup.Go(func() {
			// Allow up to 3 attempts to send the alert. This is to give some leeway in case of network
			// faults, although in ideal conditions there should be no retries.
			for attempt := range 3 {
				tracker, err := alert.SendToClient(alertsClient, alert.CreatePostable(alert.SeverityMajor, clusterID))
				if err == nil {
					trackerChan <- tracker

					return
				}

				klog.V(tsparams.LogLevel).Infof("Failed to send alert (attempt %d/3): %v", attempt+1, err)
			}

			klog.V(tsparams.LogLevel).Infof("Failed to send alert after 3 attempts")
		})
	}

	waitGroup.Wait()
	close(trackerChan)

	alerts := make(map[string]bool, numAlerts)
	for tracker := range trackerChan {
		alerts[tracker] = true
	}

	Expect(len(alerts)).To(Equal(int(numAlerts)), "Failed to send all alerts, retries exhausted")

	return alerts
}
