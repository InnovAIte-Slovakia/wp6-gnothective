// requirement — testy anti-redundancia brány
// F-208).
//
// DETERMINIZMUS: žiadny wall clock ani spánky — čas ide cez injected clock.
// Funkcia AntiRedundancyGate berie `now` explicitne; testy posúvajú fakeClock
// (newFakeClock/Advance) a volajú Gate s clk.Now(), presne ako
// statetracker_test.go:36–50. Jednotky (pitfall note): mins(n)/secs(n)
// násobia JEDENKRÁT. Žiadna DB, žiadne testcontainers (čistý core).
//
// Akceptačná väzba (AK #20): pokrytie potlačenia <12 h, eskalácie (a),
// eskalácie (b) obe ramená, stalosť >12 h → nová, plus typed 429-semantika
// nosič (ErrInvestigationInProgress: InvestigationID + RetryAfter).
package triage

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// clean — výchozí (ne-eskalujúci) stav: inštancia aj mediána medium,
// žiadny 24 h nárast, žiadne kritické 1 h pozorovanie.
func clean() CurrentSeverityState {
	return CurrentSeverityState{
		InstanceSeverity: domain.SeverityMedium,
		SeverityMedian:   domain.SeverityMedium,
		Median24hDelta:   0,
	}
}

// reportedBase — deterministická kotva času (rovnaký instant ako
// newFakeClock().Now() v tabuľke testovacích prípadov).
func reportedBase() time.Time { return newFakeClock().Now() }

// reportedRecent — terminálna (reported) investigácia ukončená `ago` späť
// (FinishedAt = LastActivity = now-ago; StartedAt o 1 h skôr).
func reportedRecent(id string, ago time.Duration) InvestigationRef {
	return InvestigationRef{
		ID:           id,
		State:        InvestigationReported,
		StartedAt:    reportedBase().Add(-ago - time.Hour),
		LastActivity: reportedBase().Add(-ago),
		FinishedAt:   reportedBase().Add(-ago),
	}
}

