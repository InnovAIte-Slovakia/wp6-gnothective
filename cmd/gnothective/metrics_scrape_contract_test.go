package main

// Scrape-level kontrakt requirement (§2.8 "Metriky" + "Požadované JSON polia"
// F-701/F-702, AK): overuje sa cez HTTP GET /metrics, teda nad
// skutočnou expozíciou promhttp — nie nad SDK dátami tesne pred exportom (to už
// drží internal/telemetry/metrics_contract_test.go).
//
// Prečo tento balík (nie internal/telemetry): transport (Prometheus registry +
// exportér + /metrics handler) je montážne rozhodnutie kompozičného koreňa
// (§4.5), internal/telemetry musí zostať bez Prometheus knižníc.
// Kontrakt „mená a identity labely na výstupe /metrics" teda nemá iný domov.
//
// Kľúčová vlastnosť transportu, ktorú test zarámuje: OTel inštrument BEZ
// zaznamenanej observácie neemituje žiadny dátový bod, teda Prometheus séria
// neexistuje. fixtúra preto pred scrapom pošle jednu observáciu na každý
// inštrument; bez toho by test zlyhal na chýbajúcej sérii, nie na transporte.
// Async gauge (deps_state, queue_depth, agent_slots_busy, outbox_depth,
// ingest_lag_seconds) je iný druh: callback vráti bod s hodnotou a séria
// existuje od prvého scrapeho.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// scrapeTarget — HTTP server zložený ROVNAKO ako main.serve: Prometheus reader
// a /metrics handler z tej istej registry (newMetricTransport), business
// metriky + saturation/queue/deps gauge, tel.HTTPMiddleware (otelhttp, teda aj
// http_server_request_duration_seconds) a api.Server s WithMetricsHandler.
// Inak by test overoval inú montáž, než akou beží produkt.
type scrapeTarget struct {
	cfg    telemetry.Config
	tel    *telemetry.Telemetry
	server *httptest.Server
	// logs — buffer loggera z tej istej inštancie telemetrie (cross-signal
	// kontrola identity: log polia vs. identity labely série). Buffer MUSÍ byť
	// zámkom chránený: fixtúru používajú aj testy, ktoré cez ňu montujú celú
	// kompozíciu workerov (ct1_store_db, main_run) — tí logujú z vlastných
	// gorutín v tom istom okamihu, kedy test číta (poll na WARN/ERROR). Holý
	// bytes.Buffer by pod -race padol na data race (pitfall note).
	logs *ctSafeLogBuf
}

// ctSafeLogBuf — mutex-chránený log buffer pre shared logger sink. Write volajú
// workeri súbežne, String volá test; bez zámku by čítanie videlo aj polovičný
// záznam a -race by hlásil data race.
type ctSafeLogBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *ctSafeLogBuf) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Write(p)
}

// String — snímka celého logu (volané aj behom práce workerov).
func (c *ctSafeLogBuf) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

// newBareTarget — montáž bez metrických inštrumentov a bez logovacích záznamov.
// identita sa posiela do telemetrie a loggera z tej istej Config — to je ten
// dôvod, prečo ju fixtúra vracia v štruktúre.
func newBareTarget(t *testing.T) *scrapeTarget {
	t.Helper()
	cfg := testTelConfig()

	transport, err := newMetricTransport()
	if err != nil {
		t.Fatalf("newMetricTransport: %v", err)
	}
	logs := &ctSafeLogBuf{}
	tel, err := telemetry.Init(t.Context(), cfg,
		telemetry.WithMetricReader(transport.reader),
		telemetry.WithoutGlobalRegistration(),
		telemetry.WithLoggerProvider(telemetry.NewLoggerProvider(cfg, logs)),
	)
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	handler := tel.HTTPMiddleware(api.NewServer(
		domain.Config{Version: domain.ServiceVersion, MaxConcurrent: 2},
		api.WithMetricsHandler(transport.handler)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &scrapeTarget{cfg: cfg, tel: tel, server: srv, logs: logs}
}

// newScrapeTarget — fixtúra s jednou observáciou na každý kontraktový inštrument
// (kvôli vlastnosti zero-observation ⇒ žiadna séria) a so všetkými gauge, ktoré
// montáž v main.serve registruje.
func newScrapeTarget(t *testing.T) *scrapeTarget {
	t.Helper()
	tgt := newBareTarget(t)

	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	m.InvestigationDuration.Record(t.Context(), 1.5)
	m.InvE2EDuration.Record(t.Context(), 9.5)
	// fastpath_ttfa_seconds (requirement #19 S4): jedna observácia pre zlatý signál
	// latency — inak séria chýba (pitfall note: inštrument bez observácie
	// neemituje). 42.0 = deterministická konštanta, nie čas (pitfall note).
	m.FastPathTTFASeconds.Record(t.Context(), 42.0)
	m.InvestigationsTotal.Add(t.Context(), 1)
	m.InvestigationsFailedTotal.Add(t.Context(), 1)
	m.ToolErrorsTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("tool", "loki_query")))
	m.IngestTruncatedLinesTotal.Add(t.Context(), 1)
	// verifier_verdicts_total{verdict} (requirement #53 D1): bounded label verdict ∈
	// {approved,rejected,degraded}. Jedna observácia pre zlatý signál — inak
	// séria chýba (pitfall note: inštrument bez observácie neemituje).
	m.VerifierVerdictsTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("verdict", "approved")))
	// ingest_events_total + ingest_duplicates_total{source} (requirement #53 D2)
	// dedup rate menovateľ + čitateľ, bounded label source (GNOT_INGEST_SOURCES).
	// Jedna observácia každá (pitfall note).
	m.IngestEventsTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("source", "orbit-dev")))
	m.IngestDuplicatesTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("source", "orbit-dev")))
	// flow_ack_events_total{flow} — requirement: mute počítá, ale
	// nestráca. Hodnota 2 (nie 1) aby scrape dokázal, že sčítanie prebieha.
	m.FlowAckEventsTotal.Add(t.Context(), 2, metric.WithAttributes(attribute.String("flow", "prometheus_node_health")))

	// queue_depth nad DepthGauge (hodnota 3, nie nula — scrape musí vidieť
	// živú hodnotu, ktorú nastavil producent, nie default pri registrácii).
	depth := &triage.DepthGauge{}
	depth.Set(3)
	if err := registerQueueDepthGauge(tgt.tel.Meter(), depth); err != nil {
		t.Fatalf("registerQueueDepthGauge: %v", err)
	}
	outboxDepth := &outboxDepthProvider{}
	// Producent hĺbky outboxu (requirement, D5): hodnota 5, nie nula —
	// scrape musí vidieť ŽIVÚ hodnotu, ktorú vložil producent (worker), nie
	// default pri registrácii. Rovnaká úvaha ako queue_depth nižšie.
	outboxDepth.setProducer(func(context.Context) (int, error) { return 5, nil })
	if err := registerSaturationGauges(tgt.tel.Meter(), &slotBusyProvider{}, outboxDepth); err != nil {
		t.Fatalf("registerSaturationGauges: %v", err)
	}
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	if err := registerDepsStateGauge(tgt.tel.Meter(), reg); err != nil {
		t.Fatalf("registerDepsStateGauge: %v", err)
	}
	// ingest_lag_seconds nad ingestLagCache (Q-101): hodnotu píše
	// producent (pull tick), scrape ju len číta — ReportLag preto MUSÍ byť
	// pred scrapom (pitfall note: gauge s prázdnym callbackom neemituje
	// žiadnu sériu). 42 s je deterministická konštanta, nie čas (pitfall note).
	lag := newIngestLagCache()
	lag.ReportLag(t.Context(), "orbit-dev", 42*time.Second)
	if err := registerIngestLagGauge(tgt.tel.Meter(), lag); err != nil {
		t.Fatalf("registerIngestLagGauge: %v", err)
	}
	return tgt
}

// scrape — GET /healthz (jeden request cez otelhttp, aby HTTP histogram mal
// observáciu PRED scrapom: otelhttp zaznamenáva až po ServeHTTP, takže/scrape
// sám by sa v tom scrapu ešte nevidel) a následne GET /metrics.
func (s *scrapeTarget) scrape(t *testing.T) string {
	t.Helper()
	resp, err := s.server.Client().Get(s.server.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /healthz status = %d, očakávam 200", resp.StatusCode)
	}

	mresp, err := s.server.Client().Get(s.server.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = mresp.Body.Close() }()
	body, err := io.ReadAll(mresp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	// 404 tu znamená, že sa nemonytoval api.WithMetricsHandler (server route
	// bez handlera nerelguje — kultúra fail-fast, žiadny placeholder).
	if mresp.StatusCode != 200 {
		t.Fatalf("GET /metrics status = %d, očakávam 200 (handler nenasadený?): %s",
			mresp.StatusCode, firstLines(string(body), 3))
	}
	if ct := mresp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type /metrics = %q, očakávam text/plain (Prometheus textová expozícia)", ct)
	}
	return string(body)
}

// promSample — jedna vzorka expozície: meno série, labely, hodnota.
type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

