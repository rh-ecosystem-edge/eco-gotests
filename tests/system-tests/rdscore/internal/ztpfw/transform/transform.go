// Package transform provides assertion-guarded YAML transforms for the site-config
// repository files of the ZTP firmware scale-out scenarios. It is a Go port of the
// CNF-24975 manual campaign helper (cnf24975-edit.py): every edit anchors on unique
// substrings and fails loudly on mismatch instead of producing a corrupted file.
//
// The transforms preserve the file content verbatim (no YAML re-serialization) because
// the SiteConfig operator renders templateRefs ConfigMaps verbatim and the staged
// diff-review discipline of the manual campaign relies on exact line-level changes.
package transform

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// removeAgentAnnotationKey is the BMAC cleanup annotation added by the scale-in prep.
	removeAgentAnnotationKey = "bmac.agent-install.openshift.io/remove-agent-and-node-on-delete"
)

type nodeBlock struct {
	name, role string
	start, end int
	mapping    *yaml.Node
	root       *yaml.Node
}

func field(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}

	var value *yaml.Node

	for index := 0; index < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			if value != nil {
				return nil
			}

			value = mapping.Content[index+1]
		}
	}

	return value
}

// nodeBlocks uses YAML structure to locate actual spec.nodes entries. The text is
// edited in place, and unsupported layouts fail rather than guessing at indentation.
func nodeBlocks(content string) ([]nodeBlock, error) {
	var document, extra yaml.Node

	decoder := yaml.NewDecoder(strings.NewReader(content))
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("parse ClusterInstance: %w", err)
	}

	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) || len(document.Content) != 1 {
		return nil, fmt.Errorf("expected a single ClusterInstance YAML document")
	}

	root := document.Content[0]
	kind := field(root, "kind")

	nodes := field(field(root, "spec"), "nodes")
	if kind == nil || kind.Value != "ClusterInstance" || nodes == nil || nodes.Kind != yaml.SequenceNode ||
		len(nodes.Content) == 0 {
		return nil, fmt.Errorf("expected a ClusterInstance with a nonempty spec.nodes list")
	}

	lines := strings.SplitAfter(content, "\n")

	offsets := make([]int, len(lines)+1)
	for i, line := range lines {
		offsets[i+1] = offsets[i] + len(line)
	}

	blocks := make([]nodeBlock, 0, len(nodes.Content))
	// Take indentation from the first entry, not the sequence node: its
	// reported column can point to a YAML anchor on the preceding line.
	firstColumn := nodes.Content[0].Column
	if firstColumn < 3 {
		return nil, fmt.Errorf("expected block-style spec.nodes entries")
	}

	itemPrefix := strings.Repeat(" ", firstColumn-3) + "- "
	fieldIndent := strings.Repeat(" ", len(itemPrefix))

	names := make(map[string]bool, len(nodes.Content))
	for _, node := range nodes.Content {
		line := node.Line - 1

		host, role := field(node, "hostName"), field(node, "role")
		if line < 0 || line >= len(lines) || node.Column != firstColumn ||
			!strings.HasPrefix(lines[line], itemPrefix) ||
			host == nil || host.Kind != yaml.ScalarNode || host.Value == "" || names[host.Value] ||
			role == nil || role.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("unsupported or ambiguous spec.nodes entry at line %d", node.Line)
		}

		names[host.Value] = true
		blocks = append(blocks, nodeBlock{
			name: host.Value, role: role.Value, start: offsets[line], mapping: node, root: root,
		})
	}

	for index := range blocks {
		startLine := nodes.Content[index].Line - 1

		endLine := len(lines)
		if index+1 < len(blocks) {
			endLine = nodes.Content[index+1].Line - 1
		} else {
			for line := startLine + 1; line < len(lines); line++ {
				trimmed := strings.TrimSpace(lines[line])
				if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(lines[line], fieldIndent) {
					endLine = line

					break
				}
			}
		}

		blocks[index].end = offsets[workerContentEnd(nodes.Content[index], lines, startLine, endLine)]
	}

	return blocks, nil
}

// Leave separators and comments with the next item, except for empty lines
// immediately following a block scalar, which may be part of its value (|+ or >+).
func workerContentEnd(mapping *yaml.Node, lines []string, start, end int) int {
	boundary := end
	for boundary > start+1 {
		line := lines[boundary-1]
		text := strings.TrimLeft(line, " ")

		separatorComment := strings.HasPrefix(text, "#") && len(line)-len(text) < mapping.Column-1
		if strings.TrimSpace(line) != "" && !separatorComment {
			break
		}

		boundary--
	}

	last := mapping
	for len(last.Content) > 0 {
		last = last.Content[len(last.Content)-1]
	}

	if last.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		for boundary < end && strings.TrimSpace(lines[boundary]) == "" {
			boundary++
		}
	}

	return boundary
}

