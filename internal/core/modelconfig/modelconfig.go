// Package modelconfig — per-rola model reťaze [primary, fallback, …] + ich
// validácia voči LiteLLM /v1/models (requirement #28, deliverable 1; §2.3b
// requirement).
//
// NULOVÉ interné závislosti (pitfall note): balík neimportuje config ani
// agentloop ani investigate. agentloop smie importovať modelconfig (prechádza
// reťaz do CompleteWithFallback(ctx, models []string)), ale NIE config (D5
// layering: agentloop je import-free voči config/store/cmd). Env mená preto
// definujeme tu ako zrkadlo config.Env* konštánt — single-source pre chain
// štruktúru je tento balík, config si drží vlastné mená pre §4.3 loader.
//
// Zodpovednosti:
//   - Chain: usporiadaný zoznam modelov pre rolu (index 0 = primary).
//   - Load: zostav reťaze z prostredia (lookup seam, ako config.LoadFromEnv)
//     s §2.3b defaultmi pre nenastavené premenné; verify má vlastné premenné
//     (Q6, GNOT_VERIFY_MODEL/FALLBACK) a keď nie sú nastavené, dedí search env.
//   - Validate: každý člen reťaze musí byť prítomný v zozname dostupných
//     modelov z /v1/models; chyba menuje env premennú + rolu (requirement fail-fast).
//   - FetchAvailableModels: GET /v1/models (OpenAI/LiteLLM tvar) → zoznam id.
package modelconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// Role — vyšetrovacia rola s vlastným model reťazcom [primary, fallback, …].
type Role string

const (
	// RoleLead — hlavný agent (lead); reťaz z GNOT_AGENT_MODEL + fallback.
	RoleLead Role = "lead"
	// RoleSearch — vyhľadávací sub-agent; reťaz z GNOT_SEARCH_MODEL.
	RoleSearch Role = "search"
	// RoleAnalyze — syntetizačný sub-agent; reťaz z GNOT_ANALYZE_MODEL.
	RoleAnalyze Role = "analyze"
	// RoleVerify — overovací sub-agent; reťaz z GNOT_VERIFY_MODEL (Q6, #204).
	// Nenastavená premenná → dedí search env, potom §2.3b default (back-compat).
	RoleVerify Role = "verify"
)

// All — všetky roly v kanonickom poradí (lead, search, analyze, verify).
func All() []Role { return []Role{RoleLead, RoleSearch, RoleAnalyze, RoleVerify} }

// Kanonické id modelov (§2.3b:153) — presne tie reťazce, aké vracia
// LiteLLM /v1/models a aké očakáva Validate. Vyčlenené ako konštanty (sonar
// S1192, #89): každé sa opakuje v defaultChains, probeOverrides,
// generationConfigs aj structuredOutputSupport, kde by sa tabuľky mohli rozísť
// preklepom.
// config.Default*Model drží tie isté hodnoty zrkadlom (balík config sa
// nesmie importovať odtiaľto — pitfall note, nulové interné závislosti).
const (
	modelGLM53            = "glm-5.3"
	modelGLM53Flash       = "glm-5.3-flash"
	modelMimo26Flash      = "mimo-2.6-flash"
	modelDeepSeekV41Flash = "deepseek-v4.1-flash"
)

// 2026-10-05 (#149): ornith-1.5 sunsetnuté na LiteLLM proxy → deepseek-v4.1-flash (same-family nástupca, probe/gen knoby zrkadlia vtedajší deepseek-v4-flash).
// 2026-10-17 (#194): deepseek-v4-flash sunsetnutý infraštruktúrou (zmizol z /v1/models) → mimo-2.6-flash (sanctioned drop-in; probe/gen/SO knoby prebraté, živé overenie m3 e2e).

// Chain — usporiadaný zoznam modelov pre rolu [primary, fallback, …]. Prázdny
// reťazec = rola bez konfigurácie (caller padá na single-model Complete).
type Chain []string

