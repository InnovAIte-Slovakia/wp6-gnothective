// Kontraktové testy read API (requirement, D15): 12 GET ops na
// VYŽAROVANOM tvare odpovede (map-decode, nie Go štruktúra), ETag/304,
// kľúččenové stránkovanie, validácie a obe vetvy montáže (nil seam ⇒ route
// sa neregistruje ⇒ 404).
//
// Tento súbor drží zdieľané faky a KRÍŽOVE kontrakty — pravidlo platí pre
// všetky endpointy rovnako, preto jedno tabuľkové testovanie namiesto
// dvanástich kópií. Endpoint-špecifiká (D2 odvodený odkaz, D8 content
// negotiation, D12 okno súhrnov, D9 byte-compat flows) majú vlastný súbor
// readcontract_<doména>_test.go.
//
// Faky STRÁNKUJÚ podľa ReadCursor (nevrátia „všetko"): inak by roundtrip
// test nemeral to, čo meria store keyset (repo_readapi.go), a duplikát alebo
// medzera na drôte by ostali neviditeľné.
//
// Pitfaly v koreni:
//   - pitfall note: defaulta cesta (žiadne parametre) je samostatný test
//     nie variant injectovaného vstupu — testujeme, že seam videl limit 50 a
//     nulové filtre, nie že sme mu niečo vložili;
//   - pitfall note: hodiny injektované (srv.now = testT0), v aserciách
//     žiadny time.Now;
//   - pitfall note: časové posuny idú cez at(min) z readapi_test.go
//     (násobí raz).
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ctUUID — kanonické lowercase UUID z poradia ( cesta aj filter kontrolujú
// kanonický tvar, fake musí dostať vstup, ktorý prejde validátorom handlera).
func ctUUID(n int) string {
	return fmt.Sprintf("019a5f47-1d2e-7a4c-9f60-%012x", n)
}

// ctAnomalyID/ctProblemID/… — kotvy všetkých testov v tej istej sade id.
func ctAnomalyID(i int) string  { return ctUUID(100 + i) }
func ctProblemID(i int) string  { return ctUUID(200 + i) }
func ctClusterID(i int) string  { return ctUUID(210 + i) }
func ctInvID(i int) string      { return ctUUID(300 + i) }
func ctReportID(i int) string   { return ctUUID(320 + i) }
func ctAckID(i int) string      { return ctUUID(400 + i) }
func ctEvidenceID(i int) string { return ctUUID(450 + i) }

// ---- faky (stránkujúce) -------------------------------------------------------

// ctTSIDLess — kľúčen (ts,id) rastúco; tá istá komparácia, po ktorej stránkuje
// store (repo_readapi.go row-value porovnanie s kurzorom).
func ctTSIDLess(aTs time.Time, aID string, bTs time.Time, bID string) bool {
	if !aTs.Equal(bTs) {
		return aTs.Before(bTs)
	}
	return aID < bID
}

// ctPage — filter + zotriedenie + keyset + limit. `asc` je smer kľúčena
// (nie smer zoradenia odpovede — ten je pre daný endpoint fixný, preto asc
// presne zodpovedá ORDER BY store).
func ctPage[T any](rows []T, limit int, after *ReadCursor, asc bool,
	key func(T) (time.Time, string), keep func(T) bool) []T {
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		if keep != nil && !keep(r) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		ti, idi := key(out[i])
		tj, idj := key(out[j])
		if asc {
			return ctTSIDLess(ti, idi, tj, idj)
		}
		return ctTSIDLess(tj, idj, ti, idi)
	})
	if after != nil {
		paged := make([]T, 0, len(out))
		for _, r := range out {
			rt, rid := key(r)
			// kľúčenová hranica je PRÍSNA (kurzorový riadok sa nesmie
			// opakovať): asc berie riadky ostro za kurzorom, desc ostro
			// pred ním.
			keep := ctTSIDLess(rt, rid, after.Ts, after.ID)
			if asc {
				keep = ctTSIDLess(after.Ts, after.ID, rt, rid)
			}
			if keep {
				paged = append(paged, r)
			}
		}
		out = paged
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ctAnomalyRowKey — kľúčen E-01 (ts,id).
func ctAnomalyRowKey(r AnomalyRow) (time.Time, string) { return r.Ts, r.ID }

// ctOccCall — záznam volania ListOccurrences (fingerprint je parameter metódy).
type ctOccCall struct {
	fingerprint string
	q           OccurrenceListQuery
}

// ctAnomalyRead — stránkujúci fake AnomalyReadProvider.
type ctAnomalyRead struct {
	rows     []AnomalyRow
	byID     map[string]AnomalyRow
	occ      map[string][]AnomalyRow
	calls    []AnomalyListQuery
	occCalls []ctOccCall
	fail     error
}

func (f *ctAnomalyRead) ListAnomalies(_ context.Context, q AnomalyListQuery) ([]AnomalyRow, error) {
	f.calls = append(f.calls, q)
	if f.fail != nil {
		return nil, f.fail
	}
	return ctPage(f.rows, q.Limit, q.After, false, ctAnomalyRowKey, func(r AnomalyRow) bool {
		if q.Flow != "" && !strings.EqualFold(r.Flow, q.Flow) {
			return false
		}
		if q.Level != "" && r.Level != q.Level {
			return false
		}
		if !q.Since.IsZero() && r.Ts.Before(q.Since) {
			return false
		}
		if !q.Until.IsZero() && !r.Ts.Before(q.Until) {
			return false
		}
		return true
	}), nil
}

func (f *ctAnomalyRead) GetAnomaly(_ context.Context, id string) (AnomalyRow, bool, error) {
	if f.fail != nil {
		return AnomalyRow{}, false, f.fail
	}
	r, ok := f.byID[id]
	return r, ok, nil
}

func (f *ctAnomalyRead) ListOccurrences(_ context.Context, fingerprint string,
	q OccurrenceListQuery) ([]AnomalyRow, error) {
	f.occCalls = append(f.occCalls, ctOccCall{fingerprint: fingerprint, q: q})
	if f.fail != nil {
		return nil, f.fail
	}
	return ctPage(f.occ[fingerprint], q.Limit, q.After, !q.Descending, ctAnomalyRowKey, nil), nil
}

// ctProblemRead — stránkujúci fake ProblemReadProvider. bands je simulácia
// SQL derivácie P-bandu (ProblemRow nemá band pole — derivuje ho store).
type ctProblemRead struct {
	rows    []ProblemRow
	byID    map[string]ProblemRow
	byFP    map[string]ProblemRow
	clust   map[string][]ClusterRow
	members map[string][]string
	bands   map[string]string
	flows   map[string]string
	calls   []ProblemListQuery
	fail    error
	// clusterCalls — zaznamenané ClusterProblemIDs dotazy (cluster
	// crumb fallback sa smie pýtať LEN v not-found vetve detailu — happy path
	// inštancie nesmie platiť per-load dotaz na kopy).
	clusterCalls []string
	// membersFail — simulácia chyby čítania členov kopy (500 vetva
	// GetProblem ostáva funkčný, takže sa dá zasiahnuť presne fallback).
	membersFail error
}

func (f *ctProblemRead) ListProblems(_ context.Context, q ProblemListQuery) ([]ProblemRow, error) {
	f.calls = append(f.calls, q)
	if f.fail != nil {
		return nil, f.fail
	}
	return ctPage(f.rows, q.Limit, q.After, q.Ascending,
		func(r ProblemRow) (time.Time, string) { return r.FirstSeen, r.ID },
		func(r ProblemRow) bool {
			if q.State != "" && r.State != q.State {
				return false
			}
			if q.Flow != "" && !strings.EqualFold(f.flows[r.ID], q.Flow) {
				// flow sa nad problémom filtruje nepriamo (fingerprint→
				// orbit_event); fake vie len priradenie id→flow.
				return false
			}
			if q.Band != "" && f.bands[r.ID] != q.Band {
				return false
			}
			if q.EntityHost != "" && !strings.Contains(string(r.Anchors), `"`+q.EntityHost+`"`) {
				return false
			}
			if q.EntityIP != "" && !strings.Contains(string(r.Anchors), `"`+q.EntityIP+`"`) {
				return false
			}
			if !q.Since.IsZero() && r.FirstSeen.Before(q.Since) {
				return false
			}
			return true
		}), nil
}

func (f *ctProblemRead) GetProblem(_ context.Context, id string) (ProblemRow, bool, error) {
	if f.fail != nil {
		return ProblemRow{}, false, f.fail
	}
	r, ok := f.byID[id]
	return r, ok, nil
}

func (f *ctProblemRead) GetProblemByFingerprint(_ context.Context, fp string) (ProblemRow, bool, error) {
	if f.fail != nil {
		return ProblemRow{}, false, f.fail
	}
	r, ok := f.byFP[fp]
	return r, ok, nil
}

func (f *ctProblemRead) ClustersForProblem(_ context.Context, id string, _ int) ([]ClusterRow, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return f.clust[id], nil
}

func (f *ctProblemRead) ClusterMemberCount(_ context.Context, clusterID string) (int64, error) {
	if f.fail != nil {
		return 0, f.fail
	}
	return int64(len(f.members[clusterID])), nil
}

func (f *ctProblemRead) ClusterProblemIDs(_ context.Context, clusterID string) ([]string, error) {
	f.clusterCalls = append(f.clusterCalls, clusterID)
	if f.membersFail != nil {
		return nil, f.membersFail
	}
	if f.fail != nil {
		return nil, f.fail
	}
	return f.members[clusterID], nil
}

// BandCounts — D1 simulácia pre KPI: fake nemá SQL, takže band
// klasifikáciu berie z f.bands (ten istý zdroj ako band filter v ListProblems)
// a počíta len state='active' (D3: počet nad predikátom zoznamu). 24h okná
// (D2) počíta z LastSeen voči now — dve po sebe idúce okná.
func (f *ctProblemRead) BandCounts(_ context.Context, now time.Time) (BandCounts, error) {
	if f.fail != nil {
		return BandCounts{}, f.fail
	}
	var c BandCounts
	for _, r := range f.rows {
		if r.State != "active" {
			continue
		}
		switch f.bands[r.ID] {
		case "P1":
			c.P1++
		case "P2":
			c.P2++
		case "P3":
			c.P3++
		default:
			c.P4++
		}
		c.Total++
		if f.bands[r.ID] != "P1" || now.IsZero() {
			continue
		}
		switch {
		case !r.LastSeen.Before(now.Add(-24 * time.Hour)):
			c.P1New24h++
		case !r.LastSeen.Before(now.Add(-48 * time.Hour)):
			c.P1Prev24h++
		}
	}
	return c, nil
}

// ChipCounts — D3 simulácia grupovaného chip countu: bandy z tej
// istej mapy f.bands ako ListProblems, D2 okno na LastSeen (rovnaká Go replika
// okien ako render testy — ui8WindowStart), ⚑ = HasPendingReview. Populácia je
// zámerne bez state/flow filtra — presne ako SQL count dotaz (chip počítadlo
// nie je filtrované ostatnými filtrami, iba oknom a ⚑).
func (f *ctProblemRead) ChipCounts(_ context.Context, now time.Time,
	timeWindow string, reviewOnly bool) (ProblemChipCounts, error) {
	if f.fail != nil {
		return ProblemChipCounts{}, f.fail
	}
	start := ui8WindowStart(now, timeWindow)
	var c ProblemChipCounts
	for _, r := range f.rows {
		if !start.IsZero() && r.LastSeen.Before(start) {
			continue
		}
		if r.HasPendingReview {
			c.Review++
		}
		if reviewOnly && !r.HasPendingReview {
			continue
		}
		switch f.bands[r.ID] {
		case "P1":
			c.P1++
		case "P2":
			c.P2++
		case "P3":
			c.P3++
		default:
			c.P4++
		}
		c.Total++
	}
	return c, nil
}

// ctInvestigationRead — stránkujúci fake InvestigationReadProvider.
// Kľúčen je iba id (store ORDER BY i.id DESC, UUIDv7 je chronologické).
type ctInvestigationRead struct {
	rows    []InvestigationRow
	byID    map[string]InvestigationRow
	hyps    map[string][]HypothesisRow
	evs     map[string][]EvidenceRow
	reps    map[string]ReportRow
	calls   []InvestigationListQuery
	fail    error
	invFail error
}

func (f *ctInvestigationRead) ListInvestigations(_ context.Context, q InvestigationListQuery) ([]InvestigationRow, error) {
	f.calls = append(f.calls, q)
	if f.fail != nil {
		return nil, f.fail
	}
	out := make([]InvestigationRow, 0, len(f.rows))
	for _, r := range f.rows {
		if q.State != "" && r.State != q.State {
			continue
		}
		if q.Verdict != "" && r.RootCauseStatus != q.Verdict {
			continue
		}
		if q.ProblemID != "" && r.ProblemClusterID != q.ProblemID {
			continue
		}
		if !q.Since.IsZero() && r.StartedAt.Before(q.Since) {
			continue
		}
		if q.AfterID != "" && r.ID >= q.AfterID {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (f *ctInvestigationRead) GetInvestigation(_ context.Context, id string) (InvestigationRow, bool, error) {
	if f.invFail != nil {
		return InvestigationRow{}, false, f.invFail
	}
	r, ok := f.byID[id]
	return r, ok, nil
}

func (f *ctInvestigationRead) ListHypotheses(_ context.Context, id string) ([]HypothesisRow, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return f.hyps[id], nil
}

func (f *ctInvestigationRead) ListEvidence(_ context.Context, id string) ([]EvidenceRow, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return f.evs[id], nil
}

func (f *ctInvestigationRead) ListInvestigationMemory(_ context.Context, id string) ([]MemoryRow, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return nil, nil
}

func (f *ctInvestigationRead) GetReport(_ context.Context, invID string) (ReportRow, bool, error) {
	if f.fail != nil {
		return ReportRow{}, false, f.fail
	}
	r, ok := f.reps[invID]
	return r, ok, nil
}

// ctAckRead — stránkujúci fake AcknowledgementReadProvider ((expires_at,id) ASC).
type ctAckRead struct {
	rows  []AckRow
	calls []AcknowledgementListQuery
	fail  error
}

func (f *ctAckRead) ListAcknowledgements(_ context.Context, q AcknowledgementListQuery) ([]AckRow, error) {
	f.calls = append(f.calls, q)
	if f.fail != nil {
		return nil, f.fail
	}
	return ctPage(f.rows, q.Limit, q.After, true,
		func(r AckRow) (time.Time, string) { return r.ExpiresAt, r.ID },
		func(r AckRow) bool {
			if q.Kind != "" && r.Kind != q.Kind {
				return false
			}
			if !q.ExpiresBefore.IsZero() && !r.ExpiresAt.Before(q.ExpiresBefore) {
				return false
			}
			return true
		}), nil
}

// ctStatsRead — fake StatsReadProvider; okná volaní sa zaznamenávajú
// (determinizmus okna viazaný na injektované hodiny).
type ctStatsRead struct {
	newProblems map[string]int64
	verdicts    []VerdictDayRow
	costs       []TokenCostDayRow
	depth       int64
	capacity    CapacityRow
	calls       []string
	fail        error
}

func (f *ctStatsRead) NewProblemCount(_ context.Context, from, to time.Time) (int64, error) {
	f.calls = append(f.calls, "newproblems "+statsDayKey(from)+" "+rfc3339UTC(to))
	if f.fail != nil {
		return 0, f.fail
	}
	return f.newProblems[statsDayKey(from)], nil
}

func (f *ctStatsRead) QueueDepth(context.Context) (int64, error) {
	if f.fail != nil {
		return 0, f.fail
	}
	return f.depth, nil
}
func (f *ctStatsRead) QueueSplit(context.Context) (QueueSplit, error) {
	return QueueSplit{}, nil
}

func (f *ctStatsRead) VerdictStatsByDay(_ context.Context, from, to time.Time) ([]VerdictDayRow, error) {
	f.calls = append(f.calls, "verdicts "+rfc3339UTC(from)+" "+rfc3339UTC(to))
	if f.fail != nil {
		return nil, f.fail
	}
	// store filtruje agregáty oknom [from,to) — fake MUSÍ tiež, inak by test
	// míchal dlaždice mimo okna a tváril iný kontrakt, než je pravda.
	out := make([]VerdictDayRow, 0, len(f.verdicts))
	for _, v := range f.verdicts {
		if !v.Day.Before(from) && v.Day.Before(to) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (f *ctStatsRead) TokenCostByDay(_ context.Context, from, to time.Time) ([]TokenCostDayRow, error) {
	f.calls = append(f.calls, "costs "+rfc3339UTC(from)+" "+rfc3339UTC(to))
	if f.fail != nil {
		return nil, f.fail
	}
	out := make([]TokenCostDayRow, 0, len(f.costs))
	for _, c := range f.costs {
		if !c.Day.Before(from) && c.Day.Before(to) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *ctStatsRead) Capacity(context.Context) (CapacityRow, error) {
	if f.fail != nil {
		return CapacityRow{}, f.fail
	}
	return f.capacity, nil
}

var (
	_ AnomalyReadProvider         = (*ctAnomalyRead)(nil)
	_ ProblemReadProvider         = (*ctProblemRead)(nil)
	_ InvestigationReadProvider   = (*ctInvestigationRead)(nil)
	_ AcknowledgementReadProvider = (*ctAckRead)(nil)
	_ StatsReadProvider           = (*ctStatsRead)(nil)
)

// ---- fixture ------------------------------------------------------------------

type ctFixture struct {
	anom *ctAnomalyRead
	prob *ctProblemRead
	inv  *ctInvestigationRead
	ack  *ctAckRead
	st   *ctStatsRead
}

// ctAnomalyRows — n anomálií s rastúcim ts aj id (nemeň poradie: testy
// predpokladajú, že najstarší záznam má najmenšie id).
func ctAnomalyRows(from, n int, fp string) []AnomalyRow {
	return ctAnomalyRowsFrom(from, n, fp, 0)
}

// ctAnomalyRowsFrom — rovnaké, len s posunom počiatočného času (druhá
// rodina anomálií musí mať časovo NADVÄZOVAŤ na prvú, inak sa invariant
// „najstarší záznam má najmenšie id" v fixture poruší).
func ctAnomalyRowsFrom(from, n int, fp string, minStart int) []AnomalyRow {
	rows := make([]AnomalyRow, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, AnomalyRow{
			ID: ctUUID(from + i), Ts: at(minStart + i*10), Flow: "prometheus_node_health",
			FlowType: "CONDITION", Source: "prometheus", Level: "high",
			Fingerprint: fp, Raw: json.RawMessage(`{"line":"row"}`),
		})
	}
	return rows
}

// ctFixtureDefault — bohatý fixture pre všetky endpointy (6 anomálií,
// 4 problémy, 4 investigácie so reportom, 4 acky, stats s dvomi dňami).
func ctFixtureDefault() *ctFixture {
	anoms := append(ctAnomalyRows(100, 4, "fp-alpha"), ctAnomalyRowsFrom(104, 2, "fp-beta", 40)...)
	anomalyByID := make(map[string]AnomalyRow, len(anoms))
	for _, r := range anoms {
		anomalyByID[r.ID] = r
	}
	occ := map[string][]AnomalyRow{"fp-alpha": anoms[:4], "fp-beta": anoms[4:]}

	probRows := []ProblemRow{
		{ID: ctProblemID(0), Fingerprint: "fp-alpha", State: "active", Severity: "high",
			FirstSeen: at(-300), LastSeen: at(0), RecurrenceCount: 4,
			Anchors:       json.RawMessage(`[{"type":"host","value":"node-a"}]`),
			PriorityScore: ptr(0.91), LastChange: at(0)},
		{ID: ctProblemID(1), Fingerprint: "fp-beta", State: "stale", Severity: "low",
			FirstSeen: at(-200), LastSeen: at(10), RecurrenceCount: 2,
			Anchors:       json.RawMessage(`[{"type":"ip","value":"10.0.0.7"}]`),
			PriorityScore: ptr(0.42)},
		{ID: ctProblemID(2), Fingerprint: "fp-gamma", State: "resolved",
			FirstSeen: at(-100), LastSeen: at(20), RecurrenceCount: 1,
			Anchors: json.RawMessage(`null`), LastChange: at(20)},
		{ID: ctProblemID(3), Fingerprint: "fp-delta", State: "muted", Severity: "medium",
			FirstSeen: at(-50), LastSeen: at(30), RecurrenceCount: 7,
			Anchors:       json.RawMessage(`[{"type":"host","value":"node-b"}]`),
			PriorityScore: ptr(0.11)},
	}
	probByID := make(map[string]ProblemRow, len(probRows))
	probByFP := make(map[string]ProblemRow, len(probRows))
	for _, r := range probRows {
		probByID[r.ID] = r
		probByFP[r.Fingerprint] = r
	}

	invRows := []InvestigationRow{
		{ID: ctInvID(0), ProblemClusterID: ctClusterID(0), State: "queued", Attempt: 1,
			StartedAt: at(-20), AgentModel: "agent-1", TokenCost: 10},
		{ID: ctInvID(1), ProblemClusterID: ctClusterID(0), State: "investigating", Attempt: 1,
			StartedAt: at(-15), TokenCost: 20},
		{ID: ctInvID(2), ProblemClusterID: ctClusterID(0), State: "reported", Attempt: 2,
			StartedAt: at(-10), FinishedAt: at(-2), TokenCost: 300,
			RootCauseStatus: "PROVEN", VerifierVerdict: "confirmed"},
		{ID: ctInvID(3), ProblemClusterID: ctClusterID(1), State: "stalled", Attempt: 3,
			StartedAt: at(-5), FinishedAt: at(-1), TokenCost: 400, StallReason: "budget_exhausted"},
	}
	invByID := make(map[string]InvestigationRow, len(invRows))
	for _, r := range invRows {
		invByID[r.ID] = r
	}

	reportRow := ReportRow{ID: ctReportID(0), InvestigationID: ctInvID(2),
		RootCauseStatus: "PROVEN", Confidence: ptr(0.8),
		Markdown:        "# záver\n\npríčina: preťaženie",
		Document:        json.RawMessage(`{"claims":2}`),
		VerifierVerdict: "confirmed", CreatedAt: at(-2)}

	return &ctFixture{
		anom: &ctAnomalyRead{rows: anoms, byID: anomalyByID, occ: occ},
		prob: &ctProblemRead{
			rows: probRows, byID: probByID, byFP: probByFP,
			clust:   map[string][]ClusterRow{ctProblemID(0): {{ID: ctClusterID(0), Category: "network", SharedAnchors: json.RawMessage(`[{"type":"host","value":"node-a"}]`), CreatedAt: at(-40), UpdatedAt: at(-1)}}},
			members: map[string][]string{ctClusterID(0): {ctProblemID(0), ctProblemID(1)}},
			bands:   map[string]string{ctProblemID(0): "P1", ctProblemID(1): "P2", ctProblemID(2): "P3", ctProblemID(3): "P4"},
			flows:   map[string]string{ctProblemID(0): "prometheus_node_health", ctProblemID(1): "prometheus_node_health", ctProblemID(2): "loki_app_logs", ctProblemID(3): "tempo_traces"},
		},
		inv: &ctInvestigationRead{
			rows: invRows, byID: invByID,
			hyps: map[string][]HypothesisRow{ctInvID(2): {
				{ID: ctUUID(500), Ord: 1, Text: "preťaženie", Status: "PROVEN",
					EvidenceIDs: []string{ctEvidenceID(0)}, Reason: "merané"},
				{ID: ctUUID(501), Ord: 2, Text: "sieť", Status: "ELIMINATED", EvidenceIDs: nil},
			}},
			evs: map[string][]EvidenceRow{ctInvID(2): {
				{ID: ctEvidenceID(0), Tool: "prometheus", Query: "rate(5m)", Ts: at(-8),
					ResultHash: "sha256:abc", RawResult: json.RawMessage(`{"v":1}`)},
			}},
			reps: map[string]ReportRow{ctInvID(2): reportRow},
		},
		ack: &ctAckRead{rows: []AckRow{
			{ID: ctAckID(0), Kind: "flow", Target: "prometheus_node_health", TTLHours: 24,
				Note: "údržba", CreatedBy: "operator-a", ExpiresAt: at(60)},
			{ID: ctAckID(1), Kind: "problem", Target: ctClusterID(0), TTLHours: 48,
				CreatedBy: "operator-b", ExpiresAt: at(120)},
			{ID: ctAckID(2), Kind: "flow", Target: "loki_app_logs", TTLHours: 12,
				ExpiresAt: at(180)},
			{ID: ctAckID(3), Kind: "problem", Target: ctClusterID(1), TTLHours: 24,
				ExpiresAt: at(240)},
		}},
		st: &ctStatsRead{
			newProblems: map[string]int64{
				statsDayKey(testT0):                    1,
				statsDayKey(testT0.AddDate(0, 0, -1)):  3,
				statsDayKey(testT0.AddDate(0, 0, -40)): 9,
			},
			verdicts: []VerdictDayRow{
				{Day: testT0, RootCauseStatus: "PROVEN", VerifierVerdict: "confirmed", Reports: 2},
				{Day: testT0.AddDate(0, 0, -1), RootCauseStatus: "UNRESOLVED", Reports: 4},
			},
			costs: []TokenCostDayRow{{Day: testT0, Investigations: 2, TokenCost: 700}},
			depth: 7,
			capacity: CapacityRow{MaxConcurrent: 4, ThroughputPerHour: 12.5,
				ArrivalRatePerHour: 3.25, BacklogETA: at(120)},
		},
	}
}

// ctFixtureMany — n anomálií (defaulta limitu sa dá ukázať len na dátach
// väčších než default; 50 je konštanta, preto 60).
func ctFixtureMany(n int) *ctFixture {
	f := ctFixtureDefault()
	rows := ctAnomalyRows(500, n, "fp-many")
	for _, r := range rows {
		f.anom.byID[r.ID] = r
	}
	// výskytové mapy defaultneho fixture ostávajú (problems cesty na ne
	// siajú), pridáva sa len nová rodina — inak by /problems/{id}/occurrences
	// v tomto fixture vrátil prázdnu kroniku.
	f.anom.occ["fp-many"] = rows
	f.anom.rows = rows
	return f
}

// ---- montáž servera -----------------------------------------------------------

// Vynechávacie kľúče pre ctServerPartial (menné namiesto booleans —
// test montáže tak čita ako zoznam „bez čoho").
const (
	ctNoAnomalies      = "anomalies"
	ctNoProblems       = "problems"
	ctNoInvestigations = "investigations"
	ctNoAcks           = "acks"
	ctNoStats          = "stats"
	ctNoFlows          = "flows"
	ctNoCursorKey      = "cursorkey"
)

// ctServer — plná montáž: všetkých 5 read seamov + flows + signing key +
// injektované hodiny (pitfall note).
func ctServer(t *testing.T, f *ctFixture) *Server {
	t.Helper()
	return ctServerPartial(t, f)
}

// ctServerPartial — montáž s vynechanými seamami (obe vetvy montáže,
// pitfall note: nenasadený seam = route neexistuje).
func ctServerPartial(t *testing.T, f *ctFixture, skip ...string) *Server {
	t.Helper()
	omitted := make(map[string]bool, len(skip))
	for _, s := range skip {
		omitted[s] = true
	}
	var opts []ServerOption
	if !omitted[ctNoFlows] {
		opts = append(opts, WithFlowInventory(sampleInventory()))
	}
	if f != nil {
		if !omitted[ctNoAnomalies] {
			opts = append(opts, WithAnomalyReader(f.anom))
		}
		if !omitted[ctNoProblems] {
			opts = append(opts, WithProblemReader(f.prob))
		}
		if !omitted[ctNoInvestigations] {
			opts = append(opts, WithInvestigationReader(f.inv))
		}
		if !omitted[ctNoAcks] {
			opts = append(opts, WithAcknowledgementReader(f.ack))
		}
		if !omitted[ctNoStats] {
			opts = append(opts, WithStatsReader(f.st))
		}
	}
	if !omitted[ctNoCursorKey] {
		opts = append(opts, WithCursorHMACKey(testCursorKey))
	}
	srv := NewServer(domain.Config{Version: "test"}, opts...)
	srv.now = func() time.Time { return testT0 }
	return srv
}

// ---- HTTP pomôcky -------------------------------------------------------------

// ctDo — požiadavka s hlavičkami (If-None-Match, Accept); do() z flows_test.go
// hlavičky nevie, preto samostatná pomôcka.
func ctDo(t *testing.T, h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ctGet200 — GET + 200 + obálka do mapy (žiadne Go štruktúry).
func ctGet200(t *testing.T, h http.Handler, target string) (map[string]any, *httptest.ResponseRecorder) {
	t.Helper()
	rec := do(t, h, http.MethodGet, target)
	return decodeEnvelope(t, rec), rec
}

// ctItem — i-ta položka obálky ako mapa.
func ctItem(t *testing.T, env map[string]any, i int) map[string]any {
	t.Helper()
	items := envelopeItems(t, env)
	if i >= len(items) {
		t.Fatalf("položka %d neexistuje (len %d): %v", i, len(items), env)
	}
	m, ok := items[i].(map[string]any)
	if !ok {
		t.Fatalf("položka %d nie je objekt: %T", i, items[i])
	}
	return m
}

// ctNext — next_cursor z obálky (fatálne, ak chýba — test bez ďalšej strany
// nemá čo stránkovať).
func ctNext(t *testing.T, env map[string]any) string {
	t.Helper()
	tok, ok := env["next_cursor"].(string)
	if !ok || tok == "" {
		t.Fatalf("next_cursor = %v, očakávam podpísaný token", env["next_cursor"])
	}
	return tok
}

// ctLinks — _links obálky.
func ctLinks(t *testing.T, env map[string]any) map[string]any {
	t.Helper()
	links, ok := env["_links"].(map[string]any)
	if !ok {
		t.Fatalf("_links = %v, očakávam objekt", env["_links"])
	}
	return links
}

// ctWantProblem — RFC 9457 na kľúčové pole s hintom.
func ctWantProblem(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantField string) problemDoc {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (telo: %s)", rec.Code, wantStatus, rec.Body.String())
	}
	doc := decodeProblem(t, rec)
	if wantField != "" {
		wantFieldError(t, doc, wantField)
	}
	return doc
}

// ctWantStrongETag — ETag na 200: quoted strong validátor fixnej dĺžky.
func ctWantStrongETag(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	etag := rec.Header().Get(etagHeaderName)
	if etag == "" {
		t.Fatalf("200 bez ETag hlavičky (D13 viaže všetkých 12 GET ops)")
	}
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) || len(etag) != 66 {
		t.Errorf("ETag = %q, očakávam quoted strong validátor (quote+64hex+quote)", etag)
	}
	if strings.HasPrefix(etag, weakValidatorPrefix) {
		t.Errorf("slabý validátor sa nevysiela: %q", etag)
	}
	return etag
}

// ctWant304 — podmienený GET: 304, ETag ZAKÓPIROVANÝ, PRÁZDNE telo (D13).
func ctWant304(t *testing.T, h http.Handler, target, inm, wantETag string) {
	t.Helper()
	rec := ctDo(t, h, http.MethodGet, target, map[string]string{"If-None-Match": inm})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match %q → %d, want 304", inm, rec.Code)
	}
	if got := rec.Header().Get(etagHeaderName); got != wantETag {
		t.Errorf("304 musí opakovať ETag: got %q want %q", got, wantETag)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("304 musí mať prázdne telo, got %q", rec.Body.String())
	}
}

// ctWalk — prejdenie celého zoznamu po stránkach (limit + short-form
// `extra` query). Vracia identifikátory v poradiu, ako prišli, a počet strán.
func ctWalk(t *testing.T, h http.Handler, base string, limit int, extra, idKey string) ([]string, int) {
	t.Helper()
	target := fmt.Sprintf("%s?limit=%d%s", base, limit, extra)
	seen := make([]string, 0, 64)
	pages := 0
	for page := 0; page < 40; page++ {
		env, _ := ctGet200(t, h, target)
		pages++
		for _, raw := range envelopeItems(t, env) {
			item, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("položka nie je objekt: %T", raw)
			}
			id, ok := item[idKey].(string)
			if !ok {
				t.Fatalf("položka nemá reťazcové id pole %q: %v", idKey, item)
			}
			seen = append(seen, id)
		}
		tok, ok := env["next_cursor"].(string)
		if !ok {
			return seen, pages
		}
		target = fmt.Sprintf("%s?limit=%d%s&cursor=%s", base, limit, extra, tok)
	}
	t.Fatalf("chod skončil na strope strán (nekonečné stránkovanie?)")
	return nil, 0
}

// ctAssertNoDupeGap — žiadny duplikát, žiadna medzera voči očakávanej
// množine id.
func ctAssertNoDupeGap(t *testing.T, label string, got, want []string) {
	t.Helper()
	seen := make(map[string]int, len(got))
	for _, id := range got {
		seen[id]++
	}
	for id, n := range seen {
		if n > 1 {
			t.Errorf("%s: id %s prišlo %x-krát, want 1 (duplikát = keyset hraniči zle)", label, id, n)
		}
	}
	if len(got) != len(seen) || len(got) != len(want) {
		t.Errorf("%s: %d položiek (%d unikátnych), want %d", label, len(got), len(seen), len(want))
	}
	wantSet := make(map[string]bool, len(want))
	for _, id := range want {
		wantSet[id] = true
	}
	for id := range wantSet {
		if seen[id] == 0 {
			t.Errorf("%s: id %s chýba (medzera v stránkovaní)", label, id)
		}
	}
}

// ctWantKeys — EXAKTNÁ množina kľúčov vyžarovaného objektu (nielen „kľúč
// existuje"): mení smerom dnu aj von je zmena kontraktu a musí padnúť.
func ctWantKeys(t *testing.T, label string, got map[string]any, want ...string) {
	t.Helper()
	wantSet := make(map[string]bool, len(want))
	for _, k := range want {
		wantSet[k] = true
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("%s: chýba kľúč %q (wire keys %v)", label, k, keysOf(got))
		}
	}
	for k := range got {
		if !wantSet[k] {
			t.Errorf("%s: neočakávaný kľúč %q (want %v)", label, k, want)
		}
	}
}

// keysOf — kľúce mapy zoradené (stabilné diagnostické hlášky).
func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ctSortedDescIDs — očakávané poradie id pre daný kľúčen (DESC).
func ctSortedDescIDs(rows []AnomalyRow) []string {
	out := make([]AnomalyRow, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool { return ctTSIDLess(out[j].Ts, out[j].ID, out[i].Ts, out[i].ID) })
	ids := make([]string, len(out))
	for i, r := range out {
		ids[i] = r.ID
	}
	return ids
}

// ---- krížové kontrakty --------------------------------------------------------

// TestReadContractRoutesAbsentWithoutSeams — pitfall note + kultúra
// nil-seam: bez nasadeného seamu sa route NEREGISTRUJE (404, nie prázdny
// zoznam tváriaci dáta). Testuje sa OBE vetvy pre každý seam zvlášť.
func TestReadContractRoutesAbsentWithoutSeams(t *testing.T) {
	cases := []struct {
		skip   string
		target string
	}{
		{ctNoAnomalies, "/api/v1/anomalies"},
		{ctNoAnomalies, "/api/v1/anomalies/" + ctAnomalyID(0)},
		{ctNoProblems, "/api/v1/problems"},
		{ctNoProblems, "/api/v1/problems/" + ctProblemID(0)},
		{ctNoProblems, "/api/v1/problems/" + ctProblemID(0) + "/occurrences"},
		{ctNoInvestigations, "/api/v1/investigations"},
		{ctNoInvestigations, "/api/v1/investigations/" + ctInvID(0)},
		{ctNoInvestigations, "/api/v1/investigations/" + ctInvID(2) + "/report"},
		{ctNoAcks, "/api/v1/acknowledgements"},
		{ctNoStats, "/api/v1/stats"},
		{ctNoFlows, "/api/v1/flows"},
		{ctNoFlows, "/api/v1/flows/prometheus_node_health"},
	}
	for _, c := range cases {
		srv := ctServerPartial(t, ctFixtureDefault(), c.skip)
		rec := do(t, srv, http.MethodGet, c.target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s bez seamu %s = %d, want 404 (route sa nemá registrovať)",
				c.target, c.skip, rec.Code)
		}
		// 404 je len o tejto route: vrstva 0 bez seamov beží ďalej.
		if got := do(t, srv, http.MethodGet, "/healthz"); got.Code != http.StatusOK {
			t.Errorf("/healthz = %d, want 200", got.Code)
		}
		// tá istá cesta SO seamom registrovaná je (inak by test meral prázdno).
		full := ctServer(t, ctFixtureDefault())
		if got := do(t, full, http.MethodGet, c.target); got.Code == http.StatusNotFound {
			t.Errorf("GET %s so seamom = 404, want != 404 (fixture musí cestu obslúžiť)", c.target)
		}
	}
}

// TestReadContractOccurrencesWithoutAnomalySeamIs500 — cesta patrí problému,
// riadky číta E-01 seam: chýbajúci anomaly seam pri registrovanej problem route
// je nedokončená montáž ⇒ hlasné 500, nie tichá 404 (kultúra cursorGuard).
func TestReadContractOccurrencesWithoutAnomalySeamIs500(t *testing.T) {
	srv := ctServerPartial(t, ctFixtureDefault(), ctNoAnomalies)
	rec := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctProblemID(0)+"/occurrences")
	ctWantProblem(t, rec, http.StatusInternalServerError, "")
	if strings.Contains(rec.Body.String(), "GNOT") {
		t.Errorf("500 read seamu nesmie menuovať premenné: %s", rec.Body.String())
	}
}

