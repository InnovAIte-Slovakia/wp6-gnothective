package agentloop

// Issue #333 (požiadavka 3 / AC3) — tolerančná tabuľka aliasov akcií.
//
// Model často netrafí presný názov akcie ("invoke", "call", "call_tool").
// Alias resolve beží PRED validáciou obálky (ModelAction.UnmarshalJSON), takže
// envelope schéma (envelope_schema.go) vidí iba kanonické mená a NEMENÍ sa.
//
// Striktná bezpečnosť typu: alias je výhradne substitúcia MENA akcie. Payload
// sa nepretáča, nerenamuje a nesémantizuje — `{"action":"invoke","tool":X,
// "args":…}` validuje ako tool_call, ale chýbajúce tool pole zlyhá normálne
// (repair cesta), NIE je to alias chyba.
//
// Tabuľka je UZAVRETÁ (bounded) — presne štyri kľúče. memory_write/remember/
// note NIE sú aliasy (rieši ich didaktický repair, S4 tej istej affordance
// reťaze) — neznáme mená prechádzajú nezmenené do validácie.

import (
	"encoding/json"
	"strings"
)

const (
	// actionAliasInvoke — synonymum pre tool_call ("invoke").
	actionAliasInvoke ModelAction = "invoke"
	// actionAliasCall — synonymum pre tool_call ("call").
	actionAliasCall ModelAction = "call"
	// actionAliasCallTool — synonymum pre tool_call ("call_tool").
	actionAliasCallTool ModelAction = "call_tool"
)

// actionAliasTable — kanonická bounded tabuľka alias → akcia. Legacy "tool"
// je absorbovaný tou istou cestou (actionToolLegacy), takže jeho observačné
// správanie sa nemení — pôvodný switch case bol presne tento mapping.
var actionAliasTable = map[ModelAction]ModelAction{
	actionAliasInvoke:   ActionToolCall,
	actionAliasCall:     ActionToolCall,
	actionAliasCallTool: ActionToolCall,
	actionToolLegacy:    ActionToolCall,
}

// resolveActionAlias — pure resolve alias mena na kanonickú akciu (gocognit 0:
// jediný map lookup). Vstup sa najprv normalizuje (AK1, hyphen/
// space/case fold), takže "Invoke", "invoke " aj "CALL-TOOL" trafia tabuľku.
// Kanonické aj neznáme mená vracajú hit=false (pass-through — validácia a
// repair rozhodnú; neznáma akcia si nesie PÔVODNÝ reťazec v chybe).
func resolveActionAlias(action string) (ModelAction, bool) {
	canonical, hit := actionAliasTable[ModelAction(normalizeAction(action))]
	return canonical, hit
}

// aliasActionLabel — bounded label aliasu pre metriku: normalizované alias
// meno ("invoke"/"call"/"call_tool"/"tool") len ak je v uzavretej tabuľke,
// inak "". Volá sa po probe action mena; label množina je totožná s kľúčmi
// tabuľky (kardinalita §2.8 zostáva 4).
func aliasActionLabel(action string) string {
	label := normalizeAction(action)
	if _, hit := actionAliasTable[ModelAction(label)]; !hit {
		return ""
	}
	return label
}

// aliasActionHit — pure post-hoc diskriminátor pre metrický seam (rovnaká
// kultúra ako XML/DSML diskriminátory, #332): z raw outputu vytiahne
// action meno a vráti bounded alias label, ak bol alias skutočne použitý.
// Cheapest pre-check (JSON kľúč "action") — próza a XML/DSML bez vloženej JSON
// obálky vrátia ("", false) bez parsovania.
func aliasActionHit(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, `"action"`) {
		return "", false
	}
	probe, ok := actionProbe(trimmed)
	if !ok {
		return "", false
	}
	label := aliasActionLabel(probe)
	return label, label != ""
}

// actionProbe — action meno z raw outputu: priama JSON obálka, inak extrahovaný
// kandidát (fenced blok / próza-obal / prvý top-level value) tou istou cestou
// ako parser. ("", false) keď sa action nedá prečítať.
func actionProbe(raw string) (string, bool) {
	var probe struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		cand, ok := extractJSONCandidate(raw)
		if !ok || json.Unmarshal([]byte(cand), &probe) != nil {
			return "", false
		}
	}
	if probe.Action == "" {
		return "", false
	}
	return probe.Action, true
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
