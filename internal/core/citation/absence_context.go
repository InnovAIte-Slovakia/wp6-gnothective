package citation

// review finding — kontextová assembly pre AbsenceKind klasifikátor.
//
// PREČO export z citation: kontext (tool/query uloženého riadku, typ tvrdenia
// eliminovanej hypotézy, existencia podmetu a aktivita domény z ostatných
// pozitívnych dôkazov, pokrytie okna) skladá VOLAJÚCI — pôvodne výhradne cmd
// adaptér. Runtime partition test v internal/qualityreplay meria TÚ ISTÚ
// klasifikáciu nad korpusom, takže musí použiť TIE ISTÉ deterministické
// helpery; druhý mirror by bol drift (pattern). Layering ostáva
// citation neimportuje agentloop ani store — dostáva plain dáta
// (AbsenceEvidenceRow) a klasifikátor je čistá funkcia.

import (
	"regexp"
	"slices"
	"strings"
)

// AbsenceEvidenceRow — jeden evidence riadok kontextového indexu (plain dáta;
// volajúci ho plní z uloženého evidence riadku).
type AbsenceEvidenceRow struct {
	Tool  string
	Query string
	Raw   []byte
}

// absenceContextRow — interný riadok indexu (tool/query stopa, doména riadku
// a pozitivita).
type absenceContextRow struct {
	tool     string
	query    string
	domain   string
	positive bool
}

// AbsenceEvidenceIndex — pozitívne dôkazy investigácie (tool + query stopa).
type AbsenceEvidenceIndex struct {
	rows []absenceContextRow
}

// NewAbsenceEvidenceIndex — postaví index; pozitívny = payload nie je absence
// ani prázdny stamp (reálny obsah dôkazu). Pozitivita sa počíta TU (jediný
// zdroj), nikdy u volajúceho.
func NewAbsenceEvidenceIndex(rows []AbsenceEvidenceRow) AbsenceEvidenceIndex {
	ix := AbsenceEvidenceIndex{rows: make([]absenceContextRow, 0, len(rows))}
	for _, ev := range rows {
		positive := !IsEmptyEvidence(ev.Raw) &&
			!IsCitableEmpty(ev.Raw) &&
			!IsAbsenceLike(string(ev.Raw))
		ix.rows = append(ix.rows, absenceContextRow{
			tool:     ev.Tool,
			query:    ev.Query,
			domain:   absenceDomainKey(ev.Tool, ev.Query),
			positive: positive,
		})
	}
	return ix
}

// FamilyActive — doména rodiny nástroja je pozorovaná pozitívnym dôkazom.
func (ix AbsenceEvidenceIndex) FamilyActive(family string) bool {
	for _, row := range ix.rows {
		if row.positive && AbsenceToolFamily(row.tool) == family {
			return true
		}
	}
	return false
}

// AnchorActive — podmet tvrdenia je pozorovaný pozitívnym dôkazom (kotva
// v tool alebo query riadku). Match je EXACT-TOKEN (review finding)
// substring „payments" už neaktivuje cudzí subjekt „payments-billing".
func (ix AbsenceEvidenceIndex) AnchorActive(anchor string) bool {
	if anchor == "" {
		return false
	}
	for _, row := range ix.rows {
		if !row.positive {
			continue
		}
		if anchorTokensMatch(row.tool, anchor) || anchorTokensMatch(row.query, anchor) {
			return true
		}
	}
	return false
}

// DomainObserved — doména (kľúč z absenceDomainKey) je pozorovaná pozitívnym
// dôkazom. Litellm doména je per-resource (review finding): pozitívny health
// riadok neaktivuje doménu logs/metrics.
func (ix AbsenceEvidenceIndex) DomainObserved(domain string) bool {
	if domain == "" {
		return false
	}
	for _, row := range ix.rows {
		if row.positive && row.domain == domain {
			return true
		}
	}
	return false
}

// StreamLive — E3: preukazuje, že stream kandidáta ŽIL — v tej
// istej investigácii existuje INÝ NEPRÁZDNY dôkaz toho istého nástroja
// (normalizovaná identita) a toho istého selectora. Kandidát sám je absence,
// takže indexová pozitivita ho vylučuje (nie je to self-match).
//
// Deterministické: prechod je indexový (poradie riadkov indexu), žiadna mapa,
// žiadne I/O, žiadny LLM. „Toto isté okno" je konzervatívne aproximované
// dostupnými dátami: uložený evidence riadok nenese štruktúrované okno, takže
// pozitívny riadok sa počíta len ak jeho query nemá VLASTNÉ explicitné časové
// argumenty (absenceWindowCovers s prázdnym textom = „okno nevieme zúžiť").
func (ix AbsenceEvidenceIndex) StreamLive(tool, query, text string) bool {
	selector := absenceSelectorName(tool, query, text)
	if selector == "" {
		return false
	}
	identity := normalizedToolIdentity(tool)
	for _, row := range ix.rows {
		if !row.positive || normalizedToolIdentity(row.tool) != identity {
			continue
		}
		if absenceSelectorName(row.tool, row.query, "") != selector {
			continue
		}
		if !absenceWindowCovers(row.query, "") {
			continue
		}
		return true
	}
	return false
}

