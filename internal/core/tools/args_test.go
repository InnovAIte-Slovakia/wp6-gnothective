package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// ---  (review finding D1): argument kontrakt -----------------------------

// TestValidateArgs_UnknownArgumentRejected — hard error pre kľúč, ktorý nástroj
// nepozná; text menuje argument, nástroj aj podporované kľúče. Pokrýva vzorku
// nástrojov z každej rodiny (obs, integration, core).
func TestValidateArgs_UnknownArgumentRejected(t *testing.T) {
	r := NewCatalog()
	cases := []struct {
		tool, bad, supported string
	}{
		{"litellm_api", "action", "supported: resource, api_base, model, limit"},
		{"loki_query", "foo", "supported: query, from, to, limit, baseline"},
		{"prom_query", "zone", "supported: query, from, to, limit, filter, baseline"},
		{"dns_resolve", "ip", "supported: hostname"},
		{"get_evidence", "id", "supported: evidence_id"},
	}
	for _, tc := range cases {
		s, ok := r.Lookup(tc.tool)
		if !ok {
			t.Fatalf("%s: nie je v katalógu", tc.tool)
		}
		err := ValidateArgs(s, map[string]any{tc.bad: "x"})
		if err == nil {
			t.Fatalf("%s: unknown arg %q prešiel (čakám hard error)", tc.tool, tc.bad)
		}
		for _, want := range []string{`unknown argument "` + tc.bad + `"`, "for " + tc.tool, tc.supported} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error %q neobsahuje %q", tc.tool, err.Error(), want)
			}
		}
	}
}

// TestValidateArgs_ValidArgsPass — deklarované kľúče (aj nil/empty args) prejdú;
// required/enum enforcement NIE je tu (ostáva v handleroch).
func TestValidateArgs_ValidArgsPass(t *testing.T) {
	r := NewCatalog()
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"loki_query", map[string]any{"query": "{app=\"x\"}", "from": "30m", "to": "now", "limit": 10}},
		{"litellm_api", map[string]any{"resource": "model_info", "limit": 5}},
		{"litellm_api", map[string]any{"resource": "deployment_health", "api_base": "https://a.example/v1", "model": "glm-5.3-flash"}},
		{"dns_resolve", map[string]any{"hostname": "example.com"}},
		{"get_evidence", map[string]any{"evidence_id": "ev-1"}},
		{"k8s_read", nil},
		{"k8s_read", map[string]any{}},
	}
	for _, tc := range cases {
		s, ok := r.Lookup(tc.tool)
		if !ok {
			t.Fatalf("%s: nie je v katalógu", tc.tool)
		}
		if err := ValidateArgs(s, tc.args); err != nil {
			t.Fatalf("%s: valid args %v → %v", tc.tool, tc.args, err)
		}
	}
}

// TestValidateArgs_NoArgumentsTool — nástroj bez argumentov odmietne hocijaký
// kľúč a error to povie explicitne ("supported: none").
func TestValidateArgs_NoArgumentsTool(t *testing.T) {
	for _, tool := range []string{"k8s_read", "loki_label_names"} {
		s, ok := NewCatalog().Lookup(tool)
		if !ok {
			t.Fatalf("%s: nie je v katalógu", tool)
		}
		err := ValidateArgs(s, map[string]any{"namespace": "prod"})
		if err == nil || !strings.Contains(err.Error(), "supported: none") {
			t.Fatalf("%s args: err = %v, čakám unknown argument + supported: none", tool, err)
		}
	}
}

// TestValidateArgs_DeterministicFirstUnknown — viac neznámych kľúčov → error
// menuje prvý v lexikografickom poradí (map iterácia nesmie spôsobiť flaky text).
func TestValidateArgs_DeterministicFirstUnknown(t *testing.T) {
	s, _ := NewCatalog().Lookup("loki_query")
	err := ValidateArgs(s, map[string]any{"zeta": 1, "alpha": 2, "mid": 3})
	if err == nil {
		t.Fatal("čakám chybu pre neznáme kľúče")
	}
	if !strings.Contains(err.Error(), `unknown argument "alpha"`) {
		t.Fatalf("error %q nemá deterministicky prvý kľúč (alpha)", err.Error())
	}
}

// TestSpec_InputSchema — OpenAI function-calling style schéma: type object,
// properties s typmi (int→integer), required v poradí deklarácie.
func TestSpec_InputSchema(t *testing.T) {
	s, ok := NewCatalog().Lookup("loki_query")
	if !ok {
		t.Fatal("loki_query: nie je v katalógu")
	}
	got, err := json.Marshal(s.InputSchema())
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	const want = `{"properties":{"baseline":{"type":"string"},"from":{"type":"string"},"limit":{"maximum":500,"minimum":1,"type":"integer"},"query":{"type":"string"},"to":{"type":"string"}},"required":["query"],"type":"object"}`
	if string(got) != want {
		t.Fatalf("InputSchema:\ngot:  %s\nwant: %s", got, want)
	}
}

// TestSpec_InputSchema_Enum — enum hodnoty sa prenesú do schémy (action).
func TestSpec_InputSchema_Enum(t *testing.T) {
	s, _ := NewCatalog().Lookup("litellm_api")
	got, err := json.Marshal(s.InputSchema())
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	if !strings.Contains(string(got), `"enum":["metrics","logs","model_info","health","deployment_health"]`) {
		t.Fatalf("schema nemá enum action: %s", got)
	}
}

