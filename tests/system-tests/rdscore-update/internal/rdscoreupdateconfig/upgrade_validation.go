package rdscoreupdateconfig

import (
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
)

func validateConfig(cfg *Config) (err error) {
	klog.V(90).Infof("Validating RDS Core update configuration: %d managed clusters, %d CGUs",
		len(cfg.ManagedClusters), len(cfg.Upgrades))

	defer func() {
		if err != nil {
			klog.Warningf("RDS Core update configuration validation failed: %v", err)

			return
		}

		klog.Infof("RDS Core update configuration validated: %d managed clusters, %d CGUs",
			len(cfg.ManagedClusters), len(cfg.Upgrades))
	}()

	if cfg.RebootCaptureTimeoutMinutes < 0 ||
		int64(cfg.RebootCaptureTimeoutMinutes) > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("reboot capture timeout minutes must be non-negative and representable as a duration")
	}

	if cfg.ClustersAppName != "" {
		if err := validateSubdomain("clusters application name", cfg.ClustersAppName); err != nil {
			return err
		}
	}

	if cfg.ClustersAppNamespace != "" {
		if problems := validation.IsDNS1123Label(cfg.ClustersAppNamespace); len(problems) > 0 {
			return fmt.Errorf("invalid clusters application namespace %q: %s",
				cfg.ClustersAppNamespace, strings.Join(problems, "; "))
		}
	}

	for _, cluster := range cfg.ManagedClusters {
		if err := validateSubdomain("managed cluster name", cluster); err != nil {
			return err
		}
	}

	if err := validateCGUActionLabels("managed cluster", cfg.LabelsToAdd, cfg.LabelsToRemove); err != nil {
		return err
	}

	return ValidateUpgrades(cfg.Upgrades)
}

// ResolvedTimeoutMinutes returns the timeout supplied by either supported YAML key.
func (upgrade Upgrade) ResolvedTimeoutMinutes() (minutes int, err error) {
	defer func() {
		if err != nil {
			klog.Warningf("CGU %q/%q timeout validation failed: %v", upgrade.Namespace, upgrade.Name, err)

			return
		}

		if minutes == 0 {
			klog.V(90).Infof("CGU %q/%q has no timeout specified; the existing value or API default will be used",
				upgrade.Namespace, upgrade.Name)

			return
		}

		klog.V(90).Infof("CGU %q/%q timeout resolved to %d minutes", upgrade.Namespace, upgrade.Name, minutes)
	}()

	if upgrade.TimeoutMinutes < 0 {
		return 0, fmt.Errorf("timeout_minutes cannot be negative")
	}

	if upgrade.Timeout == nil {
		return upgrade.TimeoutMinutes, nil
	}

	if *upgrade.Timeout < 0 {
		return 0, fmt.Errorf("timeout cannot be negative")
	}

	if *upgrade.Timeout == 0 {
		return upgrade.TimeoutMinutes, nil
	}

	if upgrade.TimeoutMinutes != 0 && upgrade.TimeoutMinutes != *upgrade.Timeout {
		return 0, fmt.Errorf("timeout and timeout_minutes must match when both are specified")
	}

	return *upgrade.Timeout, nil
}

// KubernetesSelector converts a configured selector to the Kubernetes representation.
func (selector LabelSelector) KubernetesSelector() metav1.LabelSelector {
	result := metav1.LabelSelector{MatchLabels: maps.Clone(selector.MatchLabels)}
	for _, expression := range selector.MatchExpressions {
		result.MatchExpressions = append(result.MatchExpressions, metav1.LabelSelectorRequirement{
			Key: expression.Key, Operator: metav1.LabelSelectorOperator(expression.Operator),
			Values: append([]string(nil), expression.Values...),
		})
	}

	klog.V(90).Infof("Converted CGU selector with %d match labels and %d match expressions",
		len(selector.MatchLabels), len(selector.MatchExpressions))

	return result
}

// ValidateUpgrades validates CGU inputs and rejects duplicate names within a namespace.
func ValidateUpgrades(upgrades []Upgrade) (err error) {
	defer func() {
		if err != nil {
			klog.Warningf("ClusterGroupUpgrade configuration validation failed: %v", err)

			return
		}

		klog.Infof("Validated %d ClusterGroupUpgrade configurations", len(upgrades))
	}()

	seen := make(map[string]struct{}, len(upgrades))
	for index, upgrade := range upgrades {
		klog.V(90).Infof("Validating CGU %d: %q/%q", index, upgrade.Namespace, upgrade.Name)

		if err := upgrade.Validate(); err != nil {
			return fmt.Errorf("upgrade %d (%q/%q): %w", index, upgrade.Namespace, upgrade.Name, err)
		}

		key := upgrade.Namespace + "/" + upgrade.Name
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate ClusterGroupUpgrade %q", key)
		}

		seen[key] = struct{}{}
	}

	return nil
}

