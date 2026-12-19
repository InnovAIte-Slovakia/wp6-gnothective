package citation

// AbsenceKind — deterministická klasifikácia ABSENCIE pre účely podloženia
// eliminácie (review finding).
//
// PREČO: plošné pravidlo „absencia nikdy nepodloží elimináciu"
// rezíduum 1a) prestrelilo. Komisia (3/3) potvrdila, že časť
// absence-backed eliminácií je vecne správna (b9a233d9, dc5566b5, f05959e3 —
// PROVEN zostáva), kým iné demócie správne ostávajú (9f81cd52, cd4d2a87).
// Rozdiel nie je v tvare textu, ale v TOM, ČI ABSENCIA NIEČO VYVRACIA:
//
//	absence je konkluzívna ⇔ (existujúci podmet bol pozorovaný) ∧
//	                          (query vidí doménu, o ktorej tvrdí niečo)
//	vacuous ⇔ query nemá zrkadlo tvrdenia (nemôže nič vyvrátiť)
//
// Tento súbor je ČISTÁ funkcia: žiadny LLM, žiadne I/O, žiadny prístup do
// repa. Kontext dodáva VOLAJÚCI (cmd adaptér — cmd/gnothective/
// investigate_adapters.go assembly helpers): tool/query z uloženého evidence
// riadku, HypothesisKind z textu hypotézy (DeriveHypothesisKind nižšie),
// EntityExists/DomainActive z ostatných dôkazov tej istej investigácie a
// WindowCovers z okna query/echo textu. Undeterminovateľný signál →
// konzervatívny fallback `partial` (riadok 7 rozhodovacej tabuľky).
//
// Rozhodovacia tabuľka (každý riadok má dedicated test v absence_kind_test.go;
// review finding P4 tightened —)
//
//	| vstup                                                              | kind                |
//	|--------------------------------------------------------------------|---------------------|
//	| 0 series for <metric> + kind=existence + DomainActive              | falsifies_existence |
//	| orbit empty run history + kind=absence_of_failure                  | falsifies_existence |
//	| count by (…) prom agregácia / loki label enumeration + nula        | closed_world        |
//	| 0 entries/series + živý stream + pomenovaný signál + exact entita  | falsifies_observable_behavior |
//	| … ten istý tvar, ale BEZ meraného COUNTER porovnania (#274)        | partial (empty_without_comparison / baseline_no_significant_deviation / baseline_not_comparable) |
//	| prom filter echo "… returned N series, none matched filter …"      | partial             |
//	| litellm hedge notice ("no DB backend", "cold counters", …)         | partial             |
//	| 0 series for <metric> + kind=absence_of_failure (mimo orbit run)   | partial             |
//	| loki error/failure vyhľadávanie + kind=absence_of_failure          | partial             |
//	| prom 0 series (restarts{pod=~…}) + EntityExists=false              | vacuous             |
//	| loki |= "<názov nástroja>" + kind=origin                           | vacuous             |
//	| 0 entries + WindowCovers=false                                     | partial             |
//	| kanonický absence text bez ďalšieho kontextu                       | partial             |
//
// Hedge notice (review finding): text, ktorý SÁM hovorí, že doména je
// nepozorovateľná („no data (no DB backend or empty window)", „no deployments
// match …", „no per-deployment samples (cold counters or per-deployment metrics
// disabled)"), nikdy nie je protidôkaz — nepozorovateľnosť ≠ vyvrátenie.
// Doména je zároveň PER-RESOURCE pre rodiny s resource dimenziou (litellm):
// aktivita health riadku nelegitimizuje absenciu v logoch/metrics.
//
// PREČO tightened (P4): runtime partition nad korpusom ukázal, že plošné
// „absence_of_failure + podmet pozorovaný → falsifies_existence" un-fliplo
// 9 ďalších reportov, ktoré komisia NEschválila (napr. „app is down" — absencia
// vlastných logov je s tvrdením KONZISTENTNÁ, nie protidôkaz; prom filter echo
// „returned N series, none matched filter" nedokazuje neexistenciu podmetu,
// iba že filter reťazec nesedí). Konkluzívne tvrdenie o neexistencii preto
// vyžaduje EXPLICITNÝ mirror: kind=existence (b9a233d9/f05959e3 komisné
// prípady) alebo orbit run-history enumeráciu (dc5566b5), nie hocijakú
// absenciu v aktívnej doméne.
//
// Priorita pravidiel je pevná (viď ClassifyAbsence): prázdny text → prom
// filter echo → okno → ŽIVÝ STREAM (E3 ustupuje pravidlám
// vacuous/closed_world) → neurčený kind → neaktívna doména → vacuous (origin
// literal, chýbajúci podmet) → closed_world → existence/orbit → partial.
// Non-absence raw (reálny obsah, prázdny stamp bez textu, tool_error obálka)
// → AbsenceNone, resp. partial pre prázdny stamp (nedá sa nič vyvrátiť,
// tvrdenie chýba).

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// AbsenceKind — trieda absencie (bounded enum; stabilné stringy pre report
// diagnostiku absence_kinds[].kind — verejný kontrakt report.json).
type AbsenceKind string

