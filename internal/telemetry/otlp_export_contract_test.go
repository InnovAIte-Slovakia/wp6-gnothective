package telemetry

// OTLP/HTTP export kontrakt (§2.8 Traces + §4.3 endpointy).
//
// NÁHRÁDKA ZA TEMPOM: live overenie v Tempu (SearchTags service.name=…) je
// deployment-gated (requirement), lokálne nedostupné. Tento test preto dekóduje
// SKUTOČNÝ prienikový formát (coltracepb.ExportTraceServiceRequest) na
// httptest prijímači a tvrdia sa overujú NA DRÔTE — identita, mená spanov,
// db.query.summary, cesty, W3C kontext. Je to najsilnejší možný lokálny
// dôkaz; neznamená to že Tempo/Kafka pipeline funguje (limitation).

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// flagMaskSampled — OTLP Span.flags bit 0 = sampled (SpanFlags mask).
const flagMaskSampled uint32 = 0x01

// otlpReceiver — falošný Tempo/collector: dekóduje OTLP/HTTP protobuf požiadavky.
type otlpReceiver struct {
	mu       sync.Mutex
	paths    []string
	cts      []string
	raw      [][]byte // surové telá (testy na netiekajúce hodnoty)
	requests []*coltracepb.ExportTraceServiceRequest
}

func (r *otlpReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, "read: "+err.Error(), http.StatusBadRequest)
		return
	}
	var parsed coltracepb.ExportTraceServiceRequest
	if ct := req.Header.Get("Content-Type"); strings.Contains(ct, "json") {
		err = json.Unmarshal(body, &parsed)
	} else {
		err = proto.Unmarshal(body, &parsed)
	}
	decodeErr := err
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.cts = append(r.cts, req.Header.Get("Content-Type"))
	r.raw = append(r.raw, body)
	if decodeErr == nil {
		r.requests = append(r.requests, &parsed)
	}
	r.mu.Unlock()

	if decodeErr != nil {
		http.Error(w, "protobuf decode: "+decodeErr.Error(), http.StatusBadRequest)
		return
	}
	// Odpoveď collectora: ExportTraceServiceResponse (proto), inak exportér
	// hlási neznámy formát odpovede.
	out, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{})
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (r *otlpReceiver) snapshot() (paths, cts []string, reqs []*coltracepb.ExportTraceServiceRequest, raw [][]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...), append([]string(nil), r.cts...),
		append([]*coltracepb.ExportTraceServiceRequest(nil), r.requests...), r.raw
}

// wireSpan — span na drôte + kontext, pre which testy potrebujú atribúty.
type wireSpan struct {
	span     *tracepb.Span
	scope    *commonpb.InstrumentationScope
	resource map[string]string
}

func (w wireSpan) attrs() map[string]string { return kvToMap(w.span.Attributes) }

// allWireSpans — plochý zoznam spanov zo všetkých dekódovaných požiadaviek.
func allWireSpans(t *testing.T, reqs []*coltracepb.ExportTraceServiceRequest) []wireSpan {
	t.Helper()
	var out []wireSpan
	for _, req := range reqs {
		if req == nil {
			t.Fatal("dekódovaná požiadavka je nil")
		}
		for _, rs := range req.ResourceSpans {
			res := map[string]string{}
			if rs.Resource != nil {
				res = kvToMap(rs.Resource.Attributes)
			}
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					out = append(out, wireSpan{span: sp, scope: ss.Scope, resource: res})
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("na drôte nie sú žiadne spany")
	}
	return out
}

func kvToMap(kvs []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		if kv == nil || kv.Value == nil {
			continue
		}
		out[kv.Key] = anyValueString(kv.Value)
	}
	return out
}

func anyValueString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch val := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return val.StringValue
	case *commonpb.AnyValue_IntValue:
		return fmt.Sprintf("%d", val.IntValue)
	case *commonpb.AnyValue_BoolValue:
		return fmt.Sprintf("%t", val.BoolValue)
	case *commonpb.AnyValue_DoubleValue:
		return fmt.Sprintf("%g", val.DoubleValue)
	default:
		return v.String()
	}
}

func findSpan(t *testing.T, spans []wireSpan, name string) wireSpan {
	t.Helper()
	for _, s := range spans {
		if s.span.Name == name {
			return s
		}
	}
	names := make([]string, 0, len(spans))
	for _, s := range spans {
		names = append(names, s.span.Name)
	}
	t.Fatalf("span %q nie je na drôte, mená = %v", name, names)
	return wireSpan{}
}

