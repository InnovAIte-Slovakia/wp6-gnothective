package citation

// Absence-like klasifikácia NEZÁVISLÁ od empty flagu (review finding).
//
// PREČO: ochrana „absencia nesmie podložiť elimináciu" (rezíduum
// 1a/1b) stála výhradne na IsCitableEmpty, ktorý vyžaduje kanonickú obálku
// {"text":"…","empty":true}. Ak sa do evidence.raw_result dostane ten istý
// absence text BEZ flagu — single-key obálka {"text":"0 entries for …"} alebo
// plain string — klasifikácia ho nevidela ako absenciu: surface gate ho pustil
// ako verbatim dôkaz (hasVerbatimSnippet) a survivor filter ho nezaradil do
// absence mapy → IsEliminationBacked ho prijal. Kanonická write cesta
// (jsonbSafeEvidence) flag garantuje; tento klasifikátor ruší závislosť na
// jedinom choke pointe.
//
// DETERMINIZMUS: rozpoznáva sa LEN presný kanonický tvar — anchored full-text
// match na PRVOM riadku + voliteľný TAIL help blok (`label help:` /
// `tag help:` / `metric help:`), ktorý kanonickí producenti pripájajú VNÚTRI
// textu obálky (P-1). Žiadny substring ani prefix match: reálny
// obsah, ktorý absence text len OBSAHUJE (napr. „checked litellm logs:
// 0 entries for pod=… in the last hour"), zostáva dôkaz (AK-2).
//
// review finding: tvary už NEŽIJÚ v tomto súbore — jediný zdroj je
// absence_forms.go (template konštanty + regexy odvodené z nich); producenti
// (cmd/gnothective, internal/core/ingest) konzumujú tie isté konštanty, takže
// zrkadlo tvarov neexistuje.

import (
	"encoding/json"
	"regexp"
	"strings"
)

// absenceHelpTailLine — TAIL help riadok kanonického absence textu
// P-1: bloky sa skladajú ako "\n" + prefix + obsah). Akýkoľvek iný ďalší
// riadok znamená, že text nie je kanonický absence tvar (reálny obsah).
// D4: aj `hint:` riadky sú LEGÁLNY TAIL — discovery metadata
// nie dôkaz; bez tohto by hint-bearing absence obálka stratila IsAbsenceLike a
// surface gate by ju pustil ako verbatim dôkaz (opak zámeru D4 bodu 7).
var absenceHelpTailLine = regexp.MustCompile(`^(?:label help|tag help|metric help|hint): `)

// IsAbsenceLike — pure deterministický klasifikátor absence textu BEZ
// explicitného príznaku empty=true (review finding, AK-1/AK-2). Vstup je
// uložený raw_result (JSON alebo plain text):
//
//   - single-key JSON obálka {"text":"<kanonický absence text>"} (presne jeden
//     kľúč "text"; prítomnosť kľúča "empty" — hoci false — klasifikáciu
//     vylučuje: flag je explicitné vyhlásenie),
//   - JSON string "<kanonický absence text>",
//   - plain (ne-JSON) text, ktorý je presne kanonický absence tvar.
//
// Klasifikuje sa len ak PRVÝ riadok sedí na kanonický tvar z absenceLikeForms
// a všetky ďalšie riadky sú TAIL help riadky. Malformed JSON berie sa ako
// plain text (rovnaká kultúra ako IsEmptyEvidence). Neprázdny obsah s absence
// textom ako SÚČASŤOU väčšej správy → false (AK-2). Žiadny stav, žiadne I/O.
//
// review finding: tento predikát je PAYLOAD-LAYER vstup jediného
// klasifikačného core citation.PayloadRoleOf (test absence kandidatúry) — nie
// je to samostatná taxonómia. Export ostáva (gate surface_gate.go a ďalší
// konzumenti); správanie sa nemení.
func IsAbsenceLike(raw string) bool {
	text, ok := absenceLikeText(raw)
	if !ok {
		return false
	}
	return isCanonicalAbsenceText(text)
}

// absenceLikeText — vytiahne kandidátska text z raw payloadu: textová obálka
// bez flagu, JSON string alebo plain text. Iné tvary (viac-kľúčový JSON,
// pole, číslo, null) → ok=false.
func absenceLikeText(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err == nil {
		switch t := v.(type) {
		case string:
			return strings.TrimSpace(t), true
		case map[string]any:
			if len(t) != 1 {
				return "", false // viac-kľúčový JSON vrátane {"text":…,"empty":…}
			}
			text, ok := t["text"].(string)
			if !ok {
				return "", false // {"text":<non-string>} nie je textová obálka
			}
			return strings.TrimSpace(text), true
		default:
			return "", false // null / pole / číslo nemajú textový tvar
		}
	}
	return trimmed, true // plain text (nie JSON) — tool output pred obalením
}

// isCanonicalAbsenceText — prvý riadok musí byť kanonický absence tvar, každý
// ďalší riadok TAIL help blok. Prázdny text → false.
func isCanonicalAbsenceText(text string) bool {
	if text == "" {
		return false
	}
	lines := strings.Split(text, "\n")
	first := strings.TrimSuffix(lines[0], "\r")
	matched := false
	for _, form := range absenceLikeForms {
		if form.MatchString(first) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	for _, line := range lines[1:] {
		if !absenceHelpTailLine.MatchString(strings.TrimSuffix(line, "\r")) {
			return false
		}
	}
	return true
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (D4: absenceHelpTailLine prijíma `hint:` TAIL — discovery metadata nie je dôkaz; hint-bearing absence obálka ostáva IsAbsenceLike, gate ju nepustí ako verbatim dôkaz)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
