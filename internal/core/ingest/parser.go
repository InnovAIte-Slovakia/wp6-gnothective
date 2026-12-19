// Package ingest — AnomalySource rozhranie + LokiSource (v1) + robustný parser.
// Loki query pattern (norma §2.1, F-101 — LokiQuery/LokiQueryWith
// Loki 3.x kompatibilita #141):
//
//	{service_name="orbit-agent"} | json | context_status="anomalies_found" | logger=~"orbit\\.flows\\..+"
//
// Strop riadkov na dotaz je LokiMaxRows (F-101 ≤4 000); nad ním pull loop
// krája okno na sub-chunky (lokipull.go), nie ticho orezáva.
// Parser musí byť robustný voči truncated lines (node_health dump ~256 KB →
// JSONParserErr v Loki): salvage mode extrahuje čo ide, flaguje _truncated.
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// AnomalySource — forward-kompatibilné rozhranie pre zdroje anomálií.
// v1: LokiSource; v2: TempoSpanSource (po orbit#7 span-export MR).
type AnomalySource interface {
	Name() string
	Fetch(ctx context.Context, from, to time.Time) ([]domain.OrbitEvent, error)
}

// ParseResult — výstup parseru so salvage metadátami.
type ParseResult struct {
	Event     domain.OrbitEvent
	Truncated bool
}

var ErrEmptyLine = errors.New("ingest: empty log line")

// ParseOrbitLine — robustný parser jedného log riadku orbit-agenta.
//
// Dva režimy:
//   - full: riadok je validný JSON → naparsuje celý context (findings, window, severity)
//   - salvage: JSON nevalidný (truncated dump) → flag _truncated, extrakt čo ide
//     (logger + timestamp prežívajú truncation, sú na začiatku riadku).
//
// NIKDY nevracia error len preto, že riadok je nevalidný — vráti salvage event.
// Error vracia len pri úplne prázdnom vstupe (explicitná chybová komunikácia).
type parseCtx struct {
	Flow       string `json:"flow"`
	FlowType   string `json:"flow_type"`
	Source     string `json:"source"`
	Status     string `json:"status"`
	WindowFrom string `json:"window_from"`
	WindowTo   string `json:"window_to"`
	Lines      int    `json:"log_lines_analyzed"`
	MaxSev     string `json:"max_finding_severity"`
	Summary    string `json:"summary"`
	Findings   []struct {
		Severity    string `json:"severity"`
		Description string `json:"description"`
		Evidence    string `json:"evidence"`
	} `json:"findings"`
}

type parseLine struct {
	Timestamp string   `json:"timestamp"`
	Level     string   `json:"level"`
	Logger    string   `json:"logger"`
	Message   string   `json:"message"`
	TraceID   string   `json:"traceId"`
	Context   parseCtx `json:"context"`
}

func ParseOrbitLine(line string) (*ParseResult, error) {
	if strings.TrimSpace(line) == "" {
		return nil, ErrEmptyLine
	}
	var pl parseLine
	if err := json.Unmarshal([]byte(line), &pl); err != nil {
		// salvage: truncated riadok (node_health 256 KB dump)
		return &ParseResult{Event: salvageEvent(line), Truncated: true}, nil
	}
	ev := domain.OrbitEvent{
		Level:            pl.Level,
		Status:           pl.Context.Status,
		Summary:          pl.Context.Summary,
		Flow:             flowFromLogger(pl.Logger, pl.Context.Flow),
		FlowType:         classifyFlowType(pl.Context.FlowType, pl.Logger),
		Source:           sourceFromContext(pl.Context.Source, pl.Logger),
		LogLinesAnalyzed: pl.Context.Lines,
		Raw:              []byte(line),
	}
	ev.Timestamp = parseTS(pl.Timestamp)
	ev.WindowFrom = parseTS(pl.Context.WindowFrom)
	ev.WindowTo = parseTS(pl.Context.WindowTo)
	ev.MaxSeverity = domain.Severity(pl.Context.MaxSev)
	for _, f := range pl.Context.Findings {
		ev.Findings = append(ev.Findings, domain.Finding{
			Severity:    domain.Severity(f.Severity),
			Description: f.Description,
			Evidence:    f.Evidence,
		})
	}
	ev.TraceIDs = splitIDs(pl.TraceID)
	return &ParseResult{Event: ev}, nil
}

