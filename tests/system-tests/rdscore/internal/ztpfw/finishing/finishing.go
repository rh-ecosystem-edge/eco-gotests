// Package finishing implements the RE-IMAGE finishing fixes a re-installed worker node
// needs in this lab before it can join the spoke cluster. All fixes are applied on
// symptom detection, not blindly:
//
//   - a pre-created Node prevents automatic bootstrap client CSR approval
//   - ovnkube-controller crash-loops on stale OVN annotations of the bare node object
//     the old OS registered -> remove the nine k8s.ovn.org/* annotations and delete the
//     node's ovnkube-node pod
//   - the MachineConfigDaemon stays in bootstrap mode (missing desiredConfig annotation)
//     -> set currentConfig/desiredConfig from the worker pool's rendered config
package finishing

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"time"

	mcv1 "github.com/openshift/api/machineconfiguration/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/tsparams"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// HasKubeletStatus distinguishes a registered (possibly NotReady) worker from
// an empty Node whose Unknown conditions were supplied by the node controller.
func HasKubeletStatus(node *corev1.Node) bool {
	return node.Status.NodeInfo.KubeletVersion != "" || node.Status.NodeInfo.BootID != ""
}

// BootstrapFallback identifies a replacement Node observed before this worker was re-added.
// Its zero value leaves all approval decisions to the cluster.
type BootstrapFallback struct {
	worker      string
	placeholder types.UID
	since       time.Time
}

// ObserveBeforeReadd enables the fallback only for a new, never-registered Node.
func ObserveBeforeReadd(api client.Reader, worker string, original types.UID) (BootstrapFallback, error) {
	node := &corev1.Node{}

	err := api.Get(context.Background(), client.ObjectKey{Name: worker}, node)
	if err != nil {
		return BootstrapFallback{}, client.IgnoreNotFound(err)
	}

	if original == "" || node.UID == original || !isPlaceholder(node) {
		return BootstrapFallback{}, nil
	}

	return BootstrapFallback{worker: worker, placeholder: node.UID, since: time.Now()}, nil
}

func isPlaceholder(node *corev1.Node) bool {
	if node.UID == "" || node.DeletionTimestamp != nil || HasKubeletStatus(node) {
		return false
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status != corev1.ConditionUnknown {
			return false
		}
	}

	return true
}

// ApproveIfBlocked handles at most one current-cycle bootstrap request. The
// normal join does not even list CSRs here. Recheck the Node immediately before
// the approval and retain the CSR resourceVersion for concurrent auto-approval.
func (fallback *BootstrapFallback) ApproveIfBlocked(api *clients.Settings, node *corev1.Node) error {
	if fallback.placeholder == "" || node == nil || node.UID != fallback.placeholder || !isPlaceholder(node) {
		return nil
	}

	ctx := context.Background()

	csrs, err := api.K8sClient.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}

	var candidate *certificatesv1.CertificateSigningRequest

	for i := range csrs.Items {
		csr := &csrs.Items[i]
		if csr.CreationTimestamp.Time.Before(fallback.since) || !isWorkerBootstrapCSR(csr, fallback.worker) {
			continue
		}

		if candidate != nil {
			return fmt.Errorf("ambiguous bootstrap CSRs for %s: %s and %s", fallback.worker, candidate.Name, csr.Name)
		}

		candidate = csr
	}

	if candidate == nil || time.Since(candidate.CreationTimestamp.Time) < tsparams.BootstrapCSRGrace {
		return nil
	}

	current := &corev1.Node{}
	if err := api.Get(ctx, client.ObjectKey{Name: fallback.worker}, current); err != nil {
		return client.IgnoreNotFound(err)
	}

	if current.UID != fallback.placeholder || !isPlaceholder(current) {
		return nil
	}

	if err := approveCSR(ctx, api, *candidate); err != nil {
		return err
	}

	klog.Infof("approved bootstrap CSR %s for worker %s with pre-created Node UID %s",
		candidate.Name, fallback.worker, fallback.placeholder)
	fallback.placeholder = ""

	return nil
}

const nodeBootstrapper = "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper"

