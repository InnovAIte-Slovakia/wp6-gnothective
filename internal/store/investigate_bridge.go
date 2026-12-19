// Most medzi perzistenčnou vrstvou a čistým core stavovým strojom requirement
// (Step 4). Umožňuje core investigate.Manager pracovať proti
// reálnym pgx repository (skutočný Postgres) bez import-cyklu: balík store
// tu importuje iba core/investigate (ten neimportuje store → žiadny cyklus,
// §4.5). Most je ČISTÝ dátový mapping riadok↔riadok — žiadna business
// logika (frozen spec: bridge = pure data mapping, zero behaviour).
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// txBeginner — schopnosť začať pgx transakciu (spĺňa *pgxpool.Pool; pgx.Tx nie,
// preto atomický claim na už začatej tx nemá zmysel). Bridge ju potrebuje na
// Claim (pitfall note): row+event v jednej ohraničenej transakcii.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// maxBridgeList — strop List operáciám, ktoré core rozhranie neparametrizuje
// (ListByStates / ListAfter čítajú „všetko"). Dosť veľký, aby sa doň zmestila
// celá história jednej investigácie.
const maxBridgeList = 1 << 20

// InvestigationBridge — adaptér core portov investigate.Investigations +
// investigate.Events na reálne pgx repository (PgxInvestigationRepository,
// PgxInvestigationEventRepository). Nasadzuje sa v Step 5 (cmd wiring); tu ho
// overuje integračný test cez skutočný Postgres.
type InvestigationBridge struct {
	inv *PgxInvestigationRepository
	ev  *PgxInvestigationEventRepository
}

// NewInvestigationBridge — zloží most nad DB (pool, alebo pgx.Tx z withTx).
func NewInvestigationBridge(db DB) *InvestigationBridge {
	return &InvestigationBridge{
		inv: NewPgxInvestigationRepository(db),
		ev:  NewPgxInvestigationEventRepository(db),
	}
}

// textOrNull — reťazec do NULL-able stĺpca: prázdny reťazec → SQL NULL.
// Použitie: stall_reason (prázdny reťazec by porušil CHECK: nie je NULL ani
// v enum), agent_model/verifier_model (prázdny reťazec by sa v UsageByModel
// tváril ako model a UsageRecent by vracal "" namiesto „—", #154).
func textOrNull(s string) pgtype.Text {
	if s == "" {
		return pgtype.Text{}
	}
	return Text(s)
}

// toCoreRow — store.Investigation (row mapping) → core investigate.Investigation
// (domain hodnota). ID/ClusterID konvertuje UUID→kanonický reťazec; FinishedAt
// je nulový čas keď v DB NULL. Priority (requirement) sa číta s
// normalizáciou: hodnota mimo 1..4 → PrioP4 (NormalizePriority), takže claim
// nikdy nedostane neplatnú prioritu.
//
// Usage polia #154/RC-D sa mapujú SPÄŤ (round-trip je POVINNÝ): Claim/resume berie
// core riadok odtlačený toCoreRow a píše ho späť (Claim UPDATE aj Update idú z
// coreToStore) — bez mapovania späť by requeue→claim ticho VYMAZAL už
// perzistentovanú spotrebu (mark-on-emission disciplina).
func toCoreRow(r Investigation) *investigate.Investigation {
	core := &investigate.Investigation{
		ID:            r.ID.String(),
		ClusterID:     r.ProblemClusterID.String(),
		State:         investigate.State(r.State),
		Attempt:       int(r.Attempt),
		Priority:      investigate.NormalizePriority(investigate.Priority(r.Priority)),
		StallReason:   investigate.StallReason(r.StallReason.String),
		StartedAt:     r.StartedAt.Time,
		FinishedAt:    r.FinishedAt.Time,
		AgentModel:    r.AgentModel.String,    // SQL NULL → "" (pgtype nula hodnota)
		VerifierModel: r.VerifierModel.String, // SQL NULL → ""
		TokenCost:     r.TokenCost,
		// review finding (#218 nález 4/AK-4): fallback_used round-trip — claim/Update
		// nesmie vymazať už perzistované záznamy (rovnaká poistka ako usage
		// stĺpce #154).
		FallbackUsed: r.FallbackUsed,
	}
	// budget_used jsonb → BudgetUsed. Poškodený/nečitateľný jsonb → nulová
	// hodnota (účetné pole je informatívne — stavové čítanie riadku nesmie
	// zlyhať na ňom; rovnaká defenzívna disciplina ako zvyšok mapovania tohto
	// súboru, kde chybu hádžu len UUID parsovanie na ceste coreToStore).
	if len(r.BudgetUsed) > 0 {
		var used investigate.BudgetUsed
		if err := json.Unmarshal(r.BudgetUsed, &used); err == nil {
			core.BudgetUsed = used
		}
	}
	return core
}

