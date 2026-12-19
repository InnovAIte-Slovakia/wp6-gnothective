// Prompt-content kontrakt pre citation-only verifier (review finding A2+A5).
// Testuje sa VÝSTUP buildVerifierPrompt() (nie zdrojový komentár): verifier smie
// zamietnuť LEN na citačnom zlyhaní, nikdy na kauzalite, a musí dostať presný
// JSON kontrakt vrátane citation_failures (pole plní až A3/#204 step 2).
package agentloop

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestVerifierPromptCitationFailureKinds — A2: päť druhov zlyhaní musí byť v
// prompte VERBATIM (parse konzument ich neskôr prepisuje do enumu).
func TestVerifierPromptCitationFailureKinds(t *testing.T) {
	p := buildVerifierPrompt()
	for _, kind := range []string{
		"missing_quote",
		"quote_does_not_support",
		"number_not_in_quote",
		"unknown_evidence",
		"statement_fact_not_in_evidence",
	} {
		if !strings.Contains(p, "- "+kind+":") {
			t.Errorf("prompt nedefinuje druh zlyhania %q ako odrážku", kind)
		}
	}
}

// TestVerifierPromptNumberGrounding — review finding remediácia DEF-1 (#204 §4): number
// check je grounded v quote ∪ excerptoch claimu. Číslo podložené podkladovým
// excerptom, ale chýbajúce v quote snippete, NIE je citačné zlyhanie —
// quote-selection completeness nie je vec verifiera (false-degraded
// m3-exit-check e2e-reallm, 3 citation_failures).
func TestVerifierPromptNumberGrounding(t *testing.T) {
	p := buildVerifierPrompt()
	// Kritérium samotné musí odkazovať na excerpt bloky, nielen na quote.
	idx := strings.Index(p, "- number_not_in_quote:")
	if idx < 0 {
		t.Fatalf("prompt nedefinuje number_not_in_quote ako odrážku:\n%s", p)
	}
	next := strings.Index(p[idx:], "\n- ")
	if next < 0 {
		t.Fatalf("number_not_in_quote nemá nasledujúci druh zlyhania:\n%s", p[idx:])
	}
	criterion := p[idx : idx+next]
	for _, want := range []string{"NEITHER its own quote", "EVIDENCE EXCERPTS", "evidence_ids"} {
		if !strings.Contains(criterion, want) {
			t.Errorf("definícia number_not_in_quote nemá excerpt-grounding %q:\n%s", want, criterion)
		}
	}
	// Explicitná veta: excerpt-grounding víťazí nad quote-selection completeness.
	for _, want := range []string{
		"present in the underlying evidence excerpt but missing from the",
		"is NOT a citation failure: quote-selection completeness is not",
		"your concern, grounding is.",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt neobsahuje DEF-1 vetu %q", want)
		}
	}
}

// TestVerifierPromptForbidsCausalAdjudication — A2: tri zakázané kauzálne
// dôvody musia byť v FORBIDDEN bloku (za markerom, nie len hocikde v prompte).
func TestVerifierPromptForbidsCausalAdjudication(t *testing.T) {
	p := buildVerifierPrompt()
	idx := strings.Index(p, "FORBIDDEN REASONS")
	if idx < 0 {
		t.Fatalf("prompt nemá FORBIDDEN REASONS blok:\n%s", p)
	}
	block := p[idx:]
	for _, phrase := range []string{"mechanism not proven", "only correlation", "causal chain not derivable"} {
		if !strings.Contains(block, phrase) {
			t.Errorf("FORBIDDEN blok neobsahuje %q:\n%s", phrase, block)
		}
	}
}

// TestVerifierPromptRemovedCausalWording — A5: staré kauzálne formulácie sa
// nesmú vrátiť do promptu (nútili verifiera hľadať kauzálny dôkaz).
func TestVerifierPromptRemovedCausalWording(t *testing.T) {
	p := buildVerifierPrompt()
	for _, gone := range []string{"REFUTE or CONFIRM", "prefer rejected", "claims are not derivable"} {
		if strings.Contains(p, gone) {
			t.Errorf("prompt nesmie obsahovať odstránenú formuláciu %q", gone)
		}
	}
}

// TestVerifierPromptRetainedNormBlocks — A5 výslovne ZACHOVÁVA zákaz nových
// hypotéz a CORROBORATION NORM blok (near-verbatim citácia = platná korelácia).
func TestVerifierPromptRetainedNormBlocks(t *testing.T) {
	p := buildVerifierPrompt()
	for _, want := range []string{
		"Do not introduce new hypotheses",
		"CORROBORATION NORM (authoritative): near-verbatim quoting of the stored",
		"do NOT reject solely because",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt neobsahuje zachovaný blok %q", want)
		}
	}
}

// TestVerifierPromptEmptyResultPolarity — #205 P-2: polarita prázdneho výsledku
// a povinnosť niesť vlastné evidence_id pri každej námietke.
func TestVerifierPromptEmptyResultPolarity(t *testing.T) {
	p := buildVerifierPrompt()
	for _, want := range []string{
		"returns 0 series REFUTES N",
		"0 series is uninformative",
		"0 series = series does not exist, NOT value 0",
		"`unsupported`, not `contradicted`",
		"MUST carry the evidence_id of its own claim",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt neobsahuje P-2 pravidlo %q", want)
		}
	}
}

// TestVerifierPromptOutputContract — A2/A3: kontraktné polia odpovede musia byť
// v prompte a JSON ukážka musí byť SYNTATICKY VALIDNÁ (model ju kopíruje).
func TestVerifierPromptOutputContract(t *testing.T) {
	p := buildVerifierPrompt()
	for _, want := range []string{"citation_failures", "claim_index", "evidence_id", `"kind"`, `"quote"`} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt neobsahuje kontraktné pole %q", want)
		}
	}
	var example string
	for _, line := range strings.Split(p, "\n") {
		if strings.HasPrefix(line, "{") && strings.Contains(line, "citation_failures") {
			example = line
			break
		}
	}
	if example == "" {
		t.Fatalf("prompt neobsahuje JSON ukážku s citation_failures:\n%s", p)
	}
	var decoded struct {
		Verdict         string `json:"verdict"`
		CitationFailure []struct {
			ClaimIndex int    `json:"claim_index"`
			EvidenceID string `json:"evidence_id"`
			Kind       string `json:"kind"`
			Quote      string `json:"quote"`
		} `json:"citation_failures"`
	}
	if err := json.Unmarshal([]byte(example), &decoded); err != nil {
		t.Fatalf("JSON ukážka v prompte nie je validná: %v\n%s", err, example)
	}
	if len(decoded.CitationFailure) != 1 || decoded.CitationFailure[0].Kind == "" {
		t.Fatalf("JSON ukážka nedekóduje citation_failures pole: %+v", decoded)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
