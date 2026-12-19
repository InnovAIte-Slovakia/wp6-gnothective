package telemetry

// Propagácia (§2.8 Traces): "W3C traceparent+tracestate propagácia
// inbound aj outbound (Orbit API, LiteLLM, MCP) + prenos trace kontextu do
// background workerov (ingest poll, outbox drain — job nesmie rozbiť trace).
// Baggage allowlist len bounded non-sensitive kontext, strip na trust boundary."

import (
	"context"
	"net/http"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Propagator — W3C TraceContext (traceparent + tracestate) + Baggage.
// Kompozit, nie jednotlivo: tracestate bez traceparentu nedáva zmysel a
// baggage je na allowlistovanom kontexte povinné.
func Propagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

// HTTPMiddleware — inbound. Vytvorí server span, extrahuje prichádzajúci
// kontext a oseká baggage na allowlist (trust boundary) ešte pred extrakciou,
// aby zakázané kľúče nikdy neskončily v kontexte ani v spanoch.
//
// Meno spanu: globalný middleware nezná route template (Go mux ho má až po
// matchu), preto padá na len METHOD — nikdy nie raw path (§2.8 nízka
// kardinalita). Pre presné mená typu "POST /api/v1/investigations" použi
// MiddlewareRoute.
func (t *Telemetry) HTTPMiddleware(next http.Handler) http.Handler {
	return t.middleware("", next)
}

// MiddlewareRoute — inbound middleware s explicitným route templateom
// (§2.8: "HTTP span podľa route template (POST /api/v1/investigations)").
// template sa zadáva ako "METHOD /cesta/{param}" alebo len "/cesta/{param}".
func (t *Telemetry) MiddlewareRoute(template string, next http.Handler) http.Handler {
	return t.middleware(template, next)
}

func (t *Telemetry) middleware(template string, next http.Handler) http.Handler {
	inner := otelhttp.NewHandler(next, template,
		otelhttp.WithTracerProvider(t.tracerProvider),
		otelhttp.WithPropagators(t.propagator),
		// MeterProvider sa podáva explicitne (requirement): výchozia hodnota
		// otelhttpu je globálny provider, čo by funkčnosť HTTP histogramu
		// http_server_request_duration_seconds (§2.8 Traffic + Latency)
		// ticho viazalo na to, či Init behal s globálnou registráciou.
		// Inštrumenty tak padnú na náš meter a ten istý reader ako
		// business metriky.
		otelhttp.WithMeterProvider(t.meterProvider),
		otelhttp.WithSpanNameFormatter(func(operation string, r *http.Request) string {
			if operation != "" {
				return HTTPSpanName(r.Method, operation)
			}
			return HTTPSpanName(r.Method, matchedPattern(r))
		}),
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		stripBaggageHeader(r.Header, t.cfg.BaggageAllowlist)
		inner.ServeHTTP(w, r)
	})
}

// matchedPattern — Go 1.22+ route pattern, ak už je match známy.
func matchedPattern(r *http.Request) string {
	if r.Pattern == "" {
		return ""
	}
	return r.Pattern
}

// OutboundTransport — outbound RoundTripper (Orbit API, LiteLLM, MCP):
// injectuje traceparent/tracestate na každý odoslaný request a vytvorí
// client span. base == nil ⇒ http.DefaultTransport.
func (t *Telemetry) OutboundTransport(base http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(base,
		otelhttp.WithTracerProvider(t.tracerProvider),
		otelhttp.WithPropagators(t.propagator),
	)
}

// InjectHTTPHeaders — ručný inject pre clienty, ktoré nepoužívajú náš
// RoundTripper (napr. generovaný OpenAPI client).
func (t *Telemetry) InjectHTTPHeaders(ctx context.Context, header http.Header) {
	if header == nil {
		return
	}
	t.propagator.Inject(ctx, propagation.HeaderCarrier(header))
}

// ExtractHTTPContext — ručná extrakcia pre HTTP vstupy mimo náš middleware (webhook, SSE).
func (t *Telemetry) ExtractHTTPContext(ctx context.Context, header http.Header) context.Context {
	ctx = t.propagator.Extract(ctx, propagation.HeaderCarrier(header))
	return StripBaggage(ctx, t.cfg.BaggageAllowlist)
}

