// Raw query klienty pre observability zdroje (Loki + Prometheus) — read-only,
// bez auth headerov (AuthInCluster, caller in-cluster; rovnaký princíp ako
// LokiSource a OrbitClient). Thin clients pre observability tool handlery
// (requirement), modelované na LokiSource/OrbitClient konštruktor-pattern
//
//   - LokiQueryClient: ľubovoľná LogQL cez /loki/api/v1/query_range v jednom
//     ťahu. Na rozdiel od LokiSource.FetchWindow (pnutá kanonická orbit LogQL +
//     chunking) posiela presne tú LogQL, ktorú zadá volajúci — čo tool handler
//     potrebuje (model vie napísať vlastný LogQL). Read-only discovery labelov
//     (Labels/LabelValues, requirement) pre datasource prompt context.
//   - PromQueryClient: ľubovoľná PromQL cez /api/v1/query_range s pevným krokom.
//
// Výstup je kompaktný text (jeden riadok = jedna vzorka/záznam), nie JSON
// blob. review finding D2: dôkaz pri zbere (limit <= 0) je PLNÝ — všetky
// riadky, ktoré fetch vrátil, a plné riadky bez bajtového rezu; orezanie
// (tail-keep hlavička + JSON príznak, per-riadkový "…[skrátené]") patrí len
// bounded vetve (kladný limit) pre prompt/volajúceho s vlastným stropom.
// Červená chyba: prenos/decode/status, wrapped "ingest: loki query: %w" /
// "ingest: prom query: %w" (house štýl). DTO lokiEnvelope je spoločné
// s parser.go (reuse, rovnaký package).
package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

const (
	// obsQueryDefaultLimit — predvolený strop riadkov keď volajúci nepošle limit.
	obsQueryDefaultLimit = 100
	// obsQueryMaxLineBytes — strop dĺžky JEDNÉHO riadku v BOUNDED vetve
	// (bajty); dlhšie riadky sa orežú na rune hranici s "…[skrátené]"
	// príznakom. Dôkaz pri zbere (limit <= 0) sa NEOREZÁVA — plný riadok
	// (review finding D2).
	obsQueryMaxLineBytes = 512
	// obsMaxBody — obranný strop tela odpovede (rovnaká poistka ako orbitMaxBody):
	// bez neho by chybná/útočiaca odpoveď mohla minúť pamäť. Issue #253 R1
	// audit (S5): prekročenie stropu NIE je tichý drop — io.ReadAll prečíta
	// presne obsMaxBody bajtov, takže urezané JSON telo zhodí decode a vráti
	// typovanú chybu ("loki query: decode" / "prom query: decode"). Fetch strop
	// sa NEMENÍ (non-goal "nezvyšovať fetch capy").
	obsMaxBody = 8 << 20 // 8 MiB
	// PromQueryRangeStep — pevný krok Prom query_range dotazu. Pre raw query
	// nástroj stačí jeden bod na krok; 60 s je kompromis medzi granularitou a
	// payloadom (§2.1 Prom range). query_range nemá limit parameter →
	// orezáva sa client-side (QueryRange), nie v URL.
	PromQueryRangeStep = 60 * time.Second

	obsSep = " | " // oddeľovač stĺpcov v kompaktnom texte (ts | hodnota | …)

	// promMetadataPath — Prometheus metadata endpoint (P-1).
	promMetadataPath = "/api/v1/metadata"
	// promLabelsPath — Prometheus label-names endpoint (D1).
	promLabelsPath = "/api/v1/labels"
	// promMetadataLimitPerMetric — max záznamov per menina; 1 = server-side
	// dedup (pre `metric help:` stačí prvý záznam).
	promMetadataLimitPerMetric = "1"
	// statusSuccess — Prom/Loki obálkový status úspechu (house hodnota).
	statusSuccess = "success"
	// Chybové wrappery metadata fetchu (house štýl "ingest: <vec>: %w";
	// S1192: jediná tabuľka literálov).
	promMetadataErrWrap   = "ingest: prom metadata: %w"
	promMetadataErrDecode = "ingest: prom metadata: decode: %w"
	promMetadataErrStatus = "ingest: prom metadata: status %q"
)