// Primary — prvý model reťaze (index 0); prázdny reťaz → "".
func (c Chain) Primary() string {
	if len(c) == 0 {
		return ""
	}
	return c[0]
}

// env mená reťazí (zrkadlo config.Env*: GNOT_AGENT_MODEL atď.). modelconfig
// ich drží vlastné, aby NEmusel importovať config (D5: agentloop→modelconfig
// áno, agentloop→config nie).
const (
	EnvLeadPrimary     = "GNOT_AGENT_MODEL"
	EnvLeadFallback    = "GNOT_AGENT_FALLBACK"
	EnvSearchPrimary   = "GNOT_SEARCH_MODEL"
	EnvSearchFallback  = "GNOT_SEARCH_FALLBACK"
	EnvAnalyzePrimary  = "GNOT_ANALYZE_MODEL"
	EnvAnalyzeFallback = "GNOT_ANALYZE_FALLBACK"
	// EnvVerifyPrimary/EnvVerifyFallback — verifier reťaz (Q6, #204 F/16):
	// oddelený model verifiera od producenta reportu (F-306). Nenastavené →
	// dedí search env (roleEnvInherit), takže v1 konfigurácia sa nemení.
	EnvVerifyPrimary  = "GNOT_VERIFY_MODEL"
	EnvVerifyFallback = "GNOT_VERIFY_FALLBACK"
)

// defaultChains — §2.3b:153 v1 defaulty. overené proti
// config.Default*Model/Default*Fallback (rovnaké normatívne hodnoty).
var defaultChains = map[Role]Chain{
	RoleLead:    {modelDeepSeekV41Flash, modelMimo26Flash},
	RoleSearch:  {modelMimo26Flash, modelGLM53},
	RoleAnalyze: {modelDeepSeekV41Flash, modelMimo26Flash},
	// verify NIE je kópia search/lead defaultu: lead primár (glm-5.3) nesmie byť
	// členom verify reťaze na žiadnej pozícii, inak default konfigurácia
	// deterministicky garantuje kolíziu (producent ∈ verify) a verifikátor
	// nebeží (note 8341 item 3). Deployment-aligned reťaz: primár
	// mimo-2.6-flash (dedí search), fallback glm-5.3-flash ≠ glm-5.3 lead primár
	// (samostatný catalog id, overený /v1/models probe 2026-10-24). Keď sú
	// GNOT_VERIFY_*/GNOT_SEARCH_* nastavené, platí env (Q6).
	RoleVerify: {modelMimo26Flash, modelGLM53Flash},
}

// roleEnv — (primary, fallback) env meno per rola. verify má vlastné premenné
// (Q6, #204); keď nie sú nastavené, Load skúsi dedené mená (roleEnvInherit).
var roleEnv = map[Role][2]string{
	RoleLead:    {EnvLeadPrimary, EnvLeadFallback},
	RoleSearch:  {EnvSearchPrimary, EnvSearchFallback},
	RoleAnalyze: {EnvAnalyzePrimary, EnvAnalyzeFallback},
	RoleVerify:  {EnvVerifyPrimary, EnvVerifyFallback},
}

// roleEnvInherit — záložné env mená per rola/pozícia: použijú sa LEN keď vlastná
// premenná nie je nastavená (Q6 back-compat: verify dedí search, rovnaké
// poradie primary/fallback). Prázdny záznam = rola nemá dedenie.
var roleEnvInherit = map[Role][2]string{
	RoleVerify: {EnvSearchPrimary, EnvSearchFallback},
}

