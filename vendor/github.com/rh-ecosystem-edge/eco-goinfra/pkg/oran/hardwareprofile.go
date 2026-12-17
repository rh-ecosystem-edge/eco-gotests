package oran

import (
	"context"
	"maps"
	"slices"

	hardwaremanagementv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// HardwareProfileBuilder provides a struct for the HardwareProfile resource containing
// a connection to the cluster and the HardwareProfile definition.
type HardwareProfileBuilder struct {
	common.EmbeddableBuilder[hardwaremanagementv1alpha1.HardwareProfile, *hardwaremanagementv1alpha1.HardwareProfile]
	common.EmbeddableCreator[hardwaremanagementv1alpha1.HardwareProfile, HardwareProfileBuilder,
		*hardwaremanagementv1alpha1.HardwareProfile, *HardwareProfileBuilder]
	common.EmbeddableDeleter[hardwaremanagementv1alpha1.HardwareProfile, *hardwaremanagementv1alpha1.HardwareProfile]
	common.EmbeddableWithOptions[hardwaremanagementv1alpha1.HardwareProfile, HardwareProfileBuilder,
		*hardwaremanagementv1alpha1.HardwareProfile, *HardwareProfileBuilder, HardwareProfileAdditionalOptions]
}

// HardwareProfileAdditionalOptions configures a HardwareProfileBuilder.
type HardwareProfileAdditionalOptions func(builder *HardwareProfileBuilder) (*HardwareProfileBuilder, error)

// AttachMixins wires the embedded mixins to this builder instance.
func (builder *HardwareProfileBuilder) AttachMixins() {
	builder.EmbeddableCreator.SetBase(builder)
	builder.EmbeddableDeleter.SetBase(builder)
	builder.EmbeddableWithOptions.SetBase(builder)
}

// GetGVK returns the HardwareProfile GVK for this builder.
func (builder *HardwareProfileBuilder) GetGVK() schema.GroupVersionKind {
	return hardwaremanagementv1alpha1.GroupVersion.WithKind("HardwareProfile")
}

// NewHardwareProfileBuilder creates a HardwareProfileBuilder with an empty BIOS section.
func NewHardwareProfileBuilder(apiClient *clients.Settings, name, nsname string) *HardwareProfileBuilder {
	return common.NewNamespacedBuilder[hardwaremanagementv1alpha1.HardwareProfile, HardwareProfileBuilder](
		apiClient, hardwaremanagementv1alpha1.AddToScheme, name, nsname)
}

// PullHardwareProfile fetches an existing HardwareProfile from the cluster by name and namespace.
func PullHardwareProfile(apiClient *clients.Settings, name, nsname string) (*HardwareProfileBuilder, error) {
	return common.PullNamespacedBuilder[hardwaremanagementv1alpha1.HardwareProfile, HardwareProfileBuilder](
		context.TODO(), apiClient, hardwaremanagementv1alpha1.AddToScheme, name, nsname)
}

// ListHardwareProfiles returns all HardwareProfile CRs across all namespaces.
func ListHardwareProfiles(apiClient *clients.Settings, options ...runtimeclient.ListOption) ([]*HardwareProfileBuilder, error) {
	return common.List[hardwaremanagementv1alpha1.HardwareProfile, hardwaremanagementv1alpha1.HardwareProfileList, HardwareProfileBuilder](
		context.TODO(), apiClient, hardwaremanagementv1alpha1.AddToScheme, options...)
}

// WithBiosAttributes sets the BIOS attributes for a new HardwareProfile.
func (builder *HardwareProfileBuilder) WithBiosAttributes(attributes map[string]intstr.IntOrString) *HardwareProfileBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting BIOS attributes on %s", common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.Bios.Attributes = maps.Clone(attributes)

	return builder
}

// WithFirmwareImages sets the FirmwareCatalog entry names for a new HardwareProfile.
func (builder *HardwareProfileBuilder) WithFirmwareImages(images []string) *HardwareProfileBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting firmware image references on %s", common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.FirmwareImages = slices.Clone(images)

	return builder
}

// WithBiosFirmware sets the deprecated inline BIOS firmware field for a new HardwareProfile.
func (builder *HardwareProfileBuilder) WithBiosFirmware(firmware hardwaremanagementv1alpha1.Firmware) *HardwareProfileBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting inline BIOS firmware on %s", common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.BiosFirmware = firmware //nolint:staticcheck // Supports inline firmware admission tests.

	return builder
}

// WithBmcFirmware sets the deprecated inline BMC firmware field for a new HardwareProfile.
func (builder *HardwareProfileBuilder) WithBmcFirmware(firmware hardwaremanagementv1alpha1.Firmware) *HardwareProfileBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting inline BMC firmware on %s", common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.BmcFirmware = firmware //nolint:staticcheck // Supports inline firmware admission tests.

	return builder
}

// WithNicFirmware sets the deprecated inline NIC firmware entries for a new HardwareProfile.
func (builder *HardwareProfileBuilder) WithNicFirmware(firmware []hardwaremanagementv1alpha1.Nic) *HardwareProfileBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting inline NIC firmware on %s", common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.NicFirmware = slices.Clone(firmware) //nolint:staticcheck // Supports inline firmware admission tests.

	return builder
}
