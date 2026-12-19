package main

// arbitrate — jednopríkazová slepá arbitráž zmrazeného korpusu (review finding, GitLab
// S-M2; AK-3). Protokol a jeho čisté pravidlá žijú v
// internal/qualityreplay/arbitrate.go; tento súbor je IBA CLI adaptér:
// flagy → load korpusu → existujúci LLM klient → fixture + spot-check markdown.
//
// PREČO offline nástroj: arbitráž volá LLM (nedeterministické, sieťové) — do CI
// sa NIKDY nezapája a replay determinizmus ostáva nedotknutý. Žiadny nový HTTP
// klient: používa sa agentloop.LiteLLMClient (rovnaký seam ako verifier,
// GNOT_VERIFY_MODEL z #204).
//
// Použitie:
//
//	gnothective arbitrate --corpus DIR --out FILE [--scope proven|all] [--spot-check 0.2] [--spot-check-out FILE] [--limit N]
//
// Live beh (operátor, NIE CI):
//
//	export GNOT_LITELLM_KEY=...        # LiteLLM virtual key (nikdy sa nevypisuje)
//	export GNOT_ARBITER_MODEL=<silnejší model než producent reportu>
//	gnothective arbitrate --corpus tools/claim-audit/golden --out /tmp/arbitration.json --scope all
//
// Exit kódy: 0 ok / 1 chyba (korpus, LLM, IO) / 2 zlý argument.

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
)

const (
	// subcmdArbitrate — argv[1] prepínač (vzor replay-quality).
	subcmdArbitrate = "arbitrate"
	// arbitrateDefaultCorpus — expedovaný syntetický replay set (relatívne k CWD);
	// predvolená hodnota --corpus. Interný tools/claim-audit/golden sa do escrow
	// exportu nikdy nedostane, takže nesmie byť default (work package).
	arbitrateDefaultCorpus = "testdata/replay_synthetic"
	// arbitrateSpotCheckFile — default názov human-review markdownu v --out dir.
	arbitrateSpotCheckFile = "spot_check.md"
	// envArbiterModel — required model silnejší než producent reportu. Meno
	// premennej je single source v internal/core/config (review finding)
	// required-gate ostáva: live arbitráž nesmie ticho použiť default model,
	// inak by slepý beh stratil explicitnú voľbu operátora (AK-3).
	envArbiterModel = config.EnvArbiterModel
	// envArbiterMaxTokens — voliteľný override stropu completion budgetu.
	envArbiterMaxTokens = "GNOT_ARBITER_MAX_TOKENS"
	// envArbiterReasoningEffort — voliteľný reasoning_effort knob
	// W2c): prázdne/nenastavené = parameter sa NEPOSIELA (wire omitempty) =
	// pôvodné správanie. Hodnoty validuje gateway, klient ich zámerne nevaliduje.
	envArbiterReasoningEffort = "GNOT_ARBITER_REASONING_EFFORT"
	// envArbiterDebug — "1" = parse-error diagnostika naviac vypíše hlavičku raw odpovede.
	envArbiterDebug = "GNOT_ARBITER_DEBUG"
	// arbitrateMaxTokens — default strop completion odpovede. Reasoning modely
	// (glm-5.3) minú veľkú časť budgetu na reasoning PRED emitovaním contentu:
	// pri 800 tokenoch a feede na škále corpus v2 (~83k znakov) vrátili
	// finish_reason=length s PRÁZDNYM contentom → 43/45 parse errors (root-cause
	// probe v task evidence). 16384 = precedent AK-85-4a
	// (internal/core/agentloop/llm_escalation_parity_test.go:70). Runtime hodnota
	// = resolveArbitrateMaxTokens (env override).
	arbitrateMaxTokens = 16384
	// arbitrateRawHeadRunes — koľko znakov raw odpovede ide do debug diagnostiky.
	arbitrateRawHeadRunes = 120
	// arbitrateFixtureNote — note zapísaná do výstupného fixture.
	arbitrateFixtureNote = "produced by gnothective arbitrate (issue #207 S-M2); three separate blind questions per AK-3"
	// arbitrateErrFmt — jednotný prefix chýb subcommanda (S1192).
	arbitrateErrFmt = "arbitrate: %v\n"
)

