package main

// Label/tag help (P-1 residual item 4, owner decision note 7980)
// loki_query výsledok nesie na TAIL `label help:` blok, tempo_search `tag help:`
// blok — presne ako prom_query nesie `metric help:` (investigate_metric_help.go).
//
// Zdroj pravdy = API, NIE hardcoded zoznamy: Loki GET /loki/api/v1/labels +
// /loki/api/v1/label/<name>/values (bounded ?limit), Tempo GET
// /api/v2/search/tags (v1 fallback) + /api/v2/search/tag/<tag>/values.
// Hardcoded sú LEN sémantické vety pre známe mená (Frozen Spec bod 1/2) —
// prítomnosť mena v bloku VŽDY určuje odpoveď API.
//
// Invarianty (binding): help je súčasť raw_result (citovateľný pre lead aj
// verifiera), NIE prompt sekcia; soft-fail (backend down → blok sa vynechá,
// beh pokračuje, žiadna chyba ani prázdny blok); deterministické poradie
// (známe mená v poradí specu, zvyšok počet hodnôt desc + meno asc); bounded
// ≤600 BAJTOV; in-memory cache TTL ~5 min (druhý call v TTL nesmie refetchovať).

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

const (
	// obsHelpBlockMaxBytes — tvrdý strop CELÉHO help bloku v bajtoch (invariant
	// "bounded ≤600 BYTES", prísnejšie než znaky).
	obsHelpBlockMaxBytes = 600
	// obsHelpCacheTTL — TTL in-memory cache bloku (Frozen Spec: ~5 min).
	obsHelpCacheTTL = 5 * time.Minute
	// obsHelpFetchTimeout — strop jedného help fetchu (labels/tags + hodnoty);
	// nedostupný backend nesmie natiahnuť tool call.
	obsHelpFetchTimeout = 10 * time.Second
	// obsHelpProbeMaxNames — strop mien, pre ktoré sa ťahajú hodnoty (bounded
	// počet requestov; známe mená majú prednosť, zvyšok abecedne).
	obsHelpProbeMaxNames = 12
	// obsHelpProbeValues — server-side strop hodnôt pri probe (Loki `?limit`,
	// Tempo `?limit`); dosiahnutý strop = počet sa renderuje s "+".
	obsHelpProbeValues = 50
	// obsHelpMaxExamples — počet príkladov hodnôt na riadok (2-3 podľa specu).
	obsHelpMaxExamples = 3
	// obsHelpExampleMaxBytes — strop jedného príkladu (bajty) proti nafúknutiu.
	obsHelpExampleMaxBytes = 32
	// Prefixy riadkov: EXACT tvary podľa Frozen Spec ("label help:" /
	// "tag help:"); zdieľaný suffix formátu drží jeden literál (S1192).
	labelHelpLinePrefix = "label help: "
	tagHelpLinePrefix   = "tag help: "
	// obsHelpValuesFmt — "<n>[+] values, e.g. <examples>" za menom mena.
	obsHelpValuesFmt = "%d values, e.g. %s"
	// obsHelpTruncatedValuesFmt — počet hodnôt dosiahol probe strop (lower
	// bound, nie presný počet) — "50+" (deterministické, žiadne dohady).
	obsHelpTruncatedValuesFmt = "%d+ values, e.g. %s"
	// obsHelpSemanticSep — oddeľovač sémantickej vety za príkladmi.
	obsHelpSemanticSep = "; "
	// obsHelpCacheKeySep — oddeľovač match[] výrazu a kľúčov v keyed cache
	// (hodnoty závisia od selectora, nielen od množiny kľúčov —).
	obsHelpCacheKeySep = "|"
)

// lokiKnownLabelSemantics — JEDINÉ hardcoded sémantické vety pre Loki labely
// (Frozen Spec bod 1: level, namespace, service_name, pod, container, job,
// app). Prítomnosť mena v bloku určuje API odpoveď, nie táto mapa.
var lokiKnownLabelSemantics = map[string]string{
	"level":        "log severity (debug/info/warn/error)",
	"namespace":    "Kubernetes namespace",
	"service_name": "service that produced the log",
	"pod":          "Kubernetes pod instance",
	"container":    "container inside the pod",
	"job":          "scrape job that shipped the logs",
	"app":          "application/deployment name",
}

