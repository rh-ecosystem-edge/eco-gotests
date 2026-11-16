package tests

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nad"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/sriov"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/sriovoperator"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/ocpsriovinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/sriovenv"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/sriovocpenv"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/tsparams"
	multus "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
)

const (
	bondNADName = "sriov-bond-nad"

	mtu1280 = 1280
	mtu9000 = 9000

	// SR-IOV policy resourceNames for bond tests (PF1/PF2 × small/jumbo MTU; shared by IPv4 and IPv6).
	bondResourcePF1Small = "sriovbondpf1mtu1280"
	bondResourcePF1Jumbo = "sriovbondpf1mtu9000"
	bondResourcePF2Small = "sriovbondpf2mtu1280"
	bondResourcePF2Jumbo = "sriovbondpf2mtu9000"

	// bondMinVFsPerPF is the minimum total VFs per PF for bond tests on Mellanox and other five-VF devices.
	bondMinVFsPerPF = 5
	// bondMinVFsStandardLayout is the minimum total VFs per PF for the standard small/jumbo VF split.
	bondMinVFsStandardLayout = 10
	// bondMinSwitchInterfaces is the number of physical switch ports used for static LAG setup.
	bondMinSwitchInterfaces = 4
)

// Lab switch state for balance-rr/xor LAG setup (active-backup tests leave the switch untouched).
var (
	bondSwitchCredentials      *sriovocpenv.SwitchCredentials
	bondSwitchInterfaces       []string
	bondSwitchLagNames         []string
	bondSwitchSavedConfigs     []string
	bondSwitchLAGCleanupNeeded bool
)

