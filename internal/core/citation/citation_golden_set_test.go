package citation

// citation_golden_set_test.go — WU6 (requirement): FP/FN release-gate nad
// zmrazeným golden setom `testdata/golden-internal/*.json` keď existuje, inak nad
// exportovaným syntetickým `testdata/golden/*.json` (dual-track; §3
// CR-11): deterministic sack dvojíc claim ↔ evidence, labels sú ground truth
// KONŠTRUKCIOU (nikdy nie odvodené z behu gate). Test je offline (in-memory
// fakeStore, žiadna DB/LLM/sieť) a fail-loud: malformed JSON, neznámy label,
// neznáma failure_component, duplicitné id, chýbajúci AI marking, zmena
// DefaultThreshold pod zmrazenými labelmi alebo evidence_sources bez bázy v
// evidence{} = okamžitý Fail. Žiadny -update flag, žiadna regenerácia v testoch.
//
// Gate sa púšťa pre každý pár pri DefaultThreshold; merané:
//   - FP = PASS na expect_fail (rate < 0.10),
//   - FN = FAIL na expect_pass (rate < 0.05),
//   - pre korektne FAILnuté expect_fail páry musí Reason zodpovedať deklarovanej
//     failure_component (inak je pár skonštruovaný zle — fail-loud).
//
// Sekundárne (neasserčné, kalibračná krivka): logne FP/FN pri prahoch
// 0.90 a 0.95.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// goldenDir — priečinok EXPORTOVANÉHO syntetického golden setu (relatívne
// k balíku, go test cwd = package; dual-track: čistý checkout aj
// escrow export bežia tento set).
const goldenDir = "testdata/golden"

// goldenInternalDir — priečinok reálneho (real-mined) golden setu
// existuje len vo vývojovom repozitári, escrow export ho neobsahuje. Selekcia
// je os.Stat fallback — zavedený idiom interných korpusov (porovnaj
// internal/qualityreplay/determinism_test.go a
// cmd/gnothective/investigate_ak1_replay_test.go, ktoré pri absencii interného
// korpusu skipujú; golden gate namiesto skippu prepína na syntetický set,
// aby release gate bežal VŽDY).
const goldenInternalDir = "testdata/golden-internal"

// goldenSelectedDir — reálny set keď je prítomný (interné CI = plná kvalitatívna
// brána nad real-mined pármi), inak exportovaný syntetický set (čistý checkout
// aj escrow export).
func goldenSelectedDir() string {
	if _, err := os.Stat(goldenInternalDir); err == nil {
		return goldenInternalDir
	}
	return goldenDir
}

// goldenMarkingSubstring — canonical AI-marking substring, ktorý musí niesť
// každý JSON golden súbor (v `_attribution` poli; repo precedens
// dashboards/APP-GNOTHECTIVE.json). Test to vynucuje.
const goldenMarkingSubstring = "Generated/modified by AI"

// goldenComponentReasons — deklarovaná failure_component → očakávaný
// gate.Reason (prvá porušená zložka v poradí existence > no_usable_evidence >
// excerpt_mismatch > entity_mismatch).
var goldenComponentReasons = map[string]string{
	"existence":          ReasonEvidenceNotFound,
	"no_usable_evidence": ReasonNoUsableEvidence,
	"quoted":             ReasonExcerptMismatch,
	"entity":             ReasonEntityMismatch,
	"number":             ReasonNumberMismatch,
}

// goldenClaim — claim časť páru (mapuje sa na agentloop.Claim).
type goldenClaim struct {
	Text           string   `json:"text"`
	EvidenceIDs    []string `json:"evidence_ids"`
	QuotedEvidence []string `json:"quoted_evidence"`
	DerivedFrom    []string `json:"derived_from,omitempty"`
}