// tempoKnownTagSemantics — JEDINÉ hardcoded sémantické vety pre Tempo tagy
// (Frozen Spec bod 2: service.name, span.kind, status.code, http.status_code,
// name).
var tempoKnownTagSemantics = map[string]string{
	"service.name":     "service that emitted the span",
	"span.kind":        "client/server/producer/consumer/internal",
	"status.code":      "span status (ok/error/unset)",
	"http.status_code": "HTTP response status code",
	"name":             "span operation name",
}

// lokiKnownLabelOrder — deterministické poradie známych labelov v bloku
// (poradie Frozen Specu, nie abeceda).
var lokiKnownLabelOrder = []string{"level", "namespace", "service_name", "pod", "container", "job", "app"}

// tempoKnownTagOrder — deterministické poradie známych tagov v bloku.
var tempoKnownTagOrder = []string{"service.name", "span.kind", "status.code", "http.status_code", "name"}

// obsHelpItem — jeden riadok help bloku: meno + zoradené hodnoty + príznak
// dosiahnutého probe stropu (počet je potom lower bound).
type obsHelpItem struct {
	name    string
	values  []string
	atLimit bool
}

// obsHelpCache — in-memory cache jedného help bloku (per tool) s TTL. Prázdny
// blok je platná (negatívna) hodnota: soft-fail sa necachuje navždy, len do
// TTL — down backend tak nie je bombardovaný každým tool callom. Mutex: runner
// môže byť volaný súbežne (dispatch/sub-agent gorutiny).
type obsHelpCache struct {
	mu    sync.Mutex
	ttl   time.Duration
	at    time.Time
	block string
	valid bool
}

// get — cache hit v rámci TTL (now dostáva volajúci — testovateľnosť času).
func (c *obsHelpCache) get(now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.ttl
	if ttl <= 0 {
		ttl = obsHelpCacheTTL
	}
	if !c.valid || now.Sub(c.at) >= ttl {
		return "", false
	}
	return c.block, true
}

// put — uloží blok (aj prázdny) s časom získania.
func (c *obsHelpCache) put(now time.Time, block string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.block, c.valid = now, block, true
}

// toolHelpSuffix — JEDEN kontrakt TAIL help bloku pre observability tool
// výsledky (Frozen Spec invariant 6: jeden kontrakt, tri zdroje):
//   - prom_query → Prom metadata (`metric help:`) — pôvodná implementácia,
//     bajtovo identické správanie (client = TEN ISTÝ klient ako query);
//   - loki_query → Loki label API (`label help:`);
//   - tempo_search → Tempo tag API (`tag help:`).
//
// Neznámy tool → "" (žiadna zmena výsledku). Soft-fail: chyba zdroja → ""
// (volajúca vrstva pridá len to, čo reálne existuje).
func (r *mcpToolsRunner) toolHelpSuffix(ctx context.Context, tool, query string, client obsQuerier) string {
	switch tool {
	case toolPromQuery:
		return r.promQueryHelpSuffix(ctx, client, tool, query)
	case toolLokiQuery:
		return r.lokiLabelHelpSuffix(ctx)
	case toolTempoSearch:
		return r.tempoTagHelpSuffix(ctx)
	}
	return ""
}

// obsQueryHelp — TAIL help pre výsledok obs query (runObsQuery): prázdny loki
// výsledok uprednostní selector-scoped label help (E5, addendum —
// hodnoty kľúčov VLASTNÉHO selectora) a ten NAHRÁDZA cluster-wide label help
// (rovnaký druh informácie). Prázdny prom výsledok dostane selector-scoped
// `label help:` PRIDANÝ za pôvodný metric help (D1, — PromQL
// selektor má rovnaký `{k="v"}` tvar, kľúče parsuje ten istý
// citation.AbsenceQueryLabelKeys); metric help sa NEZAHADZUJE — nesie polaritu
// metriky (AK-1 kontrakt, 0 = healthy), ktorú label hodnoty nenahrádzajú. Inak
// platí pôvodný toolHelpSuffix kontrakt.
func (r *mcpToolsRunner) obsQueryHelp(ctx context.Context, tool, query string, client obsQuerier, empty bool) string {
	if empty && tool == toolLokiQuery {
		if scoped := r.lokiSelectorHelpSuffix(ctx, query); scoped != "" {
			return scoped
		}
	}
	help := r.toolHelpSuffix(ctx, tool, query, client)
	if empty && tool == toolPromQuery {
		return help + r.promSelectorHelpSuffix(ctx, query)
	}
	return help
}

