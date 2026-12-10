package rdscorecommon

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nmstate"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/internal/remote"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
)

const (
	// RFC 5737 TEST-NET-1 - Reserved for documentation and testing.
	// This subnet is GUARANTEED never to be used in production networks.
	testSubnet = "192.0.2.0/24"
	// Low priority - doesn't override existing rules (e.g. priority 998 used in production).
	testPriority = 10000
	// Custom table - avoids conflicts with main table (254) and existing tables (999).
	testRouteTable = 1000
)

var (
	testNodeSelector = map[string]string{
		"node-role.kubernetes.io/appworker": "",
	}
)

// VerifyRouteRuleAdd tests adding a route-rule (NGC-52 Scenario #8).
//
//nolint:funlen
func VerifyRouteRuleAdd(ctx SpecContext) {
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("===== TEST: Add IP rules (NGC-52 Scenario #8) =====")

	// Pre-test cleanup: Remove any leftover test-ngc52 NNCPs and verify node cleanup
	By("Pre-test cleanup: removing leftover test NNCPs")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleaning up any leftover test-ngc52 NNCPs...")

	// Delete test NNCPs (if they exist) - NMState will remove rules from nodes
	testNNCPs := []string{
		"test-ngc52-add-route-rule",
		"test-ngc52-modify-route-rule",
		"test-ngc52-duplicate-route-rule",
		"test-ngc52-delete-route-rule",
	}
	for _, name := range testNNCPs {
		testPolicy := nmstate.NewPolicyBuilder(APIClient, name, testNodeSelector)
		if testPolicy.Exists() {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Removing NNCP: %s", name)

			_, _ = testPolicy.Delete()
		}
	}

	// Verify node-level cleanup: ensure test route-rules are removed from nodes
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying node-level cleanup (testSubnet=%s)...", testSubnet)

	appworkerList, cleanupErr := nodes.List(
		APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="},
	)
	if cleanupErr == nil && len(appworkerList) > 0 {
		nodeName := appworkerList[0].Object.Name
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking node %s for leftover test route-rules...", nodeName)

		Eventually(func() bool {
			cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

			output, cmdErr := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
			if cmdErr != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Node check failed: %v (retrying...)", cmdErr)

				return false
			}

			// Check if test subnet is gone
			hasTestRule := strings.Contains(output, testSubnet)
			if hasTestRule {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Test route-rule still present on node (waiting for NMState cleanup)...")
			} else {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ No test route-rules found on node")
			}

			return !hasTestRule
		}, 1*time.Minute, 5*time.Second).Should(BeTrue(), "Test route-rules should be removed from node")
	}

	// Pre-cleanup: Recover stale route-rules (Fix #3)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-cleanup: Attempting to recover stale route-rules...")
	cleanupStaleRouteRules(testSubnet, testRouteTable)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-test cleanup completed")

	By(fmt.Sprintf("Creating NNCP with route-rule (subnet: %s, priority: %d, table: %d)",
		testSubnet, testPriority, testRouteTable))
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Test parameters: subnet=%s, priority=%d, table=%d",
		testSubnet, testPriority, testRouteTable)

	policy := nmstate.NewPolicyBuilder(
		APIClient,
		"test-ngc52-add-route-rule",
		testNodeSelector,
	)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("NNCP PolicyBuilder created: name=test-ngc52-add-route-rule")

	policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