// salvageEvent — minimal extrakt z truncated riadku.
func salvageEvent(line string) domain.OrbitEvent {
	ev := domain.OrbitEvent{Raw: []byte(line)}
	if i := strings.Index(line, `"logger":"`); i >= 0 {
		rest := line[i+len(`"logger":"`):]
		if j := strings.Index(rest, `"`); j > 0 {
			lg := rest[:j]
			ev.Flow = flowFromLogger(lg, "")
			ev.FlowType = classifyFlowType("", lg)
			ev.Source = sourceFromContext("", lg)
		}
	}
	if i := strings.Index(line, `"timestamp":"`); i >= 0 {
		rest := line[i+len(`"timestamp":"`):]
		if j := strings.Index(rest, `"`); j > 0 {
			ev.Timestamp = parseTS(rest[:j])
		}
	}
	return ev
}

// classifyFlowType — L1 klasifikácia (03-triage-analyza.md §3).
// TEST/JS flowy: tempo-sydafa-generator-test* (obsahujú "test").
// CONDITION: node_health, litellm_failed (threshold-based, separátny kanál).
var conditionFlows = map[string]bool{
	"prometheus_node_health":             true,
	"prometheus_litellm_failed_requests": true,
}

func classifyFlowType(flowType, logger string) domain.FlowType {
	name := flowNameFromLogger(logger)
	if strings.Contains(name, "test") {
		return domain.FlowTypeTest
	}
	ft := strings.ToUpper(strings.TrimSpace(flowType))
	switch {
	case ft == "CONDITION" || conditionFlows[name]:
		return domain.FlowTypeCondition
	case ft == "TEST" || ft == "JS":
		return domain.FlowTypeTest
	case ft == "LLM":
		return domain.FlowTypeLLM
	}
	return domain.FlowTypeOther
}

func flowNameFromLogger(logger string) string {
	if i := strings.Index(logger, "orbit.flows."); i >= 0 {
		return logger[i+len("orbit.flows."):]
	}
	return logger
}

func flowFromLogger(logger, ctxFlow string) string {
	// Kanonická forma: podtržníky. Reálne dáta (09-02): logger má
	// "orbit.flows.loki_app_logs", context.flow má "loki-app-logs" —
	// pomlčky normalizujeme, aby L1 routing + fingerprint fungovali
	// na jednej kanonickej forme (conditionFlows kľúče sú podtržníkové).
	if ctxFlow != "" {
		return strings.ReplaceAll(ctxFlow, "-", "_")
	}
	return flowNameFromLogger(logger)
}

func sourceFromContext(src, logger string) string {
	if src != "" {
		return src
	}
	switch {
	case strings.Contains(logger, "loki"):
		return "loki"
	case strings.Contains(logger, "tempo"):
		return "tempo"
	case strings.Contains(logger, "prometheus"):
		return "prometheus"
	}
	return ""
}

