// Ping loop (requirement) — per-dependency tickanie + stavový automat.
//
// Tvar loopu je ustálený precedent (RunOrbitSync orbitsync.go:93–146,
// RunCapacitySupervisor supervisor.go:143–184): prvý pokus HNEĎ pri štarte
// (včasný dôkaz o spojení — degradácia pred prvým tikom by bola tichá),
// potom time.NewTicker, select { ctx.Done | ticker.C }. Chyba pokusu =
// WARN a ďalší tik (crash-nesmie: health monitor, ktorý padne pri výpadku,
// je horšia správa než výpadok sám).
//
// Každá závislosť má VLASTNÚ gorutinu s vlastným tickerom: periody sú
// rôzne (DB 30 s vs. KC 120 s, F-801) a jeden spoločný ticker by buď
// pingoval pomalé závislosti príliš často, alebo rýchle príliš zriedka.
// Spojenie na shutdown: Run BEŽÍ (blokuje), kým neskončia všetky loop-y;
// main spája Run jedným WaitGroup-om na obidvoch exit vetvách.
//
// Kontext: každý tick dostáva vlastný deadline kontext (ProbeTimeout,
// probe.go) odvodený od shutdown kontextu — zrušenie main ctx zruší aj
// prebiehajúci ping, žiadne ochabnuté spojenie za shutdown.
package deps

import (
	"context"
	"log/slog"
	"sync"
)

// Run — ping loop celej registry. Vracia sa, keď všetky per-dependency
// loop-y dokončili po zrušení ctx. reg nil/prázdny je wiring chyba:
// worker sa nespustí a zaloguje ERROR (monitor, čo ticho nesleduje nič,
// by klamal, že degradácia sa meria).
func Run(ctx context.Context, reg *Registry, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	if reg == nil || len(reg.units) == 0 {
		logger.Error("deps: registry prázdny — dependency monitoring NEBEŽÍ",
			"registry_nil", reg == nil)
		return
	}

	var wg sync.WaitGroup
	for _, e := range reg.units {
		wg.Add(1)
		go func(e *entry) {
			defer wg.Done()
			pingLoop(ctx, e, logger)
		}(e)
	}
	wg.Wait()
	logger.Debug("deps: všetky ping loop-y skončili", "deps", len(reg.units))
}

// pingLoop — jeden tick cyklus jednej závislosti.
func pingLoop(ctx context.Context, e *entry, logger *slog.Logger) {
	interval := e.spec.Interval
	logger.Debug("deps: ping loop štartuje",
		"dep", e.spec.Name, "type", string(e.spec.Type),
		"criticality", string(e.spec.Criticality), "interval", interval.String())

	pingOnce(ctx, e, logger) // prvý pokus hneď (precedent S2/S3)

	newTick := e.tick
	if newTick == nil {
		newTick = realTick
	}
	ticker := newTick(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logger.Info("deps: ping loop skončil (kontext zrušený)",
				"dep", e.spec.Name, "interval", interval.String())
			return
		case <-ticker.C:
			pingOnce(ctx, e, logger)
		}
	}
}

// pingOnce — jeden pokus + zápis do stavového automatu + logovanie.
//
// Logovacia politika (žiadny silent failure, žiadny šum):
//   - zlyhanie = WARN každý tik (operátor musí vidieť trvajúci outage —
//     rovnaká politika ako orbit sync)
//   - úspech = DEBUG tik (normálny stav nie je správa)
//   - PRECHOD stavu = INFO s oboma hodnotami (jediný dôkaz o hrane
//     degradácie/zotavenia, ktorý sa vyhľadáva pri incidente)
func pingOnce(ctx context.Context, e *entry, logger *slog.Logger) {
	pctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()

	err := e.pinger.Ping(pctx)
	old, next := e.record(err == nil)

	switch {
	case err != nil:
		logger.Warn("deps: ping zlyhal, čakám ďalší tik",
			"dep", e.spec.Name, "type", string(e.spec.Type),
			"criticality", string(e.spec.Criticality),
			"state", next.String(), "fail_streak", e.streak.Load(),
			"interval", e.spec.Interval.String(), "error", err)
	case logger.Enabled(ctx, slog.LevelDebug):
		logger.Debug("deps: ping ok", "dep", e.spec.Name, "state", next.String())
	}
	if next != old {
		logger.Info("deps: stav závislosti sa zmenil",
			"dep", e.spec.Name, "from", old.String(), "to", next.String(),
			"criticality", string(e.spec.Criticality))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
