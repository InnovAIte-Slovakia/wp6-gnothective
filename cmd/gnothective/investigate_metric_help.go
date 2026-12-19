package main

// Metric help (P-1): tool výsledky prom_query a litellm_api
// resource=metrics nesú na TAIL `metric help: <metric>: <help>` riadky z live
// Prometheus /api/v1/metadata. Dôvod: význam metriky (napr. polarita
// litellm_deployment_state: 0 = healthy, 1 = partial outage, 2 = complete
// outage) je jediný autoritatívny zdroj proti inverzii v modelových úsudkoch
// (fixture 70f5bcb8: "0 = unhealthy" PROVEN statement, realita 0 = healthy).
// Tail pozícia prežíva obe orezania cesty k verifierovi: lead truncateLines
// (tail-keep) aj EVIDENCE EXCERPTS textutil.TailKeepChars(8 kB) — help sa tak
// stáva citovateľným dôkazom pre lead aj verifiera bez zmeny promptov.
//
// Tento súbor drží PURE pomocníky (parsovanie mien metrík, formát help riadkov);
// fetch + injekcia do výsledkov je v investigate_adapters.go (rovnaký package).

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

const (
	// promMetricHelpMaxNames — strop metrík v jednom prom_query výsledku;
	// typické query majú 1–2 selektory, 5 je strop proti nafúknutiu výsledku
	// aj metadata requestu.
	promMetricHelpMaxNames = 5
	// litellmMetricHelpMaxNames — strop metrík parsera /metrics expozície.
	litellmMetricHelpMaxNames = 10
	// metricHelpLineFmt — EXACT formát help riadku (Frozen Spec bod 2).
	metricHelpLineFmt = "metric help: %s: %s"
	// metricHelpUnavailable — fallback pre neznámu metriku AJ pre zlyhaný
	// metadata fetch (tool výsledok nikdy nespadne kvôli metadátam).
	metricHelpUnavailable = "(unavailable)"
	// metricHelpLineSep — oddeľovač pridaných help riadkov od zvyšku výsledku.
	metricHelpLineSep = "\n"
)

// promExprKeywords — PromQL kľúčové slová, ktoré NIE sú mená metrík (exclude
// set z Frozen Spec bodu 4: agregátory, modifikátory, grouping, časové
// funkcie). Volania funkcií sa vyhadzujú štrukturálne (meno nasledované "("),
// takže zoznam drží len holé kľúčové slová.
var promExprKeywords = map[string]struct{}{
	"by": {}, "without": {}, "on": {}, "ignoring": {}, "group_left": {}, "group_right": {},
	"offset": {}, "bool": {}, "and": {}, "or": {}, "unless": {}, "start": {}, "end": {},
	"avg": {}, "min": {}, "max": {}, "sum": {}, "count": {}, "count_values": {},
	"stddev": {}, "stdvar": {}, "topk": {}, "bottomk": {}, "quantile": {},
	"rate": {}, "irate": {}, "increase": {}, "delta": {}, "idelta": {}, "deriv": {},
	"predict_linear": {}, "holt_winters": {}, "resets": {}, "changes": {},
	"label_replace": {}, "label_join": {}, "sort": {}, "sort_desc": {},
	"abs": {}, "ceil": {}, "floor": {}, "round": {},
	"clamp": {}, "clamp_max": {}, "clamp_min": {}, "histogram_quantile": {},
	"absent": {}, "vector": {}, "scalar": {}, "time": {},
}

// promLabelGroupKeywords — po týchto kľúčových slovách nasleduje skupina
// labelov "(…)", ktorej obsah NIE sú mená metrík (`sum by (pod) (x)` → [x]).
var promLabelGroupKeywords = map[string]struct{}{
	"by": {}, "without": {}, "on": {}, "ignoring": {}, "group_left": {}, "group_right": {},
}

// extractMetricNames — mená metrík z PromQL selektorov MIMO `{}` matcherov
// (P-1 bod 4): dedup v poradí výskytu, kľúčové slová a funkcie
// vylúčené, strop promMetricHelpMaxNames. Matcher `{__name__="y"}` mená
// neobsahuje (Frozen Spec S2) → prázdny výsledok = žiadne help riadky.
func extractMetricNames(query string) []string {
	st := &promNameScan{seen: make(map[string]struct{}, promMetricHelpMaxNames)}
	for i := 0; i < len(query); {
		i = st.step(query, i)
	}
	return st.names
}

// promNameScan — stav skenera PromQL mien (hĺbka matcherov, skip režim pre
// grouping labelov, nazbierané mená + dedup). Drží sa mimo extractMetricNames,
// aby každý krok mal vlastnú nízku kognitívnu zložitosť (Sonar go:S3776).
type promNameScan struct {
	names      []string
	seen       map[string]struct{}
	braceDepth int  // >0 = vnútri {} matchera (label mená, nie mená metrík)
	skipGroup  bool // po by/without/on/… preskoč nasledujúcu skupinu labelov
}

