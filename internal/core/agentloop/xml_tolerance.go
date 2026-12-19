// XML obálka tolerance: konverzia Claude-style XML tool obálky
// (<tool_call><invoke name="tool_call"><parameter name="args">…</parameter>)
// na kanonický ModelResponse protokol. Model rodiny deepseek-v4.1-flash
// (structuredOutputSupport=false → response_format potlačený) dostáva JSON
// protokol len v prompte a niekedy vygeneruje XML obálku; server ju odmietol
// (ErrInvalidEnvelope "action": missing) a investigation nedobehla k verdiktu.
//
// Zásady (dizajn IMP-1 — evidence/imp1-design.md §2–§5):
//   - konverzia sa zvažuje LEN pre vstup, ktorý NIE je validný JSON a nesie
//     XML signatúru — validný JSON sa nikdy nekonvertuje;
//   - koreňový element nie je stabilný (tool_call vs tool_response), preto
//     encoding/xml token loop namiesto štruktúrovaného unmarshalu;
//   - prvý <invoke> blok je autoritatívny, ďalšie bloky sa zahadzujú;
//   - každé zlyhanie (truncated/malformed/nevalidná obálka) → ok=false a
//     caller pokračuje PÔVODNOU error cestou (text chyby sa nemení).
package agentloop

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"strings"
)

// xmlParam — jeden <parameter name="P">BODY</parameter> prvok obálky.
type xmlParam struct {
	name string
	body string
}

// xmlInvoke — jeden <invoke> blok: atribút name, parametre a priamy textový
// obsah (character data mimo parametrov).
type xmlInvoke struct {
	name   string
	params []xmlParam
	body   string
}

// xmlParamOpenTag — otváracia značka parametra (vstup sa pred porovnaním
// lowercasuje).
const xmlParamOpenTag = "<parameter"

// xmlInvokeOpenTags — otváracie prvky invoke pozorované pre túto rodinu
// modelov: root tool_call aj tool_response (research-facts drift U7),
// function_calls a antml namespace variant.
var xmlInvokeOpenTags = [...]string{
	"<tool_call", "<tool_response", "<function_calls", "<invoke", "<antml:invoke",
}

