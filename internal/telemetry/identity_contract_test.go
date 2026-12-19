package telemetry

// Identita (§2.8 "Identita (resource atribúty nastavené raz pri
// štarte)") — AK requirement: "trace viditeľný v Tempu pod správnou identitou
// (SearchTags service.name=gnothective-backend, vrátane service.version)".
// Overenie na Tempe je deployment-gated; tu sa overuje identita, ktorá na
// Tempo putuje (resource atribúty exportovaného spanu).

import (
	"context"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// wantIdentity — očakávaných 6 povinných identity atribútov (§2.8).
func wantIdentity(t *testing.T) map[string]string {
	t.Helper()
	c := testConfig()
	return map[string]string{
		"project":                     c.Project,
		"service.namespace":           c.ServiceNamespace,
		"service.name":                c.ServiceName,
		"service.version":             c.ServiceVersion,
		"deployment.environment.name": c.DeployEnv,
		"service.instance.id":         c.InstanceID,
	}
}

func TestResourceIdentityComplete(t *testing.T) {
	cfg := testConfig()
	res, err := cfg.Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	got := resourceMap(res)
	for k, want := range wantIdentity(t) {
		if got[k] != want {
			t.Errorf("resource atribút %s = %q, očakávam %q", k, got[k], want)
		}
	}
}

func TestResourceK8sWorkloadAttributes(t *testing.T) {
	cfg := testConfig()
	res, err := cfg.Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	got := resourceMap(res)
	for k, want := range map[string]string{
		"k8s.namespace.name":  cfg.K8s.NamespaceName,
		"k8s.pod.name":        cfg.K8s.PodName,
		"k8s.pod.uid":         cfg.K8s.PodUID,
		"k8s.container.name":  cfg.K8s.ContainerName,
		"k8s.deployment.name": cfg.K8s.DeploymentName,
	} {
		if got[k] != want {
			t.Errorf("k8s atribút %s = %q, očakávam %q", k, got[k], want)
		}
	}
}

func TestResourceOffClusterOmitsK8sAttributes(t *testing.T) {
	cfg := testConfig()
	cfg.K8s = K8s{}
	// mimo K8s: instance.id = hostname@pid (§2.8)
	cfg.InstanceID = configFromEnv(mapGetenv(nil), "dev-mac", 4242).InstanceID

	res, err := cfg.Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	got := resourceMap(res)
	for _, k := range []string{"k8s.namespace.name", "k8s.pod.name", "k8s.pod.uid", "k8s.container.name"} {
		if v, ok := got[k]; ok {
			t.Errorf("mimo K8s nesmie byť k8s atribút %s, got %q", k, v)
		}
	}
	if got["service.instance.id"] != "dev-mac@4242" {
		t.Errorf("service.instance.id mimo K8s = %q, očakávam hostname@pid", got["service.instance.id"])
	}
}

// Legacy labely service/namespace/environment sú §2.8 zakázané. Kontrola
// beží nad celou exportovanou resource (dedičstvo demo-pp vzoru).
func TestResourceLegacyLabelsAbsent(t *testing.T) {
	res, err := testConfig().Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	got := resourceMap(res)
	for _, bad := range legacyForbiddenKeys {
		if v, ok := got[string(bad)]; ok {
			t.Errorf("zakázaný legacy atribút %s=%s je v resource (§2.8)", bad, v)
		}
	}
}

// Zákerý prípad: OTEL_SERVICE_NAME env by cez resource.Default() mohol
// prepísať kontraktom viazaný service.name. Poradie Merge to nesmie dovoliť.
func TestServiceNameNotOverridableByEnv(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "hijacked-name")
	res, err := testConfig().Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	if got := resourceMap(res)["service.name"]; got != DefaultServiceName {
		t.Errorf("service.name = %q, kontrakt žiada %q (env ho nesmie prepísať)", got, DefaultServiceName)
	}
}

// AK: identita musí byť na EXPORTOVANOM spane, nie len v nastavení provideru.
func TestIdentityOnExportedSpans(t *testing.T) {
	cfg := testConfig()
	cap := &captureExporter{}
	tel, err := Init(context.Background(), cfg,
		WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() {
		if err := tel.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	ctx, span := tel.Start(context.Background(), SpanInvestigationRun)
	span.End()
	_, toolSpan := tel.Start(ctx, SpanToolLokiQuery)
	toolSpan.End()

	if cap.count() != 2 {
		t.Fatalf("exportovaných spanov = %d, očakávam 2", cap.count())
	}
	for _, s := range cap.spans {
		got := resourceMap(s.Resource())
		for k, want := range wantIdentity(t) {
			if got[k] != want {
				t.Errorf("span %q: resource %s = %q, očakávam %q", s.Name(), k, got[k], want)
			}
		}
	}
	want := []string{SpanInvestigationRun, SpanToolLokiQuery}
	gotNames := cap.names()
	if len(gotNames) != len(want) {
		t.Fatalf("mená spanov = %v", gotNames)
	}
	for i := range want {
		if gotNames[i] != want[i] {
			t.Errorf("meno spanu[%d] = %q, očakávam %q", i, gotNames[i], want[i])
		}
	}
}

// Trace-per-investigation (F-701): tool span je dieťa investigation.run spanu
// — jeden trace, nie dva.
func TestTracePerInvestigationParenting(t *testing.T) {
	cap := &captureExporter{}
	tel, err := Init(context.Background(), testConfig(),
		WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	ctx, root := tel.Start(context.Background(), SpanInvestigationRun)
	rctx, llm := tel.Start(ctx, SpanLLMCall)
	_ = rctx
	llm.End()
	root.End()

	if cap.count() != 2 {
		t.Fatalf("spanov = %d, očakávam 2", cap.count())
	}
	// export v poradí End() — identifikujeme root/child podľa mena, nie indexu
	var ro, ch sdktrace.ReadOnlySpan
	for _, sp := range cap.spans {
		switch sp.Name() {
		case SpanInvestigationRun:
			ro = sp
		case SpanLLMCall:
			ch = sp
		}
	}
	if ro == nil || ch == nil {
		t.Fatalf("ocekavane mena spanov pritomne, got %v", cap.names())
	}
	if ro.SpanContext().TraceID() != ch.SpanContext().TraceID() {
		t.Fatalf("spany nie sú v jednej stopě: %s vs %s", ro.SpanContext().TraceID(), ch.SpanContext().TraceID())
	}
	if ch.Parent().SpanID() != ro.SpanContext().SpanID() {
		t.Errorf("parent spanu %q = %s, očakávam %s (root %q)",
			ch.Name(), ch.Parent().SpanID(), ro.SpanContext().SpanID(), ro.Name())
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
