// review finding — verifier feed ordering: #235 zaviedlo poradie
// root_cause.evidence_ids → claims[].derived_from → legacy claims[].evidence_ids
// so ZDIEĽANÝM budgetom verifierMaxExcerpts. Na reportoch BEZ derived_from to
// presúvalo legacy claim ID do BUDGET-LISTED a menilo vstup verifiera na
// necieľových reportoch (probe D: e5–e7 displaced). Testy pinujú:
//
//	AK-1: pred/po meranie nad commitnutými korpusmi — počet reportov so
//	      zmeneným feedom, posunuté ID z excerpt budgetu, distribúcia
//	      uložených verifier_verdict na zmenenej (necieľovej) triede.
//	AK-2: zúžené pravidlo — rc-priorita LEN keď report nesie derived_from;
//	      bez derived_from sa vracia pre-#235 poradie claims-first.
//	AK-3: test pinuje report s rc.evidence_ids, bez derived_from a >8 ID →
//	      feed presne v pre-#235 poradí (excerpty aj BUDGET-LISTED).
//	AK-4: #235 pôvodný prípad (derived_from prítomné) ostáva bajtovo rovnaký.
//
// Pre-#235 poradie je VERBATIM rekonštrukcia z
// `git show ed1f20c~1:internal/core/agentloop/quorum.go` (claims → rc →
// derived_from), nie odhad; post-#235 referencia je verbatim z ed1f20c.
// Meranie je deterministické nad commitnutým korpusom (SHA-lock manifest).
package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// er54CorpusRoot — koreň commitnutých korpusov (test beží s cwd = package dir).
const er54CorpusRoot = "../../../tools/claim-audit"

// Názvy korpusov merania (golden = post-#235 regate; v3 freeze 10-28 pred
// #235; v2 freeze 10-24 pred #235).
const (
	er54GoldenCorpus = "golden"
	er54V3Corpus     = "corpus-v3"
	er54V2Corpus     = "corpus-v2"
)

// er54HasDerivedFrom — true keď report nesie aspoň jedno NEPRÁZDNE
// claims[].derived_from ID. Presne táto podmienka zapína rc-prioritu
// (prázdny reťazec v derived_from nesie nulovú prioritu).
func er54HasDerivedFrom(report *FinalReport) bool {
	for i := range report.Claims {
		for _, id := range report.Claims[i].DerivedFrom {
			if id != "" {
				return true
			}
		}
	}
	return false
}

