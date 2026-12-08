package transform

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/gitopsengine/synccommon"
	"gopkg.in/yaml.v3"
)

const (
	// HostFirmwareSettingsFile is the site-config file read by the generator.
	HostFirmwareSettingsFile = "host-firmware-settings.yaml"
	// FirmwareConfigMap is the stable name referenced by the worker.
	FirmwareConfigMap = "host-firmware-settings-cm"
)

// FirmwareTemplate creates a node-named HFS in the suite's canonical form:
// every value a quoted string, so the Kubernetes YAML decoder can never
// reinterpret it (unquoted Off becomes a boolean, 010 an integer).
func FirmwareTemplate(worker, namespace string, settings map[string]string) (string, error) {
	var builder strings.Builder

	builder.WriteString("apiVersion: " + hfsAPIVersion + "\n")
	builder.WriteString("kind: HostFirmwareSettings\n")
	builder.WriteString("metadata:\n")
	builder.WriteString("  name: " + strconv.Quote(worker) + "\n")
	builder.WriteString("  namespace: " + strconv.Quote(namespace) + "\n")
	builder.WriteString("spec:\n")
	builder.WriteString("  settings:\n")

	for _, key := range slices.Sorted(maps.Keys(settings)) {
		builder.WriteString("    " + key + ": " + strconv.Quote(settings[key]) + "\n")
	}

	return builder.String(), nil
}

type generatorOptions struct {
	DisableNameSuffixHash bool              `yaml:"disableNameSuffixHash"`
	Immutable             *bool             `yaml:"immutable"`
	Annotations           map[string]string `yaml:"annotations"`
}

type configMapGenerator struct {
	Name, Namespace, Behavior string
	Files, Literals, Envs     []string
	Env                       string
	Options                   generatorOptions
}

type kustomizationConfig struct {
	Kind                string
	Namespace           string
	NamePrefix          string               `yaml:"namePrefix"`
	NameSuffix          string               `yaml:"nameSuffix"`
	GeneratorOptions    generatorOptions     `yaml:"generatorOptions"`
	ConfigMapGenerators []configMapGenerator `yaml:"configMapGenerator"`
}

// generatorConflict explains why an existing firmware generator entry cannot
// be reused; a nil error means the entry is compatible. Any immutable option
// is rejected: Kustomize makes a global true win over a local false, and the
// values flip must be able to update the generated ConfigMap.
func generatorConflict(config kustomizationConfig, generator configMapGenerator, namespace string) error {
	if (config.GeneratorOptions.Immutable != nil && *config.GeneratorOptions.Immutable) ||
		(generator.Options.Immutable != nil && *generator.Options.Immutable) {
		return fmt.Errorf("an immutable ConfigMap cannot receive the values flip")
	}

	effectiveNamespace := generator.Namespace
	if config.Namespace != "" {
		effectiveNamespace = config.Namespace
	}

	stableName := config.GeneratorOptions.DisableNameSuffixHash || generator.Options.DisableNameSuffixHash

	switch {
	case !stableName:
		return fmt.Errorf("the generated name is not stable (disableNameSuffixHash)")
	case effectiveNamespace != namespace:
		return fmt.Errorf("the entry targets namespace %s, expected %s", effectiveNamespace, namespace)
	case generator.Behavior != "" && generator.Behavior != "create":
		return fmt.Errorf("unsupported behavior %q", generator.Behavior)
	case len(generator.Files) != 1 || generator.Files[0] != HostFirmwareSettingsFile:
		return fmt.Errorf("the entry does not read exactly %s", HostFirmwareSettingsFile)
	case len(generator.Literals)+len(generator.Envs) != 0 || generator.Env != "":
		return fmt.Errorf("the entry carries content beyond the template file")
	}

	return nil
}

func (config kustomizationConfig) firmwareGenerator(namespace string) (*configMapGenerator, error) {
	var found *configMapGenerator

	for i := range config.ConfigMapGenerators {
		generator := &config.ConfigMapGenerators[i]
		if generator.Name != FirmwareConfigMap {
			continue
		}

		if found != nil {
			return nil, fmt.Errorf("conflicting configMapGenerator for %s/%s: duplicate entry", namespace, FirmwareConfigMap)
		}

		if err := generatorConflict(config, *generator, namespace); err != nil {
			return nil, fmt.Errorf("conflicting configMapGenerator for %s/%s: %w", namespace, FirmwareConfigMap, err)
		}

		found = generator
	}

	return found, nil
}

// Kustomize uses the local annotation if present; it doesn't merge option lists.
func (config kustomizationConfig) firmwarePruneDisabled(generator *configMapGenerator) bool {
	options := config.GeneratorOptions.Annotations[synccommon.AnnotationSyncOptions]
	if generator != nil {
		if local, ok := generator.Options.Annotations[synccommon.AnnotationSyncOptions]; ok {
			options = local
		}
	}

	for option := range strings.SplitSeq(options, ",") {
		if strings.TrimSpace(option) == synccommon.SyncOptionDisablePrune {
			return true
		}
	}

	return false
}