`, testSubnet, testPriority, testRouteTable))

	// ✅ DeferCleanup - Cleanup at end of test
	DeferCleanup(func() {
		By("Cleanup: Deleting NNCP and route-rules")
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup starting...")

		if policy != nil && policy.Exists() {
			_, err := policy.Delete()
			if err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP delete returned error: %v", err)
			}

			time.Sleep(5 * time.Second)

			if policy.Exists() {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP still exists - forcing node-level cleanup")
				cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
			}
		}

		cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup completed")
	})

	// Create NNCP
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Creating NNCP resource in cluster...")

	_, err := policy.Create()
	Expect(err).ToNot(HaveOccurred(), "Failed to create NNCP")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP resource created successfully")

	// Wait for NNCP to be applied
	By("Waiting for NNCP to reach Available status")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"Waiting for NNCP to be applied by nmstate-handler (timeout: 2 minutes)...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP status check: NoConditions")

			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"),
		"NNCP Available condition should be True")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP reached Available status")

	// Verify on node (with retry - nmstate-handler may take time to apply)
	By("Verifying route-rule exists on appworker node")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Starting node-level verification...")

	appworkers, err := nodes.List(
		APIClient,
		metav1.ListOptions{
			LabelSelector: "node-role.kubernetes.io/appworker",
		})
	Expect(err).ToNot(HaveOccurred(), "Failed to list appworker nodes")
	Expect(appworkers).ToNot(BeEmpty(), "No appworker nodes found")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Found %d appworker node(s)", len(appworkers))

	nodeName := appworkers[0].Object.Name
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Testing on node: %s", nodeName)

	// Poll for route-rule to appear on node (with Eventually retry)
	cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

	var output string

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Polling for route-rule to appear on node (timeout: 1 min)...")
	Eventually(func() string {
		var cmdErr error

		output, cmdErr = remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
		if cmdErr != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ip rule show failed: %v (retrying...)", cmdErr)

			return ""
		}

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Polling... (got %d bytes)", len(output))

		return output
	}, 1*time.Minute, 3*time.Second).Should(ContainSubstring("192.0.2.0"),
		"Route-rule IP should appear on node within 1 minute")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ Route-rule appeared on node")

	// Verify rule exists with correct parameters
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying route-rule parameters in output...")

	// Match IP and /24 separately - output may contain ANSI color codes breaking the full subnet string
	Expect(output).To(ContainSubstring("192.0.2.0"),
		"Route-rule IP should be present")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ IP 192.0.2.0 found")

	Expect(output).To(ContainSubstring("/24"),
		"Route-rule subnet mask should be present")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ Subnet %s found in output", testSubnet)

	Expect(output).To(ContainSubstring(fmt.Sprintf("%d:", testPriority)),
		"Route-rule priority should be present")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ Priority %d found in output", testPriority)

	Expect(output).To(ContainSubstring(fmt.Sprintf("lookup %d", testRouteTable)),
		"Route-rule table should be present")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ Route table %d found in output", testRouteTable)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓✓✓ TEST PASSED: Route-rule verified on node %s", nodeName)
}

// VerifyRouteRuleModify tests modifying a route-rule using remove-then-add pattern (NGC-52 Scenario #9).
//
//nolint:funlen,gocognit
func VerifyRouteRuleModify(ctx SpecContext) {
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("===== TEST: Modify IP rules (NGC-52 Scenario #9) =====")

	// Pre-test cleanup: Remove any leftover test-ngc52 NNCPs and verify node cleanup
	By("Pre-test cleanup: removing leftover test NNCPs")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleaning up any leftover test-ngc52 NNCPs...")

	// Delete test NNCPs (if they exist) - NMState will remove rules from nodes
	testNNCPs := []string{
		"test-ngc52-add-route-rule",
		"test-ngc52-modify-route-rule",
		"test-ngc52-duplicate-route-rule",
		"test-ngc52-delete-route-rule",
	}
	for _, name := range testNNCPs {
		testPolicy := nmstate.NewPolicyBuilder(APIClient, name, testNodeSelector)
		if testPolicy.Exists() {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Removing NNCP: %s", name)

			_, _ = testPolicy.Delete()
		}
	}

	// Verify node-level cleanup: ensure test route-rules are removed from nodes
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying node-level cleanup (testSubnet=%s)...", testSubnet)

	appworkerList, cleanupErr := nodes.List(
		APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="},
	)
	if cleanupErr == nil && len(appworkerList) > 0 {
		nodeName := appworkerList[0].Object.Name
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking node %s for leftover test route-rules...", nodeName)

		Eventually(func() bool {
			cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

			output, cmdErr := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
			if cmdErr != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Node check failed: %v (retrying...)", cmdErr)

				return false
			}

			// Check if test subnet is gone
			hasTestRule := strings.Contains(output, testSubnet)
			if hasTestRule {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Test route-rule still present on node (waiting for NMState cleanup)...")
			} else {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ No test route-rules found on node")
			}

			return !hasTestRule
		}, 1*time.Minute, 5*time.Second).Should(BeTrue(), "Test route-rules should be removed from node")
	}

	// Pre-cleanup: Recover stale route-rules (Fix #3)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-cleanup: Attempting to recover stale route-rules...")
	cleanupStaleRouteRules(testSubnet, testRouteTable)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-test cleanup completed")

	By("Creating initial route-rule with priority 10000")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Step 1/3: Creating initial route-rule with priority %d", testPriority)

	policy := nmstate.NewPolicyBuilder(
		APIClient,
		"test-ngc52-modify-route-rule",
		testNodeSelector,
	)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("NNCP PolicyBuilder created: name=test-ngc52-modify-route-rule")

	policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
`, testSubnet, testPriority, testRouteTable))

	DeferCleanup(func() {
		By("Cleanup: Deleting NNCP and route-rules")
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup starting...")

		if policy != nil && policy.Exists() {
			_, err := policy.Delete()
			if err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP delete returned error: %v", err)
			}

			time.Sleep(5 * time.Second)

			if policy.Exists() {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP still exists - forcing node-level cleanup")
				cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
			}
		}

		cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup completed")
	})

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Creating initial NNCP...")

	_, err := policy.Create()
	Expect(err).ToNot(HaveOccurred())
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP created")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for NNCP to reach Available status...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ Initial route-rule created")

	// Modify: Remove old rule (state: absent)
	By("Removing old route-rule (state: absent)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"Step 2/3: Removing old route-rule (priority %d) with state: absent", testPriority)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Updating NNCP with state: absent...")

	// Retry Update to handle conflicts
	Eventually(func() error {
		Expect(policy.Exists()).To(BeTrue())
		policy.Definition = policy.Object
		policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
    state: absent
`, testSubnet, testPriority, testRouteTable))
		_, err = policy.Update(false)

		return err
	}, 2*time.Minute, 2*time.Second).Should(Succeed(), "NNCP update should succeed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP updated")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for removal to be applied...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))

	// Verify removal
	By("Verifying all route-rules are removed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"Verifying all route-rules are removed from node...")

	appworkers, _ := nodes.List(APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="})
	nodeName := appworkers[0].Object.Name

	cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

	// Wait for rule to be removed with retry
	Eventually(func() string {
		output, _ := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Checking for priority %d removal...", testPriority)

		return output
	}, 1*time.Minute, 5*time.Second).ShouldNot(ContainSubstring(fmt.Sprintf("%d:", testPriority)),
		"Old rule should be removed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ All route-rules removed (priority %d not found)", testPriority)

	// Add new rule with modified priority
	newPriority := testPriority + 1
	By(fmt.Sprintf("Re-adding route-rule with new priority %d", newPriority))
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Step 3/3: Re-adding route-rule with new priority %d", newPriority)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Updating NNCP with new priority...")

	// Retry Update to handle conflicts
	Eventually(func() error {
		Expect(policy.Exists()).To(BeTrue())

		policy.Definition = policy.Object
		policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
`, testSubnet, newPriority, testRouteTable))
		_, err = policy.Update(false)

		return err
	}, 2*time.Minute, 2*time.Second).Should(Succeed(), "NNCP update should succeed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP updated")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for new rule to be applied...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))

	// Verify only new rule exists
	By("Verifying only new rule exists (old priority should NOT be present)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying only new rule exists...")

	appworkers, err = nodes.List(
		APIClient,
		metav1.ListOptions{
			LabelSelector: "node-role.kubernetes.io/appworker",
		})
	Expect(err).ToNot(HaveOccurred(), "Failed to list appworker nodes")
	Expect(appworkers).ToNot(BeEmpty(), "No appworker nodes found")

	nodeName = appworkers[0].Object.Name
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying on node: %s", nodeName)

	cmd = []string{"chroot", "/rootfs", "ip", "rule", "show"}

	// Declare output for use in Eventually and after
	var output string

	// Wait for new rule to appear on node with retry
	Eventually(func() string {
		output, err = remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Failed to execute ip rule: %v", err)

			return ""
		}

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Checking for priority %d...", newPriority)

		return output
	}, 1*time.Minute, 5*time.Second).Should(ContainSubstring(fmt.Sprintf("%d:", newPriority)),
		"New rule should be present")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ New priority %d found", newPriority)

	// Verify old rule is NOT present (after getting fresh output)
	output, err = remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
	Expect(err).ToNot(HaveOccurred(), "Failed to execute ip rule show")

	Expect(output).ToNot(ContainSubstring(fmt.Sprintf("%d:", testPriority)),
		"Old rule should NOT be present")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"  ✓ Old priority %d NOT found (correctly removed)", testPriority)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"✓✓✓ TEST PASSED: Route-rule modified successfully using remove-then-add pattern")
}

