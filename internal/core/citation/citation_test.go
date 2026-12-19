package citation

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// fakeStore — fake citation.EvidenceStore pre testy. sources — zdrojová
// identita dôkazu (F-311, requirement): evidence_id -> query (napr. LogQL
// selektor); chýbajúci kľúč/nil mapa = žiadny zdroj (excerpt-only báza).
// truncated — Material.Truncated per evidence (requirement): nil mapa =
// všetko netruncované (zero-value; existujúce testy bez zmeny).
// tools — Material.SourceTool per evidence (S-A, requirement): kanonické
// meno nástroja dôkazu (napr. loki_query); nil mapa = bez tool identity →
// kompozícia degeneruje na query (pôvodné správanie, staršie testy bez zmeny).
type fakeStore struct {
	data      map[string][]byte // evidence_id -> raw_result (porovnávacia báza)
	sources   map[string]string // evidence_id -> zdrojová query dôkazu; nil = bez zdroja
	tools     map[string]string // evidence_id -> tool meno dôkazu; nil = bez tool identity
	truncated map[string]bool   // evidence_id -> Material.Truncated; nil = netruncované
	errFor    map[string]error  // evidence_id -> vynútená chyba Get
	failAll   bool              // simuluje nedostupný store
	fetchCnt  int               // počet volaní Get (pre observability test)
}

func (s *fakeStore) Get(_ context.Context, id string) (Material, bool, error) {
	s.fetchCnt++
	return s.lookup(id)
}

// GetGroundingRaw — review finding: plné uložené raw pre fail-closed D13
// grounding. Fake nemá druhú vrstvu orezania — plné raw = Material.Raw
// (storageTruncated=false), takže sa chová ako produkcia bez DS-08 obálky.
// fetchCnt sa NEinkrementuje (meria Get cestu, nie grounding raw cestu).
func (s *fakeStore) GetGroundingRaw(_ context.Context, id string) ([]byte, bool, bool, error) {
	mat, found, err := s.lookup(id)
	if err != nil || !found {
		return nil, false, found, err
	}
	return mat.Raw, false, true, nil
}

// lookup — spoločné telo oboch port metód (rovnaké existencia/chybové hrany).
func (s *fakeStore) lookup(id string) (Material, bool, error) {
	if s.failAll {
		return Material{}, false, errors.New("store down")
	}
	if e, ok := s.errFor[id]; ok {
		return Material{}, false, e
	}
	raw, ok := s.data[id]
	if !ok {
		return Material{}, false, nil // neexistuje
	}
	return Material{Raw: raw, SourceQuery: s.sources[id], SourceTool: s.tools[id], Truncated: s.truncated[id]}, true, nil
}

func reportWithClaims(cls ...agentloop.Claim) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root"},
		Claims:    cls,
	}
}

