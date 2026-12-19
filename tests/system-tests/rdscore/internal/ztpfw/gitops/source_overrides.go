package gitops

import (
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/util/yaml"
)

// Argo CD's repo-server merges source overrides from the Application's source
// directory. A standalone Kustomize build never sees them. Check both forms of
// the app identity (the repo-server can qualify it for apps in other namespaces).
func checkSourceOverrides(cloneDir, sourcePath, namespace, app string) error {
	root, err := os.OpenRoot(cloneDir)
	if err != nil {
		return err
	}

	defer root.Close()

	for _, name := range []string{
		".argocd-source.yaml",
		".argocd-source-" + app + ".yaml",
		".argocd-source-" + namespace + "_" + app + ".yaml",
	} {
		path := filepath.Join(sourcePath, name)
		info, err := root.Lstat(path)

		switch {
		case os.IsNotExist(err):
			continue
		case err != nil:
			return fmt.Errorf("inspect Argo CD source override %s: %w", path, err)
		case info.IsDir():
			continue // Argo CD also ignores directories with these names.
		case !info.Mode().IsRegular():
			return fmt.Errorf("cannot verify Argo CD source override %s: not a regular file", path)
		}

		data, err := root.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read Argo CD source override %s: %w", path, err)
		}

		if err := checkOverrideFields(path, data); err != nil {
			return err
		}
	}

	return nil
}

func checkOverrideFields(path string, data []byte) error {
	var fields map[string]any
	if err := yaml.UnmarshalStrict(data, &fields); err != nil {
		return fmt.Errorf("cannot verify Argo CD source override %s: expected a valid YAML object", path)
	}

	for key, value := range fields {
		switch key {
		case "repoURL", "targetRevision", "path", "chart":
			continue // Argo CD keeps these from the Application, not the override file.
		case "kustomize":
			if options, ok := value.(map[string]any); ok && len(options) == 0 {
				continue
			}
		}

		if value != nil {
			return fmt.Errorf("cannot rehearse Argo CD source override %s (%s); use the Git Kustomization instead", path, key)
		}
	}

	return nil
}
