//go:build unit_test

package transform

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestScaleEditsStayInsideMiddleWorker(t *testing.T) {
	const (
		prefix = `kind: ClusterInstance
spec:
  nodes:
  - hostName: before.example.test
    role: master
`
		worker = `  - hostName: target.example.test
    role: worker
    ironicInspect: "disabled"
    extraAnnotations:
      BareMetalHost:
        inspect.metal3.io: disabled
`
		suffix = `
  # Keep this comment next to the following worker.
  - hostName: after.example.test
    role: worker
    extraAnnotations:
      BareMetalHost:
        inspect.metal3.io: disabled
    pruneManifests:
    - apiVersion: metal3.io/v1alpha1
      kind: BareMetalHost
  pullSecretRef:
    name: pull-secret
`
		target = "target.example.test"
	)

	content := prefix + worker + suffix

	saved, err := ExtractWorkerBlock(content, target)
	if err != nil || saved.Text != worker {
		t.Fatalf("extracted %q, err = %v; want only the target node", saved.Text, err)
	}

	annotated, err := PrepAnnotate(content, target)
	if err != nil || !strings.HasPrefix(annotated, prefix) || !strings.HasSuffix(annotated, suffix) {
		t.Fatalf("annotation touched a neighboring node: %v\n%s", err, annotated)
	}

	pruned, err := PrepPrune(annotated, target)
	if err != nil || !strings.HasPrefix(pruned, prefix) || !strings.HasSuffix(pruned, suffix) {
		t.Fatalf("prune touched a neighboring node: %v\n%s", err, pruned)
	}

	removed, err := RemoveWorkerBlock(pruned, target)
	if err != nil || removed != prefix+suffix {
		t.Fatalf("removed more than the intended worker: %v\n%s", err, removed)
	}

	readded, err := ReAddWorkerBlock(removed, saved, target)
	if err != nil || readded != content {
		t.Fatalf("did not restore the worker at its original position: %v\n%s", err, readded)
	}

	if _, err := RemoveWorkerBlock(content, "before.example.test"); err == nil {
		t.Fatal("remove accepted a control-plane node")
	}
}

const (
	testWorkerHostname = "worker-1.oai-cwl.ebc3.bos2.lab"
	fixtureCI          = "testdata/clusterinstance.yaml"
	fixtureHFS         = "testdata/host-firmware-settings.yaml"
)

// loadFixture reads a testdata file.
func loadFixture(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read fixture %s: %v", path, err)
	}

	return string(content)
}

// TestExtractWorkerBlock verifies that extraction returns the exact worker node block,
// bounded by the node list-item marker and the cluster-level pullSecretRef.
func TestExtractWorkerBlock(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	block, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	if !strings.HasPrefix(block.Text, "  - automatedCleaningMode: metadata\n") {
		t.Errorf("extracted block does not start at the node list-item marker")
	}

	if !strings.Contains(block.Text, "hostName: "+testWorkerHostname) {
		t.Errorf("extracted block does not contain the worker hostName")
	}

	if !strings.Contains(block.Text, "bmcAddress: idrac-virtualmedia://192.168.34.241/") {
		t.Errorf("extracted block does not contain the worker bmcAddress")
	}

	if strings.Contains(block.Text, "pullSecretRef") {
		t.Errorf("extracted block must not contain the cluster-level pullSecretRef")
	}
}

// TestExtractWorkerBlockNotFound verifies the failure on an unknown host.
func TestExtractWorkerBlockNotFound(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	if _, err := ExtractWorkerBlock(content, "worker-42.example.com"); err == nil {
		t.Fatal("expected an error for an unknown worker hostname")
	}
}

