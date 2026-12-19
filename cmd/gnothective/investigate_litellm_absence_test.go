package main

// review finding (AK-1/AK-2) — cmd vrstva: prázdne hlášky litellm klienta
// sa na ceste ZÁZNAMU DÔKAZU balia do kanonickej citovateľnej prázdnej obálky
// (citableEmptyEnvelope), takže jsonbSafeEvidence ich zachová verbatim
// (IsCitableEmpty passthrough) a citation gate ich vidí ako absence_backing.
// Klientske API render cesty ostávajú plain text — obálka vzniká až v dispatch
// handleri. Reálny litellm obsah (metrics dump, log riadky, deployment health
// riadky) sa neobalí (AK-2). Testy merajú obe vrstvy: dispatch (envelope)
// aj absence mapu eliminationAbsence (eliminationAbsenceIDs).

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// litellmAbsenceServer — stub litellm proxy s PRÁZDNYMI odpoveďami: logs = [],
// /metrics/ = len komentár (žiadne vzorky). deployment_health preto vracia
// cold notice bez filtra a no-match s filtrom.
func litellmAbsenceServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/spend/logs/v2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case "/metrics/":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("# HELP litellm_deployment_state deployment state\n"))
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("# HELP litellm_requests_total total\n"))
		default:
			t.Fatalf("neočakávaná litellm cesta %q", r.URL.Path)
		}
	}))
}