func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func splitIDs(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// LokiMaxRows — strop riadkov na JEDEN LogQL dotaz (F-101: limit ≤4 000
// §2.1 [P-3.1 warning — kardinalita/queueTime]). Dosiahnutie stropu =
// odpoveď bola orezaná a ingest MUSÍ krájať okno (sub-chunky v lokipull.go),
// nikdy ticho prísť o dáta.
const LokiMaxRows = 4000

// lokiPipeline — pevná časť LogQL (rúrka + filter stavu). Nemenná norma:
// mení ju len §2.1, nie volajúci.
//
// Loki 3.x kompatibilita (#141): `| json` konvertuje vnorený JSON kľúč
// context.status na FLAT label context_status (bodka sa nahradí
// podčiarknutíkom). Dotted tvar `context.status="..."` za rúrkou je na
// Loki 3.7.1 syntax error („parse error ... unexpected .") — ingest
// stuck od 10-02 17:23 (viac v #141). `logger` NIE JE stream label
// (overené /series: orbit-agent streamy majú len environment/flow/
// level/project/service_name) — logger=~ v selektore by nematchoval nič;
// logger sa filtruje AŽ v pipeline po json extrakcii.
const lokiPipeline = ` | json | context_status="anomalies_found" | logger=~"orbit\\.flows\\..+"`

// LokiQuery — kanonická LogQL (§2.1, F-101): findings stream
// orbit-agenta len so stavom anomalies_found. Oproti ranému prieskumu
// (01-prieskum.md bez status filtru) je regulárny výraz escapovaný
// (logger=~"orbit\.flows\..+") — pomlčkový variant by chytal aj cudzie
// predpony a zahustil stream.
func LokiQuery() string { return LokiQueryWith("") }

// LokiQueryWith — kanonická LogQL s doplnkovým labelovým selektorom zo
// stĺpca ingest_source.loki_label_filter (E-11; §2.1: druhá inštancia
// = label filter na environment/version, nie zmena kódu). Prázdny filter =
// základná LogQL. Filter sa vloží do zátvoriek, rúrka a status filter
// ostávajú nedotknuté. logger=~ NIE je v selektore (logger nie je stream
// label, #141) — filtruje sa v pipeline po json extrakcii.
func LokiQueryWith(labelFilter string) string {
	sel := `service_name="orbit-agent"`
	if f := strings.TrimSpace(labelFilter); f != "" {
		sel += ", " + f
	}
	return "{" + sel + "}" + lokiPipeline
}

// FormatQueryRange — URL pre Loki /query_range.
func FormatQueryRange(baseURL, query string, from, to time.Time, limit int) string {
	q := url.Values{}
	q.Set("query", query)
	q.Set("start", fmt.Sprintf("%d", from.UnixNano()))
	q.Set("end", fmt.Sprintf("%d", to.UnixNano()))
	q.Set("limit", fmt.Sprintf("%d", limit))
	return strings.TrimSuffix(baseURL, "/") + "/loki/api/v1/query_range?" + q.Encode()
}

// NewLokiSource — v1 zdroj anomálií (HTTP GET query_range, chunked windows).
func NewLokiSource(baseURL string, client *http.Client) *LokiSource {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &LokiSource{baseURL: strings.TrimSuffix(baseURL, "/"), client: client}
}

type LokiSource struct {
	baseURL string
	client  *http.Client
}

func (s *LokiSource) Name() string { return "loki" }

// lokiEnvelope — odpoveď Loki query_range API (overený tvar 09-02 na reálnych
// dátach).
//
// DTO HRANICA (pitfall note): stream labely sú map[string]json.RawMessage
// NIE map[string]string. encoding/json dekóduje JSON null do RawMessage ako
// 4-bajtový literal "null" (nie nil) a do map[string]string by null vrhol chybu
// = celý tick by zlyhal na jednom null-labeli. Dekódovanie je preto tolerantné
// a null sa od absolútnej hodnoty odlišuje isNullLiteral-om (null label = "nie je").
type lokiEnvelope struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Stream map[string]json.RawMessage `json:"stream"`
			Values [][2]string                `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// lokiStreamLabel — hodnota labelu z RawMessage DTO s rozlíšeným NULL:
// JSON null ("null" bajty, pitfall note) a absent label sú totisté ("", false)
// NIE reťazec "null" — ten by sa šíril do logov a filtrov.
func lokiStreamLabel(stream map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := stream[key]
	if !ok || isNullLiteral(raw) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// WindowQuery — jeden Loki query-range dotaz (atóm chunkingu, requirement).
type WindowQuery struct {
	From, To time.Time
	// LabelFilter — doplnkový labelový selektor z ingest_source.loki_label_filter
	// (E-11); prázdny = základná LogQL (§2.1).
	LabelFilter string
	// Limit — strop riadkov; 0 alebo nad LokiMaxRows → LokiMaxRows (F-101).
	Limit int
}

// WindowResult — výsledok jedného okna.
type WindowResult struct {
	Events []domain.OrbitEvent
	// Rows — počet stiahnutých log-riadkov bez ohľadu na výsledok parse.
	Rows int
	// Truncated — Rows dosiahol Limit: Loki odpoved orezal a okno je PRÍLIŠ
	// široké. Volajúci (pull loop) MUSÍ okno rozdeliť na sub-chunky (F-101),
	// nie ticho pokračovať — diera by zafalsifikovala recurrence/median.
	Truncated bool
	// Streams — počet distinct streamov v odpovedi (diagnostika degradácie).
	Streams int
	// TruncatedLines — počet SALVAGE riadkov (neúplný JSON po 256 KB strope
	// Loki → parser vrátil ParseResult.Truncated=true, F-103/requirement). Je to
	// SKUTOČNÝ počet riadkov, nie odhad: tieto riadky prišli a uložili sa s
	// príznakom truncated. Pull loop z neho kŕmi
	// gnothective_ingest_truncated_lines_total (line-level, plan D2);
	// odhad LokiMaxRows ostáva len pre residual overflow, ktorého riadky
	// nikdy neprišli (line-level pri nich nie je merateľný).
	// Nesmie sa zamieňať s Truncated = okno narazilo na strop riadkov (chunking).
	TruncatedLines int64
	// StreamHint — logger label prvého streamu pre ladiaci/WARN text; "" =
	// nezistený (null/absent label, pitfall note).
	StreamHint string
}

// LokiFetcher — seam pull loopu (requirement) na Loki okno. LokiSource ho spĺňa
// priamo; testy vkladajú fake bez HTTP a bez časových závislostí.
type LokiFetcher interface {
	FetchWindow(ctx context.Context, q WindowQuery) (WindowResult, error)
}

// compile-time: LokiSource je implikovaná implementácia seamu (chyba kompilácie,
// nie prekvapenie v behu — konvencia repository).
var _ LokiFetcher = (*LokiSource)(nil)

// Fetch — AnomalySource rozhranie (v1 zdroj anomálií): okno [from,to] bez
// label filtra, stropy cez FetchWindow. Truncated lines sa NEzhodujú
// (salvage eventy s flagom — truncation rate je metrika, nie drop).
func (s *LokiSource) Fetch(ctx context.Context, from, to time.Time) ([]domain.OrbitEvent, error) {
	res, err := s.FetchWindow(ctx, WindowQuery{From: from, To: to})
	return res.Events, err
}

// fetchLokiEnvelope — HTTP GET na query_range URL + decode obálky + kontrola
// statusu. Chyby sú prenosové s rovnakým textom ako pôvodný inline blok
// (volajúci loguje WARNING, §2.10 riadok Loki).
func (s *LokiSource) fetchLokiEnvelope(ctx context.Context, u string) (lokiEnvelope, error) {
	var env lokiEnvelope
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return env, fmt.Errorf("ingest: build request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return env, fmt.Errorf("ingest: loki %s: %w", s.baseURL, err)
	}
	// Close error po dekódovaní body nemá recovery path — zámerne ignorované.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := httpfetch.ReadBounded(resp.Body, 512)
		return env, fmt.Errorf("ingest: loki %s: HTTP %d: %s", s.baseURL, resp.StatusCode, string(body))
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return env, fmt.Errorf("ingest: decode loki response: %w", err)
	}
	if env.Status != "success" {
		return env, fmt.Errorf("ingest: loki status %q", env.Status)
	}
	return env, nil
}

// windowLineEvent — jeden [ts, line] pair z Loki odpovede → OrbitEvent.
// Loki timestamp (ns) má prednosť pred embedded timestampom. Salvage príznak
// sa MUSÍ preniesť na event (requirement, plan D2): ParseResult{Event, Truncated}
// ho doteraz držal len pre seba (flag sa pri apende stratil) — teraz ide s
// eventom až do perzistencie (orbit_event.truncated, 000021) a do line-level
// počítadla krátených riadkov (F-103).
func windowLineEvent(pair [2]string) (domain.OrbitEvent, error) {
	pr, err := ParseOrbitLine(pair[1])
	if err != nil {
		return domain.OrbitEvent{}, fmt.Errorf("ingest: parse line: %w", err)
	}
	if ts, err := time.Parse(time.RFC3339Nano, pair[0]); err == nil && !ts.IsZero() {
		pr.Event.Timestamp = ts
	} else if ns, err := strconvParseNano(pair[0]); err == nil {
		pr.Event.Timestamp = time.Unix(0, ns).UTC()
	}
	pr.Event.Truncated = pr.Truncated
	return pr.Event, nil
}

// FetchWindow — JEDNO query_range volanie: stiahne [from,to], naparsuje každý
// riadok, ozna Truncated pri dosiahnutí stropu riadkov. Chyby sú prenosové
// (HTTP/decode) — volajúci loguje WARNING a pokračuje ďalším tickom
// (žiaden silent failure, žiadny crash; §2.10 riadok Loki).
func (s *LokiSource) FetchWindow(ctx context.Context, q WindowQuery) (WindowResult, error) {
	var out WindowResult
	limit := effectiveRowLimit(q.Limit)
	u := FormatQueryRange(s.baseURL, LokiQueryWith(q.LabelFilter), q.From, q.To, limit)
	env, err := s.fetchLokiEnvelope(ctx, u)
	if err != nil {
		return out, err
	}

	for i, r := range env.Data.Result {
		if i == 0 {
			// DTO hranica: null/absent logger label = "" (nie reťazec "null").
			if v, ok := lokiStreamLabel(r.Stream, "logger"); ok {
				out.StreamHint = v
			}
		}
		out.Streams++
		if err := out.appendStreamValues(r.Values); err != nil {
			return out, err
		}
	}
	// Strop riadkov dosiahnutý = okno je PRÍLIŠ široké (F-101): volajúci
	// MUSÍ krájať na sub-chunky, nie ticho pokračovať s orezanou odpoveďou.
	out.Truncated = out.Rows >= limit
	return out, nil
}

// effectiveRowLimit — strop riadkov dotazu: neplatný/nadstropný Limit sa
// nahradí LokiMaxRows (F-101); volajúci tak nemusí riešiť default.
func effectiveRowLimit(limit int) int {
	if limit <= 0 || limit > LokiMaxRows {
		return LokiMaxRows
	}
	return limit
}

// appendStreamValues — naparsuje hodnoty jedného streamu a pripočíta ich do
// výsledku (TruncatedLines pri riadku označenom stropom 256 KB, Rows celkom).
// Parse chyba je prenosová (rovnako ako pri ostatných riadkoch) — vracia sa
// naparsovaný prefix, aby volajúci o nič neprišiel.
func (out *WindowResult) appendStreamValues(values [][2]string) error {
	for _, pair := range values {
		ev, err := windowLineEvent(pair)
		if err != nil {
			return err
		}
		if ev.Truncated {
			out.TruncatedLines++
		}
		out.Events = append(out.Events, ev)
		out.Rows++
	}
	return nil
}

// strconvParseNano — Loki vracia timestamp niekedy ako unix ns string.
func strconvParseNano(s string) (int64, error) {
	var n int64
	if s == "" {
		return 0, errors.New("empty")
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, errors.New("not a number")
		}
		n = n*10 + int64(c-'0')
		if n < 0 {
			return 0, errors.New("overflow")
		}
	}
	return n, nil
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
