package accelerator

import (
	"runtime"
	"testing"

	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/accelerator/internal/tsparams"
	_ "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/accelerator/tests"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/mustgather"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netenv"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/params"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/reporter"
)

var (
	_, currentFile, _, _ = runtime.Caller(0)
	testNS               = namespace.NewBuilder(APIClient, tsparams.TestNamespaceName)
)

func TestAccelerator(t *testing.T) {
	_, reporterConfig := GinkgoConfiguration()
	reporterConfig.JUnitReport = NetConfig.GetJunitReportPath(currentFile)

	RegisterFailHandler(Fail)
	RunSpecs(t, "accelerator", Label(tsparams.Labels...), reporterConfig)
}

var _ = BeforeSuite(func() {
	By("Creating privileged test namespace")

	for key, value := range params.PrivilegedNSLabels {
		testNS.WithLabel(key, value)
	}

	_, err := testNS.Create()
	Expect(err).ToNot(HaveOccurred(), "error to create test namespace")

	By("Verifying if accelerator tests can be executed on given cluster")

	err = netenv.DoesClusterHasEnoughNodes(APIClient, NetConfig, 1, 1)
	if err != nil {
		Skip(fmt.Sprintf("Skipping test - cluster doesn't have enough nodes: %v", err))
	}
})

var _ = AfterSuite(func() {
	By("Deleting test namespace")

	err := testNS.DeleteAndWait(tsparams.WaitTimeout)
	Expect(err).ToNot(HaveOccurred(), "Fail to delete test namespace")
})

var _ = JustAfterEach(func() {
	mustgather.CollectIfFailed(CurrentSpecReport(), currentFile, "accelerator", func() {
		reporter.ReportIfFailed(
			CurrentSpecReport(), currentFile, tsparams.ReporterNamespacesToDump, tsparams.ReporterCRDsToDump)
	})
})

var _ = ReportAfterSuite("", func(report Report) {
	reportxml.Create(report, NetConfig.GetReportPath(), NetConfig.TCPrefix)
})
