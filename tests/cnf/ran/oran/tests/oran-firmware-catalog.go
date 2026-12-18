package tests

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	hardwaremanagementv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/tsparams"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const firmwareReconcileTimeout = 2 * time.Minute

// Pre-provision lets these cases run independently of whether provisioning succeeds.
var _ = Describe("ORAN Firmware Catalog", Label(tsparams.LabelPreProvision, tsparams.LabelFirmwareCatalog), func() {
	BeforeEach(func(ctx SpecContext) {
		By("checking whether the hub supports HardwareProfile firmware image references")

		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition",
		})
		crdName := "hardwareprofiles." + hardwaremanagementv1alpha1.GroupVersion.Group

		err := HubAPIClient.Get(ctx, client.ObjectKey{Name: crdName}, crd)
		if apierrors.IsNotFound(err) {
			Skip("Firmware catalog references require the HardwareProfile CRD")
		}

		Expect(err).ToNot(HaveOccurred(), "Failed to get CRD %s", crdName)

		versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
		Expect(err).ToNot(HaveOccurred(), "Failed to read versions from CRD %s", crdName)
		Expect(versions).ToNot(BeEmpty(), "Expected at least one version in CRD %s", crdName)

		for _, item := range versions {
			version, isObject := item.(map[string]any)
			Expect(isObject).To(BeTrue(), "Expected a version object in CRD %s", crdName)

			if version["name"] == hardwaremanagementv1alpha1.GroupVersion.Version && version["served"] == true {
				_, supported, err := unstructured.NestedFieldNoCopy(
					version, "schema", "openAPIV3Schema", "properties", "spec", "properties", "firmwareImages")
				Expect(err).ToNot(HaveOccurred(), "Failed to read the firmwareImages schema from CRD %s", crdName)

				if supported {
					return
				}
			}
		}

		Skip("Firmware catalog references require spec.firmwareImages in the HardwareProfile CRD (O-Cloud Manager 5.1)")
	})

	It("Reject in-place modification of firmware catalog entry fields", reportxml.ID("89908"), func() {
		image := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		addFirmwareTestImages(image)
		waitForFirmwareCatalogValidation(image)

		By("recording the test image's name, component, URL, version, and vendor")

		original := requireFirmwareTestImage(requireFirmwareCatalog(), image.Name)

		for _, attempt := range []struct {
			field string
			value string
			set   func(*oran.FirmwareCatalogBuilder, string, string) *oran.FirmwareCatalogBuilder
		}{
			{"component", hardwaremanagementv1alpha1.ComponentBMC, (*oran.FirmwareCatalogBuilder).WithImageComponent},
			{"url", tsparams.FirmwareURLBase + "new-url.bin", (*oran.FirmwareCatalogBuilder).WithImageURL},
			{"version", original.Version + "-updated", (*oran.FirmwareCatalogBuilder).WithImageVersion},
			{"vendor", original.Vendor + "-updated", (*oran.FirmwareCatalogBuilder).WithImageVendor},
		} {
			By(fmt.Sprintf("attempting to change only the test image %s", attempt.field))
			restoreFirmwareTestImages(image)

			_, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
				requireFirmwareTestImage(catalog, original.Name)
				attempt.set(catalog, original.Name, attempt.value)
				Expect(catalog.GetError()).ToNot(HaveOccurred(),
					"Failed to prepare the %s change for test image %s", attempt.field, original.Name)

				return true
			})
			Expect(err).To(MatchError(And(
				ContainSubstring(tsparams.FirmwareEntriesImmutable), ContainSubstring(attempt.field+" is immutable"),
			)), "Expected the webhook to reject changing the %s of %s", attempt.field, original.Name)
		}
	})

	It("Allow updating firmware catalog entry description", reportxml.ID("89909"), func() {
		image := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		addFirmwareTestImages(image)

		By("recording the test image fields and its current description")

		restoreFirmwareTestImages(image)
		original := requireFirmwareTestImage(requireFirmwareCatalog(), image.Name)

		DeferCleanup(func() {
			_, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
				current, found := catalog.GetImage(original.Name)
				if !found || current.Description == original.Description {
					return false
				}

				catalog.WithImageDescription(original.Name, original.Description)

				return true
			})
			Expect(err).ToNot(HaveOccurred(), "Failed to restore the description of %s", original.Name)
		})

		By("updating only the test image description")
		restoreFirmwareTestImages(image)

		_, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
			requireFirmwareTestImage(catalog, original.Name)
			catalog.WithImageDescription(original.Name, tsparams.FirmwareDescription)

			return true
		})
		Expect(err).ToNot(HaveOccurred(), "Failed to update the description of %s", original.Name)

		By("retrieving the catalog and comparing the test image with the recorded fields")

		expected := original
		expected.Description = tsparams.FirmwareDescription
		actual := requireFirmwareTestImage(requireFirmwareCatalog(), original.Name)
		Expect(actual).To(Equal(expected), "Expected only the description of %s to change", original.Name)
	})

	It("Allow adding new entries to the firmware catalog", reportxml.ID("89910"), func() {
		addFirmwareTestImages(newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS))
		newImage := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)

		By("recording the existing images and appending a unique BIOS image")

		before, updated, err := appendFirmwareTestImages(newImage)
		Expect(err).ToNot(HaveOccurred(), "Failed to append new BIOS image %s", newImage.Name)
		Expect(updated.Definition.Spec.Images).To(Equal(append(before, newImage)),
			"Expected the catalog to contain its original images and the new BIOS image %s", newImage.Name)

		By("waiting for the controller to validate the new image at the current generation")
		waitForFirmwareCatalogValidation(newImage)
	})

	It("Reject firmware catalog entry with malformed URL", reportxml.ID("89911"), func() {
		validImage := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		addFirmwareTestImages(validImage)
		waitForFirmwareCatalogValidation(validImage)

		By("attempting to append a unique BIOS image with a malformed URL")

		image := newFirmwareTestImage(tsparams.FirmwareInvalidEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		image.URL = "not-a-valid-url"
		_, _, err := appendFirmwareTestImages(image)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Expected CRD schema validation to reject %s, got %v", image.Name, err)
		Expect(err).To(MatchError(Or(
			ContainSubstring(tsparams.FirmwareURLValidation),
			And(ContainSubstring(".url"), ContainSubstring("should match")),
		)), "Expected the validation error to identify the malformed URL of %s", image.Name)

		By("retrieving the catalog to confirm the malformed image is absent")

		_, found := requireFirmwareCatalog().GetImage(image.Name)
		Expect(found).To(BeFalse(), "Expected malformed image %s to be absent after rejection", image.Name)
	})

	It("Reject removal of firmware catalog entry referenced by a HardwareProfile", reportxml.ID("89912"), func() {
		image := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		addFirmwareTestImages(image)
		profile := newFirmwareTestProfile(firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace, image.Name)
		Expect(createFirmwareTestProfile(profile, image)).To(Succeed(), "Failed to create profile referencing %s", image.Name)

		By("recording the firmware image referenced by the test HardwareProfile")

		references := profile.Definition.Spec.FirmwareImages
		Expect(references).To(Equal([]string{image.Name}), "Expected the test profile to reference %s", image.Name)

		By("attempting to remove the referenced image from the catalog")
		restoreFirmwareTestImages(image)

		_, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
			requireFirmwareTestImage(catalog, references[0])
			catalog.WithoutImage(references[0])

			return true
		})
		Expect(err).To(MatchError(And(ContainSubstring(tsparams.FirmwareEntryReferenced), ContainSubstring(image.Name))),
			"Expected the webhook to reject removal of the referenced image %s", image.Name)

		By("retrieving the catalog to verify the referenced image still has its original fields")

		actual := requireFirmwareTestImage(requireFirmwareCatalog(), image.Name)
		Expect(actual).To(Equal(image), "Expected the referenced image %s to retain its original fields", image.Name)
	})

	It("Reject HardwareProfile referencing non-existent firmware catalog entry", reportxml.ID("89913"), func() {
		addFirmwareTestImages(newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS))

		missingImage := firmwareTestName(tsparams.FirmwareMissingEntry)
		_, found := requireFirmwareCatalog().GetImage(missingImage)
		Expect(found).To(BeFalse(), "Expected firmware image %s to be absent before creating the profile", missingImage)

		By("attempting to create a HardwareProfile that references the missing image")

		profile := newFirmwareTestProfile(
			firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace, missingImage)
		err := createFirmwareTestProfile(profile)
		Expect(err).To(MatchError(And(ContainSubstring(tsparams.FirmwareEntryNotFound), ContainSubstring(missingImage))),
			"Expected the webhook to reject a reference to the missing image %s", missingImage)
	})

	It("Reject HardwareProfile referencing more than one bios or bmc firmware image", reportxml.ID("89914"), func() {
		biosFirst := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		biosSecond := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
		bmcFirst := newFirmwareTestImage(tsparams.FirmwareBMCEntry, hardwaremanagementv1alpha1.ComponentBMC)
		bmcSecond := newFirmwareTestImage(tsparams.FirmwareBMCEntry, hardwaremanagementv1alpha1.ComponentBMC)
		addFirmwareTestImages(biosFirst, biosSecond, bmcFirst, bmcSecond)

		for _, pair := range [][2]hardwaremanagementv1alpha1.FirmwareImage{{biosFirst, biosSecond}, {bmcFirst, bmcSecond}} {
			component := pair[0].Component

			By(fmt.Sprintf("attempting to create a HardwareProfile referencing two distinct %s images", component))

			profile := newFirmwareTestProfile(firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace,
				pair[0].Name, pair[1].Name)
			err := createFirmwareTestProfile(profile, pair[:]...)
			Expect(err).To(MatchError(And(
				ContainSubstring(tsparams.FirmwareComponentLimit), ContainSubstring(fmt.Sprintf("component %q", component)),
			)), "Expected the webhook to reject two images for component %s", component)
		}
	})

	It("Reject HardwareProfile combining firmwareImages with deprecated inline firmware fields",
		reportxml.ID("91256"), func() {
			image := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
			addFirmwareTestImages(image)
			inline := hardwaremanagementv1alpha1.Firmware{Version: image.Version, URL: image.URL}

			bios := newFirmwareTestProfile(firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace, image.Name).
				WithBiosFirmware(inline)
			bmc := newFirmwareTestProfile(firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace, image.Name).
				WithBmcFirmware(inline)
			nic := newFirmwareTestProfile(firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace, image.Name).
				WithNicFirmware([]hardwaremanagementv1alpha1.Nic{{Version: inline.Version, URL: inline.URL}})

			for _, attempt := range []struct {
				field   string
				profile *oran.HardwareProfileBuilder
			}{{"biosFirmware", bios}, {"bmcFirmware", bmc}, {"nicFirmware", nic}} {
				By(fmt.Sprintf("attempting to create a HardwareProfile with firmwareImages and %s", attempt.field))

				err := createFirmwareTestProfile(attempt.profile, image)
				Expect(err).To(MatchError(ContainSubstring(tsparams.FirmwareInlineConflict)),
					"Expected the webhook to reject combining firmwareImages with %s", attempt.field)
			}
		})

	It("Reject firmwareImages HardwareProfile in a namespace without a FirmwareCatalog",
		reportxml.ID("91257"), func(ctx SpecContext) {
			image := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
			addFirmwareTestImages(image)

			By("creating a test namespace with no FirmwareCatalog")

			namespaceName := firmwareTestName(tsparams.FirmwareTestNamespace)
			testNamespace := namespace.NewBuilder(HubAPIClient, namespaceName).Definition

			var createErr error

			DeferCleanup(func() {
				if !apierrors.IsAlreadyExists(createErr) {
					deleteFirmwareTestObject(testNamespace, testNamespace.DeepCopy())
				}
			})

			createErr = HubAPIClient.Create(ctx, testNamespace)
			Expect(createErr).To(Succeed(), "Failed to create test namespace %s", namespaceName)

			catalogs, err := oran.ListFirmwareCatalogs(HubAPIClient, client.InNamespace(namespaceName))
			Expect(err).ToNot(HaveOccurred(), "Failed to list FirmwareCatalogs in %s", namespaceName)
			Expect(catalogs).To(BeEmpty(), "Expected no FirmwareCatalog in %s", namespaceName)

			name := firmwareTestName(tsparams.FirmwareTestProfile)

			By("attempting to create the HardwareProfile in the namespace without a catalog")

			profile := newFirmwareTestProfile(name, namespaceName, image.Name)
			err = createFirmwareTestProfile(profile, image)
			Expect(err).To(MatchError(ContainSubstring(tsparams.FirmwareOperatorNamespaceRequired)),
				"Expected the webhook to reject firmwareImages in namespace %s", namespaceName)

			By("listing HardwareProfiles to confirm the rejected profile is absent")
			expectFirmwareTestProfileAbsent(name, namespaceName)

			By("creating the same HardwareProfile in the operator namespace")

			profile = newFirmwareTestProfile(name, tsparams.O2IMSNamespace, image.Name)
			Expect(createFirmwareTestProfile(profile, image)).To(Succeed(),
				"Expected the same HardwareProfile to be accepted in %s", tsparams.O2IMSNamespace)

			By("deleting the accepted profile and confirming it is gone")
			deleteFirmwareTestObject(profile.Definition, &hardwaremanagementv1alpha1.HardwareProfile{})
		})

	It("Reject HardwareProfile with duplicate firmwareImages entries", reportxml.ID("91258"), func() {
		image := newFirmwareTestImage(tsparams.FirmwareNICEntry, hardwaremanagementv1alpha1.ComponentNIC)
		addFirmwareTestImages(image)

		By("attempting to create a HardwareProfile referencing the same NIC image twice")

		name := firmwareTestName(tsparams.FirmwareTestProfile)
		profile := newFirmwareTestProfile(name, tsparams.O2IMSNamespace, image.Name, image.Name)
		err := createFirmwareTestProfile(profile, image)
		Expect(err).To(MatchError(And(ContainSubstring(tsparams.FirmwareDuplicateEntry), ContainSubstring(image.Name))),
			"Expected the webhook to reject duplicate references to %s", image.Name)

		By("listing HardwareProfiles to confirm the rejected profile is absent")
		expectFirmwareTestProfileAbsent(name, tsparams.O2IMSNamespace)
	})

	It("Reject deletion of the whole FirmwareCatalog while an entry is referenced",
		reportxml.ID("91259"), Serial, func(ctx SpecContext) {
			image := newFirmwareTestImage(tsparams.FirmwareBIOSEntry, hardwaremanagementv1alpha1.ComponentBIOS)
			otherImage := newFirmwareTestImage(tsparams.FirmwareNICEntry, hardwaremanagementv1alpha1.ComponentNIC)
			addFirmwareTestImages(image, otherImage)
			profile := newFirmwareTestProfile(
				firmwareTestName(tsparams.FirmwareTestProfile), tsparams.O2IMSNamespace, image.Name)
			Expect(createFirmwareTestProfile(profile, image)).To(Succeed(),
				"Failed to create profile referencing %s", image.Name)
			waitForFirmwareCatalogValidation(image, otherImage)

			var (
				original       *hardwaremanagementv1alpha1.FirmwareCatalog
				backup         *hardwaremanagementv1alpha1.FirmwareCatalog
				recoverCatalog bool
			)

			// Cleanup runs before the test profile and images are removed.
			DeferCleanup(func() {
				if recoverCatalog {
					restoreFirmwareCatalog(original, backup)
				}
			})

			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				catalog := requireFirmwareCatalog()
				snapshot := catalog.Definition
				Expect(snapshot.DeletionTimestamp.IsZero()).To(BeTrue(), "Expected the original catalog to be active")
				Expect(snapshot.Spec.Images).To(ContainElements(image, otherImage),
					"Expected the backup to include both test images")

				By("saving a stripped catalog backup for recovery")

				restoreCopy := firmwareCatalogRestoreCopy(snapshot)
				persistFirmwareCatalogBackup(restoreCopy)

				By("validating the backup with a server-side dry-run update")

				dryRunCopy := restoreCopy.DeepCopy()
				// Custom resource updates require a resource version, including dry-run requests.
				dryRunCopy.ResourceVersion = snapshot.ResourceVersion

				err := HubAPIClient.Update(ctx, dryRunCopy, client.DryRunAll)
				if apierrors.IsConflict(err) {
					return err
				}

				Expect(err).To(Succeed(), "Expected server-side dry-run to accept the firmware catalog backup")

				By("attempting to delete the backed-up catalog while the test profile references it")

				original, backup = snapshot, restoreCopy

				err = HubAPIClient.Delete(ctx, original, client.Preconditions{UID: &original.UID})
				// Recover after accepted or inconclusive requests. A conflict or admission rejection leaves the catalog intact.
				recoverCatalog = err == nil || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
					apierrors.ReasonForError(err) == metav1.StatusReasonUnknown

				return err
			})
			Expect(err).To(MatchError(And(ContainSubstring(tsparams.FirmwareEntryReferenced), ContainSubstring(image.Name))),
				"Expected the webhook to reject deleting the catalog while %s is referenced", image.Name)

			By("retrieving the catalog and comparing its UID and images with the backup")

			current := requireFirmwareCatalog().Definition
			Expect(current.UID).To(Equal(original.UID), "Expected the original catalog to remain present")
			Expect(current.DeletionTimestamp.IsZero()).To(BeTrue(), "Expected the original catalog to remain active")
			Expect(current.Spec.Images).To(ContainElements(original.Spec.Images),
				"Expected all backed-up catalog images to remain")
		})
})