// VerifyRouteRuleNegative tests in-place modification creates duplicates (NGC-52 limitation).
//
//nolint:funlen,gocognit
func VerifyRouteRuleNegative(ctx SpecContext) {
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("===== TEST: In-place modification (NGC-52 Limitation) =====")

	// Pre-test cleanup: Remove any leftover test-ngc52 NNCPs and verify node cleanup
	By("Pre-test cleanup: removing leftover test NNCPs")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleaning up any leftover test-ngc52 NNCPs...")

	// Delete test NNCPs (if they exist) - NMState will remove rules from nodes
	testNNCPs := []string{
		"test-ngc52-add-route-rule",
		"test-ngc52-modify-route-rule",
		"test-ngc52-duplicate-route-rule",
		"test-ngc52-delete-route-rule",
	}
	for _, name := range testNNCPs {
		testPolicy := nmstate.NewPolicyBuilder(APIClient, name, testNodeSelector)
		if testPolicy.Exists() {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Removing NNCP: %s", name)

			_, _ = testPolicy.Delete()
		}
	}

	// Verify node-level cleanup: ensure test route-rules are removed from nodes
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying node-level cleanup (testSubnet=%s)...", testSubnet)

	appworkerList, cleanupErr := nodes.List(
		APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="},
	)
	if cleanupErr == nil && len(appworkerList) > 0 {
		nodeName := appworkerList[0].Object.Name
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking node %s for leftover test route-rules...", nodeName)

		Eventually(func() bool {
			cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

			output, cmdErr := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
			if cmdErr != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Node check failed: %v (retrying...)", cmdErr)

				return false
			}

			// Check if test subnet is gone
			hasTestRule := strings.Contains(output, testSubnet)
			if hasTestRule {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Test route-rule still present on node (waiting for NMState cleanup)...")
			} else {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ No test route-rules found on node")
			}

			return !hasTestRule
		}, 1*time.Minute, 5*time.Second).Should(BeTrue(), "Test route-rules should be removed from node")
	}

	// Pre-cleanup: Recover stale route-rules (Fix #3)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-cleanup: Attempting to recover stale route-rules...")
	cleanupStaleRouteRules(testSubnet, testRouteTable)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-test cleanup completed")

	By("Creating initial route-rule with priority 10000")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Step 1/2: Creating initial route-rule with priority %d", testPriority)

	policy := nmstate.NewPolicyBuilder(
		APIClient,
		"test-ngc52-duplicate-route-rule",
		testNodeSelector,
	)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("NNCP PolicyBuilder created: name=test-ngc52-duplicate-route-rule")

	policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