// SelectorNeverReturnedData — FD-2 (addendum 2026-11-06)
// anti-false-elimination guard. Vráti true, keď selector identity (normalizovaný
// nástroj + selector podľa rovnakých pravidiel ako StreamLive) nemá v CELEJ
// investigácii ani jeden neprázdny (pozitívny) evidence riadok. Taká absencia
// nedokazuje nič o svete — selector nikdy nič nevrátil (najčastejšie preklep
// v hodnote labelu), takže nesmie byť protidôkazom.
//
// Rozsah a výnimky (Frozen Spec FD-2):
//   - LEN loki_query/prom_query riadky — ostatné rodiny (tempo/orbit/litellm)
//     guard nemá; ich nula nie je „row-count-zero na selectore".
//   - loki_label_values/loki_label_names sú VYNÄTÉ — ich nula je úplná
//     enumerácia (pozitívny closed-world dôkaz), nie row-count tvrdenie.
//   - prom metric-name (metadata) cesty sú VYNÄTÉ — keď selector nie je
//     labelová hodnota (absenceSelectorName padá na prefix metriky), nula série
//     je práve dôkaz neexistencie meniny; guard by ho nesprávne zhodil.
//   - prázdny selector (query nemá prioritný label) = žiadna identita → false
//     (guard nemá čo porovnať; konzervatívne nemení správanie).
//
// „Celá investigácia" = žiadne okno: na rozdiel od StreamLive sa nevyžaduje
// žiadny vzťah okien — stačí JEDINÝ pozitívny riadok toho istého selectora
// kdekoľvek v investigácii.
func (ix AbsenceEvidenceIndex) SelectorNeverReturnedData(tool, query, text string) bool {
	if !absenceRowCountGuardApplies(tool, query) {
		return false
	}
	selector := absenceLabelSelector(query)
	if selector == "" {
		return false
	}
	identity := normalizedToolIdentity(tool)
	for _, row := range ix.rows {
		if !row.positive || normalizedToolIdentity(row.tool) != identity {
			continue
		}
		if absenceSelectorName(row.tool, row.query, "") == selector {
			return false
		}
	}
	return true
}

// absenceRowCountGuardApplies — guard sa týka len row-count-zero tvrdení
// loki_query/prom_query; label-tool enumerácie a prom metric-name cesty sú
// vynäté (FD-2 exemptions).
func absenceRowCountGuardApplies(tool, query string) bool {
	raw := strings.ToLower(strings.TrimSpace(tool))
	if strings.HasPrefix(raw, absenceLokiLabelToolPrefix) {
		return false
	}
	switch absenceToolFamily(tool) {
	case absenceFamilyLoki:
		return true
	case absenceFamilyProm:
		// Prom selector z LABELOVEJ hodnoty = row-count tvrdenie o entity;
		// selector z meniny metriky = metadata/existenčný dôkaz (vynäté).
		return absenceLabelSelector(query) != ""
	default:
		return false
	}
}

// absenceLabelSelector — selector z LABELOVEJ hodnoty (prioritné poradie
// absenceAnchorPriorityLabels); "" = query nemá prioritný label (prom padá na
// prefix metriky, loki nemá identitu). Rovnaký parser ako absenceSelectorName,
// ale bez rodinného anchor fallbacku — guard potrebuje odlíšiť entity selector
// od meniny metriky.
func absenceLabelSelector(query string) string {
	values := absenceLabelValues(query)
	for _, key := range absenceAnchorPriorityLabels {
		if v := values[key]; v != "" {
			return v
		}
	}
	return ""
}

// absenceAnchorTokenRegexp — token identifikátora pre exact-token match kotvy:
// podčiarknik je ODDELOVAČ (litellm_api → litellm|api, minio_s3_requests_… →
// minio|s3|requests|…), bodka/dvojbodka/pomlčka/lomítko token SPÁJAJÚ —
// „payments-billing" je JEDEN token, takže cudzí subjekt neaktivuje doménu
// (review finding, probe 1i2).
var absenceAnchorTokenRegexp = regexp.MustCompile(`[a-z0-9.:/-]+`)

