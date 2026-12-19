// A1 (review finding) — verifier feed rozšírenie: per-claim quoted_evidence[] +
// derived_from[], ROOT_CAUSE_EVIDENCE_IDS riadok a HYPOTHESES sekcia.
// Kontrakt: prírastok je ADITÍVNY — legacy telo feedu (STATEMENT + CLAIMS
// text/evidence_ids + EVIDENCE EXCERPTS) zostáva bajtovo rovnaké a prázdne
// nové sekcie sa neemitujú. Čisto in-memory (fakeFetcher), deterministické.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

const (
	feedTestEvA = "01900000-0000-7000-8000-0000000000a1"
	feedTestEvB = "01900000-0000-7000-8000-0000000000b2"
	feedTestEvC = "01900000-0000-7000-8000-0000000000c3"
	// S5 (#204 note 8341 item 6) — derived_from-only ID musí mať excerpt; budget
	// test drží 8 = verifierMaxExcerpts a derived_from dostáva len zvyšok.
	feedTestEvDerived1 = "01900000-0000-7000-8000-0000000000d1"
	feedTestEvDerived2 = "01900000-0000-7000-8000-0000000000d2"
	feedTestEvDerived3 = "01900000-0000-7000-8000-0000000000d3"
	// S1192 — literály opakované v golden tvrdeniach (Sonar prah 3×, dĺžka > 5);
	// evidence_ids label sa berie z produkčnej konštanty (jeden zdroj pravdy).
	feedTestClaim1Line = "- claim: 5xx rástlo po nasadení\n  evidence_ids: "
	feedTestExcerptSep = "\nEVIDENCE EXCERPTS:\n"
)

// feedTestBudgetIDs — 6 legacy ID (5 claims + root_cause) pre budget test
// (S5): poradie v excerptoch musí zostať claims → root_cause → derived_from.
var feedTestBudgetIDs = []string{
	"01900000-0000-7000-8000-0000000000e1",
	"01900000-0000-7000-8000-0000000000e2",
	"01900000-0000-7000-8000-0000000000e3",
	"01900000-0000-7000-8000-0000000000e4",
	"01900000-0000-7000-8000-0000000000e5",
	"01900000-0000-7000-8000-0000000000e6",
}

// a1Feed — vyrenderuje user message verifier feedu pre report (bez LLM callu).
func a1Feed(rep *FinalReport) string {
	loop := NewAgentLoop(Config{EvidenceFetcher: &fakeFetcher{raw: []byte("raw excerpt")}})
	req := loop.buildVerifierRequest(context.Background(), rep)
	return req.Messages[0].Content
}

// a1FeedExcerpt — očakávaný excerpt blok kompletného (neorezaného) fóra:
// [evidence_id=…] + JSON príznak truncated=false (S8) + raw excerpt. Príznak
// patrí do excerptu ako prvý riadok pri kompletnom renderi (R2), takže golden
// tvary ho musia niesť explicitne — nie je to marker orezania.
func a1FeedExcerpt(id, body string) string {
	return "[evidence_id=" + id + "]\n" + textutil.TruncationFlagLine(false, len([]rune(body)), len([]rune(body)), "") + "\n" + body + "\n"
}

// a1FeedReport — report s 2 claimami (prvý nesie quoted_evidence + derived_from,
// druhý nič), root_cause.evidence_ids a 2 hypotézami s rôznym statusom. withNew
// = false vyrobí ten istý report BEZ nových (A1) dát → kontrolný legacy feed.
func a1FeedReport(withNew bool) FinalReport {
	rep := FinalReport{
		RootCause: RootCause{
			Status:      StatusProven,
			Statement:   "litellm 5xx po nasadení",
			EvidenceIDs: []string{feedTestEvA, feedTestEvB},
		},
		Claims: []Claim{
			{Text: "5xx rástlo po nasadení", EvidenceIDs: []string{feedTestEvA}},
			{Text: "latencia ostala plochá", EvidenceIDs: []string{feedTestEvB}},
		},
		Hypotheses: []Hypothesis{
			{Text: "litellm 5xx je root cause", Status: StatusActive, EvidenceIDs: []string{feedTestEvA}},
			{Text: "DB pool exhaustion", Status: StatusEliminatedAll, EvidenceIDs: []string{feedTestEvB}},
		},
	}
	if withNew {
		rep.Claims[0].QuotedEvidence = []string{"5xx: 42", "error rate 0.31"}
		rep.Claims[0].DerivedFrom = []string{feedTestEvA, feedTestEvC}
		rep.Hypotheses[0].QuotedEvidence = []string{"litellm upstream 502"}
	}
	return rep
}

