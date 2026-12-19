package main

// D4 (review finding): hint blok prázdneho tool výsledku — deterministický
// formát discovery metadát (Frozen Spec: 600 B / 1200 B stropy, try ≤200 B,
// max 3 kandidáti, max 4 label kľúče × 3 príklady, cause enum, žiadne float
// skóre, žiadny timestamp v tele).
//
// Kontrakt (binding):
//   - TRIGGER: len status=success + prázdny výsledok (0 sérií/0 riadkov/
//     empty:true). 4xx/5xx/timeout nesú isError → hint sa NEgeneruje (handlery
//     vracajú chybu skôr, než sa hint vôbec skladá).
//   - UMIESNENIE: hint riadky žijú VÝHRADNE vnútri "text" poľa citovateľnej
//     prázdnej obálky ako TAIL blok (prefix citation.HintLinePrefix). NIKDY
//     nový JSON kľúč — IsCitableEmpty by viac-kľúčový JSON odmietol.
//   - ZDROJ KANDIDÁTOV: už vyrenderovaný `label help:` blok (fetchSelectorLabelHelp
//     výstup, krok 2.1) — žiadny druhý fetch (E5 keyed cache hit-count testy
//     ostávajú Δ=0) ani druhý parser selector kľúčov (citation.AbsenceQueryLabelKeys).
//   - DETERMINIZMUS: kandidáti total desc → meno asc; similarity LEN buckety
//     exact/prefix/edit1; príklady zoradené; žiadny "now" v tele.
//
// Hint NIE je dôkaz: verifier ho stripuje (citation.StripHintLines v
// absenceKindText) a result_hash sa počíta z payloadu bez hint bloku
// (stripHintPayload v investigate_adapters.go).

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

const (
	// hintTotalMaxBytes — tvrdý strop textu: hint blok ≤600 + help blok ≤600
	// (obsHelpBlockMaxBytes) = 1200 B bez ďalšieho skladania.
	hintTotalMaxBytes = 1200
	// hintBlockMaxBytes — tvrdý strop hint bloku (Frozen Spec bod 3) = polovica
	// celkového stropu textu.
	hintBlockMaxBytes = hintTotalMaxBytes / 2
	// hintTryMaxBytes — strop riadku "hint: try:" (Frozen Spec bod 3).
	hintTryMaxBytes = 200
	// hintTargetMaxBytes — strop echo cieľa v cause riadku (bounded riadok).
	hintTargetMaxBytes = 240
	// hintMaxCandidates — max kandidátov did_you_mean.
	hintMaxCandidates = 3
	// hintMaxLabelKeys — max label kľúčov v riadku labels.
	hintMaxLabelKeys = 4
	// hintMaxLabelExamples — max príkladov hodnôt na kľúč.
	hintMaxLabelExamples = 3
	// Prefixy riadkov (EXACT tvary podľa Frozen Spec bodu 4).
	hintDidYouMeanPrefix = citation.HintLinePrefix + "did_you_mean: "
	hintLabelsPrefix     = citation.HintLinePrefix + "labels: "
	hintWindowPrefix     = citation.HintLinePrefix + "window: "
	hintTryPrefix        = citation.HintLinePrefix + "try: "
	// hintEmptyFmt — riadok "hint: empty — cause=<enum> (target)".
	hintEmptyFmt = citation.HintLinePrefix + "empty — cause=%s (%s)"
	// hintNoDataWindowText — deterministická window rada pre no_data_window.
	hintNoDataWindowText = "widen from/to (default 30m may hide slow activity)"
	// note 10866: baseline nudge riadok — EMPTY alebo ONE-POINT
	// výsledok musí primitive spraviť viditeľným (0/384 dôkazových dotazov
	// použilo baseline). VLASTNÝ prefix (nie hint: try:), aby počet try
	// riadkov ostal 1. Okno 6h je validné (ParseObsBaseline ≤168h).
	hintBaselineNudgePrefix = citation.HintLinePrefix + "compare: "
	hintBaselineNudgeText   = "add baseline=6h to the same query (shifted control window, max 168h)"
	// Similarity buckety (nikdy float skóre).
	hintBucketExact  = "exact"
	hintBucketPrefix = "prefix"
	hintBucketEdit1  = "edit1"
	// Separátery riadkov hint bloku (S1192: jeden literál pre každý).
	hintExampleSep  = ", "
	hintLabelSep    = "; "
	hintKeyValueSep = ": "
	hintBucketFmt   = "%s (%s)"
	hintEllipsis    = "…"
	// hintLabelHelpRe — parsovanie VLASTNÉHO `label help:` riadku (rovnaký tvar
	// renderuje buildObsHelpBlock): "<key>: <n>[+] values, e.g. <examples>".
	hintLabelHelpRe = `^label help: ([^:]+): (\d+)(\+?) values, e\.g\. (.*)$`
	// hintMetricHelpMarker — prítomnosť metric help bloku v už vyrenderovanom
	// help stringu (prom metadata cesta).
	hintMetricHelpMarker = "metric help: "
	// LogQL pipe v prom_query / PromQL agregácia v loki_query = deterministický
	// signál unsupported_query (nástroj tú syntax nepozná).
	hintPromPipeMatch = "|="
	hintPromPipeRegex = "|~"
	hintLokiPromAggBy = "count by"
	hintLokiPromSumBy = "sum by"
	// zabbixMethodProblemGet — primárny read op zabbix_api (default method);
	// jediný literál pre handler aj hint text (S1192).
	zabbixMethodProblemGet = "problem.get"
)

