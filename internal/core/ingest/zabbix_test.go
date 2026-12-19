// Testy Zabbix JSON-RPC klienta (requirement S5; requirement key
// auth): read-only allowlist (problem.get/host.get/trigger.get/item.get/
// history.get/event.get), DVOJICA auth ciest — API kľúč (Bearer na každé
// volanie, 0× user.login, AK-1) a user/pass (user.login s parametrom
// `username` — server kontrakt 7.4.10, AK-2; token cache; re-login + JEDEN
// retry pri expirácii), priorita KEY > USER/PASS s jednorazovým WARN (AK-3),
// key zlyhanie → rotácia hint bez fallbacku (AK-4), problem.get host
// enrichment cez follow-up host.get, bounded kompaktné výstupy. HTTP ide cez
// httptest stub so SERVER kontraktom — parameter `user` v user.login stub
// odmieta (-32602), tak ako reálny Zabbix 7.4.10. Kľúč/token/heslo sa nikdy
// nesmú objaviť vo výstupe ani v chybách.
package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// zabbixStub — JSON-RPC stub so SERVER kontraktom (AK-2, requirement)
// user.login prijíma LEN parameter `username` (parameter `user` → -32602
// „unexpected parameter user", presne ako Zabbix 7.4.10); non-login volania
// prijímajú Bearer hlavičku bez loginu. Zaznamenáva metódy/cesty/Auth/params,
// vydáva token "tok-N" (N = počet loginov), injektovateľné chyby (login,
// problem.get expiry, host.get, key reject 401/-32600). Všetky prístupy cez
// mutex (race-clean).
type zabbixStub struct {
	srv *httptest.Server

	mu           sync.Mutex
	calls        []string
	paths        []string
	authBy       map[string]string // metóda → Authorization posledného callu
	paramsBy     map[string]string // metóda → raw params posledného callu
	logins       int
	loginCode    int    // HTTP status pre user.login (0/200 = OK)
	loginErr     string // JSON error objekt pre user.login
	problem      string // problem.get result položka
	problemErr   string // JSON error objekt pre problem.get
	expireOnce   bool   // problemErr len na prvý problem.get
	problemCalls int
	host         string // host.get result položka
	hostErr      string // JSON error objekt pre host.get
	keyStatus    int    // HTTP status non-login volaní (neplatný kľúč; 0 = OK)
	keyRPCErr    string // JSON error objekt non-login volaní (napr. -32600)
}

func newZabbixStub(t *testing.T) *zabbixStub {
	t.Helper()
	z := &zabbixStub{
		authBy:   map[string]string{},
		paramsBy: map[string]string{},
		problem:  `[]`,
		host:     `[]`,
	}
	z.srv = httptest.NewServer(http.HandlerFunc(z.handle))
	t.Cleanup(z.srv.Close)
	return z
}

func (z *zabbixStub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	_ = json.Unmarshal(body, &req)

	z.mu.Lock()
	z.calls = append(z.calls, req.Method)
	z.paths = append(z.paths, r.URL.Path)
	z.authBy[req.Method] = r.Header.Get("Authorization")
	z.paramsBy[req.Method] = string(req.Params)
	var status int
	var payload string
	if req.Method == "user.login" {
		payload, status = z.loginPayload(req.Params)
	} else {
		status, payload = z.methodPayload(req.Method)
	}
	z.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(payload))
}

// loginPayload — SERVER kontrakt user.login: `username` ⇒ token, `user` ⇒
// -32602 „unexpected parameter user" (7.4.10 odmieta starý parameter);
// injektovateľná login chyba má prednosť (testy chybových ciest).
func (z *zabbixStub) loginPayload(params json.RawMessage) (string, int) {
	z.logins++
	var p map[string]json.RawMessage
	_ = json.Unmarshal(params, &p)
	switch {
	case z.loginCode != 0 && z.loginCode != http.StatusOK:
		return `login rejected`, z.loginCode
	case z.loginErr != "":
		return `{"jsonrpc":"2.0","error":` + z.loginErr + `,"id":1}`, http.StatusOK
	case p["user"] != nil:
		return `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid params.","data":"unexpected parameter \"user\""},"id":1}`, http.StatusOK
	case p["username"] == nil:
		return `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid params.","data":"missing parameter \"username\""},"id":1}`, http.StatusOK
	default:
		return `{"jsonrpc":"2.0","result":"tok-` + strconv.Itoa(z.logins) + `","id":1}`, http.StatusOK
	}
}

