package telemetry

// Bootstrap: TracerProvider + MeterProvider + logger (§2.8, §4.3
// F-701). Jeden Init na inštanciu aplikácie — identita sa nastavuje RAZ.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// invalidSpanName — záložné meno, ak volajúci pošme meno mimo kontrakt.
// Je to jediné dynamické meno, ktoré Init nikdy nevytvorí iné.
const invalidSpanName = "telemetry.invalid_span_name"

// Telemetry — držiteľ providerov. Inštancia je konštantná počas života procesu.
type Telemetry struct {
	cfg            Config
	res            *sdkresource.Resource
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	tracer         trace.Tracer
	propagator     propagation.TextMapPropagator
	loggerProvider *LoggerProvider
	shutdownOnce   sync.Once
}

type settings struct {
	spanProcessor  sdktrace.SpanProcessor
	metricReader   sdkmetric.Reader
	globalRegister bool
	logWriter      *LoggerProvider
}

// Option — voliteľné nastavenia bootstrapu.
type Option func(*settings)

// WithSpanProcessor — nahradí batch procesor (testovací seam: SimpleSpanProcessor
// s vlastným exportérom; produkcia necháva default batcher).
func WithSpanProcessor(sp sdktrace.SpanProcessor) Option {
	return func(s *settings) { s.spanProcessor = sp }
}

// WithMetricReader — čítač metrík (Prometheus reader/ManualReader). Bez neho
// MeterProvider nikam nezbiera: transport metrík je requirement, tento balík
// definuje mená a typy (kontrakt), nie exporters.
func WithMetricReader(r sdkmetric.Reader) Option {
	return func(s *settings) { s.metricReader = r }
}

// WithLoggerProvider — logger s iným doručovacím writerom (stdout default).
// Doteraz jediný spôsob, ako napojiť local-dev Loki push writer (seam, §2.8).
func WithLoggerProvider(lp *LoggerProvider) Option {
	return func(s *settings) { s.logWriter = lp }
}

// WithoutGlobalRegistration — neregistrovať providery do otel global.
// Používa sa v testoch a pri viacerých inštanciách v jednom procese.
func WithoutGlobalRegistration() Option {
	return func(s *settings) { s.globalRegister = false }
}

// tracerProviderOpts — zostaví voľby TracerProvideru: resource, always-on
// sampler (ParentBased(AlwaysSample), §2.8), voliteľný span procesor a OTLP
// batcher pri povolenom exporte. Chyba pri KONŠTRUKCII exportéra už nie je
// fatálna (CT-3): loguje sa jeden WARN, OTLP batcher sa vynechá a
// spany sa zaznamenávajú in-memory SDK TracerProviderom (trace kontext pre
// koreláciu logov zachovaný — NIE trace/noop, ten by kontext zahodil).
// Validate/Resource zostávajú fatálne (config kontrakt, §2.8).
func tracerProviderOpts(ctx context.Context, cfg Config, st settings, res *sdkresource.Resource, log *slog.Logger) []sdktrace.TracerProviderOption {
	tpOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
	}
	if st.spanProcessor != nil {
		tpOpts = append(tpOpts, sdktrace.WithSpanProcessor(st.spanProcessor))
	}
	if cfg.TracesExportEnabled() {
		exp, err := newTraceExporter(ctx, cfg)
		if err != nil {
			// Degradovaný režim: exportér sa nedá zostaviť
			// (nedosiahnuteľný endpoint / chyba konštrukcie). Init NEpadne —
			// jeden WARN + vynechanie batchera; spany sa aj tak zaznamenávajú
			// in-memory, takže traceId/spanId pre koreláciu logov ostávajú.
			// Init je volaný raz za proces ⇒ WARN padne raz, nie per-request.
			log.Warn("telemetria: OTLP exportér nedostupný — spúšťam degradovaný režim (spany in-memory, export vypnutý)",
				"dôvod", err.Error())
			return tpOpts
		}
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
	}
	return tpOpts
}

