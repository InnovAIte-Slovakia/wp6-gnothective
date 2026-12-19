package agentloop

// Protokol parse metrický seam (D3). Tri kontraktové countery
//   - gnothective_protocol_parse_failed_total{model,role,class} — LLM odpoveď,
//     ktorá neprešla validáciou protokolu (WARN protocol_parse_failed sites),
//   - gnothective_protocol_xml_converted_total{model,role} — model poslal XML
//     obálku a odpoveď sa úspešne spracovala (XML→envelope konverzia #330;
//     SUCCESS signál, NIE failure class — preto samostatný counter),
//   - gnothective_protocol_dsml_converted_total{model,role} — model poslal DSML
//     obálku (｜DSML｜ tool volania do content kanála) a odpoveď sa úspešne
//     spracovala (DSML→envelope konverzia #332 AC2; SUCCESS signál, rovnaká
//     kultúra ako XML counter — XML a DSML sú vzájomne výlučné vstupy),
//   - gnothective_protocol_alias_hit_total{alias} — model poslal akciu pod
//     alias menom (invoke|call|call_tool|legacy tool) a parser ju pred
//     validáciou resolvoval na kanonickú akciu (AC3; SUCCESS signál
//     affordance vrstvy, label alias je bounded uzavretá štvorica),
//   - gnothective_protocol_unknown_action_total{action} — model poslal
//     neznámu akciu (napr. memory_write) a beh prešiel didaktickým repair
//     turnom (požiadavka 2; label bounded: kanonické akcie + kľúče
//     intent tabuľky + "other", nikdy raw modelový reťazec),
//   - gnothective_protocol_didactic_repair_success_total — repair turn po
//     neznámej akcii vyprodukoval platnú obálku (didaktický hint zabral;
//     bez labelov, §2.8 kardinalita).
//
// Emission seam je loop-level, nie v parseModelResponseExt: tá je pure
// package-level funkcia bez model/role kontextu a jej 4-návratová signatúra má
// 20+ volajúcich (testy) — meniť ju by bolo mimo #330 scope. Loop sites preto
// emitujú s kontextom, ktorý majú (usedModel + bounded role) a úspešnú XML
// konverziu rozpoznajú post-hoc cez pure predikát xmlEnvelopeSignature
// (xml_tolerance.go). agentloop nesmie importovať telemetry (vrstvenie
// §4.5) — cmd adaptér napojí rozhranie na kontraktové countery
// (rovnaká kultúra ako LLMEmptyOutputRecorder / VerifierVerdictRecorder).
//
// Guardy (nil seam, signature pre-check, klasifikácia) žijú V TOMTO súbore, aby
// loop.go emission sites ostali jednoriadkové a decision_points v loop.go
// (ratchet review finding) sa nezvyšovali za meraciu instrumentáciu.

import (
	"context"
	"errors"
	"strings"
)

// Bounded failure class hodnoty pre MetricProtocolParseFailedTotal
// D3). PRESNE tri hodnoty — kardinalita §2.8 ostáva fixná a hodnoty sa musia
// zhodovať s telemetry.ProtocolParseClass* (agentloop nesmie importovať
// telemetry; parita pin v cmd):
//   - free_text      = čistý free-text (ErrFreeTextResponse),
//   - truncated      = odrezaný JSON (nevybalansované zátvorky alebo kanonický
//     "unexpected end of JSON input"),
//   - malformed_json = všetko ostatné (nevalidná obálka, type-error, ...).
//
// XML trieda tu ZÁMERNE nie je: po #330 je XML→envelope konverzia success,
// takže class "xml" by na tomto counteri nikdy nebola emitovaná (mŕtvy label).
const (
	// ProtocolParseClassFreeText — model odpovedal čistým free-textom.
	ProtocolParseClassFreeText = "free_text"
	// ProtocolParseClassMalformedJSON — nevalidná/neúplná JSON obálka (default).
	ProtocolParseClassMalformedJSON = "malformed_json"
	// ProtocolParseClassTruncated — odrezaný JSON (nevybalansované zátvorky).
	ProtocolParseClassTruncated = "truncated"
)

// ProtocolParseRecorder — dve observácie protokolovej vrstvy (D3)
// zlyhanie parsovania s bounded failure class a úspešnú XML konverziu. Všetky
// label hodnoty sú bounded: model pochádza z modelconfig reťazcov / usedModel,
// role z modelconfig.Role* (lead/search/analyze/verify), class z
// ProtocolParseClass* (3 hodnoty). nil seam = no-op (nil-seam kultúra): beh
// bez metriky je byte-identický.
type ProtocolParseRecorder interface {
	// RecordParseFailed — +1 za JEDEN parse failure event (jeden WARN
	// protocol_parse_failed site: sub-agent krok alebo lead turn).
	RecordParseFailed(ctx context.Context, model, role, class string)
	// RecordXMLConverted — +1 za JEDEN úspešne spracovaný XML-signature output
	// (model/role kontext loop seamu; XML obálka → envelope).
	RecordXMLConverted(ctx context.Context, model, role string)
	// RecordDSMLConverted — +1 za JEDEN úspešne spracovaný DSML-signature output
	// (model/role kontext loop seamu; DSML obálka → envelope, AC2).
	RecordDSMLConverted(ctx context.Context, model, role string)
	// RecordAliasHit — +1 za JEDEN alias resolve akcie pred validáciou
	// (AC3). Label alias je bounded uzavretá štvorica
	// {invoke,call,call_tool,tool} z actionAliasTable — emitent ho nikdy
	// nerozšíri o inú hodnotu.
	RecordAliasHit(alias string)
	// RecordUnknownAction — +1 za JEDEN parse failure s neznámou akciou
	// (požiadavka 2). Label action je bounded projekcia
	// UnknownActionLabel: kanonické akcie + kľúče intent tabuľky
	// {memory_write,remember,note}, všetko ostatné → "other".
	RecordUnknownAction(action string)
	// RecordDidacticRepairSuccess — +1 za JEDEN úspešný repair turn, ktorý
	// nasledoval po neznámej akcii (didaktický hint vyústil do platnej
	// obálky; požiadavka 2). Bez labelov.
	RecordDidacticRepairSuccess()
}

