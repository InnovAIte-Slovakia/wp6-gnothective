package notify

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Tier engine (F-502 decision record D1/D8) — NEZÁVISLÁ dimenzia
// nad rules enginom: tier NEgate-uje pravidlá (routing rozhoduje Dispatch).
// Balík zostáva import-free voči store/config/telemetry (§4.5
// AK-502-8); všetky externé vstupy idú cez seam rozhrania nižšie, reálne
// adaptéry montuje cmd/gnothective (requirement S5).
//
// Rozhodovacia logika je ČISTÁ: žiadny `time.Now()` (čas sa injektuje —
// TierInput v requirement `Deps.Now` vzore, AK: determinizmus), žiadne I/O.
const (
	// Tier1 — okamžitá notifikácia: fast-path known critical ∨
	// PROVEN + severity ≥ high (F-502:195).
	Tier1 = "tier1"
	// Tier2 — uzavretý verdict, NIE false positive: PROVEN ∨ UNRESOLVED
	// (F-502:196).
	Tier2 = "tier2"
	// TierDigest — denný agregát 06:00 v konfigurovanej zóne (GNOT_TIMEZONE,
	// default UTC —, D2; F-502:197).
	// POZOR: "digest" NIE JE hodnota E-12 kanála (channel enumeration je
	// oddelená dimenzia, U2/ADR D1) — je to len tier klasifikácia.
	TierDigest = "digest"
)

// ClassValuableFind — SÉMANTICKÁ trieda rozhodnutia „cenný nález"
// Q8 C11, #208 S-R2): UNPROVEN verdikt = ≥2 survivors s podloženými citáciami,
// ktorý gnothective nevie rozhodnúť. NIE JE to štvrtá hodnota delivery tieru:
// `gnothective_notify_tier_total{tier}` aj `notification_outbox.tier` CHECK
// (000023) majú bounded množinu tier1|tier2|digest podľa decision record D8 —
// rozšírenie by bolo ADR zmena (mimo #204). Doprava preto ostáva tier2 (verdict
// vyžadujúci človeka, nie denný digest), kým trieda nesie význam „nie success,
// nie fail" pre obsah, subject aj #208 seam.
const ClassValuableFind = "valuable_find"

// ClassPotentialCandidate — review finding: sémantická trieda rozhodnutia
// „rozpoznaný kandidát" (práve jeden SUPPORT držiteľ + aspoň jeden nevyvrátený
// rival). Rovnaká kultúra ako ClassValuableFind: NIE JE to štvrtá hodnota
// delivery tieru (decision record D8 bounded tier1|tier2|digest) — doprava ostáva
// tier2 (verdict vyžadujúci človeka), trieda nesie význam pre obsah, subject a
// #208 seam.
const ClassPotentialCandidate = "potential_candidate"

// Result — ohraničený výsledok tier rozhodnutia (decision record D8; metriky
// gnothective_notify_tier_total{result} používajú PRESNE tieto hodnoty —
// bounded labels, žiadne nové hodnoty bez ADR zmeny).
const (
	// ResultEmitted — rozhodnutie sa má odoslať (S2 klasifikácia vracia toto
	// pre každú úspešne zatriedenú kopu; cooldown/once-per-verdict gate je S3).
	ResultEmitted = "emitted"
	// ResultSuppressedCooldown — Tier 1 cooldown 1 h/cluster (S3; F-502:195).
	ResultSuppressedCooldown = "suppressed_cooldown"
	// ResultSuppressedOncePerVerdict — Tier 2 raz per verdict (S3; F-502:196).
	ResultSuppressedOncePerVerdict = "suppressed_once_per_verdict"
	// ResultDeferredRetry — terminálny stav `stalled` s naplánovaným retryom
	// (S4; ADR D6) — rozhodnutie existuje (NIE tichý skip), ale neposiela sa.
	ResultDeferredRetry = "deferred_retry"
	// ResultSkippedNoDecision — nemalo by nastať: klasifikátor pre tento vstup
	// nemá definované pravidlo. Existuje preto, aby sa žiadny vstup nemohol
	// „ticho vynechať" (Fáza 5 zákaz tichého skipu, AK-502-4).
	ResultSkippedNoDecision = "skipped_no_decision"
	// ResultSuppressedDigest — duplicitný digest v tento kalendárny deň
	// (S3; ADR rev. D11). Zámerne ODLIŠNÁ od skipped_no_decision: tu
	// rozhodnutie existuje (digest kopa), len sa v tento deň už poslal —
	// inštrumentácia nesmie zlievať „už poslané" s „engine nemá pravidlo".
	ResultSuppressedDigest = "suppressed_digest"
	// ResultSuppressedNoAction — UNRESOLVED verdikt, ktorého navrhované
	// riešenie neobsahuje ŽIADNU akciu (review finding AK-2 D2
	// no-action heuristika). Zámerne ODLIŠNÁ od suppressed_once_per_verdict
	// aj suppressed_digest: kopa sa nepotláča pre históriu ani pre deň, ale
	// preto, že nemá čo robiť — inštrumentácia musí vidieť práve tento
	// dôvod (11/21 tier2 UNRESOLVED v audite bolo bez akcie). Doprava sa
	// NEMENÍ (tier ostáva Tier2), mení sa len Result — preto je to
	// rozšírenie bounded slovníka, nie nový tier (tier CHECK 000023 ostáva
	// tier1|tier2|digest).
	ResultSuppressedNoAction = "suppressed_no_action"
)

// SuppressReasonNoAction — dôvod potlačenia ResultSuppressedNoAction
// (diagnostika/log; review finding AK-2). ODLIŠITEĽNÝ od všetkých
// ostatných SuppressReason textov — podľa neho sa potlačenie bez akcie
// rozpozná v logu aj bez metriky.
const SuppressReasonNoAction = "unresolved without action — steps contain no action (ER-64 AK-2)"

// TerminalState* — terminálne stavy investigated behu, ktoré tier engine
// rozlišuje (ADR D6; requirement AK-501-4 — requirement routoval len `closed`
// terminálne stavy sú deferred do requirement).
//
// POZOR na mapovanie: tieto konštanty sú LOKÁLNE reťazcové kópie hodnôt
// investigate.StateStalled / investigate.StateFailed (state.go:36-37).
// Notify NESMIE importovať investigate (import-free voči core siblingom
// s I/O hranicou, §4.5, AK-502-8), preto sa hodnoty duplikujú —
// zmena reťazca v investigate.state.go vyžaduje zmenu AJ tu (mismatch by
// ticho vyradil terminálnu vetvu z Decide). Hodnoty sú zároveň kanonické
// lowercase reťazce z DB CHECK 000005:23.
const (
	// TerminalStateStalled — transientný stav s naplánovaným retryom: žiadne
	// odoslanie, ale deterministické rozhodnutie deferred_retry.
	TerminalStateStalled = "stalled"
	// TerminalStateFailed — terminálny stav po vyčerpaní retry politiky:
	// alert (nie digest).
	TerminalStateFailed = "failed"
)

// RatingConfirmed — E-08 hodnota ratingu potvrdzujúca verdict (migration
// 000009: rating IN ('confirmed','incorrect','partial')). Tier engine ju
// pozná kvôli FP klasifikácii (rating=incorrect = potvrdený FP, F-502:196).
const RatingConfirmed = "confirmed"

// RatingIncorrect — E-08 rating potvrdzujúci FALSE POSITIVE (F-502:196;
// mapovanie na TierInput.FPConfirmed robí cmd adaptér nad FeedbackReader).
const RatingIncorrect = "incorrect"

// RatingPartial — E-08 rating čiastočnej zhody; pre FP klasifikáciu v1
// znamená NEpotvrdený FP (potvrdený je len `incorrect`).
const RatingPartial = "partial"

// TierState — perzistovaný stav tier enginu pre jednu kopu (ADR D2: tabuľka
// notification_tier_state; globálny digest riadok má cluster_id = "").
// LastSeverityMedian drží baseline eskalácie override (ADR D3): porovnáva sa
// voči AKTUÁLNEMU medianu z E-02, ktorý dodáva cmd adaptér do
// domain.NotificationContext.SeverityMedian.
type TierState struct {
	// LastSentAt — čas posledného tier-1 odoslania; zero = žiadna história.
	LastSentAt time.Time
	// LastVerdict — verdict posledného zatriedeného rozhodnutia (raz per
	// verdict gate, S3).
	LastVerdict string
	// LastSeverityMedian — uložená baseline pre eskaláciu override (D3).
	LastSeverityMedian string
	// LastDigestDay — kalendárny deň posledného digest rozhodnutia vo formáte
	// YYYY-MM-DD (S3; ADR rev. D10). Porovnáva sa voči TierInput.TodayKey;
	// core NEPREKLADÁ časovú zónu (žiadny time.LoadLocation, žiadne tzdata).
	LastDigestDay string
	// LastStallReason — dôvod posledného terminálneho stavu (D6).
	LastStallReason string
}

