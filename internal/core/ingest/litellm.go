// LiteLLM proxy klient (requirement S4b) — read-only, thin klient pre
// litellm_api tool handler, modelovaný na house konštruktor-pattern (baseURL +
// voliteľný kľúč + *http.Client, nil klient ⇒ default s 30 s timeoutom):
//
//   - Models: GET {base}/v1/models (zoznam dostupných modelov; kompaktné
//     bounded riadky "id | owned_by=<owner>").
//   - Health: GET {base}/health (stav endpointov; live shape litellm proxy:
//     {"healthy_endpoints":[…],"unhealthy_endpoints":[…],"healthy_count":N,
//     "unhealthy_count":M} — counts + PLNÉ zoznamy healthy aj unhealthy mien,
//     žiadny strop a žiadne "…(+N)"; pomenovaný model dostane membership
//     riadok — healthy | unhealthy | not listed, D4).
//   - Liveliness: GET {base}/health/liveliness (liveness sonda; live shape
//     "I'm alive!"; 503 počas graceful shutdownu → honest error).
//
// Auth (issue body WINS): `Authorization: Bearer <GNOT_LITELLM_KEY>`; prázdny
// kľúč → žiadny header (transport ho neposiela — server odpovie 401). 401 →
// honest error s hintom na GNOT_LITELLM_KEY. Kľúč sa nikdy neloguje.
//
// Výstup je kompaktný text (per-riadok ≤ obsQueryMaxLineBytes, " | "
// oddeľovač); chyby wrapped "ingest: litellm <op>: %w" (house štýl). Issue
// #253 (review finding D2): dôkaz pri zbere nesie PLNÝ render — zoznamy sa nezoraďujú
// stropom, iba zalamujú na hranici mena; orezanie patrí renderu do promptu.
package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// LiteLLMClient — read-only LiteLLM proxy HTTP klient.
type LiteLLMClient struct {
	baseURL string
	// key — LiteLLM virtual key (GNOT_LITELLM_KEY). Prázdny = žiadny
	// Authorization header. Nikdy sa neloguje.
	key    string
	client *http.Client
}

// NewLiteLLMClient — konštruktor (house pattern: baseURL + kľúč + *http.Client,
// nil klient ⇒ default s 30 s timeoutom). Kľúč sa trimuje; prázdny/blank = bez
// Authorization headeru.
func NewLiteLLMClient(baseURL, key string, client *http.Client) *LiteLLMClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &LiteLLMClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		key:     strings.TrimSpace(key),
		client:  client,
	}
}

const (
	// liteLLMLivelinessBodyMax — strop TELA liveliness odpovede v RENDERI
	// výstupu ("liveliness: HTTP 200 | <telo>"). Fetch tela viaže spoločný
	// obsMaxBody (obsHTTPGetBearer) — táto konštanta fetch NEovplyvňuje.
	liteLLMLivelinessBodyMax = 200
)

// liteLLMModel — model položka podmnožina (/v1/models data[]; OpenAI tvar).
type liteLLMModel struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by"`
}

// liteLLMModelList — /v1/models odpoveď ({"data":[…]} obálka).
type liteLLMModelList struct {
	Data []liteLLMModel `json:"data"`
}

// liteLLMEndpoint — health endpoint položka podmnožina (model je nosný;
// api_base/error a desiatky ďalších polí sa neparsujú).
type liteLLMEndpoint struct {
	Model string `json:"model"`
}

// liteLLMHealth — /health odpoveď (live shape litellm proxy:
// healthy_endpoints/unhealthy_endpoints/healthy_count/unhealthy_count).
type liteLLMHealth struct {
	HealthyEndpoints   []liteLLMEndpoint `json:"healthy_endpoints"`
	UnhealthyEndpoints []liteLLMEndpoint `json:"unhealthy_endpoints"`
	HealthyCount       int               `json:"healthy_count"`
	UnhealthyCount     int               `json:"unhealthy_count"`
}