// methodPayload — non-login volania: injektovateľný key reject (HTTP status
// alebo JSON-RPC chyba — simulácia neplatného/expirovaného kľúča), inak
// problem.get/host.get výsledky alebo prázdne pole.
func (z *zabbixStub) methodPayload(method string) (int, string) {
	if z.keyStatus != 0 {
		return z.keyStatus, `key rejected`
	}
	if z.keyRPCErr != "" {
		return http.StatusOK, `{"jsonrpc":"2.0","error":` + z.keyRPCErr + `,"id":1}`
	}
	switch method {
	case "problem.get":
		z.problemCalls++
		if z.problemErr != "" && (!z.expireOnce || z.problemCalls == 1) {
			return http.StatusOK, `{"jsonrpc":"2.0","error":` + z.problemErr + `,"id":1}`
		}
		return http.StatusOK, `{"jsonrpc":"2.0","result":` + z.problem + `,"id":1}`
	case "host.get":
		if z.hostErr != "" {
			return http.StatusOK, `{"jsonrpc":"2.0","error":` + z.hostErr + `,"id":1}`
		}
		return http.StatusOK, `{"jsonrpc":"2.0","result":` + z.host + `,"id":1}`
	default:
		return http.StatusOK, `{"jsonrpc":"2.0","result":[],"id":1}`
	}
}

func (z *zabbixStub) callList() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string(nil), z.calls...)
}

func (z *zabbixStub) pathList() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string(nil), z.paths...)
}

func (z *zabbixStub) auth(method string) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.authBy[method]
}

func (z *zabbixStub) params(method string) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.paramsBy[method]
}

func (z *zabbixStub) loginCount() int {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.logins
}

func (z *zabbixStub) problemCallCount() int {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.problemCalls
}

// TestZabbixClientProblemGetHostEnrichment — problem.get (JSON-RPC, POST
// /api_jsonrpc.php) → rows s host referenciami → follow-up host.get pre mená
// hostov → kompaktné riadky s "host=<meno>"; login ide bez Bearer hlavičky
// (exempt), ostatné volania nesú Authorization: Bearer <token>; token sa
// nesmie objaviť vo výstupe.
func TestZabbixClientProblemGetHostEnrichment(t *testing.T) {
	z := newZabbixStub(t)
	z.problem = `[
	  {"eventid":"1","name":"High ICMP ping response time","severity":"3","clock":"1700000000","acknowledged":"0","hosts":[{"hostid":"10084"}]},
	  {"eventid":"2","name":"Disk space is low","severity":"2","clock":"1700000010","hosts":[{"hostid":"10085"}]}
	]`
	z.host = `[{"hostid":"10084","host":"gw-1"},{"hostid":"10085","host":"gw-2"}]`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	// POST na JSON-RPC endpoint, všetky volania.
	for _, p := range z.pathList() {
		if p != "/api_jsonrpc.php" {
			t.Fatalf("path = %q, očakávam /api_jsonrpc.php", p)
		}
	}
	if calls := z.callList(); !slices.Equal(calls, []string{"user.login", "problem.get", "host.get"}) {
		t.Fatalf("calls = %v, očakávam login→problem.get→host.get", calls)
	}
	if got := z.auth("user.login"); got != "" {
		t.Fatalf("user.login Authorization = %q, očakávam žiadny (metóda je exempt z auth)", got)
	}
	if got := z.auth("problem.get"); got != "Bearer tok-1" {
		t.Fatalf("problem.get Authorization = %q, očakávam Bearer tok-1", got)
	}
	if got := z.auth("host.get"); got != "Bearer tok-1" {
		t.Fatalf("host.get Authorization = %q, očakávam Bearer tok-1 (cache)", got)
	}
	if z.loginCount() != 1 {
		t.Fatalf("user.login volaný %d×, očakávam 1 (token cache)", z.loginCount())
	}
	if p := z.params("user.login"); !strings.Contains(p, `"username":"user-dummy"`) {
		t.Fatalf("user.login params = %q, očakávam JSON-RPC username/password (server kontrakt 7.4.10)", p)
	}
	if p := z.params("host.get"); !strings.Contains(p, "10084") || !strings.Contains(p, "10085") {
		t.Fatalf("host.get params = %q, očakávam hostids z problem riadkov", p)
	}
	for _, want := range []string{"host=gw-1", "host=gw-2", "name=High ICMP ping response time"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tok-1") {
		t.Fatalf("výstup obsahuje token:\n%s", out)
	}
}

