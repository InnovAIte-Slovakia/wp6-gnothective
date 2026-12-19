// reviewqueue_adapter_test.go — AK-5 (review finding S4): fronta revízie nad
// reálnym Postgresom (testcontainers, house hpStack harness). Test ide CELÝM
// HTTP reťazcom (api.Server → protectMutating → audit → adaptér), aby audit
// stopa (EU AI Act Art. 14) bola overená na skutočnom mieste, nie len v
// adaptéri.
//
//	AK-5 — každá akcia zapíše audit_log riadok (kto/kedy/endpoint/hash tela)
//	       a rozhodnutie nesie actor + note + resolved_at vo fronte:
//	       confirm  → queue resolved confirm_proven, report PROVEN bez zmeny;
//	       downgrade→ queue resolved downgrade_unresolved, report UNRESOLVED +
//	                  verdict_reason s poznámkou reviewera;
//	       reinvestigate → queue resolved reinvestigate + nový beh (trigger
//	                  seam fake zaznamená problem instance z klastra);
//	       close    → queue resolved close_as_finding, report UNPROVEN bez zmeny;
//	       už rozhodnutý bod → 409 problem+json (rozhodnutie je jednorazové).
//
// Bez dockeru test skipuje s dôvodom (house kultúra golden/seed testov).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// Endpointy audit stopy (mirror api endpoint konštánt; cmd test nemá prístup
// k neexportovaným konštantám balíka api — text je súčasť kontraktu AK-5).
const (
	rqaEndpointConfirm       = "POST /api/v1/review-queue/{id}/confirm"
	rqaEndpointDowngrade     = "POST /api/v1/review-queue/{id}/downgrade"
	rqaEndpointReinvestigate = "POST /api/v1/review-queue/{id}/reinvestigate"
	rqaEndpointClose         = "POST /api/v1/review-queue/{id}/close"
)

// rqaTrigger — fake api.InvestigationActions: zaznamená problem instance ID a
// vráti deterministický nový beh (bez DB, bez stavového stroja). Cancel je
// no-op (reinvestigate ho nevolá).
type rqaTrigger struct {
	calls  []string
	nextID string
	err    *api.TriggerError
}

func (f *rqaTrigger) TriggerInvestigation(_ context.Context, problemID string) (api.TriggerOutcome, *api.TriggerError) {
	f.calls = append(f.calls, problemID)
	if f.err != nil {
		return api.TriggerOutcome{}, f.err
	}
	return api.TriggerOutcome{InvestigationID: f.nextID, State: "queued", Started: true}, nil
}

func (f *rqaTrigger) CancelInvestigation(context.Context, string) (api.CancelOutcome, *api.CancelError) {
	return api.CancelOutcome{}, nil
}

