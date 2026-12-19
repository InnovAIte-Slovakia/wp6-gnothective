// Lifecycle problem_instance (requirement) — časom riadené prechody
// stavov + staleness penalita + reopen sémantika.
//
// Zdroje pravidiel (viazané, pravidlo 1): §2.4b (stavový
// priestor + auto-resolve + reopen), §2.2 L4 / E3 (staleness
// aditívne -0,2/deň po 72 h, cap -0,6; resolved vylúčený z percentilovej
// populácie), F-206 (staleness komponent L4) + F-210 (median)
// F-211 (mute = operátorské rozhodnutie), §4.1 (staleness
// threshold 72 h), requirement (AK: reopen zachová first_seen +
// recurrence_count).
//
// Stavový priestor (§2.4b)
//
//	active       → stale     72 h bez výskytu            [NextState]
//	stale        → resolved  7 dní bez výskytu (auto)    [NextState]
//	active|stale → muted     acknowledge                 [volajúci, F-211]
//	muted        → active    expirácia ack / re-arm      [volajúci, F-211]
//	stale        → active    recidíva ("prebudenie")     [OnRecurrence]
//	resolved     → active    recidíva (reopen/regresia)  [OnRecurrence]
//
// Vrstvenie (§4.5 api → core → store): balík je core, preto nesmie
// importovať internal/store — rozhodnutie pracuje nad ProblemSnapshot
// (hodnotový pohľad), perzistenciu a mapovanie na riadok robí volajúci.
//
// SEAM (napojenie): periodický sweep loop (tikanie, ktoré volá
// NextState nad kandidátmi) TU NEEXISTUJE — wiring prichádza s requirement S4
// (5-min ticker pattern, graceful shutdown). Store seam na vyhľadanie
// kandidátov je store.ProblemRepository.ListLifecycleSweepCandidates;
// kompozícia (candidates → NextState → UpdateState) je úloha volajúceho.
package triage

