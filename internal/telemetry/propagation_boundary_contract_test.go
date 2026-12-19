package telemetry

// Hraničný kontrakt propagátora (CT-3, T4, §2.8 Traces)
// W3C traceparent extract pre validný / neplatný / prázdny header ⇒ traceId/
// spanId v JSON logoch (korelácia §2.8). Dopĺňa 15 existujúcich propagation
// testov o boundary maticu a o coveratie hraničných viet v rebuildBaggageLossy
// (0 %), matchedPattern, StripBaggage/filterBaggage (metadata fallback) a
// HandoffTrace (baggage carry). Iba reálne správania — žiadne umelé vetvy.
// AK requirement: "inbound/outbound propagation + background handoff".

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// validTraceID — 32-hex lowercase (W3C trace-id); rovnaký regexp ako
// slog_contract_test (LogFieldTraceID), lebo traceId v logu je tá istá hodnota.
var validTraceID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// newTestTelemetryLogged — Init s capture exporterom AJ capture loggerom do
// mutex-guarded bufferu (pitfall note), aby sme vedeli overiť traceId/
// spanId priamo v JSON logoch business handleru.
func newTestTelemetryLogged(t *testing.T, allowlist []string, cap *captureExporter) (*Telemetry, *syncBuffer) {
	t.Helper()
	cfg := testConfig()
	cfg.BaggageAllowlist = allowlist
	sb := &syncBuffer{}
	tel, err := Init(t.Context(), cfg,
		WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(cap)),
		WithLoggerProvider(NewLoggerProvider(cfg, sb)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return tel, sb
}

// logHasCorrelation — true, ak niektorý záznam nesie presne tento traceId AJ spanId.
func logHasCorrelation(logs []map[string]any, traceID, spanID string) bool {
	for _, m := range logs {
		gt, _ := m[LogFieldTraceID].(string)
		gs, _ := m[LogFieldSpanID].(string)
		if gt == traceID && gs == spanID {
			return true
		}
	}
	return false
}

// --- T4: W3C traceparent boundary → traceId/spanId v logoch ----------------

// VALID traceparent: vzdialená stopa sa extrahuje, server span je jej dieťa
// (rovnaký traceId) a business log v jeho kontexte nesie traceId aj spanId
// (§2.8 korelácia cez JSON body polia, nie cez Loki metadata).
func TestTraceparentValidLogCorrelation(t *testing.T) {
	cap := &captureExporter{}
	tel, sb := newTestTelemetryLogged(t, nil, cap)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tel.Logger("api").InfoContext(r.Context(), "investigácia spracovaná")
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/investigations", nil)
	req.Header.Set("traceparent", testTraceparent)
	req.Header.Set("tracestate", "rojo=00f067aa0ba902b7")
	tel.MiddlewareRoute("/api/v1/investigations", handler).ServeHTTP(httptest.NewRecorder(), req)

	srv := cap.last()
	if srv == nil {
		t.Fatal("server span sa neexportoval")
	}
	// server span je dieťa remote traceparentu ⇒ rovnaký traceId ako sample
	if got := srv.SpanContext().TraceID().String(); got != testTraceID {
		t.Errorf("server span traceId = %s, očakávam %s (extract valid traceparent)", got, testTraceID)
	}
	wantTrace := srv.SpanContext().TraceID().String()
	wantSpan := srv.SpanContext().SpanID().String()

	// business log (v kontexte server spanu) nesie traceId aj spanId server spanu
	if !logHasCorrelation(logsFrom(t, sb), wantTrace, wantSpan) {
		t.Errorf("žiaden log nenesie traceId=%s spanId=%s server spanu (korelácia §2.8); logy=%v",
			wantTrace, wantSpan, logsFrom(t, sb))
	}
}

// INVALID traceparent (malformed verzia, nehex, zlá dĺžka, zlý flags, trailing
// garbage, all-zero trace-id per W3C): extract musí degrade na NOVÝ koreň bez
// panicu, record sa stále zaloguje a garbage trace-id sa nesmie presiaknuť do
// traceId poľa (žiadny čiastočný parse).
func TestTraceparentInvalidDegradesCleanly(t *testing.T) {
	cases := []struct {
		name   string
		header string
	}{
		{"malformed verzia (nie 00)", "99-" + testTraceID + "-" + testSpanID + "-01"},
		{"nehexový trace-id", "00-zzzz651916cd43dd8448eb211c80319c-" + testSpanID + "-01"},
		{"trace-id krátke (31 hex)", "00-0af7651916cd43dd8448eb211c80319-" + testSpanID + "-01"},
		{"span-id krátke (15 hex)", "00-" + testTraceID + "-b7ad6b716920333-01"},
		{"neplatný flags znak", "00-" + testTraceID + "-" + testSpanID + "-zz"},
		{"trailing garbage (5 dielov)", "00-" + testTraceID + "-" + testSpanID + "-01-extra"},
		{"all-zero trace-id (W3C neplatný)", "00-00000000000000000000000000000000-" + testSpanID + "-01"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureExporter{}
			tel, sb := newTestTelemetryLogged(t, nil, cap)

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tel.Logger("api").InfoContext(r.Context(), "handling neplatný traceparent")
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/api/v1/investigations", nil)
			req.Header.Set("traceparent", tc.header)
			// nesmie panicnúť — request sa korektne spracuje (clean degrade)
			tel.HTTPMiddleware(handler).ServeHTTP(httptest.NewRecorder(), req)

			// record stále zalogovaný: server span vznikol (nový koreň, nie crash)
			srv := cap.last()
			if srv == nil {
				t.Fatalf("neplatný traceparent rozbil server span — musí degrade na nový koreň, nie padnúť")
			}
			// garbage traceparent nesmie presiaknuť: traceId je vždy validný 32-hex
			gotTrace := srv.SpanContext().TraceID().String()
			if !validTraceID.MatchString(gotTrace) {
				t.Errorf("server span traceId = %q nie je validný 32-hex (garbage traceparent presakuje)", gotTrace)
			}
			logs := logsFrom(t, sb)
			if len(logs) == 0 {
				t.Fatal("neplatný traceparent: business handler nezalogoval ani jeden záznam")
			}
			for _, m := range logs {
				if gt, ok := m[LogFieldTraceID].(string); ok && !validTraceID.MatchString(gt) {
					t.Errorf("traceId pole = %q nie je validný 32-hex — čiastočný parse garbage traceparentu presakol do logu", gt)
				}
			}
		})
	}
}

