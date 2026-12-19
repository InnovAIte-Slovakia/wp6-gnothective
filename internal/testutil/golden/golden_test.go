// Unit testy golden loadera (requirement §2).
//
// Fixtúry sú ÚPLNE INLINE (t.TempDir) — tento balík vedome neodkazuje na
// repozitárne testdata/: supportné testy nesmú byť krehké na cudzích
// fixes (reálne fixtures testuje krok 2 na triage strane). Delegácia na
// produkčný parser sa overuje priamo (DelegationTest), nie len cez výstupy.
package golden_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/testutil/golden"
)

// validAnomalyLine — platný Orbit export riadok: obálka + context.findings
// (formát overený na reálnych fixtures, research C1/Q1). Stav
// anomalies_found → počíta sa ako L2 anomaly record.
const validAnomalyLine = `{"timestamp":"2026-09-02T10:00:00Z","level":"WARN","logger":"orbit.flows.loki_app_logs","message":"anomalies found","traceId":"t1,t2","context":{"flow":"loki-app-logs","flow_type":"LLM","source":"loki","status":"anomalies_found","window_from":"2026-09-02T09:00:00Z","window_to":"2026-09-02T10:00:00Z","log_lines_analyzed":120,"summary":"3 anomálie","max_finding_severity":"high","findings":[{"severity":"high","description":"chyba X","evidence":"ev-1"}]}}`

// validNoAnomalyLine — bežný tick bez nálezov: počítava Lines (L0), nie
// AnomalyRecords (L2). (Jednotky nesplývať, pitfall note.)
const validNoAnomalyLine = `{"timestamp":"2026-09-02T10:05:00Z","level":"INFO","logger":"orbit.flows.regex_error_scanner","message":"ok","context":{"flow":"regex-error-scanner","status":"no_anomalies"}}`

// truncatedLine — neúplný JSON (simulácia 256 KB node_health dumpu):
// ParseOrbitLine ide salvage cestou (logger+timestamp prežívajú),
// NIKDY nevráti error pre neplatný JSON (parser.go:81-84).
const truncatedLine = `{"timestamp":"2026-09-02T10:10:00Z","logger":"orbit.flows.node_health","context":{"flow":"node_health","summary":"dump prerusený na 256 KB strop`

// writeFile — napíše inline fixtúru do priečinka testu.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestLoadFile(t *testing.T) {
	tests := []struct {
		name        string
		content     string // "" = žiadny súbor (testuje chýbajúcu cestu)
		missingFile bool
		wantCounts  golden.Counts
		wantEvents  int
		wantErr     bool
	}{
		{
			name:       "platný riadok → jednotky sedčia (L0=1, L2=1, findings=1)",
			content:    validAnomalyLine + "\n",
			wantCounts: golden.Counts{Lines: 1, AnomalyRecords: 1, Findings: 1},
			wantEvents: 1,
		},
		{
			name:       "trailing newline → prázdne riadky nie sú riadky (PIT-2026-0065)",
			content:    validAnomalyLine + "\n\n",
			wantCounts: golden.Counts{Lines: 1, AnomalyRecords: 1, Findings: 1},
			wantEvents: 1,
		},
		{
			name:       "neplatný JSON → salvage: počítaný, nie chyba",
			content:    truncatedLine + "\n",
			wantCounts: golden.Counts{Lines: 1, AnomalyRecords: 0, Findings: 0},
			wantEvents: 1,
		},
		{
			name: "zmiešaný súbor: anomaly + no-anomaly + salvage",
			// no-anomaly pridaná ručne — konštanta vyššie;
			// poradie v súbore je poradie výstupu.
			content:    validAnomalyLine + "\n" + validNoAnomalyLine + "\n" + truncatedLine + "\n",
			wantCounts: golden.Counts{Lines: 3, AnomalyRecords: 1, Findings: 1},
			wantEvents: 3,
		},
		{
			name:       "prázdny súbor → nula počítadiel, žiadna chyba",
			content:    "",
			wantCounts: golden.Counts{},
			wantEvents: 0,
		},
		{
			name:        "chýbajúci súbor → prísna chyba",
			missingFile: true,
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "export.jsonl")
			if !tc.missingFile {
				path = writeFile(t, dir, "export.jsonl", tc.content)
			}

			events, counts, err := golden.LoadFile(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("očakávaná chyba, dostal som nil (events=%d)", len(events))
				}
				return
			}
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if counts != tc.wantCounts {
				t.Errorf("counts = %+v, want %+v", counts, tc.wantCounts)
			}
			if len(events) != tc.wantEvents {
				t.Fatalf("events = %d, want %d", len(events), tc.wantEvents)
			}
		})
	}
}

