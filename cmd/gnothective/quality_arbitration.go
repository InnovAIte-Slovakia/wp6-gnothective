package main

// Slepa arbitracia v produkcnom procese — cmd adaptéry api seamov
// review finding S5). Api vrstva deklaruje seamy u seba (QualityArbitrationReadProvider/
// QualityArbitrationRunProvider) a NESMIE importovať store ani qualityreplay
// (§4.5); kompozičný koreň preto nasadzuje tieto adaptéry nad
// store.ArbitrationRepository (čítanie) a arbitrážnu pipeline (beh).
//
// Dve schopnosti, jeden stav:
//   - čítanie (AK-1): Latest mapuje ArbitrationRow → api.QualityArbitrationInfo
//     (jsonb polia ostávajú verbatim bajty — store ich neinterpretuje a api ich
//     len preposiela), RunStatus vracia snapshot trackerа.
//   - trigger (AK-2): StartRun prijme beh SYNCHRÓNNE (validácia korpusu +
//     jednorazovosť) a beží ASYNCHRÓNNE v gorutine nad lifecycle ctx servera,
//     nie nad request ctx (request by beh zrušil pri odoslaní odpovede).
//
// JEDNORAZOVOSŤ (single-flight): tracker je in-memory mutex stav jedného
// procesu. Predpokladá sa JEDNA replika backendu (rovnaký predpoklad ako
// in-memory inventár flows, docs: read-model v1). Pri viacerých replikách by
// každá mala vlastný tracker a dva behy by sa mohli prekryť — to je vedomé
// obmedzenie, nie tichá vlastnosť: DB upsert na (corpus_digest, scope, model)
// by meranie prepísal, preto sa beh nesmie spúšťať z viacerých replík naraz.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// qualityArbitrationStatusAccepted — 200 telo triggera (reprocess
	// precedens: sync prijatie, beh pokračuje v adaptéri).
	qualityArbitrationStatusAccepted = "accepted"
	// qualityArbitrationSpotCheck — podiel deterministického human spot-checku;
	// rovnaký default ako CLI arbitrate --spot-check (0.2). Beh z API nesmie
	// ticho vypnúť ľudskú vzorku (EU AI Act Art. 14 stopa).
	qualityArbitrationSpotCheck = 0.2
)

// qualityArbitrationTracker — in-memory stav triggera (beží? kedy/kto? posledná
// chyba?). Mutex chráni súbežný GET (RunStatus) počas behu. Single-replica
// predpoklad — viď hlavičku súboru.
type qualityArbitrationTracker struct {
	mu        sync.Mutex
	running   bool
	startedAt time.Time
	startedBy string
	lastError string
}

// newQualityArbitrationTracker — prázdny stav (žiadny beh ešte nebežal:
// started_at = null, nie vymyslený čas).
func newQualityArbitrationTracker() *qualityArbitrationTracker {
	return &qualityArbitrationTracker{}
}

// begin — pokus o prevzatie behu; false = beh už beží (409). Úspech nastaví
// started_at/started_by a vyčistí poslednú chybu (nový beh začína čistý).
func (t *qualityArbitrationTracker) begin(actor string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		return false
	}
	t.running = true
	t.startedAt = now.UTC()
	t.startedBy = actor
	t.lastError = ""
	return true
}

// finish — ukončenie behu; chyba sa pamätá pre GET (run.last_error), aby
// klient videl zlyhanie bez čítania logov.
func (t *qualityArbitrationTracker) finish(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.running = false
	if err != nil {
		t.lastError = err.Error()
	}
}

// status — snapshot pre GET (kópia, žiadny zdieľaný pointer do trackerа).
func (t *qualityArbitrationTracker) status() api.QualityArbitrationRunStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := api.QualityArbitrationRunStatus{
		Running:   t.running,
		StartedBy: t.startedBy,
		LastError: t.lastError,
	}
	if !t.startedAt.IsZero() {
		startedAt := t.startedAt
		out.StartedAt = &startedAt
	}
	return out
}

// qualityArbitrationReadAdapter — čítací seam (AK-1) nad store repozitárom.
// Bezstavový (repo + zdieľaný tracker); mapovanie chýb: store.ErrNotFound →
// api.ErrQualityArbitrationNotFound (404), ostatné sa vracajú nezmenené (500).
type qualityArbitrationReadAdapter struct {
	repo    store.ArbitrationRepository
	tracker *qualityArbitrationTracker
}

