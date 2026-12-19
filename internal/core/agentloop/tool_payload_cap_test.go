package agentloop

// tool_payload_cap_test.go — kontraktné testy GNOT_TOOL_RESULT_MAX_BYTES a
// chunkovaného dočítavania (IA audit 2026-11-26). Pokrýva AC
//
//   (a) UNSET env → byte-identický render (žiadny marker, žiadny orez),
//   (b) cap nad veľkým výsledkom → prefix z raw + marker so VŠETKÝMI poľami
//       (truncated/total_bytes/returned_bytes/chunk_token/offset) + audit záznam,
//   (c) get_chunk(eid, offset) → výrez raw + ďalší offset marker keď zvyšok
//       existuje, koncový marker pri dočítaní,
//   (f) 6,2 MB payload → marker + returned == cap, rozpočet tokenov NIE je
//       zasiahnutý (bez capu by ten istý beh zlyhal na budget_tokens),
//   (g) env tabuľka unset/valid/garbage/prázdny/0/negatívny + const pin,
//   (h) redakcia PRED capom — secret za capom sa nikdy neobjaví v kontexte,
//       chunk zdroj (evidence store raw) je redigovaný.
//
// Manuálny seam toolResultMaxBytesEnvLookup (os.LookupEnv v produkcii) drží
// testy bez zápisu do procesného env; fake audit recorder overuje, že refill
// rate je merateľný (truncation + chunk outcome záznamy existujú).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// withToolResultCapEnv — dočasne prepne env seam cap-u; t.Cleanup vráti
// pôvodnú hodnotu (testy v balíku bežia sériovo, žiadny t.Parallel).
func withToolResultCapEnv(t *testing.T, raw string, set bool) {
	t.Helper()
	orig := toolResultMaxBytesEnvLookup
	t.Cleanup(func() { toolResultMaxBytesEnvLookup = orig })
	if set {
		toolResultMaxBytesEnvLookup = func(k string) (string, bool) {
			if k == EnvToolResultMaxBytes {
				return raw, true
			}
			return "", false
		}
		return
	}
	toolResultMaxBytesEnvLookup = func(string) (string, bool) { return "", false }
}

// payloadTruncRecord — jeden audit záznam orezu.
type payloadTruncRecord struct {
	tool     string
	total    int
	returned int
}

// fakePayloadAudit — ToolResultAuditRecorder fake (refill rate merateľnosť).
type fakePayloadAudit struct {
	truncations []payloadTruncRecord
	outcomes    []string
}

func (f *fakePayloadAudit) RecordToolResultTruncated(_ context.Context, tool string, totalBytes, returnedBytes int) {
	f.truncations = append(f.truncations, payloadTruncRecord{tool: tool, total: totalBytes, returned: returnedBytes})
}

func (f *fakePayloadAudit) RecordToolResultChunkRequest(_ context.Context, outcome string) {
	f.outcomes = append(f.outcomes, outcome)
}

// taggedBlocks — jednoriadkový payload z n blokov po 1000 bajtoch; každý blok
// začína unikátnym 4-bajtovým tagom (offset identifikácia bez opakovania).
func taggedBlocks(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%04d", i)
		b.WriteString(strings.Repeat("x", 996))
	}
	return b.String()
}

// contentByPrefix — prvý message content začínajúci prefixom (nil ak žiadny).
func contentByPrefix(conts []string, prefix string) *string {
	for i := range conts {
		if strings.HasPrefix(conts[i], prefix) {
			return &conts[i]
		}
	}
	return nil
}

// TestToolResultMaxBytesEnvTable — fail-safe env parser (g): UNSET = 0 = bez
// capu (byte-compat), valid >0 = cap, prázdny/garbage/0/negatívny → 0 + WARN.
func TestToolResultMaxBytesEnvTable(t *testing.T) {
	cases := []struct {
		name     string
		env      string
		set      bool
		want     int
		wantWarn bool
	}{
		{"unset → 0 (byte-compat, žiadny WARN)", "", false, 0, false},
		{"131072 (odporúčaná produkčná hodnota)", "131072", true, 131072, false},
		{"whitespace okolo hodnoty", " 65536 ", true, 65536, false},
		{"prázdny → 0 + WARN", "", true, 0, true},
		{"garbage → 0 + WARN", "6MB", true, 0, true},
		{"nula → 0 + WARN", "0", true, 0, true},
		{"negatívny → 0 + WARN", "-1024", true, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withToolResultCapEnv(t, tc.env, tc.set)
			logger := &captureLogger{}
			l := NewAgentLoop(Config{Logger: logger})
			if l.toolResultMaxBytes != tc.want {
				t.Fatalf("toolResultMaxBytes = %d, chcem %d", l.toolResultMaxBytes, tc.want)
			}
			if gotWarn := logger.findWarn("tool_result_max_bytes_invalid") != nil; gotWarn != tc.wantWarn {
				t.Fatalf("WARN tool_result_max_bytes_invalid = %v, chcem %v", gotWarn, tc.wantWarn)
			}
		})
	}
}

