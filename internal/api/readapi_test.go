// Unit testy S2 (requirement): fp helpers, kľúčová pozícia, DTO
// transformácie, obálka, stats agregácia a fake-seam kontrakty.
//
// Pitfally v koreni testov:
//   - pitfall note: nulová cesta (prázdny filter, nil kurzor, nulový report)
//     je testovaný PRVÝ cesta, nie variant;
//   - pitfall note: at(m) násobí raz — Duration(m) * time.Minute
//   - pitfall note: jsonb „null" dekoduje na bajty 'null', nie nil —
//     decodeAnchors testuje obe podoby prázdnoty;
//   - pitfall note: žiadny time.Now v testovanom kóde — čas chodí cez
//     parametre (statsInput, ProblemListQuery.Now), test injektuje testT0.
package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// testT0 — injektovaný „teraz" všetkých readapi testov (UTC, fix).
var testT0 = time.Date(2026, 9, 9, 7, 0, 0, 0, time.UTC)

// at — minútový offset od testT0. Raz násobené (pitfall note).
func at(min int) time.Time { return testT0.Add(time.Duration(min) * time.Minute) }

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("testový čas %q sa nedá parse-núť: %v", s, err)
	}
	return v
}

// ---- kľúčová pozícia -------------------------------------------------------

func TestKeysetPositionRoundtrip(t *testing.T) {
	ts := mustTime(t, "2026-09-08T23:59:59.123456789Z")
	id := "01931f0a-4d2e-7000-8000-00000000000a"

	last := encodeKeysetPosition(ts, id)
	gotTs, gotID, err := decodeKeysetPosition(last)
	if err != nil {
		t.Fatalf("roundtrip zlyhal: %v", err)
	}
	if !gotTs.Equal(ts) || gotID != id {
		t.Errorf("roundtrip = (%v,%q), want (%v,%q)", gotTs, gotID, ts, id)
	}

	// id-only forma (investigations).
	last = encodeKeysetPosition(time.Time{}, id)
	if strings.Contains(last, cursorPositionSep) {
		t.Errorf("id-only pozícia nesmie niesť oddeľovač: %q", last)
	}
	gotTs, gotID, err = decodeKeysetPosition(last)
	if err != nil || !gotTs.IsZero() || gotID != id {
		t.Errorf("id-only roundtrip = (%v,%q,%v)", gotTs, gotID, err)
	}
}

func TestKeysetPositionRejectsCorruptForms(t *testing.T) {
	for _, last := range []string{
		"",                      // prázdny = nie je to pozícia (prázdny kurzor rieši decodeCursor skôr)
		"|01931f0a-dead",        // ts časť prázdna
		"not-a-time|01931f0a",   // ts nefunguje
		"2026-09-08T00:00:00Z|", // id časť prázdna
	} {
		if _, _, err := decodeKeysetPosition(last); err == nil {
			t.Errorf("poškodená pozícia %q musí vrátiť chybu", last)
		}
	}
	// Offset zápis sa parse-ne a hodnota sedí (kanonizáciu driftu rieši fp,
	// tu len prísnosť parsera).
	ts, id, err := decodeKeysetPosition("2026-09-08T02:00:00+02:00|abc")
	if err != nil || !ts.Equal(mustTime(t, "2026-09-08T00:00:00Z")) || id != "abc" {
		t.Errorf("offset tvar: (%v,%q,%v)", ts, id, err)
	}
}

// ---- limit ------------------------------------------------------------------