// LokiQueryClient — raw LogQL query_range klient.
type LokiQueryClient struct {
	baseURL string
	client  *http.Client
}

// NewLokiQueryClient — konštruktor (house pattern: baseURL + *http.Client,
// nil klient ⇒ default s 30 s timeoutom, rovnako ako NewLokiSource).
func NewLokiQueryClient(baseURL string, client *http.Client) *LokiQueryClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &LokiQueryClient{baseURL: strings.TrimSuffix(baseURL, "/"), client: client}
}

// QueryRange — jeden /query_range ťah s ľubovoľnou LogQL nad [from, to]; limit
// je strop FETCHU (server-side `?limit`), nie strop uloženého dôkazu. Issue
// review finding D2: limit <= 0 = PLNÝ render (žiadny strop riadkov ani bajtov
// handler posiela 0), kladný limit = bounded vetva (tail-keep hlavička + JSON
// príznak + per-riadkové "…[skrátené]") pre prompt/volajúceho s vlastným
// stropom. Fetch strop sa nemení: limit <= 0 použije doterajší default
// obsQueryDefaultLimit pre `?limit` (žiadne zvyšovanie fetch capu).
func (c *LokiQueryClient) QueryRange(ctx context.Context, logql string, from, to time.Time, limit int) (string, error) {
	fetchLimit := limit
	if fetchLimit <= 0 {
		fetchLimit = obsQueryDefaultLimit
	}
	u := FormatQueryRange(c.baseURL, logql, from, to, fetchLimit)
	env, err := fetchLokiQueryEnvelope(ctx, c.client, u)
	if err != nil {
		return "", fmt.Errorf("ingest: loki query: %w", err)
	}
	return lokiEnvelopeToText(env, limit), nil
}

// fetchLokiQueryEnvelope — GET query_range URL + decode obálky + kontrola
// statusu. Reuse DTO lokiEnvelope (parser.go) a obsHTTPGet (spoločný transport).
// Chyby sú surové (bez "ingest:" prefixu) — zabalí ich až volajúci.
func fetchLokiQueryEnvelope(ctx context.Context, client *http.Client, u string) (lokiEnvelope, error) {
	var env lokiEnvelope
	raw, err := obsHTTPGet(ctx, client, u)
	if err != nil {
		return env, err
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return env, fmt.Errorf("loki query: decode: %w", err)
	}
	if env.Status != "success" {
		return env, fmt.Errorf("loki query: status %q", env.Status)
	}
	return env, nil
}

// lokiEnvelopeToText — [ts, line] páry na kompaktný text. review finding
// D2: limit <= 0 = PLNÝ dôkaz (všetky riadky, plné riadky — žiadny marker),
// kladný limit = bounded vetva (tail-keep + JSON príznak + per-riadkový rez).
func lokiEnvelopeToText(env lokiEnvelope, limit int) string {
	lines := make([]string, 0, len(env.Data.Result))
	for _, r := range env.Data.Result {
		for _, pair := range r.Values {
			lines = append(lines, obsFormatLokiPair(pair))
		}
	}
	if limit <= 0 {
		return strings.Join(lines, "\n")
	}
	return obsRenderBounded(obsTruncateLines(lines), limit)
}

// obsFormatLokiPair — jeden [ts, line] pair: "ts | line", PLNÝ (bez bajtového
// rezu — dôkaz pri zbere nesmie stratiť časť riadku; rez robí až bounded
// vetva cez obsTruncateLines).
func obsFormatLokiPair(pair [2]string) string {
	return obsFormatTS(pair[0]) + obsSep + pair[1]
}

