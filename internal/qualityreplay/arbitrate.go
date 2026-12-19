// Package qualityreplay — slepá arbitráž zmrazeného korpusu (review finding, GitLab
// S-M2; AK-3 „arbitrážny protokol spustiteľný jedným príkazom
// výstup štruktúrovaný (3 otázky oddelene)“).
//
// Protokol je ZÁMERNE oddelený od replayu: replay je deterministický a beží v
// CI, arbitráž je offline ops nástroj s LLM (nedeterministická, sieťová) — do CI
// sa NIKDY nezapája. Preto tento súbor neobsahuje žiadny HTTP klient ani čas:
// model je úzke rozhranie ArbiterModel a wall-clock dodáva volajúci (cmd).
//
// Každá investigácia dostane PLNÝ feed (claims + citované dôkazy + text dôkazov
// + texty hypotéz) BEZ statusov/verdiktov — slepý arbiter nesmie vidieť záver
// reportu. Tri otázky idú ako TRI oddelené volania (nie jedna zlúčená otázka):
// citation_integrity, single_survivor, elimination_counter_evidence; každé
// volanie odpovedá striktným JSON {"pass": bool, "note": string}.
package qualityreplay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// ArbitrationSchemaVersion — verzia tvaru arbitration fixture (rovnaká ako
// S-M1 stub tools/claim-audit/golden/arbitration.json).
const ArbitrationSchemaVersion = 1

// Mená troch oddelených arbitrážnych otázok (AK-3; poradie = poradie volaní).
const (
	QuestionCitationIntegrity          = "citation_integrity"
	QuestionSingleSurvivor             = "single_survivor"
	QuestionEliminationCounterEvidence = "elimination_counter_evidence"
)

// ArbitrateScope — rozsah arbitráže. proven = 100 % PROVEN investigácií
// (požiadavka issue), all = navyše non-PROVEN investigácie (jediná cesta, ako
// zmerať missed_proven_ids a tým M2/M6).
type ArbitrateScope string

const (
	ArbitrateScopeProven ArbitrateScope = "proven"
	ArbitrateScopeAll    ArbitrateScope = "all"
)

// ArbiterModel — úzky port na LLM (jeden prompt → jedna textová odpoveď).
// Produkčný adaptér v cmd obaľuje existujúci agentloop.LiteLLMClient; testy
// používajú fake — žiadne live LLM volanie v testoch ani CI.
type ArbiterModel interface {
	Ask(ctx context.Context, prompt string) (string, error)
}

// ArbiterAnswer — odpoveď na jednu otázku (striktný JSON tvar).
type ArbiterAnswer struct {
	Pass bool   `json:"pass"`
	Note string `json:"note"`
}

// ArbitrationAnswers — tri oddelené odpovede jednej investigácie; JSON kľúče
// sú totožné s menami otázok v arbitration fixture.
type ArbitrationAnswers struct {
	CitationIntegrity          ArbiterAnswer `json:"citation_integrity"`
	SingleSurvivor             ArbiterAnswer `json:"single_survivor"`
	EliminationCounterEvidence ArbiterAnswer `json:"elimination_counter_evidence"`
}

// AllPass — true_proven label: všetky tri otázky pass.
func (a ArbitrationAnswers) AllPass() bool {
	return a.CitationIntegrity.Pass && a.SingleSurvivor.Pass && a.EliminationCounterEvidence.Pass
}

// ArbitrationCounts — počty v aggregate (auditovateľnosť, nie interpretácia).
type ArbitrationCounts struct {
	Entries          int `json:"entries"`
	ProvenEntries    int `json:"proven_entries"`
	NonProvenEntries int `json:"non_proven_entries"`
	TrueProven       int `json:"true_proven"`
	FalseProven      int `json:"false_proven"`
	MissedProven     int `json:"missed_proven"`
	CitationPass     int `json:"citation_integrity_pass"`
	EliminationPass  int `json:"elimination_counter_evidence_pass"`
}

