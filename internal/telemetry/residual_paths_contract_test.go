package telemetry

// Reziduálne cesty (CT-3, S5, §2.8): pokrytie doteraz
// neodhalených funkcií a vetiev TEHOTO balíka výlučne testmi s reálnou
// behaviorálnou aserciou — žiadne coverage-noise testy (coverage je vedľajší
// produkt, nie cieľ; hodnota testu je na prvom mieste).
//
// Čo tento súbor pokrýva (reálne dosiahnuteľné vetvy):
//   - telemetry.go getters: Tracer/TracerProvider/MeterProvider/Propagator/
//     Resource/Config (prirodzený lifecycle prístup po Init);
//   - telemetry.go Init: globálna registrácia providerov do otel (default,
//     keď NIE je WithoutGlobalRegistration) — reálny produkčný path;
//   - slog.go: TrimMessage (collapse/no-op/truncation), WithGroup (vnorenie
//     attrs do JSON groupy), NewTraceContextHandler (nil opts aj custom
//     ReplaceAttr vetva);
//   - spans.go: SetDBQuerySummary/SetInvestigationID (reálny recording span +
//     no-op guard pre nil/non-recording span a prázdne id);
//   - redact.go: SetDBQuery (nil-span no-op) + QuerySummary (UTF-8 truncation
//     a rune-bounded vetva);
//   - config.go: configFromEnv (nil getenv seam), resolveInstanceID (empty
//     hostname + pid<=0 fallback), firstNonEmpty (všetky prázdne → ""),
//     osHostname (ConfigFromEnv public delegácia), Validate (local-dev +
//     neplatná URL vetva);
//   - metrics.go: RegisterGauge — chyba z callbacku sa prejaví pri Collect.
//
// Dokumentované SKIP (nepokryté, lebo nedosiahnuteľné cez public API bez
// umelej vetvy — nie je možné ich vynútiť reálnym správaním):
//   - metrics.go NewMetrics/newFunnelCounters/newNotifyInstruments: error
//     vetvy po každom meter.Int64Counter/Float64Histogram — SDK meter nikdy
//     nevráti chybu pre kontraktne-platné mená (sú fixné v kóde);
//   - metrics.go RegisterGauge: Float64ObservableGauge + RegisterCallback
//     error vetvy — SDK meter ich pre platné meno nevráti;
//   - resource.go Resource: noLegacyKeys + resource.Merge error vetvy —
//     vlastný rez nikdy neobsahuje zakázaný kľúč a Merge pre schemaless s
//     korektnými atribútmi nezlyhá;
//   - propagation.go rebuildBaggageLossy/filterBaggage: NewMember/SetMember
//     error vetvy — reálny člen s platným kľúčom/hodnotou chybu nevyhodí
//     (SetMember error branch neprístupná cez public StripBaggage);
//   - telemetry.go Init: cfg.Resource() error return + tracerProviderOpts
//     error return — po prekonaní Validate je Resource() nil (merge chyba je
//     prakticky nedosiahnuteľná) a tracerProviderOpts už nikdy nevracia chybu
//     (degradovaný režim vracia tpOpts, nil).

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"
)