var _ = Describe(
	"SRIOV Bond CNI",
	Ordered,
	Label(tsparams.LabelBondModeTestCases),
	ContinueOnFailure,
	func() {
		var (
			workerNodeList  []*nodes.Builder
			pf1             string
			pf2             string
			pf1NumVFs       int
			pf2NumVFs       int
			clusterIPFamily string
			err             error
		)

		BeforeAll(func() {
			By("Checking cluster IP family")

			clusterIPFamily, err = sriovocpenv.GetClusterIPFamily(APIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to detect cluster IP family")

			if !sriovocpenv.ClusterSupportsIPv4(clusterIPFamily) && !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
				Skip("Cluster does not support IPv4 or IPv6 - skipping SR-IOV bond tests")
			}

			By("Discover and list worker nodes")

			workerNodeList, err = nodes.List(
				APIClient, metav1.ListOptions{LabelSelector: labels.Set(SriovOcpConfig.WorkerLabelMap).String()})
			Expect(err).ToNot(HaveOccurred(), "Failed to list worker nodes")

			if len(workerNodeList) < 2 {
				Skip("Cluster needs at least 2 worker nodes for SR-IOV bond tests")
			}

			By("Validating SR-IOV interfaces exist on nodes")
			Expect(sriovenv.ValidateSriovInterfaces(workerNodeList, 2)).ToNot(HaveOccurred(),
				"Failed to get required SR-IOV interfaces")

			sriovInterfaces, err := SriovOcpConfig.GetSriovInterfaces(2)
			Expect(err).ToNot(HaveOccurred(), "Failed to retrieve SR-IOV interfaces for testing")

			pf1 = sriovInterfaces[0]
			pf2 = sriovInterfaces[1]

			By("Enabling SCTP on worker nodes if it is not already enabled")
			Expect(sriovenv.EnableSCTPOnWorkerNodes()).ToNot(HaveOccurred(),
				"Failed to enable SCTP on worker nodes")

			By("Selecting VF ranges for shared bond SR-IOV policies")

			pf1Total, vfErr := sriovenv.GetMinTotalVFsAcrossWorkers(workerNodeList, pf1)
			Expect(vfErr).ToNot(HaveOccurred(), "Failed to get minimum total VFs for PF1 across workers")

			pf2Total, vfErr := sriovenv.GetMinTotalVFsAcrossWorkers(workerNodeList, pf2)
			Expect(vfErr).ToNot(HaveOccurred(), "Failed to get minimum total VFs for PF2 across workers")

			pf1NumVFs = pf1Total
			pf2NumVFs = pf2Total

			minTotal := pf1Total
			if pf2Total < minTotal {
				minTotal = pf2Total
			}

			vfSmallEnd, vfLargeStart, vfLargeEnd, layoutOK := selectBondVFLayout(minTotal)
			Expect(layoutOK).To(BeTrue(), "Failed to select bond VF layout")

			bondNetworks := bondSlaveNetworkConfigs(
				bondNetworksV4DiffPFSmall, bondNetworksV4DiffPFJumbo,
				bondNetworksV4SamePFSmall, bondNetworksV4SamePFJumbo,
				bondResourcePF1Small, bondResourcePF1Jumbo,
				bondResourcePF2Small, bondResourcePF2Jumbo,
			)
			bondNetworks = append(bondNetworks, bondSlaveNetworkConfigs(
				bondNetworksV6DiffPFSmall, bondNetworksV6DiffPFJumbo,
				bondNetworksV6SamePFSmall, bondNetworksV6SamePFJumbo,
				bondResourcePF1Small, bondResourcePF1Jumbo,
				bondResourcePF2Small, bondResourcePF2Jumbo,
			)...)

			By("Removing stale bond SR-IOV policies from prior suite revisions")

			Expect(cleanupStaleBondSriovPolicies()).To(Succeed(), "Failed to remove stale bond SR-IOV policies")

			setupBondStack(bondStackParams{
				pf1:          pf1,
				pf2:          pf2,
				pf1NumVFs:    pf1NumVFs,
				pf2NumVFs:    pf2NumVFs,
				vfSmallStart: 0,
				vfSmallEnd:   vfSmallEnd,
				vfLargeStart: vfLargeStart,
				vfLargeEnd:   vfLargeEnd,
				networks:     bondNetworks,
			})
		})

		AfterAll(func() {
			if bondSwitchLAGCleanupNeeded && bondSwitchCredentials != nil {
				By("Restoring lab switch configuration after bond tests")

				err = restoreBondSwitchLAG(
					bondSwitchCredentials, bondSwitchInterfaces, bondSwitchLagNames, bondSwitchSavedConfigs)
				Expect(err).ToNot(HaveOccurred(), "Failed to restore lab switch configuration")

				bondSwitchSavedConfigs = nil
			}

			By("Removing SR-IOV configuration")

			err = sriovoperator.RemoveSriovConfigurationAndWaitForSriovAndMCPStable(
				APIClient,
				SriovOcpConfig.WorkerLabelEnvVar,
				SriovOcpConfig.OcpSriovOperatorNamespace,
				tsparams.MCOWaitTimeout,
				tsparams.DefaultTimeout)
			Expect(err).ToNot(HaveOccurred(), "Failed to remove SR-IOV configuration")
		})

		AfterEach(func() {
			By("Deleting test pods")

			err = namespace.NewBuilder(APIClient, tsparams.TestNamespaceName).CleanObjects(
				tsparams.DefaultTimeout, pod.GetGVR())
			Expect(err).ToNot(HaveOccurred(), "Failed to delete test pods")

			// Best-effort cleanup: tests may create mode- and MTU-specific bond NADs.
			for _, nadName := range bondNADNamesForCleanup() {
				deleteBondNADBestEffort(nadName)
			}
		})

		Context("Mode: active-backup", func() {
			It("DiffNodeDiffPF IPv4", reportxml.ID("89050"), func() {
				if !sriovocpenv.ClusterSupportsIPv4(clusterIPFamily) {
					Skip("Cluster does not support IPv4 - skipping SR-IOV bond IPv4 tests")
				}

				runBondScenario(
					sriovenv.BondModeActiveBackup,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV4DiffPFSmall, bondNetworksV4DiffPFJumbo,
					staticBondIPs(
						tsparams.ServerIPv4IPAddress, tsparams.ClientIPv4IPAddress,
						tsparams.ServerIPv4IPAddress2, tsparams.ClientIPv4IPAddress2,
					),
				)
			})

			It("DiffNodeSamePF IPv4", reportxml.ID("89051"), func() {
				if !sriovocpenv.ClusterSupportsIPv4(clusterIPFamily) {
					Skip("Cluster does not support IPv4 - skipping SR-IOV bond IPv4 tests")
				}

				runBondScenario(
					sriovenv.BondModeActiveBackup,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV4SamePFSmall, bondNetworksV4SamePFJumbo,
					staticBondIPs(
						tsparams.ServerIPv4IPAddress, tsparams.ClientIPv4IPAddress,
						tsparams.ServerIPv4IPAddress2, tsparams.ClientIPv4IPAddress2,
					),
				)
			})

			It("DiffNodeDiffPF IPv6", reportxml.ID("89057"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond IPv6 tests")
				}

				runBondScenario(
					sriovenv.BondModeActiveBackup,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV6DiffPFSmall, bondNetworksV6DiffPFJumbo,
					staticBondIPs(
						tsparams.ServerIPv6IPAddress, tsparams.ClientIPv6IPAddress,
						tsparams.ServerIPv6IPAddress2, tsparams.ClientIPv6IPAddress2,
					),
				)
			})

			It("DiffNodeSamePF IPv6", reportxml.ID("89058"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond IPv6 tests")
				}

				runBondScenario(
					sriovenv.BondModeActiveBackup,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV6SamePFSmall, bondNetworksV6SamePFJumbo,
					staticBondIPs(
						tsparams.ServerIPv6IPAddress, tsparams.ClientIPv6IPAddress,
						tsparams.ServerIPv6IPAddress2, tsparams.ClientIPv6IPAddress2,
					),
				)
			})

			It("DiffNodeDiffPF IPv6 IPAM", reportxml.ID("89681"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond whereabouts IPAM tests")
				}

				runBondScenario(
					sriovenv.BondModeActiveBackup,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV6DiffPFSmall, bondNetworksV6DiffPFJumbo,
					whereaboutsBondIPs(),
				)
			})

			It("DiffNodeSamePF IPv6 IPAM", reportxml.ID("89682"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond whereabouts IPAM tests")
				}

				runBondScenario(
					sriovenv.BondModeActiveBackup,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV6SamePFSmall, bondNetworksV6SamePFJumbo,
					whereaboutsBondIPs(),
				)
			})
		})

		Context("Mode: active-active", func() {
			// Switch LAG with one slave on each PF.
			BeforeEach(func() {
				By("Configure static LAGs on lab switch for active-active bond tests")

				err = setupBondSwitchLAGForActiveActiveTests()
				Expect(err).ToNot(HaveOccurred(), "Failed to configure static LAGs on lab switch")
			})

			AfterEach(func() {
				err = restoreBondSwitchLAGAfterActiveActiveTest()
				Expect(err).ToNot(HaveOccurred(),
					"Failed to restore lab switch configuration after active-active bond test")
			})

			It("balance-rr DiffNodeDiffPF IPv4", reportxml.ID("89052"), func() {
				if !sriovocpenv.ClusterSupportsIPv4(clusterIPFamily) {
					Skip("Cluster does not support IPv4 - skipping SR-IOV bond IPv4 tests")
				}

				runBondScenario(
					sriovenv.BondModeBalanceRR,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV4DiffPFSmall, bondNetworksV4DiffPFJumbo,
					staticBondIPs(
						tsparams.ServerIPv4IPAddress, tsparams.ClientIPv4IPAddress,
						tsparams.ServerIPv4IPAddress2, tsparams.ClientIPv4IPAddress2,
					),
				)
			})

			It("balance-xor: DiffNodeDiffPF IPv4", reportxml.ID("89054"), func() {
				if !sriovocpenv.ClusterSupportsIPv4(clusterIPFamily) {
					Skip("Cluster does not support IPv4 - skipping SR-IOV bond IPv4 tests")
				}

				runBondScenario(
					sriovenv.BondModeBalanceXOR,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV4DiffPFSmall, bondNetworksV4DiffPFJumbo,
					staticBondIPs(
						tsparams.ServerIPv4IPAddress, tsparams.ClientIPv4IPAddress,
						tsparams.ServerIPv4IPAddress2, tsparams.ClientIPv4IPAddress2,
					),
				)
			})

			It("balance-rr: DiffNodeDiffPF IPv6", reportxml.ID("89059"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond IPv6 tests")
				}

				runBondScenario(
					sriovenv.BondModeBalanceRR,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV6DiffPFSmall, bondNetworksV6DiffPFJumbo,
					staticBondIPs(
						tsparams.ServerIPv6IPAddress, tsparams.ClientIPv6IPAddress,
						tsparams.ServerIPv6IPAddress2, tsparams.ClientIPv6IPAddress2,
					),
				)
			})

			It("balance-xor: DiffNodeDiffPF IPv6", reportxml.ID("89061"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond IPv6 tests")
				}

				runBondScenario(
					sriovenv.BondModeBalanceXOR,
					mtu1280, mtu9000,
					workerNodeList[0].Definition.Name, workerNodeList[1].Definition.Name,
					bondNetworksV6DiffPFSmall, bondNetworksV6DiffPFJumbo,
					staticBondIPs(
						tsparams.ServerIPv6IPAddress, tsparams.ClientIPv6IPAddress,
						tsparams.ServerIPv6IPAddress2, tsparams.ClientIPv6IPAddress2,
					),
				)
			})
		})

		Context("Scale: Bond with 16 VFs", func() {
			const (
				scaleBondMode    = sriovenv.BondModeActiveBackup
				scaleBondNADIPv4 = "sriov-bond-scale-nad"
				scaleBondNADIPv6 = "sriov-bond-scale-nad-ipv6"
				scaleNetA        = "sriov-bond-scale-a"
				scaleNetB        = "sriov-bond-scale-b"
				scaleResA        = "sriovbondscalea"
				scaleResB        = "sriovbondscaleb"
				scaleTotalVFs    = 16
				scaleSlaveCount  = 16
			)

			createBondScalePolicies := func(mtu, vfStart, pf1NumVFs, pf2NumVFs int) {
				vfEnd := vfStart + scaleTotalVFs - 1

				_, err := sriov.NewPolicyBuilder(
					APIClient,
					"bond-scale-policy-pf1",
					SriovOcpConfig.OcpSriovOperatorNamespace,
					scaleResA,
					pf1NumVFs,
					[]string{pf1},
					SriovOcpConfig.WorkerLabelMap).
					WithMTU(mtu).
					WithVFRange(vfStart, vfEnd).
					Create()
				Expect(err).ToNot(HaveOccurred(), "Failed to create scale policy for PF1")

				_, err = sriov.NewPolicyBuilder(
					APIClient,
					"bond-scale-policy-pf2",
					SriovOcpConfig.OcpSriovOperatorNamespace,
					scaleResB,
					pf2NumVFs,
					[]string{pf2},
					SriovOcpConfig.WorkerLabelMap).
					WithMTU(mtu).
					WithVFRange(vfStart, vfEnd).
					Create()
				Expect(err).ToNot(HaveOccurred(), "Failed to create scale policy for PF2")
			}

			BeforeAll(func() {
				supportsIPv4 := sriovocpenv.ClusterSupportsIPv4(clusterIPFamily)
				supportsIPv6 := sriovocpenv.ClusterSupportsIPv6(clusterIPFamily)

				if !supportsIPv4 && !supportsIPv6 {
					Skip("Cluster does not support IPv4 or IPv6 - skipping SR-IOV bond scale tests")
				}

				By("Removing functional bond SR-IOV policies before scale setup")

				Expect(deleteBondSriovPolicies(bondFunctionalPolicyNames)).To(Succeed(),
					"Failed to remove functional bond SR-IOV policies before scale tests")

				By("Creating shared SR-IOV policies and networks for 16-VF scale tests")

				// Match functional policy NumVfs so scale setup does not change the configured VF count.
				createBondScalePolicies(mtu1280, 0, pf1NumVFs, pf2NumVFs)

				err := sriovenv.CreateSriovBondNetwork(scaleNetA, scaleResA)
				Expect(err).ToNot(HaveOccurred(), "Failed to create scale SR-IOV network A")

				err = sriovenv.CreateSriovBondNetwork(scaleNetB, scaleResB)
				Expect(err).ToNot(HaveOccurred(), "Failed to create scale SR-IOV network B")

				err = sriovoperator.WaitForSriovAndMCPStable(
					APIClient, tsparams.MCOWaitTimeout, tsparams.DefaultStableDuration,
					SriovOcpConfig.MCPLabel, SriovOcpConfig.OcpSriovOperatorNamespace)
				Expect(err).ToNot(HaveOccurred(), "Failed waiting for SR-IOV and MCP stability for scale policies")
			})

			AfterAll(func() {
				deleteBondNADBestEffort(scaleBondNADIPv4)
				deleteBondNADBestEffort(scaleBondNADIPv6)
			})

			AfterEach(func() {
				deleteBondNADBestEffort(scaleBondNADIPv4)
				deleteBondNADBestEffort(scaleBondNADIPv6)
			})

			runBondScaleICMPTest := func(
				bondNAD, netA, netB string,
				mtu int,
				serverIP, clientIP, icmpPrefix string,
			) {
				By("Creating bond NAD with 16 slave links")

				bondBuilder, err := sriovenv.CreateBondNAD(bondNAD, scaleBondMode, "static", mtu, scaleSlaveCount)
				Expect(err).ToNot(HaveOccurred(), "Failed to build scale bond NAD")

				_, err = bondBuilder.Create()
				Expect(err).ToNot(HaveOccurred(), "Failed to create scale bond NAD")

				By("Creating slave network list (8 from each SR-IOV network)")

				var slaveNetworks []string

				for idx := 0; idx < scaleSlaveCount/2; idx++ {
					slaveNetworks = append(slaveNetworks, netA)
				}

				for idx := 0; idx < scaleSlaveCount/2; idx++ {
					slaveNetworks = append(slaveNetworks, netB)
				}

				serverNode := workerNodeList[0].Definition.Name
				clientNode := workerNodeList[1].Definition.Name

				_, clientPod := createBondedPodsPair(
					bondNAD,
					"bond-scale-server", "bond-scale-client",
					serverNode, clientNode,
					slaveNetworks, serverIP, clientIP, mtu,
				)

				By("Verifying bond interface is up, has correct mode and slave count")
				Expect(sriovenv.VerifyBondInterfaceState(
					clientPod, sriovenv.BondInterfaceName, scaleBondMode, scaleSlaveCount)).
					To(Succeed(), "Bond interface validation failed")

				By("Running ICMP connectivity over the bond")

				serverIPNoPrefix := sriovenv.RemovePrefix(serverIP)
				Expect(sriovocpenv.ICMPConnectivityCheck(
					clientPod, []string{serverIPNoPrefix + icmpPrefix}, sriovenv.BondInterfaceName)).
					To(Succeed(), "ICMP connectivity over bond failed")
			}

			It("Verify bond with 16 VFs works with ICMP traffic IPv4", reportxml.ID("89056"), func() {
				if !sriovocpenv.ClusterSupportsIPv4(clusterIPFamily) {
					Skip("Cluster does not support IPv4 - skipping SR-IOV bond IPv4 scale test")
				}

				runBondScaleICMPTest(
					scaleBondNADIPv4, scaleNetA, scaleNetB,
					mtu1280,
					tsparams.ServerIPv4IPAddress, tsparams.ClientIPv4IPAddress, "/32",
				)
			})

			It("Verify bond with 16 VFs works with ICMP traffic IPv6", reportxml.ID("89068"), func() {
				if !sriovocpenv.ClusterSupportsIPv6(clusterIPFamily) {
					Skip("Cluster does not support IPv6 - skipping SR-IOV bond IPv6 scale test")
				}

				runBondScaleICMPTest(
					scaleBondNADIPv6, scaleNetA, scaleNetB,
					mtu1280,
					tsparams.ServerIPv6IPAddress, tsparams.ClientIPv6IPAddress, "/128",
				)
			})
		})
	})

