package tests

import (
	"context"
	"fmt"
	"net"
	"strings"
	"text/template"
	"time"

	cniutils "github.com/containernetworking/cni/pkg/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/service"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/day1day2/internal/tsparams"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netenv"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netparam"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/cluster"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("br-ex nmstate migration", Serial, Label(tsparams.LabelBrexNmstate), func() {
	// Cleanup deletes the test pods and keeps the MachineConfig and the worker's NMState configuration.
	AfterEach(func() {
		By("Cleaning test pods")

		err := namespace.NewBuilder(APIClient, tsparams.TestNamespaceName).CleanObjects(
			netparam.DefaultTimeout, pod.GetGVR())
		Expect(err).NotTo(HaveOccurred(), "Failed to clean test pods")
	})

	It("migrates br-ex from configure-ovs to nmstate on one worker", reportxml.ID("90774"), func(ctx SpecContext) {
		poolName := NetConfig.CnfMcpLabel

		By("Selecting a worker from the worker pool")

		nodeName, err := cluster.PickWorkerFromPool(APIClient, poolName)
		Expect(err).NotTo(HaveOccurred(), "Failed to select a worker for migration")

		By("Skipping the test when this worker is already on NMState")

		usingNMState, err := isNodeUsingNMStateBrEx(nodeName)
		Expect(err).NotTo(HaveOccurred(), "Failed to check whether %s uses NMState for br-ex", nodeName)

		if usingNMState {
			Skip(fmt.Sprintf("%s already uses NMState for br-ex", nodeName))
		}

		By("Reading the configure-ovs uplink")

		uplinkInterface, err := cluster.ExecCmdOnNodeHost(APIClient, nodeName,
			"nmcli --escape no -g connection.interface-name connection show ovs-if-phys0")
		Expect(err).NotTo(HaveOccurred())

		uplinkInterface = strings.TrimSpace(uplinkInterface)
		Expect(cniutils.ValidateInterfaceName(uplinkInterface)).To(BeNil(),
			"Invalid br-ex uplink %q on %s", uplinkInterface, nodeName)

		By("Applying the MachineConfig that writes the nmstate file")

		var policy strings.Builder

		Expect(nmstateTemplate.Execute(&policy, uplinkInterface)).To(Succeed(),
			"Failed to render the NMState policy for %s", nodeName)

		nmstatePath := "/etc/nmstate/openshift/" + strings.Split(nodeName, ".")[0] + ".yml"
		machineConfig := mco.NewMCBuilder(APIClient, "99-brex-nmstate").
			WithLabel("machineconfiguration.openshift.io/role", poolName).
			WithRawConfig(cluster.IgnitionForFile(nmstatePath, policy.String()))

		Expect(APIClient.Client.Create(ctx, machineConfig.Definition)).To(Succeed(),
			"Failed to create %s", machineConfig.Definition.Name)

		By("Waiting until the worker pool applies the nmstate file")

		err = cluster.WaitForPoolRollout(ctx, APIClient, poolName, machineConfig.Definition.Name, netparam.MCOWaitTimeout)
		Expect(err).NotTo(HaveOccurred())

		By("Rebooting the migrated worker so nmstate takes over br-ex")

		Expect(cluster.RebootWorker(ctx, APIClient, nodeName, netparam.MCOWaitTimeout)).To(Succeed(),
			"Failed to reboot %s", nodeName)

		By("Checking nmstate took over br-ex on the migrated worker")

		Expect(isNodeUsingNMStateBrEx(nodeName)).To(BeTrue(),
			"Expected a persistent active br-ex-if profile and configure-ovs to report a skip on %s", nodeName)

		By("Checking node readiness and connectivity from the migrated worker")

		smokeTestCluster(ctx, nodeName)
	})
})

func smokeTestCluster(ctx context.Context, nodeName string) {
	By(fmt.Sprintf("Checking Ready nodes and connectivity from %s", nodeName))

	Expect(ctx.Err()).NotTo(HaveOccurred(), "Test context ended before the smoke check")

	clusterNodes, err := nodes.List(APIClient)
	Expect(err).NotTo(HaveOccurred(), "Failed to list cluster nodes")
	Expect(clusterNodes).NotTo(BeEmpty(), "Cluster has no nodes")

	peerName := ""

	for _, clusterNode := range clusterNodes {
		Expect(nodeReady(clusterNode)).To(BeTrue(), "%s is not Ready", clusterNode.Object.Name)

		if clusterNode.Object.Name != nodeName && !clusterNode.Object.Spec.Unschedulable && peerName == "" {
			peerName = clusterNode.Object.Name
		}
	}

	Expect(peerName).NotTo(BeEmpty(), "No other schedulable node for the connectivity check")

	bindAddress, ipv6 := serverBind()

	By(fmt.Sprintf("Starting the HTTP server on %s", peerName))

	_, err = pod.NewBuilder(APIClient, "brex-e2e-server", tsparams.TestNamespaceName, NetConfig.CnfNetTestContainer).
		DefineOnNode(peerName).
		WithCommand([]string{"python3", "-m", "http.server", "8080", "--bind", bindAddress}).
		CreateAndWaitUntilRunning(netparam.DefaultTimeout)
	Expect(err).NotTo(HaveOccurred(), "Failed to schedule the server pod on %s", peerName)

	server, err := pod.Pull(APIClient, "brex-e2e-server", tsparams.TestNamespaceName)
	Expect(err).NotTo(HaveOccurred(), "Failed to pull the server pod")

	serverIP := podIP(server.Object.Status.PodIP, server.Object.Status.PodIPs, ipv6)
	Expect(serverIP).NotTo(BeEmpty(), "Server pod has no usable IP address")

	By(fmt.Sprintf("Starting a client pod on the migrated node %s", nodeName))

	client, err := pod.NewBuilder(APIClient, "brex-e2e-client", tsparams.TestNamespaceName, NetConfig.CnfNetTestContainer).
		DefineOnNode(nodeName).
		CreateAndWaitUntilRunning(netparam.DefaultTimeout)
	Expect(err).NotTo(HaveOccurred(), "Failed to schedule a pod on the migrated node %s", nodeName)
	Expect(client.Object.Spec.NodeName).To(Equal(nodeName))

	By(fmt.Sprintf("Checking HTTP connectivity to %s", net.JoinHostPort(serverIP, "8080")))

	Eventually(func() string {
		output, execErr := client.ExecCommand([]string{
			"bash", "-c",
			fmt.Sprintf("curl -s --max-time 10 -o /dev/null -w '%%{http_code}' http://%s/",
				net.JoinHostPort(serverIP, "8080")),
		})
		if execErr != nil {
			return output.String()
		}

		return output.String()
	}, netparam.DefaultTimeout, 10*time.Second).Should(ContainSubstring("200"))

	By("Checking DNS resolution from the migrated node")

	kube, err := service.Pull(APIClient, "kubernetes", "default")
	Expect(err).NotTo(HaveOccurred(), "Failed to pull the kubernetes service")

	lookup, err := client.ExecCommand([]string{
		"bash", "-c", "getent hosts kubernetes.default.svc.cluster.local",
	})
	Expect(err).NotTo(HaveOccurred(), "DNS lookup from the migrated node failed")
	Expect(lookup.String()).To(ContainSubstring(kube.Object.Spec.ClusterIP))
	Expect(lookup.String()).To(ContainSubstring("kubernetes.default.svc.cluster.local"))

	By("Checking API connectivity from the migrated node")

	health, err := client.ExecCommand([]string{
		"bash", "-c",
		`curl -sk --max-time 10 -o /dev/null -w '%{http_code}' https://kubernetes.default.svc.cluster.local/healthz`,
	})
	Expect(err).NotTo(HaveOccurred(), "API health check from the migrated node failed")
	Expect(health.String()).To(ContainSubstring("200"))
}

func nodeReady(clusterNode *nodes.Builder) bool {
	By(fmt.Sprintf("Checking the Ready condition on %s", clusterNode.Object.Name))

	for _, condition := range clusterNode.Object.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}

	return false
}