// er54AddUnique — dedup append (prvé výskyty vyhrajú, prázdne ID preskočené);
// zrkadlí add() z produkčného verifierEvidenceIDs.
func er54AddUnique(out []string, seen map[string]bool, ids []string) []string {
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// er54Pre235EvidenceIDs — VERBATIM pre-#235 poradie z ed1f20c~1:
// claims[].evidence_ids → root_cause.evidence_ids → claims[].derived_from.
func er54Pre235EvidenceIDs(report *FinalReport) []string {
	seen := make(map[string]bool)
	var out []string
	for _, cl := range report.Claims {
		out = er54AddUnique(out, seen, cl.EvidenceIDs)
	}
	out = er54AddUnique(out, seen, report.RootCause.EvidenceIDs)
	for _, cl := range report.Claims {
		out = er54AddUnique(out, seen, cl.DerivedFrom)
	}
	return out
}

// er54Post235EvidenceIDs — VERBATIM #235 (ed1f20c) poradie:
// root_cause.evidence_ids → claims[].derived_from → claims[].evidence_ids.
func er54Post235EvidenceIDs(report *FinalReport) []string {
	seen := make(map[string]bool)
	var out []string
	out = er54AddUnique(out, seen, report.RootCause.EvidenceIDs)
	for _, cl := range report.Claims {
		out = er54AddUnique(out, seen, cl.DerivedFrom)
	}
	for _, cl := range report.Claims {
		out = er54AddUnique(out, seen, cl.EvidenceIDs)
	}
	return out
}

// er54BudgetSet — množina ID, ktoré dostanú excerpt (prvých
// verifierMaxExcerpts poradia) — presne ids[:len-overflow] z
// buildVerifierRequest.
func er54BudgetSet(ids []string) map[string]bool {
	n := min(len(ids), verifierMaxExcerpts)
	set := make(map[string]bool, n)
	for _, id := range ids[:n] {
		set[id] = true
	}
	return set
}

// er54Displaced — počet ID, ktoré mali excerpt v pre-#235 poradí a pod #235
// poradím vypadli do BUDGET-LISTED (verifier ich vidí bez excerptu).
func er54Displaced(pre, post []string) int {
	preSet, postSet := er54BudgetSet(pre), er54BudgetSet(post)
	n := 0
	for id := range preSet {
		if !postSet[id] {
			n++
		}
	}
	return n
}

// er54CorpusReport — jeden report z korpusu + jeho uložený verdict.
type er54CorpusReport struct {
	InvestigationID string
	Verdict         string
	Report          FinalReport
}

// er54CorpusFile — korpusový súbor: report stĺpce + plný report.json (tvar
// zrkadlí qualityreplay.Investigation/Report; agentloop nesmie importovať
// qualityreplay — vrstvenie by bolo cyklické).
type er54CorpusFile struct {
	Report *struct {
		VerifierVerdict string          `json:"verifier_verdict"`
		JSON            json.RawMessage `json:"json"`
	} `json:"report"`
}

// er54LoadReports — načíta všetky reporty korpusu (investigation bez reportu
// sa preskočí; počet súborov sa vracia pre pin). Poradie = abecedné (ReadDir).
func er54LoadReports(t *testing.T, corpus string) ([]er54CorpusReport, int) {
	t.Helper()
	dir := filepath.Join(er54CorpusRoot, corpus, "corpus")
	if _, err := os.Stat(dir); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("korpus %s nečitateľný: %v", corpus, err)
	}
	reports := make([]er54CorpusReport, 0, len(entries))
	files := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		files++
		var f er54CorpusFile
		data, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			t.Fatalf("%s/%s: %v", corpus, e.Name(), rerr)
		}
		if uerr := json.Unmarshal(data, &f); uerr != nil {
			t.Fatalf("%s/%s parse: %v", corpus, e.Name(), uerr)
		}
		if f.Report == nil {
			continue // investigation bez reportu (v3: 4, v2: 2)
		}
		var rep FinalReport
		if perr := json.Unmarshal(f.Report.JSON, &rep); perr != nil {
			t.Fatalf("%s/%s report.json drift: %v", corpus, e.Name(), perr)
		}
		reports = append(reports, er54CorpusReport{
			InvestigationID: strings.TrimSuffix(e.Name(), ".json"),
			Verdict:         f.Report.VerifierVerdict,
			Report:          rep,
		})
	}
	return reports, files
}

// er54MeasureResult — pred/po meranie jedného korpusu (AK-1).
type er54MeasureResult struct {
	Reports            int
	WithDerived        int
	Changed            int
	ChangedNoDerived   int
	ChangedWithDerived int
	DisplacedTotal     int
	DisplacedMax       int
	DisplacedHist      map[int]int
	// Verdicts — uložené verifier_verdict na zmenenej NECIEĽOVEJ triede
	// (bez derived_from); LLM verdikty sa v replay nedajú prepočítať, takže
	// toto je pred/po proxy (golden post-#235 vs v3/v2 pre-#235 éra).
	Verdicts map[string]int
}

