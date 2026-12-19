// review finding (#218 nález 4/AK-4) — per-run fallback collector + Run outcome wiring.
// Kolektor je jediný perzistentný zdroj investigation.fallback_used: testy
// overujú explicitné `[]` pri nule fallbackov, thread-safe akumuláciu
// (sub-agenti môžu prepínať súbežne), tvar {agent_role,from,to,reason,ts} a to,
// že Executor.Run snapshot naozaj pripne do ExecutionOutcome (Manager ho potom
// perzistuje prechodovým Update-om).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

func TestFallbackCollectorEmptyIsJSONArray(t *testing.T) {
	if got := string(newFallbackCollector().usedJSON()); got != "[]" {
		t.Fatalf("prázdny collector = %q, čakám [] (nikdy {})", got)
	}
	var nilCollector *fallbackCollector
	if got := string(nilCollector.usedJSON()); got != "[]" {
		t.Fatalf("nil collector = %q, čakám []", got)
	}
}

func TestFallbackCollectorConcurrent(t *testing.T) {
	const (
		workers = 16
		perW    = 25
	)
	c := newFallbackCollector()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perW; i++ {
				c.record("search", "m1", "m2", "timeout")
			}
		}(w)
	}
	wg.Wait()

	var events []fallbackEvent
	if err := json.Unmarshal(c.usedJSON(), &events); err != nil {
		t.Fatalf("usedJSON: %v", err)
	}
	if len(events) != workers*perW {
		t.Fatalf("záznamov = %d, čakám %d (žiadna strata pri súbehu)", len(events), workers*perW)
	}
	for i, ev := range events {
		if ev.AgentRole != "search" || ev.From != "m1" || ev.To != "m2" ||
			ev.Reason != "timeout" || ev.TS == "" {
			t.Fatalf("event[%d] = %+v, čakám kompletný záznam", i, ev)
		}
		if _, err := time.Parse(time.RFC3339Nano, ev.TS); err != nil {
			t.Fatalf("event[%d].ts = %q, čakám RFC3339Nano: %v", i, ev.TS, err)
		}
	}
}

func TestFallbackCollectorRoleAndTimestamp(t *testing.T) {
	fixed := time.Date(2026, 10, 27, 12, 34, 56, 0, time.UTC)
	c := &fallbackCollector{now: func() time.Time { return fixed }}
	c.record("verify", "primary", "fallback", "garbage output")
	var events []fallbackEvent
	if err := json.Unmarshal(c.usedJSON(), &events); err != nil {
		t.Fatalf("usedJSON: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("záznamov = %d, čakám 1", len(events))
	}
	want := fallbackEvent{
		AgentRole: "verify", From: "primary", To: "fallback",
		Reason: "garbage output", TS: fixed.Format(time.RFC3339Nano),
	}
	if events[0] != want {
		t.Fatalf("event = %+v, čakám %+v", events[0], want)
	}
}

// fallbackSwitchLLM — LLMClient, ktorý pri reťazovom volaní ohlási jeden
// fallback prepín (onSwitch) a potom zlyhá (reťaz vyčerpaná). Run tak skončí
// chybou, ale fallback stopa už musí byť v outcome.
type fallbackSwitchLLM struct{}

func (fallbackSwitchLLM) Complete(context.Context, agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	return agentloop.LLMResponse{}, errors.New("single-model cesta sa nemá použiť (chain je nakonfigurovaná)")
}

func (fallbackSwitchLLM) CompleteWithFallback(_ context.Context, _ []string,
	_ agentloop.LLMRequest, onSwitch func(string, string, string)) (agentloop.LLMResponse, string, error) {
	if onSwitch != nil {
		onSwitch("primary-model", "fallback-model", "timeout")
	}
	return agentloop.LLMResponse{}, "", errors.New("chain exhausted")
}

func TestInvestigationExecutorRunAttachesFallbackUsed(t *testing.T) {
	exec := &investigationExecutor{
		llm:          fallbackSwitchLLM{},
		repos:        store.Repos{Evidence: &seedFakeEvidence{}, Reports: &fakeReportRepo{}},
		alloc:        newInvestigateSlotAllocator(ct8Cfg(), nil),
		log:          invLogger{log: discardLogger()},
		tokenBudget:  100000,
		chains:       map[modelconfig.Role]modelconfig.Chain{modelconfig.RoleLead: {"primary-model", "fallback-model"}},
		toolRegistry: tools.NewCatalog(),
		evidenceHint: "explicit hint (preskočí seed; chýbajúce repos sú soft-fail)",
	}
	out := exec.Run(t.Context(), inputFor(store.NewID().String(), store.NewID().String()))
	if out.Err == nil {
		t.Fatal("očakávam chybu behu (fake reťaz zámerne zlyhá)")
	}
	var events []fallbackEvent
	if err := json.Unmarshal(out.FallbackUsed, &events); err != nil {
		t.Fatalf("outcome.FallbackUsed = %q: %v", out.FallbackUsed, err)
	}
	if len(events) != 1 {
		t.Fatalf("fallback záznamov = %d, čakám 1: %+v", len(events), events)
	}
	if events[0].AgentRole != string(modelconfig.RoleLead) ||
		events[0].From != "primary-model" || events[0].To != "fallback-model" ||
		events[0].Reason != "timeout" || events[0].TS == "" {
		t.Fatalf("outcome event = %+v, čakám lead + from/to/reason/ts (Run→outcome seam)", events[0])
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
