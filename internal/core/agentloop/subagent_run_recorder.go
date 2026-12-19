package agentloop

// Sub-agent run meranie + štruktúrovaný rámec úlohy (review finding
// §E4.3 + §E4.5 + §8 D4). Dve veci v jednom súbore, lebo sú to dve strany
// toho istého kontraktu:
//
//  1. MERACÍ SEAM (D4 majiteľa): každý sub-agentný beh sa meria —
//     gnothective_subagent_calls_total{type,outcome},
//     gnothective_subagent_evidence_cited_total,
//     gnothective_subagent_steps_used a gnothective_subagent_tokens (per-run).
//     20 krokov (2,5× pôvodných 8) zvyšuje nákladové riziko R-46; bez merania
//     by nebolo z čoho rozhodnúť návrat capu na 12, takže meranie je
//     podmienkou samotného zvýšenia capu, nie bonus.
//  2. ŠTRUKTÚROVANÝ RÁMEC ÚLOHY {hypothesis, refute_with, window}: lead ho
//     posiela v call_agent args, render je deterministický a validovaný
//     (bounded hodnoty), takže sub-agent dostane presne to, čo lead myslel —
//     nie voľnú prózu, z ktorej si musí domýšľať, čo sa falsifikuje.
//
// agentloop nesmie importovať telemetry (vrstvenie §4.5) — cmd adaptér
// napojí rozhranie na kontraktové inštrumenty (rovnaká kultúra ako
// EliminationRepairRecorder / CitationRepairRecorder / LLMEmptyOutputRecorder).

import (
	"context"
	"strings"
)

// Bounded outcome slovník pre gnothective_subagent_calls_total{outcome}
// (§E4.5). Kardinalita je fixná — štyri hodnoty, žiadny free-text
//   - ok — beh skončil finálnym reportom a priniesol ≥ 1 evidence_id;
//   - rejected — beh skončil bez jediného evidence_id, teda nemá čo citovať
//     (§E4 edge case: prázdny výsledok sa počíta ako „none", NIKDY ako
//     protidôkaz — outcome to drží merateľne);
//   - error — beh terminoval hard errorom (whitelist/fork-bomb guard, parse,
//     per-call cap, LLM/transport);
//   - step_cap — beh vyčerpal vlastný strop krokov bez finálneho reportu
//     (syntetizovaný summary; D4 práve tento podiel rozhoduje o cap 20 vs 12).
const (
	// SubAgentOutcomeOK — finálny report + ≥ 1 evidence_id.
	SubAgentOutcomeOK = "ok"
	// SubAgentOutcomeRejected — beh bez jediného evidence_id (nemá čo citovať).
	SubAgentOutcomeRejected = "rejected"
	// SubAgentOutcomeError — hard error terminujúci sub-agenta.
	SubAgentOutcomeError = "error"
	// SubAgentOutcomeStepCap — vyčerpaný strop krokov bez finálneho reportu.
	SubAgentOutcomeStepCap = "step_cap"
)

// SubAgentRunRecorder — metrický seam jedného sub-agentného behu (review finding
// §E4.5 + §8 D4). JEDNA observácia na beh (nie na krok)
// počet krokov a tokenov sú per-run rozdelenie, ktoré práve rozhoduje
// o osude capu 20.
//
// taskType je bounded (search/analyze/verify — hodnoty SubAgentType), outcome
// je bounded (SubAgentOutcome*), steps/tokens/evidenceCited sú celočíselné
// miery behu. Recorder NESMIE meniť rozhodovanie loopu (žiadny error sa
// nepropaguje) — je to čisto observačný chokepoint.
type SubAgentRunRecorder interface {
	// RecordSubAgentRun — +1 beh pre {taskType, outcome} a záznam mier behu.
	RecordSubAgentRun(ctx context.Context, taskType, outcome string, steps, tokens, evidenceCited int)
}

// subAgentRunStats — per-run akumulátor mier sub-agenta (D4). Drží sa mimo
// subAgentStepVars, lebo patrí behu, nie jednému kroku; do step vars sa
// odovzdáva pointer, aby token accounting nemusel meniť signatúry stepu.
type subAgentRunStats struct {
	steps  int
	tokens int
}