// TestZabbixClientTokenCacheReuse — dve volania za sebou → JEDEN user.login;
// druhé volanie nesie ten istý Bearer token; limit sa injektuje do params
// (bounded fetch), keď ich volajúci neposlal.
func TestZabbixClientTokenCacheReuse(t *testing.T) {
	z := newZabbixStub(t)
	z.host = `[{"hostid":"10084","host":"gw-1"}]`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := c.Call(ctx, "host.get", nil, 5); err != nil {
			t.Fatalf("Call %d error: %v", i+1, err)
		}
	}
	if z.loginCount() != 1 {
		t.Fatalf("user.login volaný %d×, očakávam 1 (token cache)", z.loginCount())
	}
	if calls := z.callList(); !slices.Equal(calls, []string{"user.login", "host.get", "host.get"}) {
		t.Fatalf("calls = %v, očakávam login→host.get→host.get", calls)
	}
	if got := z.auth("host.get"); got != "Bearer tok-1" {
		t.Fatalf("Authorization = %q, očakávam Bearer tok-1", got)
	}
	if p := z.params("host.get"); !strings.Contains(p, `"limit":5`) {
		t.Fatalf("params = %q, očakávam injektovaný limit 5", p)
	}
}

// TestZabbixClientReloginOnExpiry — expirovaný token (JSON-RPC -32602 "Not
// authorized.") → re-login + JEDEN retry pôvodného volania (AK-4): login 2×,
// problem.get 2×, retry nesie NOVÝ token a vráti dáta.
func TestZabbixClientReloginOnExpiry(t *testing.T) {
	z := newZabbixStub(t)
	z.problem = `[{"eventid":"1","name":"Disk space is low","severity":"2","clock":"1700000010"}]`
	z.problemErr = `{"code":-32602,"message":"Invalid params.","data":"Not authorized."}`
	z.expireOnce = true
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err != nil {
		t.Fatalf("expiry → re-login + retry musí uspieť: %v", err)
	}
	if z.loginCount() != 2 {
		t.Fatalf("user.login volaný %d×, očakávam 2 (initial + re-login)", z.loginCount())
	}
	if z.problemCallCount() != 2 {
		t.Fatalf("problem.get volaný %d×, očakávam 2 (expiry + retry)", z.problemCallCount())
	}
	if got := z.auth("problem.get"); got != "Bearer tok-2" {
		t.Fatalf("problem.get Authorization = %q, očakávam Bearer tok-2 (retry s novým tokenom)", got)
	}
	if !strings.Contains(out, "name=Disk space is low") {
		t.Fatalf("výstup bez riadku po retry:\n%s", out)
	}
	if strings.Contains(out, "tok-") {
		t.Fatalf("výstup obsahuje token:\n%s", out)
	}
}

// TestZabbixClientAuthRetrySingleShot — trvalá expirácia → presne JEDEN retry
// (žiadne slučky): login 2×, problem.get 2×, honest error s telom JSON-RPC
// chyby.
func TestZabbixClientAuthRetrySingleShot(t *testing.T) {
	z := newZabbixStub(t)
	z.problemErr = `{"code":-32602,"message":"Invalid params.","data":"Not authorized."}`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	_, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err == nil {
		t.Fatal("trvalá expirácia → očakávam honest error (žiadne slučky)")
	}
	if !strings.Contains(err.Error(), "Not authorized") {
		t.Fatalf("err = %q, očakávam telo JSON-RPC chyby", err.Error())
	}
	if z.loginCount() != 2 || z.problemCallCount() != 2 {
		t.Fatalf("login=%d problem=%d, očakávam presne 2/2 (single retry, žiadny loop)", z.loginCount(), z.problemCallCount())
	}
}

