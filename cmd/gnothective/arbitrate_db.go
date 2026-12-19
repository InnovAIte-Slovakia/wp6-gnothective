package main

// arbitrate DB stopa — review finding S-M2 item 4: výstup arbitráže
// štruktúrovane do DB („arbitration záznam, nie do reportu"). Tento súbor je
// JEDINÉ miesto, kde subcommand arbitrate siaha na store — protokol v
// internal/qualityreplay ostáva bez DB (corpus.go: „Žiadna DB, žiadna sieť").
//
// DSN: iba GNOT_DATABASE_URL. Zámerne ŽIADNY --db-dsn flag — DSN na argv by sa
// dostal do histórie shellu aj do zoznamu procesov a AGENTS.md zakazuje
// vypisovať DSN; env-only je aj konvencia backfill-hypotheses.
//
// Chybová politika (rozhodnutie z plánu): DSN nenastavená = fixture ostáva
// jediným výstupom + note na stderr (offline nástroj sa nesmie pokaziť pre
// chýbajúcu DB). DSN nastavená a zápis zlyhá = HARD error (exit 1) — operátor
// musí vedieť, že meranie nemá DB stopu.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// arbitrateDBActorEnv — identita operátora pre audit (EU AI Act Art. 14).
	// CLI nemá overenú identitu z requestu (na rozdiel od api/actorFromRequest),
	// preto explicitný env s fallbackom na OS používateľa.
	arbitrateDBActorEnv = "GNOT_ACTOR"
	// arbitrateDBRecordNote — note riadku: prečo meranie v DB existuje.
	arbitrateDBRecordNote = "arbitrate aggregate persisted for cycle-over-cycle comparison (issue #207 S-M2 item 4)"
	// arbitrateDBPoolTimeout — strop na pripojenie (offline nástroj nemá visieť).
	arbitrateDBPoolTimeout = 10 * time.Second
	// arbitrateDBSkipNote — presná správa pri chýbajúcej DSN (test ju hľadá).
	arbitrateDBSkipNote = "DB persistence skipped: no DSN"
	// arbitrateDBEmptySpotCheck — prázdna vzorka je pole, nie JSON null
	// (stĺpec spot_check má default '[]'; null by tvrdil „bez hodnoty").
	arbitrateDBEmptySpotCheck = "[]"
	// arbitrateDBEmptyEntries — prázdne entries je pole, nie JSON null
	// (stĺpec entries 000042 má default '[]'; null by tvrdil „bez hodnoty").
	arbitrateDBEmptyEntries = "[]"
)

// arbitrationDBWriter — seam pre testy: produkcia zapisuje do store, testy
// dosadia fake (žiadna live DB v CLI testoch).
var arbitrationDBWriter = saveArbitrationRun

// persistArbitration — DB stopa behu; vracia exit kód (0 = zapísané alebo
// vedome preskočené, 1 = DSN nastavená a zápis zlyhal).
func persistArbitration(ctx context.Context, result qualityreplay.ArbitrateResult, stdout, stderr io.Writer) int {
	dsn := strings.TrimSpace(os.Getenv(store.EnvDatabaseURL))
	if dsn == "" {
		_, _ = fmt.Fprintf(stderr, "arbitrate: %s (env %s is not set; the fixture is the only output)\n",
			arbitrateDBSkipNote, store.EnvDatabaseURL)
		return 0
	}
	id, err := arbitrationDBWriter(ctx, dsn, result)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, arbitrateErrFmt, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "arbitration written to DB: id=%d (corpus_digest=%s, scope=%s)\n",
		id, result.Aggregate.CorpusDigest, result.Aggregate.Scope)
	return 0
}

// saveArbitrationRun — otvorí pool a zapíše beh. DSN vyhráva nad defaultom z
// ConfigFromEnv (default je lokálny dev a prekryl by skutočný cieľ).
func saveArbitrationRun(ctx context.Context, dsn string, result qualityreplay.ArbitrateResult) (int64, error) {
	cfg, err := store.ConfigFromEnv()
	if err != nil {
		return 0, fmt.Errorf("arbitrate DB: configuration: %w", err)
	}
	cfg.DatabaseURL = dsn
	poolCtx, cancel := context.WithTimeout(ctx, arbitrateDBPoolTimeout)
	defer cancel()
	pool, err := store.NewPool(poolCtx, cfg)
	if err != nil {
		return 0, fmt.Errorf("arbitrate DB: pool: %w", err)
	}
	defer pool.Close()

	row, err := arbitrationRowFromResult(result)
	if err != nil {
		return 0, err
	}
	return store.NewRepos(pool).Arbitration.SaveArbitration(ctx, row)
}

// arbitrationRowFromResult — aggregate → riadok. jsonb polia sa marshallujú
// tu; store ich neinterpretuje (models.go konvencia).
func arbitrationRowFromResult(result qualityreplay.ArbitrateResult) (store.ArbitrationRow, error) {
	agg := result.Aggregate
	counts, err := json.Marshal(agg.Counts)
	if err != nil {
		return store.ArbitrationRow{}, fmt.Errorf("arbitrate DB: counts: %w", err)
	}
	spot, err := json.Marshal(result.SpotCheckIDs)
	if err != nil {
		return store.ArbitrationRow{}, fmt.Errorf("arbitrate DB: spot-check: %w", err)
	}
	if len(result.SpotCheckIDs) == 0 {
		spot = []byte(arbitrateDBEmptySpotCheck)
	}
	entries, err := json.Marshal(result.Entries)
	if err != nil {
		return store.ArbitrationRow{}, fmt.Errorf("arbitrate DB: entries: %w", err)
	}
	if len(result.Entries) == 0 {
		entries = []byte(arbitrateDBEmptyEntries)
	}
	return store.ArbitrationRow{
		CorpusDigest:    agg.CorpusDigest,
		Scope:           agg.Scope,
		Model:           agg.Model,
		SchemaVersion:   qualityreplay.ArbitrationSchemaVersion,
		M1a:             agg.M1a,
		M1b:             agg.M1b,
		M8:              agg.M8,
		FalseProvenIDs:  agg.FalseProvenIDs,
		MissedProvenIDs: agg.MissedProvenIDs,
		Counts:          counts,
		ParseErrors:     clampInt32(agg.ParseErrors),
		BlindnessNote:   agg.BlindnessNote,
		SpotCheck:       spot,
		Entries:         entries,
		Actor:           arbitrateActor(),
		Note:            arbitrateDBRecordNote,
	}, nil
}

// arbitrateActor — kto spustil meranie (GNOT_ACTOR → OS USER → "unknown";
// audit stopa nesmie byť prázdna).
func arbitrateActor() string {
	if v := strings.TrimSpace(os.Getenv(arbitrateDBActorEnv)); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("USER")); v != "" {
		return v
	}
	return "unknown"
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (CI fix: gosec G115 CWE-190 na ParseErrors — int32(agg.ParseErrors) nahradené existujúcim clampInt32 z investigate_adapters.go, žiadny #nosec; pipeline 3373 job 32029)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
