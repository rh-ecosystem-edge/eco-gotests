package tsparams

import (
	"github.com/openshift-kni/k8sreporter"
	corev1 "k8s.io/api/core/v1"
	policiesv1 "open-cluster-management.io/governance-policy-propagator/api/v1"
	cguv1alpha1 "open-cluster-management.io/multicloud-operators-subscription/pkg/apis/apps/placementrule/v1"
)

const (
	// LabelSuite represents core upgrade test suite label.
	LabelSuite = "core-upgrade"
	// LabelCoreUpgrade422To50 represents upgrade test label.
	LabelCoreUpgrade422To50 = "core-upgrade-4-22-to-5-0"

	// ZTPPoliciesNamespace is the namespace where ZTP policies are deployed.
	ZTPPoliciesNamespace = "ztp-core-policies"
	// DefaultCGUNamespace is the default namespace for CGUs.
	DefaultCGUNamespace = "default"

	// CGUTimeout is the timeout for CGU to complete (in minutes).
	CGUTimeout = 480
	// CGUPollInterval is the interval to poll CGU status (in seconds).
	CGUPollInterval = 30
)

var (
	// Labels represents the range of labels that can be used for test cases selection.
	Labels = []string{LabelSuite, LabelCoreUpgrade422To50}

	// ReporterNamespacesToDump tells the reporter which namespaces to collect pod logs from.
	ReporterNamespacesToDump = map[string]string{
		ZTPPoliciesNamespace: "ztp-policies",
		DefaultCGUNamespace:  "cgu",
		"openshift-operators": "operators",
	}

	// ReporterCRsToDump is the CRs the reporter should dump.
	ReporterCRsToDump = []k8sreporter.CRData{
		{Cr: &corev1.NamespaceList{}},
		{Cr: &corev1.PodList{}},
		{Cr: &policiesv1.PolicyList{}},
		{Cr: &cguv1alpha1.PlacementRuleList{}},
	}

	// ManagedClusterLabels are the labels applied to the managed cluster during upgrade.
	ManagedClusterLabels = struct {
		Upgrade422      string
		Upgrade50       string
		UpgradeFinish   string
		UpgradePrecache string
	}{
		Upgrade422:      "upgrade-version-4-22",
		Upgrade50:       "upgrade-version-5-0",
		UpgradeFinish:   "upgrade-finish",
		UpgradePrecache: "upgrade-precache",
	}

	// PolicyNames contains the names of policies used in the upgrade.
	PolicyNames = struct {
		// 4.22 policies
		Prep422     string
		OCP422      string
		OLM422      string
		Validate422 string
		// 5.0 policies
		Prep50     string
		OCP50      string
		OLM50      string
		Validate50 string
		// Worker finish policies
		Workers1 string
		Workers2 string
		Workers3 string
		// Precache policies
		PrecacheControlplane422 string
		PrecacheWorker422       string
		PrecacheValidator422    string
		PrecacheControlplane50  string
		PrecacheWorker50        string
		PrecacheValidator50     string
	}{
		Prep422:                 "core-upgrade-prep-4-22",
		OCP422:                  "core-upgrade-ocp-4-22",
		OLM422:                  "core-upgrade-olm-4-22",
		Validate422:             "core-upgrade-validate-4-22",
		Prep50:                  "core-upgrade-prep-5-0",
		OCP50:                   "core-upgrade-ocp-5-0",
		OLM50:                   "core-upgrade-olm-5-0",
		Validate50:              "core-upgrade-validate-5-0",
		Workers1:                "core-upgrade-workers-1",
		Workers2:                "core-upgrade-workers-2",
		Workers3:                "core-upgrade-workers-3",
		PrecacheControlplane422: "core-upgrade-precache-controlplane-4-22",
		PrecacheWorker422:       "core-upgrade-precache-worker-4-22",
		PrecacheValidator422:    "core-upgrade-precache-validator-4-22",
		PrecacheControlplane50:  "core-upgrade-precache-controlplane-5-0",
		PrecacheWorker50:        "core-upgrade-precache-worker-5-0",
		PrecacheValidator50:     "core-upgrade-precache-validator-5-0",
	}

	// CGUNames contains the names of CGUs created during upgrade.
	CGUNames = struct {
		Precache    string
		Upgrade422  string
		Upgrade50   string
		UpgradeFinish string
	}{
		Precache:    "core-upgrade-precache",
		Upgrade422:  "core-upgrade-4-22",
		Upgrade50:   "core-upgrade-5-0",
		UpgradeFinish: "core-upgrade-finish",
	}
)
