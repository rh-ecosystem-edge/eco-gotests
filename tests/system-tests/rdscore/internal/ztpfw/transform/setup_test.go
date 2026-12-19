//go:build unit_test

package transform

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

func TestFirmwareGeneratorSetup(t *testing.T) {
	const worker = "worker.example.test"

	baseline := map[string]string{"CustomMode": "Off"}
	profile, err := FirmwareTemplate(worker, "site", baseline)
	require.NoError(t, err)

	settings, err := FirmwareSettings(profile, worker, "site")
	require.NoError(t, err)
	require.Equal(t, baseline, settings)

	flipped, err := FlipFirmwareValues(profile, map[string]string{"CustomMode": "On"})
	require.NoError(t, err)

	applied, err := FirmwareSettings(flipped, worker, "site")
	require.NoError(t, err)

	original, err := OriginalFirmwareValues(settings, applied)
	require.NoError(t, err)
	require.Equal(t, baseline, original)

	for _, config := range []string{
		"kind: Kustomization\n",
		"kind: Kustomization\nconfigMapGenerator: [] # empty list\n",
		`kind: Kustomization
configMapGenerator:
- name: unrelated
  literals:
  - key=value
`,
	} {
		configured, err := EnsureFirmwareGenerator(config, "site", true)
		require.NoError(t, err)

		again, err := EnsureFirmwareGenerator(configured, "site", false)
		require.NoError(t, err)
		require.Equal(t, configured, again)

		fsys := filesys.MakeFsInMemory()
		require.NoError(t, fsys.Mkdir("/site"))
		require.NoError(t, fsys.WriteFile("/site/kustomization.yaml", []byte(configured)))
		require.NoError(t, fsys.WriteFile("/site/"+HostFirmwareSettingsFile, []byte(profile)))

		result, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fsys, "/site")
		require.NoError(t, err)

		found := false

		for _, resource := range result.Resources() {
			if resource.GetName() == FirmwareConfigMap {
				require.Equal(t, "site", resource.GetNamespace())
				require.Equal(t, map[string]string{HostFirmwareSettingsFile: profile}, resource.GetDataMap())

				found = true
			} else {
				require.True(t, strings.HasPrefix(resource.GetName(), "unrelated-"),
					"adding the firmware generator must preserve hashing of unrelated ConfigMaps")
			}
		}

		require.True(t, found, "Kustomize must render the firmware ConfigMap under its fixed name")

		conflict := strings.Replace(configured, "- "+HostFirmwareSettingsFile, "- other.yaml", 1)
		_, err = EnsureFirmwareGenerator(conflict, "site", false)
		require.ErrorContains(t, err, "conflicting configMapGenerator")
	}
}

// The suite manages artifacts in one canonical form: existing entries are
// reused only when they read exactly the file the suite itself would write.
func TestExistingFirmwareGeneratorFileSources(t *testing.T) {
	const generator = `kind: Kustomization
generatorOptions:
  disableNameSuffixHash: true
configMapGenerator:
- name: host-firmware-settings-cm
  namespace: site
  files:
  - `

	content := generator + HostFirmwareSettingsFile + "\n"
	got, err := EnsureFirmwareGenerator(content, "site", false)
	require.NoError(t, err)
	require.Equal(t, content, got)

	for _, source := range []string{
		"./" + HostFirmwareSettingsFile,
		HostFirmwareSettingsFile + "=./" + HostFirmwareSettingsFile,
		"different-key=" + HostFirmwareSettingsFile,
		"subdir/" + HostFirmwareSettingsFile,
		HostFirmwareSettingsFile + "=a=b/../" + HostFirmwareSettingsFile,
		"=" + HostFirmwareSettingsFile,
		HostFirmwareSettingsFile + "=",
		"other.yaml",
	} {
		_, err := EnsureFirmwareGenerator(generator+source+"\n", "site", false)
		require.ErrorContains(t, err, "does not read exactly", source)
	}
}

// The generated template must quote every value: the Kubernetes YAML decoder
// turns an unquoted Off or On into a boolean and 010 into an integer, which
// the HostFirmwareSettings API only rejects when the worker is already removed.
func TestFirmwareTemplateQuotesEveryValue(t *testing.T) {
	content, err := FirmwareTemplate("worker.example.test", "site",
		map[string]string{"CustomMode": "Off", "Count": "5", "Enabled": "true"})
	require.NoError(t, err)

	require.Equal(t, `apiVersion: metal3.io/v1alpha1
kind: HostFirmwareSettings
metadata:
  name: "worker.example.test"
  namespace: "site"
spec:
  settings:
    Count: "5"
    CustomMode: "Off"
    Enabled: "true"
`, content)

	settings, err := FirmwareSettings(content, "worker.example.test", "site")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"CustomMode": "Off", "Count": "5", "Enabled": "true"}, settings)
}

