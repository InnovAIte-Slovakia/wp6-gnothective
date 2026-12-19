package main

// Per-run prompt context authoring: datasource inventory context (cache + render),
// investigation guidance block, problem seed identity and bounded digest helpers.

// Wiretové adaptéry agent loop zásobníka (requirements
// dispatch F Step 8; #25/#26/#32/#33). Jediné miesto, kde core
// porty (investigate.Executor/DeadLetterSink, agentloop.Evidence*/ReportSink)
// stretnú store repository — vrstvenie §4.5: adaptéry žijú v cmd
// core nesmie importovať store (D5).
//
// Disciplina: wiring-only. Žiadna business logika v adaptéroch — len mapovanie
// polí + nevyhnutná ochrana zápisu (jsonb-safe obálka, DS-08 truncácia je
// volanie agentloop pomôcky, nie lokálna logika).
//
// Per-investigation väzba: agentloop.EvidenceRecorder port NENESIE
// investigation_id (loop.go:81). Recorder sa preto viaže per-run —
// investigationExecutor stavia AgentLoop na každú investigáciu zvlášť
// (čistá konštrukcia, žiadny I/O) a recorder dostane ID do closure.
// Zdieľané zostávajú len stateless závislosti (LLM klient, fetcher, report
// sink, slot allocator).

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// Stropy datasource kontextu (thin prompt disciplína §2.3b; issue
// requirement): ≤20 zobrazených labelov, ≤10 hodnôt na label (service_name/
// namespace), celý blok ≤2 KB (soft — pri pretečení sa skracujú zoznamy, RULE
// riadok sa NIKDY neoreže). Bez stropov by "inventár" mohol zaplaviť prvú user
// správu a vytlačiť metodiku.
const (
	maxDataSourceLabels       = 20
	maxDataSourceLabelValues  = 10
	maxDataSourceContextBytes = 2 * 1024
	// dataSourceContextTimeout — strop jedného label discovery probe; krátky
	// explicitný deadline drží štart investigácie (klient sám timeout nemá —
	// deadline je vecou call site, klient je thin, requirement).
	dataSourceContextTimeout = 5 * time.Second
	// dataSourceCacheTTL — životnosť in-memory cache datasource inventára
	// (F-311 „cache s TTL"): 5 minút, bez env knobu (rule 1
	// normatívna hodnota, nie ladenie).
	dataSourceCacheTTL = 5 * time.Minute
)

// dataSourceContextRule — fixné pravidlo bloku (requirement bod 4; zdroj 73×
// neplatných {job=~".+"}): každý LogQL selektor MUSÍ menovať aspoň jednu
// konkrétnu hodnotu labelu. Renderuje sa vždy, keď blok vznikne; soft cap ho
// nikdy neoreže.
const dataSourceContextRule = "- RULE: never use empty wildcard selectors like {job=~\".+\"} — every LogQL selector must name at least one concrete label value.\n"

// dataSourceExampleSvcPrefix — prefix LogQL príkladov so service_name v bloku
// (Sonar S1192: ten istý literal v troch vetvách renderu → jedna konštanta).
const dataSourceExampleSvcPrefix = "- Example LogQL: {service_name=\""

// dataSourceInventory — obsah jedného úspešného datasource probe (normalizovaný:
// labels ≤20 a namespace ≤10 so sortom; serviceName = abecedne zoradený zoznam
// BEZ stropu 10 — strop sa aplikuje až per-run po anchor rankingu, issue
// requirement S2: keby strop prebehol pred rankom, long-tail relevantné služby
// by v cache zanikli), pripravený na render.
type dataSourceInventory struct {
	labels      []string
	serviceName []string
	namespace   []string
}

// dataSourceCache — in-memory TTL cache datasource inventára (F-311
// „cache s TTL"; v1.1): drží sa na investigationExecutor (singleton
// z buildInvestigateExecutor) → zdieľaná naprieč behmi; mutex chráni súbežné
// investigation gorutiny (vzor JWKS cache, internal/api/jwks.go — injectnuteľný
// clock, žiadny time.Sleep v testoch). Expirácia → refetch; zlyhaný refetch sa
// NIKDY neobsluhuje stale hodnotou (norm-literal „pri výpadku sa sekcia
// vynechá", AK-3 byte-identické). clock/ttl = testovacie seams (zero →
// time.Now / dataSourceCacheTTL).
type dataSourceCache struct {
	mu    sync.Mutex
	at    time.Time // čas posledného úspešného probe
	inv   dataSourceInventory
	clock func() time.Time // nil → time.Now
	ttl   time.Duration    // <= 0 → dataSourceCacheTTL
}