// recordProtocolParseFailed — nil-safe most z loop failure site na recorder
// (D3). Klasifikácia do bounded class je v protocolParseFailedClass.
func (l *AgentLoop) recordProtocolParseFailed(ctx context.Context, model, role string, err error, content string) {
	if l.protocolRec == nil {
		return
	}
	l.protocolRec.RecordParseFailed(ctx, model, role, protocolParseFailedClass(err, content))
}

// recordProtocolXMLConverted — nil-safe most z loop success site na recorder
// (D3). Emituje len keď raw output nesie XML envelope signature
// (post-hoc diskriminátor; valid JSON / próza = jeden byte scan a return).
func (l *AgentLoop) recordProtocolXMLConverted(ctx context.Context, model, role, content string) {
	if l.protocolRec == nil || !xmlConvertedInput(content) {
		return
	}
	l.protocolRec.RecordXMLConverted(ctx, model, role)
}

// protocolParseFailedClass — bounded klasifikácia parse failureu
// D3). Poradie rozhoduje: free-text (ErrFreeTextResponse) je vlastná trieda
// ešte pred truncation heuristikou (free-text nemá JSON zátvorky, takže
// unbalancedJSON by ho nikdy nezachytil, ale poradie drží taxonómiu čitateľnú).
// Truncation reuse existujúceho predikátu truncatedInput (protocol.go) — presne
// tá istá hranica, akú používa truncation gate v parseModelResponseExt, takže
// metric class neopisuje inú množinu než produkčné rozhodnutie.
func protocolParseFailedClass(err error, content string) string {
	var freeText *ErrFreeTextResponse
	if errors.As(err, &freeText) {
		return ProtocolParseClassFreeText
	}
	if truncatedInput(strings.TrimSpace(content), err) {
		return ProtocolParseClassTruncated
	}
	return ProtocolParseClassMalformedJSON
}

// xmlConvertedInput — pure post-hoc diskriminátor "raw output je XML obálka"
// (D3). Cheap pre-check najprv (jeden byte scan — normal JSON cesta
// neplatí json.Valid), potom reuse pure predikátu z xml_tolerance.go.
func xmlConvertedInput(raw string) bool {
	if strings.IndexByte(raw, '<') < 0 {
		return false
	}
	return xmlEnvelopeSignature(raw)
}

// dsmlConvertedInput — pure post-hoc diskriminátor "raw output je DSML obálka"
// (AC2). Cheap pre-check najprv (token scan — JSON cesta neplatí
// plný predikát), potom reuse pure predikátu z dsml.go. Vzájomná výlučnosť s
// XML: DSML token stojí medzi '<' a menom prvku, takže xmlEnvelopeSignature
// taký vstup nikdy nezachytí (pin v dsml_test.go).
func dsmlConvertedInput(raw string) bool {
	if !strings.Contains(raw, dsmlToken) {
		return false
	}
	return dsmlEnvelopeSignature(raw)
}

// recordProtocolDSMLConverted — nil-safe most z loop success site na recorder
// (AC2). Emituje len keď raw output nesie DSML envelope signature
// (post-hoc diskriminátor; valid JSON / próza = jeden token scan a return).
func (l *AgentLoop) recordProtocolDSMLConverted(ctx context.Context, model, role, content string) {
	if l.protocolRec == nil || !dsmlConvertedInput(content) {
		return
	}
	l.protocolRec.RecordDSMLConverted(ctx, model, role)
}

// recordProtocolAliasHit — nil-safe most z loop parse site na recorder (issue
// #333 AC3). Emituje len keď raw output skutočne použil alias meno akcie
// (post-hoc diskriminátor aliasActionHit — rovnaká kultúra ako XML/DSML
// diskriminátory: resolve sa deje v pure parseri bez recorder kontextu, seam
// dostáva už hotový bounded label).
func (l *AgentLoop) recordProtocolAliasHit(content string) {
	if l.protocolRec == nil {
		return
	}
	alias, hit := aliasActionHit(content)
	if !hit {
		return
	}
	l.protocolRec.RecordAliasHit(alias)
}

// recordDidacticRepairOutcome — post-hoc most z repair turnu na didaktické
// countery (požiadavka 2). Volá sa JEDNORIADKOVO z runRepairTurn po
// recovery turne; branching (detekcia neznámej akcie, úspech repaire) žije
// TU, aby decision_points v loop.go ostali bez zmeny. Emituje unknown-action
// observáciu vždy, keď repair failure niesol neznámu akciu; didactic-success
// len keď repair turn vrátil platnú obálku (parsed != nil, err == nil).
func (l *AgentLoop) recordDidacticRepairOutcome(repair repairFailure, parsed *ModelResponse, repairErr error) {
	name, unknown := unknownActionFromRepair(repair)
	if !unknown || l.protocolRec == nil {
		return
	}
	l.protocolRec.RecordUnknownAction(UnknownActionLabel(name))
	if repairErr == nil && parsed != nil {
		l.protocolRec.RecordDidacticRepairSuccess()
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