// pullFirmwareCatalog reads the operator's singleton catalog from the hub.
func pullFirmwareCatalog() (*oran.FirmwareCatalogBuilder, error) {
	return oran.PullFirmwareCatalog(HubAPIClient, hardwaremanagementv1alpha1.FirmwareCatalogName, tsparams.O2IMSNamespace)
}

// firmwareTestName generates a unique name for a resource or catalog image owned by the test.
func firmwareTestName(prefix string) string {
	return prefix + "-" + rand.String(10)
}

// newFirmwareTestImage builds an image with a unique name and a schema-valid URL.
func newFirmwareTestImage(prefix, component string) hardwaremanagementv1alpha1.FirmwareImage {
	name := firmwareTestName(prefix)

	return hardwaremanagementv1alpha1.FirmwareImage{
		Name: name, Component: component, URL: tsparams.FirmwareURLBase + name + ".bin",
		Version: tsparams.FirmwareVersion, Vendor: "test-vendor",
	}
}

// requireFirmwareCatalog gets the singleton catalog from the hub.
func requireFirmwareCatalog() *oran.FirmwareCatalogBuilder {
	catalog, err := pullFirmwareCatalog()
	Expect(err).ToNot(HaveOccurred(), "Failed to get FirmwareCatalog %s/%s",
		tsparams.O2IMSNamespace, hardwaremanagementv1alpha1.FirmwareCatalogName)

	return catalog
}