// TestReadContractWrongMethodIs405 — chi drží 405 pre inú metódu na
// zaregistrovanej ceste (kontrakt decision record A1, nie 404).
func TestReadContractWrongMethodIs405(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	paths := []string{
		"/api/v1/anomalies",
		"/api/v1/anomalies/" + ctAnomalyID(0),
		"/api/v1/problems",
		"/api/v1/problems/" + ctProblemID(0),
		"/api/v1/problems/" + ctProblemID(0) + "/occurrences",
		"/api/v1/investigations",
		"/api/v1/investigations/" + ctInvID(0),
		"/api/v1/investigations/" + ctInvID(2) + "/report",
		"/api/v1/acknowledgements",
		"/api/v1/stats",
		"/api/v1/flows",
		"/api/v1/flows/prometheus_node_health",
	}
	for _, p := range paths {
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			rec := do(t, srv, m, p)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", m, p, rec.Code)
			}
		}
	}
}

// TestReadContractListEnvelopeWireShape — obálka {items, next_cursor,
// total_estimate, _links{self}} na všetkých stránkovaných ops bez parametra
// (pitfall note defaulta cesta), always-non-nil items, ETag na 200.
func TestReadContractListEnvelopeWireShape(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	cases := []struct {
		target string
		wantN  int
	}{
		{"/api/v1/anomalies", 6},
		{"/api/v1/problems", 4},
		{"/api/v1/problems/" + ctProblemID(0) + "/occurrences", 4},
		{"/api/v1/investigations", 4},
		{"/api/v1/acknowledgements", 4},
	}
	for _, c := range cases {
		env, rec := ctGet200(t, srv, c.target)
		for _, k := range []string{"items", "next_cursor", "total_estimate", "_links"} {
			if _, ok := env[k]; !ok {
				t.Errorf("GET %s: obálka postráda kľúč %q (docs/02 §2.7.2)", c.target, k)
			}
		}
		items := envelopeItems(t, env)
		if len(items) != c.wantN {
			t.Errorf("GET %s: items = %d, want %d", c.target, len(items), c.wantN)
		}
		if tot := int(env["total_estimate"].(float64)); tot != c.wantN {
			t.Errorf("GET %s: total_estimate = %d, want %d (posledná strana = presný počet)",
				c.target, tot, c.wantN)
		}
		if env["next_cursor"] != nil {
			t.Errorf("GET %s: next_cursor = %v, want null (žiadna ďalšia strana)", c.target, env["next_cursor"])
		}
		links := ctLinks(t, env)
		self, _ := links["self"].(string)
		if !strings.HasPrefix(self, strings.SplitN(c.target, "?", 2)[0]) {
			t.Errorf("GET %s: _links.self = %v", c.target, links["self"])
		}
		if _, ok := links["next"]; ok {
			t.Errorf("GET %s: _links.next = %v, want vynechaný bez ďalšej strany", c.target, links["next"])
		}
		if ctWantStrongETag(t, rec) == "" {
			t.Errorf("GET %s: chýba ETag", c.target)
		}
	}
}

