package rds_core_system_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterlogging"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/deployment"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/namespace"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/olm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/rbac"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/secret"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/service"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/storage"

	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreinittools"
	tsparams "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/rdscoreparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Loki Log Storage", Ordered, Label(tsparams.LabelLokiLogStorage), ContinueOnFailure, func() {
	// TC1: Loki Operator Installation Verification (AC #4)
	Context("Operator Installation", Label("install"), func() {
		It("Verifies Loki Operator namespace exists", reportxml.ID("91362"), func() {
			lokiNs := namespace.NewBuilder(APIClient, tsparams.LokiOperatorNamespace)
			Expect(lokiNs.Exists()).To(BeTrue(),
				fmt.Sprintf("namespace %s does not exist", tsparams.LokiOperatorNamespace))
		})

		It("Verifies Loki Operator deployment is available", reportxml.ID("91363"), func() {
			lokiDeploy, err := deployment.Pull(APIClient,
				tsparams.LokiOperatorDeploymentName, tsparams.LokiOperatorNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull Loki Operator deployment %s in namespace %s: %v",
					tsparams.LokiOperatorDeploymentName, tsparams.LokiOperatorNamespace, err))
			Expect(lokiDeploy.IsReady(2*time.Minute)).To(BeTrue(),
				fmt.Sprintf("Loki Operator deployment %s is not ready",
					tsparams.LokiOperatorDeploymentName))
		})

		It("Verifies Loki Operator subscription exists with correct source",
			reportxml.ID("91364"), func() {
				sub, err := olm.PullSubscription(APIClient,
					tsparams.LokiOperatorSubscriptionName, tsparams.LokiOperatorNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull subscription %s: %v",
						tsparams.LokiOperatorSubscriptionName, err))
				Expect(sub.Object.Spec.CatalogSource).To(Equal(tsparams.DisconnectedCatalogSource),
					fmt.Sprintf("subscription catalog source is %s, expected %s",
						sub.Object.Spec.CatalogSource, tsparams.DisconnectedCatalogSource))
				Expect(sub.Object.Spec.Channel).To(Equal(tsparams.LokiOperatorChannel),
					fmt.Sprintf("subscription channel is %s, expected %s",
						sub.Object.Spec.Channel, tsparams.LokiOperatorChannel))
			})

		It("Verifies Loki Operator CSV is in Succeeded phase", reportxml.ID("91365"), func() {
			sub, err := olm.PullSubscription(APIClient,
				tsparams.LokiOperatorSubscriptionName, tsparams.LokiOperatorNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull subscription %s: %v",
					tsparams.LokiOperatorSubscriptionName, err))

			csvName := sub.Object.Status.InstalledCSV
			Expect(csvName).ToNot(BeEmpty(), "no installed CSV found on subscription")

			csv, err := olm.PullClusterServiceVersion(APIClient, csvName, tsparams.LokiOperatorNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull CSV %s: %v", csvName, err))
			Expect(string(csv.Object.Status.Phase)).To(Equal("Succeeded"),
				fmt.Sprintf("CSV %s phase is %s, expected Succeeded",
					csvName, csv.Object.Status.Phase))
		})

		It("Verifies logging namespace exists", reportxml.ID("91366"), func() {
			loggingNs := namespace.NewBuilder(APIClient, tsparams.LoggingNamespace)
			Expect(loggingNs.Exists()).To(BeTrue(),
				fmt.Sprintf("namespace %s does not exist", tsparams.LoggingNamespace))
		})
	})

	// TC2: LokiStack Deployment and Readiness (AC #4)
	Context("LokiStack Readiness", Label("lokistack"), func() {
		It("Verifies LokiStack instance exists and is ready", reportxml.ID("91368"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s in namespace %s: %v",
					tsparams.LokiStackName, tsparams.LoggingNamespace, err))
			Expect(lokiStack.IsReady(5*time.Minute)).To(BeTrue(),
				fmt.Sprintf("LokiStack %s is not in Ready state", tsparams.LokiStackName))
		})

		It("Verifies LokiStack size is 1x.extra-small", reportxml.ID("91369"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(string(lokiStack.Object.Spec.Size)).To(Equal(tsparams.LokiStackSizeExtraSmall),
				fmt.Sprintf("LokiStack size is %s, expected %s",
					lokiStack.Object.Spec.Size, tsparams.LokiStackSizeExtraSmall))
		})

		It("Verifies all LokiStack component deployments are ready", reportxml.ID("91370"), func() {
			for _, deployName := range tsparams.LokiStackDeploymentNames {
				By(fmt.Sprintf("Checking deployment %s", deployName))

				lokiDeploy, err := deployment.Pull(APIClient, deployName, tsparams.LoggingNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull deployment %s in namespace %s: %v",
						deployName, tsparams.LoggingNamespace, err))
				Expect(lokiDeploy.IsReady(2*time.Minute)).To(BeTrue(),
					fmt.Sprintf("deployment %s is not ready", deployName))
			}
		})

		It("Verifies LokiStack tenants mode is openshift-logging", reportxml.ID("91371"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(lokiStack.Object.Spec.Tenants).ToNot(BeNil(), "LokiStack tenants spec is nil")
			Expect(string(lokiStack.Object.Spec.Tenants.Mode)).To(Equal("openshift-logging"),
				"LokiStack tenants mode is not openshift-logging")
		})
	})

	// TC3: Storage Configuration (AC #1, #4)
	Context("Storage Configuration", Label("storage"), func() {
		It("Verifies S3 credentials secret exists with required keys", reportxml.ID("91375"), func() {
			lokiSecret, err := secret.Pull(APIClient,
				tsparams.LokiSecretName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull secret %s in namespace %s: %v",
					tsparams.LokiSecretName, tsparams.LoggingNamespace, err))

			requiredKeys := []string{"access_key_id", "access_key_secret", "bucketnames", "endpoint", "region"}
			for _, key := range requiredKeys {
				_, hasKey := lokiSecret.Object.Data[key]
				Expect(hasKey).To(BeTrue(),
					fmt.Sprintf("secret %s is missing required key %s",
						tsparams.LokiSecretName, key))
			}
		})

		It("Verifies LokiStack storage type is S3", reportxml.ID("91376"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(string(lokiStack.Object.Spec.Storage.Secret.Type)).To(Equal("s3"),
				"LokiStack storage secret type is not s3")
			Expect(lokiStack.Object.Spec.Storage.Secret.Name).To(Equal(tsparams.LokiSecretName),
				fmt.Sprintf("LokiStack storage secret name is %s, expected %s",
					lokiStack.Object.Spec.Storage.Secret.Name, tsparams.LokiSecretName))
		})

		It("Verifies LokiStack has a storage class configured", reportxml.ID("91377"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(lokiStack.Object.Spec.StorageClassName).To(Equal(tsparams.LokiStorageClassName),
				"LokiStack storageClassName does not match the OCP 5.0 Core reference")
		})

		It("Verifies PVCs exist and are bound in logging namespace", reportxml.ID("91378"), func() {
			pvcList, err := storage.ListPVC(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/instance=logging-loki",
			})
			Expect(err).ToNot(HaveOccurred(), "failed to list Loki PVCs")
			Expect(len(pvcList)).To(BeNumerically(">", 0),
				"no Loki PVCs found in logging namespace")

			for _, pvc := range pvcList {
				Expect(pvc.Object.Status.Phase).To(Equal(corev1.ClaimBound),
					fmt.Sprintf("PVC %s is not bound", pvc.Object.Name))
			}
		})
	})

	// TC5: Log Forwarding Configuration (AC #3)
	Context("Log Forwarding", Label("forwarding"), func() {
		verifyWriterBinding := func(bindingName, roleName string) {
			binding, err := rbac.PullClusterRoleBinding(APIClient, bindingName)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull Loki collector writer binding %s: %v", bindingName, err))
			Expect(binding.Object.RoleRef.Kind).To(Equal("ClusterRole"))
			Expect(binding.Object.RoleRef.Name).To(Equal(roleName))

			collectorSubjectFound := false

			for _, subject := range binding.Object.Subjects {
				if subject.Kind == "ServiceAccount" && subject.Name == "collector" &&
					subject.Namespace == tsparams.LoggingNamespace {
					collectorSubjectFound = true

					break
				}
			}

			Expect(collectorSubjectFound).To(BeTrue(),
				fmt.Sprintf("writer binding %s does not authorize the collector service account", bindingName))
		}

		It("Verifies collector can write audit logs to Loki", reportxml.ID("91383"), func() {
			verifyWriterBinding("logcollector-loki-audit-writer-binding", "cluster-logging-write-audit-logs")
		})

		It("Verifies collector can write infrastructure logs to Loki", reportxml.ID("91384"), func() {
			verifyWriterBinding("logcollector-loki-infrastructure-writer-binding",
				"cluster-logging-write-infrastructure-logs")
		})

		It("Verifies audit and infrastructure logs retain both local Loki and external Kafka outputs",
			reportxml.ID("91385"), func() {
				clf, err := clusterlogging.PullClusterLogForwarder(APIClient,
					tsparams.CLFName, tsparams.LoggingNamespace)
				Expect(err).ToNot(HaveOccurred(), "failed to pull the Core ClusterLogForwarder")

				localOutputFound := false
				kafkaOutputFound := false

				for _, output := range clf.Object.Spec.Outputs {
					if output.Name == "loki-local" && output.Type == "lokiStack" {
						localOutputFound = true
					}

					if output.Name == "kafka-open" && output.Type == "kafka" {
						kafkaOutputFound = true
					}
				}

				Expect(localOutputFound).To(BeTrue(), "local Loki output is missing")
				Expect(kafkaOutputFound).To(BeTrue(), "external Kafka output is missing")

				localPipelineFound := false
				externalPipelineFound := false

				for _, pipeline := range clf.Object.Spec.Pipelines {
					if pipeline.Name == "infra-audit-to-local-loki" {
						Expect(pipeline.InputRefs).To(ContainElements("audit", "infrastructure"))
						Expect(pipeline.OutputRefs).To(ContainElement("loki-local"))

						localPipelineFound = true
					}

					if pipeline.Name == "infra-audit-to-external" {
						Expect(pipeline.InputRefs).To(ContainElements("audit", "infrastructure"))
						Expect(pipeline.OutputRefs).To(ContainElement("kafka-open"))

						externalPipelineFound = true
					}
				}

				Expect(localPipelineFound).To(BeTrue(), "local audit/infrastructure pipeline is missing")
				Expect(externalPipelineFound).To(BeTrue(), "external audit/infrastructure pipeline is missing")
			})

		It("Verifies ClusterLogForwarder exists", reportxml.ID("91386"), func() {
			clf, err := clusterlogging.PullClusterLogForwarder(APIClient,
				tsparams.CLFName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull ClusterLogForwarder %s in namespace %s: %v",
					tsparams.CLFName, tsparams.LoggingNamespace, err))
			Expect(clf.Object).ToNot(BeNil(), "ClusterLogForwarder object is nil")
		})

		It("Verifies ClusterLogForwarder has LokiStack output configured",
			reportxml.ID("91387"), func() {
				clf, err := clusterlogging.PullClusterLogForwarder(APIClient,
					tsparams.CLFName, tsparams.LoggingNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull ClusterLogForwarder %s: %v",
						tsparams.CLFName, err))

				hasLokiOutput := false

				for _, output := range clf.Object.Spec.Outputs {
					if output.Type == "lokiStack" {
						hasLokiOutput = true

						break
					}
				}

				Expect(hasLokiOutput).To(BeTrue(),
					"ClusterLogForwarder does not have a lokiStack output configured")
			})

		It("Verifies ClusterLogForwarder forwards infrastructure logs",
			reportxml.ID("91388"), func() {
				clf, err := clusterlogging.PullClusterLogForwarder(APIClient,
					tsparams.CLFName, tsparams.LoggingNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull ClusterLogForwarder %s: %v",
						tsparams.CLFName, err))

				hasInfraInput := false

				for _, pipeline := range clf.Object.Spec.Pipelines {
					for _, inputRef := range pipeline.InputRefs {
						if inputRef == "infrastructure" {
							hasInfraInput = true

							break
						}
					}
				}

				Expect(hasInfraInput).To(BeTrue(),
					"ClusterLogForwarder does not forward infrastructure logs")
			})

		It("Verifies ClusterLogForwarder forwards audit logs",
			reportxml.ID("91389"), func() {
				clf, err := clusterlogging.PullClusterLogForwarder(APIClient,
					tsparams.CLFName, tsparams.LoggingNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull ClusterLogForwarder %s: %v",
						tsparams.CLFName, err))

				hasAuditInput := false

				for _, pipeline := range clf.Object.Spec.Pipelines {
					for _, inputRef := range pipeline.InputRefs {
						if inputRef == "audit" {
							hasAuditInput = true

							break
						}
					}
				}

				Expect(hasAuditInput).To(BeTrue(),
					"ClusterLogForwarder does not forward audit logs")
			})

		It("Verifies collector pods are running", reportxml.ID("91390"), func() {
			collectorPods, err := pod.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/component=collector",
			})
			Expect(err).ToNot(HaveOccurred(), "failed to list collector pods")
			Expect(len(collectorPods)).To(BeNumerically(">", 0),
				"no collector pods found in logging namespace")

			for _, collectorPod := range collectorPods {
				Expect(collectorPod.Object.Status.Phase).To(Equal(corev1.PodRunning),
					fmt.Sprintf("collector pod %s is not running (phase: %s)",
						collectorPod.Object.Name, collectorPod.Object.Status.Phase))
			}
		})
	})

	// TC6: Retention Configuration (AC #1, #2)
	Context("Retention Configuration", Label("retention"), func() {
		It("Verifies LokiStack has retention configured", reportxml.ID("91394"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(lokiStack.Object.Spec.Limits).ToNot(BeNil(),
				"LokiStack limits spec is nil")
			Expect(lokiStack.Object.Spec.Limits.Global).ToNot(BeNil(),
				"LokiStack global limits are nil")
			Expect(lokiStack.Object.Spec.Limits.Global.Retention).ToNot(BeNil(),
				"LokiStack global retention is nil")
		})

		It("Verifies default retention period is 5 days", reportxml.ID("91395"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(lokiStack.Object.Spec.Limits.Global.Retention.Days).
				To(Equal(tsparams.DefaultRetentionDays),
					fmt.Sprintf("retention days is %d, expected %d",
						lokiStack.Object.Spec.Limits.Global.Retention.Days,
						tsparams.DefaultRetentionDays))
		})
	})

	// TC7: Disconnected Environment Operation (AC #7)
	Context("Disconnected Environment", Label("disconnected"), func() {
		It("Verifies Loki Operator images are from internal registry",
			reportxml.ID("91398"), func() {
				lokiPods, err := pod.List(APIClient, tsparams.LokiOperatorNamespace, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/name=loki-operator",
				})
				Expect(err).ToNot(HaveOccurred(), "failed to list Loki Operator pods")
				Expect(len(lokiPods)).To(BeNumerically(">", 0),
					"no Loki Operator pods found")

				verifyPodImagesUseInternalRegistry(lokiPods, configuredInternalRegistryHostname())
			})

		It("Verifies LokiStack component images are from internal registry",
			reportxml.ID("91399"), func() {
				lokiPods, err := pod.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/instance=logging-loki",
				})
				Expect(err).ToNot(HaveOccurred(), "failed to list LokiStack pods")
				Expect(len(lokiPods)).To(BeNumerically(">", 0),
					"no LokiStack pods found")

				verifyPodImagesUseInternalRegistry(lokiPods, configuredInternalRegistryHostname())
			})

		It("Verifies subscription source is disconnected catalog",
			reportxml.ID("91400"), func() {
				sub, err := olm.PullSubscription(APIClient,
					tsparams.LokiOperatorSubscriptionName, tsparams.LokiOperatorNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull subscription %s: %v",
						tsparams.LokiOperatorSubscriptionName, err))
				Expect(sub.Object.Spec.CatalogSource).To(Equal(tsparams.DisconnectedCatalogSource),
					fmt.Sprintf("subscription catalog source is %s, expected %s",
						sub.Object.Spec.CatalogSource, tsparams.DisconnectedCatalogSource))
			})

		It("Verifies no image pull errors on Loki pods", reportxml.ID("91401"), func() {
			lokiPods, err := pod.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/instance=logging-loki",
			})
			Expect(err).ToNot(HaveOccurred(), "failed to list LokiStack pods")

			for _, lokiPod := range lokiPods {
				for _, containerStatus := range lokiPod.Object.Status.ContainerStatuses {
					if containerStatus.State.Waiting != nil {
						Expect(containerStatus.State.Waiting.Reason).ToNot(
							BeElementOf("ErrImagePull", "ImagePullBackOff"),
							fmt.Sprintf("pod %s container %s has image pull error: %s",
								lokiPod.Object.Name, containerStatus.Name,
								containerStatus.State.Waiting.Reason))
					}
				}
			}
		})
	})

	// TC8: Dual-Stack / IPv6 Accessibility (AC #8)
	Context("IPv6 Accessibility", Label("ipv6"), func() {
		It("Verifies Loki gateway service exists", reportxml.ID("91404"), func() {
			svcList, err := service.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/instance=logging-loki,app.kubernetes.io/component=lokistack-gateway",
			})
			Expect(err).ToNot(HaveOccurred(), "failed to list Loki gateway services")
			Expect(len(svcList)).To(BeNumerically(">", 0),
				"no Loki gateway service found")
		})

		It("Verifies Loki services have dual-stack configuration", reportxml.ID("91405"), func() {
			svcList, err := service.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/instance=logging-loki,app.kubernetes.io/component=lokistack-gateway",
			})
			Expect(err).ToNot(HaveOccurred(), "failed to list Loki gateway services")

			hasIPv6 := false

			for _, svc := range svcList {
				for _, family := range svc.Object.Spec.IPFamilies {
					if family == corev1.IPv6Protocol {
						hasIPv6 = true

						break
					}
				}
			}

			Expect(hasIPv6).To(BeTrue(), "no Loki service has an IPv6 ClusterIP")
		})
	})

	// TC11: Resource Verification (AC #5)
	Context("Resource Configuration", Label("resources"), func() {
		It("Verifies LokiStack pods are running on expected nodes",
			reportxml.ID("91412"), func() {
				lokiPods, err := pod.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/instance=logging-loki",
				})
				Expect(err).ToNot(HaveOccurred(), "failed to list LokiStack pods")
				Expect(len(lokiPods)).To(BeNumerically(">", 0),
					"no LokiStack pods found")

				for _, lokiPod := range lokiPods {
					Expect(lokiPod.Object.Spec.NodeName).ToNot(BeEmpty(),
						fmt.Sprintf("pod %s is not scheduled to a node",
							lokiPod.Object.Name))
				}
			})

		It("Verifies LokiStack pods have resource requests set",
			reportxml.ID("91413"), func() {
				lokiPods, err := pod.List(APIClient, tsparams.LoggingNamespace, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/instance=logging-loki",
				})
				Expect(err).ToNot(HaveOccurred(), "failed to list LokiStack pods")

				for _, lokiPod := range lokiPods {
					for _, container := range lokiPod.Object.Spec.Containers {
						cpuRequest := container.Resources.Requests.Cpu()
						memRequest := container.Resources.Requests.Memory()
						Expect(cpuRequest.IsZero()).To(BeFalse(),
							fmt.Sprintf("pod %s container %s has no CPU request",
								lokiPod.Object.Name, container.Name))
						Expect(memRequest.IsZero()).To(BeFalse(),
							fmt.Sprintf("pod %s container %s has no memory request",
								lokiPod.Object.Name, container.Name))
					}
				}
			})

		It("Verifies Cluster Logging Operator deployment is available",
			reportxml.ID("91414"), func() {
				cloDeploy, err := deployment.Pull(APIClient,
					tsparams.CLODeploymentName, tsparams.LoggingNamespace)
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("failed to pull CLO deployment %s: %v",
						tsparams.CLODeploymentName, err))
				Expect(cloDeploy.IsReady(2*time.Minute)).To(BeTrue(),
					fmt.Sprintf("CLO deployment %s is not ready",
						tsparams.CLODeploymentName))
			})
	})

	// LokiStack schema version validation (AC #4)
	Context("Schema Configuration", Label("schema"), func() {
		It("Verifies LokiStack uses v13 storage schema", reportxml.ID("91372"), func() {
			lokiStack, err := clusterlogging.PullLokiStack(APIClient,
				tsparams.LokiStackName, tsparams.LoggingNamespace)
			Expect(err).ToNot(HaveOccurred(),
				fmt.Sprintf("failed to pull LokiStack %s: %v", tsparams.LokiStackName, err))
			Expect(len(lokiStack.Object.Spec.Storage.Schemas)).To(BeNumerically(">", 0),
				"LokiStack has no storage schemas configured")

			now := time.Now().UTC()

			var (
				activeSchemaVersion string
				activeEffectiveDate time.Time
			)

			for _, schema := range lokiStack.Object.Spec.Storage.Schemas {
				effectiveDate, err := schema.EffectiveDate.UTCTime()
				Expect(err).ToNot(HaveOccurred(),
					fmt.Sprintf("invalid Loki schema effective date %q", schema.EffectiveDate))

				if effectiveDate.After(now) {
					continue
				}

				if activeSchemaVersion == "" || effectiveDate.After(activeEffectiveDate) {
					activeSchemaVersion = string(schema.Version)
					activeEffectiveDate = effectiveDate
				}
			}

			Expect(activeSchemaVersion).ToNot(BeEmpty(),
				"LokiStack has no schema effective at the current UTC date")
			Expect(activeSchemaVersion).To(Equal("v13"),
				fmt.Sprintf("LokiStack schema version is %s, expected v13",
					activeSchemaVersion))
		})
	})
})

