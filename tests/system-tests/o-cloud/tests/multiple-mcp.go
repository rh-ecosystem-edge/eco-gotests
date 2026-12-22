package o_cloud_system_test

import (
	. "github.com/onsi/ginkgo/v2"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudcommon"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudparams"
)

var _ = Describe("O-Cloud multiple MachineConfigPools", Serial, Label(ocloudparams.Label, "multiple-mcp"), func() {
	It("verifies request membership and completion across worker pools", ocloudcommon.VerifyMultipleMCPs)
})
