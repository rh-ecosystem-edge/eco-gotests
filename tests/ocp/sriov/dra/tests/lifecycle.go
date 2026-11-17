package tests

import (
	"context"
	"errors"
	"fmt"
	"sort"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/daemonset"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/resource"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/sriov"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/sriovdra"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/dra/internal/draenv"
	draparams "github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/dra/internal/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/ocpsriovinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/tsparams"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	featureGate   = "dynamicResourceAllocation"
	driverDS      = "sriov-dra-driver"
	pluginDS      = "sriov-device-plugin"
	ownerLabel    = "sriovnetwork.openshift.io/generated-by"
	ownerValue    = "sriov-network-operator"
	resourceLabel = "sriovnetwork.openshift.io/resource-name"
	poolLabel     = "sriovnetwork.openshift.io/resource-pool"
	nodeLabel     = "sriovnetwork.openshift.io/node"
)

type lifecycle struct {
	namespace, node, pf, name, hostname string
	flagPresent                         bool
}

var _ = Describe("DRA provider lifecycle", Ordered, Serial, Label(tsparams.LabelDRA), func() {
	var state *lifecycle

	BeforeAll(func(ctx SpecContext) {
		state = &lifecycle{
			namespace: SriovOcpConfig.OcpSriovOperatorNamespace,
			name:      "ecodra" + string(uuid.NewUUID())[:8],
		}

		By("Checking operator-wide prerequisites without deleting existing configuration")
		Expect(state.validatePrerequisites(ctx)).To(Succeed())
		DeferCleanup(func() {
			Expect(state.restoreConfiguration()).To(Succeed(),
				"DRA cleanup failed; inspect test-owned policies and restore the recorded feature flag manually")
		})
	})
	It("deploys the DRA driver and removes the device plugin", func(ctx SpecContext) {
		By("Enabling the operator-wide DRA provider")
		Eventually(ctx, state.setDRAFeatureFlag).WithArguments(true, true).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkDaemonSetReady).WithArguments(ctx, driverDS).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkDaemonSetAbsent).WithArguments(ctx, pluginDS).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
	})
	It("creates the operator-managed base DeviceClass", func(ctx SpecContext) {
		Eventually(ctx, state.checkDeviceClass).WithArguments(draenv.Driver, false).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
	})
	It("reconciles a two-VF policy into DRA resources", func(ctx SpecContext) {
		By(fmt.Sprintf("Creating test policy %s on node %s PF %s", state.name, state.node, state.pf))
		Expect(state.createTestPolicy()).To(Succeed())
		Eventually(ctx, state.checkPFConfiguration).WithArguments(draparams.InitialVFs).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkDaemonSetReady).WithArguments(ctx, driverDS).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkGeneratedResources).WithArguments(ctx).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
	})
	It("advertises the initial VFs only on the selected node", func(ctx SpecContext) {
		Eventually(ctx, state.checkAdvertisedDevices).WithArguments(draparams.InitialVFs).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
	})
	It("updates advertised VFs after an in-place policy update", func(ctx SpecContext) {
		By("Updating NumVfs on the existing policy from two to four")
		Eventually(ctx, state.updatePolicyVFs).WithArguments(ctx, draparams.UpdatedVFs).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkPFConfiguration).WithArguments(draparams.UpdatedVFs).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkAdvertisedDevices).WithArguments(draparams.UpdatedVFs).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
	})
	It("removes DRA resources and restores the device plugin", func(ctx SpecContext) {
		By("Removing the test policy before switching providers")
		Expect(state.deleteTestPolicy()).To(Succeed())
		Eventually(ctx, state.checkPFConfiguration).WithArguments(0).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.setDRAFeatureFlag).WithArguments(false, true).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkDaemonSetAbsent).WithArguments(ctx, driverDS).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkGeneratedResourcesAbsent).WithArguments(ctx).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		By("Creating the test policy in device-plugin mode")
		Expect(state.createTestPolicy()).To(Succeed())
		Eventually(ctx, state.checkPFConfiguration).WithArguments(draparams.InitialVFs).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
		Eventually(ctx, state.checkDaemonSetReady).WithArguments(ctx, pluginDS).
			WithTimeout(draparams.ReconcileTimeout).WithPolling(draparams.PollInterval).Should(Succeed())
	})
})

