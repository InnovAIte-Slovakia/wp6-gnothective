// requirement S5 — p95 dôkaz výkonnosti read API na syntetickej fixtúre (D16).
//
// UMIESTNENIE (poctivosť, nie zjednodušenie): meria SA REÁLNY zásobník. Test je
// v balíku main a skladá server TÝMI ISTÝMI montážnymi funkciami ako main.serve:
// newHTTPServer (telemetry HTTPMiddleware + api.NewServer/chi), readAPIOptions
// (read seam-y nad reálne Pgx repo), serverExtras (HMAC kurzory), newFlowAck
// (Restore z E-10), newFlowInventory (StateTracker kŕmený funnel-ekvivalentnou
// cestou funnel.go: f.flows.Observe). Jediná náhrada: kernel listener →
// httptest okolo srv.Handler — handler chain ostáva identická; počúvanie
// socketu by k p95 prirátalo len loopback round-trip, nie meranú logiku.
// DB je reálny Postgres (testcontainers postgres:17.10-alpine + migrácie +
// pool — startGoldenSchema, house style internal/store/main_test.go).
// Pool MaxConns=4 (hodnota golden harnessu) — sequential merie na menšom
// pooli ako produkcia, teda konzervatívne.
//
// PORADIE MONTÁŽE kopíruje main.serve: DB → migrácie → fixtúra → inventár →
// FlowAck (Restore E-10) → read adaptéry → HTTP server. Pred perzistenciou
// acks sa newFlowAck NEVOLÁ — jeho revalidačný cyklus by bez timing kontroly
// mazal still-active acks skôr, než vôbec natiahnu (montáž binárky tomuto
// vyhybá rovnakým poradím, nie trikmi).
//
// FIXTÚRA (veľkosť zdokumentovaná; recommendation ≥10 000 E-01 splnená):
//   - E-01: 11 904 riadkov = 10 080 anomálie (720/deň × 14 dní, 6 flowov,
//     2-min kroky, 40 % s findings) + 1 344 CONDITION histórie (30-min kroky,
//     každý flow raz za 60 min → v inventári OFF, pravdivý dlhý histogram)
//   - 480 CONDITION dense (posledné 2 h, 30-s kroky → oba flowy OBSERVED).
//     Riadky GENEROVANÉ → produkčný parser ingest.ParseOrbitLine → produkčné
//     mapovanie pullStoreEvent → produkčná perzistencia repos.Events.Create
//     (žiadna duplikácia parsera, žiadny raw SQL, dedup-hash z produkcie).
//   - 600 distinct fingerprints: abecedné varianty + per-variantná host
//     kotva perf-host-XX.example.com v finding texte (S1 proc kotva #165 by
//     anchorless varianty s flow zrazila na jednu proc identitu — 6 flowov =
//     6 fp; reálna host kotva drží šírku, D2 precedens potlačí proc).
//   - E-02: 600 problémov — first/last/recurrence ODVODENÉ od eventov,
//     states active/stale/muted/resolved, priority_score 0.05..0.95 (cez P-bandy).
//   - E-03/E-03b: 60 klastrov × 3 členovia; E-04: 200 investigácií
//     (reported 120 / investigating 40 / queued 20 / stalled 10 / failed 10);
//     E-05: 4 evidence + E-06: 3 hypotézy na reportovanú; E-07: 120 reportov
//     (markdown ~1.5 kB, verifier verdict pass/fail 3:1 → pass-rate pre D12).
//   - E-10: 42 aktívnych acks (2× cieľ = condition flow → merge do /flows)
//   - 20 expirovaných (filter expires_before má čo odmietnuť).
//
// METÓDA: JEDEN http.Client, SEQUENTIÁLNE požiadavky (žiadna paralelizácia —
// stated), 3 zahrievacie kolá, potom 25 vzoriek na sondu (15 sond / 6 rodín).
// p95 = per-vertex ceil(q·n)-1. AK (p95 < 500 ms) asertovaná PER SONDA aj
// CELOK — žiadne cherry-picking priemerov. Pri prekročení test vypíše čísla;
// fixtúra sa nezmäkčuje.
//
// Docker bez daemonu → SKIP s dôvodom (goldenDBSkipReason); s dockerom BEŽÍ.
// DSN sa nevypisuje (AGENTS.md). Kurzorový HMAC kľúč je testovací literal
// s nízkou entropiou, nikam netečie — nie kredenciál.
package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	perfWindowDays = 14
	perfAnomPerDay = 720 // 2-min krok ⇒ 10 080 anomálnych riadkov
	perfCondHist   = 1344
	perfCondDense  = 480

	perfFPVariants  = 600
	perfClusters    = 60 // × 3 členovia
	perfInvTotal    = 200
	perfInvReported = 120
	perfAcksActive  = 42 // 2× cieľ = flow name → ack merge do /flows je reálny
	perfAcksExpired = 20

	perfWarmupRounds = 3
	perfSamples      = 25
	perfP95Budget    = 500 * time.Millisecond
)

