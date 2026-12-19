package telemetry

// Kontraktové testy requirement (§2.8, AK pre). Bežia pod
// `-race` (AGENTS.md Testing) — batcher aj handoff pracujú s kontextom.

import (
	"context"
	"sort"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// captureExporter — in-process SpanExporter, ktorý si necháva readonly spány.
// Nahrádza Tempo v lokálnych kontraktových testoch (identita + mená +
// atribúty sa overujú na dátach tesne pred serializáciou).
type captureExporter struct {
	mu    sync.Mutex
	spans []sdktrace.ReadOnlySpan
}

func (c *captureExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// ReadOnlySpan je platný len počas exportu — kopírujeme to, čo testy
	// potrebujú (popis v spanData).
	c.spans = append(c.spans, spans...)
	return nil
}

func (c *captureExporter) Shutdown(context.Context) error { return nil }

func (c *captureExporter) names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.spans))
	for _, s := range c.spans {
		out = append(out, s.Name())
	}
	sort.Strings(out)
	return out
}

func (c *captureExporter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.spans)
}

func (c *captureExporter) last() sdktrace.ReadOnlySpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.spans) == 0 {
		return nil
	}
	return c.spans[len(c.spans)-1]
}

// attrMap — atribúty spanu ako mapa (testy na ne často siahajú).
func attrMap(kv []attribute.KeyValue) map[string]string {
	out := make(map[string]string, len(kv))
	for _, a := range kv {
		out[string(a.Key)] = a.Value.String()
	}
	return out
}

// resourceMap — resource atribúty ako mapa.
func resourceMap(res *sdkresource.Resource) map[string]string {
	out := map[string]string{}
	for _, kv := range res.Attributes() {
		out[string(kv.Key)] = kv.Value.String()
	}
	return out
}

// testConfig — platná identita pre testy (K8s prostredie, deterministické).
func testConfig() Config {
	return Config{
		Project:          DefaultProject,
		ServiceNamespace: DefaultServiceNamespace,
		ServiceName:      DefaultServiceName,
		ServiceVersion:   "1.2.3-test+abc",
		DeployEnv:        DeployDev,
		InstanceID:       "pod-uid-1234.backend",
		K8s: K8s{
			NamespaceName:  "observability",
			PodName:        "gnothective-7d9f-abcde",
			PodUID:         "pod-uid-1234",
			ContainerName:  "backend",
			DeploymentName: "gnothective",
		},
	}
}

// mapGetenv — getenv nad statickou mapou (deterministické testy identity).
func mapGetenv(m map[string]string) func(string) string {
	if m == nil {
		m = map[string]string{}
	}
	return func(k string) string { return m[k] }
}

// newSimpleProcessor — testový span procesor: export ihneď po End(), bez
// batchera (žiadne wait-on-flush v kontrakových testoch).
func newSimpleProcessor(exp sdktrace.SpanExporter) sdktrace.SpanProcessor {
	return sdktrace.NewSimpleSpanProcessor(exp)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