// validatePrerequisites checks for a clean provider state and chooses hardware before any mutation.
func (s *lifecycle) validatePrerequisites(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, draparams.APIRequestTimeout)
	defer cancel()

	cfg, err := pullConfig(s.namespace)
	if err != nil {
		return err
	}

	value, present := cfg.Object.Spec.FeatureGates[featureGate]
	s.flagPresent = present

	if value {
		return fmt.Errorf("DRA must be disabled before lifecycle testing")
	}

	policies, err := sriov.ListPolicy(APIClient, s.namespace, runtimeclient.ListOptions{Namespace: s.namespace})
	if err != nil {
		return err
	}

	for _, policyBuilder := range policies {
		if policyBuilder.Object.Name != "default" || policyBuilder.Object.Spec.NumVfs != 0 ||
			policyBuilder.Object.Spec.ResourceName != "" {
			return fmt.Errorf("existing policy %s prevents exclusive provider transition", policyBuilder.Object.Name)
		}
	}

	classes, err := resource.ListDeviceClasses(APIClient)
	if err != nil {
		return err
	}

	for _, deviceClass := range classes {
		if deviceClass.Object.Labels[ownerLabel] == ownerValue {
			return fmt.Errorf("existing operator DRA class %s must be resolved first", deviceClass.Object.Name)
		}
	}

	attrs, err := sriovdra.ListDeviceAttributes(ctx, APIClient, s.namespace)
	if err != nil {
		return err
	}

	if len(attrs) != 0 {
		return fmt.Errorf("existing DeviceAttributes prevent isolated run")
	}

	policiesDRA, err := sriovdra.ListSriovResourcePolicies(ctx, APIClient, s.namespace)
	if err != nil {
		return err
	}

	if len(policiesDRA) != 0 {
		return fmt.Errorf("existing SriovResourcePolicies prevent isolated run")
	}

	return s.selectNodeAndPF()
}

// selectNodeAndPF selects the first worker by name and first configured interface, then checks capacity.
func (s *lifecycle) selectNodeAndPF() error {
	selected, err := nodes.List(APIClient, metav1.ListOptions{LabelSelector: SriovOcpConfig.WorkerLabel})
	if err != nil {
		return err
	}

	if len(selected) == 0 {
		return fmt.Errorf("no nodes match worker selector %q", SriovOcpConfig.WorkerLabel)
	}

	sort.Slice(selected, func(i, j int) bool { return selected[i].Object.Name < selected[j].Object.Name })
	s.node = selected[0].Object.Name

	interfaces, err := SriovOcpConfig.GetSriovInterfaces(1)
	if err != nil {
		return err
	}

	s.pf = interfaces[0]

	s.hostname = selected[0].Object.Labels[corev1.LabelHostname]
	if s.hostname == "" {
		return fmt.Errorf("selected node lacks hostname label")
	}

	matches, err := nodes.List(APIClient, metav1.ListOptions{LabelSelector: corev1.LabelHostname + "=" + s.hostname})
	if err != nil {
		return err
	}

	if len(matches) != 1 {
		return fmt.Errorf("hostname label must select exactly one node")
	}

	nodeState := sriov.NewNetworkNodeStateBuilder(APIClient, s.node, s.namespace)
	if err := nodeState.Discover(); err != nil {
		return err
	}

	for _, nic := range nodeState.Objects.Status.Interfaces {
		if nic.Name == s.pf {
			if nic.TotalVfs < draparams.UpdatedVFs {
				return fmt.Errorf("PF %s supports fewer than four VFs", s.pf)
			}

			return s.checkPFConfiguration(0)
		}
	}

	return fmt.Errorf("PF %s not found on operator-managed node %s", s.pf, s.node)
}

// setDRAFeatureFlag sets or removes only the DRA flag entry, preserving unrelated configuration.
func (s *lifecycle) setDRAFeatureFlag(value, present bool) error {
	cfg, err := pullConfig(s.namespace)
	if err != nil {
		return err
	}

	if present {
		if cfg.Definition.Spec.FeatureGates == nil {
			cfg.Definition.Spec.FeatureGates = map[string]bool{}
		}

		cfg.Definition.Spec.FeatureGates[featureGate] = value
	} else {
		delete(cfg.Definition.Spec.FeatureGates, featureGate)
	}

	_, err = cfg.Update()

	return err
}

// newTestPolicyBuilder describes the uniquely named policy on the selected node/PF.
func (s *lifecycle) newTestPolicyBuilder() *sriov.PolicyBuilder {
	return sriov.NewPolicyBuilder(APIClient, s.name, s.namespace, s.name, draparams.InitialVFs,
		[]string{s.pf}, map[string]string{corev1.LabelHostname: s.hostname}).WithDevType("netdevice")
}

// createTestPolicy creates a two-VF policy; an existing name is an error.
func (s *lifecycle) createTestPolicy() error {
	builder := s.newTestPolicyBuilder()
	if _, err := builder.Get(); !apierrors.IsNotFound(err) {
		if err != nil {
			return err
		}

		return fmt.Errorf("policy %s already exists", s.name)
	}

	_, err := builder.Create()

	return err
}

