// Loki pull loop (F-101, §2.1).
//
// Normatívne parametre (žiadne čísla „z hlavy" — pravidlo #1)
//   - poll 30 s (F-101), okno watermark-1 min .. now (inkrementálne,
//     per-source watermark perzistentný v DB — E-11 ingest_source)
//   - backfill po reštarte/výpadku OD watermarku, chunkované ≤8 h (F-101),
//     nikdy skok na now — diery by zafalsifikovali recurrence_count a
//     median severity, na ktorých stojí tunovanie (§2.1)
//   - limit ≤4 000 riadkov na dotaz (F-101); prečerpanie → rekurzívne
//     sub-chunky 2 h → 1 h → 30 min (DS-04); ani 30-min sub-chunk nestačil →
//     ten sub-chunk sa VYNECHÁ, ale METRIKA + degradácia (nikdy ticho)
//   - watermark sa posúva len po úspešnom sub-chunku, v ROVNAKEJ transakcii
//     ako insert eventov (§DS-05 → exactly-once efekt)
//   - prázdny dotaz watermark NEMENÍ (AC requirement + §2.10 riadok Loki
//     meškajúce dáta by sa nikdy nedočítali)
//   - whitelist zdrojov = GNOT_INGEST_SOURCES (config.IngestSources, §4.3);
//     pridanie ďalšej inštancie = konfigurácia + label filter, nie zmena kódu
//
// Vrstvenie (§4.5): core balík — importuje len stdlib + domain.
// Perzistenciu (store) a metriky (otel) volá cez seam-y PullStore /
// TruncationRecorder / DegradationListener; implementácie nasadzuje
// kompozičný koreň cmd/gnothective (rovnaký vzor ako S2/S3 a RunOrbitSync).
//
// Chybová politika (žiadny silent failure, žiadny crash — precedent S3):
// každá chyba ticku/dotazu/zápisu = WARNING a ďalší tick; watermark ostal,
// takže ďalší tick okno zopakuje (at-least-once, dedup = unikátny index
// (ts, md5(raw::text))). Ukončenie: zrušenie ctx → loop sa vypne medzi
// sub-chunkmi (vrátane toho, že nedokončený backfill pokračuje až po
// watermark, nie od nuly).
package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

const (
	// DefaultPullInterval — perióda pollu (requirement, F-101: 30 s).
	// Konštantou tu (nie z configu) vedome: hodnota je viazaná normou, nie
	// ladením — config §4.3 nemá pre requirement env premennú (rovnaká úvaha ako
	// DefaultSyncInterval pri requirement).
	DefaultPullInterval = 30 * time.Second

	// DefaultPullOverlap — prekryt okna (watermark-1 min .. now): at-least-once,
	// duplicitu rieši dedup index (§2.1, F-102).
	DefaultPullOverlap = time.Minute

	// MaxChunkWindow — najširší jeden LogQL dotaz (F-101: 8 h).
	MaxChunkWindow = 8 * time.Hour
)

// subChunkLadder — rebríček sub-chunkov pri prečerpaní limitu riadkov
// (F-101 DS-04: 2 h → 1 h → 30 min rekurzívne). Posledný krok je
// zároveň mierou „už sa nedá krájať" → residual overflow.
var subChunkLadder = []time.Duration{2 * time.Hour, time.Hour, 30 * time.Minute}

// Window — polootvorené časové okno jedného dotazu [From, To).
type Window struct {
	From time.Time
	To   time.Time
}

// String — ladiaci tvar (ASCII, aby log ostal čitateľný aj v Loki).
func (w Window) String() string {
	return w.From.UTC().Format(time.RFC3339) + " .. " + w.To.UTC().Format(time.RFC3339)
}

// Dur — šírka okna.
func (w Window) Dur() time.Duration { return w.To.Sub(w.From) }