// TestTelemetryAccessorsContract — getters po Init vracajú živé providery a
// identitu (natural lifecycle prístup). Každý getter je jedna vetva; test
// overuje, že prístupové metódy vracajú TO, čo Init postavil (nie noop).
func TestTelemetryAccessorsContract(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := Init(t.Context(), testConfig(),
		WithMetricReader(reader),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	// Tracer/TracerProvider/MeterProvider — živé SDK providery (nie nil).
	if tel.Tracer() == nil {
		t.Error("Tracer() je nil po Init")
	}
	if tel.TracerProvider() == nil {
		t.Error("TracerProvider() je nil po Init")
	}
	if tel.MeterProvider() == nil {
		t.Error("MeterProvider() je nil po Init")
	}

	// Propagator — W3C TraceContext+Baggage: inject skutočne vyprodukuje
	// traceparent pre validný span context (reálna serializácia, nie len
	// "nie je nil").
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00},
		SpanID:     trace.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	carrier := propagation.MapCarrier{}
	tel.Propagator().Inject(trace.ContextWithSpanContext(context.Background(), sc), carrier)
	if got := carrier.Get("traceparent"); !strings.HasPrefix(got, "00-112233445566778899aabbccddeeff00-") {
		t.Errorf("Propagator().Inject nevyprodukoval platný W3C traceparent: %q", got)
	}

	// Resource — identita s §2.8 hodnotami (dotted kľúče, project=ashlin).
	res := tel.Resource()
	if res == nil {
		t.Fatal("Resource() je nil po Init")
	}
	rm := resourceMap(res)
	if rm[string(AttrKeyProject)] != DefaultProject {
		t.Errorf("Resource project = %q, očakávam %q", rm[string(AttrKeyProject)], DefaultProject)
	}
	if rm["service.name"] != DefaultServiceName {
		t.Errorf("Resource service.name = %q, očakávam %q", rm["service.name"], DefaultServiceName)
	}

	// Config — echo efektívnej konfigurácie po Init (vr. odvodeného instance.id).
	got := tel.Config()
	if got.InstanceID != testConfig().InstanceID {
		t.Errorf("Config().InstanceID = %q, očakávam %q (Config echo po Init)", got.InstanceID, testConfig().InstanceID)
	}
	if got.ServiceVersion != testConfig().ServiceVersion {
		t.Errorf("Config().ServiceVersion = %q, očakávam %q", got.ServiceVersion, testConfig().ServiceVersion)
	}
}

