// Kontraktové testy D11/D12 (GET /api/v1/acknowledgements, GET /api/v1/stats)
// — requirement, D15. Krížné vecy drží readcontract_test.go (obe vetvy
// montáže, limit, kurzor, ETag/304); tu je E-10 keyset (expires_at,id) ASC s
// prísным expires_before, absencia _links na položke (GET na jednotlivý ack
// neexistuje) a AUTHORED štruktúra stats: okno viazané na injektované hodiny
// (pitfall note), nil pass_rate (Unknown-discipline — decision record) a
// pravdivá absencia backlog_eta.
package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestAcknowledgementsDefaultPathWireShapeAndASC — bez parametrov: store
// poradie (expires_at ASC, id), nullové filtre v seamu, položka bez _links
// (odkaz na neregistrovanú cestu by bol klam).
func TestAcknowledgementsDefaultPathWireShapeAndASC(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/acknowledgements")
	want := []string{ctAckID(0), ctAckID(1), ctAckID(2), ctAckID(3)}
	for i, id := range want {
		if got := ctItem(t, env, i)["id"]; got != id {
			t.Errorf("poradie[%d] = %v, want %s (expires_at ASC)", i, got, id)
		}
	}
	first := ctItem(t, env, 0)
	ctWantKeys(t, "ack item", first,
		"id", "kind", "target", "ttl_hours", "note", "created_by", "expires_at")
	if _, ok := first["_links"]; ok {
		t.Error("ack položka nesmie niesť _links (GET na jednotlivý ack neexistuje)")
	}
	if first["expires_at"] != "2026-09-09T08:00:00Z" {
		t.Errorf("expires_at = %v, want RFC 3339 UTC", first["expires_at"])
	}
	// row bez note/created_by: polia sa vynechajú.
	ctWantKeys(t, "ack item bez poznámky", ctItem(t, env, 2),
		"id", "kind", "target", "ttl_hours", "expires_at")

	q := f.ack.calls[len(f.ack.calls)-1]
	if q.Kind != "" || !q.ExpiresBefore.IsZero() {
		t.Errorf("defaulta cesta musí poslať nulové filtre: %+v", q)
	}
	if q.Limit != defaultReadLimit+1 {
		t.Errorf("limit = %d, want %d (sentinel defaulty)", q.Limit, defaultReadLimit+1)
	}
	if q.After != nil {
		t.Errorf("prvá strana: After = %+v, want nil", q.After)
	}
}

// TestAcknowledgementsKindFilterAndValidation — kind je enum (flow|problem);
// iná hodnota = 400 s menovanými hodnotami (E-10 CHECK, nie voľný text).
func TestAcknowledgementsKindFilterAndValidation(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	for kind, want := range map[string][]string{
		"flow":    {ctAckID(0), ctAckID(2)},
		"problem": {ctAckID(1), ctAckID(3)},
	} {
		env, _ := ctGet200(t, srv, "/api/v1/acknowledgements?kind="+kind)
		items := envelopeItems(t, env)
		if len(items) != len(want) {
			t.Fatalf("kind=%s: %d položiek, want %d", kind, len(items), len(want))
		}
		for i, id := range want {
			if got := items[i].(map[string]any)["id"]; got != id {
				t.Errorf("kind=%s: položka %d = %v, want %s", kind, i, got, id)
			}
		}
	}
	// url.QueryEscape je súčasť testu: Go odmieta query so surovým „;"
	// (oddelenovač párov) a odpovedá PRÁZDNYMI parametrami — test musí
	// poslať ošetrenú hodnotu, inak by meril url.Parse a nie validáciu.
	for _, raw := range []string{"Flow", "mute", "flow; drop table"} {
		rec := do(t, srv, http.MethodGet, "/api/v1/acknowledgements?kind="+url.QueryEscape(raw))
		doc := ctWantProblem(t, rec, http.StatusBadRequest, "kind")
		if want := "one of flow, problem"; !strings.Contains(doc.Errors[0].Hint, want) {
			t.Errorf("kind=%s: hint = %q, want %q", raw, doc.Errors[0].Hint, want)
		}
	}
}

