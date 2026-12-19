// Zabbix JSON-RPC klient (requirement S5; key auth requirement) —
// read-only, thin klient pre zabbix_api tool handler, modelovaný na house
// konštruktor-pattern (baseURL + creds + *http.Client, nil klient ⇒ default
// s 30 s timeoutom):
//
//   - JSON-RPC 2.0: POST {base}/api_jsonrpc.php (envelope jsonrpc/method/params/id).
//   - Auth (requirement): DVE cesty s prioritou KEY > USER/PASS. (1)
//     ZABBIX_API_KEY: Authorization: Bearer <key> na KAŽDÉ JSON-RPC volanie,
//     žiadny user.login, žiadny token cache, žiadny re-login/retry (AK-1);
//     zlyhanie (HTTP 401 / JSON-RPC -32600) ⇒ honest error s hintom na
//     rotáciu kľúča, žiadny tichý fallback na user/pass (AK-4). (2)
//     ZABBIX_USER/ZABBIX_PASS: user.login (params `username`/`password` —
//     server kontrakt 7.4.10) → Bearer <token> HEADER na ďalšie volania
//     (Zabbix 7.x header auth — NIE "auth" pole v payloade) + token cache.
//     Obe credentials naraz ⇒ key vyhráva a raz zaznie WARN (AK-3).
//     Kľúč/token/heslo sa nikdy nelogujú ani nevypisujú.
//   - Token cache (user/pass cesta): mutexom chránený cache (race-safe,
//     zero-value safe); expirácia tokenu (JSON-RPC "Not authorized."/"Session
//     terminated, re-login" alebo HTTP 401) → re-login + JEDEN retry
//     pôvodného volania (single retry, žiadne slučky — AK-4).
//   - Allowlist: výhradne read-only set problem.get/host.get/trigger.get/
//     item.get/history.get/event.get; čokoľvek iné → honest error
//     ešte pred HTTP (zero-trust read-only disciplína).
//   - problem.get: host enrichment cez follow-up host.get (problem.get nemá
//     selectHosts — official 7.x; hostids sa čítajú tolerantne z riadkov, keď
//     ich nesú; bez nich enrichment ticho degraduje — žiadna fabrikácia dát).
//
// Výstup je kompaktný text (bounded riadky "k=v" so zoradenými kľúčmi,
// per-riadok ~512 bajtov, " | " oddeľovač, tail-keep cez limit); chyby wrapped
// "ingest: zabbix <op>" (house štýl).
package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

const (
	// zabbixAPIPath — JSON-RPC endpoint (api_jsonrpc.php).
	zabbixAPIPath = "/api_jsonrpc.php"
	// zabbixParamsMaxBytes — strop serializovaných params (bounded passthrough;
	// priveľké params = honest error ešte pred HTTP).
	zabbixParamsMaxBytes = 4096
	// zabbixMaxHostIDs — strop hostids vytiahnutých z problem riadkov pre
	// follow-up host.get (bounded enrichment).
	zabbixMaxHostIDs = 200
	// zabbixErrExcerptMax — strop tela odpovede v chybovej správe.
	zabbixErrExcerptMax = 512
)

// zabbixReadOnlyMethodList/zabbixReadOnlyMethods — read-only allowlist metód
// (problem.get, host.get, trigger.get, item.get, history.get
// event.get). Poradie je súčasťou chybovej správy (deterministické).
var zabbixReadOnlyMethodList = []string{"problem.get", "host.get", "trigger.get", "item.get", "history.get", "event.get"}

var zabbixReadOnlyMethods = func() map[string]bool {
	m := make(map[string]bool, len(zabbixReadOnlyMethodList))
	for _, name := range zabbixReadOnlyMethodList {
		m[name] = true
	}
	return m
}()

// zabbixDefaultHTTPClient — fallback pre zero-value klient (nil *http.Client).
var zabbixDefaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

