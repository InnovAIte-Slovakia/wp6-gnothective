// CT-1 follow-up — cluster-split adaptér wiring testy
// (clustersplit.go). Post-!44 cmd wiring bol pod -short 0 % (celý súbor Split +
// helpery), preto test-only doplnenie bez zásahu do produkcie (AC3).
//
// Dve časti:
//  1. čisté helpery nad fakovacím store.Repos{Clusters} (rozhranie → bez DB):
//     parseSplitIDs/parseClusterID/parseAndDedupeMembers/resolveSplitTarget/
//     moveOne/mapGetError/mapMemberError/mergedBy — fail-loud validácia UUID,
//     dedup, create-new vs get-existing cieľ, mapovanie chýb store → api.
//     Happy cesty využívajú existujúci fakeClusters (funnel_test.go); error
//     vetvy (RemoveMember→ErrNotFound, AddMember→internal) malý errClusterRepo.
//  2. Split nad reálnou schémou (startGoldenSchema, type-2 DB-backed pattern z
//     ct1_store_db_test.go): atómová transakcia, MemberCount snapshot, actor →
//     merged_by. Bez dockeru sa SKIPne (goldenDBSkipReason) aby -short ostal
//     hermetický; lokálne/CI s dockerom beží.
package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// errClusterRepo — ClusterRepository s injektovateľnými chybami pre moveOne error
// vetvy (happy cestu rieši existujúci fakeClusters). Implementuje celé rozhranie.
type errClusterRepo struct {
	removeErr error
	addErr    error
}

func (e *errClusterRepo) Create(context.Context, store.ProblemCluster) error { return nil }
func (e *errClusterRepo) Get(context.Context, pgtype.UUID) (store.ProblemCluster, error) {
	return store.ProblemCluster{}, store.ErrNotFound
}
func (e *errClusterRepo) Update(context.Context, store.ProblemCluster) error { return nil }
func (e *errClusterRepo) Delete(context.Context, pgtype.UUID) error          { return nil }
func (e *errClusterRepo) List(context.Context, int32) ([]store.ProblemCluster, error) {
	return nil, nil
}
func (e *errClusterRepo) AddMember(context.Context, store.ClusterMember) error { return e.addErr }
func (e *errClusterRepo) RemoveMember(context.Context, pgtype.UUID, pgtype.UUID) error {
	return e.removeErr
}
func (e *errClusterRepo) ListMembers(context.Context, pgtype.UUID) ([]store.ClusterMember, error) {
	return nil, nil
}
func (e *errClusterRepo) ListClustersForInstance(context.Context, pgtype.UUID, int32) ([]store.ProblemCluster, error) {
	return nil, nil
}
func (e *errClusterRepo) MemberCount(context.Context, pgtype.UUID) (int64, error) {
	return 0, nil
}

// ---- parseClusterID / parseSplitIDs ------------------------------------------

// TestParseClusterID — platný UUIDv7 → UUID; neplatný → 400 validation s popisom triedy.
func TestParseClusterID(t *testing.T) {
	uid, serr := parseClusterID(store.NewID().String(), "source cluster")
	if serr != nil {
		t.Fatalf("platný ID = %v", serr)
	}
	if uid == (pgtype.UUID{}) {
		t.Error("platné ID nesmie byť zero-value")
	}
	if _, serr := parseClusterID("nie-uuid", "source cluster"); serr == nil || serr.Kind != api.SplitErrValidation {
		t.Errorf("neplatné ID = %+v, chcem validation", serr)
	}
}

// TestParseSplitIDs — zdroj mandatory (chyba → validation), cieľ voliteľný
// (prázdny → targetUID zero; neprázdny → parse).
func TestParseSplitIDs(t *testing.T) {
	src := store.NewID().String()
	// cieľ prázdny → targetUID zero
	sUID, tUID, serr := parseSplitIDs(src, "")
	if serr != nil || sUID == (pgtype.UUID{}) || tUID != (pgtype.UUID{}) {
		t.Errorf("prázdny cieľ = (%v,%v,%v)", sUID, tUID, serr)
	}
	// cieľ platný → obe UUID
	tgt := store.NewID().String()
	sUID2, tUID2, serr := parseSplitIDs(src, tgt)
	if serr != nil || sUID2.String() != src || tUID2.String() != tgt {
		t.Errorf("platný cieľ = (%v,%v,%v)", sUID2, tUID2, serr)
	}
	// zdroj neplatný → validation
	if _, _, serr := parseSplitIDs("x", ""); serr == nil || serr.Kind != api.SplitErrValidation {
		t.Errorf("zlý zdroj = %+v, chcem validation", serr)
	}
	// cieľ neplatný → validation
	if _, _, serr := parseSplitIDs(src, "x"); serr == nil || serr.Kind != api.SplitErrValidation {
		t.Errorf("zlý cieľ = %+v, chcem validation", serr)
	}
}

