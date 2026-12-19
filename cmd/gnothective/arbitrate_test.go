package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// fakeMainArbiter — fake ArbiterModel pre CLI testy (žiadne live LLM volanie).
type fakeMainArbiter struct{}

// Ask — konštantná pass odpoveď.
func (fakeMainArbiter) Ask(context.Context, string) (string, error) {
	return `{"pass":true,"note":"fake pass"}`, nil
}

// stubArbiterFactory — nahradí produkčnú konštrukciu klienta fake modelom.
func stubArbiterFactory(t *testing.T, model qualityreplay.ArbiterModel) {
	t.Helper()
	original := newArbiterModel
	newArbiterModel = func(string, int, string) (qualityreplay.ArbiterModel, error) { return model, nil }
	t.Cleanup(func() { newArbiterModel = original })
}

// miniArbitrateCorpusPath — syntetický mini korpus (nikdy golden).
func miniArbitrateCorpusPath() string {
	return filepath.Join("..", "..", "internal", "qualityreplay", "testdata", "mini")
}

// TestArbitrateCmdWritesFixtureAndSpotCheck — one-command beh: fixture JSON +
// spot_check.md vedľa --out, aggregate vyplnený, varovanie o sleposti.
func TestArbitrateCmdWritesFixtureAndSpotCheck(t *testing.T) {
	corpus := miniArbitrateCorpusPath()
	outDir := t.TempDir()
	outPath := filepath.Join(outDir, "arbitration.json")
	t.Setenv(envArbiterModel, "fake-strong-model")
	// DB stopa sa v tomto teste netestuje (vlastný súbor arbitrate_db_test.go);
	// prázdna DSN drží beh na skip-ceste aj keď je v shelli nastavená.
	t.Setenv(store.EnvDatabaseURL, "")
	stubArbiterFactory(t, fakeMainArbiter{})

	var stdout, stderr bytes.Buffer
	code := runArbitrateCmdIO(context.Background(), []string{
		"--corpus", corpus, "--out", outPath, "--scope", "all", "--spot-check", "0.2",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
	}

	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("arbitration.json: %v", err)
	}
	var file qualityreplay.ArbitrationFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("parse arbitration.json: %v", err)
	}
	if file.SchemaVersion != qualityreplay.ArbitrationSchemaVersion {
		t.Fatalf("schema_version = %d", file.SchemaVersion)
	}
	if got, want := len(file.Questions), 3; got != want {
		t.Fatalf("questions = %d, chcem %d (3 oddelené otázky)", got, want)
	}
	if len(file.Entries) != 6 {
		t.Fatalf("entries = %d, chcem 6 (scope=all nad mini korpusom)", len(file.Entries))
	}
	if file.Aggregate == nil {
		t.Fatalf("aggregate chýba")
	}
	if file.Aggregate.Scope != "all" || file.Aggregate.Model != "fake-strong-model" {
		t.Fatalf("aggregate scope/model = %q/%q", file.Aggregate.Scope, file.Aggregate.Model)
	}
	if file.Aggregate.BlindnessNote == "" {
		t.Fatalf("korpus neeviduje producentský model → blindness_note musí byť prítomná")
	}
	if !strings.Contains(stderr.String(), "WARNING") {
		t.Fatalf("stderr musí varovať o nedostupnom producentskom modeli:\n%s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "m1a=") {
		t.Fatalf("stdout musí obsahovať aggregate:\n%s", stdout.String())
	}

	spotPath := filepath.Join(outDir, arbitrateSpotCheckFile)
	spot, err := os.ReadFile(spotPath)
	if err != nil {
		t.Fatalf("spot_check.md: %v", err)
	}
	for _, want := range []string{"mini-proven-clean", "Human verdict (pass/fail)", "Hypotheses", "citation_integrity"} {
		if !strings.Contains(string(spot), want) {
			t.Fatalf("spot_check.md neobsahuje %q:\n%s", want, spot)
		}
	}
}

// TestArbitrateCmdRefusesOutInsideCorpus — výstup do zmrazeného korpusu = exit 2.
func TestArbitrateCmdRefusesOutInsideCorpus(t *testing.T) {
	corpus := miniArbitrateCorpusPath()
	t.Setenv(envArbiterModel, "fake-strong-model")
	stubArbiterFactory(t, fakeMainArbiter{})
	var stderr bytes.Buffer
	code := runArbitrateCmdIO(context.Background(), []string{
		"--corpus", corpus, "--out", filepath.Join(corpus, "arbitration.json"),
	}, new(bytes.Buffer), &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d, chcem 2", code)
	}
	if !strings.Contains(stderr.String(), "is inside corpus") {
		t.Fatalf("stderr musí vysvetliť zákaz zápisu do korpusu:\n%s", stderr.String())
	}
}

