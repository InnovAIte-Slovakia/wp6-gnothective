// Evidence status + retenčný downsizing testy (review finding, Fáza 4 S1).
// Migrácia 000044 pridala evidence.complete a evidence.full_loaded_at; tento
// súbor pokrýva ich repository cesty (MarkFullLoaded, MarkIncomplete,
// GetEvidenceFull) a batch downsizing plných payloadov mimo keep-set
// (DownsizeUnreferencedEvidence). Základný evidence CRUD ostáva v
// repo_crud_test.go (TestEvidenceCRUD); tu je len nová stavová sémantika —
// rovnaké rozdelenie ako repo_evidence_materialize_test.go.
package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// newStatusEvidence — dôkaz s danou surovou (jsonb) formou.
func newStatusEvidence(ctx context.Context, t *testing.T, repos store.Repos, invID pgtype.UUID, raw string) store.Evidence {
	t.Helper()
	ev := store.Evidence{
		ID: store.NewID(), InvestigationID: invID, Tool: "loki_query", Query: "q",
		Ts: testTime(0), RawResult: []byte(raw), ResultHash: "sha256:" + store.NewID().String(),
	}
	if err := repos.Evidence.Create(ctx, ev); err != nil {
		t.Fatalf("create evidence: %v", err)
	}
	return ev
}

// TestEvidenceMarkFullLoadedAndIncomplete — nový riadok = complete=true a
// full_loaded_at NULL (000044 defaulty); MarkFullLoaded nastaví pečiatku;
// MarkIncomplete prepne complete ale pečiatku ZÁMERNE nechá (audit „model videl
// plné dáta"); neznáme ID = ErrNotFound.
func TestEvidenceMarkFullLoadedAndIncomplete(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		ev := newStatusEvidence(ctx, t, repos, inv.ID, `{"data":"plny"}`)

		got, err := repos.Evidence.Get(ctx, ev.ID)
		if err != nil {
			return fmt.Errorf("get nový: %w", err)
		}
		eq(t, "evidence.complete default", got.Complete, true)
		eq(t, "evidence.full_loaded_at default NULL", got.FullLoadedAt.Valid, false)

		if err := repos.EvidenceStatus.MarkFullLoaded(ctx, ev.ID); err != nil {
			return fmt.Errorf("mark full loaded: %w", err)
		}
		got, err = repos.Evidence.Get(ctx, ev.ID)
		if err != nil {
			return fmt.Errorf("get po mark full loaded: %w", err)
		}
		if !got.FullLoadedAt.Valid {
			t.Fatal("MarkFullLoaded nenastavil full_loaded_at")
		}
		eq(t, "evidence.complete po MarkFullLoaded", got.Complete, true)

		if err := repos.EvidenceStatus.MarkIncomplete(ctx, ev.ID); err != nil {
			return fmt.Errorf("mark incomplete: %w", err)
		}
		got, err = repos.Evidence.Get(ctx, ev.ID)
		if err != nil {
			return fmt.Errorf("get po mark incomplete: %w", err)
		}
		eq(t, "evidence.complete po MarkIncomplete", got.Complete, false)
		eq(t, "evidence.full_loaded_at audit po MarkIncomplete", got.FullLoadedAt.Valid, true)

		notFound(t, "MarkFullLoaded neznáme id", repos.EvidenceStatus.MarkFullLoaded(ctx, store.NewID()))
		notFound(t, "MarkIncomplete neznáme id", repos.EvidenceStatus.MarkIncomplete(ctx, store.NewID()))
		return nil
	})
}

// TestEvidenceGetEvidenceFull — surová uložená forma + complete príznak
// (read pre P3 predikát / supplementation); neznáme ID = ErrNotFound.
func TestEvidenceGetEvidenceFull(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		ev := newStatusEvidence(ctx, t, repos, inv.ID, `{"data":[{"line":"plny"}]}`)

		raw, complete, err := repos.EvidenceStatus.GetEvidenceFull(ctx, ev.ID)
		if err != nil {
			return fmt.Errorf("get full: %w", err)
		}
		eq(t, "evidence.full complete", complete, true)
		jsonEq(t, "evidence.full raw", raw, `{"data":[{"line":"plny"}]}`)

		_, _, err = repos.EvidenceStatus.GetEvidenceFull(ctx, store.NewID())
		notFound(t, "GetEvidenceFull neznáme id", err)
		return nil
	})
}

// bigStatusRaw — platné JSON väčšie ako 4 KiB bajtový strop (kandidát na
// downsizing); tag odlišuje obsah jednotlivých riadkov.
func bigStatusRaw(tag string) string {
	return `{"data":"` + strings.Repeat(tag, 5000) + `"}`
}