// toCoreEvents — lista investigation_event riadkov → core EventRecord (poradie
// seq zachované; store už vracia ORDER BY seq).
func toCoreEvents(rows []InvestigationEvent) []investigate.EventRecord {
	out := make([]investigate.EventRecord, 0, len(rows))
	for i := range rows {
		out = append(out, investigate.EventRecord{
			Seq:       rows[i].Seq,
			EventType: rows[i].Type,
			Payload:   rows[i].Payload,
			CreatedAt: rows[i].Ts,
		})
	}
	return out
}

// Create — vloží core investigáciu ako hotový riadok (new→queued chain beží
// až v manageri).
func (b *InvestigationBridge) Create(ctx context.Context, inv *investigate.Investigation) error {
	row, err := coreToStore(inv)
	if err != nil {
		return err
	}
	return b.inv.Create(ctx, row)
}

// Get — načítaj investigáciu podľa ID (store.ErrNotFound ak neexistuje).
func (b *InvestigationBridge) Get(ctx context.Context, id string) (*investigate.Investigation, error) {
	gid, err := ParseUUID(id)
	if err != nil {
		return nil, err
	}
	row, err := b.inv.Get(ctx, gid)
	if err != nil {
		return nil, err
	}
	return toCoreRow(row), nil
}

// Update — prepíš mutabilné stĺpce (state, attempt, časy, stall_reason) z
// core investigácie.
func (b *InvestigationBridge) Update(ctx context.Context, inv *investigate.Investigation) error {
	row, err := coreToStore(inv)
	if err != nil {
		return err
	}
	return b.inv.Update(ctx, row)
}

// ListByStates — všetky investigácie v zadaných stavoch. Poradie v rámci stavu
// je OD requirement časť kontraktu claimu: priority ASC (1 = P1 najprv)
// started_at NULLS FIRST, id — presne poradie claim dotazu (repo_investigation.go
// ListByState), takže processDue claimuje P1 pred staršími P4; FIFO tiebreak v
// rámci rovnakej priority ostáva. Stavy sa čítajú per-state (vzájomné poradie
// stavov nie je definované; manager číta vždy len queued).
func (b *InvestigationBridge) ListByStates(ctx context.Context, states ...investigate.State) ([]*investigate.Investigation, error) {
	var out []*investigate.Investigation
	for _, s := range states {
		rows, err := b.inv.ListByState(ctx, string(s), maxBridgeList)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			out = append(out, toCoreRow(rows[i]))
		}
	}
	return out, nil
}

// ListByCluster — všetky investigácie klastra (frozen spec requirement duplicate guard).
func (b *InvestigationBridge) ListByCluster(ctx context.Context, clusterID string) ([]*investigate.Investigation, error) {
	cid, err := ParseUUID(clusterID)
	if err != nil {
		return nil, err
	}
	rows, err := b.inv.ListByCluster(ctx, cid, maxBridgeList)
	if err != nil {
		return nil, err
	}
	out := make([]*investigate.Investigation, 0, len(rows))
	for i := range rows {
		out = append(out, toCoreRow(rows[i]))
	}
	return out, nil
}

// Append — append-only event (seq dodržiava unique (investigation_id, seq);
// manager dodáva seq = LastSeq+1).
func (b *InvestigationBridge) Append(ctx context.Context, investigationID string, seq int64, eventType string, payload []byte) error {
	id, err := ParseUUID(investigationID)
	if err != nil {
		return err
	}
	return b.ev.Append(ctx, InvestigationEvent{
		ID:              NewID(),
		InvestigationID: id,
		Seq:             seq,
		Type:            eventType,
		Payload:         jsonbParam(payload),
		Ts:              time.Now().UTC(),
	})
}