const (
	// AbsenceNone — payload nie je absence (reálny obsah dôkazu).
	AbsenceNone AbsenceKind = "none"
	// AbsenceFalsifiesExistence — absencia vyvracia existenciu tvrdeného
	// javu (podmet existuje, doména je pozorovaná) → konkluzívna.
	AbsenceFalsifiesExistence AbsenceKind = "falsifies_existence"
	// AbsenceClosedWorld — absencia v ÚPLNEJ enumerácii (count by agregácia,
	// label enumeration) → konkluzívna.
	AbsenceClosedWorld AbsenceKind = "closed_world"
	// AbsenceFalsifiesObservableBehavior — absencia v preukázateľne ŽIVOM
	// streame: iný neprázdny dôkaz toho istého nástroja a selectora existuje,
	// dopyt mieri na selhávací signál pomenovaný v hypotéze a výsledok nie je
	// orezaný limitom → konkluzívna pre tvrdenie o POZOROVATEĽNEJ EMISII
	// (E3 kind-nezávislé — rozhoduje predikát, nie HypothesisKind).
	AbsenceFalsifiesObservableBehavior AbsenceKind = "falsifies_observable_behavior"
	// AbsenceVacuous — query nemá zrkadlo tvrdenia (podmet neexistuje, alebo
	// ide o hľadanie názvu nástroja v cudzích logoch) → NIE je protidôkaz.
	AbsenceVacuous AbsenceKind = "vacuous"
	// AbsencePartial — kontext nedovoľuje konkluzívne tvrdenie (chýbajúce
	// okno, neznámy typ hypotézy, neaktívna doména) → NIE je protidôkaz.
	AbsencePartial AbsenceKind = "partial"
)

// conclusiveAbsenceKinds — triedy, pri ktorých absencia PODLOŽÍ elimináciu
// (2.2 gate + 2.3 survivor backing). Jediné miesto pravdy pre tento slovník;
// agentloop dostáva hotové množiny ako DÁTA (nesmie importovať citation).
var conclusiveAbsenceKinds = map[AbsenceKind]struct{}{
	AbsenceFalsifiesExistence:          {},
	AbsenceClosedWorld:                 {},
	AbsenceFalsifiesObservableBehavior: {},
}

// IsConclusiveAbsenceKind — true pre triedy, ktoré smú podložiť elimináciu.
// EXPORTOVANÉ pre cmd adaptér (decider closure v gate seam-e).
func IsConclusiveAbsenceKind(kind AbsenceKind) bool {
	_, ok := conclusiveAbsenceKinds[kind]
	return ok
}

// HypothesisKind — typ tvrdenia hypotézy, ktorý určuje, či má absence zrkadlo
// (bounded enum; hodnoty sú dáta pre ClassifyAbsence, nie report kontrakt).
type HypothesisKind string

const (
	// HypothesisExistence — hypotéza tvrdí existenciu/prítomnosť javu
	// („metrics expose", „logs contain", „IP appears").
	HypothesisExistence HypothesisKind = "existence"
	// HypothesisOrigin — hypotéza tvrdí PÔVOD javu v komponente.
	HypothesisOrigin HypothesisKind = "origin"
	// HypothesisAbsenceOfFailure — hypotéza tvrdí, že príčinou je KONKRÉTNA
	// porucha (crash, unreachable, failure).
	HypothesisAbsenceOfFailure HypothesisKind = "absence_of_failure"
	// HypothesisConfig — hypotéza tvrdí konfiguračnú príčinu.
	HypothesisConfig HypothesisKind = "config"
)

// AbsenceContext — kontext klasifikácie, ktorý skladá VOLAJÚCI (citation
// nesmie čítať repo ani iné evidence riadky). Zero hodnoty = neznámy kontext
// → konzervatívny partial.
type AbsenceContext struct {
	// Tool — kanonické meno nástroja evidence riadku (store.Evidence.Tool /
	// Material.SourceTool; aliasy prom_query/loki_query/… normalizuje
	// ClassifyAbsence cez normalizedToolIdentity).
	Tool string
	// Query — agentom autorovaná query evidence riadku (Material.SourceQuery).
	Query string
	// HypothesisKind — typ tvrdenia eliminovanej hypotézy; "" = neurčený.
	HypothesisKind HypothesisKind
	// HypothesisText — pôvodný text eliminovanej hypotézy. Potrebuje ho
	// predikát assertsObservableFailureSignal (E3): nový druh
	// rozhoduje TEXT, nie HypothesisKind (kind môže byť neurčený — 4 z 18
	// absenčných výsledkov v meraní mali práve prázdny kind).
	HypothesisText string
	// EntityExists — podmet tvrdenia bol pozorovaný v iných (pozitívnych)
	// dôkazoch tej istej investigácie. false pri neurčenom podmete.
	EntityExists bool
	// DomainActive — doména, o ktorej query tvrdí niečo, je v investigácii
	// pozorovaná (iný pozitívny dôkaz tej istej rodiny nástroja alebo toho
	// istého podmetu).
	DomainActive bool
	// WindowCovers — okno query pokrýva tvrdené obdobie (echo okna v
	// kanonickom texte alebo explicitné time args query).
	WindowCovers bool
	// StreamLive — v tej istej investigácii existuje INÝ neprázdny dôkaz
	// toho istého nástroja a toho istého selectora (stream preukázateľne
	// žil). Počíta ho volajúci deterministicky z evidence indexu — žiadny
	// LLM, žiadne I/O (E3). Zero hodnota = nepreukázané.
	StreamLive bool
	// SelectorNeverReturnedData — FD-2 (addendum 2026-11-06): selector
	// identity (normalizovaný nástroj + selector) nemá v CELEJ investigácii ani
	// jeden neprázdny dôkaz. Absencia založená výhradne na počte riadkov tak
	// nedokazuje nič (selector nikdy nič nevrátil — možný preklep v hodnote
	// labelu), preto klasifikáciu demuje na nekonkluzívnu (reason
	// selector_never_returned_data). Počíta ho BuildAbsenceContext z indexu.
	SelectorNeverReturnedData bool
}