// TestPrepAnnotate verifies commit A of the documented flow: exactly the BMAC
// remove-agent annotation is added, nothing else changes (no pruneManifests yet).
func TestPrepAnnotate(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	if got := strings.Count(annotated, "bmac.agent-install.openshift.io/remove-agent-and-node-on-delete"); got != 1 {
		t.Errorf("remove-agent annotation count = %d, want 1", got)
	}

	if strings.Contains(annotated, "pruneManifests") {
		t.Error("commit A must not add pruneManifests")
	}

	// Only additive: nothing from the original content may disappear.
	for _, line := range strings.Split(content, "\n") {
		if line == "" {
			continue
		}

		if strings.Count(content, line) != strings.Count(annotated, line) {
			t.Errorf("original line %q count changed: %d -> %d",
				line, strings.Count(content, line), strings.Count(annotated, line))
		}
	}
}

// TestPrepAnnotateIdempotencyGuard verifies a second annotate fails instead of duplicating.
func TestPrepAnnotateIdempotencyGuard(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	if _, err := PrepAnnotate(annotated, testWorkerHostname); err == nil {
		t.Fatal("expected an error when annotating an already-annotated file")
	}
}

func TestPrepAnnotatePreservesInheritedBMHAnnotations(t *testing.T) {
	content := `kind: ClusterInstance
spec:
  extraAnnotations:
    BareMetalHost:
      example.org/retained: "yes"
  nodes:
  - hostName: target.example.test
    role: worker
    extraAnnotations:
      Agent:
        inspect.metal3.io: disabled
`

	annotated, err := PrepAnnotate(content, "target.example.test")
	if err != nil {
		t.Fatal(err)
	}

	block, err := findWorkerBlock(annotated, "target.example.test")
	if err != nil {
		t.Fatal(err)
	}

	hosts := field(field(block.mapping, "extraAnnotations"), "BareMetalHost")
	for key, want := range map[string]string{removeAgentAnnotationKey: "true", "example.org/retained": "yes"} {
		if got := field(hosts, key); got == nil || got.Value != want {
			t.Fatalf("missing %s: %s in %s", key, want, annotated)
		}
	}
}

// A flow mapping cannot be updated by prepending a block entry.
func TestPrepAnnotateRejectsUnsupportedLayouts(t *testing.T) {
	for name, content := range map[string]string{
		"flow mapping": `kind: ClusterInstance
spec:
  nodes:
  - hostName: target.example.test
    role: worker
    extraAnnotations:
      BareMetalHost: {inspect.metal3.io: disabled}
`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PrepAnnotate(content, "target.example.test"); err == nil {
				t.Fatal("expected an error for an annotation layout a line insertion cannot edit")
			}
		})
	}
}

// TestRemoveWorkerBlockRejectsLeftoverAlias verifies a removal that would strip a
// YAML anchor still referenced by another node is rejected.
func TestRemoveWorkerBlockRejectsLeftoverAlias(t *testing.T) {
	content := `kind: ClusterInstance
spec:
  nodes:
  - hostName: target.example.test
    role: worker
    nodeLabels: &shared-labels
      node-role.kubernetes.io/worker: ''
  - hostName: other.example.test
    role: worker
    nodeLabels: *shared-labels
`
	if _, err := RemoveWorkerBlock(content, "target.example.test"); err == nil {
		t.Fatal("expected an error when removal leaves an unresolved alias")
	}
}

func TestRemovalRejectsOnlyAliasesBoundToRemovedWorker(t *testing.T) {
	const source = `kind: ClusterInstance
spec:
  nodes:
  - hostName: first
    role: worker
    nodeLabels: &pool {pool: first}
  - hostName: target
    role: worker
    nodeLabels: &pool {pool: target}
    annotation: *pool
  - hostName: last
    role: worker
    nodeLabels: *pool
`
	if _, err := RemoveWorkerBlock(source, "target"); err == nil || !strings.Contains(err.Error(), "*pool") {
		t.Fatalf("expected removal to reject rebinding *pool to the first worker, got %v", err)
	}

	// The final alias now resolves to the last worker's own anchor. The other
	// alias is inside the removed target; neither should block this removal.
	independent := strings.Replace(source, "    nodeLabels: *pool",
		"    nodeLabels: &pool {pool: last}\n    annotation: *pool", 1)
	if _, err := RemoveWorkerBlock(independent, "target"); err != nil {
		t.Fatalf("removal rejected independent aliases: %v", err)
	}
}

