package notify

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestTierDecideMapping — F-502:196 rozhodovacia tabuľka: každý riadok je
// jeden smer mapovania (priority order v Doc komentári Decide). Vstup je
// čisto deterministický — žiadny čas, žiadny I/O.
func TestTierDecideMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  TierInput
		tier   string
		result string
	}{
		{
			name:   "proven+high → tier1",
			input:  tierIn(domain.SeverityHigh, domain.RootCauseProven),
			tier:   Tier1,
			result: ResultEmitted,
		},
		{
			name:   "proven+critical → tier1",
			input:  tierIn(domain.SeverityCritical, domain.RootCauseProven),
			tier:   Tier1,
			result: ResultEmitted,
		},
		{
			name:   "proven+medium → tier2 (severity<high digest neplatí pre PROVEN)",
			input:  tierIn(domain.SeverityMedium, domain.RootCauseProven),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "proven+low → digest",
			input:  tierIn(domain.SeverityLow, domain.RootCauseProven),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name: "unresolved+high → tier2 (s reálnym krokom; ER-64 AK-2)",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
				in.ReportSteps = []string{ak2RealStep}
			}),
			tier:   Tier2,
			result: ResultEmitted,
		},
		{
			name: "unresolved+critical → tier2 (s reálnym krokom; ER-64 AK-2)",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseUnresolved, func(in *TierInput) {
				in.ReportSteps = []string{ak2RealStep}
			}),
			tier:   Tier2,
			result: ResultEmitted,
		},
		{
			name:   "eliminated_all+high → digest",
			input:  tierIn(domain.SeverityHigh, domain.RootCauseEliminatedAll),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "severity medium (bez verdiktu) → digest",
			input:  tierIn(domain.SeverityMedium, ""),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "severity low (bez verdiktu) → digest",
			input:  tierIn(domain.SeverityLow, ""),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "re-occurrence → digest",
			input:  tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) { in.Ctx.RecurrenceCount = 1 }),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "confirmed FP → digest (aj pri critical)",
			input:  tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) { in.FPConfirmed = true }),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "FP candidate (ELIMINATED_ALL bez korekcie) → digest",
			input:  tierInWith(domain.SeverityHigh, domain.RootCauseEliminatedAll, func(in *TierInput) { in.FPCandidate = true }),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "FP confirmed má prednosť pred FP candidate (oba true → digest)",
			input:  tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) { in.FPConfirmed = true; in.FPCandidate = true }),
			tier:   TierDigest,
			result: ResultEmitted,
		},
		{
			name:   "bez verdiktu → skipped_no_decision (žiadny tichý skip)",
			input:  tierIn(domain.SeverityCritical, ""),
			tier:   "",
			result: ResultSkippedNoDecision,
		},
		{
			name:   "terminálny failed → tier2 alert (D6, nie digest)",
			input:  tierInWith(domain.SeverityCritical, "", func(in *TierInput) { in.TerminalState = TerminalStateFailed }),
			tier:   Tier2,
			result: ResultEmitted,
		},
		{
			name:   "terminálny failed má prednosť pred digest triggerom (low severity)",
			input:  tierInWith(domain.SeverityLow, "", func(in *TierInput) { in.TerminalState = TerminalStateFailed }),
			tier:   Tier2,
			result: ResultEmitted,
		},
		{
			name:   "terminálny stalled → deferred_retry (D6)",
			input:  tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) { in.TerminalState = TerminalStateStalled }),
			tier:   Tier2,
			result: ResultDeferredRetry,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Decide(tc.input)
			if got.Tier != tc.tier {
				t.Fatalf("Tier = %q, chcem %q (decision=%+v)", got.Tier, tc.tier, got)
			}
			if got.Result != tc.result {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.result, got)
			}
		})
	}
}

// TestTierDecideFastPathFlagOff — AK-502-1: fast-path vetva NESMIE byť
// aktívna bez explicitného `FastPathEnabled` (default OFF; caller ho predáva
// z GNOT_NOTIFY_FASTPATH_TIER1 v cmd).
func TestTierDecideFastPathFlagOff(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		enabled    bool
		pattern    bool
		wantTier   string
		wantResult string
	}{
		{
			name:       "známy pattern bez flagu → fast-path NEUPLATNENÝ",
			enabled:    false,
			pattern:    true,
			wantTier:   "",
			wantResult: ResultSkippedNoDecision,
		},
		{
			name:       "flag ON bez známeho patternu → fast-path NEUPLATNENÝ",
			enabled:    true,
			pattern:    false,
			wantTier:   "",
			wantResult: ResultSkippedNoDecision,
		},
		{
			name:       "flag OFF + pattern OFF → fast-path NEUPLATNENÝ",
			enabled:    false,
			pattern:    false,
			wantTier:   "",
			wantResult: ResultSkippedNoDecision,
		},
		{
			name:       "flag ON + známy pattern → tier1 bez verdiktu",
			enabled:    true,
			pattern:    true,
			wantTier:   Tier1,
			wantResult: ResultEmitted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := tierIn(domain.SeverityCritical, "")
			in.FastPathEnabled = tc.enabled
			in.KnownCriticalPattern = tc.pattern
			got := Decide(in)
			if got.Tier != tc.wantTier {
				t.Fatalf("Tier = %q, chcem %q (decision=%+v)", got.Tier, tc.wantTier, got)
			}
			if got.Result != tc.wantResult {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.wantResult, got)
			}
		})
	}
}

// TestTierDecideFastPathPrecedence — fast-path nesmie obísť digest triggre
// F-502:196 (FP, severity<high); je pred PROVEN+high vetvou, ale až ZA
// digest triggermi (Doc komentár Decide, poradie 3-7).
func TestTierDecideFastPathPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		mutate     func(*TierInput)
		wantTier   string
		wantResult string
	}{
		{
			name:       "fast-path neobíde confirmed FP",
			mutate:     func(in *TierInput) { in.FPConfirmed = true },
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
		},
		{
			name:       "fast-path neobíde severity<high",
			mutate:     func(in *TierInput) { in.Ctx.MaxSeverity = domain.SeverityLow },
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
		},
		{
			name:       "fast-path neobíde ELIMINATED_ALL",
			mutate:     func(in *TierInput) { in.Ctx.RootCauseStatus = domain.RootCauseEliminatedAll },
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := tierIn(domain.SeverityCritical, "")
			in.FastPathEnabled = true
			in.KnownCriticalPattern = true
			tc.mutate(&in)
			got := Decide(in)
			if got.Tier != tc.wantTier {
				t.Fatalf("Tier = %q, chcem %q (decision=%+v)", got.Tier, tc.wantTier, got)
			}
			if got.Result != tc.wantResult {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.wantResult, got)
			}
		})
	}
}

// TestTierDecideReopenedIsInputOnly — ADR D3: reopen je eskalácia override
// (S3). S2 klasifikácia sa pri Reopened NESMIE správať inak než bez neho
// (override patrí do gating fázy, nie do klasifikácie tieru).
func TestTierDecideReopenedIsInputOnly(t *testing.T) {
	t.Parallel()

	base := tierIn(domain.SeverityHigh, domain.RootCauseProven)
	reopened := base
	reopened.Reopened = true

	gotBase := Decide(base)
	gotReopened := Decide(reopened)
	if gotBase != gotReopened {
		t.Fatalf("Reopened zmenil S2 klasifikáciu: base=%+v reopened=%+v", gotBase, gotReopened)
	}
}

// TestTierDecideQuorumDegradedAvailable — QuorumDegraded musí byť dostupný
// vstupu (TierInput.Ctx); samotný obsahový marker „provisionálne — degradovaná
// verifikácia" je S6/D7 a S2 ho nesmie pridávať. Test stráži len to, že vstup
// je prenositeľný nezmenený (pass-through na kontext).
func TestTierDecideQuorumDegradedAvailable(t *testing.T) {
	t.Parallel()

	in := tierIn(domain.SeverityHigh, domain.RootCauseProven)
	in.Ctx.QuorumDegraded = true

	if !in.Ctx.QuorumDegraded {
		t.Fatal("QuorumDegraded sa stratil vo vstupe")
	}
	got := Decide(in)
	// Klasifikácia sa nesmie zmeniť len kvôli degradovanému quoru —
	// marker je obsahová záležitosť (S6), nie tier rozhodnutie.
	if got.Tier != Tier1 || got.Result != ResultEmitted {
		t.Fatalf("degradovaný quorum zmenil klasifikáciu: %+v", got)
	}
}

// TestTierDecideResultBounded — ADR D8: `Result` môže byť len z ohraničenej
// množiny hodnôt (bounded metric labels). Tento test je strážca: ak sa
// pridá nová hodnota, musí sa vedome rozšíriť aj tento zoznam + ADR.
func TestTierDecideResultBounded(t *testing.T) {
	t.Parallel()

	allowed := map[string]struct{}{
		ResultEmitted:                  {},
		ResultSuppressedCooldown:       {},
		ResultSuppressedOncePerVerdict: {},
		ResultDeferredRetry:            {},
		ResultSkippedNoDecision:        {},
		ResultSuppressedDigest:         {},
		ResultSuppressedNoAction:       {},
	}

	inputs := []TierInput{
		tierIn(domain.SeverityCritical, domain.RootCauseProven),
		tierIn(domain.SeverityLow, ""),
		tierInWith(domain.SeverityCritical, "", func(in *TierInput) { in.TerminalState = TerminalStateStalled }),
		tierInWith(domain.SeverityCritical, "", func(in *TierInput) { in.TerminalState = TerminalStateFailed }),
		tierIn(domain.SeverityCritical, ""),
	}
	for _, in := range inputs {
		got := Decide(in)
		if _, ok := allowed[got.Result]; !ok {
			t.Fatalf("Result %q nie je v ohraničenej množine (decision=%+v)", got.Result, got)
		}
	}
}