// perfAnomalyFlows — žiadny názov neobsahuje "test" (classifyFlowType by
// poslal event do blacklistu); CONDITION mená sú kanonické kľúče parsera.
var (
	perfAnomalyFlows = []string{
		"loki_app_logs", "llm_log_scan", "tempo_trace_drift",
		"prometheus_metric_anomaly", "k8s_events_watch", "gitops_drift_check",
	}
	perfConditionFlows = []string{"prometheus_node_health", "prometheus_litellm_failed_requests"}
)

// fpVariant — abecedná 2-písmenová varianta (26²=676 > 600); vstupuje do
// desc aj do host kotvy perf-host-XX.example.com. Distinct fp drží anchor
// cesta (#165 S1: anchors ≠ ∅ → templateize fallback sa neuplatní).
func fpVariant(i int) string {
	return string(rune('a'+i/26)) + string(rune('a'+i%26))
}

// perfLine — syntetický orbit riadok (JSONL). withFinding ⇒ status
// anomalies_found + finding s variantným desc a per-variantnou host kotvou
// perf-host-XX.example.com (distinct fp cez anchor cestu; #165).
func perfLine(flow, ts string, i int, withFinding bool) string {
	status, findings, sev := "no_anomalies", "", ""
	if withFinding {
		status = "anomalies_found"
		sev = []string{"info", "warning", "critical"}[i%3]
		// varianta počítaná počítadlom NAJÎZDENÍ (findingNo), nie priamo z i:
		// pri i%600 via zámok i%5×(600≡0 mod 5) stiahol distinct fingerprints
		// na 240 (overené live). Host kotva je per-variantná REÁLNA entita
		// (S1 #165: anchorless + flow by spadol na proc identitu — 1 fp/flow);
		// flow vstupuje do hashu samostatne.
		fn := (i/5)*2 + (i % 5)
		variant := fpVariant(fn % perfFPVariants)
		desc := fmt.Sprintf("error signature variant %s recurring in subsystem alpha on host perf-host-%s.example.com",
			variant, variant)
		findings = `{"severity":"` + sev + `","description":"` + desc +
			`","evidence":"metric crossed threshold on window close"}`
	}
	return fmt.Sprintf(`{"timestamp":%q,"level":"info","logger":"orbit.flows.%s",`+
		`"message":"flow window processed","traceId":"","context":{"flow":%q,"flow_type":"LLM",`+
		`"source":"loki","status":%q,"window_from":%q,"window_to":%q,"log_lines_analyzed":184,`+
		`"max_finding_severity":%q,"summary":"perf fixture window","findings":[%s]}}`,
		ts, flow, flow, status, ts, ts, sev, findings)
}