// get — fresh inventár (vek < TTL) alebo ok=false (studená/expirovaná cache).
func (c *dataSourceCache) get() (dataSourceInventory, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || len(c.inv.labels) == 0 {
		return dataSourceInventory{}, false
	}
	if c.nowAt().Sub(c.at) >= c.ttlOrDefault() {
		return dataSourceInventory{}, false
	}
	return c.inv, true
}

// put — uloží úspešný inventár; prázdny inventár sa needuje (ďalší beh skúsi
// znova — zotavenie, keď Loki naskočí).
func (c *dataSourceCache) put(inv dataSourceInventory) {
	if len(inv.labels) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.nowAt()
	c.inv = inv
}

// nowAt — injectnuteľná hodina (seam pre TTL testy; doma time.Now).
func (c *dataSourceCache) nowAt() time.Time {
	if c.clock != nil {
		return c.clock()
	}
	return time.Now()
}

// ttlOrDefault — TTL cache (seam: testy môžu podať kratší).
func (c *dataSourceCache) ttlOrDefault() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return dataSourceCacheTTL
}

// dataSourceContextFor — dynamický datasource kontext pre prvú user správu
// (requirement, F-311): dostupné Loki labely (loki/api/v1/labels) +
// inventár hodnôt service_name/namespace (/loki/api/v1/label/<n>/values) +
// 2-3 príklady funkčnej LogQL z REÁLNYCH hodnôt + pravidlo zákazu prázdneho
// wildcard selektora. Rovnaký soft-fail princíp ako correctionMemoryFor/
// seedClusterContext: nil klient / timeout / chyba / prázdny zoznam labelov →
// "" (no-op: agentloop garantuje byte-identický prompt) — Loki probe down
// NESMIE zablokovať investigáciu (AK-3: degradácia, nie fatal).
//
// requirement S2 (CR-187-2 P1): service_name hodnoty sa pred stropom 10
// RADIA podľa relevancie voči anchorom klastra. Zvolený seam = clusterID
// string (tvar zrkadlí correctionMemoryFor(ctx, clusterID) — predchádzajúci
// precedens tej istej vrstvy; volajúci Run ho má v in.ClusterID a executor
// drží stateless repos, takže žiadny per-run stav v štruktúre netreba).
// Cache ostáva RAW (bez rankingu — dataSourceCache je tenant-wide singleton,
// anchory sú per-klaster) a ranking sa aplikuje per-run na OBOCH cestách
// (cache hit aj fresh fetch). Bez anchorov / pri prázdnom či neplatnom
// clusterID = čisto abecedné poradie (pôvodné správanie, byte-identické).
func (e *investigationExecutor) dataSourceContextFor(ctx context.Context, clusterID string) string {
	if e.lokiObs == nil {
		return "" // observability zdroj nenakonfigurovaný → no-op (soft)
	}
	// Per-run anchor tokeny (best-effort; nil = žiadne → abecedný fallback).
	tokens := e.anchorTokensFor(ctx, clusterID)
	// Fresh cache → render bez Loki probe (F-311 „cache s TTL"); expirovaná
	// cache sa NIKDY neobsluhuje — ide sa na refetch nižšie. Ranking beží
	// per-run nad RAW serviceName z cache (anchory nie sú súčasťou cache).
	if inv, ok := e.dsCache.get(); ok {
		return renderDataSourceContextBlock(inv.labels, rankServiceNameValues(inv.serviceName, tokens), inv.namespace)
	}
	ctx, cancel := context.WithTimeout(ctx, dataSourceContextTimeout)
	defer cancel()
	labels, err := e.lokiObs.Labels(ctx)
	if err != nil {
		e.warnDataSourceContext("loki labels fetch zlyhal", err)
		return ""
	}
	if len(labels) == 0 {
		e.warnDataSourceContext("loki nevratil ziadne labely", nil)
		return "" // prázdny tenant → blok bez obsahu by prompt len zaplevelil
	}
	sort.Strings(labels) // deterministický prompt (Loki radí, ale spoliehame sa na seba)
	if len(labels) > maxDataSourceLabels {
		labels = labels[:maxDataSourceLabels]
	}
	inv := dataSourceInventory{
		labels: labels,
		// service_name do cache BEZ stropu 10 (strop až po per-run rankingu —
		// inak by long-tail relevantné služby v cache zanikli).
		serviceName: e.labelValuesFor(ctx, labels, "service_name", 0),
		namespace:   e.labelValuesFor(ctx, labels, "namespace", maxDataSourceLabelValues),
	}
	e.dsCache.put(inv) // úspešný (neprázdny) inventár → fresh pre ďalšie behy
	return renderDataSourceContextBlock(inv.labels, rankServiceNameValues(inv.serviceName, tokens), inv.namespace)
}