func TestParseReadLimit(t *testing.T) {
	cases := []struct {
		raw   string
		want  int
		isErr bool
	}{
		{"", defaultReadLimit, false},
		{"   ", defaultReadLimit, false},
		{"1", 1, false},
		{" 7 ", 7, false},
		{"200", maxReadLimit, false},
		{"0", 0, true},
		{"201", 0, true},
		{"-3", 0, true},
		{"abc", 0, true},
	}
	for _, tc := range cases {
		got, err := parseReadLimit(tc.raw)
		if tc.isErr {
			if err == nil {
				t.Errorf("parseReadLimit(%q) = %d, want chyba", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("parseReadLimit(%q) = (%d,%v), want %d", tc.raw, got, err, tc.want)
		}
	}
}

// ---- fp helpers ---------------------------------------------------------------

func TestAnomaliesCursorFPCanonicalContract(t *testing.T) {
	sortDef, err := ParseSort(defaultAnomalySort, sortableAnomalyFields)
	if err != nil {
		t.Fatalf("default sort musti prejsť vlastným whitelistom: %v", err)
	}
	// Kanonický reťazec je PINNED: zmena formátu = zmena kontraktu
	// (shortory minulých odpovedí prestanú platiť — zámerné, ale vedomé).
	const want = "flow=|level=|since=|until=|sort=-ts"
	fp1 := anomaliesCursorFP("", "", time.Time{}, time.Time{}, sortDef)
	fp2 := anomaliesCursorFP("", "", time.Time{}, time.Time{}, sortDef)
	if fp1 != want {
		t.Errorf("prázdny filter = %q, want %q", fp1, want)
	}
	if fp1 != fp2 {
		t.Error("fp musí byť stabilný volanie od volania")
	}
}

func TestCursorFPFoldEquivalencesAndDistinctness(t *testing.T) {
	sortDef, err := ParseSort(defaultAnomalySort, sortableAnomalyFields)
	if err != nil {
		t.Fatal(err)
	}
	sortDesc, err := ParseSort("-ts", sortableAnomalyFields)
	if err != nil {
		t.Fatal(err)
	}
	if sortDef != sortDesc {
		t.Fatal("očakávame -ts defaultu")
	}
	pDef, err := ParseSort(defaultProblemSort, sortableProblemFields)
	if err != nil {
		t.Fatalf("problem default musí prejsť whitelistom: %v", err)
	}

	sinceZ := mustTime(t, "2026-09-01T00:00:00Z")
	sinceOffset := mustTime(t, "2026-09-01T02:00:00+02:00") // ten istý okamih

	t.Run("anomalies", func(t *testing.T) {
		base := anomaliesCursorFP("prometheus", "high", sinceZ, time.Time{}, sortDef)
		if got := anomaliesCursorFP("Prometheus", "high", sinceZ, time.Time{}, sortDef); got != base {
			t.Errorf("flow je EqualFold filter — veľkosť písmen NESMIE zmeniť fp: %q", got)
		}
		if got := anomaliesCursorFP(" prometheus ", "high", sinceZ, time.Time{}, sortDef); got != base {
			t.Errorf("trim je súčasť kanonizácie: %q", got)
		}
		if got := anomaliesCursorFP("prometheus", "high", sinceOffset, time.Time{}, sortDef); got != base {
			t.Errorf("ten istý okamih iným zápisom = ten istý fp: %q", got)
		}
		if got := anomaliesCursorFP("prometheus", "HIGH", sinceZ, time.Time{}, sortDef); got == base {
			t.Error(`level sa filtruje presne — „HIGH" je INÁ množina a fp to musí niesť`)
		}
		for _, v := range []struct{ name, fp string }{
			{"flow", anomaliesCursorFP("loki", "high", sinceZ, time.Time{}, sortDef)},
			{"level", anomaliesCursorFP("prometheus", "low", sinceZ, time.Time{}, sortDef)},
			{"since", anomaliesCursorFP("prometheus", "high", at(60), time.Time{}, sortDef)},
			{"until", anomaliesCursorFP("prometheus", "high", sinceZ, at(120), sortDef)},
			{"sort", anomaliesCursorFP("prometheus", "high", sinceZ, time.Time{}, SortParam{Field: "ts"})},
		} {
			if v.fp == base {
				t.Errorf("zmena filtra %s musí zmeniť fp", v.name)
			}
		}
	})

	t.Run("problems", func(t *testing.T) {
		pIn := problemsCursorFPInput{State: "active", Flow: "prometheus", Band: "P2", Since: sinceZ, Sort: pDef}
		base := problemsCursorFP(pIn)
		mut := func(f func(in *problemsCursorFPInput)) string {
			in := pIn
			f(&in)
			return problemsCursorFP(in)
		}
		if got := mut(func(in *problemsCursorFPInput) { in.Flow = "PROMETHEUS" }); got != base {
			t.Error("flow filter je case-insensitive aj v problems fp")
		}
		if got := mut(func(in *problemsCursorFPInput) { in.State = "stale" }); got == base {
			t.Error("state mení množinu — musí meniť fp")
		}
		if got := mut(func(in *problemsCursorFPInput) { in.Band = "P1" }); got == base {
			t.Error("band mení množinu — musí meniť fp")
		}
		if got := mut(func(in *problemsCursorFPInput) { in.EntityHost = "host-a" }); got == base {
			t.Error("entity_host mení množinu — musí meniť fp")
		}
		if got := mut(func(in *problemsCursorFPInput) { in.EntityIP = "10.0.0.1" }); got == base {
			t.Error("entity_ip mení množinu — musí meniť fp")
		}
		asc := pDef
		asc.Desc = false
		if got := mut(func(in *problemsCursorFPInput) { in.Sort = asc }); got == base {
			t.Error("smer zoradenia mení kľúčovú pozíciu — musí meniť fp")
		}
	})

	t.Run("investigations", func(t *testing.T) {
		base := investigationsCursorFP("reported", "PROVEN", "01931f0a-4d2e-7000-8000-00000000000a", sinceZ)
		if !strings.HasSuffix(base, "|sort=-id") {
			t.Errorf("fixné sort musí byť v fp: %q", base)
		}
		if got := investigationsCursorFP("reported", "PROVEN",
			"01931F0A-4D2E-7000-8000-00000000000A", sinceZ); got != base {
			t.Error("UUID sa kanonizuje lowercase — veľkosť písmen nesmie meniť fp")
		}
		if got := investigationsCursorFP("reported", "UNRESOLVED",
			"01931f0a-4d2e-7000-8000-00000000000a", sinceZ); got == base {
			t.Error("verdict mení množinu — musí meniť fp")
		}
	})

	t.Run("acknowledgements", func(t *testing.T) {
		base := acknowledgementsCursorFP("flow", sinceZ)
		if !strings.Contains(base, "sort="+defaultAcknowledgementSort) {
			t.Errorf("fixné sort expires_at ASC musí byť v fp: %q", base)
		}
		if got := acknowledgementsCursorFP("problem", sinceZ); got == base {
			t.Error("kind mení množinu")
		}
		if got := acknowledgementsCursorFP("flow", sinceOffset); got != base {
			t.Error("ten istý okamih iným zápisom = ten istý fp")
		}
	})

	t.Run("occurrences", func(t *testing.T) {
		if occurrencesCursorFP("fp-a") == occurrencesCursorFP("fp-b") {
			t.Error("fingerprint je scope kurzora — cursory z iného problému sa MUSIA odmietnuť")
		}
		if occurrencesCursorFP(" fp-a ") != occurrencesCursorFP("fp-a") {
			t.Error("trim patrí aj do cesty-parametra")
		}
	})
}

func TestAllDefaultSortsPassTheirWhitelists(t *testing.T) {
	cases := []struct {
		def  string
		list []string
	}{{defaultAnomalySort, sortableAnomalyFields},
		{defaultProblemSort, sortableProblemFields},
		{defaultInvestigationSort, sortableInvestigationFields},
		{defaultAcknowledgementSort, sortableAcknowledgementFields},
	}
	for _, tc := range cases {
		sp, err := ParseSort(tc.def, tc.list)
		if err != nil {
			t.Errorf("defaulta %q: %v", tc.def, err)
			continue
		}
		if sp.Canonical() != tc.def {
			t.Errorf("defaulta %q sa nekanonizuje na seba: %q", tc.def, sp.Canonical())
		}
	}
}

func TestValidProblemBandAndAcknowledgementKind(t *testing.T) {
	for _, b := range []string{"P1", "P2", "P3", "P4"} {
		if !validProblemBand(b) {
			t.Errorf("band %q musí platiť", b)
		}
	}
	for _, b := range []string{"", "P0", "p1", "P5"} {
		if validProblemBand(b) {
			t.Errorf("band %q platiť nesmie", b)
		}
	}
	for _, k := range []string{"flow", "problem"} {
		if !validAcknowledgementKind(k) {
			t.Errorf("kind %q musí platiť", k)
		}
	}
	if validAcknowledgementKind("flow; drop table") {
		t.Error("voľný text kind platiť nesmie")
	}
}

// ---- DTO transformácie ---------------------------------------------------------

func TestDecodeAnchorsEmptyAndErrorForms(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, []byte(""), []byte("null"), []byte(" null ")} {
		as, err := decodeAnchors(raw)
		if err != nil || len(as) != 0 || as == nil {
			t.Errorf("prázdna podoba %q: (%v,%v), want prázdny non-nil rez", raw, as, err)
		}
	}
	if _, err := decodeAnchors(json.RawMessage(`{"type":"host"`)); err == nil {
		t.Error("poškodená jsonb musí byť chyba, nie tichá prázdnota")
	}
	as, err := decodeAnchors(json.RawMessage(`[{"type":"host","value":"h1"},{"type":"ip","value":"10.0.0.1"}]`))
	if err != nil || len(as) != 2 || as[0].Type != "host" || as[1].Value != "10.0.0.1" {
		t.Errorf("platné anchory: (%v,%v)", as, err)
	}
}

func TestToProblemDTOWireShape(t *testing.T) {
	row := ProblemRow{
		ID: "p-1", Fingerprint: "fp-1", State: "active", Severity: "high",
		FirstSeen: testT0, LastSeen: at(30), RecurrenceCount: 4,
		Anchors:       json.RawMessage(`[{"type":"host","value":"node-a"}]`),
		PriorityScore: ptr(0.42), LastChange: at(60),
	}
	dto, err := toProblemDTO(row)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(dto)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "fingerprint", "state", "first_seen", "last_seen",
		"recurrence_count", "priority_score", "anchors", "_links"} {
		if _, ok := m[key]; !ok {
			t.Errorf("chýba kľúč %q: %s", key, b)
		}
	}
	if m["first_seen"] != "2026-09-09T07:00:00Z" {
		t.Errorf("first_seen = %v, want RFC3339 UTC", m["first_seen"])
	}
	anchors, _ := m["anchors"].([]any)
	if len(anchors) != 1 {
		t.Fatalf("anchors = %v", m["anchors"])
	}
	a0, _ := anchors[0].(map[string]any)
	if a0["type"] != "host" || a0["value"] != "node-a" {
		t.Errorf("anchor snake_case: %v", a0)
	}

	// Nulový riadok: anchors → [] (nie null), priority_score → null, times "".
	zero, err := toProblemDTO(ProblemRow{ID: "p-2"})
	if err != nil {
		t.Fatal(err)
	}
	if zero.Anchors == nil || len(zero.Anchors) != 0 {
		t.Errorf("prázdne anchors musia byť []: %#v", zero.Anchors)
	}
	bz, _ := json.Marshal(zero)
	if !strings.Contains(string(bz), `"anchors":[]`) || !strings.Contains(string(bz), `"priority_score":null`) {
		t.Errorf("wire nulového riadku: %s", bz)
	}
	if zero.FirstSeen != "" || zero.LastChange != "" {
		t.Errorf("nulový čas sa nesmie líšiť ako reťazec nuly: %q %q", zero.FirstSeen, zero.LastChange)
	}
}

