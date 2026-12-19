package telemetry

// Log kontrakt (§2.8 "Požadované JSON polia každého logu")
// timestamp, level, logger, message, project, service_namespace, service_name,
// deployment_environment_name, service_instance_id, version — povinné VŽDY;
// traceId/spanId len keď je span aktívny; error + stack len pri chybe.
// Fluentd parser a LogQL `| json` dotazy počítajú s týmito menami — test
// zlyhá pri akejkoľvek zmene mena alebo odstránení povinného poľa.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// hexRe — traceId (32 hex) / spanId (16 hex) podľa W3C, nie desiatkový ani skrátený tvar.
var hexRe = map[string]*regexp.Regexp{
	LogFieldTraceID: regexp.MustCompile(`^[0-9a-f]{32}$`),
	LogFieldSpanID:  regexp.MustCompile(`^[0-9a-f]{16}$`),
}

// requiredLogFields — 10 povinných polí každého logu (§2.8), bez korelácie.
func requiredLogFields() []string {
	return []string{
		LogFieldTimestamp, LogFieldLevel, LogFieldLogger, LogFieldMessage,
		LogFieldProject, LogFieldServiceNamespace, LogFieldServiceName,
		LogFieldDeploymentEnv, LogFieldInstanceID, LogFieldVersion,
	}
}

// decodeLogLines — JSON logs z bufferu (jeden záznam na riadok).
func decodeLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	out := []map[string]any{}
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("riadok logu nie je platný JSON (%v): %s", err, line)
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		t.Fatal("buffer neobsahuje žiadny log záznam")
	}
	return out
}

