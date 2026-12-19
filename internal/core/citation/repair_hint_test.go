// review finding — core table testy pre RepairHintForVerdict.
//
// PREČO: poradie repair-hint vetiev je sémantika (label-mismatch prednosť,
// cross-hit pod near-miss pásmom, entity-mismatch eligibility). Pred presunom
// ju testoval len cmd adaptér; teraz ju vlastní core. In-memory: stub port +
// stub seamy, žiadne SHA fixtures (pitfall note).
package citation

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// hintStoreStub — EvidenceStore port stub (Get + GetGroundingRaw).
type hintStoreStub struct {
	mats map[string]Material
	err  error
}

func (s hintStoreStub) Get(_ context.Context, evidenceID string) (Material, bool, error) {
	if s.err != nil {
		return Material{}, false, s.err
	}
	mat, ok := s.mats[evidenceID]
	return mat, ok, nil
}

func (s hintStoreStub) GetGroundingRaw(context.Context, string) ([]byte, bool, bool, error) {
	return nil, false, false, nil
}

func candidate(evidenceID string) agentloop.GateRepairCandidate {
	return agentloop.GateRepairCandidate{EvidenceID: evidenceID, Excerpt: "excerpt " + evidenceID}
}

// TestRepairHintForVerdictBranches — päť vetiev + poradie: label-mismatch
// prednostne, cross-hit pod pásmom, near-miss pásmo, entity-mismatch
// eligibility, evidence_not_found reverse lookup; PASS a default reason
// nedostanú hint.
func TestRepairHintForVerdictBranches(t *testing.T) {
	t.Parallel()
	const invID = "11111111-1111-1111-1111-111111111111"
	const evID = "22222222-2222-2222-2222-222222222222"
	const otherID = "33333333-3333-3333-3333-333333333333"
	store := hintStoreStub{mats: map[string]Material{
		evID:    {Raw: []byte("cited evidence line one\ncited evidence line two")},
		otherID: {Raw: []byte("other evidence")},
	}}
	labelHint := agentloop.GateRepairHint{ClaimIndex: 0, EvidenceID: otherID, Reason: "label_mismatch"}
	cases := []struct {
		name       string
		claim      agentloop.Claim
		v          Verdict
		env        RepairHintEnv
		wantOK     bool
		wantReason string
		wantCand   int
		wantLabel  bool // LabelMismatch seam sa musí volať ako prvý
	}{
		{
			name:  "label-mismatch prednosť pred near-miss pásmom",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.9, EvidenceID: evID},
			env: RepairHintEnv{Store: store, Threshold: 0.95,
				LabelMismatch: func(context.Context, string, agentloop.Claim, Verdict) (agentloop.GateRepairHint, bool) {
					return labelHint, true
				},
				CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
					return []agentloop.GateRepairCandidate{candidate(otherID)}
				}},
			wantOK: true, wantReason: "label_mismatch", wantCand: 0, wantLabel: true,
		},
		{
			name:  "label-mismatch prednosť pred cross-hit vetvou (mimo pásma)",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.1, EvidenceID: evID},
			env: RepairHintEnv{Store: store, Threshold: 0.95,
				LabelMismatch: func(context.Context, string, agentloop.Claim, Verdict) (agentloop.GateRepairHint, bool) {
					return labelHint, true
				},
				CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
					return []agentloop.GateRepairCandidate{candidate(otherID)}
				}},
			wantOK: true, wantReason: "label_mismatch", wantLabel: true,
		},
		{
			name:  "near-miss pásmo: excerpt z portu + kandidáti",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q1"}},
			v:     Verdict{ClaimIndex: 2, Reason: ReasonExcerptMismatch, Ratio: 0.85, EvidenceID: evID},
			env: RepairHintEnv{Store: store, Threshold: 0.95,
				LabelMismatch: func(context.Context, string, agentloop.Claim, Verdict) (agentloop.GateRepairHint, bool) {
					return agentloop.GateRepairHint{}, false
				},
				CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
					return []agentloop.GateRepairCandidate{candidate(otherID)}
				}},
			wantOK: true, wantReason: "", wantCand: 1, wantLabel: true,
		},
		{
			name:  "cross-hit pod halucinačnou podlahou (mimo pásma, kandidát existuje)",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{ClaimIndex: 1, Reason: ReasonExcerptMismatch, Ratio: 0.1, EvidenceID: evID},
			env: RepairHintEnv{Store: store, Threshold: 0.95,
				CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
					return []agentloop.GateRepairCandidate{candidate(otherID), candidate("d")}
				}},
			wantOK: true, wantReason: ReasonExcerptMismatch, wantCand: 2,
		},
		{
			name:  "mimo pásma bez kandidáta → žiadny hint",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.1, EvidenceID: evID},
			env:   RepairHintEnv{Store: store, Threshold: 0.95},
		},
		{
			name:  "entity-mismatch eligible: chýbajúca kotva + scope v báze",
			claim: agentloop.Claim{Text: "No pod holds 203.0.113.64 in service litellm", EvidenceIDs: []string{evID}, QuotedEvidence: []string{"q"}},
			v:     Verdict{ClaimIndex: 3, Reason: ReasonEntityMismatch, Ratio: 0.5, EvidenceID: evID},
			env: RepairHintEnv{Store: hintStoreStub{mats: map[string]Material{
				evID: {Raw: []byte("litellm is running with healthy replicas")},
			}}, Threshold: 0.95,
				CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
					return []agentloop.GateRepairCandidate{candidate(otherID)}
				}},
			wantOK: true, wantReason: ReasonEntityMismatch, wantCand: 1,
		},
		{
			name:  "entity-mismatch bez absence cue → žiadny hint",
			claim: agentloop.Claim{Text: "Pod holds 203.0.113.64 in service litellm", EvidenceIDs: []string{evID}, QuotedEvidence: []string{"q"}},
			v:     Verdict{Reason: ReasonEntityMismatch, Ratio: 0.5, EvidenceID: evID},
			env: RepairHintEnv{Store: hintStoreStub{mats: map[string]Material{
				evID: {Raw: []byte("litellm is running with healthy replicas")},
			}}, Threshold: 0.95},
		},
		{
			name:  "evidence_not_found s reverse lookup kandidátom",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{ClaimIndex: 4, Reason: ReasonEvidenceNotFound, EvidenceID: "missing"},
			env: RepairHintEnv{Store: store, Threshold: 0.95,
				CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
					return []agentloop.GateRepairCandidate{candidate(otherID)}
				}},
			wantOK: true, wantReason: ReasonEvidenceNotFound, wantCand: 1,
		},
		{
			name:  "evidence_not_found bez kandidáta → žiadny hint (žiadny hádať-turn)",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{Reason: ReasonEvidenceNotFound, EvidenceID: "missing"},
			env:   RepairHintEnv{Store: store, Threshold: 0.95},
		},
		{
			name:  "PASS verdikt nedostane hint",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{Pass: true, Ratio: 1, EvidenceID: evID},
			env:   RepairHintEnv{Store: store, Threshold: 0.95},
		},
		{
			name:  "default reason (tool_error_backing) nedostane hint",
			claim: agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}},
			v:     Verdict{Reason: ReasonToolErrorBacking, Ratio: 0.9, EvidenceID: evID},
			env:   RepairHintEnv{Store: store, Threshold: 0.95},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			labelCalled := false
			env := tc.env
			if tc.wantLabel {
				inner := env.LabelMismatch
				env.LabelMismatch = func(ctx context.Context, inv string, cl agentloop.Claim, v Verdict) (agentloop.GateRepairHint, bool) {
					labelCalled = true
					return inner(ctx, inv, cl, v)
				}
			}
			h, ok := RepairHintForVerdict(context.Background(), invID, tc.claim, tc.v, env)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v, čakám %v (hint=%+v)", ok, tc.wantOK, h)
			}
			if !ok {
				return
			}
			if h.Reason != tc.wantReason {
				t.Fatalf("reason=%q, čakám %q", h.Reason, tc.wantReason)
			}
			if len(h.Candidates) != tc.wantCand {
				t.Fatalf("kandidátov=%d, čakám %d", len(h.Candidates), tc.wantCand)
			}
			if tc.wantLabel && !labelCalled {
				t.Fatal("LabelMismatch seam sa nevolal ako prvý — poradie vetiev sa zlomilo")
			}
		})
	}
}

