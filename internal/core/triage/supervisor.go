// L5 supervisor — kapacitný dohľad nad frontou (requirement
// F-209, §2.2 L5/E9).
//
// Čo robí: každý tik odčíta z Problem Store hĺbku fronty a príchody za
// okno, zloží ich do EWMA (τ=1 h, capacity.go) a porovná ju s throughput
// (slider ÷ avg dĺžka [h]). Preťaženie trvá-li súvisle ≥30 min, pošle
// JEDEN admin alert (queue depth, ETA dohnania, top-3 najstaršie, slider).
// Re-alert len pri zhoršení +30 % a min 30 min odstup — žiadny mail storm.
//
// Čo NEROBÍ (normatívne vymedzené, F-209)
//   - žiadne kvóty, žiadne auto-zvyšovanie concurrency, žiadne zahodenie
//     položky — supervisor je nad frontou LEN čítať (QueueView neexponuje
//     mutáciu; „nič sa nemaže, backlog sa doháňa" je doktrinárny text F-209)
//   - nerieši stagnujúcu frontu pri arrival < throughput (SD-06 /
//     stall_reason klasifikácia = iný problém, nie kapacita)
//   - nevynaďuje SMTP cestu: odosielanie je seam CapacityNotifier. V
//     repozitári zatiaľ NIE JE odosielací seam (E-12/E-13 repos + rules
//     engine sú requirementx), preto supervisor sám zapíše štruktúrovaný WARN
//     záznam — alert nie je tichý ani bez odberateľa. E-mail (core/notify,
//     §2.6) sa napojí na ten istý seam bez zmeny logiky.
//
// Vrstvenie (§4.5): core balík — importuje len stdlib. Store ani
// telemetry sa neimportujú: Store a meter prichádzajú cez seam-y QueueView
// a DepthGauge; adaptéry nasadzuje kompozičný koreň cmd/gnothective
// (rovnaký vzor ako RunOrbitSync a RunLokiPull).
//
// Chybová politika (precedent S3/S1: žiadny silent failure, žiadny crash):
// chyba dopytu = WARN a ďalší tik; KURZOR SA NEMENÍ, takže ďalší tik
// pokryje zmeškané okno — príchody sa stratia nikdy (presne tá istá
// filozofia ako watermark pri requirement). Ukončenie: zrušenie ctx → return v
// selecti (main spája workerov WaitGroup-om).
package triage

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// DefaultSupervisorInterval — perióda dohľadu, keď wiring neposkyne vlastnú.
// Rovnaká hodnota ako config.DefaultIngestInterval / ingest.DefaultSyncInterval
// (5 min, F-104/requirement norma): L5 nemá vlastnú normovanú periódu, takže sa
// drží priestablishenom worker ticku; produkčný wiring posiela
// config.Config.IngestInterval explicitne (30 min sustain okno rozlíši
// 6 tikmi, čo je dostatočné).
const DefaultSupervisorInterval = 5 * time.Minute

// QueueItem — jedna položka fronty v alerte (top-3 najstaršie nespracované).
//
// ID je reťazec (kanonický UUID text) zámerne: core nesmie importovať store
// ani pgtype (§4.5) a alert/payload potrebuje len čitateľné ID.
type QueueItem struct {
	ID          string
	Fingerprint string
	FirstSeen   time.Time
	Severity    string  // "" = severity_median je NULL (ešte neboli nálezy)
	Score       float64 // L4 priority_score; -1 = zatiaľ neskórované
}

// QueueSnapshot — jeden odčítaný stav fronty.
type QueueSnapshot struct {
	// Depth — položky čakajúce na investigáciu (state ∈ active|stale).
	Depth int
	// Arrivals — koľko položiek VSTÚPILO do fronty za okno (Since, Until].
	// Položky, nie delta hĺbky: výstup z fronty nesmie uberať príchody
	// (rýchlosť príchodov je veličina F-209, nie zmena hĺbky).
	Arrivals int
	// Oldest — najstaršie čakajúce položky (first_seen ASC), max Limit.
	Oldest []QueueItem
}

