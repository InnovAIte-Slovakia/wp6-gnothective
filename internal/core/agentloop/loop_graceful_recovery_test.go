// Testy S3/S4 graceful recovery (requirement): konverzný re-prompt pre
// čistý free-text (ErrFreeTextResponse) — model s bohatým kontextom (syntézová
// fáza, 8+ tool volaní) odpovie prózou namiesto JSON obálky; loop namiesto
// klasického repair turnu pošle JEDEN konverzný re-prompt a spracuje
// konvertovanú obálku. Bez plného re-runu (pôvodný bug: 14×
// protocol_parse_failed → outer re-run ×3, ~430K tok, 3/7 protocol_error).
//
// AK mapping (#166): AK-1 = TestAgentLoop_FreeTextConversionRecovers (T2,
// pozitívna) + TestAgentLoop_FreeTextConversionFailureIsProtocolError (T3,
// negatívna). AK-2 = T2 IS AK-2 (long-synthesis deterministický fixture: >8
// tool-call kôl — konštanta toolRounds=9 — a nula protocol_error výstupov;
// samostatný T4 netreba). AK-3/AK-4 = post-deploy live meranie (24h
// protocol_error rate) + manuálna SQL re-queue DLQ 170de71b — mimo unit scope.
//
// Čisto in-memory (fakeLLM/fakeToolRunner/fakeRecorder/fakeSink z loop_test.go),
// deterministické, žiadny reálny model (pitfall note: raw assertions).
package agentloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// recLogger — Logger seam pre graceful-recovery testy: zbiera Warn AJ Info
// (normLogger v timeline_normalize_test.go zbiera len Warn; protocol_conversion_used
// je Info-level signál).
type recLogger struct {
	warns []string
	infos []string
}

func (l *recLogger) Info(msg string, _ map[string]any) { l.infos = append(l.infos, msg) }
func (l *recLogger) Error(string, map[string]any)      {}
func (l *recLogger) Warn(msg string, _ map[string]any) { l.warns = append(l.warns, msg) }

// hasMsg — presná zhoda msg mena v zozname (hasWarn z timeline testov je len pre Warn).
func hasMsg(msgs []string, want string) bool {
	for _, m := range msgs {
		if m == want {
			return true
		}
	}
	return false
}

// freeTextProse — realistická produkčná próza (syntézová fáza po bohatom
// kontexte): žiadne zátvorky, žiadna ohrada → žiadny JSON kandidát.
const freeTextProse = "Final answer (not a schema-conforming action) — insufficient tool evidence for a report. " +
	"After the tool rounds above I can summarize: latency spiked during the deploy window and recovered."