func TestPrunePreservesTrailingScalar(t *testing.T) {
	const source = `kind: ClusterInstance
spec:
  nodes:
  - hostName: target
    role: worker
    extraAnnotations:
      BareMetalHost:
        inspect.metal3.io: disabled
        note: STYLE
          text

  # Next worker
  - hostName: next
    role: worker
`
	for _, style := range []string{"|+", ">+"} {
		content := strings.Replace(source, "STYLE", style, 1)

		annotated, err := PrepAnnotate(content, "target")
		if err != nil {
			t.Fatal(err)
		}

		pruned, err := PrepPrune(annotated, "target")
		if err != nil {
			t.Fatal(err)
		}

		block, err := findWorkerBlock(pruned, "target")
		if err != nil {
			t.Fatal(err)
		}

		annotations := field(field(block.mapping, "extraAnnotations"), "BareMetalHost")

		note := field(annotations, "note")
		if note == nil || note.Kind != yaml.ScalarNode || note.Value != "text\n\n" {
			t.Fatalf("%s: prune changed the annotation: %+v", style, note)
		}

		saved, err := ExtractWorkerBlock(content, "target")
		if err != nil {
			t.Fatal(err)
		}

		removed, err := RemoveWorkerBlock(pruned, "target")
		if err != nil {
			t.Fatal(err)
		}

		restored, err := ReAddWorkerBlock(removed, saved, "target")
		if err != nil || restored != strings.Replace(content, saved.Text, saved.Text+"    ironicInspect: \"disabled\"\n", 1) {
			t.Fatalf("%s: remove/re-add did not restore the original bytes: %v", style, err)
		}
	}
}

// TestPrepPrune verifies commit B of the documented flow: on an annotated content it
// adds exactly the node-level pruneManifests entry at the tail of the worker block.
func TestPrepPrune(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	pruned, err := PrepPrune(annotated, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepPrune failed: %v", err)
	}

	if got := strings.Count(pruned, "bmac.agent-install.openshift.io/remove-agent-and-node-on-delete"); got != 1 {
		t.Errorf("remove-agent annotation count = %d, want 1 (commit A must survive)", got)
	}

	if got := strings.Count(pruned, "    pruneManifests:\n"); got != 1 {
		t.Errorf("pruneManifests count = %d, want 1", got)
	}

	if !strings.Contains(pruned, "      kind: BareMetalHost\n  pullSecretRef:") {
		t.Errorf("pruneManifests is not inserted at the tail of the last node block")
	}

	// Only additive: nothing from the annotated content may disappear.
	for _, line := range strings.Split(annotated, "\n") {
		if line == "" {
			continue
		}

		if strings.Count(annotated, line) != strings.Count(pruned, line) {
			t.Errorf("annotated line %q count changed: %d -> %d",
				line, strings.Count(annotated, line), strings.Count(pruned, line))
		}
	}
}

// TestPrepPruneSequenceEnforcement verifies that the prune transform refuses to run on
// a content that does not carry the commit-A annotation: the documented flow requires
// annotate -> verify on the live BMH -> prune, in that order.
func TestPrepPruneSequenceEnforcement(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	if _, err := PrepPrune(content, testWorkerHostname); err == nil {
		t.Fatal("expected an error when pruning without the commit-A annotation")
	}
}

