// LiteLLM klient agentovej slučky (requirement part 2 F-304:100–102
// §2.3:229–241, frozen spec deliverable 3). Konkrétna implementácia
// agentloop.LLMClient: OpenAI-kompatibilné REST volanie POST <baseURL>/v1/
// chat/completions cez LiteLLM proxy. Iba stdlib http (D5 layering: žiadny
// store/config/cmd import).
//
// Token counting (normatívny súčet input+output+reasoning, E-05)
// TokensIn = usage.prompt_tokens; TokensOut = usage.completion_tokens +
// usage.completion_tokens_details.reasoning_tokens. Chýbajúce reasoning pole
// je 0, takže súčet je korektný aj pre modely bez reasoning (normalizácia
// dokumentovaná v TestLiteLLMClient_Tokens_*).
//
// Chybová taxonómia: transport/timeout/non-2xx/429 → ErrLLMUnavailable (cez
// %w reťaz; status code áno, API kľúč NIKDY nie, auth hlavička sa neloguje);
// malformed response body → ErrProtocolError. Prázdny API kľúč → failsafe:
// Complete vracia ErrLLMUnavailable (D4: unset LLM config = klasifikovateľný
// llm_unavailable stall, nie panic). Klient NEmieša retry — retry vlastní slučka.
package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// defaultLLMTimeout — per-call timeout LLM volania. Historicky 4 min (pod
// per-call capom search/verify 5 min z budget.go). 10-03 forensic note:
// glm-5.3 ako lead orchestruje ~25 tok/s decode; dlhý kontext (30+ turnov
// s tool výsledkami) tlačí generácie na 30–40 s a eskalačný re-try (+2048
// tok ×2) + fallback re-try v jednom call-sekvenčnom retazci reálne
// presahuje 4 min → transport timeouty = llm_unavailable stally (pozorované
// 21:36, 22:49). Návrat na 8 min drží bezpečnú rezervu NAD realnymi
// generáciami a zároveň POD 10-min LLM fallback exhaust oknom. Nie je
// normatívna konštanta (frozen spec ju nešpecifikuje); env prepis
// GNOT_LLM_TIMEOUT (duration, napr. "10m") má prednost.
const defaultLLMTimeout = 8 * time.Minute

// EnvLLMTimeout — env prepis per-call LLM timeoutu (duration string, napr.
// "4m", "10m"; fail-safe: prázdna/nevalidná → default). Demo/CI môžu
// zvýšiť podľa reálnej latencie lead modelu.
const EnvLLMTimeout = "GNOT_LLM_TIMEOUT"

// maxLLMResponseBody — horná hranica čítaného response tela (ochrana proti
// pathological veľkým odpovediam; 1 MiB). Zvyšok sa odhodí.
const maxLLMResponseBody = 1 << 20

// llmPathSuffix — OpenAI-kompatibilná cesta completions (pripojená k baseURL).
const llmPathSuffix = "/v1/chat/completions"

// LLMClientOption — funkcionálna voľba pre NewLiteLLMClient.
type LLMClientOption func(*LiteLLMClient)

// WithTimeout — per-call timeout (ctx-aware, nad httpClient.Timeout). ≤ 0 →
// defaultLLMTimeout.
func WithTimeout(d time.Duration) LLMClientOption {
	return func(c *LiteLLMClient) { c.timeout = d }
}

// WithHTTPClient — injektuj vlastný *http.Client (testy, custom transport).
func WithHTTPClient(h *http.Client) LLMClientOption {
	return func(c *LiteLLMClient) { c.httpClient = h }
}

// WithLogger — lokálny logger pre var-level diagnostiku chýb (status/endpoint),
// NIKDY nie pre auth hlavičku ani API kľúč.
func WithLogger(l Logger) LLMClientOption {
	return func(c *LiteLLMClient) { c.log = l }
}