// legacyFeedBody — odreže A1 prírastky (per-claim quoted_evidence/derived_from
// riadky + všetko od ROOT_CAUSE_EVIDENCE_IDS ďalej); zvyšok je legacy telo
// feedu na bajtové porovnanie s kontrolným feedom.
func legacyFeedBody(feed string) string {
	var out []string
	for _, ln := range strings.SplitAfter(feed, "\n") {
		switch {
		case strings.HasPrefix(ln, verifierFeedQuotedLabel), strings.HasPrefix(ln, verifierFeedDerivedLabel):
			continue
		case strings.HasPrefix(ln, verifierFeedRootCauseLabel):
			return strings.Join(out, "")
		}
		out = append(out, ln)
	}
	return strings.Join(out, "")
}

// TestVerifierFeed_A1_Golden — nové sekcie s korektným obsahom + legacy telo
// (STATEMENT/CLAIMS/EXCERPTS) bajtovo rovnaké voči kontrolnému feedu bez
// nových dát (A1 must-byť additive-only). S5 (#204 note 8341 item 6) golden
// ZÁMERNE rozširuje: derived_from-only ID (EvC) dostáva excerpt blok APPENDom
// za legacy IDs, takže legacy prefix zostáva bajtovo rovnaký.
func TestVerifierFeed_A1_Golden(t *testing.T) {
	full := a1Feed(ptrReport(a1FeedReport(true)))
	control := a1Feed(ptrReport(a1FeedReport(false)))

	// S5: excerpt región = legacy (kontrolný feed) + derived-only blok na konci
	// (derived_from sa pripája až za claims + root_cause).
	derivedOnlyExcerpt := a1FeedExcerpt(feedTestEvC, "raw excerpt") + "\n"
	if got, want := legacyFeedBody(full), legacyFeedBody(control)+derivedOnlyExcerpt; got != want {
		t.Fatalf("legacy telo feedu sa zmenilo nad rámec derived_from excerptu\n got=%q\nwant=%q", got, want)
	}
	if strings.Contains(control, "[evidence_id="+feedTestEvC+"]") {
		t.Fatalf("kontrolný feed nesmie mať derived-only excerpt:\n%s", control)
	}
	// Dedupe: EvA je v evidence_ids aj derived_from → práve jeden excerpt blok.
	if n := strings.Count(full, "[evidence_id="+feedTestEvA+"]\n"); n != 1 {
		t.Fatalf("EvA excerpt blokov=%d, čakám 1:\n%s", n, full)
	}
	// Legacy telo naozaj obsahuje pôvodné sekcie (kontrola, že porovnávame telo).
	for _, legacy := range []string{
		"INDEPENDENT VERIFICATION REQUEST\n",
		"STATEMENT:\nlitellm 5xx po nasadení\n\nCLAIMS:\n",
		feedTestClaim1Line + feedTestEvA + "\n",
		feedTestExcerptSep,
	} {
		if !strings.Contains(legacyFeedBody(full), legacy) {
			t.Fatalf("legacy telo feedu neobsahuje %q:\n%s", legacy, legacyFeedBody(full))
		}
	}
	// Claim 1: quoted_evidence + derived_from hneď za evidence_ids.
	wantClaim1 := feedTestClaim1Line + feedTestEvA + "\n" +
		"  quoted_evidence: [\"5xx: 42\", \"error rate 0.31\"]\n" +
		"  derived_from: " + feedTestEvA + ", " + feedTestEvC + "\n"
	if !strings.Contains(full, wantClaim1) {
		t.Fatalf("claim 1 nemá quoted_evidence+derived_from riadky:\n%s", full)
	}
	// Claim 2: bez nových dát → IBA legacy evidence_ids (žiadne prázdne labely).
	wantClaim2 := "- claim: latencia ostala plochá\n  evidence_ids: " + feedTestEvB + "\n" +
		feedTestExcerptSep
	if !strings.Contains(full, wantClaim2) {
		t.Fatalf("claim 2 nemá ostať bez nových riadkov:\n%s", full)
	}
	// ROOT_CAUSE_EVIDENCE_IDS riadok.
	wantRC := verifierFeedRootCauseLabel + " " + feedTestEvA + ", " + feedTestEvB + "\n"
	if !strings.Contains(full, wantRC) {
		t.Fatalf("chýba %q v feede:\n%s", wantRC, full)
	}
	// HYPOTHESES sekcia: text + status + evidence_ids (+ quoted keď prítomné).
	wantHyps := verifierFeedHypothesesLabel + "\n" +
		"- hypothesis: litellm 5xx je root cause\n" +
		"  status: ACTIVE\n" +
		verifierFeedEvidenceLabel + feedTestEvA + "\n" +
		"  quoted_evidence: [\"litellm upstream 502\"]\n" +
		"- hypothesis: DB pool exhaustion\n" +
		"  status: ELIMINATED_ALL\n" +
		verifierFeedEvidenceLabel + feedTestEvB + "\n"
	if !strings.Contains(full, wantHyps) {
		t.Fatalf("HYPOTHESES sekcia nemá očakávaný tvar:\n%s", full)
	}
	// Nové sekcie idú až ZA legacy obsahom (excerpts).
	if strings.Index(full, verifierFeedRootCauseLabel) < strings.Index(full, feedTestExcerptSep) {
		t.Fatalf("ROOT_CAUSE_EVIDENCE_IDS musí byť za EVIDENCE EXCERPTS:\n%s", full)
	}
}