// TestGateFabricatedEvidence — syntetický nezávislý claim s vyfabrikovaným
// evidence_id → zachytený: FAIL + ReasonEvidenceNotFound (AK #35).
func TestGateFabricatedEvidence(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{}}
	report := reportWithClaims(agentloop.Claim{
		Text:        "the API returned 500 because the DB pool was exhausted",
		EvidenceIDs: []string{"evidence-does-not-exist"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam 1 FAIL verdikt, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonEvidenceNotFound {
		t.Fatalf("reason = %q, want %q", verdicts[0].Reason, ReasonEvidenceNotFound)
	}
	if verdicts[0].EvidenceID != "evidence-does-not-exist" {
		t.Fatalf("evidenceID = %q, want chýbajúce id", verdicts[0].EvidenceID)
	}
}

// TestGateMismatchedExcerpt — reálne evidence_id, ale quoted_evidence snippet
// nepodobný citovanej báze (ratio < prah) → FAIL + ReasonExcerptMismatch.
func TestGateMismatchedExcerpt(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"E1": []byte("database connection pool exhausted, max connections = 100"),
	}}
	report := reportWithClaims(agentloop.Claim{
		Text:        "disk write latency spiked to 500 milliseconds on the volume",
		EvidenceIDs: []string{"E1"},
		// requirement: porovnáva sa quoted_evidence snippet (nie claim
		// text); snippet bez spoločného tokenu s bázou → ratio 0.
		QuotedEvidence: []string{"disk write latency spiked"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL (mismatch), got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonExcerptMismatch {
		t.Fatalf("reason = %q, want %q", verdicts[0].Reason, ReasonExcerptMismatch)
	}
	// I-1 regress: pri ratio 0.000 musí bestID stále niesť zadané evidence_id
	// (Verdict.EvidenceID = "" býval dopadom `best := 0.0` — ďalšie iterácie
	// r > 0 by ho síce nastavili, ale jedno-id WORST case nie).
	if verdicts[0].EvidenceID == "" {
		t.Fatalf("Verdict.EvidenceID prázdne pri ratio 0 — I-1 regresia (best-init)")
	}
	if verdicts[0].Ratio != 0 {
		t.Fatalf("ratio = %v, want 0 (úplne rozdielne tokeny = worst case)", verdicts[0].Ratio)
	}
}

// TestGateEquivalentExcerpt — quoted_evidence snippet sa líši IBA v
// identifikátoroch/číslach/kaze/whitespace/typoch → normalizovaný ratio
// capture equivalence → PASS (requirement: porovnávacou zložkou je
// snippet, nie celý claim text).
func TestGateEquivalentExcerpt(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"E2": []byte("ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"),
	}}
	// S-5 (requirement): claim timestamp musí byť v cited evidence (numeric
	// grounding) — test meria normalizáciu QUOTE, preto claim nesie ts bázy;
	// variácie identifikátorov ostávajú v quoted_evidence.
	report := reportWithClaims(agentloop.Claim{
		Text:        "error: Disk FULL on /dev/sda2 at 2026-09-11t10:00:00z (trace=9f8e7d6c5b4a3210)",
		EvidenceIDs: []string{"E2"},
		// Snippet: iný timestamp + iný hex trace + kaze/whitespace variácie;
		// po normalizácii identická token sekvencia (identifikátory → [ts]/
		// [hex:16], lowercase, whitespace collapse).
		QuotedEvidence: []string{"ERROR:  disk  full on /dev/sda1 at 2026-09-12T11:00:00Z (trace=9F8E7D6C5B4A3210)"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("očakávam PASS (ekvivalencia po normalizácii), got %+v", verdicts)
	}
	if verdicts[0].Ratio < 0.999 {
		t.Fatalf("ratio = %v, očakávam ~1.0 po normalizácii", verdicts[0].Ratio)
	}
}

// TestGateExistenceSeparateFromFuzzy — existencia je samostatná od fuzzy:
// neexistujúce evidence_id → existence FAIL (nie mismatch), aj keby excerpt
// teoreticky sedel.
func TestGateExistenceSeparateFromFuzzy(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{}}
	report := reportWithClaims(agentloop.Claim{
		Text:        "anything at all",
		EvidenceIDs: []string{"ghost-1", "ghost-2"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Reason != ReasonEvidenceNotFound {
		t.Fatalf("očakávam existence FAIL, got %+v", verdicts)
	}
	// hlási PRVÉ chýbajúce id (deterministické, poradie zachované).
	if verdicts[0].EvidenceID != "ghost-1" {
		t.Fatalf("evidenceID = %q, want ghost-1 (prvé chýbajúce)", verdicts[0].EvidenceID)
	}
}

// TestGateStoreUnavailable — store chyba (nie existencia) → Gate vracia chybu,
// volajúci ju zaloguje a NEaplikuje downgrade.
func TestGateStoreUnavailable(t *testing.T) {
	store := &fakeStore{failAll: true}
	report := reportWithClaims(agentloop.Claim{
		Text: "x", EvidenceIDs: []string{"E1"},
	})
	if _, err := Gate(context.Background(), report, store, DefaultThreshold); err == nil {
		t.Fatal("očakávam chybu z nedostupného store, got nil")
	}
}

// TestGateMultiEvidenceBestMatch — claim s viacerými evidence_ids: PASS ak
// quoted_evidence snippet matchne aspoň jednu použiteľnú bázu (best), existencia
// všetkých required.
func TestGateMultiEvidenceBestMatch(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"EA": []byte("completely unrelated evidence row"),
		"EB": []byte("ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"),
	}}
	// S-5 (requirement): claim ts zhodný s EB (best-match báza), inak by ho
	// numeric grounding správne zamietol ešte pred voľbou best evidence.
	report := reportWithClaims(agentloop.Claim{
		Text:           "error: disk full on /dev/sda2 at 2026-09-11T10:00:00Z",
		EvidenceIDs:    []string{"EA", "EB"},
		QuotedEvidence: []string{"ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("očakávam PASS (EB match), got %+v", verdicts)
	}
	if verdicts[0].EvidenceID != "EB" {
		t.Fatalf("best evidenceID = %q, want EB", verdicts[0].EvidenceID)
	}
}

// TestGateEmptyClaims — prázdne claims[] → prázdne verdikty, žiadna chyba.
func TestGateEmptyClaims(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{}}
	verdicts, err := Gate(context.Background(), agentloop.FinalReport{}, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 0 {
		t.Fatalf("očakávam 0 verdiktov, got %d", len(verdicts))
	}
}

// TestGateThresholdOverride — GNOT prekročenie prahu: nižší prah prepustí
// near-miss snippet, vyšší prah ho zamietne.
func TestGateThresholdOverride(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"E1": []byte("alpha beta gamma delta epsilon zeta eta theta iota kappa"),
	}}
	// snippet: 10 tokenov, 5 zhoda (E1 prefix), 5 substitúcií → ratio 0.5.
	claim := agentloop.Claim{
		Text:           "alpha beta gamma delta epsilon ONE TWO THREE FOUR FIVE",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{"alpha beta gamma delta epsilon ONE TWO THREE FOUR FIVE"},
	}
	lo, err := Gate(context.Background(), reportWithClaims(claim), store, 0.4)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if !lo[0].Pass {
		t.Fatalf("threshold 0.4: očakávam PASS (ratio ~0.5), got %+v", lo[0])
	}
	hi, err := Gate(context.Background(), reportWithClaims(claim), store, 0.6)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if hi[0].Pass {
		t.Fatalf("threshold 0.6: očakávam FAIL (ratio ~0.5), got PASS")
	}
}

// TestGateNonUUIDEvidenceExistenceFail —: claim cituje ne-UUID
// evidence_id ("E1"). Adaptér (evidenceStoreView.Get) pre non-UUID vracia
// (nil,false,nil) = deterministická neexistencia (NIE store chyba), takže Gate
// musí vrátiť ReasonEvidenceNotFound (nie error) → ApplyDowngrade preklasifikuje
// claim na hypothesis a root_cause PROVEN → UNRESOLVED. Regresia RC-4: predtým
// ne-UUID → error → gate pass-through (phantom PROVEN).
func TestGateNonUUIDEvidenceExistenceFail(t *testing.T) {
	// fake store vracia (nil,false,nil) pre neznámy kľúč "E1" (ako adaptér
	// po #147 pre non-UUID). Žiadny obsah pre "E1".
	store := &fakeStore{data: map[string][]byte{}}
	report := reportWithClaims(agentloop.Claim{
		Text:        "the DB connection pool was exhausted",
		EvidenceIDs: []string{"E1"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("non-UUID evidence_id nesmie byť store chyba (#147): %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam 1 FAIL verdikt pre non-UUID, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonEvidenceNotFound {
		t.Fatalf("reason = %q, want %q (non-UUID = existencia FAIL)", verdicts[0].Reason, ReasonEvidenceNotFound)
	}
	if verdicts[0].EvidenceID != "E1" {
		t.Fatalf("evidenceID = %q, want E1", verdicts[0].EvidenceID)
	}
	out, changed := ApplyDowngrade(report, verdicts)
	if !changed {
		t.Fatal("očakávam changed=true po non-UUID existence FAIL")
	}
	if len(out.Claims) != 0 {
		t.Fatalf("claims po downgrade = %d, want 0 (claim → rejected claim)", len(out.Claims))
	}
	// review finding #209 D3: downgradovaný claim NIE je hypotéza — rejected_claims[].
	if len(out.Hypotheses) != 0 {
		t.Fatalf("hypotheses po downgrade = %d, want 0 (claim nie je hypotéza, ana/25 N5/N8)", len(out.Hypotheses))
	}
	if len(out.RejectedClaims) != 1 {
		t.Fatalf("rejected_claims = %d, want 1", len(out.RejectedClaims))
	}
	if out.RejectedClaims[0].Status != agentloop.StatusRejectedClaim {
		t.Fatalf("rejected status = %q, want REJECTED_CLAIM", out.RejectedClaims[0].Status)
	}
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("root_cause status = %q, want UNRESOLVED (PROVEN → UNRESOLVED)", out.RootCause.Status)
	}
}

// TestApplyDowngrade — FAIL claim → presunutý z claims[] do rejected_claims[]
// (REJECTED_CLAIM + elimination_reason; review finding #209 D3 — NIE do hypotheses[])
// root_cause PROVEN → UNRESOLVED; PASS claim ostane. All-pass → nezmenený.
func TestApplyDowngrade(t *testing.T) {
	verdicts := []Verdict{
		{ClaimIndex: 0, Text: "good claim", Pass: true},
		{ClaimIndex: 1, Text: "bad claim", Pass: false, Reason: ReasonEvidenceNotFound, EvidenceID: "ghost"},
	}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root"},
		Claims: []agentloop.Claim{
			{Text: "good claim", EvidenceIDs: []string{"E1"}},
			{Text: "bad claim", EvidenceIDs: []string{"ghost"}},
		},
	}
	out, changed := ApplyDowngrade(report, verdicts)
	if !changed {
		t.Fatal("očakávam changed=true")
	}
	// good claim ostal v claims[], bad claim odstránený.
	if len(out.Claims) != 1 || out.Claims[0].Text != "good claim" {
		t.Fatalf("claims po downgrade = %v, want len 1 [good claim]", out.Claims)
	}
	// bad claim presunutý do rejected_claims (mimo hypotheses[]).
	if len(out.Hypotheses) != 0 {
		t.Fatalf("hypotheses po downgrade = %d, want 0 (claim sa do hypotheses[] nezapisuje)", len(out.Hypotheses))
	}
	found := false
	for _, h := range out.RejectedClaims {
		if h.Text == "bad claim" {
			found = true
			if h.Status != agentloop.StatusRejectedClaim {
				t.Fatalf("rejected claim status = %q, want REJECTED_CLAIM", h.Status)
			}
			if h.EliminationReason == "" {
				t.Fatal("rejected claim nemá elimination_reason")
			}
			if len(h.EvidenceIDs) != 1 || h.EvidenceIDs[0] != "ghost" {
				t.Fatalf("rejected claim evidence_ids = %v, want [ghost] (forenzná stopa)", h.EvidenceIDs)
			}
		}
	}
	if !found {
		t.Fatal("bad claim sa nenašiel v rejected_claims po downgrade")
	}
	// root_cause PROVEN → UNRESOLVED.
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("root_cause status = %q, want UNRESOLVED po FAIL claime", out.RootCause.Status)
	}
}

// TestApplyDowngradeAppliesConfidencePenalty — review finding (AK-4)
// citation gate FAIL claimov je PROVEN → UNRESOLVED downgrade, takže musí
// znížiť modelom pridelenú confidence a zapísať dôvod (predtým cesta obišla
// applyConfidencePenalty — rozpor s review finding AK-6). All-pass cesta nepenalizuje.
func TestApplyDowngradeAppliesConfidencePenalty(t *testing.T) {
	const penaltyReason = "downgrade: citation gate FAIL claimov"
	failVerdicts := []Verdict{{ClaimIndex: 0, Text: "bad claim", Pass: false, Reason: ReasonEvidenceNotFound, EvidenceID: "ghost"}}

	t.Run("FAIL claim → penalizácia + dôvod", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root", Confidence: 0.9},
			Claims:    []agentloop.Claim{{Text: "bad claim", EvidenceIDs: []string{"ghost"}}},
		}
		out, changed := ApplyDowngrade(report, failVerdicts)
		if !changed {
			t.Fatal("očakávam changed=true")
		}
		if out.RootCause.Status != agentloop.StatusUnresolved {
			t.Fatalf("root_cause status = %q, want UNRESOLVED", out.RootCause.Status)
		}
		if !out.ConfidenceAdjusted {
			t.Fatal("confidence_adjusted=false, čakám true (downgrade penalizuje)")
		}
		if want := 0.9 * 0.85; math.Abs(out.RootCause.Confidence-want) > 1e-9 {
			t.Fatalf("confidence=%v, čakám %v", out.RootCause.Confidence, want)
		}
		if !strings.Contains(out.ConfidenceReason, penaltyReason) {
			t.Fatalf("confidence_reason=%q neobsahuje %q", out.ConfidenceReason, penaltyReason)
		}
	})

	t.Run("all-pass → bez penalizácie", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root", Confidence: 0.9},
			Claims:    []agentloop.Claim{{Text: "ok", EvidenceIDs: []string{"E1"}}},
		}
		out, changed := ApplyDowngrade(report, []Verdict{{ClaimIndex: 0, Text: "ok", Pass: true}})
		if changed {
			t.Fatal("očakávam changed=false")
		}
		if out.ConfidenceAdjusted || out.RootCause.Confidence != 0.9 || out.ConfidenceReason != "" {
			t.Fatalf("all-pass penalizoval: adjusted=%v confidence=%v reason=%q",
				out.ConfidenceAdjusted, out.RootCause.Confidence, out.ConfidenceReason)
		}
	})
}

