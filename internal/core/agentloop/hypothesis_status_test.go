// review finding — core table testy pre NormalizeHypothesisStatus.
//
// PREČO: politika status slovníka bola predtým testovaná LEN cez cmd adaptér
// (wiring pin). Po presune do agentloop musí core vlastniť vlastnú tabuľku —
// bez SHA fixture, čisto in-memory (pitfall note: žiadne SHA-locked
// fixtures pre nové core testy).
package agentloop

import "testing"

// TestNormalizeHypothesisStatusTable — status → DB CHECK množina (000007 +
// 000034 + 000040). Známe hodnoty: case-insensitive, trim; ELIMINATED_ALL →
// ELIMINATED; survived → ACTIVE; prázdny aj neznámy status → UNRESOLVED (CHECK
// nesmie padnúť pre žiadny vstup).
func TestNormalizeHypothesisStatusTable(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{StatusProven, StatusProven},
		{StatusEliminatedAll, HypothesisStatusEliminated},
		{"ELIMINATED", HypothesisStatusEliminated},
		{StatusUnresolved, StatusUnresolved},
		// review finding #209 D1 — model posiela lowercase (prompt.go HYPOTHESIS DISCIPLINE).
		{StatusActive, StatusActive},
		{"active", StatusActive},
		{"Active", StatusActive},
		{" active ", StatusActive},
		{"ACTIVE", StatusActive},
		// Q7/#204 B7 — slovník survived|eliminated|proven: survived = survivor
		// (DB nemá SURVIVED, survivor status je ACTIVE), case-insensitive.
		{"survived", StatusActive},
		{"SURVIVED", StatusActive},
		{"Survived", StatusActive},
		{" survived ", StatusActive},
		{"proven", StatusProven},
		{"Proven", StatusProven},
		{"eliminated", HypothesisStatusEliminated},
		{"eliminated_all", HypothesisStatusEliminated},
		{"unresolved", StatusUnresolved},
		// review finding #218 nález 7 — ABANDONED je platný E-06 stav (000040); bez
		// case by ho default zhodil na UNRESOLVED.
		{StatusAbandoned, StatusAbandoned},
		{"abandoned", StatusAbandoned},
		{" Abandoned ", StatusAbandoned},
		// review finding #209 D3 — rejected claim zostáva rejected claim.
		{StatusRejectedClaim, StatusRejectedClaim},
		{"rejected_claim", StatusRejectedClaim},
		{"", StatusUnresolved},
		{"weird-status", StatusUnresolved},
	}
	for _, tc := range cases {
		if got := NormalizeHypothesisStatus(tc.in, nil); got != tc.want {
			t.Errorf("NormalizeHypothesisStatus(%q) = %q, očakávam %q", tc.in, got, tc.want)
		}
	}
}

// TestNormalizeHypothesisStatusWarnOnUnknown — neznáma NEPRÁZDNA hodnota →
// UNRESOLVED + WARN hypothesis_status_normalized (konvencia
// normalizeRootCauseStatus). Prázdny status (syntetizovaný report) a známe
// hodnoty v ľubovoľnej case WARN nespúšťajú; nil logger nespadne.
func TestNormalizeHypothesisStatusWarnOnUnknown(t *testing.T) {
	t.Parallel()
	log := &captureLogger{}
	if got := NormalizeHypothesisStatus("weird-status", log); got != StatusUnresolved {
		t.Fatalf("weird-status → %q, očakávam UNRESOLVED", got)
	}
	warn := log.findWarn("hypothesis_status_normalized")
	if warn == nil {
		t.Fatal("chýba WARN hypothesis_status_normalized pre neznámy status")
	}
	if len(log.warns) != 1 {
		t.Fatalf("WARN záznamov = %d, očakávam 1", len(log.warns))
	}
	if warn.fields["from"] != "weird-status" || warn.fields["to"] != StatusUnresolved {
		t.Fatalf("WARN polia = %v, očakávam from=weird-status to=UNRESOLVED", warn.fields)
	}
	if got := NormalizeHypothesisStatus("weird-status", nil); got != StatusUnresolved {
		t.Fatalf("nil logger: %q, očakávam UNRESOLVED bez paniky", got)
	}

	clean := &captureLogger{}
	for _, in := range []string{"", "active", "Active", "PROVEN", "eliminated", "unresolved", " active ", "survived", "SURVIVED", "abandoned", "ABANDONED", "rejected_claim"} {
		NormalizeHypothesisStatus(in, clean)
	}
	if got := len(clean.warns); got != 0 {
		t.Fatalf("WARN pre známe/prázdne statusy = %d, očakávam 0", got)
	}
}