// ProbeOverride — per-model override health sondy (frozen-spec v1.3, živá matica
// + 3× stabilita 09-11, follow-up): minimálne spoľahlivé max_tokens +
// reasoning_effort knob pre konkrétny model. Účel: zredukovať waste tokov na
// gate (mt 16/32 namiesto 256) pri zachovaní v1.2 healthy predicate. NULOVÉ
// interné závislosti (pure metadata, rovnaký invariant ako Chain/DefaultChain).
type ProbeOverride struct {
	// MaxTokens — max_tokens na wire sondy pre tento model.
	MaxTokens int
	// ReasoningEffort — reasoning_effort knob sondy; "" = neposielať (omitempty;
	// neznáme modely → DefaultProbeOverride). "low" potláča reasoning u glm-5.3
	// a deepseek-v4.1-flash (09-11 matica: bez low effort truncated reasoning,
	// žiadne "4"); mimo-2.6-flash (#194 drop-in) preberá effort=low kalibráciu.
	// enable_thinking NIE je tu ani inde v
	// sonde: glm CoT leak zakázaný a na ostatných modeloch neefektívny
	// (reasoning_content prítomný aj s nothink=True
	// — 09-11 replikácia neúspešná oproti docs 09-04).
	ReasoningEffort string
}

// probeMaxTokensDefault — v1.2 fallback max_tokens pre neznáme modely (frozen
// spec v1.2 D7: 256; pôvodná konštanta z llm_fallback.go, tu zrkadlená ako
// single-source pre DefaultProbeOverride). Nie je normatívna okrem tvaru sondy;
// rezerva pre pomalší proxy.
const probeMaxTokensDefault = 256

// probeOverrides — BINDING per-model override matica (frozen-spec v1.3, živá
// matica 09-11):
//   - glm-5.3: effort=low → mt=16 (reasoning kolabuje na 0 tok, content "4",
//     finish_reason=stop; mt=8/16 pri default effort truncuje — effort je kľúč).
//   - mimo-2.6-flash: effort=low + mt=32 (#194 drop-in za sunsetnutý
//     deepseek-v4-flash — kalibrácia prebratá, živé overenie m3 e2e sondou).
//   - glm-5.3-flash: effort=low + mt=32 — samostatný catalog id (verify
//     fallback po #204); knoby zrkadlia mimo-2.6-flash pattern (review finding
//     bez záznamu by sonda spadla na DefaultProbeOverride mt=256 bez knobu).
//   - deepseek-v4.1-flash: effort=low + mt=32 — #149 zrkadlilo deepseek-v4-flash
//     (same family; predpoklad, živé overenie m3 e2e health probe).
//
// ornith-1.5 (sunset 2026-10-05, #149): merané mt=32, žiadny knob
// (finish_reason=stop, content "2 + 2 = 4") — historická hodnota, mimo matice.
//
// Neznáme modely → DefaultProbeOverride (v1.2 fallback, mt=256, bez knobu).
var probeOverrides = map[string]ProbeOverride{
	modelGLM53:            {MaxTokens: 16, ReasoningEffort: "low"},
	modelGLM53Flash:       {MaxTokens: 32, ReasoningEffort: "low"},
	modelMimo26Flash:      {MaxTokens: 32, ReasoningEffort: "low"},
	modelDeepSeekV41Flash: {MaxTokens: 32, ReasoningEffort: "low"},
}

// DefaultProbeOverride — v1.2 fallback pre neznáme modely (mt=256, žiadny knob).
// Zachováva pôvodnú v1.2 semantiku sondy keď pre model nie je per-model override
// (frozen-spec v1.3: neznáme modely → v1.2 default).
func DefaultProbeOverride() ProbeOverride {
	return ProbeOverride{MaxTokens: probeMaxTokensDefault, ReasoningEffort: ""}
}

// ProbeOverrideFor — per-model override sondy (BINDING, frozen-spec v1.3). Neznámy
// alebo prázdny model → DefaultProbeOverride (v1.2 fallback). Pure lookup, žiadny
// I/O (testy injikujú model reťazcom priamo, live proxy len vo wire testoch).
func ProbeOverrideFor(model string) ProbeOverride {
	if model == "" {
		return DefaultProbeOverride()
	}
	if o, ok := probeOverrides[model]; ok {
		return o
	}
	return DefaultProbeOverride()
}