// labelValuesFor — best-effort hodnoty jedného labelu: meno musí byť v zozname
// labelov (inak nil), fetch chyba/prázdno → nil (riadok sa vynechá, blok aj
// beh pokračujú), sort + strop limit (limit <= 0 = bez stropu: service_name sa
// stropí až po per-run anchor rankingu, requirement S2; namespace
// používa maxDataSourceLabelValues ako doteraz).
func (e *investigationExecutor) labelValuesFor(ctx context.Context, labels []string, name string, limit int) []string {
	if !slices.Contains(labels, name) {
		return nil // label v tenante neexistuje → riadok sa vynechá
	}
	values, err := e.lokiObs.LabelValues(ctx, name, "", 0) // match[] "" = cluster-wide; 0 = bez server-side limitu (strop až client-side, #205 P-1)
	if err != nil {
		e.warnDataSourceContext("loki label values fetch zlyhal ("+name+")", err)
		return nil
	}
	if len(values) == 0 {
		return nil
	}
	sort.Strings(values)
	if limit > 0 && len(values) > limit {
		values = values[:limit]
	}
	return values
}

// --- requirement S2: anchor ranking service_name hodnôt (CR-187-2 P1) ---

// anchorTokensFor — best-effort množina anchor tokenov klastra pre per-run
// ranking (requirement S2): SharedAnchors klastra + Anchors členov
// (hodnoty; lowercase, trim, multi-token hodnoty sa delia na biele znaky).
// Rovnaký soft-fail princíp ako correctionMemoryFor: nil repo / prázdny-či-
// neplatný clusterID / chyba čítania / nečitateľné anchory → nil (žiadne
// tokeny → čisto abecedné poradie = pôvodné správanie). Member čítania sú
// best-effort per člen (neúspešný člen sa preskočí — rovnaká kultúra ako
// distinctMemberFingerprints).
func (e *investigationExecutor) anchorTokensFor(ctx context.Context, clusterID string) []string {
	if e.repos.Clusters == nil || e.repos.Problems == nil || strings.TrimSpace(clusterID) == "" {
		return nil
	}
	id, err := store.ParseUUID(clusterID)
	if err != nil {
		return nil // neplatný cluster id → no-op (soft)
	}
	var tokens []string
	if cl, cerr := e.repos.Clusters.Get(ctx, id); cerr == nil {
		tokens = appendAnchorTokens(tokens, decodeAnchors(cl.SharedAnchors))
	}
	if members, merr := e.repos.Clusters.ListMembers(ctx, id); merr == nil {
		for _, m := range members {
			p, perr := e.repos.Problems.Get(ctx, m.ProblemInstanceID)
			if perr != nil {
				continue // soft-fail per člen
			}
			tokens = appendAnchorTokens(tokens, decodeAnchors(p.Anchors))
		}
	}
	return tokens
}

// appendAnchorTokens — anchory → normalizované tokeny: lowercase + trim,
// multi-token hodnoty (biele znaky) sa delia na jednotlivé tokeny; prázdne
// hodnoty sa preskakujú (nikdy prázdny token).
func appendAnchorTokens(dst []string, anchors []domain.Anchor) []string {
	for _, a := range anchors {
		v := strings.ToLower(strings.TrimSpace(a.Value))
		if v == "" {
			continue
		}
		dst = append(dst, strings.Fields(v)...)
	}
	return dst
}

// rankServiceNameValues — deterministický per-run ranking service_name hodnôt
// voči anchor tokenom (requirement S2, CR-187-2 P1): totálne poradie =
// skóre DESC, potom lexikograficky ASC (zero-score hodnoty = čisto abecedné
// poradie); strop maxDataSourceLabelValues sa aplikuje AŽ PO rankingu (dlhý
// chvost relevantných služieb prežije strop). Sort prebehne VŽDY (aj bez
// tokenov) — vstup je síce od labelValuesFor abecedný, ale invariant funkcie
// nesmie závisieť od volajúceho. Vstup sa NEmení — pracuje sa na kópii (cache
// ostáva raw). Bez tokenov je výsledok identický s pôvodným správaním
// (abecedné poradie + strop 10).
func rankServiceNameValues(values []string, tokens []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	// scores zostáva nil bez tokenov → čítanie z nil mapy = 0 (bezpečné I7):
	// všetky hodnoty majú skóre 0 → čisto abecedné poradie (pôvodné správanie).
	var scores map[string]int
	if len(tokens) > 0 {
		scores = make(map[string]int, len(out))
		for _, v := range out {
			scores[v] = serviceNameScore(v, tokens)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		si, sj := scores[out[i]], scores[out[j]]
		if si != sj {
			return si > sj
		}
		return out[i] < out[j]
	})
	if len(out) > maxDataSourceLabelValues {
		out = out[:maxDataSourceLabelValues]
	}
	return out
}

