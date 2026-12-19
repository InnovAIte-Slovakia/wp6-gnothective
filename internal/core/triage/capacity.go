// L5 kapacitná matematika (requirement F-209, §2.2 L5/E9).
//
// Čistá vrstva — žiadny I/O, žiadny store, žiadny globálny clock (§4.5
// rovnaký režim ako l4.go a lifecycle.go): tento súbor drží výhradne
// rozhodnutia (EWMA, throughput, súvislé preťaženie, re-alert brána, ETA).
// Tikanie a I/O cez seam-y má supervisor.go, DB dopyty má adaptér v cmd.
//
// Normatívy, ktoré viažu každé číslo v tomto súbore (pravidlo 1 —
// žiadne hodnoty „z hlavy"):
//   - EWMA arrival rate príchodov do fronty s τ = 1 h                       (F-209, E9)
//   - throughput = GNOT_MAX_CONCURRENT ÷ priemerná dĺžka investigácie [h]    (F-209, E9)
//   - alert až po 30 min SÚVISLÉHO preťaženia (rate > throughput)            (F-209, E9)
//   - re-alert len pri zhoršení: queue depth +30 % A min 30 min odstup        (F-209, E9)
//   - avg dĺžka investigácie = 20 min pri dimenzionálnej kontrole B-5 (F-209)
//   - ETA dohnania, top-3 najstaršie, aktuálny slider = obsah admin alertu (§2.2 L5)
//
// Dimenzionálna kontrola (F-209 B-5): pri slideru 2 a avg dĺžke 20 min
// je throughput ≈ 6 inv/h (~144/deň) — prah teda nastupuje až pri ~7× bežnej
// dennej záťaže (~20/deň). To je ZÁMER: L5 je kapacitný alert na systematické
// preťaženie, nie na bežnú prevádzku. Fronta stagnujúca > 60 min pri
// arrival < throughput je INÝ problém (SD-06 / stall_reason klasifikácia,
// nie kapacita) — táto vetva ho vedome nerieši a nesmie sa naň napojiť.
//
// Jednotky (pitfall note — unit-doubling): všetky funkcie tu berú SUROVÉ
// hodnoty a jednotku si ryjú samy. Rýchlosti sú VŽDY „za HODINU" (prídomok
// PerHour je súčasť kontraktu mena), časy sú time.Duration. Testy NESMÚ
// posielať už-násobený Duration — at(31*time.Minute) je chyba, at(31) je
// správne (minúty ako čisté číslo).
package triage

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"
)

// Viazané konštanty L5 (F-209 / §2.2 E9). Zmena = zmena dokumentu.
const (
	// CapacityEWMATau — časová konštanta exponenciálneho priemeru príchodov.
	CapacityEWMATau = time.Hour

	// CapacitySustainWindow — ako dlho musí byť EWMA nad throughput súvisle,
	// kým podmienka alertu nastane (F-209: čistý depth snapshot kolíše a
	// vyrába false alarmy, preto integrácia v čase).
	CapacitySustainWindow = 30 * time.Minute

	// CapacityReAlertInterval — najkratší odstup dvoch kapacitných alertov.
	CapacityReAlertInterval = 30 * time.Minute

	// CapacityReAlertGrowth — relatívne zhoršenie queue depth, ktoré re-alert
	// vôbec pripúšťa (0,30 = +30 % oproti poslednému ODOSLANÉMU alertu).
	CapacityReAlertGrowth = 0.30

	// CapacityTopOldest — „top-3 najstaršie nespracované" v obsahu alertu.
	CapacityTopOldest = 3
)

// DefaultAvgInvestigationHours — defaulta priemernej dĺžky investigácie
// [hodiny] = 20 min. Hodnota nie je ladenie: je to tá avg dĺžka, na ktorej
// F-209 B-5 urobila dimenzionálnu kontrolu prahu (slider 2 → 6 inv/h).
// Vyjadrená cez Duration, nie ako 0,3333, aby sa jednotka nedala pomýliť
// (pitfall note) — delenie je jediné miesto, kde hodiny vznikajú.
var DefaultAvgInvestigationHours = float64(20*time.Minute) / float64(time.Hour)

