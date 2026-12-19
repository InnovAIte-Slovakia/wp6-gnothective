// R1 (Q7) — eliminated_by v prompt schéme. Pred zmenou pole v
// responseSchemaJSON chýbalo, model ho preto nikdy neposielal (0/18 eliminácií
// malo podložené eliminated_by) a survivor aritmetika jazdila len na legacy
// fallbacku. Testy pinujú:
//
//	R1a — hypotheses[] položka schémy nesie "eliminated_by": [] a schéma je
//	      validný JSON s eliminated_by ako array (model má z čoho kopírovať tvar).
//	R1b — HYPOTHESIS DISCIPLINE viaže eliminated pole: eliminated MUSÍ mať ≥1
//	      refuting evidence_id; absence envelope ani tool-error nie je
//	      counter-evidence (E15).
package agentloop

import (
	"encoding/json"
	"strings"
	"testing"
)

// r1HypothesisSchemaEntry — presný tvar hypotheses[] riadku schémy (pin; musí sa
// zhodovať s responseSchemaJSON v prompt.go).
const r1HypothesisSchemaEntry = `"hypotheses": [ { "id": "", "text": "", "status": "", "evidence_ids": [], "eliminated_by": [], "elimination_reason": "" } ],`

// r1EliminatedByBullet — presné znenie prvej novej odrážky (pin).
const r1EliminatedByBullet = "- An eliminated hypothesis MUST set eliminated_by to at least one evidence_id of the " +
	"counter-evidence that refutes it (those ids belong in evidence_ids too)."

// r1NoCounterEvidenceBullet — presné znenie druhej novej odrážky (pin; E15).
const r1NoCounterEvidenceBullet = "- Absence envelopes (\"0 entries for …\", \"empty\":true) and tool-error results are " +
	"NOT counter-evidence: never put them in eliminated_by."

// TestR1a_PromptSchemaHypothesisEliminatedBy — R1a: pole prítomné v schéme
// a schéma zostáva parsovateľná; hypotheses[0] má eliminated_by ako array.
func TestR1a_PromptSchemaHypothesisEliminatedBy(t *testing.T) {
	if !strings.Contains(responseSchemaJSON, r1HypothesisSchemaEntry) {
		t.Fatalf("responseSchemaJSON neobsahuje hypotheses[] s eliminated_by VERBATIM:\n%s", responseSchemaJSON)
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(responseSchemaJSON), &schema); err != nil {
		t.Fatalf("responseSchemaJSON nie je validný JSON: %v\n%s", err, responseSchemaJSON)
	}
	finalReport, ok := schema["final_report"].(map[string]any)
	if !ok {
		t.Fatalf("schéma nemá final_report objekt: %v", schema["final_report"])
	}
	hypotheses, ok := finalReport["hypotheses"].([]any)
	if !ok || len(hypotheses) == 0 {
		t.Fatalf("schéma nemá neprázdne final_report.hypotheses pole: %v", finalReport["hypotheses"])
	}
	hypothesis, ok := hypotheses[0].(map[string]any)
	if !ok {
		t.Fatalf("hypotheses[0] nie je objekt: %v", hypotheses[0])
	}
	if _, ok := hypothesis["eliminated_by"].([]any); !ok {
		t.Fatalf("hypotheses[0].eliminated_by nie je array: %v", hypothesis["eliminated_by"])
	}
}

// TestR1b_PromptHypothesisDisciplineBindsEliminatedBy — R1b: obe odrážky
// verbatim v HYPOTHESIS DISCIPLINE sekcii promptu; prompt pod capom.
func TestR1b_PromptHypothesisDisciplineBindsEliminatedBy(t *testing.T) {
	p := BuildSystemPrompt()
	idx := strings.Index(p, "HYPOTHESIS DISCIPLINE\n")
	if idx < 0 {
		t.Fatalf("prompt nemá HYPOTHESIS DISCIPLINE sekciu:\n%s", p)
	}
	section := p[idx:]
	for _, want := range []string{r1EliminatedByBullet, r1NoCounterEvidenceBullet} {
		if !strings.Contains(section, want) {
			t.Fatalf("HYPOTHESIS DISCIPLINE neobsahuje odrážku VERBATIM:\n%s", want)
		}
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
