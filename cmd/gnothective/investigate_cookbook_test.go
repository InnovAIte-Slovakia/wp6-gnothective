// Testy review finding — cookbook v manifeste + discovery-first politika na
// REÁLNOM Run seam-e (prvá user správa, dsExecutor wiring): cookbook sa
// renderuje len pre handled nástroje (env-gated zabbix_api bez klienta nemá
// ani tool-riadok, ani cookbook), discovery-first 3 riadky sú v prvej správe a
// prvá user správa má strop 8 KB (dovtedy bol capovaný len system prompt).
package main

import (
	"strings"
	"testing"
)

// TestCookbook_RunGatingAndFirstMessageBudget (review finding): Run →
// zachytená prvá user správa nesie cookbook handled nástrojov, NIE cookbook
// env-gated nástroja bez klienta; obsahuje discovery-first politiku; ≤ 8192 B.
func TestCookbook_RunGatingAndFirstMessageBudget(t *testing.T) {
	llm := &dsCaptureLLM{resp: []string{dsFinalReport}}
	exec := dsExecutor(t, llm)

	out := exec.Run(t.Context(), dsInput())
	if out.Err != nil {
		t.Fatalf("Run Err=%v, čakal nil", out.Err)
	}
	first := dsFirstUser(t, llm)

	// 1) cookbook handled nástrojov (loki/prom/litellm sú runner-served tento beh).
	for _, want := range []string{
		`use {service_name="litellm"} |= "error"`,
		`avoid {app="litellm"}`,
		"use litellm_deployment_failure_responses_total",
		`use {"resource":"health"}`,
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje cookbook %q:\n%s", want, first)
		}
	}

	// 2) env-gated zabbix_api bez nakonfigurovaného klienta → ani tool-riadok,
	//    ani cookbook (inak by cookbook odporúčal nástroj z UNAVAILABLE TOOLS).
	if strings.Contains(first, "- zabbix_api:") {
		t.Fatalf("zabbix_api inzerovaný bez klienta:\n%s", first)
	}
	if strings.Contains(first, "problem.get") {
		t.Fatalf("zabbix_api cookbook sa objavil bez klienta:\n%s", first)
	}

	// 3) discovery-first politika (3 riadky) je súčasťou prvej user správy.
	for _, line := range []string{
		"discovery first: before filtering, confirm the label/metric/host exists for THIS entity",
		"never invent domains: instance is host:port, not an IP range; metric names carry _total/_responses suffix",
		"zero series is a failure of the selector, not absence of the thing — fix the selector or say so",
	} {
		if !strings.Contains(first, line) {
			t.Fatalf("prvá user správa neobsahuje discovery-first riadok %q:\n%s", line, first)
		}
	}

	// 4) cap prvej user správy (predtým capovaný len BuildSystemPrompt).
	t.Logf("first user message bytes=%d", len(first))
	if len(first) > 8192 {
		t.Fatalf("prvá user správa %d B > 8192 B", len(first))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