import (
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

const (
	// StaleAfter — active → stale po 72 h bez výskytu (§2.4b
	// §4.1 "staleness threshold 72 h bez zmeny").
	StaleAfter = 72 * time.Hour
	// ResolveAfter — stale → resolved po 7 dňoch bez výskytu (default
	// auto-resolve, §2.4b; konfigurovateľnosť cez /api/v1/config/triage
	// je requirement, tu je hodnota viazaná dokumentom).
	ResolveAfter = 7 * 24 * time.Hour
	// StalenessGrace — staleness penalita začína tiecť až po 72 h bez zmeny
	// severity/anchorov (F-206, §2.2 E3).
	StalenessGrace = 72 * time.Hour
	// StalenessPerDay — aditívna velkosť penality za deň (F-206, E3: 0,2/deň).
	StalenessPerDay = 0.2
	// StalenessCap — horná medza penality na normalizovanom score (F-206: cap
	// 0,6). Na score sa aplikuje ako odčítanie (score = ... - w5·penalita).
	StalenessCap = 0.6
)

// NextState — jeden časom riadený prechod (active→stale, stale→resolved) s
// viazaným ResolveAfter oknom (7 dní, §2.4b).
//
// Vracia NÁSLEDUJÚCI stav po jednom kroku, nie konečný stav: inštancia
// neaktívna 10 dní skončí po prvom volaní v stale a až po ďalšom volaní
// (nabudúce tikanie sweepu) v resolved. Dôsledok: funkcia je čistá a
// single-step = dokázateľná na hraniciach; dokument (§2.4b)
// definuje obe hrany zvlášť a sweep beží periodicky, takže chain
// active→stale→resolved dosiahne konečný stav neskôr o jedno tikanie.
//
// Konfigurovateľná hrana je stale → resolved: NextState deleguje na čistú
// NextStateWithin s ResolveAfter, wiring (CR-135-1) podá
// GNOT_TRIAGE_RESOLVE_AFTER. active → stale ostáva viazané na StaleAfter
// (72 h) — táto hrana sa nekonzumuje z configu.
//
// Hranica je INKLUZÍVNA (zahrňujúca): idle presne 72 h už je "72 h bez
// výskytu" → stale; presne 7 dní už je "7 dní bez výskytu" → resolved.
// Store sweep kandidáti (ListLifecycleSweepCandidates) používajú tú istú
// inkluzivitu (last_seen <= now-72h), aby sa hranice nerozchádzali.
//
// Stav muted sa časom NEMENÍ: utíšenie je vedomé rozhodnutie operátora
// (F-211), jeho ukončenie je expirácia ack / re-arm (rozhoduje volajúci).
// resolved je terminálny — jediná exit cesta je recidíva (OnRecurrence).
// Neznámy/nekonzistentný stav vracia bez zmeny (defenzíva: radšej nič
// neprepísať, než generovať stav z nuly).
func NextState(state domain.ProblemState, lastSeen, now time.Time) domain.ProblemState {
	return NextStateWithin(state, lastSeen, now, ResolveAfter)
}

// NextStateWithin — ako NextState, ale stale → resolved okno je explicitný
// vstup (resolveAfter), nie viazaná konštanta. SEAM pre konfigurovateľnosť
// (CR-135-1, GNOT_TRIAGE_RESOLVE_AFTER): wiring podá
// config.TriageResolveAfter, funkcia je čistá (globálku nemutujúca) — rovnaký
// vzor ako ShouldMergeWithin v correlation.go:239-261. active → stale ostáva
// viazané na StaleAfter (§2.4b: 72 h), táto hrana parameter nemá.
// Inkluzivita hranice a muted/terminalita/defenzíva = identická s NextState.
func NextStateWithin(state domain.ProblemState, lastSeen, now time.Time, resolveAfter time.Duration) domain.ProblemState {
	idle := now.Sub(lastSeen)
	switch state {
	case domain.ProblemActive:
		if idle >= StaleAfter {
			return domain.ProblemStale
		}
		return domain.ProblemActive
	case domain.ProblemStale:
		if idle >= resolveAfter {
			return domain.ProblemResolved
		}
		return domain.ProblemStale
	default:
		return state
	}
}

// StalenessPenalty — veľkosť staleness penality (kladné číslo 0..0,6) pre L4
// score. F-206 / §2.2 E3: po 72 h bez zmeny severity/anchorov
// -0,2/deň aditívne, cap -0,6. Vracia magnitúdu, znamienko má volajúci:
// score = w1·s + w2·n + w3·i + w4·t - w5·StalenessPenalty(...).
//
// ZDIEĽANÁ funkcia — spotrebuje ju requirement (lifecycle) aj requirement S3 (L4 score
// plán S2/S3); kotvou je stĺpec last_change (migrácia 000019).
//
// days_beyond = max(0, (now - lastChange - 72 h) / 24 h) — lineárne,
// bez zaoblenia (aditívne podľa F-206, nie schodové). Vzdialenosť v budúcnosti
// (hodinový skew / budúci čas) je 0, nie záporná penalita.
func StalenessPenalty(lastChange, now time.Time) float64 {
	beyond := now.Sub(lastChange) - StalenessGrace
	if beyond <= 0 {
		return 0
	}
	days := beyond.Hours() / 24.0
	p := StalenessPerDay * days
	if p > StalenessCap {
		return StalenessCap
	}
	return p
}

// ProblemSnapshot — minimálny pohľad na perzistentný problém, nad ktorým
// lifecycle rozhoduje. Existuje preto, lebo core nesmie importovať store
// (§4.5): volajúci namapuje store.ProblemInstance → sem a výsledok
// späť na mutabilné stĺpce (last_seen, last_change, recurrence_count, state).
//
// FirstSeen a LastChange sú tu READ-ONLY vstupy: FirstSeen je identita
// histórie (reopen ju nemení, AK), LastChange je kotva staleness (mení ju len
// parameter changed).
type ProblemSnapshot struct {
	State      domain.ProblemState
	FirstSeen  time.Time
	LastSeen   time.Time
	LastChange time.Time
	Recurrence int
}

// OnRecurrence — recidíva problému (nový výskyt tej istej fingerprint identity, E-02)
// → stav, ktorý treba perzistovať. Reopen sémantika §2.4b
//
//   - State: resolved → active (regresia, "resolved-until-regression" —
//     Sentry pattern) a stale → active ("prebudenie"). active ostáva active.
//     muted OSTÁVA muted — utíšenie je rozhodnutie operátora (F-211), nie
//     chyba; recidíva utíšeného problému je perzistentná len ako história
//     (posun last_seen/recurrence), nie ako reopen. Ukončenie mute robí
//     volajúci (expirácia ack / re-arm pri novej signatúre, §2.4b).
//   - FirstSeen ZACHOVANÝ (AK requirement: "reopen zachová first_seen").
//   - Recurrence INCREMENTED, nikdy nie reset (druhá časť tej istej AK).
//   - LastSeen = now (nový výskyt).
//   - LastChange = now len ak changed=true — inak by každá recidíva
//     rekapitulovala staleness a F-206 penalita by nikdy nenabehla
//     (rekurentný problém s gapmi je "bez zmeny", §2.2).
//
// changed rozhoduje VOLAJÚCI (on drží aktuálny nález): true = zmena severity
// alebo anchorov oproti perzistentnému stavu (F-208 eskalácia / F-210 median /
// nové entity).. Na otázku "čo je zmena" sa tu nedohaduje — je to
// input, nie lifecycle rozhodnutie.
//
// Funkcia nemení vstup (hodnotová semantika) — testovateľné bez DB.
func OnRecurrence(p ProblemSnapshot, changed bool, now time.Time) ProblemSnapshot {
	out := p
	out.Recurrence = p.Recurrence + 1
	out.LastSeen = now
	if changed {
		out.LastChange = now
	}
	if p.State == domain.ProblemMuted {
		return out
	}
	out.State = domain.ProblemActive
	return out
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: NextStateWithin(state,lastSeen,now,resolveAfter) — parameterizované stale→resolved okno pre GNOT_TRIAGE_RESOLVE_AFTER; NextState deleguje s ResolveAfter; active→stale ostáva viazané na StaleAfter)
// Generated/modified by AI Kilo, used model litellm/glm-5.3
