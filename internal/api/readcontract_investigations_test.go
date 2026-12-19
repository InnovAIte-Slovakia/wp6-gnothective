// Kontraktové testy D6/D7/D8 (GET /api/v1/investigations, /{id}, /{id}/report)
// — requirement, D15. Krížné vecy drží readcontract_test.go; tu je
// id-only kľúčen, E-07 join verdict filter, D13 state-hash mapping (prírastok
// dôkazu NESMIE pollerovi tváriť zmenu stavu, §2.7.3b) a content
// negotiation reportu (json | markdown, inak 406) vrátane poradia rozhodnutí
// 400 → 406 → 404 → 409 → 304/200.
package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestInvestigationsListDefaultPathIDKeyset — bez parametra: fixné id DESC
// poradie (UUIDv7 je chronologické), kľúčen je IBA id (ts nulový), nulové filtre.
func TestInvestigationsListDefaultPathIDKeyset(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/investigations")
	want := []string{ctInvID(3), ctInvID(2), ctInvID(1), ctInvID(0)}
	for i, id := range want {
		if got := ctItem(t, env, i)["id"]; got != id {
			t.Errorf("poradie[%d] = %v, want %s (id DESC)", i, got, id)
		}
	}
	q := f.inv.calls[len(f.inv.calls)-1]
	if q.AfterID != "" {
		t.Errorf("prvá strana: AfterID = %q, want prázdny", q.AfterID)
	}
	if q.Limit != defaultReadLimit+1 {
		t.Errorf("limit = %d, want %d (sentinel)", q.Limit, defaultReadLimit+1)
	}
	if q.State != "" || q.Verdict != "" || q.ProblemID != "" || !q.Since.IsZero() {
		t.Errorf("defaulta cesta musí poslať nulové filtre: %+v", q)
	}
}

// TestInvestigationsListItemWireShape — D6 list row: verdict polia z joinu,
// omitempty pre absentný verdikt, _links self+report.
func TestInvestigationsListItemWireShape(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	env, _ := ctGet200(t, srv, "/api/v1/investigations")

	reported := ctItem(t, env, 1) // id DESC → ctInvID(2) je reported
	if reported["id"] != ctInvID(2) {
		t.Fatalf("id = %v, want %s", reported["id"], ctInvID(2))
	}
	ctWantKeys(t, "investigation item", reported,
		"id", "problem_cluster_id", "state", "attempt", "root_cause_status",
		"verifier_verdict", "token_cost", "started_at", "finished_at", "_links")
	if reported["root_cause_status"] != "PROVEN" || reported["verifier_verdict"] != "confirmed" {
		t.Errorf("verdict polia z E-07 joinu: %v", reported)
	}
	links, _ := reported["_links"].(map[string]any)
	ctWantKeys(t, "investigation links", links, "self", "report")
	if links["report"] != "/api/v1/investigations/"+ctInvID(2)+"/report" {
		t.Errorf("_links.report = %v", links["report"])
	}

	// queued bez verdiktu a bez finished_at: polia sa vynechajú (nie null).
	queued := ctItem(t, env, 3)
	if queued["id"] != ctInvID(0) {
		t.Fatalf("id = %v, want %s", queued["id"], ctInvID(0))
	}
	ctWantKeys(t, "queued item", queued,
		"id", "problem_cluster_id", "state", "attempt", "token_cost", "started_at", "_links")

	// stalled: stall_reason je v odpovedi (retry kontrakt — čitateľ ho MUSÍ
	// prečítať pred retry, §2.7.3b).
	stalled := ctItem(t, env, 0)
	if stalled["stall_reason"] != "budget_exhausted" {
		t.Errorf("stall_reason = %v, want budget_exhausted", stalled["stall_reason"])
	}
}