// Validate checks the fields supplied for a ClusterGroupUpgrade.
func (upgrade Upgrade) Validate() (err error) {
	defer logValidationResult(fmt.Sprintf("CGU %q/%q", upgrade.Namespace, upgrade.Name), &err)

	klog.V(90).Infof("Validating CGU %q/%q: %d clusters, %d policies, %d selectors, %d blocking CRs",
		upgrade.Namespace, upgrade.Name, len(upgrade.Clusters), len(upgrade.ManagedPolicies),
		len(upgrade.ClusterLabelSelectors), len(upgrade.BlockingCRs))

	if err := validateSubdomain("name", upgrade.Name); err != nil {
		return err
	}

	if problems := validation.IsDNS1123Label(upgrade.Namespace); len(problems) > 0 {
		return fmt.Errorf("invalid namespace %q: %s", upgrade.Namespace, strings.Join(problems, "; "))
	}

	if upgrade.MaxConcurrency < 0 {
		return fmt.Errorf("max_concurrency cannot be negative")
	}

	if _, err := upgrade.ResolvedTimeoutMinutes(); err != nil {
		return err
	}

	for _, cluster := range upgrade.Clusters {
		if err := validateSubdomain("cluster name", cluster); err != nil {
			return err
		}
	}

	for _, policy := range upgrade.ManagedPolicies {
		if err := validateSubdomain("managed policy name", policy); err != nil {
			return err
		}
	}

	for index, configured := range upgrade.ClusterLabelSelectors {
		selector := configured.KubernetesSelector()

		errs := metav1validation.ValidateLabelSelector(&selector, metav1validation.LabelSelectorValidationOptions{},
			field.NewPath("cluster_label_selectors").Index(index))
		if len(errs) > 0 {
			return fmt.Errorf("invalid cluster selector: %w", errs.ToAggregate())
		}

		klog.V(90).Infof("Validated cluster selector %d for CGU %q/%q", index, upgrade.Namespace, upgrade.Name)
	}

	for _, reference := range upgrade.BlockingCRs {
		if err := validateSubdomain("blocking CR name", reference.Name); err != nil {
			return err
		}

		if reference.Namespace != "" {
			if problems := validation.IsDNS1123Label(reference.Namespace); len(problems) > 0 {
				return fmt.Errorf("invalid blocking CR namespace %q: %s", reference.Namespace, strings.Join(problems, "; "))
			}
		}
	}

	if upgrade.Actions.BeforeEnable != nil {
		if err := validateCGUActionLabels("before_enable", upgrade.Actions.BeforeEnable.AddClusterLabels,
			upgrade.Actions.BeforeEnable.RemoveClusterLabels); err != nil {
			return err
		}
	}

	if upgrade.Actions.AfterCompletion != nil {
		if err := validateCGUActionLabels("after_completion", upgrade.Actions.AfterCompletion.AddClusterLabels,
			upgrade.Actions.AfterCompletion.RemoveClusterLabels); err != nil {
			return err
		}
	}

	return nil
}

func validateSubdomain(description, value string) (err error) {
	defer logValidationResult(fmt.Sprintf("%s %q", description, value), &err)

	if problems := validation.IsDNS1123Subdomain(value); len(problems) > 0 {
		return fmt.Errorf("invalid %s %q: %s", description, value, strings.Join(problems, "; "))
	}

	return nil
}

func validateCGUActionLabels(phase string, add map[string]string, remove []string) (err error) {
	defer logValidationResult(fmt.Sprintf("%s labels (add %d, remove %d)", phase, len(add), len(remove)), &err)

	for key, value := range add {
		if problems := content.IsLabelKey(key); len(problems) > 0 {
			return fmt.Errorf("invalid %s label key %q: %s", phase, key, strings.Join(problems, "; "))
		}

		if problems := content.IsLabelValue(value); len(problems) > 0 {
			return fmt.Errorf("invalid %s value for label %q: %s", phase, key, strings.Join(problems, "; "))
		}

		klog.V(90).Infof("Validated %s label %q for addition", phase, key)
	}

	for _, key := range remove {
		if problems := content.IsLabelKey(key); len(problems) > 0 {
			return fmt.Errorf("invalid %s label key %q: %s", phase, key, strings.Join(problems, "; "))
		}

		if _, exists := add[key]; exists {
			return fmt.Errorf("%s label %q cannot be both added and removed", phase, key)
		}

		klog.V(90).Infof("Validated %s label %q for removal", phase, key)
	}

	return nil
}

func logValidationResult(subject string, err *error) {
	if *err != nil {
		klog.Warningf("%s validation failed: %v", subject, *err)

		return
	}

	klog.V(90).Infof("%s validated successfully", subject)
}
