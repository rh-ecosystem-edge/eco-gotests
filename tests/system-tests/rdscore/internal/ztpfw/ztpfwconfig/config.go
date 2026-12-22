// Package ztpfwconfig provides the configuration of the
// ZTP firmware scale-out suite (git-declared HostFirmwareSettings applied to a
// bare-metal worker during a GitOps ZTP scale-out).
package ztpfwconfig

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/kelseyhightower/envconfig"
)

// ZTPFirmwareConfig contains the suite configuration. The git repository itself is
// discovered at runtime from the ArgoCD application source; only the credentials,
// names and access paths are configured here.
type ZTPFirmwareConfig struct {
	// HubKubeconfig is the path to the hub cluster kubeconfig (the cluster that runs
	// ArgoCD, SiteConfig and the assisted/BMO controllers).
	HubKubeconfig string `envconfig:"ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB"`
	// GitUser is the username for HTTP reads and pushes to the site-config git repository.
	GitUser string `envconfig:"ECO_RDSCORE_ZTPFW_GIT_USER"`
	// GitToken is the token/password for HTTP reads and pushes to the site-config git repository.
	GitToken string `envconfig:"ECO_RDSCORE_ZTPFW_GIT_TOKEN"`
	// ArgoCDApp is the name of the ArgoCD application on the hub that syncs the
	// site-config repository. Defaults to "clusters".
	ArgoCDApp string `default:"clusters" envconfig:"ECO_RDSCORE_ZTPFW_ARGOCD_APP"`
	// WorkerHostname is the FQDN of the scale-out worker node (== BMH/HFS name).
	WorkerHostname string `envconfig:"ECO_RDSCORE_ZTPFW_WORKER_HOSTNAME"`
	// GitCommitName and GitCommitEmail define the git identity used for the test commits.
	GitCommitName  string `default:"eco-gotests" envconfig:"ECO_RDSCORE_ZTPFW_GIT_NAME"`
	GitCommitEmail string `default:"eco-gotests@localhost" envconfig:"ECO_RDSCORE_ZTPFW_GIT_EMAIL"`
	// BMCSecretName is the name of the hub secret holding the scale-out worker's BMC
	// (Redfish) credentials. Defaults to "<spoke-name>-bmc-secret".
	BMCSecretName string `envconfig:"ECO_RDSCORE_ZTPFW_BMC_SECRET"`
	// BMCHost optionally overrides the BMC address of the scale-out worker. When empty,
	// it is parsed from the worker node's bmcAddress in the cloned site-config repository.
	BMCHost string `envconfig:"ECO_RDSCORE_ZTPFW_BMC_HOST"`
	// StopAfterPhase optionally stops the apply scenario after a given phase for
	// validation runs. Valid values: "p1" (after the inert values-flip commit), "p2"
	// (after scale-in), "p3" (after scale-out). Empty runs all phases.
	StopAfterPhase string `envconfig:"ECO_RDSCORE_ZTPFW_STOP_AFTER_PHASE"`
	// PreApplyRevision selects recovery after Git rollback instead of undoing an apply commit.
	PreApplyRevision string `envconfig:"ECO_RDSCORE_ZTPFW_PRE_APPLY_REVISION"`
	// PayloadApplied is the JSON map of BIOS attributes the apply scenario sets.
	PayloadApplied *string `envconfig:"ECO_RDSCORE_ZTPFW_PAYLOAD_APPLIED"`
	filePayload    map[string]string
}

// NewZTPFirmwareConfig keeps the RDS Core file payload unless the environment overrides it.
func NewZTPFirmwareConfig(filePayload map[string]string) *ZTPFirmwareConfig {
	config := ZTPFirmwareConfig{filePayload: filePayload}

	if err := envconfig.Process("", &config); err != nil {
		return nil
	}

	return &config
}

// ValidateMandatory checks the scenario's configuration before any cluster or Git changes.
func (c *ZTPFirmwareConfig) ValidateMandatory(scenario string) error {
	if c == nil {
		return fmt.Errorf("ZTP firmware config is nil")
	}

	var missing []string

	if c.HubKubeconfig == "" {
		missing = append(missing, "ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB")
	}

	if c.WorkerHostname == "" {
		missing = append(missing, "ECO_RDSCORE_ZTPFW_WORKER_HOSTNAME")
	}

	if c.GitUser == "" {
		missing = append(missing, "ECO_RDSCORE_ZTPFW_GIT_USER")
	}

	if c.GitToken == "" {
		missing = append(missing, "ECO_RDSCORE_ZTPFW_GIT_TOKEN")
	}

	if len(missing) > 0 {
		return fmt.Errorf("missing required ZTP firmware configuration: %s", strings.Join(missing, ", "))
	}

	if scenario == "apply" && c.PreApplyRevision != "" {
		return fmt.Errorf("ECO_RDSCORE_ZTPFW_PRE_APPLY_REVISION is only for revert after Git rollback")
	}

	switch c.StopAfterPhase {
	case "":
	case "p1", "p2", "p3":
		if scenario != "apply" {
			return fmt.Errorf("ECO_RDSCORE_ZTPFW_STOP_AFTER_PHASE is only supported for apply")
		}
	default:
		return fmt.Errorf("invalid ECO_RDSCORE_ZTPFW_STOP_AFTER_PHASE %q: expected p1, p2, p3 or empty", c.StopAfterPhase)
	}

	return nil
}

// AppliedPayload parses the BIOS settings requested for apply.
func (c *ZTPFirmwareConfig) AppliedPayload() (map[string]string, error) {
	if c == nil {
		return nil, fmt.Errorf("ZTP firmware config is nil")
	}

	payload := maps.Clone(c.filePayload)
	switch {
	case c.PayloadApplied != nil:
		payload = nil // JSON must replace the whole file payload, not merge into it.
		if err := json.Unmarshal([]byte(*c.PayloadApplied), &payload); err != nil {
			return nil, fmt.Errorf("invalid ECO_RDSCORE_ZTPFW_PAYLOAD_APPLIED JSON: %w", err)
		}
	case payload == nil:
		payload = map[string]string{"ProcCStates": "Disabled", "ProcC1E": "Disabled"}
	}

	if len(payload) == 0 {
		return nil, fmt.Errorf("set at least one BIOS attribute in rdscore_ztpfw_payload_applied " +
			"or ECO_RDSCORE_ZTPFW_PAYLOAD_APPLIED")
	}

	for key, value := range payload {
		if key == "" || value == "" {
			return nil, fmt.Errorf(
				"rdscore_ztpfw_payload_applied or ECO_RDSCORE_ZTPFW_PAYLOAD_APPLIED must map non-empty names to non-empty values")
		}
	}

	return payload, nil
}