var hintLabelHelpPattern = regexp.MustCompile(hintLabelHelpRe)

// hintCause — uzavretý enum príčin prázdneho výsledku (Frozen Spec bod 5).
type hintCause string

const (
	hintCauseUnknownTarget    hintCause = "unknown_target"
	hintCauseBadLabelValue    hintCause = "bad_label_value"
	hintCauseNoDataWindow     hintCause = "no_data_window"
	hintCauseNoLabelMatch     hintCause = "no_label_match"
	hintCauseUnsupportedQuery hintCause = "unsupported_query"
)

// hintCandidate — jeden did_you_mean kandidát (meno + similarity bucket +
// total pre deterministické poradie total desc → meno asc).
type hintCandidate struct {
	name   string
	bucket string
	total  int
}

// hintLabel — objavené hodnoty jedného label kľúča: total = počet hodnôt,
// ktoré zdroj nahlásil; complete = príklady sú ÚPLNÁ množina (total == počet
// príkladov) — len vtedy sa dá nezhoda hodnoty dokázať deterministicky.
type hintLabel struct {
	key      string
	values   []string
	total    int
	complete bool
}

// emptyHintPlan — deterministický plán hint bloku (pred renderom).
type emptyHintPlan struct {
	cause      hintCause
	labels     []hintLabel
	didYouMean []hintCandidate
	window     string
	try        string
	// baselineNudge — pridať riadok baseline nudge (note 10866)
	// false = baseline argument použil vlastnú #269 machinery, nudge sa nedáva.
	baselineNudge bool
}

// emptyHintSignals — vstupy klasifikácie (čisté dáta, žiadne I/O).
type emptyHintSignals struct {
	Tool          string
	Query         string
	Help          string // už vyrenderovaný TAIL help blok ("" = nedostupný)
	Unsupported   bool   // syntakticky nepodporovaný tvar query
	TargetUnknown bool   // menovaný cieľ nie je v discovery zdroji
}