// Models — GET /v1/models (limit → tail-keep bounded riadky
// "id | owned_by=<owner>"; owned_by segment sa vynechá, keď chýba).
func (c *LiteLLMClient) Models(ctx context.Context, limit int) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/v1/models")
	if err != nil {
		return "", fmt.Errorf("ingest: litellm models: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm models: %w", liteLLMStatusError("litellm models", status, raw))
	}
	var list liteLLMModelList
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("ingest: litellm models: decode: %w", err)
	}
	lines := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		segs := []string{liteLLMOrDash(m.ID)}
		if owner := strings.TrimSpace(m.OwnedBy); owner != "" {
			segs = append(segs, "owned_by="+owner)
		}
		lines = append(lines, obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes))
	}
	return obsRenderBounded(lines, limit), nil
}

// Health — GET /health (live shape: counts + PLNÉ zoznamy healthy a unhealthy
// endpointov, bez stropu a bez "…(+N)"; D2). Voliteľný model (z
// tool args, D4) pridá membership riadok "membership: <model> = healthy|
// unhealthy|not listed"; bez modelu sa membership riadok neemituje.
func (c *LiteLLMClient) Health(ctx context.Context, model string) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/health")
	if err != nil {
		return "", fmt.Errorf("ingest: litellm health: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm health: %w", liteLLMStatusError("litellm health", status, raw))
	}
	var h liteLLMHealth
	if err := json.Unmarshal(raw, &h); err != nil {
		return "", fmt.Errorf("ingest: litellm health: decode: %w", err)
	}
	return strings.Join(liteLLMHealthLines(h, strings.TrimSpace(model)), "\n"), nil
}

// liteLLMHealthLines — render /health dôkazu: counts riadok, voliteľný
// membership riadok pomenovaného modelu, plné zoznamy healthy_endpoints a
// unhealthy_endpoints. Žiadny strop, žiadne "…(+N)" — orezanie smie urobiť
// až render do promptu (mimo tohto balíka).
func liteLLMHealthLines(h liteLLMHealth, model string) []string {
	lines := []string{"healthy=" + strconv.Itoa(h.HealthyCount) + " unhealthy=" + strconv.Itoa(h.UnhealthyCount)}
	if model != "" {
		lines = append(lines, "membership: "+model+" = "+liteLLMHealthMembership(h, model))
	}
	lines = append(lines, liteLLMHealthListLines("healthy_endpoints", h.HealthyEndpoints)...)
	lines = append(lines, liteLLMHealthListLines("unhealthy_endpoints", h.UnhealthyEndpoints)...)
	return lines
}

// liteLLMHealthMembership — kde pomenovaný model v /health odpovedi je:
// healthy | unhealthy | not listed. Exact match na trimované meno; model
// uvedený v oboch zoznamoch → healthy (poradie healthy → unhealthy).
func liteLLMHealthMembership(h liteLLMHealth, model string) string {
	if liteLLMHealthHasEndpoint(h.HealthyEndpoints, model) {
		return "healthy"
	}
	if liteLLMHealthHasEndpoint(h.UnhealthyEndpoints, model) {
		return "unhealthy"
	}
	return "not listed"
}

// liteLLMHealthHasEndpoint — exact match modelu v zozname endpointov.
func liteLLMHealthHasEndpoint(eps []liteLLMEndpoint, model string) bool {
	for _, ep := range eps {
		if strings.TrimSpace(ep.Model) == model {
			return true
		}
	}
	return false
}

// liteLLMHealthListLines — plný zoznam mien ako comma-joined riadky
// "<label>: a, b, …"; riadok sa ZALOMÍ na hranici mena, keď by prekročil
// obsQueryMaxLineBytes (pokračovanie odsadené dvomi medzerami). Orezanie sa
// NIKDY nerobí — meno, ktoré sa samo nezmestí, ostáva celé (dôkaz nesmie
// stratiť záznam).
func liteLLMHealthListLines(label string, eps []liteLLMEndpoint) []string {
	names := liteLLMEndpointNames(eps)
	if len(names) == 0 {
		return nil
	}
	const continuationIndent = "  "
	lines := make([]string, 0, 1+len(names)/8)
	cur := label + ": " + names[0]
	for _, name := range names[1:] {
		if len(cur)+len(", ")+len(name) > obsQueryMaxLineBytes {
			lines = append(lines, cur)
			cur = continuationIndent + name
			continue
		}
		cur += ", " + name
	}
	return append(lines, cur)
}

