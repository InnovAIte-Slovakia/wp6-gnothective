// Kontraktové testy GET /api/v1/flows + GET /api/v1/flows/{name}
// (requirement F-202, §2.7.2).
//
// Kryje OBE vetvy montáže (pitfall note): server BEZ WithFlowInventory
// (route sa nesmie registrovať) AJ server S inventárom (plný kontrakt).
// Testovať len injectovanú vetvu by nechalo defaultnú cestu ujsť do produkcie.
//
// Testy čítajú JSON do mapy, nie do štruktúry: overujú VYŽAROVANÝ tvar
// (kľúče obálky podľa), nie to, že sa to preložilo.
package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeInventory — deterministická úschovňa pre kontraktové testy.
// Usporiadanie name ASC drží (je súčasťou kontraktu FlowInventory seamu).
type fakeInventory struct {
	recs []domain.FlowRecord
}

func (f *fakeInventory) ListFlows() []domain.FlowRecord {
	out := make([]domain.FlowRecord, len(f.recs))
	copy(out, f.recs)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (f *fakeInventory) FlowByName(name string) (domain.FlowRecord, bool) {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, r := range f.recs {
		if strings.ToLower(r.Name) == want {
			return r, true
		}
	}
	return domain.FlowRecord{}, false
}

func sampleInventory() *fakeInventory {
	t0 := time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)
	return &fakeInventory{recs: []domain.FlowRecord{
		{
			Name: "prometheus_node_health", FlowType: domain.FlowTypeCondition,
			Category: "prometheus", State: domain.FlowOn,
			FirstSeen: t0, LastSeen: t0.Add(90 * time.Minute), Events: 91,
			LastFingerprint: "aa11bb22cc33dd44",
			Trend:           []json.RawMessage{json.RawMessage(`{"state":"TROUBLED","seen_at":"2026-09-06T11:30:00Z"}`)},
		},
		{
			Name: "prometheus_litellm_failed_requests", FlowType: domain.FlowTypeCondition,
			Category: "prometheus", State: domain.FlowOff,
			FirstSeen: t0, LastSeen: t0.Add(30 * time.Minute), Events: 31,
		},
		{
			Name: "alpha_silent_flow", FlowType: domain.FlowTypeCondition,
			Category: "tempo", State: domain.FlowOff, Events: 0,
		},
	}}
}

// testCursorKey — podpisovací kľúč kontraktových testov. NIE je to tajomstvo:
// deterministická konštanta testu (32× „k"), aby sa dal kurzor overiť aj
// v tamper testoch (vieme, čo server podpísal). Dôvod, prečo každý test s
// inventárom kľúč MUSÍ dať: bez neho je GET /api/v1/flows 500 (cursorGuard)
// — kultúra, ktorú tu testujeme, nie je prekážka na obídenie.
var testCursorKey = bytes.Repeat([]byte("k"), 32)

func newServerWith(inv FlowInventory) *Server {
	if inv == nil {
		return NewServer(domain.Config{Version: "test"})
	}
	return NewServer(domain.Config{Version: "test"},
		WithFlowInventory(inv), WithCursorHMACKey(testCursorKey))
}

func do(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decodeEnvelope — obálka do mapy (kľúče overujeme ako na drôte).
func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("neplatný JSON: %v (%s)", err, rec.Body.String())
	}
	return out
}

func envelopeItems(t *testing.T, env map[string]any) []any {
	t.Helper()
	raw, ok := env["items"]
	if !ok {
		t.Fatalf("obálka nemá kľúč items: %v", env)
	}
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("items nie je pole: %T", raw)
	}
	return items
}

// ---- default cesta montáže (bez seamu) ------------------------------------