// QueueView — čítací seam nad Problem Store (adaptér v cmd).
//
// Odčítanie MUSÍ byť konzistentné voči oknu: Arrivals počíta store za
// (Since, Until], nie „od posledného ticku" v čase adaptera — inak by
// sa pri pomalom ticku príchody stratili alebo počítali dvakrát.
type QueueView interface {
	Snapshot(ctx context.Context, since, until time.Time, oldest int) (QueueSnapshot, error)
}

// ConcurrencySlider — seam na GNOT_MAX_CONCURRENT (config.RuntimeConfig ho
// splňuje bez importu configu: declaring only what is used).
type ConcurrencySlider interface {
	MaxConcurrent() int
}

// CapacityAlert — payload admin alertu (§2.2 L5: „čísla" v mailing-u).
type CapacityAlert struct {
	At      time.Time
	Message string

	QueueDepth     int
	DepthAtPrev    int // hĺbka pri predchádzajúcom odoslaní (0 = prvý alert)
	AlertNo        int // 1 = prvý alert, >1 = re-alert (dôkaz kadencie v logu)
	SustainedSince time.Time
	SustainedFor   time.Duration

	ArrivalRatePerHour float64
	ThroughputPerHour  float64
	MaxConcurrent      int
	AvgInvestHours     float64

	// ETA — odhad doohnania fronty; platí len ak HasETA (inak fronta
	// nerastie pomalšie, než ju zvládame — alert to povie otvorene).
	ETA    time.Time
	HasETA bool

	Oldest []QueueItem
}

// CapacityNotifier — odberateľ kapacitného alertu (e-mail/admin seam, requirementx).
// Nil je platný: supervisor píše WARN záznam sám, alert teda nie je tichý
// ani bez implementácie odosielania.
type CapacityNotifier interface {
	NotifyCapacity(ctx context.Context, a CapacityAlert)
}

// SupervisorDeps — montáž dohľadu. Povinné: Queue, Concurrency,
// AvgInvestigationHours > 0.
type SupervisorDeps struct {
	Queue       QueueView
	Concurrency ConcurrencySlider
	// AvgInvestigationHours — priemer dĺžky investigácie [h]
	// (GNOT_TRIAGE_AVG_INVESTIGATION_HOURS, default 20 min, F-209 B-5).
	AvgInvestigationHours float64

	Params   CapacityParams
	Notifier CapacityNotifier
	// Depth — úschovňa hĺbky pre gauge gnothective_queue_depth (nil = bez
	// metriky; supervisor funguje ďalej, hĺbku vidno v logu a alertoch).
	Depth    *DepthGauge
	Interval time.Duration // 0 → DefaultSupervisorInterval (5 min)
	// OldestLimit — koľko najstarších položiek sa berie do alertu
	// (0 → CapacityTopOldest = 3, F-209).
	OldestLimit int
	// Now — hodiny testu; nil → time.Now. Vstup, nie globálny stav
	// (deterministické testy, pitfall note).
	Now    func() time.Time
	Logger *slog.Logger
}

// RunCapacitySupervisor — ticker loop s imediálnym prvým tickom
// (tvar RunOrbitSync, orbitsync.go:93–146). Vráti sa po zrušení ctx.
//
// Chýbajúce povinné dependency = wiring chyba: worker sa ani nespustí a
// zaloguje ERROR (dohľad bez zdroja by klamal health).
func RunCapacitySupervisor(ctx context.Context, d SupervisorDeps) {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s, err := newSupervisor(d, logger)
	if err != nil {
		logger.Error("l5 supervisor: montáž neplatná — dohľad NEBEŽÍ",
			"avg_investigation_hours", d.AvgInvestigationHours, "error", err)
		return
	}
	interval := s.interval

	tick := func() {
		if obs, depth, ok := s.tick(ctx); ok {
			logger.Debug("l5 supervisor tick dokončený",
				"interval", interval.String(), "depth", depth,
				"arrival_rate_per_h", obs.ArrivalRatePerHour,
				"throughput_per_h", obs.ThroughputPerHour,
				"sustained", obs.Sustained)
		}
	}

	tick()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logger.Info("l5 supervisor: skončil (kontext zrušený)", "interval", interval.String())
			return
		case <-ticker.C:
			tick()
		}
	}
}