// TestReadContractEmptyResultIsArrayNotNull — prázdny výsledok každého
// stránkovaného listu je [] (LLM konvencia §2.7.2), total_estimate 0.
func TestReadContractEmptyResultIsArrayNotNull(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	for _, target := range []string{
		"/api/v1/anomalies?flow=neexistuje",
		"/api/v1/problems?state=neexistuje",
		"/api/v1/investigations?state=neexistuje",
		"/api/v1/acknowledgements?kind=flow&expires_before=2020-01-01T00:00:00Z",
	} {
		env, rec := ctGet200(t, srv, target)
		if got := len(envelopeItems(t, env)); got != 0 {
			t.Errorf("GET %s: items = %d, want 0", target, got)
		}
		if tot := int(env["total_estimate"].(float64)); tot != 0 {
			t.Errorf("GET %s: total_estimate = %d, want 0", target, tot)
		}
		if !strings.Contains(rec.Body.String(), `"items":[]`) {
			t.Errorf("GET %s: items sa neserializuje ako []: %s", target, rec.Body.String())
		}
		if env["next_cursor"] != nil {
			t.Errorf("GET %s: next_cursor nad prázdym výsledkom = %v", target, env["next_cursor"])
		}
	}
}

// TestReadContractETagOnEveryGetOp — D13: ETag na všetkých 12 GET ops,
// 304 s opakovanou hlavičkou a práznym telom, INÁ If-None-Match ⇒ 200.
func TestReadContractETagOnEveryGetOp(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	targets := []string{
		"/api/v1/anomalies",
		"/api/v1/anomalies/" + ctAnomalyID(0),
		"/api/v1/problems",
		"/api/v1/problems/" + ctProblemID(0),
		"/api/v1/problems/" + ctProblemID(0) + "/occurrences",
		"/api/v1/investigations",
		"/api/v1/investigations/" + ctInvID(0),
		"/api/v1/investigations/" + ctInvID(2) + "/report",
		"/api/v1/acknowledgements",
		"/api/v1/stats",
		"/api/v1/flows",
		"/api/v1/flows/prometheus_node_health",
	}
	for _, target := range targets {
		rec := do(t, srv, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (%s)", target, rec.Code, rec.Body.String())
		}
		etag := ctWantStrongETag(t, rec)
		body := rec.Body.String()
		if body == "" {
			t.Errorf("GET %s: 200 s práznym telom", target)
		}

		ctWant304(t, srv, target, etag, etag)
		ctWant304(t, srv, target, "*", etag)
		ctWant304(t, srv, target, `"druhy", `+etag, etag)

		rec = ctDo(t, srv, http.MethodGet, target, map[string]string{"If-None-Match": `"inny-validator"`})
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s s cudzím If-None-Match = %d, want 200", target, rec.Code)
		}
		if rec.Body.String() != body {
			t.Errorf("GET %s: nezhoda INM musí vrátiť ten istý obsah", target)
		}
		if got := rec.Header().Get(etagHeaderName); got != etag {
			t.Errorf("GET %s: ETag sa medzitým zmenil: %q vs %q", target, got, etag)
		}

		// slabý validátor sa zámerne nezhoduje (hlavička etag.go).
		rec = ctDo(t, srv, http.MethodGet, target, map[string]string{"If-None-Match": weakValidatorPrefix + etag})
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s so slabým validátorom = %d, want 200", target, rec.Code)
		}
	}
}

