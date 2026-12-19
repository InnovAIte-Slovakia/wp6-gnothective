// Selektívna retencia plných dôkazov pri close — cmd testy (review finding
// S5). Pokrývajú: poradie OnClosed hookov (materialize MUSÍ byť pred
// downsizingom), presné zloženie keep-setu (report claims/root_cause/decisive +
// hypothesis evidence_ids/eliminated_by + investigation_memory), per-row bounded
// render kandidátov, best-effort kontrakt (chyba hook nezastaví chain) a
// fail-closed keep-set (nedostupný keep-set = žiadny downsizing), plus
// retention-run backstop sweep.
package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// seqEvidenceRepo — EvidenceRepository pre test poradia hookov: MaterializeExcerpts
// zapíše "materialize" do zdieľaného seq (ostatné metódy sú stuby).
type seqEvidenceRepo struct {
	seq   *[]string
	found bool
}

func (r *seqEvidenceRepo) Create(context.Context, store.Evidence) error { return nil }
func (r *seqEvidenceRepo) Get(context.Context, pgtype.UUID) (store.Evidence, error) {
	return store.Evidence{}, store.ErrNotFound
}
func (r *seqEvidenceRepo) ListByInvestigation(context.Context, pgtype.UUID) ([]store.Evidence, error) {
	return nil, nil
}
func (r *seqEvidenceRepo) Delete(context.Context, pgtype.UUID) error { return nil }
func (r *seqEvidenceRepo) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return 0, nil
}
func (r *seqEvidenceRepo) MaterializeExcerpts(context.Context, pgtype.UUID) (bool, error) {
	if r.seq != nil {
		*r.seq = append(*r.seq, "materialize")
	}
	return r.found, nil
}

// reportingRepos — montáž Repos pre keep-set/hook testy: report s claim ids,
// prázdne hypotézy a pamäť (volajúci prepíše podľa potreby).
func reportingRepos(reportJSON string) store.Repos {
	return store.Repos{
		Reports:             &fakeReportRepo{existing: &store.Report{JSON: []byte(reportJSON)}},
		Hypotheses:          &fakeHypothesisRepo{},
		InvestigationMemory: &fakeInvestigationMemoryRepo{},
	}
}

// bigRawForTest — platné JSON väčšie ako bajtový strop (kandidát).
func bigRawForTest(tag string) []byte {
	return []byte(`{"data":"` + strings.Repeat(tag, 5000) + `"}`)
}

