package textutil

import (
	"encoding/json"
	"fmt"
)

// RenderBoundedHeadFlagBytesJSON — bajtovo ohraničený head-keep render s
// part-A JSON príznakom orezania, zabalený do jsonb-safe obálky
// `{"text": …}` (review finding S5, P3 retencia pri close).
//
// Formát textového obsahu obálky:
//
//	[JSON príznak (TruncationFlagLine) — jednotka = BAJTY]
//	[prvých maxBytes bajtov pôvodného textu, UTF-8-safe rez]
//
// `raw` je ULOŽENÁ jsonb forma evidence.raw_result; najprv sa rozbalí cez
// EnvelopeText, takže hlavička je prefix SKUTOČNÉHO obsahu, nie escaped JSON
// obálky jsonbSafeEvidence. Hlavička je VŽDY prvý logický riadok — head-keep
// konzumenti (EnvelopeText v refetch ceste) ju tak nikdy neo-režú a
// HasTruncationFlag ju deteguje rovnako ako pri ostatných part-A rendercoch
// (truncated=true len pri skutočnom orezaní). Výstup je platné JSON (jsonb
// stĺpec), deterministický (jediný kľúč `text`, pevný tvar príznaku).
//
// Hranice: maxBytes < 0 → 0 (deterministicky, bez skrytého defaultu);
// prázdny `raw` → obálka s príznakom truncated=false a prázdnym hintom
// (žiadny render sa nestráca, volajúci rozhoduje o downsizingu podľa bajtov).
func RenderBoundedHeadFlagBytesJSON(raw []byte, maxBytes int) []byte {
	if maxBytes < 0 {
		maxBytes = 0
	}
	text := EnvelopeText(string(raw))
	total := len(text)
	shown := total
	head := text
	if total > maxBytes {
		head = string(safeUTF8PrefixBytes([]byte(text), maxBytes))
		shown = len(head)
	}
	flag := TruncationFlagLine(total > shown, total, shown, BytesOmittedHint(total, shown))
	doc, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: flag + "\n" + head})
	if err != nil {
		// Nedosiahnuteľné pre string (json.Marshal nahrádza neplatný UTF-8
		// replacement znakom); poistka drží kontrakt „výstup je vždy platné
		// JSON" — prázdna obálka namiesto paniky.
		return []byte(`{"text":""}`)
	}
	return doc
}

// BytesOmittedHint — bajtový variant LinesOmittedHint pre bajtovo ohraničené
// rendery: "<K> bytes not shown; refine the query or fetch full payload",
// K = total - shown; kompletný render → "" (rovnaká konvencia ako ostatné
// hinty: jednotka je pomenovaná, žiadne "0 bytes not shown").
func BytesOmittedHint(total, shown int) string {
	if shown >= total {
		return ""
	}
	return fmt.Sprintf("%d bytes not shown; refine the query or fetch full payload", total-shown)
}

// safeUTF8PrefixBytes — prefix bez zlomu viac-bajtového UTF-8 znaku (rovnaká
// myšlienka ako safeUTF8Prefix v agentloop; textutil je nižšia vrstva, vlastná
// kópia bez importu core balíkov).
func safeUTF8PrefixBytes(b []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return []byte{}
	}
	if len(b) <= maxBytes {
		return b
	}
	i := maxBytes
	for i > 0 && (b[i]&0xc0) == 0x80 {
		i--
	}
	return b[:i]
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