// goldenPair — jeden pár claim ↔ evidence. Pri expect_fail je FailureComponent
// menovaná porušená zložka; pri expect_pass je prázdna.
type goldenPair struct {
	ID               string      `json:"id"`
	Label            string      `json:"label"`
	FailureComponent string      `json:"failure_component"`
	Claim            goldenClaim `json:"claim"`
	Source           string      `json:"source"`
	Annotation       string      `json:"annotation"`
}

// goldenFile — jeden JSON golden súbor: pár + zdieľaný in-memory store
// (evidence_id → porovnávacia báza — presne to, čo vráti
// citation.EvidenceStore.Get; chýbajúci kľúč = evidence neexistuje) +
// zdrojové identity dôkazov (F-311, requirement: evidence_id → zdrojová
// query, napr. LogQL selektor; chýbajúce id = žiadny zdroj = excerpt-only
// entitná báza) + tool identity dôkazov (S-A, requirement: evidence_id →
// kanonické meno nástroja, napr. loki_query; chýbajúce id = žiadna tool
// identita = kompozícia degeneruje na query — pôvodné správanie).
type goldenFile struct {
	Marking         string            `json:"_attribution"`
	Threshold       float64           `json:"threshold"`
	Pairs           []goldenPair      `json:"pairs"`
	Evidence        map[string]string `json:"evidence"`
	EvidenceSources map[string]string `json:"evidence_sources"`
	EvidenceTools   map[string]string `json:"evidence_tools"`
}

// goldenMiss — misklasifikovaný pár + jeho skutočný verdikt (pre fail-loud
// správu s id, očakávaním a realitou).
type goldenMiss struct {
	pair    goldenPair
	verdict Verdict
}