// serviceNameScore — skóre jednej service_name hodnoty voči množine anchor
// tokenov (requirement S2): 3 = presná zhoda s tokenom; 2 = vzájomný
// substring containment (value obsahuje token alebo token obsahuje value);
// 1 = segmentový prienik (value a token zdieľajú segment po delení na
// nealfanumerických hraniciach — napr. „csi-snapshotter“ a „system-csi“
// zdieľajú „csi“); 0 = žiadna zhoda. Case-insensitive (obojstranný lowercase,
// token trim — ochrana aj pre priame volania s neupraveným vstupom).
func serviceNameScore(value string, tokens []string) int {
	v := strings.ToLower(strings.TrimSpace(value))
	if v == "" {
		return 0
	}
	best := 0
	for _, raw := range tokens {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		m := exactOrContainment(v, t)
		if m == 3 {
			return 3
		}
		if m == 0 {
			m = segmentOverlapScore(v, t)
		}
		if m > best {
			best = m
		}
	}
	return best
}

// exactOrContainment — skóre presnej zhody / vzájomného substring containment
// (tiery 3 a 2; vstupy už normalizované volajúcim serviceNameScore).
func exactOrContainment(v, t string) int {
	switch {
	case v == t:
		return 3
	case strings.Contains(v, t) || strings.Contains(t, v):
		return 2
	default:
		return 0
	}
}

// segmentOverlapScore — skóre segmentového prieniku (tier 1; inak 0) — reuse
// segmentSet/segmentsOverlap pomôcok z S2.
func segmentOverlapScore(v, t string) int {
	if segmentsOverlap(segmentSet(v), segmentSet(t)) {
		return 1
	}
	return 0
}

// segmentSet — množina segmentov stringu po delení na nealfanumerických
// hraniciach (pomôcka skóre 1; prázdne segmenty sa preskakujú).
func segmentSet(s string) map[string]bool {
	segs := map[string]bool{}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		segs[seg] = true
	}
	return segs
}

// segmentsOverlap — true ak množiny segmentov majú neprázdny prienik.
func segmentsOverlap(a, b map[string]bool) bool {
	for seg := range a {
		if b[seg] {
			return true
		}
	}
	return false
}

// warnDataSourceContext — jednotný WARN pre soft-fail cesty datasource
// kontextu (fetch nikdy nezhadzuje beh; WARN drží degradáciu pozorovateľnú).
// nil logger (testy) → no-op.
func (e *investigationExecutor) warnDataSourceContext(msg string, err error) {
	if e.log == nil {
		return
	}
	kv := map[string]any{}
	if err != nil {
		kv["err"] = err.Error()
	}
	e.log.Warn("datasource context: "+msg, kv)
}

// renderDataSourceContextBlock — EN blok pre prvú user správu (verbatim
// injection; agentloop templating nerobí). Soft strop
// maxDataSourceContextBytes: pri pretečení sa skracujú zoznamy (najprv hodnoty,
// potom labely); RULE riadok ostáva vždy celý.
func renderDataSourceContextBlock(labels, serviceName, namespace []string) string {
	block := renderDataSourceContextOnce(labels, serviceName, namespace)
	for len(block) > maxDataSourceContextBytes {
		switch {
		case len(serviceName) > 0:
			serviceName = serviceName[:len(serviceName)-1]
		case len(namespace) > 0:
			namespace = namespace[:len(namespace)-1]
		case len(labels) > 1:
			labels = labels[:len(labels)-1]
		default:
			return block // soft cap: ďalej skracovať nemožno (nereálny vstup)
		}
		block = renderDataSourceContextOnce(labels, serviceName, namespace)
	}
	return block
}

// renderDataSourceContextOnce — jeden render bloku (bez cap logiky). Hodnotové
// riadky sa vynechajú, keď label chýba/nemá hodnoty; príklady LogQL sa stavajú
// IBA z reálnych hodnôt (service_name/namespace), nikdy nie wildcard selektor —
// keď reálne hodnoty nie sú, príklady sa vynechajú (blok nesie aspoň inventár
// labelov + pravidlo).
func renderDataSourceContextOnce(labels, serviceName, namespace []string) string {
	var b strings.Builder
	b.WriteString("DATASOURCE CONTEXT (observability inventory for this investigation)\n")
	b.WriteString("- Available Loki labels: " + strings.Join(labels, ", ") + "\n")
	if len(serviceName) > 0 {
		b.WriteString("- service_name values: " + strings.Join(serviceName, ", ") + "\n")
	}
	if len(namespace) > 0 {
		b.WriteString("- namespace values: " + strings.Join(namespace, ", ") + "\n")
	}
	if len(serviceName) > 0 {
		v0 := serviceName[0]
		b.WriteString(dataSourceExampleSvcPrefix + v0 + "\"} | logfmt | level=\"error\"\n")
		if len(namespace) > 0 {
			b.WriteString("- Example LogQL: {namespace=\"" + namespace[0] + "\", service_name=\"" + v0 + "\"} | logfmt\n")
		} else {
			b.WriteString(dataSourceExampleSvcPrefix + v0 + "\"} |= \"timeout\"\n")
		}
		if len(serviceName) > 1 {
			b.WriteString(dataSourceExampleSvcPrefix + serviceName[1] + "\"} |= \"timeout\"\n")
		}
	}
	b.WriteString(dataSourceContextRule)
	return b.String()
}

