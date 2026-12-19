// Package triage — deterministická L1–L5 pipeline (bez LLM).
package triage

import (
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Anti-redundancia brána (requirement F-208).
//
// Účel: pred vytvorením novej investigácie pre cluster rozhodnúť, či už
// beží ekvivalentná práca (potlačiť duplicitu), alebo či nastala eskalácia
// oprávňujúca novú investigáciu. Rozhodnutie je ČISTÁ funkcia nad vstupy:
//
//   - now  — injected clock (volajúci dodá aktuálny čas, žiadny wall clock),
//   - cur  — CurrentSeverityState (čerstvé severitné pozorovania clustra),
//   - hist — []InvestigationRef (posledné investigácie clustra, z
//     investigate-side ListByCluster — prenesený údaj, nie import balíka).
//
// Balík je core, preto NEimportuje internal/core/investigate ani store
// (§4.5): InvestigationRef je lokálny hodnotový typ s uuid/time
// poľami a Decision je hodnota, nie chyba balíka. HTTP mapovanie
// (429 + Retry-After + link-to-running) je deferované na requirement M5 (explicit)
// a NEobjavuje sa tu žiadna api/ ani http kód.
//
// Väzba medzi oknami (F-208 + §2.3): jediné potláčacie okno
// je 12 h od poslednej aktivity/ukončenia investigácie. „<12 h" je ostrá
// hranica (exkluzívna); „≥12 h" už otvára novú investigáciu.

// window12h — jediné anti-redundančné okno F-208: 12 h od poslednej aktivity
// (bežiaca investigácia) alebo od ukončenia (terminálna investigácia).
const window12h = 12 * time.Hour

// medianDeltaThreshold — minimálny nárast mediany pre eskaláciu (a): +≥1
// trieda severity voči 24 h oknu (caller precomputes Median24hDelta).
const medianDeltaThreshold = 1

// classDistanceEscalation — minimálna vzdialenosť tried pre eskaláciu (b):
// aktuálna inštancia je ≥ +2 triedy oproti uloženej severity_median.
const classDistanceEscalation = 2

// Severity — usporiadaná množina tried (low < medium < high < critical),
// vzdialenosť = rozdiel doména.Severity.Weight() (critical=4 … low=1).
// Používa sa EXISTUJÚCA doména, nie paralelný enum (F-208 triedy).

// CurrentSeverityState — čerstvé severitné pozorovania bežiaceho výskytu,
// ktoré caller vopred vypočítal/agregoval (store ani median z DB
// neimportuje priamo — drží ich volajúci). Prázdny doména.Severity
// („") = neznáma hodnota (NULL v DB, ešte neboli nálezy).
type CurrentSeverityState struct {
	// InstanceSeverity — severita aktuálne prichádzajúcej inštancie/výskytu.
	InstanceSeverity domain.Severity
	// SeverityMedian — uložená (známa) severita_median clustra, voči ktorej
	// sa meria eskalácia (b). „" = zatiaľ žiadna uložená mediána.
	SeverityMedian domain.Severity
	// Median24hDelta — eskalácia (a): o koľko tried je aktuálna 24 h mediána
	// vyššie oproti snapshotu mediány z czasu vytvorenia investigácie
	// (decision record). Caller precomputes; >= medianDeltaThreshold
	// znamená eskaláciu (a) bez ohľadu na (b).
	Median24hDelta int
	// TopSeverity1h — maximálna severita pozorovaná za poslednú 1 h.
	TopSeverity1h domain.Severity
	// HasObsLast1h — či existuje aspoň jedno pozorovanie v poslednej 1 h
	// (bez toho sa „top za 1 h" nedá uplatniť).
	HasObsLast1h bool
}

// InvestigationState — stav investigácie (zrkadlo stavového priestoru
// requirement: F-301). Uvedené ako reťazec, nie enum
// aby InvestigationRef neimportoval internal/core/investigate.
type InvestigationState string

const (
	InvestigationNew           InvestigationState = "new"
	InvestigationQueued        InvestigationState = "queued"
	InvestigationInvestigating InvestigationState = "investigating"
	InvestigationVerifying     InvestigationState = "verifying"
	InvestigationReported      InvestigationState = "reported"
	InvestigationClosed        InvestigationState = "closed"
	InvestigationStalled       InvestigationState = "stalled"
	InvestigationFailed        InvestigationState = "failed"
	InvestigationCanceled      InvestigationState = "canceled"
)

// Terminálne stavy pre anti-redundanciu: {reported, failed, canceled}
// (+ M3 plán) ROZŠÍRENÉ o „closed" ako post-terminálny
// housekeeping prechod (frozen: 000005:5 SQL komentár tvrdiaci, že terminal
// zahŕňa stalled je CHYBA — Nepokračovať; stall je ne-terminálny, retryable).
// Všetky ostatné stavy (new, queued, investigating, verifying, stalled)
// sú ne-terminálne = práca stále beží.

// InvestigationRef — odkaz na jednu investigáciu clustra (údaj, nie balík).
type InvestigationRef struct {
	// ID — identifikátor investigácie (uuid; pre link-to-running).
	ID string
	// State — aktuálny stav investigácie.
	State InvestigationState
	// StartedAt — kedy investigácia začala (created/queued→investigating).
	StartedAt time.Time
	// LastActivity — čas posledného investigation_event (posledná aktivita).
	LastActivity time.Time
	// FinishedAt — kedy dosiahla terminálny stav (reported|failed|canceled|
	// closed); pre ne-terminálne je nulový (zero).
	FinishedAt time.Time
}

// IsNonTerminal — true pre stavy, v ktorých ešte práca beží (novú
// investigáciu Netreba vytvárať: existuje ekvivalent). „new" je ne-terminálny
// (prechod new→queued, frozen stavový priestor) — inštancia už existuje a
// dvojité vytvorenie v rámci toho isté ticku by založilo duplicitu.
func (r InvestigationRef) IsNonTerminal() bool {
	switch r.State {
	case InvestigationNew, InvestigationQueued, InvestigationInvestigating,
		InvestigationVerifying, InvestigationStalled:
		return true
	default:
		return false // reported, closed, failed, canceled (+ neznámy: defenzíva = terminálny pohľad)
	}
}

// retryAfterFor — zostatok 12 h okna od poslednej aktivity (F-208 „inv <12 h").
// RetryAfter = window12h − (now − posledná aktivita). Kotva = neskorší z
// {LastActivity, StartedAt}; ak chýbajú obe, defenzívne window12h (nevieme
// dokázať elapsed → neponúkame falošne krátke čakanie). Záporný/≥okno
// výsledok je 0 (okno už vypršalo → môžeme okamžite skúsiť znova).
func retryAfterFor(now time.Time, ref InvestigationRef) time.Duration {
	anchor := ref.LastActivity
	if ref.StartedAt.After(anchor) {
		anchor = ref.StartedAt
	}
	if anchor.IsZero() {
		return window12h
	}
	remaining := window12h - now.Sub(anchor)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

// escalated — eskalácia podľa F-208: (a) OR (b).
func escalated(cur CurrentSeverityState) bool {
	// (a) mediána +≥1 trieda voči 24 h snapshotu (caller precomputes).
	if cur.Median24hDelta >= medianDeltaThreshold {
		return true
	}
	return escalatedB(cur)
}

// escalatedB — (b) recent-window eskalácia, dve nezávislé ramená:
//   - rameno 1: aktuálna inštancia je ≥ +2 triedy oproti uloženej mediáne
//     (vyžaduje známu mediánu aj inštanciu; „" = nedefinované, radšej 0),
//   - rameno 2: top severita za poslednú 1 h = critical ZATIAĽ ČO známá
//     mediána je nižšia ako critical (nezávisí od presnej vzdialenosti tried).
func escalatedB(cur CurrentSeverityState) bool {
	median := cur.SeverityMedian
	if median != "" && cur.InstanceSeverity != "" {
		if cur.InstanceSeverity.Weight()-median.Weight() >= classDistanceEscalation {
			return true
		}
	}
	if cur.HasObsLast1h && cur.TopSeverity1h == domain.SeverityCritical &&
		median != "" && median.Weight() < domain.SeverityCritical.Weight() {
		return true
	}
	return false
}

// AntiRedundancyGate — hlavná rozhodovacia funkcia F-208. Poradie (najvyššia
// priorita prvá):
//
//  1. Aspoň jedna ne-terminálna investigácia v hist → InProgress (s typed
//     chybou ErrInvestigationInProgress = nosič 429 + Retry-After +
//     link-to-running). RetryAfter = zostatok 12 h okna od poslednej aktivity.
//  2. Posledná terminálna investigácia ukončená <12 h späť a BEZ eskalácie →
//     Suppress (len aktualizácia recidívy; funnel už aktualizuje inštancie).
//  3. Posledná terminálna investigácia ukončená <12 h späť a S eskaláciou →
//     AllowNew.
//  4. Žiadna nedávna investigácia (hist prázdne, alebo posledná ukončená
//     ≥12 h späť) → AllowNew.
//
// Hranica 12 h je INKLUZÍVNA pre AllowNew: presne 12 h už otvára novú
// investigáciu (elapsed >= window12h → AllowNew).
func AntiRedundancyGate(now time.Time, cur CurrentSeverityState, hist []InvestigationRef) Decision {
	// 1. ne-terminálna investigácia beží → InProgress (najsilnejšia podmienka).
	if ref, remaining, found := longestRunningRetryAfter(now, hist); found {
		return Decision{
			Kind: InProgress,
			Err:  newInProgressError(ref.ID, remaining),
		}
	}

	// 2+3 vs 4 podľa najneskoršej terminálnej investigácie (podľa FinishedAt).
	lastTerminal := latestFinished(hist)
	if lastTerminal == nil {
		// 4: žiadna terminálna investigácia so známym časom ukončenia.
		return Decision{Kind: AllowNew}
	}
	if now.Sub(lastTerminal.FinishedAt) >= window12h {
		// 4: posledná investigácia ukončená ≥12 h späť.
		return Decision{Kind: AllowNew}
	}
	// Posledná terminálna ukončená <12 h späť: (3) eskalácia → AllowNew,
	// inak (2) potlačenie recidívy.
	if escalated(cur) {
		return Decision{Kind: AllowNew}
	}
	return Decision{Kind: Suppress}
}

// longestRunningRetryAfter — krok 1 brány: nájde ne-terminálnu investigáciu s
// NAJVÄČŠÍM zostatkom 12 h okna (defenzívne: čaká sa, kým vyprší okno
// najčerstvejšej bežiacej investigácie — potom sú už všetky >12 h a otvorenie
// novej je bezpečné). Vráti referenciu, zostatok a found=false ak hist
// neobsahuje žiadnu ne-terminálnu investigáciu.
func longestRunningRetryAfter(now time.Time, hist []InvestigationRef) (bestRef InvestigationRef, bestRemaining time.Duration, found bool) {
	for _, ref := range hist {
		if !ref.IsNonTerminal() {
			continue
		}
		r := retryAfterFor(now, ref)
		if !found || r > bestRemaining {
			bestRemaining = r
			bestRef = ref
			found = true
		}
	}
	return bestRef, bestRemaining, found
}

// latestFinished — krok 2+3 vs 4 brány: najneskoršia terminálna investigácia
// (podľa FinishedAt); nil ak žiadna nemá známy čas ukončenia. Vracia kópiu
// prvku (nie pointer do hist) — volajúci s ňou len číta.
func latestFinished(hist []InvestigationRef) *InvestigationRef {
	var lastTerminal *InvestigationRef
	for i := range hist {
		if hist[i].FinishedAt.IsZero() {
			continue
		}
		if lastTerminal == nil || hist[i].FinishedAt.After(lastTerminal.FinishedAt) {
			ref := hist[i]
			lastTerminal = &ref
		}
	}
	return lastTerminal
}

// DecisionKind — druh rozhodnutia brány (AllowNew | Suppress | InProgress).
type DecisionKind int

const (
	// AllowNew — vytvor novú investigáciu (žiadna nedávna práca, alebo
	// eskalácia/(b), alebo vypršalo 12 h okno).
	AllowNew DecisionKind = iota
	// Suppress — potlač: recidíva <12 h bez eskalácie, len aktualizácia.
	Suppress
	// InProgress — už beží ekvivalentná investigácia (→ 429-semantika).
	InProgress
)

// Decision — výsledok AntiRedundancyGate. Kombinuje enumKind + nosič typed
// chyby pre InProgress (ErrInvestigationInProgress), takže volajúci získa
// InvestigationID + RetryAfter na zostavenie 429 + Retry-After + link-to-
// running (requirement). Pre AllowNew/Suppress je Kind postačujúci a Err = nil.
type Decision struct {
	Kind DecisionKind
	// Err — nosič ErrInvestigationInProgress, non-nil iba pre Kind==InProgress
	// (nil pre AllowNew/Suppress). Umožňuje errors.As a čitateľné Error().
	Err *ErrInvestigationInProgress
}

// IsAllowNew / IsSuppress / IsInProgress — čitateľné predicate prístupy.
func (d Decision) IsAllowNew() bool   { return d.Kind == AllowNew }
func (d Decision) IsSuppress() bool   { return d.Kind == Suppress }
func (d Decision) IsInProgress() bool { return d.Kind == InProgress }

// InProgressError — typed nosič pre Kind==InProgress, inak nil.
func (d Decision) InProgressError() *ErrInvestigationInProgress {
	if d.Kind == InProgress {
		return d.Err
	}
	return nil
}

// newInProgressError — konštrukcia nosiča (oddelená kvôli testom / DRY).
func newInProgressError(id string, retryAfter time.Duration) *ErrInvestigationInProgress {
	return &ErrInvestigationInProgress{
		InvestigationID: id,
		RetryAfter:      retryAfter,
	}
}

// ErrInvestigationInProgress — typed chyba (nos/ carrier) pre bežiacu
// investigáciu: 429-semantika + Retry-After (kedy skúsiť znova) +
// link-to-running (InvestigationID). HTTP mapovanie je deferované na
// requirement M5; táto štruktúra je čistý údaje/nosič bez api/http závislostí.
type ErrInvestigationInProgress struct {
	// InvestigationID — id bežiacej investigácie (na link v Location hlavičke).
	InvestigationID string
	// RetryAfter — odporúčaný čas (sekundy) do ďalšieho pokusu; 0 = okno už
	// vypršalo, možno skúsiť hneď (stale ne-terminálna investigácia).
	RetryAfter time.Duration
}

// Error — implementácia error interface (reťazec bez fmt importu).
func (e *ErrInvestigationInProgress) Error() string {
	return "investigation in progress: investigationID=" + e.InvestigationID +
		", retry_after=" + e.RetryAfter.String()
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
