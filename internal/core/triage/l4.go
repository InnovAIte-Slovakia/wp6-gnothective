// L4 priorizácia — skóre 0–1 a P-bandy (F-206, §4 L4 box +
// §4.1 parametre;, úloha requirement).
//
// Viazaný vzorec (F-206, §4)
//
//	score = w1·severity_median + w2·novelty + w3·impact + w4·trend − w5·staleness
//
// Každý komponent je normalizovaný na [0,1] a výsledok je clampnutý na [0,1]
// (súčet kladných váh je 0,90, odčítanie staleness môže ísť do záporných
// hodnôt — obe hrany ošetruje clamp).
//
// Normalizácie komponentov (defaulty + metódy sú JEDINÝM zdrojom v
// §4.1, na ktorý ukazuje; rozhodnutie U3 platné pre requirement)
//
//	severity  = domain.Severity.Weight() / 4          → {0,25; 0,5; 0,75; 1}
//	novelty   = max(0, 1 − hours_since_last_seen / 6 h)
//	impact    = min(1, distinct_entities / 10)
//	trend     = min(1, max(0, recurrence_delta_24h) / 20)
//	staleness = StalenessPenalty(lastChange, now) (zdieľovaná funkcia S2/requirement)
//
// novelty z last_seen: novelty sa počíta VÝHRADNE z last_seen (F-206
// pozn. GPT S-03 — zombie-fingerprint scenár z auditu C-2). first_seen nie je
// vstupom L4 a v tomto balíku nie je ani prítomné (test na mená polí): reopen
// preto nevráti plnú novelty, novelty resetuje len reálny nový výskyt eventu.
//
// P-bandy (F-206): P1 = severity_median critical ∨ top-10 %, P2 = high ∨
// top-25 %, P3 = medium, P4 = low. Percentily sa počítajú nad aktívnou
// populáciou = state ∈ {active, stale, muted} AND last_seen ≥ now−7 d;
// resolved je vylúčený (AK requirement "percentily čisté", §2.2 E3).
//
// Vrstvenie (§4.5 api → core → store): balík je core, preto nesmie
// importovať store. ScoreInput/BandInput sú čisté údaje; perzistenciu
// priority_score robí volajúci (store.ProblemRepository.UpdatePriorityScore).
//
// SEAM (napojenie): L4Weights je konfigurovateľná štruktúra, ale editor/requirement
// wiring sem zatiaľ nesiahá a ŽIADNE nové env premenné pribudnúť nemôžu
// (§4.3 je uzavretý zoznam). wiring nastaví váhy pred obsluhou
// udalostí; defaulty (DefaultL4Weights) platia, kým wiring nepríde.
package triage

