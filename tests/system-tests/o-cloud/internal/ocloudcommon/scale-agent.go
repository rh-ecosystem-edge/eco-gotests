package ocloudcommon

import (
	"context"
	"fmt"
	"strings"

	metal3 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	assisted "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/assisted/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	scaleInfraEnvLabel = "infraenvs.agent-install.openshift.io"
	scaleAgentBMHLabel = "agent-install.openshift.io/bmh"
)

type scaleInstallation struct {
	hardware *metal3.BareMetalHost
	infraenv *assisted.InfraEnv
	agent    *assisted.Agent
}

type scaleInstallations map[string]scaleInstallation

// Capture only Agents belonging to the selected workers before changing the request.
// Metal3 installations without an InfraEnv do not have an Assisted Agent lifecycle.
func captureScaleInstallations(ctx context.Context, hub runtimeclient.Client,
	inventory scaleInventory, selected []string, cluster string) (scaleInstallations, error) {
	installations := scaleInstallations{}

	for _, host := range selected {
		allocation := inventory[host]

		hardware := &metal3.BareMetalHost{}
		if err := hub.Get(ctx, allocation.hardware, hardware); err != nil {
			return nil, err
		}

		if hardware.Labels[allocationLabel] != allocation.name || hardware.UID == "" || hardware.DeletionTimestamp != nil {
			return nil, fmt.Errorf("hardware ownership changed for %s", host)
		}

		name := hardware.Labels[scaleInfraEnvLabel]
		if name == "" {
			continue
		}

		infraenv := &assisted.InfraEnv{}

		key := types.NamespacedName{Namespace: hardware.Namespace, Name: name}
		if err := hub.Get(ctx, key, infraenv); err != nil {
			return nil, err
		}

		ref := infraenv.Spec.ClusterRef
		if ref == nil || ref.Name != cluster || ref.Namespace != cluster ||
			infraenv.UID == "" || infraenv.DeletionTimestamp != nil {
			return nil, fmt.Errorf("unexpected InfraEnv ownership for %s", host)
		}

		agents, err := listScaleAgents(ctx, hub, hardware)
		if err != nil {
			return nil, err
		}

		if len(agents.Items) != 1 || agents.Items[0].DeletionTimestamp != nil {
			return nil, fmt.Errorf("expected one installation Agent for %s", host)
		}

		installation := scaleInstallation{hardware: hardware, infraenv: infraenv, agent: &agents.Items[0]}
		if err := installation.checkAgent(installation.agent); err != nil {
			return nil, err
		}

		installations[host] = installation
	}

	return installations, nil
}

func listScaleAgents(ctx context.Context, hub runtimeclient.Client, hardware *metal3.BareMetalHost,
) (*assisted.AgentList, error) {
	agents := &assisted.AgentList{}
	err := hub.List(ctx, agents, runtimeclient.InNamespace(hardware.Namespace),
		runtimeclient.MatchingLabels{scaleAgentBMHLabel: hardware.Name})

	return agents, err
}

func (installation scaleInstallation) checkAgent(agent *assisted.Agent) error {
	expected := installation.agent
	ref := agent.Spec.ClusterDeploymentName

	cluster := installation.infraenv.Spec.ClusterRef
	if agent.UID == "" || agent.UID != expected.UID || agent.Name != expected.Name ||
		agent.Namespace != expected.Namespace ||
		agent.Labels[scaleAgentBMHLabel] != installation.hardware.Name || ref == nil || *ref != *cluster {
		return fmt.Errorf("installation Agent identity or cluster changed for %s", installation.hardware.Name)
	}

	for _, owner := range agent.OwnerReferences {
		if owner.APIVersion == "agent-install.openshift.io/v1beta1" && owner.Kind == "InfraEnv" &&
			owner.Name == installation.infraenv.Name && owner.UID == installation.infraenv.UID {
			for _, nic := range agent.Status.Inventory.Interfaces {
				if installation.hardware.Spec.BootMACAddress != "" &&
					strings.EqualFold(nic.MacAddress, installation.hardware.Spec.BootMACAddress) {
					return nil
				}
			}
		}
	}

	return fmt.Errorf("agent lacks the original InfraEnv owner or boot interface for %s", installation.hardware.Name)
}