func TestAntiRedundancyGate_decision(t *testing.T) {
	now := newFakeClock().Now()

	// bežiaca investigácia v stave `state` s poslednou aktivitou `ago` späť;
	// StartedAt je vždy <= LastActivity, takže kotva retryAfter je LastActivity
	// a retryAfter = window12h - ago (intuitívne, bez prekrývania okien).
	running := func(state InvestigationState, ago time.Duration) InvestigationRef {
		return InvestigationRef{
			ID:           "run-" + string(state),
			State:        state,
			StartedAt:    now.Add(-ago - mins(30)),
			LastActivity: now.Add(-ago),
		}
	}

	// eskalácia (b) rameno 1: inštancia critical, mediána medium => +2 triedy.
	escB1 := clean()
	escB1.InstanceSeverity = domain.SeverityCritical
	escB1.SeverityMedian = domain.SeverityMedium

	// eskalácia (b) rameno 2: inštancia high, mediána high (+1), ale top za
	// 1 h = critical => alternatívne rameno (nezávisí od vzdialenosti tried).
	escB2 := clean()
	escB2.InstanceSeverity = domain.SeverityHigh
	escB2.TopSeverity1h = domain.SeverityCritical
	escB2.HasObsLast1h = true

	// (b) NIE eskalácia: critical výskyt oproti high mediáne = len +1 trieda,
	// a žiadne kritické 1 h pozorovanie => rameno 1 aj rameno 2 zlyhajú.
	noEscHigh := clean()
	noEscHigh.InstanceSeverity = domain.SeverityCritical
	noEscHigh.SeverityMedian = domain.SeverityHigh

	// eskalácia (a): 24 h mediána +1 trieda (caller precomputes).
	escA := clean()
	escA.Median24hDelta = 1

	rows := []struct {
		name     string
		cur      CurrentSeverityState
		hist     []InvestigationRef
		wantKind DecisionKind
		wantID   string        // pre InProgress overenie nosiča; "" = neoverovať
		wantRA   time.Duration // pre InProgress overenie RetryAfter
	}{
		// ---- InProgress: ne-terminálne stavy (každý zvlášť) ----
		{"inProgress_queued", clean(), []InvestigationRef{running(InvestigationQueued, mins(30))}, InProgress, "run-queued", 11*time.Hour + 30*time.Minute},
		{"inProgress_investigating", clean(), []InvestigationRef{running(InvestigationInvestigating, mins(90))}, InProgress, "run-investigating", 10*time.Hour + 30*time.Minute},
		{"inProgress_verifying", clean(), []InvestigationRef{running(InvestigationVerifying, mins(180))}, InProgress, "run-verifying", 9 * time.Hour},
		{"inProgress_stalled", clean(), []InvestigationRef{running(InvestigationStalled, mins(240))}, InProgress, "run-stalled", 8 * time.Hour},
		{"inProgress_new", clean(), []InvestigationRef{running(InvestigationNew, mins(10))}, InProgress, "run-new", 11*time.Hour + 50*time.Minute},

		// ne-terminálna s aktivitou mimo 12 h okna: stale => RetryAfter 0.
		{"inProgress_stale_zero", clean(), []InvestigationRef{running(InvestigationQueued, mins(13*60))}, InProgress, "run-queued", 0},

		// InProgress prednosť: ne-terminálna vyhráva nad terminál+eskalácia.
		{"inProgress_precedence", escB2, []InvestigationRef{running(InvestigationInvestigating, mins(30)), reportedRecent("old", mins(60))}, InProgress, "run-investigating", 11*time.Hour + 30*time.Minute},

		// viac ne-terminálnych: vyberie MAX zostatok (najčerstvejšia aktivita):
		// queued (10 h) => 2 h, verifying (1 h) => 11 h => maximum 11 h.
		{"inProgress_max_remaining", clean(), []InvestigationRef{running(InvestigationQueued, mins(10*60)), running(InvestigationVerifying, mins(60))}, InProgress, "run-verifying", 11 * time.Hour},

		// ---- Suppress: terminálna <12 h, bez eskalácie ----
		{"suppress_recent_terminal", clean(), []InvestigationRef{reportedRecent("t1", mins(6*60))}, Suppress, "", 0},

		// ---- AllowNew (a): terminálna <12 h + eskalácia (a) ----
		{"allownew_escalation_a", escA, []InvestigationRef{reportedRecent("t1", mins(6*60))}, AllowNew, "", 0},

		// ---- AllowNew (b) rameno 1: inštancia +2 triedy vs mediána ----
		{"allownew_escalation_b1", escB1, []InvestigationRef{reportedRecent("t1", mins(6*60))}, AllowNew, "", 0},

		// ---- AllowNew (b) rameno 2: top 1 h = critical, mediána nižšia ----
		{"allownew_escalation_b2", escB2, []InvestigationRef{reportedRecent("t1", mins(6*60))}, AllowNew, "", 0},

		// ---- class-distance edge ----
		// high→critical je len +1 trieda: rameno 1 zlyhá, a bez 1 h kritického
		// pozorovania aj rameno 2 zlyhá => NIE eskalácia => Suppress.
		{"edge_high_vs_critical_no1h", noEscHigh, []InvestigationRef{reportedRecent("t1", mins(6*60))}, Suppress, "", 0},
		// medium→critical je +2 triedy => rameno 1 => AllowNew.
		{"edge_medium_vs_critical_plus2", escB1, []InvestigationRef{reportedRecent("t1", mins(60))}, AllowNew, "", 0},
		// práve +1 (high→critical) ALE s 1 h critical ramenom => AllowNew.
		{"edge_plus1_with_1h_critical", escB2, []InvestigationRef{reportedRecent("t1", mins(60))}, AllowNew, "", 0},

		// ---- AllowNew: >12 h od ukončenia ----
		{"allownew_stale_terminal", clean(), []InvestigationRef{reportedRecent("t1", mins(13*60))}, AllowNew, "", 0},

		// ---- AllowNew: hranica presne 12 h (inkluzívna) ----
		{"allownew_boundary_12h", clean(), []InvestigationRef{reportedRecent("t1", 12*time.Hour)}, AllowNew, "", 0},

		// ---- AllowNew: prázdna / nil história ----
		{"allownew_empty_hist", clean(), []InvestigationRef{}, AllowNew, "", 0},
		{"allownew_nil_hist", clean(), nil, AllowNew, "", 0},

		// terminálne stavy (reported/closed/failed/canceled) <12 h bez
		// eskalácie => Suppress (nie InProgress).
		{"suppress_reported", clean(), []InvestigationRef{reportedRecent("r", mins(60))}, Suppress, "", 0},
		{"suppress_closed", clean(), []InvestigationRef{{ID: "c", State: InvestigationClosed, StartedAt: now.Add(-2 * time.Hour), LastActivity: now.Add(-mins(60)), FinishedAt: now.Add(-mins(60))}}, Suppress, "", 0},
		{"suppress_failed", clean(), []InvestigationRef{{ID: "f", State: InvestigationFailed, StartedAt: now.Add(-2 * time.Hour), LastActivity: now.Add(-mins(90)), FinishedAt: now.Add(-mins(90))}}, Suppress, "", 0},
		{"suppress_canceled", clean(), []InvestigationRef{{ID: "x", State: InvestigationCanceled, StartedAt: now.Add(-3 * time.Hour), LastActivity: now.Add(-mins(120)), FinishedAt: now.Add(-mins(120))}}, Suppress, "", 0},

		// (a) vyhráva aj keď (b) negatívne (inštancia nižšia ako mediána).
		{"allownew_a_over_negative_b", func() CurrentSeverityState {
			c := clean()
			c.Median24hDelta = 1
			c.InstanceSeverity = domain.SeverityLow
			return c
		}(), []InvestigationRef{reportedRecent("t1", mins(60))}, AllowNew, "", 0},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			d := AntiRedundancyGate(now, r.cur, r.hist)
			if d.Kind != r.wantKind {
				t.Fatalf("kind = %v, chce %v", d.Kind, r.wantKind)
			}
			switch d.Kind {
			case AllowNew:
				if !d.IsAllowNew() || d.IsInProgress() || d.IsSuppress() || d.Err != nil {
					t.Fatalf("AllowNew predicate/Err mismatch: %+v", d)
				}
			case Suppress:
				if !d.IsSuppress() || d.IsInProgress() || d.IsAllowNew() || d.Err != nil {
					t.Fatalf("Suppress predicate/Err mismatch: %+v", d)
				}
			case InProgress:
				if !d.IsInProgress() || d.IsAllowNew() || d.IsSuppress() {
					t.Fatalf("InProgress predicate mismatch: %+v", d)
				}
				e := d.InProgressError()
				if e == nil {
					t.Fatalf("InProgress musí niesť nosič ErrInvestigationInProgress")
				}
				if r.wantID != "" && e.InvestigationID != r.wantID {
					t.Fatalf("InvestigationID = %q, chce %q", e.InvestigationID, r.wantID)
				}
				if e.RetryAfter != r.wantRA {
					t.Fatalf("RetryAfter = %v, chce %v", e.RetryAfter, r.wantRA)
				}
				// nosič musí prejsť errors.As (429 + Retry-After mapovanie).
				var target *ErrInvestigationInProgress
				if !errors.As(e, &target) {
					t.Fatalf("ErrInvestigationInProgress neprejde errors.As")
				}
			}
		})
	}
}