// T1 — pure klasifikácia: próza → ErrFreeTextResponse; malformed/truncated/
// fenced → NIE free-text. Overuje wrap semantics (errors.As na *ErrInvalidEnvelope
// ostáva true) aj message-kompatibilitu fallthrough cesty.
func TestParseModelResponseExt_FreeTextClassification(t *testing.T) {
	freeText := []struct {
		name string
		raw  string
	}{
		{"pure prose no braces", freeTextProse},
		{"balanced syntax-broken object", `{"a": bad}`},
	}
	for _, tc := range freeText {
		t.Run("free/"+tc.name, func(t *testing.T) {
			resp, extracted, discarded, err := parseModelResponseExt(tc.raw)
			if err == nil || resp != nil || extracted || discarded != 0 {
				t.Fatalf("raw=%q: resp=%v extracted=%v discarded=%d err=%v", tc.raw, resp, extracted, discarded, err)
			}
			var ft *ErrFreeTextResponse
			if !errors.As(err, &ft) {
				t.Fatalf("raw=%q: err=%v, čakám ErrFreeTextResponse", tc.raw, err)
			}
			// Wrap semantics (invariant #5): ErrInvalidEnvelope chain ostáva živý.
			var env *ErrInvalidEnvelope
			if !errors.As(err, &env) || env.Field != "action" {
				t.Fatalf("raw=%q: ErrInvalidEnvelope chain zlyhal: err=%v env=%+v", tc.raw, err, env)
			}
			if !strings.Contains(err.Error(), "invalid JSON") {
				t.Fatalf("raw=%q: message kompatibilita (invalid JSON text): %v", tc.raw, err)
			}
		})
	}
	notFreeText := []struct {
		name string
		raw  string
	}{
		{"truncated object (truncation gate)", `{"action":"tool_call","tool":"loki"`},
		{"unterminated fence (truncation gate)", "```json\n{\"action\":\"tool_call\",\"tool\":\"loki\""},
		{"unknown action (valid JSON envelope error)", `{"action":"frobnicate"}`},
		{"type error (extractable candidate exists)", `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},"history":{"timeline":123}}}`},
	}
	for _, tc := range notFreeText {
		t.Run("nonfree/"+tc.name, func(t *testing.T) {
			_, _, _, err := parseModelResponseExt(tc.raw)
			if err == nil {
				t.Fatalf("raw=%q: err=nil, čakám chybu", tc.raw)
			}
			var ft *ErrFreeTextResponse
			if errors.As(err, &ft) {
				t.Fatalf("raw=%q: klasifikované ako free-text, čakám klasickú chybu: %v", tc.raw, err)
			}
		})
	}
	t.Run("successful parses are not free-text", func(t *testing.T) {
		for _, raw := range []string{
			"```json\n{\"action\":\"plan\"}\n```",
			`prefix {"action":"plan"} suffix`,
		} {
			if _, _, _, err := parseModelResponseExt(raw); err != nil {
				t.Fatalf("raw=%q: neočakávaná chyba %v", raw, err)
			}
		}
	})
}

// S2 coverage: statický render konverznej inštrukcie + syntézová disciplína
// v systémovom prompte (few-shot príklad + ONE recovery request kontrakt).
func TestRenderConversionInstruction_Static(t *testing.T) {
	got := renderConversionInstruction()
	if got != conversionInstruction {
		t.Fatalf("renderConversionInstruction != conversionInstruction")
	}
	for _, want := range []string{
		"Convert your previous reply into EXACTLY ONE JSON object",
		"Do not gather new evidence",
		"Reply with the JSON object and nothing else",
		repairInstructionExample, // reuse valid-envelope ukážky (tón/štruktúra repairu)
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("conversionInstruction neobsahuje %q", want)
		}
	}
	if strings.Contains(got, repairInstructionPrefix) {
		t.Fatalf("konverzia nemá začínať repair vetou (iná úloha: konvertovať prózu, nie opraviť pole)")
	}
}

func TestBuildSystemPrompt_SynthesisDiscipline(t *testing.T) {
	p := BuildSystemPrompt()
	for _, want := range []string{
		"never prose, never commentary outside the JSON",
		"end the investigation with the final_report action; do not answer in prose",
		synthesisEnvelopeExample,
		"ONE recovery request",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt neobsahuje %q (#166 S2)", want)
		}
	}
}