// CapacityParams — parametre dohľadu. Nulová hodnota poľa = defaulta konštantou.
type CapacityParams struct {
	EWMAWindow      time.Duration // 0 → CapacityEWMATau (1 h)
	SustainWindow   time.Duration // 0 → CapacitySustainWindow (30 min)
	ReAlertInterval time.Duration // 0 → CapacityReAlertInterval (30 min)
	ReAlertGrowth   float64       // 0 → CapacityReAlertGrowth (+30 %)
}

// WithDefaults — kópia s doplnenými normovanými defaultami.
func (p CapacityParams) WithDefaults() CapacityParams {
	if p.EWMAWindow <= 0 {
		p.EWMAWindow = CapacityEWMATau
	}
	if p.SustainWindow <= 0 {
		p.SustainWindow = CapacitySustainWindow
	}
	if p.ReAlertInterval <= 0 {
		p.ReAlertInterval = CapacityReAlertInterval
	}
	if p.ReAlertGrowth <= 0 {
		p.ReAlertGrowth = CapacityReAlertGrowth
	}
	return p
}

// DefaultCapacityParams — parametre presne podľa F-209/E9.
func DefaultCapacityParams() CapacityParams {
	return CapacityParams{}.WithDefaults()
}

// ErrInvalidAvgInvestigation — priemerná dĺžka investigácie mimo domény
// (nula, záporná, NaN, ±Inf). Delenie takouto hodnotou je dimenzionálna
// chyba, nie prevádzkový stav; config §4.3 ju odmietne pri štarte a
// ThroughputPerHour ju odmietne znova tu (druhá poistka).
var ErrInvalidAvgInvestigation = errors.New("triage: priemerná dĺžka investigácie musí byť kladné konečné číslo [h]")

// ThroughputPerHour — systémová priepustnosť [investigácií/h]
// (F-209/E9: throughput = concurrency slider ÷ priemerná dĺžka [h]).
//
// requirement ŽIADNE throughput API neexponuje (l4.go má len skóre a bandy) —
// tento výpočet je jediná normatívna definícia. Slider sa mení za behu
// (RuntimeConfig), preto sa posiela ako hodnota zakaždým, nie ako defaulta.
//
// maxConcurrent < 1 je wiring chyba (§4.3 minimum je 1): priepustnosť by
// vyšla nula alebo záporná, preto error — nie tichá hodnota, z ktorej by sa
// alertovalo bez významu.
func ThroughputPerHour(maxConcurrent int, avgInvestigationHours float64) (float64, error) {
	// NaN: v <= 0 je false ⇒ NaN musí odpadnúť explicitne, inak prejde.
	if avgInvestigationHours <= 0 || math.IsNaN(avgInvestigationHours) || math.IsInf(avgInvestigationHours, 0) {
		return 0, ErrInvalidAvgInvestigation
	}
	if maxConcurrent < 1 {
		return 0, fmt.Errorf("triage: GNOT_MAX_CONCURRENT must be >= 1, got %d", maxConcurrent)
	}
	return float64(maxConcurrent) / avgInvestigationHours, nil
}

// EWMARate — jeden krok exponenciálneho priemerovania príchodovej rýchlosti.
//
//	rate, návratová hodnota : príchodov za HODINU (rovnaká jednotka na vstupe)
//	dt                      : čas od posledného kroku (surový Duration)
//	tau                     : časová konštanta (surový Duration, norma 1 h)
//	arrivals                : počet príchodov za okno dt (čisté číslo)
//
//	alpha = 1 - exp(-dt/tau)   (exaktný exponenciálny rozpad, nie lineárna aprox.)
//	rate' = rate + alpha·(instant - rate),  instant = arrivals / dt_h
//
// Hranice (všetky testované):
//   - dt <= 0 ⇒ rate bez zmeny. Okno s nulovou (alebo spätnou) šírkou nemá
//     definovanú rýchlosť; príchody si volajúci nahromadí a zloží ich
//     v ďalšom kroku (žiadne delenie nulou, žiadne tiché zahodenie).
//   - tau <= 0 ⇒ rate bez zmeny (bez rozpadu nie je definícia).
//   - arrivals < 0 ⇒ berie sa 0 (dolná medza; záporný príchod je chyba
//     počítadla u volajúceho, nie stav fronty).
//   - stabilný príspevok R za hodinu konverguje k R (kryté testom).
func EWMARate(rate float64, dt, tau time.Duration, arrivals int) float64 {
	if dt <= 0 || tau <= 0 {
		return rate
	}
	n := arrivals
	if n < 0 {
		n = 0
	}
	alpha := 1 - math.Exp(-float64(dt)/float64(tau))
	instantPerHour := float64(n) / dt.Hours()
	return rate + alpha*(instantPerHour-rate)
}

