// Kontraktové testy D1/D2 (GET /api/v1/anomalies, /api/v1/anomalies/{id})
// — requirement, D15. Krížové veci (ETag na všetkých ops, limit
// kurzorové triedy, montážne vetvy) sú v readcontract_test.go; tu len to,
// čo je špecifické pre E-01: fixné ts DESC poradie, redukované filtre
// (flow/level/since/until — service/entity ORCHESTRÁTOROM
// REDUCOVANÉ, decision record R3) a D2 odvodený odkaz na problém.
package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestAnomaliesListItemWireShape — položka listu: exaktná množina kľúčov
// (žiadny null-leak, žiadne Go mená) a _links.self na detail.
func TestAnomaliesListItemWireShape(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	env, _ := ctGet200(t, srv, "/api/v1/anomalies")
	item := ctItem(t, env, 0)
	ctWantKeys(t, "anomaly item", item,
		"id", "ts", "flow", "flow_type", "source", "level", "fingerprint", "_links")
	if item["ts"] != "2026-09-09T07:50:00Z" {
		t.Errorf("ts = %v, want najnovší záznam prvý (ts DESC)", item["ts"])
	}
	links, _ := item["_links"].(map[string]any)
	if links["self"] != "/api/v1/anomalies/"+ctAnomalyID(5) {
		t.Errorf("_links = %v, want self na detail", item["_links"])
	}

	// truncated=false sa vynechá (omitempty), level="" sa vynechá tiež —
	// nulové hodnoty sa navonok nevtvárajú na hodnotu.
	sparse := ctFixtureDefault()
	sparse.anom.rows = []AnomalyRow{{ID: ctUUID(700), Ts: testT0, Flow: "f", Fingerprint: "fp"}}
	env3, _ := ctGet200(t, ctServer(t, sparse), "/api/v1/anomalies")
	ctWantKeys(t, "sparse anomaly item", ctItem(t, env3, 0), "id", "ts", "flow", "fingerprint", "_links")
}

// TestAnomaliesListOrderingIsTsDescIDDesc — store poradie je fixné (sort
// parameter nie je deklarovaný): na drôte MUSÍ byť ts DESC, id DESC.
func TestAnomaliesListOrderingIsTsDescIDDesc(t *testing.T) {
	f := ctFixtureDefault()
	// dva záznamy v TOM ISTOM okamihu: id rozhoduje o poradí (deterministický
	// tie-break, inak by keyset stránkovanie nebolo stabilné).
	tie := at(0)
	f.anom.rows = append(f.anom.rows,
		AnomalyRow{ID: ctUUID(800), Ts: tie, Flow: "prometheus_node_health", Level: "high", Fingerprint: "fp-alpha"},
		AnomalyRow{ID: ctUUID(801), Ts: tie, Flow: "prometheus_node_health", Level: "high", Fingerprint: "fp-alpha"})
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/anomalies")
	want := ctSortedDescIDs(f.anom.rows)
	items := envelopeItems(t, env)
	got := make([]string, 0, len(items)) // prealloc (advisory lint): presná kapacita, bez reallocu
	for i := range items {
		got = append(got, ctItem(t, env, i)["id"].(string))
	}
	for i := range want {
		if i >= len(got) {
			t.Fatalf("poradie má %d položiek, want %d", len(got), len(want))
		}
		if got[i] != want[i] {
			t.Errorf("poradie[%d] = %s, want %s (ts DESC, id DESC)", i, got[i], want[i])
		}
	}
	pos := make(map[string]int, len(got))
	for i, id := range got {
		pos[id] = i
	}
	if pos[ctUUID(801)] >= pos[ctUUID(800)] {
		t.Errorf("pri rovnakom ts musí ísť väčšie id prvé: %s na %d, %s na %d",
			ctUUID(801), pos[ctUUID(801)], ctUUID(800), pos[ctUUID(800)])
	}
}

