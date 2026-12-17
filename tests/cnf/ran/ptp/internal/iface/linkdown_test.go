//go:build unit_test

package iface

import (
	"context"
	"testing"

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

//nolint:funlen // long due to number of test cases
func TestPFRequiresConfigDaemonPause(t *testing.T) {
	t.Parallel()

	withVFs := &sriovv1.SriovNetworkNodeState{
		Spec: sriovv1.SriovNetworkNodeStateSpec{
			Interfaces: []sriovv1.Interface{{
				Name:       "ens5f0np0",
				PciAddress: "0000:17:00.0",
				NumVfs:     8,
			}},
		},
		Status: sriovv1.SriovNetworkNodeStateStatus{
			Interfaces: []sriovv1.InterfaceExt{{
				Name:       "ens5f0np0",
				PciAddress: "0000:17:00.0",
				NumVfs:     8,
			}},
		},
	}

	testCases := []struct {
		name      string
		state     *sriovv1.SriovNetworkNodeState
		ifaceName Iface
		want      bool
	}{
		{
			name:      "nil node state",
			ifaceName: "ens5f0np0",
			want:      false,
		},
		{
			name:      "physical function with virtual functions",
			state:     withVFs,
			ifaceName: "ens5f0np0",
			want:      true,
		},
		{
			name: "externally managed physical function",
			state: &sriovv1.SriovNetworkNodeState{
				Spec: sriovv1.SriovNetworkNodeStateSpec{
					Interfaces: []sriovv1.Interface{{
						Name:              "ens5f0np0",
						PciAddress:        "0000:17:00.0",
						NumVfs:            8,
						ExternallyManaged: true,
					}},
				},
				Status: sriovv1.SriovNetworkNodeStateStatus{
					Interfaces: []sriovv1.InterfaceExt{{
						Name:       "ens5f0np0",
						PciAddress: "0000:17:00.0",
						NumVfs:     8,
					}},
				},
			},
			ifaceName: "ens5f0np0",
			want:      false,
		},
		{
			name: "physical function without virtual functions",
			state: &sriovv1.SriovNetworkNodeState{
				Spec: sriovv1.SriovNetworkNodeStateSpec{
					Interfaces: []sriovv1.Interface{{
						Name:       "ens5f0np0",
						PciAddress: "0000:17:00.0",
					}},
				},
				Status: sriovv1.SriovNetworkNodeStateStatus{
					Interfaces: []sriovv1.InterfaceExt{{
						Name:       "ens5f0np0",
						PciAddress: "0000:17:00.0",
					}},
				},
			},
			ifaceName: "ens5f0np0",
			want:      false,
		},
		{
			name:      "different interface",
			state:     withVFs,
			ifaceName: "ens5f1np1",
			want:      false,
		},
		{
			name: "virtual functions in status only",
			state: &sriovv1.SriovNetworkNodeState{
				Spec: sriovv1.SriovNetworkNodeStateSpec{
					Interfaces: []sriovv1.Interface{{
						PciAddress: "0000:17:00.0",
						NumVfs:     8,
					}},
				},
				Status: sriovv1.SriovNetworkNodeStateStatus{
					Interfaces: []sriovv1.InterfaceExt{{
						Name:       "ens5f0np0",
						PciAddress: "0000:17:00.0",
						NumVfs:     8,
					}},
				},
			},
			ifaceName: "ens5f0np0",
			want:      true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, testCase.want, pfRequiresConfigDaemonPause(testCase.state, testCase.ifaceName))
		})
	}
}

func TestUpdateConfigDaemonSelector(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		existing map[string]string
		selector map[string]string
		want     string
	}{
		{
			name:     "pause",
			existing: map[string]string{"node-role.kubernetes.io/master": ""},
			selector: map[string]string{"sriov-paused": "true"},
			want: `{"spec":{"configDaemonNodeSelector":` +
				`{"node-role.kubernetes.io/master":null,"sriov-paused":"true"}}}`,
		},
		{
			name:     "restore",
			existing: map[string]string{"sriov-paused": "true"},
			selector: map[string]string{"node-role.kubernetes.io/master": ""},
			want: `{"spec":{"configDaemonNodeSelector":` +
				`{"node-role.kubernetes.io/master":"","sriov-paused":null}}}`,
		},
		{
			name:     "clear",
			existing: map[string]string{"sriov-paused": "true"},
			want:     `{"spec":{"configDaemonNodeSelector":null}}`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var patch []byte

			apiClient := clients.GetTestClients(clients.TestClientParams{
				K8sMockObjects: []runtime.Object{&sriovv1.SriovOperatorConfig{
					ObjectMeta: metav1.ObjectMeta{Name: sriovOperatorConfigName, Namespace: sriovOperatorNamespace},
					Spec: sriovv1.SriovOperatorConfigSpec{
						ConfigDaemonNodeSelector: testCase.existing,
						DisableDrain:             true,
					},
				}},
				SchemeAttachers: []clients.SchemeAttacher{sriovv1.AddToScheme},
				InterceptorFuncs: interceptor.Funcs{
					Patch: func(
						ctx context.Context, fakeClient runtimeclient.WithWatch, obj runtimeclient.Object,
						clientPatch runtimeclient.Patch, opts ...runtimeclient.PatchOption) error {
						var err error

						patch, err = clientPatch.Data(obj)
						assert.NoError(t, err)

						return fakeClient.Patch(ctx, obj, clientPatch, opts...)
					},
				},
			})

			assert.NoError(t, updateConfigDaemonSelector(apiClient, testCase.selector))
			// Only the selector is sent, so the fields that are false or 0 in the cluster are not removed.
			assert.JSONEq(t, testCase.want, string(patch))
		})
	}
}