// requireFirmwareTestImage reports an external revert if a test image has disappeared.
func requireFirmwareTestImage(
	catalog *oran.FirmwareCatalogBuilder, name string,
) hardwaremanagementv1alpha1.FirmwareImage {
	image, found := catalog.GetImage(name)
	Expect(found).To(BeTrue(), "%s: test image %s is missing", tsparams.FirmwareCatalogReverted, name)

	return image
}

// updateFirmwareCatalog retries updates against a fresh catalog when the resource version changes.
func updateFirmwareCatalog(change func(*oran.FirmwareCatalogBuilder) bool) (*oran.FirmwareCatalogBuilder, error) {
	var catalog *oran.FirmwareCatalogBuilder

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error

		catalog, err = pullFirmwareCatalog()
		if err != nil || !change(catalog) {
			return err
		}

		return writeFirmwareCatalog(context.Background(), catalog)
	})

	return catalog, err
}

// writeFirmwareCatalog keeps the edited definition's resource version so concurrent edits produce a conflict.
func writeFirmwareCatalog(ctx context.Context, catalog *oran.FirmwareCatalogBuilder) error {
	if err := catalog.GetError(); err != nil {
		return err
	}

	return HubAPIClient.Update(ctx, catalog.Definition)
}

// addFirmwareTestImages adds the catalog entries needed by a test and schedules their removal.
func addFirmwareTestImages(images ...hardwaremanagementv1alpha1.FirmwareImage) {
	By("adding dedicated test images to the firmware catalog")

	_, _, err := appendFirmwareTestImages(images...)
	Expect(err).ToNot(HaveOccurred(), "Failed to add test images %+v to the firmware catalog", images)
}