// pitfall note: bez nasadeného inventára sa route nesmie registrovať —
// 404, nie prázdny zoznam tváriaci funkčný inventár.
func TestFlowsRoutesNotRegisteredByDefault(t *testing.T) {
	srv := newServerWith(nil)

	for _, target := range []string{"/api/v1/flows", "/api/v1/flows/prometheus_node_health"} {
		rec := do(t, srv, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, očakávam 404 ( inventár nenasadený)", target, rec.Code)
		}
	}
	// Server itself beží — 404 je len o flows route, nie o celom serveri.
	if got := do(t, srv, http.MethodGet, "/healthz"); got.Code != http.StatusOK {
		t.Errorf("/healthz = %d, očakávam 200", got.Code)
	}
	// Metóda POST nie je kontrakt (§2.7.1: inventár len čítať).
	if got := do(t, newServerWith(sampleInventory()), http.MethodPost, "/api/v1/flows"); got.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/v1/flows = %d, očakávam 405", got.Code)
	}
}

// ---- obálka a položka -----------------------------------------------------

func TestFlowsListEnvelope(t *testing.T) {
	srv := newServerWith(sampleInventory())
	rec := do(t, srv, http.MethodGet, "/api/v1/flows")
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, očakávam application/json", ct)
	}
	env := decodeEnvelope(t, rec)

	for _, k := range []string{"items", "next_cursor", "total_estimate", "_links"} {
		if _, ok := env[k]; !ok {
			t.Errorf("obálka postráda kľúč %q (docs/02:426 {items[], next_cursor, total_estimate})", k)
		}
	}
	items := envelopeItems(t, env)
	if len(items) != 3 {
		t.Fatalf("items = %d, očakávam 3", len(items))
	}
	if tot, ok := env["total_estimate"].(float64); !ok || int(tot) != 3 {
		t.Errorf("total_estimate = %v, očakávam 3", env["total_estimate"])
	}
	if env["next_cursor"] != nil {
		t.Errorf("next_cursor = %v, pri jednej stránke očakávam null", env["next_cursor"])
	}
	links, ok := env["_links"].(map[string]any)
	if !ok || links["self"] != "/api/v1/flows" {
		t.Errorf("_links = %v, očakávam self=/api/v1/flows", env["_links"])
	}

	// Usporiadanie name ASC (stabilita keyset paginácie).
	wantOrder := []string{"alpha_silent_flow", "prometheus_litellm_failed_requests", "prometheus_node_health"}
	for i, w := range wantOrder {
		got := items[i].(map[string]any)["name"]
		if got != w {
			t.Errorf("items[%d].name = %v, očakávam %q", i, got, w)
		}
	}

	node := items[2].(map[string]any)
	if node["state"] != "on" {
		t.Errorf("state = %v, očakávam on", node["state"])
	}
	if node["muted"] != false {
		t.Errorf("muted = %v, v T-202 vždy false", node["muted"])
	}
	if node["category"] != "prometheus" {
		t.Errorf("category = %v, očakávam prometheus", node["category"])
	}
	if node["flow_type"] != "CONDITION" {
		t.Errorf("flow_type = %v, očakávam CONDITION", node["flow_type"])
	}
	if ev, ok := node["events"].(float64); !ok || int(ev) != 91 {
		t.Errorf("events = %v, očakávam 91", node["events"])
	}
	if node["last_fingerprint"] != "aa11bb22cc33dd44" {
		t.Errorf("last_fingerprint = %v", node["last_fingerprint"])
	}
	// RFC 3339 UTC (§2.7.2): koncové Z AND parse-ovateľnosť.
	for _, k := range []string{"first_seen", "last_seen"} {
		v, ok := node[k].(string)
		if !ok {
			t.Fatalf("%s chýba", k)
		}
		if !strings.HasSuffix(v, "Z") {
			t.Errorf("%s = %q, očakávam UTC (Z)", k, v)
		}
		if _, err := time.Parse(time.RFC3339, v); err != nil {
			t.Errorf("%s = %q nie je RFC 3339: %v", k, v, err)
		}
	}
	// trend: verbatim bod z Orbitu, pole (nie null).
	tr, ok := node["trend"].([]any)
	if !ok || len(tr) != 1 {
		t.Fatalf("trend = %v, očakávam 1-bodové pole", node["trend"])
	}
	point, ok := tr[0].(map[string]any)
	if !ok || point["state"] != "TROUBLED" {
		t.Errorf("trend[0] = %v, očakávam verbatim {state:TROUBLED,…}", tr[0])
	}
	if self, ok := node["_links"].(map[string]any); !ok || self["self"] != "/api/v1/flows/prometheus_node_health" {
		t.Errorf("item _links = %v, očakávam self", node["_links"])
	}

	// Flow bez trendu a bez časov: trend = [] (nie null), time polia vynechané.
	silent := items[0].(map[string]any)
	if tr, ok := silent["trend"].([]any); !ok || len(tr) != 0 {
		t.Errorf("trend prázdneho flowu = %v, očakávam [] (konzument iteruje bez null-checku)", silent["trend"])
	}
	if _, ok := silent["last_seen"]; ok {
		t.Error("nulový last_seen sa nemá serializovať (0001-01-01 klame)")
	}
}

