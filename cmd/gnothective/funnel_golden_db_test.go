// Golden replay funnela nad REÁLNYM Postgresom (requirement).
//
// Dokazuje AC, ktoré faky nedokážu:
//
//	AC1 — perzistentná identita: per-finding fingerprint sa uloží do E-02
//	      tak, ako ho počíta triage (dedup index nezahodí druhý zápis),
//	AC2 — GET /api/v1/flows je reálny: zdieľaný StateTracker naplnený funnelom
//	      plní api.FlowInventory BEZ zmeny v api vrstve ( compile-proof nižšie),
//	AC3 — opakovaný tick je idempotentný (žiadne duplicitné zlučovacie hrany),
//	      priority_score je zapísaný a bandy idú do počítadla s bounded labelom.
//
// Kŕmi sa golden setom testdata/ (ten istý loader ako triage golden dataset —
// pravidlo 1: dokazovať na nameraných dátach, nie na vymyslených).
//
// Docker nie je tvrdá závislosť: bez daemona sa test SKIPNE s dôvodom na
// stderr (rovnaká kultúra ako internal/store/main_test.go). DSN sa nevypisuje.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/testutil/golden"
)

// AC2 compile-proof: inventár, ktorý funnel napĺňa, plní čítací seam API.
// Ak by StateTracker o toto pole prišiel, nenarukuje sa API — nenarukuje sa
// tento test (a API by ostalo ticho bez dát, čo je práve ten defect).
var _ api.FlowInventory = (*triage.StateTracker)(nil)

const (
	// goldenEnvTestdataDir — golden setRepo-root testdata/ (real_*.json).
	goldenEnvTestdataDir = "../../testdata"

	// goldenEnvConditionFlow — fixing CONDITION flowu chýba v testdata/
	// (set obsahuje LLM, REGEX a TEST). AC2 ho vyžaduje, preto sa syntetizuje
	// v teste — NIE prídnim súborom do testdata/, ktorý by menil počítadlá
	// iných testov (golden_dataset_test.go iteruje priečinok).
	goldenEnvConditionFlow = "prometheus_node_health"

	// goldenEnvSetupTimeout — strop na stiahnutie obrazu + štart + migrácie.
	goldenEnvSetupTimeout = 8 * time.Minute
	// goldenEnvQueryTimeout — strop na jeden DB zásah testu.
	goldenEnvQueryTimeout = 30 * time.Second
)

