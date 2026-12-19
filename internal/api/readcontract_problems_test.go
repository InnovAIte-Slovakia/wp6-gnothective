// Kontraktové testy D3/D4/D5 (GET /api/v1/problems, /{id}, /{id}/occurrences)
// — requirement, D15. Krížné kontrakty (ETag, limit, kurzor, montáž)
// drží readcontract_test.go; tu je P-band filter, percentilové okno viazané
// na injektované hodiny (pitfall note), anchors wire tvar, korelačná kopa
// výskytová kronika a D13 mapping „ETag = E-02 last_seen" aj s jeho zdokumentovanou
// limitáciou (decision record).
package api

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
)

// TestProblemsListDefaultPathSortsFirstSeenDescAndUsesInjectedClock —
// bez parametra: store DESC defaulta, percentilové „now" z vložených hodín
// (žiadny time.Now vnútri handlera), band/since nulové.
func TestProblemsListDefaultPathSortsFirstSeenDescAndUsesInjectedClock(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/problems")
	if got := len(envelopeItems(t, env)); got != 4 {
		t.Fatalf("items = %d, want 4", got)
	}
	want := ctProblemOrder(t, f.prob.rows, false)
	for i, id := range want {
		if got := ctItem(t, env, i)["id"]; got != id {
			t.Errorf("poradie[%d] = %v, want %s (sort=-first_seen_at defaulta)", i, got, id)
		}
	}
	q := f.prob.calls[len(f.prob.calls)-1]
	if !q.Now.Equal(testT0) {
		t.Errorf("seam vidí Now = %v, want %s (injektované hodiny, PIT-2026-0066)", q.Now, testT0)
	}
	if q.Ascending {
		t.Error("nulová hodnota sortu musí znamenať store DESC defaultu (PIT-2026-0045)")
	}
	if q.Band != "" || q.State != "" || q.Flow != "" || q.EntityHost != "" || q.EntityIP != "" || !q.Since.IsZero() {
		t.Errorf("defaulta cesta musí poslať nulové filtre: %+v", q)
	}
}

// TestProblemsListSortAscendingReversesOrderAndSeam — ?sort=first_seen_at
// obráti kľúčen (store Ascending) aj poradie na drôte.
func TestProblemsListSortAscendingReversesOrderAndSeam(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/problems?sort=first_seen_at")
	want := ctProblemOrder(t, f.prob.rows, true)
	for i, id := range want {
		if got := ctItem(t, env, i)["id"]; got != id {
			t.Errorf("asc poradie[%d] = %v, want %s", i, got, id)
		}
	}
	if q := f.prob.calls[len(f.prob.calls)-1]; !q.Ascending {
		t.Error("seam musí vidieť Ascending=true")
	}

	// obrátený smer = iný odtlačok = kurzor z DESC strany nesmie prejsť.
	desc, _ := ctGet200(t, srv, "/api/v1/problems?limit=2")
	tok := ctNext(t, desc)
	bad := do(t, srv, http.MethodGet, "/api/v1/problems?limit=2&sort=first_seen_at&cursor="+tok)
	ctWantProblem(t, bad, http.StatusBadRequest, "cursor")
}