// TestPrepPruneIdempotencyGuard verifies a second prune fails instead of duplicating.
func TestPrepPruneIdempotencyGuard(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	pruned, err := PrepPrune(annotated, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepPrune failed: %v", err)
	}

	if _, err := PrepPrune(pruned, testWorkerHostname); err == nil {
		t.Fatal("expected an error when pruning an already-pruned file")
	}

	quoted := strings.Replace(pruned, "    pruneManifests:", `    "pruneManifests":`, 1)
	if _, err := PrepPrune(quoted, testWorkerHostname); err == nil {
		t.Fatal("expected the same rejection for a quoted pruneManifests key")
	}
}

// Re-add restores the worker at its original position with only inspection disabled.
func TestRemoveReAddRoundTrip(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	saved, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	removed, err := RemoveWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("RemoveWorkerBlock failed: %v", err)
	}

	if strings.Contains(removed, testWorkerHostname) {
		t.Error("removed content still contains the worker hostname")
	}

	if len(removed) != len(content)-len(saved.Text) {
		t.Errorf("remove did not delete exactly the saved block's bytes")
	}

	readded, err := ReAddWorkerBlock(removed, saved, testWorkerHostname)
	if err != nil {
		t.Fatalf("ReAddWorkerBlock failed: %v", err)
	}

	want := strings.Replace(content, saved.Text, saved.Text+"    ironicInspect: \"disabled\"\n", 1)
	if readded != want {
		t.Error("re-add changed more than the worker's inspection field")
	}
}

func TestStagedPruneAndInspection(t *testing.T) {
	const (
		worker = "target"
		source = `kind: ClusterInstance
spec:
  nodes:
  - hostName: target
    role: worker
    ironicInspect: '' # preserve this
    pruneManifests:
      - apiVersion: example.org/v1
        kind: Other
  pullSecretRef: {}
`
	)

	saved, err := ExtractWorkerBlock(source, worker)
	if err != nil {
		t.Fatal(err)
	}

	annotated, err := PrepAnnotate(source, worker)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := PrepInfraEnvPrune(annotated, worker); err == nil {
		t.Fatal("InfraEnv pruned before BMH")
	}

	bmh, err := PrepPrune(annotated, worker)
	if err != nil || strings.Contains(bmh, "kind: InfraEnv") {
		t.Fatalf("BMH-only commit: %s, %v", bmh, err)
	}

	both, err := PrepInfraEnvPrune(bmh, worker)
	if err != nil {
		t.Fatal(err)
	}

	block, err := findWorkerBlock(both, worker)
	if err != nil {
		t.Fatal(err)
	}

	entries := field(block.mapping, "pruneManifests").Content
	if len(entries) != 3 || field(entries[0], "kind").Value != "InfraEnv" ||
		field(entries[1], "kind").Value != "BareMetalHost" || field(entries[2], "kind").Value != "Other" {
		t.Fatalf("unexpected staged prune entries:\n%s", both)
	}

	removed, err := RemoveWorkerBlock(both, worker)
	if err != nil {
		t.Fatal(err)
	}

	restored, err := ReAddWorkerBlock(removed, saved, worker)
	if err != nil || restored != strings.Replace(source, "''", `"disabled"`, 1) {
		t.Fatalf("unexpected re-add: %s, %v", restored, err)
	}
}

func TestPrunePreservesMergedWorkerList(t *testing.T) {
	const source = `kind: ClusterInstance
spec:
  nodes:
  - hostName: other
    role: worker
    unused: &defaults
      pruneManifests:
      - apiVersion: example.org/v1
        kind: Keep
  - hostName: target
    role: worker
    <<: *defaults
`

	annotated, err := PrepAnnotate(source, "target")
	if err != nil {
		t.Fatal(err)
	}

	pruned, err := PrepPrune(annotated, "target")
	if err != nil {
		t.Fatal(err)
	}

	block, err := findWorkerBlock(pruned, "target")
	if err != nil {
		t.Fatal(err)
	}

	entries := field(block.mapping, "pruneManifests").Content
	if len(entries) != 2 || field(entries[0], "kind").Value != "Keep" {
		t.Fatalf("merged prune list was shadowed: %s", pruned)
	}
}