// rqaReport — report riadok s reálnym FinalReport tvarom; verdictReason sa
// vkladá do report.json (parita tabuľka↔JSON, S3 konvencia).
func rqaReport(t *testing.T, s hpStack, invID pgtype.UUID, status, verdictReason string) {
	t.Helper()
	doc, err := json.Marshal(agentloop.FinalReport{
		RootCause:     agentloop.RootCause{Status: status, Statement: "rqa koreň"},
		VerdictReason: verdictReason,
	})
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := s.repos.Reports.Create(s.ctx, store.Report{
		ID: store.NewID(), InvestigationID: invID,
		RootCauseStatus: status, Confidence: store.F8(0.9),
		Markdown: "## Verdikt", JSON: doc,
		VerifierVerdict: store.Text("approved"), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create report: %v", err)
	}
}

// rqaEnqueue — review bod pre investigation (S2 cez EnqueueReportReview).
func rqaEnqueue(t *testing.T, s hpStack, invID pgtype.UUID, kind string) {
	t.Helper()
	row := store.ReviewQueueRow{
		InvestigationID: invID, Kind: kind,
		Statement: "rqa tvrdenie", CreatedAt: time.Now().UTC(),
	}
	if kind == store.ReviewKindDisputedProven {
		row.VerifierObjection = store.Text("claim bez podloženej citácie")
		row.ContradictingEvidenceIDs = []string{"ev-1"}
	} else {
		row.Survivors = []byte(`[{"id":"h1","evidence_ids":["ev-1"]}]`)
	}
	if err := s.repos.ReviewQueue.EnqueueReportReview(s.ctx, row); err != nil {
		t.Fatalf("enqueue %s: %v", kind, err)
	}
}

// rqaRow — review bod danej investigation (test stack je per-test izolovaný).
func rqaRow(t *testing.T, s hpStack, invID pgtype.UUID) store.ReviewQueueRow {
	t.Helper()
	rows, err := s.repos.ReviewQueue.List(s.ctx, store.ReviewQueueFilter{Limit: 50})
	if err != nil {
		t.Fatalf("review_queue List: %v", err)
	}
	for _, row := range rows {
		if row.InvestigationID == invID {
			return row
		}
	}
	t.Fatalf("review bod pre investigation %v sa nenašiel", invID)
	return store.ReviewQueueRow{}
}

// rqaPost — HTTP POST cez plný api.Server (protectMutating + audit + adaptér).
func rqaPost(t *testing.T, srv *api.Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// rqaAudit — audit_log riadok pre endpoint (ListRecent, ts DESC). Overuje, že
// akcia má práve jednu stopu; vracia riadok.
func rqaAudit(t *testing.T, s hpStack, endpoint string) store.AuditLog {
	t.Helper()
	rows, err := s.repos.Audit.ListRecent(s.ctx, 100, nil)
	if err != nil {
		t.Fatalf("audit ListRecent: %v", err)
	}
	var found []store.AuditLog
	for _, row := range rows {
		if row.Endpoint == endpoint {
			found = append(found, row)
		}
	}
	if len(found) != 1 {
		t.Fatalf("audit riadkov pre %q = %d, chceme 1", endpoint, len(found))
	}
	return found[0]
}

// rqaAssertAudit — AK-5: kto (subject), kedy (ts) a „prečo" (hash presného tela
// s poznámkou) v audit riadku. Audit schéma nemá textové pole pre note, preto
// je „prečo" viazané hashom tela — poznámka je v queue.note a vo verdict_reason.
func rqaAssertAudit(t *testing.T, s hpStack, endpoint, body string) {
	t.Helper()
	row := rqaAudit(t, s, endpoint)
	if row.Subject != "anonymous" || row.Role != "guest" {
		t.Errorf("%s: subject/role = %q/%q, chceme anonymous/guest (nil-auth parita)", endpoint, row.Subject, row.Role)
	}
	if row.Ts.IsZero() {
		t.Errorf("%s: audit ts nie je vyplnený", endpoint)
	}
	if row.Mutation != http.MethodPost {
		t.Errorf("%s: mutation = %q, chceme POST", endpoint, row.Mutation)
	}
	sum := sha256.Sum256([]byte(body))
	if want := "sha256:" + hex.EncodeToString(sum[:]); row.PayloadHash != want {
		t.Errorf("%s: payload_hash = %q, chceme %q („prečo\" je hash tela)", endpoint, row.PayloadHash, want)
	}
}

// rqaProblemIDForCluster — prvý člen klastra danej investigácie (cieľ
// reinvestigate); seedne problem_instance + member (FK reťaz E-02/E-03b).
func rqaProblemIDForCluster(t *testing.T, s hpStack, invID pgtype.UUID) string {
	t.Helper()
	inv, err := s.repos.Investigations.Get(s.ctx, invID)
	if err != nil {
		t.Fatalf("get investigation: %v", err)
	}
	now := time.Now().UTC()
	problemID := store.NewID()
	if err := s.repos.Problems.Create(s.ctx, store.ProblemInstance{
		ID: problemID, Fingerprint: "rqa-" + problemID.String(),
		FirstSeen: now, LastSeen: now, State: "active",
	}); err != nil {
		t.Fatalf("create problem: %v", err)
	}
	if err := s.repos.Clusters.AddMember(s.ctx, store.ClusterMember{
		ClusterID: inv.ProblemClusterID, ProblemInstanceID: problemID, MergedAt: now,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	return problemID.String()
}

// TestReviewQueueAdapterFullFlowAK5 — jeden beh cez všetky 4 akcie + 409.
func TestReviewQueueAdapterFullFlowAK5(t *testing.T) {
	s := hpNewStack(t)
	trigger := &rqaTrigger{nextID: store.NewID().String()}
	adapter := newReviewQueueAdapter(s.pool, s.repos, trigger)
	srv := api.NewServer(domain.Config{Version: "test"},
		api.WithReviewQueueControl(adapter),
		api.WithAuditStore(auditStore{repo: s.repos.Audit}))

	confirmInv := hpSeedInv(t, s.ctx, s.repos)
	downgradeInv := hpSeedInv(t, s.ctx, s.repos)
	reinvestigateInv := hpSeedInv(t, s.ctx, s.repos)
	closeInv := hpSeedInv(t, s.ctx, s.repos)

	rqaReport(t, s, confirmInv, "PROVEN", "")
	rqaReport(t, s, downgradeInv, "PROVEN", "agent dôvod")
	rqaReport(t, s, reinvestigateInv, "PROVEN", "")
	rqaReport(t, s, closeInv, "UNPROVEN", "")

	rqaEnqueue(t, s, confirmInv, store.ReviewKindDisputedProven)
	rqaEnqueue(t, s, downgradeInv, store.ReviewKindDisputedProven)
	rqaEnqueue(t, s, reinvestigateInv, store.ReviewKindDisputedProven)
	rqaEnqueue(t, s, closeInv, store.ReviewKindUnprovenFinding)

	// ---- confirm: report PROVEN ostáva, queue resolved + audit ----
	confirmID := rqaRow(t, s, confirmInv).ID.String()
	confirmBody := `{"note":"citácia je v skutočnosti podložená"}`
	rec := rqaPost(t, srv, "/api/v1/review-queue/"+confirmID+"/confirm", confirmBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm: status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	confirmRow := rqaRow(t, s, confirmInv)
	if confirmRow.Status != store.ReviewStatusResolved || confirmRow.Action.String != store.ReviewActionConfirmProven {
		t.Fatalf("confirm queue status/action = %q/%v", confirmRow.Status, confirmRow.Action)
	}
	if confirmRow.Actor != "anonymous" || confirmRow.Note != "citácia je v skutočnosti podložená" || !confirmRow.ResolvedAt.Valid {
		t.Fatalf("confirm actor/note/resolved_at = %q/%q/%v", confirmRow.Actor, confirmRow.Note, confirmRow.ResolvedAt)
	}
	if rep, err := s.repos.Reports.GetByInvestigation(s.ctx, confirmInv); err != nil || rep.RootCauseStatus != "PROVEN" {
		t.Fatalf("confirm report = %v err=%v, chceme PROVEN (námietka zamietnutá)", rep.RootCauseStatus, err)
	}
	rqaAssertAudit(t, s, rqaEndpointConfirm, confirmBody)

	// ---- downgrade: queue + report v jednej tx, reason s poznámkou, audit ----
	downgradeID := rqaRow(t, s, downgradeInv).ID.String()
	downgradeBody := `{"note":"citácia chýba, dôkaz je nepriamy"}`
	rec = rqaPost(t, srv, "/api/v1/review-queue/"+downgradeID+"/downgrade", downgradeBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("downgrade: status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	downgradeRow := rqaRow(t, s, downgradeInv)
	if downgradeRow.Status != store.ReviewStatusResolved || downgradeRow.Action.String != store.ReviewActionDowngradeUnresolved {
		t.Fatalf("downgrade queue status/action = %q/%v", downgradeRow.Status, downgradeRow.Action)
	}
	rep, err := s.repos.Reports.GetByInvestigation(s.ctx, downgradeInv)
	if err != nil || rep.RootCauseStatus != "UNRESOLVED" {
		t.Fatalf("downgrade report = %v err=%v, chceme UNRESOLVED", rep.RootCauseStatus, err)
	}
	parsed := er30LoadReport(t, s.repos.Reports, downgradeInv)
	if parsed.RootCause.Status != "UNRESOLVED" {
		t.Errorf("report.json root_cause.status = %q, chceme UNRESOLVED (parita)", parsed.RootCause.Status)
	}
	if !strings.Contains(parsed.VerdictReason, "review_downgrade") ||
		!strings.Contains(parsed.VerdictReason, "citácia chýba, dôkaz je nepriamy") {
		t.Errorf("verdict_reason = %q, chceme review_downgrade + poznámku", parsed.VerdictReason)
	}
	rqaAssertAudit(t, s, rqaEndpointDowngrade, downgradeBody)

	// ---- reinvestigate: nový beh (trigger fake), queue resolved, audit ----
	wantProblemID := rqaProblemIDForCluster(t, s, reinvestigateInv)
	reinvestigateID := rqaRow(t, s, reinvestigateInv).ID.String()
	reinvestigateBody := `{"note":"chceme hlbší beh s extended toolsetom v1"}`
	rec = rqaPost(t, srv, "/api/v1/review-queue/"+reinvestigateID+"/reinvestigate", reinvestigateBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("reinvestigate: status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	if len(trigger.calls) != 1 || trigger.calls[0] != wantProblemID {
		t.Fatalf("trigger calls = %v, chceme [%s] (investigation→cluster→member)", trigger.calls, wantProblemID)
	}
	reinvestigateRow := rqaRow(t, s, reinvestigateInv)
	if reinvestigateRow.Status != store.ReviewStatusResolved || reinvestigateRow.Action.String != store.ReviewActionReinvestigate {
		t.Fatalf("reinvestigate queue status/action = %q/%v", reinvestigateRow.Status, reinvestigateRow.Action)
	}
	var reinvestigateResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &reinvestigateResp); err != nil {
		t.Fatalf("reinvestigate JSON: %v", err)
	}
	if reinvestigateResp["new_investigation_id"] != trigger.nextID {
		t.Errorf("new_investigation_id = %v, chceme %s", reinvestigateResp["new_investigation_id"], trigger.nextID)
	}
	rqaAssertAudit(t, s, rqaEndpointReinvestigate, reinvestigateBody)

	// ---- close: report UNPROVEN ostáva, queue resolved close_as_finding ----
	closeID := rqaRow(t, s, closeInv).ID.String()
	closeBody := `{"note":"cenný nález, nechávame ako nález"}`
	rec = rqaPost(t, srv, "/api/v1/review-queue/"+closeID+"/close", closeBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("close: status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	closeRow := rqaRow(t, s, closeInv)
	if closeRow.Status != store.ReviewStatusResolved || closeRow.Action.String != store.ReviewActionCloseAsFinding {
		t.Fatalf("close queue status/action = %q/%v", closeRow.Status, closeRow.Action)
	}
	if rep, err := s.repos.Reports.GetByInvestigation(s.ctx, closeInv); err != nil || rep.RootCauseStatus != "UNPROVEN" {
		t.Fatalf("close report = %v err=%v, chceme UNPROVEN (uzavreté ako nález)", rep.RootCauseStatus, err)
	}
	rqaAssertAudit(t, s, rqaEndpointClose, closeBody)

	// ---- už rozhodnutý bod: 409 problem+json, žiadna druhá mutácia ----
	again := rqaPost(t, srv, "/api/v1/review-queue/"+confirmID+"/confirm", `{"note":"druhý pokus"}`)
	if again.Code != http.StatusConflict {
		t.Fatalf("druhý confirm: status = %d, chceme 409 (telo=%s)", again.Code, again.Body.String())
	}
	if ct := again.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("druhý confirm Content-Type = %q, chceme application/problem+json", ct)
	}
	var problem map[string]any
	if err := json.Unmarshal(again.Body.Bytes(), &problem); err != nil {
		t.Fatalf("druhý confirm problem JSON: %v", err)
	}
	if problem["title"] != "review already resolved" {
		t.Errorf("druhý confirm title = %v, chceme review already resolved", problem["title"])
	}

	// ---- kalibrácia S-R4: 1 confirm / 1 downgrade / 1 reinvestigate ----
	listRec := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/review-queue", nil)
	srv.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list: status = %d, telo = %s", listRec.Code, listRec.Body.String())
	}
	var listBody struct {
		Calibration struct {
			Confirmed      int64   `json:"confirmed"`
			Downgraded     int64   `json:"downgraded"`
			Reinvestigated int64   `json:"reinvestigated"`
			ConfirmedRatio float64 `json:"confirmed_ratio"`
		} `json:"calibration"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("list JSON: %v", err)
	}
	cal := listBody.Calibration
	if cal.Confirmed != 1 || cal.Downgraded != 1 || cal.Reinvestigated != 1 {
		t.Errorf("kalibrácia = %+v, chceme 1/1/1 (close sa nepočíta — iný druh)", cal)
	}
	if cal.ConfirmedRatio != 0.5 {
		t.Errorf("confirmed_ratio = %v, chceme 0.5", cal.ConfirmedRatio)
	}
}

// TestReviewQueueAdapterReinvestigateBlockedKeepsPending — trigger konflikt
// (anti-redundancy) = 409 a fronta OSTAJE pending: bod nesmie tvrdiť „poslané
// na nový beh", keď beh nevznikol.
func TestReviewQueueAdapterReinvestigateBlockedKeepsPending(t *testing.T) {
	s := hpNewStack(t)
	trigger := &rqaTrigger{err: api.NewTriggerAntiRedundancy(store.NewID().String(), time.Hour)}
	adapter := newReviewQueueAdapter(s.pool, s.repos, trigger)
	srv := api.NewServer(domain.Config{Version: "test"},
		api.WithReviewQueueControl(adapter),
		api.WithAuditStore(auditStore{repo: s.repos.Audit}))

	inv := hpSeedInv(t, s.ctx, s.repos)
	rqaReport(t, s, inv, "PROVEN", "")
	rqaEnqueue(t, s, inv, store.ReviewKindDisputedProven)
	rqaProblemIDForCluster(t, s, inv)

	id := rqaRow(t, s, inv).ID.String()
	rec := rqaPost(t, srv, "/api/v1/review-queue/"+id+"/reinvestigate", `{"note":"skús znova"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, chceme 409 (telo=%s)", rec.Code, rec.Body.String())
	}
	var problem map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatalf("problem JSON: %v", err)
	}
	if problem["title"] != "review action blocked" {
		t.Errorf("title = %v, chceme review action blocked", problem["title"])
	}
	if row := rqaRow(t, s, inv); row.Status != store.ReviewStatusPending {
		t.Fatalf("queue status = %q, chceme pending (žiadny beh nevznikol)", row.Status)
	}
}

// TestReviewQueueAdapterWrongKind — confirm na unproven_finding a close na
// disputed_proven = 409 WrongKind, fronta ostáva pending, report bez zmeny.
func TestReviewQueueAdapterWrongKind(t *testing.T) {
	s := hpNewStack(t)
	adapter := newReviewQueueAdapter(s.pool, s.repos, &rqaTrigger{nextID: store.NewID().String()})
	srv := api.NewServer(domain.Config{Version: "test"},
		api.WithReviewQueueControl(adapter),
		api.WithAuditStore(auditStore{repo: s.repos.Audit}))

	findingInv := hpSeedInv(t, s.ctx, s.repos)
	disputedInv := hpSeedInv(t, s.ctx, s.repos)
	rqaReport(t, s, findingInv, "UNPROVEN", "")
	rqaReport(t, s, disputedInv, "PROVEN", "")
	rqaEnqueue(t, s, findingInv, store.ReviewKindUnprovenFinding)
	rqaEnqueue(t, s, disputedInv, store.ReviewKindDisputedProven)

	findingID := rqaRow(t, s, findingInv).ID.String()
	if rec := rqaPost(t, srv, "/api/v1/review-queue/"+findingID+"/confirm", `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("confirm na nález: status = %d, chceme 409", rec.Code)
	}
	disputedID := rqaRow(t, s, disputedInv).ID.String()
	if rec := rqaPost(t, srv, "/api/v1/review-queue/"+disputedID+"/close", `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("close na disputed: status = %d, chceme 409", rec.Code)
	}
	if row := rqaRow(t, s, findingInv); row.Status != store.ReviewStatusPending {
		t.Errorf("nález status = %q, chceme pending (wrong-kind nesmel rozhodnúť)", row.Status)
	}
	if row := rqaRow(t, s, disputedInv); row.Status != store.ReviewStatusPending {
		t.Errorf("disputed status = %q, chceme pending (wrong-kind nesmel rozhodnúť)", row.Status)
	}
}

// ---- UI-10 (M1a3): kompozičná vrstva nového seamu ---------------
//
// GUI cesty /review-queue/{id}/{decide,undo,claim} obsluhuje api.Server nad
// seamom (internal/api testy ho nahrádzajú fake-om) a SQL pokrývajú store
// integračné testy. Tu je predmetom SLOŽENIE — reálny adaptér nad reálnym
// Postgresom: jedna tx (queue resolved + E-08 feedback), rating mapa
// rozhodnutí, 2-krokový guard, undo okno s mazaním feedbacku, claim a
// NextPending. Legacy JSON cesty /api/v1/…/{confirm,downgrade,reinvestigate,
// close} ostávajú (kontrakt AK-5) — pokrýva ich full-flow test vyššie.

// rqaDecide — rozhodnutie priamo cez adaptér (HTTP vrstva je pokrytá v
// internal/api; tu ide o kompozíciu tx a doménových pravidiel).
func rqaDecide(t *testing.T, adapter reviewQueueAdapter, id, action, note, actor string, confirmStep int) api.ReviewQueueActionResult {
	t.Helper()
	res, rerr := adapter.Decide(t.Context(), api.ReviewDecideRequest{
		ID: id, Action: action, ConfirmStep: confirmStep, Note: note, Actor: actor,
	})
	if rerr != nil {
		t.Fatalf("decide %s: kind=%v detail=%q", action, rerr.Kind, rerr.Detail)
	}
	return res
}

// rqaDecideErr — rozhodnutie, ktoré má zlyhať; vracia api chybu na assert
// (Kind je identita, Detail len hint).
func rqaDecideErr(t *testing.T, adapter reviewQueueAdapter, req api.ReviewDecideRequest) *api.ReviewQueueError {
	t.Helper()
	res, rerr := adapter.Decide(t.Context(), req)
	if rerr == nil {
		t.Fatalf("decide %s: chceme chybu, dostali sme výsledok %+v", req.Action, res)
	}
	return rerr
}

// rqaFeedback — feedback riadky investigation (väzba rozhodnutie ↔ E-08).
func rqaFeedback(t *testing.T, s hpStack, invID pgtype.UUID) []store.InvestigationFeedback {
	t.Helper()
	rows, err := s.repos.Feedback.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("feedback ListByInvestigation: %v", err)
	}
	return rows
}

// TestReviewQueueAdapterDecideAllActions — LD3: jedna cesta /decide pre štyri
// doménové akcie; queue resolved + feedback (rating z mapy) v JEDNEJ tx.
// reinvestigate sa v Decide NEspúšťa — dispatch robí scheduler po undo okne
// (LD2), preto trigger musí ostať bez volania aj pri rozhodnutí.
func TestReviewQueueAdapterDecideAllActions(t *testing.T) {
	cases := []struct {
		name        string
		kind        string
		action      string
		confirmStep int
		report      string
		wantAction  string
		wantRating  string
		wantReport  string // "" = report sa netýka rozhodnutia (assert sa preskočí)
	}{
		{"confirm disputed_proven", store.ReviewKindDisputedProven, "confirm", 1, "PROVEN", store.ReviewActionConfirmProven, notify.RatingConfirmed, "PROVEN"},
		{"downgrade disputed_proven", store.ReviewKindDisputedProven, "downgrade", 1, "PROVEN", store.ReviewActionDowngradeUnresolved, notify.RatingIncorrect, "UNRESOLVED"},
		{"reinvestigate disputed_proven", store.ReviewKindDisputedProven, "reinvestigate", 1, "PROVEN", store.ReviewActionReinvestigate, notify.RatingPartial, "PROVEN"},
		{"close unproven_finding", store.ReviewKindUnprovenFinding, "close", 1, "UNPROVEN", store.ReviewActionCloseAsFinding, notify.RatingConfirmed, "UNPROVEN"},
		{"confirm unproven_finding 2-step", store.ReviewKindUnprovenFinding, "confirm", 2, "UNPROVEN", store.ReviewActionConfirmProven, notify.RatingConfirmed, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := hpNewStack(t)
			trigger := &rqaTrigger{nextID: store.NewID().String()}
			adapter := newReviewQueueAdapter(s.pool, s.repos, trigger)
			inv := hpSeedInv(t, s.ctx, s.repos)
			rqaReport(t, s, inv, tc.report, "")
			rqaEnqueue(t, s, inv, tc.kind)
			row := rqaRow(t, s, inv)
			note := "reviewer " + tc.action

			res := rqaDecide(t, adapter, row.ID.String(), tc.action, note, "editor-a", tc.confirmStep)
			if res.Status != store.ReviewStatusResolved || res.Action != tc.wantAction {
				t.Fatalf("výsledok status/action = %q/%q, chceme resolved/%s", res.Status, res.Action, tc.wantAction)
			}
			got := rqaRow(t, s, inv)
			if got.Status != store.ReviewStatusResolved || got.Action.String != tc.wantAction {
				t.Fatalf("queue status/action = %q/%v, chceme resolved/%s", got.Status, got.Action, tc.wantAction)
			}
			if got.Actor != "editor-a" || got.Note != note || !got.ResolvedAt.Valid {
				t.Fatalf("queue actor/note/resolved_at = %q/%q/%v", got.Actor, got.Note, got.ResolvedAt)
			}
			if tc.wantReport != "" {
				rep, err := s.repos.Reports.GetByInvestigation(s.ctx, inv)
				if err != nil || rep.RootCauseStatus != tc.wantReport {
					t.Fatalf("report = %v err=%v, chceme %s", rep.RootCauseStatus, err, tc.wantReport)
				}
			}
			fbs := rqaFeedback(t, s, inv)
			if len(fbs) != 1 {
				t.Fatalf("feedback riadkov = %d, chceme 1", len(fbs))
			}
			fb := fbs[0]
			if fb.Rating != tc.wantRating || fb.CreatedBy != "editor-a" {
				t.Errorf("feedback rating/created_by = %q/%q, chceme %q/editor-a", fb.Rating, fb.CreatedBy, tc.wantRating)
			}
			if !fb.Note.Valid || fb.Note.String != note {
				t.Errorf("feedback note = %v, chceme %q", fb.Note, note)
			}
			if !strings.Contains(string(fb.Evidence), row.ID.String()) {
				t.Errorf("feedback evidence = %s, chceme väzbu review_queue_id=%s (undo podľa nej maže)", fb.Evidence, row.ID)
			}
			if len(trigger.calls) != 0 {
				t.Errorf("trigger calls = %v, chceme žiadne (reinvestigate dispatch je LD2, nie Decide)", trigger.calls)
			}
		})
	}
}

// TestReviewQueueAdapterDecideGuards — doménové brány Decide: 2-krokové PROVEN
// pre unproven_finding, wrong-kind pre downgrade/close, neznáma akcia, prázdny
// actor, neplatné/neexistujúce id a jednorazovosť rozhodnutia so stavom v 409.
func TestReviewQueueAdapterDecideGuards(t *testing.T) {
	s := hpNewStack(t)
	adapter := newReviewQueueAdapter(s.pool, s.repos, &rqaTrigger{nextID: store.NewID().String()})

	findingInv := hpSeedInv(t, s.ctx, s.repos)
	rqaReport(t, s, findingInv, "UNPROVEN", "")
	rqaEnqueue(t, s, findingInv, store.ReviewKindUnprovenFinding)
	findingID := rqaRow(t, s, findingInv).ID.String()

	disputedInv := hpSeedInv(t, s.ctx, s.repos)
	rqaReport(t, s, disputedInv, "PROVEN", "")
	rqaEnqueue(t, s, disputedInv, store.ReviewKindDisputedProven)
	disputedID := rqaRow(t, s, disputedInv).ID.String()

	// 2-krokové PROVEN: jeden krok nestačí a bod ostáva pending.
	if rerr := rqaDecideErr(t, adapter, api.ReviewDecideRequest{
		ID: findingID, Action: "confirm", ConfirmStep: 1, Actor: "editor-a",
	}); rerr.Kind != api.ReviewQueueErrTwoStepRequired {
		t.Fatalf("confirm nálezu bez druhého kroku: kind = %v, chceme %v", rerr.Kind, api.ReviewQueueErrTwoStepRequired)
	}
	if row := rqaRow(t, s, findingInv); row.Status != store.ReviewStatusPending {
		t.Fatalf("bod po 422 = %q, chceme pending (brána nesmie rozhodnúť)", row.Status)
	}

	// wrong-kind: downgrade patrí len disputed_proven, close len unproven_finding.
	if rerr := rqaDecideErr(t, adapter, api.ReviewDecideRequest{
		ID: findingID, Action: "downgrade", Actor: "editor-a",
	}); rerr.Kind != api.ReviewQueueErrWrongKind {
		t.Fatalf("downgrade na nález: kind = %v, chceme %v", rerr.Kind, api.ReviewQueueErrWrongKind)
	}
	if rerr := rqaDecideErr(t, adapter, api.ReviewDecideRequest{
		ID: disputedID, Action: "close", Actor: "editor-a",
	}); rerr.Kind != api.ReviewQueueErrWrongKind {
		t.Fatalf("close na disputed: kind = %v, chceme %v", rerr.Kind, api.ReviewQueueErrWrongKind)
	}

	// neznáma akcia / prázdny actor / neplatné id = 400 (žiadne tiché domyslenie).
	for _, bad := range []api.ReviewDecideRequest{
		{ID: findingID, Action: "obliterate", Actor: "editor-a"},
		{ID: findingID, Action: "reinvestigate", Actor: ""},
		{ID: "not-a-uuid", Action: "reinvestigate", Actor: "editor-a"},
	} {
		if rerr := rqaDecideErr(t, adapter, bad); rerr.Kind != api.ReviewQueueErrValidation {
			t.Errorf("decide %q/%q: kind = %v, chceme %v", bad.ID, bad.Action, rerr.Kind, api.ReviewQueueErrValidation)
		}
	}

	// neexistujúci bod = 404.
	if rerr := rqaDecideErr(t, adapter, api.ReviewDecideRequest{
		ID: store.NewID().String(), Action: "reinvestigate", Actor: "editor-a",
	}); rerr.Kind != api.ReviewQueueErrNotFound {
		t.Fatalf("decide neexistujúceho bodu: kind = %v, chceme %v", rerr.Kind, api.ReviewQueueErrNotFound)
	}

	// jednorazovosť: druhé rozhodnutie = 409 so stavom bodu.
	rqaDecide(t, adapter, disputedID, "confirm", "podložené", "editor-a", 1)
	rerr := rqaDecideErr(t, adapter, api.ReviewDecideRequest{
		ID: disputedID, Action: "downgrade", Actor: "editor-b",
	})
	if rerr.Kind != api.ReviewQueueErrAlreadyResolved || rerr.State != store.ReviewStatusResolved {
		t.Fatalf("druhé rozhodnutie: kind/state = %v/%q, chceme %v/%q",
			rerr.Kind, rerr.State, api.ReviewQueueErrAlreadyResolved, store.ReviewStatusResolved)
	}
	if fbs := rqaFeedback(t, s, disputedInv); len(fbs) != 1 {
		t.Errorf("druhé rozhodnutie nesmie pridať feedback: riadkov = %d, chceme 1", len(fbs))
	}
}

// TestReviewQueueAdapterUndoClaimNextPending — LD3 krok 4/6/7: undo vráti bod
// do pending a zmaže feedback rozhodnutia (okno aj actor drží SQL); cudzí
// actor = 409 UndoWindow; claim zapíše držiteľa (stav ostáva pending, žiadne
// rozhodnutie) a cudzí claim = 409 Claimed s menom; NextPending preskočí
// vylúčené body a prázdna fronta = ok=false.
func TestReviewQueueAdapterUndoClaimNextPending(t *testing.T) {
	s := hpNewStack(t)
	trigger := &rqaTrigger{nextID: store.NewID().String()}
	adapter := newReviewQueueAdapter(s.pool, s.repos, trigger)

	inv := hpSeedInv(t, s.ctx, s.repos)
	rqaReport(t, s, inv, "PROVEN", "")
	rqaEnqueue(t, s, inv, store.ReviewKindDisputedProven)
	id := rqaRow(t, s, inv).ID.String()

	// claim nie je rozhodnutie: stav pending, action prázdna, actor = držiteľ.
	res, rerr := adapter.Claim(s.ctx, id, "editor-a")
	if rerr != nil {
		t.Fatalf("claim: kind=%v detail=%q", rerr.Kind, rerr.Detail)
	}
	if res.Status != store.ReviewStatusPending || res.Action != "" {
		t.Fatalf("claim výsledok status/action = %q/%q, chceme pending/\"\"", res.Status, res.Action)
	}
	if got := rqaRow(t, s, inv); got.Actor != "editor-a" {
		t.Fatalf("claim actor = %q, chceme editor-a", got.Actor)
	}
	// idempotentný claim tým istým actorom OK, cudzí claim = 409 Claimed.
	if _, rerr := adapter.Claim(s.ctx, id, "editor-a"); rerr != nil {
		t.Fatalf("opakovaný claim toho istého aktéra: kind=%v, chceme OK", rerr.Kind)
	}
	if _, rerr = adapter.Claim(s.ctx, id, "editor-b"); rerr == nil ||
		rerr.Kind != api.ReviewQueueErrClaimed || rerr.Actor != "editor-a" {
		t.Fatalf("cudzí claim: %+v, chceme kind=%v actor=editor-a", rerr, api.ReviewQueueErrClaimed)
	}

	// rozhodnutie na prevzatom bode (claim nie je zámok rozhodnutia).
	rqaDecide(t, adapter, id, "reinvestigate", "hlbší beh", "editor-a", 1)
	if fbs := rqaFeedback(t, s, inv); len(fbs) != 1 {
		t.Fatalf("po rozhodnutí feedback riadkov = %d, chceme 1", len(fbs))
	}

	// undo cudzím actorom = 409 undo okno (rozhodnutie ostáva).
	if rerr := adapter.Undo(s.ctx, id, "editor-b"); rerr == nil ||
		rerr.Kind != api.ReviewQueueErrUndoWindow {
		t.Fatalf("cudzie undo: %+v, chceme kind=%v", rerr, api.ReviewQueueErrUndoWindow)
	}
	if got := rqaRow(t, s, inv); got.Status != store.ReviewStatusResolved {
		t.Fatalf("stav po cudzom undo = %q, chceme resolved", got.Status)
	}

	// undo tým istým actorom v okne: pending, rozhodnutie aj feedback preč.
	if rerr := adapter.Undo(s.ctx, id, "editor-a"); rerr != nil {
		t.Fatalf("undo: kind=%v detail=%q", rerr.Kind, rerr.Detail)
	}
	got := rqaRow(t, s, inv)
	if got.Status != store.ReviewStatusPending || got.Action.Valid || got.Actor != "" || got.ResolvedAt.Valid {
		t.Fatalf("stav po undo = %q/%v/%q/%v, chceme pending/NULL/\"\"/NULL",
			got.Status, got.Action, got.Actor, got.ResolvedAt)
	}
	if fbs := rqaFeedback(t, s, inv); len(fbs) != 0 {
		t.Fatalf("po undo feedback riadkov = %d, chceme 0 (dôsledok rozhodnutia musí zmiznúť)", len(fbs))
	}

	// NextPending: ďalší pending bod, vylúčené id sa preskočí.
	inv2 := hpSeedInv(t, s.ctx, s.repos)
	rqaReport(t, s, inv2, "PROVEN", "")
	rqaEnqueue(t, s, inv2, store.ReviewKindDisputedProven)
	row2 := rqaRow(t, s, inv2)
	item, ok, rerr := adapter.NextPending(s.ctx, []string{id})
	if rerr != nil || !ok {
		t.Fatalf("next pending: ok=%v kind=%v, chceme druhý bod", ok, rerr)
	}
	if item.ID != row2.ID.String() {
		t.Fatalf("next pending = %s, chceme %s (vylúčené id sa preskočí)", item.ID, row2.ID)
	}
	if _, ok, rerr := adapter.NextPending(s.ctx, []string{id, row2.ID.String()}); rerr != nil || ok {
		t.Fatalf("prázdna fronta: ok=%v kind=%v, chceme ok=false (not found nie je chyba)", ok, rerr)
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
