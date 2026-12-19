// L5 supervisor adaptér (requirement) — kompozičný koreň.
//
// Vrstvenie §4.5: core/triage nepozná store, store nepozná core.
// RunCapacitySupervisor volá seam triage.QueueView; implementáciou je tento
// tenký adaptér na store.ProblemRepository (CountQueue / ListQueueOldest /
// CountCreatedBetween). Rovnaké pravidlo kompozície ako orbitEnvStore (requirement)
// a lokiPullStore (requirement): adaptér obsahuje len mapping, žiadnu logiku —
// jediný kontrolný bod je kompilácia.
//
// Metrika: gnothective_queue_depth je async gauge nad triage.DepthGauge
// (atomická hodnota, ktorú supervisor aktualizuje pri každom ticku), NIE
// priamy dopyt v scrape callbacku — scrape tak (a) neudrie do DB pri každom
// scrape, (b) vidí presne tú hĺbku, o ktorej dohľad rozhodoval (§2.8:
// žiadne voľné labely, jeden časový rad).
package main

import (
	"context"
	"fmt"
	"math"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// problemQueue — triage.QueueView nad store.Problems (fronta = active|stale,
// definíciu drží store; tu sa len mapuje na core typ).
type problemQueue struct{ repos store.Repos }

func (q problemQueue) Snapshot(ctx context.Context, since, until time.Time, oldest int) (triage.QueueSnapshot, error) {
	depth, err := q.repos.Problems.CountQueue(ctx)
	if err != nil {
		return triage.QueueSnapshot{}, fmt.Errorf("cmd: queue depth: %w", err)
	}

	// Príchody len pre nerovnako okno: prvý tik dohľadu má (now, now] a
	// CountCreatedBetween na ňom vracia 0 bez dopytu — tu to krátime isto.
	var arrivals int64
	if until.After(since) {
		if arrivals, err = q.repos.Problems.CountCreatedBetween(ctx, since, until); err != nil {
			return triage.QueueSnapshot{}, fmt.Errorf("cmd: queue arrivals: %w", err)
		}
	}

	limit := int32(math.MaxInt32)
	if oldest > 0 && oldest < math.MaxInt32 {
		limit = int32(oldest)
	}
	items, err := q.repos.Problems.ListQueueOldest(ctx, limit)
	if err != nil {
		return triage.QueueSnapshot{}, fmt.Errorf("cmd: queue oldest: %w", err)
	}

	snap := triage.QueueSnapshot{Depth: int(depth), Arrivals: int(arrivals)}
	for _, p := range items {
		snap.Oldest = append(snap.Oldest, queueItem(p))
	}
	return snap, nil
}

// queueItem — store.ProblemInstance → triage.QueueItem.
//
// ID ako kanonický UUID text (core nesmie importovať pgtype, §4.5).
// Score = -1 pre NULL skóre: rozlíšiť „skóre 0" a „ešte nebolo počítané"
// musí aj v alerte, inak by neskórovaná položka vyzerala ako najnižšia priorita.
func queueItem(p store.ProblemInstance) triage.QueueItem {
	item := triage.QueueItem{
		ID:          p.ID.String(),
		Fingerprint: p.Fingerprint,
		FirstSeen:   p.FirstSeen,
		Score:       -1,
	}
	if p.SeverityMedian.Valid {
		item.Severity = p.SeverityMedian.String
	}
	if p.PriorityScore != nil {
		item.Score = *p.PriorityScore
	}
	return item
}

// registerQueueDepthGauge — gnothective_queue_depth (kontrakt mena §2.8,
// konštanta telemetry.MetricQueueDepth). Zlyhanie je fatálne rovnako ako
// pri business metriách: metrický kontrakt je časť identifikovateľnosti
// prevádzky, ticho bez gauge by klamal SLO dashboard.
func registerQueueDepthGauge(meter metric.Meter, depth *triage.DepthGauge) error {
	if _, err := telemetry.RegisterGauge(meter, telemetry.MetricQueueDepth,
		"Investigation queue depth (problem_instance state active|stale) — capacity oversight",
		func(context.Context) ([]telemetry.GaugeSample, error) {
			return []telemetry.GaugeSample{{Value: float64(depth.Depth())}}, nil
		}); err != nil {
		return fmt.Errorf("cmd: gauge %s: %w", telemetry.MetricQueueDepth, err)
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