func TestReAddBlankIronicInspect(t *testing.T) {
	const source = "kind: ClusterInstance\nspec:\n  nodes:\n  - hostName: target\n    role: worker\n" +
		"    ironicInspect: # default\n"

	saved, err := ExtractWorkerBlock(source, "target")
	if err != nil {
		t.Fatal(err)
	}

	removed, err := RemoveWorkerBlock(source, "target")
	if err != nil {
		t.Fatal(err)
	}

	restored, err := ReAddWorkerBlock(removed, saved, "target")

	want := strings.Replace(source, "ironicInspect:", `ironicInspect: "disabled"`, 1)
	if err != nil || restored != want {
		t.Fatalf("blank inspection field: got %q, err %v; want %q", restored, err, want)
	}
}

// TestReAddWorkerBlockAlreadyPresent verifies the guard against double re-add.
func TestReAddWorkerBlockAlreadyPresent(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	saved, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	if _, err := ReAddWorkerBlock(content, saved, testWorkerHostname); err == nil {
		t.Fatal("expected an error when re-adding an already-present worker")
	}
}

// TestFlipFirmwareValues verifies the values flip in the HFS template.
func TestFlipFirmwareValues(t *testing.T) {
	content := loadFixture(t, fixtureHFS)

	flipped, err := FlipFirmwareValues(content, map[string]string{
		"ProcCStates": "Disabled",
		"ProcC1E":     "Disabled",
	})
	if err != nil {
		t.Fatalf("FlipFirmwareValues failed: %v", err)
	}

	if !strings.Contains(flipped, `ProcCStates: "Disabled"`) {
		t.Error("ProcCStates not flipped to Disabled")
	}

	if !strings.Contains(flipped, `ProcC1E: "Disabled"`) {
		t.Error("ProcC1E not flipped to Disabled")
	}

	if strings.Contains(flipped, `"Enabled"`) {
		t.Error("no Enabled value may remain after flipping both payload keys")
	}

	// Flipping back must restore the original content.
	back, err := FlipFirmwareValues(flipped, map[string]string{
		"ProcCStates": "Enabled",
		"ProcC1E":     "Enabled",
	})
	if err != nil {
		t.Fatalf("FlipFirmwareValues (revert) failed: %v", err)
	}

	if back != content {
		t.Error("values flip is not an exact round trip")
	}
}

// TestFlipFirmwareValuesUnknownKey verifies the failure on an unknown setting.
func TestFlipFirmwareValuesUnknownKey(t *testing.T) {
	content := loadFixture(t, fixtureHFS)

	if _, err := FlipFirmwareValues(content, map[string]string{"ThisSettingDoesNotExist": "Enabled"}); err == nil {
		t.Fatal("expected an error for an unknown firmware setting")
	}
}

func TestRedfishAddressFromWorkerBlock(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	block, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	host, system, err := RedfishAddress(block.Text, "")
	if err != nil {
		t.Fatalf("RedfishAddress failed: %v", err)
	}

	if host != "192.168.34.241" {
		t.Errorf("parsed BMC host = %q, want 192.168.34.241", host)
	}

	if system != "System.Embedded.1" {
		t.Errorf("parsed Redfish system = %q, want System.Embedded.1", system)
	}
}

// A quoted bmcAddress is the same YAML value and must parse the same way.
func TestRedfishAddressReadsQuotedValue(t *testing.T) {
	content := `kind: ClusterInstance
spec:
  nodes:
  - hostName: target.example.test
    role: worker
    bmcAddress: "idrac-virtualmedia://192.168.34.241/redfish/v1/Systems/System.Embedded.1"
`

	block, err := ExtractWorkerBlock(content, "target.example.test")
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	host, system, err := RedfishAddress(block.Text, "")
	if err != nil || host != "192.168.34.241" || system != "System.Embedded.1" {
		t.Errorf("RedfishAddress(quoted) = %q, %q, %v; want the parsed host and system", host, system, err)
	}
}

