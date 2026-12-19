package qualityreplay

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// spotCheckFixture builds an ArbitrateResult whose single spot-checked entry
// points at a real mini-corpus investigation, with three typed answers that
// exercise pass/fail, pipe escaping and the empty-note placeholder.
func spotCheckFixture(t *testing.T) (*Corpus, ArbitrationEntry, ArbitrateResult) {
	t.Helper()

	corpus := loadMiniArbitrateCorpus(t)
	if len(corpus.Investigations) == 0 {
		t.Fatal("mini corpus holds no investigations")
	}
	var inv Investigation
	for _, candidate := range corpus.Investigations {
		if len(candidate.Hypotheses) > 0 {
			inv = candidate
			break
		}
	}
	if inv.InvestigationID == "" {
		t.Fatal("mini corpus holds no investigation with hypotheses")
	}

	answers, err := json.Marshal(ArbitrationAnswers{
		CitationIntegrity:          ArbiterAnswer{Pass: true, Note: "ok | pipe\nsecond line"},
		SingleSurvivor:             ArbiterAnswer{Pass: false, Note: ""},
		EliminationCounterEvidence: ArbiterAnswer{Pass: true, Note: "counter evidence present"},
	})
	if err != nil {
		t.Fatalf("marshal fixture answers: %v", err)
	}

	entry := ArbitrationEntry{InvestigationID: inv.InvestigationID, Answers: answers}
	result := ArbitrateResult{
		Entries: []ArbitrationEntry{entry},
		Aggregate: ArbitrationAggregate{
			Model:        "fixture-model",
			Scope:        string(ArbitrateScopeProven),
			CorpusDigest: "fixture-digest",
		},
		SpotCheckIDs: []string{inv.InvestigationID},
	}
	return corpus, entry, result
}

// TestSpotCheckMarkdownRendersDigestAndAnswers verifies the human spot-check
// document (20 % sample): provenance header, one section per
// sampled investigation with a blind feed digest, every hypothesis text, and
// the three arbiter answers rendered as a table with the human verdict row.
func TestSpotCheckMarkdownRendersDigestAndAnswers(t *testing.T) {
	corpus, entry, result := spotCheckFixture(t)
	md := string(SpotCheckMarkdown(corpus, result))

	for _, want := range []string{
		"# Blind arbitration — human spot-check",
		"- model: `fixture-model`",
		"- scope: `proven`",
		"- corpus digest: `fixture-digest`",
		"- entries: 1",
		"- spot-check sample: 1",
		"## " + entry.InvestigationID,
		"- claims: ",
		"- hypotheses: ",
		"| Question | Pass | Note |",
		"| citation_integrity | true | ok \\| pipe second line |",
		"| single_survivor | false | — |",
		"| elimination_counter_evidence | true | counter evidence present |",
		"Human verdict (pass/fail): ___ / Comment: ___",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("spot-check markdown missing %q\n--- output ---\n%s", want, md)
		}
	}

	// The feed digest line must carry a hex SHA-256 (64 chars), not a placeholder.
	const digestPrefix = "- feed digest (SHA-256): `"
	idx := strings.Index(md, digestPrefix)
	if idx < 0 {
		t.Fatalf("missing feed digest line")
	}
	rest := md[idx+len(digestPrefix):]
	end := strings.Index(rest, "`")
	if end != 64 {
		t.Fatalf("feed digest is %d hex chars, want 64", end)
	}

	// Every non-empty hypothesis of the sampled investigation must appear as a
	// bullet - the human cannot judge blindness if hypothesis text is dropped.
	inv, ok := corpus.investigationByID(entry.InvestigationID)
	if !ok {
		t.Fatalf("sampled investigation %q not found in corpus", entry.InvestigationID)
	}
	for _, h := range inv.Hypotheses {
		if !strings.Contains(md, h.Text) {
			t.Fatalf("hypothesis %q text missing from spot-check markdown", h.ID)
		}
	}
}

// TestSpotCheckMarkdownSkipsUnknownIDs verifies the defensive branch: a sample
// ID that is not in the corpus must not fabricate a section.
func TestSpotCheckMarkdownSkipsUnknownIDs(t *testing.T) {
	corpus, entry, result := spotCheckFixture(t)
	result.SpotCheckIDs = append(result.SpotCheckIDs, "inv-not-in-corpus")
	md := string(SpotCheckMarkdown(corpus, result))

	if strings.Contains(md, "## inv-not-in-corpus") {
		t.Fatal("spot-check markdown rendered a section for an unknown investigation")
	}
	if !strings.Contains(md, "## "+entry.InvestigationID) {
		t.Fatal("known investigation section vanished after appending unknown ID")
	}
}

// TestSpotCheckMarkdownFlagsUnparseableAnswers verifies the fail-loud rendering
// of corrupt answers JSON: the section stays present, but the answer table is
// replaced by an explicit diagnostic instead of being silently empty.
func TestSpotCheckMarkdownFlagsUnparseableAnswers(t *testing.T) {
	corpus, entry, result := spotCheckFixture(t)
	result.Entries = []ArbitrationEntry{{
		InvestigationID: entry.InvestigationID,
		Answers:         json.RawMessage(`{"citation_integrity":`),
	}}
	md := string(SpotCheckMarkdown(corpus, result))

	if !strings.Contains(md, "Answers cannot be parsed") {
		t.Fatalf("corrupt answers were not flagged\n--- output ---\n%s", md)
	}
	if strings.Contains(md, "| Question | Pass | Note |") {
		t.Fatal("answer table rendered despite unparseable answers")
	}
}

