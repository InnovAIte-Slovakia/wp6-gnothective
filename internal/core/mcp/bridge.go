// Package mcp — REST bridge do LiteLLM MCP gateway (requirement, F-309
// web_search/web_fetch/docs_query, §2.3b:202–257, F-310).
//
// Jediný spôsob, akým vyšetrovací agent (agentloop) volá externé MCP nástroje:
// POST {LiteLLMBaseURL}/mcp-rest/tools/call s Bearer GNOT_LITELLM_KEY, odpoveď
// {content:[{type,text}], isError} (overené live 2026-09-11).
//
// Dependencies: standard library plus the stateless internal/core/httpfetch
// seam only (pitfall note culture) — the package never imports agentloop /
// investigate / tools / config / store. Only cmd wiring imports it
// (composition root, §4.5) — a one-way import.
//
// Binding matica (live-verified 2026-09-11) je v kóde ako exportované konštanty
// — názvy nástrojov sa NIKDY nekladú string-konkatenáciou (pitfall note
// hyphenované bare mená sa parsujú ako {prefix}-{tool}, display mená serverov
// sa líšia od wire prefixu). Server allowlist je vynútený z GNOT_MCP_SERVERS.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// --- live-verified wire konštanty (live session 2026-09-11, litellm gateway) ---
//
// Hodnoty overené na litellm.example.com: server_id REQUIRED (400 missing_parameter
// bez neho), hyphenované bare mená FAIL, prefixed+server_id PASS, 429 a isError
// sú fallback trigger. Nikdy nekladať prefix z display mien (Exa.ai ≠ prefix "exa").

// Gateway server_id (registrované mená, nie display — pitfall note bod 3).
const (
	ServerExa      = "Exa.ai"  // display tools/list "Exa.ai", wire prefix "exa"
	ServerJina     = "jina.ai" // display "jina.ai" = registrované "jina"
	ServerContext7 = "context7"
)

// Wire mená nástrojov (prefixed tam, kde upstream meno obsahuje hyphen; read_url
// je bare — žiadny hyphen, preto bare bezpečný aj live-overený, pitfall note bod 2).
const (
	WireWebSearch = "exa-web_search_exa"  // web_search → Exa.ai
	WireWebFetch  = "read_url"            // web_fetch  → jina.ai (bare, bez hyphenu)
	WireDocsQuery = "context7-query-docs" // docs_query → context7
)

// Názvy MCP nástrojov (agentloop tool_call meno, F-309).
const (
	ToolWebSearch = "web_search"
	ToolWebFetch  = "web_fetch"
	ToolDocsQuery = "docs_query"
)

// GNOT_MCP_SERVERS aliasy → gateway server_id (jedno-smerná mapa, pitfall note
// alias nie je vždy zhodný s gateway menom ani s display menom).
const (
	AliasExa      = "exa"
	AliasJina     = "jina"
	AliasContext7 = "context7"
)

// Per-server cost USD per query (z tools/list mcp_info.default_cost_per_query,
// live-verified 2026-09-11). v1 cost model = per-call counting + táto estimate;
// žiadny DB stĺpec (documented v S7 code comment, frozen-spec U3).
const (
	CostExaUSD      = 0.0002
	CostJinaUSD     = 0.0001
	CostContext7USD = 0.0
)

// Fallback ladder (web_search ONLY, F-309 web_search Degraded="MCP fallback").
const (
	// FallbackMarker — prefix výsledku z jina fallback vetvy (exportovaný pre
	// testy + cmd wrapper, ktorý podľa neho deteguje fallback_used v mcp_call evente).
	FallbackMarker = "jina_fallback: "
	// TotalCallBudget — horná hranica celého Call (primary + fallback spolu).
	// Per-leg ctx split: fallback dostane iba čas, ktorá ostane po primary lege
	// (context.WithTimeout na začiatku Call → obe légny čerpajú z toho istého
	// rozpočtu). 45 s = web timeout z F-309 (catalog t45s), dokumentovaná konštanta.
	TotalCallBudget = 45 * time.Second
	// fallbackURLTemplate — deterministická search-engine URL pre jina read_url
	// fallback (jina na tomto gatewaji NEMÁ všeobecný search tool, len read_url —
	// pitfall note; overené live vracia reálne výsledky).
	fallbackURLTemplate = "https://lite.duckduckgo.com/lite/?q="
)