// F-101 atomicita: volajúci posúva watermark len za úspešne uložený sub-chunk
// (ChunkCommit → tá istá transakcia ako insert eventov).
//
// Watermark nulový = NULL v DB (E-11): SEMINUJEME now-overlap, nikdy nie now.
// Skok na now by pri backfilli po výpadku preskočil celú históriu = tichá
// diera, ktorá zafalsifikuje recurrence_count aj median severity (§2.1).
// overlap <= 0 → DefaultPullOverlap (1 min).
func PullWindow(watermark, now time.Time, overlap time.Duration) Window {
	if overlap <= 0 {
		overlap = DefaultPullOverlap
	}
	if watermark.IsZero() {
		return Window{From: now.Add(-overlap), To: now}
	}
	from := watermark.Add(-overlap)
	if from.After(now) {
		from = now
	}
	return Window{From: from, To: now}
}

// SplitChunks - rozdelí okno na kúsky dĺžky <= chunkMax (F-101 chunking + DS-04).
//
// Deterministické a úplné: n = ceil(dur/chunkMax), krok = dur/n, posledný kus
// dotiahne presne na To. Vlastnosti (testované): súvislosť (koniec kusu =
// začiatok ďalšieho → žiadna diera, žiadne prekrytie), každý kus <= chunkMax,
// zjednotenie kusov = pôvodné okno. Prázdne/zvrátené okno → žiadne kusy.
func SplitChunks(w Window, chunkMax time.Duration) []Window {
	d := w.Dur()
	if d <= 0 {
		return nil
	}
	if chunkMax <= 0 {
		chunkMax = MaxChunkWindow
	}
	if d <= chunkMax {
		return []Window{w}
	}
	n := int((d + chunkMax - 1) / chunkMax)
	step := d / time.Duration(n)
	out := make([]Window, 0, n)
	start := w.From
	for i := 0; i < n; i++ {
		end := start.Add(step)
		if i == n-1 {
			end = w.To
		}
		out = append(out, Window{From: start, To: end})
		start = end
	}
	return out
}

// nextSplit — veľkosť sub-chunku pre okno w: prvý krok rebríčka 2 h → 1 h →
// 30 min, ktorý je OSTRO menší ako w. Žiadny taký krok (w ≤ 30 min) =
// rebríček vyčerpaný → volajúci rieši residual overflow (nikdy ticho).
func nextSplit(w Window) (time.Duration, bool) {
	for _, step := range subChunkLadder {
		if w.Dur() > step {
			return step, true
		}
	}
	return 0, false
}

// SourceState — stav zdroja z E-11 ingest_source (whitelist + watermark).
type SourceState struct {
	Name        string
	Enabled     bool
	LabelFilter string
	// Watermark — nulový time.Time = SQL NULL (zdroj sa ešte nečerpal).
	Watermark time.Time
}

// ChunkCommit — atomický zápis jedného sub-chunku (§DS-05).
//
// Adaptér v cmd MUSÍ insert eventov a posun watermarku vykonať v JEDNEJ
// transakcii: reštart medzi nimi by buď zahasil dáta (watermark bez insertu),
// alebo spôsobil opakovaný read (insert bez watermarku) — oboje je diera.
type ChunkCommit struct {
	Source   string
	Window   Window
	Events   []domain.OrbitEvent
	PolledAt time.Time
	// Advance — true = watermark posunúť na Watermark; false = watermark sa
	// NEMENÍ (prázdny dotaz), adaptér obnoví len last_poll_at.
	Advance bool
	// Watermark — hodnota na zápis: pri Advance=newý koniec okna, pri
	// !Advance=súčasná hodnota (forward-only guard v repo_ingest.go).
	Watermark time.Time
	// HasWatermark — false = v DB je zatiaľ NULL (niekam sme ešte neposunuli).
	HasWatermark bool
}

// PullStore — perzistenčný seam pull loopu (kompozičný koreň cmd dodáva
// adaptér na store.Repos; core nesmie importovať store, §4.5).
type PullStore interface {
	// LoadSource — watermark + label filter zdroja. Neexistujúci zdroj je
	// chyba (nie tichý preskoč): bez riadka E-11 nemá kde watermark žiť.
	LoadSource(ctx context.Context, name string) (SourceState, error)
	// CommitChunk — eventy + watermark v jednej tx (DS-05).
	CommitChunk(ctx context.Context, c ChunkCommit) error
}