// --- requirement S4: dynamický INVESTIGATION GUIDANCE blok (P2) -------

// INVESTIGATION GUIDANCE blok (requirement S4, P2) — texty sú EN (prvá
// user správa je celá EN; rovnaký precedens ako EvidenceHint/CorrectionMemory/
// DataSourceContext — jazyk promptu, nie jazyk docs).
//
// Generická časť (guidanceNoteEmptyResultRetry) sa renderuje VŽDY, keď blok
// vzniká (Run = investigačný beh): empty-result retry politika bráni falošnému
// UNRESOLVED po prvom prázdnom výsledku tool query. Menované nástroje MUSIA
// byť run-reálne dostupné — loki_label_values/orbit_executions sú v statickej
// handled mape (unavailableToolsHandledThisRun), refetch_evidence je
// loop-internal handler (EvidenceFetcher non-nil v produkčnom Run). k8s_read/
// db_select sa v guidance texte ZÁMERNE NEuvádzajú: sú registrované BEZ
// handlera (unavailable note modelu hovorí "do NOT call") — odporúčanie v
// guidance by rozporovalo note a pálilo budget (kultúra).
//
// Category-gated časť (guidanceNoteArgoCD) sa renderuje LEN keď má klaster
// kategóriu k8s (triage.Category enum: dns/conn/auth/certs/http5xx/k8s/net/
// generic — triage/fingerprint.go:53-85; "k8s" = jediná trieda k8s-objektových/
// argocd problémov, createClusterFor ju perzistuje do E-03, funnel_l4.go:440) A
// argocd_api má pre tento beh nakonfigurovaný klient (env-gated — bez klienta
// by hint ukazoval na nástroj, ktorý unavailable note zakazuje). Obe podmienky
// sú soft: neúspešné čítanie kategórie (nil repo / neplatný clusterID / chyba
// Get) → generic-only (rovnaká soft-fail kultúra ako correctionMemoryFor/
// dataSourceContextFor).
const (
	guidanceNoteHeader           = "INVESTIGATION GUIDANCE (avoid false UNRESOLVED on empty results)\n"
	guidanceNoteEmptyResultRetry = "- If a query returns empty results, do NOT conclude UNRESOLVED immediately: " +
		"retry with alternative label values via loki_label_values, widen the selector or time range, " +
		"and cross-check other sources (orbit_executions, refetch_evidence) before giving up.\n"
	guidanceNoteArgoCD = "- Kubernetes category problems: when expected objects appear missing or absent " +
		"(e.g. CRDs, Deployments), verify their declared state in Argo CD Applications via argocd_api " +
		"before concluding they do not exist.\n"
	// guidanceNoteDNSAndCRD — D7: epistemická hygiena pre DNS a CRD.
	// dns_resolve JE dostupný (guidance ho nesmie zakazovať) — pravidlo len
	// určuje EVIDENČNÚ VÁHU jeho výsledku (existencia záznamu ≠ stav služby).
	// CRD registration NIE je tool — jediný zdroj je pred-seednutý
	// cluster_context_seed; model nesmie odkazovať na neexistujúci tool.
	guidanceNoteDNSAndCRD = "- dns_resolve is available, but its result is existence evidence only, not decisive proof of service state (a DNS record may exist while the service is down). " +
		"CRD registration is NOT available as a tool — the only source is the pre-loaded cluster_context_seed; do not reference tools that do not exist.\n"
	// guidanceNoteDiscoveryFirst — review finding: discovery-first politika
	// (3 riadky VERBATIM z issue, bez bullet prefixu) — zero series je zlyhanie
	// selectora, nie absencia veci; bráni vymýšľaniu domén (IP range, suffixy).
	guidanceNoteDiscoveryFirst = "discovery first: before filtering, confirm the label/metric/host exists for THIS entity\n" +
		"never invent domains: instance is host:port, not an IP range; metric names carry _total/_responses suffix\n" +
		"zero series is a failure of the selector, not absence of the thing — fix the selector or say so\n"
	// guidanceNoteProcAnchor — review finding P-7: kopa nesie `proc` kotvu
	// (identita producentského Orbit flow, anchorextract.ProcAnchor). Hint je
	// TEXT pre model: hodnota kotvy je dash-normalizovaná (lowercase + `_`→`-`).
	// Rezíduum note 7344 bod 2: kód hodnotu OVERUJE proti reálnym Orbit flow
	// menom (clusterHasMatchingProcAnchor) — bullet sa renderuje len pri zhode,
	// takže text môže hovoriť o zhode bez toho, aby ju model musel hádať.
	// Routing má zmysel, lebo orbit_executions je deterministický a od requirement
	// nesie executedAt/windowFrom/windowTo (časová os behov existuje).
	guidanceNoteProcAnchor = "- Proc anchor (anchor `Type:\"proc\"` = producer Orbit flow identity): " +
		"when the proc anchor value matches an Orbit flow name, query orbit_executions first — " +
		"the tool is deterministic and returns run timestamps/windows, so the execution history is evidence in its own right. " +
		"The anchor value is dash-normalized (lowercase, `_` replaced by `-`) — compare it loosely with the flow name.\n"
	// guidanceArgoCDCategory — hodnota ProblemCluster.Category, ktorá spúšťa
	// argocd hint (triage.Category() "k8s" — kotva typu k8s, fingerprint.go).
	guidanceArgoCDCategory = "k8s"
)

