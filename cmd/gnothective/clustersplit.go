// POST /api/v1/clusters/{id}/split — kompozičný adaptér (requirement, GitLab issue
// #17; frozen-spec S3; F-205, E-03/E-03b). Jediné miesto, kde sa
// api-seam ClusterSplitControl (internal/api/clustersplit.go, konzument) stretne
// so store repository + pgx transakciou — vrstvenie §4.5: api nepozná
// store, preto seam deklarovaný konzumentom a implementáciu + mapovanie chýb
// nasadzuje tento adaptér (rovnaký režim ako problemAckAdapter/actions.go).
//
// Disciplína: wiring-only + transakčná atomickosť. Adaptér mapuje typy
// (pgtype.UUID ↔ string) a obaľa store chyby do api-lokálnej slovnej zásoby
// (SplitError: Validation 400 / SourceNotFound 404 / TargetNotFound 404 /
// MemberNotInSource 409 / Internal 500). Rozhodovaciu logiku (ktorý člen patrí
// do zdroja) drží store; tu je len transakčný split + preklad chýb.
package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakt: adaptér plní práve svoj api seam (rovnaký dôvod ako
// actions.go:30 investigationActionsAdapter a problemack.go:23). Hodnotový typ
// (nie pointer) = rovnaký vzor ako ostatné cmd adaptéry; montáž v main.go.
var _ api.ClusterSplitControl = clusterSplitAdapter{}

// clusterSplitAdapter — api.ClusterSplitControl nad store.ClusterRepository
// (E-03/E-03b) a pgx transakciou. Split je JEDNA atómová transakcia
// (Get zdroja → cieľ Get-or-Create → per člen RemoveMember(source) +
// AddMember(target) → Commit, research fact §U2): zlyhanie ktoréhokoľvek kroku
// = rollback celého splitu, žiadny polo-rozdelený klaster (fail-closed,
// §DS-05 — rovnaká kultúra ako lokiPullStore.CommitChunk).
//
// actor/merged_by: E-03b merged_by je audit stopa KTO kopl pridal (merged_at +
// merged_by, E-03b). Strojový merge stampuje "l3-correlation"
// (l3MergedBy, funnel_l4.go:59); manuálny operátorský split preto stampuje
// živého aktéra — inak by sa ručná zmena tvárila ako strojová (klam). actor
// prichádza z handler reťazca (api IdentityFrom, ten istý zdroj ako audit
// záznam audit.go:125; mutácia je za protectMutating → auth overí identitu skôr
// než handler). Prázdny actor = neoverená identita (nemontovaný authenticator,
// open parita — v praxi za auth nemožné) → merged_by = NULL (store.NullText):
// neznáme "kým" sa nezamlčí falošným menom (rovnaký dôvod ako
// audit anonymousSubject fallback).
type clusterSplitAdapter struct {
	pool  *pgxpool.Pool // Begin/Rollback/Commit (lokipull CommitChunk precedent)
	repos store.Repos   // Clusters repository (Get/Create/AddMember/RemoveMember/MemberCount)
	now   func() time.Time
}

// newClusterSplitAdapter — konštrukcia. now nil → time.Now (problemack precedent).
// pool aj repos sú nevyhnutné: pool pre Begin (transakcia), repos pre repository
// nad tx. Celý split ide vnútri jednej tx nad NewRepos(tx) (research fact §U2),
// preto Get zdroja NIE je potrebné robiť nad pool-om vopred — ide už vnútri tx.
func newClusterSplitAdapter(pool *pgxpool.Pool, repos store.Repos, now func() time.Time) clusterSplitAdapter {
	if now == nil {
		now = time.Now
	}
	return clusterSplitAdapter{pool: pool, repos: repos, now: now}
}

// Split — rozdelenie klastra (frozen-spec S1, research fact §U2). sourceClusterID
// = {id} z URL, targetClusterID = cieľ (prázdny = vytvoriť nový),
// memberInstanceIDs = členovia na presun. Handler členov už deduplikoval; adaptér
// deduplikuje ZNOVU z obrany do hĺbky (parseAndDedupeMembers), aby RemoveMember
// toho istého člena dvakrát nespôsobil falošný MemberNotInSource (409).
//
// Transakčný recept rozdelený na tri helpery (každý krok = jedna logická
// jednotka, gocognit pod controlou): parseSplitIDs (tvar ID), resolveSplitTarget
// (cieľ Get-or-Create), moveOne (per člen RemoveMember+AddMember).
func (a clusterSplitAdapter) Split(ctx context.Context, sourceClusterID, targetClusterID string, memberInstanceIDs []string, actor string) (api.SplitOutcome, *api.SplitError) {
	// (0) ID tvary: zdroj (mandatory) + voliteľný cieľ. Neplatný tvar = 400
	// Validation (chi dal holý reťazec, nie UUID).
	sourceUID, targetUID, serr := parseSplitIDs(sourceClusterID, targetClusterID)
	if serr != nil {
		return api.SplitOutcome{}, serr
	}
	// členovia: platný UUIDv7 tvar + deduplikácia (poradím zachovaná). Vráti
	// priamo pgtype.UUID, aby moveOne neprepočítaval ParseUUID znova (jediný
	// bod overenia gramotnosti, research fact U2: dedup BEFORE loop).
	members, merr := parseAndDedupeMembers(memberInstanceIDs)
	if merr != nil {
		return api.SplitOutcome{}, merr
	}

	// Transakcia (lokipull CommitChunk precedent, research fact §U2): celý split
	// je jedna atómová jednotka. Rollback v defer je po úspešnom Commite neúspešný
	// no-op — poistka proti neukončenej tx pri skorej chybe (pool by inak unikal).
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		// begin zlyhal = nedostupnosť DB, nie logická chyba; detail neodhaľujeme.
		return api.SplitOutcome{}, api.NewSplitInternal()
	}
	defer func() { _ = tx.Rollback(ctx) }()

	repos := store.NewRepos(tx)
	mergedAt := a.now()

	// (1) zdroj existuje? Get → ErrNotFound = 404 SourceNotFound; iná chyba = 500.
	source, err := repos.Clusters.Get(ctx, sourceUID)
	if err != nil {
		return api.SplitOutcome{}, mapGetError(err, api.NewSplitSourceNotFound(sourceClusterID))
	}

	// (2) cieľ: prázdny → VYTVORÍ nový (kopíruje kategóriu + shared_anchors zo
	// zdroja; id-gen store.NewID() = UUIDv7, identický s funnel L3 mergeGroup,
	// funnel_l4.go:420). Neprázdny → Get existujúceho (ErrNotFound = 404).
	targetUUID, targetID, serr := resolveSplitTarget(ctx, repos, targetClusterID, targetUID, source, mergedAt)
	if serr != nil {
		return api.SplitOutcome{}, serr
	}

	// (3) per člen: opustiť zdroj + vstúpiť do cieľa (moveOne).
	for _, memberUID := range members {
		if serr := moveOne(ctx, repos, sourceUID, targetUUID, memberUID, mergedAt, actor); serr != nil {
			return api.SplitOutcome{}, serr
		}
	}

	// (4) zostatok členov zdroja po presune — SNAPSHOT vnútri tx, pred Commit
	// (iný count mimo tx by mohol vidieť už nezrolovaný stav súbežného splitu).
	remaining, err := repos.Clusters.MemberCount(ctx, sourceUID)
	if err != nil {
		return api.SplitOutcome{}, api.NewSplitInternal()
	}

	// (5) Commit. Zlyhanie = rollback (defer), žiadny polo-split (fail-closed).
	if err := tx.Commit(ctx); err != nil {
		return api.SplitOutcome{}, api.NewSplitInternal()
	}

	return api.SplitOutcome{
		TargetClusterID: targetID,
		Moved:           len(members),
		SourceRemaining: int(remaining),
	}, nil
}

