// review finding — derived_from ID padá na budgete excerptov → falošný
// unknown_evidence hard reject. Testy pinujú OBE vrstvy frozen spec:
//
//	AK-1: root_cause.evidence_ids + claims[].derived_from majú excerpt aj pri
//	      >8 evidence ID (prioritné poradie v budgete) a reálne ID za budgetom
//	      sú v BUDGET sekcii feedu (listed but not excerpted).
//	AK-2: verifier unknown_evidence na budget-listed ID NEspustí hard reject
//	      (deterministický shield v kóde, nie len prompt pravidlo).
//	AK-3: phantom ID (store ho nepozná / v feede nie je) stále → hard reject.
//	AK-4: gnothective_verifier_feed_truncated_total{reason="excerpts"} sa
//	      zaznamená raz za orezaný feed (nil seam = no-op).
//
// Čisto in-memory (fake fetcher), deterministické.
package agentloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

const (
	// er51PhantomID — UUID, ktorý evidence store nepozná (AK-3).
	er51PhantomID = "01900000-0000-7000-8000-0000000000f9"
	// er51ReportClaims — 12 evidence ID v reporte (Zadanie 3 test matica).
	er51ReportClaims = 12
	// er51ReportDerived — 3 derived_from ID (Zadanie 3 test matica).
	er51ReportDerived = 3
)

// er51EvidenceID / er51DerivedID — deterministické UUID tvary pre maticu.
func er51EvidenceID(i int) string {
	return fmt.Sprintf("01900000-0000-7000-8000-00000000e1%02d", i)
}

func er51DerivedID(i int) string {
	return fmt.Sprintf("01900000-0000-7000-8000-00000000d2%02d", i)
}

// er51Fetcher — fake EvidenceFetcher: známe ID vráti excerpt, neznáme chybu
// (phantom). Known set sa zadáva mapou, takže test vie vynechať konkrétne ID.
type er51Fetcher struct{ known map[string][]byte }

func newER51Fetcher(known []string) *er51Fetcher {
	m := make(map[string][]byte, len(known))
	for _, id := range known {
		m[id] = []byte("raw excerpt for " + id)
	}
	return &er51Fetcher{known: m}
}

func (f *er51Fetcher) Fetch(_ context.Context, id string) ([]byte, string, error) {
	raw, ok := f.known[id]
	if !ok {
		return nil, "", errors.New("evidence not found: " + id)
	}
	return raw, "", nil
}

// er51KnownIDs — 12 claim evidence ID + 3 derived_from ID (bez phantómov).
func er51KnownIDs() []string {
	ids := make([]string, 0, er51ReportClaims+er51ReportDerived)
	for i := 0; i < er51ReportClaims; i++ {
		ids = append(ids, er51EvidenceID(i))
	}
	for i := 0; i < er51ReportDerived; i++ {
		ids = append(ids, er51DerivedID(i))
	}
	return ids
}

// er51Report — PROVEN report s 12 claim evidence ID + 3 derived_from (prvý
// claim). Derived_from sú na claim[0], takže prioritné poradie ich musí
// dostať do excerpt budgetu.
func er51Report() *FinalReport {
	rep := &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "er51 root cause", Confidence: 0.9},
	}
	for i := 0; i < er51ReportClaims; i++ {
		rep.Claims = append(rep.Claims, Claim{Text: fmt.Sprintf("claim %d", i), EvidenceIDs: []string{er51EvidenceID(i)}})
	}
	for i := 0; i < er51ReportDerived; i++ {
		rep.Claims[0].DerivedFrom = append(rep.Claims[0].DerivedFrom, er51DerivedID(i))
	}
	return rep
}

// er51Feed — verifier feed (user message) pre report.
func er51Feed(loop *AgentLoop, rep *FinalReport) string {
	return loop.buildVerifierRequest(context.Background(), rep).Messages[0].Content
}