// exposition — vyparsej textová expozícia: family → druh a všetky vzorky.
type exposition struct {
	types   map[string]string
	samples []promSample
}

func (e exposition) familyType(name string) (string, bool) {
	typ, ok := e.types[name]
	return typ, ok
}

// familyNames — pre chybové hlášky (čo scrape naozaj vrátil).
func (e exposition) familyNames() []string {
	out := make([]string, 0, len(e.types))
	for name := range e.types {
		out = append(out, name)
	}
	return out
}

func (e exposition) samplesNamed(name string) []promSample {
	var out []promSample
	for _, s := range e.samples {
		if s.name == name {
			out = append(out, s)
		}
	}
	return out
}

// parseExposition — minimálny čitač Prometheus textovej expozície (0.0.4).
// Rozlišuje presne to, čo kontrakt potrebuje: '# TYPE <meno> <druh>' a vzorku
// '<meno>{k="v",...} <hodnota>'. HELP/COMMENT/INFO riadky preskakujeme;
// format si fixujeme sami, aby test nepridával závislosť na expfmt.
func parseExposition(t *testing.T, body string) exposition {
	t.Helper()
	ex := exposition{types: map[string]string{}}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if f := strings.Fields(line); len(f) >= 4 && f[1] == "TYPE" {
				ex.types[f[2]] = f[3]
			}
			continue
		}
		s, err := parseSample(line)
		if err != nil {
			t.Fatalf("vzorku expozície neviem prečítať (%v): %s", err, line)
		}
		ex.samples = append(ex.samples, s)
	}
	if len(ex.samples) == 0 {
		t.Fatalf("expoziícia neobsahuje žiadnu vzorku: %s", firstLines(body, 5))
	}
	if len(ex.types) == 0 {
		t.Fatalf("expoziícia neobsahuje žiadny '# TYPE' riadok: %s", firstLines(body, 5))
	}
	return ex
}

func parseSample(line string) (promSample, error) {
	var name, labelPart, rest string
	if i := strings.IndexByte(line, '{'); i >= 0 {
		name = line[:i]
		end := strings.LastIndexByte(line, '}')
		if end < i {
			return promSample{}, errors.New("neuzavreté labely '{'")
		}
		labelPart = line[i+1 : end]
		rest = line[end+1:]
	} else {
		f := strings.Fields(line)
		if len(f) < 2 {
			return promSample{}, errors.New("vzorka bez hodnoty")
		}
		name, rest = f[0], strings.Join(f[1:], " ")
	}
	labels, err := parseLabels(labelPart)
	if err != nil {
		return promSample{}, err
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return promSample{}, errors.New("chýbava hodnota")
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return promSample{}, err
	}
	if name == "" {
		return promSample{}, errors.New("prázdne meno série")
	}
	return promSample{name: name, labels: labels, value: v}, nil
}

// parseLabels — kľúče s hodnotami v uvodzovkách, oddelené čiarkou; rešpektuje
// obratené lomítko (Prometheus escape), aby sme hodnotu nepokazili.
func parseLabels(s string) (map[string]string, error) {
	out := map[string]string{}
	for s != "" {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return nil, errors.New("label bez '='")
		}
		key := strings.TrimSpace(s[:eq])
		s = strings.TrimSpace(s[eq+1:])
		if !strings.HasPrefix(s, `"`) {
			return nil, errors.New("hodnota labelu nie je v uvodzovkách")
		}
		s = s[1:]
		var b strings.Builder
		closed := false
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				b.WriteByte(s[i+1])
				i++
				continue
			}
			if s[i] == '"' {
				s = s[i+1:]
				closed = true
				break
			}
			b.WriteByte(s[i])
		}
		if !closed {
			return nil, errors.New("neuzavretá uvodzovka hodnoty labelu")
		}
		if key == "" {
			return nil, errors.New("prázdny kľúč labelu")
		}
		out[key] = b.String()
		s = strings.TrimLeft(s, " ")
		s = strings.TrimPrefix(s, ",")
	}
	return out, nil
}

func firstLines(s string, n int) string {
	parts := strings.Split(strings.TrimSpace(s), "\n")
	if len(parts) > n {
		parts = parts[:n]
	}
	return strings.Join(parts, " | ")
}