// GenerationConfig — per-model generačný config (requirement #29, frozen-spec v1.1
// F-307, §2.3b:166–172): max_tokens + reasoning_effort knob pre
// konkrétny model reťaze. Aplikuje sa per chain člen v agentloop.CompleteWith-
// Fallback (config wins over req.MaxTokens/ReasoningEffort keď prítomný; neznámy
// model → zero-value, req passthrough, behavior-preserving). NIKDY enable_thinking
// (U6: pole na wire neexistuje; glm CoT leak zakázaný). Pure metadata, nulové
// interné závislosti (single-source pre per-model wire body, rovnaký invariant
// ako ProbeOverride).
type GenerationConfig struct {
	// MaxTokens — max_tokens na wire pre tento model.
	MaxTokens int
	// ReasoningEffort — reasoning_effort knob; "" = neposielať (omitempty; neznámy model).
	ReasoningEffort string
	// Temperature — sampling temperature na wire pre tento model (S1
	// AK-85-3 wire determinizmus). nil = neposielať (omitempty na wire) — čo je
	// aj prípad neznámych modelov (zero-value passthrough). NIKDY 0.0: vLLM
	// niektoré deploymenty čítajú 0.0 ako greedy decode a reasoning modely na
	// čistom greedy degenerujú (zadanie-85 risk; Validate to odmieta). House
	// prax 0–0.2 pre stabilitu → matica drží 0.1.
	Temperature *float64
	// Seed — sampling seed na wire (determinizmus per investigácia). nil =
	// neposielať (omitempty) — matica drží nil (seed sa odvodzuje per
	// investigácia v agentloop, NU-3, NIE je per-model konštanta).
	Seed *int64
}

// generationConfigs — BINDING per-model generačná matica (frozen-spec v1.1,
// F-307, §2.3b; S1 AK-85-1/3)
//   - glm-5.3:             effort=medium, max_tokens=16384, temperature=0.1.
//   - mimo-2.6-flash:      effort=medium, max_tokens=4096,  temperature=0.1
//     (#194 drop-in za sunsetnutý deepseek-v4-flash — kalibrácia prebratá,
//     živé overenie m3 e2e).
//   - glm-5.3-flash:       effort=medium, max_tokens=4096,  temperature=0.1 —
//     samostatný catalog id (verify fallback po #204); knoby zrkadlia
//     mimo-2.6-flash pattern (review finding: bez záznamu by fallback posielal
//     req passthrough bez per-model stropu).
//   - deepseek-v4.1-flash: effort=low, max_tokens=4096, temperature=0.1 —
//     #149 zrkadlilo deepseek-v4-flash (same family); effort medium→low #193:
//     vLLM backend redeploy 10-17 zmenil enum reasoning_effort (medium
//     odstránené; platné low/high/xhigh/max/int[1,100]) → deterministický 400
//     na verify reťaz; low backend-overené 200 (parita s probe maticou vyššie).
//     ornith-1.5 (sunset 2026-10-05): effort="", max_tokens=16384.
//
// glm-5.3 8192→16384: reasoning tokeny sa počítajú do completion
// (llm_client.go: TokensOut = completion + reasoning), takže 8192 + 2×2048
// eskalácie = strop 12 288 = knife-edge (#1971 PASS 12 049 vs #1972 FAIL —
// identický kód); 16384 dáva reálnu hlavu nad reasoning masu.
//
// Temperature 0.1 pre všetky štyri modely (FORBIDDEN 0.0 — greedy degenerácia
// reasoning modelov; Validate odmieta). Seed nil — NEper-model: odvodzuje sa
// per investigácia v agentloop (NU-3, determinizmus retried behu).
//
// Neznáme modely nie sú v matici → zero-value (bez wire override; caller drží
// req passthrough, behavior-preserving).
var generationConfigs = map[string]GenerationConfig{
	modelGLM53:            {MaxTokens: 16384, ReasoningEffort: "medium", Temperature: ptrFloat(0.1)},
	modelGLM53Flash:       {MaxTokens: 4096, ReasoningEffort: "medium", Temperature: ptrFloat(0.1)},
	modelMimo26Flash:      {MaxTokens: 4096, ReasoningEffort: "medium", Temperature: ptrFloat(0.1)},
	modelDeepSeekV41Flash: {MaxTokens: 4096, ReasoningEffort: "low", Temperature: ptrFloat(0.1)}, // effort medium→low #193: backend redeploy 10-17 zmenil enum (medium → 400)
}