// ZabbixClient — read-only Zabbix JSON-RPC HTTP klient.
type ZabbixClient struct {
	baseURL string
	// user/pass — Zabbix login (ZABBIX_USER/ZABBIX_PASS). Heslo sa nikdy
	// neloguje ani nevypisuje (výmena za token prebieha len cez wire protokol).
	user string
	pass string
	// apiKey — ZABBIX_API_KEY (requirement): neprázdny ⇒ key auth cesta
	// (Bearer na KAŽDÉ volanie, žiadny login) a má prioritu pred user/pass.
	// Hodnota sa nikdy neloguje ani nevypisuje.
	apiKey string
	// client — nil ⇒ zabbixDefaultHTTPClient (zero-value safe).
	client *http.Client
	// mu — chráni token cache (race-safe pri súbežných volaniach).
	mu sync.Mutex
	// token — cacheovaný Bearer token; "" = neprihlásený (zero-value safe).
	// Nikdy sa neloguje ani nevypisuje.
	token string
	// log — voliteľný slog sink pre jednorazový WARN (AK-3); nil ⇒
	// slog.Default() (house precedent lokipull/orbitsync). Nikdy nesmie
	// obsahovať hodnoty credentials.
	log *slog.Logger
	// warnOnce — jednorazový WARN keď sú nastavené OBE credentials (AK-3:
	// ZABBIX_API_KEY má prioritu, user/pass sa ignorujú).
	warnOnce sync.Once
}

// NewZabbixClient — konštruktor (house pattern: baseURL + creds + *http.
// Client; nil klient ⇒ lazy default s 30 s timeoutom — zero-value safe).
// baseURL sa trimuje o trailing "/", user o whitespace; heslo a API kľúč
// ostávajú verbatim (môžu obsahovať významové znaky). Kľúč sa nikdy neloguje
// ani nevypisuje.
func NewZabbixClient(baseURL, user, pass, apiKey string, client *http.Client) *ZabbixClient {
	return &ZabbixClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		user:    strings.TrimSpace(user),
		pass:    pass,
		apiKey:  apiKey,
		client:  client,
	}
}

// zabbixRPCRequest — JSON-RPC 2.0 request obálka.
type zabbixRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
	ID      int    `json:"id"`
}

// zabbixRPCError — JSON-RPC error objekt (code/message/data).
type zabbixRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

// summary — kompaktný text chyby "code: message[: data]" (bez tokenov).
func (e *zabbixRPCError) summary() string {
	s := strconv.Itoa(e.Code) + ": " + strings.TrimSpace(e.Message)
	if d, ok := e.Data.(string); ok && strings.TrimSpace(d) != "" {
		s += ": " + strings.TrimSpace(d)
	}
	return s
}

// zabbixRPCResponse — JSON-RPC 2.0 odpoveď (result XOR error).
type zabbixRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *zabbixRPCError `json:"error"`
}

// zabbixRPCResult — výsledok jedného roundtripu (telo + status + parsovaná
// JSON-RPC chyba; ok() = HTTP 200 a bez JSON-RPC chyby).
type zabbixRPCResult struct {
	body   []byte
	status int
	result json.RawMessage
	rpcErr *zabbixRPCError
}

func (r zabbixRPCResult) ok() bool {
	return r.status == http.StatusOK && r.rpcErr == nil
}

// Call — read-only JSON-RPC volanie: allowlist gate → params strop + limit
// injekcia → authed call (key cesta: Bearer na každé volanie bez loginu —
// AK-1; user/pass cesta: login + re-login/retry — AK-4) → bounded kompaktný
// render (problem.get s host enrichmentom, ostatné priamo).
func (c *ZabbixClient) Call(ctx context.Context, method string, params map[string]any, limit int) (string, error) {
	if !zabbixReadOnlyMethods[method] {
		return "", fmt.Errorf("ingest: zabbix call: method %q not allowed (read-only allowlist: %s)",
			method, strings.Join(zabbixReadOnlyMethodList, ", "))
	}
	p, perr := zabbixBoundedParams(params, limit)
	if perr != nil {
		return "", perr
	}
	raw, err := c.callAuthed(ctx, method, p)
	if err != nil {
		return "", err
	}
	rows, derr := zabbixDecodeRows(raw)
	if derr != nil {
		return "", fmt.Errorf("ingest: zabbix %s: decode: %w", method, derr)
	}
	if method == "problem.get" {
		return c.renderProblems(ctx, rows, limit), nil
	}
	return zabbixRenderRows(rows, limit), nil
}

