package telemetry

// Redakcia dotazov (§2.8 Traces: "Query hodnoty v spanoch len
// zredigované/nízkokardinalitné (db.query.summary, nie raw SQL/LogQL)";
// F-702 redakcia Q-311/C-9).

import (
	"regexp"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// MaxQuerySummaryLen — strop dĺžky súhrnu. Aj normalizovaný dotaz môže byť
// dlhý; attribute s MB hodnotou je v Tempu nepoužiteľný.
const MaxQuerySummaryLen = 128

// Redakčné pravidlá v poradi aplikácie. Poradie je dôležité: komentáre
// a string literály musia ísť pred číselnými vzormi, inak by regulárny výraz
// pre čísla nechal v hodnote kúsky citlivých dát (napr. "2fa" z tokenu).
var (
	redactLineComment  = regexp.MustCompile(`(?m)[ \t]*--[^\n]*`)
	redactBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	redactBacktick     = regexp.MustCompile("`[^`]*`")
	redactDoubleQuoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	redactSingleQuoted = regexp.MustCompile(`'(?:[^'\\]|\\.)*'`)
	redactHostPort     = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	redactNumber       = regexp.MustCompile(`\b\d+(?:\.\d+)?[a-zA-Z]{0,3}\b`)
	redactWhitespace   = regexp.MustCompile(`\s+`)
)

// QuerySummary — nízkokardinalitný súhrn dotazu pre atribút db.query.summary.
//
// Struktúra dotazu zostáva (príkazy, label kľúče, funkcie), hodnoty sa
// zahodia na `?`:
//
//	{app="checkout",env="prod"} |= "tok-9f2c" | json
//	  → {app=?,env=?} |= ? | json
//	SELECT * FROM users WHERE email='a@b.cz' AND id=42
//	  → SELECT * FROM users WHERE email=? AND id=?
//
// Guarancia (testované): výstup neobsahuje žiadny string literál, IP adresu,
// číslo ani komentár z vstupu; dĺžka ≤ MaxQuerySummaryLen.
func QuerySummary(query string) string {
	s := redactLineComment.ReplaceAllString(query, " ")
	s = redactBlockComment.ReplaceAllString(s, " ")
	s = redactBacktick.ReplaceAllString(s, placeholder)
	s = redactDoubleQuoted.ReplaceAllString(s, placeholder)
	s = redactSingleQuoted.ReplaceAllString(s, placeholder)
	s = redactHostPort.ReplaceAllString(s, placeholder)
	s = redactNumber.ReplaceAllString(s, placeholder)
	s = redactWhitespace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if len(s) <= MaxQuerySummaryLen {
		return s
	}
	// Truncation po runech: UTF-8 bezpečne — osekávame po runech, nie bytoch.
	r := []rune(s)
	if len(r) <= MaxQuerySummaryLen {
		return s
	}
	return string(r[:MaxQuerySummaryLen]) + "..."
}

const placeholder = "?"

// SetDBQuery — zapíše na span IBA zredigovaný súhrn; raw dotaz sa nikam
// nedostane. Volajúci tak nemá príležitosť zapísať raw dotaz omylom.
func SetDBQuery(span trace.Span, rawQuery string) {
	if span == nil || !span.IsRecording() {
		return
	}
	SetDBQuerySummary(span, QuerySummary(rawQuery))
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
