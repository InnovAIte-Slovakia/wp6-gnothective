package telemetry

// Propagačný kontrakt (§2.8 Traces): W3C traceparent+tracestate
// inbound aj outbound, prenos trace kontextu do background workera bez
// dedičstva cancellationu, baggage allowlist s stripom na trust boundary.
// AK requirement: "inbound/outbound propagation + background handoff".

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	testTraceID = "0af7651916cd43dd8448eb211c80319c"
	testSpanID  = "b7ad6b7169203331"
	// testTraceparent — canonical W3C hodnota so sampled flagom (01).
	testTraceparent = "00-" + testTraceID + "-" + testSpanID + "-01"
)

// newTestTelemetry — Init s capture exporterom a bez globálnej registrácie.
// allowlist môže byť nil ⇒ deny-all (bezpečný default §2.8).
func newTestTelemetry(t *testing.T, allowlist []string, cap *captureExporter) *Telemetry {
	t.Helper()
	cfg := testConfig()
	cfg.BaggageAllowlist = allowlist
	tel, err := Init(t.Context(), cfg,
		WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return tel
}

// parseTraceparent — verzia/traceId/spanId/flags z W3C hodnoty.
func parseTraceparent(t *testing.T, v string) (version, traceID, spanID, flags string) {
	t.Helper()
	parts := strings.Split(v, "-")
	if len(parts) != 4 {
		t.Fatalf("traceparent %q nie je 4-dielny W3C formát", v)
	}
	return parts[0], parts[1], parts[2], parts[3]
}

// spanByName — exportovaný span s daným menom, inak nil.
func spanByName(cap *captureExporter, name string) sdktrace.ReadOnlySpan {
	cap.mu.Lock()
	defer cap.mu.Unlock()
	for _, s := range cap.spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

// --- INBOUND ---------------------------------------------------------------

// inbound extract: prichádzajúci traceparent MUSÍ byť rodič server spanu —
// inak každá requestová hranica rozbije stopu (§2.8).
func TestInboundExtractContinuesRemoteTrace(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)

	var gotCtx context.Context
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCtx = r.Context()
		w.WriteHeader(http.StatusTeapot)
	})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("traceparent", testTraceparent)
	req.Header.Set("tracestate", "rojo=00f067aa0ba902b7")
	tel.HTTPMiddleware(handler).ServeHTTP(httptest.NewRecorder(), req)

	// 1) kontext business handleru nesie vzdialenú stopu
	sc := trace.SpanContextFromContext(gotCtx)
	if !sc.IsValid() {
		t.Fatal("handler kontext nemá platný span context")
	}
	if sc.TraceID().String() != testTraceID {
		t.Errorf("handler traceId = %s, očakávam %s (extract zlyhal)", sc.TraceID(), testTraceID)
	}
	// v handler kontexte je LOKÁLNY server span (nie remote) — remote je jeho
	// parent. IsRemote patrí na parent, nie na span samotný.
	if sc.IsRemote() {
		t.Error("kontext handleru má niesť lokálny server span, nie remote kontext")
	}

	// 2) server span je dieťa vzdialeného kontextu (rovnaká stopa, iný span)
	if cap.count() != 1 {
		t.Fatalf("spanov = %d, očakávam 1 server span", cap.count())
	}
	srv := cap.last()
	if srv.SpanContext().TraceID().String() != testTraceID {
		t.Errorf("server span traceId = %s, očakávam %s", srv.SpanContext().TraceID(), testTraceID)
	}
	if srv.Parent().SpanID().String() != testSpanID {
		t.Errorf("server span parent = %s, očakávam %s", srv.Parent().SpanID(), testSpanID)
	}
	if !srv.Parent().IsRemote() {
		t.Error("parent server spanu musí byť remote")
	}
	// tracestate sa musí preniesť (W3C traceparent+tracestate, §2.8)
	if srv.SpanContext().TraceState().Len() == 0 {
		t.Error("tracestate sa neextrahoval — vendor stav by sa stratil")
	}
	// sampling: parent-based always-on ⇒ remote sampled flag sa rešpektuje
	if !srv.SpanContext().IsSampled() {
		t.Error("server span nie je sampled, remote flag 01 sa má dediť")
	}
	// globálny HTTPMiddleware nepozná route template ⇒ len METHOD, nikdy raw path
	if srv.Name() != "GET" {
		t.Errorf("meno server spanu = %q, očakávam GET (raw path zakázaný §2.8)", srv.Name())
	}
}