// callAuthed — podľa auth režimu: API kľúč (Bearer na každé volanie, ŽIADNY
// login/retry — AK-1) alebo user/pass (token z cache/on demand + JEDEN retry
// pri aut-expirácii odpovede — re-login RAZ + retry RAZ; žiadne slučky).
func (c *ZabbixClient) callAuthed(ctx context.Context, method string, params map[string]any) ([]byte, error) {
	if c.apiKey != "" {
		c.warnKeyOverUserPassOnce()
		return c.callWithKey(ctx, method, params)
	}
	token, err := c.authToken(ctx)
	if err != nil {
		return nil, err
	}
	res, cerr := c.callOnce(ctx, method, params, token)
	if cerr == nil && res.ok() {
		return res.result, nil
	}
	if cerr != nil || !zabbixAuthExpired(res.status, res.rpcErr) {
		return nil, zabbixCallError(method, res, cerr)
	}
	// expirácia → re-login RAZ + retry RAZ (AK-4)
	token, lerr := c.login(ctx)
	if lerr != nil {
		return nil, lerr
	}
	res, cerr = c.callOnce(ctx, method, params, token)
	if cerr == nil && res.ok() {
		return res.result, nil
	}
	return nil, zabbixCallError(method, res, cerr)
}

// callWithKey — key cesta (requirement, AK-1/AK-4): JEDEN roundtrip
// s trvalým Bearer kľúčom — žiadny login, žiadny token cache, žiadny retry.
// Odmietnutý kľúč (HTTP 401 alebo JSON-RPC -32600) → honest error s hintom na
// rotáciu ZABBIX_API_KEY; fallback na user/pass sa NIKDY neskúša.
func (c *ZabbixClient) callWithKey(ctx context.Context, method string, params map[string]any) ([]byte, error) {
	res, cerr := c.callOnce(ctx, method, params, c.apiKey)
	if cerr == nil && res.ok() {
		return res.result, nil
	}
	if cerr == nil && zabbixKeyRejected(res.status, res.rpcErr) {
		return nil, zabbixAuthError(method, true, res)
	}
	return nil, zabbixCallError(method, res, cerr)
}

// zabbixKeyRejected — server odmietol API kľúč: HTTP 401 (Zabbix vracia
// neplatnému Bearer kľúču 401) alebo JSON-RPC -32600 (Invalid request —
// tolerantná vetva pre branu bez HTTP 401). Iné chyby rotáciu nehintujú.
func zabbixKeyRejected(status int, rpcErr *zabbixRPCError) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	return rpcErr != nil && rpcErr.Code == -32600
}

// warnKeyOverUserPassOnce — AK-3 (requirement): obe credentials (API kľúč
// AJ user/pass) → key vyhráva a presne RAZ zaznie WARN (sync.Once; aj po
// viacerých volaniach). Kľúč ani heslo sa nikdy nevypisujú.
func (c *ZabbixClient) warnKeyOverUserPassOnce() {
	if c.user == "" || c.pass == "" {
		return
	}
	c.warnOnce.Do(func() {
		c.warnLogger().Warn("zabbix: ZABBIX_API_KEY aj ZABBIX_USER/ZABBIX_PASS sú nastavené - použije sa API kľúč (user/pass sa ignorujú)")
	})
}

// warnLogger — WARN sink: injektovaný log, inak slog.Default() (house
// precedent lokipull/orbitsync: nil logger ⇒ default).
func (c *ZabbixClient) warnLogger() *slog.Logger {
	if c.log != nil {
		return c.log
	}
	return slog.Default()
}