// TestZabbixClientMethodAllowlistRejects — write metóda mimo read-only setu →
// honest error menujúci metódu aj allowlist; ŽIADNY HTTP call (zero-trust
// read-only disciplína).
func TestZabbixClientMethodAllowlistRejects(t *testing.T) {
	z := newZabbixStub(t)
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	_, err := c.Call(context.Background(), "host.create", map[string]any{"host": "x"}, 10)
	if err == nil {
		t.Fatal("write metóda → očakávam honest error (read-only allowlist)")
	}
	for _, want := range []string{"host.create", "not allowed", "problem.get"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
	if calls := z.callList(); len(calls) != 0 {
		t.Fatalf("allowlist reject nesmie urobiť žiadny HTTP call: %v", calls)
	}
}

// TestZabbixClientLoginFailureHint — JSON-RPC login failure (nesprávne
// credentials) → honest error s hintom na ZABBIX_USER/ZABBIX_PASS; heslo sa
// nesmie objaviť v chybe.
func TestZabbixClientLoginFailureHint(t *testing.T) {
	z := newZabbixStub(t)
	z.loginErr = `{"code":-32602,"message":"Invalid params.","data":"Login name or password is incorrect."}`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "bad-pass-dummy", "", nil)

	_, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err == nil {
		t.Fatal("neplatné credentials → očakávam honest error")
	}
	for _, want := range []string{"login", "Login name or password is incorrect.", "ZABBIX_USER/ZABBIX_PASS"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "bad-pass-dummy") {
		t.Fatalf("chyba nesmie obsahovať heslo: %q", err.Error())
	}
}

// TestZabbixClientLoginHTTPUnauthorizedHint — HTTP 401 na login → honest error
// s hintom na ZABBIX_USER/ZABBIX_PASS.
func TestZabbixClientLoginHTTPUnauthorizedHint(t *testing.T) {
	z := newZabbixStub(t)
	z.loginCode = http.StatusUnauthorized
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	_, err := c.Call(context.Background(), "host.get", nil, 10)
	if err == nil {
		t.Fatal("HTTP 401 → očakávam honest error")
	}
	for _, want := range []string{"401", "ZABBIX_USER/ZABBIX_PASS"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestZabbixClientBoundedTailKeep — viac riadkov než limit → tail-keep
// s hlavičkou (bounded výstupný kontrakt, house textutil).
func TestZabbixClientBoundedTailKeep(t *testing.T) {
	z := newZabbixStub(t)
	z.problem = `[
	  {"eventid":"1","name":"p1","severity":"1","clock":"1"},
	  {"eventid":"2","name":"p2","severity":"1","clock":"2"},
	  {"eventid":"3","name":"p3","severity":"1","clock":"3"}
	]`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "problem.get", nil, 2)
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	if !strings.Contains(out, "posledných 2 z 3") {
		t.Fatalf("chýba hlavička orezania:\n%s", out)
	}
	if strings.Contains(out, "name=p1") || !strings.Contains(out, "name=p2") || !strings.Contains(out, "name=p3") {
		t.Fatalf("tail-keep nechal nesprávne riadky:\n%s", out)
	}
}

// TestZabbixClientParamsTooLarge — priveľké params → honest error ešte pred
// HTTP (bounded passthrough).
func TestZabbixClientParamsTooLarge(t *testing.T) {
	z := newZabbixStub(t)
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	_, err := c.Call(context.Background(), "host.get", map[string]any{"search": strings.Repeat("x", 5000)}, 10)
	if err == nil {
		t.Fatal("priveľké params → očakávam honest error")
	}
	if !strings.Contains(err.Error(), "params") {
		t.Fatalf("err = %q, očakávam zmienku o params", err.Error())
	}
	if calls := z.callList(); len(calls) != 0 {
		t.Fatalf("priveľké params nesmú urobiť HTTP call: %v", calls)
	}
}

// TestZabbixClientHostGetRendersDirectly — obecná metóda (host.get) sa renderuje
// priamo (sorted k=v stĺpce), bez enrichment follow-up callu.
func TestZabbixClientHostGetRendersDirectly(t *testing.T) {
	z := newZabbixStub(t)
	z.host = `[{"hostid":"10084","host":"gw-1","status":"0"}]`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "host.get", nil, 100)
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	for _, want := range []string{"hostid=10084", "host=gw-1", "status=0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if calls := z.callList(); !slices.Equal(calls, []string{"user.login", "host.get"}) {
		t.Fatalf("calls = %v, host.get sa nesmie enrichovať ďalším callom", calls)
	}
}

// TestZabbixClientProblemEnrichmentDegrades — keď follow-up host.get zlyhá,
// problémy sa vrátia bez host= segmentu (best-effort enrichment, žiadna
// fabrikácia, žiadny error — primárne dáta sú problémy).
func TestZabbixClientProblemEnrichmentDegrades(t *testing.T) {
	z := newZabbixStub(t)
	z.problem = `[{"eventid":"1","name":"p1","severity":"1","clock":"1","hosts":[{"hostid":"10084"}]}]`
	z.hostErr = `{"code":-32500,"message":"Application error.","data":"boom"}`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err != nil {
		t.Fatalf("host.get zlyhanie nesmie zhodiť problem.get: %v", err)
	}
	if !strings.Contains(out, "name=p1") {
		t.Fatalf("výstup bez problem riadku:\n%s", out)
	}
	if strings.Contains(out, "host=") {
		t.Fatalf("degradovaný enrichment nesmie vygenerovať host= segment:\n%s", out)
	}
}