// Both listing and reading the captured name are required. Removing the BMH label must not hide a stale Agent.
func (installations scaleInstallations) removed(ctx context.Context, hub runtimeclient.Client) error {
	for host, installation := range installations {
		agents, err := listScaleAgents(ctx, hub, installation.hardware)
		if err != nil {
			return err
		}

		if len(agents.Items) != 0 {
			return fmt.Errorf("installation Agent still exists for released worker %s", host)
		}

		agent := &assisted.Agent{}

		err = hub.Get(ctx, runtimeclient.ObjectKeyFromObject(installation.agent), agent)
		if !apierrors.IsNotFound(err) {
			if err != nil {
				return err
			}

			return fmt.Errorf("captured installation Agent still exists for released worker %s", host)
		}
	}

	return nil
}

// Recover only after the selected worker is absent and its original host is fully released.
// Normal deletion preserves finalizers. UID and resource-version preconditions protect replacements.
func (installations scaleInstallations) retireReleased(ctx context.Context, hub, spoke runtimeclient.Client,
	expected *provisioning.ProvisioningRequest) error {
	for host, installation := range installations {
		agents, err := listScaleAgents(ctx, hub, installation.hardware)
		if err != nil {
			return err
		}

		for i := range agents.Items {
			if err := installation.checkAgent(&agents.Items[i]); err != nil {
				return err
			}
		}

		agent := &assisted.Agent{}

		err = hub.Get(ctx, runtimeclient.ObjectKeyFromObject(installation.agent), agent)
		if apierrors.IsNotFound(err) {
			continue
		}

		if err != nil {
			return err
		}

		if err := installation.checkAgent(agent); err != nil {
			return err
		}

		if agent.DeletionTimestamp != nil {
			continue
		}

		if err := installation.checkReleased(ctx, hub, spoke, expected, host); err != nil {
			return err
		}

		if agent.ResourceVersion == "" {
			return fmt.Errorf("agent resource version is empty for %s", host)
		}

		if err := hub.Delete(ctx, agent, &runtimeclient.DeleteOptions{Preconditions: &metav1.Preconditions{
			UID: &agent.UID, ResourceVersion: &agent.ResourceVersion,
		}}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	return installations.removed(ctx, hub)
}

func (installation scaleInstallation) checkReleased(ctx context.Context, hub, spoke runtimeclient.Client,
	expected *provisioning.ProvisioningRequest, host string) error {
	live := &provisioning.ProvisioningRequest{}
	if err := hub.Get(ctx, runtimeclient.ObjectKeyFromObject(expected), live); err != nil {
		return err
	}

	if err := checkScaleOwnership(expected, live); err != nil {
		return err
	}

	node := &corev1.Node{}
	if err := spoke.Get(ctx, types.NamespacedName{Name: host}, node); !apierrors.IsNotFound(err) {
		if err != nil {
			return err
		}

		return fmt.Errorf("worker %s still exists, refusing Agent recovery", host)
	}

	hardware := &metal3.BareMetalHost{}
	if err := hub.Get(ctx, runtimeclient.ObjectKeyFromObject(installation.hardware), hardware); err != nil {
		return err
	}

	infraenvLabel := hardware.Labels[scaleInfraEnvLabel]
	if hardware.UID != installation.hardware.UID || hardware.DeletionTimestamp != nil ||
		hardware.Spec.BootMACAddress != installation.hardware.Spec.BootMACAddress ||
		(infraenvLabel != "" && infraenvLabel != installation.infraenv.Name) {
		return fmt.Errorf("released hardware identity changed for %s", host)
	}

	if err := checkReleasedHardware(hardware); err != nil {
		return err
	}

	infraenv := &assisted.InfraEnv{}
	if err := hub.Get(ctx, runtimeclient.ObjectKeyFromObject(installation.infraenv), infraenv); err != nil {
		return err
	}

	if infraenv.UID != installation.infraenv.UID || infraenv.DeletionTimestamp != nil ||
		infraenv.Spec.ClusterRef == nil || *infraenv.Spec.ClusterRef != *installation.infraenv.Spec.ClusterRef {
		return fmt.Errorf("InfraEnv changed for %s", host)
	}

	return nil
}