var (
	// SR-IOV networks used as bond slaves per family/mtu/connectivity.
	// DiffPF = one slave backed by PF1 resource and one by PF2 resource.
	// SamePF = both slaves backed by PF1 resource (two distinct networks).
	// Small = MTU 1280; Jumbo = MTU 9000. Shared SR-IOV policies serve both IPv4 and IPv6 bond tests.
	bondNetworksV4DiffPFSmall = []string{"sriov-bond-v4-diffpf-small-pf1", "sriov-bond-v4-diffpf-small-pf2"}
	bondNetworksV4DiffPFJumbo = []string{"sriov-bond-v4-diffpf-jumbo-pf1", "sriov-bond-v4-diffpf-jumbo-pf2"}
	bondNetworksV4SamePFSmall = []string{"sriov-bond-v4-samepf-small-a", "sriov-bond-v4-samepf-small-b"}
	bondNetworksV4SamePFJumbo = []string{"sriov-bond-v4-samepf-jumbo-a", "sriov-bond-v4-samepf-jumbo-b"}

	bondNetworksV6DiffPFSmall = []string{"sriov-bond-v6-diffpf-small-pf1", "sriov-bond-v6-diffpf-small-pf2"}
	bondNetworksV6DiffPFJumbo = []string{"sriov-bond-v6-diffpf-jumbo-pf1", "sriov-bond-v6-diffpf-jumbo-pf2"}
	bondNetworksV6SamePFSmall = []string{"sriov-bond-v6-samepf-small-a", "sriov-bond-v6-samepf-small-b"}
	bondNetworksV6SamePFJumbo = []string{"sriov-bond-v6-samepf-jumbo-a", "sriov-bond-v6-samepf-jumbo-b"}
)

// bondScenarioIPSetup selects static pod IPs or Whereabouts IPAM for a bond scenario run.
type bondScenarioIPSetup struct {
	whereabouts   bool
	serverIPSmall string
	clientIPSmall string
	serverIPLarge string
	clientIPLarge string
}

func staticBondIPs(serverIPSmall, clientIPSmall, serverIPLarge, clientIPLarge string) bondScenarioIPSetup {
	return bondScenarioIPSetup{
		serverIPSmall: serverIPSmall,
		clientIPSmall: clientIPSmall,
		serverIPLarge: serverIPLarge,
		clientIPLarge: clientIPLarge,
	}
}

func whereaboutsBondIPs() bondScenarioIPSetup {
	return bondScenarioIPSetup{whereabouts: true}
}

func createBondScenarioNAD(nadName, bondMode string, mtu int, whereabouts bool) {
	deleteBondNADBestEffort(nadName)

	var (
		bondBuilder *nad.Builder
		err         error
	)

	if whereabouts {
		ipRange, gateway := bondWhereaboutsIPAMForMTU(mtu)
		bondBuilder, err = sriovenv.CreateBondNADWithWhereabouts(
			nadName, bondMode, mtu, 2, ipRange, gateway)
		Expect(err).ToNot(HaveOccurred(), "Failed to build whereabouts bond NAD %s", nadName)
	} else {
		bondBuilder, err = sriovenv.CreateBondNAD(nadName, bondMode, "static", mtu, 2)
		Expect(err).ToNot(HaveOccurred(), "Failed to build bond NAD %s", nadName)
	}

	_, err = bondBuilder.Create()
	Expect(err).ToNot(HaveOccurred(), "Failed to create bond NAD %s", nadName)
}

