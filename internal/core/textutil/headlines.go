package textutil

import (
	"fmt"
	"strings"
)

// HeadLines — prvých `n` riadkov vstupu `s` spojených späť so zachovaním
// štruktúry riadkov, BEZ truncation markeru (čistý head view = porovnávacia
// báza citation gate, CR-10(c), F-403).
//
// Riadková sémiantika = strings.Split(s, "\n"): riadok je segment ohraničený
// '\n', takže vstup s koncovým '\n' má na konci PRÁzdny riadok (počíta sa).
// To je tá istá geometria ako agentloop truncateLines (loop.go) — parity
// medzi head view a truncovaným view je zámerná.
//
// Hranice:
//   - n <= 0 → "" (deterministicky: držíme 0 riadkov, žiadny skrytý fallback
//     — rovnaká filozofia ako TailKeepLines limit<=0; default aplikuje
//     volajúci PRED volaním).
//   - n >= celkový počet riadkov → vstup nezmenený.
func HeadLines(s string, n int) string {
	if n <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n")
}

// TruncateLines — oreže `s` na `maxLines` riadkov, zvyšok označí markerom.
// JEDNÝ zdroj pravdy pre riadkovú truncáciu: telo presunuté bez zmeny z
// agentloop.truncateLines (loop.go, S1); agentloop je teraz tenký
// delegát. Byte-parita správania je pinnutá agentloop TestTruncateLines.
//
// Správanie (parity s originálom, hranice zámerne iná ako HeadLines n<=0):
//   - maxLines <= 0 → vstup nezmenený (žiadne orezanie, bez markeru).
//   - počet riadkov <= maxLines → vstup nezmenený.
//   - inak → HeadLines(s, maxLines) + riadok
//     "... [truncated: %d more lines]", kde %d = celkový riadkov - maxLines.
func TruncateLines(s string, maxLines int) string {
	if maxLines <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	kept := strings.Join(lines[:maxLines], "\n")
	return fmt.Sprintf("%s\n... [truncated: %d more lines]", kept, len(lines)-maxLines)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
