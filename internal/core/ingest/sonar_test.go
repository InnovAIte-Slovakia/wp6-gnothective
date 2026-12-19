package ingest

// requirement: SonarClient.QualityGateStatus testy — verbatim live fixture
// (sonda 2026-10-24), ERROR podmienka, prázdne conditions (explicitné "no
// failing conditions"), 401/403 typed hint na SONAR_TOKEN, malformed JSON,
// transport error a žiadny Authorization header pri prázdnom tokene. Offline
// (httptest), žiadna sieť.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// sonarLiveOKJSON — verbatim live odpoveď (2026-10-24, gate OK).
const sonarLiveOKJSON = `{"projectStatus":{"status":"OK","conditions":[{"status":"OK","metricKey":"new_violations","comparator":"GT","errorThreshold":"0","actualValue":"0"}],"ignoredConditions":false,"period":{"mode":"PREVIOUS_VERSION","parameter":"f3b7255"}},"caycStatus":"compliant"}`

// sonarFailingJSON — gate ERROR: jedna zlyhávajúca + jedna OK podmienka
// (render smie obsahovať len ERROR podmienku).
const sonarFailingJSON = `{"projectStatus":{"status":"ERROR","conditions":[{"status":"OK","metricKey":"new_coverage","comparator":"LT","errorThreshold":"80","actualValue":"91.5"},{"status":"ERROR","metricKey":"new_violations","comparator":"GT","errorThreshold":"0","actualValue":"3"}],"ignoredConditions":false,"period":{"mode":"PREVIOUS_VERSION","parameter":"9c33df7"}},"caycStatus":"compliant"}`

// TestSonarClientQualityGateStatusOK — 200 + live tvar: presná cesta
// (qualitygates, bez podčiarknika), parameter projectKey=gnothective, Bearer
// token; výstup = gate riadok + explicitné "no failing conditions" + perióda.
func TestSonarClientQualityGateStatusOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/qualitygates/project_status" {
			t.Fatalf("path = %q, očakávam /api/qualitygates/project_status", r.URL.Path)
		}
		if got := r.URL.Query().Get("projectKey"); got != SonarProjectKey {
			t.Fatalf("projectKey = %q, očakávam %q", got, SonarProjectKey)
		}
		if r.URL.Query().Has("project") {
			t.Fatalf("parameter 'project' nesmie byť použitý (správny je projectKey)")
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sonar-token-dummy" {
			t.Fatalf("Authorization = %q, očakávam Bearer token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(sonarLiveOKJSON))
	}))
	defer srv.Close()

	out, err := NewSonarClient(srv.URL, "sonar-token-dummy", nil).QualityGateStatus(context.Background())
	if err != nil {
		t.Fatalf("QualityGateStatus: %v", err)
	}
	for _, want := range []string{
		"gate=OK",
		"no failing conditions",
		"period: mode=PREVIOUS_VERSION",
		"parameter=f3b7255",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "condition:") {
		t.Fatalf("výstup nesmie renderovať OK podmienky:\n%s", out)
	}
}

// TestSonarClientQualityGateStatusFailingConditions — gate ERROR: render len
// zlyhávajúcej podmienky (metricKey/comparator/errorThreshold/actualValue).
func TestSonarClientQualityGateStatusFailingConditions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(sonarFailingJSON))
	}))
	defer srv.Close()

	out, err := NewSonarClient(srv.URL, "sonar-token-dummy", nil).QualityGateStatus(context.Background())
	if err != nil {
		t.Fatalf("QualityGateStatus: %v", err)
	}
	if !strings.Contains(out, "gate=ERROR") {
		t.Fatalf("výstup neobsahuje gate=ERROR:\n%s", out)
	}
	want := "condition: metricKey=new_violations | comparator=GT | errorThreshold=0 | actualValue=3"
	if !strings.Contains(out, want) {
		t.Fatalf("výstup neobsahuje zlyhávajúcu podmienku %q:\n%s", want, out)
	}
	if strings.Contains(out, "new_coverage") {
		t.Fatalf("OK podmienka sa nesmie renderovať ako zlyhávajúca:\n%s", out)
	}
	if strings.Contains(out, "no failing conditions") {
		t.Fatalf("s ERROR podmienkou nesmie byť 'no failing conditions':\n%s", out)
	}
}

// TestSonarClientQualityGateStatusEmptyConditions — prázdne conditions pole →
// explicitné "no failing conditions" (AK-4: nikdy ticho prázdny výstup).
func TestSonarClientQualityGateStatusEmptyConditions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"projectStatus":{"status":"OK","conditions":[],"ignoredConditions":false,"period":{"mode":"PREVIOUS_VERSION","parameter":"abc"}},"caycStatus":"compliant"}`))
	}))
	defer srv.Close()

	out, err := NewSonarClient(srv.URL, "sonar-token-dummy", nil).QualityGateStatus(context.Background())
	if err != nil {
		t.Fatalf("QualityGateStatus: %v", err)
	}
	if !strings.Contains(out, "no failing conditions") {
		t.Fatalf("prázdne conditions → očakávam explicitné 'no failing conditions':\n%s", out)
	}
}

// TestSonarClientQualityGateStatusAuthErrors — 401 aj 403 → honest error s
// hintom na SONAR_TOKEN a Bearer-only (basic auth je odmietnutá).
func TestSonarClientQualityGateStatusAuthErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errors":[{"msg":"insufficient privileges"}]}`))
		}))
		_, err := NewSonarClient(srv.URL, "sonar-token-dummy", nil).QualityGateStatus(context.Background())
		srv.Close()
		if err == nil {
			t.Fatalf("HTTP %d → očakávam honest error", status)
		}
		for _, want := range []string{"HTTP " + strconv.Itoa(status), "SONAR_TOKEN", "Bearer-only"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("HTTP %d err = %q, očakávam obsahovať %q", status, err.Error(), want)
			}
		}
	}
}

// TestSonarClientQualityGateStatusMalformedJSON — neparsovateľné telo →
// decode chyba (house wrap).
func TestSonarClientQualityGateStatusMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{not json`))
	}))
	defer srv.Close()

	_, err := NewSonarClient(srv.URL, "sonar-token-dummy", nil).QualityGateStatus(context.Background())
	if err == nil {
		t.Fatal("malformed JSON → očakávam chybu")
	}
	if !strings.Contains(err.Error(), "ingest: sonar quality_gate: decode") {
		t.Fatalf("err = %q, očakávam decode wrap", err.Error())
	}
}

// TestSonarClientQualityGateStatusTransportError — nedostupný server →
// transport chyba s house wrap prefixom (network error passthrough).
func TestSonarClientQualityGateStatusTransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	_, err := NewSonarClient(url, "sonar-token-dummy", nil).QualityGateStatus(context.Background())
	if err == nil {
		t.Fatal("zatvorený server → očakávam transport chybu")
	}
	if !strings.Contains(err.Error(), "ingest: sonar quality_gate: GET") {
		t.Fatalf("err = %q, očakávam wrap transport chyby", err.Error())
	}
}

// TestSonarClientNoTokenHeader — prázdny token → žiadny Authorization header
// (klient ho neposiela; nil-seam klienta drží cmd vrstva).
func TestSonarClientNoTokenHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, očakávam žiadny header pri prázdnom tokene", got)
		}
		_, _ = w.Write([]byte(sonarLiveOKJSON))
	}))
	defer srv.Close()

	if _, err := NewSonarClient(srv.URL, "  ", nil).QualityGateStatus(context.Background()); err != nil {
		t.Fatalf("QualityGateStatus: %v", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
