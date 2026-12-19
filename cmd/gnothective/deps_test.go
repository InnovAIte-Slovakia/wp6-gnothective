package main

// Testy cmd adaptra závislostí (requirement): kontraktová metrika
// gnothective_deps_state (ManualReader + metricdata, nie len konštanty),
// montážna tabuľka viazaná na maticu §2.10 a GNOT_DEPS_DISABLED vypínač.
// Žiadne reálne DB ani HTTP endpointy: stub pingery, falošné URL.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/deps"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// stubPinger — riaditeľný deps.Pinger (fail prepína výsledok, žiadne I/O).
type stubPinger struct {
	fail  atomic.Bool
	calls atomic.Int64
}

func (s *stubPinger) Ping(context.Context) error {
	s.calls.Add(1)
	if s.fail.Load() {
		return errors.New("stub: nedostupné")
	}
	return nil
}

// testTelConfig — platná identita pre telemetry.Init (§2.8 validácia);
// žiadne OS prostredie (deterministické, paralelne-safe).
func testTelConfig() telemetry.Config {
	return telemetry.Config{
		Project:          telemetry.DefaultProject,
		ServiceNamespace: telemetry.DefaultServiceNamespace,
		ServiceName:      telemetry.DefaultServiceName,
		ServiceVersion:   "0.0.0-test",
		DeployEnv:        telemetry.DeployDev,
		InstanceID:       "gnot-test@1",
	}
}