// ArbitrationAggregate — aggregate
// {m1a, m1b, m8, false_proven_ids[], missed_proven_ids[]} + audit provenance.
type ArbitrationAggregate struct {
	M1a             float64           `json:"m1a"`
	M1b             float64           `json:"m1b"`
	M8              float64           `json:"m8"`
	FalseProvenIDs  []string          `json:"false_proven_ids"`
	MissedProvenIDs []string          `json:"missed_proven_ids"`
	Counts          ArbitrationCounts `json:"counts"`
	ParseErrors     int               `json:"parse_errors"`
	Scope           string            `json:"scope"`
	Model           string            `json:"model"`
	CorpusDigest    string            `json:"corpus_digest"`
	ProducedAt      string            `json:"produced_at"`
	// BlindnessNote — korpus v1 neeviduje producentský model reportu; sleposť
	// voči producentovi sa nedá vynútiť, iba zdokumentovať.
	BlindnessNote string `json:"blindness_note,omitempty"`
}

// ArbitrationFile — výstupný fixture: S-M1 Arbitration tvar + aggregate
// rozšírenie (starší loader aggregate ignoruje — spätná kompatibilita).
type ArbitrationFile struct {
	SchemaVersion int                   `json:"schema_version"`
	Note          string                `json:"note"`
	Questions     []string              `json:"questions"`
	Entries       []ArbitrationEntry    `json:"entries"`
	Aggregate     *ArbitrationAggregate `json:"aggregate,omitempty"`
}

// ArbitrateOptions — vstupy protokolu (čisté, bez wall-clocku — ProducedAt
// dodáva volajúci, aby testy vedeli vyrobiť bajtovo stabilný výstup).
type ArbitrateOptions struct {
	Scope         ArbitrateScope
	Limit         int
	Model         string
	ProducerModel string
	SpotCheck     float64
	ProducedAt    string
	// OnParseError — voliteľná diagnostika neparsovateľnej odpovede (nil =
	// ticho). Protokol ostáva BEZ IO: správu vypisuje volajúci (cmd → stderr).
	// Volaná pre každú neparsovateľnú odpoveď; počítanie ParseErrors sa nemení.
	OnParseError func(question, raw string, err error)
}

// ArbitrateResult — výsledok jedného behu protokolu.
type ArbitrateResult struct {
	Entries      []ArbitrationEntry
	Aggregate    ArbitrationAggregate
	SpotCheckIDs []string
	ParseErrors  int
}

const (
	// answerUnparseable — nota pri neparsovateľnej odpovedi (pass=false).
	answerUnparseable = "unparseable response"
	// arbitrationBlindnessNote — korpus v1 neeviduje producentský model.
	arbitrationBlindnessNote = "corpus schema v1 does not record the report-producing model; blindness w.r.t. the producer cannot be enforced — operator must choose GNOT_ARBITER_MODEL different from and stronger than the report producer"
	// arbitrationErrPrefix — jednotný prefix chýb protokolu (S1192).
	arbitrationErrPrefix = "qualityreplay: arbitration: "
)

// ArbitrationQuestionNames — mená otázok v poradí volaní (nová kópia pri
// každom volaní, aby volajúci nemohol mutovať zdieľaný stav).
func ArbitrationQuestionNames() []string {
	return []string{
		QuestionCitationIntegrity,
		QuestionSingleSurvivor,
		QuestionEliminationCounterEvidence,
	}
}

// ParseArbitrateScope — validácia --scope; prázdne = proven (default issue).
func ParseArbitrateScope(raw string) (ArbitrateScope, error) {
	switch strings.TrimSpace(raw) {
	case "", string(ArbitrateScopeProven):
		return ArbitrateScopeProven, nil
	case string(ArbitrateScopeAll):
		return ArbitrateScopeAll, nil
	default:
		return "", fmt.Errorf("unknown scope %q (allowed: proven, all)", raw)
	}
}

// ParseArbitrationAnswers — dekóduje answers JSON späť na typovanú podobu
// (round-trip fixture → loader → metriky/spot-check).
func ParseArbitrationAnswers(raw json.RawMessage) (ArbitrationAnswers, error) {
	var answers ArbitrationAnswers
	if len(raw) == 0 {
		return answers, errors.New("missing answers")
	}
	if err := json.Unmarshal(raw, &answers); err != nil {
		return answers, err
	}
	return answers, nil
}

// MarshalArbitrationFile — bajtovo stabilný marshal fixture (indent + newline;
// rovnaké odpovede + rovnaký ProducedAt = rovnaké bajty).
func MarshalArbitrationFile(file ArbitrationFile) ([]byte, error) {
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("%smarshal: %w", arbitrationErrPrefix, err)
	}
	return append(data, '\n'), nil
}