func findWorkerBlock(content, workerHostname string) (nodeBlock, error) {
	blocks, err := nodeBlocks(content)
	if err != nil {
		return nodeBlock{}, err
	}

	for _, block := range blocks {
		if block.name == workerHostname && block.role == "worker" {
			return block, nil
		}
	}

	return nodeBlock{}, fmt.Errorf("worker %q not found in spec.nodes", workerHostname)
}

// WorkerBlock retains the exact node YAML and its position for scale-out.
type WorkerBlock struct {
	Text          string
	name          string
	offset        int
	remainderHash [sha256.Size]byte
}

// ExtractWorkerBlock saves the worker's node block before scale-in.
func ExtractWorkerBlock(content, workerHostname string) (WorkerBlock, error) {
	block, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return WorkerBlock{}, err
	}

	return WorkerBlock{
		Text:          content[block.start:block.end],
		name:          block.name,
		offset:        block.start,
		remainderHash: sha256.Sum256([]byte(content[:block.start] + content[block.end:])),
	}, nil
}

// appendField adds a worker field without reserializing its neighbors.
func (block nodeBlock) appendField(content, addition string) (string, error) {
	if block.end == 0 || content[block.end-1] != '\n' {
		return "", fmt.Errorf("worker %s block does not end at a line boundary", block.name)
	}

	indent := strings.Repeat(" ", block.mapping.Column-1)

	return content[:block.end] + indent + strings.ReplaceAll(addition, "\n", "\n"+indent) + "\n" + content[block.end:], nil
}

// prependEntry inserts lines before the first child of a block mapping or sequence.
func prependEntry(content string, collection *yaml.Node, addition string) (string, error) {
	if collection.Style&yaml.FlowStyle != 0 || collection.Anchor != "" ||
		(collection.Kind != yaml.MappingNode && collection.Kind != yaml.SequenceNode) || len(collection.Content) == 0 {
		return "", fmt.Errorf("expected a nonempty, unanchored YAML block at line %d", collection.Line)
	}

	lines := strings.SplitAfter(content, "\n")
	indent := strings.Repeat(" ", collection.Column-1)

	line := collection.Line - 1
	if !strings.HasPrefix(lines[line], indent) {
		return "", fmt.Errorf("unsupported YAML block at line %d", collection.Line)
	}

	lines[line] = indent + strings.ReplaceAll(addition, "\n", "\n"+indent) + "\n" + lines[line]

	return strings.Join(lines, ""), nil
}

type annotationSettings struct {
	ExtraAnnotations map[string]map[string]string `yaml:"extraAnnotations"`
}

// PrepAnnotate implements scale-in commit A of the documented flow
// (ztp-deleting-node-using-siteconfig.adoc): it adds ONLY the BMAC
// remove-agent-and-node-on-delete annotation to the worker's node block. Nothing is
// deleted at this commit; the next step must verify the annotation on the live BMH
// before PrepPrune is committed (see ztpfw-apply.go P2).
func PrepAnnotate(content, workerHostname string) (string, error) {
	selected, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return "", err
	}

	annotations := field(selected.mapping, "extraAnnotations")
	hosts := field(annotations, "BareMetalHost")

	var local annotationSettings
	if err := selected.mapping.Decode(&local); err != nil {
		return "", err
	}

	values := local.ExtraAnnotations["BareMetalHost"]
	if _, exists := values[removeAgentAnnotationKey]; exists {
		return "", fmt.Errorf("remove-agent annotation already present in worker %s block", workerHostname)
	}

	if hosts != nil {
		return prependEntry(content, hosts, removeAgentAnnotationKey+`: "true"`)
	}

	if values == nil {
		// A worker-local BMH map shadows the cluster-level map for that kind.
		var cluster annotationSettings
		if err := field(selected.root, "spec").Decode(&cluster); err != nil {
			return "", fmt.Errorf("decode inherited BareMetalHost annotations: %w", err)
		}

		values = cluster.ExtraAnnotations["BareMetalHost"]
	}

	if values == nil {
		values = make(map[string]string)
	}

	values[removeAgentAnnotationKey] = "true"

	if annotations == nil {
		// Keep other kinds inherited through a worker YAML merge when creating a
		// local extraAnnotations override. The source mapping itself stays intact.
		if local.ExtraAnnotations == nil {
			local.ExtraAnnotations = make(map[string]map[string]string)
		}

		local.ExtraAnnotations["BareMetalHost"] = values

		body, err := yamlField("extraAnnotations", local.ExtraAnnotations)
		if err != nil {
			return "", err
		}

		return selected.appendField(content, body)
	}

	body, err := yamlField("BareMetalHost", values)
	if err != nil {
		return "", err
	}

	return prependEntry(content, annotations, body)
}