func TestFirmwareTemplateRejectsInvalidAPIVersion(t *testing.T) {
	const worker = "worker.example.test"

	profile, err := FirmwareTemplate(worker, "site", map[string]string{"CustomMode": "Off"})
	require.NoError(t, err)

	for _, version := range []string{"", "metal3.io/v1beta1"} {
		content := strings.Replace(profile, hfsAPIVersion, version, 1)
		_, err := FirmwareSettings(content, worker, "site")
		require.ErrorContains(t, err, "expected HostFirmwareSettings apiVersion")
	}
}

// The suite only manages templates whose values are quoted strings. Anything
// else - including scalars that would survive yaml.v3 but change type under
// the Kubernetes YAML decoder - fails before any push.
func TestFirmwareSettingsRejectsUnquotedValues(t *testing.T) {
	const worker = "worker.example.test"

	profile, err := FirmwareTemplate(worker, "site", map[string]string{"CustomMode": "Off"})
	require.NoError(t, err)

	for _, invalid := range []string{
		"BoolFlag: true",
		"OffFlag: Off",
		"OnFlag: On",
		"YesFlag: Yes",
		"OctalFlag: 010",
		"IntFlag: 5",
		"FloatFlag: 1.5",
		"NullFlag:",
		"TimestampFlag: 2026-12-14",
		"MapFlag:\n            nested: true",
	} {
		content := strings.Replace(profile, "    CustomMode: \"Off\"\n",
			"    CustomMode: \"Off\"\n    "+invalid+"\n", 1)

		_, err := FirmwareSettings(content, worker, "site")
		require.ErrorContains(t, err, "must be a quoted string", invalid)
	}

	for _, valid := range []struct{ line, value string }{
		{`QuotedBool: "true"`, "true"},
		{`QuotedOff: "Off"`, "Off"},
		{`QuotedNumber: "010"`, "010"},
		{`QuotedDate: "2026-12-14"`, "2026-12-14"},
	} {
		content := strings.Replace(profile, "    CustomMode: \"Off\"\n",
			"    CustomMode: \"Off\"\n    "+valid.line+"\n", 1)

		settings, err := FirmwareSettings(content, worker, "site")
		require.NoError(t, err)
		require.Equal(t, valid.value, settings[strings.SplitN(valid.line, ":", 2)[0]])
	}
}

// A present namespace must be a plain string; only omission is tolerated.
func TestFirmwareSettingsRejectsMalformedNamespace(t *testing.T) {
	const worker = "worker.example.test"

	profile, err := FirmwareTemplate(worker, "site", map[string]string{"CustomMode": "Off"})
	require.NoError(t, err)

	_, err = FirmwareSettings(strings.Replace(profile, `"site"`, "[site]", 1), worker, "site")
	require.ErrorContains(t, err, "malformed namespace")

	// Historical reads without an expected namespace still validate structure.
	_, err = FirmwareSettings(strings.Replace(profile, `"site"`, "[site]", 1), worker, "")
	require.ErrorContains(t, err, "malformed namespace")
}

func TestFirmwareSettingsRejectsDuplicateKeys(t *testing.T) {
	const worker = "worker.example.test"

	profile, err := FirmwareTemplate(worker, "site", map[string]string{"CustomMode": "Off"})
	require.NoError(t, err)

	for _, edit := range []struct{ old, replacement string }{
		{`namespace: "site"`, "namespace: \"site\"\n  namespace: \"other\""},
		{`CustomMode: "Off"`, "CustomMode: \"Off\"\n    Other: \"A\"\n    Other: \"B\""},
	} {
		_, err := FirmwareSettings(strings.Replace(profile, edit.old, edit.replacement, 1), worker, "site")
		require.ErrorContains(t, err, "already defined")
	}
}

func TestSetupRequiresPrunableFirmwareConfigMap(t *testing.T) {
	const (
		global = "generatorOptions:\n  annotations:\n    argocd.argoproj.io/sync-options: Validate=false, Prune=false\n"
		entry  = `configMapGenerator:
- name: host-firmware-settings-cm
  namespace: site
  files: [host-firmware-settings.yaml]
  options:
    disableNameSuffixHash: true
`
		local = "    annotations:\n      argocd.argoproj.io/sync-options: "
	)

	for _, testCase := range []struct {
		name, config                string
		missingTemplate, shouldFail bool
	}{
		{"new generator inherits prune exclusion", global, false, true},
		{"missing template inherits prune exclusion", global + entry, true, true},
		{"missing template with local prune exclusion", entry + local + "Prune=false\n", true, true},
		{"local annotation overrides global", global + entry + local + "Validate=false\n", true, false},
		{"existing artifacts remain reusable", global + entry, false, false},
		{"unrelated generator can opt out", strings.Replace(entry, FirmwareConfigMap, "other", 1) +
			local + "Prune=false\n", true, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := EnsureFirmwareGenerator(testCase.config, "site", testCase.missingTemplate)
			if testCase.shouldFail {
				require.ErrorContains(t, err, "Prune=false")

				return
			}

			require.NoError(t, err)
		})
	}
}