func TestToAnomalyDetailProblemLinkDerivedFromFingerprint(t *testing.T) {
	row := AnomalyRow{ID: "a-1", Ts: testT0, Flow: "loki_app_logs", Fingerprint: "fp-1",
		Level: "high", Raw: json.RawMessage(`{"line":"x"}`)}

	withLink := toAnomalyDetailDTO(row, "p-9")
	if withLink.ProblemID != "p-9" || withLink.Links.Problem != "/api/v1/problems/p-9" {
		t.Errorf("odvodený problém musí mať id aj odkaz: %+v", withLink)
	}
	if string(withLink.Raw) != `{"line":"x"}` {
		t.Errorf("raw musí ísť verbatim: %s", withLink.Raw)
	}

	without := toAnomalyDetailDTO(row, "")
	if without.ProblemID != "" || without.Links.Problem != "" {
		t.Errorf("bez problému sa pole aj odkaz vynechajú: %+v", without)
	}
	b, _ := json.Marshal(without)
	if strings.Contains(string(b), `"problem"`) || strings.Contains(string(b), `"problem_id"`) {
		t.Errorf("null-priechod odkazu musí byť vynechané pole: %s", b)
	}
}

func TestToInvestigationDetailDTOZeroRowsAreEmptyArrays(t *testing.T) {
	dto := toInvestigationDetailDTO(InvestigationRow{ID: "i-1", ProblemClusterID: "c-1",
		State: "investigating", Attempt: 1}, nil, nil)
	b, err := json.Marshal(dto)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"hypotheses", "evidence"} {
		arr, ok := m[key].([]any)
		if !ok || len(arr) != 0 {
			t.Errorf("%s musí byť always-non-nil []: %v", key, m[key])
		}
	}
	links, _ := m["_links"].(map[string]any)
	if links["self"] != "/api/v1/investigations/i-1" || links["report"] != "/api/v1/investigations/i-1/report" {
		t.Errorf("detail musí niesť self aj report odkaz: %v", links)
	}
	if m["cost"] == nil {
		t.Error("cost blok musí existovať aj pri nulových nákladoch (D7)")
	}

	// Hypotézy s nil evidence_ids → [] (nie null).
	dto2 := toInvestigationDetailDTO(InvestigationRow{ID: "i-2", State: "reported"},
		[]HypothesisRow{{ID: "h-1", Ord: 1, Text: "X", Status: "PROVEN", EvidenceIDs: nil}}, nil)
	if dto2.Hypotheses[0].EvidenceIDs == nil {
		t.Error("nil evidence_ids musí skončiť ako []")
	}
}