// Init — štart bootstrapu: validácia identity, resource, OTLP exportér,
// providery, W3C propagátor.
//
// Sampling: ParentBased(AlwaysSample) — always-on aj v prod (§2.8: "10%
// head sampler nemôže garantovať retenciu error trás"). Root trace sa
// vzorkuje 100 %, dieťa rešpektuje rozhodnutie rodiča (aj remote).
//
// Chyba je fatálna: štart bez identity/okolia by znamenal telemetriu,
// ktorú nikto nedokáže dohľadať (AK requirement).
func Init(ctx context.Context, cfg Config, opts ...Option) (*Telemetry, error) {
	st := settings{globalRegister: true}
	for _, o := range opts {
		o(&st)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("telemetry: štart zlyhal na validácii identity (§2.8): %w", err)
	}
	res, err := cfg.Resource()
	if err != nil {
		return nil, err
	}

	// Logger sa vytvorí skôr, než sa postaví exportér: degradovaný WARN pri
	// chybe konštrukcie exportéru potrebuje kanál. Bez
	// WithLoggerProvider ide do default writera (stdout, §2.8).
	lp := st.logWriter
	if lp == nil {
		lp = NewLoggerProvider(cfg, nil)
	}
	bootstrapLog := lp.Logger("telemetry")

	tpOpts := tracerProviderOpts(ctx, cfg, st, res, bootstrapLog)
	tp := sdktrace.NewTracerProvider(tpOpts...)

	mpOpts := []sdkmetric.Option{sdkmetric.WithResource(res)}
	if st.metricReader != nil {
		mpOpts = append(mpOpts, sdkmetric.WithReader(st.metricReader))
	}
	mp := sdkmetric.NewMeterProvider(mpOpts...)

	prop := Propagator()
	if st.globalRegister {
		// Global je potrebný, aby otelhttp a tretie knižnice videli naše providery.
		otel.SetTracerProvider(tp)
		otel.SetMeterProvider(mp)
		otel.SetTextMapPropagator(prop)
	}

	return &Telemetry{
		cfg:            cfg,
		res:            res,
		tracerProvider: tp,
		meterProvider:  mp,
		tracer:         tp.Tracer(ScopeName, trace.WithInstrumentationVersion(cfg.ServiceVersion)),
		propagator:     prop,
		loggerProvider: lp,
	}, nil
}

// newTraceExporter — OTLP/HTTP exportér (§4.3: in-cluster :4318, local-dev
// HTTPS verejné Tempo).
//
// Povšimnutie: otlptracehttp.WithEndpointURL nastavi pri URL bez cesty
// URLPath "/" — in-cluster endpoint v §4.3 JE bez cesty, čo by znamenalo
// POST na "/" a 404 od Tempa. Preto endpoint rozkladáme sami: bez cesty
// nechávame default exportéra, teda /v1/traces.
func newTraceExporter(ctx context.Context, cfg Config) (*otlptrace.Exporter, error) {
	u, err := url.Parse(cfg.OTLPEndpoint)
	if err != nil {
		return nil, fmt.Errorf("neplatná %s: %w", EnvOTLPEndpoint, err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%s bez hosta: %q", EnvOTLPEndpoint, cfg.OTLPEndpoint)
	}
	opts := []otlptracehttp.Option{otlptracehttp.WithEndpoint(u.Host)}
	if u.Scheme != "https" {
		opts = append(opts, otlptracehttp.WithInsecure())
	}
	if p := strings.TrimRight(u.Path, "/"); p != "" && p != "/" {
		opts = append(opts, otlptracehttp.WithURLPath(p))
	}
	return otlptracehttp.New(ctx, opts...)
}

// Start — nový span s menom z kontraktu. Neplatné meno nespadne do
// vysokokardinálneho priestoru: padá na jediné konštantné záložné meno,
// takže kardinalita zostáva bounded aj pri chybnom volajúcom kóde.
func (t *Telemetry) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if err := ValidateSpanName(name); err != nil {
		name = invalidSpanName
	}
	return t.tracer.Start(ctx, name, opts...)
}

// Tracer — instrumentačné tracer pre tento balík (scope = ScopeName).
func (t *Telemetry) Tracer() trace.Tracer { return t.tracer }

// TracerProvider — pre third-party inštrumentácu (napr. otelhttp priamo).
func (t *Telemetry) TracerProvider() trace.TracerProvider { return t.tracerProvider }

// Meter — meter pre business metriky (mená cez Metrics, gnothective_ prefix).
func (t *Telemetry) Meter() metric.Meter { return t.meterProvider.Meter(ScopeName) }

// MeterProvider — pre inštrumentáciu, ktorá vyžaduje provider (httpconv).
func (t *Telemetry) MeterProvider() metric.MeterProvider { return t.meterProvider }

// Logger — JSON logger s identitou a trace koreláciou (§2.8 log kontrakt).
func (t *Telemetry) Logger(name string) *slog.Logger { return t.loggerProvider.Logger(name) }

// Propagator — W3C TraceContext + Baggage.
func (t *Telemetry) Propagator() propagation.TextMapPropagator { return t.propagator }

// Resource — identita, s ktorou sa exportuje (testy si overujú atribúty).
func (t *Telemetry) Resource() *sdkresource.Resource { return t.res }

// Config — efektívna konfigurácia po Init (vr. odvodeného instance.id).
func (t *Telemetry) Config() Config { return t.cfg }

// Shutdown — vyprázdni batcher a zavrie providery. Musí sa zavolať na KAŽDOM
// exit pointe (batcher inak zahodí nezapsané spany).
//
// Idempotencia (AC: "druhý Shutdown = no-op/idempotentné"): prvý
// call vykoná skutočný flush + uzavretie providerov, každý ďalší (postupný aj
// súbežný) je no-op s nil chybou — žiadny double-flush, žiadna neočakávaná
// chyba. `sync.Once` rieši aj thread-safety súbežného Shutdownu.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var shutdownErr error
	t.shutdownOnce.Do(func() {
		shutdownErr = errors.Join(t.tracerProvider.Shutdown(ctx), t.meterProvider.Shutdown(ctx))
	})
	return shutdownErr
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
