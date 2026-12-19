// L1 routing testy (requirement): config-driven kanály +
// noise_penalty 0.3.
//
// Viazané ukotvenia: F-201 (L1 Routing), §1.2 (distribúcia
// flowov golden setu) + §4.1 riadok "noisy-flow penalty 0.3 pre REGEX +
// známe noisy, overené 425→3", (TEST/rozsypané flowy 1 005/deň)
// AK requirement: "TEST 61 % anomaly records + CONDITION (46 % log lines →
// StateTracker) ide mimo fronty (golden set, §1)".
//
// DETERMINIZMUS bez seedu: na rozdiel od l4_golden_test.go (LCG pre spojité
// rozdelenia) tu fixtúra NIE JE generovaná — počty sú aritmetické konštanty
// priamo z §1.2/:101 (nič sa ngeneruje, čo by seed fixoval). Test
// nepoužíva rand, wall clock ani I/O ⇒ deterministický triviálne (U4).
package triage

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestL1Route — presunuté z fingerprint_test.go (U4: patrí pod L1) +
// rozšírené o JS case a prioritu MENA flowu pred enumom.
func TestL1Route(t *testing.T) {
	ch := DefaultL1Channels()
	cases := []struct {
		name string
		flow string
		ft   domain.FlowType
		want domain.L1Route
	}{
		{"TEST enum → blacklist", "", domain.FlowTypeTest, domain.L1Blacklist},
		{"CONDITION enum → state_track", "", domain.FlowTypeCondition, domain.L1StateTrack},
		{"LLM enum → full_triage", "", domain.FlowTypeLLM, domain.L1FullTriage},
		{"OTHER enum → full_triage", "", domain.FlowTypeOther, domain.L1FullTriage},
		// JS: types.go:15 "ako TEST" + (sydafa JS = TEST flow) —
		// defenzívny case, parser síce mapuje JS→TEST už (U3).
		{"JS enum → blacklist (fix issue #12)", "", domain.FlowTypeJS, domain.L1Blacklist},
		// Priorita mena: operátor prepíše kanál bez zásahu do enumu.
		{"meno v TestFlows prepíše OTHER enum", "tempo_sydafa_generator_test", domain.FlowTypeOther, domain.L1Blacklist},
		{"meno v ConditionFlows prepíše LLM enum", "prometheus_node_health", domain.FlowTypeLLM, domain.L1StateTrack},
		{"normalizácia mena (veľké písmená + medzera)", " Tempo_Sydafa_Generator_TEST ", domain.FlowTypeOther, domain.L1Blacklist},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := L1Route(domain.OrbitEvent{Flow: c.flow, FlowType: c.ft}, ch)
			if got != c.want {
				t.Errorf("L1Route(%q, %s) = %v, want %v", c.flow, c.ft, got, c.want)
			}
		})
	}
}

// TestL1RouteDefaults — defaulty L1Channels vs. defaulty config balíka:
// obe strany musia sedieť s §4.3 (invariant config.go: "defaulty =
// hodnoty napísané v norme") — otherwise the two default sets drift apart.
func TestL1RouteDefaults(t *testing.T) {
	ch := DefaultL1Channels()
	pairs := []struct {
		name string
		got  []string
		want string
	}{
		{"TestFlows", ch.TestFlows, config.DefaultTriageTestFlows},
		{"ConditionFlows", ch.ConditionFlows, config.DefaultTriageConditionFlows},
		{"NoisyFlows", ch.NoisyFlows, config.DefaultTriageNoisyFlows},
	}
	for _, p := range pairs {
		if got := strings.Join(p.got, ","); got != p.want {
			t.Errorf("%s defaulty rozídené: triage=%q, config/§4.3=%q", p.name, got, p.want)
		}
	}
	if ch.NoisePenalty != config.DefaultTriageNoisePenalty {
		t.Errorf("NoisePenalty rozídená: triage=%v, config/§4.3=%v", ch.NoisePenalty, config.DefaultTriageNoisePenalty)
	}
}