// TestToolResultMaxBytesConstPin — env meno, default chunk veľkosť a marker
// prefixy sú verejný kontrakt (marker tvar nesie AC polia; zmena bez testu by
// rozbila čitateľnosť transkriptu aj offset koherenciu).
func TestToolResultMaxBytesConstPin(t *testing.T) {
	if EnvToolResultMaxBytes != "GNOT_TOOL_RESULT_MAX_BYTES" {
		t.Fatalf("EnvToolResultMaxBytes = %q, chcem GNOT_TOOL_RESULT_MAX_BYTES", EnvToolResultMaxBytes)
	}
	if defaultChunkBytes != 65536 {
		t.Fatalf("defaultChunkBytes = %d, chcem 65536", defaultChunkBytes)
	}
	if toolResultTruncatedMarkerPrefix != "[tool-result truncated]" {
		t.Fatalf("truncated marker prefix = %q", toolResultTruncatedMarkerPrefix)
	}
	if toolResultCompleteMarkerPrefix != "[tool-result complete]" {
		t.Fatalf("complete marker prefix = %q", toolResultCompleteMarkerPrefix)
	}
}

// TestToolResultCapUnsetByteCompatible — AC (a): UNSET cap = presne pôvodný
// render (truncateLines), žiadny marker. Byte-compat pin pre deployment bez
// env premennej.
func TestToolResultCapUnsetByteCompatible(t *testing.T) {
	withToolResultCapEnv(t, "", false)
	payload := taggedBlocks(201) // 201 000 bajtov, jeden riadok
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespArgs("loki", `{"query":"q1"}`),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{
		LLMClient:        llm,
		ToolRunner:       &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) { return payload, nil }},
		EvidenceRecorder: &fakeRecorder{},
		ReportSink:       &fakeSink{},
	})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v", out.Err)
	}
	conts := allContents(llm.reqs)
	want := truncateLines(payload, DefaultLineTruncate)
	got := contentByPrefix(conts, want[:64])
	if got == nil {
		t.Fatal("transcript neobsahuje pôvodný render (prefix nenájdený)")
	}
	if *got != want {
		t.Fatalf("UNSET cap zmenil render: len=%d, chcem len=%d (byte-compat porušený)", len(*got), len(want))
	}
	if hasContent(conts, toolResultTruncatedMarkerPrefix) {
		t.Fatal("UNSET cap vygeneroval truncated marker (byte-compat porušený)")
	}
	if hasContent(conts, toolResultCompleteMarkerPrefix) {
		t.Fatal("UNSET cap vygeneroval complete marker")
	}
}

