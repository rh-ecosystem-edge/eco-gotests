//go:build unit_test

package mustgather

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestIsMustGatherResourceNotFound(t *testing.T) {
	t.Parallel()

	groupResource := schema.GroupResource{Group: "", Resource: "namespaces"}

	assert.False(t, isMustGatherResourceNotFound(nil))
	assert.True(t, isMustGatherResourceNotFound(k8serrors.NewNotFound(groupResource, "ns")))
	assert.True(t, isMustGatherResourceNotFound(fmt.Errorf("clusterrolebinding object foo does not exist")))
	assert.False(t, isMustGatherResourceNotFound(fmt.Errorf("failed to pull builder: %w",
		k8serrors.NewForbidden(groupResource, "ns", fmt.Errorf("denied")))))
}