// ptrFloat — *float64 helper pre maticu (Temperature je pointer, aby nil =
// „neposielať" bolo rozlíšiteľné od legitímnej 0; hoci 0.0 je zakázaná, tvar
// pointera drží omitempty semantiku rovnakú ako MaxTokens/ReasoningEffort).
func ptrFloat(v float64) *float64 { return &v }

// structuredOutputSupport — per-model structured-output schopnosť (requirement #175
// AK-3a): true = model vie `response_format: json_schema` na LiteLLM route
// (glm-5.3 deployment; #87 spike GO 09-12 — enable_in_reasoning + xgrammar,
// LiteLLM passthrough overený). false = knob GNOT_SO_ENVELOPE sa pre model
// vypína (request bez response_format + counter so_envelope_disabled — wire v
// neskoršom kroku requirement). "glm-5.3-flash" je G1-defenzívny záznam: docs
// miestami menujú 32768 deployment týmto menom (10-03), kým wire ride
// "glm-5.3" — matica pokrýva obe mená, aby gating nespadol na neznámy model.
// Neznáme/prázdne modely → false (bezpečný default).
var structuredOutputSupport = map[string]bool{
	modelGLM53:            true,
	modelGLM53Flash:       true, // G1 alias (deployment meno v docs 10-03).
	modelMimo26Flash:      false,
	modelDeepSeekV41Flash: false,
}

// SupportsStructuredOutputs — per-model structured-output schopnosť (requirement
// #175, AK-3a). Prázdny alebo neznámy model → false (bezpečný default: caller
// pošle request bez response_format). Rovnaký pure-lookup idiom ako
// ProbeOverrideFor — žiadny I/O, testy injikujú model reťazcom priamo.
func SupportsStructuredOutputs(model string) bool {
	if model == "" {
		return false
	}
	return structuredOutputSupport[model]
}

// TemperatureMin/Max — povolený rozsah temperature na wire (S1
// AK-85-3). 0.0 je ZAKÁZANÁ (greedy degenerácia reasoning modelov), preto sa
// spodná hranica v Validate kontroluje ako striktne kladná.
const (
	TemperatureMin = 0.0
	TemperatureMax = 1.0
)

// GenerationConfigFor — per-model generačný config (BINDING, requirement #29, F-307).
// Neznámy alebo prázdny model → zero-value + false (žiaden wire override, caller
// zachová req passthrough). Druhá návratová hodnota = true iff model je v palette
// matici. Pure lookup, žiadny I/O (testy injikujú model priamo).
func GenerationConfigFor(model string) (GenerationConfig, bool) {
	if model == "" {
		return GenerationConfig{}, false
	}
	c, ok := generationConfigs[model]
	return c, ok
}

// ValidateGenerationConfigs — validácia generačnej matice (S1
// AK-85-3): každá nastavená temperature musí byť v [0,1] A NESMIE byť 0.0
// (FORBIDDEN — vLLM greedy decode + degenerácia reasoning modelov; zadanie-85
// risk). nil temperature = neposielať (OK). Seed sa NEvaliduje (odvodzuje sa
// per investigácia, nie je súčasťou matice).
//
// Deterministické poradie (sorted model names) → stabilný error text. Volané
// z Validate (chain-membership validácia ostáva nezmenená) a z unit testov;
// matica je pure metadata, takže fail-fast na startu odhalí zlý config skôr
// než prvý LLM request.
func ValidateGenerationConfigs() error {
	names := make([]string, 0, len(generationConfigs))
	for m := range generationConfigs {
		names = append(names, m)
	}
	sort.Strings(names)
	var errs []error
	for _, m := range names {
		cfg := generationConfigs[m]
		if cfg.Temperature == nil {
			continue
		}
		t := *cfg.Temperature
		if t < TemperatureMin || t > TemperatureMax {
			errs = append(errs, fmt.Errorf("config: model %q temperature %v out of range [%v,%v]", m, t, TemperatureMin, TemperatureMax))
			continue
		}
		if t == 0 {
			errs = append(errs, fmt.Errorf("config: model %q temperature 0.0 forbidden (greedy degeneration of reasoning models)", m))
		}
	}
	return errors.Join(errs...)
}