// TestTierDecideNeverSilent — AK-502-4: každý vstup musí dostať NEprázdne
// rozhodnutie; prázdny Tier je prípustný len so skipped_no_decision.
func TestTierDecideNeverSilent(t *testing.T) {
	t.Parallel()

	inputs := []TierInput{
		{},
		tierIn("", ""),
		tierIn(domain.SeverityCritical, ""),
		tierIn("", domain.RootCauseProven),
		tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) { in.TerminalState = TerminalStateStalled }),
	}
	for i, in := range inputs {
		got := Decide(in)
		if got.Result == "" {
			t.Fatalf("vstup %d: prázdny Result — tichý skip (%+v)", i, got)
		}
		if got.Tier == "" && got.Result != ResultSkippedNoDecision {
			t.Fatalf("vstup %d: prázdny Tier mimo skipped_no_decision (%+v)", i, got)
		}
	}
}

// TestTierGateAntiFatigue — S3 (decision record rev. 1, D9-D13): anti-fatigue
// vrstva nad NEMENENOU klasifikáciou. Vstupy sú plne deterministické (pevné
// časy, žiadny time.Now — cooldown sa počíta z TierInput.Now).
func TestTierGateAntiFatigue(t *testing.T) {
	t.Parallel()

	lastSent := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		input      TierInput
		wantTier   string
		wantResult string
	}{
		{
			name: "cooldown: ten istý cluster 30 min po Tier 1 → suppressed_cooldown",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
				in.Now = lastSent.Add(30 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastSeverityMedian = string(domain.SeverityHigh)
				in.SeverityMedian = string(domain.SeverityHigh)
			}),
			wantTier:   Tier1,
			wantResult: ResultSuppressedCooldown,
		},
		{
			name: "cooldown: ten istý cluster 61 min po Tier 1 → emitted",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
				in.Now = lastSent.Add(61 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastSeverityMedian = string(domain.SeverityHigh)
				in.SeverityMedian = string(domain.SeverityHigh)
			}),
			wantTier:   Tier1,
			wantResult: ResultEmitted,
		},
		{
			name: "override median: baseline high, context critical v okne → emitted",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) {
				in.Now = lastSent.Add(30 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastSeverityMedian = string(domain.SeverityHigh)
				in.SeverityMedian = string(domain.SeverityCritical)
			}),
			wantTier:   Tier1,
			wantResult: ResultEmitted,
		},
		{
			name: "override median: rovnaký median v okne → suppressed_cooldown",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
				in.Now = lastSent.Add(30 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastSeverityMedian = string(domain.SeverityHigh)
				in.SeverityMedian = string(domain.SeverityHigh)
			}),
			wantTier:   Tier1,
			wantResult: ResultSuppressedCooldown,
		},
		{
			name: "override median: de-eskalácia (critical → low) v okne → suppressed_cooldown",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) {
				in.Now = lastSent.Add(30 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastSeverityMedian = string(domain.SeverityCritical)
				in.SeverityMedian = string(domain.SeverityLow)
			}),
			wantTier:   Tier1,
			wantResult: ResultSuppressedCooldown,
		},
		{
			name: "reopen: Tier 1 v okne + Reopened → emitted",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
				in.Now = lastSent.Add(30 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastSeverityMedian = string(domain.SeverityHigh)
				in.SeverityMedian = string(domain.SeverityHigh)
				in.Reopened = true
			}),
			wantTier:   Tier1,
			wantResult: ResultEmitted,
		},
		{
			name: "once-per-verdict: UNRESOLVED → UNRESOLVED bez reopen → suppressed_once_per_verdict",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
				in.State.LastVerdict = domain.RootCauseUnresolved
				in.ReportSteps = []string{ak2RealStep}
			}),
			wantTier:   Tier2,
			wantResult: ResultSuppressedOncePerVerdict,
		},
		{
			name: "once-per-verdict: PROVEN → UNRESOLVED → emitted",
			input: tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
				in.State.LastVerdict = domain.RootCauseProven
				in.ReportSteps = []string{ak2RealStep}
			}),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
		},
		{
			name: "once-per-verdict NEplatí na digest caste: TierDigest ostáva emitted aj s rovnakým LastVerdict",
			input: tierInWith(domain.SeverityLow, "", func(in *TierInput) {
				in.State.LastVerdict = domain.RootCauseProven
			}),
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
		},
		{
			name: "digest day: TodayKey == LastDigestDay → suppressed_digest",
			input: tierInWith(domain.SeverityLow, "", func(in *TierInput) {
				in.TodayKey = "2026-09-13"
				in.State.LastDigestDay = "2026-09-13"
			}),
			wantTier:   TierDigest,
			wantResult: ResultSuppressedDigest,
		},
		{
			name: "digest day: iný deň → emitted",
			input: tierInWith(domain.SeverityLow, "", func(in *TierInput) {
				in.TodayKey = "2026-09-14"
				in.State.LastDigestDay = "2026-09-13"
			}),
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
		},
		{
			name: "digest day: TodayKey prázdne → emitted (dokumentovaná medzera)",
			input: tierInWith(domain.SeverityLow, "", func(in *TierInput) {
				in.State.LastDigestDay = "2026-09-13"
			}),
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
		},
		{
			name:       "zero stav (bez histórie) → emitted",
			input:      tierIn(domain.SeverityHigh, domain.RootCauseProven),
			wantTier:   Tier1,
			wantResult: ResultEmitted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Gate(tc.input)
			if got.Tier != tc.wantTier {
				t.Fatalf("Tier = %q, chcem %q (decision=%+v)", got.Tier, tc.wantTier, got)
			}
			if got.Result != tc.wantResult {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.wantResult, got)
			}
		})
	}
}

// TestTierGatePreservesNonNotificationResults — Gate nesmie prepísať
// výsledky, ktoré nie sú notifikácie: deferred_retry (D6 terminálny retry)
// a skipped_no_decision (fail-visible klasifikácia, AK-502-4).
func TestTierGatePreservesNonNotificationResults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      TierInput
		wantResult string
	}{
		{
			name: "stalled → deferred_retry ostáva",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) {
				in.TerminalState = TerminalStateStalled
				in.Now = time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
				in.State.LastSentAt = time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)
				in.State.LastVerdict = domain.RootCauseProven
			}),
			wantResult: ResultDeferredRetry,
		},
		{
			name: "bez verdiktu → skipped_no_decision ostáva",
			input: tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
				in.TodayKey = "2026-09-13"
				in.State.LastDigestDay = "2026-09-13"
				in.State.LastVerdict = domain.RootCauseProven
			}),
			wantResult: ResultSkippedNoDecision,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Gate(tc.input)
			if got.Result != tc.wantResult {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.wantResult, got)
			}
		})
	}
}

// TestTierGateResultBounded — rozšírenie S2 strážcu (ADR rev. D11): Gate
// (composed classifier ∘ suppression) vracia LEN z 6-hodnotovej ohraničenej
// množiny (bounded metric labels).
func TestTierGateResultBounded(t *testing.T) {
	t.Parallel()

	allowed := map[string]struct{}{
		ResultEmitted:                  {},
		ResultSuppressedCooldown:       {},
		ResultSuppressedOncePerVerdict: {},
		ResultDeferredRetry:            {},
		ResultSkippedNoDecision:        {},
		ResultSuppressedDigest:         {},
		ResultSuppressedNoAction:       {},
	}

	lastSent := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	inputs := []TierInput{
		tierIn(domain.SeverityCritical, domain.RootCauseProven),
		tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
			in.Now = lastSent.Add(30 * time.Minute)
			in.State.LastSentAt = lastSent
			in.State.LastSeverityMedian = string(domain.SeverityHigh)
			in.SeverityMedian = string(domain.SeverityHigh)
		}),
		tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
			in.State.LastVerdict = domain.RootCauseProven
		}),
		tierInWith(domain.SeverityCritical, "", func(in *TierInput) { in.TerminalState = TerminalStateStalled }),
		tierIn(domain.SeverityCritical, ""),
		tierInWith(domain.SeverityLow, "", func(in *TierInput) {
			in.TodayKey = "2026-09-13"
			in.State.LastDigestDay = "2026-09-13"
		}),
	}
	for _, in := range inputs {
		got := Gate(in)
		if _, ok := allowed[got.Result]; !ok {
			t.Fatalf("Result %q nie je v ohraničenej množine (decision=%+v)", got.Result, got)
		}
	}
}

// TestTierGateNeverSilent — AK-502-4 pre zložený Gate: každý vstup dostane
// NEprázdne rozhodnutie (suppression nesmie vyrobiť tichý skip).
func TestTierGateNeverSilent(t *testing.T) {
	t.Parallel()

	inputs := []TierInput{
		{},
		tierIn("", ""),
		tierInWith(domain.SeverityLow, "", func(in *TierInput) {
			in.TodayKey = "2026-09-13"
			in.State.LastDigestDay = "2026-09-13"
		}),
		tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) {
			in.State.LastVerdict = domain.RootCauseProven
		}),
	}
	for i, in := range inputs {
		got := Gate(in)
		if got.Result == "" {
			t.Fatalf("vstup %d: prázdny Result — tichý skip (%+v)", i, got)
		}
		if got.Tier == "" && got.Result != ResultSkippedNoDecision {
			t.Fatalf("vstup %d: prázdny Tier mimo skipped_no_decision (%+v)", i, got)
		}
	}
}

