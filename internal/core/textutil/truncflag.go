package textutil

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// TruncationFlagLinePrefix — jediný zdroj pravdy pre začiatok JSON príznaku
// orezania renderu (review finding D3). Emitent (TruncationFlagLine) aj
// konzumenti (citation exemption číselných tokenov, D5) zdieľajú tento
// literál — žiadny drift medzi emitovaným tvarom a detekciou (rovnaký princíp
// ako TailKeepMarkerPrefix, D4).
const TruncationFlagLinePrefix = `{"truncated"`

// TruncationFlagLine — jeden riadok JSON príznaku orezania v PRESNE tomto
// tvare (R2; pevné poradie polí, jedna medzera za ':' a ',')
//
//	{"truncated": true, "total": 78, "shown": 11, "omitted_hint": "67 entries not shown; refine the query or fetch full payload"}
//
// Kompletný render (nič sa neorezalo) nesie truncated=false a prázdny hint
// (R2: kompletný render → truncated=false):
//
//	{"truncated": false, "total": 5, "shown": 5, "omitted_hint": ""}
//
// Serializácia je RUČNÁ s pevným poradím polí — json.Marshal celého objektu by
// polia zoradil abecedne a emitované bajty by sa rozišli s AK-2 pinom. Cez
// json.Marshal ide LEN hodnota hintu (string), takže aj vlastný hint
// volajúceho (úvodzovky, spätné lomítka, kontrolné znaky) ostane platné JSON
// a výsledné bajty sú deterministické.
func TruncationFlagLine(truncated bool, total, shown int, omittedHint string) string {
	hint, _ := json.Marshal(omittedHint) // Marshal stringu nemôže zlyhať; žiadna neskrytá poistka
	return `{"truncated": ` + strconv.FormatBool(truncated) +
		`, "total": ` + strconv.Itoa(total) +
		`, "shown": ` + strconv.Itoa(shown) +
		`, "omitted_hint": ` + string(hint) + `}`
}

// EntriesOmittedHint — predvolený hint pre orezaný zoznam POLOŽIEK (health
// endpointy, DNS záznamy, findings): "<K> entries not shown; refine the query
// or fetch full payload", kde K = total - shown. Orezanie je podmienkou vety:
// keď sa nič neorezalo (shown >= total), hint je "" — kompletný render nesie
// prázdny hint, nie "0 entries not shown" (R2).
func EntriesOmittedHint(total, shown int) string {
	if shown >= total {
		return ""
	}
	return fmt.Sprintf("%d entries not shown; refine the query or fetch full payload", total-shown)
}

// LinesOmittedHint — riadkový variant EntriesOmittedHint pre riadkové rendery:
// "<K> lines not shown; refine the query or fetch full payload", K = total -
// shown; kompletný render → "".
func LinesOmittedHint(total, shown int) string {
	if shown >= total {
		return ""
	}
	return fmt.Sprintf("%d lines not shown; refine the query or fetch full payload", total-shown)
}

// RunesOmittedHint — runový variant LinesOmittedHint pre RUNOVÉ rendery
// (verifier excerpt TailKeepChars): "<K> runes not shown; refine the query or
// fetch full payload", K = total - shown; kompletný render → "". Jednotka je
// zámerne pomenovaná (runy, nie bajty ani riadky) — TailKeepChars meria runy
// (pitfall note), takže hint nesie presne tú istú jednotku.
func RunesOmittedHint(total, shown int) string {
	if shown >= total {
		return ""
	}
	return fmt.Sprintf("%d runes not shown; refine the query or fetch full payload", total-shown)
}

// HasTruncationFlag — detekcia part-A JSON príznaku orezania v ULOŽENOM raw
// (review finding S4, P3 stav `complete=false`). True len keď príznak nesie
// truncated=true: kompletný render emituje truncated=false a orezanie
// nepotvrdzuje. Čítajú sa prvé DVE logické riadky — head/runové varianty majú
// príznak prvý, tail-keep varianty hneď za zmrazenou review finding hlavičkou
// (RenderBoundedTailFlagJSON / RenderBoundedTailFlagRunesJSON). Text sa najprv
// rozbalí cez EnvelopeText ({"text":...} obálka jsonbSafeEvidence), takže
// detekcia funguje nad uloženým tvarom aj holým renderom. Prázdny vstup → false.
func HasTruncationFlag(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	lines := strings.Split(EnvelopeText(string(raw)), "\n")
	for i, line := range lines {
		if i >= 2 {
			break
		}
		if !strings.HasPrefix(line, TruncationFlagLinePrefix) {
			continue
		}
		var flag struct {
			Truncated bool `json:"truncated"`
		}
		if err := json.Unmarshal([]byte(line), &flag); err == nil && flag.Truncated {
			return true
		}
	}
	return false
}

