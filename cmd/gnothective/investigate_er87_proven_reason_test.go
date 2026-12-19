package main

// review finding — PROVEN musí niesť strojový verdict_reason; periférne zlyhania
// patria do caveats[], nie do verdict_reason.
//
// Kontrakty, ktoré tento súbor kotví (AC)
//   - AK-1: PROVEN report bez dôvodu dostane deterministický dôvod
//     `proven: <H> support holder(s), <N> rivals countered (evidence=<ids>),
//     <U> unverified u drzitela`, re-konštruovateľný VÝHRADNE z uloženého
//     reportu (invariant #263) — holder/rivali/decisive ID/unverified signály,
//   - AK-2: periférny quote-support flag (claim mimo držiteľa, verdikt
//     nezmenený) končí v report.Caveats[], verdict_reason ostáva bez neho,
//   - AK-3: slovo "binding" sa v verdict_reason objaví len pri zlyhaní, ktoré
//     verdikt naozaj zúžilo (adjudikátor QuoteSupportDowngrade + zmena statusu),
//   - AK-4: každý report korpusov (golden/corpus-v2/corpus-v3) nesie
//     neprázdny verdict_reason — vrátane PROVEN prípadu bdb96c6a (#273),
//   - „žiadna zmena statusov": dôvod je popisná vrstva, ensure helpery status
//     nemenia (test to overuje per report aj e2e).
//
// e2e fixtúry zdieľajú review finding harness (fakeEvidenceRepo, žiadna DB).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// er87PeripheralRaw — dôkaz PERIFÉRNEHO claimu (nesúvisí s root cause ani s
// držiteľom; citát je z neho doslovný, claim ho nepodopiera → flag).
const er87PeripheralRaw = `cannot get resource "pods/log" in namespace "staging"`

// er87ProvenFixture — syntetický PROVEN report: držiteľ H1 (survivor status +
// overený support), dvaja rivali vyvrátení podloženým protidôkazom, decisive
// ID = protidôkazy. Žiadne quote flagy (čistý PROVEN).
func er87ProvenFixture() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Statement:   "minio state RUNNING disk online heal complete",
			Confidence:  0.9,
			EvidenceIDs: []string{"ev-support"},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-support"}},
			{ID: "H2", Status: "eliminated", EliminatedBy: []string{"ev-counter-1"}},
			{ID: "H3", Status: "eliminated", EliminatedBy: []string{"ev-counter-2"}},
		},
		DecisiveEvidenceIDs: []string{"ev-counter-1", "ev-counter-2"},
	}
}

// er87ProvenReasonSink — sink s loggerom na discard (ensure helpery logujú).
func er87ProvenReasonSink() *reportSinkAdapter {
	return &reportSinkAdapter{log: nilLogger()}
}

// TestER87ProvenVerdictReasonShape — AK-1: prázdny dôvod PROVEN reportu sa
// doplní deterministickým dôvodom s počtom držiteľov, rivalov a decisive ID.
func TestER87ProvenVerdictReasonShape(t *testing.T) {
	report := er87ProvenFixture()
	er87ProvenReasonSink().ensureProvenVerdictReason(&report)

	want := "proven: 1 support holder(s), 2 rivals countered (evidence=ev-counter-1,ev-counter-2), 0 unverified u drzitela"
	if report.VerdictReason != want {
		t.Fatalf("verdict_reason=%q, čakám %q", report.VerdictReason, want)
	}
	if report.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (dôvod nesmie meniť status)", report.RootCause.Status)
	}
}

// TestER87ProvenVerdictReasonKeepsExistingReason — writer, ktorý dôvod už
// dodal (survivor/PROVEN vetva), sa neprepisuje.
func TestER87ProvenVerdictReasonKeepsExistingReason(t *testing.T) {
	report := er87ProvenFixture()
	report.VerdictReason = "survivor arithmetic: 1 effective survivor(s) (0 repaired elimination(s)), PROVEN"
	er87ProvenReasonSink().ensureProvenVerdictReason(&report)

	if strings.HasPrefix(report.VerdictReason, "proven:") {
		t.Fatalf("verdict_reason=%q, čakám pôvodný dôvod (bez prepisu)", report.VerdictReason)
	}
}