// TestParseAndDedupeMembers — dedup (poradie zachované), prázdne reťazce skip,
// neplatný člen → validation s detailom člena, prázdny výsledok → validation.
func TestParseAndDedupeMembers(t *testing.T) {
	a := store.NewID().String()
	b := store.NewID().String()
	// dedup + poradie: a,a,b,"",a → [a,b]
	uids, serr := parseAndDedupeMembers([]string{a, a, "", b, a})
	if serr != nil {
		t.Fatalf("dedup = %v", serr)
	}
	if len(uids) != 2 || uids[0].String() != a || uids[1].String() != b {
		t.Errorf("dedup výsledok = %v, chcem [a,b]", uids)
	}
	// neplatný člen → validation s detailom
	if _, serr := parseAndDedupeMembers([]string{"nie-uuid"}); serr == nil || serr.Kind != api.SplitErrValidation {
		t.Errorf("neplatný člen = %+v, chcem validation", serr)
	}
	// prázdny výsledok (samé prázdne) → validation
	if _, serr := parseAndDedupeMembers([]string{"", "  "}); serr == nil || serr.Kind != api.SplitErrValidation {
		t.Errorf("prázdny výsledok = %+v, chcem validation", serr)
	}
}

// ---- resolveSplitTarget ------------------------------------------------------

// TestResolveSplitTargetCreateNew — prázdny targetClusterID → VYTVORÍ nový klaster
// (kategória + shared_anchors zo zdroja, created/updated = mergedAt) a vráti
// vygenerované ID + jeho string.
func TestResolveSplitTargetCreateNew(t *testing.T) {
	fc := newFakeClusters()
	source := store.ProblemCluster{ID: store.NewID(), Category: "cat", SharedAnchors: []byte("anchors")}
	mergedAt := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	targetUUID, targetID, serr := resolveSplitTarget(context.Background(), store.Repos{Clusters: fc}, "", pgtype.UUID{}, source, mergedAt)
	if serr != nil {
		t.Fatalf("create-new = %v", serr)
	}
	if targetID != targetUUID.String() {
		t.Errorf("vrátené ID = %s / %s", targetID, targetUUID.String())
	}
	// nový klaster vznikol (counts: 1 klaster, 0 členov)
	if n, _ := fc.counts(); n != 1 {
		t.Errorf("počet kôp = %d, chcem 1 (nový cieľ vytvorený)", n)
	}
	created, gerr := fc.Get(context.Background(), targetUUID)
	if gerr != nil {
		t.Fatalf("Get nového cieľa: %v", gerr)
	}
	if created.Category != source.Category || string(created.SharedAnchors) != string(source.SharedAnchors) {
		t.Errorf("kopía kategórie/anchorov = %+v", created)
	}
	if !created.CreatedAt.Equal(mergedAt) || !created.UpdatedAt.Equal(mergedAt) {
		t.Errorf("created/updated = %v/%v, chcem mergedAt %v", created.CreatedAt, created.UpdatedAt, mergedAt)
	}
}

// TestResolveSplitTargetExisting — neprázdny targetClusterID + existujúci cieľ →
// Get OK, vráti pôvodné targetClusterID (nie vygenerované), žiadny nový vznik.
func TestResolveSplitTargetExisting(t *testing.T) {
	fc := newFakeClusters()
	targetID := store.NewID()
	if err := fc.Create(context.Background(), store.ProblemCluster{ID: targetID, Category: "exist"}); err != nil {
		t.Fatalf("seed cieľ: %v", err)
	}
	source := store.ProblemCluster{ID: store.NewID()}
	mergedAt := time.Now()
	targetUUID, targetStr, serr := resolveSplitTarget(context.Background(), store.Repos{Clusters: fc}, targetID.String(), targetID, source, mergedAt)
	if serr != nil {
		t.Fatalf("existing = %v", serr)
	}
	if targetUUID != targetID || targetStr != targetID.String() {
		t.Errorf("existing cieľ = %s/%s", targetStr, targetID.String())
	}
	if n, _ := fc.counts(); n != 1 {
		t.Errorf("existujúci cieľ sa NESMIE znovu vytvoriť (counts = %d, chcem 1)", n)
	}
}

// TestResolveSplitTargetMissing — neprázdny cieľ, ktorý neexistuje → Get ErrNotFound
// → 404 TargetNotFound.
func TestResolveSplitTargetMissing(t *testing.T) {
	fc := newFakeClusters()
	missing := store.NewID()
	_, _, serr := resolveSplitTarget(context.Background(), store.Repos{Clusters: fc}, missing.String(), missing, store.ProblemCluster{}, time.Now())
	if serr == nil || serr.Kind != api.SplitErrTargetNotFound {
		t.Errorf("chybajúci cieľ = %+v, chcem TargetNotFound", serr)
	}
}