// Observation — výsledok jednéhoObservationObservation kroku trackeru (rýchlosti
// v jednotkách PerHour, žiadne dvojité násobenie jednotkami).
type Observation struct {
	ArrivalRatePerHour float64 // EWMA príchodov [1/h] po tomto kroku
	ThroughputPerHour  float64 // priepustnosť, proti ktorej sa meralo
	OverSince          time.Time
	Sustained          bool // preťaženie trvá už >= SustainWindow
	SustainedFor       time.Duration
}

// CapacityTracker — EWMA príchodov + stav „preťaženie trvá súvisle".
//
// NIE je thread-safe: patrí jednému goroutine (supervisor loop). Hĺbku
// fronty pre gauge drží DepthGauge (atomic) mimo trackeru, lebo callback
// async gauge beží v gorutine metrického readera.
//
// Studený start (rate = 0, žiadna história): príchody prvého ticku sa
// nahromadia a zložia až pri druhom ticku. Vedome sa neinjektuje žiadny
// „odhad z minulosti" — EWMA bez okna nie je definovaná a falošný seed by
// vedel vyprodukovať alert hneď po štarte (F-209 chce 30 min SÚVISLÉHO
// preťaženia, nie dojem z prvého odčítania).
type CapacityTracker struct {
	params CapacityParams

	rate      float64
	last      time.Time // čas posledného zloženého okna (nulový = prvý tick)
	pending   int       // príchody bez okna (nultý dt alebo zlyhaný tick)
	overSince time.Time // nulový = EWMA nie je nad throughput
}

// NewCapacityTracker — tracker s normovanými parametrami (p prejde WithDefaults).
func NewCapacityTracker(p CapacityParams) *CapacityTracker {
	return &CapacityTracker{params: p.WithDefaults()}
}

// Observe — jeden tik: zloží príchody za okno (last → now) do EWMA a
// preklopí príznak preťaženia. throughputPerHour <= 0 znamená, že meranie
// nie je vierohodné (config chyba) — preťaženie sa NEVYHLÁSI: alert bez
// platnej referenčnej priepustnosti by nemal význam.
func (c *CapacityTracker) Observe(now time.Time, arrivals int, throughputPerHour float64) Observation {
	n := arrivals
	if n < 0 {
		n = 0
	}

	if c.last.IsZero() {
		// prvý tik: len nastavíme hodiny a nahromadíme (okno ešte nie je)
		c.last = now
		c.pending += n
	} else if dt := now.Sub(c.last); dt <= 0 {
		c.pending += n
	} else {
		c.rate = EWMARate(c.rate, dt, c.params.EWMAWindow, c.pending+n)
		c.pending = 0
		c.last = now
	}

	if throughputPerHour > 0 && c.rate > throughputPerHour {
		if c.overSince.IsZero() {
			c.overSince = now
		}
	} else {
		c.overSince = time.Time{}
	}

	var sustainedFor time.Duration
	if !c.overSince.IsZero() {
		sustainedFor = now.Sub(c.overSince)
	}
	return Observation{
		ArrivalRatePerHour: c.rate,
		ThroughputPerHour:  throughputPerHour,
		OverSince:          c.overSince,
		Sustained:          !c.overSince.IsZero() && sustainedFor >= c.params.SustainWindow,
		SustainedFor:       sustainedFor,
	}
}

// ArrivalRatePerHour — aktuálna EWMA [príchodov/h] (log, testy).
func (c *CapacityTracker) ArrivalRatePerHour() float64 { return c.rate }

// OverSince — odkedy preťaženie trvá súvisle (nulový = netrvá).
func (c *CapacityTracker) OverSince() time.Time { return c.overSince }

// PendingArrivals — príchody, ktoré ešte neboli zložené do EWMA (nulové okno).
// Nie sú zahodené: zložia sa pri ďalšom ticku (žiadna strata počítania).
func (c *CapacityTracker) PendingArrivals() int { return c.pending }