// TierInput — vstup rozhodnutia. Všetko sú deterministické polia; čas
// a história sem dolieha cez volajúceho (cmd wiring), nie z vnútra balíka.
type TierInput struct {
	// Ctx — agregovaný kontext kopy (F-501; nesie MaxSeverity,
	// RootCauseStatus, RecurrenceCount, QuorumDegraded).
	Ctx domain.NotificationContext
	// State — perzistovaný tier stav klastra (sentinel: cooldown, S3).
	State TierState
	// FPConfirmed — `rating=incorrect` z E-08 feedbacku = potvrdený false
	// positive (F-502:196, GPT S-06) → digest.
	FPConfirmed bool
	// FPCandidate — ELIMINATED_ALL bez korekcie = kandidát FP (ADR D4).
	FPCandidate bool
	// FastPathEnabled — globálny feature flag GNOT_NOTIFY_FASTPATH_TIER1
	// (default OFF; aktivácia requirement M9 — known_pattern knižnica je v1
	// prázdna, takže vetva je v produkcii inertná).
	FastPathEnabled bool
	// KnownCriticalPattern — kopa matchuje známy kritický pattern (E-09).
	// Bez `FastPathEnabled` sa NEUPLATŇUJE (fast-path nesmie byť zapnutý
	// implicitne — AK-502-1).
	KnownCriticalPattern bool
	// Reopened — kopa bola znovu otvorená (reopen) → eskalácia override
	// obchádza cooldown (ADR D3, S3).
	Reopened bool
	// TerminalState — terminálny stav investigated behu ("failed"|"stalled",
	// ADR D6; hodnoty TerminalStateFailed / TerminalStateStalled). Prázdne =
	// neterminálny tok. Klasifikátor na tento vstup NIKDY nesmie vrátiť
	// rozhodnutie bez obsahu (AK-502-4).
	TerminalState string
	// StallReason — dôvod terminálneho stavu (investigate.StallReason, napr.
	// `llm_unavailable`; D6). Pri `failed` sa prenáša do TierDecision.Detail
	// (alert nesie dôvod zlyhania); pri `stalled` ide do Detail diagnosticky.
	// Prázdne = dôvod neznámy (nedokumentované zlyhanie) — povolené, nie je
	// to chyba vstupu.
	StallReason string
	// SeverityMedian — aktuálny bucketed median severity klastra z E-02
	// (D3). Prázdne = neznámy (eskalácia override sa neuplatní).
	SeverityMedian string
	// Now — injektovaný aktuálny čas (requirement `Deps.Now` vzor) pre cooldown
	// okno Tier 1 (S3; ADR rev. D9). Zero hodnota = neznámy čas; cooldown
	// porovnanie s zero `Now` je presné (Now.Sub je negatívne → v okne).
	// Core NIKDY nevolá time.Now() (determinizmus, AK: žiadny čas v logike).
	Now time.Time
	// TodayKey — kalendárny deň v konfigurovanej zóne (GNOT_TIMEZONE, default
	// UTC —) vo formáte YYYY-MM-DD (S3; ADR rev. D10), plní cmd
	// adaptér (preklad zóny NIE JE vecou core).
	// Prázdne = day-check sa NEVYKONÁ → digest sa nepotlačí (dokumentovaná
	// medzera: bez kľúča nemožno rozhodnúť duplicitu; fail-open, nikdy tichý
	// skip — výsledok je emitted).
	TodayKey string
	// ReportSteps — kroky navrhovaného riešenia z MATERIALIZOVANÉHO report
	// artefaktu (F-402 `proposed_solution.steps`; „čo treba
	// urobiť (1–3 jasné kroky)"). Plní cmd adaptér z `report.json` (requirement
	// materializácia) — core NEČÍTA store (AK-502-8). NIE JE to raw LLM
	// text: je to štruktúrované pole materializovaného reportu (AK-502-6);
	// build ho oreže na max 3 kroky. Prázdne = bez krokov (Fields nesie
	// deterministickú poznámku, nikdy prázdne pole).
	ReportSteps []string
	// UILinkBase — základná URL gnothective GUI pre link na detail
	// („link na detail v gnothective UI"), napr.
	// `https://gnothective.example`. Plní cmd z `GNOT_UI_BASE_URL`. Prázdne
	// = známa medzera: content NESMIE vyrobiť absolútnu URL z neznámeho
	// hosta — pole nesie len text „detail in the gnothective GUI" (bez odkazu).
	UILinkBase string
	// InvestigationID — E-04 investigation id TOHTO behu (#359): cieľ
	// priamych odkazov GUI (/investigations/<id> a
	// /investigations/<id>/evidence/<evidence>). Plní cmd wiring z
	// `investigationID` hooku. NIKDY to nie je cluster id — cluster je
	// notifikačná jednotka (Ctx.ClusterID) a link naň patrí inam
	// (/problems/<cluster>, kde GUI kôp presmeruje na prvú členskú
	// inštanciu). Prázdne = odkaz na investigáciu sa nevyrobí (fallback
	// text ako pri prázdnom UILinkBase).
	InvestigationID string
	// Statement — veta nálezu z materializovaného reportu
	// (`root_cause.statement`, review finding AK-1). Je to ŠTRUKTÚROVANÉ pole reportu
	// (envelope ho vyžaduje pre finálne reporty), nie voľný text modelu, takže
	// AK-502-6 ostáva v platnosti. Prázdne = starší report bez statementu →
	// telo použije pôvodný riadok „čo sa deje".
	Statement string
	// Claims — overené claimy pre sekciu „prečo tomu veríme" (review finding AK-3)
	// text + krátka doslovná citácia z `quoted_evidence` (citation gate).
	// Build ho oreže na ContentClaimLimit a zahodí claim bez citácie alebo
	// s holým UUID (AK-3: žiadne UUID v tele).
	Claims []BodyClaim
	// DataLimited — report je data-limited (`report.data_limited`, E-07).
	// Plní cmd z DB stĺpca (report.json pole NEEXISTUJE — overené na korpuse).
	DataLimited bool
	// DataLimitedSources — zdroje, ktoré report nevidel
	// (`report.data_limited_sources`, tvar `[{"name","provenance"}]`); cmd ich
	// rozbalí na mená cez DataLimitedSourcesFromJSON.
	DataLimitedSources []string
	// Confidence — `root_cause.confidence` reportu (review finding, sekcia DÔVERA).
	// 0 = neznáma (sekcia sa nevykreslí).
	Confidence float64
	// DataCoverage — pokrytie dát (`data_coverage.ratio`, D3: len ak pole
	// existuje). Platné len s HasDataCoverage; vykreslí sa len pri
	// data-limited reporte.
	DataCoverage float64
	// HasDataCoverage — report NIESOL `data_coverage` (rozlišuje chýbajúce
	// pole od legitímneho ratio = 0).
	HasDataCoverage bool
}

// BodyClaim — claim pre sekciu „prečo tomu veríme" (review finding AK-3). `Quote` je
// DOSLOVNÁ citácia z `claims[].quoted_evidence[0]` — prechádza len z citation
// gate overených claimov, takže sa do tela nedostane neoverený text hypotézy
// (AK-502-6). `Text` je zhrnutie claimu z reportu.
type BodyClaim struct {
	Text  string
	Quote string
}

// TierDecision — výsledok klasifikácie. `Result` je z ohraničenej množiny
// Result* konštánt (D8); `Tier` z Tier* konštánt. SuppressReason je voľný
// text len pre diagnostiku (log), NIE pre metriku (bounded labels).
type TierDecision struct {
	// Tier — tier1|tier2|digest (prázdne pri skipped_no_decision).
	Tier string
	// Result — emitted|suppressed_cooldown|suppressed_once_per_verdict|
	// deferred_retry|skipped_no_decision|suppressed_digest.
	Result string
	// SuppressReason — dôvod neodoslania (diagnostika; prázdne pri emitted).
	SuppressReason string
	// Detail — doplnkový BOUNDED dôvod rozhodnutia (D6): pri terminálnom
	// `failed` nesie stall_reason (investigate.StallReason hodnota, napr.
	// `llm_unavailable`), pri `stalled` diagnostický dôvod deferral-u.
	// Nikdy nenesie voľný LLM text (frozen spec: žiadny raw LLM text do
	// notifikácie) — hodnota prichádza z ohraničeného stall_reason enumu.
	Detail string
	// Class — sémantická trieda rozhodnutia (C11): prázdne pre
	// bežné tiery, ClassValuableFind pre UNPROVEN „cenný nález". NIE JE to
	// delivery tier (ten ostáva v Tier) — viď komentár ClassValuableFind.
	// Spotrebiteľ: skladba obsahu (subject/notes) a #208 seam v logu.
	Class string
}