// loadGoldenSet — načítaj a zvalliduj všetky <dir>/*.json (stdout
// deterministický: sortované názvy súborov). Fail-loud na každú nekonzistenciu.
// Issue #388 dual-track: volajúci volí reálny real-mined set keď existuje
// (goldenSelectedDir), inak exportovaný syntetický set.
func loadGoldenSet(t *testing.T, dir string) ([]goldenPair, map[string][]byte, map[string]string, map[string]string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("golden set: nemožno čítať %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("golden set: žiadne *.json v %s", dir)
	}

	// Preallocácia (prealloc, remediation R2): dolná hranica — každý súbor musí
	// mať ≥1 pár (validované nižšie); presný počet pred čítaním nie je známy.
	pairs := make([]goldenPair, 0, len(names))
	store := make(map[string][]byte)
	sources := make(map[string]string) // evidence_id → zdrojová query (F-311, #167)
	tools := make(map[string]string)   // evidence_id → tool meno (S-A, requirement)
	seenIDs := make(map[string]string) // id → názov súboru (detekcia duplicít)

	for _, name := range names {
		path := filepath.Join(dir, name)
		blob, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("golden set %s: čítanie zlyhalo: %v", path, err)
		}
		var gf goldenFile
		if err := json.Unmarshal(blob, &gf); err != nil {
			t.Fatalf("golden set %s: malformed JSON (fail-loud, žiadny -update flag): %v", path, err)
		}
		if !strings.Contains(gf.Marking, goldenMarkingSubstring) {
			t.Fatalf("golden set %s: chýba AI marking (substring %q) v _attribution", path, goldenMarkingSubstring)
		}
		if gf.Threshold != DefaultThreshold {
			t.Fatalf("golden set %s: threshold=%v, DefaultThreshold=%v — zmena defaultu pod zmrazenými labelmi (regeneruj len vedome, mimo testu)", path, gf.Threshold, DefaultThreshold)
		}
		for id, raw := range gf.Evidence {
			if id == "" {
				t.Fatalf("golden set %s: prázdny evidence kľúč", path)
			}
			if prev, ok := store[id]; ok && string(prev) != raw {
				t.Fatalf("golden set %s: konflikt bázy pre evidence %s (iná hodnota už načítaná)", path, id)
			}
			store[id] = []byte(raw)
		}
		// Zdrojové identity dôkazov (F-311, requirement) — aditívny slot
		// staré súbory bez neho = žiadne zdroje (excerpt-only entitné bázy).
		for id, q := range gf.EvidenceSources {
			if id == "" {
				t.Fatalf("golden set %s: prázdny evidence_sources kľúč", path)
			}
			if prev, ok := sources[id]; ok && prev != q {
				t.Fatalf("golden set %s: konflikt zdrojovej query pre evidence %s (iná hodnota už načítaná)", path, id)
			}
			sources[id] = q
		}
		// Tool identity dôkazov (S-A, requirement) — aditívny slot; staré
		// súbory bez neho = žiadne tool identity (kompozícia degeneruje na
		// query — pôvodné správanie, existujúce páry byte-identické).
		for id, tool := range gf.EvidenceTools {
			if id == "" {
				t.Fatalf("golden set %s: prázdny evidence_tools kľúč", path)
			}
			if prev, ok := tools[id]; ok && prev != tool {
				t.Fatalf("golden set %s: konflikt tool identity pre evidence %s (iná hodnota už načítaná)", path, id)
			}
			tools[id] = tool
		}
		if len(gf.Pairs) == 0 {
			t.Fatalf("golden set %s: prázdne pairs[]", path)
		}
		for _, p := range gf.Pairs {
			if p.ID == "" {
				t.Fatalf("golden set %s: pár bez id", path)
			}
			if dup, ok := seenIDs[p.ID]; ok {
				t.Fatalf("golden set %s: duplicitné id %s (už v %s)", path, p.ID, dup)
			}
			seenIDs[p.ID] = name
			switch p.Label {
			case "expect_pass":
				if p.FailureComponent != "" {
					t.Fatalf("golden set %s: %s label=expect_pass nesmie mať failure_component %q", path, p.ID, p.FailureComponent)
				}
			case "expect_fail":
				if _, ok := goldenComponentReasons[p.FailureComponent]; !ok {
					t.Fatalf("golden set %s: %s neznáma failure_component %q", path, p.ID, p.FailureComponent)
				}
			default:
				t.Fatalf("golden set %s: %s neznámy label %q", path, p.ID, p.Label)
			}
			if len(p.Claim.EvidenceIDs) == 0 {
				t.Fatalf("golden set %s: %s claim bez evidence_ids", path, p.ID)
			}
			pairs = append(pairs, p)
		}
	}
	// Integrita zdrojov: evidence_sources musí odkazovať na existujúcu bázu v
	// evidence{} — zdroj bez dôkazu je konštrukčná chyba páru (fail-loud, inak
	// by slot ticho nerobil nič a nové páry by merali niečo iné, než deklarujú).
	for id := range sources {
		if _, ok := store[id]; !ok {
			t.Fatalf("golden set: evidence_sources pre %q nemá bázu v evidence{} (fail-loud)", id)
		}
	}
	// Integrita tool identity (S-A, requirement): rovnaká zmluva ako zdroje —
	// tool bez dôkazu je konštrukčná chyba (fail-loud).
	for id := range tools {
		if _, ok := store[id]; !ok {
			t.Fatalf("golden set: evidence_tools pre %q nemá bázu v evidence{} (fail-loud)", id)
		}
	}
	return pairs, store, sources, tools
}

// goldenVerdict — spusť Gate pre jeden pár (default threshold) a vráť verdikt.
func goldenVerdict(t *testing.T, store map[string][]byte, sources, tools map[string]string, p goldenPair, threshold float64) Verdict {
	t.Helper()
	report := reportWithClaims(agentloop.Claim{
		Text:           p.Claim.Text,
		EvidenceIDs:    p.Claim.EvidenceIDs,
		QuotedEvidence: p.Claim.QuotedEvidence,
		DerivedFrom:    p.Claim.DerivedFrom,
	})
	verdicts, err := Gate(context.Background(), report, &fakeStore{data: store, sources: sources, tools: tools}, threshold)
	if err != nil {
		t.Fatalf("golden %s: Gate vrátil chybu (store nesmie byť nedostupný): %v", p.ID, err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("golden %s: verdiktov=%d, want 1", p.ID, len(verdicts))
	}
	return verdicts[0]
}

// goldenTrunc — skráť text pre fail-loud správu (runy, nie bajty).
func goldenTrunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// describeGoldenMisses — čitateľný zoznam misklasifikácií s id, očakávaním
// (label/failure_component) a realitou (reason/ratio + claim).
func describeGoldenMisses(ms []goldenMiss) string {
	var b strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&b, "\n  - %s [label=%s failure_component=%q] actual=%q ratio=%.3f source=%s claim=%q",
			m.pair.ID, m.pair.Label, m.pair.FailureComponent, m.verdict.Reason, m.verdict.Ratio,
			m.pair.Source, goldenTrunc(m.pair.Claim.Text, 90))
	}
	return b.String()
}