// reasons klasifikácie — stabilné snake_case markery pre diagnostiku
// report.absence_kinds[].reason (verejný kontrakt report.json).
const (
	absenceReasonNotAbsence        = "not_absence"
	absenceReasonNoText            = "empty_evidence_without_absence_text"
	absenceReasonWindow            = "window_does_not_cover"
	absenceReasonKindUnknown       = "hypothesis_kind_undetermined"
	absenceReasonDomainInactive    = "domain_not_observed"
	absenceReasonToolNameLiteral   = "no_mirror_tool_name_literal"
	absenceReasonEntityMissing     = "target_entity_not_observed"
	absenceReasonFullEnumeration   = "full_enumeration"
	absenceReasonExistenceObserved = "existence_claim_observed"
	absenceReasonNoSignal          = "no_conclusive_signal"
	// absenceReasonFilterNoMatch — prom filter echo form: séria sa vrátila,
	// filter reťazec nesedel; nedokazuje neexistenciu podmetu (P4 tightening).
	absenceReasonFilterNoMatch = "filter_no_match_not_conclusive"
	// absenceReasonDomainHedge — absence text je hedge notice: deklaruje, že
	// doména je nepozorovateľná („no DB backend", „cold counters", …) —
	// nepozorovateľnosť nie je vyvrátenie (review finding).
	absenceReasonDomainHedge = "domain_unobservable_hedge"
	// absenceReasonNoClassifier — decider nebol dodaný (nil seam): citation
	// nemá kontext → absencia sa správa ako partial (staré správanie).
	absenceReasonNoClassifier = "no_classifier_context"
	// absenceReasonLiveStreamNoMatch — E3: preukázateľne živý
	// stream (iný neprázdny dôkaz toho istého nástroja a selectora) + dopyt
	// na pomenovaný selhávací signál + žiadne záznamy → konkluzívna absencia
	// pozorovateľného správania.
	absenceReasonLiveStreamNoMatch = "live_stream_no_matching_records"
	// absenceReasonSelectorNeverReturnedData — FD-2 (addendum
	// 2026-11-06): anti-false-elimination guard. Absencia založená na počte
	// riadkov, ktorej selector (normalizovaný nástroj + selector) nikdy v celej
	// investigácii nevrátil ani jeden neprázdny dôkaz, NIE JE protidôkaz —
	// klasifikácia sa demuje na nekonkluzívnu (partial).
	absenceReasonSelectorNeverReturnedData = "selector_never_returned_data"
	// absenceReasonEmptyWithoutComparison — #274 (review finding): prázdny/jednobodový
	// výsledok bez MERANÉHO porovnania v tom istom payloade nie je konkluzívna
	// absencia. Aj keď má živý stream a pomenovaný signál (E3 konjunkcie),
	// chýba mu dôkaz, že selector vôbec nosí dáta — taká absencia nesmie
	// vyradiť rivala pre PROVEN (W3 repro: `0 entries for {app="istio-…"} |~
	// "error|fail|…"` + `hint: compare:`).
	absenceReasonEmptyWithoutComparison = "empty_without_comparison"
	// absenceReasonBaselineNotSignificant — #274 (review finding): merané porovnanie
	// prebehlo, ale verdict_hint=SUPPORT (žiadny významný rozdiel voči
	// kontrolnému oknu) — formulácia dotazu nesedela ani na kontrolnom okne,
	// takže absencia je neinformatívna (slabá forma; kill-krok = enumerančný
	// dotaz s pokrytým oknom).
	absenceReasonBaselineNotSignificant = "baseline_no_significant_deviation"
	// absenceReasonBaselineNotComparable — #274 (review finding): meraná baseline
	// hlavička existuje, ale verdict_hint=none (minimum support nesplnené,
	// žiadna porovnateľná séria) — chýba overené N, takže „0" nie je
	// „0 of N s overeným N" (slabá forma).
	absenceReasonBaselineNotComparable = "baseline_not_comparable"
	// AbsenceReasonUnclassifiedAbsenceText — review finding: text nesie
	// negáciu/prázdnotu bez kanonického tvaru a bez merateľného obsahu, takže
	// prichádza z neregistrovanej rodiny nástroja. Fail-closed default:
	// slabá absencia (partial), ktorá nikdy nepodloží elimináciu ani PROVEN.
	// EXPORTOVANÝ — cmd adaptér podľa neho počíta counter
	// gnothective_absence_unclassified_total{tool} (priorita registrácie
	// tvarov pre producentskú rodinu).
	AbsenceReasonUnclassifiedAbsenceText = "unclassified_absence_text"
)

// absenceBaselineVerdictCounter — jediná hodnota verdict_hint, ktorá meranú
// nulu povyšuje na SILNÚ absenciu: |z|>=3 pri splnenom minime supportu
// (ingest.obsVerdictForZ). Kontrolné okno dokazuje, že formulácia dotazu
// zodpovedá reálnym dátam (overené N>0), a incidentné okno je meraná nula s
// významnou odchýlkou — presne tvar „0 of N s overeným N" z #274 Zadanie 1.
// Literál zhodný s ingest.ObsBaselineVerdictCounter (citation nesmie importovať
// ingest — vznikol by cyklus; pin je v testoch).
const absenceBaselineVerdictCounter = "COUNTER"

// absenceBaselineVerdictSupport — merané porovnanie bez významného rozdielu.
// Abenciu NEPOTVRDZUJE (formulácia nesedela ani na kontrolnom okne) → slabá
// forma, kill-krok enumerácia. Zhodné s ingest.ObsBaselineVerdictSupport.
const absenceBaselineVerdictSupport = "SUPPORT"