// ---- moveOne -----------------------------------------------------------------

// TestMoveOne — RemoveMember(source) + AddMember(target) (merged_by=actor);
// člen sa presunie zo zdroja do cieľa; RemoveMember ErrNotFound → MemberNotInSource;
// AddMember iná chyba → Internal.
func TestMoveOne(t *testing.T) {
	ctx := context.Background()
	source := store.NewID()
	target := store.NewID()
	member := store.NewID()
	mergedAt := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	actor := "oper@x"

	// happy cesta (fakeClusters): člen pred splitom v zdroji
	fc := newFakeClusters()
	if err := fc.Create(ctx, store.ProblemCluster{ID: source}); err != nil {
		t.Fatalf("seed zdroj: %v", err)
	}
	if err := fc.AddMember(ctx, store.ClusterMember{ClusterID: source, ProblemInstanceID: member, MergedAt: mergedAt}); err != nil {
		t.Fatalf("seed člen: %v", err)
	}
	if serr := moveOne(ctx, store.Repos{Clusters: fc}, source, target, member, mergedAt, actor); serr != nil {
		t.Fatalf("moveOne happy = %v", serr)
	}
	if src, _ := fc.ListMembers(ctx, source); len(src) != 0 {
		t.Errorf("zdroj po moveOne má %d členov, chcem 0", len(src))
	}
	if tgt, _ := fc.ListMembers(ctx, target); len(tgt) != 1 || tgt[0].ProblemInstanceID != member {
		t.Errorf("cieľ po moveOne = %+v, chcem [member]", tgt)
	}

	// RemoveMember not-found → MemberNotInSource
	fcErr := store.Repos{Clusters: &errClusterRepo{removeErr: store.ErrNotFound}}
	if serr := moveOne(ctx, fcErr, source, target, member, mergedAt, actor); serr == nil || serr.Kind != api.SplitErrMemberNotInSource {
		t.Errorf("RemoveMember ErrNotFound = %+v, chcem MemberNotInSource", serr)
	}

	// AddMember iná chyba → Internal
	fcInt := store.Repos{Clusters: &errClusterRepo{addErr: errors.New("db boom")}}
	if serr := moveOne(ctx, fcInt, source, target, member, mergedAt, actor); serr == nil || serr.Kind != api.SplitErrInternal {
		t.Errorf("AddMember chyba = %+v, chcem Internal", serr)
	}
}

// ---- mapGetError / mapMemberError / mergedBy ---------------------------------

// TestMapGetError — store.ErrNotFound → vráti notFound (404); iná chyba → Internal.
func TestMapGetError(t *testing.T) {
	notFound := api.NewSplitSourceNotFound("s")
	if got := mapGetError(store.ErrNotFound, notFound); got.Kind != api.SplitErrSourceNotFound {
		t.Errorf("ErrNotFound = %+v, chcem notFound", got)
	}
	if got := mapGetError(errors.New("boom"), notFound); got.Kind != api.SplitErrInternal {
		t.Errorf("iná chyba = %+v, chcem Internal", got)
	}
}

// TestMapMemberError — store.ErrNotFound → MemberNotInSource (s detailom člena);
// iná chyba → Internal.
func TestMapMemberError(t *testing.T) {
	if got := mapMemberError(store.ErrNotFound, "m"); got.Kind != api.SplitErrMemberNotInSource || got.Detail != "m" {
		t.Errorf("ErrNotFound = %+v, chcem MemberNotInSource/m", got)
	}
	if got := mapMemberError(errors.New("boom"), "m"); got.Kind != api.SplitErrInternal {
		t.Errorf("iná chyba = %+v, chcem Internal", got)
	}
}

// TestMergedBy — prázdny actor = NULL merged_by (neoverená identita); neprázdny
// actor = Text(actor) (overený operátor).
func TestMergedBy(t *testing.T) {
	if got := mergedBy(""); got.Valid {
		t.Error("prázdny actor → merged_by musí byť NULL")
	}
	if got := mergedBy("oper@x"); !got.Valid || got.String != "oper@x" {
		t.Errorf("actor → merged_by = %+v, chcem oper@x", got)
	}
}

// ---- Split nad reálnou schémou (DB-backed, type-2) ---------------------------