// TestFunnelGoldenDBReplay — replay celej fixtúry celým funnelom nad migrovanou
// schémou (E-01..E-14) a následné L3/L4 ticky.
func TestFunnelGoldenDBReplay(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("Docker/Postgres nedostupný — AC1/AC2/AC3 vyžadujú reálnu schému: %s", reason)
	}

	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)

	dsnEvents, counts, err := golden.LoadDir(goldenEnvTestdataDir)
	if err != nil {
		t.Fatalf("golden.LoadDir(%s): %v", goldenEnvTestdataDir, err)
	}
	events := make([]domain.OrbitEvent, 0, len(dsnEvents))
	for _, ev := range dsnEvents {
		// salvage riadky (Truncated) sem nepatria: AC sa viaže na kanonickú
		// cestu parsera, nie na recovery vetvu
		if ev.Flow == "" || ev.Truncated {
			continue
		}
		events = append(events, ev)
	}
	if len(events) == 0 || counts.Findings == 0 {
		t.Fatalf("fixtúra je prázdna: %d eventov, %d findings — AC nemá čo dokazovať",
			len(events), counts.Findings)
	}

	tgt := newBareTarget(t)
	metrics, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("telemetry.NewMetrics: %v", err)
	}
	tracker := triage.NewStateTracker(triage.StateTrackerConfig{})
	f := newFunnel(triage.DefaultL1Channels(), tracker, nil, repos, metrics, discardLogger())

	// "teraz" sa odvodzuje od dát (nie od hodín stroka): percentilové okno
	// aj novelty komponent potom nesúperia s vekom fixtúry.
	now := latestEventTime(events).Add(time.Minute)

	ctx := t.Context()
	for _, ev := range events {
		f.processEvent(ctx, ev)
	}
	// AC2 vstup: fixing CONDITION flowu v testdata/ nie je (vid konštanta)
	f.processEvent(ctx, conditionEventFixture(now))

	// -- AC1: perzistencia identity -----------------------------------------
	rows := goldenActiveRows(t, ctx, repos)
	want := wantFindingFingerprints(events, triage.DefaultL1Channels())
	if len(rows) == 0 {
		t.Fatal("E-02 je prázdny — funnel nič neperzistoval")
	}
	if len(rows) != len(want) {
		t.Errorf("inštancií = %d, očakávam %d (per-finding dedup, fixtúra %d findings z %d eventov)",
			len(rows), len(want), counts.Findings, len(events))
	}
	seenFP := make(map[string]bool, len(rows))
	for _, p := range rows {
		if seenFP[p.Fingerprint] {
			t.Errorf("duplicitný fingerprint %s — E-02 by mal dedupnúť (dedup index neplatí)", p.Fingerprint[:8])
		}
		seenFP[p.Fingerprint] = true
		if !want[p.Fingerprint] {
			t.Errorf("inštancia %s nemá v fixtúre zdroj (fingerprint sa nepočíta rovnako ako v core)",
				p.Fingerprint[:8])
		}
		if p.State != funnelStateActive {
			t.Errorf("state = %q, očakávam %q", p.State, funnelStateActive)
		}
		var an []domain.Anchor
		if err := json.Unmarshal(p.Anchors, &an); err != nil {
			t.Errorf("anchors %s: neplatné jsonb (%v): %s", p.Fingerprint[:8], err, string(p.Anchors))
		}
		if !p.SeverityMedian.Valid || p.SeverityMedian.String == "" {
			t.Errorf("severity_median prázdna (%s)", p.Fingerprint[:8])
		}
		if p.LastSeen.Before(p.FirstSeen) {
			t.Errorf("last_seen pred first_seen (%s)", p.Fingerprint[:8])
		}
	}

	// replay tej istej sady NESMIE pridať inštancie (dedup index v DB)
	for _, ev := range events {
		f.processEvent(ctx, ev)
	}
	if again := goldenActiveRows(t, ctx, repos); len(again) != len(rows) {
		t.Errorf("po replay inštancií = %d, očakávam %d (dedup musí držať nad reálnym indexom)",
			len(again), len(rows))
	}

	// -- AC2: inventár flowov pre API ---------------------------------------
	flows := tracker.ListFlows()
	if len(flows) == 0 {
		t.Fatal("StateTracker inventár je prázdny — GET /api/v1/flows by vracal prázdnu množinu")
	}
	rec, ok := tracker.FlowByName(goldenEnvConditionFlow)
	if !ok {
		t.Fatalf("CONDITION flow %q nie je v inventári (vetva L1StateTrack nezapísala)",
			goldenEnvConditionFlow)
	}
	if rec.FlowType != domain.FlowTypeCondition {
		t.Errorf("flow_type = %q, očakávam %q", rec.FlowType, domain.FlowTypeCondition)
	}

	// -- AC3: L3/L4 tick + idempotencia --------------------------------------
	pairs := goldenMergePairs(rows)
	t.Logf("fixtúra %d eventov / %d findings → inštancií %d (očakávaných %d), korelačných párov %d",
		len(events), counts.Findings, len(rows), len(want), pairs)

	f.recomputeTick(ctx, now)
	ex1 := parseExposition(t, tgt.scrape(t))
	scores1 := goldenScores(t, ctx, repos)
	merged1 := counterTotal(t, ex1, telemetry.MetricFunnelL3MergedTotal)
	members1 := goldenClusterRows(t, ctx, repos)

	for _, p := range scores1 {
		if p.PriorityScore == nil {
			t.Errorf("%s: priority_score NULL po L4 ticku", p.Fingerprint[:8])
			continue
		}
		if *p.PriorityScore < 0 || *p.PriorityScore > 1 {
			t.Errorf("%s: priority_score = %v mimo <0,1>", p.Fingerprint[:8], *p.PriorityScore)
		}
	}
	if bands := counterTotal(t, ex1, telemetry.MetricFunnelL4BandsTotal); bands < float64(len(scores1)) {
		t.Errorf("%s = %v, očakávam aspoň %v (každá inštancia skórovaná)",
			telemetry.MetricFunnelL4BandsTotal, bands, len(scores1))
	}
	// korelácia musí perzistovať presne to, čo tvrdí predikát core
	if pairs > 0 {
		if members1 < 2 {
			t.Errorf("predikát našiel %d korelujúcich párov, ale členov kôp je %d — L3 neperzistoval",
				pairs, members1)
		}
	}
	t.Logf("po ticku: členov kôp %d, l3_merged %v, l4_bands %v",
		members1, merged1, counterTotal(t, ex1, telemetry.MetricFunnelL4BandsTotal))

	f.recomputeTick(ctx, now)
	ex2 := parseExposition(t, tgt.scrape(t))
	if members2 := goldenClusterRows(t, ctx, repos); members2 != members1 {
		t.Errorf("členov kôp po druhom ticku = %d, očakávam %d (AC3 idempotencia)", members2, members1)
	}
	if got := counterTotal(t, ex2, telemetry.MetricFunnelL3MergedTotal); got != merged1 {
		t.Errorf("%s = %v po druhom ticku, očakávam %v (idempotencia AC3)",
			telemetry.MetricFunnelL3MergedTotal, got, merged1)
	}
	for _, s := range ex2.samplesNamed(telemetry.MetricFunnelL4BandsTotal) {
		if _, bad := s.labels["flow"]; bad {
			t.Errorf("band počítadlo emituje flow label (kardinalita): %v", s.labels)
		}
	}

	// L4 nesmie byť jediná cesta, ktorá píše do E-02: recidíva po ticku
	// musí skóre ponechať (Update prepisuje celý riadok).
	f.processEvent(ctx, firstFullTriageEvent(events))
	if after := goldenScores(t, ctx, repos); len(after) != len(scores1) {
		t.Errorf("po recidíve inštancií = %d, očakávam %d", len(after), len(scores1))
	} else {
		for _, p := range after {
			if p.PriorityScore == nil {
				t.Errorf("%s: recidíva zmazala priority_score", p.Fingerprint[:8])
			}
		}
	}
}