// anchorTokensMatch — tokenová sekvencia kotvy sa nachádza v tokenoch textu
// (celé tokeny, nie substring): „payments" NESEDÍ na „payments-billing",
// „minio" SEDÍ na „minio_s3_requests_errors_total" (prefix metriky je token).
func anchorTokensMatch(haystack, anchor string) bool {
	tokens := absenceAnchorTokenRegexp.FindAllString(strings.ToLower(haystack), -1)
	want := absenceAnchorTokenRegexp.FindAllString(strings.ToLower(anchor), -1)
	if len(want) == 0 || len(want) > len(tokens) {
		return false
	}
	for i := 0; i+len(want) <= len(tokens); i++ {
		if slices.Equal(tokens[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

// absenceDomainSeparator — oddeľovač rodiny a resource v kľúči domény.
const absenceDomainSeparator = ":"

// absenceLiteLLMResourceArg — názov JSON argumentu, ktorý nesie resource.
const absenceLiteLLMResourceArg = "resource"

// absenceDomainKey — pojem domény, o ktorej query tvrdí niečo. Litellm je
// PER-RESOURCE doména (health ≠ logs ≠ metrics ≠ deployment_health); ostatné
// rodiny ostávajú rodinové (zachované správanie prom/loki/tempo/orbit).
func absenceDomainKey(tool, query string) string {
	family := absenceToolFamily(tool)
	if family != absenceFamilyLiteLLM {
		return family
	}
	return family + absenceDomainSeparator + absenceLiteLLMResource(query)
}

// absenceLiteLLMResource — hodnota argumentu resource z uloženej JSON query;
// chýbajúca/neznáma → prázdny reťazec (vlastná konzervatívna doména — žiadne
// krížové aktivovanie medzi resource).
func absenceLiteLLMResource(query string) string {
	return strings.ToLower(absenceQueryJSONValue(query, absenceLiteLLMResourceArg))
}

// BuildAbsenceContext — zostaví AbsenceContext (tool/query/kind/entity/domain/
// window/stream-live) pre jeden kandidátsky protidôkaz. Volajúci potom zavolá
// ClassifyAbsence(raw, ctx). Kontext sa skladá z DÁT, ktoré dodal volajúci —
// žiadny I/O.
//
// E3: StreamLive sa počíta TU z toho istého indexu (jediný zdroj
// pravidla je AbsenceEvidenceIndex.StreamLive) — produkcia aj qualityreplay
// tak vidia rovnakú klasifikáciu. Kým ho dopočítaval len cmd adaptér, replay
// mal StreamLive vždy false a nový druh absencie sa v replayi nikdy
// neprejavil (§5.1 — gate by meral inertnú vetvu).
func BuildAbsenceContext(raw []byte, tool, query, hypothesisText string, ix AbsenceEvidenceIndex) AbsenceContext {
	text, _ := AbsencePayloadText(raw)
	anchor := absencePrimaryAnchor(tool, query, text)
	family := AbsenceToolFamily(tool)
	entityExists := ix.AnchorActive(anchor)
	domainActive := ix.FamilyActive(family) || entityExists
	if family == absenceFamilyLiteLLM {
		// review finding: litellm doména je PER-RESOURCE — pozitívny health
		// riadok nesmie legitimizovať absenciu v logoch. Doména aj existencia
		// podmetu sa preto berú z per-resource kľúča, nie z rodiny/kotvy.
		domainActive = ix.DomainObserved(absenceDomainKey(tool, query))
		entityExists = domainActive
	}
	return AbsenceContext{
		Tool:           tool,
		Query:          query,
		HypothesisKind: DeriveHypothesisKind(hypothesisText),
		HypothesisText: hypothesisText,
		EntityExists:   entityExists,
		DomainActive:   domainActive,
		WindowCovers:   absenceWindowCovers(query, text),
		StreamLive:     ix.StreamLive(tool, query, text),
		// FD-2 (addendum): guard sa počíta z toho istého indexu —
		// produkcia aj qualityreplay vidia rovnaké pravidlo.
		SelectorNeverReturnedData: ix.SelectorNeverReturnedData(tool, query, text),
	}
}

// absenceAnchorPriorityLabels — poradie label kľúčov, z ktorých sa berie
// podmet tvrdenia (najšpecifickejší prvý). Rovnaký zoznam pre prom aj loki.
var absenceAnchorPriorityLabels = []string{
	"pod", "container", "deployment", "statefulset", "daemonset", "service", "service_name",
	"endpoint", "instance", "job", "app", "resource", "destination_service_name",
	"destination_service", "host", "node", "namespace",
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: service_name doplnený do absenceAnchorPriorityLabels — dominant Loki label tohto klastra; bez neho absenceSelectorName vracial prázdny selector a StreamLive bol vždy false)

// absenceAnchorLabelValue — `key=~?"value"` / `key="value"` v query.
var absenceAnchorLabelValue = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*=\s*~?\s*"([^"]*)"`)

// absenceMetricName — identifikátor metriky (prom).
var absenceMetricName = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)

// absenceNameLiteral — kotva musí byť MENO/hodnota (jeden token bez divokých
// znakov) — regex alternácie sa ako kotva neberú.
var absenceNameLiteral = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

// absenceRegexLiteral — odstráni regex metasyntax z label hodnoty/literálu;
// berie prvú alternáciu (`a|b` → a): `.*csi-snapshotter.*` → csi-snapshotter.
func absenceRegexLiteral(v string) string {
	if i := strings.Index(v, "|"); i >= 0 {
		v = v[:i]
	}
	v = strings.NewReplacer(
		".*", "", ".+", "",
		"^", "", "$", "", "?", "", "+", "",
		"(", "", ")", "", "[", "", "]", "", "{", "", "}", "",
		`\`, "",
	).Replace(v)
	return strings.TrimSpace(v)
}

// absencePrimaryAnchor — deterministická kotva podmetu tvrdenia z (tool,
// query, absence text) — presne jedno meno (pod/container/služba/flow/metric
// prefix/literal), ktoré sa hľadá v pozitívnych dôkazoch investigácie.
// Poradie je pevné: family-špecifická extrakcia → textová fallback.
func absencePrimaryAnchor(tool, query, text string) string {
	anchor := absenceFamilyAnchor(AbsenceToolFamily(tool), query, text)
	if anchor != "" {
		return strings.ToLower(anchor)
	}
	return strings.ToLower(absenceTextAnchor(text))
}

// absenceFamilyAnchor — rodinovo špecifická extrakcia kotvy.
func absenceFamilyAnchor(family, query, text string) string {
	switch family {
	case "orbit":
		return absenceJSONField(query, "flow", absenceTextPrefixValue(text, AbsenceOrbitEmptyRunHistoryPrefix))
	case "prom":
		return absencePromAnchor(query)
	case "loki":
		return absenceLokiAnchor(query)
	case "tempo":
		return absenceTempoAnchor(query, text)
	case "litellm":
		// review finding: kotva litellmu je PER-RESOURCE — rodinné
		// "litellm" by aktivovalo doménu aj zo zdravotného (health) riadku.
		return family + absenceDomainSeparator + absenceLiteLLMResource(query)
	default:
		return ""
	}
}

// absenceJSONField — hodnota JSON poľa v query argumentoch (orbit flow, dns
// hostname); fallback z textu.
func absenceJSONField(query, key, fallback string) string {
	if v := absenceQueryJSONValue(query, key); v != "" {
		return v
	}
	return fallback
}

// absenceQueryJSONValue — `"key":"value"` z query JSON (bez plného parsovania:
// query môže byť aj plain LogQL).
func absenceQueryJSONValue(query, key string) string {
	pattern := regexp.MustCompile(`"` + regexp.QuoteMeta(key) + `"\s*:\s*"([^"]+)"`)
	if m := pattern.FindStringSubmatch(query); m != nil {
		return absenceRegexLiteral(m[1])
	}
	return ""
}