// TestReadContractETagReflectsContentChange — validátor nesmie zamrznúť
// starý stav: zmena dáta v seamu musí zmeniť ETag (inak by polling
// §2.7.3b nikdy nevidel výsledok).
func TestReadContractETagReflectsContentChange(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	before := ctWantStrongETag(t, do(t, srv, http.MethodGet, "/api/v1/anomalies"))

	f.anom.rows = append(f.anom.rows, AnomalyRow{ID: ctUUID(900), Ts: at(70),
		Flow: "prometheus_node_health", Level: "high", Fingerprint: "fp-alpha"})
	after := ctWantStrongETag(t, do(t, srv, http.MethodGet, "/api/v1/anomalies"))
	if before == after {
		t.Error("pridanie riadku musia zmeniť ETag listu (inak 304 klame)")
	}

	invBefore := ctWantStrongETag(t, do(t, srv, http.MethodGet, "/api/v1/investigations/"+ctInvID(1)))
	row := f.inv.byID[ctInvID(1)]
	row.State = "reported"
	row.TokenCost++
	f.inv.byID[ctInvID(1)] = row
	if invBefore == ctWantStrongETag(t, do(t, srv, http.MethodGet, "/api/v1/investigations/"+ctInvID(1))) {
		t.Error("zmena stavu investigácie musí zmeniť ETag detailu (state hash, D13)")
	}
}

