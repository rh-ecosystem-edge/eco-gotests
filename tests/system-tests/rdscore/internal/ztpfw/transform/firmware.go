package transform

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

const hfsAPIVersion = "metal3.io/v1alpha1"

// FirmwareSettings reads the worker's HFS template. A caller reading historical
// values can omit the expected namespace. Every desired setting must be a
// QUOTED string - the canonical form the suite itself writes. An unquoted
// scalar can be reinterpreted by the Kubernetes YAML decoder (unquoted Off or
// On becomes a boolean, 010 becomes an integer), which the HostFirmwareSettings
// API only rejects when the rendered resource is applied - after the worker is
// removed. Non-canonical templates fail here instead, before any push.
func FirmwareSettings(content, worker, namespace string) (map[string]string, error) {
	var document, extra yaml.Node

	decoder := yaml.NewDecoder(strings.NewReader(content))
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("read HostFirmwareSettings: %w", err)
	}

	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("expected a single HostFirmwareSettings document")
	}

	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a single HostFirmwareSettings mapping")
	}

	root := document.Content[0]

	// Decoding to yaml.Node preserves quoting, but skips duplicate-key validation.
	var fields map[string]any
	if err := root.Decode(&fields); err != nil {
		return nil, fmt.Errorf("invalid HostFirmwareSettings mapping: %w", err)
	}

	if version := field(root, "apiVersion"); version == nil || version.Kind != yaml.ScalarNode ||
		version.Value != hfsAPIVersion {
		return nil, fmt.Errorf("expected HostFirmwareSettings apiVersion %s, got %q", hfsAPIVersion, nodeText(version))
	}

	if kind := field(root, "kind"); kind == nil || kind.Kind != yaml.ScalarNode || kind.Value != "HostFirmwareSettings" {
		return nil, fmt.Errorf("expected kind HostFirmwareSettings, got %q", nodeText(kind))
	}

	metadata := field(root, "metadata")
	if metadata == nil || metadata.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected HostFirmwareSettings metadata")
	}

	if name := field(metadata, "name"); name == nil || name.Kind != yaml.ScalarNode || name.Value != worker {
		return nil, fmt.Errorf("expected HostFirmwareSettings for worker %s, got %q", worker, nodeText(name))
	}

	if namespaceNode := field(metadata, "namespace"); namespaceNode != nil {
		if namespaceNode.Kind != yaml.ScalarNode || namespaceNode.Tag != "!!str" {
			return nil, fmt.Errorf("HostFirmwareSettings for %s has a malformed namespace", worker)
		}

		if namespace != "" && namespaceNode.Value != namespace {
			return nil, fmt.Errorf("HostFirmwareSettings for %s targets namespace %s, expected %s",
				worker, namespaceNode.Value, namespace)
		}
	}

	return quotedFirmwareValues(field(field(root, "spec"), "settings"), worker)
}

func quotedFirmwareValues(settings *yaml.Node, worker string) (map[string]string, error) {
	if settings == nil || settings.Kind != yaml.MappingNode || len(settings.Content) == 0 {
		return nil, fmt.Errorf("expected HostFirmwareSettings for worker %s with nonempty spec.settings", worker)
	}

	values := make(map[string]string, len(settings.Content)/2)

	for index := 0; index < len(settings.Content); index += 2 {
		keyNode, valueNode := settings.Content[index], settings.Content[index+1]

		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" {
			return nil, fmt.Errorf("setting names must be plain strings, got %s", nodeTag(keyNode))
		}

		if valueNode.Kind != yaml.ScalarNode || valueNode.Tag != "!!str" ||
			valueNode.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) == 0 {
			return nil, fmt.Errorf(
				"setting %s must be a quoted string, for example %s: %q - the suite only manages templates it wrote in this form",
				keyNode.Value, keyNode.Value, nodeText(valueNode))
		}

		values[keyNode.Value] = valueNode.Value
	}

	return values, nil
}

func nodeText(node *yaml.Node) string {
	if node == nil {
		return ""
	}

	return node.Value
}

func nodeTag(node *yaml.Node) string {
	if node == nil {
		return "missing value"
	}

	return node.Tag
}

// OriginalFirmwareValues returns the pre-apply values of only the attributes that changed.
func OriginalFirmwareValues(old, next map[string]string) (map[string]string, error) {
	if len(old) != len(next) {
		return nil, fmt.Errorf("firmware apply added or removed settings")
	}

	changed := make(map[string]string)

	for key, value := range old {
		current, ok := next[key]
		if !ok {
			return nil, fmt.Errorf("firmware apply removed setting %s", key)
		}

		if current != value {
			changed[key] = value
		}
	}

	if len(changed) == 0 {
		return nil, fmt.Errorf("firmware apply did not change any settings")
	}

	return changed, nil
}