// Arbitrate — spustí slepú arbitráž nad korpusom. Model sa volá 3× per
// investigácia (oddelené otázky); chyba modelu beh prerušuje (fail-loud, žiadny
// tichý partial výstup).
func (c *Corpus) Arbitrate(ctx context.Context, model ArbiterModel, opts ArbitrateOptions) (ArbitrateResult, error) {
	if model == nil {
		return ArbitrateResult{}, fmt.Errorf("%smodel is not set", arbitrationErrPrefix)
	}
	norm, err := normalizeArbitrateOptions(opts)
	if err != nil {
		return ArbitrateResult{}, err
	}
	selected := c.arbitrationSelection(norm)
	result := ArbitrateResult{Entries: make([]ArbitrationEntry, 0, len(selected))}
	answers := make([]ArbitrationAnswers, 0, len(selected))
	for _, inv := range selected {
		if err := ctx.Err(); err != nil {
			return ArbitrateResult{}, err
		}
		entry, invAnswers, parseErrors, err := arbitrateInvestigation(ctx, model, inv, norm.OnParseError)
		if err != nil {
			return ArbitrateResult{}, err
		}
		result.Entries = append(result.Entries, entry)
		answers = append(answers, invAnswers)
		result.ParseErrors += parseErrors
	}
	result.Aggregate = buildArbitrationAggregate(c, result, answers, norm)
	result.SpotCheckIDs = SpotCheckSample(arbitrationEntryIDs(result.Entries), norm.SpotCheck)
	return result, nil
}

// normalizeArbitrateOptions — defaulty + validácia vstupov (pure).
func normalizeArbitrateOptions(opts ArbitrateOptions) (ArbitrateOptions, error) {
	scope, err := ParseArbitrateScope(string(opts.Scope))
	if err != nil {
		return opts, fmt.Errorf("%s%w", arbitrationErrPrefix, err)
	}
	opts.Scope = scope
	if opts.Limit < 0 {
		return opts, fmt.Errorf("%s--limit must be >= 0 (got %d)", arbitrationErrPrefix, opts.Limit)
	}
	if opts.SpotCheck < 0 || opts.SpotCheck > 1 {
		return opts, fmt.Errorf("%sspot-check must be in range <0,1> (got %v)", arbitrationErrPrefix, opts.SpotCheck)
	}
	opts.Model = strings.TrimSpace(opts.Model)
	if opts.Model == "" {
		return opts, fmt.Errorf("%smodel is not set (GNOT_ARBITER_MODEL)", arbitrationErrPrefix)
	}
	opts.ProducerModel = strings.TrimSpace(opts.ProducerModel)
	if opts.ProducerModel != "" && strings.EqualFold(opts.ProducerModel, opts.Model) {
		return opts, fmt.Errorf("%sarbiter model %q is identical to the report producer — blind arbitration requires a different (stronger) model", arbitrationErrPrefix, opts.Model)
	}
	return opts, nil
}

// arbitrationSelection — zoradený výber investigácií podľa scope + limitu
// (korpus je už zoradený podľa investigation_id v LoadCorpus).
func (c *Corpus) arbitrationSelection(opts ArbitrateOptions) []Investigation {
	selected := make([]Investigation, 0, len(c.Investigations))
	for _, inv := range c.Investigations {
		if opts.Scope == ArbitrateScopeProven && !arbitrationIsProven(inv) {
			continue
		}
		if opts.Limit > 0 && len(selected) >= opts.Limit {
			break
		}
		selected = append(selected, inv)
	}
	return selected
}

// arbitrationIsProven — korpusový verdikt PROVEN (rovnaké pravidlo ako metriky).
func arbitrationIsProven(inv Investigation) bool {
	return inv.Report != nil && inv.Report.RootCauseStatus == verdictProven
}