// TestL1RouteNoisePenalty — PenaltyFor taguje len noisy flowy (L1 taguje,
// L4 odčítava — U1); 0 = vypnutá penalita je platný prevádzkový stav.
func TestL1RouteNoisePenalty(t *testing.T) {
	ch := DefaultL1Channels()
	if got := ch.PenaltyFor("regex_error_scanner"); got != 0.3 {
		t.Errorf("PenaltyFor(noisy) = %v, očakávam 0.3 (docs/03 §4.1)", got)
	}
	if got := ch.PenaltyFor("Regex_Error_Scanner "); got != 0.3 {
		t.Errorf("normalizácia menu zlyhala: %v", got)
	}
	for _, flow := range []string{"loki_app_logs", "unknown_flow", ""} {
		if got := ch.PenaltyFor(flow); got != 0 {
			t.Errorf("PenaltyFor(%q) = %v, očakávam 0 (mimo NoisyFlows)", flow, got)
		}
	}
	off := DefaultL1Channels()
	off.NoisePenalty = 0 // GNOT_TRIAGE_NOISE_PENALTY=0 = vypnutá
	if got := off.PenaltyFor("regex_error_scanner"); got != 0 {
		t.Errorf("vypnutá penalita = %v, očakávam 0", got)
	}
	// Penalita nemení ROUTE: noisy flow ide do full triage aj s penaltou
	// (penalita demotuje, nepadá — §4.1).
	if got := L1Route(domain.OrbitEvent{Flow: "regex_error_scanner", FlowType: domain.FlowTypeOther}, ch); got != domain.L1FullTriage {
		t.Errorf("noisy flow route = %v, očakávam full_triage (penalita nie je drop)", got)
	}
}