// TestER87ProvenVerdictReasonEvidenceBounded — dôvod je čitateľný riadok:
// decisive ID sa stropujú a zvyšok nesie "+N" (žiadna strata počtu).
func TestER87ProvenVerdictReasonEvidenceBounded(t *testing.T) {
	report := er87ProvenFixture()
	report.DecisiveEvidenceIDs = []string{"e1", "e2", "e3", "e4", "e5", "e6", "e7"}
	er87ProvenReasonSink().ensureProvenVerdictReason(&report)

	if !strings.Contains(report.VerdictReason, "evidence=e1,e2,e3,e4,e5+2") {
		t.Fatalf("verdict_reason=%q, čakám strop 5 ID + príponu +2", report.VerdictReason)
	}
}

// TestER87NonProvenUntouchedByProvenReason — ensure helper je striktne
// PROVEN-only; ne-PROVEN report bez dôvodu rieši ensureNonProvenVerdictReason
// (pôvodný kontrakt #218), nie tento helper.
func TestER87NonProvenUntouchedByProvenReason(t *testing.T) {
	report := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved}}
	er87ProvenReasonSink().ensureProvenVerdictReason(&report)

	if report.VerdictReason != "" {
		t.Fatalf("verdict_reason=%q, čakám prázdny (helper je PROVEN-only)", report.VerdictReason)
	}
}

// er87PeripheralScenario — PROVEN report, ktorého DRŽITEĽ je podložený
// support dôkazom a rival vyvrátený podloženým protidôkazom; druhý claim je
// periférny (flag na ňom verdikt nemení) — presne tvar #273 („flag sa týkal
// claimu, ktorý nie je držiteľom").
func er87PeripheralScenario(supportID, counterID, peripheralID string) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Statement:   er85SupportRaw,
			Confidence:  0.9,
			EvidenceIDs: []string{supportID},
		},
		Claims: []agentloop.Claim{
			{Text: er85SupportRaw, EvidenceIDs: []string{supportID}, QuotedEvidence: []string{er85SupportRaw}},
			{Text: er85FabricatedClaim, EvidenceIDs: []string{peripheralID}, QuotedEvidence: []string{er87PeripheralRaw}},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: agentloop.StatusProven, EvidenceIDs: []string{supportID}},
			{ID: "H2", Status: "eliminated", EliminatedBy: []string{counterID}, EliminationReason: "minio state RUNNING disk online heal complete"},
		},
	}
}

// TestER87PeripheralQuoteSupportBecomesCaveatEndToEnd — AK-2/AK-3 e2e cez
// gateDraftVerdicts: PROVEN ostáva PROVEN (žiadna zmena statusu), periférny
// quote-support flag NEJDE do verdict_reason (žiadne "binding") a je
// dohľadateľný v caveats[].
func TestER87PeripheralQuoteSupportBecomesCaveatEndToEnd(t *testing.T) {
	supportID := "01a16213-7e5c-72ad-9c54-01f60981861b"
	counterID := "01a16213-91c7-7ab9-a979-82f22cfd51af"
	peripheralID := "01a16213-a4d5-7c16-8b3f-4c6f2b9d1e77"
	sink := er85SinkWithEvidence(t,
		er85EvidenceRow(t, supportID, er85SupportRaw),
		er85EvidenceRow(t, counterID, er85CounterRaw),
		er85EvidenceRow(t, peripheralID, er87PeripheralRaw),
	)
	report := er87PeripheralScenario(supportID, counterID, peripheralID)

	out, passed, verdicts := sink.gateDraftVerdicts(context.Background(), "inv-er87-peripheral", report)
	if !passed {
		t.Fatalf("passed=false, čakám true (flag nie je gate failure); verdicts=%+v status=%q reason=%q",
			verdicts, out.RootCause.Status, out.VerdictReason)
	}
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (periférny flag nesmie meniť verdikt)", out.RootCause.Status)
	}
	if len(out.QuoteSupportFlags) != 1 {
		t.Fatalf("QuoteSupportFlags=%+v, čakám 1 periférny flag", out.QuoteSupportFlags)
	}
	if strings.Contains(out.VerdictReason, "quote-support") {
		t.Fatalf("verdict_reason=%q nesmie niesť periférny quote-support segment", out.VerdictReason)
	}
	if strings.Contains(out.VerdictReason, "binding") {
		t.Fatalf("verdict_reason=%q nesmie obsahovať 'binding' (verdikt nezmenený)", out.VerdictReason)
	}
	if len(out.Caveats) != 1 || !strings.Contains(out.Caveats[0], "peripheral") {
		t.Fatalf("Caveats=%v, čakám 1 periférny záznam", out.Caveats)
	}
	sink.ensureProvenVerdictReason(&out)
	if !strings.Contains(out.VerdictReason, "proven: 1 support holder(s), 1 rivals countered") {
		t.Fatalf("verdict_reason=%q, čakám PROVEN dôvod s počtom rivalov", out.VerdictReason)
	}
}

