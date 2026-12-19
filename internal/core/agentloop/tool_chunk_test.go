package agentloop

// tool_chunk_test.go — unit testy get_chunk pseudo-nástroja (IA
// audit 2026-11-26): offset clamp, graceful prázdny výrez za koncom, UTF-8-safe
// rez, default chunk veľkosť, honest tool_error obálky a pin marker formátu.
// Chunk zdroj je EvidenceFetcher.Fetch (raw store forma pred capom) — testy
// preto používajú fakeFetcher/recorderBackedFetcher, žiadne I/O.

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

// chunkErrFetcher — Fetch vždy zlyhá (neznámy evidence store).
type chunkErrFetcher struct{ err error }

func (f chunkErrFetcher) Fetch(_ context.Context, _ string) ([]byte, string, error) {
	return nil, "", f.err
}

// TestChunkMarkerFormatPin — verbatim tvar markerov (AC polia: truncated/
// total_bytes/returned_bytes/chunk_token/offset) a kanonické meno nástroja.
func TestChunkMarkerFormatPin(t *testing.T) {
	if getChunkToolName != "get_chunk" {
		t.Fatalf("getChunkToolName = %q, chcem get_chunk", getChunkToolName)
	}
	gotTrunc := toolResultTruncatedMarker(6200000, 131072, "ev-1", 131072)
	wantTrunc := "[tool-result truncated] truncated=true total_bytes=6200000 returned_bytes=131072 chunk_token=ev-1 offset=131072"
	if gotTrunc != wantTrunc {
		t.Fatalf("truncated marker:\n%q\nchcem:\n%q", gotTrunc, wantTrunc)
	}
	gotComplete := toolResultCompleteMarker(10, 0, "ev-1", 10)
	wantComplete := "[tool-result complete] total_bytes=10 returned_bytes=0 chunk_token=ev-1 offset=10"
	if gotComplete != wantComplete {
		t.Fatalf("complete marker:\n%q\nchcem:\n%q", gotComplete, wantComplete)
	}
}

// TestChunkResponseOffsetBeyondEnd — offset > len(raw): graceful prázdny výrez
// s koncovým markerom (returned_bytes=0), outcome complete, žiadna panika.
func TestChunkResponseOffsetBeyondEnd(t *testing.T) {
	l := NewAgentLoop(Config{})
	got, outcome := l.chunkResponse([]byte("0123456789"), "ev-9", 500, 10)
	want := "[tool-result complete] total_bytes=10 returned_bytes=0 chunk_token=ev-9 offset=10"
	if got != want {
		t.Fatalf("offset za koncom:\n%q\nchcem:\n%q", got, want)
	}
	if outcome != ToolChunkOutcomeComplete {
		t.Fatalf("outcome = %q, chcem %q", outcome, ToolChunkOutcomeComplete)
	}
}

// TestChunkResponseNegativeOffsetClamped — negatívny offset sa clampuje na 0;
// výrez + priebežný marker s korektným ďalším offsetom.
func TestChunkResponseNegativeOffsetClamped(t *testing.T) {
	l := NewAgentLoop(Config{})
	got, outcome := l.chunkResponse([]byte("0123456789"), "ev-9", -7, 4)
	want := "0123\n[tool-result truncated] truncated=true total_bytes=10 returned_bytes=4 chunk_token=ev-9 offset=4"
	if got != want {
		t.Fatalf("negatívny offset:\n%q\nchcem:\n%q", got, want)
	}
	if outcome != ToolChunkOutcomeServed {
		t.Fatalf("outcome = %q, chcem %q", outcome, ToolChunkOutcomeServed)
	}
}

// TestChunkResponseLimitDefaults — limit 0/negatívny → cap ak je nastavený,
// inak defaultChunkBytes; celý výsledok sa dočíta koncovým markerom.
func TestChunkResponseLimitDefaults(t *testing.T) {
	raw := []byte(strings.Repeat("z", 100))

	l := NewAgentLoop(Config{})
	l.toolResultMaxBytes = 0
	got, outcome := l.chunkResponse(raw, "ev-1", 0, 0)
	if outcome != ToolChunkOutcomeComplete {
		t.Fatalf("default limit: outcome = %q, chcem %q", outcome, ToolChunkOutcomeComplete)
	}
	want := string(raw) + "\n[tool-result complete] total_bytes=100 returned_bytes=100 chunk_token=ev-1 offset=100"
	if got != want {
		t.Fatalf("default limit:\n%q\nchcem:\n%q", got, want)
	}

	l.toolResultMaxBytes = 4
	got, outcome = l.chunkResponse(raw, "ev-1", 0, -1)
	want = "zzzz\n[tool-result truncated] truncated=true total_bytes=100 returned_bytes=4 chunk_token=ev-1 offset=4"
	if got != want || outcome != ToolChunkOutcomeServed {
		t.Fatalf("cap-derived limit: got %q / %q, chcem %q / %q", got, outcome, want, ToolChunkOutcomeServed)
	}
}