// authToken — cacheovaný token, inak login (mutex chráni cache; I/O mimo
// zámku, aby paralelné behy neblokovali transport).
func (c *ZabbixClient) authToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	if token != "" {
		return token, nil
	}
	return c.login(ctx)
}

// login — user.login (creds z ZABBIX_USER/ZABBIX_PASS; metóda je exempt z
// Bearer auth). Parameter MUSÍ byť `username` — Zabbix 7.4.10 kontrakt
// (requirement wire bug fix: `user` → -32602 na 100 % volaní). Úspech →
// token do cache; zlyhanie → honest error s hintom na ZABBIX_USER/ZABBIX_PASS
// (heslo sa nikdy nevypisuje).
func (c *ZabbixClient) login(ctx context.Context) (string, error) {
	res, err := c.callOnce(ctx, "user.login", map[string]any{"username": c.user, "password": c.pass}, "")
	if err != nil {
		return "", fmt.Errorf("ingest: zabbix login: %w", err)
	}
	if !res.ok() {
		return "", zabbixLoginError(res)
	}
	var token string
	if uerr := json.Unmarshal(res.result, &token); uerr != nil || strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("ingest: zabbix login: chýbajúci/neplatný token v odpovedi")
	}
	token = strings.TrimSpace(token)
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
	return token, nil
}