// TestArbitrateCmdRefusesSpotCheckOutInsideCorpus — explicitný --spot-check-out
// do zmrazeného korpusu = exit 2 (rovnaká immutability poistka ako --out).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertions realigned to the English CLI text — "WARNING" marker and "is inside corpus" refusal message emitted by arbitrate.go).
func TestArbitrateCmdRefusesSpotCheckOutInsideCorpus(t *testing.T) {
	corpus := miniArbitrateCorpusPath()
	t.Setenv(envArbiterModel, "fake-strong-model")
	stubArbiterFactory(t, fakeMainArbiter{})
	var stderr bytes.Buffer
	code := runArbitrateCmdIO(context.Background(), []string{
		"--corpus", corpus,
		"--out", filepath.Join(t.TempDir(), "arbitration.json"),
		"--spot-check", "0.2",
		"--spot-check-out", filepath.Join(corpus, arbitrateSpotCheckFile),
	}, new(bytes.Buffer), &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d, chcem 2", code)
	}
	for _, want := range []string{"--spot-check-out", "is inside corpus"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr musí obsahovať %q:\n%s", want, stderr.String())
		}
	}
	if _, err := os.Stat(filepath.Join(corpus, arbitrateSpotCheckFile)); !os.IsNotExist(err) {
		t.Fatalf("spot_check.md sa nesmie zapísať do korpusu (stat err = %v)", err)
	}
}

// TestArbitrateCmdRequiresModel — chýbajúci GNOT_ARBITER_MODEL = exit 1 s menom
// premennej (hodnota sa nikdy nevypisuje).
func TestArbitrateCmdRequiresModel(t *testing.T) {
	t.Setenv(envArbiterModel, "")
	var stderr bytes.Buffer
	code := runArbitrateCmdIO(context.Background(), []string{
		"--corpus", miniArbitrateCorpusPath(), "--out", filepath.Join(t.TempDir(), "arb.json"),
	}, new(bytes.Buffer), &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, chcem 1", code)
	}
	if !strings.Contains(stderr.String(), envArbiterModel) {
		t.Fatalf("stderr musí menovať %s:\n%s", envArbiterModel, stderr.String())
	}
}

// TestArbitrateCmdBadArguments — zlý scope, chýbajúce --out a neznámy argument
// = exit 2 (usage precedent replay-quality).
func TestArbitrateCmdBadArguments(t *testing.T) {
	t.Setenv(envArbiterModel, "fake-strong-model")
	stubArbiterFactory(t, fakeMainArbiter{})
	cases := [][]string{
		{"--corpus", miniArbitrateCorpusPath(), "--out", filepath.Join(t.TempDir(), "a.json"), "--scope", "nope"},
		{"--corpus", miniArbitrateCorpusPath()},
		{"--corpus", miniArbitrateCorpusPath(), "--out", filepath.Join(t.TempDir(), "a.json"), "extra"},
	}
	for _, args := range cases {
		var stderr bytes.Buffer
		if code := runArbitrateCmdIO(context.Background(), args, new(bytes.Buffer), &stderr); code != 2 {
			t.Fatalf("args %v: exit code = %d, chcem 2; stderr:\n%s", args, code, stderr.String())
		}
	}
}

// TestArbitrateCmdUsageDocumentsLiveInvocation — --help dokumentuje live beh
// (env mená, NIE hodnoty).
func TestArbitrateCmdUsageDocumentsLiveInvocation(t *testing.T) {
	var stderr bytes.Buffer
	if code := runArbitrateCmdIO(context.Background(), []string{"--help"}, new(bytes.Buffer), &stderr); code != 2 {
		t.Fatalf("--help exit code = %d, chcem 2 (usage precedent)", code)
	}
	for _, want := range []string{"GNOT_LITELLM_KEY", envArbiterModel, "--scope proven|all", envArbiterMaxTokens, "16384", envArbiterDebug} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("usage musí obsahovať %q:\n%s", want, stderr.String())
		}
	}
}