// TestTierGateTerminalStates — S4 (decision record D6; „stalled/
// failed po retry politike — alert, nie digest"): terminálne stavy ako
// vstupný variant Gate.
//   - `failed` → Tier 2 emitted so stall_reason v Detail;
//   - anti-fatigue `failed` alertu = LEN cooldown 1 h/cluster (30 min →
//     suppressed_cooldown; 61 min → emitted), raz-per-verdict sa NEuplatní;
//   - `stalled` → deferred_retry s Tier=="" netreba: Tier zostáva Tier2
//     (tvar z S2), Result = deferred_retry, Detail nesie stall_reason.
func TestTierGateTerminalStates(t *testing.T) {
	t.Parallel()

	lastSent := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		input      TierInput
		wantTier   string
		wantResult string
		wantDetail string
	}{
		{
			name: "failed → tier2 emitted so stall_reason v Detail",
			input: tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
				in.TerminalState = TerminalStateFailed
				in.StallReason = "llm_unavailable"
			}),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantDetail: "llm_unavailable",
		},
		{
			name: "failed 30 min po poslednom sent → suppressed_cooldown",
			input: tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
				in.TerminalState = TerminalStateFailed
				in.StallReason = "llm_unavailable"
				in.Now = lastSent.Add(30 * time.Minute)
				in.State.LastSentAt = lastSent
			}),
			wantTier:   Tier2,
			wantResult: ResultSuppressedCooldown,
			wantDetail: "llm_unavailable",
		},
		{
			name: "failed 61 min po poslednom sent → emitted (cooldown vypršal)",
			input: tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
				in.TerminalState = TerminalStateFailed
				in.StallReason = "llm_unavailable"
				in.Now = lastSent.Add(61 * time.Minute)
				in.State.LastSentAt = lastSent
			}),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantDetail: "llm_unavailable",
		},
		{
			name: "failed BEZ stall_reason → emitted s prázdnym Detail (nie tichý skip)",
			input: tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
				in.TerminalState = TerminalStateFailed
			}),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantDetail: "",
		},
		{
			name: "failed + prázdny LastVerdict + prázdny verdict → cooldown NEpotlačí (guard)",
			input: tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
				in.TerminalState = TerminalStateFailed
				in.StallReason = "protocol_error"
				// žiadny Now/LastSentAt → cooldown neaktívny; obe verdict
				// strany prázdne — once-per-verdict sa NESMIE uplatniť.
			}),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantDetail: "protocol_error",
		},
		{
			name: "stalled → deferred_retry, Detail nesie stall_reason",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) {
				in.TerminalState = TerminalStateStalled
				in.StallReason = "datasource_unavailable"
				// Aj s históriou sent/verdict musí stalled ostať deferred_retry.
				in.Now = lastSent.Add(10 * time.Minute)
				in.State.LastSentAt = lastSent
				in.State.LastVerdict = domain.RootCauseProven
			}),
			wantTier:   Tier2,
			wantResult: ResultDeferredRetry,
			wantDetail: "datasource_unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Gate(tc.input)
			if got.Tier != tc.wantTier {
				t.Fatalf("Tier = %q, chcem %q (decision=%+v)", got.Tier, tc.wantTier, got)
			}
			if got.Result != tc.wantResult {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.wantResult, got)
			}
			if got.Detail != tc.wantDetail {
				t.Fatalf("Detail = %q, chcem %q (decision=%+v)", got.Detail, tc.wantDetail, got)
			}
		})
	}
}

// TestTierGateFailedOncePerVerdictGuard — S4/D6 regresný strážca: DVE prázdne
// verdict hodnoty (LastVerdict == "" ∧ RootCauseStatus == "") sa NESMÚ rovnať
// ako zhoda. Bez guardu by každý ďalší `failed` alert (failed nemá verdict)
// spadol do suppressed_once_per_verdict a alarm by ticho zmizol.
func TestTierGateFailedOncePerVerdictGuard(t *testing.T) {
	t.Parallel()

	in := tierInWith(domain.SeverityCritical, "", func(in *TierInput) {
		in.TerminalState = TerminalStateFailed
		in.StallReason = "llm_unavailable"
		in.State.LastVerdict = "" // failed alert zapisuje bez verdictu
	})
	got := Gate(in)
	if got.Result == ResultSuppressedOncePerVerdict {
		t.Fatalf("raz-per-verdict potlačil failed alert s dvoma prázdnymi verdictmi: %+v", got)
	}
	if got.Result != ResultEmitted {
		t.Fatalf("Result = %q, chcem %q (%+v)", got.Result, ResultEmitted, got)
	}

	// Kontrast: neprázdna zhoda verdictov MUSÍ naďalej potláčať (S3 nemenné).
	same := tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
		in.State.LastVerdict = domain.RootCauseUnresolved
		in.ReportSteps = []string{ak2RealStep}
	})
	if gotSame := Gate(same); gotSame.Result != ResultSuppressedOncePerVerdict {
		t.Fatalf("neprázdna zhoda verdictov prestala potláčať: %+v", gotSame)
	}
}

// --- digest agregát (S6) ----------------------------------------------------

// fakeDigestSource — seam DigestSource pre testy (bez store/DB).
type fakeDigestSource struct {
	entries   []DigestEntry
	err       error
	gotThresh domain.Severity
	calls     int
}

func (f *fakeDigestSource) DigestEntries(_ context.Context, threshold domain.Severity) ([]DigestEntry, error) {
	f.calls++
	f.gotThresh = threshold
	if f.err != nil {
		return nil, f.err
	}
	return f.entries, nil
}

// TestBuildDigestSortsSeverityDescThenClusterID — deterministické poradie:
// severity desc, pri zhode ClusterID asc (rovnaký vstup = rovnaký výstup).
func TestBuildDigestSortsSeverityDescThenClusterID(t *testing.T) {
	t.Parallel()
	src := &fakeDigestSource{entries: []DigestEntry{
		{ClusterID: "c3", Severity: domain.SeverityLow},
		{ClusterID: "c2", Severity: domain.SeverityHigh},
		{ClusterID: "c1", Severity: domain.SeverityHigh},
		{ClusterID: "c4", Severity: domain.SeverityMedium},
	}}
	got, err := BuildDigest(context.Background(), src, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	want := []string{"c1", "c2", "c4", "c3"}
	if len(got.Entries) != len(want) {
		t.Fatalf("entries = %d, chcem %d (%+v)", len(got.Entries), len(want), got.Entries)
	}
	for i, id := range want {
		if got.Entries[i].ClusterID != id {
			t.Fatalf("poradie[%d] = %q, chcem %q (celé: %+v)", i, got.Entries[i].ClusterID, id, got.Entries)
		}
	}
	if got.DayKey != "2026-09-13" {
		t.Fatalf("DayKey = %q, chcem 2026-09-13", got.DayKey)
	}
	if src.gotThresh != domain.SeverityHigh {
		t.Fatalf("seam dostal threshold %q, chcem high", src.gotThresh)
	}
}

// TestBuildDigestNilSourceIsEmptyDecision — nil seam = prázdne rozhodnutie,
// žiadny pád (best-effort notifikačná cesta; vzor SentProvider).
func TestBuildDigestNilSourceIsEmptyDecision(t *testing.T) {
	t.Parallel()
	got, err := BuildDigest(context.Background(), nil, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("nil source nesmie byť chyba: %v", err)
	}
	if got.Entries != nil || got.Marker != "" {
		t.Fatalf("nil source = prázdne rozhodnutie, got %+v", got)
	}
	if got.DayKey != "2026-09-13" {
		t.Fatalf("DayKey sa musí zachovať aj bez zdroja: %q", got.DayKey)
	}
}

// TestBuildDigestErrorPropagates — chyba seamu sa NESMIE ticho zahodiť
// (no silent skip): volajúci ju musí vidieť a deň nemarkovať.
func TestBuildDigestErrorPropagates(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("store down")
	_, err := BuildDigest(context.Background(), &fakeDigestSource{err: sentinel}, domain.SeverityHigh, "2026-09-13")
	if !errors.Is(err, sentinel) {
		t.Fatalf("chyba seamu sa musí propagovať, got %v", err)
	}
}

// TestBuildDigestEmptyEntriesIsEmptyDecision — prázdny zdroj = prázdne
// rozhodnutie (volajúci deň nemarkuje; prázdny digest sa neposiela).
func TestBuildDigestEmptyEntriesIsEmptyDecision(t *testing.T) {
	t.Parallel()
	got, err := BuildDigest(context.Background(), &fakeDigestSource{}, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("prázdny zdroj nie je chyba: %v", err)
	}
	if len(got.Entries) != 0 || got.Marker != "" {
		t.Fatalf("očakávané prázdne rozhodnutie, got %+v", got)
	}
}

// TestBuildDigestDegradedQuorumMarker — marker sa objaví PRÁVE keď aspoň jeden
// záznam nesie degradovanú verifikáciu (357).
func TestBuildDigestDegradedQuorumMarker(t *testing.T) {
	t.Parallel()
	full, err := BuildDigest(context.Background(), &fakeDigestSource{entries: []DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow, QuorumDegraded: false},
	}}, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if full.Marker != "" {
		t.Fatalf("plné quorum nesmie dať marker, got %q", full.Marker)
	}
	degraded, err := BuildDigest(context.Background(), &fakeDigestSource{entries: []DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow, QuorumDegraded: false},
		{ClusterID: "c2", Severity: domain.SeverityMedium, QuorumDegraded: true},
	}}, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if degraded.Marker != DigestDegradedMarker {
		t.Fatalf("degradovaná verifikácia musí dať marker, got %q", degraded.Marker)
	}
}

