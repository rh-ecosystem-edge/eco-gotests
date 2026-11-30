//go:build unit_test

package helper

import (
	"testing"

	hwmgmtv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/ranconfig"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

//nolint:funlen // Keep the related grouped and legacy role fixtures in one regression table.
func TestExtractSpokeNodes(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		parameters string
		roles      map[string]string
		want       []SpokeNode
		wantErr    string
	}{
		{
			name: "named worker groups inherit template installer roles",
			parameters: `nodeGroups:
  - name: control-plane
    nodes: [{hostName: master-0}, {hostName: master-1}, {hostName: master-2}]
  - name: worker-a
    nodes: [{hostName: worker-0}]
  - name: worker-b
    nodes: [{hostName: worker-1}, {hostName: worker-2}]`,
			roles: map[string]string{"control-plane": "master", "worker-a": "worker", "worker-b": "worker"},
			want: []SpokeNode{
				{HostName: "master-0", Role: "master"}, {HostName: "master-1", Role: "master"},
				{HostName: "master-2", Role: "master"}, {HostName: "worker-0", Role: "worker"},
				{HostName: "worker-1", Role: "worker"}, {HostName: "worker-2", Role: "worker"},
			},
		},
		{
			name:       "explicit node role overrides group and template",
			parameters: `nodeGroups: [{name: custom, role: master, nodes: [{hostName: worker-0, role: worker}]}]`,
			roles:      map[string]string{"custom": "master"},
			want:       []SpokeNode{{HostName: "worker-0", Role: "worker"}},
		},
		{
			name:       "explicit group role overrides template",
			parameters: `nodeGroups: [{name: custom, role: worker, nodes: [{hostName: worker-0}]}]`,
			roles:      map[string]string{"custom": "master"},
			want:       []SpokeNode{{HostName: "worker-0", Role: "worker"}},
		},
		{
			name:       "explicit node role needs no group default",
			parameters: `nodeGroups: [{name: custom, nodes: [{hostName: worker-0, role: worker}]}]`,
			want:       []SpokeNode{{HostName: "worker-0", Role: "worker"}},
		},
		{
			name:       "legacy role-named groups",
			parameters: `nodeGroups: [{name: worker, nodes: [{hostName: worker-0}]}]`,
			want:       []SpokeNode{{HostName: "worker-0", Role: "worker"}},
		},
		{
			name:       "flat SNO retains implicit master role",
			parameters: `nodes: [{hostName: sno-0}]`,
			want:       []SpokeNode{{HostName: "sno-0", Role: "master"}},
		},
		{
			name:       "flat MNO retains explicit worker roles",
			parameters: `nodes: [{hostName: master-0}, {hostName: worker-0, role: worker}]`,
			want:       []SpokeNode{{HostName: "master-0", Role: "master"}, {HostName: "worker-0", Role: "worker"}},
		},
		{
			name:       "grouped SNO inherits template role",
			parameters: `nodeGroups: [{name: single-node, nodes: [{hostName: sno-0}]}]`,
			roles:      map[string]string{"single-node": "master"},
			want:       []SpokeNode{{HostName: "sno-0", Role: "master"}},
		},
		{
			name:       "empty worker group is allowed",
			parameters: `nodeGroups: [{name: master, nodes: [{hostName: sno-0}]}, {name: worker-a, nodes: []}]`,
			want:       []SpokeNode{{HostName: "sno-0", Role: "master"}},
		},
		{
			name:       "unknown group must not become master",
			parameters: `nodeGroups: [{name: worker-a, nodes: [{hostName: worker-0}]}]`,
			wantErr:    "no installer role in the input or template",
		},
		{
			name:       "unsupported template role",
			parameters: `nodeGroups: [{name: worker-a, nodes: [{hostName: worker-0}]}]`,
			roles:      map[string]string{"worker-a": "worker-a"},
			wantErr:    `unsupported installer role "worker-a"`,
		},
		{
			name:       "unsupported explicit node role",
			parameters: `nodes: [{hostName: worker-0, role: compute}]`,
			wantErr:    `unsupported installer role "compute"`,
		},
		{
			name:       "non-string group role",
			parameters: `nodeGroups: [{name: worker, role: 1, nodes: [{hostName: worker-0}]}]`,
			wantErr:    "role must be a string",
		},
		{
			name:       "non-string node role",
			parameters: `nodes: [{hostName: worker-0, role: false}]`,
			wantErr:    "role must be a string",
		},
		{
			name: "ambiguous input layouts",
			parameters: `nodes: [{hostName: sno-0}]
nodeGroups: [{name: worker, nodes: [{hostName: worker-0}]}]`,
			wantErr: "has both nodeGroups and nodes",
		},
		{
			name:       "malformed group nodes",
			parameters: `nodeGroups: [{name: worker, nodes: invalid}]`,
			wantErr:    "nodes is not a list",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var parameters map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(testCase.parameters), &parameters))

			got, err := extractSpokeNodes(parameters, "test fixture", testCase.roles)
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)
				assert.Nil(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.want, got)
		})
	}
}

func TestSpokeNodesForTemplate(t *testing.T) {
	originalConfig := raninittools.RANConfig
	originalClient := raninittools.HubAPIClient

	t.Cleanup(func() {
		raninittools.RANConfig = originalConfig
		raninittools.HubAPIClient = originalClient
	})

	for _, namespaceOverride := range []string{"", "custom-templates"} {
		t.Run("namespace="+namespaceOverride, func(t *testing.T) {
			namespace := namespaceOverride
			if namespace == "" {
				namespace = "mno-v5-1"
			}

			raninittools.RANConfig = &ranconfig.RANConfig{
				ClusterTemplateAffix: "v5-1", ClusterTemplateNamespace: namespaceOverride,
			}

			clusterTemplate := &provisioningv1alpha1.ClusterTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "mno.v5-1-ec2-8", Namespace: namespace},
				Spec: provisioningv1alpha1.ClusterTemplateSpec{TemplateDefaults: provisioningv1alpha1.TemplateDefaults{
					HwMgmtDefaults: provisioningv1alpha1.HwMgmtDefaults{NodeGroupData: []hwmgmtv1alpha1.NodeGroupData{
						{Name: "worker-a", Role: "worker"}, {Name: "worker-b", Role: "worker"},
					}},
				}},
			}
			raninittools.HubAPIClient = clients.GetTestClients(clients.TestClientParams{
				K8sMockObjects:  []runtime.Object{clusterTemplate},
				SchemeAttachers: []clients.SchemeAttacher{provisioningv1alpha1.AddToScheme},
			})
			require.NotNil(t, raninittools.HubAPIClient)

			fixture, err := parseProvisioningRequestYAML([]byte(`spec:
  templateName: mno
  templateVersion: v5-1-ec2-8
  templateParameters:
    clusterInstanceParameters:
      nodeGroups:
      - name: worker-a
        nodes: [{hostName: worker-0}]
      - name: worker-b
        nodes: [{hostName: worker-1}, {hostName: worker-2}]
`), "grouped fixture")
			require.NoError(t, err)

			got, err := spokeNodesForTemplate(fixture, "grouped fixture")
			require.NoError(t, err)
			assert.Equal(t, []SpokeNode{
				{HostName: "worker-0", Role: "worker"}, {HostName: "worker-1", Role: "worker"},
				{HostName: "worker-2", Role: "worker"},
			}, got)
		})
	}
}