// TestGoldenSetCitationGateFPFN — CR-11 release gate (§3)
// FP < 0.10 ∧ FN < 0.05 na zmrazenom golden sete. FP = PASS na expect_fail,
// FN = FAIL na expect_pass. Navyše: pre korektné FAILy musí Reason zodpovedať
// deklarovanej failure_component (konštrukčná integrita páru).
func TestGoldenSetCitationGateFPFN(t *testing.T) {
	pairs, store, sources, tools := loadGoldenSet(t, goldenSelectedDir())

	var passTotal, failTotal, realN, synthN int
	var fps, fns []goldenMiss
	var componentErrs []string

	for _, p := range pairs {
		if p.Label == "expect_pass" {
			passTotal++
		} else {
			failTotal++
		}
		if strings.Contains(p.Source, "[real-mined") {
			realN++
		} else {
			synthN++
		}

		v := goldenVerdict(t, store, sources, tools, p, DefaultThreshold)
		wantPass := p.Label == "expect_pass"
		switch {
		case v.Pass && !wantPass:
			fps = append(fps, goldenMiss{pair: p, verdict: v})
		case !v.Pass && wantPass:
			fns = append(fns, goldenMiss{pair: p, verdict: v})
		case !v.Pass && !wantPass:
			if want := goldenComponentReasons[p.FailureComponent]; v.Reason != want {
				componentErrs = append(componentErrs, fmt.Sprintf(
					"%s: Reason=%q, deklarovaná failure_component=%q → %q (ratio=%.3f)",
					p.ID, v.Reason, p.FailureComponent, want, v.Ratio))
			}
		}
	}

	// Kompozícia release gate (brief: ≥40 expect_pass, ≥30 expect_fail).
	if passTotal < 40 {
		t.Errorf("golden set: expect_pass=%d < 40 — release gate vyžaduje ≥40 párov", passTotal)
	}
	if failTotal < 30 {
		t.Errorf("golden set: expect_fail=%d < 30 — release gate vyžaduje ≥30 párov", failTotal)
	}

	for _, e := range componentErrs {
		t.Errorf("golden failure_component mismatch (konštrukčná chyba páru): %s", e)
	}

	if failTotal > 0 {
		if rate := float64(len(fps)) / float64(failTotal); rate >= 0.10 {
			t.Errorf("FP rate %.3f >= 0.10 (%d/%d) — falošné PASS na expect_fail:%s",
				rate, len(fps), failTotal, describeGoldenMisses(fps))
		}
	}
	if passTotal > 0 {
		if rate := float64(len(fns)) / float64(passTotal); rate >= 0.05 {
			t.Errorf("FN rate %.3f >= 0.05 (%d/%d) — falošné FAIL na expect_pass:%s",
				rate, len(fns), passTotal, describeGoldenMisses(fns))
		}
	}

	t.Logf("golden set: %d párov (%d pass / %d fail; real-mined=%d, synthetic=%d), FP=%d FN=%d, component-mismatch=%d",
		len(pairs), passTotal, failTotal, realN, synthN, len(fps), len(fns), len(componentErrs))

	// Sekundárne: kalibračná krivka FP/FN pri prahoch 0.90 a 0.95 (neasserčné).
	for _, th := range []float64{0.90, DefaultThreshold} {
		fpN, fnN := 0, 0
		for _, p := range pairs {
			v := goldenVerdict(t, store, sources, tools, p, th)
			wantPass := p.Label == "expect_pass"
			if v.Pass && !wantPass {
				fpN++
			}
			if !v.Pass && wantPass {
				fnN++
			}
		}
		t.Logf("sensitivity threshold=%.2f: FP=%d/%d FN=%d/%d", th, fpN, failTotal, fnN, passTotal)
	}
}

