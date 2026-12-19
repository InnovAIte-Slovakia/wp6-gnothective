// Per-tool empty-rate seam (review finding, AK-4): nil-seam no-op, plumbing
// z Config do loop a fakt, že sa počíta LEN prázdny výsledok. Doplnené
// jednotkovými testami selectorKey normalizácie (strip overených time-range
// kľúčov z kópie args — volajúci map sa NESMIE mutovať).
package agentloop

import (
	"context"
	"testing"
)

// fakeToolEmptyRecorder — capture RecordEmptyToolResult volaní
// per-tool empty-rate metrický seam).
type fakeToolEmptyRecorder struct{ tools []string }

func (f *fakeToolEmptyRecorder) RecordEmptyToolResult(_ context.Context, tool string) {
	f.tools = append(f.tools, tool)
}

// TestRecordToolEmptyResultPlumbing — seam je prepojená z Config do loop
// (cfg → pole → helper) a volaná práve raz na jedno prázdne volanie.
func TestRecordToolEmptyResultPlumbing(t *testing.T) {
	rec := &fakeToolEmptyRecorder{}
	loop := NewAgentLoop(Config{ToolEmptyResultRecorder: rec})
	loop.recordToolEmptyResult(t.Context(), "loki_query")
	if len(rec.tools) != 1 || rec.tools[0] != "loki_query" {
		t.Fatalf("RecordEmptyToolResult volania = %v, chcem práve [loki_query]", rec.tools)
	}
}

// TestRecordToolEmptyResultNilSeam — nil recorder = no-op (nil-seam kultúra):
// prázdny výsledok sa nepočíta, beh nesmie panikovať (rovnaká kultúra ako
// recordSOEnvelopeDisabled).
func TestRecordToolEmptyResultNilSeam(t *testing.T) {
	loop := NewAgentLoop(Config{})
	loop.recordToolEmptyResult(context.Background(), "loki_query")
}

// TestRecordToolResultContentCountsOnlyEmpty — metrika sa emituje VÝHRADNE v
// prázdnej vetve recordToolResultContent; neprázdny výsledok ju nepočíta
// (inak by empty-rate menovateľ neznamenal "prázdny výsledok").
func TestRecordToolResultContentCountsOnlyEmpty(t *testing.T) {
	rec := &fakeToolEmptyRecorder{}
	loop := NewAgentLoop(Config{ToolEmptyResultRecorder: rec})
	var msgs []message
	args := map[string]any{"query": "q"}

	loop.recordToolResultContent(t.Context(), "loki_query", args, "", &msgs)         // prázdny → počíta sa
	loop.recordToolResultContent(t.Context(), "loki_query", args, "hit data", &msgs) // neprázdny → nepočíta sa
	loop.recordToolResultContent(t.Context(), "loki_query", args, "  \n\t", &msgs)   // whitespace → prázdny
	if len(rec.tools) != 2 {
		t.Fatalf("RecordEmptyToolResult volania = %v, chcem 2 (prázdny + whitespace-only)", rec.tools)
	}
}

// TestSelectorKeyStripsTimeRange — review finding AK-4: JSON-fallback vetva
// (nástroj bez query/q) stripuje overené time-range kľúče from/to, takže
// rovnaký selektor s iným oknom = ten istý kľúč. Volajúci args sa NESMIE
// mutovať (kópia) — evidence record musí vidieť pôvodné okno.
func TestSelectorKeyStripsTimeRange(t *testing.T) {
	a := map[string]any{"selector": "s1", "from": "1h", "to": "now"}
	b := map[string]any{"selector": "s1", "from": "6h", "to": "now"}

	if got, want := selectorKey("zabbix_api", a), selectorKey("zabbix_api", b); got != want {
		t.Fatalf("selectorKey(a)=%q != selectorKey(b)=%q — časové okno nesmie meniť kľúč", got, want)
	}
	if _, ok := a["from"]; !ok {
		t.Fatalf("volajúci args mutované: kľúč from zmizol z pôvodnej mapy")
	}
	if a["from"] != "1h" {
		t.Fatalf("volajúci args mutované: from=%v, chcem 1h", a["from"])
	}
	if got, want := selectorKey("zabbix_api", a), selectorKey("zabbix_api", map[string]any{"selector": "s2", "from": "1h", "to": "now"}); got == want {
		t.Fatalf("rôzny selektor dal rovnaký kľúč %q — dedupe by zlial nezávislé selektory", got)
	}
	// query/q vetva sa NEMENÍ — kľúč je samotná query (time-range irelevantný).
	if got := selectorKey("loki_query", map[string]any{"query": "q1", "from": "1h"}); got != "q1" {
		t.Fatalf("selectorKey(query vetva)=%q, chcem q1", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