// er54Measure — spočíta feed-zmeny pre-#235 vs #235 poradia nad reportami.
func er54Measure(reports []er54CorpusReport) er54MeasureResult {
	m := er54MeasureResult{
		Reports:       len(reports),
		DisplacedHist: make(map[int]int),
		Verdicts:      make(map[string]int),
	}
	for i := range reports {
		rep := &reports[i].Report
		hasDerived := er54HasDerivedFrom(rep)
		if hasDerived {
			m.WithDerived++
		}
		pre := er54Pre235EvidenceIDs(rep)
		post := er54Post235EvidenceIDs(rep)
		if slices.Equal(pre, post) {
			continue
		}
		m.Changed++
		if hasDerived {
			m.ChangedWithDerived++
			continue
		}
		m.ChangedNoDerived++
		displaced := er54Displaced(pre, post)
		m.DisplacedTotal += displaced
		m.DisplacedMax = max(m.DisplacedMax, displaced)
		m.DisplacedHist[displaced]++
		m.Verdicts[reports[i].Verdict]++
	}
	return m
}

// TestER54_FeedOrderingMeasurement — AK-1: pred/po meranie nad commitnutými
// korpusmi. Pinuje počty, ktoré idú do issue komentára a MR; loguje úplné
// čísla (posuny ID, distribúcia verdictov na necieľovej triede).
func TestER54_FeedOrderingMeasurement(t *testing.T) {
	cases := []struct {
		corpus             string
		files              int
		reports            int
		withDerived        int
		changed            int
		changedNoDerived   int
		changedWithDerived int
		displacedTotal     int
		displacedMax       int
	}{
		{er54GoldenCorpus, 80, 80, 0, 79, 79, 0, 204, 6},
		{er54V3Corpus, 30, 26, 1, 26, 25, 1, 63, 6},
		{er54V2Corpus, 30, 28, 0, 25, 25, 0, 57, 6},
	}
	for _, tc := range cases {
		t.Run(tc.corpus, func(t *testing.T) {
			reports, files := er54LoadReports(t, tc.corpus)
			m := er54Measure(reports)
			t.Logf("%s: files=%d reports=%d with_derived=%d feed_changed=%d "+
				"(no_derived=%d with_derived=%d) displaced_total=%d displaced_max=%d "+
				"displaced_hist=%v verdicts_changed_no_derived=%v",
				tc.corpus, files, m.Reports, m.WithDerived, m.Changed,
				m.ChangedNoDerived, m.ChangedWithDerived, m.DisplacedTotal, m.DisplacedMax,
				m.DisplacedHist, m.Verdicts)

			checks := []struct {
				name string
				got  int
				want int
			}{
				{"files", files, tc.files},
				{"reports", m.Reports, tc.reports},
				{"with_derived", m.WithDerived, tc.withDerived},
				{"feed_changed", m.Changed, tc.changed},
				{"changed_no_derived", m.ChangedNoDerived, tc.changedNoDerived},
				{"changed_with_derived", m.ChangedWithDerived, tc.changedWithDerived},
				{"displaced_total", m.DisplacedTotal, tc.displacedTotal},
				{"displaced_max", m.DisplacedMax, tc.displacedMax},
			}
			for _, c := range checks {
				if c.got != c.want {
					t.Fatalf("%s: %s=%d, čakám pin %d (meranie sa zmenilo)", tc.corpus, c.name, c.got, c.want)
				}
			}
			// Distribúcia verdictov musí sedieť s počtom zmenených reportov.
			sum := 0
			for _, n := range m.Verdicts {
				sum += n
			}
			if sum != m.ChangedNoDerived {
				t.Fatalf("%s: verdict distribúcia sum=%d != changed_no_derived=%d", tc.corpus, sum, m.ChangedNoDerived)
			}
		})
	}
}