// parseSplitIDs — zdroj + voliteľný cieľ {id} (holý reťazec z chi) → pgtype.UUID.
// Zdroj je mandatory (parseClusterID vracia 400 Validation pri zlom tvare).
// targetUID ostáva zero-value, keď targetClusterID prázdny (parseClusterID nie
// je volaný) — túto prázdny-vs-nulovú distinkciu spotrebuje resolveSplitTarget
// na rozhodnutie VYTVORIŤ-nový vs GET-existujúci (targetClusterID, nie UUID, je
// spoľahlivý rozlišovač prázdnoty).
func parseSplitIDs(sourceClusterID, targetClusterID string) (sourceUID, targetUID pgtype.UUID, serr *api.SplitError) {
	sourceUID, serr = parseClusterID(sourceClusterID, "source cluster")
	if serr != nil {
		return pgtype.UUID{}, pgtype.UUID{}, serr
	}
	if targetClusterID != "" {
		targetUID, serr = parseClusterID(targetClusterID, "target cluster")
		if serr != nil {
			return pgtype.UUID{}, pgtype.UUID{}, serr
		}
	}
	return sourceUID, targetUID, nil
}

// resolveSplitTarget — cieľ Get-or-Create (frozen-spec). Prázdny targetClusterID
// → VYTVORÍ nový klaster (kopíruje kategóriu + shared_anchors zo zdroja,
// id-gen store.NewID()). Neprázdny → Get existujúceho; ErrNotFound = 404
// TargetNotFound, iná chyba = 500. Vracia cieľové UUID + reťazcové ID (nový
// klaster = vygenerované ID, existujúci = pôvodný targetClusterID).
func resolveSplitTarget(ctx context.Context, repos store.Repos, targetClusterID string, targetUID pgtype.UUID, source store.ProblemCluster, mergedAt time.Time) (targetUUID pgtype.UUID, targetID string, serr *api.SplitError) {
	if targetClusterID == "" {
		newID := store.NewID()
		if err := repos.Clusters.Create(ctx, store.ProblemCluster{
			ID:            newID,
			Category:      source.Category,
			SharedAnchors: source.SharedAnchors,
			CreatedAt:     mergedAt,
			UpdatedAt:     mergedAt,
		}); err != nil {
			return pgtype.UUID{}, "", api.NewSplitInternal()
		}
		return newID, newID.String(), nil
	}
	if _, err := repos.Clusters.Get(ctx, targetUID); err != nil {
		return pgtype.UUID{}, "", mapGetError(err, api.NewSplitTargetNotFound(targetClusterID))
	}
	return targetUID, targetClusterID, nil
}