// appendFirmwareTestImages records the previous spec and schedules cleanup before attempting the update.
func appendFirmwareTestImages(images ...hardwaremanagementv1alpha1.FirmwareImage) (
	[]hardwaremanagementv1alpha1.FirmwareImage, *oran.FirmwareCatalogBuilder, error) {
	var (
		before            []hardwaremanagementv1alpha1.FirmwareImage
		cleanupRegistered bool
	)

	updated, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
		before = slices.Clone(catalog.Definition.Spec.Images)

		for _, image := range images {
			_, found := catalog.GetImage(image.Name)
			Expect(found).To(BeFalse(), "Expected test image name %s to be unused", image.Name)
			catalog.WithImage(image)
		}

		if !cleanupRegistered {
			DeferCleanup(removeFirmwareTestImages, images)

			cleanupRegistered = true
		}

		return true
	})

	return before, updated, err
}

// restoreFirmwareTestImages re-adds test images that an external controller removed from the catalog.
// ArgoCD self-heal can revert test additions on hubs where Git manages the catalog.
func restoreFirmwareTestImages(images ...hardwaremanagementv1alpha1.FirmwareImage) bool {
	if len(images) == 0 {
		return false
	}

	var restored []string

	_, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
		restored = restored[:0]

		for _, image := range images {
			if _, found := catalog.GetImage(image.Name); !found {
				catalog.WithImage(image)

				restored = append(restored, image.Name)
			}
		}

		return len(restored) > 0
	})
	Expect(err).ToNot(HaveOccurred(), "Failed to restore missing test firmware images %v", restored)

	if len(restored) > 0 {
		By(fmt.Sprintf("re-added test firmware images %v after an external catalog revert", restored))
	}

	return len(restored) > 0
}