func wantString(t *testing.T, m map[string]any, key, want string) {
	t.Helper()
	got, ok := m[key]
	if !ok {
		t.Errorf("povinné pole %s chýba (mám %v)", key, keysOf(m))
		return
	}
	if s, _ := got.(string); s != want {
		t.Errorf("pole %s = %q, očakávam %q", key, s, want)
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// everyLogCarriesRequiredFields — AK requirement: každé povinné pole je v KAŽDOM
// logu, nielen v tých chybových, a hodnoty sedią s identitou (§2.8).
func TestEveryLogCarriesRequiredFields(t *testing.T) {
	cfg := testConfig()
	buf := &bytes.Buffer{}
	l := NewLoggerProvider(cfg, buf).Logger("ingest")

	l.Info("služba štartuje")
	l.Warn("blíži sa budget")
	LogError(t.Context(), l, "investigation zlyhala", errors.New("llm timeout"))

	logs := decodeLogLines(t, buf)
	if len(logs) != 3 {
		t.Fatalf("log záznamov = %d, očakávam 3", len(logs))
	}
	want := map[string]string{
		LogFieldLogger:           "ingest",
		LogFieldProject:          cfg.Project,
		LogFieldServiceNamespace: cfg.ServiceNamespace,
		LogFieldServiceName:      cfg.ServiceName,
		LogFieldDeploymentEnv:    cfg.DeployEnv,
		LogFieldInstanceID:       cfg.InstanceID,
		LogFieldVersion:          cfg.ServiceVersion,
	}
	for i, m := range logs {
		for _, f := range requiredLogFields() {
			if _, ok := m[f]; !ok {
				t.Errorf("log[%d]: povinné pole %s chýba (mám %v)", i, f, keysOf(m))
			}
		}
		for k, v := range want {
			wantString(t, m, k, v)
		}
		// snake_case, nie bodkované resource kľúče — Fluentd parsuje JSON body.
		for _, dotted := range []string{"service.name", "service.namespace", "deployment.environment.name", "service.instance.id"} {
			if _, ok := m[dotted]; ok {
				t.Errorf("log[%d]: bodkovaný kľúč %s — log polia sú snake_case (§2.8)", i, dotted)
			}
		}
		// timestamp musí byť strojovo čitateľný (RFC3339 s nanosekundami).
		ts, _ := m[LogFieldTimestamp].(string)
		if !strings.Contains(ts, "T") || (!strings.Contains(ts, "+") && !strings.Contains(ts, "Z")) {
			t.Errorf("log[%d]: timestamp %q nie je RFC3339", i, ts)
		}
	}
}

// slog defaulty (time/msg) sa MUSIA premenovať na mená štandardu — inak
// Fluentd parser záznam zahodí.
func TestRequiredFieldNamesNotSlogDefaults(t *testing.T) {
	buf := &bytes.Buffer{}
	NewLoggerProvider(testConfig(), buf).Logger("api").Info("hotovo")

	m := decodeLogLines(t, buf)[0]
	for _, legacy := range []string{"time", "msg"} {
		if _, ok := m[legacy]; ok {
			t.Errorf("log obsahuje slog default %q — štandard vyžaduje premenované mená", legacy)
		}
	}
	wantString(t, m, LogFieldLevel, "INFO")
	wantString(t, m, LogFieldMessage, "hotovo")
}

// Zakázané legacy labely (§2.8) sa nesmie objaviť ani v logu — dedičstvo
// demo-pp vzoru (`"service": "gnothective"`) je prísne zakázané.
func TestLogHasNoForbiddenLegacyAttrs(t *testing.T) {
	buf := &bytes.Buffer{}
	l := NewLoggerProvider(testConfig(), buf).Logger("api")
	l.Info("start", "component", "wiring")
	LogError(t.Context(), l, "chyba", errors.New("boom"))

	for i, m := range decodeLogLines(t, buf) {
		for _, bad := range []string{"service", "namespace", "environment"} {
			if v, ok := m[bad]; ok {
				t.Errorf("log[%d]: zakázaný legacy atribút %s=%v (§2.8)", i, bad, v)
			}
		}
	}
}

// traceId/spanId musia byť EQUAL aktívnemu span contextu — inak korelácia
// Loki→Tempo nefunguje (§2.8 Korelácia: primárne cez JSON body polia).
func TestTraceCorrelationMatchesActiveSpan(t *testing.T) {
	cfg := testConfig()
	cap := &captureExporter{}
	buf := &bytes.Buffer{}
	tel, err := Init(t.Context(), cfg,
		WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(cap)),
		WithLoggerProvider(NewLoggerProvider(cfg, buf)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	l := tel.Logger("worker")
	ctx, span := tel.Start(t.Context(), SpanInvestigationRun)
	sc := span.SpanContext()
	l.InfoContext(ctx, "investigation beží", "gnothective.investigation.id", "inv-1")
	span.End()

	m := decodeLogLines(t, buf)[0]
	wantString(t, m, LogFieldTraceID, sc.TraceID().String())
	wantString(t, m, LogFieldSpanID, sc.SpanID().String())
	for f, re := range hexRe {
		v, ok := m[f].(string)
		if !ok {
			t.Fatalf("pole %s chýba alebo nie je reťazec: %v", f, m[f])
		}
		if !re.MatchString(v) {
			t.Errorf("%s = %q nie je hex formátu %s", f, v, re)
		}
	}
	// korelácia musí sedieť aj s exportovaným spanom (nie len s kontextom)
	if ro := cap.last(); ro == nil || ro.SpanContext().TraceID() != sc.TraceID() {
		t.Errorf("exportovaný span nesedí s logovaným traceId")
	}
	// investigation_id je body pole, nie label (§2.8)
	wantString(t, m, "gnothective.investigation.id", "inv-1")
}

// Bez aktívneho spanu KORELAČNÉ POLIA NESMÚ BYŤ — prázdny traceId v Loki
// by bol horší ako žiadny (lákavý falošný join).
func TestNoTraceFieldsWithoutActiveSpan(t *testing.T) {
	buf := &bytes.Buffer{}
	NewLoggerProvider(testConfig(), buf).Logger("api").Info("bez spanu")

	m := decodeLogLines(t, buf)[0]
	for _, f := range []string{LogFieldTraceID, LogFieldSpanID} {
		if v, ok := m[f]; ok {
			t.Errorf("pole %s = %q bez aktívneho spanu, musí byť neprítomné", f, v)
		}
	}
}

// error + stack LEN pri chybe (§2.8): info log musí byť lacný — žiadny
// debug.Stack záznam.
func TestStackAbsentOnInfoLevel(t *testing.T) {
	cfg := testConfig()
	buf := &bytes.Buffer{}
	l := NewLoggerProvider(cfg, buf).Logger("api")

	l.Info("bežný stav")
	l.Warn("varovanie")
	l.Error("chyba bez err objektu")

	for i, m := range decodeLogLines(t, buf) {
		for _, f := range []string{LogFieldError, LogFieldStack} {
			if v, ok := m[f]; ok {
				t.Errorf("log[%d] (level %v): pole %s = %q, nesmie byť bez LogError", i, m[LogFieldLevel], f, v)
			}
		}
	}
}

// LogError — povinné error + stack polia (§2.8). Stack musí byť použiteľný
// (obsahuje frame tohto balíka), error musí niesť reálnu hodnotu.
func TestLogErrorCarriesErrorAndStack(t *testing.T) {
	cfg := testConfig()
	buf := &bytes.Buffer{}
	l := NewLoggerProvider(cfg, buf).Logger("worker")

	LogError(t.Context(), l, "ingest poll zlyhal", errors.New("loki 502"), "flow", "loki_app_logs")

	logs := decodeLogLines(t, buf)
	m := logs[0]
	wantString(t, m, LogFieldLevel, "ERROR")
	wantString(t, m, LogFieldMessage, "ingest poll zlyhal")
	wantString(t, m, LogFieldError, "loki 502")
	wantString(t, m, "flow", "loki_app_logs")

	stack, ok := m[LogFieldStack].(string)
	if !ok || stack == "" {
		t.Fatalf("pole %s chýba pri chybe (§2.8 povinné pri chybe)", LogFieldStack)
	}
	if !strings.Contains(stack, "telemetry") {
		t.Errorf("stack neobsahuje frame telemetrie (podozrenie, že nejde o debug.Stack): %.200s", stack)
	}
	// povinné identity polia platia aj pre chybový log
	for _, f := range requiredLogFields() {
		if _, ok := m[f]; !ok {
			t.Errorf("chybový log stratil povinné pole %s", f)
		}
	}
}

// LogError s nil err nesie message ale žiadne error/stack polia — volanie
// bez err objektu nie je "chyba s chybovým textom".
func TestLogErrorNilErrKeepsMessageOnly(t *testing.T) {
	buf := &bytes.Buffer{}
	LogError(t.Context(), NewLoggerProvider(testConfig(), buf).Logger("api"), "bez err objektu", nil)

	m := decodeLogLines(t, buf)[0]
	wantString(t, m, LogFieldLevel, "ERROR")
	for _, f := range []string{LogFieldError, LogFieldStack} {
		if v, ok := m[f]; ok {
			t.Errorf("nil err pridalo pole %s=%v", f, v)
		}
	}
}

// LogError(nil logger) musí byť no-op (nie panic) — volajúci s degradovaným
// loggerom nesmie spadnúť na loggingu.
func TestLogErrorNilLoggerNoop(t *testing.T) {
	LogError(t.Context(), nil, "nikam", errors.New("err"))
}

// Nil writer MUSÍ padnúť na os.Stdout (dokumentovaný default), nie na panic:
// `Init` stavia default logger ako NewLoggerProvider(cfg, nil), takže bez
// tohto správania by prvý log v procese shodil celú službu (nil dereference
// v slog JSONHandler). Test presmeruje os.Stdout na pipe (štandardné
// os.Stdout je premenná, nie konštanta) a overí, že default cesta skutočne
// napíše platný log s povinnými poľami.
func TestNilWriterDefaultsToStdout(t *testing.T) {
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = orig
		_ = r.Close()
	})

	cfg := testConfig()
	// (1) priamo NewLoggerProvider s nil writerom.
	NewLoggerProvider(cfg, nil).Logger("api").Info("stdout default")
	// (2) rovnaká cesta, akou štartuje služba: Init bez WithLoggerProvider.
	tel, err := Init(t.Context(), cfg, WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()
	tel.Logger("main").Info("init default")

	if err := w.Close(); err != nil {
		t.Fatalf("close write end: %v", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}

	lines := decodeLogLines(t, bytes.NewBuffer(got))
	if len(lines) != 2 {
		t.Fatalf("stdout dostal %d záznamov, očakávam 2 (provider default + Init default): %q", len(lines), got)
	}
	for i, m := range lines {
		for _, f := range requiredLogFields() {
			if v, ok := m[f]; !ok || v == "" {
				t.Errorf("záznam %d postráda povinné pole %s (§2.8)", i, f)
			}
		}
	}
	wantString(t, lines[0], LogFieldLogger, "api")
	wantString(t, lines[1], LogFieldLogger, "main")
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
