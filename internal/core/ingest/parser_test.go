// Testy parseru + L1 routingu + fingerprintu nad SYNTHETICKÝMI fixtúrami
// odvodenými z reálnej Orbit schémy (jeden JSON objekt = jedna log line;
// syntetické trace/span ID a neutrálne mená podov — escrow review 137-3).
// Štandard projektu: real-world verification > theoretical.
package ingest

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// loadFixture — načíta riadok fixtúry (jedna log line = jeden JSON súbor).
func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../../testdata/" + name)
	if err != nil {
		t.Skipf("fixture %s missing: %v", name, err)
	}
	return string(b)
}

func TestParseRealLokiAppLogs(t *testing.T) {
	line := loadFixture(t, "synthetic_loki_app_logs.json")
	pr, err := ParseOrbitLine(line)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ev := pr.Event
	if ev.Flow != "loki_app_logs" {
		t.Errorf("Flow = %q, want loki_app_logs", ev.Flow)
	}
	if ev.FlowType == "" {
		t.Errorf("FlowType empty")
	}
	if len(ev.Findings) == 0 {
		t.Fatalf("findings empty — real anomaly event has findings")
	}
	for i, f := range ev.Findings {
		if f.Severity == "" || f.Evidence == "" {
			t.Errorf("finding %d incomplete: %+v", i, f)
		}
	}
	if ev.Timestamp.IsZero() {
		t.Errorf("timestamp zero")
	}
	if pr.Truncated {
		t.Errorf("should not be truncated")
	}
	// raw preservation (retencia / audit)
	if len(ev.Raw) == 0 {
		t.Errorf("raw lost")
	}
}

func TestParseRealRegexErrorScanner(t *testing.T) {
	line := loadFixture(t, "synthetic_regex_error_scanner.json")
	pr, err := ParseOrbitLine(line)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if pr.Event.Flow != "regex_error_scanner" {
		t.Errorf("Flow = %q, want regex_error_scanner", pr.Event.Flow)
	}
	if len(pr.Event.Findings) != 3 {
		t.Errorf("findings = %d, want 3 (real fixture)", len(pr.Event.Findings))
	}
}

func TestParseRealTestFlow(t *testing.T) {
	line := loadFixture(t, "synthetic_test_flow.json")
	pr, err := ParseOrbitLine(line)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// tempo-sydafa-generator-test-JS → TEST (blacklist kanál)
	if pr.Event.FlowType != "TEST" {
		t.Errorf("FlowType = %q, want TEST (sydafa-generator-test)", pr.Event.FlowType)
	}
}

func TestParseTruncatedSalvage(t *testing.T) {
	// simulovaný truncated node_health riadok (reálny prípad: 256 KB dump,
	// JSONParserErr v Loki — pattern overený 09-02)
	truncated := `{"timestamp":"2026-09-02T16:01:18.045813112Z","level":"error","logger":"orbit.flows.prometheus_node_health","message":"Anomalies found in health check for flow 'prometheus_node_health'","traceId":"abc123","context":{"flow":"prometheus_node_health","flow_type":"CONDITION","status":"anomalies_found","metric_snapshot":{"cpu":"` +
		string(make([]byte, 300000))
	pr, err := ParseOrbitLine(truncated)
	if err != nil {
		t.Fatalf("salvage must not error: %v", err)
	}
	if !pr.Truncated {
		t.Fatalf("Truncated flag not set")
	}
	if pr.Event.Flow != "prometheus_node_health" {
		t.Errorf("salvage Flow = %q, want prometheus_node_health", pr.Event.Flow)
	}
	if pr.Event.FlowType != "CONDITION" {
		t.Errorf("salvage FlowType = %q, want CONDITION", pr.Event.FlowType)
	}
	if pr.Event.Timestamp.IsZero() {
		t.Errorf("salvage lost timestamp")
	}
}

func TestParseEmptyLine(t *testing.T) {
	if _, err := ParseOrbitLine(""); err == nil {
		t.Fatal("empty line must error (explicit, not silent)")
	}
	if _, err := ParseOrbitLine("   "); err == nil {
		t.Fatal("whitespace line must error")
	}
}

func TestLokiEnvelopeShape(t *testing.T) {
	// reálny tvar Loki query_range odpovede (overený 09-02)
	env := `{"status":"success","data":{"result":[{"stream":{"service_name":"orbit-agent"},"values":[["1725290478900000000","{\"timestamp\":\"2026-09-02T16:01:18Z\",\"logger\":\"orbit.flows.loki_app_logs\",\"context\":{\"flow\":\"loki_app_logs\",\"findings\":[]}}"]]}]}}`
	pr, err := ParseOrbitLine(extractLine(t, env))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if pr.Event.Flow != "loki_app_logs" {
		t.Errorf("Flow = %q", pr.Event.Flow)
	}
}

func extractLine(t *testing.T, envJSON string) string {
	t.Helper()
	var env struct {
		Data struct {
			Result []struct {
				Values [][2]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
		t.Fatal(err)
	}
	return env.Data.Result[0].Values[0][1]
}

func TestFormatQueryRange(t *testing.T) {
	u := FormatQueryRange("https://loki.example.com/", LokiQuery(),
		mustTime(t, "2026-09-02T00:00:00Z"), mustTime(t, "2026-09-02T04:00:00Z"), 5000)
	for _, want := range []string{
		"https://loki.example.com/loki/api/v1/query_range",
		"service_name%3D%22orbit-agent%22",
		"limit=5000",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("URL missing %q: %s", want, u)
		}
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	x, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