// TestAnomaliesListFiltersReachSeam — flow (case/trim), level (presne),
// since/until (UTC normalizácia) idú do seamu tak, ako ich kontrakt sľubuje;
// výsledok na drôte sedí na filtrovanú množinu.
func TestAnomaliesListFiltersReachSeam(t *testing.T) {
	f := ctFixtureDefault()
	f.anom.rows[5].Level = "low"
	f.anom.rows[5].Flow = "loki_app_logs"
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/anomalies?flow=%20Prometheus_Node_Health%20&level=high&since=2026-09-09T09:20:00%2B02:00&until=2026-09-09T07:50:00Z")
	if got := len(envelopeItems(t, env)); got == 0 {
		t.Fatalf("filter nezúžil nič: %v", env)
	}
	for i := range envelopeItems(t, env) {
		item := ctItem(t, env, i)
		if item["level"] != "high" {
			t.Errorf("level filter prepustil %v", item["level"])
		}
		if item["flow"] != "prometheus_node_health" {
			t.Errorf("flow filter prepustil %v", item["flow"])
		}
	}
	q := f.anom.calls[len(f.anom.calls)-1]
	if q.Flow != "Prometheus_Node_Health" {
		t.Errorf("seam vidí flow = %q, want orezanú hodnotu (case rieši store)", q.Flow)
	}
	if q.Level != "high" {
		t.Errorf("seam vidí level = %q, want high (presná zhoda)", q.Level)
	}
	if want := mustTime(t, "2026-09-09T07:20:00Z"); !q.Since.Equal(want) {
		t.Errorf("seam vidí since = %v, want %v (offset zápis sa normalizuje na UTC)", q.Since, want)
	}
	if want := mustTime(t, "2026-09-09T07:50:00Z"); !q.Until.Equal(want) {
		t.Errorf("seam vidí until = %v, want %v", q.Until, want)
	}
}

// TestAnomaliesLevelFilterIsCaseSensitive — level sa porovnáva presne
// („HIGH" je INÁ množina): fp aj výsledok sa musia líšiť.
func TestAnomaliesLevelFilterIsCaseSensitive(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	if got, _ := ctGet200(t, srv, "/api/v1/anomalies?level=high"); len(envelopeItems(t, got)) != 6 {
		t.Error("level=high musí sedieť na fixture")
	}
	env, rec := ctGet200(t, srv, "/api/v1/anomalies?level=HIGH")
	if len(envelopeItems(t, env)) != 0 {
		t.Error("level=HIGH je iná množina — musí vrátiť prázdny list")
	}
	if rec.Body.String() == "" {
		t.Error("prázdny list musí mať telo")
	}
}

// TestAnomaliesDetailWireShapeRawIsVerbatim — D2: raw je verbatim jsonb,
// problem_id + _links.problem sú odvodené z fingerprintu.
func TestAnomaliesDetailWireShapeRawIsVerbatim(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	rec := do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctAnomalyID(0))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ctWantKeys(t, "anomaly detail", body,
		"id", "ts", "flow", "flow_type", "source", "level", "fingerprint", "raw", "problem_id", "_links")
	if got := body["raw"]; got != nil {
		// raw je objekt (jsonb verbatim), nie reťazec.
		if _, ok := got.(map[string]any); !ok {
			t.Errorf("raw = %#v, want objekt (jsonb verbatim)", got)
		}
	}
	ctWantKeys(t, "anomaly detail links", body["_links"].(map[string]any), "self", "problem")
	if body["problem_id"] != ctProblemID(0) {
		t.Errorf("problem_id = %v, want %s (fingerprint fp-alpha)", body["problem_id"], ctProblemID(0))
	}
	if links := body["_links"].(map[string]any); links["problem"] != "/api/v1/problems/"+ctProblemID(0) {
		t.Errorf("_links.problem = %v", links["problem"])
	}
	ctWantStrongETag(t, rec)
}

// TestAnomaliesDetailOmitsDerivedProblemWhenFingerprintUnknown — fingerprint
// bez problému: pole aj odkaz sa VYNECHAJÚ (prázdny odkaz by bol klam).
func TestAnomaliesDetailOmitsDerivedProblemWhenFingerprintUnknown(t *testing.T) {
	f := ctFixtureDefault()
	f.anom.rows = append(f.anom.rows, AnomalyRow{ID: ctUUID(810), Ts: testT0, Flow: "f",
		Fingerprint: "fp-nikam", Raw: json.RawMessage(`{}`)})
	f.anom.byID[ctUUID(810)] = f.anom.rows[len(f.anom.rows)-1]
	srv := ctServer(t, f)

	rec := do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctUUID(810))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ctWantKeys(t, "anomaly detail bez problému", body,
		"id", "ts", "flow", "fingerprint", "raw", "_links")
	ctWantKeys(t, "links bez problému", body["_links"].(map[string]any), "self")
	if rec.Body.String() == "" {
		t.Error("detail musí mať telo")
	}
}

