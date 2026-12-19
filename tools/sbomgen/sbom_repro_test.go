package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sbomDocument is the subset of a CycloneDX 1.6 document the assertions need.
type sbomDocument struct {
	Schema       string          `json:"$schema"`
	BOMFormat    string          `json:"bomFormat"`
	SpecVersion  string          `json:"specVersion"`
	SerialNumber string          `json:"serialNumber"`
	Version      int             `json:"version"`
	Metadata     map[string]any  `json:"metadata"`
	Components   []sbomComponent `json:"components"`
}

// sbomComponent is the subset of a CycloneDX component the assertions need.
type sbomComponent struct {
	Type     string `json:"type"`
	BOMRef   string `json:"bom-ref"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	PURL     string `json:"purl"`
	Licenses []struct {
		License struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"license"`
	} `json:"licenses"`
	Properties []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"properties"`
}

// repoRoot returns the root directory of the enclosing Go module.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := moduleRoot()
	if err != nil {
		t.Fatalf("locate module root: %v", err)
	}
	return root
}

// readDocument parses one CycloneDX document from disk.
func readDocument(t *testing.T, path string) sbomDocument {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc sbomDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return doc
}

// TestGenerateByteIdentical proves AK-3 at the generator level
// two runs on the same module graph produce byte-identical artefacts.
func TestGenerateByteIdentical(t *testing.T) {
	root := repoRoot(t)
	first, err := generate(root)
	if err != nil {
		t.Fatalf("first generation: %v", err)
	}
	second, err := generate(root)
	if err != nil {
		t.Fatalf("second generation: %v", err)
	}
	if !bytes.Equal(first.sbom, second.sbom) {
		t.Errorf("docs/sbom.cdx.json is not reproducible across runs")
	}
	if !bytes.Equal(first.notices, second.notices) {
		t.Errorf("THIRD_PARTY_NOTICES.md is not reproducible across runs")
	}
}

// TestCommittedArtefactsAreCurrent fails when the committed files drifted from
// the generator output. Fix by running `make sbom`.
func TestCommittedArtefactsAreCurrent(t *testing.T) {
	root := repoRoot(t)
	generated, err := generate(root)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	committedSBOM, err := os.ReadFile(filepath.Join(root, "docs", "sbom.cdx.json"))
	if err != nil {
		t.Fatalf("read committed sbom: %v", err)
	}
	committedNotices, err := os.ReadFile(filepath.Join(root, "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatalf("read committed notices: %v", err)
	}
	if !bytes.Equal(committedSBOM, generated.sbom) {
		t.Errorf("docs/sbom.cdx.json is stale — run: make sbom")
	}
	if !bytes.Equal(committedNotices, generated.notices) {
		t.Errorf("THIRD_PARTY_NOTICES.md is stale — run: make sbom")
	}
}

// TestSBOMHeader asserts the document identity required by: a
// CycloneDX 1.6 document with a deterministic serial number and no timestamp.
func TestSBOMHeader(t *testing.T) {
	doc := readDocument(t, filepath.Join(repoRoot(t), "docs", "sbom.cdx.json"))
	if doc.BOMFormat != bomFormatValue {
		t.Errorf("bomFormat = %q, want %q", doc.BOMFormat, bomFormatValue)
	}
	if doc.SpecVersion != specVersionValue {
		t.Errorf("specVersion = %q, want %q", doc.SpecVersion, specVersionValue)
	}
	if !strings.HasPrefix(doc.SerialNumber, "urn:uuid:") {
		t.Errorf("serialNumber = %q, want urn:uuid: prefix", doc.SerialNumber)
	}
	if _, ok := doc.Metadata["timestamp"]; ok {
		t.Errorf("metadata.timestamp must be absent so regeneration is byte-identical")
	}
	if doc.Version != bomVersion {
		t.Errorf("version = %d, want %d", doc.Version, bomVersion)
	}
}

// TestSBOMDirectModulesPresent asserts that every direct go.mod requirement is
// a component of the document.
func TestSBOMDirectModulesPresent(t *testing.T) {
	root := repoRoot(t)
	_, reqs, err := parseGoMod(root)
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}
	doc := readDocument(t, filepath.Join(root, "docs", "sbom.cdx.json"))
	present := make(map[string]bool, len(doc.Components))
	for _, item := range doc.Components {
		present[item.Name] = true
	}
	missing := make([]string, 0, 4)
	direct := 0
	for _, req := range reqs {
		if !req.indirect {
			direct++
		}
		if !present[req.path] {
			missing = append(missing, req.path)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("modules missing from docs/sbom.cdx.json: %s", strings.Join(missing, ", "))
	}
	if direct == 0 {
		t.Fatalf("go.mod reported no direct requirements — parser regression")
	}
}

// TestSBOMNoInternalDomains asserts that no internal domain leaks into either
// artefact (AK-2).
func TestSBOMNoInternalDomains(t *testing.T) {
	root := repoRoot(t)
	forbidden := []string{"grat" + "ex", "ashlin"}
	for _, name := range []string{filepath.Join("docs", "sbom.cdx.json"), "THIRD_PARTY_NOTICES.md"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		lower := strings.ToLower(string(data))
		for _, needle := range forbidden {
			if strings.Contains(lower, needle) {
				t.Errorf("%s contains internal domain fragment %q", name, needle)
			}
		}
	}
}

// TestSBOMNoCopyleft asserts that no component carries a copyleft license.
func TestSBOMNoCopyleft(t *testing.T) {
	doc := readDocument(t, filepath.Join(repoRoot(t), "docs", "sbom.cdx.json"))
	for _, item := range doc.Components {
		for _, choice := range item.Licenses {
			id := choice.License.ID
			if strings.Contains(id, "GPL") {
				t.Errorf("copyleft license %q on component %s", id, item.Name)
			}
		}
	}
}

// TestComponentCountsMatch asserts that the SBOM, the notices table and go.mod
// all describe the same component set.
func TestComponentCountsMatch(t *testing.T) {
	root := repoRoot(t)
	_, reqs, err := parseGoMod(root)
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}
	doc := readDocument(t, filepath.Join(root, "docs", "sbom.cdx.json"))

	goCount := 0
	for _, item := range doc.Components {
		if componentClass(item) != "" {
			goCount++
		}
	}
	if goCount != len(reqs) {
		t.Errorf("Go components = %d, go.mod requirements = %d", goCount, len(reqs))
	}

	want := len(reqs) + len(vendorAssets) + 1
	if len(doc.Components) != want {
		t.Errorf("components = %d, want %d (go.mod + vendored + container)", len(doc.Components), want)
	}

	notices, err := os.ReadFile(filepath.Join(root, "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatalf("read notices: %v", err)
	}
	if rows := countNoticeRows(string(notices)); rows != len(doc.Components) {
		t.Errorf("notices rows = %d, sbom components = %d", rows, len(doc.Components))
	}
}

// componentClass returns the recorded module class of a component, or an empty
// string when the component is not a Go module.
func componentClass(item sbomComponent) string {
	for _, prop := range item.Properties {
		if prop.Name == moduleClassProperty {
			return prop.Value
		}
	}
	return ""
}

// countNoticeRows counts the table rows of THIRD_PARTY_NOTICES.md.
func countNoticeRows(text string) int {
	rows := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, rowPrefix) {
			rows++
		}
	}
	return rows
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
