package citation

// E15 (review finding, item 15) — diskriminátor tool_error obálky
// rozpozná evidence záznam, ktorý je ZÁZNAMOM O ZLYHANÍ nástroja (E14 obálka,
// agentloop.BuildToolErrorEnvelope), nie záznamom o stave sveta.
//
// Prečo je to vlastný klasifikátor a nie rozšírenie prázdnych tvarov:
// prázdno („tool zbehol, nič nevrátil") je legitímna negatívna evidence a smie
// byť citované aj podložiť záver; chyba („tool zlyhal") nehovorí o svete vôbec
// — jej použitie ako PROTIDÔKAZU by bolo práve zakázané „error = absence".
// Preto sa táto obálka NESMIE klasifikovať ako prázdna (je disjunktná s
// IsEmptyEvidence aj IsCitableEmpty — nemá kľúče text/empty) a na povrchu
// eliminated_by ju gate odmietne samostatným dôvodom.
//
// Zdroj pravdy markera je JEDEN: konštantu ToolErrorEnvelopeType deklaruje
// agentloop (builder) a tento balík ju číta priamo — žiadna druhá hodnota
// reťazca (pattern: žiadny druhý výklad slovníka; opačný smer
// importu by bol cyklus, keďže citation už agentloop importuje).
// Pure, deterministický, bez I/O.

import (
	"bytes"
	"encoding/json"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// IsToolErrorEnvelope — true, ak raw payload je tool_error obálka: JSON objekt
// s poľom "type" == agentloop.ToolErrorEnvelopeType a s reťazcovým poľom
// "error" (nositeľ verbatim textu). Marker bez textu chyby sa NEklasifikuje
// (nemá čo citovať); malformed JSON, non-objekt a iné tvary → false.
func IsToolErrorEnvelope(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return false
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return false
	}
	kind, ok := obj["type"].(string)
	if !ok || kind != agentloop.ToolErrorEnvelopeType {
		return false
	}
	_, hasError := obj["error"].(string)
	return hasError
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
