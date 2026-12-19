// Golden dataset — syntetické fixtúry odvodené z Loki exportu 09-02 (requirement
// zdroj §2 "24 h reálneho Loki signálu"). Kŕmi loader
// internal/testutil/golden (krok 1 plánu), ktorý každý riadok deleguje na
// produkčný ingest.ParseOrbitLine — test teda overuje TÜ ISTU parsujúcu cestu
// ako produkcia, nie jej vlastnú repliku (rozhodnutie D1).
//
// ČO TENTO TEST NIE JE: nenahrádza syntetický L4 replay (l4_golden_test.go).
// Ten počíta kalibrovaný funnel (468 problémov / ~380 clusterov / |P1| = 18)
// nad LCG-populáciou s fixným semenom; tento test nad reálnymi fixtúrami
// počíta LEN invarianty parsera a jednotiek — žiadne funnel čísla.
// l4_golden_test.go:33-37 dokumentuje, že reálne 24-h dáta do tohto replayu
// nesie až úloha requirement — tento súbor je jej nosičom (drop-in cesta LoadDir).
//
// JEDNOTKY (pitfall note, §2.3) sa NESMÚ zamieňať
//
//	Counts.Lines          = L0 log-riadkov exportu (všetky stavy)
//	Counts.AnomalyRecords = L2 záznamy so statusom anomalies_found
//	Counts.Findings       = položky context.findings[] naprieč záznamami
//
// preto test krížovo overuje počítadlá loadera oproti NEZÁVISLÉMU oracle-decode
// toho istého súboru (gdsOracleTotals) — inak by kontrola bola tautológiou
// loadera a neodhalila zmarenie jednotiek "riadky verzus nálezy".
//
// DROP-IN KONTRAKT (reálny 24-h export): testdata/orbit_export_24h.jsonl
// (JSONL, jeden Orbit objekt na riadok) po vložení do testdata/ automaticky
// zachytí golden.LoadDir podľa prípony — bez zmeny kódu. Test bez súboru
// t.Skip s odôvodnením (vzor parser_test.go:15-22; export je absentný,
// research C1/Q3 — jeho dodanie nie je blokujúce). FUNNEL ČÍSLA (6 120 →
// 1 340 → ~20, §2) tu ZÁMERNE viazané NIE SU: stanú sa vynútenými až s
// reálnym exportom (krok 2 plánu: žiadne nové funnel-číselné tvrdenia pred
// jeho príchodom).
//
// Fixtúry sú PRÍSNE povinné (t.Fatalf pri chýbaní) — na rozdiel od
// parser_test.go:15-22, kde stačí skip: tu je chýbajúca fixtúra defekt
// prostredia a test by inak bežal naprázdno (rovnaká kultúra ako
// golden.LoadFile, ktorý zomiera na chýbajúcom vstupe).
package triage

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/testutil/golden"
)

const (
	// gdsTestdataDir — testdata/ na koreňovej úrovni repozitára; cesta
	// vzľadom na priečinok tohto balíka (internal/core/triage → tri úrovne
	// hore), rovnaký vzťah ako v parser_test.go:17.
	gdsTestdataDir = "../../../testdata"

	// gdsRealExport — meno budúceho reálneho 24-h exportu (drop-in seam).
	gdsRealExport = "orbit_export_24h.jsonl"

	// gdsStatusAnomaliesFound — kanonický status L2 záznamu (norma LogQL
	// §2.1); zrkadlí statusAnomaliesFound v loaderi (golden.go:36).
	gdsStatusAnomaliesFound = "anomalies_found"
)

// gdsRealFixtures — syntetické single-line JSON fixtúry odvodené z exportu
// 09-02 (research C1/Q1: každý súbor = práve jeden JSON objekt na jednom riadku).
var gdsRealFixtures = []string{
	"synthetic_loki_app_logs.json",
	"synthetic_regex_error_scanner.json",
	"synthetic_test_flow.json",
}

// gdsRawCtx — minimálny decode na surovo (oracle), NIE druhý loader: číta len
// polia potrebné na krížovú kontrolu počítadiel a validitu severity. Vedome
// nič nededí z ingest/domain — inak by sa chyba parsera prenášala aj do
// očakávaného stavu a test by bol slepý.
type gdsRawCtx struct {
	Context struct {
		Status   string `json:"status"`
		Findings []struct {
			Severity    string `json:"severity"`
			Description string `json:"description"`
		} `json:"findings"`
	} `json:"context"`
}

