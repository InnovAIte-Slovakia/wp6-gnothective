// DSML obálka tolerance: konverzia DeepSeek DSML tool obálky
// (token ｜DSML｜ = U+FF5C okolo mena DSML) na kanonický ModelResponse
// protokol. Model deepseek-v4.1-flash emituje tool volania ako DSML do content
// kanála; XML tolerancia (#330) ich nevidí, lebo jej diskriminátory <invoke
// a <parameter sa v DSML tvare nevyskytujú — medzi '<' a menom prvku stojí
// ｜DSML｜ token (live drift má navyše medzeru za tokenom a skrátené meno
// bloku "calls").
//
// Zásady (mirror xml_tolerance.go):
//   - konverzia sa zvažuje LEN pre vstup, ktorý NIE je validný JSON a nesie
//     otváraciu DSML značku — validný JSON sa nikdy nekonvertuje;
//   - scanner je vlastný a tolerantný: DSML tagy nie sú platné XML mená
//     (plnoširoké zvislé čiary + medzera za tokenom), preto encoding/xml
//     nemôže byť použitý;
//   - prvý invoke blok je autoritatívny, ďalšie bloky sa zahadzujú (protokol
//     pripúšťa práve jednu akciu);
//   - každé zlyhanie (truncated/malformed/nevalidná obálka) → ok=false a
//     caller pokračuje PÔVODNOU error cestou (text chyby sa nemení).
package agentloop

import (
	"encoding/json"
	"strings"
)

// dsmlToken — rozpoznávací token DSML značiek (U+FF5C okolo mena DSML).
const dsmlToken = "\uFF5CDSML\uFF5C"

// dsmlBlockNames — akceptované mená bloku: kanonické tool_calls, skrátené
// calls (live drift z), toolcalls/tool/function_calls (varianty
// vLLM parsera a DeepSeek V3.2 encode slovníka).
var dsmlBlockNames = []string{"tool_calls", "calls", "toolcalls", "tool", "function_calls"}

// dsmlInvokeNames — akceptované mená invoke prvku (alternatívne "tool").
var dsmlInvokeNames = []string{"invoke", "tool"}

// dsmlEnvelopeSignature — pure predikát: vstup vyzerá ako DSML tool obálka.
// Poradie: neprázdny vstup → hard gate !json.Valid (validný JSON NIKDY
// nekonvertuje) → otváracia značka "<" + token. Samotný token v próze bez '<'
// neprejde; plain XML bez tokenu tiež nie.
func dsmlEnvelopeSignature(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || json.Valid([]byte(trimmed)) {
		return false
	}
	return strings.Contains(trimmed, "<"+dsmlToken)
}

// dsmlTagKind — druh DSML značky.
type dsmlTagKind int

const (
	// dsmlTagOpen — otváracia značka.
	dsmlTagOpen dsmlTagKind = iota
	// dsmlTagClose — zatváracia značka (</｜DSML｜ name> alebo <｜DSML｜/name>).
	dsmlTagClose
)

// dsmlTag — rozpoznaná značka: meno, atribúty a hranice vo vstupe (start =
// index '<', next = index za '>').
type dsmlTag struct {
	kind  dsmlTagKind
	name  string
	attrs map[string]string
	start int
	next  int
}

// dsmlTagStart — určí začiatok a druh značky podľa bajtov pred tokenom.
// Token bez predchádzajúceho '<' alebo '</' nie je značka (výskyt v literáli).
func dsmlTagStart(src string, at int) (int, dsmlTagKind, bool) {
	if at >= 2 && src[at-2] == '<' && src[at-1] == '/' {
		return at - 2, dsmlTagClose, true
	}
	if at >= 1 && src[at-1] == '<' {
		return at - 1, dsmlTagOpen, true
	}
	return 0, dsmlTagOpen, false
}

// dsmlClosePrefix — podpora tvaru <｜DSML｜/name>: '/' za tokenom znamená
// zatváraciu značku (kanonický tvar má '/' pred tokenom, viď dsmlTagStart).
func dsmlClosePrefix(inner string, kind dsmlTagKind) (string, dsmlTagKind) {
	if strings.HasPrefix(inner, "/") {
		return strings.TrimSpace(inner[1:]), dsmlTagClose
	}
	return inner, kind
}