// newQualityArbitrationReadAdapter — konštrukcia čítacieho adaptéra.
func newQualityArbitrationReadAdapter(repo store.ArbitrationRepository,
	tracker *qualityArbitrationTracker) *qualityArbitrationReadAdapter {
	return &qualityArbitrationReadAdapter{repo: repo, tracker: tracker}
}

// Latest — najnovší beh (prázdny corpusDigest = bez filtra).
func (a *qualityArbitrationReadAdapter) Latest(ctx context.Context,
	corpusDigest string) (api.QualityArbitrationInfo, error) {
	row, err := a.repo.GetLatestArbitration(ctx, corpusDigest)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.QualityArbitrationInfo{}, api.ErrQualityArbitrationNotFound
		}
		return api.QualityArbitrationInfo{}, fmt.Errorf("quality arbitration: latest run: %w", err)
	}
	return qualityArbitrationInfo(row), nil
}

// RunStatus — stav triggera (beží? kedy/kto? posledná chyba?).
func (a *qualityArbitrationReadAdapter) RunStatus() api.QualityArbitrationRunStatus {
	return a.tracker.status()
}

// qualityArbitrationInfo — priame mapovanie riadku na api jazyk. jsonb polia
// (counts/spot_check/entries) sa NEDEKÓDUJÚ — api ich emituje verbatim.
func qualityArbitrationInfo(row store.ArbitrationRow) api.QualityArbitrationInfo {
	return api.QualityArbitrationInfo{
		ID:              row.ID,
		CreatedAt:       row.CreatedAt,
		CorpusDigest:    row.CorpusDigest,
		Scope:           row.Scope,
		Model:           row.Model,
		SchemaVersion:   row.SchemaVersion,
		M1a:             row.M1a,
		M1b:             row.M1b,
		M8:              row.M8,
		FalseProvenIDs:  row.FalseProvenIDs,
		MissedProvenIDs: row.MissedProvenIDs,
		Counts:          json.RawMessage(row.Counts),
		ParseErrors:     row.ParseErrors,
		BlindnessNote:   row.BlindnessNote,
		SpotCheck:       json.RawMessage(row.SpotCheck),
		Entries:         json.RawMessage(row.Entries),
		Actor:           row.Actor,
		Note:            row.Note,
	}
}

// qualityArbitrationRunFunc — spustenie protokolu (test seam: fake beh bez
// live LLM; default = Corpus.Arbitrate).
type qualityArbitrationRunFunc func(ctx context.Context, corpus *qualityreplay.Corpus,
	model qualityreplay.ArbiterModel, opts qualityreplay.ArbitrateOptions) (qualityreplay.ArbitrateResult, error)

// qualityArbitrationPersistFunc — uloženie výsledku (test seam: fake DB;
// default = arbitrationRowFromResult + store.SaveArbitration).
type qualityArbitrationPersistFunc func(ctx context.Context, result qualityreplay.ArbitrateResult, actor string) error

// qualityArbitrationRunWiring — konštrukčné vstupy run adaptéra (sonar S107:
// zoskupenie namiesto dlhého parametrového zoznamu).
type qualityArbitrationRunWiring struct {
	cfg          config.Config
	log          *slog.Logger
	lifecycleCtx context.Context
	tracker      *qualityArbitrationTracker
	repo         store.ArbitrationRepository
}

// qualityArbitrationRunAdapter — mutačný seam (AK-2): sync prijatie +
// asynchrónny beh. Polia run/persist/loadCorpus/newArbiter/now sú injektovateľné
// seamy — testy bežia hermeticky (žiadny live LLM, žiadna DB).
type qualityArbitrationRunAdapter struct {
	cfg          config.Config
	log          *slog.Logger
	lifecycleCtx context.Context
	tracker      *qualityArbitrationTracker

	loadCorpus func(dir string) (*qualityreplay.Corpus, error)
	newArbiter func(model string, maxTokens int, reasoningEffort string) (qualityreplay.ArbiterModel, error)
	run        qualityArbitrationRunFunc
	persist    qualityArbitrationPersistFunc
	now        func() time.Time
}