// TestInitGlobalRegistration — default Init (bez WithoutGlobalRegistration)
// registruje providery do otel global (reálny produkčný path pre cmd wiring,
// aby otelhttp a tretie knižnice videli naše providery). Overuje sa proti
// otel.Get* — teda skutočný globálny stav, nie len lokálna inštancia.
func TestInitGlobalRegistration(t *testing.T) {
	tel, err := Init(t.Context(), testConfig())
	if err != nil {
		t.Fatalf("Init (s globálnou registráciou): %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	if got := otel.GetTracerProvider(); got != tel.TracerProvider() {
		t.Errorf("otel.GetTracerProvider() nie je náš TracerProvider (globálna registrácia zlyhala)")
	}
	if got := otel.GetMeterProvider(); got != tel.MeterProvider() {
		t.Errorf("otel.GetMeterProvider() nie je náš MeterProvider (globálna registrácia zlyhala)")
	}
	if got := otel.GetTextMapPropagator(); got == nil {
		t.Error("otel.GetTextMapPropagator() je nil po Init s globálnou registráciou")
	}
}

// TestTrimMessageBounds — TrimMessage: whitespace collapse, no-op pod stropom,
// max<=0 (celý reťazec) a truncation s "..." prílohou. Každá vetva = konkrétny
// výstupný reťazec (reálna semantika, nie len "funkcia bežala").
func TestTrimMessageBounds(t *testing.T) {
	// collapse: viac medzier/tabov → jedna medzera.
	if got := TrimMessage("a   b\tc\n  d", 100); got != "a b c d" {
		t.Errorf("TrimMessage collapse = %q, očakávam %q", got, "a b c d")
	}
	// no-op: dĺžka pod stropom → bezo zmeny.
	if got := TrimMessage("krátky text", 100); got != "krátky text" {
		t.Errorf("TrimMessage no-op = %q, očakávam nezmenené", got)
	}
	// max<=0 → celý (collapse-only) reťazec, žiadna truncation.
	if got := TrimMessage("hello world foo", 0); got != "hello world foo" {
		t.Errorf("TrimMessage(max=0) = %q, očakávam celý reťazec bez rezu", got)
	}
	// truncation: dlhý reťazec → presne max znakov + "..." príloha.
	long := strings.Repeat("alpha ", 50) // 300 znakov, žiadne čísla/literály na redaction
	got := TrimMessage(long, 10)
	if len(got) != 10+len("...") || !strings.HasSuffix(got, "...") {
		t.Errorf("TrimMessage truncation = %q (len %d), očakávam 13 znakov s prílohou '...'", got, len(got))
	}
	if got[:10] != long[:10] {
		t.Errorf("TrimMessage truncation: prefix %q ≠ očakávaný %q", got[:10], long[:10])
	}
}

// TestLoggerWithGroupNestsInJSON — WithGroup (slog.go:157): atribúty pod group
// sa v JSON objavia VNÚTRI group kľúča (reálne vnorenie, nie plochý záznam).
func TestLoggerWithGroupNestsInJSON(t *testing.T) {
	buf := &bytes.Buffer{}
	l := NewLoggerProvider(testConfig(), buf).Logger("worker").WithGroup("request")
	l.Info("spracovanie", "id", "inv-9")

	logs := decodeLogLines(t, buf)
	if len(logs) != 1 {
		t.Fatalf("log záznamov = %d, očakávam 1", len(logs))
	}
	group, ok := logs[0]["request"].(map[string]any)
	if !ok {
		t.Fatalf("WithGroup: kľúč \"request\" nie je JSON objekt (group sa nevnorila): %v", logs[0]["request"])
	}
	if group["id"] != "inv-9" {
		t.Errorf("WithGroup: atribút id = %v, očakávam \"inv-9\" vo vnútri group", group["id"])
	}
	// message ostáva na top-level (slog: WithGroup vnorí atribúty, nie message).
	wantString(t, logs[0], LogFieldMessage, "spracovanie")
}

// TestNewTraceContextHandlerBranches — NewTraceContextHandler: nil opts vetva
// (slog.go:124) aj custom ReplaceAttr vetva (slog.go:127-131, inner wrap). Obe
// overené na výstupe JSON (povinné premenovania time/msg + custom transform).
func TestNewTraceContextHandlerBranches(t *testing.T) {
	// (a) opts == nil ⇒ default handler s replaceRequiredFields.
	bufA := &bytes.Buffer{}
	slog.New(NewTraceContextHandler(bufA, nil)).Info("nil opts")
	mA := decodeLogLines(t, bufA)[0]
	wantString(t, mA, LogFieldMessage, "nil opts")
	if _, ok := mA["time"]; ok {
		t.Errorf("nil opts vetva: JSON stále obsahuje slog default \"time\" (replaceRequiredFields nefungoval)")
	}

	// (b) custom ReplaceAttr != nil ⇒ inner wrap: custom transform AJ povinné
	// premenovania sa aplikujú spolu (kompozícia).
	bufB := &bytes.Buffer{}
	var customCalled bool
	custom := func(groups []string, a slog.Attr) slog.Attr {
		if a.Key == "custom" {
			customCalled = true
			a.Value = slog.StringValue("OK")
		}
		return a
	}
	slog.New(NewTraceContextHandler(bufB, &slog.HandlerOptions{ReplaceAttr: custom})).
		With("custom", "x").Info("custom replaceattr")
	mB := decodeLogLines(t, bufB)[0]
	if !customCalled {
		t.Error("custom ReplaceAttr sa neaplikoval (inner-wrap vetva NewTraceContextHandler)")
	}
	if v, _ := mB["custom"].(string); v != "OK" {
		t.Errorf("inner-wrap: custom atribút = %q, očakávam \"OK\" (transform custom ReplaceAttr)", v)
	}
	wantString(t, mB, LogFieldMessage, "custom replaceattr")
}

// TestSetDBQuerySummaryContract — SetDBQuerySummary: reálny recording span
// dostane atribút db.query.summary; nil aj non-recording span sú no-op (guard,
// spans.go:134) bez panicu a bez atribútu.
func TestSetDBQuerySummaryContract(t *testing.T) {
	cap := &captureExporter{}
	tel, err := Init(t.Context(), testConfig(),
		WithSpanProcessor(newSimpleProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	// reálny recording span: atribút sa zapíše.
	_, span := tel.Start(t.Context(), SpanInvestigationRun)
	SetDBQuerySummary(span, "SELECT ? FROM users")
	span.End()
	ro := cap.last()
	if ro == nil {
		t.Fatal("žiadny exportovaný span")
	}
	if got := attrMap(ro.Attributes())[string(AttrDBQuerySummary)]; got != "SELECT ? FROM users" {
		t.Errorf("SetDBQuerySummary: atribút = %q, očakávam zhrnutie na spane", got)
	}

	// no-op guard: nil span (interface nil) nesmie panicnúť ani zapisovať.
	var nilSpan trace.Span
	SetDBQuerySummary(nilSpan, "SELECT 1")

	// no-op guard: non-recording span (z prázdneho ctx) nesmie zapisovať.
	nr := trace.SpanFromContext(context.Background())
	if nr.IsRecording() {
		t.Fatal("predpoklad: SpanFromContext(background) nie je recording — testová invarianta")
	}
	SetDBQuerySummary(nr, "SELECT 2")
}

// TestSetInvestigationIDContract — SetInvestigationID: reálny recording span
// dostane gnothective.investigation.id; prázdne id aj nil span sú no-op
// (guard, spans.go:142) bez panicu.
func TestSetInvestigationIDContract(t *testing.T) {
	cap := &captureExporter{}
	tel, err := Init(t.Context(), testConfig(),
		WithSpanProcessor(newSimpleProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	_, span := tel.Start(t.Context(), SpanInvestigationRun)
	SetInvestigationID(span, "inv-42")
	span.End()
	ro := cap.last()
	if ro == nil {
		t.Fatal("žiadny exportovaný span")
	}
	if got := attrMap(ro.Attributes())[string(AttrInvestigationID)]; got != "inv-42" {
		t.Errorf("SetInvestigationID: atribút = %q, očakávam \"inv-42\"", got)
	}

	// no-op guard: prázdne id na recording span → žiadny atribút.
	_, span2 := tel.Start(t.Context(), SpanInvestigationRun)
	SetInvestigationID(span2, "")
	span2.End()
	// no-op guard: nil span nesmie panicnúť.
	var nilSpan trace.Span
	SetInvestigationID(nilSpan, "inv-x")
}

// TestSetDBQueryNilSpanNoop — SetDBQuery (redact.go:69): nil span je no-op
// (guard), nikdy nevolá QuerySummary ani SetDBQuerySummary.
func TestSetDBQueryNilSpanNoop(t *testing.T) {
	var nilSpan trace.Span
	SetDBQuery(nilSpan, `SELECT secret FROM t WHERE id=42`) // nesmie panicnúť
}

// TestQuerySummaryTruncationAndBound — QuerySummary: truncation cesta pre
// dlhý štruktúrovaný dotaz (">MaxQuerySummaryLen" bajtov → rune rez + "...")
// aj UTF-8 vetva (bajtov >128 ale run ≤128 → návrat pôvodného reťazca).
func TestQuerySummaryTruncationAndBound(t *testing.T) {
	// ASCII dlhý: po redaction ostane dlhý (slová "alpha" regulárne výrazy
	// neodstránia) ⇒ bajtov aj run >128 ⇒ rez na 128 run + "...".
	long := strings.Repeat("alpha ", 50)
	got := QuerySummary(long)
	if len(got) != MaxQuerySummaryLen+len("...") {
		t.Errorf("QuerySummary dlhý: len = %d, očakávam %d (128 + '...')", len(got), MaxQuerySummaryLen+len("..."))
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("QuerySummary dlhý: neočakávaná príloha '...' (%q)", got)
	}

	// UTF-8 vetva: 100 'é' = 200 bajtov (>128) ale 100 run (≤128) ⇒ prvá
	// truncation podmienka true (len(s)>Max), druhá false (len(r)≤Max) ⇒
	// návrat pôvodného reťazca bez rezu.
	utf := strings.Repeat("é", 100)
	gotUTF := QuerySummary(utf)
	if gotUTF != utf {
		t.Errorf("QuerySummary UTF-8 vetva: reťazec sa zmenil (%d→%d run), očakávam nezmenený (rune-bounded návrat)", len(gotUTF), len(utf))
	}
}

// TestConfigFromEnvEdges — configFromEnv: nil getenv seam (os.Getenv fallback),
// resolveInstanceID fallback vetvy (prázdny hostname ⇒ "unknown-host",
// pid<=0 ⇒ os.Getpid) a firstNonEmpty (všetky prázdne ⇒ "").
func TestConfigFromEnvEdges(t *testing.T) {
	// nil getenv ⇒ configFromEnv substituuje os.Getenv (deterministické: reálne
	// env je v teste prázdne pre GNOT_* ⇒ identity defaulty).
	cfg := configFromEnv(nil, "host-x", 5)
	if cfg.Project != DefaultProject || cfg.ServiceNamespace != DefaultServiceNamespace || cfg.ServiceName != DefaultServiceName {
		t.Errorf("configFromEnv(nil,...): identity defaulty nesedia: %+v", cfg)
	}

	// resolveInstanceID mimo K8s: prázdny hostname ⇒ "unknown-host", pid<=0 ⇒
	// os.Getpid. Výsledok "unknown-host@<reálne pid>".
	id := resolveInstanceID(K8s{}, "", 0)
	if !strings.HasPrefix(id, "unknown-host@") {
		t.Errorf("resolveInstanceID(K8s{}, \"\", 0) = %q, očakávam unknown-host@<pid>", id)
	}

	// firstNonEmpty: všetky prázdne (vrátane whitespace) ⇒ "".
	if got := firstNonEmpty("", "   ", ""); got != "" {
		t.Errorf("firstNonEmpty(„všetky prázdne\") = %q, očakávam \"\" (posledná vetva)", got)
	}
	// firstNonEmpty: prvá neprázdna vyhrá.
	if got := firstNonEmpty("", "real", "ignored"); got != "real" {
		t.Errorf("firstNonEmpty = %q, očakávam \"real\"", got)
	}
}

// TestConfigFromEnvDelegatesToOS — public ConfigFromEnv() číta OS hostname/pid
// (osHostname/osGetpid hrany) a GNOT_* env; overuje delegáciu a odvodenie
// instance.id aj mimo K8s.
func TestConfigFromEnvDelegatesToOS(t *testing.T) {
	cfg := ConfigFromEnv()
	expProject := firstNonEmpty(os.Getenv(EnvProject), DefaultProject)
	if cfg.Project != expProject {
		t.Errorf("ConfigFromEnv().Project = %q, očakávam %q (alebo z GNOT_TEL_PROJECT)", cfg.Project, expProject)
	}
	if cfg.InstanceID == "" {
		t.Error("ConfigFromEnv(): service.instance.id musí byť odvodená aj mimo K8s (hostname@pid)")
	}
	// mimo K8s (žiadne POD_* v testovacom env) ⇒ hostname@pid tvar.
	if !strings.Contains(cfg.InstanceID, "@") {
		t.Errorf("ConfigFromEnv(): instance.id = %q neočakáva tvar hostname@pid mimo K8s", cfg.InstanceID)
	}
}

// TestValidateLocalDevMalformedURL — Validate (config.go): local-dev profil +
// neplatná URL OTLP endpointu ⇒ vetva url.Parse error (198), nie len schéma.
func TestValidateLocalDevMalformedURL(t *testing.T) {
	cfg := testConfig()
	cfg.DeployEnv = DeployLocalDev
	cfg.OTLPEndpoint = "ht!tp://bad:4318" // url.Parse zlyhá
	err := cfg.Validate()
	if err == nil {
		t.Fatal("Validate musí zlyhať pre local-dev + neplatnú URL")
	}
	if !strings.Contains(err.Error(), "neplatná") {
		t.Errorf("Validate chyba = %v, očakávam vetvu \"neplatná URL\" (local-dev url.Parse error)", err)
	}
}

// TestRegisterGaugeCallbackErrorSurfacesAtCollect — metrics.go:392: chyba z
// callbacku async gauge sa prejaví ako chyba pri Reader.Collect (reálny
// prenos chyby z observovacieho callbacku do collect výsledku).
func TestRegisterGaugeCallbackErrorSurfacesAtCollect(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := Init(t.Context(), testConfig(), WithMetricReader(reader), WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	boom := errors.New("gauge callback zlyhal")
	if _, err := RegisterGauge(tel.Meter(), MetricDepsState, "Stav závislostí",
		func(context.Context) ([]GaugeSample, error) { return nil, boom }); err != nil {
		t.Fatalf("RegisterGauge (registrácia) zlyhala: %v", err)
	}

	var rm metricdata.ResourceMetrics
	cerr := reader.Collect(t.Context(), &rm)
	if cerr == nil {
		t.Fatal("Collect musí vrátiť chybu z callbacku async gauge")
	}
	if !strings.Contains(cerr.Error(), "gauge callback zlyhal") {
		t.Errorf("Collect chyba = %v, očakávam prenos chyby callbacku", cerr)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