func isWorkerBootstrapCSR(csr *certificatesv1.CertificateSigningRequest, worker string) bool {
	decided := csr.DeletionTimestamp != nil || len(csr.Status.Conditions) != 0 || len(csr.Status.Certificate) != 0

	if worker == "" || decided || csr.Spec.Username != nodeBootstrapper ||
		csr.Spec.SignerName != certificatesv1.KubeAPIServerClientKubeletSignerName ||
		!slices.Contains(csr.Spec.Groups, "system:serviceaccounts:openshift-machine-config-operator") ||
		!kubeletUsages(csr.Spec.Usages, certificatesv1.UsageClientAuth) {
		return false
	}

	block, rest := pem.Decode(csr.Spec.Request)
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(rest) != 0 {
		return false
	}

	request, err := x509.ParseCertificateRequest(block.Bytes)

	identity := "system:node:" + worker

	return err == nil && request.CheckSignature() == nil && request.Subject.CommonName == identity &&
		slices.Equal(request.Subject.Organization, []string{"system:nodes"}) &&
		len(request.Extensions) == 0 && len(request.DNSNames) == 0 && len(request.IPAddresses) == 0 &&
		len(request.EmailAddresses) == 0 && len(request.URIs) == 0
}

func kubeletUsages(usages []certificatesv1.KeyUsage, auth certificatesv1.KeyUsage) bool {
	return slices.Contains(usages, auth) && slices.Contains(usages, certificatesv1.UsageDigitalSignature) &&
		(len(usages) == 2 || (len(usages) == 3 && slices.Contains(usages, certificatesv1.UsageKeyEncipherment)))
}

// approveCSR adds the Approved condition to the CSR.
func approveCSR(ctx context.Context, apiClient *clients.Settings, csr certificatesv1.CertificateSigningRequest) error {
	klog.V(4).Infof("approving CSR %s", csr.Name)

	csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type:           certificatesv1.CertificateApproved,
		Status:         "True",
		Reason:         "EcoGotestsNodeAdd",
		Message:        "approved by eco-gotests node finishing",
		LastUpdateTime: metav1.Now(),
	})

	// The Approved condition may only be added through the /approval subresource;
	// a status update is rejected with "updates may not add a condition of type
	// Approved" (observed live). This mirrors what `oc adm certificate approve` does.
	_, err := apiClient.K8sClient.CertificatesV1().CertificateSigningRequests().
		UpdateApproval(ctx, csr.Name, &csr, metav1.UpdateOptions{})

	return err
}

// FixMCDBootstrapAnnotations sets the currentConfig/desiredConfig node annotations from
// the worker MachineConfigPool's rendered configuration, pulling the MachineConfigDaemon
// out of its bootstrap mode. The pool is read with a typed GET so a transient read failure
// is returned to the join loop instead of causing a missing-object dereference.
func FixMCDBootstrapAnnotations(apiClient *clients.Settings, node *corev1.Node) error {
	if node.Annotations[tsparams.MCDCurrentConfigAnnotation] != "" &&
		node.Annotations[tsparams.MCDDesiredConfigAnnotation] != "" {
		klog.V(4).Infof("node %s already carries MCD config annotations", node.Name)

		return nil
	}

	ctx := context.TODO()

	if err := apiClient.AttachScheme(mcv1.Install); err != nil {
		return fmt.Errorf("register machine configuration API: %w", err)
	}

	pool := &mcv1.MachineConfigPool{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: tsparams.WorkerMachineConfigPoolName}, pool); err != nil {
		return fmt.Errorf("failed to pull the worker MachineConfigPool: %w", err)
	}

	if pool.Status.Configuration.Name == "" {
		return fmt.Errorf("worker MachineConfigPool has no rendered configuration in its status")
	}

	renderedConfig := pool.Status.Configuration.Name

	klog.V(4).Infof("setting MCD annotations on node %s to %s", node.Name, renderedConfig)

	updated := node.DeepCopy()

	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}

	updated.Annotations[tsparams.MCDCurrentConfigAnnotation] = renderedConfig
	updated.Annotations[tsparams.MCDDesiredConfigAnnotation] = renderedConfig

	patch := client.MergeFromWithOptions(node, client.MergeFromWithOptimisticLock{})
	if err := apiClient.Patch(ctx, updated, patch); err != nil {
		return fmt.Errorf("failed to set MCD annotations on node %s: %w", node.Name, err)
	}

	return nil
}