// TestToProblemDetailDTOComposition — D4 wire shape: embedded problem fields
// inline, clusters always-non-nil, members nil→[], last_occurrences mapované.
func TestToProblemDetailDTOComposition(t *testing.T) {
	base, err := toProblemDTO(ProblemRow{ID: "p-1", Fingerprint: "fp-1", State: "active",
		FirstSeen: testT0, LastSeen: at(30)})
	if err != nil {
		t.Fatal(err)
	}
	cl, err := toClusterDTO(ClusterRow{ID: "c-1", Category: "network",
		SharedAnchors: json.RawMessage(`[{"type":"ip","value":"10.0.0.1"}]`)}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cl.MemberProblemIDs == nil {
		t.Error("member IDs nil → [] (null-leak zakázaný)")
	}
	detail := toProblemDetailDTO(base, []clusterDTO{cl},
		[]AnomalyRow{{ID: "a-1", Ts: at(30), Fingerprint: "fp-1"}})

	b, _ := json.Marshal(detail)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["id"] != "p-1" || m["fingerprint"] != "fp-1" {
		t.Errorf("embedded problemDTO sa musí serializovať inline: %s", b)
	}
	clusters, _ := m["clusters"].([]any)
	if len(clusters) != 1 {
		t.Fatalf("clusters: %v", m["clusters"])
	}
	c0, _ := clusters[0].(map[string]any)
	if c0["id"] != "c-1" || c0["member_count"].(float64) != 2 {
		t.Errorf("cluster blok: %v", c0)
	}
	if arr, ok := c0["member_problem_ids"].([]any); !ok || len(arr) != 0 {
		t.Errorf("member_problem_ids always-non-nil: %v", c0["member_problem_ids"])
	}
	occs, _ := m["last_occurrences"].([]any)
	if len(occs) != 1 {
		t.Fatalf("last_occurrences: %s", b)
	}
	o0, _ := occs[0].(map[string]any)
	if o0["id"] != "a-1" || o0["ts"] != "2026-09-09T07:30:00Z" {
		t.Errorf("occurrence item: %v", o0)
	}

	// Prázdna zmes: obe polia [].
	bEmpty, _ := json.Marshal(toProblemDetailDTO(base, nil, nil))
	if !strings.Contains(string(bEmpty), `"clusters":[]`) ||
		!strings.Contains(string(bEmpty), `"last_occurrences":[]`) {
		t.Errorf("prázdne D4 polia musia byť []: %s", bEmpty)
	}
}

// TestToInvestigationDTOListRow — D6 list row: verdict fields omitempty,
// always-present token_cost, self+report links.
func TestToInvestigationDTOListRow(t *testing.T) {
	row := InvestigationRow{ID: "i-1", ProblemClusterID: "c-1", State: "reported",
		Attempt: 2, RootCauseStatus: "PROVEN", TokenCost: 1500, StartedAt: testT0}
	dto := toInvestigationDTO(row)
	b, _ := json.Marshal(dto)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["root_cause_status"] != "PROVEN" {
		t.Errorf("verdict z joinu: %s", b)
	}
	if _, ok := m["verifier_verdict"]; ok {
		t.Error("absentný verifier verdict sa vynechá, nie null")
	}
	if _, ok := m["finished_at"]; ok {
		t.Error("nulový finished_at sa vynechá")
	}
	if m["token_cost"].(float64) != 1500 {
		t.Errorf("token_cost: %v", m["token_cost"])
	}
	if links, _ := m["_links"].(map[string]any); links["report"] != "/api/v1/investigations/i-1/report" {
		t.Errorf("links: %v", links)
	}
}

func TestToReportDTOAndAckDTO(t *testing.T) {
	rep := toReportDTO(ReportRow{ID: "r-1", InvestigationID: "i-1",
		RootCauseStatus: "PROVEN", Confidence: ptr(0.9),
		Document: json.RawMessage(`{"claims":2}`), CreatedAt: testT0})
	if rep.Confidence == nil || *rep.Confidence != 0.9 || rep.Links.Self != "/api/v1/investigations/i-1/report" {
		t.Errorf("report DTO: %+v", rep)
	}
	b, _ := json.Marshal(rep)
	if strings.Contains(string(b), `"markdown"`) {
		t.Errorf("json flavor nesmie duplikovať markdown (D8 dva samostatné flavored): %s", b)
	}

	ack := toAckDTO(AckRow{ID: "k-1", Kind: "flow", Target: "prometheus_node_health",
		TTLHours: 24, CreatedBy: "operator-a"})
	if ack.ExpiresAt != "" {
		t.Errorf("nulový expires_at sa vynechá, nie nula reťazec: %q", ack.ExpiresAt)
	}
	ba, _ := json.Marshal(ack)
	if strings.Contains(string(ba), "_links") {
		t.Errorf("ack nemá registrovanú GET na item — žiadny klamlivý _links: %s", ba)
	}
}

// ---- obálka --------------------------------------------------------------------

func TestNewListEnvelopeEmptyItemsAreEmptyArrayNotNull(t *testing.T) {
	b, err := json.Marshal(newListEnvelope[anomalyDTO](nil, 0, nil, "/api/v1/anomalies"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"items":[]`) {
		t.Errorf("items musia byť [] nie null (LLM konvencia §2.7.2): %s", s)
	}
	if !strings.Contains(s, `"next_cursor":null`) || !strings.Contains(s, `"_links":{"self":"/api/v1/anomalies"}`) {
		t.Errorf("bez ďalšej strany: next_cursor null a _links iba self: %s", s)
	}
	if strings.Contains(s, `"next"`) {
		t.Errorf("_links.next sa vynechá bez next kurzora: %s", s)
	}

	next := "signedtok"
	b2, _ := json.Marshal(newListEnvelope([]anomalyDTO{{ID: "a-1"}}, 61, &next, "/api/v1/anomalies?flow=x"))
	s2 := string(b2)
	if !strings.Contains(s2, `"total_estimate":61`) ||
		!strings.Contains(s2, `"_links":{"self":"/api/v1/anomalies?flow=x","next":"signedtok"}`) {
		t.Errorf("s ďalšou stranou musí self niesť filter a next token: %s", s2)
	}
}

func TestProblemOccurrencesLinkShape(t *testing.T) {
	if got := problemOccurrencesLink("p-1", ""); got != "/api/v1/problems/p-1/occurrences" {
		t.Errorf("D5 link: %q", got)
	}
	// review finding F4: query sa musí preniesť — self odkazuje na tú istú filtráciu.
	if got := problemOccurrencesLink("p-1", "?limit=5"); got != "/api/v1/problems/p-1/occurrences?limit=5" {
		t.Errorf("D5 link s query: %q", got)
	}
}

// ---- stats agregácia -------------------------------------------------------------

func TestBuildStatsResponseUnionSortingAndPassRate(t *testing.T) {
	d8 := mustTime(t, "2026-09-08T10:00:00Z")
	in := statsInput{
		From: testT0, To: at(2 * 24 * 60),
		NewProblemsByDay: map[string]int64{"2026-09-08": 3},
		Verdicts: []VerdictDayRow{
			{Day: d8, RootCauseStatus: "PROVEN", VerifierVerdict: "", Reports: 2},
			{Day: d8, RootCauseStatus: "PROVEN", VerifierVerdict: "confirmed", Reports: 1},
			// Offset zápis: deň sa MUSÍ uložiť UTC dlaždici (02:30+02:00 = 00:30Z 09-09).
			{Day: mustTime(t, "2026-09-09T02:30:00+02:00"), RootCauseStatus: "UNRESOLVED", Reports: 4},
		},
		TokenCosts: []TokenCostDayRow{{Day: d8, Investigations: 3, TokenCost: 111}},
		QueueDepth: 7,
		Capacity: CapacityRow{MaxConcurrent: 4, ThroughputPerHour: 12.5,
			ArrivalRatePerHour: 3.25, BacklogETA: at(120)},
	}

	out := buildStatsResponse(in)
	if len(out.Days) != 2 || out.Days[0].Day != "2026-09-08" || out.Days[1].Day != "2026-09-09" {
		t.Fatalf("dni = %v, want zjednotená unia triedená ASC", out.Days)
	}
	d0 := out.Days[0]
	if d0.NewProblems != 3 || d0.TokenCost != 111 || d0.InvestigationsFinished != 3 {
		t.Errorf("deň 09-08: %+v", d0)
	}
	if len(d0.Verdicts) != 2 {
		t.Errorf("verdictové skupiny: %+v", d0.Verdicts)
	}
	if d0.Verifier.ReportsTotal != 3 || d0.Verifier.ReportsVerified != 1 {
		t.Errorf("verifier súčty: %+v", d0.Verifier)
	}
	if d0.Verifier.PassRate != nil {
		t.Errorf("bez PassVerdicts sa pass_rate nesmie tváriť spočítaná: %v", *d0.Verifier.PassRate)
	}
	if out.Queue.Depth != 7 || out.Queue.ConcurrencyLimit != 4 || out.Queue.BacklogETA != "2026-09-09T09:00:00Z" {
		t.Errorf("queue blok: %+v", out.Queue)
	}
	if out.WindowFrom != "2026-09-09T07:00:00Z" {
		t.Errorf("okno: %q..%q", out.WindowFrom, out.WindowTo)
	}

	// S deklarovanými pass hodnotami sa pass-rate spočíta.
	in.PassVerdicts = []string{"confirmed"}
	out = buildStatsResponse(in)
	pr := out.Days[0].Verifier.PassRate
	if pr == nil || *pr < 0.33 || *pr > 0.34 {
		t.Errorf("pass-rate 1/3 = %v", pr)
	}
	pr2 := out.Days[1].Verifier.PassRate
	if pr2 == nil || *pr2 != 0 {
		t.Errorf("deň bez pass hodnôt má pass-rate 0 (verified 0 z 4): %v", pr2)
	}

	// Bez ETA sa backlog_eta vynechá (žiadne falošné ETA).
	in.Capacity.BacklogETA = time.Time{}
	b, _ := json.Marshal(buildStatsResponse(in))
	if strings.Contains(string(b), "backlog_eta") {
		t.Errorf("nulové ETA sa musí vynechať: %s", b)
	}
}

// TestBuildStatsResponseQueueSplit — queue split (CR-135-2)
// QueueSplit vstup sa prejaví v statsQueueDTO (Clusterable/Ghost) a JSON odozve,
// pričom Depth ostáva spätné kompatibilné (súčet sa mu nerovná — Depth je celková
// hĺbka fronty, nie súčet splitu v tomto teste zámerne).
func TestBuildStatsResponseQueueSplit(t *testing.T) {
	in := statsInput{
		From: testT0, To: at(2 * 24 * 60),
		QueueDepth: 7,
		QueueSplit: QueueSplit{Clusterable: 4, Ghost: 3},
		Capacity:   CapacityRow{MaxConcurrent: 4},
	}
	out := buildStatsResponse(in)
	if out.Queue.Depth != 7 {
		t.Errorf("Depth = %d, očakávame 7 (spätná kompatibilita)", out.Queue.Depth)
	}
	if out.Queue.Clusterable != 4 || out.Queue.Ghost != 3 {
		t.Errorf("split = clusterable %d / ghost %d, očakávame 4 / 3", out.Queue.Clusterable, out.Queue.Ghost)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"clusterable":4`) || !strings.Contains(string(b), `"ghost":3`) {
		t.Errorf("JSON split chýba: %s", b)
	}
}

func TestBuildStatsResponseEmptyInput(t *testing.T) {
	b, err := json.Marshal(buildStatsResponse(statsInput{}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"days":[]`) {
		t.Errorf("prázdny vstup = days [], nie null: %s", b)
	}
}

// ---- fake-seam kontrakty (pitfall note nulové cesty) ---------------------------

// fakeAnomalyRead/fakeProblemRead/fakeInvestigationRead/fakeAckRead/fakeStatsRead —
// fakes implementujúce S2 seam rozhrania; compile-time assert dole je to, čo
// viaže fake na kontrakt (pridaná metóda na seam = rozbitý test, nie tichá drift).
type fakeAnomalyRead struct {
	rows    []AnomalyRow
	byID    map[string]AnomalyRow
	occ     map[string][]AnomalyRow
	gotZero []AnomalyListQuery
}

func (f *fakeAnomalyRead) ListAnomalies(_ context.Context, q AnomalyListQuery) ([]AnomalyRow, error) {
	if q.After == nil && q.Limit == 0 {
		f.gotZero = append(f.gotZero, q)
	}
	return f.rows, nil
}

func (f *fakeAnomalyRead) GetAnomaly(_ context.Context, id string) (AnomalyRow, bool, error) {
	r, ok := f.byID[id]
	return r, ok, nil
}

func (f *fakeAnomalyRead) ListOccurrences(_ context.Context, fp string, _ OccurrenceListQuery) ([]AnomalyRow, error) {
	return f.occ[fp], nil
}

type fakeProblemRead struct {
	rows    []ProblemRow
	byID    map[string]ProblemRow
	byFP    map[string]ProblemRow
	clust   map[string][]ClusterRow
	members map[string][]string
}

func (f *fakeProblemRead) ListProblems(_ context.Context, _ ProblemListQuery) ([]ProblemRow, error) {
	return f.rows, nil
}
func (f *fakeProblemRead) GetProblem(_ context.Context, id string) (ProblemRow, bool, error) {
	r, ok := f.byID[id]
	return r, ok, nil
}
func (f *fakeProblemRead) GetProblemByFingerprint(_ context.Context, fp string) (ProblemRow, bool, error) {
	r, ok := f.byFP[fp]
	return r, ok, nil
}
func (f *fakeProblemRead) ClustersForProblem(_ context.Context, id string, _ int) ([]ClusterRow, error) {
	return f.clust[id], nil
}
func (f *fakeProblemRead) ClusterMemberCount(_ context.Context, clusterID string) (int64, error) {
	return int64(len(f.members[clusterID])), nil
}
func (f *fakeProblemRead) ClusterProblemIDs(_ context.Context, clusterID string) ([]string, error) {
	return f.members[clusterID], nil
}

// BandCounts — minimálna implementácia nového seamu: fake nemá
// band mapu, takže klasifikuje len záchrannou váhou severity (critical→P1,
// high→P2, medium→P3, inak P4) nad state='active'. Read-API testy tento seam
// nepoužívajú; GUI KPI testy idú cez ctProblemRead (D1 simulácia s f.bands).
func (f *fakeProblemRead) BandCounts(_ context.Context, _ time.Time) (BandCounts, error) {
	var c BandCounts
	for _, r := range f.rows {
		if r.State != "active" {
			continue
		}
		switch r.Severity {
		case "critical":
			c.P1++
		case "high":
			c.P2++
		case "medium":
			c.P3++
		default:
			c.P4++
		}
		c.Total++
	}
	return c, nil
}

// ChipCounts — minimálna implementácia chip seamu: rovnaká
// záchranná klasifikácia ako BandCounts, aby fake ostal konzistentný; read-API
// testy seam nepoužívajú (GUI chip testy idú cez ui8ChipProvider, ktorý vracia
// čísla count dotazu). Okno ani ⚑ tu nie sú simulované — fake nemá last_seen
// populáciu; prítomnosť metódy je len splnenie interface.
func (f *fakeProblemRead) ChipCounts(_ context.Context, _ time.Time, _ string, _ bool) (ProblemChipCounts, error) {
	b, err := f.BandCounts(context.Background(), time.Time{})
	if err != nil {
		return ProblemChipCounts{}, err
	}
	return ProblemChipCounts{P1: b.P1, P2: b.P2, P3: b.P3, P4: b.P4, Total: b.Total}, nil
}

type fakeInvestigationRead struct {
	byID  map[string]InvestigationRow
	reps  map[string]ReportRow
	gotID string
}

func (f *fakeInvestigationRead) ListInvestigations(_ context.Context, q InvestigationListQuery) ([]InvestigationRow, error) {
	f.gotID = q.AfterID
	return nil, nil
}
func (f *fakeInvestigationRead) GetInvestigation(_ context.Context, id string) (InvestigationRow, bool, error) {
	r, ok := f.byID[id]
	return r, ok, nil
}
func (f *fakeInvestigationRead) ListHypotheses(context.Context, string) ([]HypothesisRow, error) {
	return nil, nil
}
func (f *fakeInvestigationRead) ListEvidence(context.Context, string) ([]EvidenceRow, error) {
	return nil, nil
}
func (f *fakeInvestigationRead) ListInvestigationMemory(context.Context, string) ([]MemoryRow, error) {
	return nil, nil
}
func (f *fakeInvestigationRead) GetReport(_ context.Context, invID string) (ReportRow, bool, error) {
	r, ok := f.reps[invID]
	return r, ok, nil
}

type fakeAckRead struct{ rows []AckRow }

func (f *fakeAckRead) ListAcknowledgements(_ context.Context, _ AcknowledgementListQuery) ([]AckRow, error) {
	return f.rows, nil
}

type fakeStatsRead struct {
	verdicts []VerdictDayRow
	costs    []TokenCostDayRow
	cap      CapacityRow
}

func (f *fakeStatsRead) NewProblemCount(context.Context, time.Time, time.Time) (int64, error) {
	return 0, nil
}
func (f *fakeStatsRead) QueueDepth(context.Context) (int64, error) { return 0, nil }
func (f *fakeStatsRead) QueueSplit(context.Context) (QueueSplit, error) {
	return QueueSplit{}, nil
}
func (f *fakeStatsRead) VerdictStatsByDay(context.Context, time.Time, time.Time) ([]VerdictDayRow, error) {
	return f.verdicts, nil
}
func (f *fakeStatsRead) TokenCostByDay(context.Context, time.Time, time.Time) ([]TokenCostDayRow, error) {
	return f.costs, nil
}
func (f *fakeStatsRead) Capacity(context.Context) (CapacityRow, error) { return f.cap, nil }

var (
	_ AnomalyReadProvider         = (*fakeAnomalyRead)(nil)
	_ ProblemReadProvider         = (*fakeProblemRead)(nil)
	_ InvestigationReadProvider   = (*fakeInvestigationRead)(nil)
	_ AcknowledgementReadProvider = (*fakeAckRead)(nil)
	_ StatsReadProvider           = (*fakeStatsRead)(nil)
)

// TestSeamFakesZeroQueryPathsTransformCleanly — nulové vstupy seamu (prázdny
// filter, nil kurzor, Get miss, prázdne zoznamy) musia pretiecť cez transformácie
// bez paniky a bez null-leak. Toto je default cesta, ktorú pitfall note káže
// kryť PRVÚ — tu still pred handlerami (S3), lebo tvar je kontrakt seamu.
func TestSeamFakesZeroQueryPathsTransformCleanly(t *testing.T) {
	ctx := context.Background()

	af := &fakeAnomalyRead{
		rows: []AnomalyRow{{ID: "a-1", Ts: testT0, Flow: "f", Fingerprint: "fp"}},
		occ:  map[string][]AnomalyRow{"fp": {}},
	}
	rows, err := af.ListAnomalies(ctx, AnomalyListQuery{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("nulový filter musí vrátiť default cestu fake: %v %v", rows, err)
	}
	if len(af.gotZero) != 1 || af.gotZero[0].After != nil {
		t.Errorf("nil After = prvá strana, fake to musí vidieť: %+v", af.gotZero)
	}
	if _, ok, _ := af.GetAnomaly(ctx, "neexistuje"); ok {
		t.Error("GetAnomaly miss = found false, nie chyba")
	}
	zeroDto := toAnomalyDTO(AnomalyRow{})
	b, _ := json.Marshal(zeroDto)
	if strings.Contains(string(b), `"ts":"0001-01-01`) {
		t.Errorf("nulový čas sa navonok neobjaví: %s", b)
	}

	pf := &fakeProblemRead{byFP: map[string]ProblemRow{"fp": {ID: "p-1", Fingerprint: "fp", State: "active"}}}
	p, ok, err := pf.GetProblemByFingerprint(ctx, "fp")
	if !ok || err != nil || p.ID != "p-1" {
		t.Fatalf("D2 derived link cesta: %v %v", p, err)
	}
	cl, err := pf.ClustersForProblem(ctx, "p-1", 5)
	if err != nil || len(cl) != 0 {
		t.Errorf("bez kôp = prázdny zoznam: %v %v", cl, err)
	}

	inf := &fakeInvestigationRead{}
	if _, err := inf.ListInvestigations(ctx, InvestigationListQuery{}); err != nil {
		t.Error(err)
	}
	if inf.gotID != "" {
		t.Error("nulový AfterID = prvá strana")
	}
	if _, ok, _ := inf.GetReport(ctx, "i-x"); ok {
		t.Error("bez reportu = found false (D7 verdict sa vynechá, D8 404)")
	}

	kf := &fakeAckRead{}
	acks, err := kf.ListAcknowledgements(ctx, AcknowledgementListQuery{})
	if err != nil || acks != nil {
		t.Errorf("prázdny ack list: %v %v", acks, err)
	}

	out := buildStatsResponse(statsInput{})
	b2, _ := json.Marshal(out)
	if !strings.Contains(string(b2), `"days":[]`) {
		t.Errorf("stats z prázdnych fake-ov: %s", b2)
	}
}

func ptr(v float64) *float64 { return &v }

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