// TestAcknowledgementsExpiresBeforeIsStrict — expires_before je prísne <
// (OpenAPI: „prísne <"); hranicový ack musí zostať vonku.
func TestAcknowledgementsExpiresBeforeIsStrict(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/acknowledgements?expires_before=2026-09-09T09:00:00Z")
	items := envelopeItems(t, env)
	if len(items) != 1 || items[0].(map[string]any)["id"] != ctAckID(0) {
		t.Errorf("items = %v, want práve %s (ack v 09:00 hraničný NEPATRÍ dnu)", items, ctAckID(0))
	}
	q := f.ack.calls[len(f.ack.calls)-1]
	if want := mustTime(t, "2026-09-09T09:00:00Z"); !q.ExpiresBefore.Equal(want) {
		t.Errorf("seam vidí ExpiresBefore = %v, want %v", q.ExpiresBefore, want)
	}

	env, _ = ctGet200(t, srv, "/api/v1/acknowledgements?expires_before=2026-09-09T09:00:01Z")
	if got := len(envelopeItems(t, env)); got != 2 {
		t.Errorf("tesne za hranicou: %d položiek, want 2", got)
	}
}

// TestAcknowledgementsBothMountBranches — acks aj stats majú vlastnú
// montážnu vetvu (jeden seam gateuje jednu route): bez neho 404, s ním 200.
func TestAcknowledgementsBothMountBranches(t *testing.T) {
	f := ctFixtureDefault()
	for _, c := range []struct{ skip, target string }{
		{ctNoAcks, "/api/v1/acknowledgements"},
		{ctNoStats, "/api/v1/stats"},
	} {
		rec := do(t, ctServerPartial(t, f, c.skip), http.MethodGet, c.target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s bez seamu %s: %d, want 404", c.target, c.skip, rec.Code)
		}
	}
	full := ctServer(t, f)
	for _, target := range []string{"/api/v1/acknowledgements", "/api/v1/stats"} {
		if rec := do(t, full, http.MethodGet, target); rec.Code != http.StatusOK {
			t.Errorf("so seamom %s: %d, want 200", target, rec.Code)
		}
	}
}