// newQualityArbitrationRunAdapter — produkčná konštrukcia: reálny loader
// korpusu, reálny arbiter (rovnaká konštrukcia ako CLI arbitrate), reálny
// protokol a reálna perzistencia; lifecycle ctx = signálový ctx servera.
func newQualityArbitrationRunAdapter(w qualityArbitrationRunWiring) *qualityArbitrationRunAdapter {
	return &qualityArbitrationRunAdapter{
		cfg:          w.cfg,
		log:          w.log,
		lifecycleCtx: w.lifecycleCtx,
		tracker:      w.tracker,
		loadCorpus:   qualityreplay.LoadCorpus,
		newArbiter:   newArbiterModel,
		run: func(ctx context.Context, corpus *qualityreplay.Corpus,
			model qualityreplay.ArbiterModel,
			opts qualityreplay.ArbitrateOptions) (qualityreplay.ArbitrateResult, error) {
			return corpus.Arbitrate(ctx, model, opts)
		},
		persist: qualityArbitrationPersister(w.repo),
		now:     time.Now,
	}
}

// StartRun — sync prijatie behu. Poradie: validácia korpusu (503) → defaulty
// (model/scope/budgety) → jednorazovosť (409) → detach gorutina nad lifecycle
// ctx (NIE request ctx — request by beh zrušil pri odoslaní odpovede).
func (a *qualityArbitrationRunAdapter) StartRun(_ context.Context,
	in api.QualityArbitrationRunInput) (api.QualityArbitrationAccepted, error) {
	corpus, err := a.loadCorpusSync()
	if err != nil {
		return api.QualityArbitrationAccepted{}, api.ErrQualityArbitrationCorpusUnavailable
	}
	model := strings.TrimSpace(in.Model)
	if model == "" {
		model = a.cfg.ArbiterModel
	}
	// scope validuje api handler (400), tu je len preklad na doménový typ;
	// neplatná hodnota by bola programová chyba volajúceho → 500 bez detailu.
	scope, err := qualityreplay.ParseArbitrateScope(in.Scope)
	if err != nil {
		return api.QualityArbitrationAccepted{}, fmt.Errorf("quality arbitration: scope: %w", err)
	}
	// max_tokens/reasoning_effort: rovnaké pravidlá ako CLI (viable config
	// FCT-2026-1024-005; reasoning modely minú budget na reasoning pri veľkých
	// feedoch korpusu v2 → finish_reason=length s prázdnym contentom).
	maxTokens, err := resolveArbitrateMaxTokens()
	if err != nil {
		return api.QualityArbitrationAccepted{}, fmt.Errorf("quality arbitration: %w", err)
	}
	arbiter, err := a.newArbiter(model, maxTokens, resolveArbitrateReasoningEffort())
	if err != nil {
		return api.QualityArbitrationAccepted{}, fmt.Errorf("quality arbitration: arbiter: %w", err)
	}
	if !a.tracker.begin(in.Actor, a.now()) {
		return api.QualityArbitrationAccepted{}, api.ErrQualityArbitrationRunning
	}
	digest := corpus.Digest()
	go a.execute(corpus, arbiter, model, scope, in.Actor) // #nosec G118 -- beh je zámerne odpojený od request ctx: request by ho zrušil pri odoslaní odpovede (kontrakt AK-2 „synchronne prijatý, pokračuje v adaptéri", komentár vyššie). Koreň behu je lifecycle ctx servera (a.lifecycleCtx); context.Background() v execute je len nil-fallback pre single-binary/test cesty. Trace sa na request viazať NESMIE — G118 je false positive pre tento zámerný detach (kultúra 97826f1)
	return api.QualityArbitrationAccepted{
		Status:       qualityArbitrationStatusAccepted,
		Model:        model,
		CorpusDigest: digest,
	}, nil
}

// loadCorpusSync — korpus sa načíta SYNCHRÓNNE (digest do odpovede + fail-fast
// 503), takže Accepted nesie odtlačok skutočne použitého korpusu.
func (a *qualityArbitrationRunAdapter) loadCorpusSync() (*qualityreplay.Corpus, error) {
	dir := strings.TrimSpace(a.cfg.QualityCorpusDir)
	if dir == "" {
		return nil, fmt.Errorf("%s is not set", config.EnvQualityCorpusDir)
	}
	corpus, err := a.loadCorpus(dir)
	if err != nil {
		return nil, fmt.Errorf("corpus %s: %w", dir, err)
	}
	return corpus, nil
}