// runArbitrateCmd — telo subcommanda; args = argv[2:]. Návrat = exit kód.
func runArbitrateCmd(ctx context.Context, args []string) int {
	return runArbitrateCmdIO(ctx, args, os.Stdout, os.Stderr)
}

// arbitrateFlags — rozparsované prepínače subcommanda.
type arbitrateFlags struct {
	corpusDir    string
	outPath      string
	scope        string
	spotCheck    float64
	spotCheckOut string
	limit        int
}

// runArbitrateCmdIO — testovateľná podoba (explicitné IO toky).
func runArbitrateCmdIO(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags, code := parseArbitrateFlags(args, stderr)
	if code != 0 {
		return code
	}
	scope, err := qualityreplay.ParseArbitrateScope(flags.scope)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 2
	}
	if code := validateArbitratePaths(flags, stderr); code != 0 {
		return code
	}
	maxTokens, err := resolveArbitrateMaxTokens()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 2
	}
	reasoningEffort := resolveArbitrateReasoningEffort()
	modelName := strings.TrimSpace(os.Getenv(envArbiterModel))
	if modelName == "" {
		_, _ = fmt.Fprintf(stderr, "arbitrate: %s is not set — live arbitration requires an explicit stronger model (env %s)\n", envArbiterModel, envArbiterModel)
		return 1
	}
	corpus, err := qualityreplay.LoadCorpus(flags.corpusDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 1
	}
	arbiter, err := newArbiterModel(modelName, maxTokens, reasoningEffort)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 1
	}
	result, err := corpus.Arbitrate(ctx, arbiter, qualityreplay.ArbitrateOptions{
		Scope:        scope,
		Limit:        flags.limit,
		Model:        modelName,
		SpotCheck:    flags.spotCheck,
		ProducedAt:   time.Now().UTC().Format(time.RFC3339),
		OnParseError: arbitrateParseErrorReporter(stderr, arbiter),
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 1
	}
	if code := writeArbitrateOutputs(flags, corpus, result, stdout, stderr); code != 0 {
		return code
	}
	// DB stopa (S-M2 item 4) až PO zápise fixture: meranie nesmie
	// zmiznúť pre DB, ale keď DSN nastavená je, zlyhanie zápisu beh zhodí.
	return persistArbitration(ctx, result, stdout, stderr)
}

// parseArbitrateFlags — flag parsing; 0 = ok, 2 = zlý argument.
func parseArbitrateFlags(args []string, stderr io.Writer) (arbitrateFlags, int) {
	var flags arbitrateFlags
	fs := flag.NewFlagSet(subcmdArbitrate, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&flags.corpusDir, "corpus", arbitrateDefaultCorpus, "frozen corpus directory (manifest.json + corpus/; defaults to the shipped synthetic replay set)")
	fs.StringVar(&flags.outPath, "out", "", "output arbitration fixture JSON (REQUIRED; must not be inside --corpus)")
	fs.StringVar(&flags.scope, "scope", string(qualityreplay.ArbitrateScopeProven), "proven = only 100 % PROVEN investigations (default); all = + non-PROVEN (missed_proven_ids, M2/M6)")
	fs.Float64Var(&flags.spotCheck, "spot-check", 0.2, "share of the deterministic human spot-check (0 = disabled; stride = round(1/F))")
	fs.StringVar(&flags.spotCheckOut, "spot-check-out", "", "markdown for human review (default <out dir>/spot_check.md; must not be inside --corpus)")
	fs.IntVar(&flags.limit, "limit", 0, "smoke mode: only the first N sorted IDs (0 = all)")
	fs.Usage = func() { writeArbitrateUsage(fs.Output()) }
	if err := fs.Parse(args); err != nil {
		return flags, 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "arbitrate: unknown argument %q\n", fs.Arg(0))
		return flags, 2
	}
	return flags, 0
}

// writeArbitrateUsage — nápoveda vrátane live invocation (env mená, nie
// hodnoty; kľúč sa nikdy nevypisuje).
func writeArbitrateUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  gnothective arbitrate --corpus DIR --out FILE [--scope proven|all] [--spot-check 0.2] [--spot-check-out FILE] [--limit N]