// HTTP span podľa route template (§2.8 príklad "POST /api/v1/investigations").
func TestInboundRouteTemplateSpanName(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)

	handler := tel.MiddlewareRoute("/api/v1/investigations",
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/investigations", nil)
	req.Header.Set("traceparent", testTraceparent)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	srv := spanByName(cap, "POST /api/v1/investigations")
	if srv == nil {
		t.Fatalf("mená spanov = %v, očakávam POST /api/v1/investigations", cap.names())
	}
	if err := ValidateSpanName(srv.Name()); err != nil {
		t.Errorf("exportované meno spanu porušuje kontrakt: %v", err)
	}
}

// --- OUTBOUND --------------------------------------------------------------

// outbound inject: client transport MUSÍ injectovať traceparent na odosielaný
// request (Orbit API, LiteLLM, MCP) a client span musí byť v tej istej stopě.
func TestOutboundInjectReachesUpstream(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Echo-Traceparent", r.Header.Get("traceparent"))
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	ctx, clientSpan := tel.Start(t.Context(), SpanLLMCall)

	client := &http.Client{Transport: tel.OutboundTransport(nil)}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL+"/v1/models", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("outbound call: %v", err)
	}
	echo := resp.Header.Get("X-Echo-Traceparent")
	_ = resp.Body.Close()
	clientSpan.End()

	if echo == "" {
		t.Fatal("upstream nedostal traceparent — outbound inject chýba (§2.8 povinný)")
	}
	version, gotTrace, gotSpan, flags := parseTraceparent(t, echo)
	if version != "00" {
		t.Errorf("traceparent verzia = %q, očakávam 00", version)
	}
	if gotTrace != clientSpan.SpanContext().TraceID().String() {
		t.Errorf("upstream traceId = %s, klientský traceId = %s", gotTrace, clientSpan.SpanContext().TraceID())
	}
	if gotSpan == clientSpan.SpanContext().SpanID().String() {
		t.Error("injectnutý spanId sa rovná klientskému — mal to byť id nového client spanu")
	}
	if flags != "01" {
		t.Errorf("flags = %q, sampled span sa injectuje so sampled flagom (always-on §2.8)", flags)
	}

	// client span musí byť exportovaný a musí nadväzať na business span
	cl := spanByName(cap, "HTTP GET") // default otelhttp transport formatter
	if cl == nil {
		t.Fatalf("mená spanov = %v, chýba client span", cap.names())
	}
	if cl.Parent().SpanID() != clientSpan.SpanContext().SpanID() {
		t.Errorf("client span parent = %s, očakávam %s (llm.call)", cl.Parent().SpanID(), clientSpan.SpanContext().SpanID())
	}
	if cl.SpanContext().TraceID() != clientSpan.SpanContext().TraceID() {
		t.Error("client span je v inej stopě ako business span")
	}
}

// Bez aktívneho spanu transport injectuje vlastný nový kontext (nie prázdny) —
// upstream nesmie dostať request bez stopy, ale ani nulového falošného rodiča.
func TestOutboundInjectWithoutActiveSpan(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)

	got := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	client := &http.Client{Transport: tel.OutboundTransport(nil)}
	resp, err := client.Get(upstream.URL + "/healthz")
	if err != nil {
		t.Fatalf("outbound call: %v", err)
	}
	_ = resp.Body.Close()

	tp := <-got
	if tp == "" {
		t.Fatal("upstream bez traceparentu aj bez aktívneho spanu")
	}
	if _, traceID, _, _ := parseTraceparent(t, tp); traceID == "00000000000000000000000000000000" {
		t.Error("injectnutý nulový traceId — request by bol v Tempu nedohľadateľný")
	}
}

