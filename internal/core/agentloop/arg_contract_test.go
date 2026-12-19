package agentloop

// (review finding D1): argument kontrakt na runTool boundary — neznámy kľúč
// je hard error PRED ToolRunner.Run (handler sa nikdy nevolá). Testy overujú
// error text (nástroj + podporované argumenty), že chyba NIE je ErrToolUnknown
// (neznámy nástroj ≠ zlý argument; žiadna datasource klasifikácia) a že valid
// args prejdú do handlera.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// TestRunTool_UnknownArgHardError — loki_query s neznámym kľúčom "foo":
// hard error menuje kľúč, nástroj aj supported zoznam; handler NEvolaný;
// žiadne evidence nezáznam.
func TestRunTool_UnknownArgHardError(t *testing.T) {
	tr := &fakeToolRunner{}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, Tools: tools.NewCatalog()})
	parsed := &ModelResponse{Tool: "loki_query", Args: map[string]any{"foo": "bar"}}
	ev := &[]string{}

	_, _, err := loop.runTool(context.Background(), parsed, ev)
	if err == nil {
		t.Fatal("čakám hard error pre neznámy argument")
	}
	for _, want := range []string{`unknown argument "foo"`, "for loki_query", "supported: query, from, to, limit, baseline"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q neobsahuje %q", err.Error(), want)
		}
	}
	if errors.Is(err, ErrToolUnknown) {
		t.Fatalf("arg error nemá byť ErrToolUnknown (klasifikoval by sa ako datasource): %v", err)
	}
	if tr.calls != 0 {
		t.Fatalf("handler volaný %d×, čakám 0 (validácia pred Run)", tr.calls)
	}
	if len(*ev) != 0 {
		t.Fatalf("evidence ids = %v, čakám prázdne (failed call nie je evidence)", *ev)
	}
}

// TestRunTool_NoArgsToolRejectsAnyKey — k8s_read (args: none) odmietne kľúč;
// valid prázdne args prejdú do handlera.
func TestRunTool_NoArgsToolRejectsAnyKey(t *testing.T) {
	tr := &fakeToolRunner{}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, Tools: tools.NewCatalog()})
	ev := &[]string{}

	_, _, err := loop.runTool(context.Background(), &ModelResponse{Tool: "k8s_read", Args: map[string]any{"namespace": "prod"}}, ev)
	if err == nil || !strings.Contains(err.Error(), "supported: none") {
		t.Fatalf("k8s_read args: err = %v, čakám unknown argument + supported: none", err)
	}
	if tr.calls != 0 {
		t.Fatalf("handler volaný %d×, čakám 0", tr.calls)
	}

	res, _, err := loop.runTool(context.Background(), &ModelResponse{Tool: "k8s_read", Args: map[string]any{}}, ev)
	if err != nil {
		t.Fatalf("valid prázdne args: err = %v", err)
	}
	if !strings.Contains(res, "k8s_read") || tr.calls != 1 {
		t.Fatalf("valid args neprešli do handlera: res=%q calls=%d", res, tr.calls)
	}
}

// TestRunTool_ValidCatalogArgsPass — deklarované kľúče (query/from/limit) idú
// do handlera; neznámy nástroj zostáva ErrToolUnknown (existujúce správanie).
func TestRunTool_ValidCatalogArgsPass(t *testing.T) {
	tr := &fakeToolRunner{}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, Tools: tools.NewCatalog()})

	_, _, err := loop.runTool(context.Background(), &ModelResponse{
		Tool: "loki_query",
		Args: map[string]any{"query": "{app=\"x\"}", "from": "30m", "limit": 10},
	}, &[]string{})
	if err != nil {
		t.Fatalf("valid args: err = %v", err)
	}
	if tr.calls != 1 {
		t.Fatalf("handler calls=%d, čakám 1", tr.calls)
	}

	_, _, err = loop.runTool(context.Background(), &ModelResponse{Tool: "backdoor_tool", Args: map[string]any{}}, &[]string{})
	if !errors.Is(err, ErrToolUnknown) {
		t.Fatalf("neznámy nástroj: err = %v, čakám ErrToolUnknown (nezmenené)", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