// unsetenvForTest — dočasné odstránenie premennej (t.Setenv nevie „unset“);
// pôvodný stav sa obnoví v cleanup.
func unsetenvForTest(t *testing.T, key string) {
	t.Helper()
	old, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("os.Unsetenv(%s): %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
			return
		}
		_ = os.Unsetenv(key)
	})
}

// TestResolveArbitrateMaxTokens — default 16384 (AK-85-4a precedent), override
// z GNOT_ARBITER_MAX_TOKENS vrátane medzier, neplatná hodnota = chyba, ktorá
// menuje PREMENNÚ (nikdy hodnotu).
func TestResolveArbitrateMaxTokens(t *testing.T) {
	type tc struct {
		name    string
		raw     string
		set     bool
		want    int
		wantErr bool
	}
	cases := []tc{
		{name: "unset", want: arbitrateMaxTokens},
		{name: "prazdna", raw: "", set: true, want: arbitrateMaxTokens},
		{name: "override", raw: "4096", set: true, want: 4096},
		{name: "medzery", raw: " 8192 ", set: true, want: 8192},
		{name: "nula", raw: "0", set: true, wantErr: true},
		{name: "zaporne", raw: "-5", set: true, wantErr: true},
		{name: "nezmysel", raw: "abc", set: true, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.set {
				t.Setenv(envArbiterMaxTokens, c.raw)
			} else {
				unsetenvForTest(t, envArbiterMaxTokens)
			}
			got, err := resolveArbitrateMaxTokens()
			if c.wantErr {
				if err == nil {
					t.Fatalf("err = nil, chcem chybu pre %q", c.raw)
				}
				if !strings.Contains(err.Error(), envArbiterMaxTokens) {
					t.Fatalf("chyba musí menovať %s: %v", envArbiterMaxTokens, err)
				}
				if strings.Contains(err.Error(), c.raw) && c.raw != "" {
					t.Fatalf("chyba nesmie vypísať hodnotu %q: %v", c.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveArbitrateMaxTokens: %v", err)
			}
			if got != c.want {
				t.Fatalf("max_tokens = %d, chcem %d", got, c.want)
			}
		})
	}
}

// TestArbitrateCmdPassesResolvedMaxTokens — resolved strop sa dostane do
// konštrukcie klienta: default aj override (žiadne live LLM volanie).
func TestArbitrateCmdPassesResolvedMaxTokens(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{name: "default", raw: "", want: arbitrateMaxTokens},
		{name: "override", raw: "4096", want: 4096},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envArbiterModel, "fake-strong-model")
			t.Setenv(envArbiterMaxTokens, c.raw)
			t.Setenv(store.EnvDatabaseURL, "")
			got := 0
			original := newArbiterModel
			newArbiterModel = func(_ string, maxTokens int, _ string) (qualityreplay.ArbiterModel, error) {
				got = maxTokens
				return fakeMainArbiter{}, nil
			}
			t.Cleanup(func() { newArbiterModel = original })

			var stderr bytes.Buffer
			code := runArbitrateCmdIO(context.Background(), []string{
				"--corpus", miniArbitrateCorpusPath(),
				"--out", filepath.Join(t.TempDir(), "arbitration.json"),
				"--limit", "1", "--spot-check", "0",
			}, new(bytes.Buffer), &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
			}
			if got != c.want {
				t.Fatalf("newArbiterModel max_tokens = %d, chcem %d", got, c.want)
			}
		})
	}
}

// TestArbitrateCmdRejectsBadMaxTokensEnv — neplatná hodnota = exit 2 (zlý
// argument) s menom premennej; model sa vôbec nekonštruuje.
func TestArbitrateCmdRejectsBadMaxTokensEnv(t *testing.T) {
	t.Setenv(envArbiterModel, "fake-strong-model")
	t.Setenv(envArbiterMaxTokens, "nie-cislo")
	called := false
	original := newArbiterModel
	newArbiterModel = func(_ string, _ int, _ string) (qualityreplay.ArbiterModel, error) {
		called = true
		return fakeMainArbiter{}, nil
	}
	t.Cleanup(func() { newArbiterModel = original })

	var stderr bytes.Buffer
	code := runArbitrateCmdIO(context.Background(), []string{
		"--corpus", miniArbitrateCorpusPath(), "--out", filepath.Join(t.TempDir(), "arbitration.json"),
	}, new(bytes.Buffer), &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d, chcem 2; stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), envArbiterMaxTokens) {
		t.Fatalf("stderr musí menovať %s:\n%s", envArbiterMaxTokens, stderr.String())
	}
	if called {
		t.Fatalf("neplatný %s nesmie konštruovať klienta", envArbiterMaxTokens)
	}
}

