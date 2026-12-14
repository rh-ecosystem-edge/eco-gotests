package sriovoperator

import (
	"context"
	"fmt"
	"sync"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
)

// crdGVR is the GVR used to read the CRDs the SR-IOV operator serves.
var crdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

// Names of the SR-IOV CRDs whose status schema decides whether a condition gate is possible.
const (
	sriovOperatorConfigCRDName = "sriovoperatorconfigs.sriovnetwork.openshift.io"
	sriovNodeStateCRDName      = "sriovnetworknodestates.sriovnetwork.openshift.io"
	sriovPoolConfigCRDName     = "sriovnetworkpoolconfigs.sriovnetwork.openshift.io"
)

// statusConditionsSupport reports whether the installed CRD of a kind publishes status.conditions.
type statusConditionsSupport int

const (
	// statusConditionsUnknown means the CRD could not be read. Callers then fall back to the
	// status of the individual object, which is what they did before the schema check existed.
	statusConditionsUnknown statusConditionsSupport = iota
	// statusConditionsAbsent means the served CRD schema has no status.conditions field, so no
	// object of that kind can ever publish one. The Ready condition gate is unusable there.
	statusConditionsAbsent
	// statusConditionsPresent means the served CRD schema has status.conditions, so every object
	// of that kind is expected to publish one once it is reconciled.
	statusConditionsPresent
)

type statusConditionsCacheKey struct {
	apiClient *clients.Settings
	crdName   string
}

var (
	statusConditionsCache   = map[statusConditionsCacheKey]statusConditionsSupport{}
	statusConditionsCacheMu sync.Mutex
)

// statusConditionsSupportFor reports whether the CRD of crdName publishes status.conditions.
// The answer is cached per client and CRD, because a CRD schema does not change while tests run
// against a cluster.
func statusConditionsSupportFor(apiClient *clients.Settings, crdName string) statusConditionsSupport {
	if apiClient == nil || apiClient.Interface == nil {
		klog.V(90).Infof("Cannot read CRD %s without an API client", crdName)

		return statusConditionsUnknown
	}

	key := statusConditionsCacheKey{apiClient: apiClient, crdName: crdName}

	statusConditionsCacheMu.Lock()
	defer statusConditionsCacheMu.Unlock()

	if support, cached := statusConditionsCache[key]; cached {
		return support
	}

	support, err := readCRDStatusConditions(apiClient, crdName)
	if err != nil {
		// Reading CRDs needs cluster-scoped permission that a restricted test service account may
		// not have. That is not fatal: callers keep the per-object behaviour they had before.
		klog.V(90).Infof("Cannot read CRD %s, using per-object status instead: %v", crdName, err)

		return statusConditionsUnknown
	}

	statusConditionsCache[key] = support

	return support
}

// usesConditionGate decides between the condition gate and the legacy gate for one object.
// The CRD schema wins when it could be read; an individual object's status only decides when the
// schema is unknown, because an object that has not been reconciled yet also has no conditions.
func usesConditionGate(support statusConditionsSupport, objectHasConditions bool) bool {
	switch support {
	case statusConditionsPresent:
		return true
	case statusConditionsAbsent:
		return false
	case statusConditionsUnknown:
		return objectHasConditions
	}

	return objectHasConditions
}

// readCRDStatusConditions reports whether any served version of crdName declares a
// status.conditions property.
func readCRDStatusConditions(apiClient *clients.Settings, crdName string) (statusConditionsSupport, error) {
	klog.V(90).Infof("Reading the status schema of CRD %s", crdName)

	crd, err := apiClient.Resource(crdGVR).Get(context.TODO(), crdName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The operator does not serve this kind at all, so it cannot publish conditions.
			return statusConditionsAbsent, nil
		}

		return statusConditionsUnknown, fmt.Errorf("failed to get CRD %s: %w", crdName, err)
	}

	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil {
		return statusConditionsUnknown, fmt.Errorf("failed to read spec.versions of CRD %s: %w", crdName, err)
	}

	if !found || len(versions) == 0 {
		return statusConditionsUnknown, fmt.Errorf("CRD %s has no spec.versions", crdName)
	}

	for _, rawVersion := range versions {
		version, ok := rawVersion.(map[string]interface{})
		if !ok {
			continue
		}

		if served, servedSet, _ := unstructured.NestedBool(version, "served"); servedSet && !served {
			continue
		}

		_, hasConditions, _ := unstructured.NestedFieldNoCopy(
			version, "schema", "openAPIV3Schema", "properties", "status", "properties", "conditions")
		if hasConditions {
			return statusConditionsPresent, nil
		}
	}

	return statusConditionsAbsent, nil
}