// perfConditionLine — CONDITION riadok (inventár flowov).
func perfConditionLine(flow, ts string) string {
	return fmt.Sprintf(`{"timestamp":%q,"level":"info","logger":"orbit.flows.%s",`+
		`"message":"condition threshold crossed","traceId":"","context":{"flow":%q,`+
		`"flow_type":"CONDITION","source":"prometheus","status":"condition_breach",`+
		`"window_from":%q,"window_to":%q,"log_lines_analyzed":0,"max_finding_severity":"warning",`+
		`"summary":"condition metric above limit","findings":[]}}`, ts, flow, flow, ts, ts)
}

// fpStat — agregácia E-02 odvodená od eventov (žiadne nezávislé čísla).
type fpStat struct {
	first, last time.Time
	count       int32
}

// perfFixture — identifikátory sond.
type perfFixture struct {
	start, end     time.Time
	anomalyID      string // E-01 s findings (detail D2)
	problemID      string // člen klastra (prvých 180), recurrence ≥5 (D4+D5)
	investReportID string // reported s reportom (D7+D8)
	flowName       string
}

// seedReadAPIFixture — natiahne fixtúru produkčnými cestami; vráti sondové ID.
// Inštanciu trackeru VOLAJÚCI drží až do konca testu (montáž servera).
func seedReadAPIFixture(ctx context.Context, t *testing.T, repos store.Repos) (*triage.StateTracker, perfFixture) {
	t.Helper()

	start := time.Now().UTC().Add(-perfWindowDays * 24 * time.Hour).Truncate(time.Minute)
	now := time.Now().UTC()
	appCfg := perfConfig()
	tracker := newFlowInventory(appCfg)
	fpStats := map[string]*fpStat{}
	probeAnomaly := ""

	put := func(line string) (domain.OrbitEvent, store.OrbitEvent) {
		t.Helper()
		res, err := ingest.ParseOrbitLine(line)
		if err != nil {
			t.Fatalf("ParseOrbitLine: %v", err)
		}
		if res.Truncated {
			t.Fatalf("riadok padol do salvage vetvy (fixtúra musí byť kanonická): %.80s", line)
		}
		stored := pullStoreEvent(res.Event)
		ins, err := repos.Events.Create(ctx, stored)
		if err != nil || !ins {
			t.Fatalf("Events.Create inserted=%v err=%v", ins, err)
		}
		return res.Event, stored
	}

	// (1) anomálie: 10 080 ks, 2-min krok; findings každá 2. z 5 (40 %);
	//     varianta = poradové číslo findings %600 → presne 600 distinct fingerprints.
	for i := 0; i < perfWindowDays*perfAnomPerDay; i++ {
		ts := start.Add(time.Duration(i) * 2 * time.Minute)
		withFinding := i%5 < 2
		ev, stored := put(perfLine(perfAnomalyFlows[i%len(perfAnomalyFlows)],
			ts.Format(time.RFC3339), i, withFinding))
		if withFinding {
			fp := triage.Fingerprint(ev)
			st, ok := fpStats[fp]
			if !ok {
				st = &fpStat{first: ev.Timestamp}
				fpStats[fp] = st
			}
			st.last = ev.Timestamp
			st.count++
			probeAnomaly = uuidText(stored.ID)
		}
	}

	// (2) CONDITION história: 1 344 ks po 30 min (flowy sa striedajú, teda
	//    každý flow 60 min → nad SilenceAfter → v inventári OFF — pravdivý
	//    dlhý histogram trendu).
	for j := 0; j < perfCondHist; j++ {
		ts := start.Add(time.Duration(j)*30*time.Minute + time.Minute)
		ev, _ := put(perfConditionLine(perfConditionFlows[j%len(perfConditionFlows)],
			ts.Format(time.RFC3339)))
		tracker.Observe(triage.FlowEventFromOrbit(ev, triage.Fingerprint(ev)))
	}
	// (3) CONDITION dense: posledné 2 h po 30 s → každý flow 60 s < 5 min
	//     SilenceAfter → oba flowy OBSERVED (detail a ack merge majú živý stav).
	for d := 0; d < perfCondDense; d++ {
		ts := now.Add(-2 * time.Hour).Add(time.Duration(d) * 30 * time.Second)
		ev, _ := put(perfConditionLine(perfConditionFlows[d%len(perfConditionFlows)],
			ts.Format(time.RFC3339Nano)))
		tracker.Observe(triage.FlowEventFromOrbit(ev, triage.Fingerprint(ev)))
	}

	fx := perfFixture{start: start, end: now, anomalyID: probeAnomaly,
		flowName: perfConditionFlows[0]}
	fx.problemID = seedProblems(ctx, t, repos, fpStats)
	seedClustersAndInvestigations(ctx, t, repos)
	fx.investReportID = seedReports(ctx, t, repos)
	seedAcks(ctx, t, repos)
	return tracker, fx
}

