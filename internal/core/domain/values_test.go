package domain

import "testing"

// TestSeverityWeight pins the ordinal weight of each severity class. The weight
// drives priority scoring and severity comparisons across triage/notify, so an
// accidental reordering would silently change problem ranking. Unknown values
// must fall through to 0 (never a positive weight - an unrecognised severity
// must not outrank a real one).
func TestSeverityWeight(t *testing.T) {
	cases := []struct {
		name     string
		severity Severity
		want     int
	}{
		{"critical", SeverityCritical, 4},
		{"high", SeverityHigh, 3},
		{"medium", SeverityMedium, 2},
		{"low", SeverityLow, 1},
		{"empty", Severity(""), 0},
		{"unknown", Severity("bogus"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.severity.Weight(); got != tc.want {
				t.Fatalf("Severity(%q).Weight() = %d, want %d", tc.severity, got, tc.want)
			}
		})
	}

	// Ordering property: weights must be strictly monotonic across the four
	// known classes, otherwise "max severity" aggregation cannot be trusted.
	ordered := []Severity{SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical}
	for i := 1; i < len(ordered); i++ {
		if ordered[i-1].Weight() >= ordered[i].Weight() {
			t.Fatalf("severity weights not strictly increasing: %q=%d, %q=%d",
				ordered[i-1], ordered[i-1].Weight(), ordered[i], ordered[i].Weight())
		}
	}
}

// TestNotificationContextQuorumStatus verifies the match-dimension projection
// used by the notify rules engine (E8): a degraded quorum must never be
// reported as full, and the zero value defaults to full.
func TestNotificationContextQuorumStatus(t *testing.T) {
	cases := []struct {
		name string
		ctx  NotificationContext
		want string
	}{
		{"zero value defaults to full", NotificationContext{}, QuorumFull},
		{"explicit full", NotificationContext{QuorumDegraded: false}, QuorumFull},
		{"degraded", NotificationContext{QuorumDegraded: true}, QuorumDegraded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ctx.QuorumStatus(); got != tc.want {
				t.Fatalf("QuorumStatus() = %q, want %q", got, tc.want)
			}
		})
	}

	// The projection must agree with the canonical constants, so rules stored
	// with literal values keep matching after refactors.
	if (NotificationContext{QuorumDegraded: true}).QuorumStatus() != QuorumDegraded {
		t.Fatalf("degraded projection diverged from canonical constant %q", QuorumDegraded)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