// absenceBaselineVerdictNone — verdict_hint neporovnateľného porovnania
// (minimum support nesplnené; delta/z = n/a). Zhodné s
// ingest.ObsBaselineVerdictNone. Absenciu nepotvrdzuje — slabá forma.
const absenceBaselineVerdictNone = "none"

// absenceBaselineHeadLine — meraný `baseline:` hlavičkový riadok. JEDINÝ
// producent je ingest.ObsBaselineStat.Line() (tvar `baseline: <okno>
// series=… delta=… z=… n=… verdict_hint=SUPPORT|COUNTER|none`); detekcia je
// preto single-sourced tu a konzumujú ju klasifikátor aj rolový core
// (role.go). `(?m)` — hlavička môže byť prvý riadok viacriadkového payloadu.
var absenceBaselineHeadLine = regexp.MustCompile(`(?m)^baseline: .*verdict_hint=([A-Za-z]+)[ \t]*$`)

// absenceBaselineVerdict — verdict_hint meranej baseline hlavičky, ak payload
// takú hlavičku nesie. Číta NESTRIPOVANÝ text (absenceRawText): `hint:` riadky
// sa z klasifikačného textu odstraňujú, ale `baseline:` hlavička nie je hint.
func absenceBaselineVerdict(raw []byte) (string, bool) {
	text, ok := absenceRawText(raw)
	if !ok {
		return "", false
	}
	m := absenceBaselineHeadLine.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// absenceMeasuredHeadBody — payload tvaru „meraná baseline hlavička + kanonické
// absence telo" (producent: investigate_baseline.obsBaselineHead skladá
// `<head>\n<text>`; telo môže niesť legálne `hint:`/help TAIL riadky).
// Vracia verdict_hint hlavičky. Iný tvar (hlavička bez kanonického tela,
// hlavička až za obsahom) → ok=false — pozitívny payload, ktorý slovo
// „baseline:" len obsahuje, sa NIKDY nepreklasifikuje.
func absenceMeasuredHeadBody(raw []byte) (string, bool) {
	text, ok := absenceRawText(raw)
	if !ok {
		return "", false
	}
	head, body, found := strings.Cut(strings.TrimSpace(text), "\n")
	if !found {
		return "", false
	}
	m := absenceBaselineHeadLine.FindStringSubmatch(head)
	if m == nil || !isCanonicalAbsenceText(strings.TrimSpace(body)) {
		return "", false
	}
	return m[1], true
}

// ClassifyAbsence — deterministická klasifikácia uloženého evidence payloadu
// (JSON alebo plain text) s volajúcim dodaným kontextom. Vracia triedu a
// stabilný dôvod (reason marker pre report diagnostiku). Žiadny stav, žiadne
// I/O; rovnaký vstup → rovnaký výstup.
func ClassifyAbsence(raw json.RawMessage, ctx AbsenceContext) (AbsenceKind, string) {
	shape := classifyAbsenceTextShape(raw)
	if shape.handled {
		return shape.kind, shape.reason
	}
	text := shape.text
	// FD-2 (addendum 2026-11-06) — anti-false-elimination guard
	// absencia založená na počte riadkov nemá váhu, keď jej selector nikdy v
	// celej investigácii nič nevrátil (preklep v hodnote labelu = prázdny
	// výsledok bez vypovedacej hodnoty). Beží ZA textovou fázou (neabsence,
	// prázdny stamp, filter echo a hedge notice majú vlastné pravidlá), ale
	// PRED oknom/kind/doménou — guard je globálny fakt o selectore, nie
	// lokálne pravidlo o tvare tvrdenia. Label-tool enumerácie a prom
	// metric-name (metadata) cesty sú vynäté v indexovom predikáte.
	if ctx.SelectorNeverReturnedData {
		return AbsencePartial, absenceReasonSelectorNeverReturnedData
	}
	if !ctx.WindowCovers {
		return AbsencePartial, absenceReasonWindow
	}
	// E3 — DEC-2 (ratifikované): vetva ide ZA WindowCovers a PRED
	// `HypothesisKind == ""` fallback. Design §E3 bod 3 doslovne žiada „pred
	// kind fallback, až za WindowCovers/DomainActive"; živé poradie je ale
	// WindowCovers → kind fallback → DomainActive, takže „za DomainActive"
	// nie je splniteľné bez preusporiadania rozhodnutí, ktoré menia správanie.
	// Predikát je kind-NEZÁVISLÝ (commit b82a8c6), takže poradie voči kind
	// vetve nič nemení — všetky 5 konjunkcií si vetva overuje sama.
	//
	// PRECEDENCIA (oprava po pipeline 4020): špecifické pravidlá
	// nižšie klasifikujú absenciu PRESNEJŠIE než živý stream — názov nástroja
	// v cudzích logoch nemá zrkadlo tvrdenia (vacuous) a úplná enumerácia je
	// konkluzívna sama o sebe (closed_world). E3 im preto ustupuje explicitnou
	// gardou; bez nej prepísala ich verdikt (loki_tool_name_literal_vacuous).
	if kind, reason, decided := absenceObservableBehaviorOutcome(ctx, text, raw); decided {
		return kind, reason
	}
	if ctx.HypothesisKind == "" {
		return AbsencePartial, absenceReasonKindUnknown
	}
	if !ctx.DomainActive {
		return AbsencePartial, absenceReasonDomainInactive
	}
	if isToolNameLiteralSearch(ctx) {
		return AbsenceVacuous, absenceReasonToolNameLiteral
	}
	if isFullEnumeration(ctx) {
		return AbsenceClosedWorld, absenceReasonFullEnumeration
	}
	if !ctx.EntityExists {
		return AbsenceVacuous, absenceReasonEntityMissing
	}
	switch ctx.HypothesisKind {
	case HypothesisExistence:
		return AbsenceFalsifiesExistence, absenceReasonExistenceObserved
	case HypothesisAbsenceOfFailure:
		// Jediná absence_of_failure trieda, ktorá smie vyvrátiť tvrdenie, je
		// prázdna história behov flowu (orbit_executions): zlyhanie by sa
		// prejavilo ako BEH, takže prázdna história je jeho priamy mirror.
		// Ostatné failure-absence (error search v logoch, chýbajúca metrika)
		// sú konzervatívne partial — absencia vlastných logov je s tvrdením
		// „X je down" konzistentná, nie protidôkaz (P4 tightening).
		if isOrbitRunHistoryAbsence(ctx, text) {
			return AbsenceFalsifiesExistence, absenceReasonExistenceObserved
		}
		return AbsencePartial, absenceReasonNoSignal
	default:
		return AbsencePartial, absenceReasonNoSignal
	}
}

// absenceTextShape — výsledok textovej fázy klasifikácie: text absencie plus
// hotová trieda a dôvod, ak o nich rozhodol už tvar textu (handled=true).
type absenceTextShape struct {
	text    string
	kind    AbsenceKind
	reason  string
	handled bool
}

// classifyAbsenceTextShape — rozhodnutia, ktoré vyplývajú výhradne z tvaru
// textu absencie: prázdny stamp, nekanonický text, prom filter echo a hedge
// notice (review finding). handled=false znamená, že triedu určí až
// kontext (okno, typ tvrdenia, doména, podmet).
func classifyAbsenceTextShape(raw json.RawMessage) absenceTextShape {
	text, hasText := absenceKindText(raw)
	if !hasText || text == "" {
		if IsEmptyEvidence(raw) {
			// Prázdny stamp ({"text":"","empty":true} / biele miesto): tool
			// zbehol, nič nevrátil, ale neniesol žiadne porovnateľné tvrdenie
			// — nedá sa nič vyvrátiť.
			return absenceTextShape{kind: AbsencePartial, reason: absenceReasonNoText, handled: true}
		}
		return absenceTextShape{kind: AbsenceNone, reason: absenceReasonNotAbsence, handled: true}
	}
	if !isCanonicalAbsenceText(text) {
		return absenceTextShape{text: text, kind: AbsenceNone, reason: absenceReasonNotAbsence, handled: true}
	}
	if absencePromFilterNoMatch(text) {
		// P4 tightening: prom filter echo nedokazuje neexistenciu podmetu —
		// séria sa vrátila, iba filter reťazec nesedel. Nikdy protidôkaz.
		return absenceTextShape{text: text, kind: AbsencePartial, reason: absenceReasonFilterNoMatch, handled: true}
	}
	if absenceHedgeNotice(text) {
		// review finding: hedge notice sám deklaruje nepozorovateľnosť
		// domény (bez DB backendu, vypnuté metriky, studené countery) —
		// taká absencia nič nevyvracia, bez ohľadu na okno alebo typ tvrdenia.
		return absenceTextShape{text: text, kind: AbsencePartial, reason: absenceReasonDomainHedge, handled: true}
	}
	return absenceTextShape{text: text}
}

// isOrbitRunHistoryAbsence — prázdna história behov flowu (orbit_executions)
// je explicitný mirror tvrdenia o zlyhaní behu: decision table row 2.
func isOrbitRunHistoryAbsence(ctx AbsenceContext, text string) bool {
	return absenceToolFamily(ctx.Tool) == absenceFamilyOrbit &&
		strings.HasPrefix(text, AbsenceOrbitEmptyRunHistoryPrefix)
}

// AbsenceToolFamily — EXPORTOVANÉ pre cmd adaptér (review finding kontext assembly)
// rodina nástroja normalizovaná rovnako ako v klasifikátore (prom/loki/tempo/
// orbit/litellm/other). Adaptér ju porovnáva pri DomainActive indexe.
func AbsenceToolFamily(tool string) string {
	return absenceToolFamily(tool)
}

// AbsencePayloadText — EXPORTOVANÉ pre cmd adaptér: text absence payloadu
// (textová obálka/JSON string/plain text) a príznak, či payload textový tvar
// vôbec má. Jediná definícia extrakcie — adaptér nesmie mať druhé zrkadlo.
func AbsencePayloadText(raw []byte) (string, bool) {
	return absenceKindText(raw)
}

// absenceKindText — vytiahne text z payloadu: textová obálka (vrátane
// viac-kľúčovej s "empty"), JSON string alebo plain text. Iné tvary → false.
// D4: hint: riadky sa pred vrátením stripujú — discovery metadata
// nesmú vstúpiť do žiadneho absence predikátu (okno, signál, kotva); výsledná
// klasifikácia je pre hint-bearing aj hint-less payload identická.
//
// review finding: PAYLOAD-LAYER čítanie textu jediného klasifikačného core
// citation.PayloadRoleOf — nie samostatná taxonómia; správanie nezmenené.
// #274 (review finding): extrakcia textu je single-sourced v absenceRawText — merané
// baseline predikáty (absenceBaselineVerdict/absenceMeasuredHeadBody) potrebujú
// NESTRIPOVANÝ text, strip robí až táto funkcia (bajtová parita so stavom pred
// #274: `strings.TrimSpace(StripHintLines(text))`).
func absenceKindText(raw []byte) (string, bool) {
	text, ok := absenceRawText(raw)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(StripHintLines(text)), true
}

// absenceRawText — textová projekcia payloadu BEZ stripu hint riadkov: textová
// obálka (JSON objekt s "text"), JSON string alebo plain text. Ne-JSON pole /
// číslo / null a objekt bez textového kľúča → ok=false. Jediný zdroj extrakcie
// textu (absenceKindText aj merané baseline predikáty).
func absenceRawText(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return string(trimmed), true // plain text (nie JSON)
	}
	switch t := v.(type) {
	case string:
		return t, true
	case map[string]any:
		text, ok := t["text"].(string)
		if !ok {
			return "", false
		}
		return text, true
	default:
		return "", false // null / pole / číslo nemajú textový tvar
	}
}