// TestInvestigationsListFiltersReachSeam — state/verdict/problem_id/since
// (verdict = root_cause_status z E-07 joinu) idú do seamu a zúžia množinu.
func TestInvestigationsListFiltersReachSeam(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)

	for _, c := range []struct {
		query string
		want  []string
	}{
		{"state=reported", []string{ctInvID(2)}},
		{"verdict=PROVEN", []string{ctInvID(2)}},
		{"problem_id=" + ctClusterID(1), []string{ctInvID(3)}},
		{"since=2026-09-09T06:50:00Z", []string{ctInvID(3), ctInvID(2)}},
		{"state=reported&verdict=PROVEN", []string{ctInvID(2)}},
	} {
		env, _ := ctGet200(t, srv, "/api/v1/investigations?"+c.query)
		items := envelopeItems(t, env)
		if len(items) != len(c.want) {
			t.Errorf("?%s: %d položiek, want %d (%v)", c.query, len(items), len(c.want), c.want)
			continue
		}
		for i, id := range c.want {
			if got := items[i].(map[string]any)["id"]; got != id {
				t.Errorf("?%s: položka %d = %v, want %s", c.query, i, got, id)
			}
		}
	}
	q := f.inv.calls[len(f.inv.calls)-1]
	if q.State != "reported" || q.Verdict != "PROVEN" {
		t.Errorf("seam vidí filtre = %+v", q)
	}
}

// TestInvestigationDetailWireShape — D7: stav + hypotézy (E-06) + dôkazy
// (E-05) + náklady + stall_reason; always-non-nil polia, cost blok aj pri nulách.
func TestInvestigationDetailWireShape(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	rec := do(t, srv, http.MethodGet, "/api/v1/investigations/"+ctInvID(2))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// agent_model/verifier_model sú v fixture prázdne → vynechané (omitempty).
	ctWantKeys(t, "investigation detail", body,
		"id", "problem_cluster_id", "state", "attempt",
		"started_at", "finished_at", "cost", "hypotheses", "evidence", "_links")
	ctWantKeys(t, "cost", body["cost"].(map[string]any), "token_cost")

	hyps, _ := body["hypotheses"].([]any)
	if len(hyps) != 2 {
		t.Fatalf("hypotheses = %v, want 2", body["hypotheses"])
	}
	h0, _ := hyps[0].(map[string]any)
	ctWantKeys(t, "hypothesis", h0, "id", "ord", "text", "status", "evidence_ids", "reason")
	if ids, _ := h0["evidence_ids"].([]any); len(ids) != 1 {
		t.Errorf("evidence_ids = %v, want 1 položka", h0["evidence_ids"])
	}
	h1, _ := hyps[1].(map[string]any)
	if ids, ok := h1["evidence_ids"].([]any); !ok || len(ids) != 0 {
		t.Errorf("nil evidence_ids musí ísť na [] (null-leak zakázaný): %v", h1["evidence_ids"])
	}

	evs, _ := body["evidence"].([]any)
	if len(evs) != 1 {
		t.Fatalf("evidence = %v, want 1", body["evidence"])
	}
	e0, _ := evs[0].(map[string]any)
	ctWantKeys(t, "evidence", e0, "id", "tool", "query", "ts", "result_hash", "raw_result")
	if e0["ts"] != "2026-09-09T06:52:00Z" {
		t.Errorf("evidence ts = %v, want RFC 3339 UTC", e0["ts"])
	}
	ctWantStrongETag(t, rec)

	// investigácia bez hypotéz/dôkazov: [] (konzument iteruje bez null-checku).
	rec2 := do(t, srv, http.MethodGet, "/api/v1/investigations/"+ctInvID(0))
	var body2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"hypotheses", "evidence"} {
		if arr, ok := body2[k].([]any); !ok || len(arr) != 0 {
			t.Errorf("%s = %v, want []", k, body2[k])
		}
	}
	ctWantKeys(t, "cost bez nákladov", body2["cost"].(map[string]any), "token_cost")
}