// TestBuildDigestDoesNotMutateSourceSlice — BuildDigest triedi KÓPIU; poradie
// zdroja sa nesmie zmeniť (adaptér drží svoje poradie).
func TestBuildDigestDoesNotMutateSourceSlice(t *testing.T) {
	t.Parallel()
	in := []DigestEntry{
		{ClusterID: "c3", Severity: domain.SeverityLow},
		{ClusterID: "c1", Severity: domain.SeverityCritical},
	}
	src := &fakeDigestSource{entries: in}
	if _, err := BuildDigest(context.Background(), src, domain.SeverityHigh, "2026-09-13"); err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if in[0].ClusterID != "c3" || in[1].ClusterID != "c1" {
		t.Fatalf("vstupný slice sa nesmie pretriediť: %+v", in)
	}
}

// TestDigestSummaryHasNoFreeText — AK-502-6: popis záznamu je zložený VÝHRADNE
// z deterministických polí (služby, severity, počet recidív). Test stráži, že
// do popisu nepresiakne nič, čo by mohol byť LLM text — teda že výstup je
// presne rekonštruovateľný z tých istých vstupov.
func TestDigestSummaryHasNoFreeText(t *testing.T) {
	t.Parallel()
	got := DigestSummary([]string{"api", "db"}, domain.SeverityMedium, 3)
	want := "api, db — severity medium, recurrences: 3"
	if got != want {
		t.Fatalf("DigestSummary = %q, chcem %q", got, want)
	}
	// Deterministickosť: ten istý vstup = ten istý výstup.
	if again := DigestSummary([]string{"api", "db"}, domain.SeverityMedium, 3); again != got {
		t.Fatalf("popis nie je deterministický: %q vs %q", got, again)
	}
	// Prázdne služby nesmú vyrobiť prázdny popis (operátor musí vidieť kópu).
	empty := DigestSummary(nil, domain.SeverityLow, 0)
	if empty == "" {
		t.Fatal("prázdne služby nesmú dať prázdny popis")
	}
	if !strings.Contains(empty, "without services") {
		t.Fatalf("prázdne služby = explicitné označenie, got %q", empty)
	}
}

// TestDigestEntryHasNoLLMTextFields — AK-502-6 strážca: štruktúra záznamu nesie
// LEN bounded/deterministické polia. Test je kompilačný kontrakt — každé pole,
// ktoré by mohlo niesť voľný LLM text, musí byť uvedené tu, aby jeho pridanie
// (alebo odobranie) vyžadovalo vedomú zmenu testu.
func TestDigestEntryHasNoLLMTextFields(t *testing.T) {
	t.Parallel()
	e := DigestEntry{
		ClusterID:       "c1",
		ProblemSummary:  DigestSummary([]string{"api"}, domain.SeverityHigh, 0),
		Severity:        domain.SeverityHigh,
		RecurrenceCount: 0,
		CategoryFP:      true,
		QuorumDegraded:  false,
		LastSeenAt:      time.Date(2026, 9, 12, 22, 0, 0, 0, time.UTC),
	}
	if strings.Contains(e.ProblemSummary, "\n") {
		t.Fatalf("popis nesmie byť viacriadkový voľný text: %q", e.ProblemSummary)
	}
	if e.Severity.Weight() == 0 {
		t.Fatalf("severity musí byť z ohraničeného enumu, got %q", e.Severity)
	}
	if e.LastSeenAt.IsZero() {
		t.Fatal("LastSeenAt musí byť čas posledného výskytu (nikdy zero)")
	}
}

// tierIn — vstup s kontextom kopy (severity + verdict), zvyšok zero hodnoty.
// ak2RealStep — reálny krok riešenia (review finding AK-2): ≥1 takýto
// krok znamená akcieschopnú notifikáciu → tier2 sa posiela.
const ak2RealStep = "kubectl -n argocd rollout restart deploy/argocd-server"

// TestTierDecideUnresolvedNoActionPolicy — review finding AK-2: send
// policy pre UNRESOLVED. UNRESOLVED bez akcie sa NEPOSIELA (tier2 +
// suppressed_no_action s rozlíšiteľným dôvodom), ≥1 reálny krok sa posiela
// ako doteraz, PROVEN sa nemení (frozen spec: žiadny digest fallback).
func TestTierDecideUnresolvedNoActionPolicy(t *testing.T) {
	t.Parallel()

	t.Run("UNRESOLVED + no remediation veta → suppressed_no_action", func(t *testing.T) {
		t.Parallel()
		in := tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
			in.ReportSteps = []string{"No remediation required for argocd; the anchor connection is healthy."}
		})
		got := Decide(in)
		if got.Result != ResultSuppressedNoAction {
			t.Fatalf("Result = %q, chcem %q (%+v)", got.Result, ResultSuppressedNoAction, got)
		}
		if got.Tier != Tier2 {
			t.Fatalf("Tier = %q, chcem %q (doprava sa nemení)", got.Tier, Tier2)
		}
		if got.SuppressReason != SuppressReasonNoAction {
			t.Fatalf("SuppressReason = %q, chcem rozlíšiteľný %q", got.SuppressReason, SuppressReasonNoAction)
		}
	})

	t.Run("UNRESOLVED bez krokov → suppressed_no_action", func(t *testing.T) {
		t.Parallel()
		got := Decide(tierIn(domain.SeverityHigh, domain.RootCauseUnresolved))
		if got.Result != ResultSuppressedNoAction {
			t.Fatalf("prázdne kroky: Result = %q, chcem %q (%+v)", got.Result, ResultSuppressedNoAction, got)
		}
	})

	t.Run("UNRESOLVED + reálne kubectl/CRD kroky → emitted tier2", func(t *testing.T) {
		t.Parallel()
		in := tierInWith(domain.SeverityCritical, domain.RootCauseUnresolved, func(in *TierInput) {
			in.ReportSteps = []string{
				ak2RealStep,
				"kubectl get crd argocdapplications.argoproj.io -o yaml",
			}
		})
		got := Decide(in)
		if got.Result != ResultEmitted || got.Tier != Tier2 {
			t.Fatalf("reálne kroky: decision = %+v, chcem tier2/emitted", got)
		}
	})

	t.Run("UNRESOLVED + jeden reálny krok medzi no-action → emitted", func(t *testing.T) {
		t.Parallel()
		in := tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
			in.ReportSteps = []string{"No action required.", ak2RealStep}
		})
		if got := Decide(in); got.Result != ResultEmitted {
			t.Fatalf("zmiešané kroky: decision = %+v, chcem emitted (≥1 reálna akcia)", got)
		}
	})

	t.Run("PROVEN + no-action kroky → emitted (PROVEN sa nemení)", func(t *testing.T) {
		t.Parallel()
		in := tierInWith(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
			in.ReportSteps = []string{"No remediation required for argocd; the anchor connection is healthy."}
		})
		got := Decide(in)
		if got.Result != ResultEmitted || got.Tier != Tier1 {
			t.Fatalf("PROVEN: decision = %+v, chcem tier1/emitted (AK-2 sa na PROVEN nevzťahuje)", got)
		}
	})

	t.Run("heuristika je case-insensitive (angličtina)", func(t *testing.T) {
		t.Parallel()
		for _, step := range []string{"NOTHING NEEDS TO BE DONE", "Nothing To Do", "NO ACTION REQUIRED", "no remediation required"} {
			in := tierInWith(domain.SeverityHigh, domain.RootCauseUnresolved, func(in *TierInput) {
				in.ReportSteps = []string{step}
			})
			if got := Decide(in); got.Result != ResultSuppressedNoAction {
				t.Fatalf("krok %q: decision = %+v, chcem suppressed_no_action", step, got)
			}
		}
	})
}

func tierIn(sev domain.Severity, verdict string) TierInput {
	ctx := domain.NotificationContext{
		ClusterID:       "cluster-1",
		MaxSeverity:     sev,
		RootCauseStatus: verdict,
	}
	return TierInput{Ctx: ctx}
}

// tierInWith — tierIn + mutácia vstupu (testovacie prípady čítateľnejšie než
// dlhé štruktúrové literály).
func tierInWith(sev domain.Severity, verdict string, mutate func(*TierInput)) TierInput {
	in := tierIn(sev, verdict)
	mutate(&in)
	return in
}

// --- obsah Tier 1/2 (D-2, D7) -----------------------------------------------

// contentFor — vstup pre BuildContent s naplneným kontextom kopy.
func contentFor(sev domain.Severity, verdict string, mutate func(*TierInput)) TierInput {
	in := tierIn(sev, verdict)
	in.Ctx.Services = []string{"api"}
	if mutate != nil {
		mutate(&in)
	}
	return in
}

// TestBuildContentSixDeterministicFields — D-2/AK-502-6: obsah má PRESNE 6
// polí („~6 fieldov") a každé pole je presne rekonštruovateľné
// z TierInput (žiadny voľný text navyše).
func TestBuildContentSixDeterministicFields(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityCritical, domain.RootCauseProven, nil)
	c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if c == nil {
		t.Fatal("emitted rozhodnutie musí mať obsah")
	}
	if len(c.Fields) != ContentFieldCount {
		t.Fatalf("počet polí = %d, chcem %d", len(c.Fields), ContentFieldCount)
	}
	for i, f := range c.Fields {
		if strings.TrimSpace(f) == "" {
			t.Fatalf("pole[%d] je prázdne — každé pole musí niesť informáciu", i)
		}
	}
	if !strings.Contains(c.Fields[1], domain.RootCauseProven) {
		t.Fatalf("pole[1] (verdict) = %q, musí niesť %q", c.Fields[1], domain.RootCauseProven)
	}
	if !strings.Contains(c.Fields[2], string(domain.SeverityCritical)) {
		t.Fatalf("pole[2] (severity) = %q, musí niesť %q", c.Fields[2], domain.SeverityCritical)
	}
	if !strings.Contains(c.Fields[3], "api") {
		t.Fatalf("pole[3] (dopad) = %q, musí niesť službu api", c.Fields[3])
	}
	// Deterministickosť: ten istý vstup = identický obsah.
	again := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if c.Subject != again.Subject || c.Fields != again.Fields {
		t.Fatalf("obsah nie je deterministický: %+v vs %+v", c, again)
	}
}