// yamlField encodes only a new field, including any values it must inherit.
func yamlField(key string, value any) (string, error) {
	encoded, err := yaml.Marshal(value)
	if err != nil {
		return "", err
	}

	body := strings.TrimSuffix(string(encoded), "\n")

	return key + ":\n  " + strings.ReplaceAll(body, "\n", "\n  "), nil
}

// PrepPrune asks SiteConfig to delete the BMH after the live BMAC annotation was verified.
func PrepPrune(content, workerHostname string) (string, error) {
	return addPruneEntry(content, workerHostname, "metal3.io/v1alpha1", "BareMetalHost")
}

// PrepInfraEnvPrune runs in a separate commit after the BMH and Agent have disappeared.
func PrepInfraEnvPrune(content, workerHostname string) (string, error) {
	return addPruneEntry(content, workerHostname, "agent-install.openshift.io/v1beta1", "InfraEnv")
}

func addPruneEntry(content, workerHostname, apiVersion, kind string) (string, error) {
	selected, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return "", err
	}

	hosts := field(field(selected.mapping, "extraAnnotations"), "BareMetalHost")
	if value := field(hosts, removeAgentAnnotationKey); value == nil || value.Value != "true" {
		return "", fmt.Errorf(
			"commit A missing: remove-agent annotation not found in worker %s block "+
				"(documented flow requires annotate -> verify -> prune)", workerHostname)
	}

	var effective struct {
		PruneManifests []map[string]string `yaml:"pruneManifests"`
	}
	if err := selected.mapping.Decode(&effective); err != nil {
		return "", err
	}

	prune := field(selected.mapping, "pruneManifests")
	entry := "- apiVersion: " + apiVersion + "\n  kind: " + kind
	hasBMH := false

	for _, item := range effective.PruneManifests {
		if item["apiVersion"] == apiVersion && item["kind"] == kind {
			return "", fmt.Errorf("%s already marked for pruning on %s", kind, workerHostname)
		}

		if item["apiVersion"] == "metal3.io/v1alpha1" && item["kind"] == "BareMetalHost" {
			hasBMH = true
		}
	}

	if kind == "InfraEnv" && !hasBMH {
		return "", fmt.Errorf("worker %s BMH must be pruned before its InfraEnv", workerHostname)
	}

	if prune != nil {
		return prependEntry(content, prune, entry)
	}

	// Writing a local list replaces any list inherited through a YAML merge.
	effective.PruneManifests = append(effective.PruneManifests, map[string]string{"apiVersion": apiVersion, "kind": kind})

	encoded, err := yaml.Marshal(effective.PruneManifests)
	if err != nil {
		return "", err
	}

	return selected.appendField(content, "pruneManifests:\n"+strings.TrimSuffix(string(encoded), "\n"))
}

// YAML aliases refer to the most recent anchor with that name. Inspect the
// parser's resolved pointers before removal: reparsing alone misses silent
// rebinding to an older anchor. Follow syntax children, never alias edges.
func aliasIntoWorker(root, worker *yaml.Node) *yaml.Node {
	anchors := make(map[*yaml.Node]bool)

	var visit func(*yaml.Node, bool) *yaml.Node

	visit = func(node *yaml.Node, inside bool) *yaml.Node {
		inside = inside || node == worker
		if inside && node.Anchor != "" {
			anchors[node] = true
		}

		if !inside && anchors[node.Alias] {
			return node
		}

		for _, child := range node.Content {
			if alias := visit(child, inside); alias != nil {
				return alias
			}
		}

		return nil
	}

	return visit(root, false)
}