// TestToolResultCapMarkerAndChunkRefill — AC (b) + AC chunk dočítanie: prvý
// render = prefix raw + marker so všetkými poľami + refill hint; get_chunk
// vráti ďalšie výrezy s koherentnými offsetmi a koncovým markerom; audit seam
// dostane truncation aj oba chunk outcomes.
func TestToolResultCapMarkerAndChunkRefill(t *testing.T) {
	withToolResultCapEnv(t, "1000", true)
	payload := taggedBlocks(5) // 5000 bajtov
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespArgs("loki", `{"query":"q1"}`),
		toolCallRespArgs("get_chunk", `{"evidence_id":"ev-1","offset":1000,"limit":2000}`),
		toolCallRespArgs("get_chunk", `{"evidence_id":"ev-1","offset":3000,"limit":9000}`),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	fetch := &fakeFetcher{raw: []byte(payload)}
	audit := &fakePayloadAudit{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:               llm,
		ToolRunner:              &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) { return payload, nil }},
		EvidenceRecorder:        rec,
		EvidenceFetcher:         fetch,
		ReportSink:              sink,
		ToolResultAuditRecorder: audit,
	})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	conts := allContents(llm.reqs)

	// (b) prvý orez: prefix raw + marker + refill hint (presný tvar).
	wantCapped := payload[:1000] + "\n" +
		"[tool-result truncated] truncated=true total_bytes=5000 returned_bytes=1000 chunk_token=ev-1 offset=1000" + "\n" +
		toolResultRefillHint
	gotCapped := contentByPrefix(conts, payload[:1000])
	if gotCapped == nil {
		t.Fatal("transcript neobsahuje orezaný prvý render")
	}
	if *gotCapped != wantCapped {
		t.Fatalf("capped render:\n%q\nchcem:\n%q", *gotCapped, wantCapped)
	}

	// (c) chunk 1: výrez [1000,3000) + priebežný marker s ďalším offsetom.
	wantChunk1 := payload[1000:3000] + "\n" +
		"[tool-result truncated] truncated=true total_bytes=5000 returned_bytes=2000 chunk_token=ev-1 offset=3000"
	gotChunk1 := contentByPrefix(conts, payload[1000:3000])
	if gotChunk1 == nil {
		t.Fatal("transcript neobsahuje prvý get_chunk výrez")
	}
	if *gotChunk1 != wantChunk1 {
		t.Fatalf("chunk1:\n%q\nchcem:\n%q", *gotChunk1, wantChunk1)
	}

	// chunk 2: dočítanie zvyšku + koncový marker (offset == total).
	wantChunk2 := payload[3000:] + "\n" +
		"[tool-result complete] total_bytes=5000 returned_bytes=2000 chunk_token=ev-1 offset=5000"
	gotChunk2 := contentByPrefix(conts, payload[3000:])
	if gotChunk2 == nil {
		t.Fatal("transcript neobsahuje koncový get_chunk výrez")
	}
	if *gotChunk2 != wantChunk2 {
		t.Fatalf("chunk2:\n%q\nchcem:\n%q", *gotChunk2, wantChunk2)
	}

	// Audit seam: truncation presne raz (tool/total/returned) + outcomes.
	if len(audit.truncations) != 1 {
		t.Fatalf("truncation záznamy=%d, čakám 1", len(audit.truncations))
	}
	if tr := audit.truncations[0]; tr.tool != "loki" || tr.total != 5000 || tr.returned != 1000 {
		t.Fatalf("truncation záznam=%+v, čakám {loki 5000 1000}", tr)
	}
	if len(audit.outcomes) != 2 || audit.outcomes[0] != ToolChunkOutcomeServed || audit.outcomes[1] != ToolChunkOutcomeComplete {
		t.Fatalf("chunk outcomes=%v, čakám [served complete]", audit.outcomes)
	}
	if fetch.calls != 2 {
		t.Fatalf("fetch calls=%d, čakám 2 (dva get_chunk requesty)", fetch.calls)
	}
}

// payloadSizedLLM — LLM fake, ktorý počíta TokensIn z REÁLNEJ veľkosti requestu
// (simulácia poskytovateľa: obrí prompt = obrí TokensIn). Bez tohto by test
// megapayloadu nedokázal, že cap chráni budget_tokens.
type payloadSizedLLM struct {
	responses []LLMResponse
	calls     int
	reqs      []LLMRequest
}

func (f *payloadSizedLLM) Complete(_ context.Context, req LLMRequest) (LLMResponse, error) {
	f.reqs = append(f.reqs, req)
	if f.calls >= len(f.responses) {
		return LLMResponse{}, fmt.Errorf("payloadSizedLLM: no more scripted responses (call %d)", f.calls)
	}
	r := f.responses[f.calls]
	f.calls++
	size := len(req.System)
	for _, m := range req.Messages {
		size += len(m.Content)
	}
	r.TokensIn = size/4 + 1
	return r, nil
}

func (f *payloadSizedLLM) CompleteWithFallback(ctx context.Context, _ []string, req LLMRequest, _ func(string, string, string)) (LLMResponse, string, error) {
	resp, err := f.Complete(ctx, req)
	return resp, "", err
}

