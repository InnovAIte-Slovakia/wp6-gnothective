package qualityreplay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// miniArbitrateCorpusDir — syntetický mini korpus (NIE golden; testy nikdy
// nezapisujú do tools/claim-audit/golden/).
const miniArbitrateCorpusDir = "testdata/mini"

// fakeArbiterModel — fake ArbiterModel: zaznamená zadané otázky a vracia predpísané
// odpovede (žiadne live LLM volanie).
type fakeArbiterModel struct {
	mu      sync.Mutex
	prompts []string
	answers []string
	err     error
}

// Ask — jedna odpoveď na volanie; po vyčerpaní odpovedí sa opakuje posledná.
func (f *fakeArbiterModel) Ask(_ context.Context, prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, prompt)
	if f.err != nil {
		return "", f.err
	}
	idx := len(f.prompts) - 1
	if len(f.answers) == 0 {
		return `{"pass":true,"note":"fake pass"}`, nil
	}
	if idx < len(f.answers) {
		return f.answers[idx], nil
	}
	return f.answers[len(f.answers)-1], nil
}

// loadMiniArbitrateCorpus — načíta syntetický mini korpus.
func loadMiniArbitrateCorpus(t *testing.T) *Corpus {
	t.Helper()
	c, err := LoadCorpus(miniArbitrateCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus(mini): %v", err)
	}
	return c
}

// TestArbitratePromptsHideStatuses — sleposť feedu: statusy, reason, verdict,
// markdown ani confidence sa nesmú dostať do promptu; obsah feedu áno.
func TestArbitratePromptsHideStatuses(t *testing.T) {
	inv := Investigation{
		InvestigationID: "inv-blind",
		Problem:         Problem{ID: "p-blind", Category: "model_registry"},
		Report: &Report{
			RootCauseStatus: "PROVEN",
			VerifierVerdict: "LEAK-VERDICT",
			Markdown:        "LEAK-MARKDOWN",
			Final: agentloop.FinalReport{
				Claims: []agentloop.Claim{{
					Text:           "claim alpha",
					EvidenceIDs:    []string{"ev1"},
					QuotedEvidence: []string{"quote alpha"},
				}},
			},
		},
		Evidence: []Evidence{{
			ID: "ev1", Tool: "loki_query", Query: "q", RawResult: json.RawMessage(`{"text":"evidence alpha"}`),
		}},
		Hypotheses: []Hypothesis{{
			ID: "h1", Ord: 1, Text: "hypothesis alpha", Status: "ELIMINATED", Reason: "LEAK-REASON",
			EvidenceIDs: []string{"ev1"},
		}},
	}
	feed := buildBlindFeed(inv)
	prompts := arbitrationPrompts(feed)
	for _, leak := range []string{"LEAK-VERDICT", "LEAK-MARKDOWN", "LEAK-REASON", "ELIMINATED", "PROVEN", "root_cause_status", "verifier_verdict"} {
		if strings.Contains(feed, leak) {
			t.Fatalf("feed nesmie obsahovať záver %q:\n%s", leak, feed)
		}
		for _, prompt := range prompts {
			if strings.Contains(prompt, leak) {
				t.Fatalf("prompt nesmie obsahovať záver %q", leak)
			}
		}
	}
	for _, want := range []string{"claim alpha", "quote alpha", "evidence alpha", "hypothesis alpha"} {
		if !strings.Contains(feed, want) {
			t.Fatalf("feed musí obsahovať %q:\n%s", want, feed)
		}
	}
}