func TestLoadFileEventFields(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "one.json", validAnomalyLine)

	events, _, err := golden.LoadFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	ev := events[0]
	if ev.Status != "anomalies_found" {
		t.Errorf("Status = %q", ev.Status)
	}
	// pomlčky → podtržníky (normalizácia produkčného parsera, parser.go:163).
	if ev.Flow != "loki_app_logs" {
		t.Errorf("Flow = %q, want loki_app_logs", ev.Flow)
	}
	if len(ev.TraceIDs) != 2 {
		t.Errorf("TraceIDs = %v, want 2 (comma-split)", ev.TraceIDs)
	}
	if len(ev.Findings) != 1 || ev.Findings[0].Severity != domain.SeverityHigh {
		t.Errorf("Findings = %+v, want 1x high", ev.Findings)
	}
	if ev.Truncated {
		t.Error("platný riadok nesmie mať salvage príznak")
	}
}

func TestLoadFileSalvageSemantics(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "salvage.jsonl", truncatedLine+"\n")

	events, counts, err := golden.LoadFile(path)
	if err != nil {
		t.Fatalf("salvage riadok nesmie byť error (parser.go:48): %v", err)
	}
	if counts.Lines != 1 || len(events) != 1 {
		t.Fatalf("salvage riadok sa MUSÍ počítať: counts=%+v events=%d", counts, len(events))
	}
	ev := events[0]
	if !ev.Truncated {
		t.Error("chýba Truncated príznak salvage eventu")
	}
	// salvage extrahuje logger+timestamp (hlavička prežíva truncation).
	if ev.Flow != "node_health" {
		t.Errorf("salvage Flow = %q, want node_health", ev.Flow)
	}
	if ev.Timestamp.IsZero() {
		t.Error("salvage timestamp = nula")
	}
	if ev.Status != "" {
		t.Errorf("salvage Status = %q, want prázdny (context už neexistuje)", ev.Status)
	}
}

// TestLoadFileDelegatesToParser — priama rovnosť: loader nerobí vlastné
// parsovanie, výstupný event sa rovná ParseOrbitLine na tom istom riadku.
func TestLoadFileDelegatesToParser(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "d.json", validAnomalyLine+"\n"+truncatedLine+"\n")

	events, _, err := golden.LoadFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	for i, line := range []string{validAnomalyLine, truncatedLine} {
		res, err := ingest.ParseOrbitLine(line)
		if err != nil {
			t.Fatalf("parser riadok %d: %v", i, err)
		}
		// Porovnávame s produkčnou ingestnou cestou: windowLineEvent
		// prenáša ParseResult.Truncated na event (parser.go:400) — loader
		// robí to isté, preto want.Truncated = res.Truncated.
		want := res.Event
		want.Truncated = res.Truncated
		if !reflect.DeepEqual(events[i], want) {
			t.Errorf("event %d sa nezhoduje s produkčným parserom", i)
		}
	}
}