// dsmlTagAt — rozpozná značku, ktorej token začína na indexe at. tagLike=false
// znamená, že token nie je súčasťou značky (literál) — volajúci ho preskočí.
// tagLike=true a ok=false znamená poškodenú (truncated) značku — volajúci
// končí fail-closed.
func dsmlTagAt(src string, at int) (dsmlTag, bool, bool) {
	start, kind, tagLike := dsmlTagStart(src, at)
	if !tagLike {
		return dsmlTag{}, false, false
	}
	rest := src[at+len(dsmlToken):]
	end := strings.IndexByte(rest, '>')
	if end < 0 {
		return dsmlTag{}, true, false
	}
	inner, kind := dsmlClosePrefix(strings.TrimSpace(rest[:end]), kind)
	name, attrs := dsmlSplitName(inner)
	if name == "" {
		return dsmlTag{}, true, false
	}
	return dsmlTag{
		kind:  kind,
		name:  name,
		attrs: dsmlAttrs(attrs),
		start: start,
		next:  at + len(dsmlToken) + end + 1,
	}, true, true
}

// isDSMLSpace — bajt medzery (medzera, tabulátor, CR, LF).
func isDSMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// dsmlSplitName — oddelí meno prvku od atribútov. Meno sa lowercasuje (vstup
// je model output, case drift je tolerovaný).
func dsmlSplitName(inner string) (string, string) {
	i := 0
	for i < len(inner) && !isDSMLSpace(inner[i]) {
		i++
	}
	return strings.ToLower(inner[:i]), strings.TrimSpace(inner[i:])
}

// dsmlAttrs — parsovanie atribútov kľúč="hodnota" (alebo 'hodnota'/bez úvodzoviek).
// Neznáme/poškodené páry sa preskakujú; parser sa vždy posúva vpred.
func dsmlAttrs(attrs string) map[string]string {
	out := make(map[string]string)
	for pos := 0; pos < len(attrs); {
		eq := strings.IndexByte(attrs[pos:], '=')
		if eq < 0 {
			break
		}
		eq += pos
		key := strings.ToLower(strings.TrimSpace(attrs[pos:eq]))
		valPos := eq + 1
		for valPos < len(attrs) && isDSMLSpace(attrs[valPos]) {
			valPos++
		}
		if valPos >= len(attrs) {
			break
		}
		end, next := dsmlAttrValue(attrs, valPos)
		if key != "" {
			out[key] = attrs[valPos+1 : end]
		}
		pos = next
	}
	return out
}

// dsmlAttrValue — hranice hodnoty atribútu od indexu valPos (úvodzovka alebo
// nekvótovaná hodnota). Vracia koniec hodnoty a index za hodnotou.
func dsmlAttrValue(attrs string, valPos int) (int, int) {
	quote := attrs[valPos]
	if quote != '"' && quote != '\'' {
		end := valPos
		for end < len(attrs) && !isDSMLSpace(attrs[end]) {
			end++
		}
		return end, end
	}
	inner := attrs[valPos+1:]
	rel := strings.IndexByte(inner, quote)
	if rel < 0 {
		return len(attrs), len(attrs)
	}
	end := valPos + 1 + rel
	return end, end + 1
}

// dsmlAttrTrue — hodnota atribútu string je "true" (case-insensitive);
// chýbajúci atribút aj "false" znamenajú JSON parsovanie tela parametra.
func dsmlAttrTrue(v string) bool {
	return strings.EqualFold(strings.TrimSpace(v), "true")
}

// dsmlParam — jeden parameter prvku: meno, telo a príznak literálu
// (string="true" → telo je raw literál, neparsuje sa ako JSON).
type dsmlParam struct {
	name     string
	body     string
	isString bool
}

// dsmlInvoke — jeden invoke blok: meno, parametre a priamy textový obsah
// (character data mimo parametrov).
type dsmlInvoke struct {
	name   string
	params []dsmlParam
	body   string
}

// dsmlDecodeState — stav scanneru (otvorený blok/invoke/parameter). Držaný
// mimo loopu, aby dekodér ostal lineárny a komplexita nízka.
type dsmlDecodeState struct {
	invokes []dsmlInvoke
	cur     *dsmlInvoke
	param   *dsmlParam
	body    strings.Builder
	inBlock bool
}

// open — otváracia značka podľa stavu: parameter v invoke, invoke v bloku, blok
// mimo bloku. Meno "tool" je blok mimo bloku a invoke vnútri bloku (dvojzmysel
// rieši stav). Neplatné poradie/norenie → false (fail-closed).
func (s *dsmlDecodeState) open(tag dsmlTag) bool {
	switch {
	case tag.name == "parameter" && s.cur != nil && s.param == nil:
		s.param = &dsmlParam{name: tag.attrs["name"], isString: dsmlAttrTrue(tag.attrs["string"])}
		s.body.Reset()
		return true
	case s.inBlock && s.cur == nil && dsmlIsInvokeName(tag.name):
		s.invokes = append(s.invokes, dsmlInvoke{name: strings.TrimSpace(tag.attrs["name"])})
		s.cur = &s.invokes[len(s.invokes)-1]
		return true
	case !s.inBlock && dsmlIsBlockName(tag.name):
		s.inBlock = true
		return true
	}
	return false
}