// liteLLMEndpointNames — trimnuté neprázdne mená endpointov v poradí odpovede
// (bez stropu a bez deduplikácie — dôkaz nesmie stratiť ani jeden záznam).
func liteLLMEndpointNames(eps []liteLLMEndpoint) []string {
	names := make([]string, 0, len(eps))
	for _, ep := range eps {
		if m := strings.TrimSpace(ep.Model); m != "" {
			names = append(names, m)
		}
	}
	return names
}

// Liveliness — GET /health/liveliness (200 → "liveliness: HTTP 200 | <telo>";
// telo sa trimuje o JSON quotes; 503 počas shutdownu → honest error).
func (c *LiteLLMClient) Liveliness(ctx context.Context) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/health/liveliness")
	if err != nil {
		return "", fmt.Errorf("ingest: litellm liveliness: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm liveliness: %w", liteLLMStatusError("litellm liveliness", status, raw))
	}
	line := "liveliness: HTTP " + strconv.Itoa(status)
	if body := liteLLMTrimBody(raw); body != "" {
		line += obsSep + obsTruncateLine(body, liteLLMLivelinessBodyMax)
	}
	return obsTruncateLine(line, obsQueryMaxLineBytes), nil
}

// Konštanty resource endpointov (review finding D2). Logs window je
// client-side (proxy /spend/logs/v2 vyžaduje start_date/end_date); formát
// RFC3339 je podľa docs.litellm.ai, tolerancia voči demo proxy je NEoverená
// live (komentár v Logs).
const (
	// liteLLMLogsEmptyNotice — prázdne pole logs = "no data" stav, NIE chyba
	// (proxy bez DB backendu alebo prázdne okno). Text vlastní citation
	// (AbsenceLiteLLMLogsEmpty) — review finding: jediný zdroj tvarov
	// rovnakú konštantu konzumuje klasifikátor IsAbsenceLike aj cmd obálka.
	liteLLMLogsEmptyNotice = citation.AbsenceLiteLLMLogsEmpty
	// liteLLMLogsWindow — default okno logs (posledných 24 h).
	liteLLMLogsWindow = 24 * time.Hour
)

// liteLLMSpendLog — podmnožina /spend/logs/v2 riadku (stabilné polia; zvyšok
// payloadu sa neparsuje).
type liteLLMSpendLog struct {
	RequestID   string  `json:"request_id"`
	Model       string  `json:"model"`
	Spend       float64 `json:"spend"`
	TotalTokens int     `json:"total_tokens"`
	StartTime   string  `json:"startTime"`
}

// liteLLMModelInfo — podmnožina /model/info data[] položky; ModelInfo je voľná
// mapa (renderuje sa len bezpečná podmnožina kľúčov).
type liteLLMModelInfo struct {
	ModelName string         `json:"model_name"`
	ModelInfo map[string]any `json:"model_info"`
}

// liteLLMModelInfoList — /model/info odpoveď ({"data":[…]} obálka).
type liteLLMModelInfoList struct {
	Data []liteLLMModelInfo `json:"data"`
}

// Metrics — GET /metrics (Prometheus exposition, text/plain): RAW text
// passthrough, žiadny json.Unmarshal. 401/403 = endpoint vypnutý alebo sa
// zmenila auth → typed honest error (resource sa nedá použiť, agent to musí
// vidieť). Ostatné non-2xx → house status error. Bounded render robí handler
// (runLiteLLM), klient vracia telo verbatim.
func (c *LiteLLMClient) Metrics(ctx context.Context) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/metrics")
	if err != nil {
		return "", fmt.Errorf("ingest: litellm metrics: %w", err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return "", fmt.Errorf("litellm metrics unavailable (HTTP %d — endpoint disabled or auth changed)", status)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm metrics: %w", liteLLMStatusError("litellm metrics", status, raw))
	}
	return string(raw), nil
}