// WithEStopPromotionDisabled — AK-7 A/B test knob (review finding S4): vypne
// E-stop recovery (promoteStopEmptyToolCall), takže prázdny stop s tool-callom
// v reasoning_content ostane E-stop → honest error → fallback walk, teda
// SPRÁVANIE PRED D4-fixom. Bez tejto voľby je promotion AKTÍVNA (produkčný
// default nezmenený). Voľbu používa VÝHRADNE manuálny A/B harness
// (cmd/gnothective/er39_ak7_ab_test.go, build tag ak1repro) a jeho non-tagged
// paritný test v tomto balíku. NIE je čítaná z env: diagnostický
// GNOT_AGENT_FALLBACK mení sémantiku reťaze, ktorú baseline rameno potrebuje
// PRESNE produkčnú.
func WithEStopPromotionDisabled() LLMClientOption {
	return func(c *LiteLLMClient) { c.estopPromotionDisabled = true }
}

// LiteLLMClient — konkrétny LLMClient (OpenAI-compatible /v1/chat/completions
// cez LiteLLM proxy). model + baseURL + apiKey sú fixné (z config env, cmd
// wiring); apiKey sa NIKDY neloguje ani neprintuje (len Authorization hlavička).
type LiteLLMClient struct {
	baseURL    string
	model      string
	apiKey     string
	timeout    time.Duration
	httpClient *http.Client
	log        Logger
	// estopPromotionDisabled — AK-7 A/B test knob (review finding S4)
	// true = promoteStopEmptyToolCall sa chová ako pred D4-fixom (žiadne
	// povýšenie reasoningu). Produkčný default false (promotion aktívna);
	// nastavuje ho výlučne WithEStopPromotionDisabled v manuálnom harnessi.
	estopPromotionDisabled bool
}

// NewLiteLLMClient — konštruktor. baseURL je adresa LiteLLM proxy (s alebo bez
// trailing slash; /v1/chat/completions sa pripája interne). model je názov
// modelu (config GNOT_*_MODEL, wiring v cmd). apiKey z env GNOT_LITELLM_KEY
// (cmd); prázdny kľúč → failsafe klient (Complete vracia ErrLLMUnavailable, D4).
func NewLiteLLMClient(baseURL, model, apiKey string, opts ...LLMClientOption) *LiteLLMClient {
	c := &LiteLLMClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		apiKey:  apiKey,
		timeout: defaultLLMTimeout,
		log:     nopLogger{},
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.timeout <= 0 {
		c.timeout = defaultLLMTimeout
	}
	// Env prepis GNOT_LLM_TIMEOUT (fail-safe: nevalidná → default, nikdy
	// nepadá štart; vyššia hodnota režie než default je legitímna pre pomalé
	// lead modely). Aplikuje sa po WithTimeout voľbách — env má najvyššiu
	// prioritu (deployment knob, nie kodérsky).
	if d, ok := lookupLLMTimeoutEnv(); ok && d > 0 {
		c.timeout = d
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{}
	}
	return c
}