// TestSplitRealDB — Split je JEDNA atómová transakcia (Begin → Get zdroja →
// Get-or-Create cieľ → per člen RemoveMember+AddMember → MemberCount snapshot →
// Commit). Overené nad reálnym Postgresom (startGoldenSchema); bez dockeru sa
// SKIPne (goldenDBSkipReason) aby -short ostal hermetický.
func TestSplitRealDB(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("golden DB nedostupná — Split DB subtest skipnutý: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := context.Background()
	mergedAt := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	adapter := newClusterSplitAdapter(pool, repos, func() time.Time { return mergedAt })

	// zásobník: zdrojový klaster + člen (problem_instance musí existovať pre členstvo)
	sourceID := store.NewID()
	if err := repos.Clusters.Create(ctx, store.ProblemCluster{ID: sourceID, Category: "ct1-split", CreatedAt: mergedAt, UpdatedAt: mergedAt}); err != nil {
		t.Fatalf("seed source cluster: %v", err)
	}
	memberID := store.NewID()
	if err := repos.Problems.Create(ctx, store.ProblemInstance{ID: memberID, Fingerprint: "ct1-" + memberID.String(), FirstSeen: mergedAt, LastSeen: mergedAt, State: "active"}); err != nil {
		t.Fatalf("seed problem instance: %v", err)
	}
	if err := repos.Clusters.AddMember(ctx, store.ClusterMember{ClusterID: sourceID, ProblemInstanceID: memberID, MergedAt: mergedAt}); err != nil {
		t.Fatalf("seed člen v zdroji: %v", err)
	}

	// Split do NOVÉHO klastra (targetClusterID prázdny)
	outcome, serr := adapter.Split(ctx, sourceID.String(), "", []string{memberID.String()}, "oper@x")
	if serr != nil {
		t.Fatalf("Split (nový cieľ): %+v", serr)
	}
	if outcome.Moved != 1 || outcome.SourceRemaining != 0 || outcome.TargetClusterID == "" {
		t.Errorf("outcome = %+v, chcem moved=1 remaining=0 target!=prázdne", outcome)
	}
	// nový cieľ existuje + člen je v ňom s merged_by=oper@x
	targetID, perr := store.ParseUUID(outcome.TargetClusterID)
	if perr != nil {
		t.Fatalf("TargetClusterID nie je UUID: %v", perr)
	}
	target, gerr := repos.Clusters.Get(ctx, targetID)
	if gerr != nil {
		t.Fatalf("nový cieľ Get: %v", gerr)
	}
	if target.Category != "ct1-split" {
		t.Errorf("nový cieľ kategória = %q, chcem ct1-split (kopía zo zdroja)", target.Category)
	}
	members, lerr := repos.Clusters.ListMembers(ctx, targetID)
	if lerr != nil {
		t.Fatalf("ListMembers cieľa: %v", lerr)
	}
	if len(members) != 1 || members[0].ProblemInstanceID != memberID || !members[0].MergedBy.Valid || members[0].MergedBy.String != "oper@x" {
		t.Errorf("člen v cieli = %+v, chcem memberID s merged_by=oper@x", members)
	}
	// zdroj po presune: 0 členov
	srcRemaining, cerr := repos.Clusters.MemberCount(ctx, sourceID)
	if cerr != nil {
		t.Fatalf("MemberCount zdroja: %v", cerr)
	}
	if srcRemaining != 0 {
		t.Errorf("zdroj po split má %d členov, chcem 0", srcRemaining)
	}

	// Split do EXISTUJÚCEHO cieľa: druhý člen → existujúci target
	member2 := store.NewID()
	if err := repos.Problems.Create(ctx, store.ProblemInstance{ID: member2, Fingerprint: "ct1b-" + member2.String(), FirstSeen: mergedAt, LastSeen: mergedAt, State: "active"}); err != nil {
		t.Fatalf("seed problém 2: %v", err)
	}
	if err := repos.Clusters.AddMember(ctx, store.ClusterMember{ClusterID: sourceID, ProblemInstanceID: member2, MergedAt: mergedAt}); err != nil {
		t.Fatalf("seed člen 2 v zdroji: %v", err)
	}
	outcome2, serr := adapter.Split(ctx, sourceID.String(), targetID.String(), []string{member2.String()}, "")
	if serr != nil {
		t.Fatalf("Split (existujúci cieľ): %+v", serr)
	}
	if outcome2.TargetClusterID != targetID.String() || outcome2.Moved != 1 {
		t.Errorf("existujúci cieľ outcome = %+v", outcome2)
	}
	// platný ale neexistujúci zdroj → Get ErrNotFound → SourceNotFound (404);
	// neplatný FORMÁT zdroja vracia Validation už z parseSplitIDs (overené v TestParseClusterID)
	if _, serr := adapter.Split(ctx, store.NewID().String(), "", []string{member2.String()}, ""); serr == nil || serr.Kind != api.SplitErrSourceNotFound {
		t.Errorf("neexistujúci zdroj = %+v, chcem SourceNotFound", serr)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