// TestBuildContentNilForNonEmitted — obsah existuje LEN pre emitted (potlačené
// a deferred rozhodnutia nič neposielajú).
func TestBuildContentNilForNonEmitted(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityCritical, domain.RootCauseProven, nil)
	for _, result := range []string{
		ResultSuppressedCooldown, ResultSuppressedOncePerVerdict,
		ResultSuppressedDigest, ResultDeferredRetry, ResultSkippedNoDecision,
	} {
		if c := BuildContent(TierDecision{Tier: Tier2, Result: result}, in); c != nil {
			t.Fatalf("result %s nesmie mať obsah, got %+v", result, c)
		}
	}
}

// TestBuildContentMultiServiceSubject —: kopa zasahujúca viac
// owning tímov nesie v predmete „multi-service".
func TestBuildContentMultiServiceSubject(t *testing.T) {
	t.Parallel()
	single := contentFor(domain.SeverityHigh, domain.RootCauseProven, nil)
	c1 := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, single)
	if strings.Contains(c1.Subject, ContentMultiServiceMarker) {
		t.Fatalf("jednoslužbová kopa nesmie mať multi-service marker: %q", c1.Subject)
	}
	multi := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
		in.Ctx.Services = []string{"api", "db"}
	})
	c2 := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, multi)
	if !strings.Contains(c2.Subject, ContentMultiServiceMarker) {
		t.Fatalf("viacslužbová kopa MUSÍ mať multi-service marker: %q", c2.Subject)
	}
}

// TestBuildContentDegradedQuorumSubjectAndBody — /357: degradované
// kvórum nesie viditeľný marker v PREDMETE aj v TELE (pager musí vedieť, že
// PROVEN nebolo nezávisle overené).
func TestBuildContentDegradedQuorumSubjectAndBody(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityCritical, domain.RootCauseProven, func(in *TierInput) {
		in.Ctx.QuorumDegraded = true
	})
	c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if !strings.Contains(c.Subject, ContentQuorumDegradedMarker) {
		t.Fatalf("predmet musí niesť marker degradovaného kvóra: %q", c.Subject)
	}
	if !strings.Contains(c.Fields[4], ContentQuorumDegradedMarker) {
		t.Fatalf("telo musí niesť marker degradovaného kvóra: %q", c.Fields[4])
	}
	// Zhoda s digest markerom (jeden zdroj pravdy pre text).
	if ContentQuorumDegradedMarker != DigestDegradedMarker {
		t.Fatalf("marker sa rozsypal: %q vs %q", ContentQuorumDegradedMarker, DigestDegradedMarker)
	}
}

// TestBuildContentStepsCappedAtThree — „1–3 jasné kroky": kroky sa
// OREŽÚ na ContentStepLimit; prázdne kroky dajú deterministickú poznámku.
func TestBuildContentStepsCappedAtThree(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
		in.ReportSteps = []string{"krok 1", "krok 2", "krok 3", "krok 4", "krok 5"}
	})
	c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if len(c.Steps) != ContentStepLimit {
		t.Fatalf("kroky = %d, chcem strop %d", len(c.Steps), ContentStepLimit)
	}
	if c.Steps[0] != "krok 1" || c.Steps[2] != "krok 3" {
		t.Fatalf("orez musí zachovať prvé kroky v poradí: %+v", c.Steps)
	}
	// Vstup sa nemutuje.
	if len(in.ReportSteps) != 5 {
		t.Fatalf("vstupné kroky sa nesmú orezať na mieste: %d", len(in.ReportSteps))
	}
	// Bez krokov → deterministická poznámka, nikdy prázdne pole.
	empty := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted},
		contentFor(domain.SeverityHigh, domain.RootCauseProven, nil))
	if len(empty.Steps) != 1 || strings.TrimSpace(empty.Steps[0]) == "" {
		t.Fatalf("bez krokov musí byť poznámka, got %+v", empty.Steps)
	}
}

// TestBuildContentUILinkInvestigationNotCluster — #359: UILink = base +
// `/investigations/<investigation>`, kde investigation je E-04 id behu.
// Cluster id v tejto URL bola 404 chyba (cluster nie je investigation id);
// trailing lomítko v base sa nesmie zdvojiť.
func TestBuildContentUILinkInvestigationNotCluster(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
		in.Ctx.ClusterID = "cluster-1"
		in.InvestigationID = "inv-9"
		in.UILinkBase = "https://gnothective.example/"
	})
	c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if c.UILink != "https://gnothective.example/investigations/inv-9" {
		t.Fatalf("UILink = %q (očakávam base + /investigations/<investigation>, bez zdvojeného lomítka)", c.UILink)
	}
	if strings.Contains(c.UILink, in.Ctx.ClusterID) {
		t.Fatalf("UILink nesmie niesť cluster id (#359): %q", c.UILink)
	}
}

// TestBuildContentUILinkFallbacks — #359: prázdny base ALEBO prázdny
// InvestigationID = žiadna URL (fallback text v poli[5], žiadny vymyslený
// host). Akčný riadok sa skladá len z toho, čo je známe: bez investigation
// ostáva problem + review queue, bez base neostáva nič.
func TestBuildContentUILinkFallbacks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		base       string
		inv        string
		wantAction int
	}{
		{"prázdny base", "", "inv-9", 0},
		{"prázdny investigation", "https://gnothective.example", "", 2},
		{"base aj investigation prázdne", "", "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
				in.Ctx.ClusterID = "cluster-1"
				in.InvestigationID = tc.inv
				in.UILinkBase = tc.base
			})
			c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
			if c.UILink != "" {
				t.Fatalf("bez úplnej dvojice base+investigation nesmie byť URL: %q", c.UILink)
			}
			if strings.Contains(c.Fields[5], "http") {
				t.Fatalf("pole[5] nesmie niesť URL: %q", c.Fields[5])
			}
			if !strings.Contains(c.Fields[5], ContentUILinkFallback) {
				t.Fatalf("pole[5] musí niesť fallback text: %q", c.Fields[5])
			}
			if len(c.ActionLinks) != tc.wantAction {
				t.Fatalf("ActionLinks = %d, chcem %d (%+v)", len(c.ActionLinks), tc.wantAction, c.ActionLinks)
			}
		})
	}
}

// TestBuildActionLinksOrderAndKinds — #359: akčný riadok má stabilné poradie
// investigation → problem (kopa) → review queue a každý odkaz nesie bounded
// kind z LinkKind* slovníka (label metriky, žiadne URL/UUID).
func TestBuildActionLinksOrderAndKinds(t *testing.T) {
	t.Parallel()
	links := BuildActionLinks("https://gnothective.example/", "inv-9", "cluster-1")
	want := []ContentLink{
		{Label: ActionLabelOpenGUI, URL: "https://gnothective.example/investigations/inv-9", Kind: LinkKindInvestigation},
		{Label: ActionLabelProblem, URL: "https://gnothective.example/problems/cluster-1", Kind: LinkKindProblem},
		{Label: ActionLabelReviewQueue, URL: "https://gnothective.example/review-queue", Kind: LinkKindReviewQueue},
	}
	if !slices.Equal(links, want) {
		t.Fatalf("ActionLinks = %+v, chcem %+v", links, want)
	}

	// Bez investigation ID ostávajú problem + review queue v poradí.
	partial := BuildActionLinks("https://gnothective.example", "", "cluster-1")
	if len(partial) != 2 || partial[0].Kind != LinkKindProblem || partial[1].Kind != LinkKindReviewQueue {
		t.Fatalf("ActionLinks bez investigation = %+v, chcem [problem review_queue]", partial)
	}

	// Bez base = žiadne odkazy (žiadna slepá URL).
	if got := BuildActionLinks("", "inv-9", "cluster-1"); len(got) != 0 {
		t.Fatalf("bez base nesmú byť odkazy: %+v", got)
	}
}

// TestEvidenceLinksFormatAndOrder — #359: každý evidence ID dostane
// item-bound URL `/investigations/<investigation>/evidence/<evidence>`;
// poradie zostáva z vstupu; bez base alebo bez investigation sa neemituje nič.
func TestEvidenceLinksFormatAndOrder(t *testing.T) {
	t.Parallel()
	survivors := []domain.Survivor{
		{ID: "hyp-2", EvidenceIDs: []string{"e-2", "e-1"}},
		{ID: "hyp-3"},
	}
	links := EvidenceLinks(survivors, "https://ui.example/", "inv-9")
	want := []ContentLink{
		{Label: "e-2", URL: "https://ui.example/investigations/inv-9/evidence/e-2", Kind: LinkKindEvidence},
		{Label: "e-1", URL: "https://ui.example/investigations/inv-9/evidence/e-1", Kind: LinkKindEvidence},
	}
	if !slices.Equal(links, want) {
		t.Fatalf("EvidenceLinks = %+v, chcem %+v", links, want)
	}

	for _, tc := range []struct{ name, base, inv string }{
		{"bez base", "", "inv-9"},
		{"bez investigation", "https://ui.example", ""},
	} {
		if got := EvidenceLinks(survivors, tc.base, tc.inv); got != nil {
			t.Fatalf("%s: EvidenceLinks = %+v, chcem nil", tc.name, got)
		}
	}
	// BuildEvidenceLink: chýbajúci ktorýkoľvek člen dvojice = prázdny odkaz.
	for _, tc := range []struct{ base, inv, ev string }{
		{"", "inv-9", "ev-1"},
		{"https://ui.example", "", "ev-1"},
		{"https://ui.example", "inv-9", ""},
	} {
		if got := BuildEvidenceLink(tc.base, tc.inv, tc.ev); got != "" {
			t.Fatalf("BuildEvidenceLink(%q,%q,%q) = %q, chcem prázdny", tc.base, tc.inv, tc.ev, got)
		}
	}
}