func bondScenarioPodNames(whereabouts bool, modeSuffix string, mtu int) (serverName, clientName string) {
	prefix := "bond"
	if whereabouts {
		prefix = "bond-wb"
	}

	serverName = fmt.Sprintf("%s-server-%s-mtu%d", prefix, modeSuffix, mtu)
	clientName = fmt.Sprintf("%s-client-%s-mtu%d", prefix, modeSuffix, mtu)

	return serverName, clientName
}

func createBondScenarioPodsPair(
	nadName, serverName, clientName, serverNode, clientNode string,
	slaveNetworks []string,
	mtu int,
	serverIPWithCIDR, clientIPWithCIDR string,
	whereabouts bool,
) (*pod.Builder, string) {
	if whereabouts {
		serverPod, clientPod := createBondWhereaboutsPodsPair(
			nadName, serverName, clientName, serverNode, clientNode, slaveNetworks, mtu)

		serverIP, err := sriovenv.GetPodIPFromInterface(serverPod, sriovenv.BondInterfaceName, "ipv6")
		Expect(err).ToNot(HaveOccurred(), "Failed to get server bond IP on %s", serverName)

		return clientPod, serverIP
	}

	_, clientPod := createBondedPodsPair(
		nadName, serverName, clientName, serverNode, clientNode,
		slaveNetworks, serverIPWithCIDR, clientIPWithCIDR, mtu)

	return clientPod, serverIPWithCIDR
}

//nolint:unparam // mtu values are fixed by the suite's MTU matrix.
func runBondScenario(
	bondMode string,
	mtuSmall int,
	mtuLarge int,
	serverNode string,
	clientNode string,
	slaveNetworksSmall []string,
	slaveNetworksLarge []string,
	ips bondScenarioIPSetup,
) {
	nadSmall := bondNADNameFor(bondMode, mtuSmall)
	nadLarge := bondNADNameFor(bondMode, mtuLarge)

	if ips.whereabouts {
		By("Creating bond NADs with whereabouts IPAM for both MTUs")
	} else {
		By("Creating bond NADs for both MTUs")
	}

	createBondScenarioNAD(nadSmall, bondMode, mtuSmall, ips.whereabouts)
	defer func() { deleteBondNADBestEffort(nadSmall) }()

	createBondScenarioNAD(nadLarge, bondMode, mtuLarge, ips.whereabouts)
	defer func() { deleteBondNADBestEffort(nadLarge) }()

	modeSuffix := strings.ReplaceAll(bondMode, "balance-", "")
	serverSmallName, clientSmallName := bondScenarioPodNames(ips.whereabouts, modeSuffix, mtuSmall)
	serverLargeName, clientLargeName := bondScenarioPodNames(ips.whereabouts, modeSuffix, mtuLarge)

	By("Creating server and client pods for both MTUs (4 pods total)")

	clientSmall, serverIPSmall := createBondScenarioPodsPair(
		nadSmall,
		serverSmallName, clientSmallName,
		serverNode, clientNode,
		slaveNetworksSmall, mtuSmall,
		ips.serverIPSmall, ips.clientIPSmall, ips.whereabouts,
	)
	clientLarge, serverIPLarge := createBondScenarioPodsPair(
		nadLarge,
		serverLargeName, clientLargeName,
		serverNode, clientNode,
		slaveNetworksLarge, mtuLarge,
		ips.serverIPLarge, ips.clientIPLarge, ips.whereabouts,
	)

	By("Verifying traffic on bond interface for both MTUs")
	Expect(verifyInitialBondTraffic(bondMode, clientSmall, serverIPSmall, mtuSmall, "small MTU", false)).
		To(Succeed(), "Bond initial traffic failed (small MTU)")
	Expect(verifyInitialBondTraffic(bondMode, clientLarge, serverIPLarge, mtuLarge, "large MTU", false)).
		To(Succeed(), "Bond initial traffic failed (large MTU)")

	By("Triggering link failure and verifying traffic still works for both MTUs")
	Expect(triggerBondLinkFailureAndVerify(clientSmall, bondMode, serverIPSmall, mtuSmall)).
		To(Succeed(), "Bond link failure verification failed (small MTU)")
	Expect(triggerBondLinkFailureAndVerify(clientLarge, bondMode, serverIPLarge, mtuLarge)).
		To(Succeed(), "Bond link failure verification failed (large MTU)")
}

func verifyInitialBondTraffic(
	bondMode string,
	clientPod *pod.Builder,
	serverIP string,
	mtu int,
	desc string,
	afterFailover bool,
) error {
	timeout := tsparams.WaitTimeout
	pollInterval := tsparams.NADWaitTimeout

	check := func() error {
		return sriovenv.RunTrafficTest(clientPod, serverIP, mtu, sriovenv.BondInterfaceName)
	}

	if afterFailover {
		timeout = sriovenv.BondActiveSlaveChangeTimeout
		pollInterval = time.Second
		check = func() error {
			return runBondConnectivityAfterFailover(clientPod, serverIP, mtu, bondMode)
		}

		if bondMode == sriovenv.BondModeBalanceXOR {
			timeout = 2 * time.Minute
			pollInterval = tsparams.NADWaitTimeout
		}
	}

	deadline := time.Now().Add(timeout)
	// A dropped API exec can block longer than the failover window. Retry those
	// errors until DefaultTimeout. A real traffic failure still uses deadline.
	streamDeadline := time.Now().Add(tsparams.DefaultTimeout)

	var lastErr error

	for {
		lastErr = check()
		if lastErr == nil {
			return nil
		}

		limit := deadline
		waited := timeout

		if bondExecStreamInterrupted(lastErr) && streamDeadline.After(deadline) {
			limit = streamDeadline
			waited = tsparams.DefaultTimeout
		}

		if time.Now().After(limit) {
			if afterFailover {
				return fmt.Errorf("bond traffic failed after failover (%s) within %v: %w", desc, waited, lastErr)
			}

			return fmt.Errorf("traffic tests failed on bond interface (%s, mode %s) within %v: %w",
				desc, bondMode, timeout, lastErr)
		}

		time.Sleep(pollInterval)
	}
}

// bondExecStreamInterrupted reports a dropped API or pod-exec connection.
func bondExecStreamInterrupted(err error) bool {
	if err == nil {
		return false
	}

	msg := err.Error()
	for _, fragment := range []string{
		"i/o timeout",
		"TLS handshake timeout",
		"client connection lost",
		"connection refused",
		"connection reset by peer",
		"use of closed network connection",
		"error reading from error stream",
		"error reading from stdout",
		"unexpected EOF",
		"does not allow this method on the requested resource",
	} {
		if strings.Contains(msg, fragment) {
			return true
		}
	}

	return false
}