// xmlEnvelopeSignature — pure predikát: vstup vyzerá ako XML tool obálka.
// Poradie: neprázdny vstup → hard gate !json.Valid (validný JSON NIKDY
// nekonvertuje) → otvárací invoke prvok AJ <parameter (diskriminačná dvojica
// z evidence S1; samotné <html>/log prózy neprejdú).
func xmlEnvelopeSignature(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || json.Valid([]byte(trimmed)) {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.IndexByte(lower, '<') < 0 {
		return false
	}
	if !xmlHasInvokeElement(lower) {
		return false
	}
	return strings.Contains(lower, xmlParamOpenTag)
}

// xmlHasInvokeElement — true ak lowercased vstup obsahuje niektorý z otváracích
// invoke prvkov (bez ohľadu na koreňový element).
func xmlHasInvokeElement(lower string) bool {
	for _, tag := range xmlInvokeOpenTags {
		if strings.Contains(lower, tag) {
			return true
		}
	}
	return false
}

// convertXMLEnvelope — XML obálka → ModelResponse. Vracia (resp, true) len pri
// plnom úspechu vrátane Validate; akýkoľvek problém → (nil, false) a caller
// pokračuje pôvodnou error cestou (PÔVODNÁ chyba ostáva byte-identická —
// žiadny nový error typ, žiadny re-wrap).
func convertXMLEnvelope(raw string) (*ModelResponse, bool) {
	if !xmlEnvelopeSignature(raw) {
		return nil, false
	}
	invokes, err := decodeXMLInvokes(xmlEnvelopeSource(strings.TrimSpace(raw)))
	if err != nil || len(invokes) == 0 {
		return nil, false
	}
	// Prvý <invoke> je autoritatívny; ďalšie bloky sa zahadzujú (mirror AK2
	// "first object is authoritative" — protokol pripúšťa práve jednu akciu).
	inv := invokes[0]
	if resp, ok := embeddedModelResponse(inv); ok {
		return resp, true
	}
	resp, ok := buildXMLResponse(inv)
	if !ok || resp.Validate() != nil {
		return nil, false
	}
	return resp, true
}

// xmlEnvelopeSource — XML text na dekódovanie: vnútro uzavretej ohrady, ak samo
// vyhovuje signatúre (fenced XML, S2), inak celý trimmed vstup (bare XML,
// S1/S3). Koreňový element sa nevyžaduje konkrétny (tool_call vs tool_response).
func xmlEnvelopeSource(trimmed string) string {
	if inner, ok := fencedBlock(trimmed); ok {
		inner = strings.TrimSpace(inner)
		if xmlEnvelopeSignature(inner) {
			return inner
		}
	}
	return trimmed
}

// xmlDecodeState — stav token loopu pri zbere invoke blokov (práve otvorený
// invoke + práve otvorený parameter). Držaný mimo loopu, aby dekodér ostal
// lineárny a komplexita nízka (R5 helper split).
type xmlDecodeState struct {
	invokes []xmlInvoke
	cur     *xmlInvoke
	param   string
	body    strings.Builder
	inParam bool
}

// start — otvárací element: nový <invoke> alebo nový <parameter> vnútri neho.
func (s *xmlDecodeState) start(el xml.StartElement) {
	if el.Name.Local == "invoke" {
		s.invokes = append(s.invokes, xmlInvoke{name: xmlAttr(el, "name")})
		s.cur = &s.invokes[len(s.invokes)-1]
		return
	}
	if el.Name.Local == "parameter" && s.cur != nil {
		s.param = xmlAttr(el, "name")
		s.body.Reset()
		s.inParam = true
	}
}

// chars — character data: do tela parametra, inak do priameho tela invoke.
func (s *xmlDecodeState) chars(data []byte) {
	if s.cur == nil {
		return
	}
	if s.inParam {
		_, _ = s.body.Write(data)
		return
	}
	s.cur.body += string(data)
}

// end — zatvárací element: uzavretý parameter sa pripočíta k invoke bloku,
// uzavretý invoke už nie je aktuálny.
func (s *xmlDecodeState) end(local string) {
	if local == "parameter" && s.inParam && s.cur != nil {
		s.cur.params = append(s.cur.params, xmlParam{name: s.param, body: strings.TrimSpace(s.body.String())})
		s.inParam = false
		return
	}
	if local == "invoke" {
		s.cur = nil
		s.inParam = false
	}
}

// decodeXMLInvokes — token loop (encoding/xml) zbiera VŠETKY <invoke> bloky v
// poradí dokumentu. Strict dekódovanie: nevybalansovaný (truncated) alebo inak
// malformed XML → error (fail-closed; truncation klasifikácia ostáva živá).
// encoding/xml nerozbaľuje externé entity — žiadna XXE plocha (vstup je model
// output, nikdy sa nere-serializuje do súboru).
func decodeXMLInvokes(src string) ([]xmlInvoke, error) {
	dec := xml.NewDecoder(strings.NewReader(src))
	var st xmlDecodeState
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return st.invokes, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			st.start(t)
		case xml.CharData:
			st.chars(t)
		case xml.EndElement:
			st.end(t.Name.Local)
		}
	}
}