// TestRunLiteLLMEmptyNoticesEnvelopedAtRecordPath — AK-1: tri prázdne hlášky
// (logs no-data, deployment_health cold, deployment_health no-match + filter
// suffix) vracajú citovateľnú prázdnu obálku a jsonbSafeEvidence (jediný
// write choke point) ju zachová verbatim — absencia sa tak dostane do gate
// ako absence_backing, nie ako verbatim protidôkaz.
func TestRunLiteLLMEmptyNoticesEnvelopedAtRecordPath(t *testing.T) {
	srv := litellmAbsenceServer(t)
	defer srv.Close()
	r := litellmRunnerFor(srv)

	cases := []struct {
		name string
		args map[string]any
		text string
	}{
		{"logs", map[string]any{"resource": "logs"}, citation.AbsenceLiteLLMLogsEmpty},
		{"deployment_health cold", map[string]any{"resource": litellmResourceDeploymentHealth}, citation.AbsenceLiteLLMDeploymentCold},
		{"deployment_health no-match", map[string]any{
			"resource": litellmResourceDeploymentHealth,
			"api_base": "https://nope.example/v1",
		}, citation.AbsenceLiteLLMDeploymentNoMatch + " (api_base=https://nope.example/v1)"},
	}
	for _, tc := range cases {
		out, err := r.Run(context.Background(), toolLiteLLMApi, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !citation.IsCitableEmpty([]byte(out)) {
			t.Fatalf("%s: %q nie je citovateľná prázdna obálka (AK-1: prázdna hláška musí ísť cez empty envelope)", tc.name, out)
		}
		if !strings.Contains(out, tc.text) {
			t.Fatalf("%s: obálka %q neobsahuje očakávaný text %q", tc.name, out, tc.text)
		}
		stored, serr := jsonbSafeEvidence([]byte(out))
		if serr != nil {
			t.Fatalf("%s: jsonbSafeEvidence: %v", tc.name, serr)
		}
		if string(stored) != out {
			t.Fatalf("%s: jsonbSafeEvidence prepísal obálku: %q != %q", tc.name, stored, out)
		}
	}
}

// litellmRealContentServer — stub litellm proxy s REÁLNYMI dátami: jeden
// spend log riadok, dve deployment vzorky (success counter + state gauge).
func litellmRealContentServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/spend/logs/v2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"request_id":"req-A","model":"glm-5.3-flash","spend":0.5,"total_tokens":10,"startTime":"2026-10-19T04:00:00Z"}]`))
		case "/metrics/":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("litellm_deployment_success_responses_total{api_base=\"https://a.example/v1\",litellm_model_name=\"glm-5.3-flash\",pid=\"compacted\"} 3\n" +
				"litellm_deployment_state{api_base=\"https://a.example/v1\",litellm_model_name=\"glm-5.3-flash\",pid=\"compacted\"} 1\n"))
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("litellm_requests_total 42\n"))
		default:
			t.Fatalf("neočakávaná litellm cesta %q", r.URL.Path)
		}
	}))
}

// TestRunLiteLLMRealContentNotEnveloped — AK-2: reálny litellm obsah (log
// riadok, deployment health riadky, metrics dump) sa NEobalí a ostáva
// platným dôkazom (obsahová kontrola, nie len klasifikátor).
func TestRunLiteLLMRealContentNotEnveloped(t *testing.T) {
	srv := litellmRealContentServer(t)
	defer srv.Close()
	r := litellmRunnerFor(srv)

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"logs", map[string]any{"resource": "logs"}, "req-A"},
		{"deployment_health", map[string]any{"resource": litellmResourceDeploymentHealth}, "success=3"},
		{"metrics", map[string]any{"resource": "metrics"}, "litellm_requests_total"},
	}
	for _, tc := range cases {
		out, err := r.Run(context.Background(), toolLiteLLMApi, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if citation.IsCitableEmpty([]byte(out)) {
			t.Fatalf("%s: %q je citovateľná prázdna obálka, čakám reálny obsah (AK-2)", tc.name, out)
		}
		if citation.IsAbsenceLike(out) {
			t.Fatalf("%s: %q je absence-like, čakám reálny obsah (AK-2)", tc.name, out)
		}
		if !strings.Contains(out, tc.want) {
			t.Fatalf("%s: výstup %q neobsahuje %q", tc.name, out, tc.want)
		}
	}
}

// TestAbsenceProducerFormsEnvelopeParity — AK-3 parita producenta a registra
// na cmd vrstve: každý tvar, ktorý cmd skladá (konštanty citation + lokálne
// buildery lokiEmptyText / promAbsenceCitableForm / obsEmptyCitableFormWithHelp),
// musí byť plain forme absence-like a v obálke citovateľná prázdna — inak by
// nový producentský tvar ticho vypadol z registra.
func TestAbsenceProducerFormsEnvelopeParity(t *testing.T) {
	plain := []string{
		lokiEmptyText("q", nil),
		lokiEmptyText("q", map[string]any{"from": "1h"}),
		citation.AbsencePromZeroSeriesPrefix + "q",
		citation.AbsenceTempoZeroSpansPrefix + "trace-1",
		fmt.Sprintf(citation.AbsenceTempoTagNoValuesFmt, "service.name"),
		citation.AbsenceTempoTagBare,
		citation.AbsenceOrbitEmptyRunHistoryPrefix + "node-health",
		fmt.Sprintf(citation.AbsenceLokiLabelNoValuesFmt, "cluster"),
		citation.AbsenceLokiLabelNamesEmpty,
		fmt.Sprintf(citation.AbsencePromNoMatchFmt, "up", 12, `up{job="a"}`),
		citation.AbsenceLiteLLMLogsEmpty,
		citation.AbsenceLiteLLMDeploymentNoMatch + " (model=glm-5.3-flash)",
		citation.AbsenceLiteLLMDeploymentCold,
	}
	for _, text := range plain {
		if !citation.IsAbsenceLike(text) {
			t.Errorf("producent tvar %q: IsAbsenceLike=false, očakávam true (AK-3: tvar musí byť v registri)", text)
		}
		env := citableEmptyEnvelope(text)
		if !citation.IsCitableEmpty([]byte(env)) {
			t.Errorf("producent tvar %q: obálka %q nie je IsCitableEmpty", text, env)
		}
		if citation.IsAbsenceLike(env) {
			t.Errorf("producent tvar %q: obálka sa klasifikuje aj ako unflagged absence (flag a bez-flag tvary musia byť disjunktné)", text)
		}
	}
	for _, env := range []string{
		promAbsenceCitableForm("up", 3, `up{job="a"}`),
		obsEmptyCitableFormWithHelp(toolLokiQuery, `{app="x"}`, nil, ""),
		obsEmptyCitableFormWithHelp(toolPromQuery, "up", nil, ""),
	} {
		if !citation.IsCitableEmpty([]byte(env)) {
			t.Errorf("builder obálka %q nie je IsCitableEmpty", env)
		}
	}
}

// TestEliminationAbsenceIDsLiteLLM — AK-1 vrstva 2 (absence mapa survivor
// repairu): záznamy litellm prázdnych hlášok — flagované (nová write cesta) aj
// neflagované (obídenie choke pointu) — sú absence, reálny litellm health
// riadok absencia NIE je.
func TestEliminationAbsenceIDsLiteLLM(t *testing.T) {
	flaggedLogs := liteLLMAbsenceEnvelope(citation.AbsenceLiteLLMLogsEmpty)
	flaggedCold := liteLLMAbsenceEnvelope(citation.AbsenceLiteLLMDeploymentCold)
	unflaggedNoMatch := `{"text":"no deployments match (model=glm-5.3-flash)"}`
	realHealth := `{"text":"glm-5.3-flash | api_base=https://a.example/v1 | state=1 | success=3 | failure=0 | cooled_down=0"}`

	ids := map[string]string{
		"logs":     store.NewID().String(),
		"cold":     store.NewID().String(),
		"no-match": store.NewID().String(),
		"real":     store.NewID().String(),
	}
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, ids["logs"]), RawResult: []byte(flaggedLogs)},
		{ID: mustUUID(t, ids["cold"]), RawResult: []byte(flaggedCold)},
		{ID: mustUUID(t, ids["no-match"]), RawResult: []byte(unflaggedNoMatch)},
		{ID: mustUUID(t, ids["real"]), RawResult: []byte(realHealth)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera

	hypotheses := []agentloop.Hypothesis{{
		ID:           "H-elim",
		Status:       "eliminated",
		EliminatedBy: []string{ids["logs"], ids["cold"], ids["no-match"], ids["real"]},
	}}
	absence, ok := sink.eliminationAbsenceIDs(context.Background(), store.NewID().String(), hypotheses)
	if !ok {
		t.Fatal("eliminationAbsenceIDs: ok=false, čakám true (store dostupný)")
	}
	for _, key := range []string{"logs", "cold", "no-match"} {
		if _, present := absence[ids[key]]; !present {
			t.Errorf("%s (%s): chýba v absence mape — litellm prázdna hláška musí byť absencia (AK-1)", key, ids[key])
		}
	}
	if _, present := absence[ids["real"]]; present {
		t.Errorf("real (%s): je v absence mape, čakám false (AK-2: reálny litellm obsah je protidôkaz)", ids["real"])
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