func createBondedPodsPair(
	nadName string,
	serverName, clientName,
	serverNode, clientNode string,
	slaveNetworks []string,
	serverIPWithCIDR, clientIPWithCIDR string,
	mtu int,
) (*pod.Builder, *pod.Builder) {
	annotationServer := pod.StaticIPBondAnnotationWithInterface(
		nadName,
		sriovenv.BondInterfaceName,
		slaveNetworks,
		[]string{serverIPWithCIDR},
	)
	Expect(annotationServer).NotTo(BeNil(), "Failed to create bond annotation for server pod")

	annotationClient := pod.StaticIPBondAnnotationWithInterface(
		nadName,
		sriovenv.BondInterfaceName,
		slaveNetworks,
		[]string{clientIPWithCIDR},
	)
	Expect(annotationClient).NotTo(BeNil(), "Failed to create bond annotation for client pod")

	serverBindIP := sriovenv.RemovePrefix(serverIPWithCIDR)
	serverCmd := sriovenv.BuildServerCommand(serverBindIP, sriovenv.BondInterfaceName, mtu)

	serverContainer, err := pod.NewContainerBuilder(
		"server", SriovOcpConfig.OcpSriovTestContainer, serverCmd).GetContainerCfg()
	Expect(err).ToNot(HaveOccurred(), "Failed to build server container config")

	serverPodBuilder := pod.NewBuilder(
		APIClient, serverName, tsparams.TestNamespaceName, SriovOcpConfig.OcpSriovTestContainer)

	serverPod, err := serverPodBuilder.
		DefineOnNode(serverNode).
		RedefineDefaultContainer(*serverContainer).
		WithPrivilegedFlag().
		WithSecondaryNetwork(annotationServer).
		CreateAndWaitUntilRunning(tsparams.DefaultTimeout)
	Expect(err).ToNot(HaveOccurred(), "Failed to create server pod")

	Expect(sriovenv.WaitForServerReady(serverPod, tsparams.WaitTimeout)).
		To(Succeed(), "Server pod testcmd listeners not ready")

	clientPodBuilder := pod.NewBuilder(
		APIClient, clientName, tsparams.TestNamespaceName, SriovOcpConfig.OcpSriovTestContainer)

	clientPod, err := clientPodBuilder.
		DefineOnNode(clientNode).
		WithPrivilegedFlag().
		WithSecondaryNetwork(annotationClient).
		CreateAndWaitUntilRunning(tsparams.DefaultTimeout)
	Expect(err).ToNot(HaveOccurred(), "Failed to create client pod")

	Expect(sriovenv.WaitForBondSlavesMIIUp(serverPod, sriovenv.BondInterfaceName)).
		To(Succeed(), "Server bond slaves not MII up in pod %s", serverName)
	Expect(sriovenv.WaitForBondSlavesMIIUp(clientPod, sriovenv.BondInterfaceName)).
		To(Succeed(), "Client bond slaves not MII up in pod %s", clientName)

	return serverPod, clientPod
}

// bondNetworkConfig describes a single SR-IOV network for bond slave creation.
type bondNetworkConfig struct {
	name,
	resource string
}

type bondStackParams struct {
	pf1,
	pf2 string
	pf1NumVFs,
	pf2NumVFs int
	vfSmallStart,
	vfSmallEnd,
	vfLargeStart,
	vfLargeEnd int
	networks []bondNetworkConfig
}

// bondFunctionalPolicyNames are the shared MTU-split policies created by setupBondStack.
var bondFunctionalPolicyNames = []string{
	"bond-policy-pf1-mtu1280",
	"bond-policy-pf1-mtu9000",
	"bond-policy-pf2-mtu1280",
	"bond-policy-pf2-mtu9000",
}

// bondSriovPolicyNames lists bond suite policy names from current and prior revisions.
var bondSriovPolicyNames = []string{
	"ipv4-policy-pf1-mtu500",
	"ipv4-policy-pf1-mtu9000",
	"ipv4-policy-pf2-mtu500",
	"ipv4-policy-pf2-mtu9000",
	"ipv6-policy-pf1-mtu1280",
	"ipv6-policy-pf1-mtu9000",
	"ipv6-policy-pf2-mtu1280",
	"ipv6-policy-pf2-mtu9000",
	"bond-policy-pf1-mtu1280",
	"bond-policy-pf1-mtu9000",
	"bond-policy-pf2-mtu1280",
	"bond-policy-pf2-mtu9000",
	"bond-policy-pf1-mtu1500",
	"bond-policy-pf2-mtu1500",
	"bond-scale-policy-pf1",
	"bond-scale-policy-pf2",
	"bond-scale-policy-pf1-ipv6",
	"bond-scale-policy-pf2-ipv6",
}

func deleteBondSriovPolicies(policyNames []string) error {
	deleted := false

	for _, name := range policyNames {
		policy, pullErr := sriov.PullPolicy(APIClient, name, SriovOcpConfig.OcpSriovOperatorNamespace)
		if pullErr != nil {
			continue
		}

		if err := policy.Delete(); err != nil {
			return fmt.Errorf("failed to delete SR-IOV policy %s: %w", name, err)
		}

		deleted = true
	}

	if !deleted {
		return nil
	}

	return sriovoperator.WaitForSriovAndMCPStable(
		APIClient, tsparams.MCOWaitTimeout, tsparams.DefaultStableDuration,
		SriovOcpConfig.MCPLabel, SriovOcpConfig.OcpSriovOperatorNamespace)
}

func cleanupStaleBondSriovPolicies() error {
	return deleteBondSriovPolicies(bondSriovPolicyNames)
}

// selectBondVFLayout returns VF ranges for shared 1280/9000 bond policies on each PF.
func selectBondVFLayout(minTotal int) (vfSmallEnd, vfLargeStart, vfLargeEnd int, ok bool) {
	if minTotal < bondMinVFsPerPF {
		return 0, 0, 0, false
	}

	switch {
	case minTotal >= bondMinVFsStandardLayout:
		// Standard layout: small MTU VFs 0-4, jumbo MTU VFs 5-9.
		return 4, 5, 9, true
	default:
		// Five-VF layout: small MTU VFs 0-1, jumbo MTU VFs 2-4.
		return 1, 2, 4, true
	}
}

func setupBondStack(params bondStackParams) {
	By("Creating shared SR-IOV policies and networks for bond tests")

	policies := []struct {
		pfSuffix string
		resource string
		pf       string
		numVFs   int
		mtu      int
		vfStart  int
		vfEnd    int
	}{
		{"pf1", bondResourcePF1Small, params.pf1, params.pf1NumVFs, mtu1280, params.vfSmallStart, params.vfSmallEnd},
		{"pf1", bondResourcePF1Jumbo, params.pf1, params.pf1NumVFs, mtu9000, params.vfLargeStart, params.vfLargeEnd},
		{"pf2", bondResourcePF2Small, params.pf2, params.pf2NumVFs, mtu1280, params.vfSmallStart, params.vfSmallEnd},
		{"pf2", bondResourcePF2Jumbo, params.pf2, params.pf2NumVFs, mtu9000, params.vfLargeStart, params.vfLargeEnd},
	}

	for _, policy := range policies {
		policyName := fmt.Sprintf("bond-policy-%s-mtu%d", policy.pfSuffix, policy.mtu)

		Expect(sriovenv.CreateSriovPolicy(
			policyName, policy.resource, policy.pf, policy.mtu, policy.vfStart, policy.vfEnd, policy.numVFs,
		)).To(Succeed(), "Failed to create bond %s MTU%d policy", policy.pfSuffix, policy.mtu)
	}

	Expect(sriovoperator.WaitForSriovAndMCPStable(
		APIClient, tsparams.MCOWaitTimeout, tsparams.DefaultStableDuration,
		SriovOcpConfig.MCPLabel, SriovOcpConfig.OcpSriovOperatorNamespace)).
		To(Succeed(), "Failed to wait for SR-IOV and MCP stability after bond policies")

	Expect(createBondSlaveNetworks(params.networks)).
		To(Succeed(), "Failed to create bond slave networks")
}

func bondSlaveNetworkConfigs(
	diffPFSmall,
	diffPFJumbo,
	samePFSmall,
	samePFJumbo []string,
	resPF1Small,
	resPF1Jumbo,
	resPF2Small,
	resPF2Jumbo string,
) []bondNetworkConfig {
	return []bondNetworkConfig{
		{name: diffPFSmall[0], resource: resPF1Small},
		{name: diffPFJumbo[0], resource: resPF1Jumbo},
		{name: diffPFSmall[1], resource: resPF2Small},
		{name: diffPFJumbo[1], resource: resPF2Jumbo},
		{name: samePFSmall[0], resource: resPF1Small},
		{name: samePFSmall[1], resource: resPF1Small},
		{name: samePFJumbo[0], resource: resPF1Jumbo},
		{name: samePFJumbo[1], resource: resPF1Jumbo},
	}
}

