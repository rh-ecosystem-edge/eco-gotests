package sriovdra

import (
	"context"

	drav1 "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/sriovdra/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common"
	commonerrors "github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common/errors"
	commonkey "github.com/rh-ecosystem-edge/eco-goinfra/pkg/internal/common/key"
	"k8s.io/apimachinery/pkg/runtime/schema"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// DeviceAttributesBuilder provides read access to operator-managed DeviceAttributes resources.
type DeviceAttributesBuilder struct {
	common.EmbeddableBuilder[drav1.DeviceAttributes, *drav1.DeviceAttributes]
}

// GetGVK returns the DeviceAttributes resource's group, version and kind.
func (builder *DeviceAttributesBuilder) GetGVK() schema.GroupVersionKind {
	return drav1.SchemeGroupVersion.WithKind("DeviceAttributes")
}

// PullDeviceAttributes fetches an existing DeviceAttributes by name and namespace.
func PullDeviceAttributes(
	ctx context.Context, apiClient *clients.Settings, name, namespace string) (*DeviceAttributesBuilder, error) {
	return common.PullNamespacedBuilder[drav1.DeviceAttributes, DeviceAttributesBuilder](
		ctx, apiClient, drav1.AddToScheme, name, namespace)
}

// ListDeviceAttributes returns matching DeviceAttributes resources in the specified namespace.
func ListDeviceAttributes(
	ctx context.Context,
	apiClient *clients.Settings,
	namespace string,
	options ...runtimeclient.ListOption) ([]*DeviceAttributesBuilder, error) {
	if namespace == "" {
		return nil, commonerrors.NewBuilderFieldEmpty(
			commonkey.NewResourceKey("DeviceAttributes", "", ""), commonerrors.BuilderFieldNamespace)
	}

	allOptions := append(append([]runtimeclient.ListOption{}, options...), runtimeclient.InNamespace(namespace))

	return common.List[drav1.DeviceAttributes, drav1.DeviceAttributesList, DeviceAttributesBuilder](
		ctx, apiClient, drav1.AddToScheme, allOptions...)
}

// GetWithContext fetches the current resource using the caller's cancellation and deadline.
// Callers may poll this method with a bounded context to wait for reconciliation.
func (builder *DeviceAttributesBuilder) GetWithContext(ctx context.Context) (*drav1.DeviceAttributes, error) {
	return common.Get(ctx, builder)
}