// TestEvidenceDownsizeUnreferenced — per-row downsizing (review finding S5)
// ListDownsizeCandidates vráti len complete riadky investigácie MIMO keep-set
// a NAD bajtovým stropom; bounded render je per-row (hlavička pôvodného
// obsahu + part-A príznak); batch zapíše each-row formu, complete=false,
// full_loaded_at ostane (audit), bytesRemoved presne sedí s octet_length
// rozdiely; druhý beh je idempotentný; cudzia investigácia sa nedotkne.
func TestEvidenceDownsizeUnreferenced(t *testing.T) {
	const maxBytes = 4096

	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		keep := newStatusEvidence(ctx, t, repos, inv.ID, `{"data":"keep"}`)
		small := newStatusEvidence(ctx, t, repos, inv.ID, `{"data":"small"}`)
		largeOne := newStatusEvidence(ctx, t, repos, inv.ID, bigStatusRaw("a"))
		largeTwo := newStatusEvidence(ctx, t, repos, inv.ID, bigStatusRaw("b"))
		// audit stopa: model videl plnú uloženú formu — downsizing ju NESMIE zmazať.
		if err := repos.EvidenceStatus.MarkFullLoaded(ctx, largeOne.ID); err != nil {
			return fmt.Errorf("mark full loaded: %w", err)
		}

		cands, err := repos.EvidenceStatus.ListDownsizeCandidates(ctx, inv.ID,
			[]pgtype.UUID{keep.ID}, maxBytes)
		if err != nil {
			return fmt.Errorf("list candidates: %w", err)
		}
		if len(cands) != 2 {
			t.Fatalf("kandidáti = %d, chcem 2 (keep a malý riadok nie sú kandidáti)", len(cands))
		}
		gotIDs := map[string]bool{cands[0].ID.String(): true, cands[1].ID.String(): true}
		if !gotIDs[largeOne.ID.String()] || !gotIDs[largeTwo.ID.String()] {
			t.Fatalf("kandidáti = %v, chcem veľké riadky one+two", gotIDs)
		}

		rows := make([]store.EvidenceDownsizeRow, 0, len(cands))
		wantRemoved := int64(0)
		for _, c := range cands {
			if c.RawBytes <= maxBytes {
				t.Fatalf("kandidát %s má %d B <= strop %d", c.ID, c.RawBytes, maxBytes)
			}
			bounded := textutil.RenderBoundedHeadFlagBytesJSON(c.RawResult, maxBytes)
			if !textutil.HasTruncationFlag(bounded) {
				t.Fatalf("kandidát %s: bounded forma nemá part-A príznak", c.ID)
			}
			orig := textutil.EnvelopeText(string(c.RawResult))
			if !strings.Contains(textutil.EnvelopeText(string(bounded)), orig[:256]) {
				t.Fatalf("kandidát %s: bounded forma nestráca hlavičku pôvodného obsahu", c.ID)
			}
			rows = append(rows, store.EvidenceDownsizeRow{ID: c.ID, BoundedRaw: bounded})
		}

		n, removed, err := repos.EvidenceStatus.DownsizeEvidenceBatch(ctx, inv.ID, rows)
		if err != nil {
			return fmt.Errorf("downsize batch: %w", err)
		}
		eq(t, "downsize count", n, int64(2))

		// presné účtovníctvo: úbytok = sum(octet_length(pôvodná) - octet_length(nová)).
		for i, c := range cands {
			got, gerr := repos.Evidence.Get(ctx, c.ID)
			if gerr != nil {
				return fmt.Errorf("get downsized %s: %w", c.ID, gerr)
			}
			eq(t, "downsized.complete", got.Complete, false)
			jsonEq(t, "downsized.raw_result = bounded", got.RawResult, string(rows[i].BoundedRaw))
			wantRemoved += c.RawBytes - int64(len(got.RawResult))
		}
		eq(t, "bytesRemoved", removed, wantRemoved)
		if removed <= 0 {
			t.Fatalf("bytesRemoved = %d, chcem kladný úbytok", removed)
		}

		// full_loaded_at audit ostáva aj po downsizingu (S1 handoff).
		gotLarge, err := repos.Evidence.Get(ctx, largeOne.ID)
		if err != nil {
			return fmt.Errorf("get large one: %w", err)
		}
		eq(t, "downsized.full_loaded_at ostáva", gotLarge.FullLoadedAt.Valid, true)

		// keep-set + malý riadok nedotknuté.
		gotKeep, err := repos.Evidence.Get(ctx, keep.ID)
		if err != nil {
			return fmt.Errorf("get keep: %w", err)
		}
		eq(t, "keep.complete", gotKeep.Complete, true)
		jsonEq(t, "keep.raw_result nezmenený", gotKeep.RawResult, `{"data":"keep"}`)
		gotSmall, err := repos.Evidence.Get(ctx, small.ID)
		if err != nil {
			return fmt.Errorf("get small: %w", err)
		}
		eq(t, "small.complete (pod stropom sa neprepisuje)", gotSmall.Complete, true)

		// idempotencia: complete=false už nevyhovuje WHERE → žiadni kandidáti,
		// batch so starými riadkami nezapíše nič (complete guard).
		cands, err = repos.EvidenceStatus.ListDownsizeCandidates(ctx, inv.ID,
			[]pgtype.UUID{keep.ID}, maxBytes)
		if err != nil {
			return fmt.Errorf("list po downsize: %w", err)
		}
		eq(t, "kandidáti po downsize", len(cands), 0)
		n, removed, err = repos.EvidenceStatus.DownsizeEvidenceBatch(ctx, inv.ID, rows)
		if err != nil {
			return fmt.Errorf("batch druhý beh: %w", err)
		}
		eq(t, "batch druhý beh count", n, int64(0))
		eq(t, "batch druhý beh bytesRemoved", removed, int64(0))

		// prázdny keep-set: kandidátom je každý eligible complete riadok
		// (nový veľký riadok), keep-set sa pritom rešpektuje len explicitne.
		fresh := newStatusEvidence(ctx, t, repos, inv.ID, bigStatusRaw("c"))
		cands, err = repos.EvidenceStatus.ListDownsizeCandidates(ctx, inv.ID, nil, maxBytes)
		if err != nil {
			return fmt.Errorf("list prázdny keep-set: %w", err)
		}
		eq(t, "prázdny keep-set kandidáti", len(cands), 1)
		eq(t, "prázdny keep-set id", cands[0].ID.String(), fresh.ID.String())

		// cudzia investigácia: vlastný keep-set, riadok ostáva complete.
		otherCluster := newCluster(ctx, t, repos)
		otherInv := newInvestigation(ctx, t, repos, otherCluster.ID)
		foreign := newStatusEvidence(ctx, t, repos, otherInv.ID, bigStatusRaw("d"))
		cands, err = repos.EvidenceStatus.ListDownsizeCandidates(ctx, inv.ID, nil, maxBytes)
		if err != nil {
			return fmt.Errorf("list cudzia: %w", err)
		}
		for _, c := range cands {
			if c.ID.String() == foreign.ID.String() {
				t.Fatal("cudzia investigácia sa objavila medzi kandidátmi")
			}
		}
		gotForeign, err := repos.Evidence.Get(ctx, foreign.ID)
		if err != nil {
			return fmt.Errorf("get foreign: %w", err)
		}
		eq(t, "cudzia investigácia nedotknutá", gotForeign.Complete, true)
		return nil
	})
}