// HLAVNÝ kontrakt AK: zlaté signály (Traffic/Latency/Errors/
// Saturation) existujú na /metrics s kontraktovými menami a typmi. Mená sú
// overované jednotlivo, NIČ sa neiteruje z BusinessMetricNames() — časť
// kontraktových mien má producenta až v nadväzujúcich úlohách a OTel inštrument
// bez observácie žiadnu sériu neemituje (iterácia by zlyhala na transporte,
// ktorý je v poriadku).
func TestScrapeGoldenSignals(t *testing.T) {
	body := newScrapeTarget(t).scrape(t)
	ex := parseExposition(t, body)

	// --- 1) Traffic / Latency / Errors / Saturation: meno + druh -------------
	for _, want := range []struct {
		name string
		kind string
	}{
		{telemetry.MetricHTTPServerRequestDuration, "histogram"},
		{telemetry.MetricInvestigationDuration, "histogram"},
		{telemetry.MetricInvestigationsTotal, "counter"},
		{telemetry.MetricInvestigationsFailedTotal, "counter"},
		{telemetry.MetricToolErrorsTotal, "counter"},
		{telemetry.MetricIngestTruncatedLinesTotal, "counter"},
		{telemetry.MetricVerifierVerdictsTotal, "counter"},
		{telemetry.MetricIngestDuplicatesTotal, "counter"},
		{telemetry.MetricIngestEventsTotal, "counter"},
		{telemetry.MetricQueueDepth, "gauge"},
		{telemetry.MetricOutboxDepth, "gauge"},
		{telemetry.MetricAgentSlotsBusy, "gauge"},
		{telemetry.MetricDepsState, "gauge"},
		{telemetry.MetricIngestLagSeconds, "gauge"},
		{telemetry.MetricFastPathTTFASeconds, "histogram"},
	} {
		typ, ok := ex.familyType(want.name)
		if !ok {
			t.Errorf("séria %q chýba v scrapu /metrics; family=%v", want.name, ex.familyNames())
			continue
		}
		if typ != want.kind {
			t.Errorf("%s: druh = %q, očakávam %q (§2.8: durations = histogram, nie Summary)",
				want.name, typ, want.kind)
		}
	}

	// --- 2) histogramy musia mať _count (Traffic = ..._count, §2.8) ----------
	for _, name := range []string{telemetry.MetricHTTPServerRequestDuration, telemetry.MetricInvestigationDuration} {
		counts := ex.samplesNamed(name + "_count")
		if len(counts) == 0 {
			t.Errorf("%s: žiadna vzorka %s_count — Traffic sa z expozície nedá počítať", name, name)
			continue
		}
		var total float64
		for _, s := range counts {
			total += s.value
		}
		if total < 1 {
			t.Errorf("%s_count súčet = %v, očakávam aspoň jednu observáciu", name, total)
		}
		if len(ex.samplesNamed(name+"_bucket")) < 2 {
			t.Errorf("%s: menej ako 2 bucket samples — na p95 (Q-108 SLO) to nestačí", name)
		}
	}

	// --- 3) countery musili narásť (nie sú to prázdne family) ----------------
	for _, name := range []string{telemetry.MetricInvestigationsTotal, telemetry.MetricInvestigationsFailedTotal,
		telemetry.MetricToolErrorsTotal, telemetry.MetricIngestTruncatedLinesTotal} {
		samples := ex.samplesNamed(name)
		if len(samples) == 0 {
			t.Errorf("%s: family deklarovaná, ale bez vzorky", name)
			continue
		}
		var sum float64
		for _, s := range samples {
			sum += s.value
		}
		if sum < 1 {
			t.Errorf("%s: súčet hodnôt = %v, očakávam aspoň 1", name, sum)
		}
	}

	// --- 4) bounded labely zlatých signálov ---------------------------------
	toolSeries := ex.samplesNamed(telemetry.MetricToolErrorsTotal)
	if len(toolSeries) == 0 || toolSeries[0].labels["tool"] == "" {
		t.Errorf("%s: chýba label tool (bounded z tool registry, §2.8); mám %+v",
			telemetry.MetricToolErrorsTotal, toolSeries)
	}
	// flow_ack_events_total (requirement): label flow je bounded
	// (mená dodáva Orbit, desiatky — §1.2), rovnako ako tool. Bez
	// neho by séria rozlíšila len "niečo je utlmené", nie ČO.
	ackSeries := ex.samplesNamed(telemetry.MetricFlowAckEventsTotal)
	if len(ackSeries) == 0 {
		t.Errorf("%s: chýba v scrapu (producent montáže: FlowAck funnel)", telemetry.MetricFlowAckEventsTotal)
	} else {
		if ackSeries[0].labels["flow"] == "" {
			t.Errorf("%s: chýba label flow (bounded z mien flowov, §2.8); mám %+v",
				telemetry.MetricFlowAckEventsTotal, ackSeries)
		}
		var ackSum float64
		for _, s := range ackSeries {
			ackSum += s.value
		}
		if ackSum < 2 {
			t.Errorf("%s: súčet = %v, očakávam aspoň 2 (sčítané muted eventy)",
				telemetry.MetricFlowAckEventsTotal, ackSum)
		}
	}
	// verifier_verdicts_total (requirement #53 D1): bounded label verdict ∈
	// {approved,rejected,degraded} (reťazce zrkadlia kvórum konštanty —
	// telemetry §4.5 neimportuje agentloop). Bez verdict by séria rozlíšila
	// len "niečo overené", nie AKÝ verdikt.
	verdictSeries := ex.samplesNamed(telemetry.MetricVerifierVerdictsTotal)
	if len(verdictSeries) == 0 {
		t.Errorf("%s: chýba v scrapu (producent montáže: VerifierVerdictRecorder)",
			telemetry.MetricVerifierVerdictsTotal)
	} else if verdictSeries[0].labels["verdict"] == "" {
		t.Errorf("%s: chýba label verdict (bounded z verdict enumu, §2.8); mám %+v",
			telemetry.MetricVerifierVerdictsTotal, verdictSeries[0].labels)
	}
	// ingest_events_total + ingest_duplicates_total (requirement #53 D2): bounded
	// label source (GNOT_INGEST_SOURCES whitelist, rovnaká kardinalita ako
	// ingest_truncated_lines). source je menovateľ, duplikáty čitateľ dedup
	// rate; rozdiel source/duplikát je tá istá source hodnota.
	for _, name := range []string{telemetry.MetricIngestEventsTotal, telemetry.MetricIngestDuplicatesTotal} {
		s := ex.samplesNamed(name)
		if len(s) == 0 {
			t.Errorf("%s: chýba v scrapu (producent montáže: dedupMetric)", name)
			continue
		}
		if s[0].labels["source"] == "" {
			t.Errorf("%s: chýba label source (bounded whitelistou §2.8); mám %+v", name, s[0].labels)
		}
	}
	depsSeries := ex.samplesNamed(telemetry.MetricDepsState)
	if len(depsSeries) == 0 {
		t.Fatalf("%s: žiadne vzorky", telemetry.MetricDepsState)
	}
	for _, s := range depsSeries {
		if s.labels["dep"] == "" || s.labels["state"] == "" {
			t.Errorf("%s: vzorka bez labelov dep/state: %+v", telemetry.MetricDepsState, s)
		}
	}
	// smtp riadok (requirement, D3; alert kandidát
	// `gnothective_deps_state{dep="smtp",state="down"}`): séria musí byť
	// PRÍTOMNÁ už v M4a, hoci stav je zatiaľ `unknown` (transport nil). Bez
	// nej by alert pravidlo po 6 h nemalo na čo ukázať.
	smtpSeen := false
	for _, s := range depsSeries {
		if s.labels["dep"] == "smtp" {
			smtpSeen = true
			if s.labels["state"] != "unknown" {
				t.Errorf("%s{dep=smtp}: state = %q, M4a bez transportu očakávam unknown",
					telemetry.MetricDepsState, s.labels["state"])
			}
		}
	}
	if !smtpSeen {
		t.Errorf("%s: séria dep=smtp chýba v scrapu (D3 — bez nej nemá alert 6 h producenta)",
			telemetry.MetricDepsState)
	}

	// --- 4b) outbox_depth: živá hodnota producenta (requirement D5) ---------------
	// Séria nesmie byť len default z registrácie (0): hodnotu 5 vložil
	// producent do providera pred scrapom — rovnaký kontrakt ako queue_depth.
	od := ex.samplesNamed(telemetry.MetricOutboxDepth)
	if len(od) == 0 {
		t.Fatalf("%s: chýba v scrapu", telemetry.MetricOutboxDepth)
	}
	if od[0].value != 5 {
		t.Errorf("%s: hodnota = %+v, očakávam 5 (producent hĺbky, nie default pri registrácii)",
			telemetry.MetricOutboxDepth, od)
	}

	// --- 5) queue_depth musí niesť živú hodnotu producenta (3) --------------
	qd := ex.samplesNamed(telemetry.MetricQueueDepth)
	if len(qd) == 0 || qd[0].value != 3 {
		t.Errorf("%s: hodnota = %+v, očakávam 3 (DepthGauge producent, nie default pri registrácii)",
			telemetry.MetricQueueDepth, qd)
	}

	// --- 6) ingest_lag_seconds: živá hodnota producenta + bounded label -----
	// Q-101, hodnota = vek watermarku, aký zapísal tick
	// (42 s), NIE default pri registrácii; label source je viazaný whitelistou
	// GNOT_INGEST_SOURCES (v1 "orbit-dev") — rovnaká kardinalita ako pri
	// truncate počítadle. Pravidelné usporiadanie vzoriek podľa mena zdroja
	// drží ingestlag.go (deterministický scrape, pitfall note).
	lagSeries := ex.samplesNamed(telemetry.MetricIngestLagSeconds)
	if len(lagSeries) == 0 {
		t.Fatalf("%s: žiadna vzorka — gauge s prázdnym callbackom neemituje sériu (PIT-2026-0058)",
			telemetry.MetricIngestLagSeconds)
	}
	if got := lagSeries[0].labels["source"]; got != "orbit-dev" {
		t.Errorf("%s: label source = %q, očakávam orbit-dev (bounded whitelistou §2.8); labely=%v",
			telemetry.MetricIngestLagSeconds, got, lagSeries[0].labels)
	}
	if lagSeries[0].value != 42 {
		t.Errorf("%s: hodnota = %v, očakávam 42 (ingestLagCache producent, nie default pri registrácii)",
			telemetry.MetricIngestLagSeconds, lagSeries[0].value)
	}
}