// TestVerifierFeed_A1_OmitWhenEmpty — report bez nových dát (žiadne
// quoted_evidence/derived_from, žiadne hypotézy, prázdne root_cause.evidence_ids)
// nesmie emitovať prázdne nové labely (starý feed tvar).
func TestVerifierFeed_A1_OmitWhenEmpty(t *testing.T) {
	rep := a1FeedReport(false)
	rep.RootCause.EvidenceIDs = nil
	rep.Hypotheses = nil
	feed := a1Feed(&rep)

	for _, label := range []string{
		verifierFeedRootCauseLabel,
		verifierFeedHypothesesLabel,
		verifierFeedHypothesisLabel,
		verifierFeedQuotedLabel,
		verifierFeedDerivedLabel,
	} {
		if strings.Contains(feed, label) {
			t.Fatalf("prázdna A1 sekcia sa nesmie emitovať (%q):\n%s", label, feed)
		}
	}
	// Legacy obsah zostáva (statement + claim evidence_ids + excerpts).
	for _, legacy := range []string{
		"STATEMENT:\nlitellm 5xx po nasadení\n",
		feedTestClaim1Line + feedTestEvA + "\n",
		a1FeedExcerpt(feedTestEvA, "raw excerpt"),
	} {
		if !strings.Contains(feed, legacy) {
			t.Fatalf("legacy obsah chýba (%q):\n%s", legacy, feed)
		}
	}
}

// TestVerifierFeed_A1_HypothesesRendering — hypotéza bez evidence_ids renderuje
// "none" (rovnaký konvencia ako claims), status nesie verbatim hodnotu.
func TestVerifierFeed_A1_HypothesesRendering(t *testing.T) {
	rep := FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "s", EvidenceIDs: []string{feedTestEvA}},
		Claims:    []Claim{{Text: "c", EvidenceIDs: []string{feedTestEvA}}},
		Hypotheses: []Hypothesis{
			{Text: "Aktívna hypotéza", Status: StatusActive, EvidenceIDs: []string{feedTestEvA}, QuotedEvidence: []string{"quote-A"}},
			{Text: "Eliminovaná hypotéza", Status: StatusEliminatedAll},
		},
	}
	feed := a1Feed(&rep)

	want := verifierFeedHypothesesLabel + "\n" +
		"- hypothesis: Aktívna hypotéza\n" +
		"  status: ACTIVE\n" +
		verifierFeedEvidenceLabel + feedTestEvA + "\n" +
		"  quoted_evidence: [\"quote-A\"]\n" +
		"- hypothesis: Eliminovaná hypotéza\n" +
		"  status: ELIMINATED_ALL\n" +
		"  evidence_ids: none\n"
	if !strings.Contains(feed, want) {
		t.Fatalf("hypotézy nemajú očakávaný render:\n%s", feed)
	}
}

// feedExcerptIDs — IDs excerpt blokov v poradí výskytu (pomocník S5 testov).
func feedExcerptIDs(feed string) []string {
	var out []string
	for _, ln := range strings.SplitAfter(feed, "\n") {
		if !strings.HasPrefix(ln, "[evidence_id=") {
			continue
		}
		out = append(out, strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(ln, "\n"), "[evidence_id="), "]"))
	}
	return out
}