// Claim — atomický claim investigácie (pitfall note): v JEDNEJ
// pgx transakcii preklopí riadok queued→to (guardovaný UPDATE investigation
// SET state=to WHERE id=$1 AND state='queued') a pripíše k nemu state_transition
// event (seq = MAX(seq)+1 čítané VNÚTRI tej istej tx). State change = persisted
// ownership claim; guard na 'queued' garantuje, že prehratý claim (0 riadkov =
// už claimnuté iným workerom / riadok nie je queued) je ČISTÝ konflikt bez chyby
// a bez zaseknutého riadku (next tick re-claim). Append zlyhá na unique indexe
// (investigation_id, seq) → celá transakcia sa VRÁTI späť → riadok ostáva queued
// (nie investigating) = dôkaz proti zaseknutiu po 23505 (AK108).
//
// Návrat: (mutovaná inv, fromSeq, claimed, err). claimed=false + nil err = strata
// súboja (clean skip); err≠nil = neočakávaná chyba (tx rollovaná, riadok queued).
// fromSeq = posledná zapísaná seq pred claim prechodom (pre Executor.FromSeq).
// Vyžaduje tx-kapacitu DB (pool); na čistej tx (bez Begin) vráti chybu.
func (b *InvestigationBridge) Claim(ctx context.Context, inv *investigate.Investigation, to investigate.State, reason string) (*investigate.Investigation, int64, bool, error) {
	beginner, ok := b.inv.db.(txBeginner) // inv/ev repos zdieľajú ten istý DB
	if !ok {
		return nil, 0, false, fmt.Errorf("store: atomic claim requires a tx-capable DB (pool), got %T", b.inv.db)
	}
	id, err := ParseUUID(inv.ID)
	if err != nil {
		return nil, 0, false, fmt.Errorf("store: investigation claim id %q: %w", inv.ID, err)
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return nil, 0, false, fmt.Errorf("store: claim begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // po Commit no-op; inak vráti row+event pár

	// guardovaný prechod queued→to: 0 riadkov = strata súboja (clean skip).
	// Stĺpce berieme z coreToStore row (ten istý mapping ako Update), aby
	// agent_model/verifier_model/budget atď. zostali konzistentné s Update.
	// priority sa NEmení (sticky, requirement) — SET list ho zámerne
	// vynecháva; riadok si ju drží z INSERTu.
	row, err := coreToStore(inv)
	if err != nil {
		return nil, 0, false, fmt.Errorf("store: investigation claim %q: %w", inv.ID, err)
	}
	tag, err := tx.Exec(ctx, `UPDATE investigation
		SET state = $2, attempt = $3, started_at = $4, finished_at = $5,
		    agent_model = $6, verifier_model = $7, fallback_used = $8::jsonb,
		    stall_reason = $9, budget = $10::jsonb, budget_used = $11::jsonb, token_cost = $12
		WHERE id = $1 AND state = 'queued'`,
		row.ID, string(to), row.Attempt, row.StartedAt, row.FinishedAt,
		row.AgentModel, row.VerifierModel, jsonbParam(row.FallbackUsed), row.StallReason,
		jsonbParam(row.Budget), jsonbParam(row.BudgetUsed), row.TokenCost)
	if err != nil {
		return nil, 0, false, fmt.Errorf("store: investigation claim update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return inv, 0, false, nil
	}

	// Zápis eventu (MAX(seq)+1 + INSERT) prebehne VNÚTRI tej istej tx cez
	// claimWriteEvent — zlyhanie (unique violation) → chyba, caller rolloval
	// celú tx (riadok ostáva queued, nie investigating; dôkaz proti zaseknutiu).
	seq, err := claimWriteEvent(ctx, tx, inv, id, to, reason)
	if err != nil {
		return nil, 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, false, fmt.Errorf("store: investigation claim commit: %w", err)
	}
	inv.State = to // reflect persisted state on the in-memory row
	return inv, seq, true, nil
}

// claimWriteEvent — pripíše state_transition event VNÚTRI claim tx: číta
// MAX(seq)+1 a INSERT-ne nový event. Zlyhanie (unique violation aj iná chyba)
// → chyba, ktorú caller (Claim) propaguje a rolloval celú tx (riadok ostáva
// queued, nie investigating = dôkaz proti zaseknutiu po claim-failure, AK108).
// Operuje nad tx scoped callerom → single-tx semantika claimu zostáva intact.
func claimWriteEvent(ctx context.Context, tx pgx.Tx, inv *investigate.Investigation, id pgtype.UUID, to investigate.State, reason string) (int64, error) {
	evRepo := NewPgxInvestigationEventRepository(tx)
	seq, err := evRepo.LastSeq(ctx, id)
	if err != nil {
		return 0, fmt.Errorf("store: investigation claim last seq: %w", err)
	}
	payload, err := investigate.TransitionPayload{From: inv.State, To: to, Attempt: inv.Attempt, Reason: reason}.Marshal()
	if err != nil {
		return 0, fmt.Errorf("store: investigation claim payload: %w", err)
	}
	if err := evRepo.Append(ctx, InvestigationEvent{
		ID:              NewID(),
		InvestigationID: id,
		Seq:             seq + 1,
		Type:            investigate.EventTypeStateTransition,
		Payload:         jsonbParam(payload),
		Ts:              time.Now().UTC(),
	}); err != nil {
		return 0, fmt.Errorf("store: investigation claim event append: %w", err)
	}
	return seq, nil
}

// RequeueFailed — atomický admin requeue failed→queued (requirement S3, issue
// #176): guardovaný UPDATE (WHERE id=$1 AND state='failed') + state_transition
// event v JEDNEJ pgx tx (vzor Claim). changed=false (0 riadkov) =
// riadok nie je failed alebo neexistuje → čistý konflikt bez chyby (manager
// mapuje na ErrNotRequeueable → 409). Prechod je MIMO CanTransition matice
// (failed je terminálny sink; admin requeue je oprava stavu, precedens
// resume()). SET list zámerne mení LEN state/attempt/finished_at: usage/
// budget/stall_reason round-trip ostáva (mark-on-emission; zrkadlí legacy
// Update, ktorý tiež iné stĺpce nemení).
func (b *InvestigationBridge) RequeueFailed(ctx context.Context, id string, attempt int, reason string) (bool, error) {
	beginner, ok := b.inv.db.(txBeginner)
	if !ok {
		return false, fmt.Errorf("store: atomic requeue requires a tx-capable DB (pool), got %T", b.inv.db)
	}
	gid, err := ParseUUID(id)
	if err != nil {
		return false, fmt.Errorf("store: dead letter investigation id %q: %w", id, err)
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("store: requeue begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // po Commit no-op; inak vráti row+event pár

	tag, err := tx.Exec(ctx, `UPDATE investigation
		SET state = 'queued', attempt = $2, finished_at = NULL
		WHERE id = $1 AND state = 'failed'`, gid, clampInt32(attempt))
	if err != nil {
		return false, fmt.Errorf("store: requeue update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	// Event (MAX(seq)+1 + INSERT) VNÚTRI tej istej tx: zlyhanie → rollback,
	// riadok ostáva failed (žiadny rozštiepený pár, vzor claimWriteEvent).
	evRepo := NewPgxInvestigationEventRepository(tx)
	seq, err := evRepo.LastSeq(ctx, gid)
	if err != nil {
		return false, fmt.Errorf("store: requeue last seq: %w", err)
	}
	payload, err := investigate.TransitionPayload{
		From: investigate.StateFailed, To: investigate.StateQueued, Attempt: attempt, Reason: reason,
	}.Marshal()
	if err != nil {
		return false, fmt.Errorf("store: requeue payload: %w", err)
	}
	if err := evRepo.Append(ctx, InvestigationEvent{
		ID:              NewID(),
		InvestigationID: gid,
		Seq:             seq + 1,
		Type:            investigate.EventTypeStateTransition,
		Payload:         jsonbParam(payload),
		Ts:              time.Now().UTC(),
	}); err != nil {
		return false, fmt.Errorf("store: requeue event append: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("store: requeue commit: %w", err)
	}
	return true, nil
}

// CreateWithEvent — atomicky vytvorí investigáciu (INSERT investigation) a
// pripíše jej prvý state_transition event (INSERT investigation_event,
// seq = MAX(seq)+1 čítané VNÚTRI tx) v JEDNEJ pgx transakcii (pitfall note
// — producent-side twin claim race). Obe zápisy padnú spolu: pri
// akejkoľvek chybe (append unique violation aj iná) sa celá tx VRÁTI späť →
// riadok NIE je vytvorený (row absent) ani event neexistuje. Súbežný čitateľ
// teda nikdy nevidí riadok bez jeho prvej udalosti (pôvodný bug: Create + prvý
// Append = neatomické autocommity → tick videl riadok pred commitom Appendu →
// claim 23505 na (investigation, seq=1), job 12293). Volané z Manager.Trigger
// (createWithEventer type-assert; in-memory faky idú legacy Create+applyTransition).
// Row↔row mapping ostáva čistý (Create/Append repo nad tou istou tx); vyžaduje
// tx-kapacitu DB (pool); na čistej tx (bez Begin) vráti chybu.
func (b *InvestigationBridge) CreateWithEvent(ctx context.Context, inv *investigate.Investigation, eventType string, payload []byte) error {
	beginner, ok := b.inv.db.(txBeginner) // inv/ev repos zdieľajú ten istý DB
	if !ok {
		return fmt.Errorf("store: atomic create-with-event requires a tx-capable DB (pool), got %T", b.inv.db)
	}
	row, err := coreToStore(inv)
	if err != nil {
		return fmt.Errorf("store: investigation create-with-event %q: %w", inv.ID, err)
	}
	id, err := ParseUUID(inv.ID)
	if err != nil {
		return fmt.Errorf("store: investigation create-with-event id %q: %w", inv.ID, err)
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: investigation create-with-event begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // po Commit no-op; inak vráti row+event pár

	// INSERT riadku + INSERT prvého eventu cez repo nad tou istou tx.
	invRepo := NewPgxInvestigationRepository(tx)
	if err := invRepo.Create(ctx, row); err != nil {
		return fmt.Errorf("store: investigation create-with-event insert: %w", err)
	}
	evRepo := NewPgxInvestigationEventRepository(tx)
	seq, err := evRepo.LastSeq(ctx, id)
	if err != nil {
		return fmt.Errorf("store: investigation create-with-event last seq: %w", err)
	}
	if err := evRepo.Append(ctx, InvestigationEvent{
		ID:              NewID(),
		InvestigationID: id,
		Seq:             seq + 1,
		Type:            eventType,
		Payload:         jsonbParam(payload),
		Ts:              time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("store: investigation create-with-event append: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: investigation create-with-event commit: %w", err)
	}
	return nil
}

// LastSeq — najvyššia seq investigácie (-1 = žiadne eventy).
func (b *InvestigationBridge) LastSeq(ctx context.Context, investigationID string) (int64, error) {
	id, err := ParseUUID(investigationID)
	if err != nil {
		return 0, err
	}
	return b.ev.LastSeq(ctx, id)
}

// ListAfter — replay eventov po afterSeq (manager číta všetky cez ListAfter(id,0),
// neodhaľuje limit — tu most garantuje dostatočný strop).
func (b *InvestigationBridge) ListAfter(ctx context.Context, investigationID string, afterSeq int64) ([]investigate.EventRecord, error) {
	id, err := ParseUUID(investigationID)
	if err != nil {
		return nil, err
	}
	rows, err := b.ev.ListAfter(ctx, id, afterSeq, maxBridgeList)
	if err != nil {
		return nil, err
	}
	return toCoreEvents(rows), nil
}

// coreToStore — core investigate.Investigation → store.Investigation row.
// ID aj ClusterID MUSIA byť platné UUID (manager ich generuje ako 16-bajtové
// hex → 32 hex znakov, platný UUID; read-back reťazce s pomlčkami ParseUUID
// spracuje tiež). Priority (requirement) sa mapuje cez storePriority
// (normalizovaná 1..4; zero/mimo rozsah → 4) — stĺpec má CHECK 000030.
//
// Usage stĺpce #154/RC-D (agent_model/verifier_model/token_cost/budget_used):
// sémantika PREPÍSANIE PO DOKONČENOM BEHU — každý Update/Claim zapíše aktuálne
// hodnoty core riadku, posledný pokus vyhráva (žiadna akumulácia; double-count
// v UsageByModel by ju znemožnilo — akumulácia zámerne mimo rozsahu, #155/RC-E).
// Prázdne modely → SQL NULL (UsageByModel filtruje `<> ”`); budget_used nula →
// '{}' (default stĺpca, jsonbParam konvencia).
func coreToStore(inv *investigate.Investigation) (Investigation, error) {
	id, err := ParseUUID(inv.ID)
	if err != nil {
		return Investigation{}, fmt.Errorf("store: investigation id %q: %w", inv.ID, err)
	}
	cid, err := ParseUUID(inv.ClusterID)
	if err != nil {
		return Investigation{}, fmt.Errorf("store: cluster id %q: %w", inv.ClusterID, err)
	}
	return Investigation{
		ID:               id,
		ProblemClusterID: cid,
		State:            string(inv.State),
		Attempt:          clampInt32(inv.Attempt),
		Priority:         storePriority(inv.Priority),
		StartedAt:        TstzOr(inv.StartedAt),
		FinishedAt:       TstzOr(inv.FinishedAt),
		StallReason:      textOrNull(string(inv.StallReason)),
		AgentModel:       textOrNull(inv.AgentModel),
		VerifierModel:    textOrNull(inv.VerifierModel),
		TokenCost:        inv.TokenCost,
		BudgetUsed:       budgetUsedJSON(inv.BudgetUsed),
		FallbackUsed:     fallbackUsedJSON(inv.FallbackUsed),
	}, nil
}

// fallbackUsedJSON — review finding (#218 nález 4/AK-4): investigate.Investigation.
// FallbackUsed → jsonb parameter stĺpca investigation.fallback_used. Stĺpec
// nesie POLE {agent_role,from,to,reason,ts}; prázdna hodnota preto MUSÍ byť
// `[]`, nikdy `{}` (jsonbParam default pre nil by vyrobil objekt a zmazal
// rozdiel "merané, nula fallbackov" vs "nemerané"). Legacy `{}` a nevalidný
// JSON sa pri zápise normalizujú na `[]` (DB CHECK jsonb by inak zhodil
// prechod). Ne-prázdny validný JSON sa posiela verbatim (array z executorského
// kolektora).
func fallbackUsedJSON(b []byte) []byte {
	const (
		emptyArray  = "[]"
		emptyObject = "{}"
	)
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return []byte(emptyArray)
	}
	// Legacy objekt (aj s medzerami, napr. "{ }") sa normalizuje na pole —
	// porovnanie cez json.Compact, aby rozhodovala štruktúra, nie whitespace.
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err == nil && compact.String() == emptyObject {
		return []byte(emptyArray)
	}
	return trimmed
}

// budgetUsedJSON — investigate.BudgetUsed → jsonb parameter stĺpca budget_used.
// Nulový BudgetUsed → nil → jsonbParam dodá '{}' (objektová konvencia tohto
// stĺpca; fallbackUsedJSON má vlastnú `[]` konvenciu — review finding AK-4)
// marshal structu len s intov nikdy zlyhať nemôže — obrana vráti nil → '{}'
// radšej ako by chyba mala zablokovať prechod.
func budgetUsedJSON(b investigate.BudgetUsed) []byte {
	if b == (investigate.BudgetUsed{}) {
		return nil
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil
	}
	return raw
}

// clampInt32 — G115-safe int→int32: saturácia na rozsah (attempt < 2³¹ je
// prakticky nemožné, ale overflow guard bráni tichému wrap-aroundu).
func clampInt32(v int) int32 {
	switch {
	case v > math.MaxInt32:
		return math.MaxInt32
	case v < math.MinInt32:
		return math.MinInt32
	default:
		return int32(v)
	}
}

// storePriority — investigate.Priority → SMALLINT stĺpec priority (mig. 000030):
// normalizovaná hodnota 1..4 (NormalizePriority; zero/mimo rozsah → 4) sa mapuje
// na konštanty — žiadna int→int16 konverzia (gosec G115) a DB CHECK (1..4) nikdy
// nevidí nič iné. Zrkadlí priorityOrDefault (repo INSERT) a toCoreRow (čítanie).
func storePriority(p investigate.Priority) int16 {
	switch investigate.NormalizePriority(p) {
	case investigate.PrioP1:
		return 1
	case investigate.PrioP2:
		return 2
	case investigate.PrioP3:
		return 3
	default:
		return 4
	}
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S1: InvestigationBridge.Claim — guarded UPDATE WHERE state='queued' + MAX(seq) v tx + append event v jednej pgx tx; jsonbParam na jsonb stlpcoch; txBeginner kapacita)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S2: InvestigationBridge.CreateWithEvent — INSERT investigation + INSERT prvý event (seq=MAX+1) v jednej pgx tx; rollback → row absent na append-conflict)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (requirement fáza 1: coreToStore/toCoreRow roundtrip priority (storePriority + NormalizePriority); ListByStates doc — kontrakt poradia priority ASC, started_at NULLS FIRST, id; Claim SET list priority zámerne nemení — sticky)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: InvestigationBridge.RequeueFailed — guardovaný UPDATE failed→queued + state_transition event (MAX(seq)+1) v jednej pgx tx, changed=false pre 0 riadkov (vzor Claim #108); SET len state/attempt/finished_at)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
