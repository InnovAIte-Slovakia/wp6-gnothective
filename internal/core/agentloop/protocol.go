// JSON protokol agentovej slučky (requirement F-304:100–102
// §2.3:229–241, §2.4:269–287). Nie je to natívne function calling —
// model vracia JSON objekt s akciou a orchestrátor (slučka) ju vykoná.
//
// Kanonický enum akcií: plan | tool_call | finding | final_report
// F-304). Parser je toleratný: pred validáciou resolvuje bounded aliasy akcie
// (invoke|call|call_tool|tool → tool_call, action_aliases.go
// "tool" je legacy spätná kompatibilita so staršími modelovými outputmi,
// zdokumentovaná v BuildSystemPrompt). Substitúcia je LEN meno akcie — payload
// sa nemení. Neznáma akcia = nevalidná obálka (repair, nie hard-fail).
package agentloop

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// ModelAction — akcia v modelovej odpovedi. Kanonické hodnoty sú konštanty
// nižšie; "tool" je tolerovaný legacy alias pre tool_call.
type ModelAction string

const (
	// ActionPlan — model si plánuje ďalší krok (bez vedľajšej akcie).
	ActionPlan ModelAction = "plan"
	// ActionToolCall — model žiada vykonať read-only nástroj (orchestrátor).
	ActionToolCall ModelAction = "tool_call"
	// ActionFinding — model zaznamenáva čiastočné zistenie (hypotéza/dôkaz).
	ActionFinding ModelAction = "finding"
	// ActionFinalReport — model ukončuje vyšetrovanie finálnym reportom.
	ActionFinalReport ModelAction = "final_report"
	// actionToolLegacy — legacy alias "tool"; parser mapne na ActionToolCall.
	actionToolLegacy ModelAction = "tool"
)

// ValidActions — kanonické akcie (bez legacy aliasu) pre testy/dokumentáciu.
func ValidActions() []ModelAction {
	return []ModelAction{ActionPlan, ActionToolCall, ActionFinding, ActionFinalReport}
}

// normalizeAction — normalizuje akčný reťazec pred enum-matchom (AK1, issue
// #136): nahradí hyphény medzerami, oreže okrajový whitespace, rozdelí na slová
// (behY whitespace sa zlučujú), zlowercasuje a spojí "_". Tým "tool call",
// "tool-call", "TOOL CALL" → "tool_call"; " tool_call " → "tool_call". Samotné
// mapovanie legacy "tool"→tool_call zostáva v switchi (UnmarshalJSON) — helper
// NEnormalizuje "tool" na "tool_call", len kanonizuje tvar reťazca.
func normalizeAction(s string) string {
	replaced := strings.ReplaceAll(s, "-", " ")
	fields := strings.Fields(replaced) // oreže okraje + zlučuje whitespace behy
	for i := range fields {
		fields[i] = strings.ToLower(fields[i])
	}
	return strings.Join(fields, "_")
}

// UnmarshalJSON — parsovanie akcie s toleranciou aliasov (invoke|call|
// call_tool|tool → tool_call, action_aliases.go) a AK1
// normalizáciou tvaru. Alias resolve beží PRED validáciou obálky
// a je to výhradne substitúcia mena — payload sa nemení. Neznáma hodnota
// vráti ErrInvalidEnvelope s PÔVODNÝM (nenormalizovaným) reťazcom v Detail —
// aby repair videl, čo model skutočne poslal.
func (a *ModelAction) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return &ErrInvalidEnvelope{Field: "action", Detail: "not a JSON string"}
	}
	// (AC3): alias resolve pred enum-matchom (kanonická tabuľka).
	if canonical, hit := resolveActionAlias(s); hit {
		*a = canonical
		return nil
	}
	switch ModelAction(normalizeAction(s)) {
	case ActionPlan, ActionToolCall, ActionFinding, ActionFinalReport:
		*a = ModelAction(normalizeAction(s))
	default:
		return &ErrInvalidEnvelope{Field: "action", Detail: fmt.Sprintf("unknown action %q", s)}
	}
	return nil
}

// ModelResponse — jedna odpoveď modelu v slučke. Presne jedno z polí podľa
// akcie je významové (tool+args pre tool_call, finding pre finding,
// final_report pre final_report; plan je prázdne).
type ModelResponse struct {
	Action ModelAction `json:"action"`
	// Tool — názov nástroja (tool_call). Dedičský alias "tool".
	Tool string `json:"tool,omitempty"`
	// Args — argumenty nástroja ako JSON objekt (tool_call, refetch).
	Args map[string]any `json:"args,omitempty"`
	// Finding — text zistenia (finding).
	Finding string `json:"finding,omitempty"`
	// FinalReport — finálny report (final_report), schéma §2.4.
	FinalReport *FinalReport `json:"final_report,omitempty"`
}

// Validate — overí povinné polia podľa akcie. Vracia ErrInvalidEnvelope pri
// porušení (tool_call bez tool, finding bez textu, final_report bez
// root_cause.statement). Neznáma akcia je tiež nevalidná.
func (r *ModelResponse) Validate() error {
	switch r.Action {
	case "":
		return &ErrInvalidEnvelope{Field: "action", Detail: "missing"}
	case ActionPlan:
		return nil
	case ActionToolCall:
		if strings.TrimSpace(r.Tool) == "" {
			return &ErrInvalidEnvelope{Field: "tool", Detail: "tool_call requires non-empty tool"}
		}
		return nil
	case ActionFinding:
		if strings.TrimSpace(r.Finding) == "" {
			return &ErrInvalidEnvelope{Field: "finding", Detail: "finding requires non-empty text"}
		}
		return nil
	case ActionFinalReport:
		if r.FinalReport == nil || strings.TrimSpace(r.FinalReport.RootCause.Statement) == "" {
			return &ErrInvalidEnvelope{Field: "root_cause.statement", Detail: "final_report requires non-empty statement"}
		}
		return nil
	default:
		return &ErrInvalidEnvelope{Field: "action", Detail: fmt.Sprintf("unknown action %q", string(r.Action))}
	}
}

// parseModelResponse — parsuje surový JSON modelu a validuje obálku. Chyba
// (malformed JSON alebo nevalidná obálka) signalizuje callerovi repair.
//
// Tenký wrapper nad parseModelResponseExt: zahadzuje príznak extrakcie aj počet
// zahodených objektov pre callery, ktoré ich nelogujú. Behavior-preserving voči
// pôvodnému raw parsovaniu.
func parseModelResponse(raw string) (*ModelResponse, error) {
	resp, _, _, err := parseModelResponseExt(raw)
	return resp, err
}

// parseModelResponseExt — tolerantné parsovanie modelovej odpovede (F3/AK3,
// AK2). Vracia príznak `extracted` (caller loguje ako
// `protocol_extraction_used=true`) a počet `discarded` ďalších zahodených
// top-level JSON objektov (caller loguje ako `extra_objects_discarded=N`).
//
// Poradie (AK3 — KRITICKÉ): najprv raw json.Unmarshal; pri zlyhaní AK2 (issue
// #136) skúsi PRVÝ kompletný objekt — ak je kompletný a validný, vstup NIE je
// truncation (truncation gate sa vzťahuje IBA na prvý objekt) a extrahuje sa.
// Inak ostáva pôvodná AK3 logika: extrakcia sa spustí LEN ak vstup NEVYZERÁ na
// truncation (balanced braces + žiadne "unexpected end of JSON input").
// Nevybalansovaný JEDNOOBJEKTOVÝ vstup → vráti sa PÔVODNÁ chyba, aby truncation
// klasifikácia downstream (S3/F1 eskalácia) nebola maskovaná.
//
// Extrakcia (v poradí): ohradený blok ```json … ``` / ``` … ```, potom
// próza-obal (prvý `{` … posledný `}` vnútri ohrady), potom prvý kompletný
// top-level JSON value (konkatenované JSONy, "invalid character '{' after
// top-level value" — berie sa IBA prvý objekt, objekty sa nemergujú).
func parseModelResponseExt(raw string) (*ModelResponse, bool, int, error) {
	trimmed := strings.TrimSpace(raw)
	var resp ModelResponse
	err := json.Unmarshal([]byte(trimmed), &resp)
	if err == nil {
		return validatedResponse(&resp)
	}
	// XML obálka (#330): tolerance — konverzia len pre vstup, ktorý NIE je
	// validný JSON a nesie XML signatúru; zlyhanie prepadne na AK2 bez zmeny.
	if xmlResp, ok := convertXMLEnvelope(trimmed); ok {
		return xmlResp, false, 0, nil
	}
	// DSML obálka (#332): DeepSeek emituje tool volania s ｜DSML｜ tokenom
	// (U+FF5C) do content kanála — XML diskriminátory <invoke/<parameter sa
	// v tomto tvare nevyskytujú, preto vlastný token-keyed predikát; zlyhanie
	// prepadne na AK2 bez zmeny (fail-closed, rovnaká cesta ako XML-truncated).
	if dsmlResp, ok := convertDSMLEnvelope(trimmed); ok {
		return dsmlResp, false, 0, nil
	}
	// AK2: ak je PRVÝ top-level objekt kompletný a validný, vstup
	// NIE je truncation — extrahuj prvý objekt a zaháď zvyšné (discarded).
	// handled=true znamená, že AK2 vstup spracoval (úspech AJ nevalidná-obálka
	// prvého objektu sa surface-uje); handled=false → pôvodná cesta nižšie.
	if resp, extracted, discarded, aerr, handled := parseFirstObjectAK2(trimmed); handled {
		return resp, extracted, discarded, aerr
	}
	// Pôvodná AK3 cesta (genuine single-object truncation + extrakcia).
	// Truncation gate: nevybalansované alebo "unexpected end" → ŽIADNA extrakcia.
	if truncatedInput(trimmed, err) {
		return nil, false, 0, invalidJSONEnvelope(err)
	}
	if extracted, verr, ok := parseExtractedCandidate(trimmed); ok {
		if verr != nil {
			return nil, false, 0, verr
		}
		return extracted, true, 0, nil
	}
	// S1 (#166): extrakcia nenašla ŽIADNY JSON kandidát (a truncation gate
	// vyššie neexpiroval) → čistý free-text; ErrFreeTextResponse nesie signál
	// pre konverzný re-prompt (parseWithRepair), inak správa identická s
	// pôvodnou ErrInvalidEnvelope cestou.
	if isFreeText(trimmed) {
		return nil, false, 0, &ErrFreeTextResponse{Err: invalidJSONEnvelope(err)}
	}
	// Extrakcia zlyhala → pôvodná chyba (truncation klasifikácia ostáva).
	return nil, false, 0, invalidJSONEnvelope(err)
}

