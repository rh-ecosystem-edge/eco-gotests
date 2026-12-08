//go:build unit_test

package helpers

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/finishing"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"
)

func TestJoinLeavesNormalBootstrapToCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := clients.GetTestClients(clients.TestClientParams{})
		spoke := clients.GetTestClients(clients.TestClientParams{})
		kube := fake.NewClientset()
		spoke.K8sClient = kube

		bootstrap, err := finishing.ObserveBeforeReadd(spoke.Client, "worker", "old-uid")
		require.NoError(t, err)
		err = WaitForNodeJoin(hub, spoke, "worker", "worker", "spoke", bootstrap, 15*time.Minute)
		require.ErrorContains(t, err, "did not fully join")

		for _, action := range kube.Actions() {
			require.NotEqual(t, "approval", action.GetSubresource())
		}
	})
}