// lokiLabelHelpSuffix — TAIL `label help:` blok pre loki_query. Cache TTL;
// chyba fetchu → "" + WARN (blok sa vynechá, beh pokračuje).
func (r *mcpToolsRunner) lokiLabelHelpSuffix(ctx context.Context) string {
	if r.lokiObs == nil {
		return ""
	}
	now := time.Now()
	if block, ok := r.lokiHelp.get(now); ok {
		return block
	}
	block, err := r.fetchLokiLabelHelp(ctx)
	if err != nil {
		r.warnToolHelp(toolLokiQuery, err)
		r.lokiHelp.put(now, "")
		return ""
	}
	r.lokiHelp.put(now, block)
	return block
}

// fetchLokiLabelHelp — labels + bounded hodnoty → `label help:` blok (môže
// byť "" keď API nič neponúka — volajúci ho potom vynechá).
func (r *mcpToolsRunner) fetchLokiLabelHelp(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, obsHelpFetchTimeout)
	defer cancel()
	names, err := r.lokiObs.Labels(ctx)
	if err != nil {
		return "", err
	}
	candidates := obsHelpCandidates(names, lokiKnownLabelOrder)
	items := make([]obsHelpItem, 0, len(candidates))
	for _, name := range candidates {
		values, verr := r.lokiObs.LabelValues(ctx, name, "", obsHelpProbeValues)
		if verr != nil {
			continue // soft-fail per meno: blok sa len skráti
		}
		if len(values) == 0 {
			continue // meno bez hodnôt = pre help nepoužiteľné
		}
		items = append(items, obsHelpItem{
			name:    name,
			values:  values,
			atLimit: len(values) >= obsHelpProbeValues,
		})
	}
	return buildObsHelpBlock(labelHelpLinePrefix, items, lokiKnownLabelSemantics, lokiKnownLabelOrder), nil
}

// obsHelpSelectorCacheMaxKeys — strop keyed cache (jedna položka na množinu
// label kľúčov selectora). Pri prekročení sa cache vyprázdni — deterministické
// bounded správanie bez LRU stavu.
const obsHelpSelectorCacheMaxKeys = 16

// obsHelpKeyedEntry — jeden cached blok keyed cache (čas získania + blok).
type obsHelpKeyedEntry struct {
	at    time.Time
	block string
}

// obsHelpKeyedCache — keyed obdoba obsHelpCache (E5, addendum)
// blok je scoped na množinu label kľúčov selectora, preto jedna položka na
// kľúč. Prázdny blok je platná (negatívna) hodnota v rámci TTL (soft-fail sa
// necachuje navždy).
type obsHelpKeyedCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]obsHelpKeyedEntry
}

// get — cache hit v rámci TTL (now dostáva volajúci — testovateľnosť času).
func (c *obsHelpKeyedCache) get(now time.Time, key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.ttl
	if ttl <= 0 {
		ttl = obsHelpCacheTTL
	}
	e, ok := c.entries[key]
	if !ok || now.Sub(e.at) >= ttl {
		return "", false
	}
	return e.block, true
}

// put — uloží blok (aj prázdny) s časom získania; strop počtu položiek.
func (c *obsHelpKeyedCache) put(now time.Time, key, block string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]obsHelpKeyedEntry)
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= obsHelpSelectorCacheMaxKeys {
		c.entries = make(map[string]obsHelpKeyedEntry)
	}
	c.entries[key] = obsHelpKeyedEntry{at: now, block: block}
}

// lokiSelectorHelpSuffix — E5 (addendum) + D2: TAIL
// `label help:` blok SCOPED na label kľúče selectora prázdneho loki_query.
// Kľúče parsuje citation.AbsenceQueryLabelKeys (jediný parser), hodnoty ťahá
// ten istý Loki label API ako cluster-wide help (bounded ?limit) — ale s
// `match[]` z VLASTNÉHO LogQL selectora (D2: entity-relevantné hodnoty namiesto
// 50 náhodných cluster-wide namespace-ov); soft-fail, ≤600 B, cache TTL
// oddelená od cluster-wide cache, kľúč cache = match[] + kľúče. "" = query nemá
// label matchery alebo zdroj nedostupný — volajúci si ponechá pôvodný
// cluster-wide help.
func (r *mcpToolsRunner) lokiSelectorHelpSuffix(ctx context.Context, query string) string {
	if r.lokiObs == nil {
		return ""
	}
	selectors := citation.AbsenceQuerySelectors(query)
	keys := citation.AbsenceQueryLabelKeys(query)
	if len(keys) == 0 || len(selectors) == 0 {
		return ""
	}
	if len(keys) > obsHelpProbeMaxNames {
		keys = keys[:obsHelpProbeMaxNames]
	}
	matchExpr := selectors[0]
	cacheKey := matchExpr + obsHelpCacheKeySep + strings.Join(keys, ",")
	now := time.Now()
	if block, ok := r.lokiSelectorHelp.get(now, cacheKey); ok {
		return block
	}
	block, err := r.fetchLokiSelectorLabelHelp(ctx, keys, matchExpr)
	if err != nil {
		r.warnToolHelp(toolLokiQuery, err)
		r.lokiSelectorHelp.put(now, cacheKey, "")
		return ""
	}
	r.lokiSelectorHelp.put(now, cacheKey, block)
	return block
}