// callOnce — jeden JSON-RPC roundtrip. Transport/dekodovacia chyba → error;
// inak status + parsovaná JSON-RPC chyba (nil = úspech). Bearer header len keď
// bearer ≠ "" (user.login exempt; key cesta posiela API kľúč na každé
// volanie — requirement). Telo je vždy čítané s obranným stropom
// obsMaxBody.
func (c *ZabbixClient) callOnce(ctx context.Context, method string, params map[string]any, bearer string) (zabbixRPCResult, error) {
	reqBody, err := json.Marshal(zabbixRPCRequest{JSONRPC: "2.0", Method: method, Params: params, ID: 1})
	if err != nil {
		return zabbixRPCResult{}, fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+zabbixAPIPath, bytes.NewReader(reqBody))
	if err != nil {
		return zabbixRPCResult{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	hc := c.client
	if hc == nil {
		hc = zabbixDefaultHTTPClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return zabbixRPCResult{}, fmt.Errorf("POST: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, rerr := httpfetch.ReadBounded(resp.Body, obsMaxBody)
	if rerr != nil {
		return zabbixRPCResult{status: resp.StatusCode}, fmt.Errorf("read body: %w", rerr)
	}
	res := zabbixRPCResult{body: body, status: resp.StatusCode}
	if resp.StatusCode == http.StatusOK && len(body) > 0 {
		var rpc zabbixRPCResponse
		if jerr := json.Unmarshal(body, &rpc); jerr != nil {
			return res, fmt.Errorf("decode response: %w", jerr)
		}
		res.result, res.rpcErr = rpc.Result, rpc.Error
	}
	return res, nil
}

// zabbixAuthExpired — aut-expirácia: HTTP 401 alebo JSON-RPC chyba nesúca
// authoriz/session/re-login/expiry marker (Zabbix: -32602 "Not authorized.",
// "Session terminated, re-login, please."). Iné chyby (napr. -32500
// "Application error.") re-login NEspúšťajú.
func zabbixAuthExpired(status int, rpcErr *zabbixRPCError) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if rpcErr == nil {
		return false
	}
	switch rpcErr.Code {
	case -32602, -32500, -32098:
	default:
		return false
	}
	data, _ := rpcErr.Data.(string)
	text := strings.ToLower(rpcErr.Message + " " + data)
	return strings.Contains(text, "authoriz") || strings.Contains(text, "session") ||
		strings.Contains(text, "re-login") || strings.Contains(text, "relogin") ||
		strings.Contains(text, "expired")
}

// zabbixCallError — honest error neúspešného volania: transport → wrapped;
// JSON-RPC chyba → code/summary; inak HTTP status + výrez tela.
func zabbixCallError(method string, res zabbixRPCResult, cerr error) error {
	if cerr != nil {
		return fmt.Errorf("ingest: zabbix %s: %w", method, cerr)
	}
	if res.rpcErr != nil {
		return fmt.Errorf("ingest: zabbix %s: JSON-RPC error %s", method, res.rpcErr.summary())
	}
	body := res.body
	if len(body) > zabbixErrExcerptMax {
		body = body[:zabbixErrExcerptMax]
	}
	return fmt.Errorf("ingest: zabbix %s: HTTP %d: %s", method, res.status, strings.TrimSpace(string(body)))
}

// zabbixKeyRotationHint/zabbixUserPassHint — jednotné hint texty auth chýb
// (AK-4, requirement): key cesta menuje rotáciu ZABBIX_API_KEY
// user/pass cesta ZABBIX_USER/ZABBIX_PASS; hodnoty credentialov sa nikdy
// nevypisujú (hint menuje LEN meno premennej).
const (
	zabbixKeyRotationHint = "(neplatný/expirovaný ZABBIX_API_KEY - rotuj kľúč a nastav nový)"
	zabbixUserPassHint    = "(chýbajúce/neplatné Zabbix credentials - nastav ZABBIX_USER/ZABBIX_PASS)"
)

// zabbixAuthError — auth zlyhanie (JSON-RPC chyba alebo non-200 HTTP) →
// honest error s režim-specifickým hintom: keyMode = key cesta (rotácia
// ZABBIX_API_KEY, AK-4), inak login cesta (ZABBIX_USER/ZABBIX_PASS).
// scope = "login" (login zlyhanie) alebo názov metódy (key cesta).
func zabbixAuthError(scope string, keyMode bool, res zabbixRPCResult) error {
	hint := zabbixUserPassHint
	if keyMode {
		hint = zabbixKeyRotationHint
	}
	if res.rpcErr != nil {
		return fmt.Errorf("ingest: zabbix %s: JSON-RPC error %s %s", scope, res.rpcErr.summary(), hint)
	}
	return fmt.Errorf("ingest: zabbix %s: HTTP %d %s", scope, res.status, hint)
}

// zabbixLoginError — login zlyhanie (JSON-RPC chyba alebo non-200 HTTP) →
// honest error s hintom na ZABBIX_USER/ZABBIX_PASS (tenký wrapper nad
// zabbixAuthError; hint mechanizmus je zdieľaný s key cestou — AK-4).
func zabbixLoginError(res zabbixRPCResult) error {
	return zabbixAuthError("login", false, res)
}

// zabbixBoundedParams — kópia params + injektovaný limit (bounded fetch), keď
// volajúci žiadny neposlal; serializovaná veľkosť ≤ zabbixParamsMaxBytes
// (bounded passthrough — priveľké params = honest error pred HTTP).
func zabbixBoundedParams(params map[string]any, limit int) (map[string]any, error) {
	p := make(map[string]any, len(params)+1)
	for k, v := range params {
		p[k] = v
	}
	if _, ok := p["limit"]; !ok && limit > 0 {
		p["limit"] = limit
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("ingest: zabbix call: params: %w", err)
	}
	if len(b) > zabbixParamsMaxBytes {
		return nil, fmt.Errorf("ingest: zabbix call: params too large (%d B > %d B)", len(b), zabbixParamsMaxBytes)
	}
	return p, nil
}

// zabbixDecodeRows — result JSON → riadky (mapy). Prázdne/null telo → žiadne
// riadky (normálny prázdny výsledok).
func zabbixDecodeRows(raw []byte) ([]map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// zabbixRenderRows — kompaktné bounded riadky "k=v" (tail-keep cez limit).
func zabbixRenderRows(rows []map[string]any, limit int) string {
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		lines = append(lines, obsTruncateLine(strings.Join(zabbixRowSegs(row), obsSep), obsQueryMaxLineBytes))
	}
	return obsRenderBounded(lines, limit)
}

// renderProblems — problem.get: tolerantné host referencie z riadkov →
// follow-up host.get (mená) → riadky + "host=<mená>" segment. Enrichment je
// best-effort: zlyhanie/chýbajúce referencie → riadky bez segmentu (žiadna
// fabrikácia).
func (c *ZabbixClient) renderProblems(ctx context.Context, rows []map[string]any, limit int) string {
	names := c.problemHostNames(ctx, rows)
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		segs := zabbixRowSegs(row)
		if h := zabbixRowHosts(row, names); h != "" {
			segs = append(segs, "host="+h)
		}
		lines = append(lines, obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes))
	}
	return obsRenderBounded(lines, limit)
}

// problemHostNames — hostids z problem riadkov → follow-up host.get (mená);
// žiadne ids/zlyhanie/dekod problém → nil (degradácia bez chyby — primárne
// dáta sú problémy).
func (c *ZabbixClient) problemHostNames(ctx context.Context, rows []map[string]any) map[string]string {
	ids := zabbixProblemHostIDs(rows)
	if len(ids) == 0 {
		return nil
	}
	raw, err := c.callAuthed(ctx, "host.get", map[string]any{"hostids": ids, "output": []string{"hostid", "host"}})
	if err != nil {
		return nil
	}
	var hosts []map[string]any
	if uerr := json.Unmarshal(raw, &hosts); uerr != nil {
		return nil
	}
	names := make(map[string]string, len(hosts))
	for _, h := range hosts {
		id, _ := h["hostid"].(string)
		name, _ := h["host"].(string)
		if id = strings.TrimSpace(id); id != "" && strings.TrimSpace(name) != "" {
			names[id] = strings.TrimSpace(name)
		}
	}
	return names
}

// zabbixProblemHostIDs — tolerantný výpis hostids z problem riadkov
// (hosts[{hostid}]; problem.get oficiálne selectHosts nemá, preto sa číta len
// to, čo riadky naozaj nesú); dedup + strop zabbixMaxHostIDs + poradie výskytu.
func zabbixProblemHostIDs(rows []map[string]any) []string {
	seen := make(map[string]bool)
	var ids []string
	for _, row := range rows {
		arr, ok := row["hosts"].([]any)
		if !ok {
			continue
		}
		for _, hv := range arr {
			m, ok := hv.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["hostid"].(string)
			if id = strings.TrimSpace(id); id == "" || seen[id] {
				continue
			}
			if len(ids) >= zabbixMaxHostIDs {
				return ids
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// zabbixRowHosts — mená hostov riadku (poradie referencií, dedup) → "a, b";
// bez známych mien → "".
func zabbixRowHosts(row map[string]any, names map[string]string) string {
	if len(names) == 0 {
		return ""
	}
	arr, ok := row["hosts"].([]any)
	if !ok {
		return ""
	}
	var out []string
	seen := make(map[string]bool, len(arr))
	for _, hv := range arr {
		m, ok := hv.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["hostid"].(string)
		name := names[strings.TrimSpace(id)]
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return strings.Join(out, ", ")
}

// zabbixRowSegs — kompaktné "k=v" stĺpce riadku: skalárne hodnoty (nested
// objekty/arrays sa vynechávajú — bounded), kľúče zoradené (deterministický
// výstup).
func zabbixRowSegs(row map[string]any) []string {
	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	segs := make([]string, 0, len(keys))
	for _, k := range keys {
		if v, ok := zabbixScalarValue(row[k]); ok {
			segs = append(segs, k+"="+v)
		}
	}
	return segs
}

// zabbixScalarValue — skalárna hodnota → text (string sa trimuje; prázdny sa
// vynecháva; nested typy → false).
func zabbixScalarValue(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		if s := strings.TrimSpace(t); s != "" {
			return s, true
		}
	case bool:
		return strconv.FormatBool(t), true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	}
	return "", false
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