// EnsureFirmwareGenerator adds a dedicated generator without changing other
// generators or their options. An existing compatible entry is returned verbatim.
// If setup adds either Git artifact, rollback must be able to prune the ConfigMap.
func EnsureFirmwareGenerator(content, namespace string, templateMissing bool) (string, error) {
	decoder := yaml.NewDecoder(strings.NewReader(content))

	var document, extra yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return "", fmt.Errorf("parse kustomization: %w", err)
	}

	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) || len(document.Content) != 1 ||
		document.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("expected one kustomization mapping")
	}

	root := document.Content[0]

	var config kustomizationConfig

	if err := root.Decode(&config); err != nil {
		return "", fmt.Errorf("decode kustomization: %w", err)
	}

	if config.Kind != "" && config.Kind != "Kustomization" {
		return "", fmt.Errorf("expected a Kustomization, got %s", config.Kind)
	}

	if config.NamePrefix != "" || config.NameSuffix != "" {
		return "", fmt.Errorf("kustomization namePrefix/nameSuffix renames generated objects; "+
			"the worker templateRef requires the exact name %s", FirmwareConfigMap)
	}

	if config.Namespace != "" && config.Namespace != namespace {
		return "", fmt.Errorf("kustomization namespace %s overrides the expected firmware namespace %s",
			config.Namespace, namespace)
	}

	generator, err := config.firmwareGenerator(namespace)
	if err != nil {
		return "", err
	}

	if (generator == nil || templateMissing) && config.firmwarePruneDisabled(generator) {
		return "", fmt.Errorf("cannot create %s/%s: %s contains %s; setup rollback must be able to prune the ConfigMap",
			namespace, FirmwareConfigMap, synccommon.AnnotationSyncOptions, synccommon.SyncOptionDisablePrune)
	}

	if generator != nil {
		return content, nil
	}

	// A newly created entry inherits the global generator options.
	if config.GeneratorOptions.Immutable != nil && *config.GeneratorOptions.Immutable {
		return "", fmt.Errorf("generatorOptions.immutable would make the firmware ConfigMap unupdatable")
	}

	entry := fmt.Sprintf("- name: %s\n  namespace: %q\n  files:\n  - %s\n  options:\n    disableNameSuffixHash: true",
		FirmwareConfigMap, namespace, HostFirmwareSettingsFile)

	list := field(root, "configMapGenerator")
	if list != nil {
		return addListEntry(content, keyForValue(root, list), list, entry)
	}

	if len(config.ConfigMapGenerators) != 0 {
		return "", fmt.Errorf("cannot add a firmware generator without replacing an inherited configMapGenerator list")
	}

	// Insert before the first field, so a trailing document marker or block
	// scalar stays in place.
	return prependEntry(content, root, "configMapGenerator:\n"+entry)
}

type templateRef struct {
	Name, Namespace string
}

type templateRefs struct {
	TemplateRefs []templateRef `yaml:"templateRefs"`
}

func firmwareRef(refs []templateRef, namespace string, target bool) (bool, error) {
	found := false

	for _, ref := range refs {
		if ref.Name != FirmwareConfigMap || (!target && ref.Namespace != namespace) {
			continue
		}

		if found || !target || ref.Namespace != namespace {
			return false, fmt.Errorf("conflicting templateRef for %s/%s", ref.Namespace, ref.Name)
		}

		found = true
	}

	return found, nil
}

// EnsureFirmwareReference adds the firmware templateRef to the target worker
// only. Callers use the resulting edit in the worker's scale-out commit.
func EnsureFirmwareReference(content, worker, namespace string) (string, error) {
	blocks, err := nodeBlocks(content)
	if err != nil {
		return "", err
	}

	var (
		selected              nodeBlock
		cluster, selectedRefs templateRefs
	)

	if err := field(blocks[0].root, "spec").Decode(&cluster); err != nil {
		return "", fmt.Errorf("read cluster templateRefs: %w", err)
	}

	if _, err := firmwareRef(cluster.TemplateRefs, namespace, false); err != nil {
		return "", fmt.Errorf("cluster templateRefs: %w", err)
	}

	found := false

	for _, block := range blocks {
		var node templateRefs
		if err := block.mapping.Decode(&node); err != nil {
			return "", fmt.Errorf("read templateRefs for %s: %w", block.name, err)
		}

		target := block.name == worker && block.role == "worker"

		hasRef, err := firmwareRef(node.TemplateRefs, namespace, target)
		if err != nil {
			return "", fmt.Errorf("node %s: %w", block.name, err)
		}

		if target {
			selected, selectedRefs, found = block, node, hasRef
		}
	}

	if selected.mapping == nil {
		return "", fmt.Errorf("worker %q not found in spec.nodes", worker)
	}

	if found {
		return content, nil
	}

	entry := fmt.Sprintf("- name: %s\n  namespace: %q", FirmwareConfigMap, namespace)

	var edited string

	list := field(selected.mapping, "templateRefs")
	if list != nil {
		edited, err = addListEntry(content, keyForValue(selected.mapping, list), list, entry)
	} else {
		// If this field came from a YAML merge, make it local and keep the inherited refs.
		if len(selectedRefs.TemplateRefs) > 0 {
			existing, err := yaml.Marshal(selectedRefs.TemplateRefs)
			if err != nil {
				return "", err
			}

			entry = strings.TrimSuffix(string(existing), "\n") + "\n" + entry
		}

		edited, err = selected.appendField(content, "templateRefs:\n"+entry)
	}

	if err != nil {
		return "", err
	}

	// The edit rides the worker's scale-out commit: reparsing catches any
	// indentation slip before it is pushed, not after SiteConfig rejects it.
	if err := verifyReferenceEdit(content, edited, worker, namespace); err != nil {
		return "", fmt.Errorf("adding the firmware templateRef produced an invalid edit: %w", err)
	}

	return edited, nil
}