// obsEmptyHintSuffix — TAIL hint blok pre úspešný PRÁZDNY obs výsledok;
// nudge=true pridá baseline nudge riadok (note 10866). Blok sa
// skladá aj bez discovery dát (len nudge) — prázdny výsledok musí primitive
// spraviť viditeľným; bez nudge (baseline machinery použila meraný ťah) a bez
// discovery dát ostáva forma bez hintu. Issue #274 STAGE C: adaptéry posielajú
// nudge=false vždy, keď sa meraný baseline ťah spustil AUTOMATICKY (prázdny aj
// jednobodový tvar) — nudge tak už pre obs nástroje nevzniká, nahradil ho
// meraný `baseline:` riadok; parameter ostáva ako jediný dokumentovaný
// predikát (unit piny ho držia).
func obsEmptyHintSuffix(tool, query, help string, nudge bool) string {
	plan, ok := planEmptyHint(emptyHintSignals{
		Tool:          tool,
		Query:         query,
		Help:          help,
		Unsupported:   hintUnsupportedQuery(tool, query),
		TargetUnknown: hintTargetUnknown(tool, query, help),
	})
	if !ok {
		return obsEmptyBaselineNudge(nudge)
	}
	plan.baselineNudge = nudge
	return renderHintBlock(plan, query)
}

// obsBaselineNudgeLine — jediný deterministický baseline nudge riadok
// (konkrétne okno + validný strop; žiadny čas, žiadna náhoda).
func obsBaselineNudgeLine() string {
	return hintBaselineNudgePrefix + hintBaselineNudgeText
}

// obsEmptyBaselineNudge — nudge riadok prázdnej formy, ktorá nemá vlastnú
// hint klasifikáciu ("" = baseline použitý alebo nudge nežiadaný).
func obsEmptyBaselineNudge(baselineUnused bool) string {
	if !baselineUnused {
		return ""
	}
	return "\n" + obsBaselineNudgeLine()
}

// obsBaselineNudgeSuffix — TAIL nudge pre POZITÍVNY výsledok s PRÁVE JEDNÝM
// bodom (jeden renderovaný riadok = jedna vzorka/riadok; plný render bez
// hlavičky). Viac bodov = porovnanie má zmysel aj bez posunu okna → "".
func obsBaselineNudgeSuffix(baselineUnused bool, raw string) string {
	if !baselineUnused || obsDataPoints(raw) != 1 {
		return ""
	}
	return "\n" + obsBaselineNudgeLine()
}

// obsDataPoints — počet neprázdnych renderovaných riadkov (plný render
// query_range: jeden riadok = jedna vzorka/riadok).
func obsDataPoints(raw string) int {
	points := 0
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) != "" {
			points++
		}
	}
	return points
}

// planEmptyHint — deterministická klasifikácia cause + zloženie plánu.
// Poradie pravidiel je pevné: unsupported → unknown_target → label mismatch
// (bad_label_value/no_label_match) → no_data_window. Bez discovery dát
// (žiadny selector alebo prázdny help blok) sa hint NEskladá (ok=false).
func planEmptyHint(s emptyHintSignals) (emptyHintPlan, bool) {
	switch {
	case s.Unsupported:
		return emptyHintPlan{cause: hintCauseUnsupportedQuery}, true
	case s.TargetUnknown:
		return emptyHintPlan{cause: hintCauseUnknownTarget}, true
	}
	keys := citation.AbsenceQueryLabelKeys(s.Query)
	if len(keys) > hintMaxLabelKeys {
		keys = keys[:hintMaxLabelKeys]
	}
	labels := parseHintLabels(s.Help)
	if len(keys) == 0 || len(labels) == 0 {
		return emptyHintPlan{}, false
	}
	lookup := hintLabelLookup(labels)
	plan := emptyHintPlan{cause: hintCauseNoDataWindow}
	for _, key := range keys {
		if l, ok := lookup[key]; ok {
			plan.labels = append(plan.labels, l)
		}
	}
	plan.cause, plan.didYouMean, plan.try = hintLabelMismatch(s.Query, keys, citation.AbsenceQueryLabelValues(s.Query), lookup)
	if plan.cause == hintCauseNoDataWindow {
		plan.window = hintNoDataWindowText
	}
	return plan, true
}