// TestER54_ImplementationMatchesNarrowedRule — AK-2: produkčná
// verifierEvidenceIDs musí nad CELÝM commitnutým korpusom vracať presne
// zúžené pravidlo: derived_from prítomné → #235 poradie; bez derived_from →
// pre-#235 poradie (pred fixom tu padá necieľová trieda).
func TestER54_ImplementationMatchesNarrowedRule(t *testing.T) {
	for _, corpus := range []string{er54GoldenCorpus, er54V3Corpus, er54V2Corpus} {
		t.Run(corpus, func(t *testing.T) {
			reports, _ := er54LoadReports(t, corpus)
			for i := range reports {
				rep := &reports[i].Report
				want := er54Pre235EvidenceIDs(rep)
				rule := "pre-#235 (bez derived_from)"
				if er54HasDerivedFrom(rep) {
					want = er54Post235EvidenceIDs(rep)
					rule = "#235 (derived_from)"
				}
				if got := verifierEvidenceIDs(rep); !slices.Equal(got, want) {
					t.Fatalf("%s/%s: %s poradie sa líši\n got=%v\nwant=%v",
						corpus, reports[i].InvestigationID, rule, got, want)
				}
			}
		})
	}
}

// Ak-3 fixture ID helpers (osobný ID priestor, žiadny kolízny s inými testami).
func er54ClaimID(i int) string { return fmt.Sprintf("01900000-0000-7000-8000-0000000c54%02d", i) }

func er54DerivedID(i int) string { return fmt.Sprintf("01900000-0000-7000-8000-0000000d54%02d", i) }

const (
	// er54ClaimCount — > verifierMaxExcerpts (8): budget sa naozaj oreže.
	er54ClaimCount = 10
	// er54RootCauseID — rc.evidence_ids, ktoré pod #235 poradím ukradnú
	// excerpt legacy claimom (probe D scenár: e5–e7 displaced).
	er54RootCauseID = "01900000-0000-7000-8000-0000000a5400"
)

// er54BudgetReport — report s rc.evidence_ids + BEZ derived_from + 10 ID
// (nad budgetom 8). #235 poradie ho mení, zúžené pravidlo nie.
func er54BudgetReport() *FinalReport {
	rep := &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "er54", EvidenceIDs: []string{er54ClaimID(8), er54ClaimID(9)}},
	}
	for i := 0; i < er54ClaimCount; i++ {
		rep.Claims = append(rep.Claims, Claim{Text: fmt.Sprintf("claim %d", i), EvidenceIDs: []string{er54ClaimID(i)}})
	}
	return rep
}

// er54Feed — verifier feed (user message) s fetcherom, ktorý pozná VŠETKY ID
// (BUDGET-LISTED musí obsahovať reálne ID za budgetom, nie prázdnu sekciu).
func er54Feed(rep *FinalReport) string {
	loop := NewAgentLoop(Config{EvidenceFetcher: &fakeFetcher{raw: []byte("raw excerpt")}})
	return loop.buildVerifierRequest(context.Background(), rep).Messages[0].Content
}

// feedOrderTestBudgetIDs — expectované excerpt poradie pre AK-3 fixture
// (claims-first, pre-#235): c0..c7 dostanú excerpt, c8/c9 sú BUDGET-LISTED.
func er54BudgetExcerptIDs() []string {
	out := make([]string, 0, verifierMaxExcerpts)
	for i := 0; i < verifierMaxExcerpts; i++ {
		out = append(out, er54ClaimID(i))
	}
	return out
}

