package qualityreplay

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// miniMetrics — spočíta metriky nad syntetickým mini korpusom.
func miniMetrics(t *testing.T) (Metrics, *Corpus, *ReplayResult) {
	t.Helper()
	c, err := LoadCorpus(filepath.Join("testdata", "mini"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	res, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return ComputeMetrics(c, res), c, res
}

func assertCounts(t *testing.T, m Metric, wantNum, wantDen int) {
	t.Helper()
	if m.Numerator != wantNum || m.Denominator != wantDen {
		t.Fatalf("%s: num/den = %d/%d, chcem %d/%d", m.Name, m.Numerator, m.Denominator, wantNum, wantDen)
	}
}

func assertRatio(t *testing.T, m Metric, wantNum, wantDen int) {
	t.Helper()
	assertCounts(t, m, wantNum, wantDen)
	if m.Denominator == 0 {
		if m.Value != nil {
			t.Fatalf("%s: prazdny menovatel musi byt null, dostal %v", m.Name, *m.Value)
		}
		return
	}
	if m.Value == nil {
		t.Fatalf("%s: value je null pri menovateli %d", m.Name, m.Denominator)
	}
	want := float64(wantNum) / float64(wantDen)
	if diff := *m.Value - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("%s: value = %v, chcem %v", m.Name, *m.Value, want)
	}
}

// TestMetricsM1a — 4 claimy, 1 so zlým citátom → 3/4.
func TestMetricsM1a(t *testing.T) {
	m, _, _ := miniMetrics(t)
	if m.M1a.Status != StatusOK {
		t.Fatalf("status = %s", m.M1a.Status)
	}
	assertRatio(t, m.M1a, 3, 4)
}

// TestMetricsM1b — 2 PROVEN reporty; jeden má 1 ACTIVE + backed ELIMINATED +
// všetky claimy PASS, druhý má 2 ACTIVE a nepodloženú elimináciu → 1/2.
func TestMetricsM1b(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M1b, 1, 2)
}

// TestMetricsM1bProvenHypothesisCounts — AK-2 (review finding): survivor v M1b
// je ACTIVE alebo PROVEN (hypothesis-level status), takže report s jedinou
// PROVEN hypotézou, bez eliminácií a s čistým gate replayom musí byť v čitateli.
// Pred fixom (podmienka active == 1) bol tento tvar štrukturálne nula — korpus
// v3 nesie uzavreté hypotézy ako PROVEN (review finding #209), nie ACTIVE.
func TestMetricsM1bProvenHypothesisCounts(t *testing.T) {
	tests := []struct {
		name       string
		hypotheses []Hypothesis
		wantNum    int
	}{
		{"PROVEN jediný survivor", []Hypothesis{
			{ID: "h-1", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-1"}},
		}, 1},
		{"ACTIVE jediný survivor (backward compat)", []Hypothesis{
			{ID: "h-1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-1"}},
		}, 1},
		{"PROVEN + ACTIVE = dvaja survivori", []Hypothesis{
			{ID: "h-1", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-1"}},
			{ID: "h-2", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-1"}},
		}, 0},
		{"PROVEN + nepodložená eliminácia", []Hypothesis{
			{ID: "h-1", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-1"}},
			{ID: "h-2", Status: hypothesisEliminated},
		}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Corpus{Investigations: []Investigation{{
				InvestigationID: "m1b-probe",
				Report:          &Report{RootCauseStatus: agentloop.StatusProven},
				Hypotheses:      tc.hypotheses,
			}}}
			// Prázdny ReplayResult = čistý gate: InvestigationReplay vráti zero
			// value (ClaimsFailed=0, GateError=""), presne ako report bez
			// zlyhaného claimu.
			m := ComputeMetrics(c, &ReplayResult{})
			assertRatio(t, m.M1b, tc.wantNum, 1)
		})
	}
}

// TestMetricsM3 — 6/6 reportov (mini korpus nemá investigácie bez reportu).
func TestMetricsM3(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M3, 6, 6)
	if m.M3.Value == nil || *m.M3.Value != 1.0 {
		t.Fatalf("M3 musí byť 1.0")
	}
}

// TestMetricsM4EachCategory — 4 UNRESOLVED reporty, každý v inej kategórii
// taxonómie: data_limited, multi_hypothesis, budget, no_evidence → 4/4.
func TestMetricsM4EachCategory(t *testing.T) {
	m, c, _ := miniMetrics(t)
	assertRatio(t, m.M4, 4, 4)
	want := map[string]string{
		"mini-unresolved-datalimited": "data_limited",
		"mini-unresolved-multi":       "multi_hypothesis",
		"mini-unresolved-budget":      "budget",
		"mini-unresolved-noevidence":  "no_evidence",
	}
	for _, inv := range c.Investigations {
		if inv.Report == nil || inv.Report.RootCauseStatus != "UNRESOLVED" {
			continue
		}
		if got := unresolvedCategory(inv); got != want[inv.InvestigationID] {
			t.Fatalf("%s: kategoria = %q, chcem %q", inv.InvestigationID, got, want[inv.InvestigationID])
		}
	}
}

// TestMetricsM5 — 6 reportov; degraded = verdict "degraded" (multi) +
// quorum_degraded true (budget) → 2/6.
func TestMetricsM5(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M5, 2, 6)
}

