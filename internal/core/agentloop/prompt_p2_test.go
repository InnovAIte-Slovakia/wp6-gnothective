// AK-2 (P-2) — polarita prázdneho výsledku na strane leada
// +1 claimsSection odrážka (`metric == N` s 0 sériami vyvracia N; `metric != N`
// s 0 sériami je neinformatívne; 0 series NIE je hodnota 0) a feed/corpus
// dôkaz, že protidôkaz z fixture 70f5bcb8 ev[16] (`== 1` → 0 series) nesie
// IBA prázdny envelope — claim „=1" nemá v tomto evidence podporný riadok.
//
// Fixture sa číta READ-ONLY (pitfall note): SHA-256 proti manifestu
// overuje loadFrozenInvestigation z quorum_feed_metric_help_test.go; test
// korpus nikdy nezapisuje ani nedumpuje.
package agentloop

import (
	"strings"
	"testing"
)

// p2LeadPolarityBullet — presné znenie novej claimsSection odrážky (pin;
// musí sa zhodovať s prompt.go).
const p2LeadPolarityBullet = "- Metric polarity: a `metric == N` query returning 0 series REFUTES N — quote that " +
	"empty result (\"0 series for …\"); a `metric != N` query returning 0 series is " +
	"uninformative about N. 0 series = the series does not exist, NOT value 0."

// TestAK2a_LeadPromptEmptyResultPolarity — AK-2a: lead systémový prompt musí
// obsahovať odrážku VERBATIM v CLAIMS sekcii (nie hocikde inde) a veľkosť
// promptu musí zostať pod MaxSystemPromptBytes (guard držaný).
func TestAK2a_LeadPromptEmptyResultPolarity(t *testing.T) {
	p := BuildSystemPrompt()
	idx := strings.Index(p, "CLAIMS\n")
	if idx < 0 {
		t.Fatalf("prompt nemá CLAIMS sekciu:\n%s", p)
	}
	if !strings.Contains(p[idx:], p2LeadPolarityBullet) {
		t.Fatalf("CLAIMS sekcia neobsahuje P-2 odrážku VERBATIM:\n%s", p[idx:])
	}
	// Jadro pravidla: 0 series NIE je hodnota 0.
	if !strings.Contains(p, "0 series = the series does not exist, NOT value 0.") {
		t.Fatalf("prompt neobsahuje vetu o 0 series ≠ hodnota 0")
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
}

// TestAK2b_CounterProofEmptyResultPolarity — AK-2b (fixture 70f5bcb8 ev[16]):
// `litellm_deployment_state{...} == 1` vrátil 0 sérií. Dôkaz preto nesie iba
// prázdny envelope (`0 series for …`), žiadny dátový riadok s hodnotou 1 —
// claim „=1" nemá v tomto evidence podporu. Verifier feed excerpt ho musí
// vidieť citovateľne (tail-keep), aby ho vedel použiť ako protidôkaz.
func TestAK2b_CounterProofEmptyResultPolarity(t *testing.T) {
	inv, _ := loadFrozenInvestigation(t)

	var ev *corpusEvidence
	for i := range inv.Evidence {
		if inv.Evidence[i].Tool == "prom_query" && inv.Evidence[i].Query == metricHelpCounterProofQuery {
			ev = &inv.Evidence[i]
			break
		}
	}
	if ev == nil {
		t.Fatalf("fixture neobsahuje counter-proof query %q (korpus drift)", metricHelpCounterProofQuery)
	}

	obj := promEvidenceText(t, *ev)
	text, _ := obj["text"].(string)
	if !strings.HasPrefix(text, "0 series for ") || !strings.Contains(text, "== 1") {
		t.Fatalf("ev[16] nemá 0-series envelope pre `== 1`: %q", text)
	}
	// Žiadny podporný riadok: hodnota 1 sa v dôkaze vyskytuje LEN ako súčasť
	// query predikátu, nikdy ako séria (žiadny "| 1 |" ani dátový riadok).
	if strings.Contains(text, "| 1 |") || strings.Contains(text, "\n") {
		t.Fatalf("ev[16] nesie dátové riadky — polarity guard by nemal čo overiť: %q", text)
	}

	feed := feedForEvidence(ev.RawResult, ev.ID, "counter-proof overenie")
	if !strings.Contains(feed, "[evidence_id="+ev.ID+"]") {
		t.Fatalf("verifier feed nemá excerpt pre %s", ev.ID)
	}
	if !strings.Contains(feed, "0 series for ") || !strings.Contains(feed, "== 1") {
		t.Fatalf("verifier feed excerpt nenesie 0-series protidôkaz:\n%s", feed)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