// TestArbitrateThreeSeparateQuestions — presne 3 volania per investigácia,
// každé s inou otázkou (AK-3: nie jedna zlúčená otázka).
func TestArbitrateThreeSeparateQuestions(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	fake := &fakeArbiterModel{}
	result, err := c.Arbitrate(context.Background(), fake, ArbitrateOptions{
		Scope: ArbitrateScopeProven, Model: "fake-strong", SpotCheck: 0,
	})
	if err != nil {
		t.Fatalf("Arbitrate: %v", err)
	}
	if len(result.Entries) == 0 {
		t.Fatalf("mini korpus musí mať aspoň jednu PROVEN investigáciu")
	}
	if got, want := len(fake.prompts), 3*len(result.Entries); got != want {
		t.Fatalf("počet volaní = %d, chcem %d (3 otázky × %d investigácií)", got, want, len(result.Entries))
	}
	markers := ArbitrationQuestionNames()
	for i, entry := range result.Entries {
		group := fake.prompts[i*3 : i*3+3]
		seen := make(map[string]bool, 3)
		for j, marker := range markers {
			if !strings.Contains(group[j], marker) {
				t.Fatalf("%s volanie %d neobsahuje otázku %q", entry.InvestigationID, j, marker)
			}
			if !strings.Contains(group[j], entry.InvestigationID) {
				t.Fatalf("%s volanie %d neobsahuje plný feed investigácie", entry.InvestigationID, j)
			}
			if seen[group[j]] {
				t.Fatalf("%s: dve volania majú identický prompt", entry.InvestigationID)
			}
			seen[group[j]] = true
		}
	}
}

// TestParseArbiterAnswer — validný JSON, fence, próza, chýbajúce pass a brak.
func TestParseArbiterAnswer(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		pass    bool
		note    string
		wantErr bool
	}{
		{name: "strict", raw: `{"pass":true,"note":"ok"}`, pass: true, note: "ok"},
		{name: "fenced", raw: "```json\n{\"pass\": false, \"note\": \"bad\"}\n```", pass: false, note: "bad"},
		{name: "prose", raw: `Verdict: {"pass": true, "note": " fine "} done`, pass: true, note: "fine"},
		{name: "missing pass", raw: `{"note":"x"}`, wantErr: true},
		{name: "not json", raw: "nope", wantErr: true},
		{name: "empty", raw: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			answer, err := parseArbiterAnswer(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("chcem chybu pre %q", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse %q: %v", tc.raw, err)
			}
			if answer.Pass != tc.pass || answer.Note != tc.note {
				t.Fatalf("answer = %+v, chcem pass=%t note=%q", answer, tc.pass, tc.note)
			}
		})
	}
}