// Zónovaný čas v doméne → na drôte MUSÍ byť UTC (konvencia §2.7.2).
func TestFlowsTimesAreUTC(t *testing.T) {
	zone := time.FixedZone("CEST", 2*60*60)
	inv := &fakeInventory{recs: []domain.FlowRecord{{
		Name: "zoned_flow", State: domain.FlowOn,
		FirstSeen: time.Date(2026, 9, 6, 12, 30, 0, 0, zone),
		LastSeen:  time.Date(2026, 9, 6, 12, 30, 0, 0, zone),
	}}}
	env := decodeEnvelope(t, do(t, newServerWith(inv), http.MethodGet, "/api/v1/flows"))
	item := envelopeItems(t, env)[0].(map[string]any)
	if got := item["last_seen"]; got != "2026-09-06T10:30:00Z" {
		t.Errorf("last_seen = %v, očakávam 2026-09-06T10:30:00Z (UTC posun)", got)
	}
}

// ---- filtre ---------------------------------------------------------------

func TestFlowsListFilters(t *testing.T) {
	srv := newServerWith(sampleInventory())
	cases := []struct {
		query string
		want  int
		why   string
	}{
		{"", 3, "bez filtra"},
		{"?category=prometheus", 2, "category (E-01 source)"},
		{"?category=PROMETHEUS", 2, "category bez ohľadu na veľkosť písmen"},
		{"?category=tempo", 1, "druhý zdroj"},
		{"?category=neexistuje", 0, "prázdny výsledok je platný"},
		{"?muted=false", 3, "muted=false — v T-202 sedí na všetky"},
		{"?muted=true", 0, "muted=true — ack stav má až T-203"},
		{"?category=prometheus&muted=false", 2, "kombinácia filtrov"},
	}
	for _, c := range cases {
		env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows"+c.query))
		if got := len(envelopeItems(t, env)); got != c.want {
			t.Errorf("GET /api/v1/flows%s → %d položiek, očakávam %d (%s)", c.query, got, c.want, c.why)
		}
		if tot := int(env["total_estimate"].(float64)); tot != c.want {
			t.Errorf("GET /api/v1/flows%s → total_estimate %d, očakávam %d", c.query, tot, c.want)
		}
	}
}

// Prázdny výsledok MUSÍ byť [] a nie null — inak LLM konzument narazí.
func TestFlowsEmptyResultIsArray(t *testing.T) {
	rec := do(t, newServerWith(sampleInventory()), http.MethodGet, "/api/v1/flows?category=neexistuje")
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Errorf("telo = %s, očakávam \"items\":[]", rec.Body.String())
	}
}

// ---- paginácia ------------------------------------------------------------