// supervisor — stav jedného behu (jeden goroutine ⇒ tracker ani brána
// nepotrebujú zámok; hĺbka pre gauge ide do atomic DepthGauge).
type supervisor struct {
	deps     SupervisorDeps
	log      *slog.Logger
	now      func() time.Time
	oldest   int
	interval time.Duration

	tracker *CapacityTracker
	gate    *CapacityAlertGate

	cursor time.Time // čas posledného zloženého okna príchodov
	alerts int       // koľkokrát sme alert poslali (AlertNo)
}

// newSupervisor — montáž + validácia povinných dependency. Chyba = wiring
// chyba (dohľad bez zdroja alebo s nedôveryhodným throughput by klamal
// health), nikdy prevádzkový stav. Extrahované z run-loopu, aby to testy
// mohli postaviť a tikať ručne (deterministický clock bez spánkov).
func newSupervisor(d SupervisorDeps, logger *slog.Logger) (*supervisor, error) {
	if d.Queue == nil || d.Concurrency == nil {
		return nil, fmt.Errorf("chýba queue alebo concurrency slider (queue_nil=%t, slider_nil=%t)",
			d.Queue == nil, d.Concurrency == nil)
	}
	if _, err := ThroughputPerHour(d.Concurrency.MaxConcurrent(), d.AvgInvestigationHours); err != nil {
		return nil, err
	}
	// Logger: explicitný parameter má prednosť, inak deps.Logger, inak
	// default. Bez tohto rebríčka by bol SupervisorDeps.Logger ticho
	// ignorovaný a testový supervisor by lil WARN na stderr (šum v CI).
	if logger == nil {
		logger = d.Logger
	}
	if logger == nil {
		logger = slog.Default()
	}
	interval := d.Interval
	if interval <= 0 {
		interval = DefaultSupervisorInterval
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	limit := d.OldestLimit
	if limit <= 0 {
		limit = CapacityTopOldest
	}
	return &supervisor{
		deps:     d,
		log:      logger,
		now:      now,
		oldest:   limit,
		interval: interval,
		tracker:  NewCapacityTracker(d.Params),
		gate:     NewCapacityAlertGate(d.Params),
	}, nil
}

// tick — jedno odčítanie + rozhodnutie. Návrat false = tik sa nepodaril
// (chyba dopytu alebo nedôveryhodný throughput): kurzor ostáva, ďalší tik
// pokryje aj toto okno (žiadna strata príchodov, žiadny alert z polovice
// odčítaných dát).
func (s *supervisor) tick(ctx context.Context) (Observation, int, bool) {
	now := s.now()
	if s.cursor.IsZero() {
		// prvý tik: okno (now, now] = žiadne príchody. Historické príchody
		// si nevynucujeme — EWMA bez okna nie je definovaná a F-209 chce
		// 30 min SÚVISLÉHO preťaženia merané od štartu dohľadu.
		s.cursor = now
	}

	snap, err := s.deps.Queue.Snapshot(ctx, s.cursor, now, s.oldest)
	if err != nil {
		s.log.Warn("l5 supervisor: odčítanie fronty zlyhalo (kurzor neposunutý, čakám ďalší tik)",
			"since", s.cursor.UTC().Format(time.RFC3339), "error", err)
		return Observation{}, 0, false
	}

	thr, err := ThroughputPerHour(s.deps.Concurrency.MaxConcurrent(), s.deps.AvgInvestigationHours)
	if err != nil {
		// Slider sa dal meniť za behu a jeho hodnota je validovaná pri
		// vstupe (SetMaxConcurrent) — toto je preto vnútorný rozpor, nie
		// prevádzkový stav: WARN a žiadny alert z nedôveryhodných čísel.
		s.log.Warn("l5 supervisor: throughput nie je vierohodný, tik preskakujem",
			"avg_investigation_hours", s.deps.AvgInvestigationHours,
			"max_concurrent", s.deps.Concurrency.MaxConcurrent(), "error", err)
		return Observation{}, 0, false
	}

	obs := s.tracker.Observe(now, snap.Arrivals, thr)
	// Kurzor posúvame až TERAZ: príchody za okno boli zložené do EWMA,
	// takže okno je consumed (pred týmto bodom by chyba okno zopakovala).
	s.cursor = now

	if s.deps.Depth != nil {
		s.deps.Depth.Set(int64(snap.Depth))
	}

	if !obs.Sustained {
		return obs, snap.Depth, true
	}
	if !s.gate.Allowed(now, snap.Depth) {
		// Preťaženie trvá, ale nie je zhoršené o +30 % alebo je < 30 min
		// od posledného alertu — zámerne TICHO (F-209: žiadny mail storm).
		// Debug hladina, lebo decision je viditeľné v predošlých alertoch.
		s.log.Debug("l5 supervisor: preťaženie trvá, re-alert bráneny (kadencia)",
			"depth", snap.Depth, "sustained_for", obs.SustainedFor.String(),
			"last_alert_at", s.lastAlertString())
		return obs, snap.Depth, true
	}

	s.alerts++
	a := s.buildCapacityAlert(now, snap, obs, thr)
	s.logCapacityAlert(a)

	if s.deps.Notifier != nil {
		s.deps.Notifier.NotifyCapacity(ctx, a)
	}
	// Stav sa zaznamená AŽ po odoslaní: pri zlyhaní notifikácie by
	// brána „zhltla" alert, ktorý nikam neodišiel (Record je commit, nie
	// pokus).
	s.gate.Record(now, snap.Depth)

	return obs, snap.Depth, true
}

// buildCapacityAlert — zloží CapacityAlert z odčítania a rozhodnutia:
// plné číslo, predchádzajúca hĺbka cez gate, ETA + text message podľa
// toho, či fronta doháňa alebo rastie (F-209).
func (s *supervisor) buildCapacityAlert(now time.Time, snap QueueSnapshot, obs Observation, thr float64) CapacityAlert {
	a := CapacityAlert{
		At:                 now,
		Message:            "gnothective nestíha — best-effort pokrytie nie je splnené, fronta sa doháňa (žiadne dáta neboli zahodené)",
		QueueDepth:         snap.Depth,
		DepthAtPrev:        s.prevDepth(),
		AlertNo:            s.alerts,
		SustainedSince:     obs.OverSince,
		SustainedFor:       obs.SustainedFor,
		ArrivalRatePerHour: obs.ArrivalRatePerHour,
		ThroughputPerHour:  thr,
		MaxConcurrent:      s.deps.Concurrency.MaxConcurrent(),
		AvgInvestHours:     s.deps.AvgInvestigationHours,
		Oldest:             snap.Oldest,
	}
	a.ETA, a.HasETA = CatchUpETA(now, snap.Depth, obs.ArrivalRatePerHour, thr)
	if a.HasETA {
		a.Message += "; ETA dohnania " + a.ETA.UTC().Format(time.RFC3339)
	} else {
		a.Message += "; fronta rastie rýchlejšie, ako ju zvládame — treba zvýšiť GNOT_MAX_CONCURRENT"
	}
	return a
}

// logCapacityAlert — admin alert: PRÍJEMCOM je človek, preto WARN (nie Info)
// a plné čísla. Záznam je dôkazom aj pri absentnom odosielacom seam-e.
func (s *supervisor) logCapacityAlert(a CapacityAlert) {
	s.log.Warn("l5 supervisor: KAPACITNÝ ALERT — fronta nestíha",
		"alert_no", a.AlertNo,
		"queue_depth", a.QueueDepth,
		"depth_at_previous_alert", a.DepthAtPrev,
		"sustained_since", a.SustainedSince.UTC().Format(time.RFC3339),
		"sustained_for", a.SustainedFor.String(),
		"arrival_rate_per_hour", a.ArrivalRatePerHour,
		"throughput_per_hour", a.ThroughputPerHour,
		"max_concurrent", a.MaxConcurrent,
		"avg_investigation_hours", a.AvgInvestHours,
		"eta", etaString(a),
		"oldest", a.Oldest,
		"message", a.Message)
}

func (s *supervisor) prevDepth() int {
	_, d := s.gate.LastSent()
	return d
}

func (s *supervisor) lastAlertString() string {
	at, _ := s.gate.LastSent()
	if at.IsZero() {
		return "-"
	}
	return at.UTC().Format(time.RFC3339)
}

func etaString(a CapacityAlert) string {
	if !a.HasETA {
		return "none"
	}
	return a.ETA.UTC().Format(time.RFC3339)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