// perfConfig — konfigurácia montáže identicalká ceste main.serve navonok
// (IngestInterval viazaná normou 5 min; cursor kľúč testový literal).
func perfConfig() config.Config {
	return config.Config{
		IngestInterval:              5 * time.Minute,
		MaxConcurrent:               2,
		AckTTLMaxHours:              96,
		TriageAckRevalidate:         time.Hour,
		TriageAvgInvestigationHours: 0.5,
		CursorHMACKey:               []byte("gnot-perf-test-cursor-key"),
	}
}

// seedProblems — E-02 z fpStats (deterministické poradie podľa first_seen);
// vráti ID problému s maximálnou recurrentiou SPOMEDZI prvých 180 (tí sú
// členmi klastrov → sonda detail má cluster join aj occurrences ≥5).
func seedProblems(ctx context.Context, t *testing.T, repos store.Repos, stats map[string]*fpStat) string {
	t.Helper()
	if len(stats) < perfFPVariants-20 {
		t.Fatalf("fingerprints %d < očakávaných ~%d — fixtúra skolabovala na jediný kľúč (anchor/parser kolaps)",
			len(stats), perfFPVariants)
	}
	fps := make([]string, 0, len(stats))
	for fp := range stats {
		fps = append(fps, fp)
	}
	sort.Slice(fps, func(i, j int) bool {
		a, b := stats[fps[i]], stats[fps[j]]
		return a.first.Before(b.first) || (a.first.Equal(b.first) && fps[i] < fps[j])
	})
	states := []string{"active", "active", "active", "stale", "muted", "resolved"}
	best, bestCnt, bestFP := "", int32(0), ""
	for idx, fp := range fps {
		st := stats[fp]
		score := 0.05 + float64(idx%19)*0.05 // 0.05..0.95 naprieč P-bandmi
		p := store.ProblemInstance{
			ID: store.NewID(), Fingerprint: fp, State: states[idx%len(states)],
			SeverityMedian: store.Text([]string{"info", "warning", "critical"}[idx%3]),
			Anchors: []byte(`[{"type":"host","value":"perf-host-` + fpVariant(idx) +
				`"}]`), // []domain.Anchor tvar (readapi.go decodeAnchors)
			FirstSeen: st.first, LastSeen: st.last, LastChange: st.first,
			RecurrenceCount: st.count, PriorityScore: &score,
		}
		if err := repos.Problems.Create(ctx, p); err != nil {
			t.Fatalf("Problems.Create %s: %v", fp[:8], err)
		}
		if idx < perfClusters*3 && st.count > bestCnt {
			best, bestCnt, bestFP = uuidText(p.ID), st.count, fp
		}
	}
	if bestCnt < 5 {
		t.Fatalf("najrecurrentnejší klasterový problém (%s) má len %d výskytov — occurrences sonda nemá čo merať",
			bestFP[:8], bestCnt)
	}
	return best
}