// TestArbitrateAggregateMath — m1a/m1b/m8, false_proven_ids, missed_proven_ids,
// parse_errors a počty (scope=all, miešané odpovede + jedna neparsovateľná).
func TestArbitrateAggregateMath(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	fake := &fakeArbiterModel{answers: mixedAggregateAnswers()}
	result, err := c.Arbitrate(context.Background(), fake, ArbitrateOptions{
		Scope: ArbitrateScopeAll, Model: "fake-strong", ProducedAt: "2026-10-23T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("Arbitrate: %v", err)
	}
	agg := result.Aggregate
	if len(result.Entries) != 6 {
		t.Fatalf("entries = %d, chcem 6 (mini korpus)", len(result.Entries))
	}
	assertFloat(t, "m1a", agg.M1a, 4.0/6.0)
	assertFloat(t, "m1b", agg.M1b, 0.5)
	assertFloat(t, "m8", agg.M8, 4.0/6.0)
	if got, want := agg.FalseProvenIDs, []string{"mini-proven-multisurvivor"}; !equalStrings(got, want) {
		t.Fatalf("false_proven_ids = %v, chcem %v", got, want)
	}
	if got, want := agg.MissedProvenIDs, []string{"mini-unresolved-datalimited"}; !equalStrings(got, want) {
		t.Fatalf("missed_proven_ids = %v, chcem %v", got, want)
	}
	if agg.ParseErrors != 1 || result.ParseErrors != 1 {
		t.Fatalf("parse_errors = %d/%d, chcem 1/1", result.ParseErrors, agg.ParseErrors)
	}
	wantCounts := ArbitrationCounts{
		Entries: 6, ProvenEntries: 2, NonProvenEntries: 4, TrueProven: 2,
		FalseProven: 1, MissedProven: 1, CitationPass: 4, EliminationPass: 4,
	}
	if agg.Counts != wantCounts {
		t.Fatalf("counts = %+v, chcem %+v", agg.Counts, wantCounts)
	}
	if agg.Scope != string(ArbitrateScopeAll) || agg.Model != "fake-strong" {
		t.Fatalf("scope/model = %q/%q", agg.Scope, agg.Model)
	}
	if agg.CorpusDigest != c.Digest() || agg.CorpusDigest == "" {
		t.Fatalf("corpus_digest = %q, chcem %q", agg.CorpusDigest, c.Digest())
	}
	if agg.BlindnessNote == "" {
		t.Fatalf("korpus neeviduje producentský model → blindness_note musí byť prítomná")
	}
}

// mixedAggregateAnswers — 6 investigácií × 3 otázky (zoradené podľa ID).
func mixedAggregateAnswers() []string {
	return []string{
		`{"pass":true,"note":"clean-1"}`, `{"pass":true,"note":"clean-2"}`, `{"pass":true,"note":"clean-3"}`,
		`{"pass":true,"note":"ms-1"}`, `{"pass":false,"note":"two survivors"}`, `{"pass":true,"note":"ms-3"}`,
		`{"pass":false,"note":"budget-1"}`, `{"pass":false,"note":"budget-2"}`, `{"pass":false,"note":"budget-3"}`,
		`{"pass":true,"note":"dl-1"}`, `{"pass":true,"note":"dl-2"}`, `{"pass":true,"note":"dl-3"}`,
		`{"pass":true,"note":"multi-1"}`, `{"pass":true,"note":"multi-2"}`, `{"pass":false,"note":"no counter evidence"}`,
		`not json at all`, `{"pass":true,"note":"ne-2"}`, `{"pass":true,"note":"ne-3"}`,
	}
}

// TestArbitrateScopeProvenSelectsOnlyProven — default rozsah = 100 % PROVEN.
func TestArbitrateScopeProvenSelectsOnlyProven(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	fake := &fakeArbiterModel{}
	result, err := c.Arbitrate(context.Background(), fake, ArbitrateOptions{Model: "fake-strong"})
	if err != nil {
		t.Fatalf("Arbitrate: %v", err)
	}
	if len(result.Entries) != 2 {
		t.Fatalf("entries = %d, chcem 2 PROVEN", len(result.Entries))
	}
	if result.Aggregate.Counts.NonProvenEntries != 0 || len(result.Aggregate.MissedProvenIDs) != 0 {
		t.Fatalf("scope=proven nesmie obsahovať non-PROVEN entries")
	}
}

// TestArbitrateReportsParseErrorsToHook — OnParseError dostane meno otázky, raw
// odpoveď a chybu parsera; počítanie ParseErrors sa nemení (diagnostika = len
// pozorovanie). nil hook = ticho (pokryté ostatnými testami).
func TestArbitrateReportsParseErrorsToHook(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	const raw = "not json at all"
	fake := &fakeArbiterModel{answers: []string{raw}}
	type parseReport struct {
		question string
		raw      string
		err      error
	}
	var reports []parseReport
	result, err := c.Arbitrate(context.Background(), fake, ArbitrateOptions{
		Model: "fake-strong", Limit: 1,
		OnParseError: func(question, rawAnswer string, perr error) {
			reports = append(reports, parseReport{question: question, raw: rawAnswer, err: perr})
		},
	})
	if err != nil {
		t.Fatalf("Arbitrate: %v", err)
	}
	if len(reports) != 3 {
		t.Fatalf("diagnostík = %d, chcem 3 (jedna na otázku)", len(reports))
	}
	wantQuestions := ArbitrationQuestionNames()
	for i, report := range reports {
		if report.question != wantQuestions[i] {
			t.Fatalf("otázka[%d] = %q, chcem %q", i, report.question, wantQuestions[i])
		}
		if report.raw != raw {
			t.Fatalf("raw[%d] = %q, chcem %q", i, report.raw, raw)
		}
		if report.err == nil {
			t.Fatalf("err[%d] = nil, chcem chybu parsera", i)
		}
	}
	if result.ParseErrors != 3 {
		t.Fatalf("ParseErrors = %d, chcem 3 (diagnostika nesmie meniť počítanie)", result.ParseErrors)
	}
	if note := result.Entries[0].Answers; !strings.Contains(string(note), answerUnparseable) {
		t.Fatalf("answers musia ostať %q: %s", answerUnparseable, note)
	}
}

// TestArbitrateLimit — smoke mód berie prvých N zoradených IDs.
func TestArbitrateLimit(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	fake := &fakeArbiterModel{}
	result, err := c.Arbitrate(context.Background(), fake, ArbitrateOptions{Scope: ArbitrateScopeAll, Limit: 2, Model: "fake-strong"})
	if err != nil {
		t.Fatalf("Arbitrate: %v", err)
	}
	if len(result.Entries) != 2 {
		t.Fatalf("entries = %d, chcem 2", len(result.Entries))
	}
	if got := result.Entries[0].InvestigationID; got != "mini-proven-clean" {
		t.Fatalf("prvý entry = %q, chcem mini-proven-clean", got)
	}
	if len(fake.prompts) != 6 {
		t.Fatalf("volania = %d, chcem 6", len(fake.prompts))
	}
}

// TestArbitrateRefusesProducerModelCollision — rovnaký model ako producent =
// chyba (slepá arbitráž vyžaduje iný model).
func TestArbitrateRefusesProducerModelCollision(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	_, err := c.Arbitrate(context.Background(), &fakeArbiterModel{}, ArbitrateOptions{
		Model: "same-model", ProducerModel: "same-model",
	})
	if err == nil || !strings.Contains(err.Error(), "report producer") {
		t.Fatalf("err = %v, chcem kolíziu s producentom", err)
	}
}

// TestArbitratePropagatesModelError — chyba modelu prerušuje beh (fail-loud).
func TestArbitratePropagatesModelError(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	fake := &fakeArbiterModel{err: errors.New("model down")}
	_, err := c.Arbitrate(context.Background(), fake, ArbitrateOptions{Model: "fake-strong"})
	if err == nil || !strings.Contains(err.Error(), "model down") {
		t.Fatalf("err = %v, chcem propagovanú chybu modelu", err)
	}
}

// TestSpotCheckSampleDeterministic — stride = round(1/F), stabilná vzorka,
// F=0 vypnuté, F>=1 všetko.
func TestSpotCheckSampleDeterministic(t *testing.T) {
	ids := []string{"j", "a", "f", "c", "h", "b", "i", "d", "g", "e"}
	first := SpotCheckSample(ids, 0.2)
	second := SpotCheckSample(ids, 0.2)
	if !equalStrings(first, second) {
		t.Fatalf("vzorka nie je deterministická: %v vs %v", first, second)
	}
	if got, want := first, []string{"a", "f"}; !equalStrings(got, want) {
		t.Fatalf("vzorka 0.2 = %v, chcem %v", got, want)
	}
	if got := SpotCheckSample(ids, 0.3); !equalStrings(got, []string{"a", "d", "g", "j"}) {
		t.Fatalf("vzorka 0.3 = %v, chcem každý 3. (round(1/0.3)=3)", got)
	}
	if got := SpotCheckSample(ids, 0); got != nil {
		t.Fatalf("F=0 musí vypnúť vzorku, dostal %v", got)
	}
	if got := SpotCheckSample(ids, 1); len(got) != len(ids) {
		t.Fatalf("F=1 musí vrátiť všetky IDs, dostal %d", len(got))
	}
	if got := SpotCheckSample(nil, 0.2); got != nil {
		t.Fatalf("prázdny vstup musí vrátiť nil, dostal %v", got)
	}
}

// TestArbitrationFixtureRoundTrip — fixture → LoadCorpus → M2/M6/M7 aktivácia
// (IMPL-1 seam) so synthetic temp dir, NIE golden korpus.
func TestArbitrationFixtureRoundTrip(t *testing.T) {
	dst := copyMiniCorpus(t)
	source := loadMiniArbitrateCorpus(t)
	result, err := source.Arbitrate(context.Background(), &fakeArbiterModel{}, ArbitrateOptions{
		Scope: ArbitrateScopeAll, Model: "fake-strong", ProducedAt: "2026-10-23T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("Arbitrate: %v", err)
	}
	data, err := MarshalArbitrationFile(ArbitrationFile{
		SchemaVersion: ArbitrationSchemaVersion,
		Note:          "roundtrip",
		Questions:     ArbitrationQuestionNames(),
		Entries:       result.Entries,
		Aggregate:     &result.Aggregate,
	})
	if err != nil {
		t.Fatalf("MarshalArbitrationFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dst, "arbitration.json"), data, 0o600); err != nil {
		t.Fatalf("zapis arbitration.json: %v", err)
	}
	loaded, err := LoadCorpus(dst)
	if err != nil {
		t.Fatalf("LoadCorpus(roundtrip): %v (aggregate rozšírenie nesmie rozbiť loader)", err)
	}
	if got := len(loaded.Arbitration.Entries); got != 6 {
		t.Fatalf("načítané entries = %d, chcem 6", got)
	}
	replay, err := loaded.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	metrics := ComputeMetrics(loaded, replay)
	if metrics.M2.Status != StatusOK {
		t.Fatalf("M2 status = %q, chcem %q (entries pokrývajú non-PROVEN)", metrics.M2.Status, StatusOK)
	}
	if metrics.M6.Status != StatusOK || metrics.M6.Value == nil || *metrics.M6.Value != 4 {
		t.Fatalf("M6 = %+v, chcem OK count 4 (4 non-PROVEN entries s true_proven labelom = missed_proven)", metrics.M6)
	}
	if metrics.M7.Denominator != 6 {
		t.Fatalf("M7 menovateľ = %d, chcem 6 (true-PROVEN entries)", metrics.M7.Denominator)
	}
	answers, err := ParseArbitrationAnswers(loaded.Arbitration.Entries[0].Answers)
	if err != nil {
		t.Fatalf("answers round-trip: %v", err)
	}
	if !answers.AllPass() {
		t.Fatalf("answers po round-tripe nemajú all-pass: %+v", answers)
	}
}

// TestMarshalArbitrationFileByteStable — rovnaké odpovede + rovnaký ProducedAt
// = identické bajty (deterministický fixture výstup).
func TestMarshalArbitrationFileByteStable(t *testing.T) {
	c := loadMiniArbitrateCorpus(t)
	opts := ArbitrateOptions{Scope: ArbitrateScopeAll, Model: "fake-strong", ProducedAt: "2026-10-23T00:00:00Z"}
	first, err := c.Arbitrate(context.Background(), &fakeArbiterModel{}, opts)
	if err != nil {
		t.Fatalf("Arbitrate #1: %v", err)
	}
	second, err := c.Arbitrate(context.Background(), &fakeArbiterModel{}, opts)
	if err != nil {
		t.Fatalf("Arbitrate #2: %v", err)
	}
	a, err := MarshalArbitrationFile(ArbitrationFile{SchemaVersion: ArbitrationSchemaVersion, Questions: ArbitrationQuestionNames(), Entries: first.Entries, Aggregate: &first.Aggregate})
	if err != nil {
		t.Fatalf("marshal #1: %v", err)
	}
	b, err := MarshalArbitrationFile(ArbitrationFile{SchemaVersion: ArbitrationSchemaVersion, Questions: ArbitrationQuestionNames(), Entries: second.Entries, Aggregate: &second.Aggregate})
	if err != nil {
		t.Fatalf("marshal #2: %v", err)
	}
	if string(a) != string(b) {
		t.Fatalf("fixture nie je bajtovo stabilný")
	}
	if len(a) == 0 || a[len(a)-1] != '\n' {
		t.Fatalf("fixture musí končiť newline")
	}
}

// --- helpery ---

// assertFloat — porovnanie podielu s toleranciou.
func assertFloat(t *testing.T, name string, got, want float64) {
	t.Helper()
	if diff := got - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("%s = %v, chcem %v", name, got, want)
	}
}

// equalStrings — porovnanie zoradených/nil-safe slice-ov.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