// TestNormalizeHypothesisStatusCore — review finding (D2): čisté jadro
// mapovania (bez Loggera) je jediný zdroj slovníka pre perzistenciu AJ survivor
// aritmetiku; druhý návrat `known` rozlíši neznámu hodnotu od explicitného
// UNRESOLVED (wrapper podľa neho loguje WARN, verdikt podľa neho fail-closed).
// Wrapper bez loggera musí vracať presne jadro (parita správania).
func TestNormalizeHypothesisStatusCore(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in    string
		want  string
		known bool
	}{
		{StatusActive, StatusActive, true},
		{"ACTIVE", StatusActive, true},
		{" active ", StatusActive, true},
		{HypothesisStatusSurvivedInput, StatusActive, true},
		{"SURVIVED", StatusActive, true},
		{"proven", StatusProven, true},
		{"eliminated", HypothesisStatusEliminated, true},
		{"eliminated_all", HypothesisStatusEliminated, true},
		{"abandoned", StatusAbandoned, true},
		{"unresolved", StatusUnresolved, true},
		{"rejected_claim", StatusRejectedClaim, true},
		{"draft", StatusUnresolved, false},
		{" draft ", StatusUnresolved, false},
		{"candidate", StatusUnresolved, false},
		{"", StatusUnresolved, false},
		{"weird-status", StatusUnresolved, false},
	}
	for _, tc := range cases {
		got, known := normalizeHypothesisStatusCore(tc.in)
		if got != tc.want || known != tc.known {
			t.Errorf("normalizeHypothesisStatusCore(%q) = (%q, %v), očakávam (%q, %v)", tc.in, got, known, tc.want, tc.known)
		}
		if wrapper := NormalizeHypothesisStatus(tc.in, nil); wrapper != got {
			t.Errorf("NormalizeHypothesisStatus(%q, nil) = %q, jadro = %q (parita)", tc.in, wrapper, got)
		}
	}
}

// TestNormalizeHypothesisStatusNoWarnForKnownNonSurvivorStatuses — review finding
// pin: ZNÁME perzistenčné statusy, ktoré survivor aritmetika
// nepočíta medzi lifecycle (ABANDONED/REJECTED_CLAIM/UNRESOLVED), sa na
// perzistenčnej ceste normalizujú BEZ WARN hypothesis_status_normalized
// (known=true). Pred review finding si obe cesty protirečili: survivor aritmetika ich
// hádzala do unknown_hypothesis_status, perzistencia WARN nikdy nespustila.
func TestNormalizeHypothesisStatusNoWarnForKnownNonSurvivorStatuses(t *testing.T) {
	t.Parallel()
	log := &captureLogger{}
	for _, in := range []string{
		StatusAbandoned, "abandoned", StatusRejectedClaim, "rejected_claim",
		StatusUnresolved, "unresolved",
	} {
		normalized, known := normalizeHypothesisStatusCore(in)
		if !known {
			t.Fatalf("normalizeHypothesisStatusCore(%q): known=false, čakám known=true (známy perzistenčný status)", in)
		}
		if got := NormalizeHypothesisStatus(in, log); got != normalized {
			t.Fatalf("NormalizeHypothesisStatus(%q) = %q, jadro = %q (parita)", in, got, normalized)
		}
	}
	if got := len(log.warns); got != 0 {
		t.Fatalf("WARN hypothesis_status_normalized = %d, čakám 0 (known=true statusy sa neWARNujú)", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
