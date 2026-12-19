package reportgen

// Report generator (requirement): human markdown + machine report.json per
// §2.4 (+ requirement rozšírenia degraded/data_coverage/claims/problem).
//
// Tri čisté funkcie (žiadny store/store-import — D5 layering; vstupné dáta
// prúdia ako agentloop typy):
//   - GenerateMarkdown(report) — human-readable markdown (nikdy-prázdny).
//   - ValidateReport(jsonBytes) — validácia report.json proti vstavanej JSON
//     Schéme (github.com/santhosh-tekuri/jsonschema/v6, minimálna závislosť,
//     už prítomná v go.mod ako nepriama; binding AK requirement "validácia json
//     schemou"). Schéma REJECT-uje claim bez evidence_ids, ACCEPT-uje validný
//     report.
//   - ComputeDataCoverage(sources) — deterministický ratio = ok/attempted z
//     distinct toolov so statusom ok|error|skipped (unit-test s fake riadkami).
//
// Nikdy-prázdna garancia (F-402/F-303): generator produkuje validný report z
// parzialeho stavu (budget exhausted) — hypotheses/claims môžu byť prázdne,
// schéma ostáva validná, degraded cesta označí summary.

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// reportSchema — vstavaná JSON Schema (draft 2020-12) pre report.json, kanonický
// tvar §2.4 + requirement polia. Podmienky
//   - required top-level: root_cause (v ňom statement minLength 1), degraded,
//     data_coverage (v ňom ratio 0..1 + sources).
//   - claims[].evidence_ids je required + minItems 1 → claim BEZ evidence_ids
//     (alebo s prázdnym poľom) VALIDÁCIU PADNE (binding AK: "každý claim má
//     evidence_ids"). Prázdny claims[] je validný (žiadny claim na validáciu).
//   - všetky ostatné polia sú properties-bez-required → never-empty report z
//     parzialeho stavu schému spĺňa.
//   - degraded_kind (review finding #218 nález 8/D2): additive diskriminátor významu
//     `degraded` — NIE required (staré reporty kľúč nemajú a validujú, D2);
//     bounded enum dokumentovaný v agentloop.DegradedKind*:
//     quorum_chain_collision | verifier_unsupported_rejection |
//     verifier_degraded | verifier_failed | budget_exhausted.
//   - confidence_adjusted / confidence_reason (review finding #218 nález 6/AK-6)
//     additive anotácia deterministickej penalizácie confidence pri downgrade
//     verdiktu — NIE required (staré reporty kľúče nemajú a validujú).
//   - tool_call_ledger (review finding #218 nález 5/AK-5): kniha tool callov —
//     per-kind counters vs budget_used.tool_calls vs evidence riadky. NIE
//     required (staré reporty kľúč nemajú a validujú; omitempty na strane
//     FinalReport). difference_reasons nesie const triedy rezídua.
//   - data_limited_sources provenance (review finding #218 nález 1/AK-1): enum sa
//     rozšíril o tool_errors | empty_rate | elimination_datasource (nové legy
//     flagu: E14 tool errory s počtom, empty-rate s podielom, datasource
//     menovaný v eliminácii). count/rate sú voliteľné — staré
//     attempt|heuristic entries validujú bez nich (D2 precedent).
//   - budget_attribution (review finding #252 AK-4): structured atribúcia vyčerpaného
//     shared capu (tripped_cap enum tool_calls|tokens + used/max páry +
//     tokens_rejected/responses_rejected). NIE required — plní ju len
//     synthesizeReport pri budget stalte; iné reporty kľúč nemajú a validujú.
//     budget_used dokumentuje aj overshoot kľúče tokens_rejected/
//     responses_rejected (additive, snake_case tagy na BudgetUsed).
const reportSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "title": "Gnothective investigation report",
  "type": "object",
  "required": ["root_cause", "degraded", "data_coverage"],
  "properties": {
    "problem": {
      "type": "object",
      "properties": {
        "id": {"type": "string"},
        "title": {"type": "string"},
        "fingerprint": {"type": "string"},
        "severity": {"type": "string"},
        "first_seen": {"type": "string"},
        "recurrence_count": {"type": "integer", "minimum": 0}
      }
    },
    "root_cause": {
      "type": "object",
      "required": ["status", "statement"],
      "properties": {
        "status": {"type": "string", "enum": ["PROVEN", "ELIMINATED_ALL", "UNRESOLVED", "UNPROVEN", "POTENTIAL_CANDIDATE"]},
        "statement": {"type": "string", "minLength": 1},
        "confidence": {"type": "number", "minimum": 0.0, "maximum": 1.0},
        "evidence_ids": {"type": ["array", "null"], "items": {"type": "string"}}
      }
    },
    "degraded": {"type": "boolean"},
    "degraded_kind": {"type": "string"},
    "verdict_reason": {"type": "string"},
    "confidence_adjusted": {"type": "boolean"},
    "confidence_reason": {"type": "string"},
    "layers_conflict": {"type": "boolean"},
    "unverified_claims": {"type": "boolean"},
    "citation_failures": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "claim_index": {"type": "integer"},
          "evidence_id": {"type": "string"},
          "kind": {"type": "string"},
          "quote": {"type": "string"}
        }
      }
    },
    "data_limited": {"type": "boolean"},
    "data_limited_sources": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["name", "provenance"],
        "properties": {
          "name": {"type": "string"},
          "provenance": {"type": "string", "enum": ["attempt", "heuristic", "tool_errors", "empty_rate", "elimination_datasource"]},
          "count": {"type": "integer", "minimum": 0},
          "rate": {"type": "number", "minimum": 0.0, "maximum": 1.0}
        }
      }
    },
    "tool_call_ledger": {
      "type": "object",
      "properties": {
        "budget_total": {"type": "integer", "minimum": 0},
        "real_tool_calls": {"type": "integer", "minimum": 0},
        "skipped_calls": {"type": "integer", "minimum": 0},
        "refetch_calls": {"type": "integer", "minimum": 0},
        "unknown_tool_attempts": {"type": "integer", "minimum": 0},
        "verifier_calls": {"type": "integer", "minimum": 0},
        "agent_calls": {"type": "integer", "minimum": 0},
        "evidence_rows": {"type": "integer", "minimum": 0},
        "seed_rows": {"type": "integer", "minimum": 0},
        "difference": {"type": "integer", "minimum": 0},
        "difference_reasons": {"type": "array", "items": {"type": "string"}}
      }
    },
    "data_coverage": {
      "type": "object",
      "required": ["ratio", "sources"],
      "properties": {
        "ratio": {"type": "number", "minimum": 0.0, "maximum": 1.0},
        "sources": {
          "type": "array",
          "items": {
            "type": "object",
            "required": ["tool", "status"],
            "properties": {
              "tool": {"type": "string"},
              "status": {"type": "string", "enum": ["ok", "empty", "error", "skipped"]}
            }
          }
        }
      }
    },
    "hypotheses": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "text", "status"],
        "properties": {
          "id": {"type": "string"},
          "text": {"type": "string"},
          "status": {"type": "string"},
          "evidence_ids": {"type": ["array", "null"], "items": {"type": "string"}},
          "elimination_reason": {"type": "string"}
        }
      }
    },
    "claims": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["text", "evidence_ids"],
        "properties": {
          "text": {"type": "string"},
          "evidence_ids": {"type": "array", "items": {"type": "string"}, "minItems": 1}
        }
      }
    },
    "history": {
      "type": "object",
      "properties": {
        "first_seen": {"type": "string"},
        "recurrence_pattern": {"type": "string"},
        "timeline": {"type": ["array", "null"], "items": {"type": "string"}}
      }
    },
    "proposed_solution": {
      "type": "object",
      "properties": {
        "steps": {"type": ["array", "null"], "items": {"type": "string"}},
        "risk": {"type": "string"},
        "verification_plan": {"type": ["array", "null"], "items": {"type": "string"}}
      }
    },
    "open_questions": {"type": ["array", "null"], "items": {"type": "string"}},
    "budget_used": {
      "type": "object",
      "properties": {
        "tool_calls": {"type": "integer"},
        "tokens": {"type": "integer"},
        "wall_clock_s": {"type": "number"},
        "tokens_rejected": {"type": "integer"},
        "responses_rejected": {"type": "integer"}
      }
    },
    "budget_attribution": {
      "type": "object",
      "properties": {
        "tripped_cap": {"type": "string", "enum": ["tool_calls", "tokens"]},
        "tool_calls_used": {"type": "integer"},
        "tool_calls_max": {"type": "integer"},
        "tokens_used": {"type": "integer"},
        "tokens_max": {"type": "integer"},
        "tokens_rejected": {"type": "integer"},
        "responses_rejected": {"type": "integer"},
        "stall_reason": {"type": "string"}
      }
    }
  }
}`

// ValidateReport — validuj report.json (surové bajty) proti vstavanej Schéme.
// Návrat: nil = validný; chyba = dôvod nevalidnosti (vrátane malformed JSON).
// Pure + deterministická; schéma je compile-time konštanta (Compile pre-behne
// len raz cez reportValidator).
func ValidateReport(jsonBytes []byte) error {
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(jsonBytes))
	if err != nil {
		return fmt.Errorf("reportgen: report.json is not valid JSON: %w", err)
	}
	return reportValidator.Validate(inst)
}

// reportValidator — raz skompilovaná Schéma (schema.Compile je drahá; držíme
// globálnu inštanciu). init panik-uje len ak by sa reportSchema stala neplatnou
// Schémou (vývojová chyba, nie runtime dáta).
var reportValidator *jsonschema.Schema

func init() {
	c := jsonschema.NewCompiler()
	if err := c.AddResource("report.json", mustUnmarshalSchema()); err != nil {
		panic(fmt.Errorf("reportgen: add schema resource: %w", err))
	}
	sch, err := c.Compile("report.json")
	if err != nil {
		panic(fmt.Errorf("reportgen: compile schema: %w", err))
	}
	reportValidator = sch
}

func mustUnmarshalSchema() any {
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(reportSchema))
	if err != nil {
		panic(fmt.Errorf("reportgen: embedded schema is not valid JSON: %w", err))
	}
	return v
}

// GenerateMarkdown — human-readable markdown z reportu (F-402). Vždy nenulový
// výstup (začína "# Investigative Report"); degraded cesta dostane viditeľný
// banner; budget-exhausted/degraded path je označená v summary. Sekcie
// renderujú privátne write* wrappery — poradie volaní aj výstupné bajty sú
// identické s pôvodným monolitickým telom (advisory gocognit/nestif parity).
func GenerateMarkdown(report agentloop.FinalReport) string {
	var b strings.Builder
	b.WriteString("# Investigative Report\n\n")

	// Degraded banner (quorum degraded, F-404 — producent requirement).
	if report.Degraded {
		writeDegradedBanner(&b)
	}

	// Data-limited note (S3): report vznikol s obmedzenou sadou
	// nástrojov — viditeľná poznámka so zoznamom zdrojov (name + provenance).
	// Gate len na DataLimited (v1.1 flag := len(sources)>0; legacy tvar
	// false + neprázdne sources sa zámerne nerenderuje).
	if report.DataLimited {
		writeDataLimitedNote(&b, report.DataLimitedSources)
	}

	writeProblem(&b, report.Problem)
	writeRootCause(&b, report.RootCause)
	writePotentialRivals(&b, report.PotentialRivals)
	writeVerdictReason(&b, report.VerdictReason)
	writeDataCoverage(&b, report.DataCoverage)
	writeHypotheses(&b, report.Hypotheses)
	writeClaims(&b, report.Claims)
	writeHistory(&b, report.History)
	writeProposedSolution(&b, report.ProposedSolution)
	writeOpenQuestions(&b, report.OpenQuestions)
	writeBudgetUsed(&b, report.BudgetUsed)

	// Nikdy-prázdna poznámka: budget-exhausted / degraded path.
	if report.Degraded || looksSynthesized(report.RootCause) {
		writePartialStateNote(&b)
	}

	return b.String()
}

// writeDataLimitedNote — viditeľná poznámka pre beh s obmedzenou sadou
// nástrojov (S3): renderuje sa LEN keď report.DataLimited == true
// (guard v GenerateMarkdown). Prázdne sources → len veta; so sources → veta
// s menami toolov + zoznam `name` (provenance) pod ňou.
func writeDataLimitedNote(b *strings.Builder, sources []agentloop.DataLimitedSource) {
	if len(sources) == 0 {
		b.WriteString("> ⚠️ **DATA LIMITED** — the run had a restricted tool set; " +
			"the conclusion is based on the available sources.\n\n")
		return
	}
	names := make([]string, 0, len(sources))
	for _, s := range sources {
		names = append(names, "`"+s.Name+"`")
	}
	b.WriteString("> ⚠️ **DATA LIMITED** — the run had a restricted tool set (without " +
		strings.Join(names, ", ") + "); the conclusion is based on the available sources.\n")
	for _, s := range sources {
		fmt.Fprintf(b, "> - `%s` — provenance: %s\n", s.Name, orDash(s.Provenance))
	}
	b.WriteString("\n")
}

// writeDegradedBanner — viditeľný banner pre degradované kvórum (F-404).
func writeDegradedBanner(b *strings.Builder) {
	b.WriteString("> ⚠️ **DEGRADED VERIFICATION** — this report was produced under a degraded quorum; " +
		"the conclusion is provisional and requires review.\n\n")
}

// writeProblem — hlavička Problem + title + meta riadky; prázdny Problem (bez
// Title ani ID) sekciu negeneruje (guard je De Morganova inverzia pôvodnej
// podmienky — identické správanie).
func writeProblem(b *strings.Builder, p agentloop.Problem) {
	if p.Title == "" && p.ID == "" {
		return
	}
	b.WriteString("## Problem\n\n")
	if p.Title != "" {
		b.WriteString("**" + p.Title + "**\n\n")
	}
	meta := problemMeta(p)
	if len(meta) > 0 {
		b.WriteString(strings.Join(meta, "  \n") + "\n\n")
	}
}

// problemMeta — meta páry problem sekcie v pôvodnom poradí (id, fingerprint,
// severity, first_seen, recurrence_count).
func problemMeta(p agentloop.Problem) []string {
	var meta []string
	if p.ID != "" {
		meta = append(meta, "id: "+p.ID)
	}
	if p.Fingerprint != "" {
		meta = append(meta, "fingerprint: "+p.Fingerprint)
	}
	if p.Severity != "" {
		meta = append(meta, "severity: "+p.Severity)
	}
	if p.FirstSeen != "" {
		meta = append(meta, "first_seen: "+p.FirstSeen)
	}
	if p.RecurrenceCount != 0 {
		meta = append(meta, fmt.Sprintf("recurrence_count: %d", p.RecurrenceCount))
	}
	return meta
}

// writeRootCause — status/confidence/evidence bullety + statement. Status
// bullet práve JEDEN (requirement #34 fix): prázdny status = žiadny bullet, inak by
// sa **Status** emitoval dvakrát (unconditional riadok + if/else).
func writeRootCause(b *strings.Builder, rc agentloop.RootCause) {
	b.WriteString("## Root Cause\n\n")
	if rc.Status != "" {
		fmt.Fprintf(b, "- **Status:** %s\n", rc.Status)
	}
	fmt.Fprintf(b, "- **Confidence:** %s\n", fmtConf(rc.Confidence))
	fmt.Fprintf(b, "- **Evidence:** %s\n", joinIDs(rc.EvidenceIDs))
	b.WriteString("\n")
	if strings.TrimSpace(rc.Statement) != "" {
		b.WriteString(rc.Statement + "\n\n")
	}
}

// writePotentialRivals — review finding: sekcia chýbajúcich protidôkazov
// POTENTIAL_CANDIDATE reportu. Renderuje sa IBA keď report nesie rivals payload
// (iné statusy pole nemajú → žiadna sekcia, zero-diff starých reportov).
func writePotentialRivals(b *strings.Builder, rivals []agentloop.PotentialRival) {
	if len(rivals) == 0 {
		return
	}
	b.WriteString("## Potential Rivals\n\n")
	for _, r := range rivals {
		fmt.Fprintf(b, "- **Hypothesis %s** — missing %s: %s\n", r.HypothesisID, r.MissingRole, r.NextStep)
	}
	b.WriteString("\n")
}

// writeVerdictReason — sekcia Verdict Reason: human-readable
// dôvod engine-downgrade ciest verdiktu (quorum disagreement, phantom claims,
// no-citations). Renderuje sa IBA keď report nesie VerdictReason — prázdny
// negeneruje sekciu žiadnu (behavior-preserving oproti reportom bez poľa).
func writeVerdictReason(b *strings.Builder, reason string) {
	if strings.TrimSpace(reason) == "" {
		return
	}
	b.WriteString("## Verdict Reason\n\n")
	b.WriteString(reason + "\n\n")
}

// writeDataCoverage — ratio (ok/pokusy) + zoznam pokusov o zdroje so statusom.
// Pomer je overiteľný z výpisu: countOK(sources)/len(sources) == ratio (issue
// #207 D2 — prázdne a chybové evidences sa ako ok nepočítajú).
func writeDataCoverage(b *strings.Builder, dc agentloop.DataCoverage) {
	b.WriteString("## Data Coverage\n\n")
	fmt.Fprintf(b, "- **Ratio:** %.2f (%d/%d sources `ok`)\n",
		dc.Ratio, countOK(dc.Sources), len(dc.Sources))
	for _, s := range dc.Sources {
		fmt.Fprintf(b, "  - `%s`: %s\n", orDash(s.Tool), orDash(s.Status))
	}
	b.WriteString("\n")
}

// writeHypotheses — zoznam hypotéz s evidence/elimination; prázdny zoznam →
// explicitná poznámka (nikdy-prázdna sekcia).
func writeHypotheses(b *strings.Builder, hs []agentloop.Hypothesis) {
	b.WriteString("## Hypotheses\n\n")
	if len(hs) == 0 {
		b.WriteString("_No hypotheses recorded._\n\n")
		return
	}
	for _, h := range hs {
		fmt.Fprintf(b, "- **%s** [%s]: %s", orDash(h.ID), orDash(h.Status), orDash(h.Text))
		if len(h.EvidenceIDs) > 0 {
			b.WriteString(" (evidence: " + joinIDs(h.EvidenceIDs) + ")")
		}
		if strings.TrimSpace(h.EliminationReason) != "" {
			b.WriteString(" — " + h.EliminationReason)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
}

// writeClaims — zoznam claimov s citáciami; prázdny zoznam → explicitná
// poznámka.
func writeClaims(b *strings.Builder, cls []agentloop.Claim) {
	b.WriteString("## Claims\n\n")
	if len(cls) == 0 {
		b.WriteString("_No claims asserted._\n\n")
		return
	}
	for _, cl := range cls {
		fmt.Fprintf(b, "- %s (evidence: %s)\n", orDash(cl.Text), joinIDs(cl.EvidenceIDs))
	}
	b.WriteString("\n")
}

// writeHistory — first_seen/recurrence_pattern + timeline položky.
func writeHistory(b *strings.Builder, h agentloop.History) {
	b.WriteString("## History\n\n")
	fmt.Fprintf(b, "- first_seen: %s\n", orDash(h.FirstSeen))
	fmt.Fprintf(b, "- recurrence_pattern: %s\n", orDash(h.RecurrencePattern))
	if len(h.Timeline) > 0 {
		for _, t := range h.Timeline {
			fmt.Fprintf(b, "  - %s\n", t)
		}
	}
	b.WriteString("\n")
}

// writeProposedSolution — číslované kroky + risk + verification plan.
func writeProposedSolution(b *strings.Builder, ps agentloop.ProposedSolution) {
	b.WriteString("## Proposed Solution\n\n")
	for _, step := range ps.Steps {
		fmt.Fprintf(b, "1. %s\n", step)
	}
	fmt.Fprintf(b, "\n**Risk:** %s\n\n", orDash(ps.Risk))
	b.WriteString("**Verification plan:**\n")
	if len(ps.VerificationPlan) == 0 {
		b.WriteString("_none_\n\n")
		return
	}
	for _, v := range ps.VerificationPlan {
		fmt.Fprintf(b, "- %s\n", v)
	}
	b.WriteString("\n")
}

// writeOpenQuestions — zoznam otázok; prázdny zoznam → explicitná poznámka.
func writeOpenQuestions(b *strings.Builder, qs []string) {
	b.WriteString("## Open Questions\n\n")
	if len(qs) == 0 {
		b.WriteString("_none_\n\n")
		return
	}
	for _, q := range qs {
		fmt.Fprintf(b, "- %s\n", q)
	}
	b.WriteString("\n")
}

// writeBudgetUsed — spotreba rozpočtu (AK requirement).
func writeBudgetUsed(b *strings.Builder, bu investigate.BudgetUsed) {
	b.WriteString("## Budget Used\n\n")
	fmt.Fprintf(b, "- tool calls: %d\n- tokens: %d\n- wall clock: %s\n",
		bu.ToolCalls, bu.Tokens, fmtSec(bu.WallClockS))
	b.WriteString("\n")
}

// writePartialStateNote — pätička pre budget-exhausted / degraded path.
func writePartialStateNote(b *strings.Builder) {
	b.WriteString("---\n\n")
	b.WriteString("_This report was generated from a partial state (budget exhausted / degraded " +
		"verification). Hypotheses and conclusions may be incomplete; re-investigation with a " +
		"renewed budget is recommended._\n")
}

// ComputeDataCoverage — deterministický výpočet coverage z POKUSOV o zdroje.
// Vstup: jeden záznam na attemptovanú evidenciu (tool + status). ratio =
// ok/pokusy; `empty` (zdroj nič nevrátil), `error` (tool call zlyhal) ani
// `skipped` sa ako ok nepočítajú (D2, note 7371: pôvodné
// dedup-podľa-tool + natvrdo `ok` stavalo ratio 1.0 aj nad prázdnymi
// evidencami). sources[] nesie VŠETKY pokusy zoradené (tool, status) — pomer
// musí byť z výstupu overiteľný. Prázdny vstup → ratio 0 a sources=[] (nikdy
// null).
func ComputeDataCoverage(sources []agentloop.DataCoverageSource) agentloop.DataCoverage {
	attempts := make([]agentloop.DataCoverageSource, 0, len(sources))
	for _, s := range sources {
		if s.Tool == "" {
			continue // tool bez mena nie je zdroj; preskoč (deterministické)
		}
		attempts = append(attempts, s)
	}
	sort.Slice(attempts, func(i, j int) bool {
		if attempts[i].Tool != attempts[j].Tool {
			return attempts[i].Tool < attempts[j].Tool
		}
		return attempts[i].Status < attempts[j].Status
	})
	ok := countOK(attempts)
	ratio := 0.0
	if len(attempts) > 0 {
		ratio = float64(ok) / float64(len(attempts))
	}
	return agentloop.DataCoverage{
		Ratio:   ratio,
		Sources: attempts,
	}
}

// --- helpers ---

func countOK(sources []agentloop.DataCoverageSource) int {
	n := 0
	for _, s := range sources {
		if s.Status == agentloop.CoverageStatusOK {
			n++
		}
	}
	return n
}

// looksSynthesized — heuristika, že report je never-empty syntetizovaný report
// po budget/turn exhauste (prázdny root_cause statement + UNRESOLVED). Poznámka
// sa zobrazí aj pri degraded, takže heuristika je len doplnková.
func looksSynthesized(rc agentloop.RootCause) bool {
	return strings.TrimSpace(rc.Statement) == "" && (rc.Status == "" || rc.Status == agentloop.StatusUnresolved)
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func joinIDs(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

func fmtConf(c float64) string {
	return fmt.Sprintf("%.2f", c)
}

func fmtSec(s int64) string {
	return fmt.Sprintf("%ds", s)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
