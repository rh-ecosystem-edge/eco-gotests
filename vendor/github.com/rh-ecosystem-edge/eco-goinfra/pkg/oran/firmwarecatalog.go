package oran

import (
	"context"
	"fmt"
	"slices"

	hardwaremanagementv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common"
	commonerrors "github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common/errors"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// FirmwareCatalogBuilder holds a cluster connection and a FirmwareCatalog definition.
type FirmwareCatalogBuilder struct {
	common.EmbeddableBuilder[hardwaremanagementv1alpha1.FirmwareCatalog, *hardwaremanagementv1alpha1.FirmwareCatalog]
	common.EmbeddableCreator[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder,
		*hardwaremanagementv1alpha1.FirmwareCatalog, *FirmwareCatalogBuilder]
	common.EmbeddableDeleter[hardwaremanagementv1alpha1.FirmwareCatalog, *hardwaremanagementv1alpha1.FirmwareCatalog]
	common.EmbeddableWithOptions[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder,
		*hardwaremanagementv1alpha1.FirmwareCatalog, *FirmwareCatalogBuilder, FirmwareCatalogAdditionalOptions]
}

// FirmwareCatalogAdditionalOptions configures a FirmwareCatalogBuilder.
type FirmwareCatalogAdditionalOptions func(builder *FirmwareCatalogBuilder) (*FirmwareCatalogBuilder, error)

// AttachMixins wires the embedded mixins to this builder instance.
func (builder *FirmwareCatalogBuilder) AttachMixins() {
	builder.EmbeddableCreator.SetBase(builder)
	builder.EmbeddableDeleter.SetBase(builder)
	builder.EmbeddableWithOptions.SetBase(builder)
}

// GetGVK returns the FirmwareCatalog GVK for this builder.
func (builder *FirmwareCatalogBuilder) GetGVK() schema.GroupVersionKind {
	return hardwaremanagementv1alpha1.GroupVersion.WithKind("FirmwareCatalog")
}

// NewFirmwareCatalogBuilder creates a new FirmwareCatalogBuilder.
func NewFirmwareCatalogBuilder(apiClient *clients.Settings, name, nsname string) *FirmwareCatalogBuilder {
	return common.NewNamespacedBuilder[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder](
		apiClient, hardwaremanagementv1alpha1.AddToScheme, name, nsname)
}

// PullFirmwareCatalog fetches an existing FirmwareCatalog from the cluster by name and namespace.
func PullFirmwareCatalog(apiClient *clients.Settings, name, nsname string) (*FirmwareCatalogBuilder, error) {
	return common.PullNamespacedBuilder[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder](
		context.TODO(), apiClient, hardwaremanagementv1alpha1.AddToScheme, name, nsname)
}

// ListFirmwareCatalogs returns FirmwareCatalogs matching the supplied list options.
func ListFirmwareCatalogs(
	apiClient *clients.Settings, options ...runtimeclient.ListOption) ([]*FirmwareCatalogBuilder, error) {
	return common.List[hardwaremanagementv1alpha1.FirmwareCatalog, hardwaremanagementv1alpha1.FirmwareCatalogList, FirmwareCatalogBuilder](
		context.TODO(), apiClient, hardwaremanagementv1alpha1.AddToScheme, options...)
}

// Update applies the definition using its resource version and returns any API error directly.
func (builder *FirmwareCatalogBuilder) Update() (*FirmwareCatalogBuilder, error) {
	if err := common.Validate(builder); err != nil {
		return builder, err
	}

	resourceKey := common.NewResourceKeyFromBuilder(builder)
	klog.V(100).Infof("Updating %s", resourceKey.String())

	if err := builder.GetClient().Update(logging.WithDiscardLogger(context.TODO()), builder.Definition); err != nil {
		klog.V(100).Infof("Failed to update %s: %v", resourceKey.String(), err)

		return builder, err
	}

	builder.SetObject(builder.Definition)

	return builder, nil
}

// WithImages replaces all entries in spec.images.
func (builder *FirmwareCatalogBuilder) WithImages(images ...hardwaremanagementv1alpha1.FirmwareImage) *FirmwareCatalogBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting images on %s", common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.Images = slices.Clone(images)

	return builder
}

// WithImage appends an entry to spec.images.
func (builder *FirmwareCatalogBuilder) WithImage(image hardwaremanagementv1alpha1.FirmwareImage) *FirmwareCatalogBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Appending image %q to %s", image.Name, common.NewResourceKeyFromBuilder(builder))

	builder.Definition.Spec.Images = append(builder.Definition.Spec.Images, image)

	return builder
}

// WithoutImage removes the named entry from spec.images and records an error if the entry is missing.
func (builder *FirmwareCatalogBuilder) WithoutImage(name string) *FirmwareCatalogBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Removing image %q from %s", name, common.NewResourceKeyFromBuilder(builder))

	index := builder.imageIndex(name)
	if index >= 0 {
		builder.Definition.Spec.Images = slices.Delete(builder.Definition.Spec.Images, index, index+1)
	}

	return builder
}

// WithImageDescription changes the description of the named image and records an error if the entry is missing.
func (builder *FirmwareCatalogBuilder) WithImageDescription(name, description string) *FirmwareCatalogBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting description of image %q on %s", name, common.NewResourceKeyFromBuilder(builder))

	index := builder.imageIndex(name)
	if index >= 0 {
		builder.Definition.Spec.Images[index].Description = description
	}

	return builder
}

// GetImage returns a copy of the named entry from the builder's desired spec, if present.
func (builder *FirmwareCatalogBuilder) GetImage(name string) (hardwaremanagementv1alpha1.FirmwareImage, bool) {
	if err := common.Validate(builder); err != nil {
		return hardwaremanagementv1alpha1.FirmwareImage{}, false
	}

	for _, image := range builder.Definition.Spec.Images {
		if image.Name == name {
			return image, true
		}
	}

	return hardwaremanagementv1alpha1.FirmwareImage{}, false
}

// GetImageStatus returns the named entry from the builder's last observed status, if present.
func (builder *FirmwareCatalogBuilder) GetImageStatus(name string) (hardwaremanagementv1alpha1.ImageValidationStatus, bool) {
	if err := common.Validate(builder); err != nil || builder.Object == nil {
		return hardwaremanagementv1alpha1.ImageValidationStatus{}, false
	}

	for _, status := range builder.Object.Status.ImageStatuses {
		if status.Name == name {
			return status, true
		}
	}

	return hardwaremanagementv1alpha1.ImageValidationStatus{}, false
}

// imageIndex returns the named entry's index and records a builder error when the lookup fails.
func (builder *FirmwareCatalogBuilder) imageIndex(name string) int {
	resourceKey := common.NewResourceKeyFromBuilder(builder)
	if name == "" {
		builder.SetError(commonerrors.NewBuilderFieldEmpty(resourceKey, "image name"))

		return -1
	}

	index := slices.IndexFunc(builder.Definition.Spec.Images, func(image hardwaremanagementv1alpha1.FirmwareImage) bool {
		return image.Name == name
	})
	if index == -1 {
		builder.SetError(fmt.Errorf("image %q not found in %s", name, resourceKey))
	}

	return index
}
