package main

// Testy pure metric-help pomocníkov (P-1 S2): extrakcia mien
// metrík z PromQL (selektory mimo {} matcherov, kľúčové slová a funkcie
// vylúčené, dedup, cap) a z Prometheus text exposition (HELP/TYPE/dátové
// riadky, dedup, cap). Offline, bez siete.

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

func TestExtractMetricNames(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "holý selektor s porovnaním",
			query: "litellm_deployment_state == 1",
			want:  []string{"litellm_deployment_state"},
		},
		{
			name:  "rate() nad selektorom",
			query: "rate(litellm_deployment_state[5m])",
			want:  []string{"litellm_deployment_state"},
		},
		{
			name:  "sum by (pod) nezberie label",
			query: "sum by (pod) (x)",
			want:  []string{"x"},
		},
		{
			name:  "__name__ matcher nemá meno metriky",
			query: `{__name__="y"}`,
			want:  nil,
		},
		{
			name:  "kľúčové slová a grouping vylúčené",
			query: `sum without (instance, job) (node_load1{instance="a"}) and on(instance) up`,
			want:  []string{"node_load1", "up"},
		},
		{
			name:  "histogram_quantile + nested rate",
			query: `histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket[5m])))`,
			want:  []string{"http_request_duration_seconds_bucket"},
		},
		{
			name:  "dedup v poradí výskytu",
			query: "up + up",
			want:  []string{"up"},
		},
		{
			name:  "reťazec v matcheri nevyrobí meno",
			query: `litellm_deployment_state{litellm_model_name=~"hosted_vllm/mistral-small.*"} == 0`,
			want:  []string{"litellm_deployment_state"},
		},
		{
			name:  "offset je kľúčové slovo",
			query: "up offset 5m",
			want:  []string{"up"},
		},
		{
			name:  "neznáma funkcia (meno nasleduje zátvorku) vylúčená",
			query: "avg_over_time(custom_counter[5m])",
			want:  []string{"custom_counter"},
		},
		{
			name:  "cap 5 mien",
			query: "a1 + a2 + a3 + a4 + a5 + a6 + a7",
			want:  []string{"a1", "a2", "a3", "a4", "a5"},
		},
		{
			name:  "prázdna query",
			query: "",
			want:  nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractMetricNames(tc.query)
			if len(got) != len(tc.want) {
				t.Fatalf("extractMetricNames(%q) = %v, chcel som %v", tc.query, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("extractMetricNames(%q) = %v, chcel som %v", tc.query, got, tc.want)
				}
			}
		})
	}
}

// TestExtractExpositionMetricNames — exposition parser: HELP/TYPE riadky,
// dátové riadky s labelmi aj bez, komentáre a šum ignorované, dedup, cap.
func TestExtractExpositionMetricNames(t *testing.T) {
	t.Run("HELP/TYPE/dátové riadky + dedup", func(t *testing.T) {
		raw := strings.Join([]string{
			"# HELP litellm_deployment_state LLM Deployment Analytics",
			"# TYPE litellm_deployment_state gauge",
			`litellm_deployment_state{litellm_model_name="m1"} 0`,
			`litellm_deployment_state{litellm_model_name="m2"} 1`,
			"litellm_requests_total 42",
			"# arbitrary comment",
			"",
			"<html>šum</html>",
		}, "\n")
		got := extractExpositionMetricNames(raw)
		want := []string{"litellm_deployment_state", "litellm_requests_total"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("names = %v, chcel som %v", got, want)
		}
	})

	t.Run("cap 10", func(t *testing.T) {
		lines := make([]string, 0, 12)
		for _, n := range []string{"m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8", "m9", "m10", "m11", "m12"} {
			lines = append(lines, n+" 1")
		}
		got := extractExpositionMetricNames(strings.Join(lines, "\n"))
		if len(got) != litellmMetricHelpMaxNames {
			t.Fatalf("names = %v, očakávam cap %d", got, litellmMetricHelpMaxNames)
		}
		if got[len(got)-1] != "m10" {
			t.Fatalf("posledné meno = %q, očakávam m10", got[len(got)-1])
		}
	})

	t.Run("prázdny text", func(t *testing.T) {
		if got := extractExpositionMetricNames(""); len(got) != 0 {
			t.Fatalf("names = %v, očakávam prázdny zoznam", got)
		}
	})
}

// TestMetricHelpLines — EXACT formát riadkov + fallback "(unavailable)" pre
// neznámu metriku aj prázdny help; prázdny zoznam mien = žiadna zmena.
func TestMetricHelpLines(t *testing.T) {
	entries := map[string]ingest.MetadataEntry{
		"litellm_deployment_state": {
			Type: "gauge",
			Help: "LLM Deployment Analytics - 0 = healthy,\n 1 = partial outage",
		},
		"empty_help": {Type: "gauge", Help: "   "},
	}
	out := metricHelpLines([]string{"litellm_deployment_state", "unknown_metric", "empty_help"}, entries)
	want := "\nmetric help: litellm_deployment_state: LLM Deployment Analytics - 0 = healthy, 1 = partial outage" +
		"\nmetric help: unknown_metric: (unavailable)" +
		"\nmetric help: empty_help: (unavailable)"
	if out != want {
		t.Fatalf("out = %q\nwant  %q", out, want)
	}
	if got := metricHelpLines(nil, entries); got != "" {
		t.Fatalf("prázdny zoznam mien = %q, očakávam \"\"", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