// RemoveWorkerBlock deletes the worker only if the remaining document is valid
// and no surviving alias depends on an anchor inside the removed worker.
func RemoveWorkerBlock(content, workerHostname string) (string, error) {
	block, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return "", err
	}

	if alias := aliasIntoWorker(block.root, block.mapping); alias != nil {
		return "", fmt.Errorf("cannot remove worker %s: alias *%s at line %d refers to its block",
			workerHostname, alias.Value, alias.Line)
	}

	removed := content[:block.start] + content[block.end:]

	var remainder yaml.Node
	if err := yaml.Unmarshal([]byte(removed), &remainder); err != nil {
		return "", fmt.Errorf(
			"removing worker %s would leave an invalid ClusterInstance (an alias may reference "+
				"an anchor inside its block): %w", workerHostname, err)
	}

	return removed, nil
}

// ReAddWorkerBlock re-inserts the saved worker node block at its original position.
func ReAddWorkerBlock(content string, savedBlock WorkerBlock, workerHostname string) (string, error) {
	if savedBlock.name != workerHostname || savedBlock.Text == "" {
		return "", fmt.Errorf("saved block does not contain hostName %s", workerHostname)
	}

	// The scale-in edits affect only this worker. A different remainder (including
	// a worker that is still present) makes its saved byte position unsafe to use.
	if sha256.Sum256([]byte(content)) != savedBlock.remainderHash {
		return "", fmt.Errorf(
			"ClusterInstance changed outside the saved worker %s block, or worker is still present", workerHostname)
	}

	restored := content[:savedBlock.offset] + savedBlock.Text + content[savedBlock.offset:]

	block, err := findWorkerBlock(restored, workerHostname)
	if err != nil {
		return "", err
	}

	value := field(block.mapping, "ironicInspect")
	if value == nil {
		return block.appendField(restored, `ironicInspect: "disabled"`)
	}

	blank := value.ShortTag() == "!!null" && value.Value == ""
	if value.Kind != yaml.ScalarNode || (value.ShortTag() != "!!str" && !blank) || value.Anchor != "" {
		return "", fmt.Errorf("expected a string at worker %s ironicInspect", workerHostname)
	}

	if value.Value == "disabled" {
		return restored, nil
	}

	lines := strings.SplitAfter(restored, "\n")
	line := []rune(lines[value.Line-1])

	tail := string(line[value.Column-1:])
	switch {
	case blank:
		lines[value.Line-1] = string(line[:value.Column-1]) + ` "disabled"` + tail
	case value.Value == "" && (strings.HasPrefix(tail, `""`) || strings.HasPrefix(tail, `''`)):
		lines[value.Line-1] = string(line[:value.Column-1]) + `"disabled"` + tail[2:]
	default:
		return "", fmt.Errorf("expected an empty string or disabled at worker %s ironicInspect", workerHostname)
	}

	return strings.Join(lines, ""), nil
}

// FlipFirmwareValues changes only the selected spec.settings scalars in the current
// HFS template, preserving unrelated settings, indentation, metadata and comments.
func FlipFirmwareValues(hfsContent string, values map[string]string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(hfsContent), &doc); err != nil {
		return "", err
	}

	if len(doc.Content) != 1 {
		return "", fmt.Errorf("expected a HostFirmwareSettings document")
	}

	settings := field(field(doc.Content[0], "spec"), "settings")
	blockMapping := settings != nil && settings.Kind == yaml.MappingNode &&
		settings.Style&yaml.FlowStyle == 0 && settings.Anchor == ""

	if !blockMapping {
		return "", fmt.Errorf("expected a block mapping at spec.settings")
	}

	lines := strings.Split(hfsContent, "\n")

	for key, value := range values {
		node := field(settings, key)
		if node == nil || node.Kind != yaml.ScalarNode || node.Anchor != "" {
			return "", fmt.Errorf("expected a unique scalar at spec.settings.%s", key)
		}

		if node.Value == value {
			continue
		}

		line := []rune(lines[node.Line-1])
		tail := string(line[node.Column-1:])
		// Isolate the scalar from the trailing whitespace and YAML comment. Verify
		// it is complete on this line rather than editing part of a multiline value.
		text := strings.TrimRight(tail, " \t\r")
		if node.LineComment != "" {
			text = strings.TrimRight(strings.TrimSuffix(text, strings.TrimRight(node.LineComment, " \t\r")), " \t")
		}

		var scalar yaml.Node
		if err := yaml.Unmarshal([]byte(text), &scalar); err != nil || len(scalar.Content) != 1 ||
			scalar.Content[0].Kind != yaml.ScalarNode || scalar.Content[0].Value != node.Value ||
			node.Style&(yaml.LiteralStyle|yaml.FoldedStyle|yaml.TaggedStyle) != 0 {
			return "", fmt.Errorf("expected a single-line value at spec.settings.%s", key)
		}

		lines[node.Line-1] = string(line[:node.Column-1]) + fmt.Sprintf("%q", value) + tail[len(text):]
	}

	return strings.Join(lines, "\n"), nil
}