// hintLabelLookup — prvá položka per kľúč (help blok kľúče neduplikuje).
func hintLabelLookup(labels []hintLabel) map[string]hintLabel {
	lookup := make(map[string]hintLabel, len(labels))
	for _, l := range labels {
		if _, dup := lookup[l.key]; !dup {
			lookup[l.key] = l
		}
	}
	return lookup
}

// hintLabelMismatch — deterministická nezhoda hodnoty selectora vs objavené
// hodnoty. Mismatch sa dokazuje LEN pri kompletnej enumerácii (total == počet
// príkladov, bez "+" stropu) — inak by top-3 príklady klamali. Vracia cause
// (no_data_window = žiadna nezhoda), kandidátov a jediný opravený dotaz.
func hintLabelMismatch(query string, keys []string, values map[string]string, lookup map[string]hintLabel) (hintCause, []hintCandidate, string) {
	for _, key := range keys {
		val, positive := values[key]
		if !positive {
			// Negovaný matcher / prázdna hodnota — nemá pozitívnu hodnotu na
			// porovnanie (label help pre kľúč ostáva v riadku labels).
			continue
		}
		l, ok := lookup[key]
		if !ok {
			// Discovery pre tento kľúč prebehla (help blok existuje), ale kľúč
			// nemá ani jednu hodnotu v scope selectora → label nemá zhodu.
			return hintCauseNoLabelMatch, nil, ""
		}
		if !l.complete || hintContainsValue(l.values, val) {
			continue
		}
		cands := hintNearCandidates(val, l.values)
		if len(cands) == 0 {
			return hintCauseNoLabelMatch, nil, ""
		}
		return hintCauseBadLabelValue, cands, hintCorrectedQuery(query, val, cands[0].name)
	}
	return hintCauseNoDataWindow, nil, ""
}

// hintNearCandidates — kandidáti s bucketom prefix/edit1 (exact = zhoda, nie
// did_you_mean), zoradení total desc → meno asc, strop 3.
func hintNearCandidates(queryValue string, known []string) []hintCandidate {
	out := make([]hintCandidate, 0, len(known))
	for _, v := range known {
		switch hintSimilarity(queryValue, v) {
		case hintBucketPrefix, hintBucketEdit1:
			out = append(out, hintCandidate{name: v, bucket: hintSimilarity(queryValue, v)})
		}
	}
	sortHintCandidates(out)
	if len(out) > hintMaxCandidates {
		out = out[:hintMaxCandidates]
	}
	return out
}

// sortHintCandidates — deterministické poradie total desc → meno asc.
func sortHintCandidates(cands []hintCandidate) {
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].total != cands[j].total {
			return cands[i].total > cands[j].total
		}
		return cands[i].name < cands[j].name
	})
}

// hintCorrectedQuery — JEDEN opravený dotaz: nahradí "<old>" hodnotou
// kandidáta v pôvodnej query, ale LEN keď sa hodnota v query nachádza práve
// raz (inak by substitúcia mohla trafiť iný kľúč). Determinuje sa bez AST.
func hintCorrectedQuery(query, oldValue, replacement string) string {
	if oldValue == "" {
		return ""
	}
	old := `"` + oldValue + `"`
	if strings.Count(query, old) != 1 {
		return ""
	}
	return strings.Replace(query, old, `"`+replacement+`"`, 1)
}

// hintSimilarity — similarity bucket (exact/prefix/edit1), nikdy float.
func hintSimilarity(queryValue, candidate string) string {
	switch {
	case queryValue == candidate:
		return hintBucketExact
	case strings.HasPrefix(candidate, queryValue), strings.HasPrefix(queryValue, candidate):
		return hintBucketPrefix
	case hintEditDistanceLE1(queryValue, candidate):
		return hintBucketEdit1
	default:
		return ""
	}
}