// Logs — GET /spend/logs/v2?start_date=<RFC3339>&end_date=<RFC3339> (default
// okno posledných 24 h, UTC). Pole riadkov → compact text; limit <= 0 = PLNÝ
// render (dôkaz pri zbere nesmie stratiť riadky, D2), kladný limit
// = tail-keep (prompt-side/volajúci s vlastným stropom). Prázdne pole =
// deterministické "no data" hlásenie (NIE chyba); non-2xx → honest error
// menujúci resource. Presný formát dátumov voči demo proxy je NEoverený live
// (docs kontrakt; code comment podľa frozen spec).
func (c *LiteLLMClient) Logs(ctx context.Context, limit int) (string, error) {
	now := time.Now().UTC()
	q := url.Values{}
	q.Set("start_date", now.Add(-liteLLMLogsWindow).Format(time.RFC3339))
	q.Set("end_date", now.Format(time.RFC3339))
	raw, status, err := c.get(ctx, c.baseURL+"/spend/logs/v2?"+q.Encode())
	if err != nil {
		return "", fmt.Errorf("ingest: litellm logs: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm logs: %w", liteLLMStatusError("litellm logs", status, raw))
	}
	var rows []liteLLMSpendLog
	if err := json.Unmarshal(raw, &rows); err != nil {
		return "", fmt.Errorf("ingest: litellm logs: decode: %w", err)
	}
	if len(rows) == 0 {
		return liteLLMLogsEmptyNotice, nil
	}
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		lines = append(lines, liteLLMSpendLogLine(row))
	}
	if limit <= 0 {
		return strings.Join(lines, "\n"), nil
	}
	return obsRenderBounded(lines, limit), nil
}

// ModelInfo — GET /model/info ({"data":[{model_name, model_info{…}}]}): model
// name + bezpečná metadata podmnožina (id/mode/db_model/base_model; kľúče sú
// server-side maskované). limit <= 0 = PLNÝ render (D2), kladný
// limit = tail-keep; prázdne data → "" (normálny prázdny stav, parita s
// Models).
func (c *LiteLLMClient) ModelInfo(ctx context.Context, limit int) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/model/info")
	if err != nil {
		return "", fmt.Errorf("ingest: litellm model_info: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm model_info: %w", liteLLMStatusError("litellm model_info", status, raw))
	}
	var list liteLLMModelInfoList
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("ingest: litellm model_info: decode: %w", err)
	}
	lines := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		lines = append(lines, liteLLMModelInfoLine(m))
	}
	if limit <= 0 {
		return strings.Join(lines, "\n"), nil
	}
	return obsRenderBounded(lines, limit), nil
}