// guidanceNoteFor — per-run INVESTIGATION GUIDANCE blok pre prvú user správu
// (requirement S4): generická empty-result retry politika + category-
// gated argocd hint. Vždy neprázdny (Run = investigačný beh; agentloop
// garantuje byte-identický prompt IBA pre prázdny Config.GuidanceNote — iní
// calleri agentloopu pole neplnia). Render bez trailing separátora: blok
// končí "\n" posledného riadku (rovnaká kompozícia ako DataSourceContext/
// UnavailableToolsNote — žiadny extra prázdny riadok).
func (e *investigationExecutor) guidanceNoteFor(ctx context.Context, clusterID string) string {
	var b strings.Builder
	b.WriteString(guidanceNoteHeader)
	b.WriteString(guidanceNoteEmptyResultRetry)
	// review finding: discovery-first politika (3 riadky verbatim) — vždy
	// hneď za retry politikou (rovnaká téma: prázdny výsledok ≠ absencia).
	b.WriteString(guidanceNoteDiscoveryFirst)
	b.WriteString(guidanceNoteDNSAndCRD)
	if e.argocdObs != nil && e.clusterCategoryFor(ctx, clusterID) == guidanceArgoCDCategory {
		b.WriteString(guidanceNoteArgoCD)
	}
	// review finding P-7: proc kotva → orbit_executions-first hint. Bullet
	// sa renderuje LEN pri zhode hodnoty kotvy s reálnym Orbit flow menom
	// (rezíduum note 7344 bod 2: samotná prítomnosť typu over-triggeruje).
	// Soft-fail čítania (klaster aj Orbit) → bullet skip + WARN; beh pokračuje.
	if e.clusterHasMatchingProcAnchor(ctx, clusterID) {
		b.WriteString(guidanceNoteProcAnchor)
	}
	return b.String()
}

// clusterCategoryFor — best-effort kategória klastra pre guidance gate (issue
// requirement S4): nil repo / prázdny-či-neplatný clusterID / chyba Get → ""
// (soft-fail, gate sa nespustí; rovnaký čítací vzor ako correctionMemoryFor).
// Kategória sa normalizuje (lowercase + trim) — E-03 hodnota pochádza z
// triage.Category(), ale gate nesmie závisieť na veľkosti písmen/okrajových
// medzerách.
func (e *investigationExecutor) clusterCategoryFor(ctx context.Context, clusterID string) string {
	if e.repos.Clusters == nil || strings.TrimSpace(clusterID) == "" {
		return ""
	}
	id, err := store.ParseUUID(clusterID)
	if err != nil {
		return "" // neplatný cluster id → no-op (soft)
	}
	cl, cerr := e.repos.Clusters.Get(ctx, id)
	if cerr != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cl.Category))
}

// guidanceOrbitFlowTimeout — strop čítania flow mien z Orbit počas buildu
// guidance bloku (P-7 rezíduum): orbitObs je best-effort závislosť
// guidancu, nie behu — pomalý/visiaci Orbit nesmie zdržať štart investigácie
// (rovnaká kultúra ako dataSourceContextTimeout pre Loki inventár).
const guidanceOrbitFlowTimeout = 3 * time.Second

// clusterHasMatchingProcAnchor — gate pre P-7 orbit hint (rezíduum
// note 7344 bod 2): hint sa renderuje LEN keď hodnota `proc` kotvy klastra
// zodpovedá reálnemu Orbit flow menu (zhoda s flow, nie mere presence typu).
// Soft-fail: nil repo / prázdny-či-neplatný clusterID / žiadna proc kotva /
// žiadny Orbit klient → false bez čítania Orbitu; chyba Clusters.Get aj chyba
// čítania flowov → WARN + false (degradácia je pozorovateľná, beh pokračuje).
func (e *investigationExecutor) clusterHasMatchingProcAnchor(ctx context.Context, clusterID string) bool {
	anchors := e.procAnchorValuesFor(ctx, clusterID)
	if len(anchors) == 0 || e.orbitObs == nil {
		return false
	}
	flows, err := e.orbitFlowNames(ctx)
	if err != nil {
		e.warnGuidanceProcAnchor("orbit flows čítanie zlyhalo", clusterID, err)
		return false
	}
	return procAnchorMatchesFlow(anchors, flows)
}