// TestChunkResponseUTF8Safe — rez nesmie skončiť v polovici znaku: limit 3
// bajty na 2-bajtových znakoch vráti 1 znak (2 bajty) a offset markeru = 2.
func TestChunkResponseUTF8Safe(t *testing.T) {
	l := NewAgentLoop(Config{})
	raw := []byte(strings.Repeat("ž", 6)) // 12 bajtov
	got, outcome := l.chunkResponse(raw, "ev-2", 0, 3)
	parts := strings.SplitN(got, "\n", 2)
	if len(parts) != 2 {
		t.Fatalf("chunk bez markera: %q", got)
	}
	if !utf8.ValidString(parts[0]) {
		t.Fatalf("výrez nie je validný UTF-8: %q", parts[0])
	}
	if parts[0] != "ž" {
		t.Fatalf("výrez = %q, chcem jeden znak ž (2 bajty)", parts[0])
	}
	want := "[tool-result truncated] truncated=true total_bytes=12 returned_bytes=2 chunk_token=ev-2 offset=2"
	if parts[1] != want {
		t.Fatalf("marker = %q, chcem %q", parts[1], want)
	}
	if outcome != ToolChunkOutcomeServed {
		t.Fatalf("outcome = %q, chcem %q", outcome, ToolChunkOutcomeServed)
	}
}

// TestGetChunkErrorEnvelopes — chýbajúce evidence_id, nil fetcher aj fetch
// chyba → honest tool_error envelope, outcome error, žiadny evidence zápis,
// žiadna panika (nil audit seam).
func TestGetChunkErrorEnvelopes(t *testing.T) {
	cases := []struct {
		name    string
		args    map[string]any
		fetcher EvidenceFetcher
		want    string
	}{
		{"prázdny evidence_id", map[string]any{"evidence_id": "  "}, &fakeFetcher{}, "argument evidence_id je povinný"},
		{"nil fetcher", map[string]any{"evidence_id": "ev-1"}, nil, ErrRefetchUnavailable.Error()},
		{"fetch chyba", map[string]any{"evidence_id": "ev-404"}, chunkErrFetcher{err: errNotFound()}, "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			audit := &fakePayloadAudit{}
			l := NewAgentLoop(Config{EvidenceFetcher: tc.fetcher, ToolResultAuditRecorder: audit})
			msgs := []message{}
			evidenceIDs := []string{}
			l.doGetChunk(context.Background(), &ModelResponse{Tool: getChunkToolName, Args: tc.args}, &msgs, &evidenceIDs)
			if len(msgs) != 1 {
				t.Fatalf("msgs=%d, čakám 1 tool_error", len(msgs))
			}
			if !strings.HasPrefix(msgs[0].content, toolErrorPrefix) {
				t.Fatalf("správa nie je tool_error envelope: %q", msgs[0].content)
			}
			if !strings.Contains(msgs[0].content, tc.want) {
				t.Fatalf("tool_error %q neobsahuje %q", msgs[0].content, tc.want)
			}
			if len(evidenceIDs) != 0 {
				t.Fatalf("evidenceIDs=%v, čakám prázdne (chyba nie je evidence)", evidenceIDs)
			}
			if len(audit.outcomes) != 1 || audit.outcomes[0] != ToolChunkOutcomeError {
				t.Fatalf("outcomes=%v, čakám [error]", audit.outcomes)
			}
		})
	}
}

// errNotFound — fetch chyba pre test envelope (bez závislosti na store).
func errNotFound() error { return fetchErr("evidence ev-404 not found") }

// fetchErr — jednoduchá error implementácia.
type fetchErr string

func (e fetchErr) Error() string { return string(e) }

// TestGetChunkSuccessRecords — úspešný chunk request: výrez + marker do
// messages, evidence_id do run accumulátora, outcome served, audit záznam.
func TestGetChunkSuccessRecords(t *testing.T) {
	audit := &fakePayloadAudit{}
	l := NewAgentLoop(Config{
		EvidenceFetcher:         &fakeFetcher{raw: []byte("abcdef")},
		ToolResultAuditRecorder: audit,
	})
	msgs := []message{}
	evidenceIDs := []string{}
	l.doGetChunk(context.Background(), &ModelResponse{Tool: getChunkToolName, Args: map[string]any{
		"evidence_id": "ev-3", "offset": float64(2), "limit": float64(2),
	}}, &msgs, &evidenceIDs)
	if len(msgs) != 1 || !msgs[0].toolResult || msgs[0].evidenceID != "ev-3" {
		t.Fatalf("msgs=%+v, čakám 1 toolResult s evidenceID ev-3", msgs)
	}
	want := "cd\n[tool-result truncated] truncated=true total_bytes=6 returned_bytes=2 chunk_token=ev-3 offset=4"
	if msgs[0].content != want {
		t.Fatalf("content=%q, chcem %q", msgs[0].content, want)
	}
	if len(evidenceIDs) != 1 || evidenceIDs[0] != "ev-3" {
		t.Fatalf("evidenceIDs=%v, čakám [ev-3]", evidenceIDs)
	}
	if len(audit.outcomes) != 1 || audit.outcomes[0] != ToolChunkOutcomeServed {
		t.Fatalf("outcomes=%v, čakám [served]", audit.outcomes)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