// er87LoadCorpusReport — report.json jednej korpusovej investigácie ako
// FinalReport (rovnaký tvar, aký číta qualityreplay loader).
func er87LoadCorpusReport(t *testing.T, path string) agentloop.FinalReport {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("korpus %s: %v", path, err)
	}
	var doc struct {
		Report struct {
			JSON json.RawMessage `json:"json"`
		} `json:"report"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("korpus %s: parse: %v", path, err)
	}
	var report agentloop.FinalReport
	if len(doc.Report.JSON) > 0 {
		if err := json.Unmarshal(doc.Report.JSON, &report); err != nil {
			t.Fatalf("korpus %s: report.json parse: %v", path, err)
		}
	}
	return report
}

// er87CorpusFiles — súbory reportov jedného korpusu (prázdne = korpus v
// tomto checkoute chýba; test to reportuje, nie ticho preskočí).
func er87CorpusFiles(t *testing.T, corpus string) []string {
	t.Helper()
	if _, err := os.Stat(filepath.Join("..", "..", "tools", "claim-audit", corpus)); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	files, err := filepath.Glob(filepath.Join("..", "..", "tools", "claim-audit", corpus, "corpus", "*.json"))
	if err != nil {
		t.Fatalf("korpus %s: %v", corpus, err)
	}
	if len(files) == 0 {
		t.Logf("korpus %s nie je v checkoute — preskakujem", corpus)
	}
	return files
}

// TestER87CorpusReportsCarryVerdictReason — AK-4: nad všetkými troma
// korpusmi (golden/corpus-v2/corpus-v3) platí verdict_reason != "" po
// choke-pointoch a status sa NEMENÍ (AK „žiadna zmena statusov").
func TestER87CorpusReportsCarryVerdictReason(t *testing.T) {
	sink := er87ProvenReasonSink()
	for _, corpus := range []string{"golden", "corpus-v2", "corpus-v3"} {
		files := er87CorpusFiles(t, corpus)
		proven, emptyBefore := 0, 0
		for _, path := range files {
			report := er87LoadCorpusReport(t, path)
			before := report.RootCause.Status
			wasEmpty := strings.TrimSpace(report.VerdictReason) == ""
			if wasEmpty {
				emptyBefore++
			}
			sink.ensureNonProvenVerdictReason("corpus", &report)
			sink.ensureProvenVerdictReason(&report)
			if strings.TrimSpace(report.VerdictReason) == "" {
				t.Errorf("%s: report bez verdict_reason po choke-pointoch (%s)", filepath.Base(path), corpus)
			}
			if report.RootCause.Status != before {
				t.Errorf("%s: status sa zmenil %q→%q (popisná vrstva)", filepath.Base(path), before, report.RootCause.Status)
			}
			if before != agentloop.StatusProven || !wasEmpty {
				// Existujúci dôvod (quorum disagreement, survivor segment) sa
				// NEPREPISUJE — proven-shape platí len pre doplnené dôvody.
				continue
			}
			proven++
			if !strings.Contains(report.VerdictReason, "rivals countered") {
				t.Errorf("%s: PROVEN dôvod %q nemá počet vyvrátených rivalov", filepath.Base(path), report.VerdictReason)
			}
			if !strings.Contains(report.VerdictReason, "evidence=") {
				t.Errorf("%s: PROVEN dôvod %q nemá decisive evidence ID", filepath.Base(path), report.VerdictReason)
			}
		}
		t.Logf("%s: %d reportov, %d PROVEN, %d prázdnych dôvodov pred choke-pointom", corpus, len(files), proven, emptyBefore)
		if corpus == "corpus-v3" && proven == 0 {
			t.Fatal("corpus-v3 bez PROVEN reportu — test by bol vakuový (bdb96c6a chýba)")
		}
	}
}

// TestER87CorpusV3KnownProvenCase — AK-4 menovite: bdb96c6a
// prípad PROVEN + prázdny verdict_reason) dostane dôvod s rivalmi aj decisive
// ID; status ostáva PROVEN.
func TestER87CorpusV3KnownProvenCase(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join("..", "..", "tools", "claim-audit", "corpus-v3", "corpus", "bdb96c6a-*.json"))
	if err != nil || len(matches) == 0 {
		t.Skipf("korpus-v3 bdb96c6a nie je v checkoute (err=%v)", err)
	}
	report := er87LoadCorpusReport(t, matches[0])
	if report.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (fixture z issue #273)", report.RootCause.Status)
	}
	if report.VerdictReason != "" {
		t.Fatalf("verdict_reason=%q, fixture má byť prázdny pred choke-pointom", report.VerdictReason)
	}
	er87ProvenReasonSink().ensureProvenVerdictReason(&report)
	if !strings.HasPrefix(report.VerdictReason, "proven: ") {
		t.Fatalf("verdict_reason=%q, čakám PROVEN strojový dôvod", report.VerdictReason)
	}
	if !strings.Contains(report.VerdictReason, "rivals countered") {
		t.Fatalf("verdict_reason=%q nemá počet vyvrátených rivalov", report.VerdictReason)
	}
	for _, id := range report.DecisiveEvidenceIDs {
		if !strings.Contains(report.VerdictReason, id) {
			t.Fatalf("verdict_reason=%q nemá decisive ID %s", report.VerdictReason, id)
		}
	}
	if report.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (bez zmeny)", report.RootCause.Status)
	}
}

// TestER89ProvenReasonKeepsNumberCaveat — review finding AK-1 (er87-style)
// PROVEN report s demotovaným number_not_in_quote nesie verdict_reason
// začínajúci "proven:" (adjudikovaný dôvod sa NEPREPÍŠE poznámkou o kvórum
// degradácii) a caveat o chýbajúcej citácii čísla; report.json nesie obe polia
// (#273 rezíduum: quorum poznamka patri do caveats[]).
func TestER89ProvenReasonKeepsNumberCaveat(t *testing.T) {
	const caveat = "number_not_in_quote (report-only, weak): asserted number IS present in the evidence full text — missing from the claim quote only: claim_index=0 evidence_id=01a1c77f-a481-74fd-abfa-2d7106ec2b6e"
	report := er87ProvenFixture()
	report.Caveats = []string{caveat}
	sink := er87ProvenReasonSink()
	sink.ensureNonProvenVerdictReason("inv-er89", &report)
	sink.ensureProvenVerdictReason(&report)

	if !strings.HasPrefix(report.VerdictReason, "proven: ") {
		t.Fatalf("verdict_reason=%q, čakám PROVEN strojový dôvod", report.VerdictReason)
	}
	if len(report.Caveats) != 1 || report.Caveats[0] != caveat {
		t.Fatalf("Caveats=%v, čakám nezmenený number_not_in_quote caveat", report.Caveats)
	}
	if report.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (dôvod ani caveat nemenia status)", report.RootCause.Status)
	}
	_, js, err := renderReport(report)
	if err != nil {
		t.Fatalf("renderReport: %v", err)
	}
	if !strings.Contains(string(js), `"verdict_reason":"proven: `) {
		t.Fatalf("report.json bez proven verdict_reason: %s", string(js))
	}
	if !strings.Contains(string(js), `"caveats":["`) || !strings.Contains(string(js), "number_not_in_quote") {
		t.Fatalf("report.json bez caveats s number_not_in_quote: %s", string(js))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