// TestZabbixClientEmptyResult — prázdne pole = normálny prázdny výsledok ("") ,
// nie chyba.
func TestZabbixClientEmptyResult(t *testing.T) {
	z := newZabbixStub(t)
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err != nil {
		t.Fatalf("prázdny výsledok musí byť \"\", nie chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// TestZabbixClientZeroValueSafe — zero-value klient (bez ctoru): nil
// *http.Client → default transport, prázdny/zero-value token cache → login on
// demand; žiadna panika (race/zero-value safe).
func TestZabbixClientZeroValueSafe(t *testing.T) {
	z := newZabbixStub(t)
	z.host = `[{"hostid":"1","host":"gw-1"}]`
	c := &ZabbixClient{baseURL: z.srv.URL, user: "u-dummy", pass: "p-dummy"}

	out, err := c.Call(context.Background(), "host.get", nil, 10)
	if err != nil {
		t.Fatalf("zero-value klient error: %v", err)
	}
	if !strings.Contains(out, "host=gw-1") {
		t.Fatalf("výstup bez riadku:\n%s", out)
	}
	if z.loginCount() != 1 {
		t.Fatalf("user.login volaný %d×, očakávam 1 (zero-value cache → login on demand)", z.loginCount())
	}
}

// TestZabbixClientHTTPStatusErrorPaths — HTTP chyby mimo JSON-RPC envelope
// (server odpovedá statusom, nie {"error":…}): (a) 401 → aut-expiry na HTTP
// status kóde (re-login + JEDEN retry, AK-4); (b) 500 s dlhým telom → honest HTTP
// error s 512 B výrezom; (c) HTTP 200 s nevalidným JSON → decode honest error.
// S6 doplnenie — nový kód ≥80 % per funkcia.
func TestZabbixClientHTTPStatusErrorPaths(t *testing.T) {
	const loginOK = `{"jsonrpc":"2.0","result":"tok","id":1}`
	methodOf := func(r *http.Request) string {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		return req.Method
	}

	t.Run("401_relogin_retry", func(t *testing.T) {
		var logins int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if methodOf(r) == "user.login" {
				logins++
				_, _ = w.Write([]byte(loginOK))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("denied"))
		}))
		t.Cleanup(srv.Close)
		c := NewZabbixClient(srv.URL, "u-dummy", "p-dummy", "", nil)

		_, err := c.Call(context.Background(), "host.get", nil, 10)
		if err == nil {
			t.Fatal("HTTP 401 → očakávam honest error")
		}
		if !strings.Contains(err.Error(), "401") {
			t.Fatalf("err = %q, očakávam 401", err.Error())
		}
		if logins != 2 {
			t.Fatalf("user.login volaný %d×, očakávam 2 (HTTP 401 → re-login + jeden retry)", logins)
		}
	})

	t.Run("500_excerpt", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if methodOf(r) == "user.login" {
				_, _ = w.Write([]byte(loginOK))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(strings.Repeat("e", 600)))
		}))
		t.Cleanup(srv.Close)
		c := NewZabbixClient(srv.URL, "u-dummy", "p-dummy", "", nil)

		_, err := c.Call(context.Background(), "host.get", nil, 10)
		if err == nil {
			t.Fatal("HTTP 500 → očakávam honest error")
		}
		for _, want := range []string{"500", "host.get"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
			}
		}
		if !strings.Contains(err.Error(), strings.Repeat("e", 512)) || strings.Contains(err.Error(), strings.Repeat("e", 513)) {
			t.Fatalf("error excerpt nebol orezaný presne na 512 B: %q", err.Error())
		}
	})

	t.Run("decode_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if methodOf(r) == "user.login" {
				_, _ = w.Write([]byte(loginOK))
				return
			}
			_, _ = w.Write([]byte("not-json"))
		}))
		t.Cleanup(srv.Close)
		c := NewZabbixClient(srv.URL, "u-dummy", "p-dummy", "", nil)

		_, err := c.Call(context.Background(), "host.get", nil, 10)
		if err == nil {
			t.Fatal("nevalidný JSON → očakávam decode honest error")
		}
		if !strings.Contains(err.Error(), "decode response") {
			t.Fatalf("err = %q, očakávam decode response chybu", err.Error())
		}
	})
}