// InjectHTTPHeaders — ručný inject pre clienty mimo náš RoundTripper
// (generovaný OpenAPI client, SDK tretích strán).
func TestInjectHTTPHeadersManual(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)
	ctx, span := tel.Start(t.Context(), SpanToolLokiQuery)
	defer span.End()

	h := http.Header{}
	tel.InjectHTTPHeaders(ctx, h)
	tp := h.Get("traceparent")
	if tp == "" {
		t.Fatal("InjectHTTPHeaders neinjektoval traceparent")
	}
	if _, traceID, spanID, _ := parseTraceparent(t, tp); traceID != span.SpanContext().TraceID().String() ||
		spanID != span.SpanContext().SpanID().String() {
		t.Errorf("inject = %q, nesedí so spanom %s/%s", tp, span.SpanContext().TraceID(), span.SpanContext().SpanID())
	}

	tel.InjectHTTPHeaders(ctx, nil) // nil header = no-op, nie panic
}

// --- BACKGROUND HANDOFF ----------------------------------------------------

// HandoffTrace: worker nesmie zdediť cancellation requestu (§2.8 "job nesmie
// rozbiť trace") ale MUSÍ nadviazať na rovnakú stopu.
func TestHandoffTraceSameTraceNoCancellation(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)

	type ck struct{}
	reqCtx, cancel := context.WithCancel(context.WithValue(t.Context(), ck{}, "request-value"))
	defer cancel()

	ctx, apiSpan := tel.Start(reqCtx, "POST /api/v1/investigations")
	sc := apiSpan.SpanContext()

	handoff := HandoffTrace(ctx)

	// 1) rovnaká stopa
	if got := trace.SpanContextFromContext(handoff); got.TraceID() != sc.TraceID() {
		t.Errorf("handoff traceId = %s, očakávam %s", got.TraceID(), sc.TraceID())
	}
	// 2) bez dedičstva cancellationu — request skončí skôr, než je robot hotový
	cancel()
	if err := handoff.Err(); err != nil {
		t.Errorf("handoff zdedil cancellation parentu: %v (§2.8 pozadový worker musí žiť ďalej)", err)
	}
	// 3) bez dedičstva request hodnôt
	if v := handoff.Value(ck{}); v != nil {
		t.Errorf("handoff zdedil request hodnotu %v, nesmie", v)
	}
	// 4) koreňový context — žiadny request-scoped deadline
	if _, ok := handoff.Deadline(); ok {
		t.Error("handoff zdedil deadline z requestu, background job ho nesmie mať")
	}
	// 5) worker span je dieťa API spanu v tej istej stopě
	_, workerSpan := tel.Start(handoff, "ingest.poll_cycle")
	if workerSpan.SpanContext().TraceID() != sc.TraceID() {
		t.Errorf("worker span traceId = %s, očakávam %s", workerSpan.SpanContext().TraceID(), sc.TraceID())
	}
	if workerSpan.SpanContext().SpanID() == sc.SpanID() {
		t.Error("worker span dostal rovnaký spanId ako API span, musí to byť nový span")
	}
	apiSpan.End()
	workerSpan.End()

	api := spanByName(cap, "POST /api/v1/investigations")
	worker := spanByName(cap, "ingest.poll_cycle")
	if api == nil || worker == nil {
		t.Fatalf("mená spanov = %v", cap.names())
	}
	if worker.Parent().SpanID() != api.SpanContext().SpanID() {
		t.Errorf("worker parent = %s, očakávam %s", worker.Parent().SpanID(), api.SpanContext().SpanID())
	}
	// always-on sampling musí prežiť aj handoff (background trace sa nesmie stratiť)
	if !worker.SpanContext().IsSampled() {
		t.Error("worker span nie je sampled — background trace by sa neexportoval")
	}
}

