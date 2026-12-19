// Package textutil — zdieľané deterministické pomôcky pre orezávanie textu,
// ktoré zachováva najnovší obsah (tail-keep). Žiadny LLM, žiadne interné
// závislosti (leaf package, stdlib only — acyklické konštrukciou; môžu ho
// importovať agentloop aj ingest). Sémantika: keď je vstup dlhší než strop,
// drží sa POSLEDNÝCH `limit` riadkov a hlavička explicitne pomenuje smer
// (koľko najstarších sa orezalo) — volajúci (model) tak vie, ktorý koniec
// chýba. Time-series evidencia je chronologická, najčerstvejšie vzorky sú na
// konci; head-keep ich ticho zahadzoval (forenzný nález bd93633d).
package textutil

import (
	"fmt"
	"strings"
)

// TailKeepMarkerPrefix — jednotný zdroj pravdy pre prvý riadok tail-keep
// hlavičky (D4): render ho emituje LEN pri orezaní a materializácia
// dôkazu ho deteguje (TailKeepTruncated) — jeden literál, žiadny drift medzi
// emitentom a detekciou. Formát zvyšku riadku drží TailKeepLines.
const TailKeepMarkerPrefix = "[limit: zobrazených posledných "

// TailKeepLines vyberie z `lines` posledných `limit` riadkov a vráti ich spolu
// s hlavičkou, ktorá pomenúva smer orezania.
//
// Správanie:
//   - len(lines) <= limit → všetky riadky, hlavička "" (žiadne orezanie).
//   - inak → POSLEDNÝCH `limit` riadkov; hlavička
//     "[limit: zobrazených posledných %d z %d riadkov, %d najstarších orezaných]".
//   - limit <= 0 → keďže volajúci obsRenderBounded si default (obsQueryDefaultLimit)
//     aplikuje PRED volaním tejto funkcie, tu limit <= 0 znamená ponechať 0
//     riadkov (všetko orezané) — deterministické, bez skrytého fallbacku.
//
// Riadky sú celé (celo-riadková selekcia), takže žiadny bajtový rez na rune
// hranici tu netreba; per-riadkové orezanie robí volajúci PRI STAVBE riadku
// (obsFormatLokiPair/obsFormatPromSample → obsTruncateLine), teda PRED
// selekciou (obsRenderBounded) — platí na všetkých riadkoch, viditeľné len
// na držaných (tail-keep ponechaných) riadkoch.
func TailKeepLines(lines []string, limit int) (kept []string, header string) {
	total := len(lines)
	if total <= limit {
		// Žiadne orezanie (vrátane prázdneho vstupu a limit >= total).
		return lines, ""
	}
	if limit <= 0 {
		// Deterministicky: všetko orezané, žiadny skrytý default.
		return nil, fmt.Sprintf(TailKeepMarkerPrefix+"%d z %d riadkov, %d najstarších orezaných]", 0, total, total)
	}
	kept = lines[total-limit:]
	header = fmt.Sprintf(TailKeepMarkerPrefix+"%d z %d riadkov, %d najstarších orezaných]", limit, total, total-limit)
	return kept, header
}

// RenderBoundedTail — zlúči voliteľnú hlavičku s riadkami do finálneho textu
// (hlavička ako vedúci riadok, ak orezanie nastalo; inak len riadky). Bez
// hlavičky a bez riadkov → "" (žiadny output). Deterministické, bez LLM.
func RenderBoundedTail(lines []string, limit int) string {
	out, _ := RenderBoundedTailFlag(lines, limit)
	return out
}

// RenderBoundedTailFlag — variant RenderBoundedTail s explicitným príznakom
// orezania (D4): truncated=true práve vtedy, keď render obsahuje
// tail-keep hlavičku (t. j. niektoré riadky sa nezmestili). Text je bajtovo
// identický s RenderBoundedTail — wrapper existuje pre volajúcich, ktorí
// príznak nepotrebujú.
func RenderBoundedTailFlag(lines []string, limit int) (text string, truncated bool) {
	kept, header := TailKeepLines(lines, limit)
	if header == "" && len(kept) == 0 {
		return "", false
	}
	var b strings.Builder
	if header != "" {
		b.WriteString(header)
		b.WriteByte('\n')
	}
	for _, ln := range kept {
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n"), header != ""
}

// TailKeepTruncated — true, ak text začína tail-keep hlavičkou, t. j. render
// bol orezaný. Detekcia je súčasťou materializácie dôkazu (D4)
// uložený raw_result už orezané riadky neobsahuje, takže jediná zachovaná
// provenance orezania je hlavička (emitent aj detektor zdieľajú
// TailKeepMarkerPrefix). Prefix — hlavička je vždy prvý riadok renderu.
func TailKeepTruncated(text string) bool {
	return strings.HasPrefix(text, TailKeepMarkerPrefix)
}

// TailKeepChars vyberie z `s` posledných `budget` RUN (znakov) a vráti ich spolu
// s hlavičkou, ktorá pomenúva smer orezania (freshest-first tail-keep).
//
// Rozhodnutie rune-vs-byte (pitfall note): `budget` je počet RUN, nie
// bajtov — multibyte znak (slovenčina, emoji, CJK) sa NIKDY nerozreže v strede;
// vstup je najprv prevedený na runy (`[]rune`) a orezáva sa celo-rune, takže
// výstup je vždy platné UTF-8. Bajtová dĺžka výstupu môže byť väčšia než
// `budget` (multibyte runy) — to je zámerné, strop je runový, nie bajtový.
//
// Správanie:
//   - len(runes) <= budget → vstup nezmenený, žiadna hlavička (žiadne orezanie).
//   - inak → hlavička + POSLEDNÝCH `budget` run; hlavička
//     "[excerpt truncated: shown last %d of %d runes, first %d trimmed]"
//     (anglicky — tá istá jazyková rodina ako ostatné excerpt markery, aby sa
//     odlíšila od riadkovej slovenskej hlavičky TailKeepLines, ktorá patrí
//     ingest ceste).
//   - budget <= 0 → volajúci (fetchEvidenceExcerpt) je jediný call-site a
//     predáva konštantu 8192 > 0; tu budget <= 0 ponechá 0 run (deterministicky,
//     bez skrytého fallbacku).
//
// Hlavička je celá zachovaná (orezáva sa LEN telo), inak by marker pri malom
// budgete zmizol a konzument by nemal signál, že ide o výrez. Pri malom budgete
// tak výstup môže presiahnuť `budget` run o dĺžku hlavičky — konzument ho aj
// tak vie zarámovať, čo je žiadúce (vidí marker + výrez).
func TailKeepChars(s string, budget int) string {
	runes := []rune(s)
	total := len(runes)
	if total <= budget {
		// Žiadne orezanie (vrátane prázdneho vstupu a budget >= total).
		return s
	}
	if budget <= 0 {
		budget = 0
	}
	tail := string(runes[total-budget:])
	header := fmt.Sprintf("[excerpt truncated: shown last %d of %d runes, first %d trimmed]", budget, total, total-budget)
	return header + "\n" + tail
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