// TestZabbixCallDecodeRowsErrorAndNull — result mimo []map (42) → decode
// honest error; result null → prázdny výsledok "" (normálny stav, nie chyba).
func TestZabbixCallDecodeRowsErrorAndNull(t *testing.T) {
	z := newZabbixStub(t)
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)
	ctx := context.Background()

	z.problem = `42`
	_, err := c.Call(ctx, "problem.get", nil, 10)
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("result mimo []map → očakávam decode honest error, dostal %v", err)
	}

	z.problem = `null`
	out, err := c.Call(ctx, "problem.get", nil, 10)
	if err != nil {
		t.Fatalf("null result → prázdny výsledok, nie chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// TestZabbixClientParamsMarshalError — ne-marshlovateľné params (NaN) →
// honest error ešte pred HTTP (bounded passthrough marshalling).
func TestZabbixClientParamsMarshalError(t *testing.T) {
	z := newZabbixStub(t)
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	_, err := c.Call(context.Background(), "host.get", map[string]any{"x": math.NaN()}, 10)
	if err == nil {
		t.Fatal("NaN params → očakávam honest error")
	}
	if calls := z.callList(); len(calls) != 0 {
		t.Fatalf("params chyba nesmie urobiť HTTP call: %v", calls)
	}
}

// TestZabbixScalarValueBoolAndFloat — bool a čísla (JSON float64) sa
// renderujú, nested typy ostávajú vynechané (S6 coverage).
func TestZabbixScalarValueBoolAndFloat(t *testing.T) {
	if got, ok := zabbixScalarValue(true); !ok || got != "true" {
		t.Fatalf("zabbixScalarValue(true) = %q, %v; čakám \"true\", true", got, ok)
	}
	if got, ok := zabbixScalarValue(1.5); !ok || got != "1.5" {
		t.Fatalf("zabbixScalarValue(1.5) = %q, %v; čakám \"1.5\", true", got, ok)
	}
	if _, ok := zabbixScalarValue(map[string]any{}); ok {
		t.Fatal("nested objekt musí ostať vynechaný")
	}
}

// TestZabbixProblemHostIDsTolerantEdges — tolerantný výpis hostids: ne-map
// prvky a prázdne/duplicitné id sa preskočia; strop zabbixMaxHostIDs.
func TestZabbixProblemHostIDsTolerantEdges(t *testing.T) {
	rows := []map[string]any{
		{"hosts": []any{"not-a-map"}},
		{"hosts": []any{map[string]any{"hostid": "  "}}},
		{"hosts": []any{map[string]any{"hostid": "1"}}},
		{"hosts": []any{map[string]any{"hostid": "1"}}},
	}
	if got := zabbixProblemHostIDs(rows); !slices.Equal(got, []string{"1"}) {
		t.Fatalf("ids = %v, čakám [1] (dedup + skip prázdnych)", got)
	}

	var big []map[string]any
	for i := 0; i < zabbixMaxHostIDs+1; i++ {
		big = append(big, map[string]any{"hosts": []any{map[string]any{"hostid": strconv.Itoa(i)}}})
	}
	if got := zabbixProblemHostIDs(big); len(got) != zabbixMaxHostIDs {
		t.Fatalf("strop: ids=%d, čakám %d", len(got), zabbixMaxHostIDs)
	}
}

// TestZabbixRowHostsTolerantEdges — riadok bez hosts poľa → ""; ne-map
// prvky a neznáme/duplicitné mená sa preskočia.
func TestZabbixRowHostsTolerantEdges(t *testing.T) {
	names := map[string]string{"1": "gw-1"}
	if got := zabbixRowHosts(map[string]any{"name": "p"}, names); got != "" {
		t.Fatalf("riadok bez hosts = %q, čakám prázdny", got)
	}
	row := map[string]any{"hosts": []any{
		"not-a-map",
		map[string]any{"hostid": "1"},
		map[string]any{"hostid": "1"},
		map[string]any{"hostid": "2"},
	}}
	if got := zabbixRowHosts(row, names); got != "gw-1" {
		t.Fatalf("hosts = %q, čakám gw-1 (dedup, neznáme preskočené)", got)
	}
}

// TestZabbixClientProblemHostGetGarbageDegrades — follow-up host.get vráti
// nevalidný tvar (nie pole) → enrichment sa ticho degraduje (žiadny host=
// segment, žiadna fabrikácia; primárne dáta sú problémy).
func TestZabbixClientProblemHostGetGarbageDegrades(t *testing.T) {
	z := newZabbixStub(t)
	z.problem = `[{"eventid":"1","name":"p1","hosts":[{"hostid":"10084"}]}]`
	z.host = `"not-an-array"`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "problem.get", nil, 100)
	if err != nil {
		t.Fatalf("degradácia nesmie zhodiť problem.get: %v", err)
	}
	if !strings.Contains(out, "name=p1") || strings.Contains(out, "host=") {
		t.Fatalf("degradovaný enrichment výstup:\n%s", out)
	}
}

// TestZabbixClientAPIKeyBearerEveryCallNoLogin — AK-1 (requirement)
// s API kľúčom klient posiela Authorization: Bearer <key> na KAŽDÉ JSON-RPC
// volanie a user.login NEZAVOLÁ ani raz (unit-counted); kľúč sa neobjaví vo
// výstupe ani v chybách.
func TestZabbixClientAPIKeyBearerEveryCallNoLogin(t *testing.T) {
	const key = "zabbix-api-key-dummy"
	z := newZabbixStub(t)
	z.problem = `[{"eventid":"1","name":"Disk space is low","severity":"2","clock":"1700000010"}]`
	z.host = `[{"hostid":"10084","host":"gw-1"}]`
	c := NewZabbixClient(z.srv.URL, "", "", key, nil)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := c.Call(ctx, "host.get", nil, 5); err != nil {
			t.Fatalf("key call %d error: %v", i+1, err)
		}
	}
	out, err := c.Call(ctx, "problem.get", nil, 100)
	if err != nil {
		t.Fatalf("problem.get error: %v", err)
	}
	if z.loginCount() != 0 {
		t.Fatalf("user.login volaný %d×, očakávam 0 (key cesta bez loginu)", z.loginCount())
	}
	if calls := z.callList(); !slices.Equal(calls, []string{"host.get", "host.get", "problem.get"}) {
		t.Fatalf("calls = %v, očakávam len priame volania (žiadny user.login)", calls)
	}
	for _, method := range []string{"host.get", "problem.get"} {
		if got := z.auth(method); got != "Bearer "+key {
			t.Fatalf("%s Authorization = %q, očakávam Bearer <key>", method, got)
		}
	}
	if strings.Contains(out, key) || strings.Contains(out, "tok-") {
		t.Fatalf("výstup obsahuje kľúč/token:\n%s", out)
	}
}