// RenderBoundedHeadFlag — head-keep príznak NAD existujúcim TruncateLines
// (review finding S8, D3): výstup je
//
//	[JSON príznak (TruncationFlagLine)]
//	[TruncateLines(s, maxLines) — vrátane pôvodného "... [truncated: N more lines]" markera]
//
// Príznak je VŽDY prvý riadok (aj pri kompletnom renderi, truncated=false +
// total == shown + prázdny hint) — head-keep konzumenti (agentloop
// truncateLines, KeyLineAgentText) ho tak nikdy neo-režú a downstream tail-keep
// ho zachová ako súčasť hlavičky. TruncateLines ostáva jediný zdroj pravdy pre
// riadkovú geometriu aj legacy marker (žiadna duplicitná selekcia riadkov).
// Riadková geometria = strings.Split(s, "\n") rovnako ako TruncateLines
// (koncový '\n' počíta prázdny riadok). Hranice: prázdny vstup → "" (žiadny
// render, žiadny príznak), maxLines <= 0 → vstup nezmenený (rovnaká hranica
// ako TruncateLines: žiadny strop neznamená žiadne orezanie).
func RenderBoundedHeadFlag(s string, maxLines int) string {
	if s == "" || maxLines <= 0 {
		return s
	}
	total := len(strings.Split(s, "\n"))
	shown := total
	truncated := total > maxLines
	if truncated {
		shown = maxLines
	}
	flag := TruncationFlagLine(truncated, total, shown, LinesOmittedHint(total, shown))
	return flag + "\n" + TruncateLines(s, maxLines)
}

// RenderBoundedTailFlagRunesJSON — tail-keep RUNOVÝ variant príznaku orezania
// (review finding S8, D3 + W4): poradie výstupu
//
//	[review finding runová hlavička — bajtovo zmrazená (TailKeepChars), NEMENÍ SA]
//	[JSON príznak (TruncationFlagLine)]
//	[POSLEDNÝCH `budget` RUN]
//
// Hlavička ostáva PRVÝ riadok (TailKeepTruncated ju deteguje) a príznak je
// HNED za ňou — nie na začiatku raw textu: tail-keep orezáva HEAD, takže
// príznak umiestnený pred hlavičkou by zanikol spolu s orezaným začiatkom.
// Bez orezania sa hlavička neemituje a príznak je prvý riadok (truncated=false,
// total == shown, prázdny hint). Prázdny vstup → "" a false. Selekcia runov je
// TailKeepChars — žiadna duplicitná logika; `truncated` = total > budget.
func RenderBoundedTailFlagRunesJSON(s string, budget int) (text string, truncated bool) {
	if s == "" {
		return "", false
	}
	total := len([]rune(s))
	shown := budget
	if shown < 0 {
		shown = 0
	}
	if shown > total {
		shown = total
	}
	truncated = total > shown
	flag := TruncationFlagLine(truncated, total, shown, RunesOmittedHint(total, shown))
	if !truncated {
		return flag + "\n" + s, false
	}
	// TailKeepChars produkuje zmrazenú hlavičku + POSLEDNÝCH budget runov;
	// príznak ide medzi ne (hlavička ostáva prvý riadok).
	body := TailKeepChars(s, budget)
	header, tail := body, ""
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		header, tail = body[:i], body[i+1:]
	}
	out := header + "\n" + flag
	if tail != "" {
		out += "\n" + tail
	}
	return out, true
}

// RenderBoundedTailFlagJSON — tail-keep variant príznaku orezania (issue
// review finding D3 + D4). Poradie výstupu
//
//	[review finding tail-keep hlavička — bajtovo zmrazená, NEMENÍ SA]
//	[JSON príznak (TruncationFlagLine)]
//	[POSLEDNÝCH `limit` riadkov]
//
// Hlavička ostáva PRVÝ riadok (materializácia ju deteguje cez
// TailKeepTruncated) a príznak je hneď za ňou — tam ho vidí model (head-keep
// TruncateLines) aj verifier (KeyLineView). Bez orezania sa hlavička
// neemituje a príznak je prvý riadok (truncated=false, total == shown).
// Prázdny vstup → "" a false (žiadny render, žiadny príznak).
//
// Selekcia riadkov je TailKeepLines — žiadna duplicitná logika orezania;
// `truncated` je presne to, čo vracia jej hlavička (rovnaká detekcia ako
// RenderBoundedTailFlag).
func RenderBoundedTailFlagJSON(lines []string, limit int) (text string, truncated bool) {
	if len(lines) == 0 {
		return "", false
	}
	kept, header := TailKeepLines(lines, limit)
	total := len(lines)
	shown := len(kept)
	truncated = header != ""
	flag := TruncationFlagLine(truncated, total, shown, LinesOmittedHint(total, shown))
	var b strings.Builder
	if header != "" {
		b.WriteString(header)
		b.WriteByte('\n')
	}
	b.WriteString(flag)
	b.WriteByte('\n')
	for _, ln := range kept {
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n"), truncated
}

// RenderBoundedHeadFlagJSON — head-keep variant príznaku orezania
// review finding D3). Poradie výstupu
//
//	[JSON príznak (TruncationFlagLine)]
//	[PRVÝCH `limit` riadkov]
//
// Príznak je VŽDY prvý riadok (aj pri kompletnom renderi, vtedy
// truncated=false) — head-keep konzumenti (TruncateLines) ho tak nikdy
// neorežú. `limit <= 0` ponechá 0 riadkov (deterministicky, bez skrytého
// defaultu — rovnaká konvencia ako TailKeepLines). Prázdny vstup → "" a false.
func RenderBoundedHeadFlagJSON(lines []string, limit int) (text string, truncated bool) {
	if len(lines) == 0 {
		return "", false
	}
	if limit < 0 {
		limit = 0
	}
	if limit > len(lines) {
		limit = len(lines)
	}
	kept := lines[:limit]
	total := len(lines)
	truncated = limit < total
	flag := TruncationFlagLine(truncated, total, limit, LinesOmittedHint(total, limit))
	var b strings.Builder
	b.WriteString(flag)
	b.WriteByte('\n')
	for _, ln := range kept {
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n"), truncated
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