// HandoffTrace bez aktívneho spanu = čistý background kontext (žiadny falošný
// rodič, žiadna panika).
func TestHandoffTraceWithoutSpan(t *testing.T) {
	type ck struct{}
	parent := context.WithValue(t.Context(), ck{}, "v")
	handoff := HandoffTrace(parent)

	if sc := trace.SpanContextFromContext(handoff); sc.IsValid() {
		t.Errorf("handoff bez spanu vytvoril platný span context %s", sc.TraceID())
	}
	if v := handoff.Value(ck{}); v != nil {
		t.Errorf("handoff bez spanu zdedil hodnotu %v", v)
	}
	if err := handoff.Err(); err != nil {
		t.Errorf("handoff background kontext musí byť live, got %v", err)
	}
}

// --- CARRIER (fronta / outbox) --------------------------------------------

// InjectCarrier z aktívneho spanu: carrier je to, čo putuje do JSONB stĺpca
// fronty (E-12/E-13) — musí niesť presne tento span context.
func TestInjectCarrierFromActiveSpan(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)
	ctx, span := tel.Start(t.Context(), SpanInvestigationRun)
	defer span.End()

	carrier := InjectCarrier(ctx)
	tp, ok := carrier["traceparent"]
	if !ok || tp == "" {
		t.Fatalf("carrier = %v, chýba traceparent", carrier)
	}
	if _, traceID, spanID, _ := parseTraceparent(t, tp); traceID != span.SpanContext().TraceID().String() ||
		spanID != span.SpanContext().SpanID().String() {
		t.Errorf("carrier traceparent = %q, span = %s/%s", tp, span.SpanContext().TraceID(), span.SpanContext().SpanID())
	}
}

// InjectCarrier/ExtractCarrier round-trip cez JSONB: worker obnoví STOPU
// vrátane sampled flagu (bez neho by parent-based sampler zahodil celý job).
func TestCarrierRoundTripThroughJSONB(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, nil, cap)
	ctx, root := tel.Start(t.Context(), SpanInvestigationRun)
	sc := root.SpanContext()
	carrier := InjectCarrier(ctx)
	root.End()

	// serializácia tak, ako putuje DB (map → JSON → map)
	raw, err := json.Marshal(carrier)
	if err != nil {
		t.Fatalf("carrier JSON: %v", err)
	}
	var fromDB map[string]string
	if err := json.Unmarshal(raw, &fromDB); err != nil {
		t.Fatalf("carrier z JSONB: %v", err)
	}

	worker := ExtractCarrier(context.Background(), fromDB)
	got := trace.SpanContextFromContext(worker)
	if !got.IsValid() {
		t.Fatal("ExtractCarrier neobnovil stopu")
	}
	if got.TraceID() != sc.TraceID() {
		t.Errorf("worker traceId = %s, produkčný traceId = %s", got.TraceID(), sc.TraceID())
	}
	if got.SpanID() != sc.SpanID() {
		t.Errorf("worker parent spanId = %s, produkčný spanId = %s", got.SpanID(), sc.SpanID())
	}
	if !got.IsRemote() {
		t.Error("obnovený kontext musí byť remote (producent je iná inštancia)")
	}
	if !got.IsSampled() {
		t.Error("sampled flag sa neobnovil — worker trace by sa neexportoval")
	}

	// worker span pokračuje v rovnakej stopě
	_, drain := tel.Start(worker, "notify.outbox_drain")
	drain.End()
	if drain.SpanContext().TraceID() != sc.TraceID() {
		t.Errorf("drain span traceId = %s, očakávam %s", drain.SpanContext().TraceID(), sc.TraceID())
	}

	// prázdny carrier = žiadna stopa, nie panika
	if sc2 := trace.SpanContextFromContext(ExtractCarrier(context.Background(), map[string]string{})); sc2.IsValid() {
		t.Error("prázdny carrier vytvoril platný span context")
	}
}

