// Orbit environment-sync loop — periodický snapshot prostredia (F-104
// §2.1, requirement; perióda = config DefaultIngestInterval 5 min).
//
// Kompozícia (vrstvenie §4.5, precedenty S2/S3): core pracuje nad
// vlastnými typmi (EnvironmentSummary/EnvSnapshot) a perzistenciu volá cez
// seam EnvSnapshotStore. Store repository nepozná core → adaptér
// (EnvSnapshot → store.OrbitEnvSnapshot) nasadzuje wiring v cmd/gnothective;
// RunOrbitSync preto internal/store NEimportuje.
//
// Aké dáta idú do DB: KAŽDÝ zdroj z odpovede, všetky stavy — nielen TROUBLED.
// Dôvody: (1) kultúra repozitára "nič sa nestráca" (§2.1 pri flow
// acknowledgements), (2) AC "TROUBLED trendy v DB" je podmnožina,
// (3) stavový prechod SILENT→TROUBLED je signál prioritizácie a vyžaduje
// predchádzajúci stav v snapshot tabuľke.
//
// Chybová politika (žiadny silent failure, žiadny crash): každá chyba ticku
// = WARNING log a ďalší tick. 404 má vlastnú hlášku s pripomienkou posunu
// cesty vs (hlavička orbit.go) — operátor má v logu presne
// to, čo treba overiť. Ukončenie: zrušenie ctx → okamžitý return
// (graceful shutdown; main spája worker WaitGroup-om).
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

// DefaultSyncInterval — perióda, keď wiring neposkyne vlastnú. Rovnaká
// hodnota ako config.DefaultIngestInterval (5 min, F-104/requirement norma)
// ingest ju duplicuje vedome — import config by pridal hranicu navyše
// a hodnota je viazaná normou, nie ladením. Produkčný wiring posiela
// config.Config.IngestInterval explicitne.
const DefaultSyncInterval = 5 * time.Minute

// EnvSnapshotStore — perzistenčný seam sync loopu. Implementuje ho adaptér
// nad store.OrbitEnvRepository v cmd (kompozičný koreň, §4.5)
// testy vkladajú fake. Semantika = snapshot overwrite (posledný tick vyhráva).
type EnvSnapshotStore interface {
	UpsertEnvSnapshot(ctx context.Context, s EnvSnapshot) error
}

// EnvSnapshot — snapshot jedného zdroja (DTO pre seam). Trend a LastFinding
// sú json.RawMessage z klienta → idú do DB verbatim, ich tvar nepozná ani
// core, ani store (tolerancia U1).
type EnvSnapshot struct {
	Source            string
	State             string
	Trend             []byte
	LastFinding       []byte
	MaxSeverityRecent string
	SyncedAt          time.Time
}

// Snapshots — prevod summary na rad snapshottov pre perzistenciu.
// now je vstup (testy deterministické; loop posiela time.Now().UTC()).
// Zdroj s prázdym menom preskočí: PK riadka bez mena nedáva zmysel a
// tichý zápis by tabuľku znečistil — vynechanie je vedomé, nie zahladenie.
func (s EnvironmentSummary) Snapshots(now time.Time) []EnvSnapshot {
	out := make([]EnvSnapshot, 0, len(s.Sources))
	for _, src := range s.Sources {
		if src.Source == "" {
			continue
		}
		snap := EnvSnapshot{
			Source:            src.Source,
			State:             src.State,
			MaxSeverityRecent: src.MaxSeverityRecent,
			SyncedAt:          now,
		}
		if len(src.Trend) > 0 {
			// pole RawMessage-ov → JSON pole pre jsonb stĺpec. Ne-maršalovateľný
			// prvok (poškodený raw z odpovede) = strata trendu, nie strata
			// stavu: snapshot ide do DB aj bez neho, zdroj sa nestratí.
			if trend, err := json.Marshal(src.Trend); err == nil {
				snap.Trend = trend
			}
		}
		if len(src.LastFinding) > 0 && !isNullLiteral(src.LastFinding) {
			snap.LastFinding = src.LastFinding
		}
		out = append(out, snap)
	}
	return out
}

// RunOrbitSync — ticker loop: prvý snapshot hneď pri štarte (včasný dôkaz
// o spojení + rýchly ohrev DB), potom každý interval. Vracia po zrušení ctx.
// client/sink sú povinné — nil je wiring chyba: worker sa ani nespustí a
// zaloguje ERROR (naprázdno tikajúci worker by klamal, že sync beží).
func RunOrbitSync(ctx context.Context, client *OrbitClient, sink EnvSnapshotStore, interval time.Duration, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	if client == nil || sink == nil {
		logger.Error("orbit sync: chýba client alebo store — sync NEBEŽÍ",
			"client_nil", client == nil, "sink_nil", sink == nil)
		return
	}
	if interval <= 0 {
		interval = DefaultSyncInterval
	}

	syncOnce := func() {
		summary, err := client.GetEnvironmentSummary(ctx)
		if err != nil {
			switch {
			case errors.Is(err, ErrEndpointNotFound):
				// píše /api/environment-summary, normatívny
				// §2.1 má /api/agents/environment-summary — 404 je signál,
				// že nasadený Orbit odpovedá na inú variantu cesty.
				logger.Warn("orbit sync: environment-summary 404 — skontrolovať cestu endpointu (norma docs/02 §2.1: /api/agents/environment-summary; docs/01:82 uvádza variant bez /agents)",
					"error", err)
			default:
				logger.Warn("orbit sync: environment-summary zlyhal, čakám ďalší tick",
					"error", err, "interval", interval.String())
			}
			return
		}
		snaps := summary.Snapshots(time.Now().UTC())
		for _, snap := range snaps {
			if err := sink.UpsertEnvSnapshot(ctx, snap); err != nil {
				logger.Warn("orbit sync: zápis snapshotu zlyhal",
					"source", snap.Source, "state", snap.State, "error", err)
			}
		}
		logger.Debug("orbit sync tick dokončený",
			"interval", interval.String(), "sources", len(snaps))
	}

	syncOnce()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logger.Info("orbit sync: skončil (kontext zrušený)")
			return
		case <-ticker.C:
			syncOnce()
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
