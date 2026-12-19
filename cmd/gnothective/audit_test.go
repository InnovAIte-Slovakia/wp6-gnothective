// CT-1 follow-up — audit_log adaptér wiring testy (audit.go).
// Post-!44 cmd wiring bol pod -short 0 % (celý súbor Create + ListRecent),
// preto test-only doplnenie bez zásahu do produkcie (AC3). store.AuditRepository
// je rozhranie → fakovateľné bez DB; overujeme mapovanie api.AuditEntry →
// store.AuditLog (Create) a späť (ListRecent) + keyset kurzor (ParseUUID cesta)
// + fail-loud wrapping chýb repa. Čas generuje adaptér (time.Now) — Create
// asertuje len prítomnosť ts (nie konkrétnu hodnotu).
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

// fakeAuditRepository — fakovací store.AuditRepository.
type fakeAuditRepository struct {
	createArg      store.AuditLog
	createCalls    int
	listRecentCur  *store.KeysetCursor
	createErr      error
	listRecentErr  error
	listRecentRows []store.AuditLog
}

func (f *fakeAuditRepository) Create(_ context.Context, e store.AuditLog) error {
	f.createCalls++ // počet pokusov o audit záznam (idempotency/audit testy S3)
	if f.createErr != nil {
		return f.createErr
	}
	f.createArg = e
	return nil
}

func (f *fakeAuditRepository) Get(context.Context, pgtype.UUID) (store.AuditLog, error) {
	return store.AuditLog{}, nil
}

func (f *fakeAuditRepository) ListBySubject(context.Context, string, int32) ([]store.AuditLog, error) {
	return nil, nil
}

func (f *fakeAuditRepository) ListRecent(_ context.Context, _ int32, cur *store.KeysetCursor) ([]store.AuditLog, error) {
	f.listRecentCur = cur
	if f.listRecentErr != nil {
		return nil, f.listRecentErr
	}
	return f.listRecentRows, nil
}

// TestAuditStoreCreate — api.AuditEntry → store.AuditLog 1:1 mapping (ID generované,
// ts doplnené, všetky polia prenesené) + wrapped chyba repa.
func TestAuditStoreCreate(t *testing.T) {
	ctx := context.Background()
	repo := &fakeAuditRepository{}
	entry := api.AuditEntry{
		Subject: "oper@x", Email: "e@x", Role: "admin", Endpoint: "/api/v1/x",
		PayloadHash: "h", Mutation: "mute_rule.create",
	}
	a := auditStore{repo: repo}
	if err := a.Create(ctx, entry); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got := repo.createArg
	if got.ID == (pgtype.UUID{}) {
		t.Error("ID musí byť vygenerované (store.NewID), nie zero-value")
	}
	if got.Ts.IsZero() {
		t.Error("ts musí byť doplnené adaptérom (audit čas)")
	}
	if got.Subject != entry.Subject || got.Email != entry.Email || got.Role != entry.Role ||
		got.Endpoint != entry.Endpoint || got.PayloadHash != entry.PayloadHash || got.Mutation != entry.Mutation {
		t.Errorf("mapping 1:1 zlyhal: %+v", got)
	}
	// wrapped chyba repa
	repo.createErr = errors.New("db boom")
	if err := a.Create(ctx, entry); err == nil {
		t.Error("chyba repa sa má propagovať")
	}
}

// TestAuditStoreListRecent — prázdny kurzor (after nil → nil cur), validný kurzor
// (after.ID → ParseUUID → KeysetCursor{Ts,ID}), nekanonické ID → wrapped chyba,
// mapping riadkov store.AuditLog → api.AuditEntry (ID.String kanonický text) +
// wrapped chyba repa.
func TestAuditStoreListRecent(t *testing.T) {
	ctx := context.Background()

	// after nil → nil kurzor, mapping riadkov
	repo := &fakeAuditRepository{listRecentRows: []store.AuditLog{{
		ID: store.NewID(), Ts: time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC),
		Subject: "s", Email: "e", Role: "r", Endpoint: "ep", PayloadHash: "ph", Mutation: "m",
	}}}
	out, err := (auditStore{repo: repo}).ListRecent(ctx, 50, nil)
	if err != nil {
		t.Fatalf("ListRecent nil: %v", err)
	}
	if repo.listRecentCur != nil {
		t.Error("after nil → kurzor musí byť nil")
	}
	if len(out) != 1 || out[0].ID != repo.listRecentRows[0].ID.String() {
		t.Errorf("mapping = %+v, chcem ID %s", out, repo.listRecentRows[0].ID.String())
	}
	if out[0].Ts != repo.listRecentRows[0].Ts || out[0].Subject != "s" || out[0].Email != "e" ||
		out[0].Role != "r" || out[0].Endpoint != "ep" || out[0].PayloadHash != "ph" || out[0].Mutation != "m" {
		t.Errorf("polia mapovania = %+v", out[0])
	}

	// validný kurzor → KeysetCursor{Ts, ID}
	repo2 := &fakeAuditRepository{}
	id := store.NewID()
	ts := time.Date(2026, 9, 24, 9, 0, 0, 0, time.UTC)
	if _, err := (auditStore{repo: repo2}).ListRecent(ctx, 10, &api.ReadCursor{ID: id.String(), Ts: ts}); err != nil {
		t.Fatalf("ListRecent kurzor: %v", err)
	}
	if repo2.listRecentCur == nil || repo2.listRecentCur.ID != id || !repo2.listRecentCur.Ts.Equal(ts) {
		t.Errorf("kurzor = %+v, chcem {ID:%s Ts:%v}", repo2.listRecentCur, id, ts)
	}

	// nekanonické ID → wrapped chyba (nie panic z ParseUUID)
	if _, err := (auditStore{repo: &fakeAuditRepository{}}).ListRecent(ctx, 10, &api.ReadCursor{ID: "nie-uuid"}); err == nil {
		t.Error("nekanonické kurzor ID musí byť wrapped chyba")
	}

	// chyba repa → wrapped
	if _, err := (auditStore{repo: &fakeAuditRepository{listRecentErr: errors.New("db boom")}}).ListRecent(ctx, 10, nil); err == nil {
		t.Error("chyba ListRecent sa má propagovať")
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement S3: fakeAuditRepository.Create — createCalls počítadlo pokusov (idempotency/audit testy create-issue); existujúce pole/správanie bez zmeny)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