// seedClustersAndInvestigations — E-03/E-03b (60 klastrov × 3 členovia z
// prvých 180 problémov podľa first_seen) + E-04 (200 investigácií na
// rotujúce klastre, distribúcia states podľa hlavičky).
func seedClustersAndInvestigations(ctx context.Context, t *testing.T, repos store.Repos) {
	t.Helper()
	probRead, ok := repos.Problems.(store.ProblemReadRepository)
	if !ok {
		t.Fatal("Problems repo nesú ProblemReadRepository (strana S1 assert zlyhal)")
	}
	rows, err := probRead.ListProblems(ctx, store.ProblemQuery{
		Limit: int32(perfClusters * 3), Ascending: true,
	})
	if err != nil || len(rows) < perfClusters*3 {
		t.Fatalf("strana prých %d problémov: n=%d err=%v", perfClusters*3, len(rows), err)
	}

	now := time.Now().UTC()
	clusterIDs := make([]pgtype.UUID, 0, perfClusters)
	for ci := 0; ci < perfClusters; ci++ {
		cl := store.ProblemCluster{
			ID: store.NewID(), Category: []string{"host", "net", "llm", "k8s"}[ci%4],
			SharedAnchors: []byte(`[{"type":"` + []string{"host", "host", "svc", "k8s"}[ci%4] +
				`","value":"perf-host-` + fpVariant(ci) + `"}]`),
			CreatedAt: now.Add(-time.Duration(perfClusters-ci) * time.Hour),
			UpdatedAt: now,
		}
		if err := repos.Clusters.Create(ctx, cl); err != nil {
			t.Fatalf("Clusters.Create: %v", err)
		}
		for mi := 0; mi < 3; mi++ {
			if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
				ClusterID: cl.ID, ProblemInstanceID: rows[ci*3+mi].ID, MergedAt: cl.CreatedAt,
			}); err != nil {
				t.Fatalf("AddMember: %v", err)
			}
		}
		clusterIDs = append(clusterIDs, cl.ID)
	}

	states := perfInvestigationStates()
	for k := 0; k < perfInvTotal; k++ {
		inv := store.Investigation{
			ID: store.NewID(), ProblemClusterID: clusterIDs[k%perfClusters],
			State: states[k], Attempt: int32(k%2 + 1),
			StartedAt:  store.TstzOr(now.Add(-time.Duration(k+1) * 17 * time.Minute)),
			AgentModel: store.Text("gpt-4o-mini"), TokenCost: int64(4000 + 131*k),
			FallbackUsed: []byte(`[]`), Budget: []byte(`{}`),
			BudgetUsed: []byte(`{"tokens": 3200}`),
		}
		if states[k] == "reported" || states[k] == "failed" {
			inv.FinishedAt = store.TstzOr(now.Add(-time.Duration(k) * 15 * time.Minute))
		}
		if states[k] == "stalled" {
			inv.StallReason = store.Text("budget_wall")
		}
		if err := repos.Investigations.Create(ctx, inv); err != nil {
			t.Fatalf("Investigations.Create: %v", err)
		}
	}
}

// perfInvestigationStates — distribúcia states pre E-04 (hlavička súboru).
func perfInvestigationStates() []string {
	st := make([]string, 0, perfInvTotal)
	add := func(s string, n int) {
		for i := 0; i < n; i++ {
			st = append(st, s)
		}
	}
	add("reported", perfInvReported)
	add("investigating", 40)
	add("queued", 20)
	add("stalled", 10)
	add("failed", perfInvTotal-perfInvReported-70)
	return st
}