// TestZabbixClientUserPassUsernameContract — AK-2 (requirement)
// user/pass cesta posiela parameter `username` (NIE `user`) — stub drží
// SERVER kontrakt 7.4.10: parameter `user` odmieta (-32602), `username`
// prijme (tok-1); následné volanie nesie Bearer token; heslo sa nesmie
// objaviť v chybe.
func TestZabbixClientUserPassUsernameContract(t *testing.T) {
	z := newZabbixStub(t)
	z.host = `[{"hostid":"10084","host":"gw-1"}]`
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)

	out, err := c.Call(context.Background(), "host.get", nil, 5)
	if err != nil {
		t.Fatalf("user/pass login musí prejsť s `username`: %v", err)
	}
	if z.loginCount() != 1 {
		t.Fatalf("user.login volaný %d×, očakávam 1", z.loginCount())
	}
	p := z.params("user.login")
	if !strings.Contains(p, `"username":"user-dummy"`) {
		t.Fatalf("user.login params = %q, očakávam `username` (server kontrakt 7.4.10)", p)
	}
	if strings.Contains(p, `"user":`) {
		t.Fatalf("user.login params = %q, parameter `user` je zakázaný (server kontrakt)", p)
	}
	if got := z.auth("host.get"); got != "Bearer tok-1" {
		t.Fatalf("host.get Authorization = %q, očakávam Bearer tok-1", got)
	}
	if !strings.Contains(out, "host=gw-1") {
		t.Fatalf("výstup bez riadku:\n%s", out)
	}
}

