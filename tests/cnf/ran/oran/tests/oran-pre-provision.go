package tests

import (
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	provisioningv1alpha1 "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/oran"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/internal/raninittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/auth"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/helper"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/oran/internal/tsparams"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("ORAN Pre-provision Tests", Label(tsparams.LabelPreProvision), func() {
	var o2imsAPIClient runtimeclient.Client

	BeforeEach(func() {
		var err error

		By("creating the O2IMS API client")

		clientBuilder, err := auth.NewClientBuilderForConfig(RANConfig)
		Expect(err).ToNot(HaveOccurred(), "Failed to create the O2IMS API client builder")

		o2imsAPIClient, err = clientBuilder.BuildProvisioning()
		Expect(err).ToNot(HaveOccurred(), "Failed to create the O2IMS API client")
	})

	// 77392 - Apply a ProvisioningRequest referencing an invalid ClusterTemplate
	It("fails to create ProvisioningRequest with invalid ClusterTemplate", reportxml.ID("77392"), func() {
		By("attempting to create a ProvisioningRequest")

		prBuilder, err := helper.NewProvisioningRequest(o2imsAPIClient, tsparams.TemplateInvalid)
		Expect(err).ToNot(HaveOccurred(), "Failed to build ProvisioningRequest")

		_, err = prBuilder.Create()
		Expect(err).To(HaveOccurred(), "Creating a ProvisioningRequest with an invalid ClusterTemplate should fail")
	})

	// 78245 - ClusterTemplate validation fails when hardware provisioning cannot be defined. This applies to SNO and
	// MNO: a valid template must provide hwMgmtDefaults.nodeGroupData or expose hwMgmtParameters in its schema.
	It("fails ClusterTemplate validation when hardware provisioning cannot be defined",
		reportxml.ID("78245"), func() {
			clusterTemplateBaseName, err := helper.GetClusterTemplateName()
			Expect(err).ToNot(HaveOccurred(), "Failed to resolve ClusterTemplate name")

			clusterTemplateNamespace, err := helper.GetClusterTemplateNamespace()
			Expect(err).ToNot(HaveOccurred(), "Failed to resolve ClusterTemplate namespace")

			clusterTemplateName := fmt.Sprintf("%s.%s-%s",
				clusterTemplateBaseName, RANConfig.ClusterTemplateAffix, tsparams.TemplateUndefinedHwProvisioning)

			By("pulling the ClusterTemplate that defines neither hwMgmtDefaults.nodeGroupData nor hwMgmtParameters")

			clusterTemplate, err := oran.PullClusterTemplate(HubAPIClient, clusterTemplateName, clusterTemplateNamespace)
			Expect(err).ToNot(HaveOccurred(),
				"Failed to pull ClusterTemplate %s/%s", clusterTemplateNamespace, clusterTemplateName)

			By("verifying the ClusterTemplate omits both hardware-provisioning paths")
			Expect(clusterTemplate.Definition.Spec.TemplateDefaults.HwMgmtDefaults.NodeGroupData).To(BeEmpty(),
				"ClusterTemplate should not define hwMgmtDefaults.nodeGroupData")
			Expect(schemaDefinesHwMgmtParameters(clusterTemplate.Definition.Spec.TemplateParameterSchema.Raw)).To(BeFalse(),
				"ClusterTemplate should not expose hwMgmtParameters in templateParameterSchema")

			By("waiting for ClusterTemplate validation to fail because hardware provisioning cannot be defined")

			_, err = clusterTemplate.WaitForCondition(tsparams.CTUndefinedHwProvisioningCondition, time.Minute)
			Expect(err).ToNot(HaveOccurred(),
				"Failed to verify ClusterTemplate validation failed because hardware provisioning cannot be defined")
		})

	When("a ProvisioningRequest is created", func() {
		AfterEach(func() {
			By("deleting the ProvisioningRequest if it exists")

			prBuilder, err := oran.PullPR(o2imsAPIClient, tsparams.TestPRName)
			if err == nil {
				err := prBuilder.DeleteAndWait(10 * time.Minute)
				Expect(err).ToNot(HaveOccurred(), "Failed to delete the ProvisioningRequest")
			}
		})

		// 83880 - Failed provisioning due to no hardware matching resource selector
		It("fails when no hardware matches resource selector", reportxml.ID("83880"), func() {
			By("creating a ProvisioningRequest with non-matching resource selector")

			prBuilder, err := helper.NewProvisioningRequest(o2imsAPIClient, tsparams.TemplateNoHardwareMatch)
			Expect(err).ToNot(HaveOccurred(), "Failed to build ProvisioningRequest")

			_, err = prBuilder.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create ProvisioningRequest with non-matching resource selector")

			By("waiting for ProvisioningRequest to fail due to no matching hardware")

			err = prBuilder.WaitForPhaseAfter(provisioningv1alpha1.StateFailed, time.Time{}, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for ProvisioningRequest to fail due to no matching hardware")

			By("verifying failure reason indicates no suitable hardware found")

			currentPR, err := oran.PullPR(o2imsAPIClient, tsparams.TestPRName)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ProvisioningRequest status")
			Expect(currentPR.Definition.Status.ProvisioningStatus.ProvisioningPhase).
				To(Equal(provisioningv1alpha1.StateFailed))
			Expect(currentPR.Definition.Status.ProvisioningStatus.ProvisioningDetails).
				To(ContainSubstring(tsparams.PRNoHardwareMatchDetailsSubstring),
					"Expected provisioning details to report no matching free hardware")
		})

		// 83881 - Failed provisioning due to missing boot interface label
		It("fails when boot interface label is missing", reportxml.ID("83881"), func() {
			By("creating a ProvisioningRequest with missing boot interface label")

			prBuilder, err := helper.NewProvisioningRequest(o2imsAPIClient, tsparams.TemplateMissingBootInterface)
			Expect(err).ToNot(HaveOccurred(), "Failed to build ProvisioningRequest")

			_, err = prBuilder.Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create ProvisioningRequest with missing boot interface label")

			By("waiting for ProvisioningRequest to fail due to missing boot interface")

			err = prBuilder.WaitForPhaseAfter(provisioningv1alpha1.StateFailed, time.Time{}, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Failed to wait for ProvisioningRequest to fail due to missing boot interface")

			By("verifying failure reason indicates missing boot interface label")

			currentPR, err := oran.PullPR(o2imsAPIClient, tsparams.TestPRName)
			Expect(err).ToNot(HaveOccurred(), "Failed to get ProvisioningRequest status")
			Expect(currentPR.Definition.Status.ProvisioningStatus.ProvisioningPhase).
				To(Equal(provisioningv1alpha1.StateFailed))
			Expect(currentPR.Definition.Status.ProvisioningStatus.ProvisioningDetails).
				To(ContainSubstring(tsparams.PRMissingBootInterfaceDetailsSubstring),
					"Expected provisioning details to report a missing boot interface MAC assignment")
		})

		// 83882 - Failed provisioning due to nonexistent hardware profile
		It("fails when hardware profile does not exist", reportxml.ID("83882"), func() {
			By("attempting to create a ProvisioningRequest with nonexistent hardware profile")

			prBuilder, err := helper.NewProvisioningRequest(o2imsAPIClient, tsparams.TemplateNonexistentHWProfile)
			Expect(err).ToNot(HaveOccurred(), "Failed to build ProvisioningRequest")

			_, err = prBuilder.Create()
			Expect(err).To(HaveOccurred(),
				"Creating a ProvisioningRequest with a nonexistent hardware profile should be rejected by the admission webhook")
			Expect(err.Error()).To(ContainSubstring("does not exist"),
				"Admission webhook error should indicate the hardware profile does not exist")
		})
	})
})

// schemaDefinesHwMgmtParameters reports whether the template schema exposes hwMgmtParameters.
func schemaDefinesHwMgmtParameters(rawSchema []byte) bool {
	var templateSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}

	if err := json.Unmarshal(rawSchema, &templateSchema); err != nil {
		return false
	}

	_, defined := templateSchema.Properties["hwMgmtParameters"]

	return defined
}