// TestValuableFindNotesEvidenceLinks — #359: notes „cenného nálezu" nesú pri
// známej base URL `evidence <id>: <url>`; bez base ostáva pôvodný holý tvar
// `evidence <id>` (žiadny vymyslený host).
func TestValuableFindNotesEvidenceLinks(t *testing.T) {
	t.Parallel()
	survivors := []domain.Survivor{
		{ID: "hyp-1", EvidenceIDs: []string{"ev-1"}},
		{ID: "hyp-2"},
	}
	withBase := valuableFindNotes(survivors, "https://ui.example/", "inv-9")
	want := []string{
		ContentValuableFindNote,
		"survivor hyp-1: evidence ev-1: https://ui.example/investigations/inv-9/evidence/ev-1",
		"survivor hyp-2: no citations",
	}
	if !slices.Equal(withBase, want) {
		t.Fatalf("notes s base = %+v, chcem %+v", withBase, want)
	}
	bare := valuableFindNotes(survivors, "", "")
	wantBare := []string{
		ContentValuableFindNote,
		"survivor hyp-1: evidence ev-1",
		"survivor hyp-2: no citations",
	}
	if !slices.Equal(bare, wantBare) {
		t.Fatalf("notes bez base = %+v, chcem %+v", bare, wantBare)
	}
}

// TestBuildContentPopulatesLinks — #359: BuildContent naplní ActionLinks aj
// EvidenceLinks z jedného vstupu; bez base ostávajú obe prázdne a pole[5]
// nesie fallback (obsah sa nerozsype).
func TestBuildContentPopulatesLinks(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityHigh, domain.RootCauseUnproven, func(in *TierInput) {
		in.Ctx.ClusterID = "cluster-1"
		in.Ctx.UnprovenSurvivors = []domain.Survivor{{ID: "hyp-1", EvidenceIDs: []string{"ev-1"}}}
		in.InvestigationID = "inv-9"
		in.UILinkBase = "https://ui.example"
	})
	c := BuildContent(TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassValuableFind}, in)
	if len(c.ActionLinks) != 3 {
		t.Fatalf("ActionLinks = %d, chcem 3 (%+v)", len(c.ActionLinks), c.ActionLinks)
	}
	if len(c.EvidenceLinks) != 1 || c.EvidenceLinks[0].Kind != LinkKindEvidence {
		t.Fatalf("EvidenceLinks = %+v, chcem 1 evidence odkaz", c.EvidenceLinks)
	}

	noBase := contentFor(domain.SeverityHigh, domain.RootCauseUnproven, func(in *TierInput) {
		in.Ctx.ClusterID = "cluster-1"
		in.Ctx.UnprovenSurvivors = []domain.Survivor{{ID: "hyp-1", EvidenceIDs: []string{"ev-1"}}}
		in.InvestigationID = "inv-9"
	})
	c2 := BuildContent(TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassValuableFind}, noBase)
	if len(c2.ActionLinks) != 0 || len(c2.EvidenceLinks) != 0 {
		t.Fatalf("bez base nesmú byť odkazy: %+v / %+v", c2.ActionLinks, c2.EvidenceLinks)
	}
	if !strings.Contains(c2.Fields[5], ContentUILinkFallback) {
		t.Fatalf("bez base musí pole[5] niesť fallback: %q", c2.Fields[5])
	}
}

// TestBuildContentNoFreeLLMText — AK-502-6 strážca: obsah je striktne zložený
// z polí vstupu; žiadny reťazec, ktorý by nebol odvoditeľný z TierInput/
// ReportSteps, sa nesmie objaviť (test skladá obsah z rozpoznateľných hodnôt
// a overuje, že výstup obsahuje LEN tie).
func TestBuildContentNoFreeLLMText(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
		in.Ctx.ClusterID = "cluster-xyz"
		in.Ctx.Services = []string{"svc-alpha", "svc-beta"}
		in.ReportSteps = []string{"restart svc-alpha"}
		in.UILinkBase = "https://ui.example"
	})
	c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)

	joined := strings.Join([]string{c.Subject, c.Fields[0], c.Fields[1], c.Fields[2],
		c.Fields[3], c.Fields[4], c.Fields[5], strings.Join(c.Steps, " ")}, "\n")
	// Každý riadok musí byť odvoditeľný z niektorého vstupného poľa.
	allowed := []string{
		"svc-alpha", "svc-beta", "cluster-xyz", "restart svc-alpha",
		"https://ui.example", domain.RootCauseProven, string(domain.SeverityHigh),
		// fixné deterministické labely skladby (nie LLM text)
		"what is happening", "verdict", "severity", "impact", "quorum", "detail in the gnothective GUI",
		"TIER 1", ContentMultiServiceMarker, "full",
	}
	for _, line := range strings.Split(joined, "\n") {
		if line == "" {
			continue
		}
		ok := false
		for _, a := range allowed {
			if strings.Contains(line, a) {
				ok = true
				break
			}
		}
		if !ok {
			t.Fatalf("v obsahu je reťazec neodvoditeľný zo vstupu (možný voľný text): %q", line)
		}
	}

	// Notes „cenného nálezu" (C11): aj tieto riadky musia byť
	// odvoditeľné LEN z konštánt a štruktúrovaných polí (survivor ID + evidence
	// ID). Text hypotézy sa do notifikácie nedostane — Survivor ho ani nemá.
	vfIn := contentFor(domain.SeverityMedium, domain.RootCauseUnproven, func(in *TierInput) {
		in.Ctx.UnprovenSurvivors = []domain.Survivor{{ID: "hyp-1", EvidenceIDs: []string{"ev-1"}}}
	})
	vf := BuildContent(TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassValuableFind}, vfIn)
	allowedNotes := []string{ContentValuableFindNote, ContentValuableFindNoSurvivors, "hyp-1", "ev-1"}
	for _, line := range vf.Notes {
		ok := false
		for _, a := range allowedNotes {
			if strings.Contains(line, a) {
				ok = true
				break
			}
		}
		if !ok {
			t.Fatalf("v Notes je reťazec neodvoditeľný zo vstupu (možný voľný text): %q", line)
		}
	}
}

