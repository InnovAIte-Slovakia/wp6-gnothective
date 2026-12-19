// CT-1 DELIVERABLE 4 — živý Loki pull cez skutočný ingest.LokiSource
// (HTTP GET /loki/api/v1/query_range) proti reálnemu Postgres store, nie cez
// falošný fetcher. Core test (lokipull_test.go) loop bez HTTP nezakryje a DB test
// (ct1_store_db_test.go) zase neprejde cestou NewLokiSource → fetchLokiEnvelope →
// parse → commit. Tu ide celý reťazec naraz: montáž ako main.go:707 startLokiPull
// (RunLokiPull + LokiSource + lokiPullStore + truncationMetric + lokiDegradationLog
// + Now-hodiny), aby dôkaz ticku bol nad skutočnou HTTP odpoveďou (U5: envelope
// status=success, result[] stream/values, RFC3339Nano ts, Truncated = Rows>=limit).
//
// Dôkazy, ktoré táto živá montáž prináša (fak by ich nedal):
//   - LoadSource auto-create + watermark KONTINUÁCIA cez 2 okná (wake rastie:
//     druhý tick číta From = watermark-overlap, NIE now → žiadna diera, žiadny
//     skok na now, AC requirement)
//   - CommitChunk Advance/HasWatermark pravidlá proti reálnej schéme,
//   - truncation: server vráti rows == limit → RecordTruncated(source, LokiMaxRows)
//   - Degradation listener (lokipull.go:498-521, residual overflow, nikdy ticho),
//   - tstzTime: tabuľková (NULL → nulový čas, valid RFC3339Nano, budúcnosť, minulosť).
//
// DSN branou nie je viazaný na tag: bez dockeru sa SKIPNE s dôvodom (vzor
// funnel_golden_db_test.go, nikdy Fatalf — červená bez dôvodu v jobe `test`).
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// lokiLiveClock — hodiny testu (PullDeps.Now). Posúvame ich medzi tickmi, aby
// druhý tick čítal už posunutý watermark (dôkaz kontinuity, nie now-skoku).
type lokiLiveClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *lokiLiveClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *lokiLiveClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// lokiLiveServer — httptest server vracajúci Loki query_range obálku. Počítadlo
// požiadaviek + posledné start/end (ns) sú dôkazom, že okno sa skladá z reálnych
// HTTP parametrov (U5), nie z DOMYSLENÉHO okna.
type lokiLiveServer struct {
	srv       *httptest.Server
	flow      string
	mu        sync.Mutex
	lastStart int64
	lastEnd   int64
	rows      int // koľko riadkov vrátiť za jednu odpoveď
}