// garbageArbiter — fake model vracajúci neparsovateľnú odpoveď (raw = presne to,
// čo pri glm-5.3 pri finish_reason=length prišlo: prázdny alebo nezmyselný content).
type garbageArbiter struct{ raw string }

// Ask — vždy tá istá neparsovateľná odpoveď.
func (g garbageArbiter) Ask(context.Context, string) (string, error) { return g.raw, nil }

// lengthFinishFake — fake s wire finish_reason (diagnostika bez live LLM).
type lengthFinishFake struct{ garbageArbiter }

// LastFinishReason — simulovaný wire finish_reason.
func (lengthFinishFake) LastFinishReason() string { return "length" }

// TestArbitrateCmdParseErrorDiagnostics — parse chyba vypíše na stderr
// finish_reason + dĺžku contentu; raw odpoveď LEN pri GNOT_ARBITER_DEBUG=1.
func TestArbitrateCmdParseErrorDiagnostics(t *testing.T) {
	const raw = `{"note":"bez pass"}`
	cases := []struct {
		name    string
		debug   string
		wantRaw bool
	}{
		{name: "bez debug", debug: "", wantRaw: false},
		{name: "debug", debug: "1", wantRaw: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envArbiterModel, "fake-strong-model")
			t.Setenv(envArbiterDebug, c.debug)
			t.Setenv(store.EnvDatabaseURL, "")
			stubArbiterFactory(t, lengthFinishFake{garbageArbiter{raw: raw}})

			var stderr bytes.Buffer
			code := runArbitrateCmdIO(context.Background(), []string{
				"--corpus", miniArbitrateCorpusPath(),
				"--out", filepath.Join(t.TempDir(), "arbitration.json"),
				"--limit", "1", "--spot-check", "0",
			}, new(bytes.Buffer), &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
			}
			out := stderr.String()
			for _, want := range []string{
				"parse error",
				"finish_reason=length",
				"content_len=" + strconv.Itoa(len(raw)),
				qualityreplay.QuestionCitationIntegrity,
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("stderr musí obsahovať %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "raw head") != c.wantRaw {
				t.Fatalf("raw head prítomný = %t, chcem %t:\n%s", strings.Contains(out, "raw head"), c.wantRaw, out)
			}
		})
	}
}

// TestArbitrateParseErrorReporterDetails — reporter: finish_reason "n/a" bez
// reasoner schopnosti, debug raw head je UTF-8 safe a oreže sa na 120 znakov.
func TestArbitrateParseErrorReporterDetails(t *testing.T) {
	t.Setenv(envArbiterDebug, "1")
	long := strings.Repeat("á", arbitrateRawHeadRunes+50)
	var stderr bytes.Buffer
	report := arbitrateParseErrorReporter(&stderr, fakeMainArbiter{})
	report(qualityreplay.QuestionCitationIntegrity, long, errors.New("chýba pole pass"))

	out := stderr.String()
	for _, want := range []string{"finish_reason=n/a", "content_len=" + strconv.Itoa(len(long)), strings.Repeat("á", arbitrateRawHeadRunes) + "..."} {
		if !strings.Contains(out, want) {
			t.Fatalf("stderr musí obsahovať %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, strings.Repeat("á", arbitrateRawHeadRunes+1)) {
		t.Fatalf("debug raw head nesmie vypísať viac ako %d znakov:\n%s", arbitrateRawHeadRunes, out)
	}
}

// TestResolveArbitrateReasoningEffort — knob sa otrimuje a prázdna/nenastavená
// hodnota znamená "" (parameter sa NEPOSIELA). Klient ZÁMERNE nevaliduje enum
// povolených hodnôt — líši sa per model a patrí gatewayi (#193).
func TestResolveArbitrateReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		set  bool
		want string
	}{
		{name: "nenastavene", set: false, want: ""},
		{name: "prazdne", raw: "", set: true, want: ""},
		{name: "medzery", raw: "   ", set: true, want: ""},
		{name: "low", raw: "low", set: true, want: "low"},
		{name: "trim", raw: "  low \n", set: true, want: "low"},
		{name: "nevalidne sa nevaliduje", raw: "banana", set: true, want: "banana"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.set {
				t.Setenv(envArbiterReasoningEffort, c.raw)
			} else {
				unsetenvForTest(t, envArbiterReasoningEffort)
			}
			if got := resolveArbitrateReasoningEffort(); got != c.want {
				t.Fatalf("reasoning_effort = %q, chcem %q", got, c.want)
			}
		})
	}
}