// HandoffTrace — prenos trace kontextu do background workera.
//
// Worker (ingest poll, outbox drain) nesmie zdediť cancellation a request
// hodnoty HTTP requestu (request skončí skôr, než je robot hotový — §2.8:
// "job nesmie rozbiť trace"), ale musí nadviazať na stopu. Výsledkom je
// koreňový context, ktorý prenesie IBA trace kontext (span context +
// allowlistnuté baggage); cancellation ani request hodnoty sa neprenášajú.
func HandoffTrace(parent context.Context) context.Context {
	sc := trace.SpanContextFromContext(parent)
	out := context.Background()
	if !sc.IsValid() {
		return out
	}
	// SpanContext (nie aktívny span): worker nie je "ten istý" span, je to
	// dieťa v tej istej stopě — sampler je parent-based ⇒ always-on.
	out = trace.ContextWithSpanContext(out, sc)
	if b := baggage.FromContext(parent); b.Len() > 0 {
		out = baggage.ContextWithBaggage(out, b)
	}
	return out
}

// InjectCarrier — serializácia kontextu pre frontu/outbox (E-12/E-13):
// job v DB nesie headers, worker z nich obnoví stopu.
func InjectCarrier(ctx context.Context) map[string]string {
	carrier := propagation.MapCarrier{}
	Propagator().Inject(ctx, carrier)
	return carrier
}

// ExtractCarrier — obnoví stopu z headers uskladnených vo fronte.
func ExtractCarrier(ctx context.Context, carrier map[string]string) context.Context {
	return Propagator().Extract(ctx, propagation.MapCarrier(carrier))
}

// StripBaggage — allowlist aplikovaný na baggage v kontekste (druhý trust
// boundary bod: handoff do workera, pred opakovaným injectnutím).
// Prázdny allowlist = deny-all (bezpečný default, §2.8).
func StripBaggage(ctx context.Context, allowlist []string) context.Context {
	b := baggage.FromContext(ctx)
	if b.Len() == 0 {
		return ctx
	}
	stripped, err := filterBaggage(b, allowlist)
	if err != nil {
		// Nezlyhávame kvôli metadata — hodnota membera ostáva, zahodia sa len
		// metadata. Zahodiť celý baggage by bol príliš tvrdý zásah.
		stripped = rebuildBaggageLossy(b, allowlist)
	}
	return baggage.ContextWithBaggage(ctx, stripped)
}

// rebuildBaggageLossy — záložný rebuild, keď filterBaggage zlyhal na metadata:
// allowlistované kľúče sa ponechajú bez metadata, chybný member sa vynechá
// (strata jedného kľúča je lepší výsledok ako strata celého baggage).
func rebuildBaggageLossy(b baggage.Baggage, allowlist []string) baggage.Baggage {
	stripped := baggage.Baggage{}
	for _, m := range b.Members() {
		if !allowed(allowlist, m.Key()) {
			continue
		}
		nm, err := baggage.NewMember(m.Key(), m.Value())
		if err != nil {
			continue
		}
		nb, err := stripped.SetMember(nm)
		if err != nil {
			continue
		}
		stripped = nb
	}
	return stripped
}

// filterBaggage — rebuild baggage len s allowlistovanými kľúčmi; metadata
// sa zahadzujú (bounded kontext, žiadne voľné texty).
func filterBaggage(b baggage.Baggage, allowlist []string) (baggage.Baggage, error) {
	out := baggage.Baggage{}
	for _, m := range b.Members() {
		if !allowed(allowlist, m.Key()) {
			continue
		}
		nm, err := baggage.NewMember(m.Key(), m.Value())
		if err != nil {
			return out, err
		}
		nb, err := out.SetMember(nm)
		if err != nil {
			return out, err
		}
		out = nb
	}
	return out, nil
}

func allowed(allowlist []string, key string) bool {
	for _, k := range allowlist {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// stripBaggageHeader — allowlist na raw Baggage headri (pred extrakciou).
func stripBaggageHeader(h http.Header, allowlist []string) {
	raw := h.Get("Baggage")
	if raw == "" {
		return
	}
	b, err := baggage.Parse(raw)
	if err != nil {
		h.Del("Baggage") // neplatný baggage = neoverený vstup → zahodiť
		return
	}
	stripped, err := filterBaggage(b, allowlist)
	if err != nil || stripped.Len() == 0 {
		h.Del("Baggage")
		return
	}
	h.Set("Baggage", stripped.String())
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