// gdsTotals — súčty z oracle-decode (nezávislá pravda k počítadlám loadera).
type gdsTotals struct {
	objects        int // počet JSON objektov = L0 dátových riadkov
	anomalyRecords int // L2: status == anomalies_found
	findings       int // jednotlivé nálezy v context.findings[]
}

// gdsOracleTotals — nezávislý oracle nad surovým súborom (json.Decoder zvláda
// jeden objekt AJ JSONL). Chyby hlási priamo na strane súboru, aby test
// rozlíšil, či nesedí PARSER (raw sedí) alebo LOADER (raw sedí, počítadlo nie).
func gdsOracleTotals(t *testing.T, path string) gdsTotals {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("oracle: open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	var tot gdsTotals
	dec := json.NewDecoder(f)
	for {
		var raw gdsRawCtx
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("oracle: decode %s: %v", path, err)
		}
		tot.objects++
		if raw.Context.Status == gdsStatusAnomaliesFound {
			tot.anomalyRecords++
		}
		tot.findings += len(raw.Context.Findings)
		for i, fd := range raw.Context.Findings {
			if !gdsValidSeverity(domain.Severity(fd.Severity)) {
				t.Errorf("oracle %s: finding %d severity %q nie je platna domena", path, i, fd.Severity)
			}
			if strings.TrimSpace(fd.Description) == "" {
				t.Errorf("oracle %s: finding %d ma prazdny description", path, i)
			}
		}
	}
	return tot
}

// gdsValidSeverity — nulová hodnota (prázdny alebo neznámy reťazec) NIE je
// platná závažnosť; domain.Severity pripúšťa len štyri hodnoty (types.go:154-159).
func gdsValidSeverity(s domain.Severity) bool {
	switch s {
	case domain.SeverityCritical, domain.SeverityHigh, domain.SeverityMedium, domain.SeverityLow:
		return true
	}
	return false
}

// TestGoldenDatasetRealFixtures — invarianty reálnych fixtúr po produkčnom
// parse: viac než nula eventov, nula tvrdých chýb, koherentné jednotky.
func TestGoldenDatasetRealFixtures(t *testing.T) {
	t.Parallel()
	for _, name := range gdsRealFixtures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gdsCheckFixture(t, name)
		})
	}
}

// gdsCheckFixture — jeden súbor: loader → eventy + počítadlá, krížová kontrola
// oproti oracle a invarianty eventov. Všetky tvrdenia platia už DNES.
func gdsCheckFixture(t *testing.T, name string) {
	t.Helper()
	path := filepath.Join(gdsTestdataDir, name)

	events, counts, err := golden.LoadFile(path)
	if err != nil {
		t.Fatalf("golden.LoadFile(%s): %v", path, err)
	}
	if len(events) == 0 {
		t.Fatalf("%s: 0 eventov - realna fixtura musi dat aspon jeden event", path)
	}

	// (a) Lines == počet eventov: loader pripočíta jeden Lines pre každý
	// pridaný event VROTANE salvage (golden.go:54-61, 142-147); prázdne
	// riadky sú formátovanie súboru a nepočítajú sa.
	if counts.Lines != len(events) {
		t.Errorf("Lines=%d, len(events)=%d - ucet riadkov nesedi (PIT-2026-0065)", counts.Lines, len(events))
	}

	// (b) počítadlá oproti nezávislému oracle-decode (nie tautológia loadera)
	or := gdsOracleTotals(t, path)
	if or.findings == 0 {
		t.Fatalf("oracle %s: 0 findings - fixtura je ina nez C1/Q1, test by bol vacuozny", path)
	}
	if counts.AnomalyRecords != or.anomalyRecords {
		t.Errorf("AnomalyRecords=%d, oracle=%d - L2 sa pocita po statusoch, nie po riadkoch",
			counts.AnomalyRecords, or.anomalyRecords)
	}
	if counts.Findings != or.findings {
		t.Errorf("Findings=%d, oracle=%d - pocet context.findings[] nesedi", counts.Findings, or.findings)
	}

	// (c) koherencia jednotiek: L2 ≤ L0; na týchto troch fixtúrach každý
	// anomaly záznam niesol ≥1 finding, teda Findings ≥ AnomalyRecords.
	// Všeobecne to neplatí (záznam bez nálezov je legálny), preto je to
	// invariant TÉTO TROJICE súborov, nie pravidlo funnela.
	if counts.AnomalyRecords > counts.Lines {
		t.Errorf("AnomalyRecords=%d > Lines=%d - jednotky splyvaju (PIT-2026-0065)",
			counts.AnomalyRecords, counts.Lines)
	}
	if counts.Findings < counts.AnomalyRecords {
		t.Errorf("Findings=%d < AnomalyRecords=%d - na tychto fixturach kazdy anomaly zaznam niesol finding",
			counts.Findings, counts.AnomalyRecords)
	}

	// (d) invarianty jednotlivých eventov (normalizovaný tvar po parseri)
	for i, ev := range events {
		if ev.Truncated {
			// salvage: flow ani závažnosť nemusia prežiť (parser.go:111-129),
			// povinná je len zachovaná surovina (nikdy tichý drop, F-103)
			if len(ev.Raw) == 0 {
				t.Errorf("event %d: salvage bez Raw - truncation by stratil podklad", i)
			}
			continue
		}
		if ev.Flow == "" {
			t.Errorf("event %d: Flow prazdny - context.flow/logger musia dat meno flowu", i)
		}
		if ev.Status == gdsStatusAnomaliesFound && !gdsValidSeverity(ev.MaxSeverity) {
			t.Errorf("event %d: MaxSeverity %q je nulova hodnota pri statusu %s",
				i, ev.MaxSeverity, ev.Status)
		}
		for j, fd := range ev.Findings {
			if !gdsValidSeverity(fd.Severity) {
				t.Errorf("event %d finding %d: severity %q nie je platna domena", i, j, fd.Severity)
			}
			if strings.TrimSpace(fd.Description) == "" {
				t.Errorf("event %d finding %d: prazdny description", i, j)
			}
		}
	}
}