// TierStateProvider — čítanie a zápis perzistovaného tier stavu (ADR D2).
// Store adaptér žije v cmd/gnothective; nil provider = enginu chýba história
// → cooldown sa neuplatní (dokumentovaný gap, vzor SentProvider
// dispatcher.go:61-68). Nenájdený stav = zero TierState, nil error.
type TierStateProvider interface {
	// TierStateForCluster — stav tier enginu pre kopu (zero hodnota = žiadna
	// história, nil error).
	TierStateForCluster(ctx context.Context, clusterID string) (TierState, error)
	// MarkTierSent — zapíše stav po ÚSPEŠNEJ enqueue/logging decision
	// (ADR D8: „sent" = rozhodnutie emitted, doručenie je requirement outbox).
	MarkTierSent(ctx context.Context, clusterID string, state TierState) error
	// MarkDigestSent — zapíše kalendárny deň úspešného digest rozhodnutia
	// (S3; ADR rev. D10: `TierState.LastDigestDay` sa plní z `TodayKey`).
	// Digest má globálny riadok (cluster_id = "" — D2), preto je to
	// SAMOSTATNÝ zápis oddelený od MarkTierSent (per-cluster). Nil provider =
	// digest day-check sa neuplatní (dokumentovaná medzera, vzor
	// SentProvider dispatcher.go:61-68).
	MarkDigestSent(ctx context.Context, dayKey string) error
}

// FeedbackReader — READ-ONLY seam nad E-08 investigation_feedback (ADR D4;
// vzor SentProvider). Adaptér v cmd obaľuje store.Repos.Feedback
// (repo_findings.go:301-383) a mapuje InvestigationFeedback na doménový view.
// requirement NIKDY feedback nezapisuje (E-08 writer nie je v rozsahu).
type FeedbackReader interface {
	// ListByInvestigation — feedback riadky jednej investigácie (prázdne =
	// žiadny feedback, nil error).
	ListByInvestigation(ctx context.Context, investigationID string) ([]domain.InvestigationFeedbackView, error)
}

// Decide — deterministické zatriedenie kopy do tieru (F-502:196).
//
// Tabuľka precedencie (poradie je ZÁVÄZNÉ — prvé sedí vyhráva):
//
//  1. TerminalState == "stalled"        → deferred_retry (D6; nie tichý skip)
//  2. TerminalState == "failed"         → tier2 (alert so stall_reason, D6)
//  3. FPConfirmed ∨ FPCandidate         → digest  (F-502:196 — FP vyhráva)
//     3b. RootCauseStatus == UNPROVEN      → tier2 + ClassValuableFind (#204 C11)
//     3c. RootCauseStatus == POTENTIAL_CANDIDATE → tier2 + ClassPotentialCandidate
//     (review finding #265: kandidát + nevyvrátený rival)
//  4. MaxSeverity < high                → digest  (F-502:196)
//  5. RecurrenceCount > 0               → digest  (re-occurrence, F-502:196)
//  6. RootCauseStatus == ELIMINATED_ALL → digest  (F-502:196)
//  7. FastPathEnabled ∧ KnownCriticalPattern → tier1 (AK-502-1; flag off)
//  8. RootCauseStatus == PROVEN ∧ severity ≥ high → tier1 (F-502:195)
//  9. RootCauseStatus == PROVEN ∨ UNRESOLVED → tier2 (F-502:196)
//     9b. RootCauseStatus == UNRESOLVED ∧ kroky bez akcie (D2, review finding AK-2)
//     → suppressed_no_action (#248)
//  10. inak                             → skipped_no_decision (fail-visible)
//
// Terminálne stavy (D6, „stalled/failed po retry politike —
// alert, nie digest") majú ABSOLÚTNU precedenciu pred verediktovými aj
// digest vetvami: `failed` investigácia nemá verdict (RootCauseStatus je
// prázdny), takže bez tejto vetvy by spadla do skipped_no_decision a alarm
// o zlyhaní vyšetrovania by nikdy neodišiel. Mapovanie:
//
//   - `stalled` → ResultDeferredRetry: retry je naplánovaný v investigate,
//     tier engine NEPOSIELA; rozhodnutie existuje (metrika), aby nevznikol
//     tichý skip (AK-502-4). `Detail` nesie stall_reason diagnosticky.
//   - `failed` → Tier2 + ResultEmitted s `Detail` = stall_reason: ide o
//     deterministický ALERT (nie digest) — zlyhaný beh vyžaduje ľudskú
//     pozornosť. Anti-fatigue Gate na túto vetvu aplikuje IBA cooldown
//     (raz-per-verdict NIE — viď Gate).
//
// Zdôvodnenie poradia: FP je klasifikácia notifikačnej vrstvy (GPT S-06) a má
// prednosť pred verdictom aj severitou — potvrdený FP nesmie nikdy vygenerovať
// Tier 1/2 mail. Digest triggre (severity<high, re-occurrence) sú tiež
// v F-502 vymenované ako digest-podmienky, preto idú pred verdict vetvami.
// Fast-path je pred PROVEN+high vetvou: obe vedú do tier1, ale fast-path
// nevyžaduje verdikt (Q-104) — poradie drží čitateľnosť, nie správanie.
//
// Výnimka z digest precedencie (3b, C11): UNPROVEN je nový stav —
// pred #204 nemohol existovať, takže jeho zaradenie PRED digest triggre
// nemení správanie žiadneho starého behu (zero-diff). Dôvod je vecný: „cenný
// nález" je práve preto nález, že ho človek musí vidieť; digest by ho zlial
// do denného súhrnu spolu s bežnými kopami a multi-survivor informácia by
// zanikla. FP (vyššie) ostáva silnejší.
//
// S2 implementuje len klasifikáciu: rozhodnutie s tierom vždy vracia
// ResultEmitted (cooldown / once-per-verdict / digest once-a-day gating je S3).
// Žiadny vstup nemá „tichú" cestu — nezatriedený vstup dostane
// skipped_no_decision (AK-502-4).
func Decide(input TierInput) TierDecision {
	ctx := input.Ctx

	// 1. Terminálne stavy (D6) — rozhodnutie MUSÍ existovať pre oba.
	switch input.TerminalState {
	case TerminalStateStalled:
		// Tier zostáva Tier2 (tvar rozhodnutia z S2 nemenený); odoslanie sa
		// riadne deje cez Result — deferred_retry, nie emitted.
		return TierDecision{
			Tier:           Tier2,
			Result:         ResultDeferredRetry,
			SuppressReason: "stalled — retry scheduled (D6)",
			Detail:         input.StallReason,
		}
	case TerminalStateFailed:
		// Tier-2-štýl alert so stall_reason; žiadny verdict
		// neexistuje, preto sa berie dôvod zlyhania z TerminalState cesty.
		return TierDecision{Tier: Tier2, Result: ResultEmitted, Detail: input.StallReason}
	}

	// 2. False positive (F-502:196, GPT S-06) — najvyššia precedencia.
	if input.FPConfirmed {
		return TierDecision{Tier: TierDigest, Result: ResultEmitted}
	}
	if input.FPCandidate {
		return TierDecision{Tier: TierDigest, Result: ResultEmitted}
	}

	// 3. UNPROVEN / POTENTIAL_CANDIDATE — „cenný nález" (C11
	// #208 S-R2, review finding #265). MUSÍ ísť PRED digest triggre; pravidlo drží
	// helper decideValuableFind (funlen limituje dĺžku Decide).
	if decision, handled := decideValuableFind(input); handled {
		return decision
	}

	// 4. Digest triggre z F-502:196.
	if severityBelowHigh(ctx.MaxSeverity) {
		return TierDecision{Tier: TierDigest, Result: ResultEmitted}
	}
	if ctx.RecurrenceCount > 0 {
		return TierDecision{Tier: TierDigest, Result: ResultEmitted}
	}
	if ctx.RootCauseStatus == domain.RootCauseEliminatedAll {
		return TierDecision{Tier: TierDigest, Result: ResultEmitted}
	}

	// 5. Fast-path (AK-502-1; default off — caller predáva flag z cmd).
	if input.FastPathEnabled && input.KnownCriticalPattern {
		return TierDecision{Tier: Tier1, Result: ResultEmitted}
	}

	// 6. Verdict vetvy (F-502:195-196).
	switch ctx.RootCauseStatus {
	case domain.RootCauseProven:
		if severityAtLeastHigh(ctx.MaxSeverity) {
			return TierDecision{Tier: Tier1, Result: ResultEmitted}
		}
		return TierDecision{Tier: Tier2, Result: ResultEmitted}
	case domain.RootCauseUnresolved:
		// 9b (review finding AK-2): UNRESOLVED bez akcie sa NEposiela —
		// klasifikácia aj potlačenie sedia v jednom helpery, aby Decide
		// neprerástol complexity limit (gocyclo 15; funlen statements 40).
		return decideUnresolved(input)
	}

	// Bez verdiktu a bez iného triggra nemá engine pravidlo — hlási sa to
	// explicitne (nikdy tichý skip).
	return TierDecision{Result: ResultSkippedNoDecision, SuppressReason: "no verdict and no digest trigger"}
}