// deleteTestPolicy removes this run's randomly named policy and tolerates absence.
func (s *lifecycle) deleteTestPolicy() error {
	builder, err := s.getTestPolicy()
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return err
	}

	return builder.Delete()
}

// updatePolicyVFs refreshes the policy before updating NumVfs, allowing conflict retries.
func (s *lifecycle) updatePolicyVFs(ctx context.Context, vfs int) error {
	ctx, cancel := context.WithTimeout(ctx, draparams.APIRequestTimeout)
	defer cancel()

	builder, err := s.getTestPolicy()
	if err != nil {
		return err
	}

	builder.Definition.Spec.NumVfs = vfs
	_, err = builder.Update(ctx)

	return err
}

// checkPFConfiguration requires desired and observed VF counts and successful node reconciliation.
func (s *lifecycle) checkPFConfiguration(vfs int) error {
	if vfs == 0 {
		if _, err := s.getTestPolicy(); !apierrors.IsNotFound(err) {
			if err != nil {
				return err
			}

			return fmt.Errorf("policy %s still exists", s.name)
		}
	}

	nodeState := sriov.NewNetworkNodeStateBuilder(APIClient, s.node, s.namespace)
	if err := nodeState.Discover(); err != nil {
		return err
	}

	if nodeState.Objects.Status.SyncStatus != "Succeeded" {
		return fmt.Errorf("node sync status: %s", nodeState.Objects.Status.SyncStatus)
	}

	desired := 0

	for _, nic := range nodeState.Objects.Spec.Interfaces {
		if nic.Name == s.pf {
			desired = nic.NumVfs
		}
	}

	for _, nic := range nodeState.Objects.Status.Interfaces {
		if nic.Name == s.pf {
			if nic.NumVfs == vfs && desired == vfs {
				return nil
			}

			return fmt.Errorf("PF %s desired=%d observed=%d expected=%d", s.pf, desired, nic.NumVfs, vfs)
		}
	}

	return fmt.Errorf("selected PF missing")
}

// checkDaemonSetReady requires a nonempty, current and fully ready rollout; ready pods have completed init.
func (s *lifecycle) checkDaemonSetReady(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, draparams.APIRequestTimeout)
	defer cancel()

	daemonSet, err := daemonset.PullWithContext(ctx, APIClient, name, s.namespace)
	if err != nil {
		return err
	}

	if name == driverDS && len(daemonSet.Object.Spec.Template.Spec.InitContainers) == 0 {
		return fmt.Errorf("DRA driver DaemonSet lacks required init containers")
	}

	status := daemonSet.Object.Status
	if status.DesiredNumberScheduled == 0 ||
		status.ObservedGeneration < daemonSet.Object.Generation ||
		status.NumberReady != status.DesiredNumberScheduled ||
		status.UpdatedNumberScheduled != status.DesiredNumberScheduled {
		return fmt.Errorf("DaemonSet %s rollout incomplete: %+v", name, status)
	}

	return nil
}

// checkDaemonSetAbsent succeeds only when the named DaemonSet is NotFound.
func (s *lifecycle) checkDaemonSetAbsent(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, draparams.APIRequestTimeout)
	defer cancel()

	_, err := daemonset.PullWithContext(ctx, APIClient, name, s.namespace)
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return err
	}

	return fmt.Errorf("DaemonSet %s still exists", name)
}

// checkDeviceClass validates operator ownership and, for a policy class, the resource label.
func (s *lifecycle) checkDeviceClass(name string, perResource bool) error {
	deviceClass, err := resource.NewDeviceClassBuilder(APIClient, name).Get()
	if err != nil {
		return err
	}

	if deviceClass.Labels[ownerLabel] != ownerValue {
		return fmt.Errorf("class %s lacks owner label", name)
	}

	if perResource && deviceClass.Labels[resourceLabel] != s.name {
		return fmt.Errorf("class resource label mismatch")
	}

	return nil
}