// absenceTextPrefixValue — premenná časť za prefixom kanonického textu
// (`empty run history for X` → X), prvá tokenová hodnota.
func absenceTextPrefixValue(text, prefix string) string {
	if !strings.HasPrefix(text, prefix) {
		return ""
	}
	rest := strings.TrimSpace(strings.TrimPrefix(text, prefix))
	if rest == "" {
		return ""
	}
	return absenceRegexLiteral(strings.Fields(rest)[0])
}

// absencePromAnchor — prom kotva: najšpecifickejší label selector (prioritné
// poradie), inak prefix meno metriky (`minio_s3_…` → minio).
func absencePromAnchor(query string) string {
	values := absenceLabelValues(query)
	for _, key := range absenceAnchorPriorityLabels {
		if v := values[key]; v != "" {
			return v
		}
	}
	return absenceMetricPrefix(query)
}

// absenceLabelValues — mapa label kľúč → hodnota (prvý výskyt, regex
// metasyntax odstránená); prázdne/divoké hodnoty sa vynechávajú.
func absenceLabelValues(query string) map[string]string {
	out := make(map[string]string)
	for _, m := range absenceAnchorLabelValue.FindAllStringSubmatch(query, -1) {
		key := strings.ToLower(m[1])
		if _, seen := out[key]; seen {
			continue
		}
		if v := absenceRegexLiteral(m[2]); absenceNameLiteral.MatchString(v) {
			out[key] = v
		}
	}
	return out
}

