package main

// E5 (review finding addendum S4): prázdny loki_query výsledok nesie
// hodnoty labelov VLASTNÉHO selectora (`label help:` blok scoped na kľúče
// selectora) — agent tak vidí reálnu množinu hodnôt labelu (typicky preklep
// v hodnote) a môže selector prepísať namiesto toho, aby nulový výsledok bral
// ako mŕtvy stream. PROM cesta ostáva bez zmeny (metric help). Fake server =
// zdieľaný obsHelpServer z AK-P1 testov (zdroj pravdy = API, nie hardcoded
// zoznamy).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// e5Envelope — citovateľná prázdna obálka (tvar podľa).
type e5Envelope struct {
	Text  string `json:"text"`
	Empty bool   `json:"empty"`
}

// e5ParseEnvelope — výstup musí byť citovateľná prázdna obálka.
func e5ParseEnvelope(t *testing.T, out string) e5Envelope {
	t.Helper()
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("výstup nie je citovateľná prázdna obálka:\n%s", out)
	}
	var env e5Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v\n%s", err, out)
	}
	return env
}

// e5HelpTail — časť textu od posledného `label help:` riadku (bounded pin).
func e5HelpTail(text string) string {
	if i := strings.LastIndex(text, "\n"+labelHelpLinePrefix); i >= 0 {
		return text[i:]
	}
	return ""
}

// e5LokiRun — jeden beh loki_query nad fake serverom (empty režim).
func e5LokiRun(t *testing.T, r *mcpToolsRunner, query string) e5Envelope {
	t.Helper()
	out, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("loki_query(%q): %v", query, err)
	}
	return e5ParseEnvelope(t, out)
}

// TestE5EmptyLokiCarriesSelectorLabelValues — prázdny výsledok na selektore
// {service_name="lite-typo"} nesie REÁLNE hodnoty service_name z API (nie
// cluster-wide zoznam) + sémantiku známeho labelu; blok ≤600 B a deterministický.
func TestE5EmptyLokiCarriesSelectorLabelValues(t *testing.T) {
	s := newObsHelpServer(t)
	s.setEmpty(true)
	r := akP1Runner(s)
	query := `{service_name="lite-typo"}`

	env := e5LokiRun(t, r, query)
	if !strings.Contains(env.Text, citation.AbsenceLokiZeroRowsPrefix+query) {
		t.Fatalf("obálka nemá absence vetu s echo selektora:\n%s", env.Text)
	}
	if !strings.Contains(env.Text, labelHelpLinePrefix+"service_name: ") {
		t.Fatalf("chýba selector-scoped help pre service_name:\n%s", env.Text)
	}
	found := false
	for _, v := range obsHelpLokiValues["service_name"] {
		if strings.Contains(env.Text, v) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("help nemá reálnu hodnotu service_name z API:\n%s", env.Text)
	}
	if !strings.Contains(env.Text, "service that produced the log") {
		t.Fatalf("známy label nemá sémantickú vetu:\n%s", env.Text)
	}
	if strings.Contains(env.Text, labelHelpLinePrefix+"level: ") {
		t.Fatalf("cluster-wide label level nesmie byť v selector-scoped bloku:\n%s", env.Text)
	}
	tail := e5HelpTail(env.Text)
	if tail == "" {
		t.Fatalf("help blok nie je na taili:\n%s", env.Text)
	}
	if len(tail) > obsHelpBlockMaxBytes {
		t.Fatalf("scoped help blok %d B > strop %d B", len(tail), obsHelpBlockMaxBytes)
	}

	firstRaw, err := akP1Runner(s).Run(context.Background(), toolLokiQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("loki_query (1): %v", err)
	}
	secondRaw, err := akP1Runner(s).Run(context.Background(), toolLokiQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("loki_query (2): %v", err)
	}
	if secondRaw != firstRaw {
		t.Fatalf("scoped help nie je deterministický:\n1: %s\n2: %s", firstRaw, secondRaw)
	}
}

// TestE5SelectorScopedRegexAndNegatedMatchers — regex aj negovaný matcher
// zakladajú scoped lookup (kľúč sa berie pre všetky operátory).
func TestE5SelectorScopedRegexAndNegatedMatchers(t *testing.T) {
	s := newObsHelpServer(t)
	s.setEmpty(true)
	r := akP1Runner(s)

	env := e5LokiRun(t, r, `{service_name=~"lite.*", level!="debug"}`)
	for _, want := range []string{labelHelpLinePrefix + "service_name: ", labelHelpLinePrefix + "level: "} {
		if !strings.Contains(env.Text, want) {
			t.Fatalf("scoped help nemá %q:\n%s", want, env.Text)
		}
	}
	if !strings.Contains(env.Text, "api-gateway") || !strings.Contains(env.Text, "debug") {
		t.Fatalf("scoped help nemá reálne hodnoty z API:\n%s", env.Text)
	}
}