func TestLoadDir(t *testing.T) {
	dir := t.TempDir()
	// Zámerné "špatné" poradie zápisu: determinizmus musí byť podľa MENA,
	// nie podľa času vytvorenia.
	writeFile(t, dir, "b.jsonl", validAnomalyLine+"\n"+validNoAnomalyLine+"\n")
	writeFile(t, dir, "a.json", validAnomalyLine)            // bez trailing newline (reálne fixtures)
	writeFile(t, dir, "c.binl", "toto sa nemá parsovať {{{") // nevyhovujúca prípona
	writeFile(t, dir, "d.txt", "pozámky pre človeka {{{")    // nevyhovujúca prípona

	t.Run("dva behy rovnaké poradie", func(t *testing.T) {
		ev1, c1, err := golden.LoadDir(dir)
		if err != nil {
			t.Fatalf("load 1: %v", err)
		}
		ev2, c2, err := golden.LoadDir(dir)
		if err != nil {
			t.Fatalf("load 2: %v", err)
		}
		if c1 != c2 {
			t.Errorf("counts sa líšia medzi behmi: %+v vs %+v", c1, c2)
		}
		if len(ev1) != len(ev2) {
			t.Fatalf("počet eventov sa líši: %d vs %d", len(ev1), len(ev2))
		}
		for i := range ev1 {
			if !reflect.DeepEqual(ev1[i], ev2[i]) {
				t.Errorf("event %d sa líši medzi behmi (nedeterministické poradie)", i)
			}
		}
	})

	t.Run("poradie podľa mena súborov", func(t *testing.T) {
		events, counts, err := golden.LoadDir(dir)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		want := golden.Counts{Lines: 3, AnomalyRecords: 2, Findings: 2}
		if counts != want {
			t.Errorf("counts = %+v, want %+v", counts, want)
		}
		// a.json (1 anomaly) pred b.jsonl (anomaly, no-anomaly).
		if len(events) != 3 {
			t.Fatalf("events = %d, want 3", len(events))
		}
		if string(events[0].Raw) != validAnomalyLine {
			t.Error("event 1 ≠ a.json (poradie nie je podľa mena)")
		}
	})
}

func TestLoadDirEmpty(t *testing.T) {
	t.Run("prázdny priečinok", func(t *testing.T) {
		events, counts, err := golden.LoadDir(t.TempDir())
		if err != nil {
			t.Fatalf("prázdny priečinok nie je chyba: %v", err)
		}
		if counts != (golden.Counts{}) {
			t.Errorf("counts = %+v, want nuly", counts)
		}
		if len(events) != 0 {
			t.Errorf("events = %d, want 0", len(events))
		}
	})

	t.Run("priečinok bez vyhovujúcich prípon (drop-in seam)", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "README.md", "export sem pribudne neskôr")
		events, counts, err := golden.LoadDir(dir)
		if err != nil {
			t.Fatalf("žiadny .json/.jsonl súbor nie je chyba: %v", err)
		}
		if counts != (golden.Counts{}) || len(events) != 0 {
			t.Errorf("counts=%+v events=%d, want nuly", counts, len(events))
		}
	})

	t.Run("neexistujúci priečinok → prísna chyba", func(t *testing.T) {
		if _, _, err := golden.LoadDir(filepath.Join(t.TempDir(), "nic")); err == nil {
			t.Fatal("očakávaná chyba pre neexistujúci priečinok")
		}
	})
}

// TestLoadFileDeterminism: ten istý vstup sa dvakrát naparse na bitovo identické
// eventy vrátane Raw bajtov a rovnakého počtu (D3, determinizmus na úrovni
// jedného súboru; zrkadlo 2-behového patternu z TestLoadDir).
func TestLoadFileDeterminism(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "det.jsonl", validAnomalyLine+"\n"+validNoAnomalyLine+"\n"+truncatedLine+"\n")
	ev1, c1, err := golden.LoadFile(path)
	if err != nil {
		t.Fatalf("load 1: %v", err)
	}
	ev2, c2, err := golden.LoadFile(path)
	if err != nil {
		t.Fatalf("load 2: %v", err)
	}
	if c1 != c2 {
		t.Errorf("counts sa líšia medzi behmi: %+v vs %+v", c1, c2)
	}
	if len(ev1) != len(ev2) {
		t.Fatalf("počet eventov sa líši: %d vs %d", len(ev1), len(ev2))
	}
	for i := range ev1 {
		if !reflect.DeepEqual(ev1[i], ev2[i]) {
			t.Errorf("event %d sa líši medzi behmi (nedeterministické)", i)
		}
		// Raw bajty musia byť bitovo identické (surový riadok, nie len normalizované polia).
		if string(ev1[i].Raw) != string(ev2[i].Raw) {
			t.Errorf("event %d Raw sa líši medzi behmi", i)
		}
	}
}