// hintEditDistanceLE1 — true ak sa reťazce líšia najviac jednou editáciou
// (vloženie/zmazanie/zámena znaku) — bucket edit1 bez float skóre.
func hintEditDistanceLE1(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) > len(rb) {
		ra, rb = rb, ra
	}
	if len(rb)-len(ra) > 1 {
		return false
	}
	diff := 0
	i, j := 0, 0
	for i < len(ra) && j < len(rb) {
		if ra[i] == rb[j] {
			i++
			j++
			continue
		}
		diff++
		if diff > 1 {
			return false
		}
		if len(ra) == len(rb) {
			i++
		}
		j++
	}
	return true
}

// parseHintLabels — parsuje `label help:` riadky už vyrenderovaného help bloku
// (source = fetchSelectorLabelHelp výstup, krok 2.1) na objavené hodnoty.
// Cudzie riadky (metric help/tag help) sa ignorujú.
func parseHintLabels(help string) []hintLabel {
	out := make([]hintLabel, 0, hintMaxLabelKeys)
	for _, raw := range strings.Split(help, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		m := hintLabelHelpPattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		values := hintExamples(strings.SplitN(m[4], "; ", 2)[0])
		if len(values) == 0 {
			continue
		}
		total := hintAtoi(m[2])
		out = append(out, hintLabel{
			key:      strings.ToLower(strings.TrimSpace(m[1])),
			values:   values,
			total:    total,
			complete: m[3] == "" && total == len(values) && !hintAnyEllipsis(values),
		})
	}
	return out
}

