package gitops

import (
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// stagedFiles substitutes only reads of the planned manifest and template in
// the private clone. Rehearsal never writes a scale-in edit to the worktree.
type stagedFiles struct {
	filesys.FileSystem
	files map[string]string
}

func (fs stagedFiles) ReadFile(path string) ([]byte, error) {
	if text, found := fs.files[path]; found {
		return []byte(text), nil
	}

	return fs.FileSystem.ReadFile(path)
}

type siteRender struct {
	manifest       string
	otherInstances map[string]string
	firmwareData   map[string]string
}

func (s *SiteRepo) render(spoke string, files map[string]string) (siteRender, error) {
	result := siteRender{otherInstances: make(map[string]string)}
	fs := stagedFiles{FileSystem: filesys.MakeFsOnDisk(), files: files}

	resources, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fs, filepath.Join(s.Dir, s.sourcePath))
	if err != nil {
		return result, fmt.Errorf("build Kustomization at %s: %w", s.sourcePath, err)
	}

	for _, resource := range resources.Resources() {
		namespace := resource.GetNamespace()
		if namespace == "" {
			namespace = s.destinationNamespace
		}

		if resource.GetKind() == "ConfigMap" && resource.GetApiVersion() == "v1" &&
			namespace == spoke && resource.GetName() == transform.FirmwareConfigMap {
			result.firmwareData = resource.GetDataMap()
		}

		if resource.GetKind() != "ClusterInstance" ||
			!strings.HasPrefix(resource.GetApiVersion(), "siteconfig.open-cluster-management.io/") {
			continue
		}

		manifest, err := resource.AsYAML()
		if err != nil {
			return result, err
		}

		if namespace == spoke && resource.GetName() == spoke {
			if result.manifest != "" {
				return result, fmt.Errorf("ambiguous rendered ClusterInstance %s/%s", spoke, spoke)
			}

			result.manifest = string(manifest)
		} else {
			result.otherInstances[namespace+"/"+resource.GetName()] = string(manifest)
		}
	}

	return result, nil
}

type instanceSpec struct {
	Nodes []map[string]any `yaml:"nodes"`
	Other map[string]any   `yaml:",inline"`
}

func specOf(manifest string) (instanceSpec, error) {
	var instance struct{ Spec instanceSpec }
	if err := yaml.Unmarshal([]byte(manifest), &instance); err != nil {
		return instance.Spec, err
	}

	if len(instance.Spec.Nodes) == 0 {
		return instance.Spec, fmt.Errorf("render did not produce the target ClusterInstance with spec.nodes")
	}

	return instance.Spec, nil
}

func (s instanceSpec) peers(worker string) []map[string]any {
	var peers []map[string]any

	for _, node := range s.Nodes {
		if node["hostName"] != worker {
			peers = append(peers, node)
		}
	}

	return peers
}

// RenderGuard records the original full application before even firmware setup.
type RenderGuard struct {
	repo          *SiteRepo
	spoke, worker string
	baseline      siteRender
	spec          instanceSpec
}

// NewRenderGuard captures rendered peer nodes and cluster-wide settings, not their unpatched source.
func (s *SiteRepo) NewRenderGuard(spoke, worker string) (*RenderGuard, error) {
	baseline, err := s.render(spoke, nil)
	if err != nil {
		return nil, err
	}

	spec, err := specOf(baseline.manifest)
	if err != nil {
		return nil, fmt.Errorf("read rendered baseline for %s: %w", spoke, err)
	}

	return &RenderGuard{repo: s, spoke: spoke, worker: worker, baseline: baseline, spec: spec}, nil
}

// Manifest is the rendered baseline against which the intended worker edits are planned.
func (g *RenderGuard) Manifest() string { return g.baseline.manifest }

// CheckFirmware verifies a firmware-only commit leaves all nodes unchanged.
func (g *RenderGuard) CheckFirmware(stage, source, firmware string) error {
	return g.check(stage, source, g.Manifest(), firmware)
}

// check renders the staged Git inputs and checks the independent expected edit
// to the rendered baseline. Peers must stay at baseline even if a source edit
// itself were to accidentally include another node.
func (g *RenderGuard) check(stage, source, expected, firmware string) error {
	dir := filepath.Join(g.repo.Dir, g.repo.SiteDir)

	render, err := g.repo.render(g.spoke, map[string]string{
		filepath.Join(dir, g.repo.ClusterInstanceFile):         source,
		filepath.Join(dir, transform.HostFirmwareSettingsFile): firmware,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", stage, err)
	}

	actual, err := specOf(render.manifest)
	if err != nil {
		return fmt.Errorf("%s: %w", stage, err)
	}

	if !maps.Equal(render.otherInstances, g.baseline.otherInstances) || !reflect.DeepEqual(actual.Other, g.spec.Other) {
		return fmt.Errorf("%s: rendered edit changes cluster-wide settings or another ClusterInstance", stage)
	}

	if !reflect.DeepEqual(actual.peers(g.worker), g.spec.peers(g.worker)) {
		return fmt.Errorf("%s: rendered edit changes a non-target node of ClusterInstance %s", stage, g.spoke)
	}

	want, err := specOf(expected)
	if err != nil {
		return fmt.Errorf("%s: invalid expected ClusterInstance: %w", stage, err)
	}

	if !reflect.DeepEqual(actual.Nodes, want.Nodes) {
		return fmt.Errorf("%s: rendered spec.nodes does not match the intended edit to worker %s", stage, g.worker)
	}

	return render.checkFirmware(g.spoke, firmware)
}

func (r siteRender) checkFirmware(spoke, template string) error {
	if r.firmwareData == nil {
		return fmt.Errorf("application does not render ConfigMap %s/%s", spoke, transform.FirmwareConfigMap)
	}

	if !maps.Equal(r.firmwareData, map[string]string{transform.HostFirmwareSettingsFile: template}) {
		return fmt.Errorf("rendered firmware ConfigMap in %s differs from the Git template", spoke)
	}

	return nil
}