// TruncationRecorder — seam na počítadlo krátených riadkov
// (gnothective_ingest_truncated_lines_total, F-702). core vedome neimportuje
// otel: adaptér v cmd zabalí telemetry.Metrics.IngestTruncatedLinesTotal.
type TruncationRecorder interface {
	RecordTruncated(ctx context.Context, source string, lines int64)
}

// Degradation — vedomá degradácia ingestu (§2.10, riadok Loki
// „ingest sa pozastaví; watermark sa neposúva ... degradácia reportovaná").
type Degradation struct {
	Source  string
	Window  Window
	Skipped int64 // spodný odhad zahozených riadkov (strop dotazu)
	At      time.Time
	Reason  string
}

// DegradationListener — seam pre odber degradácií. requirement (dependency registry)
// sa na ne napojí; zatiaľ stačí, že main nič neposlúcha — WARN log píše loop
// vždy, degradácia teda nie je tichá ani bez odberateľa.
type DegradationListener interface {
	Degraded(ctx context.Context, d Degradation)
}

// LagReporter — seam pre vekosť watermarku zdroja (ingest lag). core nesmie
// importovať otel (§4.5): hodnotu spotrebuje kompozičný koreň, ktorý
// ju nacachuje a odovzdá async callbacku gauge
// gnothective_ingest_lag_seconds (label source) pri scrape — rovnaký vzor
// ako queue_depth (cmd/gnothective/capacity.go). Meranie slúži na Q-101
// (ingest lag < 1 min) a alert pri > 60 s.
type LagReporter interface {
	ReportLag(ctx context.Context, source string, lag time.Duration)
}

// EffectiveLabelFilter — pravidlo efektívneho environment filtra zdroja
// (#342): NEprázdny DB override (ingest_source.loki_label_filter) má prednosť
// pred config filtrom z GNOT_INGEST_SOURCES; prázdne obe = zdroj bez filtra
// (v non-local-dev nasadení to RunLokiPull odmietne — D1).
func EffectiveLabelFilter(dbFilter, configFilter string) string {
	if f := strings.TrimSpace(dbFilter); f != "" {
		return f
	}
	return strings.TrimSpace(configFilter)
}

// PullDeps — montáž pull loopu. Povinné: Fetcher, Store, aspoň jeden zdroj.
type PullDeps struct {
	Fetcher  LokiFetcher
	Store    PullStore
	Sources  []string      // whitelist z GNOT_INGEST_SOURCES (config.Config.IngestSources)
	Interval time.Duration // 0 → DefaultPullInterval (30 s, F-101)
	Overlap  time.Duration // 0 → DefaultPullOverlap (1 min, F-101)
	// SourceFilters — label filter prostredia na zdroj z GNOT_INGEST_SOURCES
	// (`meno:filter`, #342); chýbajúci kľúč = zdroj bez config filtra. DB
	// override má prednosť (EffectiveLabelFilter).
	SourceFilters map[string]string
	// DeployLocalDev — GNOT_DEPLOY_ENV == "local-dev" (#342 D1): jediná
	// výnimka, kedy smie ingest bežať bez environment filtra.
	DeployLocalDev bool
	Recorder       TruncationRecorder
	Degraded       DegradationListener
	// Lag — voliteľný odberateľ vekosti watermarku (Q-101).
	// Nil-safe kontrakt: loop meria len keď je seam nastavený a watermark
	// nie je nulový; bez neho tick beží rovnako (ingest nesmie závisieť od
	// toho, či je metrika napojená).
	Lag LagReporter
	// Now — hodiny testu; nil → time.Now. Vstup, nie globálny stav:
	// deterministické testy oknovej matematiky (pitfall note).
	Now    func() time.Time
	Logger *slog.Logger
}