// Identity labels (§2.8): KAŽDÁ séria business rodiny nesie project,
// service_namespace, service_name, deployment_environment_name — pripája ich
// exportér z resource (WithResourceAsConstantLabels), nie volajúci. Testuje sa
// univerzálne cez prefix, teda aj na sériách, ktoré fixtúra vedome neoveruje
// jednotlivo (http_* idú iným pravidlom — sú bez prefixu, identitu majú v
// labele takisto).
func TestScrapeIdentityLabelsOnEveryBusinessSeries(t *testing.T) {
	tgt := newScrapeTarget(t)
	ex := parseExposition(t, tgt.scrape(t))

	validEnv := map[string]bool{
		telemetry.DeployDev: true, telemetry.DeployStaging: true,
		telemetry.DeployProd: true, telemetry.DeployLocalDev: true,
	}
	checked := 0
	for _, s := range ex.samples {
		if !strings.HasPrefix(s.name, telemetry.MetricPrefix) {
			continue
		}
		checked++
		for key, want := range map[string]string{
			"project":                     tgt.cfg.Project,
			"service_namespace":           tgt.cfg.ServiceNamespace,
			"service_name":                tgt.cfg.ServiceName,
			"deployment_environment_name": tgt.cfg.DeployEnv,
		} {
			if got := s.labels[key]; got != want {
				t.Errorf("%s%v: label %s = %q, očakávam %q (§2.8 identita na každej sérii)",
					s.name, s.labels, key, got, want)
			}
		}
		if env := s.labels["deployment_environment_name"]; !validEnv[env] {
			t.Errorf("%s: deployment_environment_name = %q nie je z {dev,staging,prod,local-dev}",
				s.name, env)
		}
		// Legacy labely sú záväzne zakázané (§2.8: service/namespace/environment).
		for _, legacy := range []string{"service", "namespace", "environment"} {
			if v, ok := s.labels[legacy]; ok {
				t.Errorf("%s: zakázaný legacy label %s=%v (§2.8)", s.name, legacy, v)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("scrape neobsahuje žiadnu sériu s prefixom %s — business metriky nie sú na /metrics",
			telemetry.MetricPrefix)
	}
	// Framework metriky musia identitu niesť tiež, inak sa nedajú spojiť
	// s business signálmi v jednom dashborde.
	for _, s := range ex.samplesNamed(telemetry.MetricHTTPServerRequestDuration + "_count") {
		if s.labels["service_name"] != tgt.cfg.ServiceName || s.labels["project"] != tgt.cfg.Project {
			t.Errorf("%s: framework séria bez identity labelov: %v", s.name, s.labels)
		}
	}
}

// §2.8 preklad mien: nesmie vzniknúť dvojitá prípona (_total_total,
// _seconds_seconds) a zrušený prefix gnot_ sa nesmie objaviť ani premenovaný.
// Overované univerzálne nad celou expozíciou, nie po menách — artifact by
// mohol vzniknúť na ktorejkoľvek sérii.
func TestScrapeHasNoNamingArtifacts(t *testing.T) {
	ex := parseExposition(t, newScrapeTarget(t).scrape(t))

	for name := range ex.types {
		for _, bad := range []string{"_total_total", "_seconds_seconds", "__"} {
			if strings.Contains(name, bad) {
				t.Errorf("family %q obsahuje artifact %q (preklad pridal príponu dvakrát)", name, bad)
			}
		}
		if strings.HasPrefix(name, "gnot_") {
			t.Errorf("family %q používa zrušený prefix gnot_ (§2.8 mandated renames)", name)
		}
	}
	for _, s := range ex.samples {
		if strings.HasPrefix(s.name, "gnot_") {
			t.Errorf("vzorka %q používa zrušený prefix gnot_", s.name)
		}
	}
}

// Kontraktové mená BEZ živého producenta (BusinessMetricNames /
// FrameworkMetricNames): ich existencia nie je dôkaz — musia sa overovať
// per-name s observáciou. Tu vytvoríme inštrument presne z konštanty kontraktu,
// pošleme jednu observáciu a scrap overí, že preklad meno zachoval presne
// (žiadna `_total_total`, žiadne `_seconds` navyše, žiadny prefix tam, kde
// byť nesmie).
func TestContractNamesWithoutProducerSurviveTranslation(t *testing.T) {
	tgt := newBareTarget(t)
	meter := tgt.tel.Meter()

	created := 0
	for _, name := range append(telemetry.BusinessMetricNames(), telemetry.FrameworkMetricNames()...) {
		switch name {
		case telemetry.MetricHTTPServerRequestDuration:
			// Producentom je otelhttp v middleware (test scrape to pokrýva);
			// vlastný inštrument by bol duplicita mimo montáže.
			continue
		case telemetry.MetricInvestigationDuration, telemetry.MetricInvE2EDuration,
			telemetry.MetricDBClientOperationDuration:
			h, err := meter.Float64Histogram(name, metric.WithUnit("s"))
			if err != nil {
				t.Fatalf("histogram %s: %v", name, err)
			}
			h.Record(t.Context(), 3.0)
		case telemetry.MetricInvestigationsTotal, telemetry.MetricInvestigationsFailedTotal,
			telemetry.MetricToolErrorsTotal, telemetry.MetricIngestTruncatedLinesTotal,
			telemetry.MetricGenAITokenUsageTotal:
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("tool", "loki_query")))
		case telemetry.MetricFlowAckEventsTotal:
			// requirement: counter UTLMENÝCH eventov — jeho bounded
			// label je flow (mená z Orbitu), NIE tool. Zdieľať atribút s
			// tool-countermi by emitlo sériu, ktorú montáž nikdy nevytvorí.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("flow", "prometheus_node_health")))
		case telemetry.MetricFunnelL1RoutedTotal, telemetry.MetricFunnelL1ConditionTotal,
			telemetry.MetricFunnelL1BlacklistTotal, telemetry.MetricFunnelL3MergedTotal:
			// requirement (decision record): L1/L3 počítadlá majú NULOVÝ
			// label (vedome — kardinalita = počet vetiev, flow už počíta
			// flow_ack_events_total). Emisia bez atribútu = tá istá séria,
			// akú produkuje funnel.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricFunnelL4BandsTotal:
			// requirement: bounded label band ∈ {P1..P4} — jediná séria, ktorá z
			// L4 existuje (P-band sa do DB nepisuje, len priority_score).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("band", "P1")))
		case telemetry.MetricIngestLagSeconds:
			// Q-101: hodnotu tohto gauge drží produkčná
			// cache (ingestLagCache), preto sa registruje produkčnou cestou
			// registerIngestLagGauge — nie inline callbackom. ReportLag MUSÍ
			// byť pred scrapom: prázdna cache = žiadny sample = žiadna séria
			// (pitfall note). 42 s je deterministická konštanta (pitfall note).
			lag := newIngestLagCache()
			lag.ReportLag(t.Context(), "orbit-dev", 42*time.Second)
			if err := registerIngestLagGauge(meter, lag); err != nil {
				t.Fatalf("gauge %s: %v", name, err)
			}
		case telemetry.MetricDepsState, telemetry.MetricAgentSlotsBusy,
			telemetry.MetricQueueDepth, telemetry.MetricOutboxDepth:
			if _, err := telemetry.RegisterGauge(meter, name, "kontraktový test gauge",
				func(context.Context) ([]telemetry.GaugeSample, error) {
					return []telemetry.GaugeSample{{
						Value: 1,
						Attrs: []attribute.KeyValue{
							attribute.String("dep", "loki"), attribute.String("state", "degraded"),
						},
					}}, nil
				}); err != nil {
				t.Fatalf("gauge %s: %v", name, err)
			}
		case telemetry.MetricInvestigationsStalled:
			// Q-203: gauge zaseknutých neterminálnych investigácií (>24 h;
			// norma „should be 0"). Registruje sa ako async observable gauge
			// (rovnaký režim ako deps_state/queue_depth — telemetry.Register-
			// Gauge), nie priamou observáciou: hodnotu drží stavový stroj cez
			// investigateMetrics.SetNonTerminalStalledGauge, nie inline callback.
			if _, err := telemetry.RegisterGauge(meter, name, "kontraktový test gauge",
				func(context.Context) ([]telemetry.GaugeSample, error) {
					return []telemetry.GaugeSample{{Value: 0}}, nil
				}); err != nil {
				t.Fatalf("gauge %s: %v", name, err)
			}
		case telemetry.MetricNotifyRouteTotal:
			// requirement: counter routing rozhodnutí rules engine —
			// bounded label result ∈ {matched,skipped_mute,skipped_interval,
			// no_rule,skipped_no_target}. Emitujeme jednu platnú hodnotu;
			// series s inými hodnotami vytvára až produkčný dispatcher.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("result", "matched")))
		case telemetry.MetricNotifyRecipients:
			// requirement: histogram počtu príjemcov; unit "1" (NIE "s" — počet
			// príjemcov nie sú sekundy; preto sa tu nevytvára cez
			// telemetry.NewMetrics hist helper). Bez business labelu.
			h, err := meter.Float64Histogram(name, metric.WithUnit("1"))
			if err != nil {
				t.Fatalf("histogram %s: %v", name, err)
			}
			h.Record(t.Context(), 3.0)
		case telemetry.MetricNotifyTierTotal:
			// requirement (decision record D8): counter tier rozhodnutí —
			// OBA labely bounded (tier ∈ {tier1,tier2,digest,none}, result ∈
			// 6 hodnôt result enumu). Emitujeme jednu platnú kombináciu;
			// ostatné série vytvára až produkčný tier wiring.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("tier", "tier1"), attribute.String("result", "emitted")))
		case telemetry.MetricNotifyDigestEntries:
			// requirement: histogram počtu záznamov denného digestu; unit "1"
			// (rovnaká úvaha ako notify_recipients — počet nie sú sekundy).
			h, err := meter.Float64Histogram(name, metric.WithUnit("1"))
			if err != nil {
				t.Fatalf("histogram %s: %v", name, err)
			}
			h.Record(t.Context(), 4.0)
		case telemetry.MetricNotifyLinksTotal:
			// #359: counter emitovaných priamych GUI odkazov — jediný label
			// kind bounded {investigation,problem,review_queue,evidence}
			// (LinkKind* v notify/links.go; telemetry hodnoty zrkadlí, lebo
			// nesmie importovať notify). Emitujeme jednu platnú kombináciu;
			// ostatné série vytvára produkčný recordContentLinks.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "investigation")))
		case telemetry.MetricRetentionDeletedTotal:
			// requirement: counter DS-02 retention — bounded label kind ∈
			// {evidence,event} (dva druhy mazaných entít). Emitujeme jednu platnú
			// hodnotu; ostatné série (kind=event) vytvára až produkčný job.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "evidence")))
		case telemetry.MetricRetentionErrorsTotal:
			// requirement: counter chýb retention behu; bounded label kind ∈
			// {enumerate,materialize,delete_evidence,delete_event}. Emitujeme
			// jednu platnú hodnotu.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "delete_evidence")))
		case telemetry.MetricRetentionDurationSeconds:
			// requirement: histogram dĺžky jedného retention behu; unit "s".
			h, err := meter.Float64Histogram(name, metric.WithUnit("s"))
			if err != nil {
				t.Fatalf("histogram %s: %v", name, err)
			}
			h.Record(t.Context(), 3.0)
		case telemetry.MetricFastPathTTFASeconds:
			// requirement S4: histogram času zrod known-critical kopy
			// (fast-path match pri vzniku) → jej Tier-1 emit; unit "s" (sekundy,
			// nie minúty, AC1). Emitujeme jednu platnú hodnotu; produkciu meria
			// cmd adaptér (fastpath.go emit-at-birth → recordFastPathTTFA).
			h, err := meter.Float64Histogram(name, metric.WithUnit("s"))
			if err != nil {
				t.Fatalf("histogram %s: %v", name, err)
			}
			h.Record(t.Context(), 5.0)
		case telemetry.MetricVerifierVerdictsTotal:
			// requirement #53 D1: counter rozhodnutí kvóra verifiera — bounded label
			// verdict ∈ {approved,rejected,degraded} (reťazce zrkadlia kvórum
			// konštanty, telemetry §4.5 neimportuje agentloop). Emitujeme jednu
			// platnú hodnotu; ostatné série vytvára až produkčný wiring.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("verdict", "approved")))
		case telemetry.MetricTriggerSuppressedTotal:
			// #136 CR-136-2 (F-208): counter AntiRedundancy Suppress
			// zamietnutí triggeru — bez labelov (žiadne cluster ID, §2.8
			// kardinalita). Emitujeme jednu platnú hodnotu; produkčné série
			// vytvára funnel runInvestigateStage (IsTriggerDenied vetva).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricSOEnvelopeDisabledTotal:
			// requirement (AK-3b): counter potlačenia response_format
			// obálky structured outputs pre model bez SO podpory — bez
			// labelov (žiadne per-model labely ani cluster ID, §2.8
			// kardinalita). Emitujeme jednu platnú hodnotu; produkčné série
			// vytvára cmd adaptér soEnvelopeMetric (agentloop seam
			// recordSOEnvelopeDisabled).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricToolEmptyResultsTotal:
			// review finding (AK-4): counter prázdnych úspešných tool
			// výsledkov — bounded label tool (tool registry, rovnaká
			// kardinalita ako tool_errors_total). Emitujeme jednu platnú
			// hodnotu; ostatné série vytvára produkčný adaptér toolEmptyMetric
			// (agentloop seam recordToolEmptyResult).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("tool", "loki_query")))
		case telemetry.MetricReportSaveFailuresTotal:
			// review finding S-M2 (AK-2): counter zlyhaní perzistencie
			// reportu — bounded label reason (SQLSTATE kód alebo "unknown").
			// Emitujeme jednu platnú hodnotu; ostatné série (iný SQLSTATE)
			// vytvára až produkčný recorder adaptér.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("reason", "42703")))
		case telemetry.MetricStatementGroundingSkippedTotal:
			// review finding (AK-2): counter skipu VIEW-groundingu pri D13
			// statement groundingu — bounded label reason (jediná hodnota
			// StatementGroundingSkipBasisTruncated). Emitujeme jednu platnú
			// hodnotu; produkčnú sériu vytvára reportSinkAdapter.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("reason", telemetry.StatementGroundingSkipBasisTruncated)))
		case telemetry.MetricCitationQuoteSupportFlagsTotal:
			// review finding (requirement I3): report-only quote-support flagy —
			// bounded label kind (jediná hodnota quote_does_not_support,
			// zrkadlo citation.QuoteSupportKindDoesNotSupport). Produkčnú
			// sériu vytvára reportSinkAdapter.applyQuoteSupportFlags.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("kind", citation.QuoteSupportKindDoesNotSupport)))
		case telemetry.MetricLLMEmptyOutputTotal:
			// review finding (AK-3/AK-5): counter prázdnych LLM výstupov
			// (3-triedna taxonómia E-stop/E-length/E-transport) — bounded labely
			// model + role + class (modelconfig reťazce / Role* / fixná trojica).
			// Emitujeme jednu platnú hodnotu; ostatné série vytvára produkčný
			// adaptér llmEmptyOutputMetric (agentloop seam recordLLMEmptyOutput).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("model", "deepseek-v4.1-flash"),
				attribute.String("role", "lead"),
				attribute.String("class", "E-stop")))
		case telemetry.MetricLLMFallbackTotal:
			// review finding (F4c): counter LLM fallback prepinov —
			// bounded labely from/to (model) + reason (fallbackReason slovník).
			// Emitujeme jednu platnú hodnotu; ostatné série vytvára produkčný
			// adaptér fallbackEventRecorder.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("from", "deepseek-v4.1-flash"),
				attribute.String("to", "glm-5.3"),
				attribute.String("reason", "empty output")))
		case telemetry.MetricIngestDuplicatesTotal, telemetry.MetricIngestEventsTotal:
			// requirement #53 D2: ingest dedup rate — bounded label source
			// (GNOT_INGEST_SOURCES). Int64Counter ako ingest_truncated_lines a
			// funnel počítadlá. Emitujeme jednu platnú hodnotu; ostatné série
			// (iný source) vytvára až produkčný pull.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("source", "orbit-dev")))
		case telemetry.MetricNotifyDeadLetterTotal:
			// review finding (AK-3): counter terminálneho dead-letteru
			// notifikačného outboxu — BEZ labelov (§2.8: kardinalita nesmie
			// rásť s počtom správ). Produkčný inkrement robí cmd adaptér
			// outboxSinkAdapter.MarkDeadLetter raz za úspešný prechod.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricAbsenceUnflaggedTotal:
			// review finding (AK-4): counter kanonického absence textu BEZ
			// empty flagu — obídenie kanonického write choke pointu ako meraný
			// signál; BEZ labelov (§2.8 kardinalita). Produkčnú sériu vytvára
			// cmd adaptér absenceUnflaggedMetric (citation.AbsenceUnflaggedRecorder
			// seam) a absence mapa eliminationAbsence.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricAbsenceUnclassifiedTotal:
			// review finding (AK-3): counter prázdnotového textu
			// z NEREGISTROVANEJ rodiny — fail-closed partial; label tool
			// bounded registrovanými nástrojmi (§2.8). Produkčnú sériu
			// vytvára cmd adaptér eliminationAbsence počas klasifikácie.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("tool", er60ToolZabbix)))
		case telemetry.MetricVerifierFeedTruncatedTotal:
			// review finding (AK-4): orez verifier feedu excerpt budgetom —
			// label reason bounded na VerifierFeedTruncReasonExcerpts
			// ("excerpts"); produkčnú sériu vytvára cmd adaptér
			// verifierFeedTruncatedMetric (agentloop.VerifierFeedTruncatedRecorder).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("reason", telemetry.VerifierFeedTruncReasonExcerpts)))
		case telemetry.MetricCitationRepairTotal:
			// review finding (S5): repair turny citation gate-u — OBA labely
			// bounded (outcome ∈ {applied,rejected,failed,skipped}, reason =
			// failure class). Emitujeme jednu platnú kombináciu; ostatné série
			// vytvára cmd adaptér citationRepairMetric
			// (agentloop.CitationRepairRecorder seam).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("outcome", telemetry.CitationRepairOutcomeApplied),
				attribute.String("reason", telemetry.CitationRepairReasonExcerptMismatch)))
		case telemetry.MetricCitationClaimDroppedTotal:
			// review finding (S5): claimy zahodené repair turnom — jediný
			// label reason (bounded failure class; Claim.DropReason free-text
			// ostáva v audit timeline). Produkčnú sériu vytvára cmd adaptér
			// citationRepairMetric.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("reason", telemetry.CitationRepairReasonNumberMismatch)))
		case telemetry.MetricSubAgentCallsTotal:
			// review finding (E4, §E4.5): sub-agentné behy — OBA labely
			// bounded (type ∈ {search,analyze,verify}, outcome ∈ {ok,rejected,
			// error,step_cap}). Emitujeme jednu platnú kombináciu; ostatné série
			// vytvára cmd adaptér subAgentRunMetric (agentloop.SubAgentRunRecorder
			// seam).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("type", telemetry.SubAgentCallTypeSearch),
				attribute.String("outcome", telemetry.SubAgentCallOutcomeOK)))
		case telemetry.MetricSubAgentEvidenceCitedTotal:
			// review finding (§E4.5): citované dôkazy z delegácie — BEZ labelov (§2.8)
			// jedna séria.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 2)
		case telemetry.MetricSubAgentStepsUsed, telemetry.MetricSubAgentTokens:
			// review finding (§8 D4 merací záväzok): per-run miery krokov/tokenov —
			// Int64Histogram s unit "1" (počet krokov ani tokenov nie sú
			// sekundy; rovnaká úvaha ako MetricNotifyRecipients).
			h, err := meter.Int64Histogram(name, metric.WithUnit("1"))
			if err != nil {
				t.Fatalf("histogram %s: %v", name, err)
			}
			h.Record(t.Context(), 3)
		case telemetry.MetricMemoryFactsTotal, telemetry.MetricMemoryFactsWithFullEvidenceTotal,
			telemetry.MetricEvidenceBytesTotal, telemetry.MetricEvidenceDownsizedBytesTotal:
			// review finding (S6, owner addendum): pamäť investigácie a
			// veľkosť dôkazov — BEZ labelov (§2.8 kardinalita), jedna séria.
			// Produkciu tvoria cmd adaptéry (SaveFact / Record / downsizing).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricEvidenceTruncatedRendersTotal:
			// review finding: orezané rendery dôkazu do model kontextu — bounded label
			// surface ∈ {lead,subagent,refetch}. Emitujeme jednu platnú hodnotu;
			// ostatné série vytvára cmd adaptér evidenceRenderTruncatedMetric
			// (agentloop.EvidenceRenderTruncatedRecorder seam).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("surface", telemetry.EvidenceRenderSurfaceLead)))
		case telemetry.MetricToolResultTruncatedTotal:
			// (IA audit 2026-11-26): tool výsledok nad
			// GNOT_TOOL_RESULT_MAX_BYTES (prefix + explicitný marker) — label
			// tool je BOUNDED registrovanými nástrojmi (§2.8, rovnaká
			// kardinalita ako tool_errors_total). Produkčnú sériu vytvára cmd
			// adaptér toolResultAuditMetric (agentloop.ToolResultAuditRecorder
			// seam).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(attribute.String("tool", er60ToolZabbix)))
		case telemetry.MetricToolResultChunkRequestsTotal:
			// get_chunk refill requesty — label outcome je BOUNDED
			// {served,complete,error} (telemetry.ToolChunkOutcome*). Emitujeme
			// jednu platnú hodnotu; ostatné série vytvára cmd adaptér
			// toolResultAuditMetric.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("outcome", telemetry.ToolChunkOutcomeServed)))
		case telemetry.MetricProtocolParseFailedTotal:
			// (D3): parse failure counter — bounded labely model +
			// role + class ∈ {free_text,malformed_json,truncated}
			// (telemetry.ProtocolParseClass*, fixná trojica). Produkčnú sériu
			// vytvára cmd adaptér protocolParseMetric (agentloop.
			// ProtocolParseRecorder seam).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("model", "deepseek-v4.1-flash"),
				attribute.String("role", "lead"),
				attribute.String("class", telemetry.ProtocolParseClassFreeText)))
		case telemetry.MetricProtocolXMLConvertedTotal:
			// (D3): XML→envelope konverzia je SUCCESS signál — dva
			// bounded labely model+role, ŽIADNY class (XML nie je failure
			// trieda parse_failed counteru). Produkčnú sériu vytvára cmd
			// adaptér protocolParseMetric.
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("model", "deepseek-v4.1-flash"),
				attribute.String("role", "lead")))
		case telemetry.MetricProtocolDSMLConvertedTotal:
			// (AC2): DSML→envelope konverzia je SUCCESS signál — dva
			// bounded labely model+role, ŽIADNY class (DSML nie je failure
			// trieda parse_failed counteru). Produkčnú sériu vytvára cmd
			// adaptér protocolParseMetric (RecordDSMLConverted).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("model", "deepseek-v4.1-flash"),
				attribute.String("role", "lead")))
		case telemetry.MetricProtocolAliasHitTotal:
			// (AC3): alias akcie resolvovaný pred validáciou je
			// SUCCESS signál affordance vrstvy — jediný bounded label alias
			// (uzavretá štvorica invoke|call|call_tool|tool). Produkčnú sériu
			// vytvára cmd adaptér protocolParseMetric (RecordAliasHit).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("alias", telemetry.ProtocolAliasInvoke)))
		case telemetry.MetricProtocolUnknownActionTotal:
			// (požiadavka 2 / AC2): neznáma akcia s didaktickým
			// repairom — jediný bounded label action (intent kľúče + kanonické
			// akcie + "other"). Produkčnú sériu vytvára cmd adaptér
			// protocolParseMetric (RecordUnknownAction).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1, metric.WithAttributes(
				attribute.String("action", telemetry.UnknownActionMemoryWrite)))
		case telemetry.MetricProtocolDidacticRepairSuccessTotal:
			// (požiadavka 2): repair po neznámej akcii vrátil platnú
			// obálku — success counter BEZ labelov. Produkčnú sériu vytvára
			// cmd adaptér protocolParseMetric (RecordDidacticRepairSuccess).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricClosureRepairRoundsTotal:
			// (AC5): odoslané didaktické repair kolo closing
			// checklistu — objem signál BEZ labelov. Produkčnú sériu vytvára
			// cmd adaptér closureRepairMetric (RecordClosureRepairRound).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricHypothesesUndecidedAtFinalTotal:
			// (AC5): nerozhodnuté hypotézy v prijatom reporte —
			// disciplinárny dlh, counter BEZ labelov. Produkčnú sériu vytvára
			// cmd adaptér closureRepairMetric
			// (RecordHypothesesUndecidedAtFinal).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		case telemetry.MetricClosureRepairSuccessTotal:
			// (AC5): repair kolo zabralo — prijatý report bez
			// nerozhodnutých rivalov, success counter BEZ labelov. Produkčnú
			// sériu vytvára cmd adaptér closureRepairMetric
			// (RecordClosureRepairSuccess).
			c, err := meter.Int64Counter(name)
			if err != nil {
				t.Fatalf("counter %s: %v", name, err)
			}
			c.Add(t.Context(), 1)
		default:
			t.Errorf("kontraktové meno %q nemá mapu druhu inštrumentu — pridaj ju (inak test menu ticho preskočí)", name)
			continue
		}
		created++
	}
	if created == 0 {
		t.Fatal("nebol vytvorený žiadny inštrument — mapa druhov je prázdna")
	}

	ex := parseExposition(t, tgt.scrape(t))
	for _, name := range append(telemetry.BusinessMetricNames(), telemetry.FrameworkMetricNames()...) {
		if name == telemetry.MetricHTTPServerRequestDuration {
			continue
		}
		typ, ok := ex.familyType(name)
		if !ok {
			t.Errorf("kontraktové meno %q sa v scrapu neobjavilo presne; family=%v", name, ex.familyNames())
			continue
		}
		if want := strings.HasSuffix(name, "_total"); want && typ != "counter" {
			t.Errorf("%s: druh %q, očakávam counter (prípona _total bez typu counter je §2.8 rozpor)", name, typ)
		}
		if strings.HasSuffix(name, "_seconds") {
			want := "histogram"
			if name == telemetry.MetricIngestLagSeconds {
				// Výnimka z pravidla "_seconds = histogram": §2.8
				// (riadok amendovaný pre Q-101, — viz)
				// deklaruje gnothective_ingest_lag_seconds explicitne ako
				// (gauge, s). Je to stalý stav nameraný tickom (vek
				// watermarku), nie rozdelenie hodnôt, teda gauge. Pravidlo
				// histogramu ostáva pre všetky ostatné mená s príponou
				// _seconds (Q-108 durations).
				want = "gauge"
			}
			if typ != want {
				t.Errorf("%s: druh %q, očakávam %s (§2.8: durations = histogram, ingest_lag = gauge)",
					name, typ, want)
			}
		}
	}

	// Bounded label kontraktu: flow_ack_events_total musí niesť flow (requirement
	// Preklad mena nesmie ochudobniť labely — kontrolujeme to
	// priamo na sérii vytvorenej z kontraktovej konštanty.
	ackS := ex.samplesNamed(telemetry.MetricFlowAckEventsTotal)
	if len(ackS) == 0 {
		t.Errorf("%s: žiadna vzorka — counter z kontraktového mena sa neeksponuje",
			telemetry.MetricFlowAckEventsTotal)
	} else if ackS[0].labels["flow"] != "prometheus_node_health" {
		t.Errorf("%s: label flow = %q, očakávam prometheus_node_health; labely=%v",
			telemetry.MetricFlowAckEventsTotal, ackS[0].labels["flow"], ackS[0].labels)
	}

	// Bounded label kontraktu requirement: funnel_l4_bands_total musí niesť band
	// (decision record). Bez neho by sa rozdelenie P1..P4 na /metrics zlostilo
	// — band sa nikde inde neeksponuje (do DB putuje len priority_score).
	bandS := ex.samplesNamed(telemetry.MetricFunnelL4BandsTotal)
	if len(bandS) == 0 {
		t.Errorf("%s: žiadna vzorka — counter z kontraktového mena sa neeksponuje",
			telemetry.MetricFunnelL4BandsTotal)
	} else if bandS[0].labels["band"] != "P1" {
		t.Errorf("%s: label band = %q, očakávam P1; labely=%v",
			telemetry.MetricFunnelL4BandsTotal, bandS[0].labels["band"], bandS[0].labels)
	}
	// L1/L3 funnel počítadlá: existencia série BEZ business labelu (identity
	// labely project/service_* na každej sérii sú §2.8 a nie sú súčasťou
	// kardinality série). Nulová business kardinalita je súčasť kontraktu —
	// pridať flow/tool by bolo porušenie §2.8 (flow už počíta
	// flow_ack_events_total).
	for _, name := range []string{telemetry.MetricFunnelL1RoutedTotal,
		telemetry.MetricFunnelL1ConditionTotal, telemetry.MetricFunnelL1BlacklistTotal,
		telemetry.MetricFunnelL3MergedTotal} {
		s := ex.samplesNamed(name)
		if len(s) == 0 {
			t.Errorf("%s: žiadna vzorka — funnel counter sa neeksponuje", name)
			continue
		}
		for _, lb := range []string{"flow", "tool", "band", "dep", "state", "source"} {
			if v, ok := s[0].labels[lb]; ok {
				t.Errorf("%s: business label %s=%q, kontrakt T-211 má nulovú kardinalitu", name, lb, v)
			}
		}
	}

	// Framework mená MUSIA ostať bez business prefixu ani po preklade.
	for _, name := range telemetry.FrameworkMetricNames() {
		if _, ok := ex.familyType(telemetry.MetricPrefix + name); ok {
			t.Errorf("framework meno %q sa objavilo aj s prefixom %s (§2.8 Rule 1)", name, telemetry.MetricPrefix)
		}
	}
}