func TestFlowsPaginationKeyset(t *testing.T) {
	srv := newServerWith(sampleInventory())

	rec := do(t, srv, http.MethodGet, "/api/v1/flows?limit=2")
	env := decodeEnvelope(t, rec)
	items := envelopeItems(t, env)
	if len(items) != 2 {
		t.Fatalf("strana 1 = %d položiek, očakávam 2 (limit)", len(items))
	}
	if tot := int(env["total_estimate"].(float64)); tot != 3 {
		t.Errorf("total_estimate = %d, očakávam 3 (sčítava CELÝ filter, nie stranu)", tot)
	}
	next, ok := env["next_cursor"].(string)
	if !ok || next == "" {
		t.Fatalf("next_cursor = %v, očakávam kurzor pre ďalšiu stranu", env["next_cursor"])
	}
	if links := env["_links"].(map[string]any); links["next"] != next {
		t.Errorf("_links.next = %v, očakávam zhodné s next_cursor", links["next"])
	}
	// Kurzor je HMAC-podpísaný token nad keyset pozíciou poslednej položky
	// (nie offset — feed sa mutuje). Struktura sa overuje priamo: payload je
	// kanonický JSON + 32-bajtový tag, takže kontrakt „opačný" nie je len
	// rečový — test dokáže povedať, ČO server podpisuje.
	assertSignedCursor(t, srv, next, cursorPayload{
		V:    cursorVersion,
		Last: "prometheus_litellm_failed_requests",
		FP:   flowsCursorFP("", nil, SortParam{Field: "name"}),
	})

	page2 := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?limit=2&cursor="+next))
	second := envelopeItems(t, page2)
	if len(second) != 1 {
		t.Fatalf("strana 2 = %d položiek, očakávam 1", len(second))
	}
	if name := second[0].(map[string]any)["name"]; name != "prometheus_node_health" {
		t.Errorf("strana 2 začína na %v, očakávam prometheus_node_health", name)
	}
	if page2["next_cursor"] != nil {
		t.Errorf("posledná strana má next_cursor = %v, očakávam null (inak nekonečný cyklus)", page2["next_cursor"])
	}

	// Chod naskrz: každé meno práve raz (žiadne duplikáty ani medzery).
	seen := map[string]int{}
	cursor := ""
	for page := 0; page < 10; page++ {
		target := "/api/v1/flows?limit=1"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		e := decodeEnvelope(t, do(t, srv, http.MethodGet, target))
		for _, it := range envelopeItems(t, e) {
			seen[it.(map[string]any)["name"].(string)]++
		}
		c, ok := e["next_cursor"].(string)
		if !ok {
			break
		}
		cursor = c
	}
	if len(seen) != 3 {
		t.Errorf("chod naskrz videl %d men (%v), očakávam 3", len(seen), seen)
	}
	for name, n := range seen {
		if n != 1 {
			t.Errorf("%s vrátené %d-krát, očakávam 1", name, n)
		}
	}
}

// Presne na hranici (3 položky, limit 3) už kurzor byť MA NEmusí —
// next_cursor nad poslednou stránkou by bol klamstvo.
func TestFlowsNoCursorOnExactBoundary(t *testing.T) {
	env := decodeEnvelope(t, do(t, newServerWith(sampleInventory()), http.MethodGet, "/api/v1/flows?limit=3"))
	if env["next_cursor"] != nil {
		t.Errorf("next_cursor = %v pri presne jednej stránke, očakávam null", env["next_cursor"])
	}
}

// ---- validácia (RFC 9457,  §2.7.2 "agent sa opraví sám") -----------

