package agentloop

import (
	"encoding/json"
	"fmt"
)

// envelopeSchemaTemplate — šablóna JSON Schema (draft 2020-12) model-visible
// obálky odpovede pre structured outputs (AK-2, requirement #175). Tvar podľa #87
// spike GO verdiktu (2026-09-12, vLLM structured-outputs verified; litellm →
// vLLM+xgrammar, glm-5.3): oneOf na `action` CONST (plan|tool_call|finding|
// final_report) zrkadlí ModelResponse z protocol.go; legacy alias "tool" je zo
// schémy VYLÚČENÝ (parser ho naďalej akceptuje — defense in depth, #136);
// final_report internals permisívne (FSM compile-cost kontrola). Jedna
// kompaktná linka; %q sloty interpolujú kanonické akčné konštanty — jediný
// zdroj pravdy, žiadny map round-trip (bajty deterministické, byte-exact).
const envelopeSchemaTemplate = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","oneOf":[{"type":"object","required":["action"],"properties":{"action":{"const":%q}}},{"type":"object","required":["action","tool"],"properties":{"action":{"const":%q},"tool":{"type":"string","minLength":1},"args":{"type":"object"}}},{"type":"object","required":["action","finding"],"properties":{"action":{"const":%q},"finding":{"type":"string","minLength":1}}},{"type":"object","required":["action","final_report"],"properties":{"action":{"const":%q},"final_report":{"type":"object"}}}]}`

// envelopeSchemaJSON — raz interpolovaná schéma (deterministické bajty).
var envelopeSchemaJSON = json.RawMessage(fmt.Sprintf(envelopeSchemaTemplate, ActionPlan, ActionToolCall, ActionFinding, ActionFinalReport))

// EnvelopeSchemaJSON — JSON Schema obálky pre response_format json_schema
// (Step 4 wire: {"type":"json_schema","json_schema":{"name":...,"schema":<toto>,
// "strict":true}}). Bajty sú kompaktné a stabilné; volajúci ich NEMÁ mutovať.
func EnvelopeSchemaJSON() json.RawMessage {
	return envelopeSchemaJSON
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