// TestRepairHintForVerdictNumberMismatch — review finding S2b
// number_mismatch je od tejto zmeny repairovateľný (predtým default vetva =
// žiadny hint, hoci číslo je najopraviteľnejšia trieda). Hint nesie reason
// (renderer label), prvý chýbajúci číselný token a výrez citovaného dôkazu;
// anti-halucinačná podlaha aj sanity Number ostávajú bránou.
func TestRepairHintForVerdictNumberMismatch(t *testing.T) {
	t.Parallel()
	const evID = "22222222-2222-2222-2222-222222222222"
	store := hintStoreStub{mats: map[string]Material{
		evID: {Raw: []byte("ANOMALIES_FOUND findings=3 in window")},
	}}
	claim := agentloop.Claim{Text: "reports findings=4", QuotedEvidence: []string{"ANOMALIES_FOUND"}, EvidenceIDs: []string{evID}}

	h, ok := RepairHintForVerdict(context.Background(), "inv", claim,
		Verdict{ClaimIndex: 5, Reason: ReasonNumberMismatch, Ratio: 0.97, Number: "4", EvidenceID: evID},
		RepairHintEnv{Store: store, Threshold: 0.95})
	if !ok {
		t.Fatal("number_mismatch nad podlahou má dostať repair hint")
	}
	if h.Reason != ReasonNumberMismatch || h.Number != "4" || h.ClaimIndex != 5 {
		t.Fatalf("hint=%+v, čakám reason %q number \"4\" claim 5", h, ReasonNumberMismatch)
	}
	if h.EvidenceExcerpt != "ANOMALIES_FOUND findings=3 in window" {
		t.Fatalf("excerpt=%q, čakám výrez citovaného dôkazu", h.EvidenceExcerpt)
	}

	for _, bad := range []struct {
		name string
		v    Verdict
	}{
		{"pod halucinačnou podlahou", Verdict{Reason: ReasonNumberMismatch, Ratio: 0.29, Number: "4", EvidenceID: evID}},
		{"bez chýbajúceho čísla", Verdict{Reason: ReasonNumberMismatch, Ratio: 0.97, EvidenceID: evID}},
	} {
		if got, hinted := RepairHintForVerdict(context.Background(), "inv", claim, bad.v, RepairHintEnv{Store: store, Threshold: 0.95}); hinted {
			t.Fatalf("%s: hint=%+v, čakám žiadny hint", bad.name, got)
		}
	}
}