// createBondSlaveNetworks creates bond slave SriovNetworks without IPAM (Trust on, SpoofChk off, LinkState auto).
func createBondSlaveNetworks(configs []bondNetworkConfig) error {
	for _, cfg := range configs {
		if err := sriovenv.CreateSriovBondNetwork(cfg.name, cfg.resource); err != nil {
			return fmt.Errorf("failed to create network %s: %w", cfg.name, err)
		}
	}

	return nil
}

func bondICMPDestination(serverIPWithCIDR string) string {
	ipNoPrefix := sriovenv.RemovePrefix(serverIPWithCIDR)
	if net.ParseIP(ipNoPrefix).To4() == nil {
		return ipNoPrefix + "/128"
	}

	return ipNoPrefix + "/32"
}

// runBondConnectivityAfterFailover validates reachability after a slave/link failure.
// Balance modes use ICMP only (TCP can flake during rebalance); active-backup keeps full traffic tests.
func runBondConnectivityAfterFailover(clientPod *pod.Builder, serverIP string, mtu int, bondMode string) error {
	if bondMode == sriovenv.BondModeActiveBackup {
		return sriovenv.RunTrafficTest(clientPod, serverIP, mtu, sriovenv.BondInterfaceName)
	}

	return sriovocpenv.ICMPConnectivityCheck(
		clientPod, []string{bondICMPDestination(serverIP)}, sriovenv.BondInterfaceName)
}

func bondPeerSlave(slave string) string {
	if slave == sriovenv.BondSlave1IfName {
		return sriovenv.BondSlave2IfName
	}

	return sriovenv.BondSlave1IfName
}

func triggerBondLinkFailureAndVerify(clientPod *pod.Builder, bondMode, serverIP string, mtu int) error {
	if bondMode == sriovenv.BondModeActiveBackup {
		return verifyActiveBackupBondFailover(clientPod, bondMode, serverIP, mtu)
	}

	switchErr := toggleSwitchPortsAndVerifyTraffic(clientPod, serverIP, mtu, bondMode)
	if switchErr == nil {
		return nil
	}

	klog.V(90).Infof("Switch-based link failure check failed (%v), falling back to pod slave link toggle", switchErr)

	return verifyPodSlaveToggleFailover(clientPod, bondMode, serverIP, mtu)
}

func verifyActiveBackupBondFailover(clientPod *pod.Builder, bondMode, serverIP string, mtu int) error {
	active, err := sriovenv.GetBondActiveSlave(clientPod, sriovenv.BondInterfaceName)
	if err != nil {
		return err
	}

	if err := verifyBondSlaveFailover(clientPod, bondMode, serverIP, mtu, active, "after failover",
		func() error {
			_, waitErr := sriovenv.WaitForBondActiveSlaveChange(clientPod, sriovenv.BondInterfaceName, active)

			return waitErr
		},
	); err != nil {
		return err
	}

	secondary := bondPeerSlave(active)

	return verifyBondSlaveFailover(clientPod, bondMode, serverIP, mtu, secondary,
		"after secondary failover",
		func() error {
			return sriovenv.WaitForBondSlaveMIIDown(clientPod, sriovenv.BondInterfaceName, secondary)
		},
	)
}

func verifyPodSlaveToggleFailover(clientPod *pod.Builder, bondMode, serverIP string, mtu int) error {
	for _, slave := range []string{sriovenv.BondSlave1IfName, sriovenv.BondSlave2IfName} {
		if err := verifyBondSlaveFailover(clientPod, bondMode, serverIP, mtu, slave, "after failover",
			func() error {
				return sriovenv.WaitForBondSlaveMIIDown(clientPod, sriovenv.BondInterfaceName, slave)
			},
		); err != nil {
			return err
		}
	}

	return nil
}

func verifyBondSlaveFailover(
	clientPod *pod.Builder,
	bondMode, serverIP string,
	mtu int,
	slave, trafficLabel string,
	waitAfterDown func() error,
) error {
	if err := sriovenv.SetLinkStatus(clientPod, slave, "down"); err != nil {
		return fmt.Errorf("failed to bring slave %s down: %w", slave, err)
	}

	if waitAfterDown != nil {
		if err := waitAfterDown(); err != nil {
			return err
		}
	}

	if err := verifyInitialBondTraffic(bondMode, clientPod, serverIP, mtu, trafficLabel, true); err != nil {
		return fmt.Errorf("traffic failed %s: %w", trafficLabel, err)
	}

	if err := sriovenv.SetLinkStatus(clientPod, slave, "up"); err != nil {
		return fmt.Errorf("failed to bring slave %s up: %w", slave, err)
	}

	if err := sriovenv.WaitForBondSlavesMIIUp(clientPod, sriovenv.BondInterfaceName); err != nil {
		return fmt.Errorf("bond did not recover after bringing %s up: %w", slave, err)
	}

	return nil
}

func waitForSwitchInterfaceUp(jnpr *sriovocpenv.Junos, switchInterface string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for {
		up, err := jnpr.IsSwitchInterfaceUp(switchInterface)
		if err == nil && up {
			return nil
		}

		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("switch interface %s not up within %v: %w", switchInterface, timeout, err)
			}

			return fmt.Errorf("switch interface %s not up within %v", switchInterface, timeout)
		}

		time.Sleep(tsparams.NADWaitTimeout)
	}
}

// toggleSwitchPortsAndVerifyTraffic disables the first LAG member and verifies traffic, re-enables it,
// then disables the second member and verifies traffic again.
func toggleSwitchPortsAndVerifyTraffic(clientPod *pod.Builder, serverIP string, mtu int, bondMode string) error {
	if bondSwitchCredentials == nil || len(bondSwitchInterfaces) < 2 || len(bondSwitchLagNames) < 1 {
		return fmt.Errorf("switch LAG not configured (need credentials, 2+ interfaces, LAG name)")
	}

	jnpr, err := sriovocpenv.NewJunosSession(
		bondSwitchCredentials.SwitchIP, bondSwitchCredentials.User, bondSwitchCredentials.Password)
	if err != nil {
		return err
	}
	defer jnpr.Close()

	disable := func(iface string) error {
		return jnpr.Config([]string{fmt.Sprintf("set interfaces %s disable", iface)})
	}
	enable := func(iface string) error {
		return jnpr.Config([]string{fmt.Sprintf("delete interfaces %s disable", iface)})
	}
	restoreSwitchPortBestEffort := func(iface string) {
		if restoreErr := enable(iface); restoreErr != nil {
			klog.Warningf("best-effort switch restore failed for %s: %v", iface, restoreErr)
		}
	}

	firstPort := bondSwitchInterfaces[0]
	secondPort := bondSwitchInterfaces[1]
	lagName := bondSwitchLagNames[0]

	if err := disable(firstPort); err != nil {
		return fmt.Errorf("failed to disable switch interface %s: %w", firstPort, err)
	}

	if err := verifyInitialBondTraffic(bondMode, clientPod, serverIP, mtu, "after failover", true); err != nil {
		restoreSwitchPortBestEffort(firstPort)

		return fmt.Errorf("traffic failed after disabling switch port %s: %w", firstPort, err)
	}

	if err := enable(firstPort); err != nil {
		return fmt.Errorf("failed to re-enable switch interface %s: %w", firstPort, err)
	}

	if err := disable(secondPort); err != nil {
		return fmt.Errorf("failed to disable switch interface %s: %w", secondPort, err)
	}

	if err := waitForSwitchInterfaceUp(jnpr, lagName, time.Minute); err != nil {
		restoreSwitchPortBestEffort(secondPort)

		return err
	}

	if err := verifyInitialBondTraffic(bondMode, clientPod, serverIP, mtu, "after failover", true); err != nil {
		restoreSwitchPortBestEffort(secondPort)

		return fmt.Errorf("traffic failed after disabling switch port %s: %w", secondPort, err)
	}

	if err := enable(secondPort); err != nil {
		return fmt.Errorf("failed to re-enable switch interface %s: %w", secondPort, err)
	}

	if err := sriovenv.WaitForBondSlavesMIIUp(clientPod, sriovenv.BondInterfaceName); err != nil {
		return fmt.Errorf("bond did not recover after switch failover: %w", err)
	}

	return nil
}