// liteLLMSpendLogLine — compact riadok spend logu (request_id | model |
// spend=… | tokens=… | start=…; chýbajúce segmenty sa vynechajú).
func liteLLMSpendLogLine(l liteLLMSpendLog) string {
	segs := []string{liteLLMOrDash(l.RequestID), liteLLMOrDash(l.Model)}
	if l.Spend != 0 {
		segs = append(segs, "spend="+strconv.FormatFloat(l.Spend, 'f', 6, 64))
	}
	if l.TotalTokens > 0 {
		segs = append(segs, "tokens="+strconv.Itoa(l.TotalTokens))
	}
	if st := strings.TrimSpace(l.StartTime); st != "" {
		segs = append(segs, "start="+st)
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// liteLLMModelInfoLine — compact riadok model_info (model_name | id=… |
// mode=… | db_model=… | base_model=…; len bezpečná podmnožina).
func liteLLMModelInfoLine(m liteLLMModelInfo) string {
	segs := []string{liteLLMOrDash(m.ModelName)}
	for _, key := range []string{"id", "mode", "db_model", "base_model"} {
		if v, ok := m.ModelInfo[key].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				segs = append(segs, key+"="+s)
			}
		}
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// get — GET s Accept: application/json + voliteľným Bearer auth (kľúč
// nenastavený → žiadny header). Vracia telo + status; chyba len pre transport/
// čítanie (status kontroluje volajúci) — zdieľaná implementácia
// obsHTTPGetBearer (requirement S7: dupl fix, spoločná s argocd).
func (c *LiteLLMClient) get(ctx context.Context, u string) ([]byte, int, error) {
	return obsHTTPGetBearer(ctx, c.client, u, c.key)
}

// liteLLMStatusError — ne-200 status → honest error s krátkym výrezom tela;
// 401 (chýbajúci/neplatný kľúč) dostáva explicitný hint na GNOT_LITELLM_KEY
// (S4b: AK-4 401 surface).
func liteLLMStatusError(op string, status int, body []byte) error {
	if len(body) > 512 {
		body = body[:512]
	}
	excerpt := strings.TrimSpace(string(body))
	if status == http.StatusUnauthorized {
		return fmt.Errorf("%s: HTTP %d: %s (chýbajúci/neplatný LiteLLM kľúč — nastav GNOT_LITELLM_KEY, Authorization: Bearer)", op, status, excerpt)
	}
	return fmt.Errorf("%s: HTTP %d: %s", op, status, excerpt)
}

// liteLLMTrimBody — telo liveliness odpovede: JSON string tvar (FastAPI:
// "I'm alive!") → bez quotes; whitespace trim; prázdne → "".
func liteLLMTrimBody(raw []byte) string {
	return strings.Trim(strings.TrimSpace(string(raw)), "\"")
}

// liteLLMOrDash — prázdna hodnota → "-" (stabilné stĺpce v kompaktnom riadku).
func liteLLMOrDash(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return "-"
	}
	return s
}

// Konštanty deployment_health resource (requirement). Wire mená metrík sú
// presné názvy z litellm proxy /metrics/ exposície (binding výskum 2026-10-24);
// model_id je na live vzorkách prázdne, preto kľúč deploymentu = api_base +
// litellm_model_name.
const (
	// liteLLMDeploymentMetricsPath — exposition endpoint s trailing slash
	// (nginx robí 307 z /metrics na /metrics/; ideme priamo na cieľ).
	liteLLMDeploymentMetricsPath = "/metrics/"
	// liteLLMMetricSuccessResponses — counter úspešných odpovedí deploymentu.
	liteLLMMetricSuccessResponses = "litellm_deployment_success_responses_total"
	// liteLLMMetricFailureResponses — counter zlyhaných odpovedí deploymentu.
	liteLLMMetricFailureResponses = "litellm_deployment_failure_responses_total"
	// liteLLMMetricCooledDown — counter cooldown udalostí deploymentu.
	liteLLMMetricCooledDown = "litellm_deployment_cooled_down_total"
	// liteLLMMetricDeploymentState — GAUGE stavu deploymentu (0/1/2, bez _total).
	liteLLMMetricDeploymentState = "litellm_deployment_state"
	// liteLLMLabelAPIBase — label base URL deploymentu (časť kľúča).
	liteLLMLabelAPIBase = "api_base"
	// liteLLMLabelModelName — label litellm model mena (časť kľúča).
	liteLLMLabelModelName = "litellm_model_name"
	// liteLLMLabelPID — worker pid label; "compacted" = cross-worker agregát.
	liteLLMLabelPID = "pid"
	// liteLLMPIDCompacted — hodnota pid labelu pre cross-worker agregát.
	liteLLMPIDCompacted = "compacted"
	// liteLLMDeploymentNoMatch — explicitná forma filtra bez zhody (NIE chyba).
	// Text vlastní citation (AbsenceLiteLLMDeploymentNoMatch); producent
	// pripája filter suffix " (api_base=…, model=…)".
	liteLLMDeploymentNoMatch = citation.AbsenceLiteLLMDeploymentNoMatch
	// liteLLMDeploymentColdNotice — žiadne per-deployment vzorky (studené
	// countery alebo vypnuté per-deployment metriky) = explicitný zero stav.
	// Text vlastní citation (AbsenceLiteLLMDeploymentCold).
	liteLLMDeploymentColdNotice = citation.AbsenceLiteLLMDeploymentCold
)

// liteLLMSample — jedna vzorka exposition textu (meno, label mapa, hodnota);
// timestamp ani exempláre sa neparsujú (klient ich nepotrebuje).
type liteLLMSample struct {
	name   string
	labels map[string]string
	value  float64
}

// liteLLMCounterAgg — súčet jednej counter rodiny pre deployment: series s
// pid="compacted" (cross-worker agregát) má prednosť pred súčtom worker sérií —
// inak by vznikol double-count.
type liteLLMCounterAgg struct {
	compacted    float64
	workers      float64
	hasCompacted bool
}

// add — pripočíta vzorku; compacted séria sa počíta oddelene od worker sérií.
func (a *liteLLMCounterAgg) add(value float64, compacted bool) {
	if compacted {
		a.compacted += value
		a.hasCompacted = true
		return
	}
	a.workers += value
}

// total — compacted séria, keď pre deployment existuje, inak súčet worker sérií.
func (a *liteLLMCounterAgg) total() float64 {
	if a.hasCompacted {
		return a.compacted
	}
	return a.workers
}

// liteLLMDeploymentKey — kľúč deploymentu (api_base + litellm_model_name;
// model_id je na live vzorkách prázdne).
type liteLLMDeploymentKey struct {
	apiBase string
	model   string
}

// liteLLMDeploymentAgg — agregát jedného deploymentu: tri countery + posledná
// hodnota state gauge (hasState=false, keď state séria chýba).
type liteLLMDeploymentAgg struct {
	success    liteLLMCounterAgg
	failure    liteLLMCounterAgg
	cooledDown liteLLMCounterAgg
	state      float64
	hasState   bool
}

// DeploymentHealth — GET /metrics/ (Prometheus exposition, text/plain) →
// agregát per deployment: success/failure/cooled_down countery + state gauge.
// Filter apiBase/model je exact match na labely (prázdny = všetky deploymenty).
// Issue #253 D2: limit <= 0 = PLNÝ render (dôkaz pri zbere nesmie stratiť
// deployment; handler posiela 0), kladný limit = tail-keep bounded vetva pre
// prompt/volajúceho s vlastným stropom — tá emituje JSON príznak orezania
// (truncated/total/shown/omitted_hint), nikdy "…(+N)". Chýbajúca rodina =
// explicitná nula (NIE chyba), filter bez zhody = explicitné "no deployments
// match" (NIE chyba). 401/403 = endpoint vypnutý/zmenená auth → typed honest
// error.
func (c *LiteLLMClient) DeploymentHealth(ctx context.Context, apiBase, model string, limit int) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+liteLLMDeploymentMetricsPath)
	if err != nil {
		return "", fmt.Errorf("ingest: litellm deployment_health: %w", err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return "", fmt.Errorf("litellm deployment_health unavailable (HTTP %d — endpoint disabled or auth changed)", status)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: litellm deployment_health: %w", liteLLMStatusError("litellm deployment_health", status, raw))
	}
	base, name := strings.TrimSpace(apiBase), strings.TrimSpace(model)
	aggs := liteLLMAggregateDeployments(liteLLMParseSamples(string(raw)), base, name)
	return liteLLMDeploymentHealthText(aggs, base, name, limit), nil
}