// parseFirstObjectAK2 — AK2: ak je PRVÝ top-level JSON objekt
// kompletný (json.Decoder ho prečíta celý) a syntakticky validný (json.Valid),
// vstup NIE je truncation bez ohľadu na to, čo nasleduje za ním. Vráti extrahovaný
// prvý objekt + počet zahodených ďalších objektov (extra_objects_discarded) +
// result-error + handled=true. handled=false (caller pokračuje pôvodnou
// truncation/extrakcia cestou, žiadna regresia) v dvoch prípadoch: (a) prvý
// objekt nie je kompletný (genuine single-object truncation); (b) prvý objekt je
// síce kompletný JSON, ale NEdá sa naparsovať na obálku (type-error / syntaktická
// chyba v prvom objekte) — taká chyba sa MUSÍ surface-ovať pôvodnou cestou, nie
// maskovať ako multi-JSON rescue. handled=true AJ s nevalidnou obálkou prvého
// objektu: result-error = jej ErrInvalidEnvelope (surface-uje sa, nie stráca).
func parseFirstObjectAK2(trimmed string) (*ModelResponse, bool, int, error, bool) {
	cand, ok := firstJSONValue(trimmed)
	if !ok || !json.Valid([]byte(cand)) {
		return nil, false, 0, nil, false
	}
	extracted, verr, parsedOK := parseExtractedCandidate(trimmed)
	if !parsedOK {
		// Prvý objekt je kompletný JSON, ale nie je to platná obálka (type-error
		// v prvom objekte) → NIE je to multi-JSON truncation; pôvodná cesta chybu
		// surface-uje (behavior-preserving, žiadna regresia type-error cesty).
		return nil, false, 0, nil, false
	}
	// Prvý objekt sa extrahoval a naparsoval (AK2): spočítaj zahodené
	// ďalšie objekty a surface-uj výsledok (verr aj úspech) namiesto truncation.
	discarded := countExtraJSONValues(trimmed)
	if verr != nil {
		return nil, false, discarded, verr, true
	}
	return extracted, true, discarded, nil, true
}

// countExtraJSONValues — počet ďalších top-level JSON values za prvým objektom
// (AK2). Prvý value sa preskočí (autoritatívny objekt); každý ďalší
// KOMPLETNÝ value sa pripočíta; ak po poslednom kompletnom value ostane ne-
// whitespace obsah (truncovaný/garbage chvost), pripočíta sa ako 1 zahodený
// objekt. Prvý objekt je autoritatívny, zvyšok sa zahadzuje (nekonečný tail ani
// garbage NEmôže zablokovať prvý objekt).
func countExtraJSONValues(raw string) int {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		return 0 // ani prvý value nie je kompletný (caller už overil)
	}
	rest := strings.TrimSpace(raw[dec.InputOffset():])
	count := 0
	for rest != "" {
		nd := json.NewDecoder(strings.NewReader(rest))
		nd.UseNumber()
		if err := nd.Decode(&v); err != nil {
			return count + 1 // truncovaný/garbage chvost = 1 zahodený objekt
		}
		count++
		rest = strings.TrimSpace(rest[nd.InputOffset():])
	}
	return count
}

// truncatedInput — truncation gate (AK3): vstup vyzerá odrezaný (nevybalansované
// zátvorky alebo json chyba "unexpected end of JSON input"). Pri true sa extrakcia
// NEspúšťa, aby truncation klasifikácia downstream (S3/F1) ostala živá.
func truncatedInput(trimmed string, err error) bool {
	return unbalancedJSON(trimmed) || strings.Contains(err.Error(), "unexpected end of JSON input")
}

// invalidJSONEnvelope — zabalí pôvodnú json chybu do ErrInvalidEnvelope (repair
// trigger). Zachováva pôvodný error text pre downstream klasifikáciu. Typovaný
// návrat (*ErrInvalidEnvelope) — ErrFreeTextResponse nesie pointer priamo.
func invalidJSONEnvelope(err error) *ErrInvalidEnvelope {
	return &ErrInvalidEnvelope{Field: "action", Detail: "invalid JSON: " + err.Error()}
}

// ErrFreeTextResponse — S1 (#166): model odpovedal čistým free-textom (prose)
// namiesto JSON action obálky — json.Unmarshal zlyhal, vstup NIE je truncation
// (truncation gate ho nezachytil) a extrakcia nenašla ŽIADNY extrahovateľný
// JSON kandidát (fenced blok / balanced próza-obal / prvý top-level value).
//
// Wrapuje ErrInvalidEnvelope: repair-trigger semantics ostávajú (errors.As na
// *ErrInvalidEnvelope = true, text správy identický), ale vlastný typ nesie
// signál pre konverzný re-prompt v parseWithRepair (runConversionTurn namiesto
// klasického repair turnu — prose nemá JSON detail na opravu).
type ErrFreeTextResponse struct {
	// Err — pôvodná invalid-envelope chyba (Field "action" + pôvodný JSON text).
	Err *ErrInvalidEnvelope
}

// Error — deleguje text na ErrInvalidEnvelope (message-kompatibilné s pôvodnou
// fallthrough cestou: žiadny downstream log ani test nemení text).
func (e *ErrFreeTextResponse) Error() string { return e.Err.Error() }

// Unwrap — errors.As/errors.Is reťaz na ErrInvalidEnvelope ostáva živý.
func (e *ErrFreeTextResponse) Unwrap() error { return e.Err }

// StallReason — free-text = protocol_error (rovnaká klasifikácia ako
// ErrInvalidEnvelope; StallReasoner seam v investigate funguje aj cez Unwrap,
// explicitná metóda je priama a zrkadlí ErrInvalidEnvelope).
func (e *ErrFreeTextResponse) StallReason() investigate.StallReason {
	return e.Err.StallReason()
}

// isFreeText — S1 (#166) klasifikácia: extrakcia (extractJSONCandidate)
// nenašla žiadny JSON kandidát. Volané z parseModelResponseExt vo fallthrough,
// kde už truncation gate prešiel (unbalanced vstup sem NEDOJDE) — takže
// "žiadny kandidát" = čistý free-text (prose). Druhé volanie
// extractJSONCandidate je pure a lineárne; fallthrough potrebuje rozlíšenie
// "žiadny kandidát" vs "kandidát sa nenaparsoval", ktoré 3-hodnotová signature
// parseExtractedCandidate nenesie.
func isFreeText(trimmed string) bool {
	_, ok := extractJSONCandidate(trimmed)
	return !ok
}

// validatedResponse — validuje obálku raw vstupu (extracted=false, discarded=0
// vždy: raw cesta nikdy neoznačuje extrakciu ani zahodené objekty). Nevalidná
// obálka → (nil, false, 0, verr).
func validatedResponse(resp *ModelResponse) (*ModelResponse, bool, int, error) {
	if verr := resp.Validate(); verr != nil {
		return nil, false, 0, verr
	}
	return resp, false, 0, nil
}

// parseExtractedCandidate — extrahuje kandidáta a pokúsi sa ho naparsovať.
// Vracia (resp, nil, true) pri úspechu; (nil, verr, true) ak sa kandidát
// naparsoval, ale obálka je nevalidná (validácia MUSÍ byť surface-ovaná —
// pôvodná semantics: extrahovaný nevalidný JSON vracia verr, nie raw error);
// (nil, nil, false) ak žiadny kandidát / kandidát sa nenaparsoval → caller
// spadne späť na pôvodnú json chybu.
func parseExtractedCandidate(trimmed string) (*ModelResponse, error, bool) {
	cand, ok := extractJSONCandidate(trimmed)
	if !ok {
		return nil, nil, false
	}
	var extracted ModelResponse
	if err := json.Unmarshal([]byte(cand), &extracted); err != nil {
		return nil, nil, false
	}
	verr := extracted.Validate()
	if verr != nil {
		return nil, verr, true
	}
	return &extracted, nil, true
}

// unbalancedJSON — pure predikát: true ak má reťazec nevybalansované zátvorky
// {}/[]. Zátvorky vnútri JSON stringov (vrátane escapovaných \" ) sa ignorujú.
// Heuristika truncation: odrezaný JSON má typicky viac otváracích ako zatváracích.
func unbalancedJSON(s string) bool {
	var depth int
	var inString, escaped bool
	for _, r := range s {
		if inString {
			switch {
			case escaped:
				escaped = false
			case r == '\\':
				escaped = true
			case r == '"':
				inString = false
			}
			continue
		}
		switch r {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth < 0 {
				return true
			}
		}
	}
	return depth != 0
}

// extractJSONCandidate — pure extrakčná funkcia (testovateľná bez logu). Vracia
// kandidátsky JSON substring + true, alebo ("", false) ak sa nič extrahovať nedá.
// Volá sa LEN keď vstup nie je klasifikovaný ako truncation (viď parseModelResponseExt).
//
// Poradie: ohradený blok → próza vnútri ohrady → prvý top-level JSON value.
func extractJSONCandidate(raw string) (string, bool) {
	// 1) Fenced blok: ```json … ``` alebo generický ``` … ```.
	if inner, ok := fencedBlock(raw); ok {
		inner = strings.TrimSpace(inner)
		if cand, ok := proseBraceWindow(inner); ok {
			return cand, true
		}
		if json.Valid([]byte(inner)) {
			return inner, true
		}
	}
	// 2) Próza-obalený JSON: prvý `{` … posledný `}` (balanced).
	if cand, ok := proseBraceWindow(raw); ok {
		return cand, true
	}
	// 3) Konkatenované JSONy: prvý kompletný top-level value.
	if cand, ok := firstJSONValue(raw); ok {
		return cand, true
	}
	return "", false
}

// fencedBlock — extrahuje obsah prvého ohradeného bloku (```json / ``` / ~~~).
// Vracia vnútro ohrady + true. Neuzavretá ohrada (truncated) → ("", false).
func fencedBlock(raw string) (string, bool) {
	i := strings.Index(raw, "```")
	if i < 0 {
		return "", false
	}
	rest := raw[i+3:]
	// Preskoč jazykový tag na prvom riadku (napr. "json").
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	} else {
		return "", false // otvorená ohrada bez nového riadku = neuzavretá
	}
	j := strings.Index(rest, "```")
	if j < 0 {
		return "", false // neuzavretá ohrada (truncated) → žiadna extrakcia
	}
	return rest[:j], true
}

