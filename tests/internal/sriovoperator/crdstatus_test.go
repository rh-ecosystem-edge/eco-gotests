//go:build unit_test

package sriovoperator

import (
	"fmt"
	"testing"

	srIovV1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicFake "k8s.io/client-go/dynamic/fake"
)

const crdGVKKind = "CustomResourceDefinition"

// testClientWithCRDs returns a client whose dynamic interface serves the given CRDs.
func testClientWithCRDs(t *testing.T, crds ...*unstructured.Unstructured) *clients.Settings {
	t.Helper()

	apiClient := clients.GetTestClients(clients.TestClientParams{})

	scheme := runtime.NewScheme()
	gvk := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: crdGVKKind}

	scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(crdGVKKind+"List"), &unstructured.UnstructuredList{})

	runtimeObjects := make([]runtime.Object, 0, len(crds))

	for _, crd := range crds {
		crd.SetGroupVersionKind(gvk)
		runtimeObjects = append(runtimeObjects, crd)
	}

	apiClient.Interface = dynamicFake.NewSimpleDynamicClient(scheme, runtimeObjects...)

	return apiClient
}

// testCRD builds a CRD whose served v1 status schema has the given properties.
func testCRD(t *testing.T, name, statusProperties string) *unstructured.Unstructured {
	t.Helper()

	crdJSON := fmt.Sprintf(`{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind": "CustomResourceDefinition",
		"metadata": {"name": %q},
		"spec": {
			"versions": [{
				"name": "v1",
				"served": true,
				"storage": true,
				"schema": {"openAPIV3Schema": {"type": "object", "properties": {
					"status": {"type": "object", "properties": %s}
				}}}
			}]
		}
	}`, name, statusProperties)

	crd := &unstructured.Unstructured{}
	if err := crd.UnmarshalJSON([]byte(crdJSON)); err != nil {
		t.Fatalf("failed to build test CRD: %v", err)
	}

	return crd
}

func TestUsesConditionGate(t *testing.T) {
	testCases := []struct {
		name                string
		support             statusConditionsSupport
		objectHasConditions bool
		expected            bool
	}{
		{
			name: "schema publishes conditions, object has none yet", support: statusConditionsPresent,
			objectHasConditions: false, expected: true,
		},
		{
			name: "schema publishes conditions, object has them", support: statusConditionsPresent,
			objectHasConditions: true, expected: true,
		},
		{
			name: "schema has no conditions field", support: statusConditionsAbsent,
			objectHasConditions: false, expected: false,
		},
		{
			name:    "schema has no conditions field, stale object status has conditions",
			support: statusConditionsAbsent, objectHasConditions: true, expected: false,
		},
		{
			name: "schema unreadable, object has no conditions yet", support: statusConditionsUnknown,
			objectHasConditions: false, expected: false,
		},
		{
			name: "schema unreadable, object has conditions", support: statusConditionsUnknown,
			objectHasConditions: true, expected: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			actual := usesConditionGate(testCase.support, testCase.objectHasConditions)
			if actual != testCase.expected {
				t.Errorf("usesConditionGate(%d, %t) = %t, expected %t",
					testCase.support, testCase.objectHasConditions, actual, testCase.expected)
			}
		})
	}
}

func TestReadCRDStatusConditions(t *testing.T) {
	testCases := []struct {
		name             string
		present          bool
		statusProperties string
		expected         statusConditionsSupport
	}{
		{
			name:             "status schema publishes conditions",
			present:          true,
			statusProperties: `{"syncStatus": {"type": "string"}, "conditions": {"type": "array"}}`,
			expected:         statusConditionsPresent,
		},
		{
			name:             "status schema without conditions, as on operator 5.0 and older",
			present:          true,
			statusProperties: `{"syncStatus": {"type": "string"}}`,
			expected:         statusConditionsAbsent,
		},
		{
			name:     "CRD not served by the cluster",
			expected: statusConditionsAbsent,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var crds []*unstructured.Unstructured
			if testCase.present {
				crds = append(crds, testCRD(t, sriovNodeStateCRDName, testCase.statusProperties))
			}

			apiClient := testClientWithCRDs(t, crds...)

			actual, err := readCRDStatusConditions(apiClient, sriovNodeStateCRDName)
			if err != nil {
				t.Fatalf("readCRDStatusConditions returned an unexpected error: %v", err)
			}

			if actual != testCase.expected {
				t.Errorf("readCRDStatusConditions = %d, expected %d", actual, testCase.expected)
			}
		})
	}
}

func TestStatusConditionsSupportForIsCached(t *testing.T) {
	crd := testCRD(t, sriovPoolConfigCRDName, `{"conditions": {"type": "array"}}`)
	apiClient := testClientWithCRDs(t, crd)

	if actual := statusConditionsSupportFor(apiClient, sriovPoolConfigCRDName); actual != statusConditionsPresent {
		t.Fatalf("first call = %d, expected %d", actual, statusConditionsPresent)
	}

	// Remove the CRD: a second call must answer from the cache instead of re-reading the API.
	gvr := crdGVR
	if err := apiClient.Resource(gvr).Delete(t.Context(), sriovPoolConfigCRDName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("failed to delete the test CRD: %v", err)
	}

	if actual := statusConditionsSupportFor(apiClient, sriovPoolConfigCRDName); actual != statusConditionsPresent {
		t.Errorf("second call = %d, expected the cached %d", actual, statusConditionsPresent)
	}
}

func TestStatusConditionsSupportForWithoutAPIClient(t *testing.T) {
	if actual := statusConditionsSupportFor(nil, sriovNodeStateCRDName); actual != statusConditionsUnknown {
		t.Errorf("statusConditionsSupportFor(nil, ...) = %d, expected %d", actual, statusConditionsUnknown)
	}
}

func TestIsSriovOperatorConfigAbsent(t *testing.T) {
	testCases := []struct {
		name     string
		objects  []runtime.Object
		expected bool
	}{
		{name: "config absent", objects: nil, expected: true},
		{
			name: "config present",
			objects: []runtime.Object{&srIovV1.SriovOperatorConfig{
				ObjectMeta: metav1.ObjectMeta{Name: sriovOperatorConfigName, Namespace: "sriov-operator"},
			}},
			expected: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			apiClient := clients.GetTestClients(clients.TestClientParams{
				K8sMockObjects:  testCase.objects,
				SchemeAttachers: []clients.SchemeAttacher{srIovV1.AddToScheme},
			})

			if actual := isSriovOperatorConfigAbsent(apiClient, "sriov-operator"); actual != testCase.expected {
				t.Errorf("isSriovOperatorConfigAbsent = %t, expected %t", actual, testCase.expected)
			}
		})
	}
}