// triageEnv — minimálne platné prostredie pre config.LoadFromEnv seam
// (fake hodnoty, nie secret — sentinel vzor z config_test.go).
func triageEnv(overrides map[string]string) func(string) (string, bool) {
	env := map[string]string{
		config.EnvLiteLLMKey: "fake-test-key",
		config.EnvOrbitDBDSN: "postgres://user@localhost:5432/fake",
		config.EnvDeployEnv:  config.DeployDev,
	}
	for k, v := range overrides {
		env[k] = v
	}
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

// channelsFromCfg — mapping config → L1Channels (tá istá mappingová vrstva,
// ktorú robí cmd wiring; triage neimportuje config v produkcii — tu len
// test dokazuje, že mapping funguje end-to-end).
func channelsFromCfg(t *testing.T, overrides map[string]string) L1Channels {
	t.Helper()
	cfg, err := config.LoadFromEnv(triageEnv(overrides))
	if err != nil {
		t.Fatalf("config.LoadFromEnv: %v", err)
	}
	return L1Channels{
		TestFlows:      cfg.TriageTestFlows,
		ConditionFlows: cfg.TriageConditionFlows,
		NoisyFlows:     cfg.TriageNoisyFlows,
		NoisePenalty:   cfg.TriageNoisePenalty,
	}
}

// TestL1RouteConfigDriven — env prepísal kanály: vlastné mená fungujú,
// defaultné mená PO prepísaní už neplatujú, penalty override (0=vypnutá).
func TestL1RouteConfigDriven(t *testing.T) {
	ch := channelsFromCfg(t, map[string]string{
		config.EnvTriageTestFlows:      "custom_test_flow",
		config.EnvTriageConditionFlows: "custom_cond_flow",
		config.EnvTriageNoisyFlows:     "my_noisy",
		config.EnvTriageNoisePenalty:   "0",
	})

	if got := L1Route(domain.OrbitEvent{Flow: "custom_test_flow", FlowType: domain.FlowTypeOther}, ch); got != domain.L1Blacklist {
		t.Errorf("custom TEST flow = %v, očakávam blacklist", got)
	}
	if got := L1Route(domain.OrbitEvent{Flow: "custom_cond_flow", FlowType: domain.FlowTypeLLM}, ch); got != domain.L1StateTrack {
		t.Errorf("custom CONDITION flow = %v, očakávam state_track", got)
	}
	// Defaultné meno už nie je v TestFlows → padá na enum (OTHER → full triage).
	if got := L1Route(domain.OrbitEvent{Flow: "tempo_sydafa_generator_test", FlowType: domain.FlowTypeOther}, ch); got != domain.L1FullTriage {
		t.Errorf("prepísaný zoznam: defaultné meno už nesmie platiť, got %v", got)
	}
	if got := ch.PenaltyFor("my_noisy"); got != 0 {
		t.Errorf("penalty override na 0: PenaltyFor = %v, očakávam 0", got)
	}
	if got := ch.PenaltyFor("regex_error_scanner"); got != 0 {
		t.Errorf("prepísaný NoisyFlows: defaultné meno už nesmie platiť, got %v", got)
	}

	on := channelsFromCfg(t, map[string]string{config.EnvTriageNoisePenalty: "0.8"})
	if got := on.PenaltyFor("regex_error_scanner"); got != 0.8 {
		t.Errorf("penalty 0.8 = %v, očakávam 0.8", got)
	}
}

// ---- Akceptačný test AK requirement (golden fronta) -------------------------------
//
// Fixtúra = dokumentované počty §1 (žiadna náhoda, hlavička súboru)
//   - CONDITION 2 826 = node_health 2 107 (§1.2) + litellm_failed
//     719 (zvyšok do funnelu L1 "−2 826") = 46,2 % z 6 120 riadkov
//   - TEST 820 + JS 185 = 1 005 blacklist (§1.2 anomálie: sydafa 820
//     JS dump 184 riadkov/185 anomálií; súčet viaže "1 005/deň")
//   - regex_error_scanner 425 (§1.2, "overené 425→3") → full triage
//     S penaltou 0.3 — penalita demotuje, nevylučuje
//   - loki_app_logs 330 (§1.2) → full triage (jediný reálny signál)
//   - 820 z 1 340 anomaly records = 61,2 % (KZ-T1)

const (
	gfTotalLines     = 6120 // L0 (§1.1)
	gfAnomalyRecords = 1340 // status=anomalies_found (§1.1)
	gfNodeHealth     = 2107 // §1.2
	gfLitellmFailed  = 719  // zvyšok do 2 826 (funnel L1)
	gfSydafaTest     = 820  // §1.2 anomálie = KZ-T1 (61 % z 1 340)
	gfSydafaJS       = 185  // §1.2: 184 riadkov / 185 anomálií
	gfRegexNoisy     = 425  // §1.2 + §4.1 ("overené 425→3")
	gfLokiLLM        = 330  // §1.2 riadky
)

// gfEvent — jeden event fixture (bez findings: L1 rozhoduje len flow+enum).
func gfEvent(flow string, ft domain.FlowType) domain.OrbitEvent {
	return domain.OrbitEvent{Flow: flow, FlowType: ft}
}

// gfAppend — n pripojených identických eventov (fixtúra je multiset, nie sekvencia).
func gfAppend(dst []domain.OrbitEvent, flow string, ft domain.FlowType, n int) []domain.OrbitEvent {
	for i := 0; i < n; i++ {
		dst = append(dst, gfEvent(flow, ft))
	}
	return dst
}

// goldenFrontaStream — kompletný L0 stream s dokumentovanými počtami.
func goldenFrontaStream() []domain.OrbitEvent {
	var ev []domain.OrbitEvent
	ev = gfAppend(ev, "prometheus_node_health", domain.FlowTypeCondition, gfNodeHealth)
	ev = gfAppend(ev, "prometheus_litellm_failed_requests", domain.FlowTypeCondition, gfLitellmFailed)
	ev = gfAppend(ev, "tempo_sydafa_generator_test", domain.FlowTypeTest, gfSydafaTest)
	ev = gfAppend(ev, "tempo_sydafa_generator_test_js", domain.FlowTypeJS, gfSydafaJS)
	ev = gfAppend(ev, "regex_error_scanner", domain.FlowTypeOther, gfRegexNoisy)
	ev = gfAppend(ev, "loki_app_logs", domain.FlowTypeLLM, gfLokiLLM)
	return ev
}

// gfTally — per-kanalové počty + strażci (nuly, ktoré nesmú byť nenulové).
type gfTally struct {
	routes            map[domain.L1Route]int
	queueLeaks        int // TEST/CONDITION/JS event v full_triage (AK: musia ísť mimo)
	penaltyFullTriage int // full-triage eventy s platnou penaltou 0.3
}

// gfRoute — jedno rozhodnutie L1 + konsolidácia všetkých strážcov naraz.
func (a *gfTally) gfRoute(ch L1Channels, e domain.OrbitEvent) {
	r := L1Route(e, ch)
	a.routes[r]++
	if r == domain.L1FullTriage {
		pen := ch.PenaltyFor(e.Flow)
		if pen == ch.NoisePenalty && pen > 0 {
			a.penaltyFullTriage++
		}
		if e.FlowType == domain.FlowTypeTest || e.FlowType == domain.FlowTypeJS ||
			e.FlowType == domain.FlowTypeCondition {
			a.queueLeaks++
		}
	}
}

// TestAcceptanceL1GoldenFronta — AK requirement: "TEST 61 %
// anomaly records + CONDITION (46 % log lines → StateTracker) ide mimo
// fronty (golden set, §1)". V1 preklad AK = routing-decision level
// (U4): fronta = L1FullTriage; "ide mimo" = žiadny TEST/CONDITION/JS event
// v nej + presné dokumentované počty v kanáloch.
func TestAcceptanceL1GoldenFronta(t *testing.T) {
	ch := DefaultL1Channels()
	events := goldenFrontaStream()

	tally := &gfTally{routes: map[domain.L1Route]int{}}
	for _, e := range events {
		tally.gfRoute(ch, e)
	}

	if got, want := tally.routes[domain.L1StateTrack], gfNodeHealth+gfLitellmFailed; got != want {
		t.Errorf("state_track = %d, očakávam %d (CONDITION, docs/03:101)", got, want)
	}
	if got, want := tally.routes[domain.L1Blacklist], gfSydafaTest+gfSydafaJS; got != want {
		t.Errorf("blacklist = %d, očakávam %d (TEST+JS, docs/02:126)", got, want)
	}
	if got, want := tally.routes[domain.L1FullTriage], gfRegexNoisy+gfLokiLLM; got != want {
		t.Errorf("full_triage = %d, očakávam %d (regex+loki), ak by tam niečo preniklo", got, want)
	}
	if tally.queueLeaks != 0 {
		t.Errorf("AK porušená: %d TEST/CONDITION/JS eventov vo full_triage fronte", tally.queueLeaks)
	}
	if got := tally.penaltyFullTriage; got != gfRegexNoisy {
		t.Errorf("full-triage eventy s penaltou 0.3 = %d, očakávam %d (všetky regex)", got, gfRegexNoisy)
	}

	// KZ-T1: TEST flow = 61 % anomaly records (820/1 340 = 61,2 %).
	if share := float64(gfSydafaTest) / float64(gfAnomalyRecords); share < 0.61 {
		t.Errorf("TEST podiel anomaly records = %.3f, očakávam ≥ 0.61 (KZ-T1)", share)
	}
	// CONDITION = 46 % z log lines (2 826/6 120 = 46,2 %).
	if share := float64(gfNodeHealth+gfLitellmFailed) / float64(gfTotalLines); share < 0.46 {
		t.Errorf("CONDITION podiel lines = %.3f, očakávam ≥ 0.46 (docs/03:101)", share)
	}

	t.Logf("L1 funnel (docs/03 §1 golden set): lines=%d, state_track=%d, blacklist=%d, full_triage=%d, queue_leaks=%d",
		gfTotalLines, tally.routes[domain.L1StateTrack], tally.routes[domain.L1Blacklist],
		tally.routes[domain.L1FullTriage], tally.queueLeaks)
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