// step — jeden skenovací krok od indexu i; vracia index ďalšieho bajtu.
func (s *promNameScan) step(query string, i int) int {
	ch := query[i]
	switch {
	case ch == '{':
		s.braceDepth++
		return i + 1
	case ch == '}':
		if s.braceDepth > 0 {
			s.braceDepth--
		}
		return i + 1
	case ch == '"' || ch == '\'' || ch == '`':
		return skipPromQuoted(query, i)
	case ch == '(' && s.skipGroup:
		s.skipGroup = false
		return skipPromParenGroup(query, i)
	case isPromIdentStart(ch):
		return s.ident(query, i)
	default:
		return i + 1
	}
}

// ident — spracuje identifikátor začínajúci na i; vracia index za ním.
func (s *promNameScan) ident(query string, i int) int {
	j := i + 1
	for j < len(query) && isPromIdentPart(query[j]) {
		j++
	}
	tok := query[i:j]
	if s.braceDepth > 0 || isNumberSuffixByte(prevByte(query, i)) {
		return j // label meno v matchri / sufix čísla-duration ("5m", "1e6")
	}
	if _, isKeyword := promExprKeywords[tok]; isKeyword {
		if _, isGroup := promLabelGroupKeywords[tok]; isGroup {
			s.skipGroup = true
		}
		return j
	}
	if nextNonSpaceByte(query, j) == '(' {
		return j // funkčný call, nie menina
	}
	s.add(tok)
	return j
}

// add — dedup v poradí výskytu + strop promMetricHelpMaxNames.
func (s *promNameScan) add(tok string) {
	if _, dup := s.seen[tok]; dup {
		return
	}
	if len(s.names) >= promMetricHelpMaxNames {
		return
	}
	s.seen[tok] = struct{}{}
	s.names = append(s.names, tok)
}