// moveOne — jeden člen: opustiť zdroj (RemoveMember) + vstúpiť do cieľa
// (AddMember). memberUID je už overené pgtype.UUID (parseAndDedupeMembers,
// vyššie) — žiadny re-parse, jediný bod gramotnosti (research fact U2).
// RemoveMember(source) → ErrNotFound = 409 MemberNotInSource (s detailom člena);
// AddMember(target) je idempotentný (ON CONFLICT DO NOTHING, E-03b); merged_by =
// NULL keď seam nepozná aktora (mergedBy). Zlyhanie AddMember = 500 (nie not-found).
func moveOne(ctx context.Context, repos store.Repos, sourceUID, targetUUID, memberUID pgtype.UUID, mergedAt time.Time, actor string) *api.SplitError {
	if err := repos.Clusters.RemoveMember(ctx, sourceUID, memberUID); err != nil {
		return mapMemberError(err, memberUID.String())
	}
	if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
		ClusterID:         targetUUID,
		ProblemInstanceID: memberUID,
		MergedAt:          mergedAt,
		MergedBy:          mergedBy(actor),
	}); err != nil {
		return api.NewSplitInternal()
	}
	return nil
}

// parseClusterID — zdroj/cieľ {id} (holý reťazec z chi) → pgtype.UUID. Neplatný
// tvar = 400 Validation (chi overuje len prítomnosť segmentu, nie UUID gramotnosť;
// rovnaký dôvod ako ParseUUID guard v problemack.go:69). what = ľudský popis
// triedy chyby (source/target) pre hint.
func parseClusterID(s, what string) (pgtype.UUID, *api.SplitError) {
	uid, err := store.ParseUUID(s)
	if err != nil {
		return pgtype.UUID{}, api.NewSplitValidation(fmt.Sprintf("%s id %q is not a valid UUIDv7", what, s))
	}
	return uid, nil
}

// parseAndDedupeMembers — členovia: orezať, vyhodiť prázdne, deduplikovať
// (poradím zachovaná — prvý výskyt vyhráva) a overiť UUIDv7 tvar. Prázdne pole
// = 400 (handler by mal chytiť prázdne už pred seamom; guard je obrana do hĺbky).
// Neplatný tvar ktoréhokoľvek člena = 400 (detail = offending člen). Vracia
// priamo pgtype.UUID, aby moveOne (Split cyklus) neprepočítaval ParseUUID znova
// — jediný bod, kde sa overuje gramotnosť člena (research fact U2: dedup BEFORE
// loop), čím odpadá duplicitný re-parse v Split.
func parseAndDedupeMembers(ids []string) ([]pgtype.UUID, *api.SplitError) {
	seen := make(map[string]struct{}, len(ids))
	out := make([]pgtype.UUID, 0, len(ids))
	for _, id := range ids {
		key := strings.TrimSpace(id)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		uid, err := store.ParseUUID(key)
		if err != nil {
			return nil, api.NewSplitValidation(fmt.Sprintf("member_instance_id %q is not a valid UUIDv7", key))
		}
		out = append(out, uid)
	}
	if len(out) == 0 {
		return nil, api.NewSplitValidation("at least one valid member_instance_id is required")
	}
	return out, nil
}

// mapGetError — store Get chyba → api SplitError. ErrNotFound (wrapNoRows) =
// už zostrojený 404 constructor (source/target); akákoľvek iná chyba = 500
// Internal (detail neodhaľujeme, fail-closed — rovnaká disciplína ako writeInternalError).
func mapGetError(err error, notFound *api.SplitError) *api.SplitError {
	if isNotFound(err) {
		return notFound
	}
	return api.NewSplitInternal()
}

// mapMemberError — RemoveMember chyba → api SplitError. ErrNotFound = 409
// MemberNotInSource (člen v zdroji nie je, detail = člen); iná chyba = 500.
func mapMemberError(err error, memberID string) *api.SplitError {
	if isNotFound(err) {
		return api.NewSplitMemberNotInSource(memberID)
	}
	return api.NewSplitInternal()
}

// mergedBy — merged_by stamp pre E-03b členstvo. Neprázdny actor = živý
// operátor (store.Text); prázdny actor = neoverená identita → NULL (store.NullText),
// aby sa ručný split nezamlčal falošným menom (rovnaký dôvod ako
// audit anonymousSubject fallback). Za nasadeným auth je actor vždy neprázdny.
func mergedBy(actor string) pgtype.Text {
	if actor == "" {
		return store.NullText()
	}
	return store.Text(actor)
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