// TestReadContractLimitValidationEveryListEndpoint — explicitný limit mimo
// rozsahu = 400 s hintom, nie tichá defaulta (fail-fast requirement).
func TestReadContractLimitValidationEveryListEndpoint(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	bases := []string{
		"/api/v1/anomalies",
		"/api/v1/problems",
		"/api/v1/problems/" + ctProblemID(0) + "/occurrences",
		"/api/v1/investigations",
		"/api/v1/acknowledgements",
		"/api/v1/flows",
	}
	for _, base := range bases {
		for _, raw := range []string{"0", "201", "-1", "abc", "1.5"} {
			target := base + "?limit=" + raw
			rec := do(t, srv, http.MethodGet, target)
			doc := ctWantProblem(t, rec, http.StatusBadRequest, "limit")
			if !strings.Contains(doc.Errors[0].Hint, "integer 1..200, default 50") {
				t.Errorf("GET %s: hint = %q, want rozsah+defaulta", target, doc.Errors[0].Hint)
			}
		}
		// hranice sú platné (explicitný zámer konzumenta).
		for _, raw := range []string{"1", "200"} {
			if rec := do(t, srv, http.MethodGet, base+"?limit="+raw); rec.Code != http.StatusOK {
				t.Errorf("GET %s?limit=%s = %d, want 200 (hranica platná)", base, raw, rec.Code)
			}
		}
	}
}