// proseBraceWindow — extrahuje prvý `{` … posledný `}` substring. Vracia ho len
// ak je vnútro brace-balanced a tvorí JEDEN kompletný JSON value (inak
// ("", false) → truncation gate / firstJSONValue fallback ostáva platný).
// Konkatenované objekty (dva top-level values) sú brace-balanced, ale json.Valid
// ich odmietne → fallback na prvý value.
func proseBraceWindow(s string) (string, bool) {
	first := strings.IndexByte(s, '{')
	last := strings.LastIndexByte(s, '}')
	if first < 0 || last < 0 || last < first {
		return "", false
	}
	cand := s[first : last+1]
	if unbalancedJSON(cand) || !json.Valid([]byte(cand)) {
		return "", false
	}
	return cand, true
}

// firstJSONValue — prvý kompletný top-level JSON value z konkatenovaného vstupu
// ("invalid character '{' after top-level value"). Používa json.Decoder (číta
// presne jeden value); objekty sa NEMERGujú — semantics vedúceho call site.
func firstJSONValue(raw string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil || len(v) == 0 {
		return "", false
	}
	return string(v), true
}

// RootCause status hodnoty (§2.4:269–287). Validácia je mäkká: neznáma
// hodnota sa warn-loguje a normalizuje na UNRESOLVED (nie hard-fail final_report).
const (
	StatusProven        = "PROVEN"
	StatusEliminatedAll = "ELIMINATED_ALL"
	StatusUnresolved    = "UNRESOLVED"
	// StatusUnproven — Q8 (C10): ≥2 survivori s podloženými
	// citáciami = cenný nález, nie neúspech a nie dôkaz: gnothective nevie
	// rozhodnúť, ktorá hypotéza platí (hlbší prieskum = #208). Mimo
	// justified_unresolved menovateľa (M4 meranie).
	StatusUnproven = "UNPROVEN"
	// StatusPotentialCandidate — review finding: práve jeden SUPPORT
	// držiteľ s nevyvráteným rivalom (rival bez COUNTER/ABSENCE_STRONG) —
	// rozpoznaný kandidát, ktorý si vyžaduje kontrastné/enumeratívne dôkazy
	// (FinalReport.PotentialRivals). Vyšší rank ako UNPROVEN (3 vs 2), ale
	// NIE je to PROVEN: záver nesie práve jedna podložená hypotéza a aspoň
	// jeden rival ostáva nevyvrátený.
	StatusPotentialCandidate = "POTENTIAL_CANDIDATE"
)

// StatusActive — status hypotézy, ktorá prežila (survivor; vstup Q7
// single-survivor, #204). NIE je to root_cause status — patrí množine
// hypothesis.status (migrácia 000034, review finding #209). Jediný zdroj literálu
// (S1192: nikde sa "ACTIVE" nepíše ručne).
const StatusActive = "ACTIVE"

// StatusRejectedClaim — claim zamietnutý citation gate, NIE hypotéza
// (N5/N8, review finding #209): žije vo FinalReport.RejectedClaims a v E-06
// s týmto statusom (migrácia 000034), mimo survivors (Q7 #204) a mimo
// hypotheses[]. Jediný zdroj literálu.
const StatusRejectedClaim = "REJECTED_CLAIM"

// StatusAbandoned — hypotéza, ktorá ostala ACTIVE (survivor) po uzavretí
// investigácie (review finding nález 7, migrácia 000040): close hook ju
// prepíše na ABANDONED s reason textom, aby ACTIVE neznamenalo "ešte sa
// rozhoduje" aj po closed. NIE je to root_cause status — patrí množine
// hypothesis.status (CHECK hypothesis_status_check). Jediný zdroj literálu
// (S1192: nikde sa "ABANDONED" nepíše ručne). report.json snapshot sa
// nemutuje — zdroj pravdy o stave je tabuľka hypothesis.
const StatusAbandoned = "ABANDONED"

// ReasonProvenWithoutCitations — RootCause.EliminationReason hodnota pre
// deterministický engine downgrade PROVEN → UNRESOLVED: model vydal
// PROVEN záver bez jedinej citácie (root_cause.evidence_ids aj claims[].evidence_ids
// prázdne). Assembly-level → quorum (runQuorumVerifier trigger na PROVEN) sa
// nemôže obísť probabilistickým LLM verdiktom.
const ReasonProvenWithoutCitations = "proven_without_citations"

// ReasonPhantomEvidenceIDs — Hypothesis.EliminationReason hodnota pre
// deterministický claim downgrade (L2): claim citoval IBA evidence
// IDs, ktoré nie sú v množine behu známych ID (run accumulátor ∪ model-cited
// root_cause ids), t.j. phantómové ID ("E1"–"E7" v prípade 117002c0). Claim sa
// demuje na hypothesis s týmto dôvodom; WARN phantom_claims_downgraded.
const ReasonPhantomEvidenceIDs = "phantom_evidence_ids"

// DegradedKind* — review finding (#218 nález 8/D2): bounded enum významu
// FinalReport.Degraded. Additívny diskriminátor, NIE rename: report
// `quorum_degraded` SQL stĺpec ostáva bool, `degraded` JSON kľúč ostáva bool;
// `degraded_kind` len rozlíši, PREČO je degraded=true. Agentloop-lokálne
// konštanty (D5: agentloop nesmie importovať store/citation) — jediný zdroj
// literálov pre writer sites aj reportgen schému.
const (
	// DegradedKindQuorumChainCollision — producent ∈ verify reťaz (requirement
	// sub-agent requirement lead-level kolízia): verifier by bežal na modeli
	// producenta, kvórum degraduje na citation-gate-only.
	DegradedKindQuorumChainCollision = "quorum_chain_collision"
	// DegradedKindVerifierUnsupportedRejection — A4 bunka (3): verifier
	// rejected bez citation_failures (objection bez vlastného evidence_id) →
	// PROVEN zostáva, claimy idú review cestou.
	DegradedKindVerifierUnsupportedRejection = "verifier_unsupported_rejection"
	// DegradedKindVerifierDegraded — A4 bunky (4)/(6): citation_failures bez
	// unknown_evidence → UnverifiedClaims=true, review cesta.
	DegradedKindVerifierDegraded = "verifier_degraded"
	// DegradedKindVerifierFailed — verifier neprebehol (budget/token/
	// transport/parse): verdict NULL, žiadne kvórum rozhodnutie.
	DegradedKindVerifierFailed = "verifier_failed"
	// DegradedKindBudgetExhausted — never-empty syntetizovaný report po
	// budget/turn/wall exhauste (quorum sa nestihlo).
	DegradedKindBudgetExhausted = "budget_exhausted"
)

// VerifierVerdictDegraded — review finding: verejná hodnota verifier
// verdiktu "degraded" (A4 bunka (4) tabuľky pravdy). Sink ju potrebuje na
// gate druhého recompute — jediný zdroj literálu (privátny alias v quorum.go).
const VerifierVerdictDegraded = "degraded"

// TrippedCap* — review finding (AK-4): bounded slovník BudgetAttribution.
// TrippedCap menuje, ktorý z DVOCH shared capov vyčerpal beh; wall a per-agent
// step limity majú vlastný stall_reason a cap atribúciu nemajú.
const (
	TrippedCapToolCalls = "tool_calls"
	TrippedCapTokens    = "tokens"
)

// BudgetAttribution — review finding (AK-4): štruktúrovaná atribúcia
// vyčerpaného shared capu v report.json (budget_attribution). Plní ju
// VÝHRADNE agentloop.synthesizeReport pri budget_tokens/budget_calls stalte
// (iné cesty kľúč nenesú — omitempty). TokensRejected/ResponsesRejected
// merajú overshoot: odpovede, ktoré poskytovateľ už naúčtoval, ale pool ich
// odmietol (bod 3). Poznámka: tokens_used/tokens_max ukazujú
// KREDITOVANÝ pool (Tokens), nie overshoot — ten je v tokens_rejected.
type BudgetAttribution struct {
	// TrippedCap — "tool_calls" | "tokens" (konštanty TrippedCap*).
	TrippedCap string `json:"tripped_cap"`
	// ToolCalls — vyčerpaný/limitný stav shared call poolu.
	ToolCallsUsed int `json:"tool_calls_used"`
	ToolCallsMax  int `json:"tool_calls_max"`
	// Tokens — kreditovaná spotreba a cap TokenTotal.
	TokensUsed int `json:"tokens_used"`
	TokensMax  int `json:"tokens_max"`
	// TokensRejected/ResponsesRejected — zamietnuté (už naúčtované) odpovede.
	TokensRejected    int64 `json:"tokens_rejected"`
	ResponsesRejected int   `json:"responses_rejected"`
	// StallReason — taxonomický dôvod (budget_calls | budget_tokens).
	StallReason string `json:"stall_reason"`
}

// normalizeRootCauseStatus — mäkká normalizácia statusu root_cause. Porovnáva
// case-insensitive a bez okrajových medzier (Q8/#204 C10: model môže vrátiť
// "unproven"/"Unproven"; mirror #209 normalizeHypothesisStatus). Neznáma
// (neprázdna) hodnota → UNRESOLVED + warn. Prázdna → UNRESOLVED bez warnu
// (syntetizovaný report nemá status).
func normalizeRootCauseStatus(s string, log investigate.Logger) string {
	norm := strings.TrimSpace(s)
	for _, known := range [...]string{StatusProven, StatusEliminatedAll, StatusUnresolved, StatusUnproven, StatusPotentialCandidate} {
		if strings.EqualFold(norm, known) {
			return known
		}
	}
	if norm != "" {
		log.Warn("root_cause_status_normalized", map[string]any{"from": s, "to": StatusUnresolved})
	}
	return StatusUnresolved
}