// TestProblemsListItemWireShape — D3 položka: anchors ako snake_case pole
// (nie Go PascalCase), priority_score null-priechod, severity omitempty.
func TestProblemsListItemWireShape(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	env, _ := ctGet200(t, srv, "/api/v1/problems?sort=first_seen_at")

	first := ctItem(t, env, 0)
	ctWantKeys(t, "problem item", first,
		"id", "fingerprint", "state", "severity", "first_seen", "last_seen",
		"recurrence_count", "priority_score", "anchors", "last_change", "_links")
	if first["id"] != ctProblemID(0) {
		t.Errorf("id = %v, want %s", first["id"], ctProblemID(0))
	}
	anchors, ok := first["anchors"].([]any)
	if !ok || len(anchors) != 1 {
		t.Fatalf("anchors = %v, want 1-polžové pole", first["anchors"])
	}
	a0, _ := anchors[0].(map[string]any)
	ctWantKeys(t, "anchor", a0, "type", "value")
	if a0["value"] != "node-a" {
		t.Errorf("anchor value = %v", a0["value"])
	}

	// nulová kotva (jsonb null) → [] nie null; absentný severity → vynechaný;
	// absentná priority_score → null (číselné pole sa klame nesmie vynechať
	// ticho: null je pravdivé „zatiaľ neskoróvané").
	third := ctItem(t, env, 2)
	ctWantKeys(t, "problem bez severity", third,
		"id", "fingerprint", "state", "first_seen", "last_seen",
		"recurrence_count", "priority_score", "anchors", "last_change", "_links")
	if arr, ok := third["anchors"].([]any); !ok || len(arr) != 0 {
		t.Errorf("jsonb null anchors = %v, want []", third["anchors"])
	}
	if third["priority_score"] != nil {
		t.Errorf("priority_score = %v, want null", third["priority_score"])
	}
}

// TestProblemsListPriorityBandFilterAndValidation — filter prijíma P1..P4
// presnou hodnotou; iná hodnota = 400 s menovanými povolenými hodnotami.
func TestProblemsListPriorityBandFilterAndValidation(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	for i, band := range []string{"P1", "P2", "P3", "P4"} {
		env, _ := ctGet200(t, srv, "/api/v1/problems?priority="+band)
		items := envelopeItems(t, env)
		if len(items) != 1 {
			t.Fatalf("priority=%s: %d položiek, want 1", band, len(items))
		}
		if got := items[0].(map[string]any)["id"]; got != ctProblemID(i) {
			t.Errorf("priority=%s: id = %v, want %s", band, got, ctProblemID(i))
		}
	}
	for _, raw := range []string{"p1", "P5", "P0", "priority1"} {
		rec := do(t, srv, http.MethodGet, "/api/v1/problems?priority="+raw)
		doc := ctWantProblem(t, rec, http.StatusBadRequest, "priority")
		if want := "one of P1, P2, P3, P4"; !strings.Contains(doc.Errors[0].Hint, want) {
			t.Errorf("priority=%s: hint = %q, want %q", raw, doc.Errors[0].Hint, want)
		}
	}
}

// TestProblemsListFiltersReachSeam — state/flow/entity_host/entity_ip/since
// sa prenášajú do seamu a zúžia výsledok.
func TestProblemsListFiltersReachSeam(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/problems?state=active&flow=prometheus_node_health&entity_host=node-a&entity_ip=10.0.0.7&since=2026-09-08T00:00:00Z")
	if got := len(envelopeItems(t, env)); got != 0 {
		t.Fatalf("súčin filtrov bez zhody je platný výsledok, nie chyba: %v", got)
	}
	q := f.prob.calls[len(f.prob.calls)-1]
	if q.State != "active" || q.Flow != "prometheus_node_health" ||
		q.EntityHost != "node-a" || q.EntityIP != "10.0.0.7" {
		t.Errorf("seam vidí filtre = %+v", q)
	}
	if want := mustTime(t, "2026-09-08T00:00:00Z"); !q.Since.Equal(want) {
		t.Errorf("seam vidí since = %v, want %v", q.Since, want)
	}

	for _, c := range []struct {
		query string
		want  string
	}{
		{"state=stale", ctProblemID(1)},
		{"entity_host=node-b", ctProblemID(3)},
		{"entity_ip=10.0.0.7", ctProblemID(1)},
		{"flow=loki_app_logs", ctProblemID(2)},
	} {
		env, _ := ctGet200(t, srv, "/api/v1/problems?"+c.query)
		items := envelopeItems(t, env)
		if len(items) != 1 || items[0].(map[string]any)["id"] != c.want {
			t.Errorf("GET ?%s = %v, want práve %s", c.query, items, c.want)
		}
	}
}