// TestReportStepsFromJSON — D-2: kroky z materializovaného report.json
// (F-402 `proposed_solution.steps`); poškodený/prázdny JSON = žiadne kroky,
// NIKDY error (notifikácia nesmie padnúť na artefakte).
func TestReportStepsFromJSON(t *testing.T) {
	t.Parallel()
	valid := []byte(`{"proposed_solution":{"steps":["a","b","c","d"],"risk":"low"}}`)
	got := ReportStepsFromJSON(valid)
	if len(got) != 4 || got[0] != "a" || got[3] != "d" {
		t.Fatalf("ReportStepsFromJSON = %+v, chcem 4 kroky a..d", got)
	}
	// capSteps (nie parser) je miesto orezania.
	if c := capSteps(got); len(c) != ContentStepLimit {
		t.Fatalf("capSteps = %d krokov, chcem %d", len(c), ContentStepLimit)
	}

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"prázdne bajty", nil},
		{"malformed JSON", []byte(`{"proposed_solution":`)},
		{"chýbajúca sekcia", []byte(`{"problem":{}}`)},
		{"null kroky", []byte(`{"proposed_solution":{"steps":null}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReportStepsFromJSON(tc.raw); len(got) != 0 {
				t.Fatalf("očakávané žiadne kroky, got %+v", got)
			}
		})
	}
}

// TestDecideUnprovenValuableFind — C11 (#208 S-R2): UNPROVEN je
// „cenný nález" — tier2 doprava + sémantická trieda ClassValuableFind, ktorá
// NIE JE nová hodnota tieru (decision record D8 bounded labels). UNPROVEN musí
// vyhrať nad digest triggrmi (medium severity, recidíva), ale NESMIE vyhrať
// nad FP klasifikáciou ani terminálnym stavom.
func TestDecideUnprovenValuableFind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      TierInput
		wantTier   string
		wantResult string
		wantClass  string
	}{
		{
			name: "UNPROVEN + medium + recidíva → tier2 valuable_find (nie digest)",
			input: tierInWith(domain.SeverityMedium, domain.RootCauseUnproven, func(in *TierInput) {
				in.Ctx.RecurrenceCount = 3
			}),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantClass:  ClassValuableFind,
		},
		{
			name:       "UNPROVEN + critical → tier2 valuable_find",
			input:      tierIn(domain.SeverityCritical, domain.RootCauseUnproven),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantClass:  ClassValuableFind,
		},
		{
			name:       "UNPROVEN + low → tier2 valuable_find (nález nepatrí do digestu)",
			input:      tierIn(domain.SeverityLow, domain.RootCauseUnproven),
			wantTier:   Tier2,
			wantResult: ResultEmitted,
			wantClass:  ClassValuableFind,
		},
		{
			name: "potvrdený FP má prednosť pred valuable_find",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseUnproven, func(in *TierInput) {
				in.FPConfirmed = true
			}),
			wantTier:   TierDigest,
			wantResult: ResultEmitted,
			wantClass:  "",
		},
		{
			name: "terminálny stalled má prednosť (žiadna notifikácia)",
			input: tierInWith(domain.SeverityCritical, domain.RootCauseUnproven, func(in *TierInput) {
				in.TerminalState = TerminalStateStalled
			}),
			wantTier:   Tier2,
			wantResult: ResultDeferredRetry,
			wantClass:  "",
		},
		{
			name:       "PROVEN triedu valuable_find nikdy nenastaví",
			input:      tierIn(domain.SeverityHigh, domain.RootCauseProven),
			wantTier:   Tier1,
			wantResult: ResultEmitted,
			wantClass:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Decide(tc.input)
			if got.Tier != tc.wantTier {
				t.Fatalf("Tier = %q, chcem %q (decision=%+v)", got.Tier, tc.wantTier, got)
			}
			if got.Result != tc.wantResult {
				t.Fatalf("Result = %q, chcem %q (decision=%+v)", got.Result, tc.wantResult, got)
			}
			if got.Class != tc.wantClass {
				t.Fatalf("Class = %q, chcem %q (decision=%+v)", got.Class, tc.wantClass, got)
			}
		})
	}

	// Gate (klasifikácia ∘ anti-fatigue) triedu nesmie stratiť pri emit.
	gated := Gate(tierIn(domain.SeverityHigh, domain.RootCauseUnproven))
	if gated.Result != ResultEmitted || gated.Class != ClassValuableFind {
		t.Fatalf("Gate zahodil triedu cenného nálezu: %+v", gated)
	}
}

// TestBuildContentValuableFind — C11: obsah „cenného nálezu" nesie
// predmet s labelom CENNÝ NÁLEZ (nie TIER 2), explicitnú vetu o hlbšom
// prieskume a per-survivor riadky s citáciami. Prázdny zoznam survivorov sa
// hlási úprimnou degradáciou, nikdy prázdnym riadkom; bežné notifikácie Notes
// nemajú (zero-diff starých obsahov).
func TestBuildContentValuableFind(t *testing.T) {
	t.Parallel()

	dec := TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassValuableFind}
	in := contentFor(domain.SeverityMedium, domain.RootCauseUnproven, func(in *TierInput) {
		in.Ctx.UnprovenSurvivors = []domain.Survivor{
			{ID: "hyp-2", EvidenceIDs: []string{"e-2", "e-1"}},
			{ID: "hyp-1", EvidenceIDs: []string{"e-3"}},
			{ID: "hyp-3"},
		}
	})
	c := BuildContent(dec, in)
	if c == nil {
		t.Fatal("emitted cenný nález musí mať obsah")
	}
	if !strings.Contains(c.Subject, ContentValuableFindLabel) {
		t.Fatalf("predmet musí niesť label %q: %q", ContentValuableFindLabel, c.Subject)
	}
	if strings.Contains(c.Subject, "TIER 2") {
		t.Fatalf("predmet cenného nálezu nesmie tvrdiť bežný tier: %q", c.Subject)
	}
	if len(c.Notes) != 4 {
		t.Fatalf("Notes = %d riadkov, chcem 4 (%+v)", len(c.Notes), c.Notes)
	}
	// Verbatim veta #208 S-R2 — test ju cituje doslovne, nielen cez konštantu.
	const wantNote = "needs a deeper investigation that gnothective cannot perform"
	if c.Notes[0] != wantNote {
		t.Fatalf("Notes[0] = %q, chcem %q", c.Notes[0], wantNote)
	}
	if c.Notes[0] != ContentValuableFindNote {
		t.Fatalf("konštanta ContentValuableFindNote sa rozsypala: %q", ContentValuableFindNote)
	}
	// Poradie aj citácie sú z vstupu (adapter triedi); core ich neprehadzuje.
	// Od #359 nesie každé evidence ID vlastný prefix `evidence ` (aby mohlo
	// niesť vlastný GUI odkaz) — bez base URL ostáva holý tvar.
	if c.Notes[1] != "survivor hyp-2: evidence e-2, evidence e-1" {
		t.Fatalf("Notes[1] = %q", c.Notes[1])
	}
	if c.Notes[2] != "survivor hyp-1: evidence e-3" {
		t.Fatalf("Notes[2] = %q", c.Notes[2])
	}
	if c.Notes[3] != "survivor hyp-3: no citations" {
		t.Fatalf("Notes[3] = %q (survivor bez citácií musí byť priznaný)", c.Notes[3])
	}

	// Determinizmus: ten istý vstup = identické Notes.
	if again := BuildContent(dec, in); !slices.Equal(c.Notes, again.Notes) {
		t.Fatalf("Notes nie sú deterministické: %+v vs %+v", c.Notes, again.Notes)
	}

	// Bez survivorov = úprimná degradácia (starý/nevalidný report).
	empty := BuildContent(dec, contentFor(domain.SeverityMedium, domain.RootCauseUnproven, nil))
	if len(empty.Notes) != 2 || empty.Notes[0] != ContentValuableFindNote ||
		empty.Notes[1] != ContentValuableFindNoSurvivors {
		t.Fatalf("bez survivorov musí byť veta + degradácia, got %+v", empty.Notes)
	}

	// Bežná notifikácia Notes nemá — skladba starých obsahov sa nemení.
	plain := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted},
		contentFor(domain.SeverityHigh, domain.RootCauseProven, nil))
	if len(plain.Notes) != 0 {
		t.Fatalf("bežná notifikácia nesmie mať Notes: %+v", plain.Notes)
	}
}

// --- review finding (#248): telo notifikácie s vetou nálezu, citáciami, obmedzeniami --

// er64ReportJSON — tvary polí materializovaného report.json prevzaté z reálneho
// korpusu (tools/claim-audit/golden/corpus): root_cause nesie status/statement/
// confidence/evidence_ids, claims nesú text/evidence_ids/quoted_evidence,
// proposed_solution kroky, data_coverage ratio + sources. Test drží TVAR
// korpusu (nie fragment), aby parser neprešiel len na vymyslenom modeli.
const er64ReportJSON = `{
  "claims": [
    {"text": "Registry contains an entry named unresolvable",
     "evidence_ids": ["01a16116-04b4-7747-a34e-e81aa284b6c6"],
     "quoted_evidence": ["mistral-small-3.2-24b-instruct-unresolvable | id=4455"]},
    {"text": "Gateway reports 10 unhealthy hosted_vllm models",
     "evidence_ids": ["01a16116-1111-2222-3333-444455556666"],
     "quoted_evidence": ["10 unhealthy models"]}
  ],
  "root_cause": {"status": "PROVEN",
    "statement": "Anchor model cannot be resolved by the LiteLLM gateway, so every injection run ends in ANOMALIES_FOUND.",
    "confidence": 0.72,
    "evidence_ids": ["01a16115-948d-7604-8ee0-1a2cf314daeb"]},
  "data_coverage": {"ratio": 0.5,
    "sources": [{"tool": "loki_query", "status": "ok"}]},
  "proposed_solution": {"risk": "low",
    "steps": ["Inspect the registry entry", "Verify the endpoint"],
    "verification_plan": ["Confirm runs complete"]}
}`

// TestBuildContentFindingStatement — review finding AK-1: telo nesie vetu nálezu
// z `root_cause.statement` doslovne a pri UNPROVEN aj marker „nepotvrdené";
// subject sa NEMENÍ (D5).
func TestBuildContentFindingStatement(t *testing.T) {
	t.Parallel()
	const statement = "Anchor model cannot be resolved by the LiteLLM gateway."
	in := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
		in.Statement = "  " + statement + "  "
		in.Confidence = 0.72
	})
	proven := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if proven.Finding != statement {
		t.Fatalf("Finding = %q, chcem vetu nálezu %q", proven.Finding, statement)
	}
	if proven.Unconfirmed {
		t.Fatal("PROVEN report nesmie niesť marker nepotvrdeného nálezu")
	}
	if proven.Confidence != 0.72 {
		t.Fatalf("Confidence = %v, chcem 0.72", proven.Confidence)
	}

	// UNPROVEN = cenný nález: marker v tele (nie v predmete — D5).
	unproven := BuildContent(TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassValuableFind},
		contentFor(domain.SeverityMedium, domain.RootCauseUnproven, func(in *TierInput) {
			in.Statement = statement
		}))
	if !unproven.Unconfirmed {
		t.Fatal("UNPROVEN musí niesť marker nepotvrdeného nálezu")
	}
	if strings.Contains(unproven.Subject, ContentUnconfirmedMarker) {
		t.Fatalf("subject formát sa nesmie meniť (D5): %q", unproven.Subject)
	}

	// Starší report bez statementu: Finding prázdne (telo padá na Fields[0]).
	old := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted},
		contentFor(domain.SeverityHigh, domain.RootCauseProven, nil))
	if old.Finding != "" {
		t.Fatalf("bez statementu musí byť Finding prázdne, got %q", old.Finding)
	}
}

// TestBuildContentClaimsCitationAndUUIDGuard — review finding AK-3: do tela idú max 3
// claimy, každý s doslovnou citáciou z `quoted_evidence[0]`; claim bez citácie
// alebo s holým UUID sa vynechá (citácia sa NIKDY nekrátí).
func TestBuildContentClaimsCitationAndUUIDGuard(t *testing.T) {
	t.Parallel()
	in := contentFor(domain.SeverityHigh, domain.RootCauseProven, func(in *TierInput) {
		in.Claims = []BodyClaim{
			{Text: "claim A", Quote: "quote A"},
			{Text: "claim with bare 4455a34a-38cd-431e-9d57-c597c8d9f3b7", Quote: "quote"},
			{Text: "claim bez citácie", Quote: ""},
			{Text: "claim B", Quote: "  quote B  "},
			{Text: "claim C", Quote: "quote C"},
			{Text: "claim D", Quote: "quote D"},
		}
	})
	c := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted}, in)
	if len(c.WhyBelieve) != ContentClaimLimit {
		t.Fatalf("claimov = %d, chcem %d (hard cap)", len(c.WhyBelieve), ContentClaimLimit)
	}
	wantTexts := []string{"claim A", "claim B", "claim C"}
	wantQuotes := []string{"quote A", "quote B", "quote C"}
	for i := range c.WhyBelieve {
		if c.WhyBelieve[i].Text != wantTexts[i] {
			t.Fatalf("claim[%d].Text = %q, chcem %q", i, c.WhyBelieve[i].Text, wantTexts[i])
		}
		if c.WhyBelieve[i].Quote != wantQuotes[i] {
			t.Fatalf("claim[%d].Quote = %q, chcem doslovnú citáciu %q",
				i, c.WhyBelieve[i].Quote, wantQuotes[i])
		}
		if hasBareUUID(c.WhyBelieve[i].Text) || hasBareUUID(c.WhyBelieve[i].Quote) {
			t.Fatalf("claim[%d] nesie holé UUID — AK-3 to zakazuje", i)
		}
	}
	// Bez claimov sa sekcia nevykreslí (prázdny zoznam, nie nil-panic).
	if empty := BuildContent(TierDecision{Tier: Tier1, Result: ResultEmitted},
		contentFor(domain.SeverityHigh, domain.RootCauseProven, nil)); len(empty.WhyBelieve) != 0 {
		t.Fatalf("bez claimov musí byť zoznam prázdny: %+v", empty.WhyBelieve)
	}
}

// TestBuildContentDataLimitedSources — review finding AK-4/D3: zdroje „čo sme nevideli"
// sa naplnia LEN pri data-limited reporte; pokrytie dát len keď pole existuje.
func TestBuildContentDataLimitedSources(t *testing.T) {
	t.Parallel()
	dec := TierDecision{Tier: Tier1, Result: ResultEmitted}

	limited := BuildContent(dec, contentFor(domain.SeverityHigh, domain.RootCauseUnresolved,
		func(in *TierInput) {
			in.DataLimited = true
			in.DataLimitedSources = []string{"k8s_read", " loki_query ", ""}
			in.DataCoverage = 0.5
			in.HasDataCoverage = true
		}))
	if len(limited.DataLimitedSources) != 2 || limited.DataLimitedSources[0] != "k8s_read" ||
		limited.DataLimitedSources[1] != "loki_query" {
		t.Fatalf("DataLimitedSources = %+v, chcem [k8s_read loki_query]", limited.DataLimitedSources)
	}
	if !limited.HasDataCoverage || limited.DataCoverage != 0.5 {
		t.Fatalf("pokrytie dát sa nenaplnilo: %v / %v", limited.DataCoverage, limited.HasDataCoverage)
	}

	// Nie data-limited: ani zdroje, ani pokrytie (riadok sa nesmie objaviť).
	full := BuildContent(dec, contentFor(domain.SeverityHigh, domain.RootCauseProven,
		func(in *TierInput) {
			in.DataLimited = false
			in.DataLimitedSources = []string{"k8s_read"}
			in.DataCoverage = 1
			in.HasDataCoverage = true
		}))
	if len(full.DataLimitedSources) != 0 || full.HasDataCoverage {
		t.Fatalf("non-data-limited report nesmie niesť riadok „čo sme nevideli“: %+v / %v",
			full.DataLimitedSources, full.HasDataCoverage)
	}
}

// TestReportBodyFromJSON — review finding S1: parser materializovaného reportu vytiahne
// statement, confidence, claimy s citáciou, kroky a pokrytie dát z TVARU
// reálneho korpusu; poškodený artefakt = prázdne polia (nikdy error).
func TestReportBodyFromJSON(t *testing.T) {
	t.Parallel()
	body := ReportBodyFromJSON([]byte(er64ReportJSON))
	if !strings.HasPrefix(body.Statement, "Anchor model cannot be resolved") {
		t.Fatalf("Statement = %q", body.Statement)
	}
	if body.Confidence != 0.72 {
		t.Fatalf("Confidence = %v, chcem 0.72", body.Confidence)
	}
	if len(body.Claims) != 2 {
		t.Fatalf("Claims = %d, chcem 2", len(body.Claims))
	}
	if body.Claims[0].Quote != "mistral-small-3.2-24b-instruct-unresolvable | id=4455" {
		t.Fatalf("Claims[0].Quote = %q (musí byť quoted_evidence[0])", body.Claims[0].Quote)
	}
	if len(body.Steps) != 2 || body.Steps[0] != "Inspect the registry entry" {
		t.Fatalf("Steps = %+v", body.Steps)
	}
	if !body.HasDataCoverage || body.DataCoverageRatio != 0.5 {
		t.Fatalf("pokrytie dát = %v / %v, chcem 0.5/true",
			body.DataCoverageRatio, body.HasDataCoverage)
	}
	// Kroky zostávajú kompatibilné s pôvodným kontraktom (delegácia).
	if got := ReportStepsFromJSON([]byte(er64ReportJSON)); len(got) != 2 {
		t.Fatalf("ReportStepsFromJSON = %+v, chcem 2 kroky", got)
	}

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"prázdne bajty", nil},
		{"malformed JSON", []byte(`{"root_cause":`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ReportBodyFromJSON(tc.raw)
			if got.Statement != "" || got.Confidence != 0 || len(got.Claims) != 0 ||
				len(got.Steps) != 0 || got.HasDataCoverage {
				t.Fatalf("poškodený artefakt musí dať prázdne polia: %+v", got)
			}
		})
	}
}

// TestDataLimitedSourcesFromJSON — review finding S1/AK-4: jsonb dokument
// `data_limited_sources` (tvar `[{"name","provenance"}]` z migrácie 000031) sa
// rozbalí na mená; nečitateľný dokument = nil (riadok sa nevykreslí).
func TestDataLimitedSourcesFromJSON(t *testing.T) {
	t.Parallel()
	raw := []byte(`[{"name":"k8s_read","provenance":"heuristic"},{"name":"loki_query","provenance":"attempt"}]`)
	got := DataLimitedSourcesFromJSON(raw)
	if len(got) != 2 || got[0] != "k8s_read" || got[1] != "loki_query" {
		t.Fatalf("DataLimitedSourcesFromJSON = %+v, chcem [k8s_read loki_query]", got)
	}
	for _, bad := range [][]byte{nil, []byte(`{"name":"k8s_read"}`), []byte(`[`)} {
		if out := DataLimitedSourcesFromJSON(bad); out != nil {
			t.Fatalf("nečitateľný dokument = nil, got %+v", out)
		}
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4: terminálne stavy — failed alert + stalled deferred_retry, D6)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S6: digest agregát — poradie, nil/error sémantika, marker degradovaného quorum, AK-502-6 strážca bez LLM textu)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement remediation-1 D-2: BuildContent testy — 6 polí, multi-service a degradované kvórum markery, strop krokov, UI link join/empty, AK-502-6 strážca bez voľného textu, ReportStepsFromJSON)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (Q8 C11: TestDecideUnprovenValuableFind — UNPROVEN tier2+ClassValuableFind nad digest triggrmi, pod FP/terminálom; TestBuildContentValuableFind — subject CENNÝ NÁLEZ, verbatim veta, survivor citácie, degradácia; free-text strážca rozšírený o Notes)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S1+S2: TestBuildContentFindingStatement — AK-1, TestBuildContentClaimsCitationAndUUIDGuard — AK-3, TestBuildContentDataLimitedSources — AK-4/D3, TestReportBodyFromJSON + TestDataLimitedSourcesFromJSON — parsovanie tvaru korpusu)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3/AK-2: TestTierDecideUnresolvedNoActionPolicy — no-action kroky/prázdne kroky/reálne kroky/zmiešané/PROVEN/case-insensitive; existujúce UNRESOLVED emitted testy doplnené o reálny krok (ak2RealStep); bounded allowlisty ×2 rozšírené o suppressed_no_action)

// TestDecidePotentialCandidate — review finding: POTENTIAL_CANDIDATE ide
// rovnakou precedenciou ako UNPROVEN (pred digest triggrmi) → tier2 s vlastnou
// sémantickou triedou, vlastným subject labelom a vlastným notes riadkom.
func TestDecidePotentialCandidate(t *testing.T) {
	t.Parallel()
	input := tierIn(domain.SeverityLow, domain.RootCausePotentialCandidate)
	decision := Decide(input)
	if decision.Tier != Tier2 || decision.Result != ResultEmitted || decision.Class != ClassPotentialCandidate {
		t.Fatalf("decision=%+v, čakám tier2/emitted/%s", decision, ClassPotentialCandidate)
	}
	if got := subjectTierLabel(decision); got != ContentPotentialCandidateLabel {
		t.Fatalf("subject label=%q, čakám %q", got, ContentPotentialCandidateLabel)
	}
	content := BuildContent(decision, input)
	if content == nil {
		t.Fatal("BuildContent=nil, čakám obsah pre emitted rozhodnutie")
	}
	if len(content.Notes) != 1 || content.Notes[0] != ContentPotentialCandidateNote {
		t.Fatalf("notes=%v, čakám [%q]", content.Notes, ContentPotentialCandidateNote)
	}
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: UILink testy prepísané na investigation id namiesto clusteru + fallback tabuľka; nové testy BuildActionLinks poradie/kind, EvidenceLinks formát, valuableFindNotes `evidence <id>: <url>` a BuildContent plnenie odkazov)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