// removeFirmwareTestImages removes only the images added by the test from the latest catalog spec.
func removeFirmwareTestImages(images []hardwaremanagementv1alpha1.FirmwareImage) {
	By("removing the images added by the test")

	_, err := updateFirmwareCatalog(func(catalog *oran.FirmwareCatalogBuilder) bool {
		changed := false

		for _, image := range images {
			if _, found := catalog.GetImage(image.Name); found {
				catalog.WithoutImage(image.Name)

				changed = true
			}
		}

		return changed
	})
	Expect(err).ToNot(HaveOccurred(), "Failed to remove test images from the firmware catalog")

	catalog := requireFirmwareCatalog()
	for _, image := range images {
		_, found := catalog.GetImage(image.Name)
		Expect(found).To(BeFalse(), "Expected test image %s to be absent after cleanup", image.Name)
	}
}

// waitForFirmwareCatalogValidation waits for validation of test images and allows one restoration if they disappear.
func waitForFirmwareCatalogValidation(images ...hardwaremanagementv1alpha1.FirmwareImage) {
	waitForFirmwareCatalogImageStatus(images, images)
}

// waitForFirmwareCatalogImageStatus checks validation status and restores only the supplied test-owned images.
func waitForFirmwareCatalogImageStatus(images, testImages []hardwaremanagementv1alpha1.FirmwareImage) {
	var restored bool

	Eventually(func(check Gomega) {
		if !restored {
			restored = restoreFirmwareTestImages(testImages...)
		}

		catalog, err := pullFirmwareCatalog()
		check.Expect(err).ToNot(HaveOccurred(), "Failed to retrieve the catalog while waiting for validation")

		for _, image := range testImages {
			if _, found := catalog.GetImage(image.Name); !found && restored {
				StopTrying(fmt.Sprintf("%s again: test image %s is missing", tsparams.FirmwareCatalogReverted, image.Name)).Now()
			}
		}

		generation := catalog.Definition.Generation
		_, err = catalog.WaitForCondition(metav1.Condition{
			Type:               string(hardwaremanagementv1alpha1.Validation),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
		}, 5*time.Second)
		check.Expect(err).ToNot(HaveOccurred(), "Expected the Validation condition to be True at generation %d", generation)

		check.Expect(catalog.Object.Status.ObservedGeneration).To(Equal(generation),
			"Expected the catalog status to observe the current generation")

		for _, image := range images {
			imageStatus, found := catalog.GetImageStatus(image.Name)
			check.Expect(found).To(BeTrue(), "Expected the catalog to report validation status for %s", image.Name)
			check.Expect(imageStatus.Valid).To(BeTrue(), "Expected image %s to be valid", image.Name)
			check.Expect(imageStatus.Reason).To(Equal(tsparams.FirmwareValidReason),
				"Expected a Valid reason for %s", image.Name)
		}
	}, firmwareReconcileTimeout, time.Second).
		Should(Succeed(), "Expected the firmware catalog controller to finish validation")
}