// TestMarkdownCellEscapesTableBreakers verifies the cell sanitiser: pipes must
// be escaped, newlines folded, and blank notes rendered as an em dash so the
// markdown table stays parseable.
func TestMarkdownCellEscapesTableBreakers(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"blank", "", "—"},
		{"whitespace only", "   ", "—"},
		{"pipe", "a|b", `a\|b`},
		{"newline", "a\nb", "a b"},
		{"crlf", "a\r\nb", "a  b"},
		{"plain", "keep me", "keep me"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := markdownCell(tc.in); got != tc.want {
				t.Fatalf("markdownCell(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestArbitrationClaimCount verifies the claim counter used in the digest:
// no report means zero claims (never a panic), a report means the claim count.
func TestArbitrationClaimCount(t *testing.T) {
	if got := arbitrationClaimCount(Investigation{}); got != 0 {
		t.Fatalf("arbitrationClaimCount(no report) = %d, want 0", got)
	}
	corpus := loadMiniArbitrateCorpus(t)
	for _, inv := range corpus.Investigations {
		if inv.Report == nil {
			continue
		}
		if got, want := arbitrationClaimCount(inv), len(inv.Report.Final.Claims); got != want {
			t.Fatalf("arbitrationClaimCount(%s) = %d, want len(claims)=%d", inv.InvestigationID, got, want)
		}
		return
	}
	t.Fatal("mini corpus holds no report-bearing investigation to verify claim counting")
}

// TestMarshalDeltaIsByteStable verifies the delta emitter contract: indented
// JSON with a trailing newline, deterministic across calls, and round-trippable
// to the same struct (no field loss).
func TestMarshalDeltaIsByteStable(t *testing.T) {
	oldVal, newVal, diff := 0.9, 0.95, 0.05
	delta := Delta{
		SchemaVersion:        DeltaSchemaVersion,
		CorpusDigest:         "digest-current",
		BaselineCorpusDigest: "digest-baseline",
		CorpusDigestMatches:  true,
		Entries: []DeltaEntry{{
			Name: "m1a",
			Old:  &oldVal,
			New:  &newVal,
			Diff: &diff,
		}},
	}
	first, err := MarshalDelta(delta)
	if err != nil {
		t.Fatalf("MarshalDelta: %v", err)
	}
	second, err := MarshalDelta(delta)
	if err != nil {
		t.Fatalf("MarshalDelta (second call): %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("MarshalDelta is not deterministic across calls")
	}
	if !bytes.HasSuffix(first, []byte("\n")) {
		t.Fatal("MarshalDelta output lacks the trailing newline required for versioned baselines")
	}
	var decoded Delta
	if err := json.Unmarshal(first, &decoded); err != nil {
		t.Fatalf("MarshalDelta output is not valid JSON: %v", err)
	}
	if decoded.CorpusDigest != delta.CorpusDigest || len(decoded.Entries) != 1 || decoded.Entries[0].Name != "m1a" {
		t.Fatalf("MarshalDelta round-trip lost data: %+v", decoded)
	}
}

// TestGetGroundingRawReturnsStoredRaw verifies the review finding grounding seam: the
// store hands back the full stored raw (not the material view), reports the
// DS-08 truncation envelope correctly, and answers unknown IDs deterministically.
func TestGetGroundingRawReturnsStoredRaw(t *testing.T) {
	plain := `{"text":"plain evidence body"}`
	envelope := `{"_truncated":true,"payload_head":"head-only"}`
	store := corpusEvidenceStore{index: map[string]corpusEvidence{
		"ev-plain":    {raw: plain, tool: "loki_query", query: "{svc=\"a\"}"},
		"ev-envelope": {raw: envelope, tool: "loki_query", query: "{svc=\"b\"}"},
	}}

	raw, truncated, found, err := store.GetGroundingRaw(context.Background(), "ev-plain")
	if err != nil || !found {
		t.Fatalf("GetGroundingRaw(ev-plain) found=%v err=%v", found, err)
	}
	if string(raw) != plain {
		t.Fatalf("GetGroundingRaw(ev-plain) raw = %q, want %q", raw, plain)
	}
	if truncated != citation.StoredRawTruncated([]byte(plain)) {
		t.Fatalf("GetGroundingRaw(ev-plain) truncated = %v, want %v", truncated, citation.StoredRawTruncated([]byte(plain)))
	}

	_, truncated, _, err = store.GetGroundingRaw(context.Background(), "ev-envelope")
	if err != nil {
		t.Fatalf("GetGroundingRaw(ev-envelope): %v", err)
	}
	if !truncated {
		t.Fatal("GetGroundingRaw did not flag the DS-08 truncated envelope")
	}

	raw, truncated, found, err = store.GetGroundingRaw(context.Background(), "ev-missing")
	if raw != nil || truncated || found || err != nil {
		t.Fatalf("GetGroundingRaw(unknown) = (%v, %v, %v, %v), want (nil,false,false,nil)", raw, truncated, found, err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