// subAgentRunOutcome — deterministická klasifikácia výsledku behu (bounded
// slovník vyššie). Precedencia je zámerná: hard error je najsilnejší signál,
// prázdny výsledok je „none" (nikdy protidôkaz), až potom vyčerpaný strop.
func subAgentRunOutcome(evidence []string, runErr error, exhausted bool) string {
	switch {
	case runErr != nil:
		return SubAgentOutcomeError
	case len(evidence) == 0:
		return SubAgentOutcomeRejected
	case exhausted:
		return SubAgentOutcomeStepCap
	default:
		return SubAgentOutcomeOK
	}
}

// Menovky štruktúrovanej úlohy (§E4.3): lead ich posiela v call_agent
// args, render ich zloží do deterministického bloku pred voľný task text.
const (
	// subAgentTaskFieldHypothesis — tvrdenie, ktoré má sub-agent vyvrátiť.
	subAgentTaskFieldHypothesis = "hypothesis"
	// subAgentTaskFieldRefuteWith — konkrétny protidôkaz, ktorý ho má vyvrátiť.
	subAgentTaskFieldRefuteWith = "refute_with"
	// subAgentTaskFieldWindow — časové okno dopytu (napr. "15m", "2h").
	subAgentTaskFieldWindow = "window"
)

// subAgentTaskValueMaxLen — strop jednej hodnoty štruktúrovanej úlohy. Drží
// render bounded (prompt-injection hygiena: žiadne viacriadkové/obrovské
// vstupy od leada) a zároveň nie je nový config knob.
const subAgentTaskValueMaxLen = 200

// boundedTaskField — jedna validovaná hodnota štruktúrovanej úlohy. Vracia ""
// pre chýbajúce/prázdne/nevalidné hodnoty; validácia je zámerne konzervatívna
// (single-line printable ASCII bez riadiacich znakov, ≤ subAgentTaskValueMaxLen),
// takže nevalidný vstup sa ZAHODÍ (render ostane čitateľný), nie aby beh zlyhal.
func boundedTaskField(args map[string]any, key string) string {
	raw := strings.TrimSpace(argString(args, key))
	if raw == "" || len(raw) > subAgentTaskValueMaxLen {
		return ""
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "" // riadiaci znak / viacriadkový vstup = nevalidný
		}
	}
	return raw
}

// renderSubAgentTask — zloží deterministický štruktúrovaný rámec
// {hypothesis, refute_with, window} pred voľný task text (§E4.3).
// Single-source: render je jediné miesto, kde sa menovky objavia, takže
// zmena menovky je jedna editácia (nie tri).
//
// No-op guarantee: žiadne použiteľné pole → vráti task BYTE-IDENTICKY
// (dnešné správanie pre lead, ktorý štruktúru neposiela).
func renderSubAgentTask(task string, args map[string]any) string {
	var b strings.Builder
	wrote := false
	for _, key := range [...]string{
		subAgentTaskFieldHypothesis, subAgentTaskFieldRefuteWith, subAgentTaskFieldWindow,
	} {
		value := boundedTaskField(args, key)
		if value == "" {
			continue
		}
		b.WriteString(key)
		b.WriteString(": ")
		b.WriteString(value)
		b.WriteString("\n")
		wrote = true
	}
	if !wrote {
		return task
	}
	if task == "" {
		return b.String()
	}
	return b.String() + "\n" + task
}

// recordSubAgentRun — nil-safe most z loopu na recorder (nil-seam kultúra: beh
// bez metriky je byte-identický). Volá sa z defer v runSubAgentLoop, takže
// pokrýva VŠETKY tri exity (final_report, hard error, vyčerpaný strop) — inak
// by práve najdrahšie behy (step_cap) z merania vypadli.
func (l *AgentLoop) recordSubAgentRun(ctx context.Context, t SubAgentType, evidence []string, stats *subAgentRunStats, runErr error, exhausted bool) {
	if l.subAgentRunRec == nil {
		return
	}
	steps, tokens := 0, 0
	if stats != nil {
		steps, tokens = stats.steps, stats.tokens
	}
	outcome := subAgentRunOutcome(evidence, runErr, exhausted)
	l.subAgentRunRec.RecordSubAgentRun(ctx, string(t), outcome, steps, tokens, len(sortedUnique(evidence)))
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