`, testSubnet, testPriority, testRouteTable))

	DeferCleanup(func() {
		By("Cleanup: Deleting NNCP and route-rules")
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup starting...")

		if policy != nil && policy.Exists() {
			_, err := policy.Delete()
			if err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP delete returned error: %v", err)
			}

			time.Sleep(5 * time.Second)

			if policy.Exists() {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP still exists - forcing node-level cleanup")
				cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
			}
		}

		cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup completed")
	})

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Creating initial NNCP...")

	_, err := policy.Create()
	Expect(err).ToNot(HaveOccurred())
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP created")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for initial route-rule to be applied...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ Initial route-rule created")

	// Modify in-place (change priority WITHOUT state: absent)
	newPriority := testPriority + 1
	By(fmt.Sprintf("Modifying priority in-place from %d to %d (WITHOUT removal)",
		testPriority, newPriority))
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"Step 2/2: Modifying in-place %d → %d (WITHOUT state: absent)", testPriority, newPriority)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"⚠️  This demonstrates the NGC-52 limitation - duplication will occur")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Updating NNCP with new priority (in-place)...")

	// Retry Update to handle conflicts
	Eventually(func() error {
		Expect(policy.Exists()).To(BeTrue())
		policy.Definition = policy.Object
		policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
`, testSubnet, newPriority, testRouteTable))
		_, err = policy.Update(false)

		return err
	}, 2*time.Minute, 2*time.Second).Should(Succeed(), "NNCP update should succeed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP updated")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for in-place modification to be applied...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))

	// Verify BOTH rules exist (duplication)
	By("Verifying BOTH old and new rules exist (demonstrates NGC-52 limitation)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking for duplication...")

	appworkers, _ := nodes.List(APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="})
	nodeName := appworkers[0].Object.Name

	cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Executing: %v on node %s", cmd, nodeName)
	output, _ := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)

	// NGC-52 limitation: Both rules should exist
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking for old priority %d...", testPriority)
	Expect(output).To(ContainSubstring(fmt.Sprintf("%d:", testPriority)),
		"Old rule still exists (NGC-52 limitation)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"  ✓ Old priority %d FOUND (should have been removed but wasn't)", testPriority)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking for new priority %d...", newPriority)
	Expect(output).To(ContainSubstring(fmt.Sprintf("%d:", newPriority)),
		"New rule also exists (duplication)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ New priority %d FOUND", newPriority)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"⚠️⚠️⚠️ NGC-52 LIMITATION CONFIRMED: In-place modification created duplicates")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"   Old priority %d: PRESENT (unexpected - should be removed)", testPriority)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"   New priority %d: PRESENT (expected)", newPriority)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"   RECOMMENDATION: Always use remove-then-add pattern (state: absent)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"✓✓✓ TEST PASSED: Duplication behavior confirmed")
}