// T2 (AK-1 pozitívna + AK-2 long-synthesis): 9 validných tool_call kôl (AK-2:
// >8 kôl, bohatý kontext) → free-text próza → JEDEN konverzný re-prompt →
// validný final_report. Bez ErrProtocolError, bez klasického repair turnu;
// konverzná inštrukcia nasleduje hneď za prózou v tom istom requeste.
func TestAgentLoop_FreeTextConversionRecovers(t *testing.T) {
	const toolRounds = 9 // AK-2: >8 tool-call kôl, 0 protocol_error výstupov
	responses := make([]LLMResponse, 0, toolRounds+2)
	for i := 0; i < toolRounds; i++ {
		responses = append(responses, resp(
			fmt.Sprintf(`{"action":"tool_call","tool":"loki","args":{"query":"q%d"}}`, i), 5, 5))
	}
	responses = append(responses, resp(freeTextProse, 20, 80))
	responses = append(responses, resp(
		`{"action":"final_report","final_report":{"root_cause":{"statement":"deploy window"}}}`, 15, 10))

	llm := &fakeLLM{responses: responses}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	log := &recLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("graceful recovery: Err=%v (AK-1: konverzia má zachrániť beh)", out.Err)
	}
	if tr.calls != toolRounds {
		t.Fatalf("tool calls=%d, čakám %d (>8 = AK-2)", tr.calls, toolRounds)
	}
	if llm.calls != toolRounds+2 {
		t.Fatalf("LLM calls=%d, čakám %d (%d tool + próza + 1 konverzia)", llm.calls, toolRounds+2, toolRounds)
	}
	if sink.calls != 1 || sink.reports[0].RootCause.Statement != "deploy window" {
		t.Fatalf("report: calls=%d reports=%+v", sink.calls, sink.reports)
	}
	// Diagnostika: pôvodný failure ostáva v logu, konverzia je Info signál.
	if !hasMsg(log.warns, "protocol_parse_failed") {
		t.Fatalf("chýba WARN protocol_parse_failed (pôvodný failure)")
	}
	if !hasMsg(log.infos, "protocol_conversion_used") {
		t.Fatalf("chýba Info protocol_conversion_used: %v", log.infos)
	}
	if hasMsg(log.warns, "protocol_conversion_failed") {
		t.Fatalf("protocol_conversion_failed nesmie byť pri úspešnej konverzii")
	}
	// Žiadny klasický repair turn: repair inštrukcia sa NIKDY neposlala.
	if hasContent(allContents(llm.reqs), repairInstructionPrefix) {
		t.Fatalf("klasický repair turn sa nesmie spustiť pri free-text ceste")
	}
	// Konverzná inštrukcia nasleduje hneď za prózou (posledný request).
	last := llm.reqs[len(llm.reqs)-1]
	idx := -1
	for i, m := range last.Messages {
		if m.Content == freeTextProse {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(last.Messages) || last.Messages[idx+1].Content != renderConversionInstruction() {
		t.Fatalf("konverzná inštrukcia nemá nasledovať za prózou; idx=%d msgs=%d", idx, len(last.Messages))
	}
}

// T3 (AK-1 negatívna): dva free-texty → presne 2 LLM calls (initial +
// konverzia, žiadna slučka), ErrProtocolError PRIAMO (pitfall note —
// klasifikovateľné DefaultStallClassifier-om ako protocol_error, NIE wrapLLM
// podľa pitfall note), žiadny report, žiadny klasický repair.
func TestAgentLoop_FreeTextConversionFailureIsProtocolError(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(freeTextProse, 5, 5),
		resp("Still prose — no JSON envelope here either.", 5, 5),
	}}
	sink := &fakeSink{}
	log := &recLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, ErrProtocolError) {
		t.Fatalf("Err=%v, čakám ErrProtocolError (bare, PIT-2026-0115)", out.Err)
	}
	if errors.Is(out.Err, ErrLLMUnavailable) {
		t.Fatalf("ErrProtocolError nesmie byť wrapLLM-ovaný (PIT-2026-0117)")
	}
	if sr, ok := (investigate.DefaultStallClassifier{}).Classify(out.Err); !ok || sr != investigate.StallReasonProtocolError {
		t.Fatalf("stall klasifikácia: sr=%v ok=%v, čakám protocol_error", sr, ok)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám presne 2 (initial + 1 konverzia, žiadna slučka)", llm.calls)
	}
	if sink.calls != 0 {
		t.Fatalf("report saved=%d, čakám 0", sink.calls)
	}
	if !hasMsg(log.warns, "protocol_conversion_failed") {
		t.Fatalf("chýba WARN protocol_conversion_failed: %v", log.warns)
	}
	if hasMsg(log.infos, "protocol_conversion_used") {
		t.Fatalf("protocol_conversion_used nesmie byť pri zlyhanej konverzii")
	}
	// Konverzný request prebehol práve raz a klasický repair sa nespustil.
	conts := allContents(llm.reqs)
	if n := countContent(conts, "Convert your previous reply into EXACTLY ONE JSON object"); n != 1 {
		t.Fatalf("konverzná inštrukcia poslaná %d×, čakám 1", n)
	}
	if hasContent(conts, repairInstructionPrefix) {
		t.Fatalf("klasický repair sa nesmie spustiť pri free-text ceste")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