// Chains — vyriešené model reťaze pre všetky roly (single source of truth).
// src = meno env premennej, ktorá hodnotu dodala ("" = default); slúži len
// diagnostike vo Validate, aby chyba menovala skutočný zdroj (vlastná vs
// dedená verify premenná), nie premennú, ktorú operátor nenastavil.
type Chains struct {
	m   map[Role]Chain
	src map[Role][2]string
}

// DefaultChain — §2.3b default reťaz role (bez env prepisu). Volané z
// subagent.go (SubAgentModel odvodený z defaultov).
func DefaultChain(r Role) Chain {
	d, ok := defaultChains[r]
	if !ok {
		return nil
	}
	return append(Chain(nil), d...)
}

// Load — zostav reťaze pre každú rolu z prostredia (lookup seam, rovnaký tvar
// ako config.LoadFromEnv) s defaultmi pre neprítomnú/prázdnu premennú. verify
// má vlastné premenné (Q6); keď nie sú nastavené, dedí search env
// (roleEnvInherit) a až potom padá na §2.3b default — v1 konfigurácia sa teda
// nemení. Chybový režim configu (present-but-blank) tu tolerujeme ako default
// (modelconfig je len chain-builder, fail-fast validáciu robí config.Load +
// Validate).
func Load(lookup func(string) (string, bool)) Chains {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	m := make(map[Role]Chain, len(defaultChains))
	src := make(map[Role][2]string, len(defaultChains))
	for _, r := range All() {
		chain := make(Chain, 2)
		var from [2]string
		for i := range chain {
			v, name := resolveEnv(lookup, r, i, defaultChains[r][i])
			chain[i] = v
			from[i] = name
		}
		m[r] = chain
		src[r] = from
	}
	return Chains{m: m, src: src}
}

// resolveEnv — hodnota i-tej pozície reťaze roly: vlastná env premenná, inak
// dedená premenná roly (roleEnvInherit), inak default. Druhá návratová hodnota =
// meno premennej, ktorá hodnotu dodala ("" = default) — pre diagnostiku Validate.
func resolveEnv(lookup func(string) (string, bool), r Role, i int, def string) (string, string) {
	if v, from := valueOr(lookup, roleEnv[r][i], ""); from != "" {
		return v, from
	}
	if inh, ok := roleEnvInherit[r]; ok && inh[i] != "" {
		if v, from := valueOr(lookup, inh[i], ""); from != "" {
			return v, from
		}
	}
	return def, ""
}

// valueOr — trimovaná hodnota z lookup, alebo def ak neprítomná/prázdna; druhá
// návratová hodnota = meno premennej, ktorá hodnotu dodala ("" = def).
func valueOr(lookup func(string) (string, bool), name, def string) (string, string) {
	v, ok := lookup(name)
	if v = strings.TrimSpace(v); !ok || v == "" {
		return def, ""
	}
	return v, name
}

// Chain — reťaz role (prázdna rola → nil, caller padá na single-model Complete).
func (c Chains) Chain(r Role) Chain {
	if c.m == nil {
		return nil
	}
	return c.m[r]
}

// Map — kópia role→reťaz mapy (cmd wiring pre agentloop.Config.ModelChains).
func (c Chains) Map() map[Role]Chain {
	out := make(map[Role]Chain, len(c.m))
	for _, r := range All() {
		out[r] = c.m[r]
	}
	return out
}