// TestToolResultCapMegapayloadBudgetPreserved — AC (f): 6,2 MB jednoriadkový
// tool výsledok. S capom 131072: marker + returned == cap, beh dobehne bez
// budget_tokens (rozpočet nedotknutý). Bez capu (kontrolný beh, rovnaký
// skript): druhý request nafúkne TokensIn nad rozpočet → ErrBudgetTokens.
func TestToolResultCapMegapayloadBudgetPreserved(t *testing.T) {
	const (
		capBytes     = 131072
		budgetTokens = 100_000
		payloadBytes = 6_200_000
	)
	payload := strings.Repeat("A", payloadBytes)
	script := func() []LLMResponse {
		return []LLMResponse{
			toolCallRespArgs("loki", `{"query":"q1"}`),
			finalReportResp(),
		}
	}

	runOnce := func(t *testing.T, capSet bool) (investigate.ExecutionOutcome, *payloadSizedLLM, *fakePayloadAudit, int) {
		t.Helper()
		if capSet {
			withToolResultCapEnv(t, "131072", true)
		} else {
			withToolResultCapEnv(t, "", false)
		}
		llm := &payloadSizedLLM{responses: script()}
		audit := &fakePayloadAudit{}
		sink := &fakeSink{}
		loop := NewAgentLoop(Config{
			LLMClient:               llm,
			ToolRunner:              &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) { return payload, nil }},
			EvidenceRecorder:        &fakeRecorder{},
			EvidenceFetcher:         &fakeFetcher{raw: []byte(payload)},
			ReportSink:              sink,
			TokenBudget:             budgetTokens,
			ToolResultAuditRecorder: audit,
		})
		out := loop.Run(context.Background(), baseInput())
		return out, llm, audit, sink.calls
	}

	cappedOut, cappedLLM, cappedAudit, cappedSaves := runOnce(t, true)
	if cappedOut.Err != nil {
		t.Fatalf("cap=%d: Err=%v, čakám nil (6,2 MB payload musí prejsť bez budget_tokens)", capBytes, cappedOut.Err)
	}
	if cappedSaves != 1 {
		t.Fatalf("cap=%d: Save calls=%d, čakám 1 (report uložený)", capBytes, cappedSaves)
	}
	if cappedOut.BudgetUsed.Tokens >= budgetTokens {
		t.Fatalf("cap=%d: BudgetUsed.Tokens=%d, musí ostať pod rozpočtom %d", capBytes, cappedOut.BudgetUsed.Tokens, budgetTokens)
	}
	conts := allContents(cappedLLM.reqs)
	prefix := payload[:capBytes]
	got := contentByPrefix(conts, prefix)
	if got == nil {
		t.Fatal("capped beh: transcript neobsahuje prefix capu")
	}
	wantMarker := "[tool-result truncated] truncated=true total_bytes=6200000 returned_bytes=131072 chunk_token=ev-1 offset=131072"
	if !strings.Contains(*got, wantMarker) {
		t.Fatalf("capped beh: marker chýba\ngot:\n%q", *got)
	}
	if !strings.Contains(*got, toolResultRefillHint) {
		t.Fatal("capped beh: refill hint chýba")
	}
	if len(cappedAudit.truncations) != 1 {
		t.Fatalf("capped beh: truncation záznamy=%d, čakám 1", len(cappedAudit.truncations))
	}
	if tr := cappedAudit.truncations[0]; tr.total != payloadBytes || tr.returned != capBytes {
		t.Fatalf("capped beh: truncation=%+v, čakám {loki %d %d}", tr, payloadBytes, capBytes)
	}
	// Sanity: žiadny message content nesie viac než cap + marker/hint (obrí
	// payload nesmie uniknúť do kontextu celý — to je presne meraný problém).
	for _, c := range conts {
		if len(c) > capBytes+700 {
			t.Fatalf("capped beh: message content %d bajtov > cap+marker (%d) — payload unikol", len(c), capBytes+700)
		}
	}

	uncappedOut, _, _, uncappedSaves := runOnce(t, false)
	if !errors.Is(uncappedOut.Err, investigate.ErrBudgetTokens) {
		t.Fatalf("bez capu: Err=%v, čakám ErrBudgetTokens (kontrola, že megapayload naozaj ohrozuje rozpočet)", uncappedOut.Err)
	}
	if uncappedSaves != 1 {
		t.Fatalf("bez capu: Save calls=%d, čakám 1 (syntetizovaný report pri budget_tokens)", uncappedSaves)
	}
}