// TickStats — počítadlá jedného ticku (test akceptačných kritérií + debug).
type TickStats struct {
	Sources   int   // zdrojov obslúžených (whitelist a enabled)
	Queries   int   // LogQL dotazov odvysielaných
	Rows      int64 // riadkov napísaných do DB (súčet sub-chunkov)
	Committed int   // sub-chunkov uložených
	Skipped   int   // sub-chunkov po vyčerpaní rebríčka (degradácia)
	// Truncated — ODHAD riadkov za stropom, ktoré nikdy neprišli (residual
	// overflow, LokiMaxRows ako konzervatívny spodný odhad — F-101 DS-04).
	Truncated int64
	// TruncatedLines — SKUTOČNÝ počet salvagovaných riadkov (256 KB strop,
	// F-103/requirement). Line-level meranie má prednosť pred odhadom: tieto riadky
	// reálne prišli a uložili sa s príznakom truncated.
	TruncatedLines int64
	Watermarks     int // koľkokrát sme watermark posunuli
}

// RunLokiPull — ticker loop s imediálnym prvým tickom (tvar RunOrbitSync,
// orbitsync.go:93–146): hneď pri štarte, potom každý interval, vráti sa po
// zrušení ctx. Fetcher/Store sú povinné — nil je wiring chyba: worker sa ani
// nespustí a zaloguje ERROR (naprázdno tikajúci ingest by klamal health).
func RunLokiPull(ctx context.Context, d PullDeps) {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if d.Fetcher == nil || d.Store == nil {
		logger.Error("ingest pull: chýba fetcher alebo store — pull NEBEŽÍ",
			"fetcher_nil", d.Fetcher == nil, "store_nil", d.Store == nil)
		return
	}
	// #342 + prázdna whitelist: bez zdroja alebo bez environment filtra pull NEBEŽÍ.
	if !pullStartGate(ctx, d, logger) {
		return
	}

	interval := d.Interval
	if interval <= 0 {
		interval = DefaultPullInterval
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}

	p := &puller{deps: d, log: logger, now: now}

	tick := func() {
		st := p.run(ctx, now())
		logger.Debug("ingest pull tick dokončený",
			"interval", interval.String(), "sources", st.Sources, "queries", st.Queries,
			"rows", st.Rows, "committed", st.Committed, "skipped", st.Skipped,
			"truncated_lines", st.TruncatedLines, "skipped_estimate", st.Truncated,
			"watermarks", st.Watermarks)
	}

	tick()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logger.Info("ingest pull: skončil (kontext zrušený)", "interval", interval.String())
			return
		case <-ticker.C:
			tick()
		}
	}
}

// pullStartGate — štartové podmienky pull loopu: aspoň jeden zdroj a každý
// zdroj s efektívnym environment filtrom (#342 D1). Vráti false a zaloguje
// ERROR, keď pull nesmie začať; prvý tick by práve tú chybu zapísal do E-01.
func pullStartGate(ctx context.Context, d PullDeps, logger *slog.Logger) bool {
	if len(d.Sources) == 0 {
		// Prázdna whitelist = ingest by tikal naprázdno: explicitne ERROR,
		// nie tichý chod (GNOT_INGEST_SOURCES je povinná §4.3 defaultou).
		logger.Error("ingest pull: prázdna whitelist zdrojov — pull NEBEŽÍ (skontroluj GNOT_INGEST_SOURCES)")
		return false
	}
	if err := ensureSourceFilters(ctx, d, logger); err != nil {
		logger.Error("ingest pull: environment filter zdroja chýba — pull NEBEŽÍ", "error", err)
		return false
	}
	return true
}