// TestE5QueryWithoutSelectorFallsBackToClusterHelp — query bez label matcherov
// padá na pôvodný cluster-wide help (žiadna zmena správania).
func TestE5QueryWithoutSelectorFallsBackToClusterHelp(t *testing.T) {
	s := newObsHelpServer(t)
	s.setEmpty(true)
	r := akP1Runner(s)

	env := e5LokiRun(t, r, "no_selector_query")
	if !strings.Contains(env.Text, labelHelpLinePrefix+"level: ") {
		t.Fatalf("bez selectora chýba cluster-wide label help:\n%s", env.Text)
	}
}

// TestE5SelectorHelpSourceDownSoftFails — down help zdroj: blok sa vynechá,
// beh pokračuje, obálka ostáva citovateľná (soft-fail invariant).
func TestE5SelectorHelpSourceDownSoftFails(t *testing.T) {
	s := newObsHelpServer(t)
	s.setEmpty(true)
	s.setHelpOff(true)
	r := akP1Runner(s)

	env := e5LokiRun(t, r, `{service_name="lite-typo"}`)
	if strings.Contains(env.Text, labelHelpLinePrefix) {
		t.Fatalf("down zdroj nesmie vyprodukovať help blok:\n%s", env.Text)
	}
}

// TestE5SelectorHelpCachedPerSelector — cache je keyed na množinu kľúčov
// selectora: druhý beh toho istého selectora nesmie refetchovať, nový selector
// áno (presne jeden LabelValues fetch pre jeho kľúč).
func TestE5SelectorHelpCachedPerSelector(t *testing.T) {
	s := newObsHelpServer(t)
	s.setEmpty(true)
	r := akP1Runner(s)

	e5LokiRun(t, r, `{service_name="x"}`)
	afterFirst := s.helpSourceHits()
	if afterFirst != 1 {
		t.Fatalf("prvý beh: help source hits=%d, čakám 1 (scoped service_name; cluster-wide sa neťahá)", afterFirst)
	}
	e5LokiRun(t, r, `{service_name="x"}`)
	if got := s.helpSourceHits(); got != afterFirst {
		t.Fatalf("druhý beh refetchoval help zdroj (hits %d → %d)", afterFirst, got)
	}
	e5LokiRun(t, r, `{app="frontend"}`)
	if got := s.helpSourceHits(); got != afterFirst+1 {
		t.Fatalf("nový selector nemal presne jeden fetch (hits %d → %d)", afterFirst, got)
	}
}

// TestE5PromEmptyPathUnchanged — PROM regresný pin: prázdny prom_query nesie
// pôvodnú envelope formu a NIKDY `label help:` (selector-scoped help je
// loki-only; prom help zostáva `metric help:`).
func TestE5PromEmptyPathUnchanged(t *testing.T) {
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
		case "/api/v1/metadata":
			_, _ = w.Write([]byte(`{"status":"success","data":{"up":[{"type":"gauge","help":"1 if the target is up","unit":""}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(promSrv.Close)

	r := &mcpToolsRunner{
		bridge: nilBridge(), investigationID: "inv-e5-prom",
		promObs: ingest.NewPromQueryClient(promSrv.URL, nil),
	}
	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up"})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	if strings.Contains(out, labelHelpLinePrefix) {
		t.Fatalf("prom cesta nesmie mať label help:\n%s", out)
	}
	// STAGE C: prázdna prom forma spúšťa default-on merané
	// porovnanie (6h) → meraný tail hint NAMIESTO nudge riadku; metric help
	// ostáva pred ním (rovnaké poradie ako explicitný baseline opt-in od #269).
	var env citableEmptyPayload
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v", err)
	}
	if !strings.HasPrefix(env.Text, "0 series for up\n") {
		t.Fatalf("text obálky = %q, čakám prefix \"0 series for up\"", env.Text)
	}
	if !strings.Contains(env.Text, "\nmetric help: up: 1 if the target is up") {
		t.Fatalf("text obálky nemá metric help riadok: %q", env.Text)
	}
	if !strings.Contains(env.Text, citation.HintLinePrefix+"baseline no samples ") {
		t.Fatalf("chýba meraný tail hint auto-porovnania: %q", env.Text)
	}
	if strings.Contains(out, baselineNudgeLinePin) {
		t.Fatalf("nudge sa nesmie skladať pri auto-porovnaní:\n%s", out)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("prom prázdna forma nie je citovateľná:\n%s", out)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: TestE5PromEmptyPathUnchanged — prázdna prom forma nesie meraný tail hint auto-porovnania namiesto nudge; metric help ostáva pred ním)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