// verifyReferenceEdit reparses the edited ClusterInstance and asserts that
// every node is unchanged except the target worker, which gained exactly the
// firmware reference.
func verifyReferenceEdit(before, after, worker, namespace string) error {
	blocksBefore, err := nodeBlocks(before)
	if err != nil {
		return err
	}

	blocksAfter, err := nodeBlocks(after)
	if err != nil {
		return err
	}

	if len(blocksBefore) != len(blocksAfter) {
		return fmt.Errorf("edit changed the spec.nodes entry count: %d -> %d", len(blocksBefore), len(blocksAfter))
	}

	for index := range blocksAfter {
		if blocksAfter[index].name != blocksBefore[index].name || blocksAfter[index].role != blocksBefore[index].role {
			return fmt.Errorf("edit changed node identity: %s/%s -> %s/%s",
				blocksBefore[index].name, blocksBefore[index].role, blocksAfter[index].name, blocksAfter[index].role)
		}

		target := blocksAfter[index].name == worker && blocksAfter[index].role == "worker"

		var refs templateRefs
		if err := blocksAfter[index].mapping.Decode(&refs); err != nil {
			return fmt.Errorf("read templateRefs for %s: %w", blocksAfter[index].name, err)
		}

		found, err := firmwareRef(refs.TemplateRefs, namespace, target)
		if err != nil {
			return fmt.Errorf("node %s: %w", blocksAfter[index].name, err)
		}

		if target {
			if !found {
				return fmt.Errorf("worker %s did not gain the firmware reference", worker)
			}

			continue
		}

		beforeText := before[blocksBefore[index].start:blocksBefore[index].end]
		afterText := after[blocksAfter[index].start:blocksAfter[index].end]

		if beforeText != afterText {
			return fmt.Errorf("edit modified node %s", blocksAfter[index].name)
		}
	}

	return nil
}

// keyForValue returns the mapping key node whose value node this is.
func keyForValue(mapping, value *yaml.Node) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}

	for index := 1; index < len(mapping.Content); index += 2 {
		if mapping.Content[index] == value {
			return mapping.Content[index-1]
		}
	}

	return nil
}

// addListEntry keeps block lists verbatim and expands an explicit [] on its own
// key line. Inserted items are indented to the key's own column: when the key
// shares its line with the parent dash (for example a worker entry whose first
// field is `templateRefs: []`), leading whitespace belongs to the parent, not
// the list. Other layouts fail before a Git push instead of guessing.
func addListEntry(content string, key, list *yaml.Node, entry string) (string, error) {
	if list.Kind == yaml.SequenceNode && len(list.Content) > 0 {
		return prependEntry(content, list, entry)
	}

	lines := strings.SplitAfter(content, "\n")

	line := list.Line - 1
	if line < 0 || line >= len(lines) {
		return "", fmt.Errorf("could not locate list at line %d", list.Line)
	}

	keyText, tail, ok := strings.Cut(lines[line], "[]")

	if key == nil || list.Kind != yaml.SequenceNode || list.Anchor != "" || !ok ||
		!strings.HasSuffix(strings.TrimSpace(keyText), ":") ||
		(strings.TrimSpace(tail) != "" && !strings.HasPrefix(strings.TrimSpace(tail), "#")) {
		return "", fmt.Errorf("expected a block list or [] at line %d", list.Line)
	}

	indent := strings.Repeat(" ", key.Column-1)
	lines[line] = strings.TrimRight(keyText, " ") + strings.TrimRight(tail, "\r\n") + "\n" +
		indent + strings.ReplaceAll(entry, "\n", "\n"+indent) + "\n"

	return strings.Join(lines, ""), nil
}