// obsFormatTS — Loki timestamp (ns unix string, alebo RFC3339Nano) na čitateľnú
// UTC formu. parseTS/strconvParseNano sú z parser.go (reuse, rovnaký package).
func obsFormatTS(s string) string {
	if s == "" {
		return ""
	}
	if t := parseTS(s); !t.IsZero() {
		return t.UTC().Format(time.RFC3339Nano)
	}
	if ns, err := strconvParseNano(s); err == nil {
		return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
	}
	return s
}

// Labels — read-only zoznam názvov labelov z /loki/api/v1/labels (discovery
// pre datasource prompt context, requirement F-311). Prázdna množina
// (Loki vracia null/[] pre prázdny výsledok) NIE je chyba — vráti prázdny
// slice + nil; "tenant nemá labely" je legitímny stav a degradáciu (vypustenie
// sekcie) rieši volajúci.
func (c *LokiQueryClient) Labels(ctx context.Context) ([]string, error) {
	raw, err := obsHTTPGet(ctx, c.client, c.baseURL+"/loki/api/v1/labels")
	if err != nil {
		return nil, fmt.Errorf("ingest: loki labels: %w", err)
	}
	return decodeObsStringList(raw, "loki labels")
}

// LabelValues — read-only hodnoty jedného labelu z
// loki/api/v1/label/<name>/values (requirement: inventár service_name/namespace
// hodnôt do promptu; P-1: bounded `limit` parameter). name ide do
// cesty URL-escaped (PathEscape) — meno s "/" by inak rozdelilo segmenty cesty
// a Loki by dostal iný endpoint. Issue #260 D2: neprázdny matchExpr ide do
// `match[]` — server-side scoping na série vlastného LogQL selektora (entity-
// relevantné hodnoty namiesto cluster-wide); prázdny matchExpr = pôvodné
// cluster-wide správanie. limit > 0 → `?limit=N` (server-side strop počtu
// hodnôt, invariant "no large value sets without limit"); limit <= 0 →
// parameter sa NEposiela (pôvodné správanie volajúcich, ktorí stropujú až
// client-side). Prázdna množina → prázdny slice + nil (rovnaká tolerancia ako
// Labels).
func (c *LokiQueryClient) LabelValues(ctx context.Context, name, matchExpr string, limit int) ([]string, error) {
	u := c.baseURL + "/loki/api/v1/label/" + url.PathEscape(name) + "/values"
	q := url.Values{}
	if matchExpr != "" {
		q.Set("match[]", matchExpr)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	raw, err := obsHTTPGet(ctx, c.client, u)
	if err != nil {
		return nil, fmt.Errorf("ingest: loki label values: %w", err)
	}
	return decodeObsStringList(raw, "loki label values")
}

// obsStringListEnvelope — spoločná odpoveď Loki /labels, /label/<name>/values
// a Prom /api/v1/labels, /api/v1/label/<name>/values:
// {"status","data":["..."..]}. DTO HRANICA (pitfall note): data je
// []json.RawMessage, NIE []string — Loki vie vrátiť null prvky ("null" bajty)
// a jeden null by inak zhodil celý decode; rovnaká kultúra ako stream labely
// v lokiEnvelope (parser.go).
type obsStringListEnvelope struct {
	Status string            `json:"status"`
	Data   []json.RawMessage `json:"data"`
}

// decodeObsStringList — obálka → kontrola statusu + tolerantný zoznam
// reťazcov. ctxLabel ("loki labels" / "loki label values" / "prom labels" /
// "prom label values") vstupuje do chýb bez "ingest:" prefixu — ten doplní
// volajúca metóda (rovnaký vzor ako fetchLokiQueryEnvelope). Null
// (pitfall note), ne-reťazcový a prázdny prvok sa preskakuje; celková chyba =
// len prenos/decode/status.
func decodeObsStringList(raw []byte, ctxLabel string) ([]string, error) {
	var env obsStringListEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s: decode: %w", ctxLabel, err)
	}
	if env.Status != "success" {
		return nil, fmt.Errorf("%s: status %q", ctxLabel, env.Status)
	}
	out := make([]string, 0, len(env.Data))
	for _, item := range env.Data {
		if isNullLiteral(item) {
			continue // null prvok = "nie je hodnota" (pitfall note)
		}
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			continue // ne-reťazcový prvok → skip, nie celková chyba
		}
		if s == "" {
			continue // prázdny label/value je pre prompt nepoužiteľný šum
		}
		out = append(out, s)
	}
	return out, nil
}