// fetchLokiSelectorLabelHelp — hodnoty LEN pre kľúče selectora, SCOPED cez
// `match[]` (D2) → `label help:` blok. Per-kľúč soft-fail (blok sa
// len skráti); bez jediného použiteľného riadku vracia prvú chybu (volajúci
// blok vynechá a zaloguje WARN), inak prázdny blok. Kľúč bez hodnôt sa
// nerenderuje (rovnaká disciplína ako cluster-wide help).
func (r *mcpToolsRunner) fetchLokiSelectorLabelHelp(ctx context.Context, keys []string, matchExpr string) (string, error) {
	return fetchSelectorLabelHelp(ctx, r.lokiObs, keys, matchExpr,
		labelHelpLinePrefix, lokiKnownLabelSemantics, lokiKnownLabelOrder)
}

// promSelectorHelpSuffix — D1: TAIL `label help:` blok SCOPED na
// label kľúče PromQL selectora prázdneho prom_query. Kľúče parsuje
// citation.AbsenceQueryLabelKeys (ten istý parser ako Loki — PromQL selektor má
// rovnaký `{k="v"}` tvar, žiadny druhý parser), hodnoty ťahá Prom label API s
// `match[]` z VLASTNÉHO selectora (server-side scoping). "" = query bez label
// matcherov alebo zdroj nedostupný — volajúci si ponechá pôvodný metric help.
func (r *mcpToolsRunner) promSelectorHelpSuffix(ctx context.Context, query string) string {
	if r.promObs == nil {
		return ""
	}
	keys := citation.AbsenceQueryLabelKeys(query)
	if len(keys) == 0 {
		return ""
	}
	if len(keys) > obsHelpProbeMaxNames {
		keys = keys[:obsHelpProbeMaxNames]
	}
	matchExpr := promSelectorMatchExpr(query)
	cacheKey := matchExpr + obsHelpCacheKeySep + strings.Join(keys, ",")
	now := time.Now()
	if block, ok := r.promSelectorHelp.get(now, cacheKey); ok {
		return block
	}
	block, err := r.fetchPromSelectorLabelHelp(ctx, keys, matchExpr)
	if err != nil {
		r.warnToolHelp(toolPromQuery, err)
		r.promSelectorHelp.put(now, cacheKey, "")
		return ""
	}
	r.promSelectorHelp.put(now, cacheKey, block)
	return block
}

// fetchPromSelectorLabelHelp — Prom hodnoty LEN pre kľúče selectora, scoped
// `match[]` → `label help:` blok (spoločné jadro s Loki cestou). Prom labely
// nemajú vlastný register sémantických viet — bez nich (counts + príklady).
func (r *mcpToolsRunner) fetchPromSelectorLabelHelp(ctx context.Context, keys []string, matchExpr string) (string, error) {
	return fetchSelectorLabelHelp(ctx, r.promObs, keys, matchExpr, labelHelpLinePrefix, nil, nil)
}

// promSelectorMatchExpr — `match[]` výraz z VLASTNÉHO PromQL selectora: prvý
// `{...}` blok s matcherom; keď query menuje práve jednu metriku, s menom
// metriky (rate(http_requests_total{job="api"}[5m]) →
// http_requests_total{job="api"}); holý `{job="api"}` je platný PromQL
// vektorový selektor. "" = query nemá label matcher.
func promSelectorMatchExpr(query string) string {
	selectors := citation.AbsenceQuerySelectors(query)
	if len(selectors) == 0 {
		return ""
	}
	if names := extractMetricNames(query); len(names) == 1 {
		return names[0] + selectors[0]
	}
	return selectors[0]
}