// liteLLMParseSamples — úzky parser Prometheus exposition textu: každý dátový
// riadok → vzorka; prázdne riadky, komentáre (# HELP/# TYPE) a neparsovateľné
// riadky sa preskakujú (tolerancia voči cudzím metrikám).
func liteLLMParseSamples(text string) []liteLLMSample {
	var out []liteLLMSample
	for _, line := range strings.Split(text, "\n") {
		if s, ok := liteLLMParseSampleLine(line); ok {
			out = append(out, s)
		}
	}
	return out
}

// liteLLMParseSampleLine — jeden riadok → vzorka; ok=false pre komentár,
// prázdny riadok, neplatnú alebo ne-konečnú hodnotu (NaN/Inf).
func liteLLMParseSampleLine(line string) (liteLLMSample, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return liteLLMSample{}, false
	}
	name, rest, ok := liteLLMSplitSampleName(line)
	if !ok {
		return liteLLMSample{}, false
	}
	labels, rest, ok := liteLLMSplitLabels(rest)
	if !ok {
		return liteLLMSample{}, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return liteLLMSample{}, false
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return liteLLMSample{}, false
	}
	return liteLLMSample{name: name, labels: labels, value: value}, true
}

// liteLLMSplitSampleName — "meno{…"} alebo "meno hodnota" → meno + zvyšok
// (zvyšok začína '{', keď má vzorka labely).
func liteLLMSplitSampleName(line string) (string, string, bool) {
	brace := strings.IndexByte(line, '{')
	space := strings.IndexByte(line, ' ')
	if brace >= 0 && (space < 0 || brace < space) {
		name := strings.TrimSpace(line[:brace])
		return name, line[brace:], name != ""
	}
	if space < 0 {
		return "", "", false
	}
	name := strings.TrimSpace(line[:space])
	return name, line[space+1:], name != ""
}