// VerifyRouteRuleDelete tests deleting a route-rule.
//
//nolint:funlen,gocognit
func VerifyRouteRuleDelete(ctx SpecContext) {
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("===== TEST: Delete IP rules =====")

	// Pre-test cleanup: Remove any leftover test-ngc52 NNCPs and verify node cleanup
	By("Pre-test cleanup: removing leftover test NNCPs")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleaning up any leftover test-ngc52 NNCPs...")

	// Delete test NNCPs (if they exist) - NMState will remove rules from nodes
	testNNCPs := []string{
		"test-ngc52-add-route-rule",
		"test-ngc52-modify-route-rule",
		"test-ngc52-duplicate-route-rule",
		"test-ngc52-delete-route-rule",
	}
	for _, name := range testNNCPs {
		testPolicy := nmstate.NewPolicyBuilder(APIClient, name, testNodeSelector)
		if testPolicy.Exists() {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Removing NNCP: %s", name)

			_, _ = testPolicy.Delete()
		}
	}

	// Verify node-level cleanup: ensure test route-rules are removed from nodes
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying node-level cleanup (testSubnet=%s)...", testSubnet)

	appworkerList, cleanupErr := nodes.List(
		APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="},
	)
	if cleanupErr == nil && len(appworkerList) > 0 {
		nodeName := appworkerList[0].Object.Name
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking node %s for leftover test route-rules...", nodeName)

		Eventually(func() bool {
			cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

			output, cmdErr := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)
			if cmdErr != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Node check failed: %v (retrying...)", cmdErr)

				return false
			}

			// Check if test subnet is gone
			hasTestRule := strings.Contains(output, testSubnet)
			if hasTestRule {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"  Test route-rule still present on node (waiting for NMState cleanup)...")
			} else {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ No test route-rules found on node")
			}

			return !hasTestRule
		}, 1*time.Minute, 5*time.Second).Should(BeTrue(), "Test route-rules should be removed from node")
	}

	// Pre-cleanup: Recover stale route-rules (Fix #3)
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-cleanup: Attempting to recover stale route-rules...")
	cleanupStaleRouteRules(testSubnet, testRouteTable)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Pre-test cleanup completed")

	By("Creating route-rule to be deleted")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Step 1/2: Creating route-rule to be deleted")

	policy := nmstate.NewPolicyBuilder(
		APIClient,
		"test-ngc52-delete-route-rule",
		testNodeSelector,
	)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("NNCP PolicyBuilder created: name=test-ngc52-delete-route-rule")

	policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