// TestRepairHintForVerdictNearMissExcerptAndNilSeams — near-miss hint nesie
// excerpt citovaného dôkazu z portu; nil port aj chybový port = hint bez
// excerptu (best-effort, žiadna panika); nil seamy sa preskočia.
func TestRepairHintForVerdictNearMissExcerptAndNilSeams(t *testing.T) {
	t.Parallel()
	const evID = "22222222-2222-2222-2222-222222222222"
	claim := agentloop.Claim{Text: "H", QuotedEvidence: []string{"q"}}
	nearMiss := Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.9, EvidenceID: evID}

	h, ok := RepairHintForVerdict(context.Background(), "inv", claim, nearMiss, RepairHintEnv{Threshold: 0.95})
	if !ok || h.EvidenceExcerpt != "" {
		t.Fatalf("nil port: ok=%v excerpt=%q, čakám hint bez excerptu", ok, h.EvidenceExcerpt)
	}
	h, ok = RepairHintForVerdict(context.Background(), "inv", claim, nearMiss, RepairHintEnv{
		Store: hintStoreStub{err: context.DeadlineExceeded}, Threshold: 0.95,
	})
	if !ok || h.EvidenceExcerpt != "" {
		t.Fatalf("chybový port: ok=%v excerpt=%q, čakám hint bez excerptu", ok, h.EvidenceExcerpt)
	}
	h, ok = RepairHintForVerdict(context.Background(), "inv", claim, nearMiss, RepairHintEnv{
		Store:     hintStoreStub{mats: map[string]Material{evID: {Raw: []byte("cited line\nsecond line")}}},
		Threshold: 0.95,
	})
	if !ok || h.EvidenceExcerpt != "cited line\nsecond line" {
		t.Fatalf("excerpt=%q, čakám výrez citovaného dôkazu", h.EvidenceExcerpt)
	}
	if len(h.QuotedEvidence) != 1 || h.QuotedEvidence[0] != "q" {
		t.Fatalf("quoted_evidence=%v, čakám kopiu claimu", h.QuotedEvidence)
	}
}