// absenceLokiLabelToolPrefix — prefix kanonických loki label nástrojov
// (loki_label_values, loki_label_names); ich nula je úplná enumerácia.
const absenceLokiLabelToolPrefix = "loki_label"

// absenceToolFamilies — rodina nástroja pre rozhodnutia klasifikátora.
const (
	absenceFamilyProm    = "prom"
	absenceFamilyLoki    = "loki"
	absenceFamilyTempo   = "tempo"
	absenceFamilyOrbit   = "orbit"
	absenceFamilyLiteLLM = "litellm"
	absenceFamilyOther   = "other"
)

// absenceToolFamily — normalizuje kanonické aj alias tool meno na rodinu
// (sourceidentity.go normalizedToolIdentity: prom_query → prometheus).
// Nerozpoznaný tool → "other" (žiadne špeciálne pravidlo → partial).
func absenceToolFamily(tool string) string {
	id := normalizedToolIdentity(tool)
	switch {
	case strings.HasPrefix(id, "prom"):
		return absenceFamilyProm
	case strings.HasPrefix(id, absenceFamilyLoki):
		return absenceFamilyLoki
	case strings.HasPrefix(id, "tempo"):
		return absenceFamilyTempo
	case strings.HasPrefix(id, "orbit"):
		return absenceFamilyOrbit
	case strings.HasPrefix(id, "litellm"):
		return absenceFamilyLiteLLM
	default:
		return absenceFamilyOther
	}
}