func depsTestConfig() config.Config {
	return config.Config{
		LokiBaseURL:          "http://loki.obs:3100",
		LiteLLMBaseURL:       "https://litellm.example.com",
		OIDCIssuer:           "https://kc.ashlin/realms/ashlin",
		DepsDBInterval:       config.DefaultDepsDBInterval,
		DepsLokiInterval:     config.DefaultDepsLokiInterval,
		DepsLLMInterval:      config.DefaultDepsLLMInterval,
		DepsKeycloakInterval: config.DefaultDepsKeycloakInterval,
		// SMTP: produkčné defaulty (§4.3), aby newDepsRegistry zmontoval platný
		// transport (M4b) aj v teste — rovnaké hodnoty ako config.Load bez env.
		SmtpHost:     config.DefaultSmtpHost,
		SmtpPort:     config.DefaultSmtpPort,
		SmtpFrom:     config.DefaultSmtpFrom,
		SmtpStartTLS: config.DefaultSmtpStartTLS,
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
}

// registry so stub pingermi (bez DB poolu — ten testuje iný test).
func stubRegistry(t *testing.T, cfg config.Config, disabled []string) (*deps.Registry, map[string]*stubPinger) {
	t.Helper()
	pingers := map[string]*stubPinger{
		"db": {}, "loki": {}, "llm": {}, "keycloak": {}, "smtp": {},
	}
	specs := filterDisabledDeps(depsSpecTable(cfg), disabled, discardLogger())
	units := make([]deps.Unit, 0, len(specs))
	for _, s := range specs {
		p := pingers[s.Name]
		if p == nil {
			p = &stubPinger{}
			pingers[s.Name] = p
		}
		units = append(units, deps.Unit{Spec: s, Pinger: p})
	}
	reg, err := deps.NewRegistry(units)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg, pingers
}

// HLAVNÝ checkpoint kroku 2.2: gnothective_deps_state je pozorovaný gauge
// s kontraktovými labelmi {dep,state} a číselným mappingom
// ok=0/degraded=1/down=2/unknown=3. Zlyhanie → fatálna chyba, nikdy ticho.
func TestRegisterDepsStateGaugeContract(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.Init(t.Context(), testTelConfig(),
		telemetry.WithMetricReader(reader), telemetry.WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	if err := registerDepsStateGauge(tel.Meter(), reg); err != nil {
		t.Fatalf("registerDepsStateGauge: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var gauge *metricdata.Gauge[float64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricDepsState {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[float64])
			if !ok {
				t.Fatalf("%s: dátový typ %T, očakávam Gauge[float64]", m.Name, m.Data)
			}
			gauge = &g
		}
	}
	if gauge == nil {
		t.Fatalf("%s chýba v exporte (gauge sa neregistrovala)", telemetry.MetricDepsState)
	}
	if len(gauge.DataPoints) != 5 {
		t.Fatalf("datapointov = %d, očakávam 5 (jeden na závislosť: db, loki, llm, keycloak, smtp)",
			len(gauge.DataPoints))
	}

	// Ešte pred prvým pingom: všetky série unknown=3 (mapping deps.State.
	// Code() — never-probed nie je ok ani down).
	seen := map[string]float64{}
	for _, dp := range gauge.DataPoints {
		attrs := dp.Attributes.ToSlice()
		var dep, state string
		for _, kv := range attrs {
			switch string(kv.Key) {
			case "dep":
				dep = kv.Value.AsString()
			case "state":
				state = kv.Value.AsString()
			case "criticality":
				t.Errorf("%s: label criticality je mimo kontrakt §2.8 ({dep,state})", telemetry.MetricDepsState)
			default:
				t.Errorf("%s: nečakaný label %q", telemetry.MetricDepsState, kv.Key)
			}
		}
		if dep == "" || state == "" {
			t.Fatalf("séria bez labelov dep/state: %v", attrs)
		}
		if state != "unknown" {
			t.Errorf("%s: pred prvým pingom state = %q, očakávam unknown", dep, state)
		}
		seen[dep] = dp.Value
	}
	for _, dep := range []string{"db", "loki", "llm", "keycloak", "smtp"} {
		if v, ok := seen[dep]; !ok {
			t.Errorf("séria dep=%s chýba", dep)
		} else if v != 3 {
			t.Errorf("dep=%s: hodnota = %v, očakávam 3 (unknown)", dep, v)
		}
	}
}

// Gauge musí vidieť SKUTOČNÝ stav registry (nie snapshot zo štartu):
// závislosť padne → séria dep,state=down s hodnotou 2, ostatné ok=0.
func TestDepsStateGaugeReflectsLiveState(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.Init(t.Context(), testTelConfig(),
		telemetry.WithMetricReader(reader), telemetry.WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	cfg := depsTestConfig()
	cfg.DepsDBInterval = 10 * time.Millisecond
	cfg.DepsLokiInterval = 10 * time.Millisecond
	reg, pingers := stubRegistry(t, cfg, []string{"llm", "keycloak"})

	// db (fatal) padne, loki žije — Run tiká bez maina.
	pingers["db"].fail.Store(true)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go deps.Run(runCtx, reg, discardLogger())

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := reg.Snapshot()
		if len(st) == 2 && st[0].State == deps.StateDown && st[1].State == deps.StateOK {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	if err := registerDepsStateGauge(tel.Meter(), reg); err != nil {
		t.Fatalf("registerDepsStateGauge: %v", err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	got := map[string]float64{}
	states := map[string]string{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricDepsState {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[float64])
			if !ok {
				t.Fatalf("dátový typ %T, očakávam Gauge[float64]", m.Data)
			}
			for _, dp := range g.DataPoints {
				var dep string
				state := "unknown"
				for _, kv := range dp.Attributes.ToSlice() {
					switch string(kv.Key) {
					case "dep":
						dep = kv.Value.AsString()
					case "state":
						state = kv.Value.AsString()
					}
				}
				got[dep] = dp.Value
				states[dep] = state
			}
		}
	}
	if got["db"] != 2 || states["db"] != "down" {
		t.Errorf("db: hodnota=%v state=%q, očakávam 2/down", got["db"], states["db"])
	}
	if got["loki"] != 0 || states["loki"] != "ok" {
		t.Errorf("loki: hodnota=%v state=%q, očakávam 0/ok", got["loki"], states["loki"])
	}
	if _, ok := got["llm"]; ok {
		t.Error("vypnutá závislosť sa nesmie objaviť v metrike")
	}
	if reg.Ready() {
		t.Error("fatal down musí držať readiness false (F-803: readiness padá len pri DB down)")
	}
}

// Montážna tabuľka = kópie matice §2.10: mená, typy, kritickosti, endpointy
// zo §4.3 a periódy F-801. Test kotví, aby sa adaptér nerozišiel s normou
// (ani s tým, že db nesmie niesť DSN).
//
// smtp (requirement, D3; §2.10 „smtp"): notifikačný transport.
// Endpoint je PRÁZDNY zámerne — probe NIE JE HTTP GET (deps.Type.needsEndpoint
// výnimka); sondu dodáva smtpPinger v newDepsRegistry. Kritickosť medium:
// výpadok SMTP nesmie zastaviť službu ani verdict (pravidlo 3).
func TestDepsSpecTableMatchesMatrix(t *testing.T) {
	cfg := depsTestConfig()
	specs := depsSpecTable(cfg)
	if len(specs) != 5 {
		t.Fatalf("závislostí = %d, očakávam 5 (db, loki, llm, keycloak, smtp)", len(specs))
	}
	want := []deps.Spec{
		{Name: "db", Type: deps.TypeDB, Endpoint: "", Interval: 30 * time.Second, Criticality: deps.CriticalityFatal},
		{Name: "loki", Type: deps.TypeLoki, Endpoint: "http://loki.obs:3100", Interval: time.Minute, Criticality: deps.CriticalityHigh},
		{Name: "llm", Type: deps.TypeLLM, Endpoint: "https://litellm.example.com", Interval: time.Minute, Criticality: deps.CriticalityHigh},
		{Name: "keycloak", Type: deps.TypeKeycloak, Endpoint: "https://kc.ashlin/realms/ashlin", Interval: 2 * time.Minute, Criticality: deps.CriticalityHigh},
		{Name: "smtp", Type: deps.TypeSMTP, Endpoint: "", Interval: time.Minute, Criticality: deps.CriticalityMedium},
	}
	for i, w := range want {
		got := specs[i]
		if got.Name != w.Name || got.Type != w.Type || got.Endpoint != w.Endpoint ||
			got.Interval != w.Interval || got.Criticality != w.Criticality {
			t.Errorf("riadok %d: %+v, očakávam %+v", i, got, w)
		}
	}
	if specs[0].Endpoint != "" {
		t.Error("db spec nesmie niesť endpoint (DSN je sekret, health ide cez pool)")
	}
	if specs[4].Endpoint != "" {
		t.Error("smtp spec nesmie niesť endpoint (probe je transport-backed, nie HTTP GET — D3)")
	}
}

// GNOT_DEPS_DISABLED: vypnutie podľa mena (case-insensitive), neznáme meno
// WARN (preklep nesmie ostať tichý).
func TestFilterDisabledDeps(t *testing.T) {
	t.Run("vypne mená bez rozdielu veľa písmen", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		got := filterDisabledDeps(depsSpecTable(depsTestConfig()), []string{" Keycloak ", "LLM"}, logger)
		if len(got) != 3 || got[0].Name != "db" || got[1].Name != "loki" || got[2].Name != "smtp" {
			t.Fatalf("po vypnutí = %v, očakávam db,loki,smtp", names(got))
		}
		out := logs.String()
		if !strings.Contains(out, "vypnutá") || !strings.Contains(out, "keycloak") {
			t.Errorf("vypnutie nie je logované: %s", out)
		}
	})

	t.Run("neznáme meno WARN", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		got := filterDisabledDeps(depsSpecTable(depsTestConfig()), []string{"postgres"}, logger)
		if len(got) != 5 {
			t.Fatalf("neznáme menu musí nechať všetko, máme %v", names(got))
		}
		if out := logs.String(); !strings.Contains(out, "WARN") || !strings.Contains(out, "postgres") {
			t.Errorf("preklep vo vypínači nie je WARN: %s", out)
		}
	})

	t.Run("bez vypínania bez zmien", func(t *testing.T) {
		specs := depsSpecTable(depsTestConfig())
		if got := filterDisabledDeps(specs, nil, discardLogger()); len(got) != len(specs) {
			t.Errorf("nil disabled zmenilo zoznam: %v", names(got))
		}
	})
}

func names(specs []deps.Spec) []string {
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.Name)
	}
	return out
}

// TestSMTPPingerDelegatesToTransportCheck — M4b: pinger vždy má transport
// (namontovaný v newDepsRegistry z configu) a Ping = transport.Check(ctx).
// Overenie delegácie bez siete: zrušený ctx ⇒ Check vráti „smtp check: context: ..."
// BEZ dialu (rýchle, deterministické). Prefix „smtp check" dokazuje, že Ping volá
// transport.Check (delegácia), nie vlastnú logiku — a chybu prepúšťa VERNE ďalej
// (deps framework z nej urobí stav down). Pinger neloguje — rovnaký režim ako
// HTTPPinger/dbPoolPinger.
func TestSMTPPingerDelegatesToTransportCheck(t *testing.T) {
	tr, err := notify.NewSmtpTransport(notify.SmtpConfig{
		Host: "127.0.0.1", Port: 1, From: "t@example.com", StartTLS: "auto",
	})
	if err != nil {
		t.Fatalf("NewSmtpTransport: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := (smtpPinger{transport: tr}).Ping(ctx)
	if got == nil || !strings.Contains(got.Error(), "smtp check") {
		t.Fatalf("ping: %v, chcem chybu z transport.Check (prefix 'smtp check')", got)
	}
}

// smtp montáž registry (requirement, M4b): newDepsRegistry dosadí pre smtp
// transport-backed pinger (nie HTTP — prázdny endpoint by inak zhodil štart na
// fail-faste za neplatnou URL, presne dôvod `needsEndpoint` výnimky). Stav po
// montáži je unknown (newDepsRegistry nepinguje — robí až startDepsRun), nie
// „vymyslený ok" ani „predčasný down".
func TestSMTPPingerLeavesStateUnknown(t *testing.T) {
	// Reálna montážna cesta: smtp spec má prázdny endpoint, takže HTTPPinger
	// by vrátil chybu a newDepsRegistry by zlyhal — to je nepriamy dôkaz, že
	// vetva pre smtp je vyhradená a montáž sa nevyhne pádu len náhodou.
	pool, pErr := pgxpool.New(t.Context(), "postgres://127.0.0.1:1/gnothective_test")
	if pErr != nil {
		t.Fatalf("pgxpool.New (len lazy, bez spojenia): %v", pErr)
	}
	defer pool.Close()
	reg, err := newDepsRegistry(depsTestConfig(), pool, discardLogger())
	if err != nil {
		t.Fatalf("newDepsRegistry so smtp spec: %v (smtp musí mať transport-backed sondu, nie HTTP)", err)
	}
	var smtpState string
	var smtpCritical deps.Criticality
	seenNames := map[string]bool{}
	for _, st := range reg.Snapshot() {
		seenNames[st.Name] = true
		if st.Name == "smtp" {
			smtpState = st.State.String()
			smtpCritical = st.Criticality
		}
	}
	if !seenNames["smtp"] {
		t.Fatalf("registry nemá smtp jednotku (montáž tabuľky zlyhala): %v", seenNames)
	}
	if smtpState != deps.StateUnknown.String() {
		t.Fatalf("smtp stav po montáži = %q, chcem unknown (ešte nemeraný, nie down)", smtpState)
	}
	if smtpCritical == deps.CriticalityFatal {
		t.Fatal("smtp nesmie byť fatal — readiness by padla na notifikačnom výpadku")
	}
	if !reg.Ready() {
		t.Fatal("smtp v stave unknown nesmie držať readiness false (unknown nie je down)")
	}
}

// Fail-fast montáže: nil pool (wiring chyba — db ping by panicol) a
// zlý endpoint (falošné health ok sú horšie ako žiadne).
func TestNewDepsRegistryFatalWiring(t *testing.T) {
	t.Run("nil pool", func(t *testing.T) {
		if _, err := newDepsRegistry(depsTestConfig(), nil, discardLogger()); err == nil {
			t.Fatal("nil pool musí zlyhať (db ping bez poolu panicne)")
		} else if !strings.Contains(err.Error(), "pool") {
			t.Errorf("chyba neobsahuje 'pool': %v", err)
		}
	})

	t.Run("zlý loki endpoint", func(t *testing.T) {
		cfg := depsTestConfig()
		cfg.LokiBaseURL = "loki:3100" // bez schémy/hosta — config §4.3 by to odmietol, adaptér tiež
		pool, pErr := pgxpool.New(t.Context(), "postgres://127.0.0.1:1/gnothective_test")
		if pErr != nil {
			t.Fatalf("pgxpool.New (len lazy, bez spojenia): %v", pErr)
		}
		defer pool.Close()
		_, err := newDepsRegistry(cfg, pool, discardLogger())
		if err == nil {
			t.Fatal("neplatný endpoint musí zlyhať")
		}
		if !strings.Contains(err.Error(), "loki") {
			t.Errorf("chyba neobsahuje meno závislosti: %v", err)
		}
	})
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S5: depsTestConfig SMTP defaulty; TestSMTPPingerDelegatesToTransportCheck — Ping = transport.Check; TestSMTPPingerLeavesStateUnknown → montáž registry, unknown stav)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