// newFirmwareTestProfile builds a HardwareProfile with the required BIOS section and requested image references.
func newFirmwareTestProfile(name, namespaceName string, images ...string) *oran.HardwareProfileBuilder {
	return oran.NewHardwareProfileBuilder(HubAPIClient, name, namespaceName).
		WithBiosAttributes(nil).WithFirmwareImages(images)
}

// createFirmwareTestProfile registers cleanup and retries once if admission reports a missing test-owned image.
func createFirmwareTestProfile(
	profile *oran.HardwareProfileBuilder, images ...hardwaremanagementv1alpha1.FirmwareImage,
) error {
	ctx := context.Background()

	var err error

	DeferCleanup(func() {
		if !apierrors.IsAlreadyExists(err) {
			deleteFirmwareTestObject(profile.Definition, &hardwaremanagementv1alpha1.HardwareProfile{})
		}
	})

	// Use strict creation so an existing object can never be mistaken for one owned by this test.
	err = HubAPIClient.Create(ctx, profile.Definition)
	if !firmwareProfileHasMissingTestImage(err, images) {
		return err
	}

	restoreFirmwareTestImages(images...)

	By("retrying the HardwareProfile create after admission reported a missing test image")

	err = HubAPIClient.Create(ctx, profile.Definition)
	Expect(firmwareProfileHasMissingTestImage(err, images)).To(BeFalse(),
		"%s again during HardwareProfile creation: %v", tsparams.FirmwareCatalogReverted, err)

	return err
}