import (
	"math"
	"sort"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

const (
	// NoveltyWindow — novelty_window = 6 h (F-206; §4.1 riadok
	// "recurrence window 6 h"). last_seen starší ako okno → novelty 0.
	NoveltyWindow = 6 * time.Hour
	// PercentileWindow — percentilová populácia vidí len problémy videné za
	// posledných 7 dní (F-206 "last_seen ≤ 7 d"). Hodnotou sa rovnuje
	// ResolveAfter (auto-resolve 7 dní), sémanticky je to iné okno: tu ide o
	// príslušnosť k populácii, tam o časovač auto-resolve. Store mirror
	// percentilové okno nemá — ListPercentileBase dostáva `since` od volajúceho.
	PercentileWindow = 7 * 24 * time.Hour

	// SeverityMaxWeight — menovateľ normalizácie severity: maximum
	// domain.Severity.Weight() je critical = 4 (F-206 normalizácia na 0–1).
	SeverityMaxWeight = 4
	// ImpactSaturation — počet entít, pri ktorom je impact saturovaný na 1.
	// (U3: "typická väčšia porucha zasiahne ≤10 služieb"; kalibrované na
	// §2.3, kde dopad bežného clusteru je jednotky služieb.)
	ImpactSaturation = 10
	// TrendSaturation — nárast recurrence_count za 24 h, pri ktorom je trend
	// saturovaný na 1 (U3; 20 nových recidív za deň = explodujúci problém).
	TrendSaturation = 20

	// TopFractionP1/TopFractionP2 — podiely "top-X %" percentilovej populácie
	// (F-206: P1 top-10 %, P2 top-25 %).
	TopFractionP1 = 0.10
	TopFractionP2 = 0.25

	// ExcludedRank — percentilový rank pre kandidátov MIMO populácie
	// (resolved / videný naposledy pred >7 dňami). Je outside [0,1), takže
	// Band() nad ním rozhoduje iba záchranná váha severity (F-206: P-bandy
	// kritizujú percentily, nie staré resolved problémy).
	ExcludedRank = 1.0
)

// noveltyWindowHours — NoveltyWindow vyjadrený v hodinách. ScoreInput nesie
// HoursSinceLastSeen (čisté údaje, nie časové pečiatky), preto sa okno
// prevádza na hodiny; hodnota je odvodená od tej istej konštanty.
var noveltyWindowHours = NoveltyWindow.Hours()

// L4Weights — váhy w1–w5 komponentov L4 skóre (F-206 "váhy w1–w5
// konfigurovateľné, defaulty z §4.1"). Štruktúra je konfigurovateľný
// Seam pre wiring/editor (requirement); sama o sebe nemení nič v env (§4.3
// je uzavretý zoznam).
type L4Weights struct {
	Severity  float64 // w1 — severity_median clustra
	Novelty   float64 // w2 — novota podľa last_seen
	Impact    float64 // w3 — počet afektovaných entít
	Trend     float64 // w4 — rastúca recidíva za 24 h
	Staleness float64 // w5 — odčítaná penalita za "trvalý stav"
}

// DefaultL4Weights — defaulty viazané na §4.1 (rozhodnutie U3, issue
// #16 requirement). Súčet kladných váh je 0,40+0,20+0,15+0,15 = 0,90; staleness
// 0,15 sa odčítava. Zmena hodnôt znamená zmenu §4.1 (test
// TestL4DefaultWeights kotvá obe strany).
func DefaultL4Weights() L4Weights {
	return L4Weights{
		Severity:  0.40,
		Novelty:   0.20,
		Impact:    0.15,
		Trend:     0.15,
		Staleness: 0.15,
	}
}

// ScoreInput — vstupy L4 skóre pre jeden cluster (čisté údaje, žiadny I/O).
//
// ŽIADNE pole first_seen (F-206 GPT S-03): novelty má na starosti iba
// HoursSinceLastSeen. Test na mená polí (TestScoreInputHasNoFirstSeen) bráni
// návrat prvého výskytu do API skóre.
//
// Volajúci naplní hodnoty z clustra (E-03 + členovia E-03b):
//   - SeverityMedian: median severity inštancií clustra za 24 h (F-210 —
//     median, nie max; agregáciu robí volajúci, tu je len hodnota),
//   - HoursSinceLastSeen: (now − cluster.last_seen) v hodinách,
//   - DistinctEntities: počet rôznych entít (host/ip anchorov) v clusteri,
//   - RecurrenceDelta24h: nárast recurrence_count za 24 h (môže byť záporný —
//     trendComponent z neho odoberie nulu, pokles nezvyšuje skóre),
//   - LastChange: kotva staleness (najnovšia zmena severity/anchorov),
//   - Now: "teraz" pre staleness — vstupom, nie wall clock (determinizmus),
//   - NoisePenalty: odčítací člen za noisy flow (L1Channels.PenaltyFor,
//     §4.1 "noisy-flow penalty 0.3", requirement). NULOVÁ
//     defaulta = žiadna penalita ⇒ existujúce golden testy bit-identické
//     (rozhodnutie U1: penalita sa aplikuje v L4 ako absolútny odčítací
//     člen, nie ako w6/váha — §4.1 je JEDINÝ zdroj váh w1–w5).
type ScoreInput struct {
	SeverityMedian     domain.Severity
	HoursSinceLastSeen float64
	DistinctEntities   int
	RecurrenceDelta24h float64
	LastChange         time.Time
	Now                time.Time
	NoisePenalty       float64 // ∈ <0,1>; 0 = bez penality (zero-value backward kompatibilné)
}

// Score — L4 skóre clustra normalizované na [0,1] (F-206, §4).
//
//	staleness = w5 · StalenessPenalty(LastChange, Now)  (znamienko mínus)
//	score     = clamp01(w1·sev + w2·nov + w3·imp + w4·trd − staleness − NoisePenalty)
//
// Staleness sa berie priamo zo StalenessPenalty — tej istej zdieľanej funkcie
// ako lifecycle (S2/requirement), takže penalita nemôže byť v dvoch verziách.
// Záporný súčet (ťah staleness) aj súčet nad 1 (ručne nastavené váhy)
// oreže clamp; funkcia je čistá, žiadny globálny stav.
//
// NoisePenalty (requirement) je ABSOLÚTNY odčítací člen, nie váha
// §4.1 definuje iba w1–w5 a penalty v ňom nie je (JEDINÝ zdroj váh)
// ju kreslí ako samostatné "−" v L5 funnli. Nulová defaulta
// drží správanie všetkých existujúcich volaní identické.
func Score(in ScoreInput, w L4Weights) float64 {
	sum := w.Severity*severityComponent(in.SeverityMedian) +
		w.Novelty*noveltyComponent(in.HoursSinceLastSeen) +
		w.Impact*impactComponent(in.DistinctEntities) +
		w.Trend*trendComponent(in.RecurrenceDelta24h) -
		w.Staleness*StalenessPenalty(in.LastChange, in.Now) -
		in.NoisePenalty
	return clamp01(sum)
}

// severityComponent — Severity.Weight()/4 ∈ {0,25; 0,5; 0,75; 1}; neznáma
// hodnota (Weight() = 0) je 0, nie záporná hodnota.
func severityComponent(s domain.Severity) float64 {
	return float64(s.Weight()) / float64(SeverityMaxWeight)
}

// noveltyComponent — max(0, 1 − hours/novelty_window) (F-206). Hodiny ≤ 0
// (čerstvý výskyt, alebo hodinový skew budúcej pečiatky) = plná novelty 1,
// nikdy viac; za oknom = 0.
func noveltyComponent(hours float64) float64 {
	if hours <= 0 {
		return 1
	}
	n := 1 - hours/noveltyWindowHours
	if n < 0 {
		return 0
	}
	return n
}

// impactComponent — min(1, entities/ImpactSaturation); záporný/ nulový počet
// entít je 0 (defenzíva voči nekonzistentnému vstupu).
func impactComponent(entities int) float64 {
	if entities <= 0 {
		return 0
	}
	if entities >= ImpactSaturation {
		return 1
	}
	return float64(entities) / float64(ImpactSaturation)
}

// trendComponent — min(1, max(0, delta)/TrendSaturation). Klesajúca
// recidíva (delta < 0) je 0 — trend je detektor rastu, nie trest (F-206
// "rastúci recurrence_count").
func trendComponent(delta24h float64) float64 {
	if delta24h <= 0 {
		return 0
	}
	if delta24h >= float64(TrendSaturation) {
		return 1
	}
	return delta24h / float64(TrendSaturation)
}

// clamp01 — oreže na [0,1]. NaN sa správa defenzívne ako spodná hranica
// (porovnanie s NaN je false → vracia 0, nie NaN do fronty).
func clamp01(v float64) float64 {
	// NaN: v <= 0 je false ⇒ NaN musí odpadnúť explicitne, inak prejde ďalej.
	if v <= 0 || math.IsNaN(v) {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// L4Band — P-band problému/clustra (F-206 P1–P4). Triage-local typ: P-band je
// výstup L4 priorizácie, nie perzistentná identita inštancie (perzistentné
// zostáva priority_score + state), preto nie je v domain.
type L4Band string

const (
	BandP1 L4Band = "P1" // critical ∨ top-10 %
	BandP2 L4Band = "P2" // high    ∨ top-25 %
	BandP3 L4Band = "P3" // medium
	BandP4 L4Band = "P4" // low (a neznáma záchranná váha)
)

// Band — P-band z dvoch rozhodnutí (F-206):
//
//	P1 = severity_median critical ∨ percentileRank < 0,10
//	P2 = severity_median high     ∨ percentileRank < 0,25
//	P3 = severity_median medium
//	P4 = low (vrátane neznámej/ prázdnej severity)
//
// percentileRank je podiel poradie/počet_ponuku ∈ [0,1) z AssignBands;
// kandidáti mimo percentilovej populácie dostanú ExcludedRank (1,0), takže o
// nich rozhoduje iba záchranná váha severity — resolved/starý problém tak
// môže byť P1 pre critical, ale nikdy nie "top 10 %".
//
// Skóre sa tu neberie: F-206 definuje band z severity + percentilového
// poradia; skóre vstupuje do poradia (AssignBands), nie do rozhodnutia.
func Band(severityMedian domain.Severity, percentileRank float64) L4Band {
	if severityMedian == domain.SeverityCritical || percentileRank < TopFractionP1 {
		return BandP1
	}
	if severityMedian == domain.SeverityHigh || percentileRank < TopFractionP2 {
		return BandP2
	}
	if severityMedian == domain.SeverityMedium {
		return BandP3
	}
	return BandP4
}

// BandInput — kandidát na P-band. Score už volajúci vypočítal Score()om so
// svojimi váhami (AssignBands nevie nič o váhach — drží jednu zodpovednosť:
// percentily + bandy).
type BandInput struct {
	Fingerprint    string // deterministický tie-break kľúč
	State          domain.ProblemState
	SeverityMedian domain.Severity
	LastSeen       time.Time
	Score          float64
}

// BandAssignment — výsledok pre jedného kandidáta. PercentileRank =
// ExcludedRank pre kandidátov mimo populácie; InPercentileBase drží to isté
// rozhodnutie explicitne, aby test kontroloval aj zaradenie, nie len rank.
type BandAssignment struct {
	Fingerprint      string
	State            domain.ProblemState
	SeverityMedian   domain.Severity
	Score            float64
	Band             L4Band
	PercentileRank   float64
	InPercentileBase bool
}

// AssignBands — priradí P-bandy sade kandidátov (F-206 percentilové pravidlo):
//
//  1. Percentilová populácia = state ≠ resolved AND last_seen ≥ now−7 d
//     (resolved JE vylúčený svojím stavom — AK requirement "percentily
//     čisté"; resolved problém teda nikdy nezvýši prah pre ostatných).
//     Hranica je inkluzívna (last_seen presne now−7 d je ešte v populácii) —
//     tá istá konektivita ako store.ListPercentileBase (last_seen ≥ since).
//  2. Poradie v populácii: score zostupne, pri zhode fingerprint lexikograficky
//     vzostupne (deterministický tie-break — inak by band závisel od
//     poradie vstupu).
//  3. percentileRank = poradie_0_based / veľkosť_populácie ∈ [0,1);
//     top-10 % je rank < 0,10 (t.j. ⌈0,10·N⌉ kandidátov — pre N ≤ 10 tak
//     aspoň jedného, pre N = 380 presne 38).
//  4. Band = Band(severityMedian, rank); mimo populácie rank = ExcludedRank.
//
// Nulový LastSeen = "časy neznáme" → mimo populácie (konzervatívne, tá istá
// logika ako korelácia s nulovými pečiatkami). Výstup je v poradí vstupu
// (stabilné na porovnávanie); samotné triedenie prebieha iba vnútri.
func AssignBands(items []BandInput, now time.Time) []BandAssignment {
	out := make([]BandAssignment, len(items))
	for i, it := range items {
		out[i] = BandAssignment{
			Fingerprint:    it.Fingerprint,
			State:          it.State,
			SeverityMedian: it.SeverityMedian,
			Score:          it.Score,
			PercentileRank: ExcludedRank,
		}
	}

	base := percentileBase(items, out, now)
	if len(base) == 0 {
		assignExcludedBands(out)
		return out
	}

	sortPercentileBase(base, items)

	n := float64(len(base))
	for pos, idx := range base {
		rank := float64(pos) / n
		out[idx].PercentileRank = rank
		out[idx].Band = Band(items[idx].SeverityMedian, rank)
	}
	assignExcludedBands(out)
	return out
}

// percentileBase — populácia pre percentily (krok 1 kontraktu): indexy
// v poradí vstupu, ktoré nie sú resolved a majú last_seen ≥ now−PercentileWindow.
// Nulový LastSeen = časy neznáme → mimo populácie; InPercentileBase sa nastaví
// len členom populácie.
func percentileBase(items []BandInput, out []BandAssignment, now time.Time) []int {
	cutoff := now.Add(-PercentileWindow)
	base := make([]int, 0, len(items))
	for i, it := range items {
		if it.State == domain.ProblemResolved || it.LastSeen.IsZero() {
			continue
		}
		if it.LastSeen.Before(cutoff) {
			continue // naposledy videný pred >7 d — mimo populácie
		}
		out[i].InPercentileBase = true
		base = append(base, i)
	}
	return base
}

// sortPercentileBase — poradie v populácii (krok 2 kontraktu): score zostupne,
// pri zhode fingerprint lexikograficky vzostupne (deterministický tie-break).
func sortPercentileBase(base []int, items []BandInput) {
	sort.Slice(base, func(a, b int) bool {
		ia, ib := base[a], base[b]
		if items[ia].Score != items[ib].Score {
			return items[ia].Score > items[ib].Score
		}
		return items[ia].Fingerprint < items[ib].Fingerprint
	})
}

// assignExcludedBands — každý prvok mimo populácie dostane ExcludedRank band
// (krok 4 kontraktu); prvky populácie už majú svoj rank/band z percentilu.
func assignExcludedBands(out []BandAssignment) {
	for i := range out {
		if !out[i].InPercentileBase {
			out[i].Band = Band(out[i].SeverityMedian, ExcludedRank)
		}
	}
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
