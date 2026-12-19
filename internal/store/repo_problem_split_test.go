// requirement CR-135-2 — CountQueueSplit: split hĺbky fronty na
// clusterovateľné (≥1 typed host/ip/k8s/proc kotva) vs ghost (bez typovanej
// kotvy) inštancie. Overuje správanie SQL dopytu nad anchors jsonb proti
// kanonickej semantike typed-anchor (correlation.go:187-205, funnel_l4.go
// hasTypedAnchor): host/ip/k8s/proc ⇒ clusterovateľné, svc/err/prázdne ⇒ ghost.
// Store je dumb — táto klasifikácia je jediný "doménový" filter v store, preto
// je explicitne testovaný.
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestProblemQueueSplitClusterableVsGhost — CountQueueSplit (CR-135-2)
// clusterovateľná inštancia (host/ip/k8s kotva, active) ide do Clusterable;
// ghost (prázdne/svc/err kotvy, active) do Ghost; resolved aj muted sú VYLÚČENÉ
// (mimo queueStateFilter active|stale); stale sa počíta. Súčet Clusterable+Ghost
// = CountQueue (ten istý stavový filter).
func TestProblemQueueSplitClusterableVsGhost(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		ts := testTime(-72 * time.Hour)

		// clusterovateľné active: čistý host; ip+k8s (aspoň jedna typed stačí)
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-host"), FirstSeen: ts, LastSeen: ts,
			State: "active", Anchors: []byte(`[{"type":"host","value":"gw-1"}]`),
		})
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-ipk8s"), FirstSeen: ts, LastSeen: ts,
			State: "active", Anchors: []byte(`[{"type":"ip","value":"10.0.0.1"},{"type":"k8s","value":"ns/pod-0"}]`),
		})
		// clusterovateľné stale: stale stav sa do fronty počíta
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-stale-host"), FirstSeen: ts, LastSeen: ts,
			State: "stale", Anchors: []byte(`[{"type":"host","value":"gw-2"}]`),
		})
		// ghost active: prázdne pole kotiev (default '[]'::jsonb)
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-empty"), FirstSeen: ts, LastSeen: ts,
			State: "active", Anchors: []byte(`[]`),
		})
		// ghost active: len service kotva (nekoreluje)
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-svc"), FirstSeen: ts, LastSeen: ts,
			State: "active", Anchors: []byte(`[{"type":"service","value":"api"}]`),
		})
		// ghost active: len err kotva (nekoreluje)
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-err"), FirstSeen: ts, LastSeen: ts,
			State: "active", Anchors: []byte(`[{"type":"err","value":"500"}]`),
		})
		// resolved S typed kotvou: VYLÚČENÝ (mimo active|stale)
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-resolved"), FirstSeen: ts, LastSeen: ts,
			State: "resolved", Anchors: []byte(`[{"type":"host","value":"gw-9"}]`),
		})
		// muted S typed kotvou: VYLÚČENÝ (muted nie je v queueStateFilter)
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("q-muted"), FirstSeen: ts, LastSeen: ts,
			State: "muted", Anchors: []byte(`[{"type":"host","value":"gw-8"}]`),
		})

		sp, err := repos.Problems.CountQueueSplit(ctx)
		if err != nil {
			return fmt.Errorf("CountQueueSplit: %w", err)
		}
		if sp.Clusterable != 3 {
			return fmt.Errorf("Clusterable = %d, očakávame 3 (2 active + 1 stale host/ip/k8s)", sp.Clusterable)
		}
		if sp.Ghost != 3 {
			return fmt.Errorf("Ghost = %d, očakávame 3 (empty/svc/err active)", sp.Ghost)
		}

		// Súčet splitu = CountQueue (active+stale = 6; resolved+muted vylúčené).
		total, err := repos.Problems.CountQueue(ctx)
		if err != nil {
			return fmt.Errorf("CountQueue: %w", err)
		}
		if got := sp.Clusterable + sp.Ghost; got != total {
			return fmt.Errorf("Clusterable+Ghost = %d, očakávame CountQueue = %d", got, total)
		}
		if total != 6 {
			return fmt.Errorf("CountQueue (active+stale) = %d, očakávame 6", total)
		}
		return nil
	})
}

// TestQueueSplitTypedAnchorMirror — requirement S6: sync test medzi
// store zrkadlom typedAnchorTypes (repo_problem.go) a Go kanónom hasTypedAnchor
// (cmd/gnothective/funnel_l4.go: host|ip|k8s|proc). Klasifikácia je SQL cesta
// CountQueueSplit, preto sa ekvivalencia množiny overuje behaviorálne: každý
// typ taxonómie kotiev dostane vlastnú inštanciu a split musí sedieť s kanónom
// (clusterovateľný ⇒ Clusterable, inak Ghost).
//
// `proc` je jediný typ s exportovanou konštantou (anchorextract.ProcAnchorType)
// — test ho berie odtiaľ, takže premenovanie konštanty bez zmeny store zrkadla
// padne nahlas. host/ip/k8s sú v kanóne literály v package main (pre store
// neimportovateľné), preto sú tu tiež literálmi; ich zmena vyžaduje vedomú
// zmenu kanónu, zrkadla aj tohto testu naraz (žiadny tichý drift).
func TestQueueSplitTypedAnchorMirror(t *testing.T) {
	cases := []struct {
		typ             string
		wantClusterable bool
	}{
		{"host", true},
		{"ip", true},
		{"k8s", true},
		{anchorextract.ProcAnchorType, true}, // requirement: proc je clusterovateľná (B-135-2 amendment)
		{"svc", false},
		{"err", false},
		{"model", false},
	}
	for i, c := range cases {
		t.Run(c.typ, func(t *testing.T) {
			withTx(t, func(ctx context.Context, db store.DB) error {
				repos := store.NewRepos(db)
				ts := testTime(-72 * time.Hour)
				lcCreate(ctx, t, repos, store.ProblemInstance{
					ID: store.NewID(), Fingerprint: lcFp(fmt.Sprintf("mirror-%d", i)), FirstSeen: ts, LastSeen: ts,
					State:   "active",
					Anchors: []byte(fmt.Sprintf(`[{"type":%q,"value":"mirror-%d"}]`, c.typ, i)),
				})

				sp, err := repos.Problems.CountQueueSplit(ctx)
				if err != nil {
					return fmt.Errorf("CountQueueSplit: %w", err)
				}
				if c.wantClusterable {
					if sp.Clusterable != 1 || sp.Ghost != 0 {
						return fmt.Errorf("typ %q: Clusterable/Ghost = %d/%d, očakávame 1/0 — kanón hasTypedAnchor (host|ip|k8s|proc) ho vedie ako clusterovateľný, store zrkadlo typedAnchorTypes sa rozchádza", c.typ, sp.Clusterable, sp.Ghost)
					}
				} else if sp.Clusterable != 0 || sp.Ghost != 1 {
					return fmt.Errorf("typ %q: Clusterable/Ghost = %d/%d, očakávame 0/1 — typ mimo kanónu hasTypedAnchor (host|ip|k8s|proc) ⇒ Ghost", c.typ, sp.Clusterable, sp.Ghost)
				}
				return nil
			})
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