// RedfishAddress resolves the worker's BMC host and Redfish system from its git block.
// The bmcAddress is read as a YAML value, so quoting does not change the result, and
// the system named after /Systems/ is preserved. An explicit override replaces the
// parsed address; a host-only override must identify a BMC with exactly one system.
func RedfishAddress(block, override string) (host, system string, err error) {
	address := override
	if address == "" {
		var document yaml.Node
		if err := yaml.Unmarshal([]byte(block), &document); err != nil {
			return "", "", fmt.Errorf("parse worker block for bmcAddress: %w", err)
		}

		root := document.Content[0]

		mapping := root
		if root.Kind == yaml.SequenceNode {
			if len(root.Content) != 1 {
				return "", "", fmt.Errorf("expected one worker entry in the block, found %d", len(root.Content))
			}

			mapping = root.Content[0]
		}

		bmcAddress := field(mapping, "bmcAddress")
		if bmcAddress == nil || bmcAddress.Kind != yaml.ScalarNode || bmcAddress.Value == "" {
			return "", "", fmt.Errorf("worker block has no bmcAddress and no override is set")
		}

		address = bmcAddress.Value
	}

	if !strings.Contains(address, "://") {
		return address, "", nil
	}

	endpoint, parseErr := url.Parse(address)
	if parseErr != nil || endpoint.Hostname() == "" {
		return "", "", fmt.Errorf("cannot parse bmcAddress %q", address)
	}

	if marker := strings.Index(endpoint.Path, "/Systems/"); marker >= 0 {
		system = strings.Trim(endpoint.Path[marker+len("/Systems/"):], "/")
	}

	// Return the full authority: Hostname() alone would drop an explicit port
	// and the brackets of an IPv6 address, pointing the test at the wrong endpoint.
	return endpoint.Host, system, nil
}

// ImageSetFromClusterInstance returns the spec.clusterImageSetNameRef value of the
// ClusterInstance content. The reference names the ClusterImageSet the Assisted
// Installer installs on every (re)provisioned node - the install recipe's version.
func ImageSetFromClusterInstance(content string) (string, error) {
	var document yaml.Node

	decoder := yaml.NewDecoder(strings.NewReader(content))
	if err := decoder.Decode(&document); err != nil {
		return "", fmt.Errorf("parse ClusterInstance: %w", err)
	}

	if len(document.Content) != 1 {
		return "", fmt.Errorf("expected a single ClusterInstance YAML document")
	}

	root := document.Content[0]
	kind := field(root, "kind")
	imageSet := field(field(root, "spec"), "clusterImageSetNameRef")

	if kind == nil || kind.Value != "ClusterInstance" || imageSet == nil ||
		imageSet.Kind != yaml.ScalarNode || imageSet.Value == "" {
		return "", fmt.Errorf("expected spec.clusterImageSetNameRef in the ClusterInstance")
	}

	return imageSet.Value, nil
}

var numericRelease = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)

// ImageSetVersion accepts a numeric release name ("5.0") or the conventional
// img<release>[-suffix] name. Unknown names cannot establish release compatibility.
func ImageSetVersion(imageSetName string) (string, error) {
	version := imageSetName
	if name, ok := strings.CutPrefix(imageSetName, "img"); ok {
		version, _, _ = strings.Cut(name, "-")
	}

	if !numericRelease.MatchString(version) {
		return "", fmt.Errorf("ClusterImageSet name %q does not identify a numeric OpenShift release", imageSetName)
	}

	return version, nil
}

// MajorMinor reduces a version to its major.minor part (4.22.22 -> 4.22) - the level
// that must agree between the install definition and the live cluster: patch-level
// drift on a freshly installed node self-heals through the machine-config operator,
// while a major.minor drift would install an incompatible node (the in-place upgrade
// path never rewrites the hand-maintained clusterImageSetNameRef).
func MajorMinor(version string) (string, error) {
	parts := strings.Split(version, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("cannot reduce version %q to major.minor", version)
	}

	return parts[0] + "." + parts[1], nil
}