// TestReadContractDefaultPathUsesDefaultLimit — pitfall note: bez parametra
// MUSÍ ísť defaulta 50 (a seam vidí sentinel 51), nie injectovaná hodnota.
// Údaje sú väčšie ako default, inak sa defaulta nedá rozlíšiť.
func TestReadContractDefaultPathUsesDefaultLimit(t *testing.T) {
	f := ctFixtureMany(60)
	srv := ctServer(t, f)

	env, rec := ctGet200(t, srv, "/api/v1/anomalies")
	if got := len(envelopeItems(t, env)); got != defaultReadLimit {
		t.Errorf("bez parametra: items = %d, want %d (defaulta, nie inject)", got, defaultReadLimit)
	}
	if tot := int(env["total_estimate"].(float64)); tot != defaultReadLimit+1 {
		t.Errorf("total_estimate = %d, want %d (dolný odhad zo sentinelu)", tot, defaultReadLimit+1)
	}
	next := ctNext(t, env)
	links := ctLinks(t, env)
	if links["next"] != next {
		t.Errorf("_links.next = %v, want zhodné s next_cursor", links["next"])
	}
	if links["self"] != "/api/v1/anomalies" {
		t.Errorf("_links.self = %v (bez parametrov want čistá cesta)", links["self"])
	}
	if ctWantStrongETag(t, rec) == "" {
		t.Error("defaulta cesta musí niesť ETag")
	}

	if len(f.anom.calls) != 1 {
		t.Fatalf("volania seamu = %d, want 1", len(f.anom.calls))
	}
	q := f.anom.calls[0]
	if q.Limit != defaultReadLimit+1 {
		t.Errorf("seam videl limit = %d, want %d (limit+1 sentinel)", q.Limit, defaultReadLimit+1)
	}
	if q.After != nil {
		t.Errorf("seam videl After = %+v, want nil (prvá strana)", q.After)
	}
	if q.Flow != "" || q.Level != "" || !q.Since.IsZero() || !q.Until.IsZero() {
		t.Errorf("nulová cesta musí mať nulové filtre: %+v", q)
	}
}

// TestReadContractSelfLinkDropsCursor — _links.self odkazuje na kolekciu
// (tú istú filtráciu), nie na tú istú stránku.
func TestReadContractSelfLinkDropsCursor(t *testing.T) {
	f := ctFixtureMany(6)
	srv := ctServer(t, f)
	env, _ := ctGet200(t, srv, "/api/v1/anomalies?limit=2&flow=prometheus_node_health&level=high")
	next := ctNext(t, env)

	env2, _ := ctGet200(t, srv, "/api/v1/anomalies?limit=2&flow=prometheus_node_health&level=high&cursor="+next)
	links := ctLinks(t, env2)
	if got := links["self"]; got != "/api/v1/anomalies?flow=prometheus_node_health&level=high&limit=2" {
		t.Errorf("_links.self = %v, want bez cursor ale s filtrami", got)
	}
}

// TestReadContractCursorRoundtripEveryListEndpoint — next_cursor → ďalšia
// strana bez duplikátov a medzier; posledná strana next_cursor null a
// _links.next vynechaný.
func TestReadContractCursorRoundtripEveryListEndpoint(t *testing.T) {
	f := ctFixtureDefault()
	srv := ctServer(t, f)
	occs := f.anom.occ["fp-alpha"]

	cases := []struct {
		label  string
		base   string
		idKey  string
		wantFn func() []string
	}{
		{"anomalies", "/api/v1/anomalies", "id", func() []string { return ctSortedDescIDs(f.anom.rows) }},
		{"problems", "/api/v1/problems", "id", func() []string {
			out := make([]ProblemRow, len(f.prob.rows))
			copy(out, f.prob.rows)
			sort.Slice(out, func(i, j int) bool {
				return ctTSIDLess(out[j].FirstSeen, out[j].ID, out[i].FirstSeen, out[i].ID)
			})
			ids := make([]string, len(out))
			for i, r := range out {
				ids[i] = r.ID
			}
			return ids
		}},
		{"occurrences", "/api/v1/problems/" + ctProblemID(0) + "/occurrences", "id",
			func() []string { return ctSortedDescIDs(occs) }},
		{"investigations", "/api/v1/investigations", "id", func() []string {
			out := make([]InvestigationRow, len(f.inv.rows))
			copy(out, f.inv.rows)
			sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
			ids := make([]string, len(out))
			for i, r := range out {
				ids[i] = r.ID
			}
			return ids
		}},
		{"acknowledgements", "/api/v1/acknowledgements", "id", func() []string {
			out := make([]AckRow, len(f.ack.rows))
			copy(out, f.ack.rows)
			sort.Slice(out, func(i, j int) bool { return ctTSIDLess(out[i].ExpiresAt, out[i].ID, out[j].ExpiresAt, out[j].ID) })
			ids := make([]string, len(out))
			for i, r := range out {
				ids[i] = r.ID
			}
			return ids
		}},
	}
	for _, c := range cases {
		for _, limit := range []int{1, 2, 3} {
			got, pages := ctWalk(t, srv, c.base, limit, "", "id")
			ctAssertNoDupeGap(t, fmt.Sprintf("%s limit=%d", c.label, limit), got, c.wantFn())
			if pages < 2 {
				t.Errorf("%s limit=%d: %d strán, want >=2 (stránkovanie sa neexercisovalo)",
					c.label, limit, pages)
			}
		}
		// posledná strana: pravdivý koniec bez next_cursor.
		env, _ := ctGet200(t, srv, c.base+"?limit=100")
		if env["next_cursor"] != nil {
			t.Errorf("%s: posledná strana next_cursor = %v, want null", c.label, env["next_cursor"])
		}
		if _, ok := ctLinks(t, env)["next"]; ok {
			t.Errorf("%s: _links.next musí byť vynechaný na poslednej strane", c.label)
		}
	}
}

// TestReadContractCursorPayloadCarriesFingerprint — next_cursor je podpis
// nad (verzia, kľúčová pozícia, odtlačok filter+sort). Pinujeme to, čo
// server podpisuje — zmena kontraktu je potom zmena testu, nie tichý drift.
func TestReadContractCursorPayloadCarriesFingerprint(t *testing.T) {
	srv := ctServer(t, ctFixtureMany(6))

	env, _ := ctGet200(t, srv, "/api/v1/anomalies?limit=2&flow=prometheus_node_health")
	next := ctNext(t, env)
	sortDef, err := ParseSort(defaultAnomalySort, sortableAnomalyFields)
	if err != nil {
		t.Fatal(err)
	}
	wantFP := anomaliesCursorFP("prometheus_node_health", "", time.Time{}, time.Time{}, sortDef)
	assertSignedCursor(t, srv, next, cursorPayload{
		V:    cursorVersion,
		Last: encodeKeysetPosition(at(40), ctUUID(504)),
		FP:   wantFP,
	})

	env, _ = ctGet200(t, srv, "/api/v1/investigations?limit=2")
	invTok := ctNext(t, env)
	assertSignedCursor(t, srv, invTok, cursorPayload{
		V:    cursorVersion,
		Last: encodeKeysetPosition(time.Time{}, ctInvID(2)),
		FP:   investigationsCursorFP("", "", "", time.Time{}),
	})
}