func TestFlowsValidationErrors(t *testing.T) {
	srv := newServerWith(sampleInventory())
	cases := []struct {
		target string
		field  string
	}{
		{"/api/v1/flows?limit=0", "limit"},
		{"/api/v1/flows?limit=201", "limit"},
		{"/api/v1/flows?limit=-1", "limit"},
		{"/api/v1/flows?limit=abc", "limit"},
		{"/api/v1/flows?muted=maybe", "muted"},
		{"/api/v1/flows?cursor=%21%21%21", "cursor"},
	}
	for _, c := range cases {
		rec := do(t, srv, http.MethodGet, c.target)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, očakávam 400", c.target, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("GET %s Content-Type = %q, očakávam application/problem+json", c.target, ct)
		}
		var doc problemDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Errorf("GET %s: problem+json sa nedá čítať: %v", c.target, err)
			continue
		}
		if doc.Status != http.StatusBadRequest || doc.Title == "" {
			t.Errorf("GET %s: problem = %+v, očakávam status 400 a titulok", c.target, doc)
		}
		if len(doc.Errors) == 0 || doc.Errors[0].Field != c.field || doc.Errors[0].Hint == "" {
			t.Errorf("GET %s: errors = %+v, očakávam pola=%q s hintom", c.target, doc.Errors, c.field)
		}
	}
}

// Validácia sa nesmie zachrániť tichou defaultou: explicitný limit mimo
// rozsahu je zámer konzumenta, nie chyba, ktorú opravíme za neho.
func TestFlowsLimitDefaultsAndBoundary(t *testing.T) {
	srv := newServerWith(sampleInventory())
	if env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?limit=200")); len(envelopeItems(t, env)) != 3 {
		t.Error("limit=200 (horná hranica) musí byť platný")
	}
	// Defaulta 50: viac flowov ako limit → kurzor; tu sú 3 → jedna strana.
	if env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows")); env["next_cursor"] != nil {
		t.Error("default limit 50 by mal ponúknuť všetky 3 flowov na jednej strane")
	}
}

// ---- profil flowu ---------------------------------------------------------

func TestFlowDetail(t *testing.T) {
	srv := newServerWith(sampleInventory())
	rec := do(t, srv, http.MethodGet, "/api/v1/flows/prometheus_node_health")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var item flowItemDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &item); err != nil {
		t.Fatalf("dekódovanie profilu: %v", err)
	}
	if item.Name != "prometheus_node_health" || item.State != "on" || item.Events != 91 {
		t.Errorf("profil = %+v, očakávam node_health/on/91", item)
	}
	if item.Muted {
		t.Error("muted musí byť false (T-202)")
	}
	if item.Links.Self != "/api/v1/flows/prometheus_node_health" {
		t.Errorf("_links.self = %q", item.Links.Self)
	}

	// Normalizované hľadanie (L1 konvencia) — veľké písmená fungujú.
	if got := do(t, srv, http.MethodGet, "/api/v1/flows/PROMETHEUS_NODE_HEALTH"); got.Code != http.StatusOK {
		t.Errorf("profil veľkými písmenami = %d, očakávam 200", got.Code)
	}
}

func TestFlowDetailUnknownIs404Problem(t *testing.T) {
	rec := do(t, newServerWith(sampleInventory()), http.MethodGet, "/api/v1/flows/neexistujuci_flow")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávam 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, očakávam application/problem+json (RFC 9457)", ct)
	}
	var doc problemDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("problem+json: %v", err)
	}
	if doc.Status != http.StatusNotFound || doc.Title != "flow not found" {
		t.Errorf("problem = %+v, očakávam 404 / flow not found", doc)
	}
}

// Inventár s NULOVÝM počtom flowov je platný stav (čerstvo spustený proces,
// funnel ešte neprijal nič) — obálka musí ostať well-formed.
func TestFlowsEmptyInventoryIs200NotEmptyHandler(t *testing.T) {
	rec := do(t, newServerWith(&fakeInventory{}), http.MethodGet, "/api/v1/flows")
	env := decodeEnvelope(t, rec)
	if len(envelopeItems(t, env)) != 0 || int(env["total_estimate"].(float64)) != 0 {
		t.Errorf("prázdny inventár: %s", rec.Body.String())
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