func bondNADNameFor(bondMode string, mtu int) string {
	return fmt.Sprintf("%s-%s-mtu%d", bondNADName, bondMode, mtu)
}

func bondNADNamesForCleanup() []string {
	modes := []string{
		sriovenv.BondModeActiveBackup,
		sriovenv.BondModeBalanceRR,
		sriovenv.BondModeBalanceXOR,
	}
	mtus := []int{mtu1280, mtu9000}

	seen := make(map[string]struct{})

	var names []string

	add := func(name string) {
		if _, exists := seen[name]; exists {
			return
		}

		seen[name] = struct{}{}
		names = append(names, name)
	}

	for _, mode := range modes {
		for _, mtu := range mtus {
			add(bondNADNameFor(mode, mtu))
		}
	}

	// Legacy MTU-only NAD names from earlier revisions.
	add(bondNADName)

	for _, mtu := range mtus {
		add(fmt.Sprintf("%s-mtu%d", bondNADName, mtu))
	}

	return names
}

// setupBondSwitchLAG configures numLags static switch LAGs (2 ports each).
func setupBondSwitchLAG(numLags int) error {
	if numLags < 1 {
		return fmt.Errorf("numLags must be >= 1, got %d", numLags)
	}

	needPorts := 2 * numLags

	var err error

	if bondSwitchLAGCleanupNeeded {
		if restoreErr := restoreBondSwitchLAG(
			bondSwitchCredentials, bondSwitchInterfaces, bondSwitchLagNames, bondSwitchSavedConfigs,
		); restoreErr != nil {
			return fmt.Errorf("restore pending switch LAG configuration: %w", restoreErr)
		}

		bondSwitchSavedConfigs = nil
	}

	if bondSwitchCredentials == nil {
		bondSwitchCredentials, err = sriovocpenv.NewSwitchCredentials()
		if err != nil {
			return fmt.Errorf("switch credentials: %w", err)
		}
	}

	bondSwitchInterfaces, err = SriovOcpConfig.GetSwitchInterfaces()
	if err != nil {
		return fmt.Errorf("switch interfaces: %w", err)
	}

	if len(bondSwitchInterfaces) != bondMinSwitchInterfaces {
		return fmt.Errorf("need %d switch interfaces (ECO_OCP_SRIOV_SWITCH_INTERFACES), got %d",
			bondMinSwitchInterfaces, len(bondSwitchInterfaces))
	}

	bondSwitchLagNames, err = SriovOcpConfig.GetSwitchLagNames()
	if err != nil {
		return fmt.Errorf("switch LAG names: %w", err)
	}

	if len(bondSwitchLagNames) < numLags {
		return fmt.Errorf("need at least %d switch LAG name(s), got %d", numLags, len(bondSwitchLagNames))
	}

	bondSwitchInterfaces = bondSwitchInterfaces[:needPorts]
	bondSwitchLagNames = bondSwitchLagNames[:numLags]

	nativeVLAN, err := SriovOcpConfig.GetNativeVLANID()
	if err != nil {
		return fmt.Errorf("native VLAN: %w", err)
	}

	klog.Infof("Bond switch LAG native VLAN %d (lags=%v ports=%v)",
		nativeVLAN, bondSwitchLagNames, bondSwitchInterfaces)

	bondSwitchSavedConfigs, err = configureStaticLAGsOnSwitch(
		bondSwitchCredentials, bondSwitchInterfaces, bondSwitchLagNames)
	if err != nil {
		if bondSwitchLAGCleanupNeeded || len(bondSwitchSavedConfigs) > 0 {
			if restoreErr := restoreBondSwitchLAG(
				bondSwitchCredentials, bondSwitchInterfaces, bondSwitchLagNames, bondSwitchSavedConfigs,
			); restoreErr != nil {
				return fmt.Errorf("configure static LAGs: %w (restore failed: %w)", err, restoreErr)
			}

			bondSwitchSavedConfigs = nil
		}

		return fmt.Errorf("configure static LAGs: %w", err)
	}

	klog.Infof("Configured static switch LAGs %v on ports %v", bondSwitchLagNames, bondSwitchInterfaces)

	return nil
}

func setupBondSwitchLAGForActiveActiveTests() error {
	return setupBondSwitchLAG(2)
}

func restoreBondSwitchLAGAfterActiveActiveTest() error {
	if !bondSwitchLAGCleanupNeeded || bondSwitchCredentials == nil {
		return nil
	}

	By("Restoring lab switch configuration after active-active bond test")

	if err := restoreBondSwitchLAG(
		bondSwitchCredentials, bondSwitchInterfaces, bondSwitchLagNames, bondSwitchSavedConfigs); err != nil {
		return err
	}

	bondSwitchSavedConfigs = nil

	return nil
}

func bondStaticLAGCleanupCommands(physicalInterfaces, lagInterfaces []string) []string {
	var cleanupCommands []string

	for _, physicalInterface := range physicalInterfaces {
		cleanupCommands = append(cleanupCommands,
			fmt.Sprintf("delete interfaces %s ether-options 802.3ad", physicalInterface))
	}

	for _, lagInterface := range lagInterfaces {
		cleanupCommands = append(cleanupCommands, fmt.Sprintf("delete interfaces %s", lagInterface))
	}

	for _, physicalInterface := range physicalInterfaces {
		cleanupCommands = append(cleanupCommands, fmt.Sprintf("delete interfaces %s", physicalInterface))
	}

	return cleanupCommands
}