// maxReadBytes — horná hranica čítania odpovede (ochrana pamäte; tool result je
// downstream aj tak truncnutý na 50 riadkov / 256 KB evidence cap). 35 KB exa
// odpoveď sa zmestí s veľkou rezervou.
const maxReadBytes = 1 << 20 // 1 MiB

// --- typed chyby (klúč GNOT_LITELLM_KEY sa NIKDY nedostane do textu chyby) ---

var (
	// ErrUnknownTool — tool nie je v binding matici (3 MCP nástroje).
	ErrUnknownTool = errors.New("mcp: unknown tool (not in MCP binding matrix)")
	// ErrServerNotAllowed — server nástroja nie je v GNOT_MCP_SERVERS allowliste.
	ErrServerNotAllowed = errors.New("mcp: server not in MCP allowlist (GNOT_MCP_SERVERS)")
	// ErrQuota — gateway vrátila 429 (quota/rate limit vyčerpaný).
	ErrQuota = errors.New("mcp: gateway quota exceeded (HTTP 429)")
	// ErrToolError — gateway úspešne odpovedala ale isError=true (tool zlyhal).
	ErrToolError = errors.New("mcp: tool returned isError envelope")
	// ErrMCPStatus — iná neúspešná HTTP odpoveď (nie 429).
	ErrMCPStatus = errors.New("mcp: gateway HTTP error")
	// ErrMCPTransport — transportná chyba (spojenie/timeout), kľúč nie je v texte.
	ErrMCPTransport = errors.New("mcp: gateway transport error")
)

// StatusError — neúspešná HTTP odpoveď gatewaye s kódom (prístupný cez
// errors.As). 429 je klasifikovaná ako ErrQuota (errors.Is), ostatné kódy nesú
// Status.
type StatusError struct{ Status int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", ErrMCPStatus.Error(), e.Status)
}

// --- wire types (REST /mcp-rest/tools/call contract) -----------------------

