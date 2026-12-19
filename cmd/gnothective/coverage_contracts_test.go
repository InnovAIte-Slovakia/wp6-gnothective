package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestCountToInt verifies the gosec-G115 hardening helper: negative counters
// clamp to zero and oversized counters clamp to MaxInt32, so an adapter can
// never produce a negative or wrapped count on the wire.
func TestCountToInt(t *testing.T) {
	cases := []struct {
		name string
		in   int64
		want int
	}{
		{"zero", 0, 0},
		{"positive", 42, 42},
		{"negative clamps to zero", -7, 0},
		{"overflow clamps to max int32", math.MaxInt64, math.MaxInt32},
		{"max int32 passes through", math.MaxInt32, math.MaxInt32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countToInt(tc.in); got != tc.want {
				t.Fatalf("countToInt(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// TestVerdictReasonClaimText verifies the verdict_reason claim sanitiser:
// whitespace (including newlines) is collapsed, long text is truncated to the
// rune budget with an ellipsis, and empty input stays empty.
func TestVerdictReasonClaimText(t *testing.T) {
	if got := verdictReasonClaimText(""); got != "" {
		t.Fatalf("verdictReasonClaimText(\"\") = %q, want empty", got)
	}
	if got := verdictReasonClaimText("  spaced\n\tout   claim "); got != "spaced out claim" {
		t.Fatalf("whitespace not normalised: %q", got)
	}

	short := strings.Repeat("a", 80)
	if got := verdictReasonClaimText(short); got != short {
		t.Fatalf("80-rune claim must pass through untruncated, got %d runes", len([]rune(got)))
	}

	long := strings.Repeat("b", 120)
	got := verdictReasonClaimText(long)
	runes := []rune(got)
	if len(runes) != 81 || runes[80] != '…' {
		t.Fatalf("long claim truncation = %d runes ending %q, want 80 runes + ellipsis", len(runes), runes[len(runes)-1])
	}
}

// TestPostDeploySinceParam verifies the SQL parameter mapping: the zero time is
// an explicit NULL (no window), any real time passes through unchanged.
func TestPostDeploySinceParam(t *testing.T) {
	if got := postDeploySinceParam(time.Time{}); got != nil {
		t.Fatalf("postDeploySinceParam(zero) = %v, want nil", got)
	}
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	if got := postDeploySinceParam(at); got != any(at) {
		t.Fatalf("postDeploySinceParam(%v) = %v, want the same time", at, got)
	}
}

// TestBackfillFormatting verifies the operator-facing backfill summary: the
// mode label, deterministic status ordering with zero-count suppression, and
// the "(none)" placeholder for an empty map.
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertion realigned to the English "(none)" placeholder emitted by formatStatusCounts).
func TestBackfillFormatting(t *testing.T) {
	if got := backfillModeName(true); got != "PLAN " {
		t.Fatalf("backfillModeName(dry-run) = %q, want PLAN", got)
	}
	if got := backfillModeName(false); got != "APPLY" {
		t.Fatalf("backfillModeName(apply) = %q, want APPLY", got)
	}

	counts := map[string]int{"UNRESOLVED": 2, "PROVEN": 3, "ZERO": 0}
	if got := formatStatusCounts(counts); got != "PROVEN=3 UNRESOLVED=2" {
		t.Fatalf("formatStatusCounts = %q, want sorted non-zero pairs", got)
	}
	if got := formatStatusCounts(nil); got != "(none)" {
		t.Fatalf("formatStatusCounts(nil) = %q, want (none)", got)
	}
	if got := formatStatusCounts(map[string]int{"ZERO": 0}); got != "(none)" {
		t.Fatalf("formatStatusCounts(all zero) = %q, want (none)", got)
	}

	var buf bytes.Buffer
	stats := newBackfillStats()
	stats.Investigations = 4
	stats.Planned = 2
	stats.Skipped = 1
	stats.AlreadyCorrect = 1
	stats.UpdatedByStatus = map[string]int{"PROVEN": 2}
	stats.Before = map[string]int{"PROVEN": 4}
	stats.After = map[string]int{"PROVEN": 6}
	printBackfillSummary(&buf, stats, true)
	out := buf.String()
	for _, want := range []string{"backfill-hypotheses (PLAN )", "investigations=4", "planned=2", "skipped=1", "already_correct=1", "updated by status: PROVEN=2", "before: PROVEN=4", "after:  PROVEN=6"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q:\n%s", want, out)
		}
	}
}

// TestEvidenceRenderSurfaceBounded verifies the bounded-cardinality projection
// of the evidence-truncation counter label: the three known surfaces map to
// themselves, everything else collapses to the single "unknown" value, and a
// nil-metrics recorder is a no-op (test wirings must not panic).
func TestEvidenceRenderSurfaceBounded(t *testing.T) {
	known := []string{
		telemetry.EvidenceRenderSurfaceLead,
		telemetry.EvidenceRenderSurfaceSubagent,
		telemetry.EvidenceRenderSurfaceRefetch,
	}
	for _, surface := range known {
		if got := evidenceRenderSurfaceBounded(surface); got != surface {
			t.Fatalf("evidenceRenderSurfaceBounded(%q) = %q, want identity", surface, got)
		}
	}
	for _, surface := range []string{"", "garbage", "LEAD"} {
		if got := evidenceRenderSurfaceBounded(surface); got != telemetry.SubAgentLabelUnknown {
			t.Fatalf("evidenceRenderSurfaceBounded(%q) = %q, want %q", surface, got, telemetry.SubAgentLabelUnknown)
		}
	}

	recorder := newEvidenceRenderTruncatedMetric(nil)
	recorder.RecordEvidenceRenderTruncated(context.Background(), telemetry.EvidenceRenderSurfaceLead) // must not panic
}

// TestQualityArbitrationRunStatus verifies the in-process single-flight status
// surface used by GET /api/v1/quality/arbitration: idle by default, running
// with the actor and start time after begin().
func TestQualityArbitrationRunStatus(t *testing.T) {
	tracker := newQualityArbitrationTracker()
	adapter := newQualityArbitrationReadAdapter(nil, tracker)

	idle := adapter.RunStatus()
	if idle.Running || idle.StartedAt != nil || idle.StartedBy != "" {
		t.Fatalf("idle status = %+v, want zero", idle)
	}

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	if !tracker.begin("operator@example.invalid", now) {
		t.Fatal("begin() refused the first run")
	}
	running := adapter.RunStatus()
	if !running.Running || running.StartedBy != "operator@example.invalid" || running.StartedAt == nil ||
		!running.StartedAt.Equal(now) {
		t.Fatalf("running status = %+v, want running by operator at %v", running, now)
	}
}

// TestEvidenceExcerptAdapterInvalidIDs verifies the no-query fast paths of the
// GUI excerpt adapter: malformed ids return ItemNotFound/Missing without any
// repository call (nil repositories below prove no call happens).
func TestEvidenceExcerptAdapterInvalidIDs(t *testing.T) {
	adapter := evidenceExcerptAdapter{}
	ctx := context.Background()

	if _, status, err := adapter.ReviewItemEvidenceExcerpt(ctx, "not-a-uuid", "ev"); err != nil || status != api.EvidenceExcerptItemNotFound {
		t.Fatalf("review item with malformed id = (%v, %v), want ItemNotFound", status, err)
	}
	if _, status, err := adapter.InvestigationEvidenceExcerpt(ctx, "not-a-uuid", "ev"); err != nil || status != api.EvidenceExcerptItemNotFound {
		t.Fatalf("investigation with malformed id = (%v, %v), want ItemNotFound", status, err)
	}
	base, status, err := adapter.bound(ctx, pgtype.UUID{}, "not-a-uuid")
	if err != nil || status != api.EvidenceExcerptMissing {
		t.Fatalf("bound with malformed evidence id = (%v, %v), want Missing", status, err)
	}
	if base.EvidenceID != "not-a-uuid" {
		t.Fatalf("bound dropped the requested evidence id: %+v", base)
	}
}

// TestPostDeployErrSourceReportsCause verifies the failure seam used by
// check 3: the error source always reports its configured cause (the check
// prints it, never a silent pass).
func TestPostDeployErrSourceReportsCause(t *testing.T) {
	cause := errors.New("behaviour source unavailable")
	src := postDeployErrSource{err: cause}
	runs, err := src.recentRuns(context.Background(), time.Time{}, 2)
	if !errors.Is(err, cause) || runs != nil {
		t.Fatalf("recentRuns = (%v, %v), want (nil, cause)", runs, err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