// liteLLMSplitLabels — `{k="v",…}` prefix → label mapa + zvyšok (hodnota);
// bez '{' → prázdna mapa. Neukončená zátvorka → ok=false.
func liteLLMSplitLabels(rest string) (map[string]string, string, bool) {
	if !strings.HasPrefix(rest, "{") {
		return nil, rest, true
	}
	end := liteLLMLabelsEnd(rest)
	if end < 0 {
		return nil, "", false
	}
	return liteLLMParseLabelPairs(rest[1:end]), rest[end+1:], true
}

// liteLLMLabelsEnd — index uzatváracej '}' mimo quote (label hodnoty môžu
// obsahovať escapované úvodzovky a čiarky); -1 keď zátvorka chýba.
func liteLLMLabelsEnd(s string) int {
	inQuote, escaped := false, false
	for i := 1; i < len(s); i++ {
		switch ch := s[i]; {
		case escaped:
			escaped = false
		case inQuote && ch == '\\':
			escaped = true
		case ch == '"':
			inQuote = !inQuote
		case ch == '}' && !inQuote:
			return i
		}
	}
	return -1
}

// liteLLMParseLabelPairs — `k="v",k2="v2"` → mapa; delí sa len na čiarkach
// mimo quote (escape-aware).
func liteLLMParseLabelPairs(body string) map[string]string {
	labels := make(map[string]string)
	inQuote, escaped, start := false, false, 0
	for i := 0; i < len(body); i++ {
		ch := body[i]
		switch {
		case escaped:
			escaped = false
		case inQuote && ch == '\\':
			escaped = true
		case ch == '"':
			inQuote = !inQuote
		case ch == ',' && !inQuote:
			liteLLMPutLabelPair(labels, body[start:i])
			start = i + 1
		}
	}
	liteLLMPutLabelPair(labels, body[start:])
	return labels
}

// liteLLMPutLabelPair — jeden `k="v"` pár do mapy; neplatný/neukončený pár sa
// preskočí, hodnota sa odescapuje.
func liteLLMPutLabelPair(labels map[string]string, pair string) {
	eq := strings.IndexByte(pair, '=')
	if eq <= 0 {
		return
	}
	key := strings.TrimSpace(pair[:eq])
	val := strings.TrimSpace(pair[eq+1:])
	if key == "" || len(val) < 2 || val[0] != '"' || val[len(val)-1] != '"' {
		return
	}
	labels[key] = liteLLMUnescapeLabelValue(val[1 : len(val)-1])
}

