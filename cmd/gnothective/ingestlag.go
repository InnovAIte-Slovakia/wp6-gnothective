// Ingest lag gauge (Q-101) — kompozičný koreň.
//
// Kontrakt §2.8 + Q-101 (ingest lag < 1 min)
// gnothective_ingest_lag_seconds je gauge (s) s labelom source — vekosť
// watermarku zdroja, teda meškanie, ktoré ingest voči zdroju už nabral.
// Alert sa viaže na > 60 s (prah Q-101), preto je hodnota priamo v sekundách.
//
// Prečo cache a nie výpočet v callbacku: telemetry.RegisterGauge je async
// callback (hodnota sa odčítava pri scrap), pull tick je produkčná strana a
// core nesmie poznať telemetry (§4.5). Tick preto hodnotu len
// zapíše cez seam ingest.LagReporter do tejto cache a callback ju pri scrap
// prečíta — ten istý vzor ako triage.DepthGauge + queue_depth
// (capacity.go:86-99). Scrape tak (a) nedopytuje DB, (b) vidí presne tú
// hodnotu, o akej rozhodol posledný tick.
//
// Kardinalita (§2.8): label source je bounded whitelistou
// GNOT_INGEST_SOURCES (internal/core/config/config.go:143 — v1
// jednopoložková "orbit-dev", F-101). Viazanosť je identická s labelom
// source truncate počítadla truncationMetric
// (cmd/gnothective/lokipull.go:216-228), preto adaptér žiadny filter
// neduplikuje: množinu hodnôt labelu drží konfigurácia (whitelist), nie kód.
//
// Bez nameranej hodnoty žiadna séria: zdroj s nulovým watermarkom (nikdy
// nečerpaný) nemá definovaný lag, nie nulu (research
// ai_docs/research_facts/2026-09-08-002-q101-ingest-lag.md Q2/Q3 + frozen
// spec TASK-20260908) — emitovať "0 s" by bol klamlivý healthy stav. Prázdna
// cache preto vráti prázdny zoznam samples a async gauge s nulovým počtom
// bodov neemituje žiadnu sériu (pitfall note); to je na dashboardu
// viditeľné (séria chýba), falošná nula nie.
package main

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// ingestLagCache — cache vekosti watermarku per zdroj (sekundy): píše ju pull
// tick, číta ju scrape callback, preto mutex (gorutiny sú rôzne a
// go test -race to overuje).
//
// Nulová hodnota je použiteľná (mapu založí prvý zápis), na konštruktora
// nie je viazaná — montáž môže použiť aj &ingestLagCache{}.
type ingestLagCache struct {
	mu   sync.Mutex
	lags map[string]float64
}

// newIngestLagCache — inštancia pre montáž: startCapacityGuard ju stavia
// spolu s gauge a podáva ju ingest workerovi (gauge a producer zdieľajú
// tú istú inštanciu, žiadny globálny stav).
func newIngestLagCache() *ingestLagCache {
	return &ingestLagCache{lags: make(map[string]float64)}
}

// ingestLagCache je produkčná implementácia core seamu — kompozícia viazaná
// na kompiláciu (kultúra lokipull_test.go:21 a parser.go:346).
var _ ingest.LagReporter = (*ingestLagCache)(nil)

// ReportLag — ingest.LagReporter: zaeviduj vek watermarku zdroja v sekundách.
// ctx sa nevyužíva (zápis do pamäte, žiadny I/O, žiadny deadline), držíme ho
// len pre tvar seamu. Hodnota sa prepisuje — posledný tick vyhráva, čo je pre
// gauge správne (zobrazuje aktuálny stav, nie kumuláciu).
func (c *ingestLagCache) ReportLag(ctx context.Context, source string, lag time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lags == nil {
		c.lags = make(map[string]float64)
	}
	c.lags[source] = lag.Seconds()
}

// samples — odber pre gauge callback: jedna vzorka na zdroj, zoradené podľa
// mena zdroja. Usporiadanie je súčasť kontraktu — deterministický výstup
// scrape (žiadne preskakujúce poradie sérií medzi scrapmi; pitfall note
// platí aj pre usporiadanie, nielen pre čas). Prázdna cache vráti prázdny
// zoznam, teda žiadnu sériu (pozri hlavičku súboru).
func (c *ingestLagCache) samples(_ context.Context) ([]telemetry.GaugeSample, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	names := make([]string, 0, len(c.lags))
	for name := range c.lags {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]telemetry.GaugeSample, 0, len(names))
	for _, name := range names {
		out = append(out, telemetry.GaugeSample{
			Value: c.lags[name],
			Attrs: []attribute.KeyValue{attribute.String("source", name)},
		})
	}
	return out, nil
}

// registerIngestLagGauge — gnothective_ingest_lag_seconds (kontraktové meno
// telemetry.MetricIngestLagSeconds, §2.8) nad ingestLagCache. nil meter
// odmietava priamo telemetry.RegisterGauge a chyba sa len prebalí — rovnaká
// cesta ako pri queue_depth (capacity.go:90-99), žiadny vlastný guard navyše.
//
// Zlyhanie je fatálne v rovnakej kultúre (requirements) ako pri business
// metriách, queue_depth či deps_state: metrický kontrakt je časť
// identifikovateľnosti prevádzky, ticho bez gauge by klamal Q-101 alert.
func registerIngestLagGauge(meter metric.Meter, cache *ingestLagCache) error {
	if _, err := telemetry.RegisterGauge(meter, telemetry.MetricIngestLagSeconds,
		"Age of the source watermark (ingest lag) in seconds; the source label is bounded by the GNOT_INGEST_SOURCES whitelist (alert above 60 s)",
		cache.samples); err != nil {
		return fmt.Errorf("cmd: gauge %s: %w", telemetry.MetricIngestLagSeconds, err)
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