// TestReadContractCursorRejectionsEveryListEndpoint — tamper / orezaný token /
// zlý base64 = 400 s hintom „tampering or truncating"; kurzor s cudzím
// filtrom = 400 s hintom „restart paging from page 1" (cursormac triedy).
func TestReadContractCursorRejectionsEveryListEndpoint(t *testing.T) {
	srv := ctServer(t, ctFixtureMany(6))
	// limit=1: prvá strana MUSÍ mať ďalšiu, inak by sa kurzor nevyrobil
	// (filtruje sa len tam, kde filter nespáruje celé množiny).
	lists := []struct{ base, filter string }{
		{"/api/v1/anomalies", "&flow=prometheus_node_health"},
		{"/api/v1/problems", ""},
		{"/api/v1/problems/" + ctProblemID(0) + "/occurrences", ""},
		{"/api/v1/investigations", ""},
		{"/api/v1/acknowledgements", "&kind=flow"},
	}
	for _, c := range lists {
		env, _ := ctGet200(t, srv, c.base+"?limit=1"+c.filter)
		next := ctNext(t, env)

		cases := []struct{ name, target, wantHint string }{
			{"tampered", c.base + "?limit=1" + c.filter + "&cursor=" + flipBase64Char(next), "tampering or truncating"},
			{"truncated", c.base + "?limit=1" + c.filter + "&cursor=" + next[:len(next)-6], "tampering or truncating"},
			{"bad-base64", c.base + "?limit=1" + c.filter + "&cursor=%21%21%21not-base64", "tampering or truncating"},
			{"legacy-unsigned", c.base + "?limit=1" + c.filter + "&cursor=" +
				base64RawURL([]byte(encodeKeysetPosition(at(0), ctUUID(500)))), "tampering or truncating"},
		}
		for _, tc := range cases {
			rec := do(t, srv, http.MethodGet, tc.target)
			doc := ctWantProblem(t, rec, http.StatusBadRequest, "cursor")
			if !strings.Contains(doc.Errors[0].Hint, tc.wantHint) {
				t.Errorf("%s %s: hint = %q, want podreťazec %q", c.base, tc.name, doc.Errors[0].Hint, tc.wantHint)
			}
		}
	}
}

// TestReadContractFilterChangeInvalidatesCursor — fp viaže množinu: kurzor
// z iného filtra/sortu MUSÍ padnúť na 400 s hintom na restart stránkovania.
func TestReadContractFilterChangeInvalidatesCursor(t *testing.T) {
	srv := ctServer(t, ctFixtureMany(6))
	cases := []struct {
		name    string
		page1   string
		page2   string
		wantFmt string
	}{
		{"anomalies flow", "/api/v1/anomalies?limit=2&flow=prometheus_node_health", "/api/v1/anomalies?limit=2&flow=loki_app_logs&cursor=", "restart paging from page 1"},
		{"anomalies level", "/api/v1/anomalies?limit=2", "/api/v1/anomalies?limit=2&level=low&cursor=", "restart paging from page 1"},
		{"anomalies since", "/api/v1/anomalies?limit=2", "/api/v1/anomalies?limit=2&since=2026-09-09T07:20:00Z&cursor=", "restart paging from page 1"},
		{"anomalies until", "/api/v1/anomalies?limit=2", "/api/v1/anomalies?limit=2&until=2026-09-09T07:40:00Z&cursor=", "restart paging from page 1"},
		{"problems state", "/api/v1/problems?limit=2", "/api/v1/problems?limit=2&state=active&cursor=", "restart paging from page 1"},
		{"problems priority", "/api/v1/problems?limit=2", "/api/v1/problems?limit=2&priority=P1&cursor=", "restart paging from page 1"},
		{"problems entity_host", "/api/v1/problems?limit=2", "/api/v1/problems?limit=2&entity_host=node-a&cursor=", "restart paging from page 1"},
		{"problems sort", "/api/v1/problems?limit=2", "/api/v1/problems?limit=2&sort=first_seen_at&cursor=", "restart paging from page 1"},
		{"investigations state", "/api/v1/investigations?limit=2", "/api/v1/investigations?limit=2&state=reported&cursor=", "restart paging from page 1"},
		{"investigations verdict", "/api/v1/investigations?limit=2", "/api/v1/investigations?limit=2&verdict=PROVEN&cursor=", "restart paging from page 1"},
		{"investigations problem_id", "/api/v1/investigations?limit=2", "/api/v1/investigations?limit=2&problem_id=" + ctClusterID(0) + "&cursor=", "restart paging from page 1"},
		{"acks kind", "/api/v1/acknowledgements?limit=2", "/api/v1/acknowledgements?limit=2&kind=flow&cursor=", "restart paging from page 1"},
		{"acks expires_before", "/api/v1/acknowledgements?limit=2", "/api/v1/acknowledgements?limit=2&expires_before=2026-09-09T09:00:00Z&cursor=", "restart paging from page 1"},
		{"flows category", "/api/v1/flows?limit=2", "/api/v1/flows?limit=2&category=prometheus&cursor=", "restart paging from page 1"},
	}
	for _, c := range cases {
		env, _ := ctGet200(t, srv, c.page1)
		tok := ctNext(t, env)
		rec := do(t, srv, http.MethodGet, c.page2+tok)
		doc := ctWantProblem(t, rec, http.StatusBadRequest, "cursor")
		if !strings.Contains(doc.Errors[0].Hint, c.wantFmt) {
			t.Errorf("%s: hint = %q, want podreťazec %q", c.name, doc.Errors[0].Hint, c.wantFmt)
		}
	}
}

// TestReadContractOccurrencesCursorIsScopedToFingerprint — kurzor z výskytov
// problému A nesmie prejsť na problém B (inak by sa kronika miešala).
func TestReadContractOccurrencesCursorIsScopedToFingerprint(t *testing.T) {
	f := ctFixtureDefault()
	// problém 1 musí mať viac výskytov, aby strana 1 podpísala kurzor.
	f.anom.occ["fp-beta"] = append(f.anom.occ["fp-beta"], AnomalyRow{
		ID: ctUUID(600), Ts: at(60), Flow: "prometheus_node_health",
		Level: "high", Fingerprint: "fp-beta"})
	f.anom.byID[ctUUID(600)] = f.anom.occ["fp-beta"][2]
	srv := ctServer(t, f)

	env, _ := ctGet200(t, srv, "/api/v1/problems/"+ctProblemID(1)+"/occurrences?limit=2")
	tok := ctNext(t, env)

	rec := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctProblemID(0)+"/occurrences?limit=2&cursor="+tok)
	doc := ctWantProblem(t, rec, http.StatusBadRequest, "cursor")
	if !strings.Contains(doc.Errors[0].Hint, "restart paging from page 1") {
		t.Errorf("cudzí fingerprint kurzor: hint = %q", doc.Errors[0].Hint)
	}
	// ten istý kurzor na vlastnej ceste funguje (mierou je rozdiel oproti 400).
	if ok := do(t, srv, http.MethodGet, "/api/v1/problems/"+ctProblemID(1)+"/occurrences?limit=2&cursor="+tok); ok.Code != http.StatusOK {
		t.Errorf("vlastný kurzor = %d, want 200", ok.Code)
	}
}

// TestReadContractEquivalentRequestsShareCursor — kanonizácia fp je kontrakt:
// explicitná defaulta sortu a iná veľkosť písmen filtra je tá istá množina,
// teda ten istý odtlačok, teda kurzor MUSÍ prejsť.
func TestReadContractEquivalentRequestsShareCursor(t *testing.T) {
	srv := ctServer(t, ctFixtureMany(6))
	env, _ := ctGet200(t, srv, "/api/v1/anomalies?limit=2&flow=prometheus_node_health")
	tok := ctNext(t, env)

	env2, _ := ctGet200(t, srv, "/api/v1/anomalies?limit=2&flow=PROMETHEUS_NODE_HEALTH&cursor="+tok)
	if got := len(envelopeItems(t, env2)); got != 2 {
		t.Fatalf("ekvivalentný filter vidí %d položiek, want 2 (limit platí aj tu)", got)
	}
	if got := ctItem(t, env2, 0)["id"]; got != ctUUID(503) {
		t.Errorf("strana 2 začína na %v, want %s (pokračuje za kurzorom)", got, ctUUID(503))
	}

	penv, _ := ctGet200(t, srv, "/api/v1/problems?limit=2")
	ptok := ctNext(t, penv)
	if _, rec := ctGet200(t, srv, "/api/v1/problems?limit=2&sort=-first_seen_at&cursor="+ptok); rec.Code != http.StatusOK {
		t.Errorf("explicitná defaulta sortu musí zdieľať odtlačok: %d", rec.Code)
	}
}

// TestReadContractUnknownSortRejected — neznáme sort pole = 400 s hintom
// menujúcim povolené hodnoty (len operácie, ktoré sort deklarujú).
func TestReadContractUnknownSortRejected(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	cases := []struct {
		target string
		wantIn string
	}{
		{"/api/v1/problems?sort=last_seen", "first_seen_at"},
		{"/api/v1/problems?sort=NAME", "first_seen_at"},
		{"/api/v1/flows?sort=nope", "name"},
	}
	for _, c := range cases {
		rec := do(t, srv, http.MethodGet, c.target)
		doc := ctWantProblem(t, rec, http.StatusBadRequest, "sort")
		if !strings.Contains(doc.Errors[0].Hint, c.wantIn) ||
			!strings.Contains(doc.Errors[0].Hint, "prefix - sorts descending") {
			t.Errorf("GET %s: hint = %q, want zoznam povolených polí", c.target, doc.Errors[0].Hint)
		}
	}
}