// Cross-signal identita (§2.8): log polia a identity labely série musia pochádzať
// z tej istej inštancie identity — inak sa Loki záznam nedá spojiť s Tempom/Grafaną
// po tom istom inštančnom kľúči. Navyše tu overíme povinné JSON polia a
// error/stack na production ceste montáže (Init + logger z tej istej Config),
// nie len na unit ceste v internal/telemetry.
func TestLogIdentityMatchesMetricIdentity(t *testing.T) {
	tgt := newScrapeTarget(t)
	log := tgt.tel.Logger("wiring")

	// (1) bežný log: povinné polia, ŽIADNE error/stack, ŽIADNE korelačné polia.
	log.Info("wiring hotový")
	// (2) chybový log: error + stack pribudnú.
	telemetry.LogError(t.Context(), log, "gauge zlyhal", errors.New("meter busy"))
	// (3) log v aktívnom spane: traceId/spanId presne pre ten span.
	ctx, span := tgt.tel.Start(t.Context(), telemetry.SpanInvestigationRun)
	log.InfoContext(ctx, "investigation beží")
	span.End()

	ex := parseExposition(t, tgt.scrape(t))
	var ti *promSample
	for i, s := range ex.samples {
		if s.name == "target_info" {
			ti = &ex.samples[i]
			break
		}
	}
	if ti == nil {
		t.Fatal("target_info chýba — identita mimo sérií (service.version) by bola nedohľadateľná")
	}

	records := decodeLogRecords(t, tgt.logs.String())
	if len(records) != 3 {
		t.Fatalf("log záznamov = %d, očakávam 3", len(records))
	}
	info, errRec, spanRec := records[0], records[1], records[2]

	// povinné JSON polia (§2.8) v KAŽDOM zázname
	for i, m := range records {
		for _, f := range []string{
			telemetry.LogFieldTimestamp, telemetry.LogFieldLevel, telemetry.LogFieldLogger,
			telemetry.LogFieldMessage, telemetry.LogFieldProject, telemetry.LogFieldServiceNamespace,
			telemetry.LogFieldServiceName, telemetry.LogFieldDeploymentEnv,
			telemetry.LogFieldInstanceID, telemetry.LogFieldVersion,
		} {
			if v, ok := m[f].(string); !ok || v == "" {
				t.Errorf("záznam %d: povinné pole %s chýba alebo je prázdne (%v)", i, f, m[f])
			}
		}
	}

	// error/stack LEN pri chybe (§2.8)
	for _, f := range []string{telemetry.LogFieldError, telemetry.LogFieldStack} {
		if v, ok := info[f]; ok {
			t.Errorf("info log nesie pole %s=%v, nesmie byť bez chyby", f, v)
		}
		if v, _ := errRec[f].(string); v == "" {
			t.Errorf("chybový log postráda pole %s (§2.8 povinné pri chybe)", f)
		}
	}
	for _, f := range []string{telemetry.LogFieldTraceID, telemetry.LogFieldSpanID} {
		if v, ok := info[f]; ok {
			t.Errorf("log bez spanu nesie korelačné pole %s=%v", f, v)
		}
		if v, _ := spanRec[f].(string); v == "" {
			t.Errorf("log v aktívnom spane postráda %s (§2.8 korelácia)", f)
		}
	}

	// identita je TA ISTÁ v logu aj v metrických labelech / target_info
	wantSame := []struct {
		logField   string
		metricLbl  string
		wantConfig string
	}{
		{telemetry.LogFieldProject, "project", tgt.cfg.Project},
		{telemetry.LogFieldServiceNamespace, "service_namespace", tgt.cfg.ServiceNamespace},
		{telemetry.LogFieldServiceName, "service_name", tgt.cfg.ServiceName},
		{telemetry.LogFieldDeploymentEnv, "deployment_environment_name", tgt.cfg.DeployEnv},
		{telemetry.LogFieldInstanceID, "service_instance_id", tgt.cfg.InstanceID},
		{telemetry.LogFieldVersion, "service_version", tgt.cfg.ServiceVersion},
	}
	for _, w := range wantSame {
		if got, _ := info[w.logField].(string); got != w.wantConfig {
			t.Errorf("log pole %s = %q, očakávam %q (§2.8 identita z Init)", w.logField, got, w.wantConfig)
		}
		if got := ti.labels[w.metricLbl]; got != w.wantConfig {
			t.Errorf("target_info label %s = %q, očakávam %q — identita logu a metrickej série sa nezhoduje",
				w.metricLbl, got, w.wantConfig)
		}
	}
	// business séria a log musia hovoriť tú istú reč aj v labeloch série
	biz := ex.samplesNamed(telemetry.MetricInvestigationsTotal)
	if len(biz) == 0 {
		t.Fatalf("%s chýba v scrapu", telemetry.MetricInvestigationsTotal)
	}
	if biz[0].labels["service_name"] != tgt.cfg.ServiceName {
		t.Errorf("séria service_name = %q, log service_name = %v — nesedia (§2.8)",
			biz[0].labels["service_name"], info[telemetry.LogFieldServiceName])
	}
}

