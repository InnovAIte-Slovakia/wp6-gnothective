package main

// investigate_callsbudget_parity_test.go — review finding D1 paritný test na
// RESOLVED hodnote: GNOT_BUDGET_CALLS=60 musí dať 60 krokov vo VŠETKÝCH troch
// stropoch, ktoré applyCallsBudgetOverride nastavuje (shared ToolCallTotal +
// per-agent LeadMaxSteps + slučkový TurnCap). Cyklus 6 (cc2144fe) zastal po
// 50 krokoch pri deklarovanom budgete 60 práve preto, že override sýtil len
// ToolCallTotal — test pinuje ten rozdiel.

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// TestApplyCallsBudgetOverrideParity — resolved hodnota z env (tá istá cesta
// ako buildInvestigateExecutor: ResolveToolCallTotal → callsBudget) musí
// skončiť v troch stropoch naraz.
func TestApplyCallsBudgetOverrideParity(t *testing.T) {
	t.Setenv(investigate.EnvBudgetCalls, "60")

	var cfg agentloop.Config
	applyCallsBudgetOverride(&cfg, investigate.ResolveToolCallTotal())

	if got := cfg.LimitsOverride.ToolCallTotal; got != 60 {
		t.Fatalf("LimitsOverride.ToolCallTotal = %d, čakám 60", got)
	}
	if got := cfg.LimitsOverride.LeadMaxSteps; got != 60 {
		t.Fatalf("LimitsOverride.LeadMaxSteps = %d, čakám 60 (per-agent guard musí ísť s budgetom)", got)
	}
	if got := cfg.TurnCap; got != 60 {
		t.Fatalf("TurnCap = %d, čakám 60 (slučkový strop musí ísť s budgetom)", got)
	}
}

// TestApplyCallsBudgetOverrideDefaultNoop — default (50) nesmie meniť Config:
// LimitsOverride ostáva zero (applyDefaults → DefaultBudgetLimits) a TurnCap 0
// → defaultLeadSteps. Behavior-preserving guard pre beh bez override.
func TestApplyCallsBudgetOverrideDefaultNoop(t *testing.T) {
	t.Setenv(investigate.EnvBudgetCalls, "") // prázdna → fail-safe default 50

	var cfg agentloop.Config
	applyCallsBudgetOverride(&cfg, investigate.ResolveToolCallTotal())

	if cfg.LimitsOverride != (investigate.BudgetLimits{}) {
		t.Fatalf("LimitsOverride = %+v, čakám zero (default 50 = žiadny override)", cfg.LimitsOverride)
	}
	if cfg.TurnCap != 0 {
		t.Fatalf("TurnCap = %d, čakám 0 (applyDefaults → defaultLeadSteps)", cfg.TurnCap)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