// startOTLPTest — Init s OTLP endpointom na falošného collectora + reálna
// záťaž (investigation.run → llm.call + tool.loki_query s redakciou).
// Vracia exportované požiadavky po Shutdown (batcher sa musí vyprázdniť).
func startOTLPTest(t *testing.T, endpoint string) *Telemetry {
	t.Helper()
	cfg := testConfig()
	cfg.OTLPEndpoint = endpoint
	tel, err := Init(t.Context(), cfg, WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() {
		// Shutdown MUSÍ bežať aj pri zlyhaní testu — inak batcher ostane visieť
		_ = tel.Shutdown(t.Context())
	})
	return tel
}

// emitWorkload — kontraktová záťaž: tri mená spanov z AK + LLM tokeny +
// redigovaný dotaz s vyslovene citlivou hodnotou.
func emitWorkload(t *testing.T, tel *Telemetry) (traceID, rootSpanID string) {
	t.Helper()
	const secret = "tok-9f2c-very-secret-value"

	ctx, root := tel.Start(t.Context(), SpanInvestigationRun)
	SetInvestigationID(root, "inv-42")

	_, llm := tel.Start(ctx, SpanLLMCall)
	llm.SetAttributes(TokenAttrs("glm-5.3", 1200, 340)...)
	llm.End()

	_, tool := tel.Start(ctx, SpanToolLokiQuery)
	SetDBQuery(tool, `{app="checkout"} |= "`+secret+`" | json`)
	tool.End()

	tid := root.SpanContext().TraceID().String()
	sid := root.SpanContext().SpanID().String()
	root.End()
	return tid, sid
}