func serverBind() (string, bool) {
	By("Selecting the server address family")

	family, err := netenv.GetClusterIPFamily(APIClient)
	Expect(err).NotTo(HaveOccurred(), "Failed to detect the cluster IP family")

	if family == netparam.IPV6Family {
		return "::", true
	}

	return "0.0.0.0", false
}

func podIP(primary string, addresses []corev1.PodIP, ipv6 bool) string {
	By("Selecting the server pod IP")

	candidates := make([]string, 0, len(addresses)+1)
	for _, address := range addresses {
		candidates = append(candidates, address.IP)
	}

	candidates = append(candidates, primary)

	for _, candidate := range candidates {
		parsed := net.ParseIP(candidate)
		if parsed == nil {
			continue
		}

		if ipv6 == (parsed.To4() == nil) {
			return parsed.String()
		}
	}

	return ""
}

func isNodeUsingNMStateBrEx(nodeName string) (bool, error) {
	By(fmt.Sprintf("Checking whether %s uses NMState for br-ex", nodeName))

	profiles, err := cluster.ExecCmdOnNodeHost(APIClient, nodeName,
		"nmcli --colors no -t -f NAME,DEVICE,FILENAME con show --active")
	if err != nil {
		return false, err
	}

	for line := range strings.Lines(profiles) {
		if strings.HasPrefix(line, "br-ex-if:br-ex:/etc/NetworkManager/system-connections/") {
			journal, journalErr := cluster.ExecCmdOnNodeHost(APIClient, nodeName,
				"journalctl -u ovs-configuration.service -b --no-pager")
			if journalErr != nil {
				return false, journalErr
			}

			return strings.Contains(journal, "Skipping configure-ovs due to manual network configuration"), nil
		}
	}

	return false, nil
}

var nmstateTemplate = template.Must(template.New("nmstate").Parse(tsparams.NmstateTemplateText))
