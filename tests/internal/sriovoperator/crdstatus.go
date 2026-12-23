package sriovoperator

import (
	"context"
	"fmt"
	"sync"
	"time"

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

// Reading a CRD needs cluster-scoped get permission and can fail on a transient API error, so the
// read is retried before it is reported: a suite that runs for hours should not abort on one blip.
const (
	crdReadAttempts      = 3
	crdReadRetryInterval = 2 * time.Second
)

// statusConditionsSupport reports whether the installed CRD of a kind publishes status.conditions.
type statusConditionsSupport int

const (
	// statusConditionsAbsent means the served CRD schema has no status.conditions field, so no
	// object of that kind can ever publish one. The Ready condition gate is unusable there.
	statusConditionsAbsent statusConditionsSupport = iota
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
// against a cluster. It returns an error only when the schema cannot be read at all.
func statusConditionsSupportFor(apiClient *clients.Settings, crdName string) (statusConditionsSupport, error) {
	if apiClient == nil || apiClient.Interface == nil {
		return statusConditionsAbsent, fmt.Errorf("cannot read CRD %s without an API client", crdName)
	}

	key := statusConditionsCacheKey{apiClient: apiClient, crdName: crdName}

	statusConditionsCacheMu.Lock()
	cached, found := statusConditionsCache[key]
	statusConditionsCacheMu.Unlock()

	if found {
		return cached, nil
	}

	support, err := readCRDStatusConditionsWithRetry(apiClient, crdName)
	if err != nil {
		// Without the schema there is no way to tell a pre-5.1 CRD from an object that has not
		// been reconciled yet. Silently running the weaker gate would hide real readiness
		// failures, so the caller gets an error it can report.
		return statusConditionsAbsent, err
	}

	statusConditionsCacheMu.Lock()
	statusConditionsCache[key] = support
	statusConditionsCacheMu.Unlock()

	return support, nil
}

// usesConditionGate reports whether an object of a kind must be gated on status.conditions.
func usesConditionGate(support statusConditionsSupport) bool {
	return support == statusConditionsPresent
}

// readCRDStatusConditionsWithRetry retries the schema read a bounded number of times.
func readCRDStatusConditionsWithRetry(
	apiClient *clients.Settings, crdName string) (statusConditionsSupport, error) {
	var (
		support statusConditionsSupport
		err     error
	)

	for attempt := 1; attempt <= crdReadAttempts; attempt++ {
		support, err = readCRDStatusConditions(apiClient, crdName)
		if err == nil {
			break
		}

		if attempt < crdReadAttempts {
			klog.V(90).Infof("Cannot read CRD %s (attempt %d of %d), retrying in %s: %v",
				crdName, attempt, crdReadAttempts, crdReadRetryInterval, err)

			time.Sleep(crdReadRetryInterval)
		}
	}

	if err != nil {
		return statusConditionsAbsent, fmt.Errorf(
			"failed to read CRD %s after %d attempts, reading CRDs needs cluster-scoped get permission: %w",
			crdName, crdReadAttempts, err)
	}

	return support, nil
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

		return statusConditionsAbsent, fmt.Errorf("failed to get CRD %s: %w", crdName, err)
	}

	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil {
		return statusConditionsAbsent, fmt.Errorf("failed to read spec.versions of CRD %s: %w", crdName, err)
	}

	if !found || len(versions) == 0 {
		return statusConditionsAbsent, fmt.Errorf("CRD %s has no spec.versions", crdName)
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
