// Package mustgather runs the feature-specific must-gather after a failed core-network test.
package mustgather

import (
	"fmt"
	"os"

	"github.com/onsi/ginkgo/v2/types"
	imagev1 "github.com/openshift/api/image/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/imagestream"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
	"k8s.io/klog/v2"
)

const (
	envMustGatherImage   = "ECO_CNF_CORE_NET_MUST_GATHER_IMAGE"
	fallbackImage        = "registry.redhat.io/openshift4/ose-must-gather:latest"
	imageStreamNamespace = "openshift"
	imageStreamName      = "must-gather"
	imageStreamTag       = "latest"
	logLevel             = klog.Level(80)

	// Collectors live in the cluster must-gather image. cd / makes their relative dest-dir
	// must-gather land on the emptyDir mounted at /must-gather. || true keeps partial output when a
	// background oc command exits non-zero.
	sriovCommand   = "cd / && /usr/bin/gather_sriov || true"
	networkLogsCmd = "if [ -x /usr/bin/gather_network_logs_basics ]; then " +
		"/usr/bin/gather_network_logs_basics || true; fi"
	ppcCmd         = "if [ -x /usr/bin/gather_ppc ]; then /usr/bin/gather_ppc || true; fi"
	metallbCommand = "cd / && /usr/bin/gather_metallb || true; " +
		"if [ -x /usr/bin/gather_frrk8s ]; then /usr/bin/gather_frrk8s || true; fi; " +
		networkLogsCmd
	nmstateCommand  = "cd / && /usr/bin/gather_nmstate || true"
	day1day2Command = "cd / && /usr/bin/gather_nmstate || true; /usr/bin/gather_sriov || true; " +
		networkLogsCmd
	dpdkCommand        = sriovCommand + "; " + ppcCmd
	securityCommand    = "cd / && /usr/bin/gather_machineconfig_ondisk || true"
	acceleratorCommand = "cd / && " + ppcCmd
)

// feature selects the gather command for one suite.
type feature struct {
	command    string
	switchLogs bool
}

// featureGather is the must-gather for each core-network suite.
// CNI and policy have no collector of their own; they use the SR-IOV one, which also
// captures the config-daemon netns, ethtool, and multus log those suites fail on.
var featureGather = map[string]feature{
	"metallb":     {command: metallbCommand, switchLogs: true},
	"sriov":       {command: sriovCommand, switchLogs: true},
	"dpdk":        {command: dpdkCommand},
	"cni":         {command: sriovCommand},
	"policy":      {command: sriovCommand},
	"nmstate":     {command: nmstateCommand},
	"day1day2":    {command: day1day2Command, switchLogs: true},
	"security":    {command: securityCommand},
	"accelerator": {command: acceleratorCommand},
}

// CollectIfFailed runs the must-gather for featureName when the spec failed.
func CollectIfFailed(report types.SpecReport, suiteFile, featureName string) {
	spec, ok := featureGather[featureName]
	if !ok {
		klog.V(logLevel).Infof("No must-gather configured for feature %s", featureName)

		return
	}

	if !report.State.Is(types.SpecStateFailureStates) {
		return
	}

	dumpDir := ""
	if NetConfig != nil {
		dumpDir = NetConfig.GetDumpFailedTestReportLocation(suiteFile)
	}

	if claimGatherRun(featureName) {
		collectImage(report, dumpDir, APIClient, featureName, clusterMustGatherImage, spec.command)
	} else {
		klog.V(logLevel).Infof(
			"Per-suite must-gather limit reached for %s (%s=%d), skipping cluster must-gather for %q",
			featureName, envMustGatherMaxPerSuite, maxGatherRunsPerSuite(), report.FullText())
	}

	if spec.switchLogs {
		collectSwitch(report, dumpDir)
	}
}

func clusterMustGatherImage(client *clients.Settings) (string, error) {
	if NetConfig != nil && NetConfig.MustGatherImage != "" {
		return NetConfig.MustGatherImage, nil
	}

	if image := os.Getenv(envMustGatherImage); image != "" {
		return image, nil
	}

	imageStream, err := imagestream.Pull(client, imageStreamName, imageStreamNamespace)
	if err != nil {
		klog.V(logLevel).Infof("Failed to pull %s/%s: %v, using %s",
			imageStreamNamespace, imageStreamName, err, fallbackImage)

		return fallbackImage, nil
	}

	if imageStream.Object != nil {
		image, imageErr := imageFromImageStream(imageStream.Object, imageStreamTag)
		if imageErr == nil {
			return image, nil
		}

		klog.V(logLevel).Infof("Failed to resolve must-gather tag %s from status: %v", imageStreamTag, imageErr)

		image, specErr := imageFromImageStreamSpec(imageStream.Object, imageStreamTag)
		if specErr == nil {
			return image, nil
		}

		klog.V(logLevel).Infof("Failed to resolve must-gather tag %s from spec: %v, using %s",
			imageStreamTag, specErr, fallbackImage)

		return fallbackImage, nil
	}

	klog.V(logLevel).Infof("ImageStream object is nil after pull, using %s", fallbackImage)

	return fallbackImage, nil
}

// imageFromImageStream returns the current pull spec for tag.
func imageFromImageStream(stream *imagev1.ImageStream, tag string) (string, error) {
	if stream == nil {
		return "", fmt.Errorf("image stream is nil")
	}

	for _, named := range stream.Status.Tags {
		if named.Tag != tag || len(named.Items) == 0 {
			continue
		}

		if named.Items[0].DockerImageReference == "" {
			return "", fmt.Errorf("image stream tag %s has an empty pull spec", tag)
		}

		return named.Items[0].DockerImageReference, nil
	}

	return "", fmt.Errorf("image stream tag %s not found", tag)
}

// imageFromImageStreamSpec returns the spec From reference for tag without another cluster GET.
func imageFromImageStreamSpec(stream *imagev1.ImageStream, tag string) (string, error) {
	if stream == nil {
		return "", fmt.Errorf("image stream is nil")
	}

	for _, specTag := range stream.Spec.Tags {
		if specTag.Name != tag {
			continue
		}

		if specTag.From == nil || specTag.From.Name == "" {
			return "", fmt.Errorf("image stream spec tag %s has no DockerImage reference", tag)
		}

		return specTag.From.Name, nil
	}

	return "", fmt.Errorf("image stream spec tag %s not found", tag)
}
