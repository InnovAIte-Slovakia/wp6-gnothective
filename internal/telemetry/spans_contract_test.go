package telemetry

// Span kontrakt (§2.8 Traces): mená s nízkou kardinalitou a atribúty.
// AK requirement: "span mená low-cardinality (tool.loki_query, llm.call
// investigation.run)" — kontraktový test kryje všetky tri + stráž kardinality.

import (
	"strings"
	"testing"
)

func TestSpanNameConstants(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{SpanInvestigationRun, "investigation.run"},
		{SpanLLMCall, "llm.call"},
		{SpanToolLokiQuery, "tool.loki_query"},
	} {
		if tc.got != tc.want {
			t.Errorf("konštanta mena spanu = %q, kontrakt §2.8 žiada %q", tc.got, tc.want)
		}
		if err := ValidateSpanName(tc.want); err != nil {
			t.Errorf("ValidateSpanName(%q) = %v, kontraktové meno musí prejsť", tc.want, err)
		}
	}
}

func TestValidateSpanNameAccepts(t *testing.T) {
	for _, name := range []string{
		"investigation.run",
		"llm.call",
		"tool.loki_query",
		"tool.k8s_read",
		"ingest.poll_cycle",
		"notify.outbox_drain",
		"POST /api/v1/investigations",
		"GET /api/v1/investigations/{id}",
		"GET /healthz",
	} {
		if err := ValidateSpanName(name); err != nil {
			t.Errorf("ValidateSpanName(%q) = %v", name, err)
		}
	}
}

func TestValidateSpanNameRejects(t *testing.T) {
	long := strings.Repeat("a", maxSpanNameLen+1)
	cases := []struct{ name, why string }{
		{"", "prázdne"},
		{"   ", "len medzery"},
		{long, "nad stropom dĺžky"},
		{`GET /api/v1/x?query=1`, "query string v mene"},
		{`POST /api/v1/a"b`, "úvodzovka (data v mene)"},
		{`Investigation.Run`, "uppercase — nie domain.action"},
		{"run id=42", "medzera + kľúč/hodnota"},
		{"GET /users/123456789", "concrete ID v ceste"},
		{"GET /users/deadbeefcafe1234", "hex ID v ceste"},
		{`tool."loki"`, "literál v menu toolu"},
		{"run\nsecond", "nový riadok"},
	}
	for _, tc := range cases {
		if err := ValidateSpanName(tc.name); err == nil {
			t.Errorf("ValidateSpanName(%q) prešla (%s) — povoliť sa nesmie", tc.name, tc.why)
		}
	}
}

// Raw path je presne tá vysoká kardinalita, ktorú §2.8 zakazuje: menu musí
// padnúť na METHOD, nie na cestu s konkrétnymi hodnotami.
func TestHTTPSpanNameNeverRawPath(t *testing.T) {
	if got := HTTPSpanName("get", ""); got != "GET" {
		t.Errorf("HTTPSpanName bez template = %q, očakávam GET", got)
	}
	if got := HTTPSpanName("GET", "/users/987654321"); got != "GET" {
		t.Errorf("HTTPSpanName s concrete path = %q, očakávam GET (raw path zakázaný)", got)
	}
	if got := HTTPSpanName("POST", "/api/v1/investigations"); got != "POST /api/v1/investigations" {
		t.Errorf("HTTPSpanName s template = %q", got)
	}
}

func TestToolSpanName(t *testing.T) {
	got, err := ToolSpanName("loki_query")
	if err != nil || got != SpanToolLokiQuery {
		t.Fatalf("ToolSpanName(loki_query) = %q, %v", got, err)
	}
	for _, bad := range []string{"", "  ", `loki"query`, "LOKI", "a b", strings.Repeat("x", 70)} {
		if _, err := ToolSpanName(bad); err == nil {
			t.Errorf("ToolSpanName(%q) prešla — kardinalita musí byť bounded", bad)
		}
	}
}

// Init je jediné miesto, kde span mená vznikajú; chybné meno nesmie vytvoriť
// nové vysoko-kardinalitné meno.
func TestStartFallsBackOnInvalidSpanName(t *testing.T) {
	cap := &captureExporter{}
	tel, err := Init(t.Context(), testConfig(),
		WithSpanProcessor(newSimpleProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	_, span := tel.Start(t.Context(), "GET /users/123456789?debug=1")
	span.End()

	names := cap.names()
	if len(names) != 1 || names[0] != invalidSpanName {
		t.Fatalf("mená spanov = %v, očakávam [%s]", names, invalidSpanName)
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
