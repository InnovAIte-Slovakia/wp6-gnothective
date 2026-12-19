package main

// Selektívna retencia plných dôkazov pri uzavretí investigácie (issue
// review finding S5; owner addendum 2026-11-04T18:03:38Z — 12,7× rast uložených
// payloadov po #253, ~7 MB/inv). Plný payload (raw_result) natrvalo ostáva LEN
// pre dôkazy, na ktoré sa odkazuje pamäť behu, claims/root_cause/decisive
// ids reportu alebo hypotézy (evidence_ids + eliminated_by); ostatné riadky sa
// pri close prepíšu na bounded render (~4 KiB head + part-A príznak) a
// complete=false. Report.json excerpty sú materializované PRED týmto hookom
// (OnClosedMaterialize), takže report zostáva self-contained.
//
// D5 layering: store NESMIE importovať core. Preto je downsizing dvojkrokový —
// store vráti kandidátov (ListDownsizeCandidates), cmd zrenderuje per-row
// bounded formu (textutil.RenderBoundedHeadFlagBytesJSON) a store zapíše dávku
// (DownsizeEvidenceBatch). Tento súbor drží keep-set výpočet ZDIEĽANÝ medzi
// close hookom a retention-run backstopom — jedna definícia, žiadny drift.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// evidenceDownsizeHeadBytes — bajtový rozpočet hlavičky bounded renderu pri
// downsizingu (owner addendum: ~4 KiB). Rovnakú hodnotu používa close hook aj
// retention-run backstop (kandidáti sa filtrujú tým istým stropom — riadok pod
// stropom by bounded render zväčšil, nie zmenšil).
const evidenceDownsizeHeadBytes = 4096

// errRetentionKeepSetUnavailable — keep-set sa nedá spočítať, lebo montáž
// neposkytla niektorý repozitár. Downsize sa vtedy PRESKAKUJE (fail-closed):
// neúplný keep-set by mohol zahodiť plný payload, na ktorý sa niekto odkazuje.
var errRetentionKeepSetUnavailable = errors.New("investigate: retencia — chýba repozitár pre keep-set")

// retentionReportRefs — minimálny tvar report.json pre keep-set: claims[],
// root_cause a decisive evidence ids. Ostatné polia reportu sa nečítajú
// (report.json je jeden dokument, E-07 — parsovanie je read-only).
type retentionReportRefs struct {
	Claims []struct {
		EvidenceIDs []string `json:"evidence_ids"`
	} `json:"claims"`
	RootCause struct {
		EvidenceIDs []string `json:"evidence_ids"`
	} `json:"root_cause"`
	DecisiveEvidenceIDs []string `json:"decisive_evidence_ids"`
}

// memoryRetentionKeepSet — zjednotenie evidence id, ktoré MUSIA ostať plné
// (D-Retention): report claims/root_cause/decisive ∪ hypothesis.evidence_ids ∪
// hypothesis.eliminated_by ∪ investigation_memory.evidence_ids. Zoradené a
// deduplikované (deterministické pre testy aj logy). Chýbajúci repozitár alebo
// nečitateľný report/hypotézy = chyba → volajúci downsizing preskočí
// (fail-closed), nikdy ticho nezahodí plný payload.
func memoryRetentionKeepSet(ctx context.Context, repos store.Repos, invID pgtype.UUID) ([]pgtype.UUID, error) {
	if repos.Reports == nil || repos.Hypotheses == nil || repos.InvestigationMemory == nil {
		return nil, errRetentionKeepSetUnavailable
	}
	rep, err := repos.Reports.GetByInvestigation(ctx, invID)
	if err != nil {
		return nil, fmt.Errorf("investigate: retencia — report pre keep-set: %w", err)
	}
	set := make(map[pgtype.UUID]struct{})
	if err := addReportKeepIDs(set, rep.JSON); err != nil {
		return nil, err
	}
	if err := addHypothesisKeepIDs(ctx, repos.Hypotheses, invID, set); err != nil {
		return nil, err
	}
	if err := addMemoryKeepIDs(ctx, repos.InvestigationMemory, invID, set); err != nil {
		return nil, err
	}
	return sortedKeepIDs(set), nil
}

// addReportKeepIDs — claims[].evidence_ids + root_cause.evidence_ids +
// decisive_evidence_ids z report.json (string UUID → pgtype.UUID; neplatné id
// = chyba, keep-set by inak mohol byť neúplný).
func addReportKeepIDs(set map[pgtype.UUID]struct{}, raw []byte) error {
	var refs retentionReportRefs
	if err := json.Unmarshal(raw, &refs); err != nil {
		return fmt.Errorf("investigate: retencia — report.json pre keep-set: %w", err)
	}
	ids := make([]string, 0, len(refs.RootCause.EvidenceIDs)+len(refs.DecisiveEvidenceIDs))
	for i := range refs.Claims {
		ids = append(ids, refs.Claims[i].EvidenceIDs...)
	}
	ids = append(ids, refs.RootCause.EvidenceIDs...)
	ids = append(ids, refs.DecisiveEvidenceIDs...)
	for _, s := range ids {
		id, err := store.ParseUUID(s)
		if err != nil {
			return fmt.Errorf("investigate: retencia — report evidence id %q: %w", s, err)
		}
		set[id] = struct{}{}
	}
	return nil
}