// decodeLogRecords — JSON log záznamy z bufferu (jeden na riadok).
func decodeLogRecords(t *testing.T, buf string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log riadok nie je JSON (%v): %s", err, line)
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		t.Fatal("logger nenapísal žiadny záznam")
	}
	return out
}

// Bez api.WithMetricsHandler NESMIE /metrics existovať (404) — placeholder,
// ktorý vyzerá ako funkčný export, by klamal skrape a dashboardy (server.go to
// tak dokumentuje; tu je to zachytené ako kontrakt).
func TestMetricsRouteAbsentWithoutHandler(t *testing.T) {
	srv := httptest.NewServer(api.NewServer(domain.Config{Version: domain.ServiceVersion}))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("GET /metrics bez handlera = %d, očakávam 404", resp.StatusCode)
	}
	for _, path := range []string{"/healthz", "/version"} {
		r, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if r.StatusCode != 200 {
			t.Errorf("GET %s = %d, očakávam 200", path, r.StatusCode)
		}
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: kontraktné cases notify_tier_total{tier,result} + notify_digest_entries unit "1")

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/ornith-1.5 (scrapeTarget.logs → ctSafeLogBuf — shared log sink montovaných workerov, holý bytes.Buffer padal pod -race v ct1_store_db a main_run testoch)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4 remediation: newScrapeTarget fixture observácia FastPathTTFASeconds.Record 42.0 — pitfall note; TestScrapeGoldenSignals fastpath_ttfa_seconds arm)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement AK-3b: scrape contract emit arm so_envelope_disabled_total — bez labelov §2.8, produkcia cez cmd adaptér soEnvelopeMetric)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4b: scrape contract emit arm pre llm_empty_output_total{model,role} — bounded label fixture deepseek-v4.1-flash/lead)
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D2: scrape contract emit arm rozšírený o bounded class label — fixture class=E-stop, fixná trojica E-stop|E-length|E-transport)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S1 AK-4: translation test arm absence_unflagged_total — counter bez labelov, produkcia cmd adaptér absenceUnflaggedMetric + absence mapa survivor repairu)

