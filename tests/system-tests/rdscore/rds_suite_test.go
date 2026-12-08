package rds_core_system_test

import (
	"fmt"
	"os"
	"path"
	"runtime"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/reporter"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"

	_ "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/tests"
)

var _, currentFile, _, _ = runtime.Caller(0)

func TestRDSCore(t *testing.T) {
	if os.Getenv("UNIT_TEST") == "true" {
		t.Skip("skipping suite execution in unit-test mode")
	}

	suiteConfig, reporterConfig := GinkgoConfiguration()

	suiteConfig.LabelFilter = tsparams.WithFirmwareOptIn(suiteConfig.LabelFilter)

	reporterConfig.JUnitReport = GeneralConfig.GetJunitReportPath(currentFile)

	RegisterFailHandler(Fail)
	RunSpecs(t, "RDS Core SystemTests Suite", Label(rdscoreparams.Labels...), suiteConfig, reporterConfig)
}

var _ = JustAfterEach(func() {
	report := CurrentSpecReport()

	// ZTP firmware specs report against both the spoke and the hub cluster;
	// every other rdscore spec reports against the spoke only.
	if slices.Contains(report.Labels(), tsparams.LabelSuite) {
		reporter.ReportIfFailed(
			report, currentFile, tsparams.ReporterSpokeNamespacesToDump, tsparams.ReporterSpokeCRsToDump)

		if HubAPIClient != nil && ZTPFWConfig != nil {
			currentDir, currentFilename := path.Split(currentFile)

			reporter.ReportIfFailedOnCluster(
				ZTPFWConfig.HubKubeconfig,
				report,
				fmt.Sprintf("%shub_%s", currentDir, currentFilename),
				tsparams.ReporterHubNamespacesToDump,
				tsparams.ReporterHubCRsToDump)
		}

		return
	}

	reporter.ReportIfFailed(
		report, currentFile, rdscoreparams.ReporterNamespacesToDump, rdscoreparams.ReporterCRDsToDump)
})

var _ = ReportAfterSuite("", func(report Report) {
	reportxml.Create(
		report, GeneralConfig.GetReportPath(), GeneralConfig.TCPrefix)
})