// decideValuableFind — kroky 3b/3c (C11, #208 S-R2, review finding #265)
// UNPROVEN aj POTENTIAL_CANDIDATE sú „cenný nález" a MUSIA ísť PRED digest
// triggre — multi-survivor verdikt / kandidát s nevyvráteným rivalom si
// vyžaduje človeka a nesmie sa utopiť v dennom agregáte len preto, že kopa má
// medium severity alebo sa opakuje. FP klasifikácia (vyššie v Decide) ostáva
// silnejšia — potvrdený false positive sa nikdy neeskaluje. Doprava tier2
// (verdict vyžadujúci človeka); trieda nesie „nie success, nie fail"
// (ClassValuableFind), resp. „kandidát, nie hotový záver"
// (ClassPotentialCandidate). Druhý návratový flag hovorí, či vetva rozhodla
// (handled); false = Decide pokračuje digest/verdict vetvami.
func decideValuableFind(input TierInput) (TierDecision, bool) {
	switch input.Ctx.RootCauseStatus {
	case domain.RootCauseUnproven:
		return TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassValuableFind}, true
	case domain.RootCausePotentialCandidate:
		return TierDecision{Tier: Tier2, Result: ResultEmitted, Class: ClassPotentialCandidate}, true
	}
	return TierDecision{}, false
}

// noActionStepPhrases — D2 (review finding) bounded slovník „krok, ktorý
// nič nerobí": contains match, case-insensitive (ToLower drží diakritiku
// „nič netreba robiť"). Poradie nemá vplyv na výsledok (používa sa ako OR);
// zoznam je ZÁVÄZNÝ — rozšírenie je zmena frozen spec D2, nie refaktor.
var noActionStepPhrases = []string{
	"no remediation required",
	"no action required",
	"nothing needs to be done",
	"nothing to do",
}

// noActionSteps — D2 (review finding AK-2): kopa nemá čo robiť, keď kroky chýbajú
// alebo KAŽDÝ krok matchuje no-action heuristiku. Jeden reálny krok stačí na
// odoslanie (≥1 akcia = akcieschopná notifikácia).
func noActionSteps(steps []string) bool {
	if len(steps) == 0 {
		return true
	}
	for _, step := range steps {
		if !isNoActionStep(step) {
			return false
		}
	}
	return true
}