// absenceMetricPrefix — najdlhší identifikátor v query s podčiarknikom →
// prefix pred prvým podčiarknikom (`minio_s3_requests_errors_total` → minio).
func absenceMetricPrefix(query string) string {
	best := ""
	for _, name := range absenceMetricName.FindAllString(query, -1) {
		if strings.HasPrefix(name, "_") || len(name) <= len(best) {
			continue
		}
		best = name
	}
	if best == "" {
		return ""
	}
	if i := strings.Index(best, "_"); i > 0 {
		return best[:i]
	}
	return best
}

// absenceLokiAnchor — loki kotva: literal filtra (`|= "x"`), inak najšpecifickejší
// label selector; wildcard `{app=~".+"}` sa preskakuje.
func absenceLokiAnchor(query string) string {
	if m := absenceLokiLiteralQuery.FindStringSubmatch(query); m != nil {
		if v := absenceRegexLiteral(m[1]); absenceNameLiteral.MatchString(v) {
			return v
		}
	}
	values := absenceLabelValues(query)
	for _, key := range absenceAnchorPriorityLabels {
		if v := values[key]; v != "" {
			return v
		}
	}
	return ""
}

// absenceTempoAnchor — tempo kotva: tag hodnota (`service.name=insight` →
// insight) alebo `tag X has no values` → meno tagu.
func absenceTempoAnchor(query, text string) string {
	if v := absenceQueryJSONValue(query, "tag"); v != "" {
		if i := strings.Index(v, "="); i >= 0 {
			return absenceRegexLiteral(v[i+1:])
		}
		return v
	}
	if strings.HasPrefix(text, "tag ") {
		return absenceTextPrefixValue(text, "tag ")
	}
	return ""
}

// absenceTextAnchor — fallback kotva z absence textu: prvá tokenová hodnota za
// kanonickým prefixom.
func absenceTextAnchor(text string) string {
	for _, prefix := range []string{
		AbsencePromZeroSeriesPrefix,
		AbsenceLokiZeroRowsPrefix,
		AbsenceTempoZeroSpansPrefix,
		AbsenceOrbitEmptyRunHistoryPrefix,
	} {
		if v := absenceTextPrefixValue(text, prefix); v != "" {
			return v
		}
	}
	return ""
}

// absenceWindowEcho — echo okna v kanonickom texte (loki: " in from X to Y",
// "in the last …").
var absenceWindowEcho = regexp.MustCompile(`\bin (?:from|the last)\b`)

// absenceWindowArgs — explicitné časové argumenty query (JSON args alebo
// LogQL/zabbix tvary).
var absenceWindowArgs = regexp.MustCompile(`"(?:time_from|time_till|from|to|start|end|window|since|until)"\s*:`)

// absenceWindowCovers — pokrýva okno query tvrdené obdobie? Echo okna v texte
// = áno (producent potvrdzuje, aké okno čítal). Okno iba v query argoch bez
// echo = nevieme (konzervatívne false → partial). Žiadne okno (instant query,
// úplná história flowu) = pokrýva.
func absenceWindowCovers(query, text string) bool {
	if absenceWindowEcho.MatchString(text) {
		return true
	}
	if absenceWindowArgs.MatchString(query) {
		return false
	}
	return true
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: per-resource doména pre litellm — absenceDomainKey/absenceLiteLLMResource/DomainObserved (health riadok neaktivuje logs/metrics doménu) + kotva litellmu odvodená per-resource namiesto hard-coded "litellm"; AnchorActive exact-token (anchorTokensMatch, podčiarknik oddeľuje, pomlčka/bodka spája — "payments" neaktivuje "payments-billing"))
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding requirement: BuildAbsenceContext počíta StreamLive z AbsenceEvidenceIndex.StreamLive — jediný zdroj pravidla pre produkciu aj qualityreplay; replay tak prestal byť E3-inertný a gate meria reálnu vetvu)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding addendum S1: FD-2 anti-false-elimination guard selector_never_returned_data — demócia na partial pred oknom/kind, výnimky label-tool enumerácie a prom metric-name cesty, whole-investigation scope; replay allowlist 50 per-case entries, verdikt+survivors Δ=0)