// ensureSourceFilters — štartová validácia efektívneho environment filtra
// (#342 D1) a INFO riadok so selektorom, ktorý ingest reálne posiela. Zdroj
// bez filtra mimo local-dev vráti chybu s menom zdroja aj s nápravou;
// volajúci ju zaloguje a pull nespustí (žiadny tichý chod — práve ticho
// skrylo, že local-dev findings tiekli do triage).
func ensureSourceFilters(ctx context.Context, d PullDeps, logger *slog.Logger) error {
	missing := make([]string, 0, len(d.Sources))
	for _, name := range d.Sources {
		effective := d.SourceFilters[name]
		if src, err := d.Store.LoadSource(ctx, name); err != nil {
			// Riadok E-11 ešte neexistuje alebo sa nedá čítať: platí config
			// filter. Validácia nesmie spadnúť na DB chybe, ktorú tick aj tak
			// rieši WARN-om (a pri absencii riadka ho adaptér zriadi).
			logger.Warn("ingest pull: stav zdroja pri štartovej validácii filtra nedostupný (platí config filter)",
				"source", name, "error", err)
		} else {
			effective = EffectiveLabelFilter(src.LabelFilter, effective)
		}
		logger.Info("ingest pull: efektívny environment filter zdroja",
			"source", name, "label_filter", effective, "query", LokiQueryWith(effective))
		if effective == "" && !d.DeployLocalDev {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("zdroj(e) %s bez environment filtra: nastav GNOT_INGEST_SOURCES=%s:deployment_environment_name=\"dev\" alebo vyplň ingest_source.loki_label_filter; výnimkou je len GNOT_DEPLOY_ENV=local-dev",
		strings.Join(missing, ", "), missing[0])
}

// puller — jeden beh ticku (žiadny zdieľaný stav: loop je jeden goroutine,
// štatistiky preto nepotrebujú mutex).
type puller struct {
	deps PullDeps
	log  *slog.Logger
	now  func() time.Time
}

func (p *puller) overlap() time.Duration {
	if p.deps.Overlap > 0 {
		return p.deps.Overlap
	}
	return DefaultPullOverlap
}

// run — jeden tick: každému whitelistanému zdroju vlastné okno od jeho
// watermarku. Chyba zdroja zastaví len toho zdroja (ďalší tick pokračuje
// nie loop — mikroslužba musí prežiť výpadok Loki (§2.10).
func (p *puller) run(ctx context.Context, now time.Time) TickStats {
	var st TickStats
	for _, name := range p.deps.Sources {
		if err := ctx.Err(); err != nil {
			p.log.Info("ingest pull: ukončujem uprostred ticku (kontext zrušený)",
				"source", name, "error", err)
			break
		}
		p.pullSource(ctx, name, now, &st)
	}
	return st
}

// pullSource — jeden zdroj v ticku (F-101): načítaj stav → zmeraj lag →
// vyčerpaj okno po ≤8 h kusoch. Chýbajúci/zakázaný zdroj sa preskakuje; chyba
// kusu okna (už zalogovaná v window) prerušuje LEN tento zdroj — watermark
// ostal, takže ďalší tick okno zopakuje (at-least-once, žiadna diera).
func (p *puller) pullSource(ctx context.Context, name string, now time.Time, st *TickStats) {
	src, err := p.deps.Store.LoadSource(ctx, name)
	if err != nil {
		p.log.Warn("ingest pull: zdroj sa nedá načítať (watermark nedostupný), preskakujem",
			"source", name, "error", err)
		return
	}
	if !src.Enabled {
		p.log.Debug("ingest pull: zdroj zakázaný (enabled=false), preskakujem", "source", name)
		return
	}
	st.Sources++

	// Vekosť watermarku = ingest lag (Q-101 < 1 min).
	// Meriame hneď po overení zdroja, teda PRED dotazom: lag rastie aj
	// počas výpadku Loki a práve teraz ho alert (> 60 s) potrebuje vidieť.
	// Nulový watermark = zdroj ešte nikdy nečerpaný → NEhlásime nič:
	// žiadny falošný "healthy 0" pre nikdy nečerpaný zdroj (bez watermarku
	// nie je čo merať, je to neznámy stav, nie zdravá nula).
	if !src.Watermark.IsZero() && p.deps.Lag != nil {
		p.deps.Lag.ReportLag(ctx, src.Name, now.Sub(src.Watermark))
	}

	// Backfill/kumulované okno krájame bez výnimky na ≤8 h kusy (F-101:
	// 8 h JE strop okna, nielen reakcia na orezanú odpoveď — inak by 30-h
	// watermark po výpadku išiel jedným 30-h dotazom a zodvihol
	// kardinalitu/queueTime, pred čím varuje §2.1).
	w := PullWindow(src.Watermark, now, p.overlap())
	for _, chunk := range SplitChunks(w, MaxChunkWindow) {
		if err := p.window(ctx, src, chunk, st); err != nil {
			// Chybu sme už zalogovali pri zdroji; watermark ostal → ďalší
			// tick okno zopakuje od watermarku (at-least-once, žiadna diera).
			return
		}
	}
}

// window — vyčerpanie jedného okna (rekurzia sub-chunkmi, F-101 DS-04):
//
//	dotaz → !truncated           → commit
//	       → truncated + krájať  → rekurzia na sub-chunkoch
//	       → truncated + rebríček vyčerpaný → metrika + degradácia + commit (časť)
//
// Watermark sa posúva len za úspešne uložený sub-chunk (DS-05), prázdny
// dotaz ho neposunie (AC requirement).
func (p *puller) window(ctx context.Context, src SourceState, w Window, st *TickStats) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	res, err := p.deps.Fetcher.FetchWindow(ctx, WindowQuery{
		From:        w.From,
		To:          w.To,
		LabelFilter: src.LabelFilter,
		Limit:       LokiMaxRows,
	})
	st.Queries++
	if err != nil {
		p.log.Warn("ingest pull: loki dotaz zlyhal (watermark neposunutý, čakám ďalší tick)",
			"source", src.Name, "window", w.String(), "error", err)
		return err
	}

	if res.Truncated {
		if step, ok := nextSplit(w); ok {
			p.log.Warn("ingest pull: okno prečerpalo limit riadkov, krájam na sub-chunky",
				"source", src.Name, "window", w.String(), "rows", res.Rows,
				"limit", LokiMaxRows, "sub_chunk", step.String())
			for _, sub := range SplitChunks(w, step) {
				if err := p.window(ctx, src, sub, st); err != nil {
					return err
				}
			}
			return nil
		}
		// Rebríček 2 h → 1 h → 30 min vyčerpaný: riadky nad limit NEZAHODÍME
		// ticho — počítadlo + degradácia + WARN (F-101 DS-04). Uložíme to, čo
		// Loki dal, a posunieme watermark: inak by sa ten istý nevyriešiteľný
		// sub-chunk opakoval každý tick a ingest by sa zasekol (lag by rástol
		// do nekonečna — čo je horší výsledok ako deklarovaná degradácia).
		p.recordTruncation(ctx, src.Name, w, res, st)
	}

	return p.commit(ctx, src, w, res, st)
}

// commit — seam zápis sub-chunku (DS-05: eventy + watermark v jednej tx).
func (p *puller) commit(ctx context.Context, src SourceState, w Window, res WindowResult, st *TickStats) error {
	advance := res.Rows > 0
	c := ChunkCommit{
		Source:       src.Name,
		Window:       w,
		Events:       res.Events,
		PolledAt:     p.now(),
		Advance:      advance,
		Watermark:    w.To,
		HasWatermark: !src.Watermark.IsZero(),
	}
	if !advance {
		// Prázdny dotaz: watermark NEMENÍME (AC requirement; §2.10 — Loki
		// meškané by skorý watermark znamenal trvalú dieru). Adaptér obnoví
		// len last_poll_at; pri NULL watermark riadok nezasievame (seednutie
		// patrí až k prvému úspešnému odčerpaniu).
		c.Watermark = src.Watermark
	}

	if err := p.deps.Store.CommitChunk(ctx, c); err != nil {
		p.log.Warn("ingest pull: zápis sub-chunku zlyhal (watermark neposunutý, čakám ďalší tick)",
			"source", src.Name, "window", w.String(), "events", len(res.Events), "error", err)
		return err
	}

	st.Committed++
	st.Rows += int64(res.Rows)
	if advance {
		st.Watermarks++
	}
	// Line-level počítanie krátených riadkov (requirement, plan D2): salvage riadok
	// má známy presný počet — gnothective_ingest_truncated_lines_total žerie
	// skutočné počty, nie odhad okna. Odhad LokiMaxRows (recordTruncation)
	// ostáva LEN pre residual overflow, ktorého riadky nikdy neprišli a ich
	// počet zistiť nie je. Obe cesty sčítávajú do toho istého kontraktového
	// počítadla a žiadny riadok sa nepočíta dvakrát: salvage počítame z
	// uložených riadkov, overflow z riadkov ZA stropom (disjunktné množiny).
	//
	// Meriame AŽ po úspešnom commite: pri zlyhaní sa sub-chunk zopakuje
	// ďalším tickom a počítadlo by inak narástol dvakrát (metrika musí
	// ostať korektná aj pri at-least-once replayi).
	if res.TruncatedLines > 0 {
		st.TruncatedLines += res.TruncatedLines
		if p.deps.Recorder != nil {
			p.deps.Recorder.RecordTruncated(ctx, src.Name, res.TruncatedLines)
		}
		p.log.Warn("ingest pull: skrátené riadky (256 KB strop) uložené salvage cestou s príznakom truncated — nikdy tiché zahodenie",
			"source", src.Name, "window", w.String(), "truncated_lines", res.TruncatedLines,
			"rows", res.Rows)
	}
	p.log.Debug("ingest pull: sub-chunk uložený",
		"source", src.Name, "window", w.String(), "events", len(res.Events),
		"advance", advance, "watermark", c.Watermark.UTC().Format(time.RFC3339),
		"truncated_lines", res.TruncatedLines)
	return nil
}

// recordTruncation — residual overflow (F-101 DS-04): počítadlo + degradácia.
//
// Skutočný počet zahozených riadkov nepoznáme — Loki nám dal prvých `limit`
// a nehlási zvyšok. LokiMaxRows je preto KONZERVATÍVNY spodný odhad: metrika
// slúži ako signál na alert (Orbit dump / retro-výpadok záťaže), nie ako
// fakturácia presného množstva.
//
// JE TO FALLBACK meranie: kde je k dispozícii line-level počet (salvage
// riadky v WindowResult.TruncatedLines, merané v commit), má VŽDY prednosť
// skutočný počet pred týmto odhadom (plan D2). Obe cesty sa nekrížia —
// odhad počíta riadky ZA stropom, line-level počíta tie, čo prišli.
func (p *puller) recordTruncation(ctx context.Context, source string, w Window, res WindowResult, st *TickStats) {
	const est = int64(LokiMaxRows)
	st.Skipped++
	st.Truncated += est

	if p.deps.Recorder != nil {
		p.deps.Recorder.RecordTruncated(ctx, source, est)
	}
	d := Degradation{
		Source:  source,
		Window:  w,
		Skipped: est,
		At:      p.now(),
		Reason:  "loki_limit_exhausted_subchunk_ladder",
	}
	if p.deps.Degraded != nil {
		p.deps.Degraded.Degraded(ctx, d)
	}

	p.log.Warn("ingest pull: DEGRADÁCIA — sub-chunk prečerpal limit aj po rebríčku 2h→1h→30min, riadky nad limit boli vynechané (nikdy tiché zahodenie)",
		"source", source, "window", w.String(), "rows_kept", res.Rows,
		"limit", LokiMaxRows, "skipped_estimate", est,
		"streams", res.Streams, "stream_hint", strings.TrimSpace(res.StreamHint))
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: EffectiveLabelFilter, ensureSourceFilters, pullStartGate — fail-loud bez filtra mimo local-dev)