// FinalReport — tvar finálneho reportu presne per §2.4:269–287 (+
// requirement #34 rozšírenia: problem, degraded, data_coverage, claims). BudgetUsed
// je autoritatívne prepísané slučkou z BudgetGuard (model ho MAY vyplniť, loop
// OVERWRITES). DataCoverage je do reportu vkladané až v adaptéri (store access,
// D5), nie modelom; Degraded je surface field pre quorum_degraded. BudgetCalls
// (used/max) je diagnostická surface pre ZÁBER D (budget_calls_used = ToolCalls,
// budget_calls_max = ToolCallTotal limit behu; requirement).
//
// VerifierVerdict (requirement #36, vlna 4; #86): "approved"|"degraded"|"rejected"
// keď quorum verifier prebehol, inak "" (adapter mapne "" → NULL row).
// "degraded" = citepass + platné claims, ale verifier nesúhlasil (requirement #86
// quorum_disagreement); gate outcome NIE je verdict-rejected. Nastavuje ho
// runQuorumVerifier po lead final_report PROVEN. Schéma report.json toleruje
// dodatočné properties (reportgen.ValidateReport), takže pole JSON nezlučuje.
//
// VerdictReason: human-readable dôvod engine-downgrade/WARN ciest
// verdiktu (quorum_disagreement, phantom_claims_downgraded,
// proven_downgraded_no_citations). Segmenty sa akumulujú joinom "; ". Prázdne =
// žiadny downgrade — JSON kľúč neobsahuje (omitempty).
type FinalReport struct {
	Problem    Problem      `json:"problem"`
	RootCause  RootCause    `json:"root_cause"`
	Hypotheses []Hypothesis `json:"hypotheses"`
	// RejectedClaims — review finding #209 D3 (HYBRID, §4.3 N5/N8): claimy zamietnuté
	// citation gate (ApplyDowngrade) alebo phantómovou demóciou (loop #146/L2).
	// NIE sú to hypotézy — držia sa MIMO hypotheses[] (N5/N8), aby
	// neskresľovali počet survivors (Q7 #204); forenzná stopa (text,
	// evidence_ids, quoted_evidence, elimination_reason) ostáva a perzistuje sa
	// do E-06 so statusom REJECTED_CLAIM (mimo survivors — M8 #207 meranie).
	// Element typ = Hypothesis (reuse: nesie elimination_reason + quoted_
	// evidence; žiadny nový protokolový typ). omitempty: staré reporty kľúč
	// nemajú — ValidateReport toleruje dodatočné properties.
	RejectedClaims   []Hypothesis           `json:"rejected_claims,omitempty"`
	History          History                `json:"history"`
	ProposedSolution ProposedSolution       `json:"proposed_solution"`
	OpenQuestions    []string               `json:"open_questions"`
	BudgetUsed       investigate.BudgetUsed `json:"budget_used"`
	Degraded         bool                   `json:"degraded"`
	// DegradedKind — review finding (#218 nález 8/D2): additive diskriminátor významu
	// Degraded (quorum_degraded bool v DB aj report.json `degraded` bool
	// ostávajú nezmenené — žiadny rename, žiadna migrácia). Hodnota ∈
	// DegradedKind* bounded enum (protokolové konštanty vyššie); plní sa na
	// KAŽDOM mieste, ktoré nastaví Degraded=true, a čistí sa, keď Degraded
	// padne na false (approval / hard reject). omitempty: staré reporty kľúč
	// nemajú a čítajú "" (spätná kompatibilita, D2).
	DegradedKind    string       `json:"degraded_kind,omitempty"`
	DataCoverage    DataCoverage `json:"data_coverage"`
	Claims          []Claim      `json:"claims"`
	VerifierVerdict string       `json:"verifier_verdict,omitempty"`
	VerdictReason   string       `json:"verdict_reason,omitempty"`
	// ConfidenceAdjusted — review finding (#218 nález 6/AK-6): root_cause.confidence bola
	// deterministicky znížená (applyConfidencePenalty) — modelom pridelená hodnota
	// neprežila engine downgrade verdiktu (dôkaz: cyklus 6, UNPROVEN 0,9). Kalibrácia
	// je deterministická v engine, NIE v prompte (D3). omitempty: staré reporty kľúč
	// nemajú a čítajú false.
	ConfidenceAdjusted bool `json:"confidence_adjusted,omitempty"`
	// ConfidenceReason — review finding (#218 nález 6/AK-6): dôvody penalizácie, jeden
	// segment na downgrade event, join "; " (report môže downgradovať viackrát,
	// napr. PROVEN→UNPROVEN→UNRESOLVED — dôvody sa akumulujú, confidence sa
	// násobí). omitempty: prázdne = žiadna penalizácia.
	ConfidenceReason string `json:"confidence_reason,omitempty"`
	// DecisiveEvidenceIDs — Q7/Q8 (B9, náhrada zrušeného Q5)
	// dôkazy, ktoré NIESLI rozhodnutie. Flag-only (NULOVÝ vplyv na status).
	// Plní sa IBA pri PROVEN (jediný survivor): evidence_ids survivora ∪
	// gate-verified eliminated_by ID; inak prázdne → kľúč chýba (omitempty,
	// staršie reporty bez poľa čítajú nil).
	DecisiveEvidenceIDs []string `json:"decisive_evidence_ids,omitempty"`
	// PotentialRivals — review finding: rivals payload pre
	// POTENTIAL_CANDIDATE. Jeden záznam na každú NEVYVRÁTENÚ rivalskú
	// hypotézu: čo jej chýba (COUNTER alebo ABSENCE_STRONG) a aký ďalší krok
	// ten chýbajúci dôkaz získa. Plní VÝHRADNE cmd adaptér adjudikáciou
	// (agentloop.Adjudicate) — poplní sa IBA keď report ostáva
	// POTENTIAL_CANDIDATE, inak sa čistí (nil → kľúč chýba, omitempty;
	// staršie reporty čítajú nil a serializácia ostáva byte-identická).
	PotentialRivals []PotentialRival `json:"potential_rivals,omitempty"`
	// LayersConflict — requirement: verifier "approved" (quorum-approved
	// quorum.go:83 verifierVerdictApproved — private const, string literal je
	// zavedený pattern) + citation gate odmietol aspoň jeden claim
	// (!Pass verdikt) = rozpor vrstiev. Flag pre report.json (AK-1:
	// layers_conflict, omitempty — staré reporty kľúč nemajú a čítajú false)
	// + GUI surface (AK-1). Nastavuje VÝHRADNE applyCitationGate default
	// branch (investigate_adapters.go) — short-circuity gate flag nikdy
	// nespustia (guardy štrukturálne).
	LayersConflict bool `json:"layers_conflict,omitempty"`
	// UnverifiedClaims — A4 (review finding, D2): kvórum verifier vrátil citation
	// failures bez unknown_evidence (alebo rejected objection bez vlastného
	// evidence_id) → PROVEN zostáva, ale claimy sú NEVERIFIKOVANÉ a idú review
	// cestou (#208 review queue). Flag-only (NULOVÝ vplyv na status); JSON/schéma
	// len — žiadna DB kolóna (perzistenčná queryability = #208 deliverable).
	// omitempty: staré reporty kľúč nemajú a čítajú false.
	UnverifiedClaims bool `json:"unverified_claims,omitempty"`
	// CitationFailures — review finding S2 (F-402 N3: citation
	// failures patria do metadata reportu): presné citačné zlyhania verifiera.
	// Plní applyVerifierDegraded (bunka (4) — failures bez unknown_evidence,
	// UnverifiedClaims=true) a applyVerifierHardReject (bunka (5) — forenzná
	// stopa unknown_evidence/phantom ID; flagy sa nemenia), ostatné bunky ho
	// nechávajú nil → kľúč v report.json chýba (omitempty; staré reporty
	// čítajú nil, serializácia bez poľa je byte-identická). Zdroj evidence ID
	// pre #208 review_queue contradicting_evidence_ids.
	CitationFailures []VerifierCitationFailure `json:"citation_failures,omitempty"`
	// QuoteSupportFlags — review finding (requirement I2): report-only podozrenia
	// deterministického quote-support checku (citation.GateReport), že quoted
	// evidence claimu claim NEPODOPIERA (citát je doslovný, ale požičaný
	// z nesúvisiaceho dôkazu). Rovnaký fenomén, ktorý LLM quorum verifier
	// vidí IBA na PROVEN reportoch (kind quote_does_not_support); tento check
	// ho pokrýva pre každý report. Flag-only: NULOVÝ vplyv na status/verdikt
	// (review-only). Plní VÝHRADNE cmd adaptér (gateDraftVerdicts) z
	// GateResult.QuoteSupportFlags a LEN pre claimy s PASS gate verdiktom.
	// Mirror typ je agentloop-lokálny (D5: agentloop nesmie importovať
	// citation) — presne ako CitationFailures/VerifierCitationFailure.
	// omitempty: staré reporty kľúč nemajú, čítajú nil; serializácia bez
	// poľa je byte-identická.
	QuoteSupportFlags []QuoteSupportFlag `json:"quote_support_flags,omitempty"`
	// QuoteSupportTolerances —: tolerant-pass záznamy
	// deterministického quote-support checku (R-b specifics-subset / R-c
	// summary tolerancia). NIE sú failure — claim je podporený; záznam
	// existuje pre budúce audity (merateľnosť tolerovanej triedy). Plní
	// VÝHRADNE cmd adaptér z GateResult.QuoteSupportTolerances a LEN pre
	// claimy s PASS gate verdiktom (rovnaký filter ako flagy). Mirror typ je
	// agentloop-lokálny (D5). omitempty: reporty bez tolerancií kľúč nemajú.
	QuoteSupportTolerances []QuoteSupportTolerance `json:"quote_support_tolerances,omitempty"`
	// AbsenceKinds — review finding: diagnostika deterministickej
	// klasifikácie absence pre kandidátne protidôkazy (eliminated_by ∪
	// evidence_ids ELIMINOVANÝCH hypotéz). Jeden záznam na absence payload:
	// tool, evidence_id, kind (falsifies_existence/closed_world/vacuous/
	// partial) a stabilný reason marker. Report-only: NULOVÝ vplyv na
	// status/verdikt (diagnostika pre operátora a dispatch Δ meranie). Plní
	// VÝHRADNE cmd adaptér (gateDraftVerdicts) z výsledkov klasifikácie, ktoré
	// používa aj gate decider a survivor_repair gate — jediný beh klasifikátora.
	// Mirror typ je agentloop-lokálny (D5: agentloop nesmie importovať
	// citation) — presne ako QuoteSupportFlags/CitationFailures.
	// omitempty: reporty bez absence payloadov kľúč nemajú.
	AbsenceKinds []AbsenceKindDiagnostic `json:"absence_kinds,omitempty"`
	// StatementGrounding — review finding (AK-4): report-only diagnostika
	// claim-level podloženia root_cause.statementu. Záznam pomenúva kept
	// claim, ktorý statement neunesie (cituje len seed/meta dôkaz alebo
	// overený dôkaz mimo root_cause.evidence_ids). Plní VÝHRADNE cmd adaptér
	// (gateDraftResult flow) po survivor recompute; status mení
	// DowngradeRootCause, tento typ len serializuje diagnostiku (D5 mirror
	// typ, nulový vplyv na status). omitempty: reporty bez degradácie kľúč
	// nemajú.
	StatementGrounding []StatementGroundingDiagnostic `json:"statement_grounding,omitempty"`
	// Caveats — review finding: report-only záznamy o PERIFÉRNYCH zlyhaniach —
	// podozreniach, ktoré sa týkajú claimu/dôkazu MIMO rozhodujúceho držiteľa
	// verdiktu a verdikt neposunuli. Pred #273 sa taký záznam zapisoval do
	// verdict_reason (čitateľ si ho vyložil ako „PROVEN s neoverenou
	// citáciou"); verdict_reason od #273 nesie VÝHRADNE príčiny, ktoré verdikt
	// zmenili (invariant #263: dôvod musí byť re-konštruovateľný z uloženého
	// reportu a musí pomenúvať práve to, čo sa stalo). Plnia DVA writery:
	//   - cmd adaptér (gateDraftVerdicts → applyQuoteSupportFlags) — periférny
	//     quote-support flag (claim mimo držiteľa verdiktu);
	//   - agentloop quorum (review finding): bunka (4) tabuľky pravdy zapisuje
	//     poznámku o kvórum degradácii sem (verdict_reason si necháva
	//     adjudikovaný PROVEN dôvod — nesmie sa prepísať) a demotovaný
	//     number_not_in_quote (číslo je v plnom texte dokazu, chýba len
	//     v citácii claimu).
	// NULOVÝ vplyv na status/verdikt. omitempty: reporty bez periférnych
	// zlyhaní kľúč nemajú (staršie reporty čítajú nil, serializácia bez poľa je
	// byte-identická).
	Caveats []string `json:"caveats,omitempty"`
	// DataLimited — requirement: report vznikol s obmedzenými dátami —
	// aspoň jeden zdroj obmedzených dát: pokus o nástroj bez handlera pre
	// tento beh (fact (b)) alebo citácia takého nástroja v renderovanom texte
	// v rámci unavailable setu behu (v1.1). Deterministická detekcia z per-run
	// pokusov (mcpToolsRunner) + citácií ∩ unavailableToolSetForRun — NIE nový
	// stav verdiktu, len anotácia. flag := len(data_limited_sources) > 0
	// (v1.1 — tvar "sources bez flagu" nový kód negeneruje); omitempty: staré
	// reporty kľúč nemajú a čítajú false (zero-diff pre reporty bez
	// unavailable-tool involvement).
	DataLimited bool `json:"data_limited,omitempty"`
	// DataLimitedSources — requirement: union zdrojov obmedzených dát —
	// pokusy (provenance "attempt") ∪ citácie mien nástrojov bez handlera
	// v renderovanom report texte, obmedzené na unavailableToolSetForRun behu
	// (provenance "heuristic"; citácie mien MIMO setu sa ignorujú úplne);
	// "attempt" vyhráva pri duplicite (jeden záznam na meno). V1.1: citát
	// v rámci setu flag ZAPÍNA rovnako ako pokus (flag := sources > 0) —
	// "cite-only" tvar (flag false + neprázdne sources) už nový kód
	// negeneruje; staré dokumenty ostávajú čitateľné (legacy tolerancia).
	// omitempty: prázdne → kľúč chýba.
	DataLimitedSources []DataLimitedSource `json:"data_limited_sources,omitempty"`
	// Tool-discovery counters (K5): per-run refetch_attempts +
	// unknown_tool_attempts (fenotypy B+D). Nulové pre reporty bez merania
	// (behavior-preserving); schéma report.json toleruje dodatočné properties
	// (reportgen.ValidateReport).
	RefetchAttempts     int `json:"refetch_attempts"`
	UnknownToolAttempts int `json:"unknown_tool_attempts"`
	// Per-kind call counters — review finding (#218 nález 5/AK-5): tool_call eventy sú
	// len slog (nepersistujú sa), takže po behu nemožno zrekonštruovať, koľko
	// budget slotov spotrebovala ktorá trieda callu (cyklus 6: budget 272 vs
	// log 225). Tieto counters sú per-run (reset v Run) a každý budget slot
	// (BudgetGuard.AccountCall) padá práve do jednej triedy — ledger v
	// report.json ich zrovnáva s budget_used.tool_calls:
	//   RealToolCalls     — vykonané tool cally (úspech aj ne-unknown chyba;
	//                       lead aj sub-agent runTool cesta),
	//   SkippedCalls      — skip vetvy BEZ vykonania toolu (D3 streak skip,
	//                       sub-agent-only guard, requirement identický prázdny
	//                       výsledok) — jeden counter, triedy sa nelíšia
	//                       budgetovo,
	//   VerifierCalls     — kvórum verifier AccountCall (VerifierAgent),
	//   AgentCalls        — lead call_agent AccountCall (sub-agent slot sám),
	// plus existujúce RefetchAttempts/UnknownToolAttempts (K5).
	// omitempty: staré reporty kľúče nemajú (spätná kompatibilita).
	RealToolCalls    int `json:"real_tool_calls,omitempty"`
	SkippedToolCalls int `json:"skipped_tool_calls,omitempty"`
	VerifierCalls    int `json:"verifier_calls,omitempty"`
	AgentCalls       int `json:"agent_calls,omitempty"`
	// ToolCallLedger — review finding (#218 nález 5/AK-5): vyrovnaná kniha tool callov
	// (per-kind counters vs budget_used.tool_calls vs evidence riadky). Plní ju
	// reportový adaptér v prepareReport (store prístup má adaptér, nie
	// agentloop — rovnaká D5 layering kultúra ako data_coverage). nil = report
	// adaptérom neprešiel (staré dokumenty kľúč nemajú, omitempty).
	ToolCallLedger *ToolCallLedger `json:"tool_call_ledger,omitempty"`
	// BudgetCalls — tool-cally využité zo spoločného call rozpočtu (used) voči
	// limite behu (max). used = guard.BudgetUsed().ToolCalls (AgentLoop counting),
	// max = limits.ToolCallTotal (50 default; env GNOT_BUDGET_CALLS override,
	// requirement). Nulové pre reporty bez merania (behavior-preserving); schéma
	// report.json toleruje dodatočné properties (reportgen.ValidateReport).
	BudgetCallsUsed int `json:"budget_calls_used"`
	BudgetCallsMax  int `json:"budget_calls_max"`
	// BudgetAttribution — review finding (AK-4): štruktúrovaná atribúcia
	// vyčerpaného shared capu (tripped_cap + used/max + rejected tokeny).
	// Plní ju VÝHRADNE synthesizeReport pri budget_tokens/budget_calls stalte;
	// wall/turn/step stall kľúč nenesie (omitempty — non-budget reporty
	// zostávajú byte-identické).
	BudgetAttribution *BudgetAttribution `json:"budget_attribution,omitempty"`
	// CitationGateDone — S-F (AK-3 fail-fast): citation gate už
	// prebehla v loop fáze nad týmto draftom (ReportGate port) a jej verdikty sú
	// aplikované v reporte (claims[] downgrade + verdict_reason). ReportSink.Save
	// gate NESMIE opakovať s inými vstupmi (no double execution). json:"-" —
	// report.json tvar zostáva nezmenený (marker je runtime-only, neperzistuje sa).
	CitationGateDone bool `json:"-"`
	// MemorySummary — review finding S4 (AK-7 základ): štruktúrovaný súhrn
	// pamäte investigácie — fakty (turn, text, evidence_ids, full_backed) +
	// eliminačné podloženie (hypothesis_ord, evidence_id, full_backed). Plní
	// VÝHRADNE cmd adaptér pri Save (store prístup, D5); loop ho nikdy
	// nevyplňa. omitempty: staré reporty/fixtures kľúč nemajú a ich
	// serializácia zostáva byte-identická.
	MemorySummary *ReportMemorySummary `json:"memory_summary,omitempty"`
}

