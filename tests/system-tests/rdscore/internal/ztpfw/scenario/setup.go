package scenario

import (
	"context"
	"errors"
	"maps"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/biosverify"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/helpers"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/ztpfwinittools"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// prepareFirmware inspects the Git and hub artifacts before any push. It returns
// the baseline template and the files prepared in the clone for the setup commit.
func (env *target) prepareFirmware() (string, []string) {
	By("checking the firmware artifacts in Git and on the hub")

	kustomizationFile, err := env.siteRepo.KustomizationFile()
	Expect(err).ToNot(HaveOccurred(), "failed to resolve the site's kustomization file")

	kustomization, err := env.siteRepo.ReadRegularFile(kustomizationFile)
	Expect(err).ToNot(HaveOccurred(), "failed to read the site's kustomization")

	hfs, err := env.siteRepo.ReadRegularFile(transform.HostFirmwareSettingsFile)

	missingTemplate := errors.Is(err, os.ErrNotExist)
	if !missingTemplate {
		Expect(err).ToNot(HaveOccurred(), "failed to read the HFS template")
	}

	withGenerator, err := transform.EnsureFirmwareGenerator(kustomization, env.spokeName, missingTemplate)
	Expect(err).ToNot(HaveOccurred(), "invalid firmware ConfigMap generator")

	firmwareCM, err := HubAPIClient.CoreV1Interface.ConfigMaps(env.spokeName).
		Get(context.Background(), transform.FirmwareConfigMap, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		Expect(err).ToNot(HaveOccurred(), "failed to check the firmware settings ConfigMap")
		Expect(missingTemplate || withGenerator != kustomization).To(BeFalse(),
			"firmware settings ConfigMap already exists without matching Git artifacts")
		Expect(firmwareCM.Data).To(Equal(map[string]string{transform.HostFirmwareSettingsFile: hfs}),
			"firmware settings ConfigMap differs from the site's Git template")
		Expect(firmwareCM.BinaryData).To(BeEmpty(), "firmware settings ConfigMap has unexpected binary data")
		Expect(firmwareCM.Immutable == nil || !*firmwareCM.Immutable).To(BeTrue(),
			"the firmware settings ConfigMap is immutable and cannot receive the values flip")
	}

	files := make(map[string]string)

	if missingTemplate {
		hfs, err = transform.FirmwareTemplate(env.worker, env.spokeName, env.biosAttributes)
		Expect(err).ToNot(HaveOccurred(), "failed to render the baseline HFS template")

		files[transform.HostFirmwareSettingsFile] = hfs
	}

	if withGenerator != kustomization {
		files[kustomizationFile] = withGenerator
	}

	names := sortedKeys(files)
	for _, name := range names {
		Expect(env.siteRepo.WriteFile(name, files[name])).To(Succeed(), "failed to write %s", name)
	}

	Expect(env.renderGuard.CheckFirmware("firmware setup", env.sourceManifest, hfs)).To(Succeed())

	return hfs, names
}

// First-time wiring activates the whole template. Revert only restores the
// payload, so any additional settings must already match the hardware.
func (env *target) verifyUnwiredTemplate(declared map[string]string) {
	if env.hasFirmwareRef || len(declared) == len(env.payload) {
		return
	}

	By("checking all BIOS settings before attaching the firmware template for the first time")

	current, err := biosverify.GetBiosAttributes(env.bmcHost, env.bmcSystem, env.bmcUser, env.bmcPass, declared)
	Expect(err).ToNot(HaveOccurred(), "failed to read the worker's BIOS settings for the full template")
	Expect(current).To(Equal(declared), "first-time wiring would activate BIOS changes outside the apply payload")
}

// verifySetupConfigMap confirms the setup sync actually generated the
// ConfigMap under the name the worker references, carrying the baseline
// template. It must pass before the setup commit becomes the rollback baseline:
// Kustomize name transformations or other surprises can otherwise pin an
// unusable commit that every retry preserves.
func (env *target) verifySetupConfigMap(content string) {
	By("verifying the setup sync generated the firmware ConfigMap")

	fwCM, err := configmap.Pull(HubAPIClient, transform.FirmwareConfigMap, env.spokeName)
	Expect(err).ToNot(HaveOccurred(),
		"the firmware ConfigMap was not generated under the name referenced by the worker")

	Expect(fwCM.Definition.Data).To(Equal(map[string]string{transform.HostFirmwareSettingsFile: content}),
		"the generated firmware ConfigMap does not carry the baseline template")
	Expect(fwCM.Definition.BinaryData).To(BeEmpty(), "the generated firmware ConfigMap carries binary data")
	Expect(fwCM.Definition.Immutable == nil || !*fwCM.Definition.Immutable).To(BeTrue(),
		"the generated firmware ConfigMap is immutable and cannot receive the values flip")
}

// The values flip is inert on a deployed node: the HFS object must neither
// disappear, appear nor change its spec while it is committed and synced.
func (env *target) verifyHFSUnchanged() {
	hfs, err := helpers.GetHFS(HubAPIClient, env.worker, env.spokeName)
	if apierrors.IsNotFound(err) {
		Expect(env.hfsUID).To(BeEmpty(), "the worker HFS disappeared during the inert values flip")

		return
	}

	Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")
	Expect(env.hfsUID).NotTo(BeEmpty(), "the worker HFS appeared during the inert values flip")
	Expect(hfs.UID).To(Equal(env.hfsUID), "the worker HFS was replaced during the inert values flip")
	Expect(maps.Equal(hfsSpecSettings(hfs.Spec.Settings), env.hfsSpec)).To(BeTrue(),
		"the Git values flip must leave the deployed worker's HFS spec unchanged")
}