// TestRetentionListClosedWithCompleteEvidence — backstop enumerácia (issue
// review finding S5) rešpektuje state='closed' guard, complete=true a bajtový
// strop: neuzavretá investigácia, už downsized riadok ani podlimitný payload
// sa nevracajú (failed/stalled/canceled si plné payloady ponechávajú — D-S5).
func TestRetentionListClosedWithCompleteEvidence(t *testing.T) {
	const maxBytes = 4096
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		closedInv := store.Investigation{
			ID: store.NewID(), ProblemClusterID: cluster.ID, State: "closed", Attempt: 1,
		}
		if err := repos.Investigations.Create(ctx, closedInv); err != nil {
			return fmt.Errorf("create closed investigation: %w", err)
		}
		openInv := newInvestigation(ctx, t, repos, cluster.ID)
		closedBig := newStatusEvidence(ctx, t, repos, closedInv.ID, bigStatusRaw("e"))
		newStatusEvidence(ctx, t, repos, closedInv.ID, `{"data":"small"}`)
		newStatusEvidence(ctx, t, repos, openInv.ID, bigStatusRaw("f"))

		ids, err := repos.Retention.ListClosedWithCompleteEvidence(ctx, maxBytes)
		if err != nil {
			return fmt.Errorf("list closed complete: %w", err)
		}
		if len(ids) != 1 || ids[0].String() != closedInv.ID.String() {
			t.Fatalf("enumeration = %v, chcem len closed investigáciu %s", ids, closedInv.ID)
		}

		// už downsized riadok (complete=false) sa nevracia → idempotencia.
		if err := repos.EvidenceStatus.MarkIncomplete(ctx, closedBig.ID); err != nil {
			return fmt.Errorf("mark incomplete: %w", err)
		}
		ids, err = repos.Retention.ListClosedWithCompleteEvidence(ctx, maxBytes)
		if err != nil {
			return fmt.Errorf("list po mark incomplete: %w", err)
		}
		eq(t, "enumeration po downsizingu", len(ids), 0)
		return nil
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