// TestRepairHintExcerptUtils — presunuté čisté helpery: head strop excerptu,
// prvý byte-substring quote, okno riadkov okolo matchu.
func TestRepairHintExcerptUtils(t *testing.T) {
	t.Parallel()
	long := make([]byte, maxCitationHintExcerptChars+50)
	for i := range long {
		long[i] = 'x'
	}
	if got := BoundedExcerpt(string(long)); len(got) != maxCitationHintExcerptChars {
		t.Fatalf("BoundedExcerpt dĺžka=%d, čakám %d", len(got), maxCitationHintExcerptChars)
	}
	if got := BoundedExcerpt("short"); got != "short" {
		t.Fatalf("BoundedExcerpt(short)=%q", got)
	}
	if q, idx := FirstContainedQuote("alpha beta gamma", []string{"", "beta"}); q != "beta" || idx != 6 {
		t.Fatalf("FirstContainedQuote=(%q,%d), čakám (beta,6)", q, idx)
	}
	if q, idx := FirstContainedQuote("alpha", []string{"", "zeta"}); q != "" || idx != -1 {
		t.Fatalf("FirstContainedQuote miss=(%q,%d), čakám (\"\",-1)", q, idx)
	}
	view := "line one\nline two with match\nline three"
	idx := len("line one\nline two with ")
	if got := LineWindowExcerpt(view, idx, len("match")); got != "line one\nline two with match\nline three" {
		t.Fatalf("LineWindowExcerpt=%q, čakám okno s kontextom pred aj za", got)
	}
}

// TestRepairHintNumberMismatchCandidateFilterER63 — AK-3
// number_mismatch hint nesmie navrhnúť kandidáta, ktorý nezachová čísla claimu
// (reálny následok FP: model premapoval na blobs bez čísla → re-gate padol
// znova → UNRESOLVED). Kandidát musí pokryť VŠETKY numerické tokeny claimu.
func TestRepairHintNumberMismatchCandidateFilterER63(t *testing.T) {
	t.Parallel()
	const evID = "22222222-2222-2222-2222-222222222222"
	store := hintStoreStub{mats: map[string]Material{
		evID: {Raw: []byte("ANOMALIES_FOUND findings=3 in window")},
	}}
	claim := agentloop.Claim{Text: "reports findings=4 after 250 retries", QuotedEvidence: []string{"ANOMALIES_FOUND"}, EvidenceIDs: []string{evID}}
	candidates := []agentloop.GateRepairCandidate{
		{EvidenceID: "wrong-number", Excerpt: "blob findings=4 only"},
		{EvidenceID: "full-match", Excerpt: "line findings=4 after 250 retries"},
		{EvidenceID: "no-number", Excerpt: "problem_instance blob without values"},
	}
	h, ok := RepairHintForVerdict(context.Background(), "inv", claim,
		Verdict{ClaimIndex: 1, Reason: ReasonNumberMismatch, Ratio: 0.97, Number: "4", EvidenceID: evID},
		RepairHintEnv{Store: store, Threshold: 0.95,
			CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
				return candidates
			}})
	if !ok {
		t.Fatal("number_mismatch nad podlahou má dostať repair hint")
	}
	if len(h.Candidates) != 1 || h.Candidates[0].EvidenceID != "full-match" {
		t.Fatalf("kandidáti=%+v, čakám iba full-match (čísla claimu 4 aj 250)", h.Candidates)
	}
	if h.Reason != ReasonNumberMismatch || h.Number != "4" {
		t.Fatalf("hint=%+v, čakám reason %q number \"4\"", h, ReasonNumberMismatch)
	}
	// Žiadny kandidát nepokrýva čísla claimu → hint ostáva (excerpt + inštrukcia),
	// ale kandidáti sú prázdni — model nedostane návrh na nesprávny dôkaz.
	h, ok = RepairHintForVerdict(context.Background(), "inv", claim,
		Verdict{ClaimIndex: 1, Reason: ReasonNumberMismatch, Ratio: 0.97, Number: "4", EvidenceID: evID},
		RepairHintEnv{Store: store, Threshold: 0.95,
			CrossWiredCandidates: func(context.Context, string, string, []string) []agentloop.GateRepairCandidate {
				return candidates[:1]
			}})
	if !ok || len(h.Candidates) != 0 {
		t.Fatalf("ok=%v kandidáti=%+v, čakám hint bez kandidátov", ok, h.Candidates)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
