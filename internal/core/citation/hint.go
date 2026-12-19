package citation

// D4 (review finding): hint riadky v TAIL bloku prázdneho tool výsledku
// NIE sú dôkaz — sú discovery metadata (cause, did_you_mean, labels, window,
// try). Tento súbor vlastní ICH JEDINÝ tvar (prefix + strip), aby verifier
// (absence_kind klasifikácia) aj producenti (cmd hint renderer) videli ten istý
// kontrakt a druhé zrkadlo nevzniklo.
//
// Umiesnenie: hint riadky žijú VÝHRADNE vnútri "text" poľa citovateľnej
// prázdnej obálky ({"text":…,"empty":true}) ako TAIL blok; nový JSON kľúč by
// rozbil IsCitableEmpty (viac-kľúčový JSON sa neklasifikuje ako prázdna
// obálka) a tým aj empty metric, no-progress nudge aj thrash guard.

import "strings"

// HintLinePrefix — EXACT prefix každého hint riadku (D4 formát: "hint: ").
// Jeden literál = jeden zdroj pravdy pre producenta (cmd/gnothective) aj
// verifier (absence_kind.go, absence_like.go).
const HintLinePrefix = "hint: "

// StripHintLines — odstráni hint: riadky z textu (a trailing prázdne riadky).
// Použitie:
//   - verifier: absence_kind klasifikácia nesmie vidieť hint obsah (riady by
//     inak mohli meniť window/signal predikáty) — absenceKindText ju volá,
//   - hash projekcia: result_hash sa počíta z payloadu bez hint bloku, takže
//     ten istý prázdny výsledok s hintom aj bez neho má identický odtlačok.
//
// Stripujú sa LEN riadky, ktoré začínajú prefixom (nie substring) — absence
// text s literálom "hint: " vnútri (napr. loki filter) ostáva nedotknutý.
// Text bez hint riadkov sa vracia bajtovo nezmenený.
func StripHintLines(text string) string {
	if !strings.Contains(text, HintLinePrefix) {
		return text
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	stripped := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSuffix(line, "\r"), HintLinePrefix) {
			stripped = true
			continue
		}
		kept = append(kept, line)
	}
	if !stripped {
		return text
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n")
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