// TestER51_DerivedFromHasExcerptAt12Plus3 — AK-1 + Zadanie 3: report s 12
// evidence ID + 3 derived_from má derived ID excerpt; legacy ID za budgetom sú
// v BUDGET sekcii (bez excerptu) a feed je deterministický.
func TestER51_DerivedFromHasExcerptAt12Plus3(t *testing.T) {
	loop := NewAgentLoop(Config{EvidenceFetcher: newER51Fetcher(er51KnownIDs())})
	rep := er51Report()
	feed := er51Feed(loop, rep)

	if again := er51Feed(loop, rep); again != feed {
		t.Fatalf("feed nie je deterministický")
	}

	// AK-1: každé derived_from ID má excerpt blok.
	for i := 0; i < er51ReportDerived; i++ {
		if !strings.Contains(feed, "[evidence_id="+er51DerivedID(i)+"]") {
			t.Fatalf("derived_from ID %s nemá excerpt (AK-1):\n%s", er51DerivedID(i), feed)
		}
	}
	got := feedExcerptIDs(feed)
	if len(got) != verifierMaxExcerpts {
		t.Fatalf("excerpt blokov=%d, čakám bound %d", len(got), verifierMaxExcerpts)
	}
	// Priorita: derived_from prvé, legacy claim ID až po nich.
	want := []string{er51DerivedID(0), er51DerivedID(1), er51DerivedID(2),
		er51EvidenceID(0), er51EvidenceID(1), er51EvidenceID(2), er51EvidenceID(3), er51EvidenceID(4)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("poradie excerptov=%v, čakám %v", got, want)
	}

	// AK-1/AK-2: reálne legacy ID za budgetom sú uvedené v BUDGET sekcii.
	if !strings.Contains(feed, verifierFeedBudgetLabel) {
		t.Fatalf("chýba BUDGET sekcia (listed but not excerpted):\n%s", feed)
	}
	for i := verifierMaxExcerpts - er51ReportDerived; i < er51ReportClaims; i++ {
		if !strings.Contains(feed, "\n"+er51EvidenceID(i)+"\n") {
			t.Fatalf("ID za budgetom %s chýba v BUDGET sekcii:\n%s", er51EvidenceID(i), feed)
		}
	}
	// Fantóm nikdy nie je v feede (AK-3 drží unknown_evidence cestu).
	if strings.Contains(feed, er51PhantomID) {
		t.Fatalf("phantom ID sa objavil vo feede:\n%s", feed)
	}
}

// TestER51_BudgetListedUnknownEvidenceNotHardReject — AK-2: verifier nahlási
// unknown_evidence na REÁLNE ID, ktoré bolo vo feede len v BUDGET sekcii →
// žiadny hard reject; report ostáva PROVEN (downgrade/degraded cesta).
func TestER51_BudgetListedUnknownEvidenceNotHardReject(t *testing.T) {
	rec := &fakeVerdictRecorder{}
	loop := NewAgentLoop(Config{
		EvidenceFetcher:         newER51Fetcher(er51KnownIDs()),
		Logger:                  nopLogger{},
		VerifierVerdictRecorder: rec,
	})
	rep := er51Report()
	budgetListed := er51EvidenceID(er51ReportClaims - 1) // posledné legacy ID = mimo excerpt budgetu
	parsed := verifierVerdictPayload{
		Verdict: verifierVerdictRejected,
		Reason:  "no excerpt visible",
		CitationFailures: []VerifierCitationFailure{
			{ClaimIndex: er51ReportClaims - 1, EvidenceID: budgetListed, Kind: verifierCitationKindUnknownEvidence},
		},
	}
	loop.applyVerifierVerdict(context.Background(), investigate.ExecutionInput{}, rep, "verifier-x", "producer-y", parsed)

	if rep.RootCause.Status != StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (budget-listed ID nesmie byť hard reject)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict == verifierVerdictRejected {
		t.Fatalf("verdict=%q, čakám downgrade (degraded), nie hard reject", rep.VerifierVerdict)
	}
	if len(rec.verdicts) != 1 || rec.verdicts[0] != verifierVerdictDegraded {
		t.Fatalf("RecordVerdict=%v, čakám [degraded]", rec.verdicts)
	}
}