// isNoActionStep — jeden krok je „bez akcie", keď case-insensitive obsahuje
// niektorú z fráz D2. Prázdny/whitespace krok frázu neobsahuje → počíta sa
// ako reálny krok (fail-visible: neznámy text NIKDY nepotlačí notifikáciu).
func isNoActionStep(step string) bool {
	low := strings.ToLower(step)
	for _, phrase := range noActionStepPhrases {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	return false
}

// decideUnresolved — verdiktová vetva UNRESOLVED (F-502:196) s review finding AK-2
// send policy: bez akcie = suppressed_no_action (diagnostický dôvod v
// SuppressReason), aspoň jeden reálny krok = tier2 ako doteraz. Žiadny
// digest fallback (frozen spec: potlačenie NIE JE agregácia).
func decideUnresolved(input TierInput) TierDecision {
	if noActionSteps(input.ReportSteps) {
		return TierDecision{
			Tier:           Tier2,
			Result:         ResultSuppressedNoAction,
			SuppressReason: SuppressReasonNoAction,
		}
	}
	return TierDecision{Tier: Tier2, Result: ResultEmitted}
}

// severityAtLeastHigh — severity ≥ high (critical|high). Neznáma/nevalidná
// hodnota sa správa ako „nie ≥ high" (fail-quiet voči digestu, nikdy
// neeskaluje neznáme dáta do Tier 1).
func severityAtLeastHigh(s domain.Severity) bool {
	return s == domain.SeverityCritical || s == domain.SeverityHigh
}

// severityBelowHigh — severity < high (medium|low). Neznáma hodnota NIE JE
// < high: neznámu severity klasifikujeme ako ne-eskalačnú, ale nie ako
// potvrdený digest trigger (fail-visible cez skipped_no_decision).
func severityBelowHigh(s domain.Severity) bool {
	return s == domain.SeverityMedium || s == domain.SeverityLow
}

// Tier1Cooldown — anti-fatigue okno pre Tier 1: 1 h per cluster (F-502:195;
// BP-04, R-20; AK-502-1). V okne sa Tier 1 neposiela, pokiaľ nie je
// splnený eskalácia override (median +≥1 trieda ∨ reopen).
const Tier1Cooldown = time.Hour

// Gate — klasifikácia ∘ anti-fatigue (S3; ADR rev. D12). Zloží čisté
// zatriedenie (`Decide` — NEMENENÉ, zostáva pure a testované samostatne)
// s anti-fatigue vrstvou a vráti farebné `Result` hodnoty.
//
// Anti-fatigue kontroly (PORADIE JE ZÁVÄZNÉ — každá ďalšia len ak predošlá
// prešla):
//
//  1. klasifikácia = Decide(input) — mapping F-502:196 identický so S2;
//  2. Tier 1: cooldown 1 h/cluster. Ak `State.LastSentAt` je nenulový a
//     `Now.Sub(LastSentAt) < Tier1Cooldown`, notifikácia sa potlačí
//     (`suppressed_cooldown`), POKIAĽ nie je splnený override:
//     - eskalácia: `SeverityMedian` ≥ `State.LastSeverityMedian` + 1 trieda
//     (rank critical>high>medium>low; delta ≥ +1 ⇒ override, delta ≤ 0 ⇒
//     žiadny override — de-eskalácia neobchádza cooldown), ALEBO
//     - `Reopened` (D3: reopen je eskalácia override).
//     Override sa prejaví ako `emitted` (NIE samostatná result hodnota —
//     dôvod patrí do SuppressReason/decision poľa, nie do metriky; D7);
//  3. Tier 2: raz per verdict — `State.LastVerdict == Ctx.RootCauseStatus`
//     ∧ ¬`Reopened` ⇒ `suppressed_once_per_verdict` (D13). GUARD (S4/D6):
//     komparátor sa uplatní LEN keď sú OBE strany NEprázdne
//     (`State.LastVerdict != "" ∧ Ctx.RootCauseStatus != ""`) — inak by
//     dve prázdne hodnoty „sedeli" a potlačili by aj `failed` alert
//     (failed nemá verdict, takže LastVerdict by po MarkTierSent ostal
//     prázdny a porovnanie ""=="" by zablokovalo každý ďalší failed alert);
//  4. digest: `TodayKey == State.LastDigestDay` ∧ `TodayKey != ""` ⇒
//     `suppressed_digest` (duplicitný digest v tento kalendárny deň — D11).
//     `TodayKey` prázdne ⇒ day-check sa NEVYKONÁ (dokumentovaná medzera,
//     viď TierInput.TodayKey);
//  5. inak `emitted`.
//
// Terminálny `failed` alert (D6) je Tier 2 BEZ verdictu: preto sa naň
// once-per-verdict NIKDY neuplatní (guard v bode 3) a anti-fatigue ho drží
// IBA cez cooldown. Cooldown pre `failed` je zdieľaný s Tier 1
// (`State.LastSentAt`, okno Tier1Cooldown): opakované zlyhania toho istého
// klastra nesmú zaplaviť schránku, ale po uplynutí okna musí alert prejsť
// (žiadny trvalý tichý stav). Eskalácia override sa na `failed` neuplatňuje
// (`SeverityMedian` nie je pre zlyhaný beh relevantný), preto je vetva
// samostatná a cooldown sa v nej kontroluje priamo.
//
// Gate je deterministický a bez I/O: žiadny `time.Now()`, žiadne čítanie
// providera (stav aj čas sú vstupy — AK: determinizmus).
//
// ZNÁMA STRATA v1 (D13): repetitívny PROVEN na tom istom clusteri BEZ reopen
// sa potlačí (raz-per-verdict) — emit je až po novom verdict /
// eskalácii / reopen. Anti-fatigue špecifikácia („re-notify len
// severity eskalácii/reopen") to pripúšťa; revisit s requirement feedbackom.
func Gate(input TierInput) TierDecision {
	decision := Decide(input)
	switch {
	case decision.Result == ResultDeferredRetry || decision.Result == ResultSkippedNoDecision:
		// Terminálny retry (D6) a fail-visible klasifikácia nie sú notifikácie
		// — anti-fatigue sa ich nesmie dotknúť.
		return decision
	case gateFailedCooldown(input, decision):
		return suppressedFailedCooldown(decision)
	case decision.Tier == Tier1 && tier1CooldownActive(input) && !escalationOverride(input):
		return TierDecision{
			Tier:           Tier1,
			Result:         ResultSuppressedCooldown,
			SuppressReason: "cooldown 1 h/cluster without escalation override",
		}
	case gateOncePerVerdict(input, decision):
		return TierDecision{
			Tier:           Tier2,
			Result:         ResultSuppressedOncePerVerdict,
			SuppressReason: "verdict already notified (once per verdict)",
		}
	case decision.Tier == TierDigest && input.TodayKey != "" && input.State.LastDigestDay == input.TodayKey:
		return TierDecision{
			Tier:           TierDigest,
			Result:         ResultSuppressedDigest,
			SuppressReason: "digest already sent in this calendar day",
		}
	default:
		return decision
	}
}

// gateFailedCooldown — terminálny `failed` alert (D6) v cooldown okne: Tier 2
// bez verdictu (Detail nesie stall_reason), anti-fatigue = LEN cooldown.
func gateFailedCooldown(input TierInput, decision TierDecision) bool {
	return decision.Tier == Tier2 && decision.Detail != "" &&
		decision.Result == ResultEmitted && tier1CooldownActive(input)
}

// suppressedFailedCooldown — potlačený `failed` alert (D6): dôvod aj detail
// ostávajú v rozhodnutí, len Result sa preklopí na cooldown.
func suppressedFailedCooldown(decision TierDecision) TierDecision {
	return TierDecision{
		Tier:           Tier2,
		Result:         ResultSuppressedCooldown,
		SuppressReason: "failed alert v cooldown okne (1 h/cluster, D6)",
		Detail:         decision.Detail,
	}
}

// gateOncePerVerdict — Tier 2 raz per verdict (D13); komparátor sa uplatní LEN
// keď sú OBE strany NEprázdne (S4/D6 guard, inak by "" == "" ticho potlačil
// každý ďalší failed alert).
func gateOncePerVerdict(input TierInput, decision TierDecision) bool {
	return decision.Tier == Tier2 &&
		input.State.LastVerdict != "" && input.Ctx.RootCauseStatus != "" &&
		input.State.LastVerdict == input.Ctx.RootCauseStatus && !input.Reopened
}

// tier1CooldownActive — Tier 1 cooldown okno (1 h/cluster) je aktívne, keď je
// známy čas posledného Tier-1 rozhodnutia a od neho ešte neuplynula hodina.
// Zero `LastSentAt` = žiadna história → cooldown sa neuplatní.
func tier1CooldownActive(input TierInput) bool {
	if input.State.LastSentAt.IsZero() {
		return false
	}
	return input.Now.Sub(input.State.LastSentAt) < Tier1Cooldown
}

// escalationOverride — eskalácia obchádza Tier 1 cooldown (D3): median
// narástol o ≥1 triedu voči baseline NEBO kopa bola znovu otvorená.
// De-eskalácia (delta ≤ 0) override NEDÁVA.
func escalationOverride(input TierInput) bool {
	if input.Reopened {
		return true
	}
	delta := severityRank(input.SeverityMedian) - severityRank(input.State.LastSeverityMedian)
	return delta >= 1
}

// --- Digest agregát (S6; decision record D5) ---------------------
//
// Digest je DRUHÝ vstup tier enginu: kým `Decide`/`Gate` klasifikujú JEDNU
// kopu pri uzavretí verdictu, digest je denný agregát OTVORENÝCH/NEVYRIEŠENÝCH
// kôp („denný súhrn otvorených/nevyriešených problémov (default pre
// severity < high)"). Zdroj agregátu je seam `DigestSource` (rovnaký vzor ako
// SentProvider): core NESMIE importovať store (AK-502-8), reálny dopyt robí
// cmd adaptér; tu žije len deterministická skladba.

// DigestEntry — jeden riadok denného digestu (S6). Polia sú VÝHRADNE
// deterministické (AK-502-6: žiadny raw LLM output v notifikácii): popis je
// zložený zo služieb, severity a počtu recidív — nikdy z textu reportu.
type DigestEntry struct {
	// ClusterID — E-03 kopa (notifikačná jednotka E1); stabilné poradie
	// záznamov sa podľa neho tiež triedi (sekundárny kľúč).
	ClusterID string
	// ProblemSummary — krátky deterministický popis z agregátu (služby +
	// severity + recurrence); NIE LLM text (AK-502-6).
	ProblemSummary string
	// Severity — najvyššia severity trieda členov kopy (critical|high|medium|low).
	Severity domain.Severity
	// RecurrenceCount — najvyšší počet recidív spomedzi členov kopy.
	RecurrenceCount int
	// CategoryFP — potvrdený/kandidátsky false positive: operátor v digeste
	// vidí, PREČO tam kopa je (F-502:196 — FP nie je verdict enum, je to
	// klasifikácia notifikačnej vrstvy).
	CategoryFP bool
	// QuorumDegraded — aspoň jeden člen kopy má degradovanú verifikáciu
	// (E8). Ak je true, digest nesie viditeľný marker
	// „provisional — degraded verification" (DigestDecision.Marker).
	QuorumDegraded bool
	// LastSeenAt — čas posledného výskytu kopy (E-02 last_seen, max členov);
	// deterministické pole, žiadny voľný text.
	LastSeenAt time.Time
}

// DigestSource — READ-ONLY seam nad otvorenými/nevyriešenými kopami (S6;
// vzor SentProvider). Adaptér v cmd číta E-02/E-03; core len skladá rozhodnutie.
// `severityThreshold` je horná hranica severity, pri ktorej kopa patrí do
// digestu (default pre severity < high) — porovnáva sa voči
// MAXIMU členov kopy. Vracia OTVORENÉ/NEVYRIEŠENÉ kopy; `resolved` je
// vylúčené (E3) a to je zodpovednosť adaptéra (core nemá k
// stavom prístup).
type DigestSource interface {
	DigestEntries(ctx context.Context, severityThreshold domain.Severity) ([]DigestEntry, error)
}

// DigestDecision — výsledok denného agregátu (S6). Nenesie `Result` z Result*
// enumu: dopravné rozhodnutie (emitted vs suppressed_digest) robí cmd wiring
// porovnaním `DayKey` s `TierState.LastDigestDay` (ADR rev. 1 D10/D11) — core
// len skladá obsah a deň, gate ostáva na jednom mieste (Gate je pure).
type DigestDecision struct {
	// DayKey — kalendárny deň digestu v konfigurovanej zóne (GNOT_TIMEZONE,
	// default UTC —; YYYY-MM-DD).
	// Počíta ho VOLAJÚCI (cmd) — core NIKDY neprekladá časovú zónu
	// (žiadny time.LoadLocation, ADR rev. 1 D10).
	DayKey string
	// Entries — zoradené záznamy: severity desc, potom ClusterID asc
	// (deterministické poradie — rovnaký vstup = rovnaký výstup).
	Entries []DigestEntry
	// Marker — doplnkové označenie digestu, keď aspoň jeden záznam nesie
	// degradovanú verifikáciu (357: „provisional — degraded
	// verification"); inak prázdne. Deterministický reťazec, nie LLM text.
	Marker string
}

// DigestDegradedMarker — viditeľné označenie degradovanej verifikácie
// (E8, pre predmet aj telo). Zdieľa ho digest
// s Tier-1/2 notifikáciami — jeden zdroj pravdy pre text marker-a.
const DigestDegradedMarker = "provisional — degraded verification"

// BuildDigest — deterministický denný agregát (S6; ADR D5). Zoberie otvorené
// kopy zo seam-u `src`, ZORADÍ ich (severity desc, potom ClusterID asc) a
// vráti rozhodnutie s deň-key od volajúceho. ČISTÁ funkcia nad vstupom: žiadny
// `time.Now()`, žiadne I/O okrem jedného čítania seam-u, žiadny raw LLM text.
//
// Sémantika okrajov:
//   - nil `src` (chýbajúca montáž / stará DB) → prázdne rozhodnutie s DayKey,
//     nil error: digest je best-effort súhrn, nie dôvod na pád notifikačnej
//     cesty (SentProvider vzor: chýbajúca história nie je chyba).
//   - prázdny výsledok → rozhodnutie s `Entries == nil` (volajúci ho zaloguje
//     ako `entries_count=0` a deň NEmarkuje — prázdny digest sa neposiela a
//     nesmie zablokovať reálny digest v ten deň).
//   - chyba seam-u → PROPAGUJE sa (no silent skip, AK-502-4/frozen spec):
//     volajúci ju zaloguje ako WARN/ERROR a deň nemarkuje.
//
// Threshold sa predáva ĎALEJ do seam-u (adaptér filtruje podľa severity kopy);
// core ho neaplikuje znova — inak by dva filtre mohli ticho divergovať.
func BuildDigest(ctx context.Context, src DigestSource, severityThreshold domain.Severity, dayKey string) (DigestDecision, error) {
	decision := DigestDecision{DayKey: dayKey}
	if src == nil {
		return decision, nil
	}
	entries, err := src.DigestEntries(ctx, severityThreshold)
	if err != nil {
		return DigestDecision{}, err
	}
	if len(entries) == 0 {
		return decision, nil
	}
	decision.Entries = SortDigestEntries(entries)
	for _, e := range decision.Entries {
		if e.QuorumDegraded {
			decision.Marker = DigestDegradedMarker
			break
		}
	}
	return decision, nil
}

// SortDigestEntries — deterministické poradie digestu: severity desc (critical
// najvyššie), pri zhode ClusterID asc. Vracia NOVÝ slice (vstup sa nemutuje —
// volajúci môže držať pôvodné poradie zdroja).
func SortDigestEntries(entries []DigestEntry) []DigestEntry {
	out := make([]DigestEntry, len(entries))
	copy(out, entries)
	// Insertion sort: digest má desiatky riadkov, nie tisíce — rovnaká úvaha
	// ako sortStrings/sortInts v cmd (žiadny nový import).
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && digestEntryLess(out[j], out[j-1]); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// digestEntryLess — a patrí pred b? Severity desc, potom ClusterID asc.
func digestEntryLess(a, b DigestEntry) bool {
	if a.Severity.Weight() != b.Severity.Weight() {
		return a.Severity.Weight() > b.Severity.Weight()
	}
	return a.ClusterID < b.ClusterID
}

// DigestSummary — deterministický popis záznamu (AK-502-6: štruktúrované polia,
// NIKDY raw LLM text): služby + severity + počet recidív. Služby sú predávané
// už zoradené (adaptér triedi), aby bol popis stabilný.
//
// Prázdne služby → popis začína „cluster without services" (nie prázdny reťazec —
// operátor musí vidieť, že ide o kopu bez rozpoznaných služieb, nie o chybu
// renderovania).
func DigestSummary(services []string, sev domain.Severity, recurrence int) string {
	svc := "cluster without services"
	if len(services) > 0 {
		svc = strings.Join(services, ", ")
	}
	severity := string(sev)
	if severity == "" {
		severity = "unknown"
	}
	return svc + " — severity " + severity + ", recurrences: " + strconv.Itoa(recurrence)
}

// severityRank — eskalačná trieda severity (critical>high>medium>low).
// Neznáma/prázdna hodnota = 0 (pod najnižšou triedou): neznámy median nikdy
// nevyrobí override a neznáma baseline neblokuje eskaláciu (fail-visible).
func severityRank(s string) int {
	switch domain.Severity(s) {
	case domain.SeverityCritical:
		return 4
	case domain.SeverityHigh:
		return 3
	case domain.SeverityMedium:
		return 2
	case domain.SeverityLow:
		return 1
	}
	return 0
}

// --- Obsah Tier 1/2 notifikácie (D7;, F-502:195) ----------------
//
// Deterministická skladba obsahu e-mailu — ŽIADNY raw LLM text (AK-502-6):
// všetky polia sú zložené z ohraničených hodnôt (služby, severity, verdict,
// stall_reason) a z MATERIALIZOVANÉHO report artefaktu (kroky riešenia,
// `proposed_solution.steps` — štruktúrované pole, nie voľný text modelu).
// Skladba je čistá funkcia vstupu: žiadny `time.Now()`, žiadne I/O.

// ContentFieldCount — počet polí tela Tier-1 alertu („~6 fieldov").
const ContentFieldCount = 6

// ContentStepLimit — strop akčných krokov v tele („1–3 jasné
// kroky"). Vyšší počet krokov sa OREŽE (nie je to chyba vstupu — report môže
// niesť viac; notifikácia nesie najdôležitejšie prvé kroky).
const ContentStepLimit = 3

// ContentNoStepsNote — deterministická poznámka, keď report nemal kroky
// (nikdy prázdne pole — príjemca musí vidieť, že kroky chýbajú, nie že sa
// stratili). Telo ju vykreslí bez odrážky, aby nevyzerala ako akčný krok.
const ContentNoStepsNote = "no proposed steps in the report"

// ContentClaimLimit — strop claimov v sekcii „prečo tomu veríme" (review finding AK-3
// hard cap). Operátor má vidieť najsilnejšie dôvody, nie celý zoznam claimov.
const ContentClaimLimit = 3

// ContentUnconfirmedMarker — viditeľný marker UNPROVEN nálezu v tele
// (review finding AK-1: „UNPROVEN → marker nepotvrdené"). Subject formát sa NEMENÍ
// (D5) — marker žije len v tele, hneď pod hlavičkou „čo sa deje".
const ContentUnconfirmedMarker = "UNCONFIRMED — valuable finding"

// ContentDataLimitedLabel — prefix riadku „not seen" (review finding AK-4).
const ContentDataLimitedLabel = "Not seen: "

// ContentDataCoverageLabel — doplnok pokrytia dát (D3: len keď pole existuje).
const ContentDataCoverageLabel = "data coverage: "

// ContentUILinkFallback — text v poli „link na detail", keď nie je
// nakonfigurovaná základná URL (`TierInput.UILinkBase` prázdne). Zámerne BEZ
// vymysleného hosta: absolutnu URL z neznámej základne by príjemca nemohol
// otvoriť a tichý placeholder `http://…` by tvrdil, že link existuje.
const ContentUILinkFallback = "detail in the gnothective GUI"

// ContentMultiServiceMarker — označenie predmetu, keď kopa zasahuje entity
// viacerých owning tímov („s predmetom «multi-service»").
const ContentMultiServiceMarker = "multi-service"

// ContentValuableFindLabel — viditeľný label „cenný nález" v predmete
// (C11, #208 S-R2). Nahrádza tier label pri ClassValuableFind
// správu nesie tier2 doprava, ale príjemca musí vidieť, že nejde o bežný
// uzavretý verdict, kým o nález vyžadujúci hlbší prieskum.
const ContentValuableFindLabel = "VALUABLE FINDING"

// ContentPotentialCandidateLabel — review finding: viditeľný label
// „potenciálny kandidát" v predmete pri ClassPotentialCandidate. Nahrádza tier
// label rovnako ako CENNÝ NÁLEZ: tier2 doprava, ale príjemca musí vidieť, že
// chýba protidôkaz proti nevyvrátanému rivalovi.
const ContentPotentialCandidateLabel = "POTENTIAL CANDIDATE"

// ContentPotentialCandidateNote — explicitná veta POTENTIAL_CANDIDATE payloadu
// (verbatim kontrakt, rovnaká kultúra ako ContentValuableFindNote): práve jeden
// podložený kandidát, aspoň jeden rival bez COUNTER/ABSENCE_STRONG.
const ContentPotentialCandidateNote = "candidate identified — missing counter-evidence against an unrefuted rival"

// ContentValuableFindNote — explicitná veta UNPROVEN payloadu (verbatim
// #208 S-R2): „needs a deeper investigation that gnothective cannot perform".
// Je to konštanta (nie voľný text), aby ju test aj #208 konzument vedeli
// citovať bez duplikácie literálu.
const ContentValuableFindNote = "needs a deeper investigation that gnothective cannot perform"

// ContentValuableFindNoSurvivors — úprimná degradácia, keď report pri
// UNPROVEN neniesol survivors v očakávanom tvare (starý report / nevalidný
// JSON): príjemca musí vidieť, že zoznam chýba, nie prázdny riadok.
const ContentValuableFindNoSurvivors = "survivors: list not available"

// Content — deterministicky poskladaný obsah notifikácie. `Subject` je
// predmet správy, `Fields` je PEVNÝCH 6 polí tela, `Steps` sú
// akčné kroky (max ContentStepLimit), `UILink` je odkaz na detail alebo
// prázdny (prázdny `UILinkBase`).
type Content struct {
	// Subject — predmet; nesie tier, služby a prípadné markery
	// (multi-service, degradované kvórum).
	Subject string
	// Fields — 6 polí tela: čo sa deje, verdict, severity, dopad (služby),
	// quorum, link na detail. Poradie je stabilné (index = význam).
	Fields [ContentFieldCount]string
	// Steps — akčné kroky (≤ ContentStepLimit) z materializovaného reportu.
	Steps []string
	// Notes — doplnkové deterministické riadky (C11): pri UNPROVEN
	// „cennom náleze" explicitná veta ContentValuableFindNote + zoznam
	// survivorov s ich citáciami (evidence ID). Prázdne pre ostatné tiery —
	// skladba sa nemení (zero-diff starých notifikácií).
	Notes []string
	// UILink — absolútna URL detailu (base + `/investigations/<investigation>`);
	// prázdne, keď base nie je nakonfigurovaná (Fields nesie fallback text).
	UILink string
	// ActionLinks — akčný riadok e-mailu (#359): priame odkazy na
	// investigáciu, problém (kopu) a review queue. Poradie je stabilné
	// (BuildActionLinks); prázdne = bez base URL (telo nesie fallback text).
	// Renderuje sa IHNED za sekciou nálezu, pred dôvodmi a krokmi.
	ActionLinks []ContentLink
	// EvidenceLinks — odkazy na dôkazy survivorov „cenného nálezu" (#359).
	// Súčasne sú súčasťou Notes (text `evidence <id>: <url>`); pole existuje
	// pre meranie emitovaných odkazov (gnothective_notify_links_total{kind}).
	EvidenceLinks []ContentLink
	// Finding — veta nálezu (`root_cause.statement`, review finding AK-1). Prázdne =
	// starší report bez statementu → telo vykreslí pôvodný riadok Fields[0]
	// (žiadna strata informácie).
	Finding string
	// Unconfirmed — verdikt UNPROVEN: telo nesie ContentUnconfirmedMarker
	// (AK-1). Subject formát sa nemení (D5).
	Unconfirmed bool
	// WhyBelieve — overené claimy (≤ ContentClaimLimit, review finding AK-3): text +
	// doslovná citácia. Prázdne = sekcia sa nevykreslí.
	WhyBelieve []BodyClaim
	// Confidence — `root_cause.confidence`; 0 = neznáma (sekcia DÔVERA sa
	// nevykreslí).
	Confidence float64
	// DataLimitedSources — zdroje, ktoré report nevidel (review finding AK-4); naplnené
	// LEN pri data-limited reporte (inak nil → riadok sa nevykreslí).
	DataLimitedSources []string
	// DataCoverage — pokrytie dát (D3); platné len s HasDataCoverage.
	DataCoverage float64
	// HasDataCoverage — report niesol `data_coverage.ratio`.
	HasDataCoverage bool
}

// BuildContent — poskladá obsah notifikácie pre rozhodnutie (D7).
//
// Vráti `nil` pre rozhodnutia, ktoré NIE SÚ notifikácia: `suppressed_*`,
// `deferred_retry` a `skipped_no_decision` obsah nemajú (nič sa neposiela).
// Pre `emitted` (aj pre `failed` alert, ktorý je emitted) vráti obsah
// s deterministickými poľami.
//
// Zdroj krokov: `input.ReportSteps` (materializovaný report, nikdy raw LLM
// text); orez na ContentStepLimit. Prázdne kroky → pole nesie poznámku
// „bez navrhovaných krokov" (nikdy prázdny reťazec — príjemca musí vidieť,
// či kroky chýbajú alebo nie).
//
// Zdroj linku: `input.UILinkBase` + `/investigations/` + InvestigationID (bez
// zdvojenia `/`); prázdny base ALEBO InvestigationID → `UILink == ""` a pole
// nesie ContentUILinkFallback. Rovnaká základňa skladá aj ActionLinks
// (investigation/problem/review queue) a EvidenceLinks survivorov (#359).
func BuildContent(decision TierDecision, input TierInput) *Content {
	if decision.Result != ResultEmitted {
		return nil
	}
	ctx := input.Ctx
	services := strings.Join(ctx.Services, ", ")
	c := &Content{
		Subject:            buildSubject(decision, ctx),
		Steps:              capSteps(input.ReportSteps),
		UILink:             BuildInvestigationLink(input.UILinkBase, input.InvestigationID),
		ActionLinks:        BuildActionLinks(input.UILinkBase, input.InvestigationID, ctx.ClusterID),
		EvidenceLinks:      EvidenceLinks(ctx.UnprovenSurvivors, input.UILinkBase, input.InvestigationID),
		Finding:            strings.TrimSpace(input.Statement),
		Unconfirmed:        ctx.RootCauseStatus == domain.RootCauseUnproven,
		WhyBelieve:         bodyClaims(input.Claims),
		Confidence:         input.Confidence,
		DataLimitedSources: bodyDataLimitedSources(input),
		DataCoverage:       input.DataCoverage,
		HasDataCoverage:    input.HasDataCoverage && input.DataLimited,
	}
	c.Fields[0] = "what is happening: " + subjectFocus(ctx)
	c.Fields[1] = "verdict: " + orUnknown(ctx.RootCauseStatus)
	c.Fields[2] = "severity: " + orUnknown(string(ctx.MaxSeverity))
	c.Fields[3] = "impact (services): " + orUnknown(services)
	c.Fields[4] = "quorum: " + quorumLabel(ctx.QuorumDegraded)
	c.Fields[5] = uiLinkField(c.UILink)
	if decision.Class == ClassValuableFind {
		c.Notes = valuableFindNotes(ctx.UnprovenSurvivors, input.UILinkBase, input.InvestigationID)
	}
	if decision.Class == ClassPotentialCandidate {
		// review finding: vlastný notes riadok — kandidát nie je „cenný
		// nález" s viacerými survivormi; pointa je chýbajúci protidôkaz.
		c.Notes = []string{ContentPotentialCandidateNote}
	}
	return c
}

// bodyClaims — claimy pre sekciu „prečo tomu veríme" (review finding AK-3): orež na
// ContentClaimLimit a zahodí tie, ktoré nespĺňajú kontrakt — bez doslovnej
// citácie (nie sú overené citation gate) alebo s holým UUID (AK-3 zakazuje
// UUID v tele; citáciu sa NIKDY nekrátí, radšej sa claim vynechá).
// Determinizmus: poradie claimov z reportu sa zachováva.
func bodyClaims(claims []BodyClaim) []BodyClaim {
	out := make([]BodyClaim, 0, ContentClaimLimit)
	for _, cl := range claims {
		cl.Text = strings.TrimSpace(cl.Text)
		cl.Quote = strings.TrimSpace(cl.Quote)
		if cl.Text == "" || cl.Quote == "" || hasBareUUID(cl.Text) || hasBareUUID(cl.Quote) {
			continue
		}
		out = append(out, cl)
		if len(out) == ContentClaimLimit {
			break
		}
	}
	return out
}

// bodyDataLimitedSources — zdroje „čo sme nevideli" (review finding AK-4): LEN keď je
// report data-limited a zoznam nie je prázdny. Inak nil, takže telo riadok
// nevykreslí (zero-diff pre bežné reporty).
func bodyDataLimitedSources(input TierInput) []string {
	if !input.DataLimited || len(input.DataLimitedSources) == 0 {
		return nil
	}
	out := make([]string, 0, len(input.DataLimitedSources))
	for _, s := range input.DataLimitedSources {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// bareUUIDPattern — holé UUID (8-4-4-4-12). Kontrola platí pre text claimu aj
// citáciu: operátor nemá z UUID úžitok a AK-3 ich v tele zakazuje (mimo GUI
// linku, ktorý sa skladá zvlášť).
var bareUUIDPattern = regexp.MustCompile(
	`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// hasBareUUID — obsahuje reťazec holé UUID (AK-3 strážca).
func hasBareUUID(s string) bool {
	return bareUUIDPattern.MatchString(s)
}

// valuableFindNotes — telo „cenného nálezu" (C11): explicitná veta
// o potrebe hlbšieho prieskumu + zoznam survivorov s ich citáciami. Citácia =
// gate-verified evidence ID (referencia do E-05), NIE text hypotézy — modelový
// text sa do notifikácie nedostane (AK-502-6). Determinizmus: poradie
// survivorov aj ID je z vstupu (adapter ich triedi), core ich neprehadzuje;
// prázdny zoznam sa hlási vetou, nikdy prázdnym riadkom.
//
// Od #359 nesie každé evidence ID aj priamy odkaz do GUI
// (`evidence <id>: <url>`, item-bound excerpt route); bez base URL ostáva
// pôvodný holý tvar `evidence <id>` (žiadny vymyslený host).
func valuableFindNotes(survivors []domain.Survivor, base, investigationID string) []string {
	notes := []string{ContentValuableFindNote}
	if len(survivors) == 0 {
		return append(notes, ContentValuableFindNoSurvivors)
	}
	for _, s := range survivors {
		notes = append(notes, survivorEvidenceLine(s, base, investigationID))
	}
	return notes
}

// survivorEvidenceLine — jeden riadok survivora: ID hypotézy + jej citácie;
// každá citácia nesie URL, keď je známa základňa aj investigation (#359).
func survivorEvidenceLine(s domain.Survivor, base, investigationID string) string {
	line := "survivor " + s.ID
	if len(s.EvidenceIDs) == 0 {
		return line + ": no citations"
	}
	parts := make([]string, 0, len(s.EvidenceIDs))
	for _, id := range s.EvidenceIDs {
		part := "evidence " + id
		if url := BuildEvidenceLink(base, investigationID, id); url != "" {
			part += ": " + url
		}
		parts = append(parts, part)
	}
	return line + ": " + strings.Join(parts, ", ")
}

// buildSubject — predmet: tier + zameranie kopy + markery (multi-service,
// degradované kvórum). Deterministické poradie markerov.
func buildSubject(decision TierDecision, ctx domain.NotificationContext) string {
	parts := []string{subjectTierLabel(decision), subjectFocus(ctx)}
	if len(ctx.Services) > 1 {
		parts = append(parts, ContentMultiServiceMarker)
	}
	if ctx.QuorumDegraded {
		parts = append(parts, ContentQuorumDegradedMarker)
	}
	return strings.Join(parts, " — ")
}

// subjectTierLabel — viditeľný tier v predmete (operátor musí z predmetu
// poznať urgenciu bez otvorenia tela).
//
// UNPROVEN „cenný nález" (C11) nesie v predmete vlastný label
// „TIER 2" by tvrdil bežný uzavretý verdict (success/fail naratív), kým tu ide
// o nález vyžadujúci hlbší prieskum. Label je zároveň ľudsky čitateľný marker
// v `notification_outbox.subject`, takže ho #208 review queue vie rozlíšiť
// bez novej schémy (strojový routing atribút je dimenzia root_cause_status).
func subjectTierLabel(decision TierDecision) string {
	if decision.Class == ClassValuableFind {
		return ContentValuableFindLabel
	}
	if decision.Class == ClassPotentialCandidate {
		return ContentPotentialCandidateLabel
	}
	switch decision.Tier {
	case Tier1:
		return "TIER 1"
	case Tier2:
		return "TIER 2"
	case TierDigest:
		return "DIGEST"
	}
	return "NOTIFY"
}

// subjectFocus — zameranie kopy: služby, inak kategória, inak cluster ID
// (nikdy prázdny predmet). Deterministické poradie služieb dodáva cmd
// (sortedKeys) — core ich neprehadzuje.
func subjectFocus(ctx domain.NotificationContext) string {
	if len(ctx.Services) > 0 {
		return strings.Join(ctx.Services, ", ")
	}
	if len(ctx.MemberCategories) > 0 {
		return strings.Join(ctx.MemberCategories, ", ")
	}
	if ctx.ClusterID != "" {
		return "cluster " + ctx.ClusterID
	}
	return "unknown cluster"
}

// capSteps — orež kroky reportu na ContentStepLimit (kópia, vstup sa nemutuje).
// Prázdne kroky → jedna deterministická poznámka (nie prázdne pole).
func capSteps(steps []string) []string {
	out := make([]string, 0, ContentStepLimit)
	for _, s := range steps {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		out = append(out, s)
		if len(out) == ContentStepLimit {
			break
		}
	}
	if len(out) == 0 {
		return []string{ContentNoStepsNote}
	}
	return out
}

// uiLinkField — pole „link na detail": absolútny odkaz, ak je známy;
// inak fallback text (vyžaduje pole, nie nutne URL).
func uiLinkField(link string) string {
	if link == "" {
		return ContentUILinkFallback
	}
	return ContentUILinkFallback + ": " + link
}

// quorumLabel — stav kvóra v ľudskej reči; degradované kvórum nesie presne
// marker z /357 (jeden zdroj pravdy pre text: ContentQuorumDegraded).
func quorumLabel(degraded bool) string {
	if degraded {
		return ContentQuorumDegradedMarker
	}
	return "full"
}

// orUnknown — prázdna hodnota → „neznáme" (nikdy prázdne pole v tele;
// príjemca musí vidieť, že údaj chýba, nie prázdny riadok).
func orUnknown(v string) string {
	if strings.TrimSpace(v) == "" {
		return "unknown"
	}
	return v
}

// ContentQuorumDegradedMarker — viditeľné označenie degradovanej verifikácie
// pre PREDMET AJ TELO Tier-1/2 notifikácie. Je to
// ten ISTÝ reťazec ako DigestDegradedMarker — jeden zdroj pravdy pre text
// marker-a naprieč digestom aj tier notifikáciami.
const ContentQuorumDegradedMarker = DigestDegradedMarker

// reportJSON — minimálny čitateľ `report.json`
// (F-402; reportgen.go schéma `proposed_solution.steps`). review finding (S1) rozširuje
// čítanie o polia tela notifikácie: `root_cause.statement`/`confidence`,
// `claims[].text`/`quoted_evidence` a `data_coverage.ratio`. Stále je to
// deklaratívny výber POLÍ materializovaného reportu — žiadne vykladanie
// voľného textu (AK-502-6), notify balík ostáva bez importu store/config.
type reportJSON struct {
	ProposedSolution struct {
		Steps []string `json:"steps"`
	} `json:"proposed_solution"`
	RootCause struct {
		Statement  string  `json:"statement"`
		Confidence float64 `json:"confidence"`
	} `json:"root_cause"`
	Claims []struct {
		Text           string   `json:"text"`
		QuotedEvidence []string `json:"quoted_evidence"`
	} `json:"claims"`
	// DataCoverage — pointer: chýbajúce pole sa musí rozlíšiť od ratio = 0 (D3).
	DataCoverage *struct {
		Ratio float64 `json:"ratio"`
	} `json:"data_coverage"`
}

// ReportBody — polia tela notifikácie z materializovaného report.json (review finding
// S1). Steps sú pôvodný kontrakt (D-2), zvyšok nesie AK-1 (statement),
// AK-3 (claimy + citácie) a D3 (pokrytie dát). DataLimited a
// DataLimitedSources NIE SÚ v report.json — tie plní cmd z DB stĺpcov
// `report.data_limited`/`data_limited_sources` (overené na korpuse: json ich
// nemá), preto sú tu len ako spoločný nosič pre TierInput.
type ReportBody struct {
	Steps              []string
	Statement          string
	Confidence         float64
	Claims             []BodyClaim
	DataLimited        bool
	DataLimitedSources []string
	DataCoverageRatio  float64
	HasDataCoverage    bool
}

// ReportBodyFromJSON — telo notifikácie z materializovaného reportu (review finding).
// Nečitateľný / prázdny JSON = prázdne polia, nil error: notifikácia nesmie
// padnúť na poškodenom artefakte (best-effort, rovnaký kontrakt ako
// ReportStepsFromJSON); chýbajúce polia sa v tele prejavia deterministicky
// (poznámka / vynechaná sekcia), nikdy tichým výpadkom správy.
func ReportBodyFromJSON(raw []byte) ReportBody {
	var body ReportBody
	if len(raw) == 0 {
		return body
	}
	var rep reportJSON
	if err := json.Unmarshal(raw, &rep); err != nil {
		return body
	}
	body.Steps = rep.ProposedSolution.Steps
	body.Statement = strings.TrimSpace(rep.RootCause.Statement)
	body.Confidence = rep.RootCause.Confidence
	for _, cl := range rep.Claims {
		body.Claims = append(body.Claims, BodyClaim{
			Text:  strings.TrimSpace(cl.Text),
			Quote: firstQuote(cl.QuotedEvidence),
		})
	}
	if rep.DataCoverage != nil {
		body.DataCoverageRatio = rep.DataCoverage.Ratio
		body.HasDataCoverage = true
	}
	return body
}

// firstQuote — `quoted_evidence[0]` (AK-3: krátka doslovná citácia). Index sa
// nikdy neprekročí; prázdny zoznam = prázdna citácia (claim sa v tele vynechá).
func firstQuote(quotes []string) string {
	if len(quotes) == 0 {
		return ""
	}
	return strings.TrimSpace(quotes[0])
}

// DataLimitedSourcesFromJSON — mená zdrojov z jsonb dokumentu
// `report.data_limited_sources` (tvar `[{"name","provenance"}]`, migrácia
// 000031). Provenance sa NEPRENÁŠA (telo nesie zoznam zdrojov); nečitateľný
// dokument = nil (riadok „čo sme nevideli" sa nevykreslí).
func DataLimitedSourcesFromJSON(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var rows []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if name := strings.TrimSpace(row.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// ReportStepsFromJSON — kroky `proposed_solution.steps` z materializovaného
// reportu (F-402). Nečitateľný / prázdny JSON = žiadne kroky, nil error:
// notifikácia nesmie padnúť na poškodenom artefakte (best-effort, vzor
// loader-a) a chýbajúce kroky sa prejavia deterministickou poznámkou
// v obsahu, nie tichým výpadkom.
//
// Funkcia žije v core (nie v cmd), lebo je to ČISTÁ dekompozícia JSON-u bez
// I/O hranice — cmd ju volá nad bajtami, ktoré už má z report repository.
func ReportStepsFromJSON(raw []byte) []string {
	return ReportBodyFromJSON(raw).Steps
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S6: digest agregát — DigestEntry/DigestSource/BuildDigest, deterministické poradie a popis bez raw LLM textu)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement remediation-1 D-2: BuildContent — deterministický obsah Tier 1/2 (6 polí, ≤3 kroky, multimarker, degraded quorum), TierInput.ReportSteps/UILinkBase, ReportStepsFromJSON)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-2: lint regresie — Gate dekomponovaný na gateFailedCooldown/suppressedFailedCooldown/gateOncePerVerdict; rozhodovacia logika bajt-identická, poradie vetiev zachované)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (Q8 C11: ClassValuableFind sémantická trieda (nie tier — decision record D8 bounded labels), TierDecision.Class, Decide vetva 3b UNPROVEN pred digest triggrmi, Content.Notes + valuableFindNotes + ContentValuableFind* konštanty, subjectTierLabel „CENNÝ NÁLEZ")
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S1+S2: TierInput.Statement/Claims/DataLimited*/Confidence/DataCoverage*, BodyClaim, Content.Finding/Unconfirmed/WhyBelieve/Confidence/DataLimitedSources/DataCoverage, reportJSON rozšírený o root_cause.statement+confidence/claims/data_coverage, ReportBodyFromJSON + DataLimitedSourcesFromJSON, bodyClaims/bodyDataLimitedSources/hasBareUUID — AK-1/AK-3/AK-4)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3/AK-2: ResultSuppressedNoAction + SuppressReasonNoAction + noActionStepPhrases (D2 bounded 4-frázy) + noActionSteps/isNoActionStep + decideUnresolved — UNRESOLVED bez akcie sa neposiela, PROVEN/digest cesty bez zmeny, žiadny digest fallback)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (lint fix: Decide kroky 3b/3c extrahované do decideValuableFind — funlen 53>50 → ≤50, rozhodnutie bajt-identické)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (notifikačný obsah, markery a digest popis preložené do angličtiny — predmet aj telo e-mailu číta príjemca, rozhodnutie vlastníka 2026-12-14 „runtime language is English, full, including report and e-mail text"; SuppressReason a noActionStepPhrases ostávajú bez zmeny — prvý je len log, druhý je vstupný matcher reportu, nie servírovaný text).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: TierInput.InvestigationID (E-04 id, nikdy cluster), UILink z investigation namiesto clusteru, Content.ActionLinks/EvidenceLinks, survivor notes nesú `evidence <id>: <url>`, stavba URL delegovaná na links.go — BuildInvestigationLink/BuildActionLinks/EvidenceLinks)