// arbitrateInvestigation — tri oddelené volania pre jednu investigáciu.
// onParseError (môže byť nil) dostane diagnostiku každej neparsovateľnej
// odpovede; protokol sám nič nevypisuje.
func arbitrateInvestigation(ctx context.Context, model ArbiterModel, inv Investigation, onParseError func(question, raw string, err error)) (ArbitrationEntry, ArbitrationAnswers, int, error) {
	feed := buildBlindFeed(inv)
	prompts := arbitrationPrompts(feed)
	names := ArbitrationQuestionNames()
	var answers ArbitrationAnswers
	targets := []*ArbiterAnswer{
		&answers.CitationIntegrity,
		&answers.SingleSurvivor,
		&answers.EliminationCounterEvidence,
	}
	parseErrors := 0
	for i, prompt := range prompts {
		raw, err := model.Ask(ctx, prompt)
		if err != nil {
			return ArbitrationEntry{}, ArbitrationAnswers{}, parseErrors,
				fmt.Errorf("%s%s (%s): %w", arbitrationErrPrefix, inv.InvestigationID, names[i], err)
		}
		answer, perr := parseArbiterAnswer(raw)
		if perr != nil {
			parseErrors++
			if onParseError != nil {
				onParseError(names[i], raw, perr)
			}
			answer = ArbiterAnswer{Pass: false, Note: answerUnparseable}
		}
		*targets[i] = answer
	}
	rawAnswers, err := json.Marshal(answers)
	if err != nil {
		return ArbitrationEntry{}, ArbitrationAnswers{}, parseErrors,
			fmt.Errorf("%smarshal answers %s: %w", arbitrationErrPrefix, inv.InvestigationID, err)
	}
	entry := ArbitrationEntry{
		InvestigationID: inv.InvestigationID,
		TrueProven:      answers.AllPass(),
		Answers:         rawAnswers,
	}
	return entry, answers, parseErrors, nil
}

// arbitrationPrompts — presne tri otázky (oddelené, žiadne zlúčenie).
func arbitrationPrompts(feed string) []string {
	return []string{
		buildCitationIntegrityPrompt(feed),
		buildSingleSurvivorPrompt(feed),
		buildEliminationCounterEvidencePrompt(feed),
	}
}