// xmlAttr — hodnota atribútu podľa lokálneho mena (napr. "name"), inak "".
func xmlAttr(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Local == name {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

// embeddedModelResponse — C3: parameter s telom, ktoré je samo kompletná a
// VALIDNÁ JSON obálka, sa vráti verbatim (model zabalil správny JSON do XML).
func embeddedModelResponse(inv xmlInvoke) (*ModelResponse, bool) {
	for _, p := range inv.params {
		if !json.Valid([]byte(p.body)) {
			continue
		}
		var resp ModelResponse
		if json.Unmarshal([]byte(p.body), &resp) != nil {
			continue
		}
		if resp.Validate() != nil {
			continue
		}
		return &resp, true
	}
	return nil, false
}

// buildXMLResponse — C4–C8: mapovanie prvého invoke na ModelResponse (bez
// validácie; tú robí caller = C9).
func buildXMLResponse(inv xmlInvoke) (*ModelResponse, bool) {
	resp := &ModelResponse{Action: resolveXMLAction(inv.name)}
	switch resp.Action {
	case ActionToolCall:
		tool, args, ok := resolveXMLToolCall(inv)
		if !ok {
			return nil, false
		}
		resp.Tool = tool
		resp.Args = args
	case ActionFinding:
		resp.Finding = resolveXMLFinding(inv)
	case ActionFinalReport:
		report, ok := resolveXMLFinalReport(inv)
		if !ok {
			return nil, false
		}
		resp.FinalReport = report
	}
	return resp, true
}

// resolveXMLAction — C4: akcia z invoke@name; neznáme meno je meno nástroja
// (S4) → tool_call.
func resolveXMLAction(name string) ModelAction {
	if action, ok := xmlActionFromName(name); ok {
		return action
	}
	return ActionToolCall
}

// xmlActionFromName — akčné slovo podľa normalizovaného invoke@name (legacy
// "tool" → tool_call; converter legacy literál nikdy neemituje).
func xmlActionFromName(name string) (ModelAction, bool) {
	switch normalizeAction(name) {
	case "plan":
		return ActionPlan, true
	case "tool_call", "tool":
		return ActionToolCall, true
	case "finding":
		return ActionFinding, true
	case "final_report":
		return ActionFinalReport, true
	}
	return "", false
}

// resolveXMLToolCall — C5+C6 pre tool_call: args objekt najprv (môže niesť
// "tool"), potom tool a napokon args mapa s hoistovaným "tool" kľúčom.
func resolveXMLToolCall(inv xmlInvoke) (string, map[string]any, bool) {
	argsObj, _ := xmlArgsObject(inv)
	tool := resolveXMLTool(inv, argsObj)
	if tool == "" {
		return "", nil, false
	}
	return tool, xmlArgsMap(inv, argsObj, tool), true
}

// xmlArgsObject — C6(a): telo <parameter name="args">, ak je JSON OBJEKT.
func xmlArgsObject(inv xmlInvoke) (map[string]any, bool) {
	for _, p := range inv.params {
		if p.name != "args" {
			continue
		}
		if !json.Valid([]byte(p.body)) {
			return nil, false
		}
		var obj map[string]any
		if json.Unmarshal([]byte(p.body), &obj) != nil {
			return nil, false
		}
		return obj, true
	}
	return nil, false
}

// resolveXMLTool — C5, prvé neprázdne: parameter "tool" → args objekt "tool" →
// parameter "name" → invoke@name, ak to nie je akčné slovo.
func resolveXMLTool(inv xmlInvoke, argsObj map[string]any) string {
	if v := xmlParamValue(inv, "tool"); v != "" {
		return v
	}
	if v, ok := argsObj["tool"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v := xmlParamValue(inv, "name"); v != "" {
		return v
	}
	if _, isAction := xmlActionFromName(inv.name); !isAction {
		return strings.TrimSpace(inv.name)
	}
	return ""
}

// xmlArgsMap — C6: (a) args objekt bez "tool" kľúča, ak duplikuje rezolvovaný
// tool (R2 — keď tool prišiel odtiaľ, kľúč sa odstráni; inak args ostávajú
// verbatim), inak (b) ostatné parametre ako {paramName: body}, inak (c) prázdna
// mapa. Parametre "tool"/"name" nie sú argumenty nástroja.
func xmlArgsMap(inv xmlInvoke, argsObj map[string]any, tool string) map[string]any {
	if argsObj != nil {
		if v, ok := argsObj["tool"].(string); ok && strings.TrimSpace(v) == tool {
			delete(argsObj, "tool")
		}
		return argsObj
	}
	args := make(map[string]any, len(inv.params))
	for _, p := range inv.params {
		if p.name == "" || p.name == "tool" || p.name == "name" {
			continue
		}
		args[p.name] = p.body
	}
	return args
}

// resolveXMLFinding — C7: parameter "finding" → telo args parametra → priamy
// text invoke bloku.
func resolveXMLFinding(inv xmlInvoke) string {
	if v := xmlParamValue(inv, "finding"); v != "" {
		return v
	}
	if v := xmlParamValue(inv, "args"); v != "" {
		return v
	}
	return strings.TrimSpace(inv.body)
}

// resolveXMLFinalReport — C8: parameter, ktorého telo sa unmarshaluje na
// FinalReport; syntetizovať report z voľného textu je mimo rozsah #330 (C9
// aj tak vyžaduje neprázdny root_cause.statement).
func resolveXMLFinalReport(inv xmlInvoke) (*FinalReport, bool) {
	for _, p := range inv.params {
		if !json.Valid([]byte(p.body)) {
			continue
		}
		var report FinalReport
		if json.Unmarshal([]byte(p.body), &report) != nil {
			continue
		}
		return &report, true
	}
	return nil, false
}

// xmlParamValue — telo prvého parametra s daným menom (už trimnuté), inak "".
func xmlParamValue(inv xmlInvoke, name string) string {
	for _, p := range inv.params {
		if p.name == name {
			return p.body
		}
	}
	return ""
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
