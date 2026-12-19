package telemetry

// Init degradácia kontrakt (CT-3, §2.8).
//
// Pôvodný `Init` padal fatálne, ak sa OTLP exportér nedal zostaviť
// (tracerProviderOpts → newTraceExporter → chyba → Init vracia error) — teda
// OTLP endpoint bol SINGLE POINT OF FAILURE pre štart celej služby. Issue #94
// vyžaduje DEGRADOVANÝ REŽIM: exportér nie je SPOF — pri chybe konštrukcie sa
// iba loguje WARN, vynechá sa OTLP batch SpanProcessor a spany sa recordujú
// in-memory SDK TracerProviderom (traceId/spanId pre koreláciu logov zachované,
// NIE trace/noop). Validate/Resource zostávajú fatálne (config kontrakt).
//
// Beží pod `-race` (AGENTS.md Testing) — log buffer je preto mutex-guarded
// (pitfall note: holý *bytes.Buffer je DATA RACE).

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"
)

// syncBuffer — mutex-guarded bytes.Buffer pre `-race` bezpečné čítanie logov.
// slog handler (Write) aj test (String) pristupujú z rôznych goroutines
// (batcher/handoff píšu async); holý *bytes.Buffer by bol DATA RACE
// (pitfall note), preto každý prístup cez mutex.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logsFrom — decode JSON logov z mutex-guarded bufferu (jeden záznam na riadok).
func logsFrom(t *testing.T, sb *syncBuffer) []map[string]any {
	t.Helper()
	return decodeLogLines(t, bytes.NewBufferString(sb.String()))
}

// hasWarnLevel — true, ak niektorý záznam má level WARN.
func hasWarnLevel(logs []map[string]any) bool {
	for _, m := range logs {
		if v, _ := m[LogFieldLevel].(string); v == "WARN" {
			return true
		}
	}
	return false
}

// hasTraceID — true, ak niektorý záznam nesie daný traceId (korelácia logov).
func hasTraceID(logs []map[string]any, want string) bool {
	for _, m := range logs {
		if v, _ := m[LogFieldTraceID].(string); v == want {
			return true
		}
	}
	return false
}

