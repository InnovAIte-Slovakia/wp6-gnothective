package qualityreplay

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadCorpusMini — loader načíta syntetický mini korpus: 6 investigácií
// zoradených podľa ID, počty sedia s manifestom, digest je stabilný.
func TestLoadCorpusMini(t *testing.T) {
	c, err := LoadCorpus(filepath.Join("testdata", "mini"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	if got, want := len(c.Investigations), 6; got != want {
		t.Fatalf("investigacii = %d, chcem %d", got, want)
	}
	for i := 1; i < len(c.Investigations); i++ {
		if c.Investigations[i-1].InvestigationID >= c.Investigations[i].InvestigationID {
			t.Fatalf("poradie nie je striktne vzostupne: %q >= %q",
				c.Investigations[i-1].InvestigationID, c.Investigations[i].InvestigationID)
		}
	}
	if c.Manifest.Counts.WithReport != len(c.Investigations) {
		t.Fatalf("manifest with_report=%d, suborov=%d", c.Manifest.Counts.WithReport, len(c.Investigations))
	}
	// report.json sa musí unmarshalnúť do agentloop.FinalReport (drift check).
	claims := 0
	for _, inv := range c.Investigations {
		if inv.Report == nil {
			t.Fatalf("%s bez reportu", inv.InvestigationID)
		}
		claims += len(inv.Report.Final.Claims)
	}
	if claims != 4 {
		t.Fatalf("claims = %d, chcem 4", claims)
	}
	firstDigest := c.Digest()
	if firstDigest == "" {
		t.Fatalf("digest je prazdny")
	}
	if secondDigest := c.Digest(); secondDigest != firstDigest {
		t.Fatalf("digest nie je stabilny: %q vs %q", firstDigest, secondDigest)
	}
}

// TestLoadCorpusTamperFails — zmena bajtu v korpusovom súbore musí zlyhať na
// SHA-256 (korpus je nemeniteľný; žiadna tichá "oprava" fixture).
func TestLoadCorpusTamperFails(t *testing.T) {
	dir := copyMiniCorpus(t)
	victim := filepath.Join(dir, "corpus", "mini-proven-clean.json")
	data, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	data[0] = '{'
	data = append(data, ' ') // zmena obsahu za koniec objektu (aj tak drift)
	if err := os.WriteFile(victim, data, 0o644); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if _, err := LoadCorpus(dir); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("ocakaval som SHA-256 mismatch, dostal %v", err)
	}
}

// TestLoadCorpusRejectsUnknownSchema — manifest s neznámou schema_version.
func TestLoadCorpusRejectsUnknownSchema(t *testing.T) {
	dir := copyMiniCorpus(t)
	path := filepath.Join(dir, "manifest.json")
	var man Manifest
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if err := json.Unmarshal(raw, &man); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	man.SchemaVersion = 99
	buf, err := json.Marshal(man)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if _, err := LoadCorpus(dir); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("ocakaval som schema_version chybu, dostal %v", err)
	}
}

// TestEvidenceStoreHitMiss — známe id → Material v produkčnej geometrii;
// neznáme id → (Material{}, false, nil) deterministický existence-FAIL.
func TestEvidenceStoreHitMiss(t *testing.T) {
	c, err := LoadCorpus(filepath.Join("testdata", "mini"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	store := c.EvidenceStore()
	mat, ok, err := store.Get(context.Background(), "ev-p1")
	if err != nil || !ok {
		t.Fatalf("hit: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(mat.Raw), "status=500") {
		t.Fatalf("Material.Raw neobsahuje text dovkazu: %q", string(mat.Raw))
	}
	if mat.SourceTool != "loki_query" || mat.SourceQuery == "" {
		t.Fatalf("zdrojova identita chyba: tool=%q query=%q", mat.SourceTool, mat.SourceQuery)
	}
	if mat.Truncated {
		t.Fatalf("kratky dokaz nesmie byt truncated")
	}
	if _, ok, err := store.Get(context.Background(), "ev-unknown"); ok || err != nil {
		t.Fatalf("miss: ok=%v err=%v, chcem false/nil", ok, err)
	}
}

// copyMiniCorpus — kópia mini korpusu do t.TempDir (tamper testy nemenia fixture).
func copyMiniCorpus(t *testing.T) string {
	t.Helper()
	src := filepath.Join("testdata", "mini")
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("read src: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", e.Name(), err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dst, "corpus"), 0o755); err != nil {
		t.Fatalf("mkdir corpus: %v", err)
	}
	corpusEntries, err := os.ReadDir(filepath.Join(src, "corpus"))
	if err != nil {
		t.Fatalf("read src/corpus: %v", err)
	}
	for _, e := range corpusEntries {
		data, err := os.ReadFile(filepath.Join(src, "corpus", e.Name()))
		if err != nil {
			t.Fatalf("read corpus/%s: %v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dst, "corpus", e.Name()), data, 0o644); err != nil {
			t.Fatalf("write corpus/%s: %v", e.Name(), err)
		}
	}
	return dst
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