func TestRedfishHostOverride(t *testing.T) {
	const override = "bmc.example.test"
	for _, block := range []string{
		"    bmcAddress: idrac-virtualmedia://other.example.test/redfish/v1/Systems/1",
		"    bmcAddress: redfish://other.example.test/redfish/v1/Systems/1",
	} {
		if host, _, err := RedfishAddress(block, override); err != nil || host != override {
			t.Errorf("RedfishAddress(%q, %q) = %q, %v; want the override", block, override, host, err)
		}
	}
}

// An explicit port or an IPv6 address in bmcAddress must reach the endpoint the
// site declared, not a default-port rewrite of the hostname.
func TestRedfishAddressKeepsPortAndIPv6(t *testing.T) {
	for _, testCase := range []struct {
		address string
		want    string
	}{
		{"redfish://bmc.example.test:8443/redfish/v1/Systems/1", "bmc.example.test:8443"},
		{"idrac-virtualmedia://[fd00:1::1]:443/redfish/v1/Systems/System.Embedded.1", "[fd00:1::1]:443"},
		{"idrac-virtualmedia://192.168.34.241/redfish/v1/Systems/System.Embedded.1", "192.168.34.241"},
	} {
		content := "kind: ClusterInstance\nspec:\n  nodes:\n  - hostName: target.example.test\n" +
			"    role: worker\n    bmcAddress: " + testCase.address + "\n"

		block, err := ExtractWorkerBlock(content, "target.example.test")
		if err != nil {
			t.Fatalf("ExtractWorkerBlock failed: %v", err)
		}

		host, _, err := RedfishAddress(block.Text, "")
		if err != nil || host != testCase.want {
			t.Errorf("RedfishAddress(%q) = %q, %v; want endpoint %q", testCase.address, host, err, testCase.want)
		}
	}
}

// TestImageSetFromClusterInstance verifies the imageSet reference parsing.
func TestImageSetFromClusterInstance(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	imageSet, err := ImageSetFromClusterInstance(content)
	if err != nil {
		t.Fatalf("ImageSetFromClusterInstance failed: %v", err)
	}

	if imageSet != "img4.22.22-x86-64-appsub" {
		t.Errorf("imageSet = %q, want img4.22.22-x86-64-appsub", imageSet)
	}

	if _, err := ImageSetFromClusterInstance("kind: ConfigMap\n"); err == nil {
		t.Error("expected an error for a non-ClusterInstance document")
	}
}

// TestImageSetVersion verifies the version extraction out of imageSet names.
func TestImageSetVersion(t *testing.T) {
	for name, want := range map[string]string{
		"5.0":                      "5.0",
		"4.22.22":                  "4.22.22",
		"img4.22.22-x86-64-appsub": "4.22.22",
		"img5.0.1-x86-64-appsub":   "5.0.1",
		"img4.22.0-0.nightly-2026-10-27-151330-x86-64": "4.22.0",
	} {
		got, err := ImageSetVersion(name)
		if err != nil || got != want {
			t.Errorf("ImageSetVersion(%q) = %q, %v; want %q", name, got, err, want)
		}
	}

	for _, name := range []string{"future-release", "5.x", "img", "img4.x-nightly"} {
		if _, err := ImageSetVersion(name); err == nil {
			t.Errorf("expected an error for non-version name %q", name)
		}
	}
}

// TestMajorMinor verifies the major.minor reduction.
func TestMajorMinor(t *testing.T) {
	for version, want := range map[string]string{
		"4.22.22": "4.22",
		"5.0.1":   "5.0",
		"5.0":     "5.0",
	} {
		got, err := MajorMinor(version)
		if err != nil || got != want {
			t.Errorf("MajorMinor(%q) = %q, %v; want %q", version, got, err, want)
		}
	}

	if _, err := MajorMinor("5"); err == nil {
		t.Error("expected an error for a version without a minor part")
	}
}