// TestInvestigationDetailDataLimitedWireShape — AK-2 (requirement)
// data_limited je aditívne omitempty pole — false sa NEEMITUJE (absencia =
// false; cite-only locked C2: flag sa NIKDY neinferuje z prítomnosti
// sources), true sa objaví na detaile AJ v list riadku (obe strany čítajú
// tú istú InvestigationRow).
func TestInvestigationDetailDataLimitedWireShape(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	target := "/api/v1/investigations/" + ctInvID(2)

	// false cesta: kľúč sa nesmie objaviť (absencia = false).
	rec := do(t, srv, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "data_limited") {
		t.Errorf("DataLimited=false → kľúč sa nesmie emitovať: %s", rec.Body.String())
	}

	// true cesta: fixture riadok nesie flag (detail číta byID, list rows).
	mutateInv(f, ctInvID(2), func(r *InvestigationRow) { r.DataLimited = true })
	for i := range f.inv.rows {
		if f.inv.rows[i].ID == ctInvID(2) {
			f.inv.rows[i].DataLimited = true
		}
	}

	rec = do(t, srv, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"data_limited":true`) {
		t.Errorf("detail musí niesť data_limited:true: %s", rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// Rozdiel oproti wire shape bez flagu = PRÁVE kľúč data_limited (aditívne).
	ctWantKeys(t, "investigation detail s data_limited", body,
		"id", "problem_cluster_id", "state", "attempt", "data_limited",
		"started_at", "finished_at", "cost", "hypotheses", "evidence", "_links")

	env, _ := ctGet200(t, srv, "/api/v1/investigations")
	item := ctItem(t, env, 1) // id DESC → ctInvID(2)
	if item["id"] != ctInvID(2) {
		t.Fatalf("položka[1].id = %v, want %s", item["id"], ctInvID(2))
	}
	if item["data_limited"] != true {
		t.Errorf("list riadok musí niesť data_limited=true: %v", item)
	}
}

// TestInvestigationDetailETagIsStateHash — D13: validátor kŕmi stavová
// hashlica (state, attempt, finished_at, stall_reason, token_cost). Prírastok
// dôkazu nie je zmena stavu — poller musí dostať 304; zmena ktoréhokoľvek
// poľa hashlice ETag MUSÍ zmeniť.
func TestInvestigationDetailETagIsStateHash(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	target := "/api/v1/investigations/" + ctInvID(2)
	before := ctWantStrongETag(t, do(t, srv, http.MethodGet, target))

	f.inv.evs[ctInvID(2)] = append(f.inv.evs[ctInvID(2)], EvidenceRow{
		ID: ctEvidenceID(9), Tool: "loki", Ts: at(1), ResultHash: "sha256:def"})
	if after := ctWantStrongETag(t, do(t, srv, http.MethodGet, target)); after != before {
		t.Errorf("prírastok dôkazu nesmie zmeniť ETag (304 je pre poller zadarmo, §2.7.3b): %q → %q", before, after)
	}

	for name, mutate := range map[string]func(){
		"state":        func() { mutateInv(f, ctInvID(2), func(r *InvestigationRow) { r.State = "verifying" }) },
		"attempt":      func() { mutateInv(f, ctInvID(2), func(r *InvestigationRow) { r.Attempt++ }) },
		"finished_at":  func() { mutateInv(f, ctInvID(2), func(r *InvestigationRow) { r.FinishedAt = at(5) }) },
		"stall_reason": func() { mutateInv(f, ctInvID(2), func(r *InvestigationRow) { r.StallReason = "tool_timeout" }) },
		"token_cost":   func() { mutateInv(f, ctInvID(2), func(r *InvestigationRow) { r.TokenCost += 7 }) },
	} {
		mutate()
		if after := ctWantStrongETag(t, do(t, srv, http.MethodGet, target)); after == before {
			t.Errorf("zmena %s musí zmeniť ETag detailu (je súčasťou state hashlice)", name)
		}
		before = ctETagOf(t, srv, target)
	}
}

// mutateInv — zmena riadku v fake (mapa sa zdieľa so serverom).
func mutateInv(f *ctFixture, id string, fn func(*InvestigationRow)) {
	r := f.inv.byID[id]
	fn(&r)
	f.inv.byID[id] = r
}

// ctETagOf — aktuálny ETag odpovede (pomôcka pre reťazenie mutácií v teste).
func ctETagOf(t *testing.T, srv *Server, target string) string {
	t.Helper()
	return ctWantStrongETag(t, do(t, srv, http.MethodGet, target))
}

// TestInvestigationDetailUnknownIs404 — neznáme (kanonické) id = 404 RFC 9457
// bez ETagu: neexistujúca reprezentácia nemá žiadny validátor.
func TestInvestigationDetailUnknownIs404(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	rec := do(t, srv, http.MethodGet, "/api/v1/investigations/"+ctUUID(999))
	ctWantProblem(t, rec, http.StatusNotFound, "")
	if rec.Header().Get(etagHeaderName) != "" {
		t.Error("404 nesmie niesť ETag")
	}
}

// TestInvestigationReportContentNegotiation — D8: Accept rozhoduje formát,
// JSON je defaulta (štruktúrovaný konzument), markdown si človek vyberá
// explicitne; iná hodnota = 406 s menovanými platnými hodnotami.
func TestInvestigationReportContentNegotiation(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	target := "/api/v1/investigations/" + ctInvID(2) + "/report"
	const markdown = "# záver\n\npríčina: preťaženie"

	cases := []struct {
		accept    string
		wantCT    string
		wantIsMD  bool
		sendField bool
	}{
		{accept: "", wantCT: "application/json"},
		{accept: "*/*", wantCT: "application/json"},
		{accept: "application/json", wantCT: "application/json"},
		{accept: "application/*", wantCT: "application/json"},
		{accept: "text/markdown", wantCT: "text/markdown", wantIsMD: true},
		{accept: "text/*", wantCT: "text/markdown", wantIsMD: true},
		{accept: "text/markdown, application/json", wantCT: "application/json"},
		{accept: "application/json;q=0.9, text/markdown", wantCT: "application/json"},
		{accept: "TEXT/MARKDOWN", wantCT: "text/markdown", wantIsMD: true},
	}
	for _, c := range cases {
		hdr := map[string]string{}
		if c.accept != "" {
			hdr["Accept"] = c.accept
		}
		rec := ctDo(t, srv, http.MethodGet, target, hdr)
		if rec.Code != http.StatusOK {
			t.Fatalf("Accept %q → %d (%s)", c.accept, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != c.wantCT {
			t.Errorf("Accept %q: Content-Type = %q, want %q", c.accept, got, c.wantCT)
		}
		if c.wantIsMD {
			if rec.Body.String() != markdown {
				t.Errorf("Accept %q: markdown telo = %q, want verbatim E-07 markdown", c.accept, rec.Body.String())
			}
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("Accept %q: JSON flavor nedekóduje: %v", c.accept, err)
		}
		ctWantKeys(t, "report json", body,
			"id", "investigation_id", "root_cause_status", "confidence",
			"verifier_verdict", "quorum_degraded", "document", "created_at", "_links")
		if body["id"] != ctReportID(0) || body["investigation_id"] != ctInvID(2) {
			t.Errorf("report identifikácia: %v", body)
		}
		if strings.Contains(rec.Body.String(), `"markdown"`) {
			t.Errorf("json flavor nesmie duplikovať markdown (druhý zdroj pravdy): %s", rec.Body.String())
		}
		if links, _ := body["_links"].(map[string]any); links["self"] != target {
			t.Errorf("_links.self = %v, want %s", body["_links"], target)
		}
	}

	for _, accept := range []string{"text/plain", "application/xml", "image/png", "text/csv, application/pdf"} {
		rec := ctDo(t, srv, http.MethodGet, target, map[string]string{"Accept": accept})
		doc := ctWantProblem(t, rec, http.StatusNotAcceptable, "Accept")
		if want := "application/json or text/markdown"; !strings.Contains(doc.Errors[0].Hint, want) {
			t.Errorf("Accept %q: hint = %q, want %q", accept, doc.Errors[0].Hint, want)
		}
	}
}

// TestInvestigationReportAbsentIs409WithPollHint — 409 pre existujúcu
// investigáciu bez reportu (404 je pre neznámu investigáciu); detail menuje
// poll cestu a stav (§2.7.3b).
func TestInvestigationReportAbsentIs409WithPollHint(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	target := "/api/v1/investigations/" + ctInvID(0) + "/report"
	rec := do(t, srv, http.MethodGet, target)
	doc := ctWantProblem(t, rec, http.StatusConflict, "")
	if !strings.Contains(doc.Detail, investigationSelfLink(ctInvID(0))) {
		t.Errorf("detail = %q, want poll odkaz na detail investigácie", doc.Detail)
	}
	if !strings.Contains(doc.Detail, "queued") {
		t.Errorf("detail = %q, want aktuálny stav investigácie", doc.Detail)
	}
	if rec.Header().Get(etagHeaderName) != "" {
		t.Error("409 nesmie niesť ETag")
	}
}

// TestInvestigationReportUnknownInvestigationIs404 — neznáme id = 404,
// nie 409 („ešte nie je" predpokladá, že investigácia existuje).
func TestInvestigationReportUnknownInvestigationIs404(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	rec := do(t, srv, http.MethodGet, "/api/v1/investigations/"+ctUUID(999)+"/report")
	ctWantProblem(t, rec, http.StatusNotFound, "")
}

// TestInvestigationReportBadIDBeatsBadAccept — poradie rozhodnutí je
// kontrakt: 400 (cestový parameter) vyhráva nad 406 (Accept).
func TestInvestigationReportBadIDBeatsBadAccept(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	rec := ctDo(t, srv, http.MethodGet,
		"/api/v1/investigations/"+toUpperUUID(ctUUID(1))+"/report",
		map[string]string{"Accept": "text/plain"})
	ctWantProblem(t, rec, http.StatusBadRequest, "id")
}

// TestInvestigationReportETagSharedByBothFlavors — ETag je validátor E-07
// obsahu, nie formátu: oba flavery ho nesú rovnaký a 304 platí pre oba.
func TestInvestigationReportETagSharedByBothFlavors(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	target := "/api/v1/investigations/" + ctInvID(2) + "/report"
	jsonETag := ctWantStrongETag(t, do(t, srv, http.MethodGet, target))
	mdRec := ctDo(t, srv, http.MethodGet, target, map[string]string{"Accept": "text/markdown"})
	if got := ctWantStrongETag(t, mdRec); got != jsonETag {
		t.Errorf("markdown flavor má iný ETag (%q) než json flavor (%q) — validátor viaže obsah", got, jsonETag)
	}
	ctWant304(t, srv, target, jsonETag, jsonETag)
	rec := ctDo(t, srv, http.MethodGet, target, map[string]string{"Accept": "text/markdown", "If-None-Match": jsonETag})
	if rec.Code != http.StatusNotModified {
		t.Errorf("markdown flavor: 304 = %d, want 304", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("markdown flavor: 304 telo = %q, want prázdne", rec.Body.String())
	}
}

// TestInvestigationReportETagTracksReportContent — report je po zápise
// nemenný, ale PREPÍSANIE reportu (oprava) musí zmeniť validátor.
func TestInvestigationReportETagTracksReportContent(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	target := "/api/v1/investigations/" + ctInvID(2) + "/report"
	before := ctWantStrongETag(t, do(t, srv, http.MethodGet, target))

	rep := f.inv.reps[ctInvID(2)]
	rep.Markdown = "# záver po oprave"
	f.inv.reps[ctInvID(2)] = rep
	if after := ctWantStrongETag(t, do(t, srv, http.MethodGet, target)); after == before {
		t.Error("zmena obsahu reportu MUSÍ zmeniť ETag")
	}
}

// TestInvestigationReportDocumentDataLimitedPassthrough — AK-2
// report endpoint doručuje document verbatim — data_limited aj
// data_limited_sources idú na drôt bez akejkoľvek DTO zmeny (reportDTO
// document je json.RawMessage); legacy tvar (sources bez flagu — v1.0
// cite-only, ktorý v1.1 generátor už negeneruje) API prenesie bez
// dotvorenia flagu (tolerancia starých uložených dokumentov).
func TestInvestigationReportDocumentDataLimitedPassthrough(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	target := "/api/v1/investigations/" + ctInvID(2) + "/report"

	rep := f.inv.reps[ctInvID(2)]
	rep.Document = json.RawMessage(`{"data_limited":true,"data_limited_sources":[{"name":"k8s_read","provenance":"attempt"}]}`)
	f.inv.reps[ctInvID(2)] = rep

	rec := do(t, srv, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"data_limited":true`) ||
		!strings.Contains(body, `"data_limited_sources"`) {
		t.Errorf("document musí ísť verbatim (flag + sources): %s", body)
	}

	// legacy tvar: sources bez flagu — API nesmie inferovať flag (v1.1
	// generátor tento tvar negeneruje; tolerancia starých dokumentov).
	rep.Document = json.RawMessage(`{"data_limited_sources":[{"name":"k8s_read","provenance":"heuristic"}]}`)
	f.inv.reps[ctInvID(2)] = rep
	rec = do(t, srv, http.MethodGet, target)
	if body := rec.Body.String(); !strings.Contains(body, `"data_limited_sources"`) {
		t.Errorf("sources musia prejsť verbatim: %s", body)
	} else if strings.Contains(body, `"data_limited":`) {
		t.Errorf("legacy dokument: API nesmie dotvoriť flag (absencia = false): %s", body)
	}
}

// toUpperUUID — nekanonický (uppercase) tvar UUID pre validačné testy.
func toUpperUUID(s string) string {
	out := []byte(s)
	for i, c := range out {
		if c >= 'a' && c <= 'f' {
			out[i] = c - ('a' - 'A')
		}
	}
	return string(out)
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