// TestAnomaliesDetailETagTracksDerivedProblem — D13: problem_id je ODVODENÝ
// stav, ktorý vznikne až neskôr; ak by ho validátor nesiel, 304 by zamrzlo
// detail bez odkazu aj po vytvorení problému.
func TestAnomaliesDetailETagTracksDerivedProblem(t *testing.T) {
	f := ctFixtureDefault()
	f.anom.rows = append(f.anom.rows, AnomalyRow{ID: ctUUID(811), Ts: testT0, Flow: "f",
		Fingerprint: "fp-novy", Raw: json.RawMessage(`{}`)})
	f.anom.byID[ctUUID(811)] = f.anom.rows[len(f.anom.rows)-1]
	srv := ctServer(t, f)

	before := ctWantStrongETag(t, do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctUUID(811)))
	f.prob.byFP["fp-novy"] = ProblemRow{ID: ctProblemID(5), Fingerprint: "fp-novy",
		State: "active", FirstSeen: testT0, LastSeen: testT0}

	rec := do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctUUID(811))
	after := ctWantStrongETag(t, rec)
	if before == after {
		t.Fatal("vytvorenie problému MUSÍ zmeniť ETag detailu (inak polling zamrzne)")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["problem_id"] != ctProblemID(5) {
		t.Errorf("problem_id = %v, want %s", body["problem_id"], ctProblemID(5))
	}
	ctWant304(t, srv, "/api/v1/anomalies/"+ctUUID(811), after, after)
}

// TestAnomaliesDetailWithoutProblemSeam — anomalies route je registrovaná
// nezávisle od problem seamu: bez neho NERÁTA odvodený odkaz (pravdivá
// absencia, nie tichá 404 ani klamlivý empty odkaz).
func TestAnomaliesDetailWithoutProblemSeam(t *testing.T) {
	srv := ctServerPartial(t, ctFixtureDefault(), ctNoProblems)
	rec := do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctAnomalyID(0))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["problem_id"]; ok {
		t.Errorf("bez problem seamu sa odvodené pole nesmie objaviť: %v", body["problem_id"])
	}
	ctWantKeys(t, "detail bez problem seamu", body["_links"].(map[string]any), "self")
}

// TestAnomaliesDetailUnknownIs404Problem — neznáme (no kanonické) id = 404
// RFC 9457, nie 500 a nie prázdny detail.
func TestAnomaliesDetailUnknownIs404Problem(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	rec := do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctUUID(999))
	doc := ctWantProblem(t, rec, http.StatusNotFound, "")
	if doc.Title != "anomaly not found" {
		t.Errorf("titulok = %q, want anomaly not found", doc.Title)
	}
	if got := rec.Header().Get(etagHeaderName); got != "" {
		t.Errorf("404 nesmie niesť ETag (neexistujúca reprezentácia): %q", got)
	}
}

// TestAnomaliesListTotalEstimateIsHonest — total_estimate je odhad, nie
// klam: pri skrátenej strane je to dolný odhad (limit+1), pri konečnej
// presný počet (readapi.go zdokumentované).
func TestAnomaliesListTotalEstimateIsHonest(t *testing.T) {
	srv := ctServer(t, ctFixtureMany(60))
	env, _ := ctGet200(t, srv, "/api/v1/anomalies?limit=10")
	if tot := int(env["total_estimate"].(float64)); tot != 11 {
		t.Errorf("skrátená strana: total_estimate = %d, want 11 (dolný odhad sentinelom)", tot)
	}
	env, _ = ctGet200(t, srv, "/api/v1/anomalies?limit=60")
	if tot := int(env["total_estimate"].(float64)); tot != 60 {
		t.Errorf("posledná strana: total_estimate = %d, want 60 (presný počet)", tot)
	}
	env, _ = ctGet200(t, srv, "/api/v1/anomalies?limit=59")
	if tot := int(env["total_estimate"].(float64)); tot != 60 {
		t.Errorf("strana tesne pred koncom: total_estimate = %d, want 60", tot)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