// TestSubAgentMetricVocabPinAgentloop — review finding (E4, §E4.5)
// pin agentloop ↔ telemetry pre bounded slovník sub-agentných metrík. agentloop
// NESMIE importovať telemetry (vrstvenie §4.5), takže hodnoty labelov
// existujú na dvoch miestach a jediné, čo ich drží zhodné, je tento test
// (rovnaká kultúra ako pin elimination repair outcome slovníka). Zmena jednej
// strany bez druhej = tichý rozpad dashboardu / neplatná kardinalita §2.8.
func TestSubAgentMetricVocabPinAgentloop(t *testing.T) {
	pins := []struct {
		name           string
		agentloopValue string
		telemetryValue string
	}{
		{"outcome_ok", agentloop.SubAgentOutcomeOK, telemetry.SubAgentCallOutcomeOK},
		{"outcome_rejected", agentloop.SubAgentOutcomeRejected, telemetry.SubAgentCallOutcomeRejected},
		{"outcome_error", agentloop.SubAgentOutcomeError, telemetry.SubAgentCallOutcomeError},
		{"outcome_step_cap", agentloop.SubAgentOutcomeStepCap, telemetry.SubAgentCallOutcomeStepCap},
		{"type_search", string(agentloop.SubAgentSearch), telemetry.SubAgentCallTypeSearch},
		{"type_analyze", string(agentloop.SubAgentAnalyze), telemetry.SubAgentCallTypeAnalyze},
		{"type_verify", string(agentloop.SubAgentVerify), telemetry.SubAgentCallTypeVerify},
	}
	for _, p := range pins {
		if p.agentloopValue != p.telemetryValue {
			t.Fatalf("%s: agentloop=%q, telemetry=%q (bounded slovník sa rozišiel)",
				p.name, p.agentloopValue, p.telemetryValue)
		}
	}
	// Bounded projekcia: známe hodnoty prechádzajú, neznáme padajú na "unknown"
	// (kardinalita ostáva fixná, §2.8).
	if got := telemetry.SubAgentCallOutcomeBounded(telemetry.SubAgentCallOutcomeStepCap); got != telemetry.SubAgentCallOutcomeStepCap {
		t.Fatalf("bounded outcome projektuje známu hodnotu na %q", got)
	}
	if got := telemetry.SubAgentCallOutcomeBounded("free_text_from_model"); got != telemetry.SubAgentLabelUnknown {
		t.Fatalf("bounded outcome neznámu hodnotu projektuje na %q, čakám %q", got, telemetry.SubAgentLabelUnknown)
	}
	if got := telemetry.SubAgentCallTypeBounded("lead"); got != telemetry.SubAgentLabelUnknown {
		t.Fatalf("bounded type 'lead' projektuje na %q, čakám %q", got, telemetry.SubAgentLabelUnknown)
	}
}