// configureStaticLAGsOnSwitch removes the current configuration from the physical ports,
// creates static (non-LACP) 802.3ad LAGs, and trunks the test VLAN on each aggregate.
func configureStaticLAGsOnSwitch(
	credentials *sriovocpenv.SwitchCredentials,
	physicalInterfaces, lagInterfaces []string,
) ([]string, error) {
	if len(lagInterfaces) < 1 {
		return nil, fmt.Errorf("need at least 1 switch LAG name, got %d", len(lagInterfaces))
	}

	if len(physicalInterfaces) != 2*len(lagInterfaces) {
		return nil, fmt.Errorf("need %d switch interfaces for %d LAG(s), got %d",
			2*len(lagInterfaces), len(lagInterfaces), len(physicalInterfaces))
	}

	jnpr, err := sriovocpenv.NewJunosSession(credentials.SwitchIP, credentials.User, credentials.Password)
	if err != nil {
		return nil, err
	}
	defer jnpr.Close()

	// The cleanup below deletes both the physical ports and the named ae interfaces.
	// Snapshot both sets so an existing LAG configuration is restored after the test.
	interfacesToSave := make([]string, 0, len(physicalInterfaces)+len(lagInterfaces))
	interfacesToSave = append(interfacesToSave, lagInterfaces...)
	interfacesToSave = append(interfacesToSave, physicalInterfaces...)

	savedConfigs, err := jnpr.SaveInterfaceConfigs(interfacesToSave)
	if err != nil {
		return nil, fmt.Errorf("save switch interface configs: %w", err)
	}

	cleanupCommands := bondStaticLAGCleanupCommands(physicalInterfaces, lagInterfaces)

	if len(cleanupCommands) > 0 {
		if err := jnpr.Config(cleanupCommands); err != nil {
			return savedConfigs, fmt.Errorf("clean switch interfaces before LAG setup: %w", err)
		}
	}

	vlan, err := SriovOcpConfig.GetNativeVLANID()
	if err != nil {
		return rollbackBondSwitchLAGSetup(
			credentials, physicalInterfaces, lagInterfaces, savedConfigs,
			fmt.Errorf("native VLAN: %w", err))
	}

	var configureCommands []string

	for idx, lagInterface := range lagInterfaces {
		memberA := physicalInterfaces[idx*2]
		memberB := physicalInterfaces[idx*2+1]

		for _, physicalInterface := range []string{memberA, memberB} {
			configureCommands = append(configureCommands,
				fmt.Sprintf("set interfaces %s ether-options 802.3ad %s", physicalInterface, lagInterface))
		}

		configureCommands = append(configureCommands,
			fmt.Sprintf("set interfaces %s aggregated-ether-options lacp disable", lagInterface),
			fmt.Sprintf("set interfaces %s unit 0 family ethernet-switching interface-mode trunk", lagInterface),
			fmt.Sprintf("set interfaces %s unit 0 family ethernet-switching interface-mode trunk vlan "+
				"members %d", lagInterface, vlan),
			fmt.Sprintf("set interfaces %s native-vlan-id %d", lagInterface, vlan),
			fmt.Sprintf("set interfaces %s mtu 9216", lagInterface),
		)
	}

	bondSwitchLAGCleanupNeeded = true

	if err := jnpr.Config(configureCommands); err != nil {
		return rollbackBondSwitchLAGSetup(
			credentials, physicalInterfaces, lagInterfaces, savedConfigs,
			fmt.Errorf("configure static LAGs: %w", err))
	}

	return savedConfigs, nil
}

func rollbackBondSwitchLAGSetup(
	credentials *sriovocpenv.SwitchCredentials,
	physicalInterfaces, lagInterfaces, savedConfigs []string,
	setupErr error,
) ([]string, error) {
	klog.Warningf("Bond switch LAG setup failed, restoring saved interface configs: %v", setupErr)

	if restoreErr := restoreBondSwitchLAG(
		credentials, physicalInterfaces, lagInterfaces, savedConfigs,
	); restoreErr != nil {
		return savedConfigs, fmt.Errorf("%w (failed to restore switch interfaces: %w)", setupErr, restoreErr)
	}

	return nil, setupErr
}

func restoreBondSwitchLAG(
	credentials *sriovocpenv.SwitchCredentials,
	physicalInterfaces, lagInterfaces, savedConfigs []string,
) error {
	if !bondSwitchLAGCleanupNeeded && len(savedConfigs) == 0 {
		return nil
	}

	bondSwitchLAGCleanupNeeded = true

	if credentials == nil {
		return errors.New("switch credentials are required to restore LAG configuration")
	}

	jnpr, err := sriovocpenv.NewJunosSession(credentials.SwitchIP, credentials.User, credentials.Password)
	if err != nil {
		return err
	}
	defer jnpr.Close()

	var lagCleanupErr error

	if len(lagInterfaces) > 0 && len(physicalInterfaces) > 0 {
		if err := jnpr.DisableLACP(lagInterfaces, physicalInterfaces); err != nil {
			lagCleanupErr = fmt.Errorf("failed to remove static LAG configuration from switch: %w", err)
		}
	}

	if len(savedConfigs) > 0 {
		if err := jnpr.RestoreInterfaceConfigs(savedConfigs); err != nil {
			return errors.Join(lagCleanupErr, fmt.Errorf("restore switch interface configs: %w", err))
		}
	}

	if lagCleanupErr != nil {
		return lagCleanupErr
	}

	bondSwitchLAGCleanupNeeded = false

	return nil
}

func deleteBondNADIfExists(name string) error {
	nadBuilder := nad.NewBuilder(APIClient, name, tsparams.TestNamespaceName)

	_, err := nadBuilder.Get()
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return err
	}

	return nadBuilder.Delete()
}

func deleteBondNADBestEffort(name string) {
	if err := deleteBondNADIfExists(name); err != nil {
		klog.Warningf("best-effort bond NAD cleanup failed for %s: %v", name, err)
	}
}

func bondWhereaboutsIPAMForMTU(mtu int) (ipRange, gateway string) {
	ipRange = tsparams.WhereaboutsIPv6Range
	gateway = tsparams.WhereaboutsIPv6Gateway

	if mtu >= mtu9000 {
		ipRange = tsparams.WhereaboutsIPv6Range2
		gateway = tsparams.WhereaboutsIPv6Gateway2
	}

	return ipRange, gateway
}

func createBondWhereaboutsPodsPair(
	nadName string,
	serverName, clientName,
	serverNode, clientNode string,
	slaveNetworks []string,
	mtu int,
) (*pod.Builder, *pod.Builder) {
	annotation := bondWhereaboutsPodAnnotation(nadName, slaveNetworks)
	Expect(annotation).NotTo(BeEmpty(), "Failed to create whereabouts bond pod annotation")

	serverCmd := sriovenv.BuildServerCommand("", sriovenv.BondInterfaceName, mtu)

	serverContainer, err := pod.NewContainerBuilder(
		"server", SriovOcpConfig.OcpSriovTestContainer, serverCmd).GetContainerCfg()
	Expect(err).ToNot(HaveOccurred(), "Failed to build server container config")

	serverPod, err := pod.NewBuilder(
		APIClient, serverName, tsparams.TestNamespaceName, SriovOcpConfig.OcpSriovTestContainer).
		DefineOnNode(serverNode).
		RedefineDefaultContainer(*serverContainer).
		WithPrivilegedFlag().
		WithSecondaryNetwork(annotation).
		CreateAndWaitUntilRunning(tsparams.DefaultTimeout)
	Expect(err).ToNot(HaveOccurred(), "Failed to create server pod")

	Expect(sriovenv.WaitForServerReady(serverPod, tsparams.WaitTimeout)).
		To(Succeed(), "Server pod testcmd listeners not ready")

	clientPod, err := pod.NewBuilder(
		APIClient, clientName, tsparams.TestNamespaceName, SriovOcpConfig.OcpSriovTestContainer).
		DefineOnNode(clientNode).
		WithPrivilegedFlag().
		WithSecondaryNetwork(annotation).
		CreateAndWaitUntilRunning(tsparams.DefaultTimeout)
	Expect(err).ToNot(HaveOccurred(), "Failed to create client pod")

	Expect(sriovenv.WaitForBondSlavesMIIUp(serverPod, sriovenv.BondInterfaceName)).
		To(Succeed(), "Server bond slaves not MII up in pod %s", serverName)
	Expect(sriovenv.WaitForBondSlavesMIIUp(clientPod, sriovenv.BondInterfaceName)).
		To(Succeed(), "Client bond slaves not MII up in pod %s", clientName)

	return serverPod, clientPod
}

func bondWhereaboutsPodAnnotation(nadName string, slaveNetworks []string) []*multus.NetworkSelectionElement {
	var annotation []*multus.NetworkSelectionElement

	for _, slaveNetwork := range slaveNetworks {
		slave := pod.StaticAnnotation(slaveNetwork)
		Expect(slave).NotTo(BeNil(), "Failed to build slave network annotation for %s", slaveNetwork)
		annotation = append(annotation, slave)
	}

	annotation = append(annotation, &multus.NetworkSelectionElement{
		Name:             nadName,
		Namespace:        tsparams.TestNamespaceName,
		InterfaceRequest: sriovenv.BondInterfaceName,
	})

	return annotation
}