// lookupLLMTimeoutEnv — prečítaj GNOT_LLM_TIMEOUT duration (napr. "10m",
// "90s"). lookupEnvLookup je seam pre testy (produkcia os.LookupEnv).
// Nevalidná hodnota → (0, false) → konštruktor ostáva na default/voľbách.
func lookupLLMTimeoutEnv() (time.Duration, bool) {
	raw, ok := llmTimeoutEnvLookup(EnvLLMTimeout)
	if !ok {
		return 0, false
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// llmTimeoutEnvLookup — inject seam (unit testy); produkcia = os.LookupEnv.
var llmTimeoutEnvLookup = os.LookupEnv

// EnvMaxLLMTokens — deployment knob pre per-request max_tokens (10-03, owner decision:
// reasoning modely čerpajú reasoning_content z max_tokens → 8192 default
// nestačí pre glm-5.3[-flash] s thinkingom; odporúčané 32768). Symetria
// s EnvLLMTimeout (agentloop deployment knob, fail-safe parser).
const EnvMaxLLMTokens = "GNOT_MAX_LLM_TOKENS"

// maxLLMTokensEnvLookup — inject seam (unit testy); produkcia = os.LookupEnv.
var maxLLMTokensEnvLookup = os.LookupEnv

// parseIntSafe — Atoi bez error návratu (fail-safe: nevalidné → 0 → ignoruje
// sa env prepis; nikdy nepadá štart). Zdieľané EnvMaxLLMTokens parserom
// v loop.go applyDefaults.
func parseIntSafe(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// EnvSOEnvelope — deployment knob structured-outputs obálky (requirement, issue
// #175, AK-1): "true"/"false" (strconv.ParseBool, case-insensitive); UNSET →
// default TRUE (issue: "default on"); nevalidná hodnota → TRUE (fail-safe:
// knob NIKDY ticho nevypne obálku neúmyselnou hodnotou). Symetria
// s EnvLLMTimeout/EnvMaxLLMTokens (package-local knob — agentloop nesmie
// importovať config, D5).
const EnvSOEnvelope = "GNOT_SO_ENVELOPE"

// soEnvelopeEnvLookup — inject seam (unit testy); produkcia = os.LookupEnv.
var soEnvelopeEnvLookup = os.LookupEnv

// SOEnvelopeEnabled — efektívna hodnota GNOT_SO_ENVELOPE (requirement
// AK-1): unset → true; set → strconv.ParseBool(TrimSpace(raw)); parse error →
// true (fail-safe: NIKDY ticho nevypína — vypne iba explicitné "false").
// Testy ju riadia swapom soEnvelopeEnvLookup (žiadna env mutácia).
func SOEnvelopeEnabled() bool {
	raw, ok := soEnvelopeEnvLookup(EnvSOEnvelope)
	if !ok {
		return true
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return true
	}
	return enabled
}

// Complete — jedna chat completions požiadavka (agentloop.LLMClient).
func (c *LiteLLMClient) Complete(ctx context.Context, req LLMRequest) (LLMResponse, error) {
	// Failsafe D4: unset LLM config → klasifikovateľný llm_unavailable (nie panic).
	if c.apiKey == "" {
		return LLMResponse{}, wrapLLM(fmt.Errorf("%w: api key not configured", ErrLLMUnavailable))
	}

	// Per-call timeout (ctx-aware: rozlíši timeout od caller cancel).
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// Per-request model (sub-agenti: per-type model z F-305). Prázdny →
	// default modelu klienta (lead). Žiadny fallback reťazec (requirement).
	model := c.model
	if strings.TrimSpace(req.Model) != "" {
		model = req.Model
	}
	body, err := marshalCompletionRequest(model, req)
	if err != nil {
		// Programová chyba (naše typy sú marshal-safe), fail-safe pod protocol.
		return LLMResponse{}, fmt.Errorf("%w: build request body: %v", ErrProtocolError, err)
	}

	raw, err := c.doCompletionRequest(callCtx, body)
	if err != nil {
		return LLMResponse{}, err
	}

	var out chatCompletionResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return LLMResponse{}, fmt.Errorf("%w: malformed response body: %v", ErrProtocolError, err)
	}
	if len(out.Choices) == 0 {
		return LLMResponse{}, fmt.Errorf("%w: response has no choices", ErrProtocolError)
	}

	reasoning := out.Choices[0].Message.ReasoningContent
	return LLMResponse{
		Content:   out.Choices[0].Message.Content,
		TokensIn:  out.Usage.PromptTokens,
		TokensOut: out.Usage.CompletionTokens + out.Usage.CompletionTokensDetails.ReasoningTokens,
		// review finding (D1/D4): RAW usage polia pre 3-triednu taxonómiu
		// prázdnych výstupov (E-length signature) a log footprint. TokensOut
		// súčet vyššie zostáva nezmenený (budget integrita).
		CompletionTokens: out.Usage.CompletionTokens,
		ReasoningTokens:  out.Usage.CompletionTokensDetails.ReasoningTokens,
		FinishReason:     out.Choices[0].FinishReason, // requirement: length → dôvod na eskaláciu
		// review finding (AK-1): reasoning_content sa predtým zahadzoval (na
		// fallback path ho Complete dropol) → empty-stop bol nerozlíšiteľný od
		// provider quirku. Teraz bounded prefix + plná byte dĺžka.
		ReasoningPrefix: truncateChars(reasoning, reasoningDiagnosticPrefixChars),
		ReasoningBytes:  len(reasoning),
		// review finding (D4-fix): PLNÝ reasoning pre E-stop recovery —
		// promotion (llm_fallback.go promoteStopEmptyToolCall) potrebuje celý
		// tool_call, nie 200-znakový prefix. Hodnota sa nikdy neloguje; logy
		// čítajú výlučne bounded ReasoningPrefix/ReasoningBytes vyššie.
		Reasoning: reasoning,
	}, nil
}

// doCompletionRequest — POST completion request (už zmarshalený body), počkaj na
// odpoveď, over 2xx a prečítaj raw telo. Extrahované z Complete (funlen) — všetky
// transportné/status chyby klasifikuje llm_unavailable, URL je redaktovaná (bez
// key, nikdy nie v logu/chybe).
func (c *LiteLLMClient) doCompletionRequest(callCtx context.Context, body []byte) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, wrapLLM(fmt.Errorf("build request: %v", err))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	// Authorization: Bearer <key> — kľúč je IBA tu, nikdy nie v logu/chybe.
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		// Transport fail / timeout / deadline → llm_unavailable.
		c.log.Warn("llm_transport_error", map[string]any{"endpoint": c.redactedURL()})
		return nil, wrapLLM(fmt.Errorf("post %s: %v", c.redactedURL(), err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
		_ = resp.Body.Close()
	}()

	raw, err := httpfetch.ReadBounded(resp.Body, maxLLMResponseBody)
	if err != nil {
		return nil, wrapLLM(fmt.Errorf("read response: %v", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// non-2xx (429/5xx/...) → llm_unavailable; status code áno, key nie.
		c.log.Warn("llm_non_2xx", map[string]any{
			"status":   resp.StatusCode,
			"endpoint": c.redactedURL(),
			"bytes":    len(raw),
		})
		return nil, wrapLLM(fmt.Errorf("post %s: status %d (%dB)", c.redactedURL(), resp.StatusCode, len(raw)))
	}
	return raw, nil
}

// --- wire štruktúry (OpenAI/LiteLLM shape) ---

// chatMessageWire — jeden riadok wire requestu (role + content).
type chatMessageWire struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatCompletionRequest — wire telo požiadavky (model + messages + max_tokens +
// reasoning_effort + temperature + seed + response_format). System je prvá
// správa, potom
// user/assistant striedavo (z LLMRequest.System + Messages). MaxTokens sa
// posiela na wire (D1: health sonda potrebuje max_tokens serialized, frozen spec
// v1.2) — omitempty, aby bežné Complete volania bez MaxTokens neposielali
// prázdnu hodnotu. ReasoningEffort (v1.3, per-model override) tiež omitempty:
// "" → kľúč absent (ornith/unknown). Temperature/Seed (S1, AK-85-3)
// sú pointre — nil → kľúč absent (omitempty); nastavená hodnota (vrátane 0/0.0)
// sa serializuje (zero-value passthrough je explicitný zámer: pointer odlíši
// „neposielať" od „poslať 0").
type chatCompletionRequest struct {
	Model           string   `json:"model"`
	MaxTokens       int      `json:"max_tokens,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	Seed            *int64   `json:"seed,omitempty"`
	// ResponseFormat — structured-outputs obálka (requirement, AK-1)
	// celá wire hodnota `{"type":"json_schema",...}` (soEnvelopeWirePayload);
	// nil → kľúč ABSENT (omitempty). Naplňa ho VÝLUČNE choke point
	// escalateWithConfig podľa knoba GNOT_SO_ENVELOPE a per-model schopnosti;
	// health sonda ho NIKDY nenastavuje (SO-free by construction).
	ResponseFormat json.RawMessage   `json:"response_format,omitempty"`
	Messages       []chatMessageWire `json:"messages"`
}

// marshalCompletionRequest — zloží wire telo: system prvý (ak neprázdny), potom
// Messages v poradí (prázdna rola → user default) + MaxTokens z req (D1:
// sonda/Complete ho musia mať na wire; 0 → omitempty vynechané) +
// Temperature/Seed z req (S1: nil → kľúč absent; hodnoty už nesie req
// — config-wins precedence rieši completeWithEscalation nad req, takže tu je len
// verný passthrough) + ResponseFormat z req (requirement, verný passthrough
// nil → kľúč absent — obálku plní výlučne choke point escalateWithConfig).
func marshalCompletionRequest(model string, req LLMRequest) ([]byte, error) {
	msgs := make([]chatMessageWire, 0, len(req.Messages)+1)
	if s := strings.TrimSpace(req.System); s != "" {
		msgs = append(msgs, chatMessageWire{Role: "system", Content: s})
	}
	for _, m := range req.Messages {
		role := m.Role
		if role == "" {
			role = roleUser
		}
		msgs = append(msgs, chatMessageWire{Role: role, Content: m.Content})
	}
	return json.Marshal(chatCompletionRequest{
		Model:           model,
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: req.ReasoningEffort, // omitempty: "" → kľúč absent (sonda ornith/unknown)
		Temperature:     req.Temperature,     // omitempty: nil → kľúč absent (S1)
		Seed:            req.Seed,            // omitempty: nil → kľúč absent (S1)
		ResponseFormat:  req.ResponseFormat,  // omitempty: nil → kľúč absent (requirement)
		Messages:        msgs,
	})
}

// soEnvelopeName — meno json_schema obálky na wire (#87 spike: meno musí
// matchovať OpenAI charset [a-zA-Z0-9_-]{1,64}).
const soEnvelopeName = "model_response_envelope"

// soEnvelopeWirePayloadTemplate — šablóna CELEJ hodnoty response_format
// (requirement, AK-1): %q = meno, %s = JSON Schema obálka (vkladaná
// BAJT-EXAKTNE — žiadny map round-trip). Proveniencia tvaru: #87 spike GO
// verdict 2026-09-12 (OpenAI-standard response_format json_schema overený
// live na litellm.example.com → vLLM/xgrammar, glm-5.3).
const soEnvelopeWirePayloadTemplate = `{"type":"json_schema","json_schema":{"name":%q,"schema":%s,"strict":true}}`

// soEnvelopeWirePayload — raz zmontovaná celá hodnota response_format
// (deterministické bajty; schema = EnvelopeSchemaJSON()). Priraďuje ju choke
// point escalateWithConfig pre modely s SO podporou; NIKDY sa nemutuje.
var soEnvelopeWirePayload = json.RawMessage(fmt.Sprintf(soEnvelopeWirePayloadTemplate, soEnvelopeName, EnvelopeSchemaJSON()))

// reasoningDiagnosticPrefixChars — koľko znakov reasoning_content sa surfacuje
// do LLMResponse (review finding, AK-1): H1 (reasoning-budget starvation —
// model premýšľa celý budget → content="" + finish_reason=stop) sa dá odlíšiť od
// H3 (provider quirk) podľa NEprázdneho/dlhého reasoningu pri prázdnom výstupe.
// Bound sa aplikuje UŽ TU (parse site), nie pri logovaní — plná hodnota
// (desiatky KB) sa systémom nikdy neposiela; plnú dĺžku nesie ReasoningBytes.
const reasoningDiagnosticPrefixChars = 200

// chatCompletionResponse — wire telo odpovede (OpenAI/LiteLLM shape). finish_reason
// (D1: health sonda v1.2 vyžaduje finish_reason ∈ {stop, length}; requirement: surfaced
// na LLMResponse.FinishReason → reason eskalácie keď "length") +
// reasoning_content (reasoning modely: "4" môže byť len v reasoningu).
type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
		// reasoning_tokens (o1/myntus modely): completion_tokens_details.
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

// endpoint — full URL completions (baseURL + suffix).
func (c *LiteLLMClient) endpoint() string {
	return c.baseURL + llmPathSuffix
}

// redactedURL — URL bez tajných hodnôt do chybových reťazcov. baseURL je adresa
// proxy bez kľúča; API kľúč je výlučne v Authorization hlavičke, ktorá sa do
// chyby nikdy nedostane (overené v TestLiteLLMClient_APIKeyNeverLeaked).
func (c *LiteLLMClient) redactedURL() string {
	return c.endpoint()
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4a: reasoningDiagnosticPrefixChars=200 + bound reasoning_content na parse site — ReasoningPrefix/ReasoningBytes do LLMResponse; plná hodnota sa systémom nikdy neposiela).
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding D1/D4: RAW usage polia CompletionTokens + ReasoningTokens do LLMResponse na parse site; TokensOut súčet (completion+reasoning) nezmenený — budget/spotreba downstream byte-identická).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D4-fix: Reasoning pole plnené na parse site z plného reasoning_content PRED truncáciou prefixu — 200-znakový prefix je na tool_call príliš krátky).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S4: WithEStopPromotionDisabled + LiteLLMClient.estopPromotionDisabled — test-only knob pre AK-7 A/B baseline rameno (pre-fix E-stop správanie); bez voľby promotion AKTÍVNA, žiadna zmena produkčného správania ani env knob).

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