// --- BAGGAGE ALLOWLIST -----------------------------------------------------

// Baggage header z vonkajška je neoverený vstup: kľúče mimo allowlistu sa
// musia osekať EŠTE PRED extrakciou, aby sa nedostali do kontextu, spanov ani
// downstream injectu (§2.8 trust boundary).
func TestInboundBaggageStrip(t *testing.T) {
	cases := []struct {
		name      string
		allowlist []string
		header    string
		wantKeys  []string
	}{
		{
			name:      "allowlist ponechá len povolený kľúč",
			allowlist: []string{"gnothective.investigation_id"},
			header:    "gnothective.investigation_id=inv-7, session=secret-cookie, user=alice",
			wantKeys:  []string{"gnothective.investigation_id"},
		},
		{
			name:      "prázdny allowlist = deny-all (bezpečný default)",
			allowlist: nil,
			header:    "gnothective.investigation_id=inv-7, session=secret",
			wantKeys:  nil,
		},
		{
			name:      "dva povolené kľúče",
			allowlist: []string{"gnothective.investigation_id", "flow"},
			header:    "flow=loki_app_logs, gnothective.investigation_id=inv-7, session=x",
			wantKeys:  []string{"flow", "gnothective.investigation_id"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureExporter{}
			tel := newTestTelemetry(t, tc.allowlist, cap)

			var keys []string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, m := range baggage.FromContext(r.Context()).Members() {
					keys = append(keys, m.Key())
				}
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/api/v1/investigations", nil)
			req.Header.Set("traceparent", testTraceparent)
			req.Header.Set("Baggage", tc.header)
			tel.MiddlewareRoute("/api/v1/investigations", handler).ServeHTTP(httptest.NewRecorder(), req)

			if len(keys) != len(tc.wantKeys) {
				t.Fatalf("baggage kľúče = %v, očakávam %v", keys, tc.wantKeys)
			}
			for _, k := range keys {
				if !allowed(tc.allowlist, k) {
					t.Errorf("baggage obsahuje kľúč %q mimo allowlist %v", k, tc.allowlist)
				}
			}
			for _, want := range tc.wantKeys {
				if !containsStr(keys, want) {
					t.Errorf("baggage neobsahuje povolený kľúč %q, got %v", want, keys)
				}
			}
			// strip nesmie rozbiť extrakciu stopy
			if cap.count() != 1 {
				t.Fatalf("spanov = %d, očakávam 1", cap.count())
			}
			if got := cap.last().SpanContext().TraceID().String(); got != testTraceID {
				t.Errorf("trace po stripu = %s, očakávam %s", got, testTraceID)
			}
		})
	}
}

// Neplatný baggage header = neoverený vstup ⇒ zahodí sa celý (nikdy nie
// "časť, ktorá sa podarila").
func TestInboundBaggageInvalidHeaderDropped(t *testing.T) {
	for _, hdr := range []string{"=no-key", "a=1,   =", ",,,", "no-equals-sign", "key=\x01value"} {
		t.Run(hdr, func(t *testing.T) {
			cap := &captureExporter{}
			tel := newTestTelemetry(t, []string{"a"}, cap)

			var got string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = baggage.FromContext(r.Context()).String()
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.Header.Set("Baggage", hdr)
			tel.HTTPMiddleware(handler).ServeHTTP(httptest.NewRecorder(), req)

			if strings.Contains(got, "va lue") || strings.Contains(got, "no-key") {
				t.Errorf("neplatný baggage prešiel do kontextu: %q", got)
			}
		})
	}
}

