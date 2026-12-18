package oran

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	hardwaremanagementv1alpha1 "github.com/openshift-kni/oran-o2ims/api/hardwaremanagement/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common"
	commonerrors "github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common/errors"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// FirmwareCatalogBuilder holds a cluster connection and a FirmwareCatalog definition.
type FirmwareCatalogBuilder struct {
	common.EmbeddableBuilder[hardwaremanagementv1alpha1.FirmwareCatalog, *hardwaremanagementv1alpha1.FirmwareCatalog]
	common.EmbeddableCreator[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder,
		*hardwaremanagementv1alpha1.FirmwareCatalog, *FirmwareCatalogBuilder]
	common.EmbeddableDeleter[hardwaremanagementv1alpha1.FirmwareCatalog, *hardwaremanagementv1alpha1.FirmwareCatalog]
	common.EmbeddableUpdater[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder,
		*hardwaremanagementv1alpha1.FirmwareCatalog, *FirmwareCatalogBuilder]
	common.EmbeddableWithOptions[hardwaremanagementv1alpha1.FirmwareCatalog, FirmwareCatalogBuilder,
		*hardwaremanagementv1alpha1.FirmwareCatalog, *FirmwareCatalogBuilder, FirmwareCatalogAdditionalOptions]
}

// FirmwareCatalogAdditionalOptions configures a FirmwareCatalogBuilder.
type FirmwareCatalogAdditionalOptions func(builder *FirmwareCatalogBuilder) (*FirmwareCatalogBuilder, error)

// AttachMixins wires the embedded mixins to this builder instance.
func (builder *FirmwareCatalogBuilder) AttachMixins() {
	builder.EmbeddableCreator.SetBase(builder)
	builder.EmbeddableDeleter.SetBase(builder)
	builder.EmbeddableUpdater.SetBase(builder)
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
	return builder.withImageField(name, "description", func(image *hardwaremanagementv1alpha1.FirmwareImage) {
		image.Description = description
	})
}

// WithImageURL changes the URL of the named image and records an error if the entry is missing.
func (builder *FirmwareCatalogBuilder) WithImageURL(name, url string) *FirmwareCatalogBuilder {
	return builder.withImageField(name, "URL", func(image *hardwaremanagementv1alpha1.FirmwareImage) {
		image.URL = url
	})
}

// WithImageVersion changes the version of the named image and records an error if the entry is missing.
func (builder *FirmwareCatalogBuilder) WithImageVersion(name, version string) *FirmwareCatalogBuilder {
	return builder.withImageField(name, "version", func(image *hardwaremanagementv1alpha1.FirmwareImage) {
		image.Version = version
	})
}

// WithImageComponent changes the component of the named image and records an error if the entry is missing.
func (builder *FirmwareCatalogBuilder) WithImageComponent(name, component string) *FirmwareCatalogBuilder {
	return builder.withImageField(name, "component", func(image *hardwaremanagementv1alpha1.FirmwareImage) {
		image.Component = component
	})
}

// WithImageVendor changes the vendor of the named image and records an error if the entry is missing.
func (builder *FirmwareCatalogBuilder) WithImageVendor(name, vendor string) *FirmwareCatalogBuilder {
	return builder.withImageField(name, "vendor", func(image *hardwaremanagementv1alpha1.FirmwareImage) {
		image.Vendor = vendor
	})
}

// withImageField applies a field change to a named image on a valid builder.
func (builder *FirmwareCatalogBuilder) withImageField(
	name, field string, modify func(*hardwaremanagementv1alpha1.FirmwareImage)) *FirmwareCatalogBuilder {
	if err := common.Validate(builder); err != nil {
		return builder
	}

	klog.V(100).Infof("Setting %s of image %q on %s", field, name, common.NewResourceKeyFromBuilder(builder))

	index := builder.imageIndex(name)
	if index >= 0 {
		modify(&builder.Definition.Spec.Images[index])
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
// WaitForCondition and Exists refresh the builder's object. Get returns a fresh object for direct inspection.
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

// WaitForCondition refreshes the builder while waiting for a matching status condition. Type, Status, Reason,
// and ObservedGeneration match exactly when set. Message matches by substring when set.
func (builder *FirmwareCatalogBuilder) WaitForCondition(
	expected metav1.Condition, timeout time.Duration) (*FirmwareCatalogBuilder, error) {
	if err := common.Validate(builder); err != nil {
		return nil, err
	}

	resourceKey := common.NewResourceKeyFromBuilder(builder)
	klog.V(100).Infof("Waiting up to %s until %s has condition %v", timeout, resourceKey, expected)

	object, err := builder.Get()
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("cannot wait for non-existent FirmwareCatalog: %w", err)
		}

		return nil, err
	}

	builder.Object = object

	err = wait.PollUntilContextTimeout(context.TODO(), 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		object, err := common.Get(ctx, builder)
		if err != nil {
			klog.V(100).Infof("Failed to get %s while waiting for condition: %v", resourceKey, err)

			return false, nil
		}

		builder.Object = object
		builder.Definition = object

		return slices.ContainsFunc(object.Status.Conditions, func(condition metav1.Condition) bool {
			return (expected.Type == "" || condition.Type == expected.Type) &&
				(expected.Status == "" || condition.Status == expected.Status) &&
				(expected.Reason == "" || condition.Reason == expected.Reason) &&
				(expected.ObservedGeneration == 0 || condition.ObservedGeneration == expected.ObservedGeneration) &&
				strings.Contains(condition.Message, expected.Message)
		}), nil
	})
	if err != nil {
		return nil, err
	}

	return builder, nil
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