// absenceLokiLiteralQuery — loki filter `|= "x"` / `|~ "x"` s neprázdnym
// literálom. Jediný zdroj detekcie pre vacuous pravidlo aj pre anchor
// extrakciu adaptéra (adaptér volá tento predikát).
var absenceLokiLiteralQuery = regexp.MustCompile(`\|[=~]\s*"([^"]*)"`)

// absenceSingleTokenName — literál vyzerá ako MENO (tool/komponenta/tag):
// jeden token bez medzier a bez divokých znakov. Regex alternácie a groupy
// (napr. `(?i)error|reset`) nie sú meno → klasifikujú sa ďalej.
var absenceSingleTokenName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// isToolNameLiteralSearch — loki literal search s meno-tvarom literálom.
// Zrkadlo tvrdenia „pôvod javu" NIE je prítomnosť názvu nástroja v cudzích
// logoch — taká absence nič nevyvracia (decision table row 5).
func isToolNameLiteralSearch(ctx AbsenceContext) bool {
	if ctx.HypothesisKind != HypothesisOrigin {
		return false
	}
	if absenceToolFamily(ctx.Tool) != absenceFamilyLoki {
		return false
	}
	m := absenceLokiLiteralQuery.FindStringSubmatch(ctx.Query)
	if m == nil {
		return false
	}
	return absenceSingleTokenName.MatchString(strings.TrimSpace(m[1]))
}

// isFullEnumeration — query enumeruje CELÚ doménu (count by agregácia v prom,
// loki label enumeration). Nula v úplnej enumerácii je konkluzívna
// (decision table row 3).
func isFullEnumeration(ctx AbsenceContext) bool {
	switch absenceToolFamily(ctx.Tool) {
	case absenceFamilyProm:
		q := strings.TrimSpace(strings.ToLower(ctx.Query))
		return strings.HasPrefix(q, "count by") || strings.HasPrefix(q, "count(")
	case absenceFamilyLoki:
		// POZOR: normalizedToolIdentity mapuje loki_label_values/names na
		// "loki" (alias), takže enumeráciu deteguje RAW meno nástroja
		// (absenceLokiLabelToolPrefix), nie normalizovaná identita.
		raw := strings.ToLower(strings.TrimSpace(ctx.Tool))
		return strings.HasPrefix(raw, absenceLokiLabelToolPrefix)
	case absenceFamilyOrbit:
		// orbit_executions enumeruje úplnú históriu behov flowu — prázdna
		// história je konkluzívna pre tvrdenie o zlyhaní behu (row 2), pre
		// ostatné typy ju klasifikátor nechá na kind pravidlách nižšie.
		return false
	default:
		return false
	}
}

// absenceSpecificKindRule — pravidlá, ktoré majú prednosť pred E3 vetvou
// (oprava po pipeline 4020). Názov nástroja v cudzích logoch
// nemá zrkadlo tvrdenia (vacuous) a úplná enumerácia je konkluzívna sama
// o sebe (closed_world); obe klasifikujú absenciu presnejšie než živý stream.
// E3 vetva leží podľa DEC-2 pred nimi, takže bez tejto gardy im prepisuje
// verdikt — vymenované pravidlo sa nesmie stať závislým na poradí.
func absenceSpecificKindRule(ctx AbsenceContext) bool {
	return isToolNameLiteralSearch(ctx) || isFullEnumeration(ctx)
}