// TestProblemDetailWireShapeClustersAndLastOccurrences — D4: embedded polia
// inline, kopa s členmi, posledných N výskytov DESC (store delta Descending).
func TestProblemDetailWireShapeClustersAndLastOccurrences(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	rec := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctProblemID(0))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ctWantKeys(t, "problem detail", body,
		"id", "fingerprint", "state", "severity", "first_seen", "last_seen",
		"recurrence_count", "priority_score", "anchors", "last_change",
		"_links", "clusters", "last_occurrences")

	clusters, ok := body["clusters"].([]any)
	if !ok || len(clusters) != 1 {
		t.Fatalf("clusters = %v, want 1-kopový zoznam", body["clusters"])
	}
	c0, _ := clusters[0].(map[string]any)
	ctWantKeys(t, "cluster", c0, "id", "category", "member_count", "member_problem_ids", "shared_anchors")
	if c0["id"] != ctClusterID(0) || c0["member_count"].(float64) != 2 {
		t.Errorf("cluster blok = %v", c0)
	}
	if members, _ := c0["member_problem_ids"].([]any); len(members) != 2 {
		t.Errorf("member_problem_ids = %v, want 2 členovia", c0["member_problem_ids"])
	}

	occs, ok := body["last_occurrences"].([]any)
	if !ok || len(occs) != 4 {
		t.Fatalf("last_occurrences = %v, want 4 výskyty fingerprintu fp-alpha", body["last_occurrences"])
	}
	o0, _ := occs[0].(map[string]any)
	ctWantKeys(t, "occurrence in detail", o0, "id", "ts", "fingerprint", "_links")
	if o0["id"] != ctAnomalyID(3) {
		t.Errorf("posledné výskyty začínajú na %v, want %s (ts DESC)", o0["id"], ctAnomalyID(3))
	}

	// D4 berie najnovších N DESC: store musí dostať Descending=true a limit N.
	var sawDesc bool
	for _, call := range f.anom.occCalls {
		if call.fingerprint == "fp-alpha" && call.q.Descending && call.q.Limit == problemDetailLastOccurrences {
			sawDesc = true
		}
	}
	if !sawDesc {
		t.Errorf("detail musí volať ListOccurrences s Limit=%d Descending=true, volania %+v",
			problemDetailLastOccurrences, f.anom.occCalls)
	}
	ctWantStrongETag(t, rec)
}

// TestProblemDetailETagFeedsLastSeenOnly — D13 mapping je E-02 last_seen.
// Zdokumentovaná limitácia (decision record): kopa/výskyty sa môžu objaviť aj
// bez pohybu last_seen — 304 vtedy drží. Test pinuje obe strany mappingu,
// aby zmena definície neprešla bez vedomia.
func TestProblemDetailETagFeedsLastSeenOnly(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	target := "/api/v1/problems/" + ctProblemID(0)
	before := ctWantStrongETag(t, do(t, srv, http.MethodGet, target))

	// nový výskyt bez pohybu last_seen → ETag sa mení LEN cez last_seen:
	f.anom.occ["fp-alpha"] = append(f.anom.occ["fp-alpha"], AnomalyRow{
		ID: ctUUID(820), Ts: at(70), Flow: "prometheus_node_health", Level: "high", Fingerprint: "fp-alpha"})
	if after := ctWantStrongETag(t, do(t, srv, http.MethodGet, target)); after != before {
		t.Errorf("ETag detailu je definovaný E-02 last_seen (D13) — zmena bez neho prekvapila: %q → %q", before, after)
	}

	row := f.prob.byID[ctProblemID(0)]
	row.LastSeen = at(90)
	f.prob.byID[ctProblemID(0)] = row
	if after := ctWantStrongETag(t, do(t, srv, http.MethodGet, target)); after == before {
		t.Error("zmena last_seen MUSÍ zmeniť ETag detailu")
	}
}

// TestProblemDetailUnknownIs404WithoutOccurrenceRead — 404 platí skôr, než sa
// siahne na E-01 (žiadne volanie na anomaly seam).
func TestProblemDetailUnknownIs404WithoutOccurrenceRead(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	rec := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctUUID(999))
	ctWantProblem(t, rec, http.StatusNotFound, "")
	if len(f.anom.occCalls) != 0 {
		t.Errorf("404 detailu nesmie čítať výskyty: %+v", f.anom.occCalls)
	}
}