// callRequest — telo POST /mcp-rest/tools/call. server_id REQUIRED (live: 400
// missing_parameter aj keď name nesie full prefix — pitfall note bod 1).
type callRequest struct {
	ServerID  string          `json:"server_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// callResponse — úspešná odpoveď gatewaye. isError=true → tool zlyhal (ErrToolError).
type callResponse struct {
	Content []contentPart `json:"content"`
	IsError bool          `json:"isError"`
}

// contentPart — jedna textová časť content poľa.
type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// toolBinding — live-overený záznam binding matice: ktorý gateway server + wire
// meno + cost + ktoré klientske argumenty nástroj berie.
type toolBinding struct {
	serverID string
	wireName string
	costUSD  float64
	argKeys  []string
}

// toolBindings — source-of-truth MCP binding matica (live-verified). Tool →
// {gateway server_id, wire name, cost USD, povolené client argument keys}.
// Mená sú konštanty, nie string-konkatenácia (pitfall note).
var toolBindings = map[string]toolBinding{
	ToolWebSearch: {serverID: ServerExa, wireName: WireWebSearch, costUSD: CostExaUSD, argKeys: []string{"query", "numResults"}},
	ToolWebFetch:  {serverID: ServerJina, wireName: WireWebFetch, costUSD: CostJinaUSD, argKeys: []string{"url"}},
	ToolDocsQuery: {serverID: ServerContext7, wireName: WireDocsQuery, costUSD: CostContext7USD, argKeys: []string{"context7CompatibleLibraryID", "query"}},
}

// IsMCPTool — true keď tool patrí do MCP binding matice (3 nástroje). Použité
// cmd wrapperom na honest error pre ostatné nástroje (requirement scope: MCP only).
func IsMCPTool(tool string) bool {
	_, ok := toolBindings[strings.TrimSpace(tool)]
	return ok
}

// AliasMap — GNOT_MCP_SERVERS aliasy → povolené gateway server_id (allowlist).
// Neznáme aliasy sa preskočia (vrátená mapa obsahuje len rozpoznané). Prázdna
// vstupná lista → prázdna mapa (žiadny MCP server povolený).
func AliasMap(aliases []string) map[string]string {
	out := make(map[string]string)
	for _, a := range aliases {
		if id, ok := gatewayIDForAlias(a); ok {
			out[strings.TrimSpace(a)] = id
		}
	}
	return out
}

// gatewayIDForAlias — alias → gateway server_id. Neznámy alias → "", false.
func gatewayIDForAlias(alias string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(alias)) {
	case AliasExa:
		return ServerExa, true
	case AliasJina:
		return ServerJina, true
	case AliasContext7:
		return ServerContext7, true
	default:
		return "", false
	}
}

// Logger — minimálny logovací seam (stdlib-only). cmd adaptér prepája na
// investigate.Logger. nil-safe: nil → no-op.
type Logger interface {
	Warn(msg string, kv map[string]any)
}

// Bridge — REST klient MCP gatewaye. Volania: Call(ctx, tool, args).
//
// Pole allowedServers je alias→gatewayID mapa z GNOT_MCP_SERVERS (AliasMap).
// httpClient umožňuje httptest inject (unit testy, OFFLINE bez živého LLM).
type Bridge struct {
	baseURL        string
	apiKey         string // SECRET: nikdy nelogovať, nikdy do chyby/URL
	allowedServers map[string]string
	httpClient     *http.Client
	log            Logger
}

// NewBridge — konštruktor. httpClient nil → NewHTTPClient() default; log nil →
// no-op. baseURL je orezaný o trailing "/" (endpoint sa prilepuje).
func NewBridge(baseURL, apiKey string, allowedServers map[string]string, httpClient *http.Client, log Logger) *Bridge {
	return &Bridge{
		baseURL:        strings.TrimRight(baseURL, "/"),
		apiKey:         apiKey,
		allowedServers: allowedServers,
		httpClient:     httpClient,
		log:            log,
	}
}

// NewHTTPClient — default HTTP klient (90 s backstop; skutočný per-call strop
// určuje ctx deadline z registry WBTimeout + TotalCallBudget, nie tento timeout).
func NewHTTPClient() *http.Client {
	return &http.Client{Timeout: 90 * time.Second}
}

// endpoint — full URL /mcp-rest/tools/call.
func (b *Bridge) endpoint() string { return b.baseURL + "/mcp-rest/tools/call" }

// serverAllowed — je gateway server_id v allowliste (hodnoty allowedServers)?
func (b *Bridge) serverAllowed(gatewayID string) bool {
	for _, id := range b.allowedServers {
		if id == gatewayID {
			return true
		}
	}
	return false
}

// Call — vykoná MCP nástroj. Návrat (result, costUSD, err):
//   - neznámy tool (nie v matici) → ErrUnknownTool
//   - server toola mimo allowlist → ErrServerNotAllowed
//   - úspech → spojené content[].text ("\n"), cost = per-server konštanta
//   - non-2xx → StatusError (429 → ErrQuota); isError=true → ErrToolError
//
// Fallback ladder (IBA web_search): primary (exa) zlyhá AKÉHOKOĽVEK druhu
// (transport / non-2xx incl. 429 / isError) → jina read_url na deterministickú
// search-engine URL; výsledok prefixed FallbackMarker, cost = exa + jina
// (obe légny počítané, per-call counting). Ostatné nástroje fallback NEMAJÚ.
func (b *Bridge) Call(ctx context.Context, tool string, args map[string]any) (string, float64, error) {
	binding, ok := toolBindings[tool]
	if !ok {
		return "", 0.0, fmt.Errorf("%w: %q", ErrUnknownTool, tool)
	}
	if !b.serverAllowed(binding.serverID) {
		return "", 0.0, fmt.Errorf("%w: server %q pre nástroj %q", ErrServerNotAllowed, binding.serverID, tool)
	}
	// Total budget: primary + fallback zdieľajú ≤45 s (per-leg: fallback čerpá
	// iba zostatok po primary lege).
	callCtx, cancel := context.WithTimeout(ctx, TotalCallBudget)
	defer cancel()

	result, cost, err := b.callOnce(callCtx, binding, args)
	if err == nil {
		return result, cost, nil
	}
	// Fallback ladder: výlučne web_search, na chybu ľubovoľného druhu.
	if tool == ToolWebSearch {
		fbResult, fbErr := b.callFallback(callCtx, args)
		if fbErr == nil {
			if b.log != nil {
				b.log.Warn("mcp_fallback_used", map[string]any{
					"tool":   tool,
					"from":   binding.serverID,
					"to":     ServerJina,
					"reason": err.Error(),
				})
			}
			return FallbackMarker + fbResult, binding.costUSD + CostJinaUSD, nil
		}
	}
	return "", 0.0, err
}

// callOnce — jeden primárny call na gateway (server_id + wire name + argumenty).
// Vracia joined content + per-server cost, alebo typed chybu (transport/status/
// quota/tool-error/decode).
func (b *Bridge) callOnce(ctx context.Context, binding toolBinding, args map[string]any) (string, float64, error) {
	cr, err := b.doRequest(ctx, binding.serverID, binding.wireName, buildArguments(args, binding.argKeys))
	if err != nil {
		return "", 0.0, err
	}
	return joinContent(cr.Content), binding.costUSD, nil
}

// callFallback — jina read_url fallback pre web_search (deterministická DDG lite
// URL). Vracia joined content jina odpovede.
func (b *Bridge) callFallback(ctx context.Context, args map[string]any) (string, error) {
	query := argString(args, "query")
	fallbackURL := fallbackURLTemplate + url.QueryEscape(query)
	cr, err := b.doRequest(ctx, ServerJina, WireWebFetch, buildArguments(map[string]any{"url": fallbackURL}, []string{"url"}))
	if err != nil {
		return "", err
	}
	return joinContent(cr.Content), nil
}

// doRequest — POST /mcp-rest/tools/call, parse odpovede, mapovanie chýb.
// Authorization Bearer apiKey; kľúč sa NIKDY nedostane do chyby (je len v hlavičke).
func (b *Bridge) doRequest(ctx context.Context, serverID, wireName string, arguments json.RawMessage) (*callResponse, error) {
	payload, err := json.Marshal(callRequest{ServerID: serverID, Name: wireName, Arguments: arguments})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint(), bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("mcp: new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.apiKey)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		// transport: kľúč je v Authorization hlavičke, nie v URL → text chyby čistý.
		return nil, fmt.Errorf("%w: %v", ErrMCPTransport, err)
	}
	// errcheck: navrat z Close explicitne ignorovaný (telo už prečítané vyššie;
	// drain + close je cleanup). Rovnaký vzor ako agentloop.doCompletionRequest.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
		_ = resp.Body.Close()
	}()

	body, _ := httpfetch.ReadBounded(resp.Body, maxReadBytes)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
	// ok
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w", ErrQuota)
	default:
		return nil, &StatusError{Status: resp.StatusCode}
	}

	var cr callResponse
	if err := json.Unmarshal(body, &cr); err != nil {
		return nil, fmt.Errorf("mcp: decode response: %w", err)
	}
	if cr.IsError {
		// isError envelope → chyba s content textom (nie raw JSON).
		return nil, fmt.Errorf("%w: %s", ErrToolError, joinContent(cr.Content))
	}
	return &cr, nil
}

// buildArguments — zostav arguments JSON len z rozpoznaných kľúčov (deterministické,
// bez neznámych položiek). Vždy vráti platné non-nil JSON (prázdne → {}).
func buildArguments(args map[string]any, keys []string) json.RawMessage {
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if v, ok := args[k]; ok {
			out[k] = v
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// joinContent — spojí content[].text znakom "\n" (success response handling).
func joinContent(parts []contentPart) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

// argString — string argument z args (fallback vetva číta "query").
func argString(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