// TestLoadFileOversizedLine: jeden riadok nad maxLineBytes (8 MiB) → chyba skenera
// (bufio.ErrTooLong cez sc.Err) s prefixom "golden: scan " a žiadne eventy (prísna
// chyba poškodeného vstupu, nie tichý drop; reálny strop dáva Loki ~256 KB).
func TestLoadFileOversizedLine(t *testing.T) {
	big := strings.Repeat("x", 8*1024*1024+1)
	dir := t.TempDir()
	path := writeFile(t, dir, "big.jsonl", big+"\n")
	events, _, err := golden.LoadFile(path)
	if err == nil {
		t.Fatal("čakám chybu skenera pre oversized riadok")
	}
	if !strings.HasPrefix(err.Error(), "golden: scan ") {
		t.Fatalf("err=%q, čakám prefix \"golden: scan \"", err.Error())
	}
	if len(events) != 0 {
		t.Fatalf("oversized riadok → žiadne eventy, dostal %d", len(events))
	}
}

// TestLoadDirOversizedLine: oversized riadok v súbore priečinka → chyba scanFile
// sa propaguje z LoadDir (vetva return v slučke po súboroch, golden.go:154-156).
func TestLoadDirOversizedLine(t *testing.T) {
	big := strings.Repeat("y", 8*1024*1024+1)
	dir := t.TempDir()
	writeFile(t, dir, "big.jsonl", big+"\n")
	writeFile(t, dir, "good.json", validAnomalyLine+"\n")
	_, _, err := golden.LoadDir(dir)
	if err == nil {
		t.Fatal("čakám chybu skenera z LoadDir pre oversized riadok")
	}
	if !strings.HasPrefix(err.Error(), "golden: scan ") {
		t.Fatalf("err=%q, čakám prefix \"golden: scan \"", err.Error())
	}
}

// TestLoadFileMissingExactError: LoadFile na neexistujúci priečinok (os.OpenRoot
// zlyhá, golden.go:94-96) aj na chýbajúci súbor v existujúcom priečinku
// (root.Open zlyhá, golden.go:99-102) → prísna chyba s prefixom "golden: open "
// (errFmtOpen, obe vetvy menujú cestu).
func TestLoadFileMissingExactError(t *testing.T) {
	dir := t.TempDir()
	missingDir := filepath.Join(dir, "neexistuje")
	_, _, err := golden.LoadFile(filepath.Join(missingDir, "export.jsonl"))
	if err == nil {
		t.Fatal("čakám chybu pre neexistujúci priečinok")
	}
	if !strings.HasPrefix(err.Error(), "golden: open ") {
		t.Fatalf("err=%q, čakám prefix \"golden: open \"", err.Error())
	}
	_, _, err = golden.LoadFile(filepath.Join(dir, "chyba.jsonl"))
	if err == nil {
		t.Fatal("čakám chybu pre chýbajúci súbor")
	}
	if !strings.HasPrefix(err.Error(), "golden: open ") {
		t.Fatalf("err=%q, čakám prefix \"golden: open \"", err.Error())
	}
}

// TestLoadMissingNoAutoWrite: chýbajúci vstup nespôsobí auto-write — os.Stat po
// volaní potvrdí, že sa žiadny priečinok nevytvoril (D5: balík nemá write cestu,
// invariant sa pripína testom pre LoadFile aj LoadDir).
func TestLoadMissingNoAutoWrite(t *testing.T) {
	dir := t.TempDir()
	missingDir := filepath.Join(dir, "neexistuje")
	if _, _, err := golden.LoadFile(filepath.Join(missingDir, "export.jsonl")); err == nil {
		t.Fatal("čakám chybu LoadFile")
	}
	if _, statErr := os.Stat(missingDir); statErr == nil {
		t.Fatal("LoadFile nevytvoril priečinok späť (auto-write by bol bug)")
	}
	missingDir2 := filepath.Join(dir, "neexistuje2")
	if _, _, err := golden.LoadDir(missingDir2); err == nil {
		t.Fatal("čakám chybu LoadDir")
	}
	if _, statErr := os.Stat(missingDir2); statErr == nil {
		t.Fatal("LoadDir nevytvoril priečinok späť (auto-write by bol bug)")
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