// selectorLabelValuesQuerier — spoločný podpis scoped label-values fetchu Loki
// aj Prom klienta (D2: match[] parameter).
type selectorLabelValuesQuerier interface {
	LabelValues(ctx context.Context, name, matchExpr string, limit int) ([]string, error)
}

// fetchSelectorLabelHelp — spoločné jadro selector-scoped `label help:` bloku
// (Loki D2 aj Prom D1). Per-kľúč soft-fail (blok sa len skráti); bez jediného
// použiteľného riadku vracia prvú chybu, inak blok. Kľúč bez hodnôt sa
// nerenderuje. semantics/knownOrder nil = bez sémantických viet (Prom labely
// nemajú vlastný register).
func fetchSelectorLabelHelp(ctx context.Context, client selectorLabelValuesQuerier, keys []string, matchExpr, prefix string, semantics map[string]string, knownOrder []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, obsHelpFetchTimeout)
	defer cancel()
	items := make([]obsHelpItem, 0, len(keys))
	var firstErr error
	for _, name := range keys {
		values, verr := client.LabelValues(ctx, name, matchExpr, obsHelpProbeValues)
		if verr != nil {
			if firstErr == nil {
				firstErr = verr
			}
			continue // soft-fail per kľúč: blok sa len skráti
		}
		if len(values) == 0 {
			continue // kľúč bez hodnôt = pre help nepoužiteľný
		}
		items = append(items, obsHelpItem{
			name:    name,
			values:  values,
			atLimit: len(values) >= obsHelpProbeValues,
		})
	}
	if len(items) == 0 {
		return "", firstErr
	}
	return buildObsHelpBlock(prefix, items, semantics, knownOrder), nil
}

// tempoTagHelpSuffix — TAIL `tag help:` blok pre tempo_search. Cache TTL;
// chyba fetchu → "" + WARN (soft-fail).
func (r *mcpToolsRunner) tempoTagHelpSuffix(ctx context.Context) string {
	if r.tempoObs == nil {
		return ""
	}
	now := time.Now()
	if block, ok := r.tempoHelp.get(now); ok {
		return block
	}
	block, err := r.fetchTempoTagHelp(ctx)
	if err != nil {
		r.warnToolHelp(toolTempoSearch, err)
		r.tempoHelp.put(now, "")
		return ""
	}
	r.tempoHelp.put(now, block)
	return block
}

// fetchTempoTagHelp — tag names + bounded hodnoty → `tag help:` blok.
func (r *mcpToolsRunner) fetchTempoTagHelp(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, obsHelpFetchTimeout)
	defer cancel()
	names, err := r.tempoObs.TagNames(ctx)
	if err != nil {
		return "", err
	}
	candidates := obsHelpCandidates(names, tempoKnownTagOrder)
	items := make([]obsHelpItem, 0, len(candidates))
	for _, name := range candidates {
		values, verr := r.tempoObs.TagValueList(ctx, name, obsHelpProbeValues)
		if verr != nil {
			continue // soft-fail per meno
		}
		if len(values) == 0 {
			continue
		}
		items = append(items, obsHelpItem{
			name:    name,
			values:  values,
			atLimit: len(values) >= obsHelpProbeValues,
		})
	}
	return buildObsHelpBlock(tagHelpLinePrefix, items, tempoKnownTagSemantics, tempoKnownTagOrder), nil
}