// fakeClaimDropRecorder — fake agentloop.CitationRepairRecorder pre AK-5
// testy: počíta len dropy (repair outcome sú tu mimo zaujmu — gate dropy
// neprechádzajú repair turn cestou).
type fakeClaimDropRecorder struct {
	drops []string
}

func (f *fakeClaimDropRecorder) RecordRepairOutcome(_ context.Context, _, _ string) {}
func (f *fakeClaimDropRecorder) RecordClaimDrop(_ context.Context, reason string) {
	f.drops = append(f.drops, reason)
}

// TestApplyDowngradePeripheralClaimDropped — review finding AK-5
// okrajový FAIL claim (evidence IDs nepretínajú root_cause.evidence_ids)
// sa ZAHODÍ s auditom + metrikou namiesto demócie verdiktu; rozhodovacia
// vetva (pretínanie) a prázdne root ids si držia dnešný downgrade.
func TestApplyDowngradePeripheralClaimDropped(t *testing.T) {
	fail := func(i int, text, evID string) Verdict {
		return Verdict{ClaimIndex: i, Text: text, Pass: false, Reason: ReasonEvidenceNotFound, EvidenceID: evID}
	}

	t.Run("okrajový FAIL → verdict nezmenený, claim zahodený s auditom", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusProven, Statement: "root statement",
				Confidence: 0.9, EvidenceIDs: []string{"ev-root-1"},
			},
			Claims: []agentloop.Claim{
				{Text: "peripheral noise claim", EvidenceIDs: []string{"ev-periph-1"}},
			},
		}
		rec := &fakeClaimDropRecorder{}
		out, changed := ApplyDowngradeObserved(report,
			[]Verdict{fail(0, "peripheral noise claim", "ev-periph-1")}, context.Background(), rec)
		if !changed {
			t.Fatal("očakávam changed=true (claim FAIL bol aplikovaný)")
		}
		// Verdikt/confidence NEMENENÉ — žiadna demócia len pre okrajový claim.
		if out.RootCause.Status != agentloop.StatusProven {
			t.Fatalf("root_cause status = %q, want PROVEN (okrajový fail nedemuje)", out.RootCause.Status)
		}
		if out.ConfidenceAdjusted || out.RootCause.Confidence != 0.9 || out.ConfidenceReason != "" {
			t.Fatalf("okrajový fail penalizoval confidence: adjusted=%v conf=%v reason=%q",
				out.ConfidenceAdjusted, out.RootCause.Confidence, out.ConfidenceReason)
		}
		// Claim zahodený — nie v claims[], nie v rejected_claims[].
		if len(out.Claims) != 0 {
			t.Fatalf("claims = %d, want 0 (okrajový claim sa zahodí)", len(out.Claims))
		}
		if len(out.RejectedClaims) != 0 {
			t.Fatalf("rejected_claims = %d, want 0 (zahodenie ≠ REJECTED_CLAIM demócia)", len(out.RejectedClaims))
		}
		// Audit v timeline: tvar review finding + bounded reason.
		if len(out.History.Timeline) != 1 {
			t.Fatalf("timeline = %d záznamov, want 1 (claim_dropped audit)", len(out.History.Timeline))
		}
		entry := out.History.Timeline[0]
		if !strings.Contains(entry, "claim_dropped: index=0") ||
			!strings.Contains(entry, `"peripheral noise claim"`) ||
			!strings.Contains(entry, "reason=peripheral_citation_fail") {
			t.Fatalf("audit riadok = %q, chcem tvar claim_dropped index/text/reason (AK-5)", entry)
		}
		// Metrika: +1 drop s bounded dôvodom (fake recorder).
		if len(rec.drops) != 1 || rec.drops[0] != ClaimDropReasonPeripheralCitationFail {
			t.Fatalf("recorder drops = %v, want [peripheral_citation_fail]", rec.drops)
		}
	})

	t.Run("rozhodovací FAIL (pretínanie evidence) → downgrade ako doteraz", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusProven, Statement: "root statement",
				Confidence: 0.9, EvidenceIDs: []string{"ev-root-1"},
			},
			Claims: []agentloop.Claim{
				{Text: "decision branch claim", EvidenceIDs: []string{"ev-root-1", "ev-other"}},
			},
		}
		rec := &fakeClaimDropRecorder{}
		out, changed := ApplyDowngradeObserved(report,
			[]Verdict{fail(0, "decision branch claim", "ev-root-1")}, context.Background(), rec)
		if !changed {
			t.Fatal("očakávam changed=true")
		}
		if out.RootCause.Status != agentloop.StatusUnresolved {
			t.Fatalf("root_cause status = %q, want UNRESOLVED (rozhodovacia vetva demuje)", out.RootCause.Status)
		}
		if len(out.RejectedClaims) != 1 || out.RejectedClaims[0].Status != agentloop.StatusRejectedClaim {
			t.Fatalf("rejected_claims = %+v, want 1× REJECTED_CLAIM", out.RejectedClaims)
		}
		if len(out.History.Timeline) != 0 {
			t.Fatalf("timeline = %d, want 0 (rozhodovacia vetva neclass claim_dropped audit)", len(out.History.Timeline))
		}
		if len(rec.drops) != 0 {
			t.Fatalf("recorder drops = %v, want prázdne (žiadny peripheral drop)", rec.drops)
		}
	})

	t.Run("prázdne root_cause.evidence_ids → downgrade (dnešná semantika)", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root", Confidence: 0.9},
			Claims:    []agentloop.Claim{{Text: "legacy claim", EvidenceIDs: []string{"ghost"}}},
		}
		out, changed := ApplyDowngrade(report, []Verdict{fail(0, "legacy claim", "ghost")})
		if !changed {
			t.Fatal("očakávam changed=true")
		}
		if out.RootCause.Status != agentloop.StatusUnresolved {
			t.Fatalf("root_cause status = %q, want UNRESOLVED (bez kotevnej množiny = rozhodovacia vetva)",
				out.RootCause.Status)
		}
		if len(out.RejectedClaims) != 1 {
			t.Fatalf("rejected_claims = %d, want 1", len(out.RejectedClaims))
		}
	})

	t.Run("zmiešané: okrajový + rozhodovací FAIL → downgrade, okrajový s auditom", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusProven, Statement: "root statement",
				Confidence: 0.9, EvidenceIDs: []string{"ev-root-1"},
			},
			Claims: []agentloop.Claim{
				{Text: "peripheral noise claim", EvidenceIDs: []string{"ev-periph-1"}},
				{Text: "decision branch claim", EvidenceIDs: []string{"ev-root-1"}},
			},
		}
		rec := &fakeClaimDropRecorder{}
		out, changed := ApplyDowngradeObserved(report,
			[]Verdict{fail(0, "peripheral noise claim", "ev-periph-1"), fail(1, "decision branch claim", "ev-root-1")},
			context.Background(), rec)
		if !changed {
			t.Fatal("očakávam changed=true")
		}
		// ≥1 rozhodovací fail → agregátna demócia ostáva (4/4 dnešné demócie).
		if out.RootCause.Status != agentloop.StatusUnresolved {
			t.Fatalf("root_cause status = %q, want UNRESOLVED (agregátna semantika)", out.RootCause.Status)
		}
		if len(out.Claims) != 0 {
			t.Fatalf("claims = %d, want 0 (oba fail claimy preč)", len(out.Claims))
		}
		if len(out.RejectedClaims) != 1 || out.RejectedClaims[0].Text != "decision branch claim" {
			t.Fatalf("rejected_claims = %+v, want len 1 [decision branch claim]", out.RejectedClaims)
		}
		if len(out.History.Timeline) != 1 || !strings.Contains(out.History.Timeline[0], "index=0") {
			t.Fatalf("timeline = %v, want 1× claim_dropped pre index 0", out.History.Timeline)
		}
		if len(rec.drops) != 1 || rec.drops[0] != ClaimDropReasonPeripheralCitationFail {
			t.Fatalf("recorder drops = %v, want [peripheral_citation_fail]", rec.drops)
		}
	})

	t.Run("dlhý claim text → audit skrátený (ER-62 tvar)", func(t *testing.T) {
		long := strings.Repeat("ä", claimDropAuditTextChars+50)
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusProven, Statement: "root", EvidenceIDs: []string{"ev-root-1"},
			},
			Claims: []agentloop.Claim{{Text: long, EvidenceIDs: []string{"ev-periph-1"}}},
		}
		out, _ := ApplyDowngrade(report, []Verdict{fail(0, long, "ev-periph-1")})
		if len(out.History.Timeline) != 1 {
			t.Fatalf("timeline = %d, want 1", len(out.History.Timeline))
		}
		entry := out.History.Timeline[0]
		if !strings.Contains(entry, "... [excerpt truncated]") {
			t.Fatalf("audit riadok neobsahuje truncation marker: %q", entry)
		}
		if len([]rune(entry)) > claimDropAuditTextChars+len(`... [excerpt truncated]`)+len(`claim_dropped: index=0 text="" reason=peripheral_citation_fail`)+10 {
			t.Fatalf("audit riadok nie je skrátený: %d znakov", len([]rune(entry)))
		}
	})

	t.Run("nil recorder → no-op (nil-seam kultúra)", func(t *testing.T) {
		report := agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusProven, Statement: "root", EvidenceIDs: []string{"ev-root-1"},
			},
			Claims: []agentloop.Claim{{Text: "peripheral", EvidenceIDs: []string{"ev-periph-1"}}},
		}
		out, changed := ApplyDowngradeObserved(report,
			[]Verdict{fail(0, "peripheral", "ev-periph-1")}, context.Background(), nil)
		if !changed || len(out.Claims) != 0 || len(out.History.Timeline) != 1 {
			t.Fatalf("nil recorder: changed=%v claims=%d timeline=%d — audit musí byť nezávislý od metriky",
				changed, len(out.Claims), len(out.History.Timeline))
		}
		if out.RootCause.Status != agentloop.StatusProven {
			t.Fatalf("root_cause status = %q, want PROVEN", out.RootCause.Status)
		}
	})
}