func TestEnsureFirmwareGeneratorRejectsRenameAndImmutable(t *testing.T) {
	const generator = `kind: Kustomization
configMapGenerator:
- name: host-firmware-settings-cm
  namespace: site
  files:
  - host-firmware-settings.yaml
  options:
    disableNameSuffixHash: true
`

	for _, testCase := range []struct{ name, edit, wantErr string }{
		{"namePrefix", "kind: Kustomization\nnamePrefix: prefix-\n", "exact name"},
		{"nameSuffix", "kind: Kustomization\nnameSuffix: -suffix\n", "exact name"},
		{"global immutable",
			"kind: Kustomization\ngeneratorOptions:\n  disableNameSuffixHash: true\n  immutable: true\n",
			"immutable"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := EnsureFirmwareGenerator(strings.Replace(generator, "kind: Kustomization\n",
				testCase.edit, 1), "site", false)
			require.ErrorContains(t, err, testCase.wantErr)
		})
	}

	t.Run("per-generator immutable", func(t *testing.T) {
		_, err := EnsureFirmwareGenerator(strings.Replace(generator,
			"    disableNameSuffixHash: true\n", "    disableNameSuffixHash: true\n    immutable: true\n", 1), "site", false)
		require.ErrorContains(t, err, "conflicting configMapGenerator")
	})

	// Kustomize makes a global immutable:true win over a local false
	// (types/generatoroptions.go), so any immutable option is rejected.
	t.Run("local immutable false does not override global true", func(t *testing.T) {
		overridden := strings.Replace(generator, "kind: Kustomization\n",
			"kind: Kustomization\ngeneratorOptions:\n  disableNameSuffixHash: true\n  immutable: true\n", 1)
		overridden = strings.Replace(overridden,
			"    disableNameSuffixHash: true\n", "    disableNameSuffixHash: true\n    immutable: false\n", 1)

		_, err := EnsureFirmwareGenerator(overridden, "site", false)
		require.ErrorContains(t, err, "immutable")
	})
}

// The firmware reference must stay inside the worker's templateRefs even when
// the empty flow list shares its line with the parent entry dash: inserting at
// the line's leading indentation would create a new spec.nodes entry.
func TestFirmwareReferenceInFlowStyleList(t *testing.T) {
	const (
		worker  = "worker.example.test"
		content = `kind: ClusterInstance
spec:
  nodes:
  - hostName: control.example.test
    role: master
  - templateRefs: []
    hostName: worker.example.test
    role: worker
`
	)

	wired, err := EnsureFirmwareReference(content, worker, "site")
	require.NoError(t, err)

	var document struct {
		Spec struct {
			Nodes []templateRefs `yaml:"nodes"`
		}
	}

	require.NoError(t, yaml.Unmarshal([]byte(wired), &document))
	require.Len(t, document.Spec.Nodes, 2, "the edit must not add spec.nodes entries")
	require.Equal(t, templateRef{Name: FirmwareConfigMap, Namespace: "site"}, document.Spec.Nodes[1].TemplateRefs[0])

	again, err := EnsureFirmwareReference(wired, worker, "site")
	require.NoError(t, err)
	require.Equal(t, wired, again)
}

func TestFirmwareReferenceOnExistingReadd(t *testing.T) {
	const (
		worker  = "worker.example.test"
		content = `kind: ClusterInstance
spec:
  nodes:
  - hostName: control.example.test
    role: master
  - hostName: worker.example.test
    role: worker
    templateRefs:
    - name: node-template
      namespace: open-cluster-management
`
	)

	saved, err := ExtractWorkerBlock(content, worker)
	require.NoError(t, err)

	removed, err := RemoveWorkerBlock(content, worker)
	require.NoError(t, err)
	require.NotContains(t, removed, FirmwareConfigMap)

	readded, err := ReAddWorkerBlock(removed, saved, worker)
	require.NoError(t, err)

	wired, err := EnsureFirmwareReference(readded, worker, "site")
	require.NoError(t, err)
	require.Contains(t, wired, "- name: node-template\n      namespace: open-cluster-management")
	require.Contains(t, wired, "- name: "+FirmwareConfigMap+"\n      namespace: \"site\"")

	again, err := EnsureFirmwareReference(wired, worker, "site")
	require.NoError(t, err)
	require.Equal(t, wired, again)

	_, err = EnsureFirmwareReference(wired, worker, "wrong-site")
	require.ErrorContains(t, err, "conflicting templateRef")

	stripped, err := RemoveWorkerBlock(wired, worker)
	require.NoError(t, err)
	require.Equal(t, removed, stripped, "only the re-added worker should gain the reference")
}