// uuidStrings — porovnateľný tvar zoznamu UUID pre asserty.
func uuidStrings(ids []pgtype.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// TestOnClosedRetentionOrderingMaterializeFirst — poradie v chaine je
// load-bearing: excerpty sa materializujú z PLNÝCH payloadov, downsizing beží
// až po nich (fake sequence capture).
func TestOnClosedRetentionOrderingMaterializeFirst(t *testing.T) {
	invID := store.NewID()
	keepEv := store.NewID()
	seq := []string{}
	repos := reportingRepos(`{"claims":[{"evidence_ids":["` + keepEv.String() + `"]}],"root_cause":{"evidence_ids":[]}}`)
	repos.Evidence = &seqEvidenceRepo{seq: &seq, found: true}
	repos.EvidenceStatus = &fakeEvidenceStatusRepo{seq: &seq}

	log := invLogger{log: discardLogger()}
	hook := chainOnClosed(
		onClosedMaterialize(repos, log),
		onClosedMemoryRetention(repos, nil, log),
	)
	hook(context.Background(), invID.String())

	if want := []string{"materialize", "retention"}; !slices.Equal(seq, want) {
		t.Fatalf("poradie hookov = %v, chcem %v", seq, want)
	}
}

// TestMemoryRetentionKeepSetUnion — keep-set je presne zjednotenie:
// claims[].evidence_ids ∪ root_cause.evidence_ids ∪ decisive_evidence_ids ∪
// hypothesis.evidence_ids ∪ hypothesis.eliminated_by ∪ memory.evidence_ids;
// duplicity sa deduplikujú, poradie je deterministické (sorted).
func TestMemoryRetentionKeepSetUnion(t *testing.T) {
	invID := store.NewID()
	claim, root, decisive := store.NewID(), store.NewID(), store.NewID()
	hypEv, eliminated, memOnly, shared := store.NewID(), store.NewID(), store.NewID(), store.NewID()
	repos := reportingRepos(`{"claims":[{"evidence_ids":["` + claim.String() + `","` + shared.String() + `"]}],` +
		`"root_cause":{"evidence_ids":["` + root.String() + `"]},` +
		`"decisive_evidence_ids":["` + decisive.String() + `"]}`)
	repos.Hypotheses = &fakeHypothesisRepo{listRows: []store.Hypothesis{{
		EvidenceIDs:  []pgtype.UUID{hypEv},
		EliminatedBy: []pgtype.UUID{eliminated},
	}}}
	repos.InvestigationMemory = &fakeInvestigationMemoryRepo{rows: []store.InvestigationMemory{{
		EvidenceIDs: []pgtype.UUID{memOnly, shared},
	}}}

	got, err := memoryRetentionKeepSet(context.Background(), repos, invID)
	if err != nil {
		t.Fatalf("keep-set: %v", err)
	}
	want := []string{claim.String(), root.String(), decisive.String(), hypEv.String(),
		eliminated.String(), memOnly.String(), shared.String()}
	slices.Sort(want)
	if diff := uuidStrings(got); !slices.Equal(diff, want) {
		t.Fatalf("keep-set = %v, chcem %v", diff, want)
	}
}

// TestOnClosedRetentionRendersCandidateRows — kandidáti zo store sa renderujú
// PER-ROW (hlavička pôvodného obsahu + part-A príznak) a zapisujú jedným batch
// volaním; keep-set sa posiela do kandidátového SELECTu, strop = 4096 B.
func TestOnClosedRetentionRendersCandidateRows(t *testing.T) {
	invID := store.NewID()
	keepEv := store.NewID()
	rawA, rawB := bigRawForTest("a"), bigRawForTest("b")
	status := &fakeEvidenceStatusRepo{
		candidates: []store.EvidenceDownsizeCandidate{
			{ID: store.NewID(), RawResult: rawA, RawBytes: int64(len(rawA))},
			{ID: store.NewID(), RawResult: rawB, RawBytes: int64(len(rawB))},
		},
		batchBytes: 777,
	}
	repos := reportingRepos(`{"claims":[{"evidence_ids":["` + keepEv.String() + `"]}],"root_cause":{"evidence_ids":[]}}`)
	repos.EvidenceStatus = status

	var logs bytes.Buffer
	hook := onClosedMemoryRetention(repos, nil, invLogger{log: slog.New(slog.NewJSONHandler(&logs, nil))})
	hook(context.Background(), invID.String())

	if status.listMin != evidenceDownsizeHeadBytes {
		t.Fatalf("listMin = %d, chcem %d", status.listMin, evidenceDownsizeHeadBytes)
	}
	if !slices.Equal(uuidStrings(status.listKeep), []string{keepEv.String()}) {
		t.Fatalf("keep-set do SELECTu = %v, chcem [%s]", uuidStrings(status.listKeep), keepEv)
	}
	if len(status.batched) != 2 {
		t.Fatalf("batch rows = %d, chcem 2", len(status.batched))
	}
	for i := range status.batched {
		bounded := status.batched[i].BoundedRaw
		if !textutil.HasTruncationFlag(bounded) {
			t.Fatalf("riadok %d: bounded forma nemá part-A príznak", i)
		}
		orig := textutil.EnvelopeText(string(status.candidates[i].RawResult))
		if !strings.Contains(textutil.EnvelopeText(string(bounded)), orig[:200]) {
			t.Fatalf("riadok %d: bounded forma nestráca hlavičku pôvodného obsahu", i)
		}
	}
	if !strings.Contains(logs.String(), `"bytes_removed":777`) {
		t.Fatalf("Info log neniesol bytes_removed (S6 seam): %s", logs.String())
	}
}

// TestOnClosedRetentionBestEffort — chyba downsizingu NESMIE zastaviť chain
// (best-effort OnClosed kontrakt) a must WARN; nedostupný keep-set =
// fail-closed (žiadny kandidátový SELECT, žiadny zápis).
func TestOnClosedRetentionBestEffort(t *testing.T) {
	invID := store.NewID()

	t.Run("downsize error → WARN + chain pokračuje", func(t *testing.T) {
		var logs bytes.Buffer
		status := &fakeEvidenceStatusRepo{listErr: errors.New("db boom")}
		repos := reportingRepos(`{"claims":[],"root_cause":{"evidence_ids":[]}}`)
		repos.EvidenceStatus = status
		after := false
		hook := chainOnClosed(
			onClosedMemoryRetention(repos, nil, invLogger{log: slog.New(slog.NewJSONHandler(&logs, nil))}),
			func(context.Context, string) { after = true },
		)
		hook(context.Background(), invID.String())
		if !after {
			t.Fatal("chyba downsizingu zastavila OnClosed chain")
		}
		if !strings.Contains(logs.String(), "downsizing zlyhal") {
			t.Fatalf("chýba WARN o zlyhaní downsizingu: %s", logs.String())
		}
	})

	t.Run("keep-set error → fail-closed, žiadny zápis", func(t *testing.T) {
		var logs bytes.Buffer
		status := &fakeEvidenceStatusRepo{}
		repos := store.Repos{
			EvidenceStatus:      status,
			Reports:             &fakeReportRepo{getErr: errors.New("report down")},
			Hypotheses:          &fakeHypothesisRepo{},
			InvestigationMemory: &fakeInvestigationMemoryRepo{},
		}
		onClosedMemoryRetention(repos, nil, invLogger{log: slog.New(slog.NewJSONHandler(&logs, nil))})(context.Background(), invID.String())
		if status.listCalls != 0 || len(status.batched) != 0 {
			t.Fatalf("fail-closed porušené: listCalls=%d batched=%d", status.listCalls, len(status.batched))
		}
		if !strings.Contains(logs.String(), "fail-closed") {
			t.Fatalf("chýba WARN o fail-closed: %s", logs.String())
		}
	})
}

// TestRetentionSweepDownsizeBackstop — retention-run sweep downsizinguje
// closed investigáciu s kandidátmi (zdieľaný keep-set + store batch) a summary
// nesie počty; druhý beh nad tými istými dátami je no-op (store complete guard).
func TestRetentionSweepDownsizeBackstop(t *testing.T) {
	closedInv := store.NewID()
	raw := bigRawForTest("c")
	status := &fakeEvidenceStatusRepo{
		candidates: []store.EvidenceDownsizeCandidate{
			{ID: store.NewID(), RawResult: raw, RawBytes: int64(len(raw))},
		},
		batchBytes: 4321,
	}
	repos := store.Repos{
		Retention:           &fakeRetentionRepo{listIDs: []pgtype.UUID{closedInv}, delSeq: []int64{0}, completeIDs: []pgtype.UUID{closedInv}},
		Evidence:            retFakeEvidence{found: true},
		Events:              fakeEventsRepo{delN: 0},
		EvidenceStatus:      status,
		Reports:             &fakeReportRepo{existing: &store.Report{JSON: []byte(`{"claims":[],"root_cause":{"evidence_ids":[]}}`)}},
		Hypotheses:          &fakeHypothesisRepo{},
		InvestigationMemory: &fakeInvestigationMemoryRepo{},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow()), retBootFixedNow())
	if code != 0 {
		t.Fatalf("exit = %d, ErrCount = %d", code, s.ErrCount)
	}
	if s.DownsizedRows != 1 || s.DownsizedBytes != 4321 {
		t.Fatalf("summary downsized = %d/%d, chcem 1/4321", s.DownsizedRows, s.DownsizedBytes)
	}
	if status.listCalls != 1 {
		t.Fatalf("kandidátový SELECT = %d, chcem 1 (len closed investigácia)", status.listCalls)
	}
}