// QuorumCollisionGuaranteed — deterministická kolízna garancia kvóra
// (§2.3b, frozen spec requirement D5; #204 note 8341 item 3): verifikátor MUSÍ
// bežať na inom modeli než producent reportu (lead primár). Kolízia je
// garantovaná LEN keď KAŽDÝ člen verify reťaze je lead primár — vtedy nech
// beží ktorýkoľvek člen (primár aj fallbacky), verifikátor pristane na
// producentskom modeli. Jeden nekolízny člen (typicky primár) znamená, že
// verifier má na čom bežať → (false, "") a runtime precheck kvórum NESKIPNE.
// Vtedy startup admin warning nezasahuje; runtime kvórum
// degraduje na citation-gate-only len pri skutočnej all-member kolízii
// (requirement out of scope). (true, model) keď garantovaná, inak (false, "").
//
// Pure metadata detekcia — NEnahrádza runtime requirement verifikáciu, len odhalí
// config, ktorý kolíziu nevyhnutne spôsobí.
func (c Chains) QuorumCollisionGuaranteed() (bool, string) {
	producer := c.Chain(RoleLead).Primary()
	verify := c.Chain(RoleVerify)
	if producer == "" || len(verify) == 0 {
		return false, ""
	}
	for _, m := range verify {
		if strings.TrimSpace(m) != producer {
			return false, ""
		}
	}
	return true, producer
}

// Validate — každý člen reťaze musí byť prítomný v available (z /v1/models pre
// daný gnothective key). Chyba menuje env premennú + rolu (requirement fail-fast
// „config: <MENO> …"); pri dedenej hodnote (verify → search) menuje premennú,
// ktorá ju skutočne dodala, aby operátor nehľadal nenastavenú premennú.
// collect-all, aby operátor opraví celú ConfigMap na pass. Navyše validuje
// generačnú maticu (ValidateGenerationConfigs, S1: temperature ∈
// [0,1], 0.0 zakázaná) — chain-membership kontrola ostáva nezmenená (existujúce
// správanie, vrátane error textu, zachované).
func (c Chains) Validate(available []string) error {
	avail := make(map[string]struct{}, len(available))
	for _, m := range available {
		avail[strings.TrimSpace(m)] = struct{}{}
	}
	var errs []error
	for _, r := range All() {
		names := roleEnv[r]
		for i, model := range c.Chain(r) {
			if _, ok := avail[model]; ok {
				continue
			}
			name := names[i]
			if src := c.src[r][i]; src != "" {
				name = src
			}
			errs = append(errs, fmt.Errorf("config: %s (role %s) model %q not present in /v1/models", name, r, model))
		}
	}
	if gerr := ValidateGenerationConfigs(); gerr != nil {
		errs = append(errs, gerr)
	}
	return errors.Join(errs...)
}

// maxModelsResp — horná hranica čítaného /v1/models tela (1 MiB).
const maxModelsResp = 1 << 20

// modelsListWire — /v1/models odpoveď (OpenAI/LiteLLM tvar: {data:[{id}]  }).
type modelsListWire struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// FetchAvailableModels — GET <baseURL>/v1/models s auth (Bearer key), vráti
// zoznam dostupných model-id. modelconfig ostáva bezconfigový (http = stdlib).
// Chyba: transport/non-2xx/malformed → caller (cmd) ju zobrazí fail-fast.
func FetchAvailableModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey) // key len v hlavičke
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10)); _ = resp.Body.Close() }()
	raw, err := httpfetch.ReadBounded(resp.Body, maxModelsResp)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET /v1/models: status %d", resp.StatusCode)
	}
	var w modelsListWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("GET /v1/models: malformed body: %v", err)
	}
	ids := make([]string, 0, len(w.Data))
	for _, d := range w.Data {
		if s := strings.TrimSpace(d.ID); s != "" {
			ids = append(ids, s)
		}
	}
	return ids, nil
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: RoleVerify default {mimo-2.6-flash, glm-5.3-flash} — lead primár mimo reťaze; QuorumCollisionGuaranteed all-members semantika)