// procAnchorValuesFor — hodnoty `proc` kotiev zo SharedAnchors klastra
// (models.go:55 — členské kotvy sa nečítajú, rovnaký zdroj ako pôvodný P-7
// guard). Best-effort: nil repo / prázdny-či-neplatný clusterID / nečitateľný
// jsonb → nil; chyba Get → WARN (chybová cesta nesmie byť tichá) + nil.
func (e *investigationExecutor) procAnchorValuesFor(ctx context.Context, clusterID string) []string {
	if e.repos.Clusters == nil || strings.TrimSpace(clusterID) == "" {
		return nil
	}
	id, err := store.ParseUUID(clusterID)
	if err != nil {
		return nil // neplatný cluster id → no-op (soft)
	}
	cl, cerr := e.repos.Clusters.Get(ctx, id)
	if cerr != nil {
		e.warnGuidanceProcAnchor("cluster čítanie zlyhalo", clusterID, cerr)
		return nil
	}
	var out []string
	for _, a := range decodeAnchors(cl.SharedAnchors) {
		if a.Type == anchorextract.ProcAnchorType {
			out = append(out, a.Value)
		}
	}
	return out
}

// orbitFlowNames — JEDEN summary-style Orbit call (GET /agents/flows) s
// vlastným stropom; per-anchor volania by pri viacerých kotvách zbytočne
// násobili latenciu. Chyba sa vracia volajúcemu (ten ju loguje a skipuje).
func (e *investigationExecutor) orbitFlowNames(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, guidanceOrbitFlowTimeout)
	defer cancel()
	return e.orbitObs.GetFlowNames(ctx)
}

// procAnchorMatchesFlow — čistá zhoda kotva↔flow (bez I/O, testovateľná):
// true ak niektorá hodnota kotvy po normalizácii zodpovedá niektorému
// reálnemu flow menu. Obe strany normalizuje TA ISTÁ funkcia
// (anchorextract.ProcAnchor: lowercase + `_`→`-`) — žiadna druhá, odlišná
// normalizácia (kotva aj flow name tak padnú na rovnaký tvar; `regex-error-
// scanner` ostáva, `checkout_pp_injection` → `checkout-pp-injection`).
func procAnchorMatchesFlow(anchors, flows []string) bool {
	if len(anchors) == 0 || len(flows) == 0 {
		return false
	}
	known := make(map[string]struct{}, len(flows))
	for _, flow := range flows {
		if a, ok := anchorextract.ProcAnchor(flow); ok {
			known[a.Value] = struct{}{}
		}
	}
	for _, v := range anchors {
		if a, ok := anchorextract.ProcAnchor(v); ok {
			if _, hit := known[a.Value]; hit {
				return true
			}
		}
	}
	return false
}

// warnGuidanceProcAnchor — jednotný WARN pre soft-fail cesty P-7 orbitu hintu
// (nil logger = ticho, rovnaká disciplína ako warnDataSourceContext). Payload
// nesie len cluster_id/err — žiadne tajomstvá.
func (e *investigationExecutor) warnGuidanceProcAnchor(msg, clusterID string, err error) {
	if e.log == nil {
		return
	}
	kv := map[string]any{"cluster_id": clusterID}
	if err != nil {
		kv["err"] = err.Error()
	}
	e.log.Warn("guidance proc anchor: "+msg, kv)
}

// --- problem seed pre report.problem (review finding #218 nález 3/AK-3) --------------

