package mcm

import (
	"fmt"
	"path"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/deployment"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/serviceaccount"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/await"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/define"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/get"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/kmmparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/internal/kmminittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/mcm/internal/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/reporter"

	_ "github.com/rh-ecosystem-edge/eco-gotests/tests/hw-accel/kmm/mcm/tests"
)

var (
	prereqName = "kmm-tests-executor"
)

var _, currentFile, _, _ = runtime.Caller(0)

func TestManagedClusterModules(t *testing.T) {
	_, reporterConfig := GinkgoConfiguration()
	reporterConfig.JUnitReport = GeneralConfig.GetJunitReportPath(currentFile)

	RegisterFailHandler(Fail)
	RunSpecs(t, "KMM-HUB", Label(tsparams.Labels...), reporterConfig)
}

var _ = ReportAfterSuite("", func(report Report) {
	reportxml.Create(
		report, GeneralConfig.GetReportPath(), GeneralConfig.TCPrefix)
})

var _ = JustAfterEach(func() {
	reporter.ReportIfFailed(
		CurrentSpecReport(), currentFile, tsparams.ReporterNamespacesToDump, tsparams.ReporterCRDsToDump)

	if ModulesConfig == nil || ModulesConfig.SpokeClusterName == "" || ModulesConfig.SpokeKubeConfig == "" ||
		ModulesConfig.SpokeAPIClient == nil {
		return
	}

	spokeDir, spokeFile := path.Split(currentFile)
	spokeReportPath := fmt.Sprintf("%sspoke_%s", spokeDir, spokeFile)

	// Anchor the spoke events/logs window to the spec start at dump time:
	// the hub dump above would otherwise shrink the spoke window by however
	// long the hub dump took. The resource snapshots (nodes, pods, CRs) are
	// not time-filtered, so they are unaffected.
	spokeReport := CurrentSpecReport()
	spokeReport.RunTime = time.Since(spokeReport.StartTime)

	reporter.ReportIfFailedOnCluster(
		ModulesConfig.SpokeKubeConfig, spokeReport, spokeReportPath,
		tsparams.ReporterSpokeNamespacesToDump, tsparams.ReporterSpokeCRDsToDump)
})

