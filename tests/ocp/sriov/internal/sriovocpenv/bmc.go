package sriovocpenv

import (
	"context"
	"fmt"
	"time"

	"strings"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmc"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/cluster"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/ocpsriovinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/ocp/sriov/internal/tsparams"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const bmcPollInterval = 30 * time.Second

// ConfigureSecureBoot enables or disables Secure Boot on a BMC and power-cycles the node.
func ConfigureSecureBoot(bmcClient *bmc.BMC, action string) error {
	if err := setSecureBoot(bmcClient, action); err != nil {
		return err
	}

	klog.V(90).Infof("Rebooting the node")

	if err := powerCycleNode(bmcClient); err != nil {
		klog.V(90).Infof("Failed to reboot the node")

		return err
	}

	klog.V(90).Infof("Waiting for the cluster becomes stable")

	return cluster.WaitForMcpStable(
		APIClient, tsparams.MCOWaitTimeout, time.Minute, SriovOcpConfig.MCPLabel)
}

// CreateBMCClient creates a BMC client from ECO_OCP_SRIOV_BMC_HOST_* variables.
// Only the first host name is used, and it must be the BMC of the first SR-IOV worker.
func CreateBMCClient() (*bmc.BMC, error) {
	klog.V(90).Infof("Creating BMC instance")

	bmcHosts, err := SriovOcpConfig.GetBMCHostNames()
	if err != nil {
		klog.V(90).Infof("Failed to get BMC host names")

		return nil, err
	}

	bmcUser, err := SriovOcpConfig.GetBMCHostUser()
	if err != nil {
		klog.V(90).Infof("Failed to get BMC host user")

		return nil, err
	}

	bmcPass, err := SriovOcpConfig.GetBMCHostPass()
	if err != nil {
		klog.V(90).Infof("Failed to get BMC host password")

		return nil, err
	}

	return bmc.New(bmcHosts[0]).
		WithRedfishUser(bmcUser, bmcPass).
		WithRedfishTimeout(5*time.Minute).
		WithSSHUser(bmcUser, bmcPass), nil
}

func setSecureBoot(bmcClient *bmc.BMC, action string) error {
	switch action {
	case "enable":
		return pollSecureBoot(bmcClient, true)
	case "disable":
		return pollSecureBoot(bmcClient, false)
	default:
		klog.V(90).Infof("Wrong action")

		return fmt.Errorf("invalid action provided: %s. Allowed actions are 'enable' or 'disable'", action)
	}
}

func pollSecureBoot(bmcClient *bmc.BMC, enable bool) error {
	action := "disable"
	if enable {
		action = "enable"
	}

	klog.V(90).Infof("Setting SecureBoot to %s", action)

	err := wait.PollUntilContextTimeout(
		context.TODO(),
		bmcPollInterval,
		tsparams.DefaultTimeout,
		true,
		func(ctx context.Context) (bool, error) {
			var setErr error
			if enable {
				setErr = bmcClient.SecureBootEnable()
			} else {
				setErr = bmcClient.SecureBootDisable()
			}

			if setErr == nil || (enable && strings.Contains(setErr.Error(), "secure boot is already enabled")) {
				klog.V(90).Infof("Secure Boot %s completed", action)

				return true, nil
			}

			return false, nil
		})
	if err != nil {
		klog.V(90).Infof("Failed to %s secure boot", action)

		return err
	}

	return nil
}

func powerCycleNode(bmcClient *bmc.BMC) error {
	klog.V(90).Infof("Starting power cycle for the system")

	err := wait.PollUntilContextTimeout(
		context.TODO(),
		bmcPollInterval,
		tsparams.DefaultTimeout,
		true,
		func(ctx context.Context) (bool, error) {
			if err := bmcClient.SystemPowerCycle(); err == nil {
				klog.V(90).Info("Successfully initiated the power cycle")

				return true, nil
			}

			klog.V(90).Infof("Retrying power cycle")

			return false, nil
		})
	if err != nil {
		klog.V(90).Infof("Failed to power cycle the system")

		return err
	}

	klog.V(90).Infof("Power cycle completed successfully")

	return nil
}