// PromQueryClient — raw PromQL query_range klient (matrix/vector).
type PromQueryClient struct {
	baseURL string
	client  *http.Client
}

// NewPromQueryClient — konštruktor (house pattern: baseURL + *http.Client,
// nil klient ⇒ default s 30 s timeoutom).
func NewPromQueryClient(baseURL string, client *http.Client) *PromQueryClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &PromQueryClient{baseURL: strings.TrimSuffix(baseURL, "/"), client: client}
}

// QueryRange — jeden /api/v1/query_range ťah s ľubovoľnou PromQL nad [from, to].
// Step pevný (PromQueryRangeStep); query_range nemá limit parameter → limit je
// len strop RENDERU (nie fetchu). review finding D2: limit <= 0 = PLNÝ
// dôkaz (všetky vzorky, plné riadky; handler posiela 0), kladný limit =
// bounded vetva s tail-keep hlavičkou + JSON príznakom.
func (c *PromQueryClient) QueryRange(ctx context.Context, promql string, from, to time.Time, limit int) (string, error) {
	env, err := c.fetchMatrix(ctx, promql, from, to)
	if err != nil {
		return "", err
	}
	return promMatrixToText(env, limit), nil
}

// PromFilterResult — výsledok filtrovaného Prom query_range (D5)
// Text = bounded render LEN zhodných sérií; TotalSeries = počet sérií PRED
// filtrom (N do absence vety); MatchedSeries = počet sérií po filtre.
type PromFilterResult struct {
	Text          string
	TotalSeries   int
	MatchedSeries int
}

// QueryRangeFilter — ako QueryRange, ale filter (regexp) sa aplikuje na
// textovú reprezentáciu série (formatPromLabels — zoradené k=v) PRED
// renderom; nematchujúce série sa vôbec nevyrenderujú. Prázdny Text pri
// MatchedSeries == 0 znamená "žiadna séria nevyhovela" — volajúci (prom_query
// handler) z toho stavia citovateľnú absence formu. TotalSeries sa počíta
// pred filtrom, aby forma mohla povedať koľko sérií query vrátil. Issue #253
// D2: limit <= 0 = PLNÝ render (dôkaz pri zbere), kladný = bounded vetva.
func (c *PromQueryClient) QueryRangeFilter(ctx context.Context, promql string, from, to time.Time, limit int, filter *regexp.Regexp) (PromFilterResult, error) {
	env, err := c.fetchMatrix(ctx, promql, from, to)
	if err != nil {
		return PromFilterResult{}, err
	}
	return promMatrixFiltered(env, limit, filter), nil
}

// MetadataEntry — jedna položka Prom /api/v1/metadata pre meninu
// P-1): JSON kľúče "type"/"help"/"unit". Nositeľ `metric help:` riadkov v tool
// výsledkoch — help text z live Promethea je jediný autoritatívny zdroj
// významu metriky (napr. polarita litellm_deployment_state: 0 = healthy).
type MetadataEntry struct {
	Type string `json:"type"`
	Help string `json:"help"`
	Unit string `json:"unit"`
}

