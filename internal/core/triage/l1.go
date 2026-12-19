// Package triage — deterministická L1–L5 pipeline (bez LLM).
// Detailný návrh + validácia na reálnych dátach: 03-triage-analyza.md.
package triage

import (
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// L1Channels — konfigurovateľné kanály L1 routingu (F-201, requirement
// routing PRÁVIDLÁ (enum → kanál) menuje norma; tento typ menuje
// MENÁ flowov, ktoré do kanálov patria, a výšku noisy penalty — teda to, čo
// je prevádzkové rozhodnutie (GNOT_TRIAGE_* env, §4.3).
//
// Prednosť: MENO flowu pred FlowType enumom (flow voliteľný menom aj bez
// správne deklarovaného enumu — parser classifyFlowType robí best-effort,
// operátor musí vedieť kanál prepísať bez zásahu do parsera).
//
// Položky zoznamov sa normalizujú (lowercase, trim) pri každom hľadaní —
// volajúci smie vložiť values z env bez úpravy; kanonické mená sú podtržníkové
// (parser flowFromLogger normalizuje pomlčky, mená v §1.2 tiež).
//
// Konštrukcia: DefaultL1Channels() (kotva = config defaulty, test
// TestL1RouteDefaults viaže obe strany), alebo mapping z config.Config
// (cmd wiring; triage neimportuje config — L1Channels je čistý údaj).
type L1Channels struct {
	TestFlows      []string // → L1Blacklist (úloha: TEST/rozsypané flowy)
	ConditionFlows []string // → L1StateTrack (trvalý stav, §1.2 CONDITION)
	NoisyFlows     []string // → full triage S penaltou (REGEX, §1.2)
	NoisePenalty   float64  // odčítací člen pre NoisyFlows ∈ <0,1> (§4.1: 0.3)
}

// DefaultL1Channels — defaulty bez potreby konfigurácie: mená flowov namerané
// v golden sete §1.2 (sydafa TEST flowy, CONDITION node_health +
// litellm_failed, REGEX regex_error_scanner), penalty 0.3 z §4.1
// riadok "noisy-flow penalty" (overené 425→3). Musia sedieť s defaultami
// config balíka (TestL1RouteDefaults kotvá obe strany).
func DefaultL1Channels() L1Channels {
	return L1Channels{
		TestFlows:      []string{"tempo_sydafa_generator_test", "tempo_sydafa_generator_test_js"},
		ConditionFlows: []string{"prometheus_node_health", "prometheus_litellm_failed_requests"},
		NoisyFlows:     []string{"regex_error_scanner"},
		NoisePenalty:   0.3,
	}
}

// PenaltyFor — noisy penalty pre flow (0 pre nen noisy / vypnutú penaltu).
// L1 len TAGNE, aplikuje L4: ScoreInput.NoisePenalty sa odčítava pred
// clampom (funnel L5 "− noisy-flow penalty"
// rozhodnutie U1 — dvojmiestna aplikácia: L1 tag, L4 odčítanie).
func (ch L1Channels) PenaltyFor(flow string) float64 {
	if containsFlowName(ch.NoisyFlows, flow) {
		return ch.NoisePenalty
	}
	return 0
}

// L1Route — kam event pôjde po L1 routingu (F-201, §3 L1 box).
//
// Poradie rozhodovania (requirement): (1) MENO flowu z kanálov (config-driven
// prepisuje enum), (2) FlowType enum. JS má vlastný case → blacklist:
// types.go:15 definuje JS "ako TEST" a potvrdzuje
// tempo_sydafa_generator_test_js = TEST flow (parser síce JS na TEST mapuje
// už, case je defensívna uzávera switcha —).
func L1Route(e domain.OrbitEvent, ch L1Channels) domain.L1Route {
	if containsFlowName(ch.TestFlows, e.Flow) {
		return domain.L1Blacklist
	}
	if containsFlowName(ch.ConditionFlows, e.Flow) {
		return domain.L1StateTrack
	}
	switch e.FlowType {
	case domain.FlowTypeTest, domain.FlowTypeJS:
		return domain.L1Blacklist
	case domain.FlowTypeCondition:
		return domain.L1StateTrack
	case domain.FlowTypeLLM:
		return domain.L1FullTriage // LLM flowy: dedup + fingerprint (parafraza problém)
	default:
		return domain.L1FullTriage
	}
}

// containsFlowName — hľadá normalizované meno flowu v zozname kanála.
// Obe strany sa normalizujú (env hodnoty môžu mať medzery/veľké písmená).
func containsFlowName(names []string, flow string) bool {
	if flow == "" {
		return false
	}
	want := normalizeFlowName(flow)
	for _, n := range names {
		if normalizeFlowName(n) == want {
			return true
		}
	}
	return false
}

// normalizeFlowName — kanonická forma mena flowu pre porovnávanie
// (lowercase + trim; pomlčky NEnormalizujeme — parser flowFromLogger ich
// normalizuje už pri vstupe, tu sa predpokladá kanonický tvar).
func normalizeFlowName(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