// ReportMemorySummary — additive summary blok report.json (review finding
// S4, AK-7): „čo sme zistili a na čom to stojí". Facts = riadky
// investigation_memory v chronologickom poradí; Eliminations = per
// hypotheses[].eliminated_by id stav plnej podloženosti (P3 flagy).
type ReportMemorySummary struct {
	Facts        []MemoryFactSummary         `json:"facts"`
	Eliminations []EliminationBackingSummary `json:"eliminations"`
}

// MemoryFactSummary — jeden fakt pamäte v report.json. FullBacked = VŠETKY
// evidence_ids faktu sú plne podložené (Complete || FullLoaded); prázdne ids
// (nemá nastať, DB CHECK) = false.
type MemoryFactSummary struct {
	Turn        int      `json:"turn"`
	Fact        string   `json:"fact"`
	EvidenceIDs []string `json:"evidence_ids"`
	FullBacked  bool     `json:"full_backed"`
}

// EliminationBackingSummary — jeden eliminated_by dôkaz hypotézy a jeho P3
// stav. HypothesisOrd = index v report.hypotheses[] (0-based).
type EliminationBackingSummary struct {
	HypothesisOrd int    `json:"hypothesis_ord"`
	EvidenceID    string `json:"evidence_id"`
	FullBacked    bool   `json:"full_backed"`
}