// seedReports — E-05/E-06/E-07 pre reportovacie investigácie; vráti ID
// reportovanej investigácie (detail + report sonda).
func seedReports(ctx context.Context, t *testing.T, repos store.Repos) string {
	t.Helper()
	invRead, ok := repos.Investigations.(store.InvestigationReadRepository)
	if !ok {
		t.Fatal("Investigations repo nesú InvestigationReadRepository")
	}
	rows, err := invRead.ListInvestigations(ctx, store.InvestigationQuery{
		State: "reported", Limit: perfInvReported,
	})
	if err != nil || len(rows) == 0 {
		t.Fatalf("reported investigácie: n=%d err=%v", len(rows), err)
	}
	md := "# Vyšetrovací report (perf fixtúra)\n\n" +
		repeatLine("Root cause: pretečenie bufferu na endpointe, korelácia s nasadením. ", 24) + "\n"
	for i, inv := range rows {
		seedEvidenceHypotheses(ctx, t, repos, inv.ID, i)
		verdict, status := "pass", "PROVEN"
		if i%4 == 3 {
			verdict, status = "fail", "UNRESOLVED"
		}
		rep := store.Report{
			ID: store.NewID(), InvestigationID: inv.ID, RootCauseStatus: status,
			Confidence:      store.F8(0.6 + float64(i%30)/100.0),
			Markdown:        md,
			JSON:            []byte(`{"root_cause":"buffer overflow","verdict":"` + verdict + `"}`),
			VerifierVerdict: store.Text(verdict),
			CreatedAt:       time.Now().UTC().Add(-time.Duration(i) * 12 * time.Minute),
		}
		if err := repos.Reports.Create(ctx, rep); err != nil {
			t.Fatalf("Reports.Create: %v", err)
		}
	}
	return uuidText(rows[0].ID)
}

// seedEvidenceHypotheses — 4× E-05 + 3× E-06 na investigáciu.
func seedEvidenceHypotheses(ctx context.Context, t *testing.T, repos store.Repos,
	invID pgtype.UUID, i int) {
	t.Helper()
	evIDs := make([]pgtype.UUID, 0, 4)
	for e := 0; e < 4; e++ {
		ev := store.Evidence{
			ID: store.NewID(), InvestigationID: invID,
			Tool:       []string{"loki_query", "prometheus_query", "trace_search", "deploy_log"}[e],
			Query:      fmt.Sprintf("perf fixture query %d/%d", i, e),
			Ts:         time.Now().UTC().Add(-time.Duration(i*7+e) * time.Minute),
			RawResult:  []byte(`{"lines":128,"fixture":true}`),
			ResultHash: fmt.Sprintf("perfhash%04d%02d", i, e),
		}
		if err := repos.Evidence.Create(ctx, ev); err != nil {
			t.Fatalf("Evidence.Create: %v", err)
		}
		evIDs = append(evIDs, ev.ID)
	}
	statuses := []string{"PROVEN", "ELIMINATED", "UNRESOLVED"}
	for h := 0; h < 3; h++ {
		hyp := store.Hypothesis{
			ID: store.NewID(), InvestigationID: invID, Ord: int32(h + 1),
			Text: fmt.Sprintf("H%d hypotéza fixtúry %d", h+1, i), Status: statuses[h],
			EvidenceIDs: evIDs[:h+1],
		}
		if h == 0 {
			hyp.Reason = store.Text("korelácia časová aj entitová")
		}
		if err := repos.Hypotheses.Create(ctx, hyp); err != nil {
			t.Fatalf("Hypotheses.Create: %v", err)
		}
	}
}

func repeatLine(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}

// seedAcks — E-10: 40 aktívnych + 2 s cieľom = condition flow mená (kind flow,
// ack merge do /flows) + 20 expirovaných (filter expires_before + ListActive
// okno majú čo odmietnuť).
func seedAcks(ctx context.Context, t *testing.T, repos store.Repos) {
	t.Helper()
	now := time.Now().UTC()
	kinds := []string{"flow", "problem"}
	for i := 0; i < perfAcksActive+perfAcksExpired; i++ {
		exp := now.Add(time.Duration(24+2*i) * time.Hour)
		if i >= perfAcksActive {
			exp = now.Add(-time.Duration(i-perfAcksActive+1) * 24 * time.Hour)
		}
		target, kind := fmt.Sprintf("perf-target-%02d", i), kinds[i%2]
		if i >= perfAcksActive-2 && i < perfAcksActive {
			target, kind = perfConditionFlows[i-(perfAcksActive-2)], "flow"
		}
		ack := store.Acknowledgement{
			ID: store.NewID(), Kind: kind, Target: target,
			TTLHours: int32(24 + i%72), CreatedBy: "perf-fixture", ExpiresAt: exp,
		}
		if i%3 == 0 {
			ack.Note = store.Text("perf fixtúra — nie produkčný mut")
		}
		if err := repos.Acks.Create(ctx, ack); err != nil {
			t.Fatalf("Acks.Create: %v", err)
		}
	}
}