// TestMetricsM8 — 2 ELIMINATED riadky, 1 backed → 1/2; proven_subset 1/2.
func TestMetricsM8(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M8, 1, 2)
	if want := "proven_subset=1/2"; !contains(m.M8.Note, want) {
		t.Fatalf("note %q neobsahuje %q", m.M8.Note, want)
	}
}

// TestMetricsM9 — reporty s >1 backed ACTIVE: datalimited, multi, multisurvivor
// → 3/6.
func TestMetricsM9(t *testing.T) {
	m, _, _ := miniMetrics(t)
	assertRatio(t, m.M9, 3, 6)
}

// TestMetricsAwaiting — M2/M6 awaiting_arbitration (value null), M7 prázdne
// arbitration entries → awaiting_arbitration, M10 bez citation_failures →
// awaiting_data (value null, nikdy 0).
func TestMetricsAwaiting(t *testing.T) {
	m, _, _ := miniMetrics(t)
	for _, mt := range []struct {
		name string
		got  Metric
		st   string
	}{{"M2", m.M2, StatusAwaitingArbitration}, {"M6", m.M6, StatusAwaitingArbitration},
		{"M7", m.M7, StatusAwaitingArbitration}, {"M10", m.M10, StatusAwaitingData}} {
		if mt.got.Status != mt.st {
			t.Fatalf("%s: status = %q, chcem %q", mt.name, mt.got.Status, mt.st)
		}
		if mt.got.Value != nil {
			t.Fatalf("%s: N/A metrika nesmie mať hodnotu (%v)", mt.name, *mt.got.Value)
		}
		if mt.got.Note == "" {
			t.Fatalf("%s: N/A metrika musí niesť dôvod v note", mt.name)
		}
	}
}