Live run (offline ops tool, NOT CI; requires network and an LLM):
  export GNOT_LITELLM_KEY=...        # LiteLLM virtual key (the value is never printed)
  export GNOT_ARBITER_MODEL=<stronger model than the report producer>
  export GNOT_ARBITER_MAX_TOKENS=16384  # optional completion budget cap (default 16384)
  export GNOT_ARBITER_REASONING_EFFORT=low  # optional reasoning_effort; unset = the parameter is not sent
  export GNOT_ARBITER_DEBUG=1           # optional parse-error diagnostics (stderr)
  gnothective arbitrate --corpus tools/claim-audit/golden --out /tmp/arbitration.json --scope all

Reasoning models (e.g. glm-5.3) spend part of the completion budget on reasoning
BEFORE emitting content; with a small cap they return finish_reason=length and empty
content. Default 16384 = AK-85-4a precedent. On a parse error, stderr carries
finish_reason + content length; with GNOT_ARBITER_DEBUG=1 also the first 120
characters of the raw response (neither the fixture nor the DB changes).

GNOT_ARBITER_REASONING_EFFORT (issue #207 W2c): reasoning models spend the whole budget
on reasoning even with large v2 corpus feeds (120k-190k prompt tokens) →
finish_reason=length and an empty response. A configured value is sent as
reasoning_effort on the wire (e.g. "low" shortens reasoning by orders of magnitude —
verified on the largest feed: 22 s and valid JSON). Allowed values are determined by
the gateway and DIFFER per model (e.g. glm-5.3 low/medium, deepseek-v4.1-flash only
low/high/xhigh/max); the client deliberately does NOT validate them — an invalid value
is a gateway error, not a silent ignore. Unset/empty = the parameter is NOT SENT =
the original behaviour.

Neither --out nor --spot-check-out may be inside --corpus (the frozen corpus is SHA-256
locked; filled-in entries are a separate owner decision).

DB trace (issue #207 S-M2 item 4): GNOT_DATABASE_URL set = the aggregate is
written to the arbitration table (migration 000037, upsert on corpus_digest+scope+model);
unset = fixture + note "DB persistence skipped: no DSN" (exit 0).

Exit: 0 ok / 1 error / 2 argument.
`)
}

// resolveArbitrateMaxTokens — strop completion budgetu: default arbitrateMaxTokens,
// inak GNOT_ARBITER_MAX_TOKENS (celé číslo > 0). Chyba menuje PREMENNÚ, nikdy
// hodnotu (vzor retentionConfigFromEnv).
func resolveArbitrateMaxTokens() (int, error) {
	raw, ok := os.LookupEnv(envArbiterMaxTokens)
	if !ok || strings.TrimSpace(raw) == "" {
		return arbitrateMaxTokens, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s: must be a positive integer (max_tokens)", envArbiterMaxTokens)
	}
	return n, nil
}

// resolveArbitrateReasoningEffort — reasoning_effort knob (W2c)
// GNOT_ARBITER_REASONING_EFFORT otrimovaná; nenastavená/prázdna → "" = parameter
// sa NEPOSIELA (wire omitempty) = pôvodné správanie. Zámerne ŽIADNA validácia
// povolených hodnôt: enum sa líši per model (glm-5.3 low/medium vs
// deepseek-v4.1-flash low/high/xhigh/max — #193) a je vecou gatewaye; neplatná
// hodnota = chyba gatewaye v behu, nie tichá ignorácia ani náš chybový kód.
func resolveArbitrateReasoningEffort() string {
	return strings.TrimSpace(os.Getenv(envArbiterReasoningEffort))
}

// arbitrateOutputPath — jedna výstupná cesta + meno jej flagu (chybová správa).
type arbitrateOutputPath struct {
	flag string
	path string
}

// validateArbitratePaths — povinné --out + ochrana zmrazeného korpusu na
// VŠETKÝCH výstupných cestách (--out aj explicitný --spot-check-out); default
// spot-check cesta je bezpečná konštrukciou (leží vedľa už overeného --out).
func validateArbitratePaths(flags arbitrateFlags, stderr io.Writer) int {
	if strings.TrimSpace(flags.outPath) == "" {
		_, _ = fmt.Fprint(stderr, "arbitrate: --out is required (arbitration fixture JSON; deliberately NOT defaulted to tools/claim-audit/golden)\n")
		return 2
	}
	outputs := []arbitrateOutputPath{{"--out", flags.outPath}}
	if path := strings.TrimSpace(flags.spotCheckOut); path != "" {
		outputs = append(outputs, arbitrateOutputPath{"--spot-check-out", path})
	}
	for _, out := range outputs {
		if err := refuseArbitratePathInCorpus(flags.corpusDir, out.flag, out.path); err != nil {
			_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
			return 2
		}
	}
	return 0
}

// refuseArbitratePathInCorpus — výstup nesmie ležať v priečinku korpusu
// (determinizmus + SHA-256 manifest; commit naplnených entries je rozhodnutie
// vlastníka, nie vedľajší efekt behu).
func refuseArbitratePathInCorpus(corpusDir, flagName, path string) error {
	corpusAbs, err := filepath.Abs(corpusDir)
	if err != nil {
		return fmt.Errorf("corpus path: %w", err)
	}
	outAbs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("%s path: %w", flagName, err)
	}
	rel, err := filepath.Rel(corpusAbs, outAbs)
	if err != nil {
		// Iný zväzok/root — nemôže byť vnútri korpusu.
		return nil
	}
	if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return fmt.Errorf("%s %s is inside corpus %s — arbitration output must not be written into the frozen corpus (SHA-256 manifest + determinism)", flagName, path, corpusDir)
	}
	return nil
}

// writeArbitrateOutputs — fixture JSON + (ak je vzorka neprázdna) spot-check
// markdown; zhrnutie na stdout, varovanie o sleposti na stderr.
func writeArbitrateOutputs(flags arbitrateFlags, corpus *qualityreplay.Corpus, result qualityreplay.ArbitrateResult, stdout, stderr io.Writer) int {
	file := qualityreplay.ArbitrationFile{
		SchemaVersion: qualityreplay.ArbitrationSchemaVersion,
		Note:          arbitrateFixtureNote,
		Questions:     qualityreplay.ArbitrationQuestionNames(),
		Entries:       result.Entries,
		Aggregate:     &result.Aggregate,
	}
	data, err := qualityreplay.MarshalArbitrationFile(file)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 1
	}
	if err := writeReplayFile(flags.outPath, data); err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 1
	}
	agg := result.Aggregate
	_, _ = fmt.Fprintf(stdout, "arbitrate: %d entries (scope=%s, model=%s), m1a=%.3f m1b=%.3f m8=%.3f, parse_errors=%d\n",
		len(result.Entries), agg.Scope, agg.Model, agg.M1a, agg.M1b, agg.M8, agg.ParseErrors)
	_, _ = fmt.Fprintf(stdout, "written: %s\n", flags.outPath)
	if flags.spotCheck > 0 {
		spotPath := arbitrateSpotCheckPath(flags)
		if err := writeReplayFile(spotPath, qualityreplay.SpotCheckMarkdown(corpus, result)); err != nil {
			_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "spot-check: %s (%d investigations)\n", spotPath, len(result.SpotCheckIDs))
	}
	if agg.BlindnessNote != "" {
		_, _ = fmt.Fprintf(stderr, "arbitrate: WARNING — %s\n", agg.BlindnessNote)
	}
	return 0
}

// arbitrateSpotCheckPath — explicitný --spot-check-out alebo default vedľa --out.
func arbitrateSpotCheckPath(flags arbitrateFlags) string {
	if path := strings.TrimSpace(flags.spotCheckOut); path != "" {
		return path
	}
	return filepath.Join(filepath.Dir(flags.outPath), arbitrateSpotCheckFile)
}

// arbitrateFinishReasoner — voliteľná schopnosť adaptéra hlásiť wire finish_reason
// posledného volania (fake model v testoch ju nemá → "n/a").
type arbitrateFinishReasoner interface {
	LastFinishReason() string
}

// arbitrateFinishReason — finish_reason poslednej odpovede modelu (prázdne → "n/a").
func arbitrateFinishReason(model qualityreplay.ArbiterModel) string {
	if r, ok := model.(arbitrateFinishReasoner); ok {
		if v := r.LastFinishReason(); v != "" {
			return v
		}
	}
	return "n/a"
}

// arbitrateRawHead — prvých arbitrateRawHeadRunes znakov raw odpovede (UTF-8 safe).
func arbitrateRawHead(raw string) string {
	runes := []rune(raw)
	if len(runes) <= arbitrateRawHeadRunes {
		return raw
	}
	return string(runes[:arbitrateRawHeadRunes]) + "..."
}

// arbitrateParseErrorReporter — diagnostika parse chýb na stderr: finish_reason +
// dĺžka contentu; pri GNOT_ARBITER_DEBUG=1 aj prvých 120 znakov raw odpovede
// (stderr ONLY — fixture ani DB sa nemenia). Model ani kľúč sa nikdy nevypisuje.
func arbitrateParseErrorReporter(stderr io.Writer, model qualityreplay.ArbiterModel) func(question, raw string, err error) {
	debug := strings.TrimSpace(os.Getenv(envArbiterDebug)) == "1"
	return func(question, raw string, err error) {
		_, _ = fmt.Fprintf(stderr, "arbitrate: parse error (%s): finish_reason=%s content_len=%d err=%v\n",
			question, arbitrateFinishReason(model), len(raw), err)
		if debug {
			_, _ = fmt.Fprintf(stderr, "arbitrate: raw head (%s): %q\n", question, arbitrateRawHead(raw))
		}
	}
}

// litellmArbiter — produkčný adaptér nad existujúcim LLM klientom (žiadny nový
// HTTP klient; rovnaký seam ako verifier/agent loop).
type litellmArbiter struct {
	llm        *agentloop.LiteLLMClient
	maxTokens  int
	lastFinish string
	// reasoningEffort — reasoning_effort na wire (W2c); "" = kľúč
	// absent (omitempty v llm_client.go:289) = pôvodné správanie.
	reasoningEffort string
}

// Ask — jeden prompt = jedna completions požiadavka; odpoveď bez transformácie
// (parser protokolu je zhovievavý k fence/próze). Posledný finish_reason sa
// pamätá pre diagnostiku parse chýb (volania sú sekvenčné).
func (a *litellmArbiter) Ask(ctx context.Context, prompt string) (string, error) {
	resp, err := a.llm.Complete(ctx, agentloop.LLMRequest{
		Messages:        []agentloop.ChatMessage{{Role: "user", Content: prompt}},
		MaxTokens:       a.maxTokens,
		ReasoningEffort: a.reasoningEffort, // omitempty: "" → kľúč absent
	})
	if err != nil {
		return "", err
	}
	a.lastFinish = resp.FinishReason
	return resp.Content, nil
}

// LastFinishReason — finish_reason poslednej odpovede (diagnostika parse chýb).
func (a *litellmArbiter) LastFinishReason() string { return a.lastFinish }

// newArbiterModel — produkčná konštrukcia klienta; testy prepisujú tento seam
// fake modelom (žiadne live LLM volanie v testoch ani CI). Kľúč sa nikdy
// nevypisuje; chýbajúci kľúč = jasná chyba pred prvým volaním.
var newArbiterModel = func(modelName string, maxTokens int, reasoningEffort string) (qualityreplay.ArbiterModel, error) {
	baseURL := strings.TrimSpace(os.Getenv(config.EnvLiteLLMBaseURL))
	if baseURL == "" {
		baseURL = config.DefaultLiteLLMBaseURL
	}
	key := strings.TrimSpace(os.Getenv(config.EnvLiteLLMKey))
	if key == "" {
		return nil, fmt.Errorf("%s is not set (live arbitration requires a LiteLLM key; the value is never printed)", config.EnvLiteLLMKey)
	}
	return &litellmArbiter{
		llm:             agentloop.NewLiteLLMClient(baseURL, modelName, key),
		maxTokens:       maxTokens,
		reasoningEffort: strings.TrimSpace(reasoningEffort),
	}, nil
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: envArbiterModel = config.EnvArbiterModel — meno premennej ma jediny zdroj v internal/core/config; required-env gate pre live arbitraz ostava nezmeneny)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