// Rodiny pomenovaných selhávacích signálov E3.
const (
	absenceSignalError     = "error"
	absenceSignalFailure   = "failure"
	absenceSignalCrash     = "crash"
	absenceSignalTimeout   = "timeout"
	absenceSignalException = "exception"
)

// absenceObservableSignalMarkers — deterministické keyword pravidlá pre
// pomenovanú EMISIU selhania v TEXTE (E3 word-boundary regex
// žiadny LLM). Poradie je pevné — prvá zhoda určuje rodinu signálu, ktorú
// musí dopyt mieriť ROVNAKO. „unreachable"/„down"/„refused" tu zámerne
// chýbajú: sieťové ticho môže znamenať výpadok, nie protidôkaz — také
// hypotézy ostávajú nekonkluzívne (design §E3 bod 5).
var absenceObservableSignalMarkers = []struct {
	family string
	re     *regexp.Regexp
}{
	{absenceSignalError, regexp.MustCompile(`\berrors?\b`)},
	{absenceSignalFailure, regexp.MustCompile(`\bfail(?:s|ed|ing|ures?)?\b`)},
	{absenceSignalCrash, regexp.MustCompile(`\bcrash(?:es|ed|ing)?\b|\bcrashloop\b`)},
	{absenceSignalTimeout, regexp.MustCompile(`\btimeouts?\b|\btimed out\b`)},
	{absenceSignalException, regexp.MustCompile(`\bexceptions?\b`)},
}

// absenceObservableSignal — rodina pomenovaného selhávacieho signálu v texte
// ("" = text signál nemenuje).
func absenceObservableSignal(text string) string {
	lower := strings.ToLower(text)
	for _, marker := range absenceObservableSignalMarkers {
		if marker.re.MatchString(lower) {
			return marker.family
		}
	}
	return ""
}

// assertsObservableFailureSignal — E3 predikát (design §E3 bod 5
// spresnené commitom b82a8c6): text hypotézy pomenúva pozorovateľnú emisiu
// selhania (error/failure/crash/timeout/exception) A entitu, na ktorú dopyt
// mieri, pričom dopyt explicitne mieri na TEN ISTÝ signál — nie na voľný text.
// Nezávislé od HypothesisKind: hypotézy o origin/config predikát nenaplnia
// (nemajú selhávací signál), „X je nedostupný" tiež nie (sieťové ticho).
//
// review finding: PAYLOAD-LAYER predikát vnútri klasifikačného core
// (ClassifyAbsence → PayloadRoleOf, E3 vetva) — nie samostatná taxonómia;
// správanie nezmenené.
func assertsObservableFailureSignal(ctx AbsenceContext, text string) bool {
	signal := absenceObservableSignal(ctx.HypothesisText)
	if signal == "" || absenceObservableSignal(ctx.Query) != signal {
		return false
	}
	selector := absenceSelectorName(ctx.Tool, ctx.Query, text)
	return selector != "" && anchorTokensMatch(ctx.HypothesisText, selector)
}

// absenceSelectorName — meno SELECTORA query (entita, na ktorú sa dopyt pýta):
// label hodnota podľa priority (prom/loki), inak rodinná kotva. Filter literál
// (`|= "error"`) sa NEBERIE — to je signál, nie entita (na rozdiel od
// absencePrimaryAnchor, ktorý pre loki preferuje práve literál).
func absenceSelectorName(tool, query, text string) string {
	family := absenceToolFamily(tool)
	if family != absenceFamilyLoki {
		return absenceFamilyAnchor(family, query, text)
	}
	values := absenceLabelValues(query)
	for _, key := range absenceAnchorPriorityLabels {
		if v := values[key]; v != "" {
			return v
		}
	}
	return ""
}

// absenceTruncatedMarker — textový marker orezania výsledku (design §E3 bod 4:
// „žiadne „… truncated"").
var absenceTruncatedMarker = regexp.MustCompile(`(?i)\btruncated\b`)

// absenceResultLimitTruncated — E3 podmienka „výsledok nie je orezaný limitom":
// tri deterministické detektory — DS-08 storage head-obálka
// (StoredRawTruncated), tail-keep hlavička (textutil.TailKeepTruncated)
// a textový marker. Orezaný výsledok nedokazuje, že záznamy neexistujú.
func absenceResultLimitTruncated(raw []byte, text string) bool {
	if StoredRawTruncated(raw) || textutil.TailKeepTruncated(text) {
		return true
	}
	return absenceTruncatedMarker.MatchString(text)
}

// absenceObservableBehaviorFalsified — E3 5-konjunkčný predikát
// nového druhu; všetky musia platiť, inak dnešné správanie:
//  1. StreamLive — iný neprázdny dôkaz toho istého nástroja a selectora,
//  2. assertsObservableFailureSignal — pomenovaný signál v hypotéze aj dopyte,
//  3. EntityExists — podmet bol pozorovaný (exact-token, #241),
//  4. výsledok nie je orezaný limitom,
//  5. WindowCovers — okno pokrýva tvrdené obdobie.
//
// Vydelené z ClassifyAbsence kvôli kognitívnej komplexite (go:S3776) a dĺžke
// funkcie (funlen 50) — ClassifyAbsence ostáva plytká.
func absenceObservableBehaviorFalsified(ctx AbsenceContext, text string, raw []byte) bool {
	if !ctx.StreamLive || !ctx.WindowCovers || !ctx.EntityExists {
		return false
	}
	if absenceResultLimitTruncated(raw, text) {
		return false
	}
	return assertsObservableFailureSignal(ctx, text)
}