// execute — asynchrónny beh: protokol → perzistencia → tracker.finish. Beží nad
// lifecycle ctx servera; zlyhanie nesie LastError (GET ho vidí) + JSON stdout
// log (slog). Actor sa perzistuje tak, ako ho overil api handler (AK-4).
func (a *qualityArbitrationRunAdapter) execute(corpus *qualityreplay.Corpus,
	arbiter qualityreplay.ArbiterModel, model string, scope qualityreplay.ArbitrateScope, actor string) {
	ctx := a.lifecycleCtx
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := a.run(ctx, corpus, arbiter, qualityreplay.ArbitrateOptions{
		Scope:      scope,
		Model:      model,
		SpotCheck:  qualityArbitrationSpotCheck,
		ProducedAt: a.now().UTC().Format(time.RFC3339),
		OnParseError: func(question, _ string, parseErr error) {
			// Raw odpoveď sa neloguje (môže byť veľká; diagnostika patrí CLI).
			a.log.Warn("quality arbitration: parse error", "question", question, "error", parseErr)
		},
	})
	if err == nil {
		err = a.persist(ctx, result, actor)
	}
	a.tracker.finish(err)
	if err != nil {
		a.log.Error("quality arbitration: run failed",
			"model", model, "scope", string(scope), "actor", actor, "error", err)
		return
	}
	a.log.Info("quality arbitration: run completed",
		"model", model, "scope", string(scope), "actor", actor,
		"entries", len(result.Entries), "corpus_digest", result.Aggregate.CorpusDigest)
}

// qualityArbitrationPersister — produkčná perzistencia: rovnaká cesta ako CLI
// arbitrate (arbitrationRowFromResult marshaluje counts/spot_check/entries;
// upsert na corpus_digest+scope+model), len actor = overená identita requestu,
// nie CLI env (arbitrationRowFromResult dosadí GNOT_ACTOR — preto override).
func qualityArbitrationPersister(repo store.ArbitrationRepository) qualityArbitrationPersistFunc {
	return func(ctx context.Context, result qualityreplay.ArbitrateResult, actor string) error {
		if repo == nil {
			return errors.New("quality arbitration: arbitration repository is not mounted")
		}
		row, err := arbitrationRowFromResult(result)
		if err != nil {
			return err
		}
		row.Actor = actor
		if _, err := repo.SaveArbitration(ctx, row); err != nil {
			return err
		}
		return nil
	}
}

// qualityArbitrationOptions — montáž api seamov slepej arbitráže do read API
// servera (review finding S5, AK-1 čítanie + AK-2 trigger)
// GET /api/v1/quality/arbitration (viewer+) a POST .../run (editor+).
// Adaptéry potrebujú pool (GetLatest/SaveArbitration) — nil pool = seam sa
// nemontuje = úprimná 404 (rovnaká kultúra ako ReviewQueueControl v main.go).
// Tracker je ZDIEĽANÝ: čítací adaptér ho vkladá do GET odpovede (run blok),
// run adaptér doň zapisuje stav behu. Prázdny GNOT_QUALITY_CORPUS_DIR
// trigger odmietne 503 (korpus nie je dostupný), čítanie funguje ďalej.
func qualityArbitrationOptions(stage serveStage, repos store.Repos) []api.ServerOption {
	if stage.pool == nil {
		return nil
	}
	arbitrationTracker := newQualityArbitrationTracker()
	return []api.ServerOption{
		api.WithQualityArbitrationRead(
			newQualityArbitrationReadAdapter(repos.Arbitration, arbitrationTracker)),
		api.WithQualityArbitrationRunner(newQualityArbitrationRunAdapter(qualityArbitrationRunWiring{
			cfg:          stage.appCfg,
			log:          stage.logger,
			lifecycleCtx: stage.ctx,
			tracker:      arbitrationTracker,
			repo:         repos.Arbitration,
		})),
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5: advisory funlen gate — montáž oboch arbitrážnych seamov extrahovaná z newReadAPIServer do qualityArbitrationOptions(stage, repos), správanie identické, nil pool = žiadne optiony)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