// TestMetricsM7PopulatedArbitration — keď S-M2 naplní golden entries, M7 sa
// spočíta: golden true-PROVEN, ktoré gate replay odmieta (= má FAIL claim).
func TestMetricsM7PopulatedArbitration(t *testing.T) {
	_, c, res := miniMetrics(t)
	c.Arbitration.Entries = []ArbitrationEntry{
		{InvestigationID: "mini-proven-clean", TrueProven: true},          // gate PASS → nie je false flip
		{InvestigationID: "mini-unresolved-multi", TrueProven: true},      // gate FAIL → false flip
		{InvestigationID: "mini-proven-multisurvivor", TrueProven: false}, // nie je true-PROVEN → mimo menovateľa
	}
	m := ComputeMetrics(c, res)
	assertRatio(t, m.M7, 1, 2)
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle || indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

// TestInvestigationByIDHitMiss — lookup vráti riadok pre známe id a false pre
// neznáme (M2/M7 nesmú trafiť cudziu investigáciu).
func TestInvestigationByIDHitMiss(t *testing.T) {
	_, c, _ := miniMetrics(t)
	inv, ok := c.investigationByID("mini-proven-clean")
	if !ok || inv.InvestigationID != "mini-proven-clean" {
		t.Fatalf("hit = (%+v, %v), chcem mini-proven-clean", inv, ok)
	}
	if _, ok := c.investigationByID("ghost"); ok {
		t.Fatalf("miss musí vrátiť false")
	}
}

// TestMetricM1aGateErrorNote — gate chyby sa v note delia PODĽA TYPU (issue
// review finding AK-4): "report_missing" nemá žiadne pre-gate claimy, takže je mimo
// M1a populácie a NIE je zlyhanie; store chyba a "pre_gate: " chyba naopak
// nastavia všetky pre-gate claimy na FAIL a counted as failures zostáva pravda.
func TestMetricM1aGateErrorNote(t *testing.T) {
	assertNoteSuffix := func(got, want string) {
		t.Helper()
		if len(got) < len(want) || got[len(got)-len(want):] != want {
			t.Fatalf("note = %q, chcem suffix %q", got, want)
		}
	}

	// (a) report_missing only — 0 pre-gate claimov, mimo M1a, žiadne zlyhanie.
	m := metricM1a(&ReplayResult{
		PreGateClaimsPass: 1, PreGateClaimsTotal: 2, GateErrorCount: 3,
		Investigations: []InvestigationReplay{
			{InvestigationID: "a", GateError: "report_missing"},
			{InvestigationID: "b", GateError: "report_missing"},
			{InvestigationID: "c", GateError: "report_missing"},
		},
	})
	assertRatio(t, m, 1, 2) // numerátor/menovateľ sa nesmie zmeniť
	assertNoteSuffix(m.Note, "; gate_errors=3 (3 report_missing: 0 pre-gate claims, outside M1a population, not counted as failures)")
	// Negatívna kontrola: report_missing sa NIKDY nesmie označiť za zlyhanie —
	// starý bezpodmienečný label musí byť preč a note musí niesť "mimo M1a".
	if contains(m.Note, "gate_errors=3 counted as failures") {
		t.Fatalf("note %q nesprávne tvrdí zlyhania pre report_missing", m.Note)
	}
	if !contains(m.Note, "outside M1a population, not counted as failures") {
		t.Fatalf("note %q neoznačuje report_missing ako mimo M1a populácie", m.Note)
	}

	// (b) reálne zlyhania (store chyba hlavného gate + "pre_gate: " chyba) — staré
	// tvrdenie zostáva pravdivé, bez report_missing klasifikácie.
	m = metricM1a(&ReplayResult{
		PreGateClaimsPass: 1, PreGateClaimsTotal: 2, GateErrorCount: 2,
		Investigations: []InvestigationReplay{
			{InvestigationID: "a", GateError: "evidence store down"},
			{InvestigationID: "b", GateError: "pre_gate: evidence store down"},
		},
	})
	assertRatio(t, m, 1, 2)
	assertNoteSuffix(m.Note, "; gate_errors=2 counted as failures")

	// (c) zmiešaný výskyt — obe triedy musia byť v note oddelené a spočítané.
	m = metricM1a(&ReplayResult{
		PreGateClaimsPass: 1, PreGateClaimsTotal: 2, GateErrorCount: 3,
		Investigations: []InvestigationReplay{
			{InvestigationID: "a", GateError: "report_missing"},
			{InvestigationID: "b", GateError: "report_missing"},
			{InvestigationID: "c", GateError: "pre_gate: evidence store down"},
		},
	})
	assertRatio(t, m, 1, 2)
	assertNoteSuffix(m.Note, "; gate_errors=3 (2 report_missing: 0 pre-gate claims, outside M1a population, not counted as failures; 1 counted as failures)")
}

// TestMetricM2NoTrueProvenDenominator — arbitráž pokrýva non-PROVEN
// investigáciu, ale nemá ani jeden true-PROVEN label: menovateľ je prázdny →
// awaiting_arbitration (nikdy vyfabrikovaná nula ani 1.0). M6 naproti tomu
// menovateľ má (known entries) a missed_proven=0 je doložiteľná nula.
func TestMetricM2NoTrueProvenDenominator(t *testing.T) {
	_, c, res := miniMetrics(t)
	c.Arbitration.Entries = []ArbitrationEntry{
		{InvestigationID: "mini-unresolved-multi", TrueProven: false},
	}
	m := ComputeMetrics(c, res)
	if m.M2.Status != StatusAwaitingArbitration {
		t.Fatalf("M2 status = %q, chcem %q", m.M2.Status, StatusAwaitingArbitration)
	}
	if m.M2.Value != nil {
		t.Fatalf("M2 value = %v, chcem null (prázdny menovateľ)", *m.M2.Value)
	}
	if !contains(m.M2.Note, "M2 denominator empty") {
		t.Fatalf("M2 note %q nevysvetľuje prázdny menovateľ", m.M2.Note)
	}
	if m.M6.Status != StatusOK {
		t.Fatalf("M6 status = %q, chcem %q (known entries existujú)", m.M6.Status, StatusOK)
	}
	assertRatio(t, m.M6, 0, 1)
}

// TestBuildArbitrationMatrixUnknownEntry — entry s investigation_id, ktoré v
// korpuse nie je, sa počíta ako unknown (nedá sa klasifikovať, nezahadzuje sa
// ticho) a nesaturuje non-PROVEN pokrytie.
func TestBuildArbitrationMatrixUnknownEntry(t *testing.T) {
	_, c, _ := miniMetrics(t)
	c.Arbitration.Entries = []ArbitrationEntry{{InvestigationID: "ghost", TrueProven: true}}
	am := buildArbitrationMatrix(c)
	if am.unknown != 1 || am.known != 0 || am.nonProvenCovered != 0 {
		t.Fatalf("matrix = %+v, chcem unknown=1 known=0 nonProvenCovered=0", am)
	}
	m := metricM2(c)
	if m.Status != StatusAwaitingArbitration || m.Value != nil {
		t.Fatalf("M2 = %+v, chcem awaiting_arbitration bez hodnoty", m)
	}
}

// TestMetricsSkipNilReport — investigácia bez reportu nevstupuje do menovateľov
// M5/M9/M10 (M10 skončí awaiting_data, žiadny falošný pomer).
func TestMetricsSkipNilReport(t *testing.T) {
	c := &Corpus{Investigations: []Investigation{{InvestigationID: "no-report"}}}
	m := ComputeMetrics(c, &ReplayResult{})
	for name, got := range map[string]Metric{"M5": m.M5, "M9": m.M9} {
		if got.Denominator != 0 || got.Value != nil {
			t.Fatalf("%s = %+v, chcem prázdny menovateľ a null", name, got)
		}
	}
	if m.M10.Status != StatusAwaitingData || m.M10.Value != nil {
		t.Fatalf("M10 = %+v, chcem awaiting_data bez hodnoty", m.M10)
	}
	if len(m.M9.RootCauseStatusCounts) != 0 {
		t.Fatalf("M9 bez reportov nesmie mať distribúciu: %+v", m.M9.RootCauseStatusCounts)
	}
}

// TestSortedCountEntriesUnknownKey — kanonické kľúče sa reportujú aj s nulou,
// neznámy kľúč z dát sa pridá (nič sa ticho nestratí) a výstup je abecedný.
func TestSortedCountEntriesUnknownKey(t *testing.T) {
	got := sortedCountEntries(map[string]int{"zzz_custom": 2, "a": 1}, []string{"a", "b"})
	want := []CountEntry{{Name: "a", Count: 1}, {Name: "b", Count: 0}, {Name: "zzz_custom", Count: 2}}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v, chcem %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entries[%d] = %+v, chcem %+v", i, got[i], want[i])
		}
	}
}

