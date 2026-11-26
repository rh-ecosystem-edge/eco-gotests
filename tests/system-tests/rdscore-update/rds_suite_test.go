package rdscore_update_system_test

import (
	"path/filepath"
	"runtime"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/reporter"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/internal/rdscoreupdateparams"
	_ "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore-update/tests"
)

var _, currentFile, _, _ = runtime.Caller(0)

func TestRDSCoreUpdate(t *testing.T) {
	_, reporterConfig := GinkgoConfiguration()
	reporterConfig.JUnitReport = inittools.GeneralConfig.GetJunitReportPath(reportSuiteFile())

	RegisterFailHandler(Fail)
	RunSpecs(t, "RDS Core Update SystemTests Suite", Label(rdscoreupdateparams.Labels...), reporterConfig)
}

var _ = BeforeSuite(func() {
	Expect(rdscoreupdateinittools.ConfigError).NotTo(HaveOccurred(), "Failed to load RDS Core update configuration")
	Expect(rdscoreupdateinittools.HubAPIClient).NotTo(BeNil(), "KUBECONFIG must provide access to the hub cluster")
})

var _ = JustAfterEach(func() {
	reporter.ReportIfFailed(CurrentSpecReport(), reportSuiteFile(),
		rdscoreupdateparams.ReporterNamespacesToDump(rdscoreupdateinittools.UpdateConfig),
		rdscoreupdateparams.ReporterCRDsToDump)
})

var _ = ReportAfterSuite("", func(report Report) {
	reportPath := ""
	if inittools.GeneralConfig.EnableReport {
		reportPath = filepath.Join(inittools.GeneralConfig.ReportsDirAbsPath, rdscoreupdateparams.ReportXMLFile)
	}

	reportxml.Create(report, reportPath, inittools.GeneralConfig.TCPrefix)
})

func reportSuiteFile() string {
	return filepath.Join(filepath.Dir(currentFile), rdscoreupdateparams.ReportSuiteFile)
}