// hintExamples — príklady hodnôt z help riadku: split po ", ", každý
// normalizovaný (biely znak zbalený, strop 32 B ako v obsHelpExample).
func hintExamples(part string) []string {
	parts := strings.Split(part, hintExampleSep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := obsHelpExample(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// hintAtoi — malý bezpečný prevod čísla (0 pri chybe; total sa používa len
// na porovnanie s počtom príkladov).
func hintAtoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0
		}
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// hintContainsValue — exact zhoda hodnoty v objavených príkladoch.
func hintContainsValue(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// hintAnyEllipsis — príklad bol orezený renderom (končí "…"), takže jeho
// presná hodnota nie je známa a enumeráciu nemožno považovať za kompletnú.
func hintAnyEllipsis(values []string) bool {
	for _, v := range values {
		if strings.HasSuffix(v, hintEllipsis) {
			return true
		}
	}
	return false
}

// renderHintBlock — deterministický render plánu: cause riadok + baseline
// nudge (ak plán) + voliteľné riadky v pevnom poradí (did_you_mean → labels
// → window → try). Nudge ide HNEĎ za cause riadok, aby prežil blokový strop.
// Každý riadok sa pripojí LEN ak blok nepresiahne hintBlockMaxBytes (nikdy sa
// nereže vpolovice); try riadok je navyše stropovaný na hintTryMaxBytes.
func renderHintBlock(plan emptyHintPlan, target string) string {
	lines := []string{fmt.Sprintf(hintEmptyFmt, string(plan.cause), hintOneLine(target, hintTargetMaxBytes))}
	if plan.baselineNudge {
		lines = append(lines, obsBaselineNudgeLine())
	}
	if len(plan.didYouMean) > 0 {
		lines = append(lines, hintDidYouMeanPrefix+hintCandidatesText(plan.didYouMean))
	}
	if len(plan.labels) > 0 {
		lines = append(lines, hintLabelsPrefix+hintLabelsText(plan.labels))
	}
	if plan.window != "" {
		lines = append(lines, hintWindowPrefix+plan.window)
	}
	if plan.try != "" {
		lines = append(lines, hintTryPrefix+hintOneLine(plan.try, hintTryMaxBytes))
	}
	var sb strings.Builder
	for _, line := range lines {
		block := "\n" + line
		if sb.Len()+len(block) > hintBlockMaxBytes {
			break
		}
		sb.WriteString(block)
	}
	return sb.String()
}

// hintCandidatesText — kandidáti v deterministickom poradí: total desc → meno
// asc, strop 3, tvar "<meno> (<bucket>)".
func hintCandidatesText(cands []hintCandidate) string {
	ordered := append([]hintCandidate(nil), cands...)
	sortHintCandidates(ordered)
	if len(ordered) > hintMaxCandidates {
		ordered = ordered[:hintMaxCandidates]
	}
	parts := make([]string, 0, len(ordered))
	for _, c := range ordered {
		parts = append(parts, fmt.Sprintf(hintBucketFmt, c.name, c.bucket))
	}
	return strings.Join(parts, hintExampleSep)
}

// hintLabelsText — "key: v1, v2, v3; key2: …" — max 4 kľúčov, max 3
// (zoradené) príklady na kľúč.
func hintLabelsText(labels []hintLabel) string {
	if len(labels) > hintMaxLabelKeys {
		labels = labels[:hintMaxLabelKeys]
	}
	parts := make([]string, 0, len(labels))
	for _, l := range labels {
		values := append([]string(nil), l.values...)
		sort.Strings(values)
		if len(values) > hintMaxLabelExamples {
			values = values[:hintMaxLabelExamples]
		}
		parts = append(parts, l.key+hintKeyValueSep+strings.Join(values, hintExampleSep))
	}
	return strings.Join(parts, hintLabelSep)
}

// hintOneLine — zbalí biele znaky (žiadne zalomenie v citovanom texte) a oreže
// na bajtový strop na rune hranici s "…".
func hintOneLine(s string, maxBytes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + hintEllipsis
}

// hintUnsupportedQuery — deterministické syntaktické signály nepodporovaného
// tvaru: LogQL pipe v prom_query (PromQL ho nepozná) a PromQL "count by/sum by"
// agregácia v loki_query (LogQL ho nepozná).
func hintUnsupportedQuery(tool, query string) bool {
	q := strings.TrimSpace(query)
	switch tool {
	case toolPromQuery:
		return strings.Contains(q, hintPromPipeMatch) || strings.Contains(q, hintPromPipeRegex)
	case toolLokiQuery:
		return strings.HasPrefix(q, hintLokiPromAggBy) || strings.HasPrefix(q, hintLokiPromSumBy)
	}
	return false
}

// hintTargetUnknown — prom_query menuje metriku, ale help blok NENESIE žiadny
// `metric help:` riadok (metadata cesta nedostupná) → cieľ sa nedá overiť.
// Prítomný riadok s "(unavailable)" je stále discovery stopa, preto sa sem
// nepočíta (nemení existujúce prázdne formy).
func hintTargetUnknown(tool, query, help string) bool {
	if tool != toolPromQuery || strings.Contains(help, hintMetricHelpMarker) {
		return false
	}
	return len(extractMetricNames(query)) > 0
}

// zabbixEmptyHint — D3: PRÁVE JEDEN hint riadok pre prázdny
// zabbix_api výsledok. problem.get vracia len NERIEŠENÉ problémy, preto je
// no_data_window s explicitným "recent" rozšírením jediná deterministická rada.
func zabbixEmptyHint(method string) string {
	if method == zabbixMethodProblemGet {
		return citation.HintLinePrefix + "empty — cause=" + string(hintCauseNoDataWindow) +
			" (problem.get returns only UNRESOLVED problems; {\"recent\":true} widens window)"
	}
	return citation.HintLinePrefix + "empty — cause=" + string(hintCauseNoDataWindow) +
		" (" + method + " returned no rows; widen params/time window or check object ids)"
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: nudge príznak premenovaný na `nudge` a dokumentovaný ako nahradený default-on porovnaním — správanie renderu nezmenené)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