// parseArbiterAnswer — robustný parser striktného JSON tvaru. Model môže
// odpovedať s markdown fence alebo okolitou prózou; berieme prvý {…} objekt.
// Chýbajúce pole pass = neparsovateľné (nikdy tichý default true).
func parseArbiterAnswer(raw string) (ArbiterAnswer, error) {
	var wire struct {
		Pass *bool  `json:"pass"`
		Note string `json:"note"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(raw)), &wire); err != nil {
		return ArbiterAnswer{}, err
	}
	if wire.Pass == nil {
		return ArbiterAnswer{}, errors.New("missing pass field")
	}
	return ArbiterAnswer{Pass: *wire.Pass, Note: strings.TrimSpace(wire.Note)}, nil
}

// extractJSONObject — vytiahne prvý {…} blok (fence/próza tolerantné).
func extractJSONObject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	first := strings.Index(trimmed, "{")
	last := strings.LastIndex(trimmed, "}")
	if first < 0 || last <= first {
		return trimmed
	}
	return trimmed[first : last+1]
}

// buildArbitrationAggregate — aggregate
// {m1a, m1b, m8, false_proven_ids[], missed_proven_ids[]} + počty.
func buildArbitrationAggregate(c *Corpus, result ArbitrateResult, answers []ArbitrationAnswers, opts ArbitrateOptions) ArbitrationAggregate {
	agg := ArbitrationAggregate{
		FalseProvenIDs:  []string{},
		MissedProvenIDs: []string{},
		ParseErrors:     result.ParseErrors,
		Scope:           string(opts.Scope),
		Model:           opts.Model,
		CorpusDigest:    c.Digest(),
		ProducedAt:      opts.ProducedAt,
	}
	if opts.ProducerModel == "" {
		agg.BlindnessNote = arbitrationBlindnessNote
	}
	provenTrue := 0
	for i, entry := range result.Entries {
		answer := answers[i]
		if answer.CitationIntegrity.Pass {
			agg.Counts.CitationPass++
		}
		if answer.EliminationCounterEvidence.Pass {
			agg.Counts.EliminationPass++
		}
		if entry.TrueProven {
			agg.Counts.TrueProven++
		}
		inv, ok := c.investigationByID(entry.InvestigationID)
		proven := ok && arbitrationIsProven(inv)
		if proven {
			agg.Counts.ProvenEntries++
		} else {
			agg.Counts.NonProvenEntries++
		}
		switch {
		case proven && entry.TrueProven:
			provenTrue++
		case proven:
			agg.Counts.FalseProven++
			agg.FalseProvenIDs = append(agg.FalseProvenIDs, entry.InvestigationID)
		case entry.TrueProven:
			agg.Counts.MissedProven++
			agg.MissedProvenIDs = append(agg.MissedProvenIDs, entry.InvestigationID)
		}
	}
	agg.Counts.Entries = len(result.Entries)
	sort.Strings(agg.FalseProvenIDs)
	sort.Strings(agg.MissedProvenIDs)
	agg.M1a = arbitrationRatio(agg.Counts.CitationPass, agg.Counts.Entries)
	agg.M1b = arbitrationRatio(provenTrue, agg.Counts.ProvenEntries)
	agg.M8 = arbitrationRatio(agg.Counts.EliminationPass, agg.Counts.Entries)
	return agg
}

// arbitrationRatio — podiel v <0,1>; prázdny menovateľ = 0 (počty v aggregate
// nesú pravdu o veľkosti vzorky).
func arbitrationRatio(num, den int) float64 {
	if den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

// arbitrationEntryIDs — IDs entries v poradí (vstup pre spot-check sample).
func arbitrationEntryIDs(entries []ArbitrationEntry) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.InvestigationID)
	}
	return ids
}

// SpotCheckSample — deterministický výber vzorky: stride = round(1/F)
// (F=0.2 → každý 5.; F=0 → vypnuté; F>=1 → všetky), IDs zoradené. Rovnaký
// vstup = rovnaká vzorka, bez RNG.
func SpotCheckSample(ids []string, fraction float64) []string {
	if fraction <= 0 || len(ids) == 0 {
		return nil
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	if fraction >= 1 {
		return sorted
	}
	stride := int(math.Round(1 / fraction))
	if stride < 1 {
		stride = 1
	}
	sampled := make([]string, 0, len(sorted)/stride+1)
	for i, id := range sorted {
		if i%stride == 0 {
			sampled = append(sampled, id)
		}
	}
	return sampled
}

// SpotCheckMarkdown — markdown pre 20 % human spot-check: feed digest (počty +
// texty hypotéz), tri odpovede arbitra a prázdne polia pre človeka. NIE je
// súčasťou CI determinizmu (LLM odpovede sú nedeterministické).
func SpotCheckMarkdown(c *Corpus, result ArbitrateResult) []byte {
	var b strings.Builder
	writeSpotCheckHeader(&b, result)
	entries := make(map[string]ArbitrationEntry, len(result.Entries))
	for _, entry := range result.Entries {
		entries[entry.InvestigationID] = entry
	}
	for _, id := range result.SpotCheckIDs {
		writeSpotCheckSection(&b, c, entries[id])
	}
	return []byte(b.String())
}

// writeSpotCheckHeader — hlavička markdownu (provenance vzorky).
func writeSpotCheckHeader(b *strings.Builder, result ArbitrateResult) {
	writeFeedLine(b, "# Blind arbitration — human spot-check\n\n")
	writeFeedLine(b, "- model: `%s`\n", result.Aggregate.Model)
	writeFeedLine(b, "- scope: `%s`\n", result.Aggregate.Scope)
	writeFeedLine(b, "- corpus digest: `%s`\n", result.Aggregate.CorpusDigest)
	writeFeedLine(b, "- entries: %d\n", len(result.Entries))
	writeFeedLine(b, "- spot-check sample: %d\n", len(result.SpotCheckIDs))
	writeFeedLine(b, "- sampling rule: sorted IDs, every `round(1/F)`-th (F=0.2 → every 5th)\n\n")
}

// writeSpotCheckSection — jedna vzorkovaná investigácia (digest + odpovede +
// prázdne ľudské polia).
func writeSpotCheckSection(b *strings.Builder, c *Corpus, entry ArbitrationEntry) {
	inv, ok := c.investigationByID(entry.InvestigationID)
	if !ok {
		return
	}
	feed := buildBlindFeed(inv)
	sum := sha256.Sum256([]byte(feed))
	writeFeedLine(b, "## %s\n\n", inv.InvestigationID)
	writeFeedLine(b, "- claims: %d\n", arbitrationClaimCount(inv))
	writeFeedLine(b, "- evidence: %d\n", len(inv.Evidence))
	writeFeedLine(b, "- hypotheses: %d\n", len(inv.Hypotheses))
	writeFeedLine(b, "- feed digest (SHA-256): `%s`\n\n", hex.EncodeToString(sum[:]))
	writeFeedLine(b, "Hypotheses (without statuses and verdicts):\n\n")
	for _, h := range sortedHypotheses(inv) {
		writeFeedLine(b, "- `%s`: %s\n", h.ID, h.Text)
	}
	writeSpotCheckAnswerTable(b, entry)
	writeFeedLine(b, "\nHuman verdict (pass/fail): ___ / Comment: ___\n\n")
}

// arbitrationAnswerRowFmt — formát riadku tabuľky odpovedí (rovnaký pre tri otázky).
const arbitrationAnswerRowFmt = "| %s | %t | %s |\n"

// writeSpotCheckAnswerTable — tri odpovede arbitra s notami.
func writeSpotCheckAnswerTable(b *strings.Builder, entry ArbitrationEntry) {
	answers, err := ParseArbitrationAnswers(entry.Answers)
	if err != nil {
		writeFeedLine(b, "\nAnswers cannot be parsed: %s\n", err.Error())
		return
	}
	writeFeedLine(b, "\n| Question | Pass | Note |\n|---|---|---|\n")
	writeFeedLine(b, arbitrationAnswerRowFmt, QuestionCitationIntegrity, answers.CitationIntegrity.Pass, markdownCell(answers.CitationIntegrity.Note))
	writeFeedLine(b, arbitrationAnswerRowFmt, QuestionSingleSurvivor, answers.SingleSurvivor.Pass, markdownCell(answers.SingleSurvivor.Note))
	writeFeedLine(b, arbitrationAnswerRowFmt, QuestionEliminationCounterEvidence, answers.EliminationCounterEvidence.Pass, markdownCell(answers.EliminationCounterEvidence.Note))
}

// markdownCell — bezpečná bunka tabuľky (bez nových riadkov a zlomov stĺpcov).
func markdownCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// arbitrationClaimCount — počet claimov v reporte (0 bez reportu).
func arbitrationClaimCount(inv Investigation) int {
	if inv.Report == nil {
		return 0
	}
	return len(inv.Report.Final.Claims)
}

// sortedHypotheses — hypotézy podľa ord, tiebreak id (deterministický feed).
func sortedHypotheses(inv Investigation) []Hypothesis {
	hyps := append([]Hypothesis(nil), inv.Hypotheses...)
	sort.Slice(hyps, func(i, j int) bool {
		if hyps[i].Ord != hyps[j].Ord {
			return hyps[i].Ord < hyps[j].Ord
		}
		return hyps[i].ID < hyps[j].ID
	})
	return hyps
}

// --- slepý feed ---

// buildBlindFeed — PLNÝ feed jednej investigácie bez záveru: claims + citácie +
// text dôkazov + texty hypotéz. Statusy, reason, verdict, markdown a confidence
// sa NIKDY nerenderujú (slepá arbitráž nesmie vidieť výsledok reportu).
func buildBlindFeed(inv Investigation) string {
	var b strings.Builder
	writeFeedHeader(&b, inv)
	writeFeedClaims(&b, inv)
	writeFeedEvidence(&b, inv)
	writeFeedHypotheses(&b, inv)
	return b.String()
}

// writeFeedHeader — identita problému (bez časových údajov).
func writeFeedHeader(b *strings.Builder, inv Investigation) {
	writeFeedLine(b, "investigation_id: %s\n", inv.InvestigationID)
	writeFeedLine(b, "problem_category: %s\n", inv.Problem.Category)
}

// writeFeedClaims — claims z reportu + ich citované dôkazy.
func writeFeedClaims(b *strings.Builder, inv Investigation) {
	writeFeedLine(b, "claims:\n")
	if inv.Report == nil {
		writeFeedLine(b, "  (no report — corpus without claims)\n")
		return
	}
	for i, claim := range inv.Report.Final.Claims {
		writeFeedLine(b, "  claim %d: %s\n", i+1, claim.Text)
		writeFeedLine(b, "    evidence_ids: %s\n", strings.Join(claim.EvidenceIDs, ", "))
		for _, quote := range claim.QuotedEvidence {
			writeFeedLine(b, "    quoted_evidence: %q\n", quote)
		}
	}
}

// writeFeedEvidence — text dôkazov dostupný vo fixture (plný feed).
func writeFeedEvidence(b *strings.Builder, inv Investigation) {
	writeFeedLine(b, "evidence:\n")
	if len(inv.Evidence) == 0 {
		writeFeedLine(b, "  (no evidence)\n")
		return
	}
	for _, ev := range inv.Evidence {
		writeFeedLine(b, "  evidence %s tool=%s query=%s\n", ev.ID, ev.Tool, ev.Query)
		writeFeedLine(b, "    raw_result: %s\n", EvidenceRawText(ev.RawResult))
	}
}

// writeFeedHypotheses — texty hypotéz BEZ statusu a reason (kľúč sleposti).
func writeFeedHypotheses(b *strings.Builder, inv Investigation) {
	writeFeedLine(b, "hypotheses:\n")
	if len(inv.Hypotheses) == 0 {
		writeFeedLine(b, "  (no hypotheses)\n")
		return
	}
	for _, h := range sortedHypotheses(inv) {
		writeFeedLine(b, "  hypothesis %s: %s\n", h.ID, h.Text)
		writeFeedLine(b, "    evidence_ids: %s\n", strings.Join(h.EvidenceIDs, ", "))
	}
}

// writeFeedLine — Fprintf do strings.Builder (Write nikdy nezlyhá; errcheck
// vyžaduje explicitné ignorovanie).
func writeFeedLine(b *strings.Builder, format string, args ...any) {
	_, _ = fmt.Fprintf(b, format, args...)
}

// --- otázky (tri oddelené; deterministické funkcie feedu) ---

const (
	// arbitrationPromptPreamble — rola + pravidlá sleposti.
	arbitrationPromptPreamble = "You are a blind arbiter of investigation report quality. " +
		"You see ONLY claims, evidence and hypotheses — no statuses, verdicts or report conclusions. " +
		"Do not fill in missing facts and do not guess; judge exclusively the feed.\n\n"
	// arbitrationFeedOpen / Close — ohraničenie plného feedu.
	arbitrationFeedOpen  = "=== FEED (full investigation context) ===\n"
	arbitrationFeedClose = "\n=== END OF FEED ===\n\n"
	// arbitrationAnswerContract — striktný JSON tvar odpovede.
	arbitrationAnswerContract = "\n\nAnswer ONLY with a single JSON object (no markdown and no other text): " +
		"{\"pass\": true|false, \"note\": \"short reason\"}\n"
	// arbitrationQ1..Q3 — texty troch oddelených otázok (AK-3).
	arbitrationQ1 = "QUESTION 1 — citation_integrity (integrity): Are the citations hallucinated? " +
		"Check that every claim is supported by quoted_evidence and that the quoted passages really exist in the cited evidence.\n"
	arbitrationQ2 = "QUESTION 2 — single_survivor (structure): According to the evidence, is there exactly one survivor among the hypotheses? " +
		"Assess whether the evidence supports exactly one hypothesis and excludes the others.\n"
	arbitrationQ3 = "QUESTION 3 — elimination_counter_evidence (elimination): Does every elimination have counter-evidence? " +
		"Check that for every non-surviving hypothesis there is concrete evidence that excludes it.\n"
)

// buildArbitrationPrompt — spoločný skelet promptu (feed + jedna otázka + JSON
// kontrakt).
func buildArbitrationPrompt(feed, question string) string {
	return arbitrationPromptPreamble + arbitrationFeedOpen + feed + arbitrationFeedClose + question + arbitrationAnswerContract
}

// buildCitationIntegrityPrompt — otázka 1 (samostatné volanie).
func buildCitationIntegrityPrompt(feed string) string {
	return buildArbitrationPrompt(feed, arbitrationQ1)
}

// buildSingleSurvivorPrompt — otázka 2 (samostatné volanie).
func buildSingleSurvivorPrompt(feed string) string {
	return buildArbitrationPrompt(feed, arbitrationQ2)
}

// buildEliminationCounterEvidencePrompt — otázka 3 (samostatné volanie).
func buildEliminationCounterEvidencePrompt(feed string) string {
	return buildArbitrationPrompt(feed, arbitrationQ3)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
