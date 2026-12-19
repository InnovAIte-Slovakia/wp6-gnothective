// review finding S8 (D3) — prompt-side bounded rendery nesú JSON príznak
// orezania {"truncated","total","shown","omitted_hint"}: agentloop cesty
// (tool result head-keep + refetch key-line view) a verifier excerpt
// (tail-keep za zmrazenou review finding hlavičkou). Príznak je PREZENTAČNÝ: do gate
// bázy (citation.Material.Raw) nevstupuje — gate vstupy pinuje citation test.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// TestTruncateLinesHeadFlagBothCallSites_S8 — truncateLines je ZDIEĽANÝ render
// oboch bounded call-site-ov (lead handleToolCall :1556 a sub-agent
// dispatchSubAgentAction :1907 volajú truncateLines(result, l.lineTrunc)),
// takže pin drží na helperi: pri orezaní je prvý riadok JSON príznak (riadková
// jednotka total/shown), legacy marker ostáva, kompletný render nesie
// truncated=false (R2).
func TestTruncateLinesHeadFlagBothCallSites_S8(t *testing.T) {
	raw := linesN(80)
	got := truncateLines(raw, 50)
	lines := strings.Split(got, "\n")
	if len(lines) != 52 {
		t.Fatalf("lines=%d, čakám 52 (príznak + 50 + legacy marker)", len(lines))
	}
	want := textutil.TruncationFlagLine(true, 80, 50, textutil.LinesOmittedHint(80, 50))
	if lines[0] != want {
		t.Fatalf("prvý riadok = %q, čakám %q", lines[0], want)
	}
	if lines[1] != "line-000" || lines[50] != "line-049" {
		t.Fatalf("držané riadky = %q..%q, čakám line-000..line-049", lines[1], lines[50])
	}
	if lines[51] != "... [truncated: 30 more lines]" {
		t.Fatalf("legacy marker = %q", lines[51])
	}

	full := truncateLines("one\ntwo", 50)
	if !strings.HasPrefix(full, textutil.TruncationFlagLine(false, 2, 2, "")+"\n") {
		t.Fatalf("kompletný render musí niesť truncated=false príznak: %q", full)
	}
	if !strings.HasSuffix(full, "\none\ntwo") {
		t.Fatalf("kompletný render musí mať telo byte-identické: %q", full)
	}
}

// TestDoRefetchFlag_S8 — refetch key-line view: príznak PRVÝ (head-keep, riadky:
// total raw vs pokryté riadky), telo = KeyLineAgentText (elision markery).
// Kompletný raw (≤ head strop) → truncated=false + telo byte-identické.
func TestDoRefetchFlag_S8(t *testing.T) {
	const entity = "report-service.example.com"
	raw := klCT4Raw(entity)
	l := &AgentLoop{
		fetch:     &fakeFetcher{raw: []byte(raw), query: `{host="` + entity + `"}`},
		log:       nopLogger{},
		lineTrunc: 50,
	}
	msgs := &[]message{}
	var evidenceIDs []string
	l.doRefetch(context.Background(), &ModelResponse{Args: map[string]any{"evidence_id": "ev-1"}}, msgs, &evidenceIDs)
	if len(*msgs) != 1 {
		t.Fatalf("msgs=%d, čakám 1", len(*msgs))
	}
	content := (*msgs)[0].content
	want := textutil.TruncationFlagLine(true, 60, 58, textutil.LinesOmittedHint(60, 58))
	if !strings.HasPrefix(content, want+"\n") {
		t.Fatalf("príznak = %q, čakám %q", strings.SplitN(content, "\n", 2)[0], want)
	}
	if !strings.Contains(content, "entity="+entity) {
		t.Fatalf("anchor entita musí byť v key-line view: %q", content)
	}

	small := linesN(10)
	l = &AgentLoop{fetch: &fakeFetcher{raw: []byte(small)}, log: nopLogger{}, lineTrunc: 50}
	msgs = &[]message{}
	l.doRefetch(context.Background(), &ModelResponse{Args: map[string]any{"evidence_id": "ev-2"}}, msgs, &evidenceIDs)
	if got, wantFull := (*msgs)[0].content, textutil.TruncationFlagLine(false, 10, 10, "")+"\n"+small; got != wantFull {
		t.Fatalf("kompletný refetch = %q, čakám %q", got, wantFull)
	}
}

// TestFetchEvidenceExcerptFlag_S8 — verifier excerpt: tail-keep reže HEAD, takže
// príznak musí sedieť HNED ZA zmrazenou review finding runovou hlavičkou (W4) — nikdy
// pred ňou; kompletný excerpt nesie truncated=false ako prvý riadok.
func TestFetchEvidenceExcerptFlag_S8(t *testing.T) {
	large := linesN(1500)
	l := &AgentLoop{log: nopLogger{}, fetch: &fakeFetcher{raw: []byte(large)}}
	got := l.fetchEvidenceExcerpt(context.Background(), "ev-1", nil)
	head := strings.SplitN(got, "\n", 3)
	if len(head) < 3 {
		t.Fatalf("excerpt nemá hlavičku + príznak + tail: %q", got)
	}
	if !strings.HasPrefix(head[0], "[excerpt truncated:") {
		t.Fatalf("prvý riadok musí byť zmrazená ER-21 runová hlavička: %q", head[0])
	}
	if !strings.HasPrefix(head[1], textutil.TruncationFlagLinePrefix) {
		t.Fatalf("príznak musí byť hneď za hlavičkou: %q", head[1])
	}
	total := len([]rune(large))
	if want := textutil.TruncationFlagLine(true, total, verifierExcerptMax, textutil.RunesOmittedHint(total, verifierExcerptMax)); head[1] != want {
		t.Fatalf("príznak = %q, čakám %q", head[1], want)
	}
	if !strings.Contains(head[1], "runes not shown") {
		t.Fatalf("hint musí priznať runovú jednotku: %q", head[1])
	}

	small := "a\nb"
	l = &AgentLoop{log: nopLogger{}, fetch: &fakeFetcher{raw: []byte(small)}}
	gotSmall := l.fetchEvidenceExcerpt(context.Background(), "ev-2", nil)
	if want := textutil.TruncationFlagLine(false, len([]rune(small)), len([]rune(small)), "") + "\n" + small; gotSmall != want {
		t.Fatalf("kompletný excerpt = %q, čakám %q", gotSmall, want)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