func containsStr(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// StripBaggage — druhý trust boundary bod (handoff, pred opakovaným injectom).
func TestStripBaggageOnContext(t *testing.T) {
	m1, err := baggage.NewMemberRaw("gnothective.investigation_id", "inv-7")
	if err != nil {
		t.Fatalf("member: %v", err)
	}
	m2, err := baggage.NewMemberRaw("Session", "secret")
	if err != nil {
		t.Fatalf("member: %v", err)
	}
	bag, err := baggage.New(m1, m2)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	if bag.Member("Session").Value() != "secret" {
		t.Fatal("predpoklad testu: member Session je prítomný")
	}
	ctx := baggage.ContextWithBaggage(t.Context(), bag)

	stripped := baggage.FromContext(StripBaggage(ctx, []string{"gnothective.investigation_id"}))
	if stripped.Len() != 1 {
		t.Fatalf("po stripu %d memberov (%s), očakávam 1", stripped.Len(), stripped.String())
	}
	if stripped.Member("Session").Value() != "" {
		t.Error("nepovolený kľúč prežil strip")
	}
	// allowlist sa porovnáva case-insensitívne (allowed() používa EqualFold)
	upper := baggage.FromContext(StripBaggage(ctx, []string{"GNOTHECTIVE.INVESTIGATION_ID"}))
	if upper.Len() != 1 {
		t.Errorf("allowlist porovnanie nie je case-insensitive: %s", upper.String())
	}
	// deny-all
	if none := baggage.FromContext(StripBaggage(ctx, nil)); none.Len() != 0 {
		t.Errorf("prázdny allowlist musí byť deny-all, got %s", none.String())
	}
	// bez baggage = žiadna zmena kontextu
	if got := StripBaggage(t.Context(), []string{"x"}); baggage.FromContext(got).Len() != 0 {
		t.Error("StripBaggage bez baggage vytvoril memberov")
	}
}

// ExtractHTTPContext (webhook/SSE vstupy mimo middleware) musí stripnúť tiež.
func TestExtractHTTPContextStripsBaggage(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, []string{"flow"}, cap)

	h := http.Header{}
	h.Set("traceparent", testTraceparent)
	h.Set("Baggage", "flow=loki_app_logs, session=secret")

	ctx := tel.ExtractHTTPContext(t.Context(), h)
	bag := baggage.FromContext(ctx)
	if bag.Len() != 1 || bag.Member("flow").Value() != "loki_app_logs" {
		t.Errorf("ExtractHTTPContext baggage = %q, očakávam len flow", bag.String())
	}
	if sc := trace.SpanContextFromContext(ctx); sc.TraceID().String() != testTraceID {
		t.Errorf("ExtractHTTPContext traceId = %s, očakávam %s", sc.TraceID(), testTraceID)
	}
}

// dovozik: allowlistnutý baggage musí prežiť aj outbound inject (inak by bol
// strip na nič) — a neallowlistnutý nesmie nikdy odísť von.
func TestBaggageSurvivesOutboundInject(t *testing.T) {
	cap := &captureExporter{}
	tel := newTestTelemetry(t, []string{"flow"}, cap)

	got := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Baggage")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	raw, err := baggage.Parse("flow=loki_app_logs, session=secret")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// vstup cez trust boundary (strip), nie priamy vklad do kontextu
	inbound := http.Header{}
	inbound.Set("Baggage", raw.String())
	ctx := tel.ExtractHTTPContext(t.Context(), inbound)
	ctx, span := tel.Start(ctx, SpanLLMCall)
	defer span.End()

	client := &http.Client{Transport: tel.OutboundTransport(nil)}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL+"/v1/models", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("outbound: %v", err)
	}
	_ = resp.Body.Close()

	sent := <-got
	if !strings.Contains(sent, "flow=loki_app_logs") {
		t.Errorf("allowlistnutý kľúč neodišiel upstream: %q", sent)
	}
	if strings.Contains(sent, "session") {
		t.Errorf("nepovolený kľúč odišiel upstream: %q (§2.8 trust boundary)", sent)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