// PRÁZDNY traceparent header (prítomný, ale prázdny): fallback na nový koreň
// bez korelácie so vzdialenou stopou (pin súčasného správania), record zalogovaný.
func TestTraceparentEmptyFallsBackToNewRoot(t *testing.T) {
	cap := &captureExporter{}
	tel, sb := newTestTelemetryLogged(t, nil, cap)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tel.Logger("api").InfoContext(r.Context(), "handling prázdny traceparent")
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/investigations", nil)
	req.Header.Set("traceparent", "") // header prítomný, hodnota prázdna
	tel.HTTPMiddleware(handler).ServeHTTP(httptest.NewRecorder(), req)

	srv := cap.last()
	if srv == nil {
		t.Fatal("prázdny traceparent rozbil server span")
	}
	// fallback = žiadna korelácia so sample stopou (nový náhodný koreň)
	if srv.SpanContext().TraceID().String() == testTraceID {
		t.Error("prázdny traceparent sa má ignorovať (fallback na nový koreň), nie korelovať so sample traceId")
	}
	if len(logsFrom(t, sb)) == 0 {
		t.Fatal("prázdny traceparent: business handler nezalogoval záznam (fallback musí stále logovať)")
	}
}

// matchedPattern (Go 1.22+ r.Pattern): keď je request matchnutý cez ServeMux,
// server span meno padne na route template z r.Pattern (nie raw path, nie len
// METHOD — inak by global middleware bez template spadol na prázdny pattern).
func TestMatchedPatternFromServeMux(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)

	mux := http.NewServeMux()
	mux.Handle("/api/{investigation}", tel.HTTPMiddleware(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })))

	req := httptest.NewRequest(http.MethodGet, "/api/inv-7", nil)
	mux.ServeHTTP(httptest.NewRecorder(), req)

	// matchedPattern vracia r.Pattern ⇒ meno "GET /api/{investigation}"
	srv := spanByName(cap, "GET /api/{investigation}")
	if srv == nil {
		t.Fatalf("mená spanov = %v, očakávam GET /api/{investigation} (matchedPattern z r.Pattern)", cap.names())
	}
	if err := ValidateSpanName(srv.Name()); err != nil {
		t.Errorf("meno spanu z r.Pattern porušuje kontrakt: %v", err)
	}
}