// TestProblemOccurrencesListASCKeyset — D5: kronika ts ASC, id ASC,
// keyset (ts,id), items {id,ts,fingerprint,_links}.
func TestProblemOccurrencesListASCKeyset(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	target := "/api/v1/problems/" + ctProblemID(0) + "/occurrences"
	env, _ := ctGet200(t, srv, target)
	want := ctAnomalyAscIDs(ctFixtureDefault().anom.occ["fp-alpha"])
	for i, id := range want {
		if got := ctItem(t, env, i)["id"]; got != id {
			t.Errorf("kronika[%d] = %v, want %s (ts ASC)", i, got, id)
		}
	}
	item := ctItem(t, env, 0)
	ctWantKeys(t, "occurrence item", item, "id", "ts", "fingerprint", "_links")
	if links, _ := item["_links"].(map[string]any); links["self"] != "/api/v1/anomalies/"+ctAnomalyID(0) {
		t.Errorf("occurrence self = %v, want odkaz na anomaly detail", item["_links"])
	}
}

// TestProblemOccurrencesWithoutAnomalySeamIs500Not404 — cesta patrí problému,
// riadky číta E-01 seam: nedokončená montáž = hlasné 500.
func TestProblemOccurrencesWithoutAnomalySeamIs500Not404(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServerPartial(t, f, ctNoAnomalies)
	rec := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctProblemID(0)+"/occurrences")
	ctWantProblem(t, rec, http.StatusInternalServerError, "")
	if len(f.anom.occCalls) != 0 {
		t.Error("500 pre nenasadený seam nesmie volať seam")
	}
}

// TestProblemOccurrencesUnknownProblemIs404BeforeRows — existencia problému
// sa overuje skôr než sa siahne na E-01 (inak by neznáme id vrátilo prázdnu
// kroniku tváriacu „žiadne výskyty").
func TestProblemOccurrencesUnknownProblemIs404BeforeRows(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	rec := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctUUID(999)+"/occurrences")
	ctWantProblem(t, rec, http.StatusNotFound, "")
	if len(f.anom.occCalls) != 0 {
		t.Errorf("404 nesmie čítať E-01: %+v", f.anom.occCalls)
	}
}

// TestProblemOccurrencesSentinelNeverLeaksRow — limit+1 sentinel sa nesmie
// objaviť v odpovedi (strana má presne limit položiek).
func TestProblemOccurrencesSentinelNeverLeaksRow(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	target := "/api/v1/problems/" + ctProblemID(0) + "/occurrences"
	env, _ := ctGet200(t, srv, target+"?limit=3")
	if got := len(envelopeItems(t, env)); got != 3 {
		t.Errorf("items = %d, want 3 (sentinel riadok musí zostať vnútri)", got)
	}
	if tot := int(env["total_estimate"].(float64)); tot != 4 {
		t.Errorf("total_estimate = %d, want 4 (dolný odhad)", tot)
	}
}

// ctProblemOrder — očakávané id poradie problému podľa (first_seen,id).
func ctProblemOrder(t *testing.T, rows []ProblemRow, asc bool) []string {
	t.Helper()
	out := make([]ProblemRow, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool {
		if asc {
			return ctTSIDLess(out[i].FirstSeen, out[i].ID, out[j].FirstSeen, out[j].ID)
		}
		return ctTSIDLess(out[j].FirstSeen, out[j].ID, out[i].FirstSeen, out[i].ID)
	})
	ids := make([]string, len(out))
	for i, r := range out {
		ids[i] = r.ID
	}
	return ids
}

// ctAnomalyAscIDs — id poradie anomálií ts ASC, id ASC.
func ctAnomalyAscIDs(rows []AnomalyRow) []string {
	out := make([]AnomalyRow, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool {
		return ctTSIDLess(out[i].Ts, out[i].ID, out[j].Ts, out[j].ID)
	})
	ids := make([]string, len(out))
	for i, r := range out {
		ids[i] = r.ID
	}
	return ids
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