`, testSubnet, testPriority, testRouteTable))

	DeferCleanup(func() {
		By("Cleanup: Deleting NNCP and route-rules")
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup starting...")

		if policy != nil && policy.Exists() {
			_, err := policy.Delete()
			if err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP delete returned error: %v", err)
			}

			time.Sleep(5 * time.Second)

			if policy.Exists() {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof("⚠️  NNCP still exists - forcing node-level cleanup")
				cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
			}
		}

		cleanupRouteRulesOnNodes(testSubnet, testRouteTable)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Post-test cleanup completed")
	})

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Creating NNCP...")

	_, err := policy.Create()
	Expect(err).ToNot(HaveOccurred())
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP created")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for route-rule to be created...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ Route-rule created")

	// Delete rule (state: absent)
	By("Deleting route-rule (state: absent)")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Step 2/2: Deleting route-rule with state: absent")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Updating NNCP with state: absent...")

	// Retry Update to handle conflicts
	Eventually(func() error {
		Expect(policy.Exists()).To(BeTrue())
		policy.Definition = policy.Object
		policy.Definition.Spec.DesiredState.Raw = []byte(fmt.Sprintf(`
interfaces: []
route-rules:
  config:
  - ip-from: %s
    priority: %d
    route-table: %d
    state: absent