// TestManifest_ArgsContract — každý tool-riadok nesie kompaktný args kontrakt
// (žiadny holý "JSON object"); nástroje bez argumentov majú "args: none";
// počet "- name:" riadkov (filterManifestToHandled kompatibilita) ostáva 23.
func TestManifest_ArgsContract(t *testing.T) {
	m := NewCatalog().Manifest()
	if strings.Contains(m, "args: JSON object") {
		t.Fatalf("Manifest stále obsahuje holý args marker:\n%s", m)
	}
	lines := 0
	for _, line := range strings.Split(m, "\n") {
		name, ok := manifestLineName(line)
		if !ok {
			continue
		}
		lines++
		if !strings.Contains(line, " | args: ") {
			t.Fatalf("%s: riadok bez args kontraktu: %q", name, line)
		}
	}
	if lines != 26 {
		t.Fatalf("Manifest má %d tool-riadkov, čakám 26", lines)
	}
	for _, want := range []string{
		"args: query(string,req), from(string), to(string), limit(int 1..500), filter(string), baseline(string)",
		"resource(enum: metrics|logs|model_info|health|deployment_health,req), api_base(string), model(string), limit(int 1..500)",
		"- k8s_read: K8s API | args: none",
		"- loki_label_names: Loki label names | args: none",
		"- list_problems: problem store | args: none",
		"tags(bool)",
	} {
		if !strings.Contains(m, want) {
			t.Fatalf("Manifest neobsahuje %q:\n%s", want, m)
		}
	}
}

// TestCatalog_LiteLLMResourceContract — D2: litellm_api deklaruje
// REQUIRED resource enum {metrics,logs,model_info,health} + limit; starý action
// kľúč je unknown (hard error cez ValidateArgs). requirement: enum rozšírený
// o deployment_health a args o voliteľné filtre api_base/model.
func TestCatalog_LiteLLMResourceContract(t *testing.T) {
	s, ok := NewCatalog().Lookup("litellm_api")
	if !ok {
		t.Fatal("litellm_api: nie je v katalógu")
	}
	if len(s.Args) != 4 || s.Args[0].Name != "resource" || !s.Args[0].Required {
		t.Fatalf("Args = %+v, čakám [resource(req), api_base, model, limit]", s.Args)
	}
	if s.Args[1].Name != "api_base" || s.Args[2].Name != "model" || s.Args[1].Required || s.Args[2].Required {
		t.Fatalf("Args = %+v, čakám voliteľné api_base/model filtre", s.Args)
	}
	const wantEnum = "metrics|logs|model_info|health|deployment_health"
	if got := strings.Join(s.Args[0].Enum, "|"); got != wantEnum {
		t.Fatalf("resource enum = %q, čakám %q", got, wantEnum)
	}
	if err := ValidateArgs(s, map[string]any{"resource": "logs"}); err != nil {
		t.Fatalf("resource=logs: %v", err)
	}
	const wantSupported = "supported: resource, api_base, model, limit"
	err := ValidateArgs(s, map[string]any{"action": "models"})
	if err == nil || !strings.Contains(err.Error(), `unknown argument "action"`) || !strings.Contains(err.Error(), wantSupported) {
		t.Fatalf("starý action arg: err = %v, čakám unknown argument + %s", err, wantSupported)
	}
}

// TestCatalog_PromQueryFilterContract — D5: prom_query deklaruje
// voliteľný filter(string) za limit; filter je akceptovaný a error text pre
// neznámy kľúč ho menuje medzi podporovanými.
func TestCatalog_PromQueryFilterContract(t *testing.T) {
	s, ok := NewCatalog().Lookup("prom_query")
	if !ok {
		t.Fatal("prom_query: nie je v katalógu")
	}
	last := s.Args[len(s.Args)-1]
	if last.Name != "baseline" || last.Required || last.Type != ArgString {
		t.Fatalf("posledný Arg = %+v, čakám voliteľný baseline(string)", last)
	}
	filter := s.Args[len(s.Args)-2]
	if filter.Name != "filter" || filter.Required || filter.Type != ArgString {
		t.Fatalf("predposledný Arg = %+v, čakám voliteľný filter(string)", filter)
	}
	if err := ValidateArgs(s, map[string]any{"query": "up", "filter": "job=api", "baseline": "1h"}); err != nil {
		t.Fatalf("query+filter+baseline: %v", err)
	}
	err := ValidateArgs(s, map[string]any{"query": "up", "bogus": 1})
	if err == nil || !strings.Contains(err.Error(), "supported: query, from, to, limit, filter, baseline") {
		t.Fatalf("err = %v, čakám supported: query, from, to, limit, filter, baseline", err)
	}
}

// TestCatalog_EveryToolDeclaresArgs — komplet guard: KAŽDÝ katalógový nástroj
// deklaruje Args (non-nil; prázdny slice = explicitne bez argumentov). Bez
// tohto by nový nástroj mohol ticho vypadnúť z enforcementu.
func TestCatalog_EveryToolDeclaresArgs(t *testing.T) {
	r := NewCatalog()
	for _, name := range r.NameList() {
		s, _ := r.Lookup(name)
		if s.Args == nil {
			t.Fatalf("%s: Args je nil — argument kontrakt nie je deklarovaný", name)
		}
	}
}

// manifestLineName — lokálna kópia klasifikácie "- <name>: ..." (agentloop má
// manifestToolLineName; tools balík drží test nezávislý od agentloop).
func manifestLineName(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "- ")
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, ":")
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