func TestReadAPIP95FixturePerf(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("Docker/Postgres nedostupný — p95 sa meria na reálnom zásobníku: %s", reason)
	}
	seedT0 := time.Now()

	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := t.Context()

	appCfg := perfConfig()
	tracker, fx := seedReadAPIFixture(ctx, t, repos)
	t.Logf("fixtúra natiahnutá za %s (E-01 %d, E-02 ~%d, E-04 %d, E-07 %d, E-10 %d)",
		time.Since(seedT0).Round(time.Millisecond),
		perfWindowDays*perfAnomPerDay+perfCondHist+perfCondDense,
		perfFPVariants, perfInvTotal, perfInvReported, perfAcksActive+perfAcksExpired)

	transport, err := newMetricTransport()
	if err != nil {
		t.Fatalf("newMetricTransport: %v", err)
	}
	tel, err := telemetry.Init(ctx, testTelConfig(),
		telemetry.WithMetricReader(transport.reader),
		telemetry.WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	metrics, err := telemetry.NewMetrics(tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	// FlowAck AŽ po perzistencii acks — Restore číta E-10 ako pri bootu
	// binárky; revalidačný goroutine tak nikdy nevidí polovične natiahnutú
	// tabuľu (dôvod poradia: hlavička súboru).
	flowAck, err := newFlowAck(ctx, appCfg, pool, metrics, discardLogger())
	if err != nil {
		t.Fatalf("newFlowAck (Restore z E-10): %v", err)
	}

	readOpts, err := readAPIOptions(repos, appCfg.Runtime(), appCfg.TriageAvgInvestigationHours)
	if err != nil {
		t.Fatalf("readAPIOptions: %v", err)
	}
	srv := newHTTPServer(tel,
		domain.Config{Version: domain.ServiceVersion, IngestInterval: appCfg.IngestInterval,
			MaxConcurrent: appCfg.MaxConcurrent},
		transport.handler, tracker, flowAck, flowAck,
		append(serverExtras(appCfg, discardLogger(), true, repos.Idempotency, repos.Audit), readOpts...)...)

	// Reálny handler chain, len bez kernel listenera (zdokumentované v hlavičke).
	tsrv := httptest.NewUnstartedServer(srv.Handler)
	tsrv.Start()
	defer tsrv.Close()

	probes := perfProbes(fx)
	warmupPerf(t, tsrv.Client(), tsrv.URL, probes)
	measurePerf(t, tsrv.Client(), tsrv.URL, probes)
}

// perfProbes — 15 sond naprieč 6 endpoint rodinami (D1..D12).
func perfProbes(fx perfFixture) []perfProbe {
	since := fx.start.Add(24 * time.Hour).Format(time.RFC3339)
	return []perfProbe{
		{"anomalies/list", "/api/v1/anomalies", ""},
		{"anomalies/list-filtered", "/api/v1/anomalies?limit=50&flow=loki_app_logs&since=" + since, ""},
		{"anomalies/detail", "/api/v1/anomalies/" + fx.anomalyID, ""},
		{"problems/list-heavy", "/api/v1/problems?limit=200", ""},
		{"problems/list-filtered", "/api/v1/problems?limit=50&state=active&since=" + since, ""},
		{"problems/detail", "/api/v1/problems/" + fx.problemID, ""},
		{"problems/occurrences", "/api/v1/problems/" + fx.problemID + "/occurrences?limit=50", ""},
		{"investigations/list", "/api/v1/investigations?limit=50", ""},
		{"investigations/list-filtered", "/api/v1/investigations?limit=50&state=reported", ""},
		{"investigations/detail", "/api/v1/investigations/" + fx.investReportID, ""},
		{"investigations/report", "/api/v1/investigations/" + fx.investReportID + "/report", "application/json"},
		{"acks/list", "/api/v1/acknowledgements?limit=200", ""},
		{"stats/days14", "/api/v1/stats?days=14", ""},
		{"flows/list", "/api/v1/flows", ""},
		{"flows/detail", "/api/v1/flows/" + fx.flowName, ""},
	}
}

// perfProbe — jedna GET sonda (cesta + voliteľný Accept header).
type perfProbe struct {
	name   string
	path   string
	accept string
}

func warmupPerf(t *testing.T, c *http.Client, base string, probes []perfProbe) {
	t.Helper()
	for r := 0; r < perfWarmupRounds; r++ {
		for _, p := range probes {
			code, body := perfGET(t, c, base, p)
			if code != http.StatusOK {
				t.Fatalf("zahrievanie %s → HTTP %d (telo: %.400s) — sonda musí byť 200, inak meranie klame",
					p.name, code, body)
			}
		}
	}
}

// measurePerf — 25 sekvenčných vzoriek na sondu; p95 per sonda + celkovo.
func measurePerf(t *testing.T, c *http.Client, base string, probes []perfProbe) {
	t.Helper()
	all := make([]time.Duration, 0, perfSamples*len(probes)) // prealloc (advisory)
	worstName, worstP95 := "", time.Duration(0)
	for _, p := range probes {
		samples := make([]time.Duration, 0, perfSamples)
		for i := 0; i < perfSamples; i++ {
			t0 := time.Now()
			code, body := perfGET(t, c, base, p)
			if code != http.StatusOK {
				t.Fatalf("%s → HTTP %d počas merania (telo: %.400s)", p.name, code, body)
			}
			samples = append(samples, time.Since(t0))
		}
		p95 := percentile(samples, 0.95)
		t.Logf("p95 %-26s mediana %8s  p95 %8s  max %8s  (n=%d)",
			p.name, percentile(samples, 0.5).Round(time.Microsecond),
			p95.Round(time.Microsecond),
			slices.Max(samples).Round(time.Microsecond), perfSamples)
		if p95 > worstP95 {
			worstName, worstP95 = p.name, p95
		}
		all = append(all, samples...)
	}
	overall := percentile(all, 0.95)
	t.Logf("CELKO p95 cez %d vzoriek = %s (rozpočet %s); najhoršia sonda: %s p95 %s",
		len(all), overall.Round(time.Microsecond), perfP95Budget, worstName, worstP95)
	if overall >= perfP95Budget {
		t.Errorf("AK porušená: celkové p95 %s >= %s (najhoršia sonda %s)", overall, perfP95Budget, worstName)
	}
	if worstP95 >= perfP95Budget {
		t.Errorf("AK porušená: p95 najhoršej sondy %s (%s) >= %s", worstP95, worstName, perfP95Budget)
	}
}

// perfGET — jeden GET; telo úplne prečítané (latencia drží aj sériáciu JSON).
// Telo sa vracia aj pri 200 (volajúci zahodí); pri error kóde telo nesie
// RFC 9457 detail — bez neho by 500 bola na diagnostiku bezmocná.
func perfGET(t *testing.T, c *http.Client, base string, p perfProbe) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+p.path, nil)
	if err != nil {
		t.Fatalf("request %s: %v", p.name, err)
	}
	if p.accept != "" {
		req.Header.Set("Accept", p.accept)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", p.name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("čítanie tela %s: %v", p.name, err)
	}
	return resp.StatusCode, string(body)
}

// percentile — per-vertex ceil(q·n)-1 (konzervatívnejšie ako lineárna interpolácia).
func percentile(samples []time.Duration, q float64) time.Duration {
	s := append([]time.Duration(nil), samples...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	idx := int(math.Ceil(q*float64(len(s)))) - 1
	return s[idx]
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