// TestStatsDefaultPathAuthoredShape — D12 AUTHORED schéma na drôte: okno
// 14 dní zarobené na polnoc UTC od injektovaných hodín, dlaždica per deň aj
// nulová, queue blok s kapacitnými údajmi.
func TestStatsDefaultPathAuthoredShape(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	rec := do(t, srv, http.MethodGet, "/api/v1/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ctWantKeys(t, "stats", body, "window_from", "window_to", "days", "queue")
	if body["window_from"] != "2026-08-27T00:00:00Z" || body["window_to"] != "2026-09-10T00:00:00Z" {
		t.Errorf("okno = %v..%v, want [2026-08-27, 2026-09-10) (defaulta 14 dní, polnoc UTC)",
			body["window_from"], body["window_to"])
	}
	days, ok := body["days"].([]any)
	if !ok || len(days) != statsWindowDefaultDays {
		t.Fatalf("days = %d položiek, want %d (súvislá dlaždica okna)", len(days), statsWindowDefaultDays)
	}
	if first := days[0].(map[string]any)["day"]; first != "2026-08-27" {
		t.Errorf("first day = %v, want 2026-08-27 (chronologicky)", first)
	}
	if last := days[13].(map[string]any)["day"]; last != "2026-09-09" {
		t.Errorf("last day = %v, want 2026-09-09", last)
	}

	today := days[13].(map[string]any)
	ctWantKeys(t, "stats day", today,
		"day", "new_problems", "verdicts", "verifier", "investigations_finished", "token_cost")
	if today["new_problems"].(float64) != 1 || today["token_cost"].(float64) != 700 ||
		today["investigations_finished"].(float64) != 2 {
		t.Errorf("dlaždica dnes = %v", today)
	}
	verdicts, _ := today["verdicts"].([]any)
	if len(verdicts) != 1 {
		t.Fatalf("verdicts = %v, want 1 skupina", today["verdicts"])
	}
	v0, _ := verdicts[0].(map[string]any)
	ctWantKeys(t, "verdict group", v0, "root_cause_status", "verifier_verdict", "reports")
	if v0["root_cause_status"] != "PROVEN" || v0["reports"].(float64) != 2 {
		t.Errorf("verdict skupina = %v", v0)
	}
	ver, _ := today["verifier"].(map[string]any)
	ctWantKeys(t, "verifier", ver, "reports_total", "reports_verified", "reports_passed")
	if ver["reports_total"].(float64) != 2 || ver["reports_verified"].(float64) != 2 ||
		ver["reports_passed"].(float64) != 0 {
		t.Errorf("verifier blok = %v", ver)
	}
	if _, ok := ver["pass_rate"]; ok {
		t.Errorf("pass_rate sa nesmie tváriť spočítaná bez definovaných pass-hodnôt: %v", ver["pass_rate"])
	}

	queue, ok := body["queue"].(map[string]any)
	if !ok {
		t.Fatalf("queue = %v, want objekt", body["queue"])
	}
	ctWantKeys(t, "queue", queue, "depth", "concurrency_limit", "throughput_per_hour",
		"arrival_rate_per_hour", "backlog_eta", "clusterable", "ghost")
	if queue["depth"].(float64) != 7 || queue["concurrency_limit"].(float64) != 4 ||
		queue["throughput_per_hour"].(float64) != 12.5 || queue["arrival_rate_per_hour"].(float64) != 3.25 {
		t.Errorf("queue blok = %v", queue)
	}
	if queue["backlog_eta"] != "2026-09-09T09:00:00Z" {
		t.Errorf("backlog_eta = %v, want 2026-09-09T09:00:00Z", queue["backlog_eta"])
	}
	ctWantStrongETag(t, rec)
}

// TestStatsWindowReachesSeamsFromInjectedClock — okno DB agregátov vychádza
// z vložených hodín, nie z time.Now (pitfall note): posun hodín posunie okno.
func TestStatsWindowReachesSeamsFromInjectedClock(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	ctGet200(t, srv, "/api/v1/stats?days=3")
	if len(f.st.calls) == 0 {
		t.Fatal("stats nevolalo žiadny seam")
	}
	wantWindow := "verdicts 2026-09-07T00:00:00Z 2026-09-10T00:00:00Z"
	if !containsString(f.st.calls, wantWindow) {
		t.Errorf("seam okná = %v, want %q", f.st.calls, wantWindow)
	}

	// +36 h na hodinkách: okno sa posunie o deň (a dlaždice tiež).
	srv.now = func() time.Time { return testT0.Add(36 * time.Hour) }
	f.st.calls = nil
	var env map[string]any
	rec := do(t, srv, http.MethodGet, "/api/v1/stats?days=3")
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env["window_from"] != "2026-09-08T00:00:00Z" || env["window_to"] != "2026-09-11T00:00:00Z" {
		t.Errorf("posunuté okno = %v..%v, want [2026-09-08, 2026-09-11)",
			env["window_from"], env["window_to"])
	}
	if !containsString(f.st.calls, "verdicts 2026-09-08T00:00:00Z 2026-09-11T00:00:00Z") {
		t.Errorf("seam okná po posune = %v", f.st.calls)
	}
}

// TestStatsDaysParamBounds — ?days= defaulta 14, rozsah 1..30, explicitné
// mimo rozsahu = 400 s hintom (fail-fast konvencia limitu).
func TestStatsDaysParamBounds(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	for days, want := range map[string]int{"1": 1, "2": 2, "30": statsWindowMaxDays} {
		env, _ := ctGet200(t, srv, "/api/v1/stats?days="+days)
		arr, _ := env["days"].([]any)
		if len(arr) != want {
			t.Errorf("days=%s: %d dlaždíc, want %d", days, len(arr), want)
		}
	}
	for _, raw := range []string{"0", "31", "-1", "abc", "1.5"} {
		rec := do(t, srv, http.MethodGet, "/api/v1/stats?days="+raw)
		doc := ctWantProblem(t, rec, http.StatusBadRequest, "days")
		if want := "integer 1..30, default 14"; !strings.Contains(doc.Errors[0].Hint, want) {
			t.Errorf("days=%s: hint = %q, want %q", raw, doc.Errors[0].Hint, want)
		}
	}
}

// TestStatsEmptyRangeIs200NotEmpty — okno bez údajov je platný stav
// (čerstvé nasadenie): 200, súvislá dlaždica núl, null-leak zakázaný,
// queue nulový bez falošného ETA.
func TestStatsEmptyRangeIs200NotEmpty(t *testing.T) {
	f := ctFixtureDefault()
	f.st.newProblems = map[string]int64{}
	f.st.verdicts = nil
	f.st.costs = nil
	f.st.depth = 0
	f.st.capacity = CapacityRow{}
	srv := ctServer(t, f)

	rec := do(t, srv, http.MethodGet, "/api/v1/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("prázdne okno = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	days, _ := body["days"].([]any)
	if len(days) != statsWindowDefaultDays {
		t.Fatalf("days = %d, want %d (dlaždica okna bez dier)", len(days), statsWindowDefaultDays)
	}
	for i, raw := range days {
		d, _ := raw.(map[string]any)
		if d["new_problems"].(float64) != 0 || d["token_cost"].(float64) != 0 {
			t.Errorf("dlaždica %d = %v, want nuly", i, d)
		}
		if arr, ok := d["verdicts"].([]any); !ok || len(arr) != 0 {
			t.Errorf("dlaždica %d: verdicts = %v, want []", i, d["verdicts"])
		}
		if _, ok := d["verifier"].(map[string]any)["pass_rate"]; ok {
			t.Errorf("dlaždica %d: pass_rate sa nesmie objaviť bez pass-hodnôt", i)
		}
	}
	queue, _ := body["queue"].(map[string]any)
	if _, ok := queue["backlog_eta"]; ok {
		t.Errorf("nulová kapacita nesmie vygenerovať falošné ETA: %v", queue)
	}
}

// TestStatsETagIsContentHashOfResponse — D13 „stats obsah": rovnaká odpoveď
// = rovnaký validátor (304 pre pollera), iné okno = iný validátor.
func TestStatsETagIsContentHashOfResponse(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	first := ctETagOf(t, srv, "/api/v1/stats")
	if second := ctETagOf(t, srv, "/api/v1/stats"); second != first {
		t.Errorf("rovnaká odpoveť musí mať rovnaký ETag: %q → %q", first, second)
	}
	ctWant304(t, srv, "/api/v1/stats", first, first)

	if other := ctETagOf(t, srv, "/api/v1/stats?days=3"); other == first {
		t.Error("iné okno = iná odpoveď = iný ETag")
	}

	// nový deň dáta = iný obsah = iný ETag (inak by dashboard uviazol).
	f.st.newProblems[statsDayKey(testT0)] = 99
	if changed := ctETagOf(t, srv, "/api/v1/stats"); changed == first {
		t.Error("zmena dát MUSÍ zmeniť content-hash ETag")
	}
}

// containsString — lineárny hľadák (volania seamu sú desiatky).
func containsString(hay []string, want string) bool {
	for _, h := range hay {
		if h == want {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/glm-5.3 (CR-135-2: queue kontrakt — clusterable/ghost kľúče v očakávanej množine)