// addHypothesisKeepIDs — E-06 zdroj pravdy pre hypotézy (Frozen Spec v2 D7):
// evidence_ids aj eliminated_by (eliminácia musí ostať dokázateľná — D-Retention).
func addHypothesisKeepIDs(ctx context.Context, repo store.HypothesisRepository,
	invID pgtype.UUID, set map[pgtype.UUID]struct{},
) error {
	rows, err := repo.ListByInvestigation(ctx, invID)
	if err != nil {
		return fmt.Errorf("investigate: retencia — hypotézy pre keep-set: %w", err)
	}
	for i := range rows {
		for _, id := range rows[i].EvidenceIDs {
			set[id] = struct{}{}
		}
		for _, id := range rows[i].EliminatedBy {
			set[id] = struct{}{}
		}
	}
	return nil
}

// addMemoryKeepIDs — investigation_memory.evidence_ids (modelom riadená pamäť
// behu; append-only fakty, každý má ≥1 dôkaz).
func addMemoryKeepIDs(ctx context.Context, repo store.InvestigationMemoryRepository,
	invID pgtype.UUID, set map[pgtype.UUID]struct{},
) error {
	rows, err := repo.ListByInvestigation(ctx, invID)
	if err != nil {
		return fmt.Errorf("investigate: retencia — pamäť pre keep-set: %w", err)
	}
	for i := range rows {
		for _, id := range rows[i].EvidenceIDs {
			set[id] = struct{}{}
		}
	}
	return nil
}

// sortedKeepIDs — deterministické poradie keep-setu (id String(); prázdny set
// = nil, aby sa do SQL poslalo prázdne pole).
func sortedKeepIDs(set map[pgtype.UUID]struct{}) []pgtype.UUID {
	if len(set) == 0 {
		return nil
	}
	out := make([]pgtype.UUID, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// downsizeInvestigationEvidence — per-row bounded downsizing: kandidáti zo
// store → bounded render (cmd, D5) → batch zápis. Zdieľané close hookom aj
// retention-run backstopom. Vracia (počet riadkov, odobraté bajty).
func downsizeInvestigationEvidence(ctx context.Context, status store.EvidenceStatusRepository,
	invID pgtype.UUID, keep []pgtype.UUID,
) (int64, int64, error) {
	if status == nil {
		return 0, 0, nil
	}
	cands, err := status.ListDownsizeCandidates(ctx, invID, keep, evidenceDownsizeHeadBytes)
	if err != nil {
		return 0, 0, err
	}
	if len(cands) == 0 {
		return 0, 0, nil
	}
	rows := make([]store.EvidenceDownsizeRow, 0, len(cands))
	for i := range cands {
		rows = append(rows, store.EvidenceDownsizeRow{
			ID:         cands[i].ID,
			BoundedRaw: textutil.RenderBoundedHeadFlagBytesJSON(cands[i].RawResult, evidenceDownsizeHeadBytes),
		})
	}
	return status.DownsizeEvidenceBatch(ctx, invID, rows)
}

// onClosedMemoryRetention — Manager.OnClosed hook (za onClosedMaterialize, pred
// notify): selektívny downsizing plných payloadov. Poradie v chaine je
// LOAD-BEARING — materializácia excerptov musí vidieť PLNÉ raw_result, preto
// hook beží až po nej. Best-effort kontrakt OnClosed (manager.go): chyba sa
// loguje a stavový stroj sa nemení; keep-set sa nedá spočítať → downsizing sa
// PRESKAKUJE (fail-closed), nikdy nie čiastočný.
func onClosedMemoryRetention(repos store.Repos, metrics *telemetry.Metrics, log invLogger) func(context.Context, string) {
	return func(ctx context.Context, investigationID string) {
		if repos.EvidenceStatus == nil {
			return
		}
		invID, err := store.ParseUUID(investigationID)
		if err != nil {
			log.Warn("investigate: onClosed retencia — neplatné investigation id", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
			return
		}
		keep, err := memoryRetentionKeepSet(ctx, repos, invID)
		if err != nil {
			log.Warn("investigate: onClosed retencia — keep-set nedostupný, downsizing PRESKOČENÝ (fail-closed)", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
			return
		}
		count, removed, err := downsizeInvestigationEvidence(ctx, repos.EvidenceStatus, invID, keep)
		if err != nil {
			log.Warn("investigate: onClosed retencia — downsizing zlyhal (best-effort, stav sa nemení)", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
			return
		}
		if count == 0 {
			return
		}
		// S6 (S6): kumulatívne odobraté bajty — store ich počíta
		// presne (octet_length pred/po); nil metrics = meranie vypnuté.
		// Inkrement až po úspešnom zápise (best-effort hook nesmie meniť stav).
		if metrics != nil {
			metrics.EvidenceDownsizedBytesTotal.Add(ctx, removed)
		}
		log.Info("investigate: onClosed retencia — plné payloady mimo keep-set downsized", map[string]any{
			"investigation_id": investigationID,
			"keep_ids":         len(keep),
			"downsized_rows":   count,
			"bytes_removed":    removed,
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