// firmwareProfileHasMissingTestImage reports whether admission rejected a reference to one of the test-owned images.
func firmwareProfileHasMissingTestImage(err error, images []hardwaremanagementv1alpha1.FirmwareImage) bool {
	return err != nil && slices.ContainsFunc(images, func(image hardwaremanagementv1alpha1.FirmwareImage) bool {
		message := fmt.Sprintf("firmwareImages entry %q %s", image.Name, tsparams.FirmwareEntryNotFound)

		return strings.Contains(err.Error(), message)
	})
}

// deleteFirmwareTestObject deletes the test's uniquely named object, guarding its UID when known.
func deleteFirmwareTestObject(object, current client.Object) {
	ctx := context.Background()
	key := client.ObjectKeyFromObject(object)
	uid := object.GetUID()

	var options []client.DeleteOption
	if uid != "" {
		options = append(options, client.Preconditions{UID: &uid})
	}

	Expect(client.IgnoreNotFound(HubAPIClient.Delete(ctx, object, options...))).To(Succeed(),
		"Failed to delete test object %s", key)

	Eventually(func() error {
		err := HubAPIClient.Get(ctx, key, current)
		if err != nil {
			return client.IgnoreNotFound(err)
		}

		if uid != "" && current.GetUID() != uid {
			return nil
		}

		return fmt.Errorf("test object %s still exists with UID %s", key, current.GetUID())
	}, firmwareReconcileTimeout, time.Second).Should(Succeed(), "Expected test object %s to be gone", key)
}