// HLAVNÝ kontrakový test: identita + mená spanov + db.query.summary NA DRÔTE.
func TestOTLPExportCarriesIdentityAndSpansOnWire(t *testing.T) {
	recv := &otlpReceiver{}
	srv := httptest.NewServer(recv)
	defer srv.Close()

	tel := startOTLPTest(t, srv.URL) // bez cesty ⇒ exportér musí použiť /v1/traces
	wantTrace, wantRootSpan := emitWorkload(t, tel)

	if err := tel.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown (flush): %v", err)
	}
	paths, cts, reqs, raw := recv.snapshot()
	if len(reqs) == 0 {
		t.Fatalf("collector nedostal žiadnu požiadavku (pathy %v)", paths)
	}

	// --- cesta a kódovanie -------------------------------------------------
	for i, p := range paths {
		if p != "/v1/traces" {
			t.Errorf("POST[%d] path = %q, očakávam /v1/traces (WithEndpointURL bez cesty nastaví '/' — PITFALL, musíme rozpariť sami)", i, p)
		}
	}
	for i, ct := range cts {
		if !strings.Contains(ct, "application/x-protobuf") {
			t.Errorf("POST[%d] Content-Type = %q, očakávam application/x-protobuf", i, ct)
		}
	}

	spans := allWireSpans(t, reqs)

	// --- identita na drôte (AK: SearchTags service.name=gnothective-backend) --
	cfg := testConfig()
	wantRes := map[string]string{
		"project":                     cfg.Project,
		"service.namespace":           cfg.ServiceNamespace,
		"service.name":                cfg.ServiceName,
		"service.version":             cfg.ServiceVersion,
		"deployment.environment.name": cfg.DeployEnv,
		"service.instance.id":         cfg.InstanceID,
		"k8s.namespace.name":          cfg.K8s.NamespaceName,
		"k8s.pod.name":                cfg.K8s.PodName,
		"k8s.pod.uid":                 cfg.K8s.PodUID,
		"k8s.container.name":          cfg.K8s.ContainerName,
		"k8s.deployment.name":         cfg.K8s.DeploymentName,
	}
	for _, s := range spans {
		for k, want := range wantRes {
			if got := s.resource[k]; got != want {
				t.Errorf("span %q: resource atribút %s = %q, očakávam %q", s.span.Name, k, got, want)
			}
		}
		for _, bad := range []string{"service", "namespace", "environment"} {
			if v, ok := s.resource[bad]; ok {
				t.Errorf("span %q: zakázaný legacy resource atribút %s=%q (§2.8)", s.span.Name, bad, v)
			}
		}
		// resource.Default() sa musí zachovať (Merge poradie) — inak chýba SDK identita
		if got := s.resource["telemetry.sdk.language"]; got != "go" {
			t.Errorf("span %q: telemetry.sdk.language = %q, očakávam go", s.span.Name, got)
		}
		if s.span.DroppedAttributesCount != 0 {
			t.Errorf("span %q: dropped_attributes_count = %d, atribúty sa nesmú trieť", s.span.Name, s.span.DroppedAttributesCount)
		}
	}

	// --- instrumentation scope ------------------------------------------------
	for _, s := range spans {
		if s.scope == nil {
			t.Errorf("span %q bez instrumentation scope", s.span.Name)
			continue
		}
		if s.scope.Name != ScopeName {
			t.Errorf("span %q: scope name = %q, očakávam %q", s.span.Name, s.scope.Name, ScopeName)
		}
		if s.scope.Version != cfg.ServiceVersion {
			t.Errorf("span %q: scope version = %q, očakávam %q (build info)", s.span.Name, s.scope.Version, cfg.ServiceVersion)
		}
	}

	// --- mená spanov na drôte (AK: tool.loki_query, llm.call, investigation.run)
	wantNames := []string{SpanInvestigationRun, SpanLLMCall, SpanToolLokiQuery}
	for _, name := range wantNames {
		sp := findSpan(t, spans, name)
		if err := ValidateSpanName(sp.span.Name); err != nil {
			t.Errorf("meno spanu na drôte porušuje kontrakt: %v", err)
		}
		if sp.span.Name == invalidSpanName {
			t.Error("kontraktové meno spadlo na záložné — Start() zamietlo platné meno")
		}
	}

	// --- korelácia a parenting na drôte ---------------------------------------
	root := findSpan(t, spans, SpanInvestigationRun)
	if got := hex.EncodeToString(root.span.TraceId); got != wantTrace {
		t.Errorf("traceId na drôte = %s, klientský traceId = %s", got, wantTrace)
	}
	if got := hex.EncodeToString(root.span.SpanId); got != wantRootSpan {
		t.Errorf("spanId na drôte = %s, klientský spanId = %s", got, wantRootSpan)
	}
	for _, name := range []string{SpanLLMCall, SpanToolLokiQuery} {
		child := findSpan(t, spans, name)
		if hex.EncodeToString(child.span.TraceId) != wantTrace {
			t.Errorf("span %q je v inej stopě: %s", name, hex.EncodeToString(child.span.TraceId))
		}
		if got := hex.EncodeToString(child.span.ParentSpanId); got != wantRootSpan {
			t.Errorf("span %q parent_span_id = %s, očakávam %s", name, got, wantRootSpan)
		}
	}
	if len(root.span.ParentSpanId) != 0 {
		t.Errorf("root má parent_span_id %x, musí byť koreň", root.span.ParentSpanId)
	}
	for _, s := range spans {
		if s.span.Flags&flagMaskSampled == 0 {
			t.Errorf("span %q nie je sampled na drôte (flags %08x) — always-on sampling §2.8", s.span.Name, s.span.Flags)
		}
		if s.span.StartTimeUnixNano == 0 || s.span.EndTimeUnixNano < s.span.StartTimeUnixNano {
			t.Errorf("span %q má neplatné časové razítká: %d → %d", s.span.Name, s.span.StartTimeUnixNano, s.span.EndTimeUnixNano)
		}
	}

	// --- atribúty na drôte ----------------------------------------------------
	llm := findSpan(t, spans, SpanLLMCall)
	llmA := llm.attrs()
	if got := llmA["gen_ai.request.model"]; got != "glm-5.3" {
		t.Errorf("gen_ai.request.model = %q, očakávam glm-5.3 (F-701 token count)", got)
	}
	if got := llmA["gen_ai.usage.input_tokens"]; got != "1200" {
		t.Errorf("gen_ai.usage.input_tokens = %q, očakávam 1200", got)
	}
	if got := llmA["gen_ai.usage.output_tokens"]; got != "340" {
		t.Errorf("gen_ai.usage.output_tokens = %q, očakávam 340", got)
	}
	if got := findSpan(t, spans, SpanInvestigationRun).attrs()["gnothective.investigation.id"]; got != "inv-42" {
		t.Errorf("gnothective.investigation.id = %q, očakávam inv-42", got)
	}

	// --- db.query.summary NA DRÔTE (redakcia, nie raw LogQL) ------------------
	tool := findSpan(t, spans, SpanToolLokiQuery)
	sum, ok := tool.attrs()["db.query.summary"]
	if !ok {
		t.Fatalf("db.query.summary nie je na drôte, atribúty = %v", tool.attrs())
	}
	if !strings.Contains(sum, "app=") || !strings.Contains(sum, "|=") || !strings.Contains(sum, "json") {
		t.Errorf("db.query.summary stratil štruktúru dotazu: %q", sum)
	}
	if strings.Contains(sum, "checkout") || strings.Contains(sum, "tok-9f2c") {
		t.Errorf("db.query.summary na drôte obsahuje raw hodnoty: %q (§2.8 zakázané)", sum)
	}

	// poistka: ani v JEDNOM bajte serialized požiadavky sa nesmie objaviť
	// citlivá hodnota ani raw SQL/LogQL reťazec
	for i, body := range raw {
		for _, leak := range []string{"tok-9f2c-very-secret-value", `|= "checkout"`, "checkout"} {
			if bytes.Contains(body, []byte(leak)) {
				t.Errorf("požiadavka[%d] obsahuje na drôte citlivý reťazec %q", i, leak)
			}
		}
	}
}