// TestER54_NoDerivedFromKeepsPre235Order — AK-3 PIN: report s
// rc.evidence_ids, BEZ derived_from a >8 ID musí mať feed presne v pre-#235
// poradí (claims-first). Pod #235 poradím by rc ID (c8, c9) vytlačili c6, c7
// z excerpt budgetu do BUDGET-LISTED — tento test to zakazuje.
func TestER54_NoDerivedFromKeepsPre235Order(t *testing.T) {
	rep := er54BudgetReport()

	if got := verifierEvidenceIDs(rep); !slices.Equal(got, er54Pre235EvidenceIDs(rep)) {
		t.Fatalf("poradie ID nie je pre-#235 (claims-first)\n got=%v\nwant=%v", got, er54Pre235EvidenceIDs(rep))
	}

	feed := er54Feed(rep)
	if again := er54Feed(rep); again != feed {
		t.Fatalf("feed nie je deterministický")
	}
	// Excerpty: presne c0..c7 (pre-#235 poradie orezané budgetom 8).
	if got := feedExcerptIDs(feed); !slices.Equal(got, er54BudgetExcerptIDs()) {
		t.Fatalf("excerpt poradie=%v, čakám pre-#235 %v", got, er54BudgetExcerptIDs())
	}
	// c8, c9 (rc ID) sú za budgetom → BUDGET-LISTED, bez excerpt bloku.
	if strings.Contains(feed, "[evidence_id="+er54ClaimID(8)+"]") ||
		strings.Contains(feed, "[evidence_id="+er54ClaimID(9)+"]") {
		t.Fatalf("rc ID nad budgetom nesmie mať excerpt blok:\n%s", feed)
	}
	wantBudget := verifierFeedBudgetLabel + "\n" + er54ClaimID(8) + "\n" + er54ClaimID(9) + "\n"
	if !strings.Contains(feed, wantBudget) {
		t.Fatalf("BUDGET-LISTED sekcia nemá c8/c9:\n%s", feed)
	}
	if !strings.Contains(feed, "... [truncated: 2 more evidence excerpts]\n") {
		t.Fatalf("chýba truncation marker (10 ID − budget 8 = 2):\n%s", feed)
	}
}

// TestER54_DerivedFromPriorityPreserved — AK-4: report S derived_from musí
// ostať na #235 poradí (rc → derived_from → legacy claims); zúženie pravidla
// sa ho nesmie dotknúť (pôvodný účel #235: derived ID bez excerptu = falošný
// unknown_evidence hard reject).
func TestER54_DerivedFromPriorityPreserved(t *testing.T) {
	rep := &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "er54 derived", EvidenceIDs: []string{er54RootCauseID}},
	}
	for i := 0; i < er54ClaimCount; i++ {
		rep.Claims = append(rep.Claims, Claim{Text: fmt.Sprintf("claim %d", i), EvidenceIDs: []string{er54ClaimID(i)}})
	}
	rep.Claims[0].DerivedFrom = []string{er54DerivedID(0), er54DerivedID(1)}

	wantIDs := append([]string{er54RootCauseID, er54DerivedID(0), er54DerivedID(1)}, er54ClaimID(0))
	for i := 1; i < er54ClaimCount; i++ {
		wantIDs = append(wantIDs, er54ClaimID(i))
	}
	if got := verifierEvidenceIDs(rep); !slices.Equal(got, wantIDs) {
		t.Fatalf("derived_from poradie sa zmenilo\n got=%v\nwant=%v", got, wantIDs)
	}
	if !slices.Equal(verifierEvidenceIDs(rep), er54Post235EvidenceIDs(rep)) {
		t.Fatalf("derived_from report sa odchýlil od #235 referencie")
	}

	feed := er54Feed(rep)
	// Excerpty: rc + 2 derived + prvé 5 legacy claim ID (budget 8).
	wantExcerpts := []string{er54RootCauseID, er54DerivedID(0), er54DerivedID(1),
		er54ClaimID(0), er54ClaimID(1), er54ClaimID(2), er54ClaimID(3), er54ClaimID(4)}
	if got := feedExcerptIDs(feed); !slices.Equal(got, wantExcerpts) {
		t.Fatalf("derived_from excerpt poradie=%v, čakám %v", got, wantExcerpts)
	}
	for _, id := range []string{er54DerivedID(0), er54DerivedID(1)} {
		if !strings.Contains(feed, "[evidence_id="+id+"]") {
			t.Fatalf("derived_from ID %s nemá excerpt (AK-4 regresia):\n%s", id, feed)
		}
	}
	// Legacy claim ID za budgetom sú BUDGET-LISTED.
	wantBudget := verifierFeedBudgetLabel + "\n"
	for i := 5; i < er54ClaimCount; i++ {
		wantBudget += er54ClaimID(i) + "\n"
	}
	if !strings.Contains(feed, wantBudget) {
		t.Fatalf("BUDGET-LISTED sekcia nemá legacy ID za budgetom:\n%s", feed)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