// obsHelpCandidates — bounded zoznam mien pre probe hodnôt: známe mená
// (poradie specu) ktoré API vrátilo, potom zvyšok abecedne; strop
// obsHelpProbeMaxNames. Determinizmus: vstupné poradie API sa ignoruje.
func obsHelpCandidates(available []string, knownOrder []string) []string {
	set := make(map[string]struct{}, len(available))
	for _, n := range available {
		if n = strings.TrimSpace(n); n != "" {
			set[n] = struct{}{}
		}
	}
	out := make([]string, 0, obsHelpProbeMaxNames)
	used := make(map[string]struct{}, obsHelpProbeMaxNames)
	for _, k := range knownOrder {
		if _, ok := set[k]; !ok {
			continue
		}
		out = append(out, k)
		used[k] = struct{}{}
		if len(out) >= obsHelpProbeMaxNames {
			return out
		}
	}
	rest := make([]string, 0, len(set))
	for n := range set {
		if _, ok := used[n]; !ok {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	for _, n := range rest {
		if len(out) >= obsHelpProbeMaxNames {
			break
		}
		out = append(out, n)
	}
	return out
}

// buildObsHelpBlock — spoločný builder (jeden kontrakt, tri zdroje): známe
// mená v poradí specu, zvyšok počet hodnôt desc + meno asc; každý riadok
// prefix + meno + počet/príklady + sémantická veta (len známe mená); blok sa
// zastaví PRED prekročením obsHelpBlockMaxBytes (nikdy neoreže riadok vpolovice).
func buildObsHelpBlock(prefix string, items []obsHelpItem, semantics map[string]string, knownOrder []string) string {
	if len(items) == 0 {
		return ""
	}
	ordered := obsHelpRankedItems(items, knownOrder)
	var sb strings.Builder
	for _, it := range ordered {
		line := obsHelpLine(prefix, it, semantics[it.name])
		if line == "" {
			continue
		}
		line = "\n" + line
		if sb.Len()+len(line) > obsHelpBlockMaxBytes {
			break // bounded: radšej menej riadkov než prekročený strop
		}
		sb.WriteString(line)
	}
	return sb.String()
}

// obsHelpRankedItems — deterministické poradie riadkov: známe mená podľa
// knownOrder, zvyšok počet hodnôt desc + meno asc (tiebreak zabraňuje
// nedeterminizmu pri rovnakom počte).
func obsHelpRankedItems(items []obsHelpItem, knownOrder []string) []obsHelpItem {
	byName := make(map[string]obsHelpItem, len(items))
	for _, it := range items {
		byName[it.name] = it
	}
	ordered := make([]obsHelpItem, 0, len(items))
	used := make(map[string]struct{}, len(items))
	for _, name := range knownOrder {
		if it, ok := byName[name]; ok {
			ordered = append(ordered, it)
			used[name] = struct{}{}
		}
	}
	rest := make([]obsHelpItem, 0, len(items))
	for _, it := range items {
		if _, ok := used[it.name]; !ok {
			rest = append(rest, it)
		}
	}
	sort.Slice(rest, func(i, j int) bool {
		if len(rest[i].values) != len(rest[j].values) {
			return len(rest[i].values) > len(rest[j].values)
		}
		return rest[i].name < rest[j].name
	})
	return append(ordered, rest...)
}

// obsHelpLine — jeden riadok bloku: "<prefix><meno>: <n>[+] values, e.g.
// <príklady>[; <sémantika>]". Hodnoty sa triedia (deterministické príklady),
// príklady sú jednoriadkové a bajtovo stropované; prázdne hodnoty → "".
func obsHelpLine(prefix string, it obsHelpItem, semantic string) string {
	values := make([]string, 0, len(it.values))
	for _, v := range it.values {
		if v = obsHelpExample(v); v != "" {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return ""
	}
	sort.Strings(values)
	examples := values
	if len(examples) > obsHelpMaxExamples {
		examples = examples[:obsHelpMaxExamples]
	}
	countFmt := obsHelpValuesFmt
	if it.atLimit {
		countFmt = obsHelpTruncatedValuesFmt
	}
	line := prefix + it.name + ": " + fmt.Sprintf(countFmt, len(it.values), strings.Join(examples, ", "))
	if semantic != "" {
		line += obsHelpSemanticSep + semantic
	}
	return line
}

// obsHelpExample — jeden príklad hodnoty: zbalí biele znaky (žiadne zalomenie
// v citovanom texte) a oreže na obsHelpExampleMaxBytes na rune hranici s "…".
func obsHelpExample(v string) string {
	v = strings.Join(strings.Fields(v), " ")
	if v == "" {
		return ""
	}
	if len(v) <= obsHelpExampleMaxBytes {
		return v
	}
	cut := obsHelpExampleMaxBytes
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut--
	}
	return v[:cut] + "…"
}

// warnToolHelp — WARN o zlyhanom label/tag help fetchi (house mapa kľúčov;
// telo odpovede ani hodnoty sa nelogujú — žiadne secrets).
func (r *mcpToolsRunner) warnToolHelp(tool string, err error) {
	if r.log == nil {
		return
	}
	r.log.Warn("tool help unavailable (labels/tags fetch failed)", map[string]any{
		"tool":             tool,
		"investigation_id": r.investigationID,
		"err":              err.Error(),
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