// checkGeneratedResources checks policy-generated classes, attributes and node resource configuration.
func (s *lifecycle) checkGeneratedResources(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, draparams.APIRequestTimeout)
	defer cancel()

	if err := s.checkDeviceClass(s.name, true); err != nil {
		return err
	}

	attrs, err := sriovdra.PullDeviceAttributes(ctx, APIClient, s.name+"-attrs", s.namespace)
	if err != nil {
		return err
	}

	if attrs.Object.Labels[ownerLabel] != ownerValue || attrs.Object.Labels[poolLabel] != s.name {
		return fmt.Errorf("DeviceAttributes labels incorrect")
	}

	attribute := attrs.Object.Spec.Attributes[resourcev1.QualifiedName(draenv.ResourceAttribute)]
	if attribute.StringValue == nil || *attribute.StringValue != "openshift.io/"+s.name {
		return fmt.Errorf("DeviceAttributes resource attribute mismatch")
	}

	policy, err := sriovdra.PullSriovResourcePolicy(ctx, APIClient, s.node, s.namespace)
	if err != nil {
		return err
	}

	if policy.Object.Labels[ownerLabel] != ownerValue || policy.Object.Labels[nodeLabel] != s.node ||
		len(policy.Object.Spec.Configs) == 0 {
		return fmt.Errorf("SriovResourcePolicy labels/configs incorrect")
	}

	return nil
}

// checkGeneratedResourcesAbsent checks that operator-generated DRA resources have been removed.
func (s *lifecycle) checkGeneratedResourcesAbsent(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, draparams.APIRequestTimeout)
	defer cancel()

	labels := runtimeclient.MatchingLabels{ownerLabel: ownerValue}

	attrs, err := sriovdra.ListDeviceAttributes(ctx, APIClient, s.namespace, labels)
	if err != nil {
		return err
	}

	policies, err := sriovdra.ListSriovResourcePolicies(ctx, APIClient, s.namespace, labels)
	if err != nil {
		return err
	}

	classes, err := resource.ListDeviceClasses(APIClient, labels)
	if err != nil {
		return err
	}

	if len(attrs)+len(policies)+len(classes) != 0 {
		return fmt.Errorf("operator-generated DRA resources still exist")
	}

	_, err = resource.NewDeviceClassBuilder(APIClient, draenv.Driver).Get()
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return err
	}

	return fmt.Errorf("base DeviceClass still exists")
}

// checkAdvertisedDevices checks the expected count on the selected node and zero on other nodes.
func (s *lifecycle) checkAdvertisedDevices(expected int) error {
	builders, err := resource.ListResourceSlicesByDriver(APIClient, draenv.Driver)
	if err != nil {
		return err
	}

	slices := make([]resourcev1.ResourceSlice, 0, len(builders))
	names := map[string]bool{s.node: true}

	for _, b := range builders {
		slices = append(slices, *b.Object)
		if b.Object.Spec.NodeName != nil {
			names[*b.Object.Spec.NodeName] = true
		}
	}

	for node := range names {
		count, err := draenv.CountDevices(slices, node, "openshift.io/"+s.name)
		if err != nil {
			return err
		}

		want := 0
		if node == s.node {
			want = expected
		}

		if count != want {
			return fmt.Errorf("node %s advertises %d devices, expected %d", node, count, want)
		}
	}

	return nil
}

// poll retries a cleanup check and preserves its last error when the deadline expires.
func poll(fn func(context.Context) error) error {
	var last error

	err := wait.PollUntilContextTimeout(context.Background(), draparams.PollInterval, draparams.ReconcileTimeout,
		true, func(ctx context.Context) (bool, error) {
			last = fn(ctx)

			return last == nil, nil
		})
	if err != nil {
		return errors.Join(err, last)
	}

	return nil
}

// restoreConfiguration removes the test policy before restoring the original feature flag entry.
func (s *lifecycle) restoreConfiguration() error {
	if err := s.deleteTestPolicy(); err != nil {
		return err
	}

	if err := poll(func(context.Context) error { return s.checkPFConfiguration(0) }); err != nil {
		return fmt.Errorf("refusing provider switch before policy/PF cleanup: %w", err)
	}

	if err := poll(func(context.Context) error { return s.setDRAFeatureFlag(false, s.flagPresent) }); err != nil {
		return err
	}

	return errors.Join(
		poll(func(ctx context.Context) error { return s.checkDaemonSetAbsent(ctx, driverDS) }),
		poll(s.checkGeneratedResourcesAbsent),
	)
}

// pullConfig reads operator config without suppressing API errors.
func pullConfig(namespace string) (*sriov.OperatorConfigBuilder, error) {
	builder := sriov.NewOperatorConfigBuilder(APIClient, namespace)

	object, err := builder.Get()
	if err != nil {
		return nil, err
	}

	builder.Object = object
	builder.Definition = object.DeepCopy()

	return builder, nil
}

// getTestPolicy reads the named policy, preserving API errors for absence checks.
func (s *lifecycle) getTestPolicy() (*sriov.PolicyBuilder, error) {
	builder := s.newTestPolicyBuilder()

	object, err := builder.Get()
	if err != nil {
		return nil, err
	}

	builder.Object = object
	builder.Definition = object.DeepCopy()

	return builder, nil
}
