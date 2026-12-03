package tests

import (
	"encoding/base64"
	"fmt"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/service"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/day1day2/internal/brexnmstateenv"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/day1day2/internal/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netparam"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/cluster"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const brexPoll = 10 * time.Second

var _ = Describe("br-ex nmstate migration", Ordered, Label(tsparams.LabelBrexNmstate), func() {
	var (
		migratedNode string
		otherNode    string
		mcName       string
		shortHost    string
		uplinkName   string
		uplinkKey    string
		uplinkIPv4   string
		otherIPv4    string
	)

	BeforeAll(func() {
		By("Selecting two workers from the worker pool")

		migratedNode, otherNode = brexPoolNodes()
	})

	AfterEach(func() {
		By("Cleaning test pods")

		cleanErr := namespace.NewBuilder(APIClient, tsparams.TestNamespaceName).CleanObjects(
			netparam.DefaultTimeout, pod.GetGVR())

		if mcName != "" {
			restoreBrex(mcName, migratedNode, otherNode, shortHost, uplinkName, uplinkKey, uplinkIPv4, otherIPv4)
		}

		Expect(cleanErr).NotTo(HaveOccurred(), "Failed to clean test pods")
	})

	It("migrates br-ex from configure-ovs to nmstate on one worker", reportxml.ID("90774"), func() {
		By("Reading br-ex on the worker that will be migrated")

		shortHost = shortHostname(migratedNode)
		skipIfNmstateApplied(migratedNode)
		skipIfNmstateApplied(otherNode)

		migratedCfg := readBrex(migratedNode)
		skipUnlessEthernetUplink(migratedNode, migratedCfg.Uplink)
		uplinkName = migratedCfg.Uplink
		uplinkIPv4 = migratedCfg.IPv4[0].IP
		uplinkKey = savedUplinkKey(migratedNode, uplinkName)

		By("Reading br-ex on the worker that stays on configure-ovs")

		otherCfg := readBrex(otherNode)
		otherIPv4 = otherCfg.IPv4[0].IP

		By("Applying the MachineConfig that writes the nmstate file for the migrated worker")

		var err error

		mcName, err = brexnmstateenv.MachineConfigName(shortHost)
		Expect(err).NotTo(HaveOccurred(), "Failed to build the MachineConfig name")

		applyBrexMachineConfig(mcName, shortHost, migratedCfg)

		By("Waiting until the worker pool is updating")

		waitUntilPoolUpdating()

		By("Checking the worker pool is updated")

		assertPoolUpdated()

		By("Checking nmstate files, NetworkManager profiles, and configure-ovs on the migrated worker")

		assertMigratedNode(migratedNode, shortHost, migratedCfg)

		By("Creating the server pod on the unmigrated worker and the client pod on the migrated worker")

		serverIP, clientPod := createBrexPods(otherNode, migratedNode)

		By("Checking the other worker stayed on configure-ovs")

		assertUnmigratedNode(otherNode, shortHost, otherCfg)

		By("Checking pod-to-pod traffic, DNS, and the API from the migrated worker")

		assertClientReachability(clientPod, serverIP)

		By("Pinging the migrated node from the other worker")

		assertPing(otherNode, migratedCfg.IPv4[0].IP)
	})
})

func brexPoolNodes() (migrated, other string) {
	pool, err := mco.Pull(APIClient, NetConfig.CnfMcpLabel)
	if err != nil {
		Skip(fmt.Sprintf("MachineConfigPool %s is not on the cluster: %s", NetConfig.CnfMcpLabel, err.Error()))
	}

	poolObj, err := pool.Get()
	Expect(err).NotTo(HaveOccurred(), "Failed to get worker MachineConfigPool")

	if poolObj.Spec.Paused {
		Skip(fmt.Sprintf("MachineConfigPool %s is paused", NetConfig.CnfMcpLabel))
	}

	if poolObj.Spec.NodeSelector == nil {
		Skip(fmt.Sprintf("MachineConfigPool %s has no node selector", NetConfig.CnfMcpLabel))
	}

	nodeSelector, err := metav1.LabelSelectorAsSelector(poolObj.Spec.NodeSelector)
	Expect(err).NotTo(HaveOccurred(), "Failed to parse the worker pool node selector")

	if nodeSelector.Empty() {
		Skip(fmt.Sprintf("MachineConfigPool %s has no node selector", NetConfig.CnfMcpLabel))
	}

	workerNodes, err := nodes.List(APIClient, metav1.ListOptions{
		LabelSelector: nodeSelector.String(),
	})
	Expect(err).NotTo(HaveOccurred(), "Failed to list worker pool nodes")

	if len(workerNodes) < 2 {
		Skip("br-ex nmstate migration needs two workers in the pool so one can stay on configure-ovs")
	}

	names := make([]string, 0, len(workerNodes))
	for _, node := range workerNodes {
		names = append(names, node.Object.Name)
	}

	sort.Strings(names)

	return names[1], names[0]
}

func readBrex(nodeName string) brexnmstateenv.Config {
	addresses := nodeOutput(nodeName, "ip -j addr show dev "+brexnmstateenv.Bridge)
	ipv4, ipv6, err := brexnmstateenv.ParseAddresses(addresses)
	Expect(err).NotTo(HaveOccurred(), "Failed to parse br-ex addresses on %s", nodeName)
	Expect(ipv4).NotTo(BeEmpty(), "br-ex on %s has no ipv4 address", nodeName)

	gateway, err := brexnmstateenv.ParseGateway(nodeOutput(nodeName, "ip -j -4 route show default"))
	Expect(err).NotTo(HaveOccurred(), "Failed to find the ipv4 default route on %s", nodeName)

	ipv6Gateway, err := brexnmstateenv.ParseGateway(nodeOutput(nodeName, "ip -j -6 route show default"))
	if err != nil {
		ipv6Gateway = ""
	}

	ports, err := brexnmstateenv.NonPatchPorts(nodeOutput(nodeName, "ovs-vsctl list-ports "+brexnmstateenv.Bridge))
	Expect(err).NotTo(HaveOccurred(), "br-ex uplink on %s is not a safe interface name", nodeName)
	Expect(ports).To(HaveLen(1), "br-ex on %s must have one non-patch port", nodeName)

	return brexnmstateenv.Config{
		MAC:         strings.ToUpper(nodeOutput(nodeName, "cat /sys/class/net/"+brexnmstateenv.Bridge+"/address")),
		MTU:         brexMTU(nodeName),
		Uplink:      ports[0],
		IPv4:        ipv4,
		IPv6:        ipv6,
		IPv4Gateway: gateway,
		IPv6Gateway: ipv6Gateway,
	}
}

func brexMTU(nodeName string) int {
	var mtu int

	_, err := fmt.Sscan(nodeOutput(nodeName, "cat /sys/class/net/"+brexnmstateenv.Bridge+"/mtu"), &mtu)
	Expect(err).NotTo(HaveOccurred(), "Failed to read br-ex mtu on %s", nodeName)
	Expect(mtu).To(BeNumerically(">", 0))

	return mtu
}

func skipUnlessEthernetUplink(nodeName, uplink string) {
	command := fmt.Sprintf(
		"[ -d /sys/class/net/%s/bonding ] && echo bond || "+
			"{ [ -e /sys/class/net/%s/device ] && echo ethernet || echo other; }",
		uplink, uplink)
	kind := nodeOutput(nodeName, command)

	if kind != "ethernet" {
		Skip(fmt.Sprintf("br-ex nmstate migration needs one ethernet uplink, %s is %s", uplink, kind))
	}
}

func skipIfNmstateApplied(nodeName string) {
	output, err := nodeOutputErr(nodeName, "ls -1 "+brexnmstateenv.NMStateDir)
	if err == nil && hasApplied(output) {
		Skip(fmt.Sprintf("%s already has %s/applied", nodeName, brexnmstateenv.NMStateDir))
	}
}

func shortHostname(nodeName string) string {
	host := nodeOutput(nodeName, "hostname -s")
	Expect(host).NotTo(BeEmpty(), "hostname -s on %s was empty", nodeName)

	return host
}

func restoreBrex(name, migrated, other, host, uplink, keyfile, migratedIP, otherIP string) {
	_, pullErr := mco.PullMachineConfig(APIClient, name)
	if machineConfigMissing(pullErr) {
		return
	}

	By("Arming configure-ovs restore before the pool reboots")

	armErr := armConfigureOvsRestoreRetry(migrated, host, uplink, keyfile)
	Expect(armErr).NotTo(HaveOccurred(), "Failed to arm configure-ovs restore on %s", migrated)

	By("Deleting the MachineConfig to restore configure-ovs")

	err := mco.NewMCBuilder(APIClient, name).Delete()
	Expect(err).NotTo(HaveOccurred(), "Failed to delete the br-ex MachineConfig")

	By("Waiting until the worker pool is updating")

	waitUntilPoolUpdating()

	err = cluster.WaitForMcpStable(APIClient, netparam.MCOWaitTimeout, time.Minute, NetConfig.CnfMcpLabel)
	Expect(err).NotTo(HaveOccurred(), "Worker pool did not return to the previous configuration")

	By("Checking both workers are back on configure-ovs")

	assertConfigureOvsRestored(migrated, migratedIP)
	assertConfigureOvsRestored(other, otherIP)
	Expect(pullErr).NotTo(HaveOccurred(), "Failed to read the br-ex MachineConfig before restore")
}

func applyBrexMachineConfig(name, shortHost string, cfg brexnmstateenv.Config) {
	body, err := brexnmstateenv.YAML(cfg)
	Expect(err).NotTo(HaveOccurred(), "Failed to render the nmstate file")

	raw := brexnmstateenv.Ignition(brexnmstateenv.FilePath(shortHost), string(body))

	_, err = mco.NewMCBuilder(APIClient, name).
		WithLabel(brexnmstateenv.RoleLabel, NetConfig.CnfMcpLabel).
		WithRawConfig(raw).Create()
	Expect(err).NotTo(HaveOccurred(), "Failed to create the br-ex MachineConfig")
}

func savedUplinkKey(nodeName, uplink string) string {
	encoded := nodeOutput(nodeName, "base64 -w0 /etc/NetworkManager/system-connections/"+uplink+".nmconnection")

	raw, err := base64.StdEncoding.DecodeString(encoded)
	Expect(err).NotTo(HaveOccurred(), "Failed to decode the uplink keyfile on %s", nodeName)
	Expect(string(raw)).To(ContainSubstring("method=manual"), "uplink keyfile on %s is not static", nodeName)

	return string(raw)
}

func armConfigureOvsRestoreRetry(nodeName, host, uplink, keyfile string) error {
	var err error

	for attempt := 1; attempt <= 3; attempt++ {
		err = armConfigureOvsRestore(nodeName, host, uplink, keyfile)
		if err == nil {
			return nil
		}

		if attempt < 3 {
			time.Sleep(10 * time.Second)
		}
	}

	return err
}

func armConfigureOvsRestore(nodeName, host, uplink, keyfile string) error {
	command, err := brexnmstateenv.RestoreCommand(host, uplink, keyfile)
	if err != nil {
		return fmt.Errorf("build the configure-ovs restore command: %w", err)
	}

	if _, err = nodeOutputErr(nodeName, command); err != nil {
		return fmt.Errorf("configure-ovs restore command failed on %s", nodeName)
	}

	enabled, err := nodeOutputErr(nodeName, "systemctl is-enabled brex-nmstate-restore.service")
	if err != nil {
		return fmt.Errorf("failed to check the configure-ovs restore unit on %s: %w", nodeName, err)
	}

	if enabled != "enabled" {
		return fmt.Errorf("configure-ovs restore did not arm on %s: %s", nodeName, enabled)
	}

	return nil
}

func assertConfigureOvsRestored(nodeName, address string) {
	files := nodeOutput(nodeName, "ls -1 "+brexnmstateenv.NMStateDir)
	Expect(hasApplied(files)).To(BeFalse(), "%s still has an nmstate applied marker", nodeName)

	profiles := nodeOutput(nodeName, "nmcli --colors no -t -f NAME,FILENAME con show")
	Expect(profileOn(profiles, brexnmstateenv.Bridge, "/run/NetworkManager/")).To(BeTrue(),
		"%s br-ex is not managed by configure-ovs:\n%s", nodeName, profiles)

	addresses := nodeOutput(nodeName, "ip -br addr show "+brexnmstateenv.Bridge)
	Expect(addresses).To(ContainSubstring(address), "%s lost its original br-ex address", nodeName)

	_, err := nodeOutputErr(nodeName, "test ! -e /etc/systemd/system/brex-nmstate-restore.service")
	Expect(err).NotTo(HaveOccurred(), "configure-ovs restore unit is still installed on %s", nodeName)
}

func waitUntilPoolUpdating() {
	pool, err := mco.Pull(APIClient, NetConfig.CnfMcpLabel)
	Expect(err).NotTo(HaveOccurred(), "Failed to pull worker MachineConfigPool")

	err = pool.WaitToBeInCondition(mcv1.MachineConfigPoolUpdating, corev1.ConditionTrue, 10*time.Minute)
	Expect(err).NotTo(HaveOccurred(), "Worker pool did not start updating")
}

func assertPoolUpdated() {
	err := cluster.WaitForMcpStable(APIClient, netparam.MCOWaitTimeout, time.Minute, NetConfig.CnfMcpLabel)
	Expect(err).NotTo(HaveOccurred(), "Worker pool did not become updated")

	pool, err := mco.Pull(APIClient, NetConfig.CnfMcpLabel)
	Expect(err).NotTo(HaveOccurred(), "Failed to pull worker MachineConfigPool")

	poolObj, err := pool.Get()
	Expect(err).NotTo(HaveOccurred(), "Failed to get worker MachineConfigPool")
	Expect(poolObj.Status.ReadyMachineCount).To(Equal(poolObj.Status.MachineCount))
	Expect(poolObj.Status.DegradedMachineCount).To(BeZero())
	Expect(pool.IsInCondition(mcv1.MachineConfigPoolUpdated)).To(BeTrue())
	Expect(pool.IsInCondition(mcv1.MachineConfigPoolUpdating)).To(BeFalse())
}

func assertMigratedNode(nodeName, shortHost string, cfg brexnmstateenv.Config) {
	files := nodeOutput(nodeName, "ls -1 "+brexnmstateenv.NMStateDir)
	Expect(files).To(ContainSubstring(shortHost+".yml"), "nmstate file for the node is missing")
	Expect(hasApplied(files)).To(BeTrue(), "nmstate applied marker is missing")

	profiles := nodeOutput(nodeName, "nmcli --colors no -t -f NAME,FILENAME con show")
	Expect(profileOn(profiles, brexnmstateenv.NmstateInterface, "/etc/NetworkManager/system-connections/")).To(
		BeTrue(), "br-ex profile is not a keyfile under /etc:\n%s", profiles)
	Expect(profileOn(profiles, cfg.Uplink, "/etc/NetworkManager/system-connections/")).To(BeTrue(),
		"%s profile is not a keyfile under /etc:\n%s", cfg.Uplink, profiles)

	journal := nodeOutput(nodeName, "journalctl -u ovs-configuration.service -b --no-pager")
	Expect(journal).To(ContainSubstring("Skipping configure-ovs due to manual network configuration"))

	Eventually(func() string {
		return nodeOutput(nodeName, "ip -br addr show "+brexnmstateenv.Bridge)
	}, netparam.DefaultTimeout, brexPoll).Should(And(
		ContainSubstring(cfg.IPv4[0].IP),
		ContainSubstring("169.254.0.2"),
	))

	ports := nodeOutput(nodeName, "ovs-vsctl list-ports "+brexnmstateenv.Bridge)
	Expect(ports).To(ContainSubstring(cfg.Uplink))
	Expect(ports).To(ContainSubstring("patch-"))

	routes := nodeOutput(nodeName, "ip -4 route show default")
	Expect(routes).To(ContainSubstring(cfg.IPv4Gateway))
}

func assertUnmigratedNode(nodeName, migratedHost string, cfg brexnmstateenv.Config) {
	files := nodeOutput(nodeName, "ls -1 "+brexnmstateenv.NMStateDir)
	Expect(files).To(ContainSubstring(migratedHost+".yml"), "pool-wide nmstate file is missing")
	Expect(hasApplied(files)).To(BeFalse(), "configure-ovs node has an nmstate applied marker")

	profiles := nodeOutput(nodeName, "nmcli --colors no -t -f NAME,FILENAME con show")
	Expect(profileOn(profiles, brexnmstateenv.Bridge, "/run/NetworkManager/")).To(BeTrue(),
		"%s br-ex is not managed by configure-ovs:\n%s", nodeName, profiles)

	journal := nodeOutput(nodeName, "journalctl -u ovs-configuration.service -b --no-pager")
	Expect(journal).NotTo(ContainSubstring("Skipping configure-ovs due to manual network configuration"))

	addresses := nodeOutput(nodeName, "ip -br addr show "+brexnmstateenv.Bridge)
	Expect(addresses).To(ContainSubstring(cfg.IPv4[0].IP))
}

func createBrexPods(serverNode, clientNode string) (string, *pod.Builder) {
	_, err := pod.NewBuilder(APIClient, "brex-e2e-server", tsparams.TestNamespaceName, NetConfig.CnfNetTestContainer).
		DefineOnNode(serverNode).
		WithCommand([]string{"python3", "-m", "http.server", "8080", "--bind", "0.0.0.0"}).
		CreateAndWaitUntilRunning(netparam.DefaultTimeout)
	Expect(err).NotTo(HaveOccurred(), "Failed to create the server pod")

	server, err := pod.Pull(APIClient, "brex-e2e-server", tsparams.TestNamespaceName)
	Expect(err).NotTo(HaveOccurred(), "Failed to pull the server pod")
	Expect(server.Object.Status.PodIP).NotTo(BeEmpty(), "Server pod IP is empty")

	client, err := pod.NewBuilder(APIClient, "brex-e2e-client", tsparams.TestNamespaceName, NetConfig.CnfNetTestContainer).
		DefineOnNode(clientNode).
		CreateAndWaitUntilRunning(netparam.DefaultTimeout)
	Expect(err).NotTo(HaveOccurred(), "Failed to create the client pod")

	return server.Object.Status.PodIP, client
}

func assertClientReachability(client *pod.Builder, serverIP string) {
	Eventually(func() string {
		output, err := client.ExecCommand([]string{
			"bash", "-c",
			fmt.Sprintf("curl -s --max-time 10 -o /dev/null -w '%%{http_code}' http://%s:8080/", serverIP),
		})
		if err != nil {
			return output.String()
		}

		return output.String()
	}, netparam.DefaultTimeout, brexPoll).Should(ContainSubstring("200"))

	kube, err := service.Pull(APIClient, "kubernetes", "default")
	Expect(err).NotTo(HaveOccurred(), "Failed to pull the kubernetes service")

	clusterIP := kube.Object.Spec.ClusterIP
	lookup, err := client.ExecCommand([]string{
		"bash", "-c", "getent hosts kubernetes.default.svc.cluster.local",
	})
	Expect(err).NotTo(HaveOccurred(), "DNS lookup from the migrated worker failed")
	Expect(lookup.String()).To(ContainSubstring(clusterIP))
	Expect(lookup.String()).To(ContainSubstring("kubernetes.default.svc.cluster.local"))

	health, err := client.ExecCommand([]string{
		"bash", "-c",
		`curl -sk --max-time 10 -o /dev/null -w '%{http_code}' https://kubernetes.default.svc.cluster.local/healthz`,
	})
	Expect(err).NotTo(HaveOccurred(), "API health check from the migrated worker failed")
	Expect(health.String()).To(ContainSubstring("200"))
}

func assertPing(nodeName, address string) {
	output := nodeOutput(nodeName, "ping -c 3 -W 2 "+address)
	Expect(output).To(ContainSubstring("0% packet loss"))
}

func nodeOutput(nodeName, command string) string {
	output, err := nodeOutputErr(nodeName, command)
	Expect(err).NotTo(HaveOccurred(), "command %q failed on %s", shownCommand(command), nodeName)

	return output
}

func nodeOutputErr(nodeName, command string) (string, error) {
	output, err := cluster.ExecCmdWithStdout(APIClient, command, metav1.ListOptions{
		LabelSelector: "kubernetes.io/hostname=" + nodeName,
	})
	if err != nil {
		return "", err
	}

	if len(output) != 1 {
		return "", fmt.Errorf("command %q on %s returned %d node results", shownCommand(command), nodeName, len(output))
	}

	var text string

	for _, value := range output {
		text = strings.TrimSpace(value)
	}

	return text, nil
}

func hasApplied(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "applied" {
			return true
		}
	}

	return false
}

func profileOn(output, name, path string) bool {
	for _, line := range strings.Split(output, "\n") {
		profile, file, found := strings.Cut(strings.TrimSpace(line), ":")
		if found && profile == name && strings.HasPrefix(file, path) {
			return true
		}
	}

	return false
}

func shownCommand(command string) string {
	if strings.Contains(command, "brex-nmstate-restore.service") {
		return "configure-ovs restore command"
	}

	return command
}

func machineConfigMissing(err error) bool {
	if err == nil {
		return false
	}

	return k8serrors.IsNotFound(err) || strings.Contains(err.Error(), "does not exist")
}