// Well-formed ALE nedosiahnuteľný OTLP endpoint (uzavretý port 127.0.0.1:1):
// otlptracehttp.New je lazy (v1.46.0 nedialuje pri New), exportér sa zostaví
// a Init NEpadne. Overenie, že unreachable endpoint nie je single point of
// failure (T1) — spany prúdia do capture procesora a traceId žije
// v logoch aj bez live collectora.
func TestInitDegradesGracefullyOnUnreachableEndpoint(t *testing.T) {
	cfg := testConfig()
	cfg.OTLPEndpoint = "http://127.0.0.1:1" // well-formed, port closed
	sb := &syncBuffer{}
	cap := &captureExporter{}

	tel, err := Init(t.Context(), cfg,
		WithSpanProcessor(newSimpleProcessor(cap)),
		WithLoggerProvider(NewLoggerProvider(cfg, sb)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init na nedosiahnuteľnom well-formed endpointe musí byť nil (degradovaný režim / nie SPOF): %v", err)
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	t.Cleanup(func() { _ = tel.Shutdown(shutCtx) })

	// span sa emitne do capture procesora (SimpleSpanProcessor = export ihneď po End)
	ctx, span := tel.Start(t.Context(), SpanInvestigationRun)
	sc := span.SpanContext()
	tel.Logger("worker").InfoContext(ctx, "investigation beží aj bez collectora")
	span.End()

	// spany prúdia do capture procesora — nie trace/noop (traceId/spanId žijú)
	if cap.count() != 1 {
		t.Fatalf("capture procesor dostal %d spanov, očakávam 1 (spany sa musia recordovať in-memory)", cap.count())
	}
	if got := cap.last().SpanContext().TraceID(); got != sc.TraceID() {
		t.Errorf("exportovaný span nesedí s aktívnym traceId %s", got)
	}

	// log nesie traceId aktívneho spanu — korelácia zachovaná aj bez collectora
	logs := logsFrom(t, sb)
	if !hasTraceID(logs, sc.TraceID().String()) {
		t.Errorf("žiaden log nenesie traceId %s aktívneho spanu (korelácia logov stratená)", sc.TraceID().String())
	}
}

// Degradovaný režim (T2): keď sa OTLP exportér NEDÁ zostaviť, Init
// NEpadne (nie SPOF) — WARN + vynechanie batchera + spany in-memory + žiadny panic.
//
// Povšik: malformed URL / prázdny host zachytí už cfg.Validate (config kontrakt,
// §2.8 — negatívne testované v TestInitStillFailsOnInvalidConfig), takže cez Init
// nie sú dosiahnuteľné. Exporter-construction chybu preto vyvoláme Init-reachable
// spôsobom: deadline kontext → otlptracehttp.New zlyhá pri inak platnom endpointe.
// Samotné malformed/empty-host vstupy overíme priamo na newTraceExporter (dôkaz,
// že ide o tú istú triedu chyby, ktorú degradovaná vetva spracuje).
func TestInitDegradesWhenExporterConstructionFails(t *testing.T) {
	t.Run("Init neberie exportér ako SPOF (WARN + in-memory spany)", func(t *testing.T) {
		getenv := mapGetenv(map[string]string{
			EnvProject:          DefaultProject,
			EnvServiceNamespace: DefaultServiceNamespace,
			EnvServiceName:      DefaultServiceName,
			EnvDeployEnv:        DeployDev,
			EnvOTLPEndpoint:     "https://tempo.ashlin.example:4318", // platný, prejde Validate
		})
		cfg := configFromEnv(getenv, "gnothective", 4321)
		cfg.ServiceVersion = "1.2.3-test+abc" // jediný zdroj je ldflags build-info

		sb := &syncBuffer{}
		cap := &captureExporter{}

		// deadline-exceeded kontext → otlptracehttp.New zlyhá (exporter construction error)
		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		defer cancel()
		<-ctx.Done()

		tel, err := Init(ctx, cfg,
			WithSpanProcessor(newSimpleProcessor(cap)),
			WithLoggerProvider(NewLoggerProvider(cfg, sb)),
			WithoutGlobalRegistration(),
		)
		if err != nil {
			t.Fatalf("degradovaný režim: Init musí vrátiť nil (exportér nie je SPOF), got %v", err)
		}
		defer func() { _ = tel.Shutdown(context.Background()) }()

		// WARN prítomný v captured logoch (žiadny panic — test dobehol do konca)
		if !hasWarnLevel(logsFrom(t, sb)) {
			t.Errorf("degradovaný režim musí vydať WARN: logy = %s", sb.String())
		}

		// spany sa recordujú in-memory (SDK TracerProvider bez OTLP batchera)
		_, span := tel.Start(t.Context(), SpanInvestigationRun)
		span.End()
		if cap.count() == 0 {
			t.Errorf("degradovaný režim zahodil spany — musia sa recordovať in-memory (traceId/spanId pre logy)")
		}
	})

	t.Run("newTraceExporter zlyhá na malformed URL / prázdny host", func(t *testing.T) {
		// overenie, že práve tieto vstupy sú exporter-construction error, ktorý
		// degradovaná vetva v tracerProviderOpts spracuje (WARN + vynechanie batchera).
		cfg := testConfig()
		for _, ep := range []string{"http://", "not-a-url", ":///nohost"} {
			cfg.OTLPEndpoint = ep
			if _, err := newTraceExporter(context.Background(), cfg); err == nil {
				t.Errorf("endpoint %q: newTraceExporter musí zlyhať (exporter construction error), nie nil", ep)
			}
		}
	})
}

// Negatívny test (config kontrakt, §2.8): aj po zavedení degradovaného režimu
// pre OTLP exportér zostáva cfg.Validate FATÁLNY. Zlá identita/prostredie =
// štart zlyhá (nie WARN), lebo telemetria bez identity nie je dohľadateľná
// (AK requirement). Init musí STÁLE vrátiť error.
func TestInitStillFailsOnInvalidConfig(t *testing.T) {
	getenv := mapGetenv(map[string]string{
		EnvProject:          DefaultProject,
		EnvServiceNamespace: DefaultServiceNamespace,
		EnvServiceName:      DefaultServiceName,
		EnvDeployEnv:        "production", // MIMO množiny {dev,staging,prod,local-dev}
		EnvOTLPEndpoint:     "",
	})
	cfg := configFromEnv(getenv, "gnothective", 4321)
	cfg.ServiceVersion = "1.2.3-test+abc"

	tel, err := Init(context.Background(), cfg, WithoutGlobalRegistration())
	if err == nil {
		_ = tel.Shutdown(context.Background())
		t.Fatalf("Init s neplatnou hodnotou %s=%q musí zlyhať (Validate zostáva fatálny), ale vrátil nil",
			EnvDeployEnv, "production")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