// TestReadContractUndeclaredSortParamIsIgnored — anomalies/investigations/acks
// nemajú v kontrakte sort (store poradie je fixné): parameter sa NESMIE
// ticho interpretovať ako zoradenie (žiadna 400, poradie sa nemení).
func TestReadContractUndeclaredSortParamIsIgnored(t *testing.T) {
	srv := ctServer(t, ctFixtureMany(4))
	base, _ := ctGet200(t, srv, "/api/v1/anomalies")
	with, _ := ctGet200(t, srv, "/api/v1/anomalies?sort=bogus")
	if fmt.Sprint(base["items"]) != fmt.Sprint(with["items"]) {
		t.Error("nedeklarovaný sort musí byť ignorovaný, nie aplikovaný")
	}
	if links := ctLinks(t, with); links["self"] != "/api/v1/anomalies?sort=bogus" {
		t.Errorf("_links.self = %v (self zrkadluje požiadavku)", links["self"])
	}
}

// TestReadContractBadPathUUIDRejected — nekanonické UUID v ceste = 400 s
// hintom na kanonický tvar (x2 tvary: veľké písmená, skrátený reťazec).
func TestReadContractBadPathUUIDRejected(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	good := ctAnomalyID(0)
	bad := []struct {
		name string
		id   string
	}{
		{"uppercase", strings.ToUpper(good)},
		{"prilis kratke", "019a5f47-1d2e-7a4c"},
		{"bez pomlckov", strings.ReplaceAll(good, "-", "")},
		{"nehex", "zzzzzzzz-1d2e-7a4c-9f60-3b1c0d9e2f77"},
		{"prazdne", ""},
		{"biely znak", "%20"},
	}
	paths := []string{"/api/v1/anomalies/", "/api/v1/problems/",
		"/api/v1/investigations/"}
	for _, p := range paths {
		for _, b := range bad {
			target := p + b.id
			rec := do(t, srv, http.MethodGet, target)
			if b.name == "prazdne" || b.name == "biely znak" {
				// prázdny path parameter = iná cesta v routovacej strome (404),
				// nie vstup do handlera — overujeme aspoň že to nie je 200.
				if rec.Code == http.StatusOK {
					t.Errorf("GET %s: 200 na nekanonickú cestu", target)
				}
				continue
			}
			doc := ctWantProblem(t, rec, http.StatusBadRequest, "id")
			if !strings.Contains(doc.Errors[0].Hint, "canonical lowercase UUID") {
				t.Errorf("GET %s (%s): hint = %q", target, b.name, doc.Errors[0].Hint)
			}
		}
	}
	// report cesta zdieľa ten istý validátor path parametra.
	rec := do(t, srv, http.MethodGet, "/api/v1/investigations/"+strings.ToUpper(ctInvID(2))+"/report")
	doc := ctWantProblem(t, rec, http.StatusBadRequest, "id")
	if !strings.Contains(doc.Errors[0].Hint, "canonical lowercase UUID") {
		t.Errorf("report cesta: hint = %q", doc.Errors[0].Hint)
	}
}

// TestReadContractProblemIDFilterMustBeCanonicalUUID — problem_id filter
// (investigations) je UUID: nekanonický tvar = 400 s vlastným hintom.
func TestReadContractProblemIDFilterMustBeCanonicalUUID(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	for _, raw := range []string{"neexistuje", strings.ToUpper(ctClusterID(0)), "019a"} {
		rec := do(t, srv, http.MethodGet, "/api/v1/investigations?problem_id="+raw)
		doc := ctWantProblem(t, rec, http.StatusBadRequest, "problem_id")
		if !strings.Contains(doc.Errors[0].Hint, "canonical lowercase UUID") {
			t.Errorf("problem_id=%s: hint = %q", raw, doc.Errors[0].Hint)
		}
	}
	if rec := do(t, srv, http.MethodGet, "/api/v1/investigations?problem_id="+ctClusterID(0)); rec.Code != http.StatusOK {
		t.Errorf("kanonický problem_id = %d, want 200", rec.Code)
	}
}

// TestReadContractBadTimesRejected — since/until/expires_before mimo
// RFC 3339 = 400 s hintom (každý endpoint s vlastným názvom poľa).
func TestReadContractBadTimesRejected(t *testing.T) {
	srv := ctServer(t, ctFixtureDefault())
	cases := []struct {
		target, field string
	}{
		{"/api/v1/anomalies?since=vcera", "since/until"},
		{"/api/v1/anomalies?until=2026-13-45T99:00:00Z", "since/until"},
		{"/api/v1/anomalies?since=2026-09-09T07:00:00Z&until=bad", "since/until"},
		{"/api/v1/problems?since=09/09/2026", "since"},
		{"/api/v1/investigations?since=nope", "since"},
		{"/api/v1/acknowledgements?expires_before=%20zajtra", "expires_before"},
	}
	for _, c := range cases {
		rec := do(t, srv, http.MethodGet, c.target)
		doc := ctWantProblem(t, rec, http.StatusBadRequest, c.field)
		if !strings.Contains(doc.Errors[0].Hint, "RFC 3339") {
			t.Errorf("GET %s: hint = %q, want RFC 3339", c.target, doc.Errors[0].Hint)
		}
	}
	// platný offset zápis sa parse-ne (ten istý okamih iným zápisom).
	if rec := do(t, srv, http.MethodGet, "/api/v1/anomalies?since=2026-09-09T09:00:00%2B02:00"); rec.Code != http.StatusOK {
		t.Errorf("offset tvar = %d, want 200", rec.Code)
	}
}

// TestReadContractSeamFailureIs500WithoutInternals — chyba seamu = 500
// RFC 9457 bez interných detailov (OpenAPI InternalError).
func TestReadContractSeamFailureIs500WithoutInternals(t *testing.T) {
	f := ctFixtureDefault()
	sentinel := fmt.Errorf("store: pq driver: %s", "very internal message")
	f.anom.fail = sentinel
	f.prob.fail = sentinel
	f.inv.fail = sentinel
	f.ack.fail = sentinel
	f.st.fail = sentinel
	srv := ctServer(t, f)

	for _, target := range []string{
		"/api/v1/anomalies",
		"/api/v1/problems",
		"/api/v1/problems/" + ctProblemID(0) + "/occurrences",
		"/api/v1/investigations",
		"/api/v1/acknowledgements",
		"/api/v1/stats",
	} {
		rec := do(t, srv, http.MethodGet, target)
		ctWantProblem(t, rec, http.StatusInternalServerError, "")
		if strings.Contains(rec.Body.String(), "very internal") ||
			strings.Contains(rec.Body.String(), "pq driver") {
			t.Errorf("GET %s: 500 prezradila internú chybu: %s", target, rec.Body.String())
		}
	}

	// detaily: Get* chyba je tiež 500 (nie 404 — pravdivá diagnóza).
	rec := do(t, srv, http.MethodGet, "/api/v1/anomalies/"+ctAnomalyID(0))
	ctWantProblem(t, rec, http.StatusInternalServerError, "")
}

// TestReadContractCursorGuardWithoutSigningKey — kurzorová route bez
// signing kľúča = 500 SKÔR, než sa počítajú filtre (kultúra cursorGuard).
func TestReadContractCursorGuardWithoutSigningKey(t *testing.T) {
	srv := ctServerPartial(t, ctFixtureDefault(), ctNoCursorKey)
	for _, target := range []string{
		"/api/v1/anomalies?limit=abc", // aj neplatný vstup → 500, nie 400
		"/api/v1/problems",
		"/api/v1/problems/" + ctProblemID(0) + "/occurrences",
		"/api/v1/investigations",
		"/api/v1/acknowledgements",
	} {
		rec := do(t, srv, http.MethodGet, target)
		doc := ctWantProblem(t, rec, http.StatusInternalServerError, "")
		if !strings.Contains(doc.Detail, "GNOT_CURSOR_HMAC_KEY") {
			t.Errorf("GET %s: detail = %q, want menovanie premennej", target, doc.Detail)
		}
		if strings.Contains(rec.Body.String(), string(testCursorKey)) {
			t.Error("500 nesmie prezradiť hodnotu kľúča")
		}
	}
	// detaily a negurzórované ops nie sú dotknuté: stats (bez kurzora) beží.
	if rec := do(t, srv, http.MethodGet, "/api/v1/stats"); rec.Code != http.StatusOK {
		t.Errorf("stats bez kurzora = %d, want 200", rec.Code)
	}
}

// base64RawURL — legacy (nepodpísaný) token: pred migráciou na HMAC bol kurzor
// len base64 pozície a ktokoľvek ho vedel vyrobiť. Musí padnúť na 400.
func base64RawURL(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