// extractExpositionMetricNames — mená metrík z Prometheus text exposition
// (RETAINED render litellm_api metrics, Frozen Spec bod 4): `# HELP <name>` a
// `# TYPE <name>` riadky + dátové riadky `<name>{…} value` / `<name> value`.
// Dedup v poradí výskytu, strop litellmMetricHelpMaxNames.
func extractExpositionMetricNames(text string) []string {
	names := make([]string, 0, litellmMetricHelpMaxNames)
	seen := make(map[string]struct{}, litellmMetricHelpMaxNames)
	for _, line := range strings.Split(text, "\n") {
		name := expositionLineMetricName(line)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		if len(names) >= litellmMetricHelpMaxNames {
			return names
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names
}

// expositionLineMetricName — jedno exposition riadok → meno metriky ("" pre
// komentáre, prázdne a nevalidné riadky).
func expositionLineMetricName(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	if strings.HasPrefix(line, "#") {
		fields := strings.Fields(line)
		if len(fields) < 3 || (fields[1] != "HELP" && fields[1] != "TYPE") {
			return ""
		}
		return validPromMetricName(fields[2])
	}
	if i := strings.IndexAny(line, "{ \t"); i >= 0 {
		return validPromMetricName(line[:i])
	}
	return validPromMetricName(line)
}

// validPromMetricName — meno metriky v Prom gramatike ([a-zA-Z_:][a-zA-Z0-9_:]*);
// inak "".
func validPromMetricName(s string) string {
	if s == "" || !isPromIdentStart(s[0]) {
		return ""
	}
	for i := 1; i < len(s); i++ {
		if !isPromIdentPart(s[i]) {
			return ""
		}
	}
	return s
}

// metricHelpLines — TAIL blok `metric help: <name>: <help>` riadkov (každý s
// prefixovým "\n"); chýbajúci záznam (neznáma menina) aj prázdny help →
// "(unavailable)". Prázdny zoznam mien → "" (žiadna zmena výsledku).
func metricHelpLines(names []string, entries map[string]ingest.MetadataEntry) string {
	if len(names) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, name := range names {
		help := metricHelpUnavailable
		if e, ok := entries[name]; ok {
			if h := strings.Join(strings.Fields(e.Help), " "); h != "" {
				help = h // jednoriadkový help (žiadne zalomenie v citovanom texte)
			}
		}
		sb.WriteString(metricHelpLineSep)
		fmt.Fprintf(&sb, metricHelpLineFmt, name, help)
	}
	return sb.String()
}

// isPromIdentStart — Prom identifikátor začína písmenom, "_" alebo ":".
func isPromIdentStart(c byte) bool {
	return c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isPromIdentPart — pokračovanie identifikátora (písmená, číslice, "_", ":").
func isPromIdentPart(c byte) bool {
	return isPromIdentStart(c) || (c >= '0' && c <= '9')
}

// prevByte — bajt pred indexom i (0 na začiatku reťazca).
func prevByte(s string, i int) byte {
	if i <= 0 {
		return 0
	}
	return s[i-1]
}

// isNumberSuffixByte — bajt, po ktorom identifikátor patrí číslu/duration
// ("5m", "1.5e6"), nie mene metriky.
func isNumberSuffixByte(b byte) bool {
	return (b >= '0' && b <= '9') || b == '.'
}

// nextNonSpaceByte — prvý nebiely bajt od indexu i; 0 = koniec reťazca.
func nextNonSpaceByte(s string, i int) byte {
	for ; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
		default:
			return s[i]
		}
	}
	return 0
}

// skipPromQuoted — preskočí PromQL reťazec ("…", '…' alebo `…`) vrátane
// escapov (backtick escapes nemá); vracia index za koncovou úvodzovkou.
func skipPromQuoted(s string, start int) int {
	quote := s[start]
	for i := start + 1; i < len(s); i++ {
		switch {
		case s[i] == '\\' && quote != '`':
			i++ // escaped bajt preskoč
		case s[i] == quote:
			return i + 1
		}
	}
	return len(s)
}

// skipPromParenGroup — preskočí zátvorkovú skupinu od start "(" po jej
// matchujúcu ")" (vnorené zátvorky + reťazce rešpektované); nevyvážená
// skupina → koniec reťazca.
func skipPromParenGroup(s string, start int) int {
	depth := 0
	for i := start; i < len(s); {
		switch c := s[i]; c {
		case '"', '\'', '`':
			i = skipPromQuoted(s, i)
		case '(':
			depth++
			i++
		case ')':
			depth--
			i++
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return len(s)
}

// promMetadataQuerier — metadata capability Prom klienta (P-1).
// Drží sa MIMO obsQuerier: loki cesta aj fake klienti bez metadát ostávajú bez
// novej metódy (rovnaký seam vzor ako promSeriesFilterQuerier).
type promMetadataQuerier interface {
	Metadata(ctx context.Context, metricPattern string, limit int) (map[string]ingest.MetadataEntry, error)
}

// promMetadataPattern — anchored regexp z mien metrík pre /api/v1/metadata
// ("^(a|b)$"); mená sa quote-ujú (žiadny regexp injection z query).
func promMetadataPattern(names []string) string {
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, regexp.QuoteMeta(name))
	}
	return "^(" + strings.Join(parts, "|") + ")$"
}

// promQueryHelpSuffix — TAIL help blok pre prom_query výsledok
// P-1): mená z query (extractMetricNames), metadata fetch cez TEN ISTÝ klient
// ako query (rovnaký base URL/transport). Zlyhaný fetch → všetky mená
// "(unavailable)" + WARN; metadata NIKDY nezhodia samotný query.
func (r *mcpToolsRunner) promQueryHelpSuffix(ctx context.Context, client obsQuerier, tool, query string) string {
	if tool != toolPromQuery || client == nil {
		return ""
	}
	names := extractMetricNames(query)
	if len(names) == 0 {
		return ""
	}
	mq, ok := client.(promMetadataQuerier)
	if !ok {
		return metricHelpLines(names, nil)
	}
	entries, err := mq.Metadata(ctx, promMetadataPattern(names), len(names))
	if err != nil {
		r.warnMetricHelp(tool, err)
		return metricHelpLines(names, nil)
	}
	return metricHelpLines(names, entries)
}

// litellmResourceMetrics — hodnota resource enumu litellm_api, pre ktorú sa
// pridávajú help riadky (P-1; jediný enum s menami metrík).
const litellmResourceMetrics = "metrics"

// litellmMetricsHelpSuffix — TAIL help blok pre litellm_api resource=metrics
// (P-1): mená sa parsujú z RETAINED renderu (po bounded tail-keep
// presne to, čo model aj verifier vidia), metadata fetch ide cez r.promObs
// (LiteLLM /metrics je len expozícia; metadáta vlastní Prometheus). nil
// promObs aj chyba fetchu → "(unavailable)" pre všetky mená.
func (r *mcpToolsRunner) litellmMetricsHelpSuffix(ctx context.Context, retained string) string {
	names := extractExpositionMetricNames(retained)
	if len(names) == 0 {
		return ""
	}
	if r.promObs == nil {
		return metricHelpLines(names, nil)
	}
	entries, err := r.promObs.Metadata(ctx, promMetadataPattern(names), len(names))
	if err != nil {
		r.warnMetricHelp(toolLiteLLMApi, err)
		return metricHelpLines(names, nil)
	}
	return metricHelpLines(names, entries)
}

// warnMetricHelp — WARN o zlyhanom metadata fetchi (house mapa kľúčov; telo
// odpovede ani hodnoty sa nelogujú).
func (r *mcpToolsRunner) warnMetricHelp(tool string, err error) {
	if r.log == nil {
		return
	}
	r.log.Warn("metric help unavailable (metadata fetch failed)", map[string]any{
		"tool":             tool,
		"investigation_id": r.investigationID,
		"err":              err.Error(),
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