// TestHydrateArbitrationEnablesM2M6M7 — AK-3 (review finding): keď sa do
// korpusu prenesú entries perzistovaného behu s rovnakým corpus_digest, M2/M6
// prestanú byť awaiting_arbitration a nesú hodnotu; M7 sa počíta z true-PROVEN
// entries cez gate replay tých istých investigation id. Tvar entries je presne
// []ArbitrationEntry, ktorý cmd vrstva marshaluje do arbitration.entries.
func TestHydrateArbitrationEnablesM2M6M7(t *testing.T) {
	_, c, res := miniMetrics(t)
	entries := []ArbitrationEntry{
		{InvestigationID: "mini-proven-clean", TrueProven: true, Answers: json.RawMessage(`{"q1":true}`)},
		{InvestigationID: "mini-proven-multisurvivor", TrueProven: false},
		{InvestigationID: "mini-unresolved-multi", TrueProven: true},
		{InvestigationID: "mini-unresolved-budget", TrueProven: false},
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	got, err := c.HydrateArbitrationFromRun(c.Digest(), raw)
	if err != nil {
		t.Fatalf("HydrateArbitrationFromRun: %v", err)
	}
	if !got.Matched || got.Entries != len(entries) {
		t.Fatalf("hydration = %+v, chcem Matched=true Entries=%d", got, len(entries))
	}
	if !reflect.DeepEqual(c.Arbitration.Entries, entries) {
		t.Fatalf("entries = %+v, chcem %+v (round-trip ArbitrationEntry vrátane answers)", c.Arbitration.Entries, entries)
	}

	m := ComputeMetrics(c, res)
	if m.M2.Status != StatusOK || m.M2.Value == nil {
		t.Fatalf("M2 = %+v, chcem ok s hodnotou (AK-3)", m.M2)
	}
	assertRatio(t, m.M2, 1, 2)
	if m.M6.Status != StatusOK || m.M6.Value == nil {
		t.Fatalf("M6 = %+v, chcem ok s hodnotou (AK-3)", m.M6)
	}
	assertCounts(t, m.M6, 1, 4)
	if *m.M6.Value != 1 {
		t.Fatalf("M6 value = %v, chcem count 1 (missed_proven)", *m.M6.Value)
	}
	if m.M7.Status == StatusAwaitingArbitration || m.M7.Value == nil {
		t.Fatalf("M7 = %+v, chcem spočítanú hodnotu (AK-3)", m.M7)
	}
	assertRatio(t, m.M7, 1, 2)
}

// TestHydrateArbitrationDigestMismatchNoOp — entries cudzieho behu (iný
// corpus_digest) sa NESMÚ preniesť: hydratácia je no-op bez chyby a M2/M6/M7
// ostávajú awaiting_arbitration — žiadne číslo z cudzieho korpusu.
func TestHydrateArbitrationDigestMismatchNoOp(t *testing.T) {
	_, c, res := miniMetrics(t)
	raw, err := json.Marshal([]ArbitrationEntry{{InvestigationID: "mini-unresolved-multi", TrueProven: false}})
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	got, err := c.HydrateArbitrationFromRun("cudzi-korpus-digest", raw)
	if err != nil {
		t.Fatalf("digest mismatch nesmie byť chyba: %v", err)
	}
	if got.Matched {
		t.Fatalf("hydration = %+v, chcem Matched=false", got)
	}
	if got.Entries != 0 || len(c.Arbitration.Entries) != 0 {
		t.Fatalf("korpus sa nesmel zmeniť: result=%+v entries=%+v", got, c.Arbitration.Entries)
	}
	m := ComputeMetrics(c, res)
	for name, metric := range map[string]Metric{"M2": m.M2, "M6": m.M6, "M7": m.M7} {
		if metric.Status != StatusAwaitingArbitration || metric.Value != nil {
			t.Fatalf("%s = %+v, chcem awaiting_arbitration bez hodnoty", name, metric)
		}
	}
}

// TestHydrateArbitrationInvalidJSONFailsLoud — neplatné JSON entries je chyba
// (nikdy tichý no-op) a korpus ostáva nedotknutý: predchádzajúca hydratácia sa
// nesmie prepísať napoly parsovanými dátami.
func TestHydrateArbitrationInvalidJSONFailsLoud(t *testing.T) {
	_, c, _ := miniMetrics(t)
	raw, err := json.Marshal([]ArbitrationEntry{{InvestigationID: "mini-unresolved-multi", TrueProven: false}})
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	if _, err := c.HydrateArbitrationFromRun(c.Digest(), raw); err != nil {
		t.Fatalf("platná hydratácia: %v", err)
	}
	before := append([]ArbitrationEntry(nil), c.Arbitration.Entries...)
	got, err := c.HydrateArbitrationFromRun(c.Digest(), []byte("{neplatne json"))
	if err == nil {
		t.Fatalf("neplatné JSON musí vrátiť chybu, dostal %+v", got)
	}
	if !contains(err.Error(), "arbitration entries parse") {
		t.Fatalf("chyba %q nemá kontext arbitration entries parse", err)
	}
	if !got.Matched {
		t.Fatalf("digest sedel, Matched musí byť true aj pri chybe parsovania: %+v", got)
	}
	if !reflect.DeepEqual(c.Arbitration.Entries, before) {
		t.Fatalf("korpus sa zmenil pri chybe: %+v vs %+v", c.Arbitration.Entries, before)
	}
}

// contestResolutionCorpus — in-memory dvojica reportov pre preferenciu
// contested_resolution: jeden corpus PROVEN, jeden non-PROVEN. Raw arbiter
// labels sú ZÁMERNE opačné než komisný verdikt, aby preferencia menila obe
// vetvy matice (false_proven aj missed_proven).
func contestResolutionCorpus() *Corpus {
	return &Corpus{
		Investigations: []Investigation{
			{InvestigationID: "proven-a", Report: &Report{RootCauseStatus: verdictProven}},
			{InvestigationID: "unproven-b", Report: &Report{RootCauseStatus: verdictUnproven}},
		},
		Arbitration: Arbitration{
			Entries: []ArbitrationEntry{
				{InvestigationID: "proven-a", TrueProven: true},
				{InvestigationID: "unproven-b", TrueProven: false},
			},
			ContestedResolution: map[string]ContestedResolutionEntry{
				"proven-a":   {TrueProven: false, Agreement: "unanimous", Reason: "test"},
				"unproven-b": {TrueProven: true, Agreement: "unanimous", Reason: "test"},
			},
		},
	}
}

// TestArbitrationContestedResolutionPreference — review finding P3: komisné
// rozhodnutie (contested_resolution) je efektívna ground truth pre M2/M6/M7;
// surová odpoveď slepého arbitra sa ignoruje, keď contested záznam existuje.
func TestArbitrationContestedResolutionPreference(t *testing.T) {
	c := contestResolutionCorpus()
	res := &ReplayResult{Investigations: []InvestigationReplay{
		{InvestigationID: "proven-a"},
		{InvestigationID: "unproven-b", ClaimsFailed: 1},
	}}
	am := buildArbitrationMatrix(c)
	if am.known != 2 || am.nonProvenCovered != 1 || am.trueProven != 0 || am.missedProven != 1 || am.falseProven != 1 {
		t.Fatalf("matrix = %+v, chcem known=2 nonProvenCovered=1 trueProven=0 missedProven=1 falseProven=1", am)
	}
	m := ComputeMetrics(c, res)
	assertRatio(t, m.M2, 0, 1)
	assertCounts(t, m.M6, 1, 2)
	if m.M6.Value == nil || *m.M6.Value != 1 {
		t.Fatalf("M6 value = %v, chcem count 1 (missed_proven)", m.M6.Value)
	}
	// M7: efektívne true je len unproven-b (raw false → contested true) a jeho
	// gate replay má FAIL claim → false flip 1/1.
	assertRatio(t, m.M7, 1, 1)
}

// TestArbitrationContestedResolutionAbsentBackCompat — bez contested_resolution
// sa používa surová odpoveď arbitra presne ako pred review finding (žiadny drift pre
// staršie korpusy, ktoré pole nenesú).
func TestArbitrationContestedResolutionAbsentBackCompat(t *testing.T) {
	c := contestResolutionCorpus()
	c.Arbitration.ContestedResolution = nil
	res := &ReplayResult{Investigations: []InvestigationReplay{
		{InvestigationID: "proven-a"},
		{InvestigationID: "unproven-b", ClaimsFailed: 1},
	}}
	am := buildArbitrationMatrix(c)
	if am.known != 2 || am.nonProvenCovered != 1 || am.trueProven != 1 || am.missedProven != 0 || am.falseProven != 0 {
		t.Fatalf("matrix = %+v, chcem known=2 nonProvenCovered=1 trueProven=1 missedProven=0 falseProven=0", am)
	}
	m := ComputeMetrics(c, res)
	assertRatio(t, m.M2, 1, 1)
	assertCounts(t, m.M6, 0, 2)
	if m.M6.Value == nil || *m.M6.Value != 0 {
		t.Fatalf("M6 value = %v, chcem count 0 (missed_proven)", m.M6.Value)
	}
	// M7: efektívne true je len proven-a (raw true, gate PASS) → 0/1.
	assertRatio(t, m.M7, 0, 1)
}

// TestArbitrationContestedResolutionJSONRoundTrip — nové aditívne polia sa
// serializujú a parsujú bez straty (proveniencia entry + komisný verdikt).
func TestArbitrationContestedResolutionJSONRoundTrip(t *testing.T) {
	in := Arbitration{
		SchemaVersion: 1,
		Entries: []ArbitrationEntry{{
			InvestigationID: "proven-a",
			TrueProven:      true,
			ArbiterModel:    "deepseek-v4.1-flash",
			TruthSource:     "multi_model_blind",
		}},
		ContestedResolution: map[string]ContestedResolutionEntry{
			"proven-a": {TrueProven: false, Agreement: "unanimous", ResolvedBy: []string{"m1", "m2", "m3"}, Reason: "r"},
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Arbitration
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round-trip = %+v, chcem %+v", out, in)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