// ----------------------------------------------------------------- pomôcky --

// goldenDBSkipReason — "" = Dockery sú použiteľné, inak dôvod na skip.
// Sonduje sa CLI (nie sock), aby bol dôvod v logu CI čitateľný.
func goldenDBSkipReason(ctx context.Context) string {
	// CI bez docker socketu: postgres service + GNOT_TEST_DB_DSN —
	// externý DSN mód nahrádza testcontainers, testy sa NESKIPUJÚ.
	if externalTestDBDSN() != "" {
		return ""
	}
	bin, err := exec.LookPath("docker")
	if err != nil {
		return "docker CLI nie je v PATH"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, bin, "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker daemon neodpovedal (%s): %v", strings.TrimSpace(string(out)), err)
	}
	return ""
}

// startGoldenSchema — testcontainers Postgres + migrovaná schéma + pool.
// DSN sa nikde nevypisuje (AGENTS.md); do logu ide len verzia schémy.
func startGoldenSchema(t *testing.T) *pgxpool.Pool {
	t.Helper()

	// Externý DSN (CI service) má prednosť — žiadny docker socket v CI.
	if externalTestDBDSN() != "" {
		return provisionExternalGoldenPool(t)
	}

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	// Bez WithUsername/WithPassword → modul použije vlastné defaulty,
	// v repozitári teda nie je žiadny kredenčný literal (gitleaks).
	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_funnel_test"),
		postgres.BasicWaitStrategies(),
	)
	if ctr != nil {
		t.Cleanup(func() {
			termCtx, termCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer termCancel()
			if terr := ctr.Terminate(termCtx); terr != nil {
				t.Errorf("terminate container: %v", terr)
			}
		})
	}
	if err != nil {
		t.Fatalf("postgres container (obraz %s): %v", image, err)
	}

	dsn, err := ctr.ConnectionString(setupCtx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	t.Logf("postgres %s pripravený, schéma v%d", image, version)

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-funnel-tests",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// goldenActiveRows — active inštancie (limit je povinný, repo si vypýta >0).
func goldenActiveRows(t *testing.T, ctx context.Context, repos store.Repos) []store.ProblemInstance {
	t.Helper()
	ctx2, cancel := context.WithTimeout(ctx, goldenEnvQueryTimeout)
	defer cancel()
	rows, err := repos.Problems.ListByState(ctx2, string(domain.ProblemActive), 500)
	if err != nil {
		t.Fatalf("ListByState(active): %v", err)
	}
	return rows
}

// goldenScores — percentilová populácia po ticku (tá istá množina, čo L4 skóruje).
func goldenScores(t *testing.T, ctx context.Context, repos store.Repos) []store.ProblemInstance {
	t.Helper()
	ctx2, cancel := context.WithTimeout(ctx, goldenEnvQueryTimeout)
	defer cancel()
	rows, err := repos.Problems.ListPercentileBase(ctx2, time.Now().UTC().Add(-triage.PercentileWindow))
	if err != nil {
		t.Fatalf("ListPercentileBase: %v", err)
	}
	return rows
}

// goldenClusterRows — počet členov všetkých kôp (E-03b).
func goldenClusterRows(t *testing.T, ctx context.Context, repos store.Repos) int {
	t.Helper()
	ctx2, cancel := context.WithTimeout(ctx, goldenEnvQueryTimeout)
	defer cancel()
	clusters, err := repos.Clusters.List(ctx2, 500)
	if err != nil {
		t.Fatalf("Clusters.List: %v", err)
	}
	n := 0
	for _, cl := range clusters {
		members, err := repos.Clusters.MemberCount(ctx2, cl.ID)
		if err != nil {
			t.Fatalf("MemberCount: %v", err)
		}
		n += int(members)
	}
	return n
}

// wantFindingFingerprints — očakávaná množina inštancií: per-finding fingerprint
// pre eventy, ktoré L1 pustí do full triage (Tá istá funkcia ako produkcia —
// test tak meria perzistenciu, nie vlastnú definíciu identity.)
func wantFindingFingerprints(events []domain.OrbitEvent, ch triage.L1Channels) map[string]bool {
	out := make(map[string]bool, len(events)*2)
	for _, ev := range events {
		if triage.L1Route(ev, ch) != domain.L1FullTriage {
			continue
		}
		// decision record-001 + F-105: zrkadlí produkciu —
		// ghost nálezy s flow nesú `proc` kotvu (anchor path), anchorless bez
		// flow identity perzistujú event-level fingerprint; anchored si
		// zachovávajú per-finding granularitu (funnel.upsertFindings).
		evFP := triage.Fingerprint(ev)
		for _, fi := range ev.Findings {
			anchors := triage.ExtractAnchors(domain.OrbitEvent{Flow: ev.Flow, Findings: []domain.Finding{fi}})
			if len(anchors) == 0 {
				out[evFP] = true
			} else {
				out[triage.FingerprintFinding(ev.Flow, ev.Summary, findingText(fi))] = true
			}
		}
	}
	return out
}

// goldenMergePairs — koľko dvojíc perzistentných inštancií spĺňa L3 predikát.
// Podľa neho test požaduje kopy: ak fixtúra nekoreluje, AC3 nesmie tvrdiť,
// že kopa existuje (under-merge je legitímny výsledok core pravídla).
func goldenMergePairs(rows []store.ProblemInstance) int {
	pairs := 0
	for i := range rows {
		for j := i + 1; j < len(rows); j++ {
			if triage.ShouldMerge(l3Problem(rows[i]), l3Problem(rows[j])) {
				pairs++
			}
		}
	}
	return pairs
}

// latestEventTime — najneskorší časový údaj fixtúry ("teraz" replaya).
func latestEventTime(events []domain.OrbitEvent) time.Time {
	var latest time.Time
	for _, ev := range events {
		if ev.Timestamp.After(latest) {
			latest = ev.Timestamp
		}
	}
	if latest.IsZero() {
		return time.Now().UTC()
	}
	return latest.UTC()
}

// firstFullTriageEvent — prvý event, ktorého sa dotýka L2 cestou (recidíva sa
// nesmie testovať na blacklistovanom flowe, inak by nič nedokazovala).
func firstFullTriageEvent(events []domain.OrbitEvent) domain.OrbitEvent {
	ch := triage.DefaultL1Channels()
	for _, ev := range events {
		if triage.L1Route(ev, ch) == domain.L1FullTriage && len(ev.Findings) > 0 {
			return ev
		}
	}
	return events[0]
}

// conditionEventFixture — CONDITION event pre AC2 (fixing v testdata/ chýba).
func conditionEventFixture(ts time.Time) domain.OrbitEvent {
	return domain.OrbitEvent{
		Timestamp: ts,
		Flow:      goldenEnvConditionFlow,
		FlowType:  domain.FlowTypeCondition,
		Source:    "LOKI",
		Status:    "anomalies_found",
		Summary:   "node memory pressure",
		Findings: []domain.Finding{{
			Severity:    domain.SeverityMedium,
			Description: "memory pressure on node-3.example.com",
			Evidence:    "node-3.example.com",
		}},
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (B-135-1: wantFindingFingerprints oracle zrkadlí anchorless→event-fp pravidlo produkcie, aby AC1 držal po zmene identity)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