func configuredInternalRegistryHostname() string {
	imageConfig, err := APIClient.Images().Get(context.Background(), "cluster", metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred(), "cannot read the cluster image configuration")
	Expect(imageConfig.Status.InternalRegistryHostname).ToNot(BeEmpty(),
		"cluster does not report an internal registry hostname; disconnected image sources cannot be verified")

	return strings.ToLower(imageConfig.Status.InternalRegistryHostname)
}

func verifyPodImagesUseInternalRegistry(pods []*pod.Builder, internalRegistryHostname string) {
	for _, item := range pods {
		for _, container := range item.Object.Spec.Containers {
			expectImageFromInternalRegistry(item.Object.Name, container.Name, container.Image, internalRegistryHostname)
		}

		for _, container := range item.Object.Spec.InitContainers {
			expectImageFromInternalRegistry(item.Object.Name, "init/"+container.Name,
				container.Image, internalRegistryHostname)
		}

		for _, container := range item.Object.Spec.EphemeralContainers {
			expectImageFromInternalRegistry(item.Object.Name, "ephemeral/"+container.Name,
				container.Image, internalRegistryHostname)
		}
	}
}

func expectImageFromInternalRegistry(podName, containerName, image, internalRegistryHostname string) {
	imageRegistry := registryHostnameFromImage(image)
	Expect(imageRegistry).To(Equal(internalRegistryHostname),
		fmt.Sprintf("pod %s container %s image %q uses registry %q, expected configured internal registry %q",
			podName, containerName, image, imageRegistry, internalRegistryHostname))
}

func registryHostnameFromImage(image string) string {
	firstPart, _, hasPath := strings.Cut(strings.TrimSpace(image), "/")
	if !hasPath || (firstPart != "localhost" && !strings.ContainsAny(firstPart, ".:")) {
		return "docker.io"
	}

	return strings.ToLower(firstPart)
}
