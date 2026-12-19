package qualityreplay

// Semantics_version tolerance (review finding, AK-3): korpusová semantika
// „absencia nie je protidôkaz" sa verzuje aditívnym poľom `semantics_version`
// v manifeste a prenáša sa do metrics.json/baseline. Staršie korpusy (v2/v3)
// pole NEMUSIA mať — loader ich musí načítať rovnako ako doteraz a ich výstup
// musí zostať bajtovo nezmenený (zero-drift), inak by sa zmenil frozen SHA
// všetkých troch korpusov, nielen golden.
//
// Tento test drží obe strany kontraktu:
//   - neprítomné pole = prázdna hodnota, výstup bez kľúča (omitempty);
//   - prítomné pole = hodnota prejde manifest → MetricsFile → JSON baseline.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// semanticsCorpusRoots — tri verzované korpusy (cesta v package); v2/v3 musia
// načítať bez poľa, golden ho nesie.
var semanticsCorpusRoots = []struct {
	name string
	dir  string
}{
	{"golden", "../../tools/claim-audit/golden"},
	{"corpus-v2", "../../tools/claim-audit/corpus-v2"},
	{"corpus-v3", "../../tools/claim-audit/corpus-v3"},
}

// TestSemanticsVersionAbsentIsTolerated — mini korpus bez poľa sa načíta a
// metrics.json bez hodnoty NESIE kľúč semantics_version (omitempty).
func TestSemanticsVersionAbsentIsTolerated(t *testing.T) {
	dir := copyMiniCorpus(t)
	corpus, err := LoadCorpus(dir)
	if err != nil {
		t.Fatalf("LoadCorpus (manifest bez semantics_version): %v", err)
	}
	if got := corpus.Manifest.SemanticsVersion; got != "" {
		t.Fatalf("semantics_version = %q, čakám prázdne (pole neprítomné)", got)
	}
	file := MetricsFile{SchemaVersion: MetricsSchemaVersion, CorpusDigest: "digest", FreezeTS: "2026-01-01T00:00:00Z"}
	assertSemanticsKeyAbsent(t, file)
	if got := file.SemanticsVersion; got != "" {
		t.Fatalf("MetricsFile.semantics_version = %q, čakám prázdne", got)
	}
}

// TestSemanticsVersionPresentPropagates — manifest s poľom → Corpus.Manifest
// nesie hodnotu a MetricsFile ju vynesie do JSON výstupu (baseline provenance).
func TestSemanticsVersionPresentPropagates(t *testing.T) {
	dir := copyMiniCorpus(t)
	man := readManifestForTest(t, dir)
	man.SemanticsVersion = SemanticsAbsenceNotProofV1
	writeManifestForTest(t, dir, man)

	corpus, err := LoadCorpus(dir)
	if err != nil {
		t.Fatalf("LoadCorpus (manifest so semantics_version): %v", err)
	}
	if got := corpus.Manifest.SemanticsVersion; got != SemanticsAbsenceNotProofV1 {
		t.Fatalf("semantics_version = %q, čakám %q", got, SemanticsAbsenceNotProofV1)
	}
	replay, err := corpus.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	file := corpus.MetricsFile(replay)
	if file.SemanticsVersion != SemanticsAbsenceNotProofV1 {
		t.Fatalf("MetricsFile.semantics_version = %q, čakám %q", file.SemanticsVersion, SemanticsAbsenceNotProofV1)
	}
	data, err := MarshalMetricsFile(file)
	if err != nil {
		t.Fatalf("MarshalMetricsFile: %v", err)
	}
	if !strings.Contains(string(data), `"semantics_version": "`+SemanticsAbsenceNotProofV1+`"`) {
		t.Fatalf("metrics.json neobsahuje semantics_version:\n%s", string(data))
	}
	// Poradie kľúčov je súčasťou deterministického výstupu: semantics_version
	// ide po freeze_ts a pred metrics (rovnaké poradie ako MetricsFile).
	if strings.Index(string(data), "semantics_version") > strings.Index(string(data), `"metrics"`) {
		t.Fatalf("semantics_version musí byť pred metrics:\n%s", string(data))
	}
}

// TestSemanticsVersionRealCorpora — golden nesie absence-not-proof/v1, v2/v3
// (staršie baseline bez poľa) sa načítajú s prázdnou hodnotou = tolerancia
// reálnych artefaktov, nie len syntetického mini korpusu.
func TestSemanticsVersionRealCorpora(t *testing.T) {
	for _, tc := range semanticsCorpusRoots {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := os.Stat(tc.dir); err != nil {
				t.Skipf("korpus %s nie je dostupný (%v)", tc.dir, err)
			}
			corpus, err := LoadCorpus(tc.dir)
			if err != nil {
				t.Fatalf("LoadCorpus(%s): %v", tc.dir, err)
			}
			got := corpus.Manifest.SemanticsVersion
			if tc.name == "golden" {
				if got != SemanticsAbsenceNotProofV1 {
					t.Fatalf("golden semantics_version = %q, čakám %q (absence-not-proof/v1)", got, SemanticsAbsenceNotProofV1)
				}
				return
			}
			if got != "" {
				t.Fatalf("%s semantics_version = %q, čakám prázdne (staršia baseline)", tc.name, got)
			}
		})
	}
}

// assertSemanticsKeyAbsent — metrics.json bez deklarácie nesmie obsahovať kľúč
// (omitempty), inak by v2/v3 výstup prestal byť bajtovo identický s baseline.
func assertSemanticsKeyAbsent(t *testing.T, file MetricsFile) {
	t.Helper()
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatalf("marshal MetricsFile: %v", err)
	}
	if strings.Contains(string(data), "semantics_version") {
		t.Fatalf("metrics.json nesmie niesť semantics_version bez deklarácie: %s", string(data))
	}
}

// readManifestForTest — manifest z kópie korpusu ako typovaná štruktúra.
func readManifestForTest(t *testing.T, dir string) Manifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var man Manifest
	if err := json.Unmarshal(raw, &man); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	return man
}

// writeManifestForTest — zapíš manifest späť (files[] SHA záznamy ostávajú
// nedotknuté; mení sa len top-level pole).
func writeManifestForTest(t *testing.T, dir string, man Manifest) {
	t.Helper()
	data, err := json.Marshal(man)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