// promMetadataEnvelope — odpoveď Prom /api/v1/metadata: data = menina →
// zoznam unikátnych {type,help,unit} (viac záznamov, keď sa naprieč targetmi
// líšia; Prom dokumentácia). Neznáma menina → prázdna mapa, status stále
// "success" (nie chyba).
type promMetadataEnvelope struct {
	Status string                     `json:"status"`
	Data   map[string][]MetadataEntry `json:"data"`
}

// Metadata — GET /api/v1/metadata pre meninový filter (anchored regexp
// z adaptéra) + prvý záznam per menina (P-1). Rovnaký transport ako
// query_range (obsHTTPGet: bez auth, 30 s, 8 MiB strop). `limit_per_metric=1`
// dedupuje server-side; prvý prvok držíme aj keby server poslal viac. Prázdna
// data mapa = žiadna zhoda — volajúci fail-softuje na "(unavailable)"; tá istá
// fail-soft cesta platí pre chyby: prenos/decode/status sú typované (house
// wrapping), metadata NIKDY nezhodia samotný query.
func (c *PromQueryClient) Metadata(ctx context.Context, metricPattern string, limit int) (map[string]MetadataEntry, error) {
	q := url.Values{}
	if metricPattern != "" {
		q.Set("metric", metricPattern)
	}
	q.Set("limit_per_metric", promMetadataLimitPerMetric)
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	raw, err := obsHTTPGet(ctx, c.client, c.baseURL+promMetadataPath+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf(promMetadataErrWrap, err)
	}
	var env promMetadataEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf(promMetadataErrDecode, err)
	}
	if env.Status != statusSuccess {
		return nil, fmt.Errorf(promMetadataErrStatus, env.Status)
	}
	out := make(map[string]MetadataEntry, len(env.Data))
	for name, list := range env.Data {
		if len(list) == 0 {
			continue
		}
		out[name] = list[0]
	}
	return out, nil
}

// Labels — read-only zoznam názvov labelov z Prom /api/v1/labels
// D1 — discovery metadata: 49 % prom callov nesie málo informácie, model
// nevidí, aké labely datasource vôbec má). Prázdna množina (Prom vracia []) NIE
// je chyba — prázdny slice + nil; degradáciu (vypustenie bloku) rieši volajúci.
func (c *PromQueryClient) Labels(ctx context.Context) ([]string, error) {
	raw, err := obsHTTPGet(ctx, c.client, c.baseURL+promLabelsPath)
	if err != nil {
		return nil, fmt.Errorf("ingest: prom labels: %w", err)
	}
	return decodeObsStringList(raw, "prom labels")
}