// expectFirmwareTestProfileAbsent lists HardwareProfiles to verify the rejected name is absent.
func expectFirmwareTestProfileAbsent(name, namespaceName string) {
	profiles, err := oran.ListHardwareProfiles(HubAPIClient, client.InNamespace(namespaceName),
		client.MatchingFields{"metadata.name": name})
	Expect(err).ToNot(HaveOccurred(), "Failed to list HardwareProfiles in %s", namespaceName)
	Expect(profiles).To(BeEmpty(), "Expected HardwareProfile %s/%s to be absent", namespaceName, name)
}

// firmwareCatalogRestoreCopy strips server-managed fields from a typed catalog backup.
func firmwareCatalogRestoreCopy(
	catalog *hardwaremanagementv1alpha1.FirmwareCatalog,
) *hardwaremanagementv1alpha1.FirmwareCatalog {
	backup := catalog.DeepCopy()
	backup.APIVersion = hardwaremanagementv1alpha1.GroupVersion.String()
	backup.Kind = "FirmwareCatalog"
	backup.Status = hardwaremanagementv1alpha1.FirmwareCatalogStatus{}
	backup.ResourceVersion = ""
	backup.UID = ""
	backup.CreationTimestamp = metav1.Time{}
	backup.Generation = 0
	backup.ManagedFields = nil

	return backup
}

// persistFirmwareCatalogBackup keeps a YAML manifest available for manual recovery.
func persistFirmwareCatalogBackup(backup *hardwaremanagementv1alpha1.FirmwareCatalog) {
	data, err := yaml.Marshal(struct {
		metav1.TypeMeta `json:",inline"`
		Metadata        metav1.ObjectMeta                              `json:"metadata"`
		Spec            hardwaremanagementv1alpha1.FirmwareCatalogSpec `json:"spec"`
	}{TypeMeta: backup.TypeMeta, Metadata: backup.ObjectMeta, Spec: backup.Spec})
	Expect(err).ToNot(HaveOccurred(), "Failed to marshal the stripped firmware catalog backup as YAML")

	file, err := os.CreateTemp("/tmp", "firmware-catalog-backup-*.yaml")
	Expect(err).ToNot(HaveOccurred(), "Failed to create a temporary firmware catalog backup file")

	_, writeErr := file.Write(data)
	closeErr := file.Close()
	Expect(writeErr).ToNot(HaveOccurred(), "Failed to write firmware catalog backup %s", file.Name())
	Expect(closeErr).ToNot(HaveOccurred(), "Failed to close firmware catalog backup %s", file.Name())

	info, err := os.Stat(file.Name())
	Expect(err).ToNot(HaveOccurred(), "Failed to stat firmware catalog backup %s", file.Name())
	Expect(info.Size()).To(BeNumerically(">", 0), "Expected firmware catalog backup %s to be non-empty", file.Name())

	By(fmt.Sprintf("retaining the firmware catalog backup at %s", file.Name()))
}

// restoreFirmwareCatalog recovers the backup after an unexpected deletion, including when the operator recreated it.
func restoreFirmwareCatalog(original, backup *hardwaremanagementv1alpha1.FirmwareCatalog) {
	ctx := context.Background()

	var recovered bool

	Eventually(func() error {
		current, err := oran.PullFirmwareCatalog(HubAPIClient, original.Name, original.Namespace)
		if apierrors.IsNotFound(err) {
			recovered = true

			return HubAPIClient.Create(ctx, backup.DeepCopy())
		}

		if err != nil {
			return err
		}

		if !current.Definition.DeletionTimestamp.IsZero() {
			return fmt.Errorf("firmware catalog %s/%s is still terminating", original.Namespace, original.Name)
		}

		if current.Definition.UID == original.UID {
			return nil
		}

		recovered = true

		if len(current.Definition.Spec.Images) == 0 {
			current.WithImages(backup.Spec.Images...)

			return writeFirmwareCatalog(ctx, current)
		}

		changed := false

		for _, image := range original.Spec.Images {
			if _, found := current.GetImage(image.Name); !found {
				current.WithImage(image)

				changed = true
			}
		}

		if !changed {
			return nil
		}

		return writeFirmwareCatalog(ctx, current)
	}, firmwareReconcileTimeout, time.Second).Should(Succeed(), "Failed to recover the firmware catalog from its backup")

	if recovered {
		waitForFirmwareCatalogImageStatus(original.Spec.Images, nil)
	}
}