// TestVerifierFeed_DerivedFromExcerptPresent — S5 (#204 note 8341 item 6,
// promote probe TestProbeDerivedFromHasExcerptSpec): derived_from ID, ktorý NIE
// je v claims[].evidence_ids ani root_cause.evidence_ids, musí dostať EVIDENCE
// EXCERPTS blok — inak verifier klasifikuje reálne ID ako unknown_evidence →
// kolárny hard reject. Negatívna kontrola: bez derived_from sa feed nemení.
func TestVerifierFeed_DerivedFromExcerptPresent(t *testing.T) {
	const evIn = feedTestEvA
	rep := FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "s", EvidenceIDs: []string{evIn}},
		Claims: []Claim{{
			Text:           "odvodené číslo plynie z riadkov",
			EvidenceIDs:    []string{evIn},
			QuotedEvidence: []string{"rate 154"},
			DerivedFrom:    []string{evIn, feedTestEvDerived1},
		}},
	}
	feed := a1Feed(&rep)
	if !strings.Contains(feed, verifierFeedDerivedLabel+evIn+", "+feedTestEvDerived1+"\n") {
		t.Fatalf("derived_from riadok chýba vo feede:\n%s", feed)
	}
	if !strings.Contains(feed, a1FeedExcerpt(feedTestEvDerived1, "raw excerpt")) {
		t.Fatalf("derived_from-only ID nemá excerpt blok (unknown_evidence riziko):\n%s", feed)
	}
	// Dedupe: evIn (evidence_ids aj derived_from) má práve jeden blok.
	if n := strings.Count(feed, "[evidence_id="+evIn+"]\n"); n != 1 {
		t.Fatalf("evIn excerpt blokov=%d, čakám 1:\n%s", n, feed)
	}
	// Pozitívna kontrola invariantu I6: každé derived_from ID v CLAIMS bloku má
	// excerpt entry (kým sa zmestí do budgetu) — žiadne unattached ID.
	for _, id := range []string{evIn, feedTestEvDerived1} {
		if !strings.Contains(feed, "[evidence_id="+id+"]\n") {
			t.Fatalf("referencované ID %s bez excerpt entry:\n%s", id, feed)
		}
	}
	// Negatívna kontrola: report bez derived_from → žiadny derived-only blok.
	plain := a1Feed(&FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "s", EvidenceIDs: []string{evIn}},
		Claims:    []Claim{{Text: "c", EvidenceIDs: []string{evIn}}},
	})
	if strings.Contains(plain, verifierFeedDerivedLabel) ||
		strings.Contains(plain, "[evidence_id="+feedTestEvDerived1+"]") {
		t.Fatalf("report bez derived_from nesmie meniť feed:\n%s", plain)
	}
}

// TestVerifierFeed_DerivedFromExcerptBudget — S5 (#204 note 8341 item 6) +
// review finding (#235 AK-1): excerpt list zostáva bounded verifierMaxExcerpts, ale
// poradie je PRIORITNÉ — root_cause.evidence_ids + derived_from prvé, legacy
// claims[].evidence_ids až po nich; ID za budgetom je v BUDGET sekcii (bez
// excerptu), takže derived ID nikdy nevypadne na úkor legacy claim ID.
func TestVerifierFeed_DerivedFromExcerptBudget(t *testing.T) {
	rep := FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "s", EvidenceIDs: []string{feedTestBudgetIDs[5]}},
	}
	for i := 0; i < 5; i++ {
		rep.Claims = append(rep.Claims, Claim{Text: "c", EvidenceIDs: []string{feedTestBudgetIDs[i]}})
	}
	rep.Claims[4].DerivedFrom = []string{feedTestEvDerived1, feedTestEvDerived2, feedTestEvDerived3}

	feed := a1Feed(&rep)
	// Determinizmus: dva behy nad tým istým reportom sú bajtovo identické.
	if again := a1Feed(&rep); again != feed {
		t.Fatalf("feed nie je deterministický:\n1=%s\n2=%s", feed, again)
	}
	got := feedExcerptIDs(feed)
	if len(got) != verifierMaxExcerpts {
		t.Fatalf("excerpt blokov=%d, čakám bound %d: %v", len(got), verifierMaxExcerpts, got)
	}
	// review finding (#235 AK-1): root_cause (e6) + derived (d1,d2,d3) PRED legacy ID.
	want := []string{feedTestBudgetIDs[5], feedTestEvDerived1, feedTestEvDerived2, feedTestEvDerived3,
		feedTestBudgetIDs[0], feedTestBudgetIDs[1], feedTestBudgetIDs[2], feedTestBudgetIDs[3]}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("poradie excerptov nedeterministické/nesprávne\n got=%v\nwant=%v", got, want)
	}
	if !strings.Contains(feed, "... [truncated: 1 more evidence excerpts]\n") {
		t.Fatalf("chýba truncation marker (9 ID − bound 8 = 1):\n%s", feed)
	}
	// AK-1/AK-2: ID za budgetom nemá excerpt blok, ale JE uvedené v BUDGET
	// sekcii (listed but not excerpted) — verifier ho nesmie vidieť ako chýbajúci.
	if strings.Contains(feed, "[evidence_id="+feedTestBudgetIDs[4]+"]") {
		t.Fatalf("ID nad budgetom nesmie mať excerpt blok:\n%s", feed)
	}
	if !strings.Contains(feed, verifierFeedBudgetLabel+"\n"+feedTestBudgetIDs[4]+"\n") {
		t.Fatalf("ID nad budgetom chýba v BUDGET sekcii:\n%s", feed)
	}
}

// ptrReport — adresa lokálnej kópie reportu (test helper).
func ptrReport(rep FinalReport) *FinalReport { return &rep }

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