// closeTag — zatváracia značka: parameter (telo sa pripočíta k invoke), invoke,
// blok. Poradie rozhoduje podľa stavu (open parameter → invoke → blok).
// Neplatné poradie/norenie → false (fail-closed).
func (s *dsmlDecodeState) closeTag(tag dsmlTag) bool {
	switch {
	case tag.name == "parameter" && s.param != nil:
		s.finishParam()
		return true
	case s.cur != nil && dsmlIsInvokeName(tag.name):
		if s.param != nil {
			return false
		}
		s.cur = nil
		return true
	case s.inBlock && s.cur == nil && dsmlIsBlockName(tag.name):
		s.inBlock = false
		return true
	}
	return false
}

// finishParam — uzavretý parameter sa pripočíta k aktuálnemu invoke (telo
// trimnuté, mirror XML dekodéra).
func (s *dsmlDecodeState) finishParam() {
	s.cur.params = append(s.cur.params, dsmlParam{
		name:     s.param.name,
		body:     strings.TrimSpace(s.body.String()),
		isString: s.param.isString,
	})
	s.param = nil
}

// chars — text medzi značkami: do tela parametra, inak do priameho tela
// invoke bloku.
func (s *dsmlDecodeState) chars(text string) {
	if text == "" {
		return
	}
	if s.param != nil {
		s.body.WriteString(text)
		return
	}
	if s.cur != nil {
		s.cur.body += text
	}
}

// apply — aplikuje značku na stav podľa jej druhu.
func (s *dsmlDecodeState) apply(tag dsmlTag) bool {
	if tag.kind == dsmlTagClose {
		return s.closeTag(tag)
	}
	return s.open(tag)
}

// dsmlIsBlockName — true ak je meno akceptované meno bloku.
func dsmlIsBlockName(name string) bool {
	return dsmlNameIn(name, dsmlBlockNames)
}

// dsmlIsInvokeName — true ak je meno akceptované meno invoke prvku.
func dsmlIsInvokeName(name string) bool {
	return dsmlNameIn(name, dsmlInvokeNames)
}

// dsmlNameIn — členstvo mena v množine mien.
func dsmlNameIn(name string, set []string) bool {
	for _, candidate := range set {
		if name == candidate {
			return true
		}
	}
	return false
}

// decodeDSMLInvokes — tolerantný scanner zbiera VŠETKY invoke bloky v poradí
// dokumentu. Poškodená (truncated) značka, nevybalansovaný blok aj neplatné
// norenie → ok=false (fail-closed; truncation klasifikácia ostáva živá).
func decodeDSMLInvokes(src string) ([]dsmlInvoke, bool) {
	var st dsmlDecodeState
	prev := 0
	for i := 0; i < len(src); {
		rel := strings.Index(src[i:], dsmlToken)
		if rel < 0 {
			break
		}
		at := i + rel
		tag, tagLike, ok := dsmlTagAt(src, at)
		if !tagLike {
			i = at + len(dsmlToken)
			continue
		}
		if !ok {
			return nil, false
		}
		st.chars(src[prev:tag.start])
		if !st.apply(tag) {
			return nil, false
		}
		prev = tag.next
		i = tag.next
	}
	st.chars(src[prev:])
	if st.param != nil || st.cur != nil || st.inBlock {
		return nil, false
	}
	return st.invokes, true
}

// convertDSMLEnvelope — DSML obálka → ModelResponse. Vracia (resp, true) len
// pri plnom úspechu vrátane Validate; akýkoľvek problém → (nil, false) a caller
// pokračuje pôvodnou error cestou (žiadny nový error typ, žiadny re-wrap).
func convertDSMLEnvelope(raw string) (*ModelResponse, bool) {
	if !dsmlEnvelopeSignature(raw) {
		return nil, false
	}
	invokes, ok := decodeDSMLInvokes(strings.TrimSpace(raw))
	if !ok || len(invokes) == 0 {
		return nil, false
	}
	// Prvý invoke je autoritatívny; ďalšie bloky sa zahadzujú (mirror XML
	// cesty a protokolovej jednej-akcie).
	resp, ok := buildDSMLResponse(invokes[0])
	if !ok || resp.Validate() != nil {
		return nil, false
	}
	return resp, true
}