// TestER51_PhantomUnknownEvidenceStillHardReject — AK-3 regresia: phantom ID
// (store ho nepozná; v feede nie je) musí stále spustiť unknown_evidence hard
// reject — aj keď report má >8 ID, aj keď je phantom v reporte za budgetom.
func TestER51_PhantomUnknownEvidenceStillHardReject(t *testing.T) {
	cases := []struct {
		name     string
		report   func() *FinalReport
		evidence string
	}{
		{
			name:     "phantom mimo reportu",
			report:   er51Report,
			evidence: er51PhantomID,
		},
		{
			name: "phantom v reporte za budgetom (store ho nepozná)",
			report: func() *FinalReport {
				rep := er51Report()
				rep.Claims[er51ReportClaims-1].EvidenceIDs = []string{er51PhantomID}
				return rep
			},
			evidence: er51PhantomID,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := NewAgentLoop(Config{
				EvidenceFetcher: newER51Fetcher(er51KnownIDs()),
				Logger:          nopLogger{},
			})
			rep := tc.report()
			parsed := verifierVerdictPayload{
				Verdict: verifierVerdictRejected,
				Reason:  "phantom evidence id",
				CitationFailures: []VerifierCitationFailure{
					{ClaimIndex: 0, EvidenceID: tc.evidence, Kind: verifierCitationKindUnknownEvidence},
				},
			}
			loop.applyVerifierVerdict(context.Background(), investigate.ExecutionInput{}, rep, "verifier-x", "producer-y", parsed)

			if rep.RootCause.Status != StatusUnresolved {
				t.Fatalf("status=%q, čakám UNRESOLVED (AK-3 phantom hard reject)", rep.RootCause.Status)
			}
			if rep.VerifierVerdict != verifierVerdictRejected {
				t.Fatalf("verdict=%q, čakám rejected", rep.VerifierVerdict)
			}
			if len(rep.CitationFailures) != 1 || rep.CitationFailures[0].EvidenceID != tc.evidence {
				t.Fatalf("CitationFailures=%+v, čakám zrkadlený phantom", rep.CitationFailures)
			}
		})
	}
}

// fakeFeedTruncRecorder — capture RecordFeedTruncated volaní (AK-4).
type fakeFeedTruncRecorder struct{ reasons []string }

func (f *fakeFeedTruncRecorder) RecordFeedTruncated(_ context.Context, reason string) {
	f.reasons = append(f.reasons, reason)
}

// TestER51_FeedTruncationMetric — AK-4: orezaný feed zapíše PRÁVE JEDNU
// observáciu reason="excerpts"; feed bez orezu nezapíše nič (nil seam no-op je
// pokrytý všetkými ostatnými testami, ktoré recorder nemajú).
func TestER51_FeedTruncationMetric(t *testing.T) {
	rec := &fakeFeedTruncRecorder{}
	loop := NewAgentLoop(Config{
		EvidenceFetcher:               newER51Fetcher(er51KnownIDs()),
		VerifierFeedTruncatedRecorder: rec,
	})

	er51Feed(loop, er51Report())
	if len(rec.reasons) != 1 || rec.reasons[0] != verifierFeedTruncReasonExcerpts {
		t.Fatalf("RecordFeedTruncated=%v, čakám [excerpts]", rec.reasons)
	}

	// Feed bez orezu (2 ID) → žiadna ďalšia observácia.
	small := &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "s", EvidenceIDs: []string{er51EvidenceID(0)}},
		Claims:    []Claim{{Text: "c", EvidenceIDs: []string{er51EvidenceID(1)}}},
	}
	er51Feed(loop, small)
	if len(rec.reasons) != 1 {
		t.Fatalf("RecordFeedTruncated=%v, čakám bez ďalšej observácie", rec.reasons)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
