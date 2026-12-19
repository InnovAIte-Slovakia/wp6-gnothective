// Package triage — fast-path known-pattern matcher (requirement).
//
// Pure match logika: žiadne I/O, žiadny import internal/store (layering —
// core/triage nesmie závisieť od store). KnownPattern riadky (E-09) sa predávajú
// ako []PatternCandidate; caller (budúce funnel wiring S3) rozhoduje ktoré
// aktivované vzory z perzistencie sem vloží.
//
// Fast-path princíp: nový cluster (D2) má per-finding fingerprinty
// (FingerprintFinding). Ak niektorý z nich presne trafí signature už
// human_confirmed + aktivovaného vzoru s vysokou dôverou a pattern anchors sú
// podmnožinou anchorov clustra → ide o známy problém, obchádza sa drahá LLM
// investigácia. llm_candidate vzor NIKDY (S-07: žiadna self-confirmation slučka).
package triage

import (
	"sort"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// MinFastPathConfidence — minimálna dôvera vzoru pre fast-path (S-07 gate).
// Boundary inclusive (>=): presne 0.95 ešte prejde.
const MinFastPathConfidence = 0.95

// Zdroj vzoru (E-09 known_pattern.source CHECK). Reuse reťazcov z migrácie
// 000010: human_confirmed pre fast-path povolený, llm_candidate zakázaný.
const (
	SourceHumanConfirmed = "human_confirmed"
	SourceLLMCandidate   = "llm_candidate"
)

// PatternCandidate — jeden aktivovaný known-pattern (footprint + meta).
// Confidence 0..1; NULL dôvera z perzistencie sa mapuje na 0 (automaticky).
type PatternCandidate struct {
	Signature  string
	Anchors    []domain.Anchor // pattern anchor footprint (zdroj: knižnica #37; v1 môže byť prázdna)
	Confidence float64
	Source     string // SourceHumanConfirmed | SourceLLMCandidate
	Activated  bool
}

// FastPathInput — vstup match rozhodnutia pre jeden nový cluster.
type FastPathInput struct {
	CandidateSignatures []string        // per-finding fingerprinty nového clustra (D2)
	ClusterAnchors      []domain.Anchor // sharedAnchors / ExtractAnchors výstup clustra
}

// SubsetAnchors — true ak KAŽDÝ anchor z sub je v sup (match Type+Value).
//
// Prázdny sub → false: prázdny pattern nemá čo matchovať (rozhodnutie: empty
// subset = no match, nie triviálne true). Prázdny sup s neprázdnym sub → false.
func SubsetAnchors(sub, sup []domain.Anchor) bool {
	if len(sub) == 0 {
		return false
	}
	for _, s := range sub {
		if !anchorContains(sup, s) {
			return false
		}
	}
	return true
}

func anchorContains(haystack []domain.Anchor, needle domain.Anchor) bool {
	for _, h := range haystack {
		if h.Type == needle.Type && h.Value == needle.Value {
			return true
		}
	}
	return false
}

// signatureIn — exact membership test candidate signature v zozname.
func signatureIn(sigs []string, sig string) bool {
	for _, s := range sigs {
		if s == sig {
			return true
		}
	}
	return false
}

// patternMatches — single-pattern eligibility + confirmation (bez porovnania
// s ostatnými). Vrátane anchor-subset potvrdenia; prázdna footprint prejde
// signature matchom (knižnica v1 prázdna).
func patternMatches(p PatternCandidate, in FastPathInput) bool {
	if !p.Activated || p.Source != SourceHumanConfirmed || p.Confidence < MinFastPathConfidence {
		return false
	}
	if !signatureIn(in.CandidateSignatures, p.Signature) {
		return false
	}
	if len(p.Anchors) > 0 && !SubsetAnchors(p.Anchors, in.ClusterAnchors) {
		return false
	}
	return true
}

// MatchKnownPattern — nájde najvyššie postavený pasujúci známy vzor.
//
// Match pravidlá (F-207 + issue scope):
//   - pattern musí byť Activated==true AND Source==SourceHumanConfirmed
//     AND Confidence >= MinFastPathConfidence (S-07: llm_candidate NIKDY);
//   - signature match: pattern.Signature ∈ in.CandidateSignatures (exact);
//   - anchor subset potvrdenie: SubsetAnchors(pattern.Anchors, in.ClusterAnchors)
//     — prázdna footprint stačí signature match.
//
// Vrátí prvý match po zoradení Confidence DESC (deterministické, tie-break
// Signature ASC). Žiadny match → zero-value PatternCandidate + false.
func MatchKnownPattern(in FastPathInput, patterns []PatternCandidate) (PatternCandidate, bool) {
	matched := make([]PatternCandidate, 0, len(patterns))
	for _, p := range patterns {
		if patternMatches(p, in) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return PatternCandidate{}, false
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Confidence != matched[j].Confidence {
			return matched[i].Confidence > matched[j].Confidence
		}
		return matched[i].Signature < matched[j].Signature
	})
	return matched[0], true
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