// buildDSMLResponse — mapovanie prvého invoke na ModelResponse (bez validácie;
// tú robí caller). Akčné slovo rezolvuje tá istá funkcia ako XML cesta
// (resolveXMLAction), takže známe akcie a neznáme mená nástrojov sedia 1:1.
func buildDSMLResponse(inv dsmlInvoke) (*ModelResponse, bool) {
	resp := &ModelResponse{Action: resolveXMLAction(inv.name)}
	switch resp.Action {
	case ActionToolCall:
		tool, args, ok := resolveDSMLToolCall(inv)
		if !ok {
			return nil, false
		}
		resp.Tool = tool
		resp.Args = args
	case ActionFinding:
		resp.Finding = resolveDSMLFinding(inv)
	case ActionFinalReport:
		report, ok := resolveDSMLFinalReport(inv)
		if !ok {
			return nil, false
		}
		resp.FinalReport = report
	}
	return resp, true
}

// resolveDSMLToolCall — mirror XML cesty: args objekt najprv (môže niesť
// "tool"), potom názov nástroja a napokon args mapa s hoistovaným "tool" kľúčom.
func resolveDSMLToolCall(inv dsmlInvoke) (string, map[string]any, bool) {
	argsObj, hasArgs := dsmlArgsObject(inv)
	tool := dsmlToolName(inv, argsObj)
	if tool == "" {
		return "", nil, false
	}
	if hasArgs {
		if v, ok := argsObj["tool"].(string); ok && strings.TrimSpace(v) == tool {
			delete(argsObj, "tool")
		}
		return tool, argsObj, true
	}
	return tool, dsmlArgsMap(inv), true
}

// dsmlToolName — prvé neprázdne: parameter "tool" → args objekt "tool" →
// parameter "name" → invoke@name, ak to nie je akčné slovo.
func dsmlToolName(inv dsmlInvoke, argsObj map[string]any) string {
	if v := dsmlParamString(inv, "tool"); v != "" {
		return v
	}
	if v, ok := argsObj["tool"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v := dsmlParamString(inv, "name"); v != "" {
		return v
	}
	if _, isAction := xmlActionFromName(inv.name); !isAction {
		return strings.TrimSpace(inv.name)
	}
	return ""
}

// dsmlArgsObject — parameter "args", ktorého telo je JSON OBJEKT a nie je
// označené string="true" (vtedy je telo literál, nie objekt).
func dsmlArgsObject(inv dsmlInvoke) (map[string]any, bool) {
	for _, p := range inv.params {
		if p.name != "args" {
			continue
		}
		if p.isString || !json.Valid([]byte(p.body)) {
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

// dsmlArgsMap — ostatné parametre ako {paramName: hodnota}; hodnota je typovaná
// podľa dsmlValue. Parametre "tool"/"name" nie sú argumenty nástroja.
func dsmlArgsMap(inv dsmlInvoke) map[string]any {
	args := make(map[string]any, len(inv.params))
	for _, p := range inv.params {
		if p.name == "" || p.name == "tool" || p.name == "name" {
			continue
		}
		args[p.name] = dsmlValue(p)
	}
	return args
}

// dsmlValue — hodnota parametra: string="true" → raw literál; inak pokus o JSON
// (number/bool/array/object) s pádom na raw literál, keď JSON neplatí.
func dsmlValue(p dsmlParam) any {
	if p.isString {
		return p.body
	}
	var v any
	if json.Unmarshal([]byte(p.body), &v) == nil {
		return v
	}
	return p.body
}

// dsmlParamString — telo prvého parametra s daným menom (trimnuté), inak "".
func dsmlParamString(inv dsmlInvoke, name string) string {
	for _, p := range inv.params {
		if p.name == name {
			return strings.TrimSpace(p.body)
		}
	}
	return ""
}

// resolveDSMLFinding — parameter "finding" → telo parametra "args" → priamy
// text invoke bloku.
func resolveDSMLFinding(inv dsmlInvoke) string {
	if v := dsmlParamString(inv, "finding"); v != "" {
		return v
	}
	if v := dsmlParamString(inv, "args"); v != "" {
		return v
	}
	return strings.TrimSpace(inv.body)
}

// resolveDSMLFinalReport — parameter, ktorého telo sa unmarshaluje na
// FinalReport; syntetizovať report z voľného textu je mimo rozsah #332.
func resolveDSMLFinalReport(inv dsmlInvoke) (*FinalReport, bool) {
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

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