// HTTP spany musia ísť rovnakým exportérom a s rovnakou identitou: inbound
// server span (kind SERVER) + outbound client span (kind CLIENT), obidva
// v stopě klienta, tracestate prenesený.
func TestOTLPExportCarriesHTTPServerAndClientSpans(t *testing.T) {
	recv := &otlpReceiver{}
	srv := httptest.NewServer(recv)
	defer srv.Close()

	tel := startOTLPTest(t, srv.URL)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	handler := tel.MiddlewareRoute("/healthz",
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			client := &http.Client{Transport: tel.OutboundTransport(nil)}
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstream.URL+"/v1/models", nil)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			_ = resp.Body.Close()
			w.WriteHeader(http.StatusOK)
		}))

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("traceparent", testTraceparent)
	req.Header.Set("tracestate", "rojo=00f067aa0ba902b7")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if err := tel.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_, _, reqs, _ := recv.snapshot()
	spans := allWireSpans(t, reqs)

	server := findSpan(t, spans, "GET /healthz")
	if server.span.Kind != tracepb.Span_SPAN_KIND_SERVER {
		t.Errorf("kind server spanu = %v, očakávam SPAN_KIND_SERVER", server.span.Kind)
	}
	if got := hex.EncodeToString(server.span.TraceId); got != testTraceID {
		t.Errorf("server span traceId = %s, očakávam %s (W3C extract na drôte)", got, testTraceID)
	}
	if got := hex.EncodeToString(server.span.ParentSpanId); got != testSpanID {
		t.Errorf("server span parent_span_id = %s, očakávam %s", got, testSpanID)
	}
	if server.span.TraceState != "rojo=00f067aa0ba902b7" {
		t.Errorf("tracestate na drôte = %q, očakávam rojo=00f067aa0ba902b7", server.span.TraceState)
	}

	client := findSpan(t, spans, "HTTP GET") // default otelhttp transport formatter
	if client.span.Kind != tracepb.Span_SPAN_KIND_CLIENT {
		t.Errorf("kind client spanu = %v, očakávam SPAN_KIND_CLIENT", client.span.Kind)
	}
	if hex.EncodeToString(client.span.TraceId) != testTraceID {
		t.Error("client span nie v stopě requestu — outbound by rozbil stopu")
	}
	if hex.EncodeToString(client.span.ParentSpanId) != hex.EncodeToString(server.span.SpanId) {
		t.Error("client span nie je dieťa server spanu")
	}
	// identita platí aj pre HTTP spany
	if got := server.resource["service.name"]; got != DefaultServiceName {
		t.Errorf("HTTP server span service.name = %q, očakávam %q", got, DefaultServiceName)
	}
}

// Endpoint S CESTOU (local-dev tvar https://tempo.example.com/v1/traces,
// tu HTTP varianta na httptest) musí rešpektovať cestu — nie default.
func TestOTLPExportHonoursEndpointPath(t *testing.T) {
	recv := &otlpReceiver{}
	srv := httptest.NewServer(recv)
	defer srv.Close()

	custom := "/otlp-tenant-7/v1/traces"
	tel := startOTLPTest(t, srv.URL+custom)
	emitWorkload(t, tel)
	if err := tel.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	paths, _, reqs, _ := recv.snapshot()
	if len(paths) == 0 {
		t.Fatal("collector nedostal požiadavku na custom ceste")
	}
	for i, p := range paths {
		if p != custom {
			t.Errorf("POST[%d] path = %q, očakávam %q", i, p, custom)
		}
	}
	if len(reqs) == 0 {
		t.Fatal("žiadna dekódovaná požiadavka")
	}
	_ = allWireSpans(t, reqs)
}

// Bez endpointu sa nikam neexportuje, ale identita v logoch ostáva (§2.8
// žiadne miešanie profilov). Kontrola, že test vyššie nie je jediná cesta.
func TestOTLPExportDisabledWithoutEndpoint(t *testing.T) {
	recv := &otlpReceiver{}
	srv := httptest.NewServer(recv)
	defer srv.Close()

	cfg := testConfig() // OTLPEndpoint prázdne
	tel, err := Init(t.Context(), cfg, WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	ctx, span := tel.Start(t.Context(), SpanInvestigationRun)
	span.End()
	if err := tel.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, _, reqs, _ := recv.snapshot(); len(reqs) != 0 {
		t.Errorf("bez endpointu sa exportovalo %d požiadaviek", len(reqs))
	}
	_ = ctx
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