// QuoteSupportFlag — review finding (requirement I2): agentloop-lokálny mirror
// citation.QuoteSupportFlag (D5: agentloop nesmie importovať citation, ktorý
// importuje agentloop). Jeden report-only záznam podozrenia, že quoted
// evidence claimu claim nepodopiera — JSON kontrakt report.json
// (quote_support_flags[]). Kind = quote_does_not_support (zdieľaná menovka
// s LLM verifierom, quorum.go); Reason nesie diagnostiku počtov
// sharedAnchors/sharedNumbers/tokenOverlap.
type QuoteSupportFlag struct {
	ClaimIndex int    `json:"claim_index"`
	EvidenceID string `json:"evidence_id,omitempty"`
	Kind       string `json:"kind"`
	Quote      string `json:"quote,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// QuoteSupportTolerance —: agentloop-lokálny mirror
// citation.QuoteSupportTolerance (D5: agentloop nesmie importovať citation).
// Tolerant-pass záznam (claim je podporený, NIE podozrenie): kind =
// quote_specifics_subset | quote_summary_tolerated; JSON kontrakt report.json
// quote_support_tolerances[].
type QuoteSupportTolerance struct {
	ClaimIndex int    `json:"claim_index"`
	EvidenceID string `json:"evidence_id,omitempty"`
	Kind       string `json:"kind"`
	Quote      string `json:"quote,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// AbsenceKindDiagnostic — review finding: agentloop-lokálny mirror typ
// klasifikácie absencie (D5: agentloop nesmie importovať citation, presne ako
// QuoteSupportFlag/CitationFailure). Kind je reťazec z bounded slovníka
// citation.AbsenceKind, Reason stabilný snake_case marker klasifikátora;
// hodnoty plní cmd adaptér, agentloop ich len serializuje do report.json.
type AbsenceKindDiagnostic struct {
	Tool       string `json:"tool,omitempty"`
	EvidenceID string `json:"evidence_id"`
	Kind       string `json:"kind"`
	Reason     string `json:"reason,omitempty"`
}

// StatementGroundingDiagnostic — review finding (AK-4): agentloop-lokálny
// mirror typ pre report.statement_grounding[] (D5: agentloop nesmie importovať
// citation; rovnaký precedens ako AbsenceKindDiagnostic/QuoteSupportFlag).
// ClaimIndex je index do PÔVODNÉHO claims[] (rovnaká konvencia ako
// citation.Verdict) alebo -1 pre fail-closed záznam bez claims; EvidenceID je
// prvý gate-verified dôkaz citovaný claimom (reprezentant), Reason stabilný
// snake_case marker. Report-only: status mení DowngradeRootCause v cmd
// adaptéri, tento typ len serializuje diagnostiku.
type StatementGroundingDiagnostic struct {
	ClaimIndex int    `json:"claim_index"`
	EvidenceID string `json:"evidence_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// DataLimitedSource — requirement: jeden zdroj obmedzených dát v
// data_limited_sources (name + provenance). Provenance hodnoty:
// ProvenanceAttempt ("attempt" — model nástroj naozaj volal, runner vrátil
// unavailable honest error; fact (b)) | ProvenanceHeuristic ("heuristic" —
// meno sa objavuje v renderovanom texte reportu V RÁMCI unavailable setu
// behu, teda cite ∩ unavailableToolSetForRun; v1.1 — flag zapína rovnako ako
// pokus, citácie mien mimo setu sa neevidujú). review finding (#218 nález 1/AK-1)
// dopĺňa tri druhy pozorovaných dát: ProvenanceToolErrors ("tool_errors" +
// Count), ProvenanceEmptyRate ("empty_rate" + Rate) a
// ProvenanceEliminationDatasource ("elimination_datasource" — meno datasource
// z ohraničeného slovníka, ktoré eliminácia menuje).
type DataLimitedSource struct {
	Name       string `json:"name"`
	Provenance string `json:"provenance"`
	// Count — review finding (#218 nález 1/AK-1): počet tool-error evidence riadkov pri
	// provenance "tool_errors" (≥ reportgen.MinToolErrors). Iba tento zdroj
	// nesie počet; ostatné provenance pole nevyplňajú (omitempty).
	Count int `json:"count,omitempty"`
	// Rate — review finding (#218 nález 1/AK-1): podiel prázdnych výsledkov z reálnych
	// tool evidence riadkov pri provenance "empty_rate" (> 0.40). Iba tento
	// zdroj nesie rate; ostatné provenance pole nevyplňajú (omitempty).
	Rate float64 `json:"rate,omitempty"`
}

// Provenance konštanty pre DataLimitedSource.Provenance (requirement).
const (
	ProvenanceAttempt   = "attempt"
	ProvenanceHeuristic = "heuristic"
	// review finding (#218 nález 1/AK-1): nové druhy zdrojov flagu data_limited —
	// flag už nestojí len na unavailable tooloch, ale odráža aj pozorované
	// zlyhania/prázdno v dátach a datasources menované v elimináciách.
	// ProvenanceToolErrors ("tool_errors"): ≥ reportgen.MinToolErrors
	// tool-error obálok (E14) v evidence riadkoch.
	ProvenanceToolErrors = "tool_errors"
	// ProvenanceEmptyRate ("empty_rate"): podiel prázdnych reálnych tool
	// výsledkov > reportgen.EmptyRateThreshold (seed riadky sa nepočítajú).
	ProvenanceEmptyRate = "empty_rate"
	// ProvenanceEliminationDatasource ("elimination_datasource"): eliminačný
	// dôvod (hypotéza / root cause) menuje datasource z ohraničeného slovníka
	// unavailableToolSetForRun — tvrdenie „nemali sme dáta" bez tool callu.
	ProvenanceEliminationDatasource = "elimination_datasource"
)

// ToolCallLedger — review finding (#218 nález 5/AK-5): kniha tool callov reportu.
// Účel: budget_used.tool_calls (autoritatívny guard počet) musí byť rozložený
// na triedy volaní BEZ zvyšku. tool_call eventy sa neperzistujú (slog only),
// preto je per-kind rozpad jediná post-hoc doložiteľná stopa (cyklus 6:
// 272 budget vs 225 zaznamenaných vs 240 v evidencii → ≥9 % volaní bez stopy).
//
// Identity (počítané v cmd adaptéri, D5: agentloop nemá store):
//
//	budget_total == real_tool_calls + skipped_calls + refetch_calls +
//	                unknown_tool_attempts + verifier_calls + agent_calls  (±0)
//	evidence_rows == real_tool_calls + unknown_tool_attempts + seed_rows   (±0)
//
// Druhá identita: každý vykonaný tool call zapíše práve 1 evidence riadok
// (úspech → runTool Record, zlyhanie → E14 tool_error obálka vrátane unknown
// nástroja); sub-agent ÚSPEŠNÝ call zapisuje tiež (rovnaký runTool), ale
// sub-agent ZLYHANIE zápis NEROBÍ (E14 je len lead cesta — zámerná hranica).
// Refetch/skip/verifier/agent sloty evidence nevytvárajú. seed_rows = riadky
// Tool==cluster_context_seed (pred-seed klastra, žiadny budget slot).
//
// difference = |budget rezíduum| + |evidence rezíduum|: počet callov/riadkov,
// ktoré nemajú protistranu v knihe (0 = všetko doložené). Pretože riešenie
// cyklu 6 bolo „≥9 % volaní bez stopy", rezíduum je NIKDY ticho: každá
// nevyrovnaná trieda pridá const dôvod do difference_reasons[].
type ToolCallLedger struct {
	BudgetTotal         int      `json:"budget_total"`
	RealToolCalls       int      `json:"real_tool_calls"`
	SkippedCalls        int      `json:"skipped_calls"`
	RefetchCalls        int      `json:"refetch_calls"`
	UnknownToolAttempts int      `json:"unknown_tool_attempts"`
	VerifierCalls       int      `json:"verifier_calls"`
	AgentCalls          int      `json:"agent_calls"`
	EvidenceRows        int      `json:"evidence_rows"`
	SeedRows            int      `json:"seed_rows"`
	Difference          int      `json:"difference"`
	DifferenceReasons   []string `json:"difference_reasons,omitempty"`
}

// Dôvody nevyrovnaného ledgeru (difference_reasons[]) — const stringy, aby
// konzument triedil podľa mena triedy, nie podľa textu. Každý menuje JEDNU
// štrukturálnu triedu; issue-named exempts (D3 skip, refetch,
// cluster_context_seed) dôvod NEPOTREBUJÚ — majú vlastný counter v knihe,
// takže nikdy neskončia v rezíduu.
const (
	// LedgerReasonUnaccountedBudgetCalls — budget slot bez per-kind countera
	// (nová AccountCall cesta nezapojená do knihy; regresia, ktorú má kniha
	// odhaliť).
	LedgerReasonUnaccountedBudgetCalls = "unaccounted_budget_calls"
	// LedgerReasonSubagentToolErrorNoEvidence — evidence rezíduum < 0:
	// sub-agent tool call zlyhal a E14 obálku nezapísal (sub-agent cesta
	// evidence na chybe NEPERZISTUJE — štrukturálne, nie strata).
	LedgerReasonSubagentToolErrorNoEvidence = "subagent_tool_error_without_evidence_row"
	// LedgerReasonEvidenceOutsideToolCalls — evidence rezíduum > 0: riadok
	// existuje bez callu v knihe (napr. zápis mimo agentloop tool cesty).
	LedgerReasonEvidenceOutsideToolCalls = "evidence_rows_outside_tool_call_accounting"
)

// appendVerdictReason — akumulátor report.VerdictReason: každý
// engine-downgrade/WARN site pridá jeden deterministický English segment; viac
// príčin v jednom behu sa spája joinom "; ". Pure, bez I/O; nil report = no-op.
func appendVerdictReason(report *FinalReport, segment string) {
	if report == nil || segment == "" {
		return
	}
	if report.VerdictReason == "" {
		report.VerdictReason = segment
		return
	}
	report.VerdictReason += "; " + segment
}

// appendCaveat — review finding: report-only záznam o zlyhaní, ktoré verdikt
// NEPOSUNULO (periférne podozrenie), patrí do caveats[] — verdict_reason nesie
// výhradne príčiny, ktoré verdikt zmenili (#263 invariant). Zrkadlo cmd
// helpera appendCaveat (investigate_adapters.go) pre writerov, ktorí žijú v
// agentloop (quorum bunka (4), demoted number_not_in_quote). Pure, bez I/O;
// nil report / prázdny text = no-op.
func appendCaveat(report *FinalReport, text string) {
	if report == nil || text == "" {
		return
	}
	report.Caveats = append(report.Caveats, text)
}

// Confidence penalty — review finding (#218 nález 6/AK-6): deterministický downgrade
// verdiktu musí znížiť modelom pridelenú confidence (inak UNPROVEN 0,9 prežije
// downgrade bez korekcie — cyklus 6). Penalty-on-downgrade (D3): každý downgrade
// event vynásobí root_cause.confidence; kalibrácia patrí do engine, nie do
// promptu. Obe hodnoty sú na JEDNOM mieste (tunability je zámer AK-6: zmena
// faktora = zmena kalibrácie bez zásahu do writer sites).
const (
	// confidenceDowngradeFactor — multiplikatívna penalizácia za JEDEN
	// deterministický downgrade event (0.85 ≈ −15 % na downgrade).
	confidenceDowngradeFactor = 0.85
	// confidencePenaltyFloor — dolná hranica penalizovanej hodnoty: report
	// nesmie tvrdiť absolútnu neistotu (0), ktorú engine nevie garantovať.
	confidencePenaltyFloor = 0.05
)

// applyConfidencePenalty — aplikuje jeden downgrade event na root_cause
// confidence (násobenie faktorom, floor) a zapíše dôvod penalizácie. Pure, bez
// I/O; nil report = no-op. Dôvody sa akumulujú joinom "; " (viac downgrade
// eventov v jednom behu). Penalizácia nikdy NEZVÝŠI confidence: floor sa
// aplikuje len vtedy, keď model dal hodnotu NAD floor — inak by floor „pozdvihol"
// už nízku confidence a downgrade by ju zvýšil.
func applyConfidencePenalty(report *FinalReport, reason string) {
	if report == nil {
		return
	}
	penalized := report.RootCause.Confidence * confidenceDowngradeFactor
	if report.RootCause.Confidence > confidencePenaltyFloor && penalized < confidencePenaltyFloor {
		penalized = confidencePenaltyFloor
	}
	report.RootCause.Confidence = penalized
	report.ConfidenceAdjusted = true
	if reason == "" {
		return
	}
	if report.ConfidenceReason == "" {
		report.ConfidenceReason = reason
		return
	}
	report.ConfidenceReason += "; " + reason
}

// ReasonNoNonSeedGroundingClaim — review finding (AK-4): stabilný reason
// marker verdiktu, keď PROVEN root_cause.statement nemá ani jeden KEPT claim
// podložený gate-verified dôkazom, ktorý NIE je seed/meta a zároveň je v
// root_cause.evidence_ids. Statement o príčine tak stojí len na pred-seednutom
// kontexte (alebo na dôkaze mimo vlastnej bázy) → degradácia, nie tichý
// PROVEN. Verejný kontrakt report.verdict_reason (diagnostika/review queue).
const ReasonNoNonSeedGroundingClaim = "no_non_seed_grounding_claim"

// ClusterContextSeedTool — review finding: Tool meno pred-seednutých
// kontextových evidence riadkov (E-05). Ide o cross-package DÁTOVÝ kontrakt
// (D5-safe hodnota, žiadny import): cmd adaptér z neho skladá seed množinu a
// qualityreplay runtime mirror musí tie isté riadky klasifikovať IDENTICKY —
// jediný literál, žiadny druhý zdroj driftu (R-47/S1192 trieda).
const ClusterContextSeedTool = "cluster_context_seed"

// rootCauseStatusRank — poradie root_cause.statusov pre downgrade helper:
// vyšší rank = hodnotnejší verdikt. ELIMINATED_ALL zdieľa rank s UNPROVEN (oba
// sú ne-PROVEN terminálne stavy) a neznámy status má rank 0, takže downgrade
// helper ho nikdy nepovýši. review finding rescale ×2: POTENTIAL_CANDIDATE
// leží medzi PROVEN a UNPROVEN (rozpoznaný kandidát > nerozhodnuté), takže
// DowngradeRootCause ho nikdy nepovýši z UNPROVEN (povýšenie ide výhradne cez
// RefineRootCause) a zároveň PROVEN→PC ostáva downgrade (4→3).
func rootCauseStatusRank(status string) int {
	switch status {
	case StatusProven:
		return 4
	case StatusPotentialCandidate:
		return 3
	case StatusUnproven, StatusEliminatedAll:
		return 2
	case StatusUnresolved:
		return 1
	default:
		return 0
	}
}

// DowngradeRootCause — review finding (AK-4 + systémové pravidlo 5): JEDINÉ
// miesto, kde report padá na nižší root_cause verdikt — status +
// applyConfidencePenalty + verdict_reason segment v jednom kroku. Každé
// PROVEN → nižšie (a zúžené UNPROVEN → UNRESOLVED) musí ísť cez tento helper,
// aby žiadna downgrade cesta nevynechala confidence penalty (rozpor s review finding
// AK-6, ktorý #228 auditoval na troch cestách: D13 flip, citation.ApplyDowngrade,
// adaptérsky survivor recompute).
//
// Zúžujúci kontrakt: nikdy neupgraduje ani neprepíše rovnaký status (rank
// porovnanie) — downgrade je len pokles, takže volajúci nemusí strážiť smer.
// penaltyReason sa akumuluje do ConfidenceReason ("; " join, rovnaká sémantika
// ako applyConfidencePenalty). verdictSegment je voliteľný: prázdny segment =
// volajúci skladá verdict_reason sám (D5: cmd adaptér komponuje reportové
// segmenty). Pure, bez I/O; nil report = no-op. Návrat true = report padol na
// nižší status.
func DowngradeRootCause(report *FinalReport, to, penaltyReason, verdictSegment string) bool {
	if report == nil || to == "" {
		return false
	}
	if rootCauseStatusRank(to) >= rootCauseStatusRank(report.RootCause.Status) {
		return false
	}
	report.RootCause.Status = to
	applyConfidencePenalty(report, penaltyReason)
	appendVerdictReason(report, verdictSegment)
	return true
}

// RefineRootCause — review finding: jediná cesta, ktorou sa deklarovaný
// UNPROVEN verdikt ZUŽUJE na POTENTIAL_CANDIDATE (adjudikátor rozpoznal práve
// jedného podloženého kandidáta s nevyvráteným rivalom). NIE je to downgrade:
// confidence sa nepenalizuje — rozpoznanie kandidáta nie je pokles istoty
// (dokumentované rozhodnutie #265), preto samostatný helper namiesto
// DowngradeRootCause. Zúžujúci kontrakt: jediný povolený prechod je
// UNPROVEN→POTENTIAL_CANDIDATE; iný zdrojový status = no-op (UNRESOLVED a
// ELIMINATED_ALL sa nikdy nepovýšia — rank-rise refused). Pure, bez I/O;
// nil report = no-op. Návrat true = report prešiel na POTENTIAL_CANDIDATE.
func RefineRootCause(report *FinalReport, verdictSegment string) bool {
	if report == nil {
		return false
	}
	if report.RootCause.Status != StatusUnproven {
		return false
	}
	report.RootCause.Status = StatusPotentialCandidate
	appendVerdictReason(report, verdictSegment)
	return true
}

// PotentialRival — review finding: jeden nevyvrátený rival
// POTENTIAL_CANDIDATE verdiktu. MissingRole ∈ {counter, absence_strong} (Role
// hodnoty, ktorých protidôkaz rivalovi chýba); NextStep je deterministická
// rada, aký dôkaz ten chýbajúci protidôkaz získa (text skladá agentloop —
// žiadny LLM). Agentloop-lokálny typ (D5: bez importu cmd/citation).
type PotentialRival struct {
	HypothesisID string `json:"hypothesis_id"`
	MissingRole  string `json:"missing_role"`
	NextStep     string `json:"next_step"`
}

// Normalizované vetvy pre FinalReport.PotentialRivals[].missing_role —
// jediný zdroj literálov (S1192); hodnoty sú zhodné s Role* konštantami, ale
// payload drží string (JSON kontrakt).
const (
	PotentialRivalMissingCounter       = "counter"
	PotentialRivalMissingAbsenceStrong = "absence_strong"
)

// PotentialRivalNextStep — review finding: deterministická ďalšia akcia
// pre chýbajúci protidôkaz (text podľa zapisovacej špecifikácie #265).
// #274 (review finding): absence_strong kill-krok pomenúva OBE cesty k silnej absencii —
// merané baseline porovnanie (posunuté kontrolné okno 6h, max 168h) alebo
// enumerančný dotaz s pokrytým oknom. Text je deterministický (žiadny LLM).
func PotentialRivalNextStep(missingRole string) string {
	switch missingRole {
	case PotentialRivalMissingCounter:
		return "contrast evidence needed (healthy/normal-state observation for the same entity)"
	case PotentialRivalMissingAbsenceStrong:
		return "baseline comparison (baseline=6h, shifted control window, max 168h) or enumeration query with covered window needed"
	default:
		return ""
	}
}

// Problem — identita vyšetrovaného problému (E-02 problem_instance / E-03
// cluster). Všetky polia voliteľné: syntetizovaný/never-empty report môže mať
// prázdny objekt (§2.4 ukazuje "problem":{...}).
type Problem struct {
	ID              string `json:"id,omitempty"`
	Title           string `json:"title,omitempty"`
	Fingerprint     string `json:"fingerprint,omitempty"`
	Severity        string `json:"severity,omitempty"`
	FirstSeen       string `json:"first_seen,omitempty"`
	RecurrenceCount int32  `json:"recurrence_count,omitempty"`
}

// ProblemContext — review finding (#218 nález 3/AK-3): agentloop-lokálny seed identity
// vyšetrovaného problému, ktorý plní cmd adaptér z E-02/E-03 (D5: agentloop
// nesmie importovať store, preto vlastný typ — rovnaký precedens ako
// DataLimitedSource/QuoteSupportFlag). Nenesie store typy zámerne: ID je
// reťazec, FirstSeen je už naformátovaný RFC3339 reťazec, AnchorsDigest je
// bounded deterministický reťazec (nie JSON). Plní sa per-run cez
// Config.ProblemSeed; nil = report.problem ostáva prázdny objekt
// (behavior-preserving pre syntetické/staré cesty).
type ProblemContext struct {
	// ID — problem_instance id reprezentanta klastra.
	ID string
	// Fingerprint — identita problému (E-02 fingerprint).
	Fingerprint string
	// Severity — severity_median reprezentanta (critical|high|medium|low).
	Severity string
	// Category — problem_cluster.category (E-03).
	Category string
	// FirstSeen — first_seen reprezentanta, RFC3339 UTC.
	FirstSeen string
	// RecurrenceCount — recurrence_count reprezentanta.
	RecurrenceCount int32
	// AnchorsDigest — deterministický bounded digest kotiev (type:value,
	// zoradené, deduplikované) reprezentanta; fallback shared_anchors klastra.
	AnchorsDigest string
}

const (
	// problemSummarySeparator — oddeľovač polí deterministického summary.
	problemSummarySeparator = "; "
	// problemSummaryFingerprintMaxBytes — strop fingerprintu v summary
	// (plný fingerprint ostáva v problem.fingerprint).
	problemSummaryFingerprintMaxBytes = 80
)

// applyProblemSeed — review finding (#218 nález 3/AK-3, D5): skopíruje seed do
// report.Problem. Deterministický seed je autoritatívny (model problem
// neplní produkčne); nil seed = report bez zmeny (no-op). Summary je
// komponované v engine, NIE modelom (D5) — žiadny ďalší LLM call.
func applyProblemSeed(report *FinalReport, seed *ProblemContext) {
	if report == nil || seed == nil {
		return
	}
	report.Problem = Problem{
		ID:              seed.ID,
		Title:           problemSummary(seed),
		Fingerprint:     seed.Fingerprint,
		Severity:        seed.Severity,
		FirstSeen:       seed.FirstSeen,
		RecurrenceCount: seed.RecurrenceCount,
	}
}

// problemSummary — deterministicky komponovaný text problem.title (AK-3
// "summary", D5): category + severity + recurrence + first_seen + anchors
// digest + fingerprint. Prázdne polia sa vynechávajú; fingerprint je orezaný
// (bounded), takže summary ostáva krátke a reprodukovateľné (žiadny LLM).
func problemSummary(seed *ProblemContext) string {
	parts := make([]string, 0, 6)
	if seed.Category != "" {
		parts = append(parts, "category="+seed.Category)
	}
	if seed.Severity != "" {
		parts = append(parts, "severity="+seed.Severity)
	}
	if seed.RecurrenceCount > 0 {
		parts = append(parts, "recurrence="+itoa(int(seed.RecurrenceCount)))
	}
	if seed.FirstSeen != "" {
		parts = append(parts, "first_seen="+seed.FirstSeen)
	}
	if seed.AnchorsDigest != "" {
		parts = append(parts, "anchors="+seed.AnchorsDigest)
	}
	if seed.Fingerprint != "" {
		parts = append(parts, "fingerprint="+truncateBytes(seed.Fingerprint, problemSummaryFingerprintMaxBytes))
	}
	if len(parts) == 0 {
		return "problem instance"
	}
	return "problem instance: " + strings.Join(parts, problemSummarySeparator)
}

// DataCoverage — pokrytie dátových zdrojov investigáciou (requirement #34
// §2.4). ratio = ok/pokusy (0..1); sources = zoznam POKUSOV o zdroj (jeden
// záznam na attemptovanú evidenciu) so statusom ok|empty|error|skipped.
// Derived z evidence-store riadkov investigácie + stall-classifier/skipped
// zdrojov; deterministické + unit-test.
//
// Issue #207 (note 7371): ratio musí zodpovedať realite — prázdny výsledok
// (`empty`) a zlyhaný tool call (`error`, tool_error obálka E14) NIE sú `ok`,
// inak report tvrdí ratio 1.0 aj v behu, kde väčšina zdrojov nič nevrátila.
type DataCoverage struct {
	Ratio   float64              `json:"ratio"`
	Sources []DataCoverageSource `json:"sources"`
}

// Statusy pokusu o zdroj v data_coverage (requirement; `empty` pridaný D2).
const (
	// CoverageStatusOK — zdroj odpovedal a výsledok nesie porovnávací obsah.
	CoverageStatusOK = "ok"
	// CoverageStatusEmpty — zdroj odpovedal, ale bez obsahu (syntakticky
	// prázdna evidence, requirement; necitovateľná).
	CoverageStatusEmpty = "empty"
	// CoverageStatusError — tool call zlyhal (tool_error obálka, E14).
	CoverageStatusError = "error"
	// CoverageStatusSkipped — zdroj sa v behu neskúsil (feature flag /
	// stall classifier).
	CoverageStatusSkipped = "skipped"
)

// DataCoverageSource — jeden pokus o dátový zdroj v data_coverage.
type DataCoverageSource struct {
	// Tool — názov nástroja/zdroja (e.g. "loki_query", "prom_query").
	Tool string `json:"tool"`
	// Status — výsledok pokusu: ok (obsah), empty (bez obsahu), error (tool
	// call zlyhal), skipped (zdroj sa neskúsil).
	Status string `json:"status"`
}

// Claim — číselné/faktické tvrdenie v reporte (F-403, F-304 protokol). Každý
// claim NESIE evidence_ids[] (každý claim má evidence_ids — binding AK requirement)
// per-claim citation validácia je až requirement (downstream), requirement pole zachováva.
// QuotedEvidence (requirement): 1-3 near-verbatim literálne citáty (3-8
// tokenov) z citovaných evidence — druhá citeľná zložka claimu, ktorú F-403
// gate matchuje voči head view (snippet ≥ DefaultThreshold). Prázdne =
// neoveriteľný claim (gate FAIL excerpt_mismatch). omitempty: spätná
// kompatibilita — staršie reporty pole neobsahujú bez zmeny JSON tvaru.
type Claim struct {
	Text           string   `json:"text"`
	EvidenceIDs    []string `json:"evidence_ids"`
	QuotedEvidence []string `json:"quoted_evidence,omitempty"`
	// DerivedFrom — S-5 (requirement, H4): explicitný marker pre čísla
	// odvodené z viacerých riadkov/dôkazov (sumy, rates, trvania). Deklaruje
	// evidence ids, z ktorých bolo číslo odvodené; gate numerický krok pre
	// taký claim preskočí (provenance je deklarovaná a id musia existovať).
	// omitempty: spätná kompatibilita starších reportov.
	DerivedFrom []string `json:"derived_from,omitempty"`
	// LabelMismatchPass — P-3 rezíduum (note 7344): report-only
	// flag, že PASS claim používa v presnom selektore `{label="value"}`
	// hodnotu, ktorá v `loki_label_values(label)` NIE je. Detekcia beží pri
	// gate čase v cmd adaptéri s IDENTICKÝMI kritériami ako non-PASS repair
	// vetva (labelMismatchHint), ale PASS claim NIKDY nedostane repair hint
	// ani repair turn (repair budget sa nespotrebúva) — jediný povrch je
	// tento flag v report.json. Plní ho VÝHRADNE cmd adaptér
	// (gateDraftVerdicts) na čistej kópii claims, takže model ho nemôže
	// podstrčiť vstupom a re-gate nikdy nezdedí zastaraný flag. Verdict ani
	// evidence sa nemenia (review-only). omitempty: staršie reporty kľúč
	// nemajú a čítajú false; serializácia bez poľa je byte-identická.
	LabelMismatchPass bool `json:"label_mismatch_pass,omitempty"`
	// Drop — review finding (S3): explicitný príznak v repair odpovedi, že
	// agent claim ZAHADZUJE (nedá sa groundovať). Prijíma ho IBA repair apply
	// (citationRepairApply): claim musí mať v tomto turnu repair hint, aspoň
	// jeden claim musí ostať a drop sa audituje (claim_dropped). Mimo repair
	// turnu sa pole nevyhodnocuje. omitempty: staršie reporty JSON tvar nemenia.
	Drop bool `json:"drop,omitempty"`
	// DropReason — review finding (S3) dôvod zahodenia pre audit („nikdy
	// ticho"); prázdne = audit použije failure reason hintu daného claimu.
	DropReason string `json:"drop_reason,omitempty"`
}

// RootCause — koreňová príčina s dôkazmi (evidence_ids) a mierou istoty.
// EliminationReason nesie dôvod, pre ktorý engine záver downgradoval
// (napr. ReasonProvenWithoutCitations pri PROVEN bez jedinej citácie); prázdne
// = žiadny engine downgrade. Zrkadlí štýl Hypothesis.EliminationReason.
type RootCause struct {
	Status            string   `json:"status"`
	Statement         string   `json:"statement"`
	Confidence        float64  `json:"confidence"`
	EvidenceIDs       []string `json:"evidence_ids"`
	EliminationReason string   `json:"elimination_reason,omitempty"`
}

// Hypothesis — jedna vyšetrovacia hypotéza so statusom a dôkazmi.
type Hypothesis struct {
	ID          string   `json:"id"`
	Text        string   `json:"text"`
	Status      string   `json:"status"`
	EvidenceIDs []string `json:"evidence_ids"`
	// QuotedEvidence — S-7 (requirement): forenzná stopa downgradovaného
	// claimu — quoted_evidence snippety, ktoré gate vyhodnotil („prečo claim
	// zlyhal"). ApplyDowngrade ich prenáša z Claim; perzistujú sa v E-06
	// (migrácia 000032) aj v report.json. omitempty: staršie reporty bez poľa.
	QuotedEvidence    []string `json:"quoted_evidence,omitempty"`
	EliminationReason string   `json:"elimination_reason,omitempty"`
	// EliminatedBy — Q7 (B7): evidence IDs, ktoré elimináciu tejto
	// hypotézy PODOPIERAJÚ (gate-verified ID v čase Q7 kontroly). Eliminated
	// hypotéza bez ≥1 podloženého ID = nepodložená eliminácia → deterministický
	// Q7 repair ju demuje na survivora (žiadny LLM). omitempty: staršie reporty
	// pole nemajú a čítajú nil (reportgen schéma toleruje properties navyše).
	EliminatedBy []string `json:"eliminated_by,omitempty"`
}

// Role — review finding: jednotná taxonómia ROLY dôkazu. Rolová vrstva
// odpovedá na jedinú otázku „čo tento riadok je" (payload identita); pozícia
// (SUPPORT/COUNTER) a verifikácia (UNVERIFIED) sú resolver-level kompozícia
// (citation.ResolveRole). Staré množiny (absence.all/conclusive/seeds/
// toolErrors + gate-verified os) sú PROJEKCIE týchto rolí — hodnoty ostávajú
// bajtovo identické do #266.
//
// Hodnoty sú stabilné lowercase stringy (konvencia citation.AbsenceKind).
// RolePositive je INTERNÁ payload hodnota: nikdy sa neobjaví v riadok→rola
// výstupoch (snapshot, report, review queue) — existuje len ako medzistupeň,
// z ktorého ResolveRole robí SUPPORT/COUNTER/UNVERIFIED.
type Role string

const (
	// RoleSupport — pozitívny dôkaz verifikovaný gate-om a citovaný ako
	// podpora (nie v eliminated_by).
	RoleSupport Role = "support"
	// RoleCounter — pozitívny dôkaz verifikovaný gate-om a citovaný
	// v eliminated_by eliminovanej hypotézy.
	RoleCounter Role = "counter"
	// RoleAbsenceStrong — konkluzívna absencia (falsifies_existence,
	// closed_world, falsifies_observable_behavior) — smie podložiť elimináciu.
	RoleAbsenceStrong Role = "absence_strong"
	// RoleAbsenceWeak — nekonkluzívna absencia (vacuous, partial) — NIE je
	// protidôkaz.
	RoleAbsenceWeak Role = "absence_weak"
	// RoleMeta — meta riadok (cluster_context_seed) — nie dôkaz o svete.
	RoleMeta Role = "meta"
	// RoleError — tool_error obálka — zlyhanie nástroja, nie dôkaz.
	RoleError Role = "error"
	// RoleUnverified — citovaný riadok bez gate verifikácie (resolver-level).
	RoleUnverified Role = "unverified"
	// RolePositive — INTERNÁ payload hodnota: pozitívny (neabsenčný, nemenovaný)
	// obsah pred resolver kompozíciou. Nikdy neopúšťa resolver.
	RolePositive Role = "positive"
)

// History — história problému (first_seen, recurrence_pattern, timeline).
// Timeline je pole (§2.4:286 ukazuje "timeline":[...], nie string).
type History struct {
	FirstSeen         string   `json:"first_seen"`
	RecurrencePattern string   `json:"recurrence_pattern"`
	Timeline          []string `json:"timeline"`
}

// ProposedSolution — navrhované riešenie (steps, risk, verification_plan).
// verification_plan je pole krokov (§2.4:283 ukazuje array, nie string).
type ProposedSolution struct {
	Steps            []string `json:"steps"`
	Risk             string   `json:"risk"`
	VerificationPlan []string `json:"verification_plan"`
}

// ToolResultMessage — výsledok nástroja vrátený modelu späť do kontextu
// ({evidence_id, result}). evidence_id viaže result na verbatim
// záznam v evidence store (requirement).
type ToolResultMessage struct {
	EvidenceID string `json:"evidence_id"`
	Result     string `json:"result"`
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