`, testSubnet, testPriority, testRouteTable))
		_, err = policy.Update(false)

		return err
	}, 2*time.Minute, 2*time.Second).Should(Succeed(), "NNCP update should succeed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓ NNCP updated")

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Waiting for deletion to be applied...")
	Eventually(func() string {
		// Explicitly refresh the object to get latest status
		var err error

		policy.Object, err = policy.Get()
		if err != nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Get() error: %v", err)

			return "GetError"
		}

		if policy.Object == nil {
			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Object is nil after Get()")

			return "NilObject"
		}

		if len(policy.Object.Status.Conditions) == 0 {
			return "NoConditions"
		}

		status := getAvailableConditionStatus(policy)
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  NNCP Available condition status: %s", status)

		return status
	}, 2*time.Minute, 5*time.Second).Should(Equal("True"))

	// Verify removal
	By("Verifying route-rule is completely removed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Verifying complete removal...")

	appworkers, _ := nodes.List(APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="})
	nodeName := appworkers[0].Object.Name

	cmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}

	// Wait for rule to be removed with retry
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Checking priority %d is removed...", testPriority)
	Eventually(func() string {
		output, _ := remote.ExecuteOnNodeWithDebugPod(cmd, nodeName)

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  Polling for removal...")

		return output
	}, 1*time.Minute, 5*time.Second).ShouldNot(ContainSubstring(fmt.Sprintf("%d:", testPriority)),
		"Route-rule priority should be removed")
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("  ✓ Priority %d NOT found (correctly removed)", testPriority)

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("✓✓✓ TEST PASSED: Route-rule deleted and cleanup verified")
}

// ========================================
// HELPER FUNCTIONS
// ========================================

// cleanupRouteRulesOnNodes forces cleanup of route-rules directly from nodes.
// Used as failsafe when NNCP delete fails.
//
//nolint:unparam,wsl_v5
func cleanupRouteRulesOnNodes(subnet string, table int) {
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"Cleanup: Force-cleaning route-rules on nodes (subnet=%s, table=%d)", subnet, table)

	appworkers, err := nodes.List(
		APIClient,
		metav1.ListOptions{
			LabelSelector: "node-role.kubernetes.io/appworker",
		})
	if err != nil {
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleanup: Failed to list appworker nodes: %v", err)

		return
	}

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleanup: Found %d appworker node(s) for cleanup", len(appworkers))

	for _, node := range appworkers {
		nodeName := node.Object.Name
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleanup: Processing node %s", nodeName)

		// Try to delete the rule with retry (transient failures may occur)
		delCmd := []string{
			"chroot", "/rootfs", "ip", "rule", "del",
			"from", subnet,
			"table", fmt.Sprintf("%d", table),
		}

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleanup: Attempting deletion on %s", nodeName)
		Eventually(func() error {
			_, err := remote.ExecuteOnNodeWithDebugPod(delCmd, nodeName)
			if err != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"Cleanup: Deletion attempt on %s returned error (retrying): %v", nodeName, err)
			}

			return err
		}, 30*time.Second, 3*time.Second).Should(Succeed(),
			fmt.Sprintf("Cleanup: Deletion command on %s should succeed", nodeName))

		// Verify rule is actually absent (Fix #5 + Fix #6: Handle already-absent rules)
		Eventually(func() bool {
			showCmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}
			output, showErr := remote.ExecuteOnNodeWithDebugPod(showCmd, nodeName)
			if showErr != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"Cleanup: Verification read failed on %s: %v (retrying)", nodeName, showErr)

				return false
			}

			isGone := !strings.Contains(output, subnet)
			if isGone {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"Cleanup: Verified - route-rule absent from %s", nodeName)
			} else {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"Cleanup: Verified - route-rule still present on %s, will retry deletion", nodeName)
			}

			return isGone
		}, 30*time.Second, 3*time.Second).Should(BeTrue(),
			fmt.Sprintf("Cleanup: Route-rule should be absent from %s after verification", nodeName))

		klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
			"Cleanup: Node %s cleanup complete", nodeName)
	}

	klog.V(rdscoreparams.RDSCoreLogLevel).Infof("Cleanup: Node-level cleanup completed successfully")
}

// getAvailableConditionStatus finds the Available condition and returns its status (Fix #4).
func getAvailableConditionStatus(policy *nmstate.PolicyBuilder) string {
	if policy.Object == nil || len(policy.Object.Status.Conditions) == 0 {
		return ""
	}

	for _, cond := range policy.Object.Status.Conditions {
		if string(cond.Type) == "Available" {
			return string(cond.Status)
		}
	}

	return ""
}

// cleanupStaleRouteRules removes stale route-rules from nodes (Fix #3).
// If a run is interrupted after policy deletion but before node cleanup,
// the next run has no NNCP to delete. This function directly removes rules.
//
//nolint:unparam,wsl_v5
func cleanupStaleRouteRules(subnet string, table int) {
	klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
		"cleanupStaleRouteRules: Attempting to remove stale rules (subnet=%s, table=%d)", subnet, table)

	appworkerList, listErr := nodes.List(
		APIClient,
		metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/appworker="},
	)
	if listErr != nil || len(appworkerList) == 0 {
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("cleanupStaleRouteRules: No appworker nodes found")

		return
	}

	for _, node := range appworkerList {
		nodeName := node.Object.Name
		klog.V(rdscoreparams.RDSCoreLogLevel).Infof("cleanupStaleRouteRules: Processing node %s", nodeName)

		Eventually(func() bool { // Try to delete the rule directly
			delCmd := []string{
				"chroot", "/rootfs", "ip", "rule", "del",
				"from", subnet, "table", fmt.Sprintf("%d", table),
			}

			klog.V(rdscoreparams.RDSCoreLogLevel).Infof("cleanupStaleRouteRules: Executing delete on %s", nodeName)
			_, _ = remote.ExecuteOnNodeWithDebugPod(delCmd, nodeName)
			// Verify the rule is gone
			showCmd := []string{"chroot", "/rootfs", "ip", "rule", "show"}
			output, showErr := remote.ExecuteOnNodeWithDebugPod(showCmd, nodeName)
			if showErr != nil {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"cleanupStaleRouteRules: Show command failed on %s: %v", nodeName, showErr)

				return false
			}

			isGone := !strings.Contains(output, subnet)
			if isGone {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"cleanupStaleRouteRules: Stale rule removed from %s", nodeName)
			} else {
				klog.V(rdscoreparams.RDSCoreLogLevel).Infof(
					"cleanupStaleRouteRules: Stale rule still present on %s, retrying...", nodeName)
			}

			return isGone
		}, 2*time.Minute, 3*time.Second).Should(BeTrue(),
			fmt.Sprintf("Stale route-rule should be removed from %s", nodeName))
	}
}