var _ = BeforeSuite(func() {
	By("Prepare environment spoke for KMM-HUB tests execution")

	if ModulesConfig == nil || ModulesConfig.SpokeClusterName == "" || ModulesConfig.SpokeKubeConfig == "" {
		klog.V(kmmparams.KmmLogLevel).Infof("No spoke environment variables defined, skipping spoke setup")

		return
	}

	By("Verify Hub and spoke APIs are stable before starting tests")
	Expect(await.APIStable(APIClient, 2*time.Minute)).ToNot(HaveOccurred(), "Hub API is not stable")
	Expect(await.APIStable(ModulesConfig.SpokeAPIClient, 2*time.Minute)).ToNot(HaveOccurred(),
		"spoke API is not stable")

	By("Resolve DRA driver image for spoke k8s version")

	serverVersion, err := ModulesConfig.SpokeAPIClient.K8sClient.Discovery().ServerVersion()
	Expect(err).ToNot(HaveOccurred(), "error getting spoke server version")
	kmmparams.SetDRADriverImage(ModulesConfig.DRADriverImageRepo, serverVersion.GitVersion)
	klog.V(kmmparams.KmmLogLevel).Infof("Resolved DRA driver image: %s (spoke k8s %s)",
		kmmparams.DRADriverImage, serverVersion.GitVersion)

	By("Create helper ServiceAccount")

	svcAccount, err := serviceaccount.
		NewBuilder(ModulesConfig.SpokeAPIClient, prereqName, kmmparams.KmmOperatorNamespace).Create()
	Expect(err).ToNot(HaveOccurred(), "error creating serviceaccount")

	By("Create helper ClusterRoleBinding")

	crb := define.ModuleCRB(*svcAccount, prereqName)
	_, err = crb.Create()
	Expect(err).ToNot(HaveOccurred(), "error creating clusterrolebinding")

	By("Create helper Deployments")

	nodeList, err := nodes.List(
		ModulesConfig.SpokeAPIClient, metav1.ListOptions{LabelSelector: labels.Set(GeneralConfig.WorkerLabelMap).String()})
	if err != nil {
		Skip(fmt.Sprintf("Error listing worker nodes. Got error: '%v'", err))
	}

	dtkImage := get.LocalDTKImage(ModulesConfig.SpokeAPIClient, GeneralConfig.WorkerLabelMap)

	controlPlaneTolerations := []corev1.Toleration{
		{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists,
			Effect: corev1.TaintEffectNoSchedule},
		{Key: "node-role.kubernetes.io/master", Operator: corev1.TolerationOpExists,
			Effect: corev1.TaintEffectNoSchedule},
	}

	createHelper := func(nodeName string, tolerations []corev1.Toleration) {
		deploymentName := fmt.Sprintf("%s-%s", kmmparams.KmmTestHelperLabelName, nodeName)
		containerCfg, _ := pod.NewContainerBuilder("test", dtkImage,
			[]string{"/bin/bash", "-c", "sleep INF"}).
			WithSecurityContext(kmmparams.PrivilegedSC).GetContainerCfg()

		deploymentBuilder := deployment.NewBuilder(ModulesConfig.SpokeAPIClient, deploymentName,
			kmmparams.KmmOperatorNamespace, map[string]string{kmmparams.KmmTestHelperLabelName: ""}, *containerCfg)
		deploymentCfg := deploymentBuilder.WithLabel(kmmparams.KmmTestHelperLabelName, "").
			WithNodeSelector(map[string]string{"kubernetes.io/hostname": nodeName}).
			WithServiceAccountName("kmm-operator-module-loader")

		for _, toleration := range tolerations {
			deploymentCfg = deploymentCfg.WithToleration(toleration)
		}

		_, err = deploymentCfg.CreateAndWaitUntilReady(10 * time.Minute)
		if err != nil {
			Skip(fmt.Sprintf("Could not create deploymentCfg on %s. Got error : %v", nodeName, err))
		}
	}

	for _, node := range nodeList {
		klog.V(kmmparams.KmmLogLevel).Infof("Creating privileged deployment on node '%v'", node.Object.Name)

		createHelper(node.Object.Name, nil)
	}

	By("Create helper Deployments on control-plane nodes")

	controlPlaneSelector := labels.Set(GeneralConfig.ControlPlaneLabelMap).String()

	cpNodeList, err := nodes.List(
		ModulesConfig.SpokeAPIClient, metav1.ListOptions{LabelSelector: controlPlaneSelector})
	if err != nil {
		Skip(fmt.Sprintf("Error listing control-plane nodes. Got error: '%v'", err))
	}

	for _, node := range cpNodeList {
		klog.V(kmmparams.KmmLogLevel).Infof("Creating privileged deployment on control-plane node '%v'",
			node.Object.Name)

		createHelper(node.Object.Name, controlPlaneTolerations)
	}
})

var _ = AfterSuite(func() {
	By("Cleanup environment after KMM tests execution")

	if ModulesConfig == nil || ModulesConfig.SpokeClusterName == "" || ModulesConfig.SpokeKubeConfig == "" {
		klog.V(kmmparams.KmmLogLevel).Infof("Spoke not configured, skipping cleanup")

		return
	}

	klog.V(kmmparams.KmmLogLevel).Infof("Deleting test deployments")

	By("Delete helper deployments")

	testDeployments, err := deployment.List(ModulesConfig.SpokeAPIClient,
		kmmparams.KmmOperatorNamespace, metav1.ListOptions{})
	if err != nil {
		Fail(fmt.Sprintf("Error cleaning up environment. Got error: %v", err))
	}

	for _, deploymentObj := range testDeployments {
		klog.V(kmmparams.KmmLogLevel).Infof("Deployment: '%s'\n", deploymentObj.Object.Name)

		if strings.Contains(deploymentObj.Object.Name, kmmparams.KmmTestHelperLabelName) {
			klog.V(kmmparams.KmmLogLevel).Infof("Deleting deployment: '%s'\n", deploymentObj.Object.Name)
			err = deploymentObj.DeleteAndWait(time.Minute)

			Expect(err).ToNot(HaveOccurred(), "error deleting helper deployment")
		}
	}

	By("Delete helper clusterrolebinding")

	svcAccount := serviceaccount.NewBuilder(ModulesConfig.SpokeAPIClient, prereqName, kmmparams.KmmOperatorNamespace)
	svcAccount.Exists()

	crb := define.ModuleCRB(*svcAccount, prereqName)
	err = crb.Delete()
	Expect(err).ToNot(HaveOccurred(), "error deleting helper clusterrolebinding")

	By("Delete helper service account")

	err = svcAccount.Delete()
	Expect(err).ToNot(HaveOccurred(), "error deleting helper serviceaccount")
})
