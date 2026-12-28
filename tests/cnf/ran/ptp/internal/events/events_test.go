//go:build unit_test

package events

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redhat-cne/sdk-go/pkg/event"
	eventptp "github.com/redhat-cne/sdk-go/pkg/event/ptp"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

func TestWaitForEventContainer(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		container string
		options   []WaitForEventOption
	}{
		{name: "default", container: "cloud-event-consumer"},
		{
			name:      "override",
			container: "cloud-event-sidecar",
			options:   []WaitForEventOption{WithContainer("cloud-event-sidecar")},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/namespaces/ptp/pods/consumer/log", r.URL.Path)

				if !assert.Equal(t, testCase.container, r.URL.Query().Get("container")) {
					http.Error(writer, "expected a container name for the pod logs", http.StatusBadRequest)

					return
				}

				_, err := fmt.Fprintf(writer, "msg=\"received event {\\\"type\\\":\\\"%s\\\"}\"\n", eventptp.PtpStateChange)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			client, err := corev1client.NewForConfig(&rest.Config{Host: server.URL})
			require.NoError(t, err)

			eventPod := pod.NewBuilder(&clients.Settings{CoreV1Interface: client}, "consumer", "ptp", "test-image")
			err = WaitForEvent(eventPod, time.Now(), time.Second, IsType(eventptp.PtpStateChange), testCase.options...)
			require.NoError(t, err)
		})
	}
}

func TestExtractEventsFromLogsAPIVersions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		value string
	}{
		{
			name: "v1",
			value: `{"resource":"/cluster/node/node1/eth0","dataType":"notification",` +
				`"valueType":"enumeration","value":"LOCKED"}`,
		},
		{
			name: "v2",
			value: `{"ResourceAddress":"/cluster/node/node1/eth0","data_type":"notification",` +
				`"value_type":"enumeration","value":"LOCKED"}`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			eventJSON := fmt.Sprintf(`{"type":%q,"data":{"values":[%s]}}`, eventptp.PtpStateChange, testCase.value)
			logs := []byte("msg=" + strconv.Quote("received event "+eventJSON) + "\n")
			extracted := extractEventsFromLogs(logs, false)
			require.Len(t, extracted, 1)
			require.Len(t, extracted[0].Data.Values, 1)
			assert.Equal(t, event.NOTIFICATION, extracted[0].Data.Values[0].DataType)

			filter := All(IsType(eventptp.PtpStateChange), HasValue(
				WithSyncState(eventptp.LOCKED), ContainingResource("node1/eth0")))
			assert.True(t, filter.Filter(extracted[0]))
		})
	}
}

func TestWaitForMatchingEventReturnsEvent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		for _, value := range []string{"FREERUN", "LOCKED"} {
			eventJSON := fmt.Sprintf(`{"type":%q,"time":"2026-11-29T12:38:00Z","data":{"values":[`+
				`{"resource":"/cluster/node/node1/enp202s0fx/master","dataType":"notification",`+
				`"valueType":"enumeration","value":%q}]}}`, eventptp.PtpStateChange, value)
			_, err := fmt.Fprintln(writer, "msg="+strconv.Quote("received event "+eventJSON))
			assert.NoError(t, err)
		}
	}))
	t.Cleanup(server.Close)

	client, err := corev1client.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	eventPod := pod.NewBuilder(&clients.Settings{CoreV1Interface: client}, "consumer", "ptp", "test-image")
	matched, err := WaitForMatchingEvent(eventPod, time.Now(), time.Second, All(
		IsType(eventptp.PtpStateChange),
		HasValue(WithSyncState(eventptp.LOCKED), OnInterface("enp202s0fx")),
	))
	require.NoError(t, err)
	require.NotNil(t, matched.Time)
	assert.Equal(t, time.Date(2026, 11, 29, 12, 38, 0, 0, time.UTC), matched.Time.UTC())
	require.NotNil(t, matched.Data)
	assert.Equal(t, "LOCKED", matched.Data.Values[0].Value)
}

func TestWaitForMatchingEventNoMatch(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		eventJSON := fmt.Sprintf(`{"type":%q,"time":"2026-11-29T12:38:00Z","data":{"values":[`+
			`{"resource":"/cluster/node/node1/enp202s0fx/master","dataType":"notification",`+
			`"valueType":"enumeration","value":"HOLDOVER"}]}}`, eventptp.PtpStateChange)
		_, err := fmt.Fprintln(writer, "msg="+strconv.Quote("received event "+eventJSON))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	client, err := corev1client.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	eventPod := pod.NewBuilder(&clients.Settings{CoreV1Interface: client}, "consumer", "ptp", "test-image")
	matched, err := WaitForMatchingEvent(eventPod, time.Now(), time.Second, All(
		IsType(eventptp.PtpStateChange),
		HasValue(WithSyncState(eventptp.LOCKED), OnInterface("enp202s0fx")),
	))
	require.Error(t, err)
	assert.Equal(t, event.Event{}, matched)
}

func TestWaitForMatchingEventRereadsWindowAfterLogError(t *testing.T) {
	t.Parallel()

	startTime := time.Now().Add(-time.Minute).Truncate(time.Second)

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			writer.WriteHeader(http.StatusInternalServerError)

			return
		}

		// Only serve the event if the request covers the window from startTime, as it would be missing from logs
		// fetched since a later time.
		sinceTime, err := time.Parse(time.RFC3339, request.URL.Query().Get("sinceTime"))
		if err != nil || sinceTime.After(startTime) {
			return
		}

		eventJSON := fmt.Sprintf(`{"type":%q,"time":"2026-11-29T12:38:00Z","data":{"values":[`+
			`{"resource":"/cluster/node/node1/enp202s0fx/master","dataType":"notification",`+
			`"valueType":"enumeration","value":"LOCKED"}]}}`, eventptp.PtpStateChange)
		_, err = fmt.Fprintln(writer, "msg="+strconv.Quote("received event "+eventJSON))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	client, err := corev1client.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	eventPod := pod.NewBuilder(&clients.Settings{CoreV1Interface: client}, "consumer", "ptp", "test-image")
	matched, err := WaitForMatchingEvent(eventPod, startTime, 6*time.Second, All(
		IsType(eventptp.PtpStateChange),
		HasValue(WithSyncState(eventptp.LOCKED), OnInterface("enp202s0fx")),
	))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, requests.Load(), int32(2))
	require.NotNil(t, matched.Data)
	assert.Equal(t, "LOCKED", matched.Data.Values[0].Value)
}