// TestToolChunkOutcomeVocabPinAgentloop — (IA audit 2026-11-26)
// bounded outcome slovník pre gnothective_tool_result_chunk_requests_total musí
// byť v agentloop (emitent) aj telemetrii (label slovník) totožný; inak by cmd
// adaptér projektoval platný outcome na "unknown".
func TestToolChunkOutcomeVocabPinAgentloop(t *testing.T) {
	pins := []struct {
		name           string
		agentloopValue string
		telemetryValue string
	}{
		{"served", agentloop.ToolChunkOutcomeServed, telemetry.ToolChunkOutcomeServed},
		{"complete", agentloop.ToolChunkOutcomeComplete, telemetry.ToolChunkOutcomeComplete},
		{"error", agentloop.ToolChunkOutcomeError, telemetry.ToolChunkOutcomeError},
	}
	for _, p := range pins {
		if p.agentloopValue != p.telemetryValue {
			t.Fatalf("%s: agentloop=%q, telemetry=%q (bounded slovník sa rozišiel)",
				p.name, p.agentloopValue, p.telemetryValue)
		}
	}
	// Bounded projekcia: známe hodnoty prechádzajú, neznáme padajú na "unknown".
	if got := toolChunkOutcomeBounded(telemetry.ToolChunkOutcomeServed); got != telemetry.ToolChunkOutcomeServed {
		t.Fatalf("bounded outcome projektuje známu hodnotu na %q", got)
	}
	if got := toolChunkOutcomeBounded("free_text_from_model"); got != telemetry.SubAgentLabelUnknown {
		t.Fatalf("bounded outcome neznámu hodnotu projektuje na %q, čakám %q", got, telemetry.SubAgentLabelUnknown)
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: TestContractNamesWithoutProducerSurviveTranslation — case pre päť nových mien: štyri label-less counters bez atribútov, evidence_truncated_renders_total s bounded labelom surface=lead)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: scrape contract case pre gnothective_repair_tool_calls_total{outcome} — bounded outcome label, produkcia agentloop + cmd adaptér eliminationRepairMetric)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (komentár absence_unflagged_total prípadu — živý typ eliminationAbsence namiesto mŕtvej terminológie; bez zmeny testov)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (contract map case pre gnothective_tool_result_truncated_total{tool} a gnothective_tool_result_chunk_requests_total{outcome} + TestToolChunkOutcomeVocabPinAgentloop — agentloop↔telemetry parita bounded outcome slovníka)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (AC3: contract map case pre gnothective_protocol_alias_hit_total{alias} + TestProtocolAliasVocabPinAgentloop — každý telemetry alias label resolvuje agentloop parser na tool_call, bounded projekcia drží kardinalitu 4)

// TestProtocolParseClassVocabPinAgentloop — (D3): bounded class
// slovník pre gnothective_protocol_parse_failed_total musí byť v agentloop
// (emitent) aj telemetrii (label slovník) totožný; inak by cmd adaptér
// projektoval platnú failure triedu na malformed_json a dashboard by stratil
// free_text/truncated rozmer.
func TestProtocolParseClassVocabPinAgentloop(t *testing.T) {
	pins := []struct {
		name           string
		agentloopValue string
		telemetryValue string
	}{
		{"free_text", agentloop.ProtocolParseClassFreeText, telemetry.ProtocolParseClassFreeText},
		{"malformed_json", agentloop.ProtocolParseClassMalformedJSON, telemetry.ProtocolParseClassMalformedJSON},
		{"truncated", agentloop.ProtocolParseClassTruncated, telemetry.ProtocolParseClassTruncated},
	}
	for _, p := range pins {
		if p.agentloopValue != p.telemetryValue {
			t.Fatalf("%s: agentloop=%q, telemetry=%q (bounded slovník sa rozišiel)",
				p.name, p.agentloopValue, p.telemetryValue)
		}
	}
	// Bounded projekcia: známe hodnoty prechádzajú, XML (success, nie failure)
	// padá na fail-closed malformed_json.
	if got := telemetry.ProtocolParseClassBounded(agentloop.ProtocolParseClassTruncated); got != telemetry.ProtocolParseClassTruncated {
		t.Fatalf("bounded class projektuje známu hodnotu na %q", got)
	}
	if got := telemetry.ProtocolParseClassBounded("xml_converted"); got != telemetry.ProtocolParseClassMalformedJSON {
		t.Fatalf("bounded class neznámu hodnotu projektuje na %q, čakám %q", got, telemetry.ProtocolParseClassMalformedJSON)
	}
}

// TestProtocolAliasVocabPinAgentloop — (AC3): každý bounded alias
// label telemetrie musí reálny parser (agentloop) resolvovať na tool_call a
// projekcia musí držať kardinalitu 4 — inak by dashboard stratil alias rozmer
// alebo by adaptér ticho zahodil platnú sériu.
func TestProtocolAliasVocabPinAgentloop(t *testing.T) {
	for _, alias := range []string{
		telemetry.ProtocolAliasInvoke, telemetry.ProtocolAliasCall,
		telemetry.ProtocolAliasCallTool, telemetry.ProtocolAliasTool,
	} {
		var resp agentloop.ModelResponse
		raw := `{"action":"` + alias + `","tool":"loki_query"}`
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			t.Fatalf("alias %q: parser ho neresolvuje: %v", alias, err)
		}
		if resp.Action != agentloop.ActionToolCall {
			t.Fatalf("alias %q: action=%q, čakám tool_call", alias, resp.Action)
		}
		if got := telemetry.ProtocolAliasBounded(alias); got != alias {
			t.Fatalf("bounded projekcia zmenila platný alias %q → %q", alias, got)
		}
	}
	if got := telemetry.ProtocolAliasBounded("novel_alias"); got != "" {
		t.Fatalf("neznámy alias projektuje na %q, čakám \"\" (observácia sa zahodí)", got)
	}
}

// TestUnknownActionVocabPinAgentloop — (požiadavka 2 / AC2): každý
// bounded label telemetrie musí agentloop emitent projektovať na seba samého
// (inak by adaptér ticho premenil platnú sériu na "other"), catch-all "other"
// je zhodný na oboch stranách a agentloop nikdy nevyprodukuje label mimo
// telemetry množine — parita drží kardinalitu §2.8.
func TestUnknownActionVocabPinAgentloop(t *testing.T) {
	for _, label := range []string{
		telemetry.UnknownActionMemoryWrite, telemetry.UnknownActionRemember,
		telemetry.UnknownActionNote,
	} {
		if got := agentloop.UnknownActionLabel(label); got != label {
			t.Fatalf("agentloop projekcia zmenila telemetry label %q → %q", label, got)
		}
		if got := telemetry.UnknownActionBounded(label); got != label {
			t.Fatalf("telemetry projekcia zmenila vlastný label %q → %q", label, got)
		}
	}
	if got := agentloop.UnknownActionLabel("florb"); got != telemetry.UnknownActionOther {
		t.Fatalf("agentloop catch-all = %q, telemetry other = %q", got, telemetry.UnknownActionOther)
	}
	for _, in := range []string{"memory_write", "remember", "note", "plan", "tool_call",
		"finding", "final_report", "florb", "", "Memory-Write"} {
		if got := agentloop.UnknownActionLabel(in); telemetry.UnknownActionBounded(got) != got {
			t.Fatalf("agentloop label %q (z %q) nie je v telemetry množine", got, in)
		}
	}
	if got := telemetry.UnknownActionBounded("novel_action"); got != telemetry.UnknownActionOther {
		t.Fatalf("neznáma hodnota projektuje na %q, čakám %q", got, telemetry.UnknownActionOther)
	}
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (IMP-3/D3: scrape contract arms pre gnothective_protocol_parse_failed_total{model,role,class} a gnothective_protocol_xml_converted_total{model,role} + TestProtocolParseClassVocabPinAgentloop — agentloop↔telemetry parita bounded class slovníka)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (požiadavka 2 / AC2: contract arms pre gnothective_protocol_unknown_action_total{action} a gnothective_protocol_didactic_repair_success_total + TestUnknownActionVocabPinAgentloop — agentloop↔telemetry parita bounded action labelu a catch-all "other")
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (S3/AC5: instrument-kind map arms pre gnothective_closure_repair_rounds_total, gnothective_hypotheses_undecided_at_final_total a gnothective_closure_repair_success_total — všetky Int64Counter bez labelov; chýbajúca mapa = fatals v CI)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: instrument-kind map arm pre gnothective_notify_links_total{kind=investigation} — bez mapy test menu ticho preskočí)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