// LabelValues — read-only hodnoty jedného labelu z Prom
// api/v1/label/<name>/values (D1 discovery). name ide do cesty
// URL-escaped (PathEscape) — rovnaká poistka ako Loki. Neprázdny matchExpr ide
// do `match[]` (Prom series selector) — server-side scoping na série vlastného
// selectora; prázdny matchExpr = cluster-wide hodnoty. limit > 0 → `?limit=N`
// (server-side strop počtu hodnôt), limit <= 0 → parameter sa NEposiela.
// Prázdna množina → prázdny slice + nil (rovnaká tolerancia ako Loki).
func (c *PromQueryClient) LabelValues(ctx context.Context, name, matchExpr string, limit int) ([]string, error) {
	u := c.baseURL + "/api/v1/label/" + url.PathEscape(name) + "/values"
	q := url.Values{}
	if matchExpr != "" {
		q.Set("match[]", matchExpr)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	raw, err := obsHTTPGet(ctx, c.client, u)
	if err != nil {
		return nil, fmt.Errorf("ingest: prom label values: %w", err)
	}
	return decodeObsStringList(raw, "prom label values")
}

// fetchMatrix — spoločný HTTP+decode krok oboch query_range ciest.
func (c *PromQueryClient) fetchMatrix(ctx context.Context, promql string, from, to time.Time) (promMatrixEnvelope, error) {
	var env promMatrixEnvelope
	u := FormatPromQueryRange(c.baseURL, promql, from, to)
	raw, err := obsHTTPGet(ctx, c.client, u)
	if err != nil {
		return env, fmt.Errorf("ingest: prom query: %w", err)
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return env, fmt.Errorf("ingest: prom query: decode: %w", err)
	}
	if env.Status != "success" {
		return env, fmt.Errorf("ingest: prom query: status %q", env.Status)
	}
	return env, nil
}

// FormatPromQueryRange — URL pre Prom /api/v1/query_range. start/end = unix
// sekundy (Prom norma), step pevný. query nemá limit parameter (na rozdiel od
// Loki) — limit rieši QueryRange client-side.
func FormatPromQueryRange(baseURL, query string, from, to time.Time) string {
	q := url.Values{}
	q.Set("query", query)
	q.Set("start", fmt.Sprintf("%d", from.Unix()))
	q.Set("end", fmt.Sprintf("%d", to.Unix()))
	q.Set("step", promStepString())
	return strings.TrimSuffix(baseURL, "/") + "/api/v1/query_range?" + q.Encode()
}

// promStepString — pevný krok ako Prom duration reťazec ("60s").
func promStepString() string {
	return fmt.Sprintf("%ds", int(PromQueryRangeStep/time.Second))
}

// promMatrixEnvelope — odpoveď Prom /api/v1/query_range. resultType "matrix"
// (alebo "vector") ⇒ values sú [ts, hodnota] páry; metric = label set.
type promMatrixEnvelope struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string    `json:"metric"`
			Values [][2]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// promMatrixToText — matrix série na kompaktný text, bounded na limit
// (bez filtra; wrapper nad promMatrixFiltered).
func promMatrixToText(env promMatrixEnvelope, limit int) string {
	return promMatrixFiltered(env, limit, nil).Text
}

// promMatrixFiltered — spoločný render: voliteľný filter (regexp) nad
// textovou reprezentáciou série; nematchujúce série sa preskočia. Vracia
// počty pred/po filtre pre citovateľnú absence formu (D5). Issue
// review finding D2: limit <= 0 = PLNÝ dôkaz (všetky vzorky, plné riadky)
// kladný limit = bounded vetva (tail-keep + JSON príznak + per-riadkový rez).
func promMatrixFiltered(env promMatrixEnvelope, limit int, filter *regexp.Regexp) PromFilterResult {
	res := PromFilterResult{TotalSeries: len(env.Data.Result)}
	var lines []string
	for _, r := range env.Data.Result {
		labels := formatPromLabels(r.Metric)
		if filter != nil && !filter.MatchString(labels) {
			continue
		}
		res.MatchedSeries++
		for _, v := range r.Values {
			lines = append(lines, obsFormatPromSample(v, labels))
		}
	}
	if limit <= 0 {
		res.Text = strings.Join(lines, "\n")
		return res
	}
	res.Text = obsRenderBounded(obsTruncateLines(lines), limit)
	return res
}

// obsFormatPromSample — jedna vzorka: "ts | hodnota | labels". Neplatná
// vzorka → "neplatná vzorka | labels" (preskočí sa, nie celková chyba). Riadok
// je PLNÝ (dôkaz pri zbere sa neorezáva; rez robí až bounded vetva).
func obsFormatPromSample(raw [2]json.RawMessage, labels string) string {
	ts, value, err := parsePromSample(raw)
	if err != nil {
		if labels == "" {
			return "neplatná vzorka"
		}
		return "neplatná vzorka" + obsSep + labels
	}
	line := ts.UTC().Format(time.RFC3339Nano) + obsSep + value
	if labels != "" {
		line += obsSep + labels
	}
	return line
}

// parsePromSample — [ts, hodnota] pair: ts = JSON číslo (sekundy), hodnota =
// JSON reťazec (Prom vracia hodnotu vždy ako string).
func parsePromSample(raw [2]json.RawMessage) (time.Time, string, error) {
	var sec float64
	if err := json.Unmarshal(raw[0], &sec); err != nil {
		return time.Time{}, "", fmt.Errorf("ts: %w", err)
	}
	var value string
	if err := json.Unmarshal(raw[1], &value); err != nil {
		return time.Time{}, "", fmt.Errorf("value: %w", err)
	}
	ts := time.Unix(0, int64(sec*1e9)).UTC()
	return ts, value, nil
}

// formatPromLabels — label set na "k1=v1,k2=v2" (abecedne, deterministické).
func formatPromLabels(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

// obsRenderBounded — BOUNDED vetva renderu: POSLEDNÝCH `limit` riadkov
// (tail-keep) plus zmrazená review finding hlavička o orezaní, ak ich bolo viac, plus
// JSON príznak orezania (review finding D3/D4, textutil.
// RenderBoundedTailFlagJSON — rovnaký kontrakt ako deployment_health S4).
// Poradie: [hlavička (bajtovo zmrazená, NEMENÍ SA)] → [JSON príznak
// {"truncated","total","shown","omitted_hint"}] → [POSLEDNÝCH limit riadkov].
// Prázdny zoznam → "" (žiadny output, žiadny príznak). limit <= 0 →
// obsQueryDefaultLimit (default sa aplikuje TU, pred volaním helpera); PLNÝ
// dôkaz pri zbere preto NIKDY nejde cez túto funkciu — volajúci (loki/prom
// render) vetví limit <= 0 na strings.Join. Time-series evidencia je
// chronologická — najčerstejšie vzorky sú na konci, preto tail-keep (head-keep
// ich ticho zahadzoval, forenzný nález bd93633d). Selekciu +
// hlavičku rieši textutil.TailKeepLines.
func obsRenderBounded(lines []string, limit int) string {
	if len(lines) == 0 {
		return ""
	}
	if limit <= 0 {
		limit = obsQueryDefaultLimit
	}
	out, _ := textutil.RenderBoundedTailFlagJSON(lines, limit)
	return out
}

// obsTruncateLines — per-riadkové orezanie na obsQueryMaxLineBytes pre BOUNDED
// vetvu (review finding D2): dôkaz pri zbere ostáva PLNÝ, "…[skrátené]" je
// explicitný marker orezaného renderu — nikdy tichý rez uloženého dôkazu.
func obsTruncateLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, ln := range lines {
		out[i] = obsTruncateLine(ln, obsQueryMaxLineBytes)
	}
	return out
}

// obsTruncateLine — oreže s na `max` bajtov na rune hranici; ak orezal, označí
// "…[skrátené]". Kratší vstup vracia bez zmeny (zápornejší/nulový max = bez rezu).
func obsTruncateLine(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…[skrátené]"
}

// obsHTTPGet — GET + kontrola stavu + obranné prečítanie tela. Bez auth
// headerov (vedomé, AuthInCluster). Spoločný transport pre Loki aj Prom raw
// klient; chyby bez "ingest:" prefixu (zabalí volajúci do svojho kontextu).
func obsHTTPGet(ctx context.Context, client *http.Client, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := httpfetch.ReadBounded(resp.Body, 512)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return httpfetch.ReadBounded(resp.Body, obsMaxBody)
}

// obsHTTPGetBearer — GET s Accept: application/json a voliteľným Bearer
// tokenom (prázdny bearer → žiadna Authorization hlavička). Vracia telo +
// status; chyba len pre transport/čítanie (status kontroluje volajúci) —
// spoločný transport tool-handler klientov argocd/litellm (requirement S7: dupl fix).
func obsHTTPGetBearer(ctx context.Context, client *http.Client, u, bearer string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("GET: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, rerr := httpfetch.ReadBounded(resp.Body, obsMaxBody)
	if rerr != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", rerr)
	}
	return body, resp.StatusCode, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