// absenceObservableBehaviorOutcome — E3 verdikt s #274 (review finding)
// carve-outom: absencia pozorovateľného správania smie byť KONKLUZÍVNA len
// s MERANÝM podložením v TOM ISTOM payloade (baseline hlavička s
// verdict_hint=COUNTER — kontrola formulácie dotazu + meraná nula). Prázdny
// alebo jednobodový výsledok bez porovnania (aj keď má živý stream a pomenovaný
// signál) je SLABÁ absencia; taká absencia nesmie vyradiť rivala pre PROVEN
// (#274 Zadanie 1/2, W3 repro). decided=false = E3 vetva nerozhoduje
// (špecifické pravidlo má prednosť alebo predikát nie je splnený) a
// klasifikácia pokračuje pôvodným poradím.
func absenceObservableBehaviorOutcome(ctx AbsenceContext, text string, raw []byte) (AbsenceKind, string, bool) {
	if absenceSpecificKindRule(ctx) || !absenceObservableBehaviorFalsified(ctx, text, raw) {
		return "", "", false
	}
	kind, reason := absenceMeasuredStrength(raw)
	return kind, reason, true
}

// absenceMeasuredStrength — #274 (review finding) jediné mapovanie meraného porovnania
// na silu absencie (zdieľané klasifikátorom aj rolovým core):
//   - verdict_hint=COUNTER + splnený min. support ⇒ SILNÁ (tvar „0 of N
//     s overeným N": kontrolné okno overuje formuláciu, incidentné je meraná nula),
//   - verdict_hint=SUPPORT ⇒ slabá (žiadny významný rozdiel; formulácia nesedela
//     ani v kontrolnom okne) — reason baseline_no_significant_deviation,
//   - verdict_hint=none ⇒ slabá (chýba porovnateľná séria / overené N) —
//     reason baseline_not_comparable,
//   - žiadna meraná hlavička (len prázdny/jednobodový výsledok, prípadne
//     `hint: baseline no samples` / `baseline: unavailable`) ⇒ slabá —
//     reason empty_without_comparison.
func absenceMeasuredStrength(raw []byte) (AbsenceKind, string) {
	verdict, measured := absenceBaselineVerdict(raw)
	switch {
	case !measured:
		return AbsencePartial, absenceReasonEmptyWithoutComparison
	case verdict == absenceBaselineVerdictCounter:
		return AbsenceFalsifiesObservableBehavior, absenceReasonLiveStreamNoMatch
	case verdict == absenceBaselineVerdictSupport:
		return AbsencePartial, absenceReasonBaselineNotSignificant
	default:
		return AbsencePartial, absenceReasonBaselineNotComparable
	}
}

// absenceKindMarkers — deterministické keyword pravidlá pre HypothesisKind
// (documented marker lists; word-boundary regex, žiadny LLM). Poradie je
// pevné: origin → config → absence_of_failure → existence (prvá zhoda
// vyhráva). Markery sú anglické, lebo hypotézy v korpuse aj promptoch sú
// anglické; nezhoda → "" (partial fallback).
var absenceKindMarkers = []struct {
	kind HypothesisKind
	re   *regexp.Regexp
}{
	{HypothesisOrigin, regexp.MustCompile(`\b(originates?|source of|sole source|emitted by|produced by|came from|comes from)\b`)},
	{HypothesisConfig, regexp.MustCompile(`\b(config|configuration|configured|scraping|scrape|annotation|setting|flag|enabled|disabled|policy|threshold)\b`)},
	{HypothesisAbsenceOfFailure, regexp.MustCompile(`\b(fails?|failed|failing|failure|failures|crash(es|ed|ing)?|crashloop|restarts?|restarted|restarting|unreachable|timeouts?|timed out|down|refused|refuses|exhausts?|exhausted|exhaustion)\b`)},
	{HypothesisExistence, regexp.MustCompile(`\b(appears?|appeared|exists?|existed|present|contains?|contained|has|have|exposes?|exposed|records?|recorded|returns?|returned|metrics?|series|logs?|traces?|running|healthy)\b`)},
}

// DeriveHypothesisKind — deterministické odvodenie typu tvrdenia z textu
// hypotézy (marker pravidlá vyššie; dokumentované v komentári pri
// absenceKindMarkers). Prázdny text alebo žiadna zhoda → "" (volajúci
// klasifikuje ako partial — konzervatívne).
func DeriveHypothesisKind(text string) HypothesisKind {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return ""
	}
	for _, marker := range absenceKindMarkers {
		if marker.re.MatchString(lower) {
			return marker.kind
		}
	}
	return ""
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P4: rozhodovacia tabuľka tightened — falsifies_existence len pre kind=existence alebo orbit run-history; prom filter-echo ("returned N series, none matched filter") je partial; dôvod: runtime partition un-flipl 9 reportov, ktoré komisia NEschválila (absencia vlastných logov je konzistentná s "X je down", filter echo nedokazuje neexistenciu podmetu))
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: rozhodovacia tabuľka + riadok "litellm hedge notice → partial" a poznámka o per-resource doméne; nový reason marker domain_unobservable_hedge — hedge notice (nepozorovateľnosť domény) nikdy nepodloží elimináciu)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (textová fáza klasifikácie vytiahnutá do classifyAbsenceTextShape (absenceTextShape) — cyklomatická komplexita ClassifyAbsence klesla z 16 na ~11 bez zmeny správania; dôvod: lint-advisory gocyclo 16 > 15)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (D4: absenceKindText stripuje hint: riadky (citation.StripHintLines) — verifier absence predikáty (okno/signál/kotva) nevidia discovery metadata; verdikt s hintom == bez hintu)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
