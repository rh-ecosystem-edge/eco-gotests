package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"gopkg.in/yaml.v3"
)

// The directory including the manifest owns the generator. A direct resource
// such as version_5.0/ecore.yaml need not have a Kustomization beside it.
type manifestLocation struct {
	dir  string
	file string
}

type layoutSearch struct {
	root, spoke, worker string
	visiting            map[string]bool
	matches             []manifestLocation
}

// ResolveClusterInstance follows the active local Kustomize inputs, not every
// YAML file in the branch. No file is modified during discovery.
func (s *SiteRepo) ResolveClusterInstance(spoke, worker string) error {
	search := layoutSearch{root: s.Dir, spoke: spoke, worker: worker, visiting: make(map[string]bool)}
	if err := search.visit(".", s.sourcePath); err != nil {
		return fmt.Errorf("resolve ClusterInstance from Argo CD path %q: %w", s.sourcePath, err)
	}

	switch len(search.matches) {
	case 0:
		return fmt.Errorf("no local ClusterInstance for %s with worker %s in Kustomize resources of %s",
			spoke, worker, s.sourcePath)
	case 1:
		match := search.matches[0]
		s.SiteDir, s.ClusterInstanceFile = match.dir, match.file

		return nil
	default:
		var paths []string
		for _, match := range search.matches {
			paths = append(paths, filepath.Join(match.dir, match.file))
		}

		return fmt.Errorf("ambiguous active ClusterInstance for %s: %s", spoke, strings.Join(paths, ", "))
	}
}

func (search *layoutSearch) visit(owner, ref string) error {
	path := filepath.Join(owner, ref)
	if filepath.IsAbs(ref) || !filepath.IsLocal(path) || strings.Contains(ref, "://") ||
		slices.Contains(strings.Split(path, string(filepath.Separator)), ".git") {
		return fmt.Errorf("expected a local resource inside the clone, got %q in %s", ref, owner)
	}

	full := filepath.Join(search.root, path)

	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return err
	}

	if resolved != full {
		return fmt.Errorf("symlinked Kustomize resource %s is not supported", path)
	}

	info, err := os.Stat(full)
	if err != nil {
		return err
	}

	if info.IsDir() {
		return search.visitDirectory(path)
	}

	if !info.Mode().IsRegular() || !filepath.IsLocal(ref) {
		return fmt.Errorf("expected a regular resource file under %s, got %q", owner, ref)
	}

	return search.visitManifest(owner, filepath.Clean(ref))
}

func (search *layoutSearch) visitDirectory(dir string) error {
	if search.visiting[dir] {
		return fmt.Errorf("cycle in Kustomize resources at %s", dir)
	}

	search.visiting[dir] = true
	defer delete(search.visiting, dir)

	full := filepath.Join(search.root, dir)

	name, err := kustomizationFile(full)
	if err != nil {
		return err
	}

	content, err := os.ReadFile(filepath.Join(full, name))
	if err != nil {
		return err
	}

	var inputs struct {
		Resources, Bases, Components []string
	}
	if err := yaml.Unmarshal(content, &inputs); err != nil {
		return fmt.Errorf("read Kustomization %s: %w", filepath.Join(dir, name), err)
	}

	for _, ref := range slices.Concat(inputs.Resources, inputs.Bases, inputs.Components) {
		if err := search.visit(dir, ref); err != nil {
			return err
		}
	}

	return nil
}

func (search *layoutSearch) visitManifest(dir, name string) error {
	path := filepath.Join(search.root, dir, name)

	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	decoder := yaml.NewDecoder(bytes.NewReader(content))

	for {
		var header struct {
			Version  string `yaml:"apiVersion"`
			Kind     string
			Metadata struct{ Name, Namespace string }
		}

		err := decoder.Decode(&header)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("read resource %s: %w", path, err)
		}

		if header.Kind != "ClusterInstance" || !strings.HasPrefix(header.Version, "siteconfig.open-cluster-management.io/") ||
			header.Metadata.Name != search.spoke ||
			(header.Metadata.Namespace != "" && header.Metadata.Namespace != search.spoke) {
			continue
		}

		if _, err := transform.ExtractWorkerBlock(string(content), search.worker); err != nil {
			return fmt.Errorf("ClusterInstance in %s: %w", path, err)
		}

		search.matches = append(search.matches, manifestLocation{dir: dir, file: name})

		return nil
	}
}