// TestArbitrateCmdPassesReasoningEffort — resolved knob sa dostane do
// konštrukcie klienta: unset = "" (pôvodné správanie), nastavené = otrimovaná
// hodnota (žiadne live LLM volanie — seam).
func TestArbitrateCmdPassesReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		set  bool
		want string
	}{
		{name: "unset", set: false, want: ""},
		{name: "low", raw: "low", set: true, want: "low"},
		{name: "trim", raw: "  high  ", set: true, want: "high"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envArbiterModel, "fake-strong-model")
			t.Setenv(store.EnvDatabaseURL, "")
			if c.set {
				t.Setenv(envArbiterReasoningEffort, c.raw)
			} else {
				unsetenvForTest(t, envArbiterReasoningEffort)
			}
			got := "sentinel"
			original := newArbiterModel
			newArbiterModel = func(_ string, _ int, reasoningEffort string) (qualityreplay.ArbiterModel, error) {
				got = reasoningEffort
				return fakeMainArbiter{}, nil
			}
			t.Cleanup(func() { newArbiterModel = original })

			var stderr bytes.Buffer
			code := runArbitrateCmdIO(context.Background(), []string{
				"--corpus", miniArbitrateCorpusPath(),
				"--out", filepath.Join(t.TempDir(), "arbitration.json"),
				"--limit", "1", "--spot-check", "0",
			}, new(bytes.Buffer), &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
			}
			if got != c.want {
				t.Fatalf("newArbiterModel reasoning_effort = %q, chcem %q", got, c.want)
			}
		})
	}
}

// arbitrateWireFakeKey — fake LiteLLM kľúč pre httptest server (nikdy reálna
// hodnota; test overuje len Authorization hlavičku, kľúč sa nikam neloguje).
const arbitrateWireFakeKey = "test-key-wire-not-secret"

// TestArbitrateWireReasoningEffort — end-to-end wire test: reálny
// agentloop.LiteLLMClient proti httptest serveru. Nastavený knob = kľúč
// reasoning_effort na wire; nenastavený = kľúč ABSENT (omitempty). Pinuje aj
// model + max_tokens a počet volaní (3 otázky pre 1 investigáciu).
func TestArbitrateWireReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		set  bool
	}{
		{name: "nastavene", set: true},
		{name: "nenastavene", set: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					http.NotFound(w, r)
					return
				}
				if r.Header.Get("Authorization") != "Bearer "+arbitrateWireFakeKey {
					http.Error(w, "bad auth", http.StatusUnauthorized)
					return
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				mu.Lock()
				bodies = append(bodies, string(raw))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"pass\":true,\"note\":\"wire ok\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
			}))
			defer srv.Close()

			t.Setenv(config.EnvLiteLLMBaseURL, srv.URL)
			t.Setenv(config.EnvLiteLLMKey, arbitrateWireFakeKey)
			t.Setenv(envArbiterModel, "fake-strong-model")
			t.Setenv(store.EnvDatabaseURL, "")
			if c.set {
				t.Setenv(envArbiterReasoningEffort, "low")
			} else {
				unsetenvForTest(t, envArbiterReasoningEffort)
			}

			var stderr bytes.Buffer
			code := runArbitrateCmdIO(context.Background(), []string{
				"--corpus", miniArbitrateCorpusPath(),
				"--out", filepath.Join(t.TempDir(), "arbitration.json"),
				"--scope", "proven", "--limit", "1", "--spot-check", "0",
			}, new(bytes.Buffer), &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
			}

			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != 3 {
				t.Fatalf("LLM volaní = %d, chcem 3 (3 otázky × 1 investigácia)", len(bodies))
			}
			for i, body := range bodies {
				for _, want := range []string{`"model":"fake-strong-model"`, `"max_tokens":16384`} {
					if !strings.Contains(body, want) {
						t.Fatalf("volanie %d: wire telo neobsahuje %s:\n%s", i, want, body)
					}
				}
				hasEffort := strings.Contains(body, `"reasoning_effort":"low"`)
				if hasEffort != c.set {
					t.Fatalf("volanie %d: reasoning_effort na wire = %t, chcem %t:\n%s", i, hasEffort, c.set, body)
				}
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