// --- BAGGAGE boundary: rebuildBaggageLossy / filterBaggage metadata fallback -

// StripBaggage metadata fallback: allowlistnutý member s nevalidným kľúčom
// (medzera; validateKey zlyhá, ale validateBaggageName prejde ⇒ prežije
// NewMemberRaw+New do kontextu) rozbije filterBaggage (NewMember → validateKey)
// ⇒ StripBaggage padne na rebuildBaggageLossy: platný member ponechaný, chybný
// zahodený (strata jedného kľúča, nie celého baggage — lepší výsledok).
func TestStripBaggageLossyRebuildOnMalformedMember(t *testing.T) {
	good, err := baggage.NewMemberRaw("flow", "loki_app_logs")
	if err != nil {
		t.Fatalf("good member: %v", err)
	}
	malformed, err := baggage.NewMemberRaw("bad key", "drop-me")
	if err != nil {
		t.Fatalf("malformed member: %v", err)
	}
	bag, err := baggage.New(good, malformed)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	if bag.Len() != 2 {
		t.Fatalf("predpoklad: baggage má 2 memberov, got %d", bag.Len())
	}
	ctx := baggage.ContextWithBaggage(t.Context(), bag)

	stripped := StripBaggage(ctx, []string{"flow", "bad key"})
	got := baggage.FromContext(stripped)
	if got.Len() != 1 {
		t.Fatalf("lossy rebuild = %d memberov (%s), očakávam 1 (flow ponechaný, malformed zahodený)", got.Len(), got.String())
	}
	if got.Member("flow").Value() != "loki_app_logs" {
		t.Errorf("lossy rebuild zahodil platný allowlistnutý member flow: %s", got.String())
	}
	if v := got.Member("bad key").Value(); v != "" {
		t.Errorf("malformed member prežil strip: bad key=%q (garbage presakuje)", v)
	}
}

// --- BACKGROUND HANDOFF: HandoffTrace baggage carry vetva ------------------

// HandoffTrace so validným spanom AJ allowlistnutým baggage v parente: baggage
// sa prenesie do handoff kontextu (b.Len() > 0 vetva), stopa sa zachová.
func TestHandoffTraceCarriesBaggage(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, []string{"flow"}, cap)

	member, err := baggage.NewMember("flow", "loki_app_logs")
	if err != nil {
		t.Fatalf("baggage member: %v", err)
	}
	bag, err := baggage.New(member)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	parent := baggage.ContextWithBaggage(t.Context(), bag)

	ctx, span := tel.Start(parent, SpanInvestigationRun)
	defer span.End()

	handoff := HandoffTrace(ctx)

	// baggage carry (HandoffTrace b.Len() > 0 vetva)
	hb := baggage.FromContext(handoff)
	if hb.Len() != 1 {
		t.Fatalf("handoff baggage = %d, očakávam 1 (allowlistnuté baggage sa preniesť musí)", hb.Len())
	}
	if hb.Member("flow").Value() != "loki_app_logs" {
		t.Errorf("handoff baggage flow = %q, očakávam loki_app_logs", hb.Member("flow").Value())
	}
	// stopa sa zachová (rovnaká ako parent span)
	if got := trace.SpanContextFromContext(handoff); got.TraceID() != span.SpanContext().TraceID() {
		t.Errorf("handoff traceId = %s, očakávam %s", got.TraceID(), span.SpanContext().TraceID())
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