// TestGoldenDatasetRealExportDropIn — seam pre reálny 24-h export (§2).
// l4_golden_test.go:33-37 menuje requirement ako nosič reálnych dát do L4 replayu
// tu je zviazaný kontrakt priechodu: stačí uložiť súbor do testdata/ a
// golden.LoadDir ho spracuje. Žiadne funnel čísla (6 120 → 1 340 → ~20) —
// tie viažnu až s exportom samotným.
func TestGoldenDatasetRealExportDropIn(t *testing.T) {
	t.Parallel()

	exportPath := filepath.Join(gdsTestdataDir, gdsRealExport)
	if _, err := os.Stat(exportPath); errors.Is(err, os.ErrNotExist) {
		t.Skipf("realny 24-h export %s nie je v repozitari (research C1/Q3: absentny, "+
			"povodny zdroj bol lokalny /tmp/gnot); seam test caka na drop-in - po "+
			"pridani ho nacita golden.LoadDir bez zmeny kodu", exportPath)
	} else if err != nil {
		t.Fatalf("stat %s: %v", exportPath, err)
	}

	events, dirCounts, err := golden.LoadDir(gdsTestdataDir)
	if err != nil {
		t.Fatalf("golden.LoadDir(%s): %v", gdsTestdataDir, err)
	}
	if len(events) == 0 {
		t.Fatalf("%s: 0 eventov - pritomny export musi byt nenulovy", gdsTestdataDir)
	}
	if dirCounts.Lines != len(events) {
		t.Errorf("dir Lines=%d, len(events)=%d - ucet riadkov nesedi (PIT-2026-0065)",
			dirCounts.Lines, len(events))
	}

	// Atribúcia: toľko riadkov prišlo z exportu = riadky priečinku mínus
	// riadky fixtúr. Dosvedčuje, že LoadDir skutočne zachytí .jsonl príponu
	// (drop-in kontrakt), nie že by seam prešiel cez fixtúry.
	fixtureLines := 0
	for _, name := range gdsRealFixtures {
		_, c, err := golden.LoadFile(filepath.Join(gdsTestdataDir, name))
		if err != nil {
			t.Fatalf("golden.LoadFile(%s): %v", name, err)
		}
		fixtureLines += c.Lines
	}
	if exportLines := dirCounts.Lines - fixtureLines; exportLines < 1 {
		t.Errorf("export neprispal ani jednym riadkom (dir=%d - fixtury=%d = %d) - "+
			".jsonl pripona sa nezobrala", dirCounts.Lines, fixtureLines, exportLines)
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