// TestAntiRedundancyGate_missingTiming — defenzíva: ne-terminálna bez časov
// => RetryAfter = plné okno (12 h), stále InProgress.
func TestAntiRedundancyGate_missingTiming(t *testing.T) {
	now := newFakeClock().Now()
	ref := InvestigationRef{ID: "no-time", State: InvestigationQueued}
	d := AntiRedundancyGate(now, clean(), []InvestigationRef{ref})
	if !d.IsInProgress() {
		t.Fatalf("kind = %v, chce InProgress", d.Kind)
	}
	if got := d.InProgressError().RetryAfter; got != window12h {
		t.Fatalf("RetryAfter = %v, chce %v", got, window12h)
	}
}

// TestAntiRedundancyGate_terminalWithoutFinishTime — terminálna bez FinishedAt
// (anomália) => považujeme za „žiadna nedávna" => AllowNew.
func TestAntiRedundancyGate_terminalWithoutFinishTime(t *testing.T) {
	now := newFakeClock().Now()
	ref := InvestigationRef{ID: "no-finish", State: InvestigationReported, StartedAt: now.Add(-2 * time.Hour), LastActivity: now}
	d := AntiRedundancyGate(now, clean(), []InvestigationRef{ref})
	if !d.IsAllowNew() {
		t.Fatalf("kind = %v, chce AllowNew (terminálna bez FinishedAt)", d.Kind)
	}
}

// TestErrInvestigationInProgress_Error — Error() robí z nosiča error a
// obsahuje InvestigationID; typ je použiteľný v errors.As/Is.
func TestErrInvestigationInProgress_Error(t *testing.T) {
	e := &ErrInvestigationInProgress{InvestigationID: "inv-42", RetryAfter: 30 * time.Minute}
	var _ error = e
	if e.Error() == "" {
		t.Fatalf("Error() je prázdny reťazec")
	}
	if !strings.Contains(e.Error(), "inv-42") {
		t.Fatalf("Error() neobsahuje InvestigationID: %q", e.Error())
	}
	if !errors.Is(e, e) {
		t.Fatalf("errors.Is(e, e) = false (Error interface nie je implementované?)")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