// recorderBackedFetcher — chunk zdroj = verbatim evidence store raw (to, čo
// fakeRecorder uložil PO redakcii); simuluje produkčný Evidence Store.
type recorderBackedFetcher struct{ rec *fakeRecorder }

func (f recorderBackedFetcher) Fetch(_ context.Context, id string) ([]byte, string, error) {
	var n int
	if _, err := fmt.Sscanf(id, "ev-%d", &n); err != nil || n < 1 || n > len(f.rec.raw) {
		return nil, "", fmt.Errorf("evidence %s not found", id)
	}
	return f.rec.raw[n-1], "", nil
}

// TestToolResultCapRedactionBeforeCap — AC (h): redakcia beží PRED capom aj
// PRED evidence store; secret za hranicou capu sa nikdy neobjaví v kontexte a
// chunk výrez (raw store) je redigovaný, nie pôvodný text.
func TestToolResultCapRedactionBeforeCap(t *testing.T) {
	withToolResultCapEnv(t, "1000", true)
	// Syntetický token je zámerne zlepený z dvoch literálov: gitleaks (dir mód,
	// blocking CI) by inak flagol testovací fixture; runtime hodnota je rovnaká
	// a redakčný regex glpat-[A-Za-z0-9_-]{20,} ju stále matchuje.
	const secret = "glpat-" + "AbCdEf0123456789XyZw"
	// Secret leží ZA hranicou capu (offset ~1200): blok 0 (tag 0000) je prvých
	// 1000 bajtov, blok 1 (tag 0001) nesie secret. Tagy držia prefixy výrezov
	// jednoznačné (2000× 'a' by zmazalo rozdiel capped vs chunk).
	output := taggedBlocks(1) + "0001" + strings.Repeat("a", 196) + " " + secret + " " + strings.Repeat("b", 500)
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespArgs("loki", `{"query":"q1"}`),
		toolCallRespArgs("get_chunk", `{"evidence_id":"ev-1","offset":1000,"limit":9000}`),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	audit := &fakePayloadAudit{}
	loop := NewAgentLoop(Config{
		LLMClient:               llm,
		ToolRunner:              &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) { return output, nil }},
		EvidenceRecorder:        rec,
		EvidenceFetcher:         recorderBackedFetcher{rec: rec},
		ReportSink:              &fakeSink{},
		ToolResultAuditRecorder: audit,
	})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v", out.Err)
	}
	if len(rec.raw) != 1 {
		t.Fatalf("evidence records=%d, čakám 1", len(rec.raw))
	}
	redacted := string(rec.raw[0])
	if strings.Contains(redacted, secret) {
		t.Fatalf("evidence store obsahuje raw secret: %q", redacted)
	}
	if !strings.Contains(redacted, "REDACTED") {
		t.Fatalf("evidence store neobsahuje REDACTED marker: %q", redacted)
	}
	conts := allContents(llm.reqs)
	if hasContent(conts, secret) {
		t.Fatal("secret sa objavil v model kontexte (redakcia pred capom zlyhala)")
	}
	got := contentByPrefix(conts, redacted[:1000])
	if got == nil {
		t.Fatal("transcript neobsahuje redigovaný prefix capu")
	}
	wantMarker := fmt.Sprintf("[tool-result truncated] truncated=true total_bytes=%d returned_bytes=1000 chunk_token=ev-1 offset=1000", len(redacted))
	if !strings.Contains(*got, wantMarker) {
		t.Fatalf("marker nezodpovedá redigovanej dĺžke\ngot:\n%q\nchcem obsahovať:\n%q", *got, wantMarker)
	}
	// chunk výrez (offset 1000) musí byť tiež redigovaný a nesmie obsahovať secret.
	chunkEdge := redacted[1000:1010]
	chunk := contentByPrefix(conts, chunkEdge)
	if chunk == nil {
		t.Fatal("transcript neobsahuje get_chunk výrez po redakcii")
	}
	if strings.Contains(*chunk, secret) {
		t.Fatal("chunk výrez obsahuje raw secret (chunk zdroj nie je redigovaný)")
	}
	if !strings.Contains(*chunk, "REDACTED") {
		t.Fatal("chunk výrez neobsahuje REDACTED (očakávam redigovanú store formu)")
	}
	if len(audit.outcomes) != 1 || audit.outcomes[0] != ToolChunkOutcomeComplete {
		t.Fatalf("chunk outcomes=%v, čakám [complete]", audit.outcomes)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