// CatchUpETA — odhad, kým fronta dobehne (§2.2 L5: „ETA dohnania").
//
// Čistá kapacita = throughput - arrival. Klesajúca fronta ⇒ konkrétny čas;
// rastúcu/nehybnú frontu NEFARBÍME na konkrétny čas — vrátime ok=false a
// volajúci to v alerte napíše otvorene („backlog sa nedohoní, treba zvýšiť
// slider"), lebo falošné ETA je horší klam ako nepríjemná pravda.
//
// depth <= 0 ⇒ (now, true): fronta je prázdna, dohnala.
func CatchUpETA(now time.Time, depth int, arrivalPerHour, throughputPerHour float64) (time.Time, bool) {
	if depth <= 0 {
		return now, true
	}
	net := throughputPerHour - arrivalPerHour
	// NaN: net <= 0 je false ⇒ NaN musí odpadnúť explicitne, inak prejde.
	if net <= 0 || math.IsNaN(net) || math.IsInf(net, 0) {
		return time.Time{}, false
	}
	hours := float64(depth) / net
	return now.Add(time.Duration(hours * float64(time.Hour))), true
}

// CapacityAlertGate — kadencia alertov (F-209/E9): re-alert LEN pri zhoršení
// queue depth o >= +30 % A ZÁROVEŇ aspoň CapacityReAlertInterval po
// poslednom odoslaní. Cieľ: žiadny mail storm pri dlhom preťažení.
//
// Nulový stav (ešte nič neodoslané) ⇒ pripravená alertovať (prvý alert).
// Brána drží ROZHODNUTIE, nie I/O: volajúci (supervisor) zavolá Allowed,
// alert pošle a až potom nahlási Record — pri zlyhanom odoslaní sa stav
// nema (ďalší tik to skúsi znova, alert sa nestratil).
type CapacityAlertGate struct {
	growth      float64
	minInterval time.Duration

	fired     bool
	lastAt    time.Time
	lastDepth int
}

// NewCapacityAlertGate — brána s normovanou kadenciou.
func NewCapacityAlertGate(p CapacityParams) *CapacityAlertGate {
	p = p.WithDefaults()
	return &CapacityAlertGate{growth: p.ReAlertGrowth, minInterval: p.ReAlertInterval}
}

// Allowed — smie sa teraz (depth = aktuálne odčítanie) odoslať alert?
func (g *CapacityAlertGate) Allowed(now time.Time, depth int) bool {
	if !g.fired {
		return true
	}
	if now.Sub(g.lastAt) < g.minInterval {
		return false
	}
	// +30 % oproti hĺbke pri poslednom ODOSLANOM alerte (nie oproti minime).
	return float64(depth) >= float64(g.lastDepth)*(1+g.growth)
}

// Record — alert bol ODOSLANÝ: zapamätaj čas a hĺbku, proti ktorej sa meria
// ďalšie zhoršenie.
func (g *CapacityAlertGate) Record(now time.Time, depth int) {
	g.fired = true
	g.lastAt = now
	g.lastDepth = depth
}

// LastSent — posledné odoslanie (čas, hĺbka); nulový čas = ešte nič.
func (g *CapacityAlertGate) LastSent() (time.Time, int) {
	if !g.fired {
		return time.Time{}, 0
	}
	return g.lastAt, g.lastDepth
}

// DepthGauge — thread-safe úschovňa naposledy odčítanej hĺbky fronty.
//
// Dôvod samostatného typu: callback async gauge (telemetry.RegisterGauge)
// beží v gorutine metrického readera, supervisor ju píše zo svojho
// goroutine. Zdieľaný plain int by bol data race (-race by ho chytil).
// Gauge sa tak číta z rovnakej hodnoty, o ktorej supervisor rozhodoval,
// a scrape nikdy neudrie do DB.
type DepthGauge struct {
	depth atomic.Int64
}

// Set — nová hĺbka fronty (supervisor pri každom úspešnom ticku).
func (g *DepthGauge) Set(depth int64) { g.depth.Store(depth) }

// Depth — aktuálna hĺbka.
func (g *DepthGauge) Depth() int64 { return g.depth.Load() }

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