// problemContextFor — per-run seed identity pre report.problem (AK-3: report
// musí byť self-contained — min id/severity/summary). Linkage zistená v kóde:
// investigation nesie LEN problem_cluster_id (manager.Trigger dostáva cluster,
// store.Investigation nemá problem_instance stĺpec; actions.resolveCluster
// mapuje problem→cluster pred triggerom), preto triggering instance NIE je
// perzistovaná a nedá sa rekonštruovať. Volíme preto deterministického
// reprezentanta klastra: najvyšší recurrence_count, tie → najnovší first_seen,
// tie → najmenšie UUID (stabilné poradie aj pri rovnakých dátach). Ktorákoľvek
// fáza zlyhá → nil (soft-fail, WARN; agentloop nechá problem prázdny).
func (e *investigationExecutor) problemContextFor(ctx context.Context, clusterID string) *agentloop.ProblemContext {
	if e.repos.Clusters == nil || e.repos.Problems == nil {
		return nil
	}
	cid, err := store.ParseUUID(clusterID)
	if err != nil {
		return nil // neplatné cluster id → no-op (rovnaká soft kultúra ako seedClusterContext)
	}
	cl, err := e.repos.Clusters.Get(ctx, cid)
	if err != nil {
		e.warnProblemSeed(clusterID, "cluster", err)
		return nil
	}
	members, err := e.repos.Clusters.ListMembers(ctx, cid)
	if err != nil {
		e.warnProblemSeed(clusterID, "members", err)
		return nil
	}
	rep, ok := e.representativeProblem(ctx, members)
	if !ok {
		return nil // prázdny klaster / všetci členovia nečitateľní → nič na vyplnenie
	}
	severity := ""
	if rep.SeverityMedian.Valid {
		severity = rep.SeverityMedian.String
	}
	return &agentloop.ProblemContext{
		ID:              rep.ID.String(),
		Fingerprint:     rep.Fingerprint,
		Severity:        severity,
		Category:        cl.Category,
		FirstSeen:       rep.FirstSeen.UTC().Format(time.RFC3339),
		RecurrenceCount: rep.RecurrenceCount,
		AnchorsDigest:   problemAnchorsDigest(rep.Anchors, cl.SharedAnchors),
	}
}

// warnProblemSeed — soft-fail WARN (nil logger = ticho, rovnaká disciplina ako
// seedClusterContext). Payload nesie len cluster_id/step/err — žiadne tajomstvá.
func (e *investigationExecutor) warnProblemSeed(clusterID, step string, err error) {
	if e.log == nil {
		return
	}
	e.log.Warn("investigate: problem seed čítanie zlyhalo", map[string]any{
		"cluster_id": clusterID, "step": step, "err": err.Error(),
	})
}

// representativeProblem — deterministic representative výber z členov klastra
// (soft-fail per member: nečitateľný riadok sa preskočí). Poradie výberu je
// zdokumentované v problemContextFor; funkcia je čistá (žiadny I/O okrem Get).
func (e *investigationExecutor) representativeProblem(ctx context.Context, members []store.ClusterMember) (store.ProblemInstance, bool) {
	var best store.ProblemInstance
	found := false
	for _, m := range members {
		p, err := e.repos.Problems.Get(ctx, m.ProblemInstanceID)
		if err != nil {
			continue // soft-fail per member (rovnaká kultúra ako distinctMemberFingerprints)
		}
		if !found || preferProblemRepresentative(p, best) {
			best = p
			found = true
		}
	}
	return best, found
}

// preferProblemRepresentative — deterministické poradie reprezentanta:
// (1) vyšší recurrence_count, (2) novší first_seen, (3) menšie UUID (tiebreak
// proti map/DB ordering driftu).
func preferProblemRepresentative(candidate, current store.ProblemInstance) bool {
	if candidate.RecurrenceCount != current.RecurrenceCount {
		return candidate.RecurrenceCount > current.RecurrenceCount
	}
	if !candidate.FirstSeen.Equal(current.FirstSeen) {
		return candidate.FirstSeen.After(current.FirstSeen)
	}
	return candidate.ID.String() < current.ID.String()
}

// problemAnchorsDigestMaxBytes — bajtový strop digestu kotiev v summary
// (bounded; plné kotvy ostávajú v E-02/E-03, summary nesmie nafúknuť report).
const problemAnchorsDigestMaxBytes = 120

// problemAnchorsDigest — deterministický bounded digest kotiev reprezentanta:
// type:value, lowercase NIE (hodnoty sú case-sensitive entity), trim, dedupe,
// sort, join ",". Keď reprezentant nemá kotvy → fallback shared_anchors klastra
// (E-03). Nečitateľný JSON → prázdny digest (decodeAnchors soft-fail).
func problemAnchorsDigest(instanceAnchors, clusterAnchors []byte) string {
	anchors := decodeAnchors(instanceAnchors)
	if len(anchors) == 0 {
		anchors = decodeAnchors(clusterAnchors)
	}
	pairs := make([]string, 0, len(anchors))
	seen := make(map[string]struct{}, len(anchors))
	for _, a := range anchors {
		t, v := strings.TrimSpace(a.Type), strings.TrimSpace(a.Value)
		if t == "" || v == "" {
			continue
		}
		pair := t + ":" + v
		if _, ok := seen[pair]; ok {
			continue
		}
		seen[pair] = struct{}{}
		pairs = append(pairs, pair)
	}
	sort.Strings(pairs)
	return truncateBytesSafe(strings.Join(pairs, ","), problemAnchorsDigestMaxBytes)
}

// truncateBytesSafe — rune-safe bajtový strop (rez nie v strede UTF-8 runy;
// zrkadlí agentloop.truncateBytes, ktorý je privátny pre core balík).
func truncateBytesSafe(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// --- seedClusterContext: pred-seednie kontextu kopy do E-05 ---

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
