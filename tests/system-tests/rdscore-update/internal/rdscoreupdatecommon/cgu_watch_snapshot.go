package rdscoreupdatecommon

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// listCGUWatchSnapshot returns the named CGU and the resource version of its collection snapshot.
func listCGUWatchSnapshot(
	ctx context.Context, resource dynamic.ResourceInterface, name string) (*unstructured.Unstructured, string, error) {
	list, err := resource.List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", name).String(),
	})
	if err != nil {
		return nil, "", err
	}

	if list == nil {
		return nil, "", fmt.Errorf("CGU list for %q returned no collection", name)
	}

	if len(list.Items) == 0 {
		resourceType := schema.GroupResource{Group: "ran.openshift.io", Resource: "clustergroupupgrades"}

		return nil, "", apierrors.NewNotFound(resourceType, name)
	}

	if len(list.Items) != 1 || list.Items[0].GetName() != name {
		return nil, "", fmt.Errorf("CGU list for %q returned an unexpected selection", name)
	}

	if list.GetResourceVersion() == "" {
		return nil, "", fmt.Errorf("CGU list for %q did not provide a collection resource version", name)
	}

	return list.Items[0].DeepCopy(), list.GetResourceVersion(), nil
}

// cguWatchEventError decodes typed and unstructured watch status objects without logging arbitrary objects.
func cguWatchEventError(object runtime.Object) error {
	if object == nil {
		return errors.New("watch error event has no status object")
	}

	err := apierrors.FromObject(object)

	var unexpected *apierrors.UnexpectedObjectError
	if errors.As(err, &unexpected) {
		return fmt.Errorf("watch error event has unexpected object type %T", object)
	}

	return err
}

// describeCGUWatchError includes the Kubernetes status when available.
func describeCGUWatchError(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		value := status.Status()

		return fmt.Sprintf("code=%d reason=%s message=%q", value.Code, value.Reason, value.Message)
	}

	return err.Error()
}
