package citation

// Syntakticky prázdne evidence tvary (requirement, F-403
// N-3 doplnenie): deterministický klasifikátor BEZ semanticcej analýzy —
// rozpozná len syntakticky prázdne tvary, ktoré nedodávajú žiadny porovnávací
// obsah:
//
//   - prázdne alebo whitespace-only bajty ([]byte(""), "  \n"),
//   - JSON null / [] / {} (prázdny objekt aj pole),
//   - JSON string bez obsahu ("" — prázdny alebo whitespace-only),
//   - textová obálka {"text":"<blank>"} s voliteľným príznakom "empty":true
//     (kanonický uložený tvar prázdnej evidence je {"text":"","empty":true}),
//   - textová obálka {"text":"<obsah>","empty":true}: stále prázdna obálka
//     (flag má prednosť → IsEmptyEvidence=true), ale s obsahom, ktorý po
//     normalizácii nesie aspoň 1 token, je CITOVATEĽNÁ — IsCitableEmpty=true
//     (requirement absence report nesie porovnateľné tvrdenie a storage
//     ju zachová pred kanonickým stampom; plain stamp žiadny token nemá →
//     citovateľný NIE je).
//
// NIE je to sémanická analýza: malformed JSON, ktorý nie je prázdny (napr. raw
// log riadky), je NEprázdny; JSON s inými kľúčmi či viackľúčové objekty tiež
// (netriviálny JSON s prázdnym výsledným poľom rieši token floor v gate, nie
// tento klasifikátor). Kanonický stamp má totiž 3 normalizované tokeny
// (text/empty/true) a sám by prešiel token floorom — preto gate potrebuje
// tento klasifikátor ako primárnu vylučovaciu zložku (usableCited) a token
// floor zostáva fallback pre pod-minimálny obsah.

import (
	"bytes"
	"encoding/json"
	"strings"
)

// EmptyEvidenceStamp — kanonický uložený tvar prázdnej evidence: jsonb-safe
// JSON s explicitným príznakom empty=true (N-3: forenzne čitateľné, gate ho
// vylúči z krokov (b)/(c)). Presne tento tvar zapisuje storage stamp v cmd
// adaptéri (jsonbSafeEvidence, choke point); použite []byte(...) pre kópiu.
const EmptyEvidenceStamp = `{"text":"","empty":true}`

// IsEmptyEvidence — pure deterministický klasifikátor: vráti true, ak raw
// payload nesie len syntakticky prázdny tvar (žiadny porovnávací obsah).
// Žiadny stav, žiadne I/O; malformed neprázdny text → false.
//
// review finding: PAYLOAD-LAYER vstup jediného klasifikačného core
// citation.PayloadRoleOf (test absence kandidatúry) — nie samostatná
// taxonómia; export a správanie nezmenené.
func IsEmptyEvidence(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true // prázdne alebo whitespace-only bajty
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return false // malformed neprázdny text (raw log riadky) NIE je prázdny
	}
	switch t := v.(type) {
	case nil: // JSON null
		return true
	case string:
		// JSON string bez obsahu ("" alebo whitespace-only).
		return strings.TrimSpace(t) == ""
	case []any: // JSON pole bez prvkov
		return len(t) == 0
	case map[string]any: // JSON objekt: {} alebo textová obálka
		return isEmptyTextShell(t)
	default:
		return false
	}
}

// IsCitableEmpty — pure deterministický klasifikátor CITOVATEĽNÉHO prázdneho
// tvaru (requirement): vráti true, ak raw je prázdna textová
// obálka s explicitným príznakom empty=true a jej "text" je citovateľný
// reťazec (po normalizácii aspoň 1 token) — napr. absence report
// {"text":"0 entries for {service_name=\"x\"} from 1h","empty":true}.
//
// IsEmptyEvidence ostáva pre tento tvar true (flag má prednosť — stále je to
// prázdna obálka); otázka citovateľnosti je NOVÁ a slúži storage choke pointu
// (jsonbSafeEvidence v cmd adaptéri): citovateľný text sa nesmie prepísať
// kanonickým stampom, inak by gate prišiel o porovnávaciu bázu. Žiadny stav,
// žiadne I/O; necitovateľné prázdne tvary a neprázdne payloady → false.
//
// review finding: PAYLOAD-LAYER vstup jediného klasifikačného core
// citation.PayloadRoleOf (test absence kandidatúry) — nie samostatná
// taxonómia; export ostáva pre gate (surface_gate.go) aj write choke point.
func IsCitableEmpty(raw []byte) bool {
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
	if !isEmptyTextShell(obj) {
		return false // nie je prázdna textová obálka (napr. flag empty=false)
	}
	if b, ok := obj["empty"].(bool); !ok || !b {
		return false // citovateľný tvar vyžaduje explicitný príznak empty=true
	}
	text, ok := obj["text"].(string)
	if !ok {
		return false
	}
	return len(normalizeTokens(text)) >= 1
}

// isEmptyTextShell — textová obálka {"text":"<blank>"} (voliteľne kľúč
// "empty"): prázdna, ak je text prázdny/whitespace-only ALEBO je príznak
// empty=true (explicitný flag má prednosť; N-3). Iné (naviac) kľúče = NIE
// textová obálka — viackľúčový JSON sa neklasifikuje ako prázdny.
func isEmptyTextShell(obj map[string]any) bool {
	if len(obj) == 0 {
		return true // {}
	}
	textRaw, hasText := obj["text"]
	if !hasText {
		return false // textová obálka musí niesť kľúč "text"
	}
	for k := range obj {
		if k != "text" && k != "empty" {
			return false
		}
	}
	if b, ok := obj["empty"].(bool); ok && b {
		return true // explicitný príznak empty=true má prednosť
	}
	text, ok := textRaw.(string)
	if !ok {
		return false // {"text":<non-string>} nie je textová obálka
	}
	return strings.TrimSpace(text) == ""
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
