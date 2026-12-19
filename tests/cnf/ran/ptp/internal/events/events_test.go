//go:build unit_test

package events

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