// TestRetentionSweepDownsizeKeepSetError — keep-set nedostupný v backstope =
// fail-closed (žiadny zápis) + errors counter → exit 1 (denný job nesmie ticho
// preskočiť chybu).
func TestRetentionSweepDownsizeKeepSetError(t *testing.T) {
	closedInv := store.NewID()
	status := &fakeEvidenceStatusRepo{candidates: []store.EvidenceDownsizeCandidate{{ID: store.NewID()}}}
	repos := store.Repos{
		Retention:           &fakeRetentionRepo{listIDs: []pgtype.UUID{}, delSeq: []int64{0}, completeIDs: []pgtype.UUID{closedInv}},
		Evidence:            retFakeEvidence{found: true},
		Events:              fakeEventsRepo{delN: 0},
		EvidenceStatus:      status,
		Reports:             &fakeReportRepo{getErr: errors.New("report down")},
		Hypotheses:          &fakeHypothesisRepo{},
		InvestigationMemory: &fakeInvestigationMemoryRepo{},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow()), retBootFixedNow())
	if code != 1 || s.ErrCount != 1 {
		t.Fatalf("exit=%d ErrCount=%d, chcem 1/1", code, s.ErrCount)
	}
	if status.listCalls != 0 || len(status.batched) != 0 {
		t.Fatalf("fail-closed porušené: listCalls=%d batched=%d", status.listCalls, len(status.batched))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