// TestZabbixClientKeyWinsOverUserPassSingleWarn — AK-3 (requirement)
// obe credentials (ZABBIX_API_KEY aj ZABBIX_USER/ZABBIX_PASS) → key cesta
// vyhráva a presne JEDEN WARN zaznie (aj po viacerých volaniach); user.login
// sa nezavolá ani raz; WARN neobsahuje hodnoty credentials. Key-only (bez
// user/pass) → žiadny WARN.
func TestZabbixClientKeyWinsOverUserPassSingleWarn(t *testing.T) {
	const key = "zabbix-api-key-dummy"
	z := newZabbixStub(t)
	z.host = `[{"hostid":"10084","host":"gw-1"}]`

	var buf bytes.Buffer
	c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", key, nil)
	c.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := c.Call(ctx, "host.get", nil, 5); err != nil {
			t.Fatalf("call %d error: %v", i+1, err)
		}
	}
	if z.loginCount() != 0 {
		t.Fatalf("user.login volaný %d×, očakávam 0 (key má prioritu)", z.loginCount())
	}
	if got := z.auth("host.get"); got != "Bearer "+key {
		t.Fatalf("Authorization = %q, očakávam Bearer <key>", got)
	}
	logs := buf.String()
	if n := strings.Count(logs, `"level":"WARN"`); n != 1 {
		t.Fatalf("WARN záznamov = %d, očakávam presne 1:\n%s", n, logs)
	}
	if !strings.Contains(logs, "ZABBIX_API_KEY") {
		t.Fatalf("WARN nemenuje ZABBIX_API_KEY:\n%s", logs)
	}
	if strings.Contains(logs, key) || strings.Contains(logs, "pass-dummy") {
		t.Fatalf("WARN nesmie obsahovať hodnoty credentials:\n%s", logs)
	}

	// key-only (bez user/pass): žiadny WARN.
	var buf2 bytes.Buffer
	z2 := newZabbixStub(t)
	z2.host = `[{"hostid":"1","host":"gw-1"}]`
	c2 := NewZabbixClient(z2.srv.URL, "", "", key, nil)
	c2.log = slog.New(slog.NewJSONHandler(&buf2, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if _, err := c2.Call(context.Background(), "host.get", nil, 5); err != nil {
		t.Fatalf("key-only call error: %v", err)
	}
	if buf2.Len() != 0 {
		t.Fatalf("key-only nesmie logovať WARN:\n%s", buf2.String())
	}
}

// TestZabbixClientKeyRejectedRotationHintNoFallback — AK-4 (requirement)
// neplatný/expirovaný kľúč (HTTP 401 aj JSON-RPC -32600) → jasná chyba
// s hintom na rotáciu ZABBIX_API_KEY; ŽIADNY tichý fallback — user.login sa
// nezavolá a žiadny retry sa neurobí (presne jeden pokus).
func TestZabbixClientKeyRejectedRotationHintNoFallback(t *testing.T) {
	const key = "zabbix-api-key-dummy"

	t.Run("http_401", func(t *testing.T) {
		z := newZabbixStub(t)
		z.keyStatus = http.StatusUnauthorized
		c := NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", key, nil)
		c.log = slog.New(slog.NewJSONHandler(io.Discard, nil))

		_, err := c.Call(context.Background(), "host.get", nil, 5)
		if err == nil {
			t.Fatal("HTTP 401 → očakávam honest error")
		}
		for _, want := range []string{"ZABBIX_API_KEY", "rotuj", "401"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %q, očakávam %q (rotácia kľúča)", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "ZABBIX_USER/ZABBIX_PASS") {
			t.Fatalf("err = %q, hint nesmie smerovať na user/pass fallback", err.Error())
		}
		if z.loginCount() != 0 {
			t.Fatalf("user.login volaný %d× po key zlyhaní — zakázaný fallback", z.loginCount())
		}
		if calls := z.callList(); !slices.Equal(calls, []string{"host.get"}) {
			t.Fatalf("calls = %v, očakávam presne 1 pokus (žiadny retry)", calls)
		}
	})

	t.Run("jsonrpc_32600", func(t *testing.T) {
		z := newZabbixStub(t)
		z.keyRPCErr = `{"code":-32600,"message":"Invalid request.","data":"Invalid Bearer token"}`
		c := NewZabbixClient(z.srv.URL, "", "", key, nil)

		_, err := c.Call(context.Background(), "problem.get", nil, 5)
		if err == nil {
			t.Fatal("JSON-RPC -32600 → očakávam honest error")
		}
		for _, want := range []string{"-32600", "ZABBIX_API_KEY"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %q, očakávam %q", err.Error(), want)
			}
		}
		if z.loginCount() != 0 {
			t.Fatalf("user.login volaný %d× po key zlyhaní — zakázaný fallback", z.loginCount())
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