// liteLLMUnescapeLabelValue — Prometheus escape sekvencie label hodnôt
// (\\, \", \n) → znaky; neznáma sekvencia ostáva verbatim.
func liteLLMUnescapeLabelValue(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case '\\':
				b.WriteByte('\\')
			case '"':
				b.WriteByte('"')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// liteLLMAggregateDeployments — vzorky → agregát per deployment; filter
// apiBase/model je exact match (prázdny = všetky). Vzorky bez api_base aj
// litellm_model_name sa preskakujú (nedajú sa priradiť deploymentu).
func liteLLMAggregateDeployments(samples []liteLLMSample, apiBase, model string) map[liteLLMDeploymentKey]*liteLLMDeploymentAgg {
	out := make(map[liteLLMDeploymentKey]*liteLLMDeploymentAgg)
	for _, s := range samples {
		key, ok := liteLLMDeploymentKeyOf(s.labels, apiBase, model)
		if !ok {
			continue
		}
		agg, present := out[key]
		if !present {
			agg = &liteLLMDeploymentAgg{}
			out[key] = agg
		}
		liteLLMApplySample(agg, s)
	}
	return out
}

// liteLLMDeploymentKeyOf — labely → kľúč deploymentu; ok=false pri vzorke bez
// identity alebo mimo filtra.
func liteLLMDeploymentKeyOf(labels map[string]string, apiBase, model string) (liteLLMDeploymentKey, bool) {
	base := strings.TrimSpace(labels[liteLLMLabelAPIBase])
	name := strings.TrimSpace(labels[liteLLMLabelModelName])
	if base == "" && name == "" {
		return liteLLMDeploymentKey{}, false
	}
	if apiBase != "" && base != apiBase {
		return liteLLMDeploymentKey{}, false
	}
	if model != "" && name != model {
		return liteLLMDeploymentKey{}, false
	}
	return liteLLMDeploymentKey{apiBase: base, model: name}, true
}

// liteLLMApplySample — vzorka do agregátu podľa mena metriky (4 rodiny;
// cudzie metriky sa ignorujú). State gauge: posledná vzorka pre kľúč vyhráva.
func liteLLMApplySample(agg *liteLLMDeploymentAgg, s liteLLMSample) {
	compacted := s.labels[liteLLMLabelPID] == liteLLMPIDCompacted
	switch s.name {
	case liteLLMMetricSuccessResponses:
		agg.success.add(s.value, compacted)
	case liteLLMMetricFailureResponses:
		agg.failure.add(s.value, compacted)
	case liteLLMMetricCooledDown:
		agg.cooledDown.add(s.value, compacted)
	case liteLLMMetricDeploymentState:
		agg.state, agg.hasState = s.value, true
	default:
		return
	}
}

// liteLLMDeploymentHealthText — agregát → deterministické kompaktné riadky
// (model | api_base=… | state=… | success=… | failure=… | cooled_down=…;
// zoradené podľa api_base a modelu). Prázdny agregát: filter → no-match text,
// bez filtra → cold notice (explicitná nula, NIE chyba). Issue #253 D2:
// limit <= 0 = plný join všetkých riadkov (dôkaz pri zbere), kladný limit =
// tail-keep s JSON príznakom orezania (bounded vetva — žiadne "…(+N)").
func liteLLMDeploymentHealthText(aggs map[liteLLMDeploymentKey]*liteLLMDeploymentAgg, apiBase, model string, limit int) string {
	if len(aggs) == 0 {
		if apiBase == "" && model == "" {
			return liteLLMDeploymentColdNotice
		}
		return liteLLMDeploymentNoMatch + liteLLMDeploymentFilterSuffix(apiBase, model)
	}
	keys := make([]liteLLMDeploymentKey, 0, len(aggs))
	for key := range aggs {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].apiBase != keys[j].apiBase {
			return keys[i].apiBase < keys[j].apiBase
		}
		return keys[i].model < keys[j].model
	})
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, liteLLMDeploymentHealthLine(key, aggs[key]))
	}
	if limit <= 0 {
		return strings.Join(lines, "\n")
	}
	out, _ := textutil.RenderBoundedTailFlagJSON(lines, limit)
	return out
}

// liteLLMDeploymentFilterSuffix — " (api_base=…, model=…)" pre no-match text;
// zahŕňa len zadané filtre.
func liteLLMDeploymentFilterSuffix(apiBase, model string) string {
	parts := make([]string, 0, 2)
	if apiBase != "" {
		parts = append(parts, liteLLMLabelAPIBase+"="+apiBase)
	}
	if model != "" {
		parts = append(parts, "model="+model)
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// liteLLMDeploymentHealthLine — jeden deployment riadok; chýbajúci state má
// "-", countery sú vždy explicitné (aj nula).
func liteLLMDeploymentHealthLine(key liteLLMDeploymentKey, agg *liteLLMDeploymentAgg) string {
	state := "-"
	if agg.hasState {
		state = liteLLMFormatValue(agg.state)
	}
	segs := []string{
		liteLLMOrDash(key.model),
		liteLLMLabelAPIBase + "=" + liteLLMOrDash(key.apiBase),
		"state=" + state,
		"success=" + liteLLMFormatValue(agg.success.total()),
		"failure=" + liteLLMFormatValue(agg.failure.total()),
		"cooled_down=" + liteLLMFormatValue(agg.cooledDown.total()),
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// liteLLMFormatValue — číselná hodnota bez zbytočných núl ("12", "12.5").
func liteLLMFormatValue(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