func newLokiLiveServer(rows int, flow string) *lokiLiveServer {
	s := &lokiLiveServer{rows: rows, flow: flow}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

func (s *lokiLiveServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/loki/api/v1/query_range" {
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	st, _ := strconv.ParseInt(q.Get("start"), 10, 64)
	en, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	s.mu.Lock()
	s.lastStart = st
	s.lastEnd = en
	rows := s.rows
	s.mu.Unlock()

	// Hodnoty [ts, line]: ts je RFC3339Nano (Loki tvar), line je orbit JSON.
	// ts rozlišné po ns, aby dedup index (ts, md5(raw)) nekolízial pri 4000 riadkoch.
	endNs := en
	values := make([][2]string, 0, rows)
	for i := 0; i < rows; i++ {
		ts := time.Unix(0, endNs-int64(i+1)).UTC()
		line := lokiTestLine(ts, s.flow)
		values = append(values, [2]string{ts.Format(time.RFC3339Nano), line})
	}
	env := lokiEnvelope{Status: "success"}
	env.Data.Result = append(env.Data.Result, struct {
		Stream map[string]json.RawMessage `json:"stream"`
		Values [][2]string                `json:"values"`
	}{Stream: map[string]json.RawMessage{"logger": json.RawMessage(`"orbit-flows.loki_app_logs"`)}, Values: values})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(env)
}

func (s *lokiLiveServer) close() { s.srv.Close() }

// lokiEnvelope — lokálna kópia DTO (ingest.lokiEnvelope je privátny). Stačí nám
// status + result[]; stream labely držíme ako RawMessage (null-tolerantný tvar).
type lokiEnvelope struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Stream map[string]json.RawMessage `json:"stream"`
			Values [][2]string                `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// lokiTestLine — jeden orbit log riadok (valid JSON → full parse, nie salvage).
func lokiTestLine(ts time.Time, flow string) string {
	b, _ := json.Marshal(map[string]any{
		"timestamp": ts.Format(time.RFC3339Nano),
		"level":     "warn",
		"logger":    "orbit.flows." + flow,
		"message":   "anomalies_found",
		"context": map[string]any{
			"status":               "anomalies_found",
			"flow":                 strings.ReplaceAll(flow, "_", "-"),
			"flow_type":            "CONDITION",
			"source":               "ct1",
			"max_finding_severity": "high",
			"summary":              "live httptest tick",
		},
	})
	return string(b)
}

// runLokiLiveOnce — spustí skutočný RunLokiPull v gorutine (loop blokuje na
// tickeri), počká kým `done` (poll na reálny store) neoznami, že prvý tick
// DOBEHOL (commit + watermark), potom ctx zruší a dočká sa vypnutia. Čakáme na
// dokončenie ticku cez store, NIE cez príchod HTTP požiadavky: inak by cancel
// prerušil letiaci GET (context canceled) a watermark by ostala NULL.
func runLokiLiveOnce(t *testing.T, pool *pgxpool.Pool, src string, srv *lokiLiveServer,
	clock *lokiLiveClock, metrics *telemetry.Metrics, done func() bool) *ctSafeLogBuf {
	t.Helper()
	logs := &ctSafeLogBuf{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	deps := ingest.PullDeps{
		Fetcher:  ingest.NewLokiSource(srv.srv.URL, nil),
		Store:    lokiPullStore{pool: pool, log: logger},
		Sources:  []string{src},
		Interval: 20 * time.Millisecond,
		Overlap:  ingest.DefaultPullOverlap,
		Recorder: truncationMetric{m: metrics},
		Degraded: lokiDegradationLog{log: logger},
		Lag:      nil,
		Logger:   logger,
		Now:      clock.now,
		// #342 D1: živý test beží bez environment filtra (rovnako ako lokálny
		// vývoj) — inak by ho fail-loud validácia odmietla už pri štarte.
		DeployLocalDev: true,
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ingest.RunLokiPull(ctx, deps)
	}()
	if !eventuallyTrue(15*time.Second, done) {
		t.Logf("loop log: %s", logs.String())
		t.Fatalf("prvý tick nedobehol (store stav sa neobjavil): %s", src)
	}
	cancel()
	if !waitGroupWithin(&wg, 15*time.Second) {
		t.Fatal("loki pull loop sa po cancel neukončil")
	}
	return logs
}

// TestLokiPullLiveHTTPTick — živý pull: auto-create + watermark kontinuita +
// CommitChunk pravidlá + truncácia, všetko cez skutočný HTTP → store reťazec.
func TestLokiPullLiveHTTPTick(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("živý lokipull vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)

	t.Run("watermark kontinuita cez dve okná", func(t *testing.T) {
		srv := newLokiLiveServer(2, "ct1_cont_flow")
		defer srv.close()
		clock := &lokiLiveClock{}
		tgt := newBareTarget(t)
		m, err := telemetry.NewMetrics(tgt.tel.Meter())
		if err != nil {
			t.Fatalf("NewMetrics: %v", err)
		}

		base := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
		src := "ct1-live-cont"
		overlapNS := base.Add(-ingest.DefaultPullOverlap).UnixNano()
		repos := store.NewRepos(pool)
		wmAt := func(want time.Time) bool {
			wm, gErr := repos.IngestSources.Get(t.Context(), src)
			return gErr == nil && wm.Watermark.Valid && wm.Watermark.Time.Equal(want)
		}

		// tick 1: NULL watermark → okno [base-1min, base], 2 riadky, commit.
		clock.set(base)
		runLokiLiveOnce(t, pool, src, srv, clock, m, func() bool { return wmAt(base) })
		if srv.lastStart != overlapNS {
			t.Errorf("tick1 start = %d, chcem %d (now-overlap pre NULL watermark)", srv.lastStart, overlapNS)
		}
		if srv.lastEnd != base.UnixNano() {
			t.Errorf("tick1 end = %d, chcem %d (now)", srv.lastEnd, base.UnixNano())
		}
		if !wmAt(base) {
			t.Errorf("watermark po tick1 nie je %v (posunul sa na koniec okna)", base)
		}

		// tick 2: posunieme hodiny o 5 min. Správna kontinuita číta From =
		// watermark-overlap = base-1min (NIE now-overlap = base+4min) → dôkaz,
		// že loop číta perzistentný watermark, nie skáče na now (AC requirement).
		clock.set(base.Add(5 * time.Minute))
		runLokiLiveOnce(t, pool, src, srv, clock, m, func() bool { return wmAt(base.Add(5 * time.Minute)) })
		if srv.lastStart != overlapNS {
			t.Errorf("tick2 start = %d, chcem %d (watermark-overlap, nie now-overlap = %d)",
				srv.lastStart, overlapNS, base.Add(5*time.Minute).Add(-ingest.DefaultPullOverlap).UnixNano())
		}
		if srv.lastEnd != base.Add(5*time.Minute).UnixNano() {
			t.Errorf("tick2 end = %d, chcem %d (now rástlo)", srv.lastEnd, base.Add(5*time.Minute).UnixNano())
		}
		if !wmAt(base.Add(5 * time.Minute)) {
			t.Errorf("watermark po tick2 nie je %v (wake rastie, nie reset na now)", base.Add(5*time.Minute))
		}
	})

	t.Run("truncácia: rows==limit → RecordTruncated + degradácia", func(t *testing.T) {
		srv := newLokiLiveServer(ingest.LokiMaxRows, "ct1_trunc_flow")
		defer srv.close()
		clock := &lokiLiveClock{}
		tgt := newBareTarget(t)
		m, err := telemetry.NewMetrics(tgt.tel.Meter())
		if err != nil {
			t.Fatalf("NewMetrics: %v", err)
		}

		src := "ct1-live-trunc"
		now := time.Date(2026, 9, 14, 13, 0, 0, 0, time.UTC)
		clock.set(now)
		repos := store.NewRepos(pool)
		wmAt := func(want time.Time) bool {
			wm, gErr := repos.IngestSources.Get(t.Context(), src)
			return gErr == nil && wm.Watermark.Valid && wm.Watermark.Time.Equal(want)
		}

		logs := runLokiLiveOnce(t, pool, src, srv, clock, m, func() bool { return wmAt(now) })

		// Metrika: line-level RecordTruncated(source, LokiMaxRows) z residual
		// overflow (lokipull.go:498-521).
		if !eventuallyTrue(15*time.Second, func() bool {
			for _, s := range parseExposition(t, tgt.scrape(t)).samplesNamed("gnothective_ingest_truncated_lines_total") {
				if s.labels["source"] == src {
					return s.value == float64(ingest.LokiMaxRows)
				}
			}
			return false
		}) {
			t.Errorf("counter truncated_lines[%s] != %d (residual overflow metrika)", src, ingest.LokiMaxRows)
		}
		// Degradácia: WARN odberateľovi (nikdy ticho) s reason rebríčka.
		out := logs.String()
		if !strings.Contains(out, "DEGRADÁCIA") || !strings.Contains(out, "loki_limit_exhausted_subchunk_ladder") {
			t.Errorf("degradácia sa musí zalogovať s reason rebríčka, log: %s", out)
		}
		// Store: všetkých 4000 riadkov tohto zdroja perzistentných (salvage nie
		// je drop). Počítame len náš flow (druhý subtest vložil svoje 2 riadky).
		events, err := repos.Events.ListRecent(t.Context(), ingest.LokiMaxRows+10)
		if err != nil {
			t.Fatalf("ListRecent: %v", err)
		}
		n := 0
		for _, e := range events {
			if e.Flow == "ct1_trunc_flow" {
				n++
			}
		}
		if n != ingest.LokiMaxRows {
			t.Errorf("perzistentných riadkov tohto zdroja = %d, chcem %d (celý prečerpaný sub-chunk)", n, ingest.LokiMaxRows)
		}
		// Watermark posunutý na koniec okna (loop sa nezasekol).
		wm, err := repos.IngestSources.Get(t.Context(), src)
		if err != nil {
			t.Fatalf("Get zdroja: %v", err)
		}
		if !wm.Watermark.Valid || !wm.Watermark.Time.Equal(now) {
			t.Errorf("watermark po truncácii = %v, chcem %v (posunutý, nie zaseknutý)", wm.Watermark, now)
		}
	})
}

// TestLokiQueryRangeContract — overí, že NewLokiSource skladá URL podľa U5
// (GET /loki/api/v1/query_range, query=LogQL, start/end = unix nano, limit).
// DB-free: čistý parser, žiadny Postgres.
func TestLokiQueryRangeContract(t *testing.T) {
	from := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	to := from.Add(time.Minute)
	u := ingest.FormatQueryRange("http://loki:3100", ingest.LokiQueryWith(`cluster="dev"`), from, to, 4000)
	if !strings.HasPrefix(u, "http://loki:3100/loki/api/v1/query_range?") {
		t.Errorf("URL nemá query_range endpoint: %s", u)
	}
	q := u[strings.Index(u, "?")+1:]
	if !strings.Contains(q, "query=") ||
		!strings.Contains(q, "start="+strconv.FormatInt(from.UnixNano(), 10)) ||
		!strings.Contains(q, "end="+strconv.FormatInt(to.UnixNano(), 10)) ||
		!strings.Contains(q, "limit=4000") {
		t.Errorf("URL nemá query/start(nano)/end(nano)/limit: %s", q)
	}
	if !strings.Contains(q, `service_name%3D%22orbit-agent`) {
		t.Errorf("URL nemá kanonickú LogQL (service_name=\"orbit-agent\"): %s", q)
	}
	if !strings.Contains(q, "anomalies_found") {
		t.Errorf("URL nemá status filter anomalies_found: %s", q)
	}
}

// TestTstzTimeTable — tstzTime tabuľkovo: NULL → nulový čas (core signál
// „watermark ešte nie je"), valid RFC3339Nano, budúcnosť, minulosť.
func TestTstzTimeTable(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)
	cases := []struct {
		name  string
		in    pgtype.Timestamptz
		zero  bool
		equal time.Time
	}{
		{"NULL dáva nulový čas", pgtype.Timestamptz{}, true, time.Time{}},
		{"valid RFC3339Nano", pgtype.Timestamptz{Time: time.Date(2026, 9, 14, 8, 5, 0, 0, time.UTC), Valid: true}, false, time.Date(2026, 9, 14, 8, 5, 0, 0, time.UTC)},
		{"budúcnosť", pgtype.Timestamptz{Time: future, Valid: true}, false, future},
		{"minulosť", pgtype.Timestamptz{Time: past, Valid: true}, false, past},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := tstzTime(c.in)
			if got.IsZero() != c.zero {
				t.Errorf("IsZero = %v, chcem %v (input %+v)", got.IsZero(), c.zero, c.in)
			}
			if !c.zero && !got.Equal(c.equal) {
				t.Errorf("got = %v, chcem %v", got, c.equal)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: živý test beží s DeployLocalDev=true, inak by ho fail-loud validácia odmietla pri štarte)