// exportedGoldenDenyNeedles — interné markery, ktoré sa v exportovanom sete
// nesmú objaviť (acceptance: grep-provable čistota exportnej cesty).
var exportedGoldenDenyNeedles = []string{
	"real-mined", "gitlab.svc", "demo", "gnotheia", "demo-librarian", "fw.registry",
}

// TestExportedGoldenSetIsSynthetic — dual-track guard: artefakt
// ktorý ide do escrow exportu, musí zostať plne syntetický a vnútorne
// konzistentný AJ VTEDY, keď release gate beží nad interným setom. Bez tohto
// testu by sa exportný set preveroval len na čistom checkoute, takže zmena
// riadená interným setom by ho mohla ticho nechať zhrdzavieť.
func TestExportedGoldenSetIsSynthetic(t *testing.T) {
	assertExportedSetGrepClean(t)
	pairs, store, sources, tools := loadGoldenSet(t, goldenDir)
	assertExportedComposition(t, pairs)
	assertPairsMatchLabels(t, pairs, store, sources, tools)
}

// assertExportedSetGrepClean — žiadny interný marker v exportovanom JSON.
func assertExportedSetGrepClean(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(goldenDir, "citation_golden_set.json"))
	if err != nil {
		t.Fatalf("exportovaný golden set: čítanie zlyhalo: %v", err)
	}
	for _, needle := range exportedGoldenDenyNeedles {
		if strings.Contains(string(raw), needle) {
			t.Errorf("exportovaný golden set obsahuje interný marker %q (issue #388)", needle)
		}
	}
}

// assertExportedComposition — zmrazená kompozícia a syntetický pôvod párov.
func assertExportedComposition(t *testing.T, pairs []goldenPair) {
	t.Helper()
	if len(pairs) != 169 {
		t.Fatalf("exportovaný set: %d párov, chcel 169 (zmrazená kompozícia)", len(pairs))
	}
	passN, failN := 0, 0
	for _, p := range pairs {
		if !strings.HasPrefix(p.Source, "[synthetic") {
			t.Errorf("%s: source %q nie je syntetický", p.ID, p.Source)
		}
		if p.Label == "expect_pass" {
			passN++
		} else {
			failN++
		}
	}
	if passN != 84 || failN != 85 {
		t.Errorf("exportovaný set: %d pass / %d fail, chcel 84/85", passN, failN)
	}
	t.Logf("exportovaný syntetický set: %d párov (%d pass / %d fail)", len(pairs), passN, failN)
}

// assertPairsMatchLabels — verdikt gate musí súhlasiť s labelom aj
// failure_component každého zmrazeného páru.
func assertPairsMatchLabels(t *testing.T, pairs []goldenPair, store map[string][]byte, sources, tools map[string]string) {
	t.Helper()
	for _, p := range pairs {
		v := goldenVerdict(t, store, sources, tools, p, DefaultThreshold)
		if v.Pass != (p.Label == "expect_pass") {
			t.Errorf("%s: label=%s ale verdict pass=%v (reason=%q ratio=%.3f)", p.ID, p.Label, v.Pass, v.Reason, v.Ratio)
			continue
		}
		if !v.Pass {
			if want := goldenComponentReasons[p.FailureComponent]; v.Reason != want {
				t.Errorf("%s: failure_component=%q → reason %q, chcel %q", p.ID, p.FailureComponent, v.Reason, want)
			}
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
