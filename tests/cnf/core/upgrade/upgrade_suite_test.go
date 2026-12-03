package upgrade

import (
	"runtime"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/tsparams"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/internal/upgradeinittools"
	_ "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/upgrade/tests"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/reporter"
)

var (
	_, currentFile, _, _ = runtime.Caller(0)
)

func TestCoreUpgrade(t *testing.T) {
	_, reporterConfig := GinkgoConfiguration()
	reporterConfig.JUnitReport = upgradeinittools.UpgradeConfig.GetJunitReportPath(currentFile)

	RegisterFailHandler(Fail)
	RunSpecs(t, "Core Cluster Upgrade Suite", Label(tsparams.Labels...), reporterConfig)
}

var _ = JustAfterEach(func() {
	reporter.ReportIfFailed(
		CurrentSpecReport(),
		currentFile,
		tsparams.ReporterNamespacesToDump(
			upgradeinittools.UpgradeConfig.PoliciesNamespace,
			upgradeinittools.UpgradeConfig.CguNamespace),
		tsparams.ReporterCRsToDump,
	)
})

var _ = ReportAfterSuite("", func(report Report) {
	reportxml.Create(
		report,
		upgradeinittools.UpgradeConfig.GetReportPath(),
		upgradeinittools.UpgradeConfig.TCPrefix,
	)
})