// TestApplyDowngradeAllPass — žiadny FAIL → report nezmenený, changed=false.
func TestApplyDowngradeAllPass(t *testing.T) {
	report := reportWithClaims(agentloop.Claim{Text: "ok", EvidenceIDs: []string{"E1"}})
	verdicts := []Verdict{{ClaimIndex: 0, Text: "ok", Pass: true}}
	out, changed := ApplyDowngrade(report, verdicts)
	if changed {
		t.Fatal("all-pass: očakávam changed=false")
	}
	if len(out.Claims) != 1 {
		t.Fatalf("claims = %d, want 1", len(out.Claims))
	}
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("root_cause status = %q, want PROVEN (nezmenený)", out.RootCause.Status)
	}
}

// TestLoadThreshold — env override rešpektovaný; neplatná hodnota → fallback
// default + (cez nil logger) žiadny panic.
func TestLoadThreshold(t *testing.T) {
	mk := func(kv map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
	}
	cases := []struct {
		name string
		env  map[string]string
		want float64
	}{
		{"absent", map[string]string{}, DefaultThreshold},
		{"valid override", map[string]string{EnvThreshold: "0.9"}, 0.9},
		{"valid zero", map[string]string{EnvThreshold: "0"}, 0.0},
		{"valid one", map[string]string{EnvThreshold: "1"}, 1.0},
		{"whitespace", map[string]string{EnvThreshold: "  0.75  "}, 0.75},
		{"empty", map[string]string{EnvThreshold: ""}, DefaultThreshold},
		{"non-number", map[string]string{EnvThreshold: "high"}, DefaultThreshold},
		{"above-range", map[string]string{EnvThreshold: "1.5"}, DefaultThreshold},
		{"negative", map[string]string{EnvThreshold: "-0.1"}, DefaultThreshold},
		{"nan", map[string]string{EnvThreshold: "NaN"}, DefaultThreshold},
		{"inf", map[string]string{EnvThreshold: "Inf"}, DefaultThreshold},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LoadThreshold(mk(tc.env), nil) // nil logger → žiadny panic
			if got != tc.want {
				t.Fatalf("LoadThreshold = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLoadThresholdDefaultNoEnv — os.LookupEnv path (bez nastavenia) → default.
func TestLoadThresholdDefaultNoEnv(t *testing.T) {
	got := LoadThreshold(func(string) (string, bool) { return "", false }, nil)
	if got != DefaultThreshold {
		t.Fatalf("LoadThreshold = %v, want default %v", got, DefaultThreshold)
	}
}

// b3Raw — fixture pre B3 verbatim fast-path (review finding): báza, ktorej
// slová zámerne umožňujú citát s hranicou vnútri tokenu ("connection refuse"
// je prefix "connection refused") — doslovný podreťazec, ktorého oknové ratio
// padá pod prah, pretože posledný token citátu sa s tokenom bázy nerovná.
const b3Raw = `2026-10-27T09:41:02Z level=error host=web01 msg="connection refused by upstream proxy"`

// b3Store — fake store s jedinou bázou b3Raw (bez zdrojovej identity: báza
// krokov 2/3 je čisto excerpt).
func b3Store() *fakeStore {
	return &fakeStore{data: map[string][]byte{"b3-evidence": []byte(b3Raw)}}
}

// TestGateVerbatimQuoteFastPath — B3 (review finding): verbatim podreťazec
// prejde excerpt krok aj vtedy, keď by token-window ratio prah nesplnil.
// Konštrukčná kontrola je súčasťou testu: ak by artefakt (ratio < prah pri
// doslovnom citáte) prestal platiť, test zlyhá — inak by "PASS" nič nedokazoval.
func TestGateVerbatimQuoteFastPath(t *testing.T) {
	cases := []struct {
		name     string
		quote    string
		wantPass bool
	}{
		{"doslovný podreťazec s hranicou v tokene (ratio < prah)", "connection refuse", true},
		{"near-verbatim: jeden zmenený token", "connection rejected", false},
		{"prázdny snippet nesmie prejsť fast-pathom", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			windowRatio := tokenWindowRatio(normalizeTokens(tc.quote), normalizeTokens(b3Raw))
			if tc.wantPass && windowRatio >= DefaultThreshold {
				t.Fatalf("konštrukcia fixture: oknové ratio=%.3f >= prah, artefakt neexistuje", windowRatio)
			}
			if !tc.wantPass && windowRatio >= DefaultThreshold {
				t.Fatalf("konštrukcia fixture: oknové ratio=%.3f >= prah, pár by prešiel bez zmeny", windowRatio)
			}
			report := reportWithClaims(agentloop.Claim{
				Text:           "connection refused by upstream proxy",
				EvidenceIDs:    []string{"b3-evidence"},
				QuotedEvidence: []string{tc.quote},
			})
			verdicts, err := Gate(context.Background(), report, b3Store(), DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate neočakával chybu: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov=%d, want 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.wantPass {
				t.Fatalf("Pass=%v, want %v (reason=%q ratio=%.3f)", v.Pass, tc.wantPass, v.Reason, v.Ratio)
			}
			if tc.wantPass {
				// Fast-path hlási ratio 1.0 — žiadne nové pole Verdict (replay parita).
				if v.Ratio != 1.0 {
					t.Fatalf("fast-path ratio=%.3f, want 1.0", v.Ratio)
				}
				return
			}
			if v.Reason != ReasonExcerptMismatch {
				t.Fatalf("reason=%q, want %q", v.Reason, ReasonExcerptMismatch)
			}
			if v.Ratio >= DefaultThreshold {
				t.Fatalf("near-verbatim ratio=%.3f, want < %v", v.Ratio, DefaultThreshold)
			}
		})
	}
}

// TestVerbatimQuoteByteStrict — B3: fast-path je striktne bajtový. Case-fold
// ani collapse whitespace sa NESMÚ uplatniť (inak by sa z verbatim testu stala
// tolerantná zhoda) a prázdny/whitespace-only snippet nikdy nie je verbatim.
func TestVerbatimQuoteByteStrict(t *testing.T) {
	cases := []struct {
		name    string
		snippet string
		want    bool
	}{
		{"doslovný podreťazec", "connection refuse", true},
		{"celý view", b3Raw, true},
		{"iná veľkosť písmen", "Connection refuse", false},
		{"viac medzier", "connection  refused", false},
		{"whitespace-only", "   ", false},
		{"prázdny", "", false},
		{"zmenený token", "connection rejected", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := verbatimQuote(b3Raw, tc.snippet); got != tc.want {
				t.Fatalf("verbatimQuote(%q) = %v, want %v", tc.snippet, got, tc.want)
			}
		})
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S4/AK-5: TestApplyDowngradePeripheralClaimDropped — okrajový FAIL (disjoint evidence) → verdict/confidence nezmenené + claim zahodený + claim_dropped audit + RecordClaimDrop; rozhodovací FAIL (pretínanie) → downgrade; prázdne root ids → downgrade; zmiešané; dlhý text truncation; nil recorder no-op; fakeClaimDropRecorder)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
