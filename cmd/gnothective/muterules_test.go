// CT-1 follow-up — mute-rule adaptér wiring testy (muterules.go).
// Post-!44 cmd wiring bol 0 % pod -short (celý súbor), preto test-only doplnenie
// bez zásahu do produkcie (AC3). Rozdelené na dve časti:
//  1. čisté funkcie (muteRuleMatches/muteWindowActive/stringInSlice/
//     storeMuteRuleToDomain/opt*/textOpt/timestamptz*) — priame unit testy,
//  2. adaptér nad store.MuteRuleRepository — fakovací repo (rozhranie, nie
//     pgx), čím sa zakryjú aj chybové vetvy (list/create/delete err → wrapping),
//     ktoré reálny Postgres happy-path nezakryje. MatchMute/ListMuteRules/
//     CreateMuteRule/DeleteMuteRule berú repo ako rozhranie → fakovateľné
//     bez DB (rovnaký režim ako fakovanie seamov v m4T0 injected-seam).
//
// Čas (MatchMute/muteWindowActive) je injektovaný parameter `now` — žiadny
// time.Now v rozhodovacej logike, preto deterministické bez hodiniek.
package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// fakeMuteRuleRepository — fakovací store.MuteRuleRepository (chybové vetvy +
// CRUD). Chyby sa injektujú nastavením err pred volaním (fail-loud path test).
type fakeMuteRuleRepository struct {
	rows      []store.MuteRule
	listErr   error
	createErr error
	deleteErr error
	deleted   []pgtype.UUID
}

func (f *fakeMuteRuleRepository) Create(_ context.Context, r store.MuteRule) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.rows = append(f.rows, r)
	return nil
}

func (f *fakeMuteRuleRepository) Get(_ context.Context, id pgtype.UUID) (store.MuteRule, error) {
	for _, r := range f.rows {
		if r.ID == id {
			return r, nil
		}
	}
	return store.MuteRule{}, store.ErrNotFound
}

func (f *fakeMuteRuleRepository) List(_ context.Context, _ int32) ([]store.MuteRule, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.rows, nil
}

func (f *fakeMuteRuleRepository) Delete(_ context.Context, id pgtype.UUID) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	for i, r := range f.rows {
		if r.ID == id {
			f.rows = append(f.rows[:i], f.rows[i+1:]...)
			f.deleted = append(f.deleted, id)
			return nil
		}
	}
	return store.ErrNotFound
}

func ptr(s string) *string { return &s }

func ptrt(t time.Time) *time.Time { return &t }

// ---- čisté rozhodovacie funkcie ----------------------------------------------

// TestMuteWindowActive — aktívne okno: trvalé (bez ohľadu na expires), neexpirované
// (expires_at > now), vlastné okno starts_at/ends_at (nil = otvorená hranica).
func TestMuteWindowActive(t *testing.T) {
	base := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	expired := base.Add(-time.Hour)
	future := base.Add(time.Hour)
	cases := []struct {
		name string
		rule domain.MuteRule
		want bool
	}{
		{"permanent vždy aktívne", domain.MuteRule{Permanent: true, ExpiresAt: expired}, true},
		{"neexpirované", domain.MuteRule{Permanent: false, ExpiresAt: future}, true},
		{"expirované", domain.MuteRule{Permanent: false, ExpiresAt: expired}, false},
		{"nulová expirácia = neobmedzené", domain.MuteRule{Permanent: false}, true},
	}
	for _, tc := range cases {
		if got := muteWindowActive(tc.rule, base); got != tc.want {
			t.Errorf("%s: muteWindowActive = %v, chcem %v", tc.name, got, tc.want)
		}
	}
	// vlastné okno: starts<now<ends = aktívne; starts>now = ešte nie; ends<now = skončilo
	if !muteWindowActive(domain.MuteRule{StartsAt: ptrt(base.Add(-2 * time.Hour)), EndsAt: ptrt(base.Add(2 * time.Hour))}, base) {
		t.Error("okno so starts<now<ends musí byť aktívne")
	}
	if muteWindowActive(domain.MuteRule{StartsAt: ptrt(base.Add(time.Minute))}, base) {
		t.Error("starts_at > now = okno ešte nezačalo")
	}
	if muteWindowActive(domain.MuteRule{EndsAt: ptrt(base.Add(-time.Minute))}, base) {
		t.Error("ends_at < now = okno skončilo")
	}
	// otvorené hranice: len starts (ends nil) a len ends (starts nil)
	if !muteWindowActive(domain.MuteRule{StartsAt: ptrt(base.Add(-time.Hour))}, base) {
		t.Error("len starts<now (ends nil) = aktívne")
	}
	if !muteWindowActive(domain.MuteRule{EndsAt: ptrt(base.Add(time.Hour))}, base) {
		t.Error("len ends>now (starts nil) = aktívne")
	}
}

// TestMuteRuleMatches — wildcard dimenzie (nil = pre všetkých) + severity EXACT
// match voči MaxSeverity kopy; neaktívne okno = okamžité false.
func TestMuteRuleMatches(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	nctx := domain.NotificationContext{Services: []string{"api", "web"}, Flows: []string{"f1"}, MaxSeverity: domain.SeverityHigh}

	// wildcard všetko (všetky dimenzie nil) + aktívne okno = match
	if !muteRuleMatches(domain.MuteRule{}, nctx, now) {
		t.Error("prázdne pravidlo (samé wildcard) musí matchnúť")
	}
	// service matchne členstvo v zozname
	if !muteRuleMatches(domain.MuteRule{Service: ptr("api")}, nctx, now) {
		t.Error("service=api má matchnúť (api je v Services)")
	}
	// service mimo zoznamu = false
	if muteRuleMatches(domain.MuteRule{Service: ptr("db")}, nctx, now) {
		t.Error("service=db nemá matchnúť (nie je v Services)")
	}
	// flow mimo = false
	if muteRuleMatches(domain.MuteRule{Flow: ptr("other")}, nctx, now) {
		t.Error("flow=other nemá matchnúť")
	}
	// severity EXACT: high == high = match; high != medium = false
	if !muteRuleMatches(domain.MuteRule{Severity: ptr("high")}, nctx, now) {
		t.Error("severity=high má matchnúť MaxSeverity=high (exact)")
	}
	if muteRuleMatches(domain.MuteRule{Severity: ptr("medium")}, nctx, now) {
		t.Error("severity=medium nemá matchnúť high (exact match, nie porovnanie)")
	}
	// neaktívne okno (expired) = false aj keď dimenzie wildcard
	if muteRuleMatches(domain.MuteRule{Permanent: false, ExpiresAt: now.Add(-time.Hour)}, nctx, now) {
		t.Error("expirované okno nesmie matchnúť")
	}
}

// TestStringInSlice — členstvo (vrátane prázdneho zoznamu = false).
func TestStringInSlice(t *testing.T) {
	if !stringInSlice([]string{"a", "b"}, "b") {
		t.Error("b je v zozname")
	}
	if stringInSlice([]string{"a", "b"}, "c") {
		t.Error("c nie je v zozname")
	}
	if stringInSlice(nil, "x") {
		t.Error("prázdny zoznam = false")
	}
}

// ---- MatchMute (adaptér nad repo) --------------------------------------------

// TestMatchMute — nil repo = žiadne mute (guard), list chyba = wrapped error,
// nájdené pravidlo = vráti kópiu, žiadny match = nil.
func TestMatchMute(t *testing.T) {
	ctx := context.Background()
	nctx := domain.NotificationContext{Services: []string{"api"}, MaxSeverity: domain.SeverityHigh}
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

	// nil repo → guard, nie pád
	mNil := muteRuleMatcher{repo: nil, limit: 500}
	got, err := mNil.MatchMute(ctx, nctx, now)
	if err != nil || got != nil {
		t.Errorf("nil repo = (%v,%v), chcem (nil,nil)", got, err)
	}

	// list chyba → wrapped error
	mErr := muteRuleMatcher{repo: &fakeMuteRuleRepository{listErr: errors.New("boom")}, limit: 500}
	if _, err := mErr.MatchMute(ctx, nctx, now); err == nil {
		t.Error("list chyba sa má propagovať")
	}

	// match nájdený
	repo := &fakeMuteRuleRepository{rows: []store.MuteRule{{ID: store.NewID(), Permanent: true}}}
	mOK := muteRuleMatcher{repo: repo, limit: 500}
	matched, err := mOK.MatchMute(ctx, nctx, now)
	if err != nil {
		t.Fatalf("MatchMute: %v", err)
	}
	if matched == nil {
		t.Fatal("pravidlo má matchnúť (permanent = aktívne, wildcard dimenzie)")
	}

	// žiadny match → nil, nie chyba
	repoEmpty := &fakeMuteRuleRepository{rows: []store.MuteRule{{ID: store.NewID(), Severity: store.Text("low")}}}
	mNo := muteRuleMatcher{repo: repoEmpty, limit: 500}
	got2, err := mNo.MatchMute(ctx, nctx, now)
	if err != nil {
		t.Fatalf("MatchMute nomatch: %v", err)
	}
	if got2 != nil {
		t.Errorf("severity=low nemá matchnúť high, dostali sme %+v", got2)
	}
}

// TestListMuteRules — list všetkých + limit rešpektovaný + mapovanie typov + chyba.
func TestListMuteRules(t *testing.T) {
	ctx := context.Background()
	id := store.NewID()
	repo := &fakeMuteRuleRepository{rows: []store.MuteRule{{
		ID: id, Permanent: true, Service: store.Text("api"), TTLHours: 24,
	}}}
	reader := muteRuleReader{repo: repo}
	out, err := reader.ListMuteRules(ctx, 500)
	if err != nil {
		t.Fatalf("ListMuteRules: %v", err)
	}
	if len(out) != 1 || out[0].ID != id.String() {
		t.Errorf("výstup = %+v, chcem 1 riadok s ID %s", out, id)
	}
	if out[0].Service == nil || *out[0].Service != "api" {
		t.Errorf("service mapovanie = %v, chcem api", out[0].Service)
	}
	// prázdny repo = prázdny výstup (nie nil slice — make([]..,0,..))
	empty, err := (muteRuleReader{repo: &fakeMuteRuleRepository{}}).ListMuteRules(ctx, 500)
	if err != nil || len(empty) != 0 {
		t.Errorf("prázdny repo = (%d,%v), chcem 0", len(empty), err)
	}
	// chyba lista
	if _, err := (muteRuleReader{repo: &fakeMuteRuleRepository{listErr: errors.New("x")}}).ListMuteRules(ctx, 1); err == nil {
		t.Error("list chyba sa má propagovať")
	}
}

// TestCreateMuteRule — úspech (ExpiresAt = now+ttl pre dočasné, nil pre permanent),
// permanent od ne-admina = ErrMutePermanentNotAllowed, ttl mimo int32 = chyba,
// create chyba repa = wrapped.
func TestCreateMuteRule(t *testing.T) {
	ctx := context.Background()
	repo := &fakeMuteRuleRepository{}
	ctrl := muteRuleControl{repo: repo}
	before := time.Now().UTC()
	out, err := ctrl.CreateMuteRule(ctx, domain.MuteRule{
		Service: ptr("api"), TTLHours: 48, CreatedBy: "oper",
	}, false)
	if err != nil {
		t.Fatalf("CreateMuteRule: %v", err)
	}
	if out.Permanent {
		t.Error("ne-permanent pravidlo")
	}
	if !out.ExpiresAt.After(before.Add(47 * time.Hour)) {
		t.Errorf("ExpiresAt = %v, chcem ~now+48h (%v)", out.ExpiresAt, before)
	}
	if len(repo.rows) != 1 || repo.rows[0].TTLHours != 48 {
		t.Errorf("persistovaný záznam = %+v", repo.rows)
	}

	// permanent od ne-admina
	if _, err := ctrl.CreateMuteRule(ctx, domain.MuteRule{Permanent: true}, false); !errors.Is(err, domain.ErrMutePermanentNotAllowed) {
		t.Errorf("permanent ne-admin = %v, chcem ErrMutePermanentNotAllowed", err)
	}
	// permanent od admina prejde
	if _, err := ctrl.CreateMuteRule(ctx, domain.MuteRule{Permanent: true}, true); err != nil {
		t.Errorf("permanent admin = %v, chcem nil", err)
	}
	// ttl mimo rozsah (negatívny)
	if _, err := ctrl.CreateMuteRule(ctx, domain.MuteRule{TTLHours: -1}, false); err == nil {
		t.Error("negatívny ttl musí byť chyba")
	}
	// create chyba repa
	repo.createErr = errors.New("db boom")
	if _, err := ctrl.CreateMuteRule(ctx, domain.MuteRule{}, false); err == nil {
		t.Error("create chyba repa sa má propagovať")
	}
}

// TestDeleteMuteRule — úspech, nekanonické UUID = 404, ErrNotFound = 404, iná chyba = wrapped.
func TestDeleteMuteRule(t *testing.T) {
	ctx := context.Background()
	id := store.NewID()
	repo := &fakeMuteRuleRepository{rows: []store.MuteRule{{ID: id}}}
	ctrl := muteRuleControl{repo: repo}
	if err := ctrl.DeleteMuteRule(ctx, id.String()); err != nil {
		t.Fatalf("DeleteMuteRule: %v", err)
	}
	if len(repo.deleted) != 1 {
		t.Error("DeleteMuteRule mal vymazať riadok")
	}
	// nekanonické UUID = 404 (nie panic z ParseUUID)
	if err := ctrl.DeleteMuteRule(ctx, "nie-uuid"); !errors.Is(err, api.ErrMuteRuleNotFound) {
		t.Errorf("nekanonické id = %v, chcem ErrMuteRuleNotFound", err)
	}
	// ErrNotFound z repa = 404
	if err := ctrl.DeleteMuteRule(ctx, store.NewID().String()); !errors.Is(err, api.ErrMuteRuleNotFound) {
		t.Errorf("ErrNotFound = %v, chcem ErrMuteRuleNotFound", err)
	}
	// iná chyba = wrapped
	repo.deleteErr = errors.New("db boom")
	if err := ctrl.DeleteMuteRule(ctx, store.NewID().String()); err == nil {
		t.Error("iná chyba delete sa má propagovať")
	}
}

// ---- mapovanie store.MuteRule ↔ domain.MuteRule ------------------------------

// TestStoreMuteRuleToDomain — pgtype → domain: Text.Valid→*string (nil=neplatný),
// Timestamptz.Valid→*time, TTLHours int32→int, ID UUID→text, ExpiresAt time.
func TestStoreMuteRuleToDomain(t *testing.T) {
	ts := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	id := store.NewID()
	d := storeMuteRuleToDomain(store.MuteRule{
		ID: id, CreatedAt: ts, Service: store.Text("api"), Severity: store.NullText(),
		StartsAt: pgtype.Timestamptz{Time: ts, Valid: true}, EndsAt: pgtype.Timestamptz{},
		TTLHours: 24, Permanent: true, CreatedBy: "oper", ExpiresAt: pgtype.Timestamptz{Time: ts, Valid: true},
	})
	if d.ID != id.String() {
		t.Errorf("ID = %q, chcem %q", d.ID, id.String())
	}
	if d.Service == nil || *d.Service != "api" {
		t.Errorf("Service = %v, chcem api", d.Service)
	}
	if d.Severity != nil {
		t.Errorf("NULL Severity = %v, chcem nil", d.Severity)
	}
	if d.StartsAt == nil || !d.StartsAt.Equal(ts) {
		t.Errorf("StartsAt = %v, chcem %v", d.StartsAt, ts)
	}
	if d.EndsAt != nil {
		t.Errorf("NULL EndsAt = %v, chcem nil", d.EndsAt)
	}
	if d.TTLHours != 24 || !d.Permanent || d.CreatedBy != "oper" {
		t.Errorf("skaláry = ttl %d perm %v by %q", d.TTLHours, d.Permanent, d.CreatedBy)
	}
	if !d.ExpiresAt.Equal(ts) {
		t.Errorf("ExpiresAt = %v, chcem %v", d.ExpiresAt, ts)
	}
}

// TestOptTextRoundtrip / textOpt — *string ↔ pgtype.Text (nil = NULL wildcard).
func TestOptAndTimestamptzHelpers(t *testing.T) {
	// optText/textOpt
	if got := optText(nil); got.Valid {
		t.Error("optText(nil) = Valid, chcem NULL")
	}
	if got := optText(ptr("api")); !got.Valid || got.String != "api" {
		t.Errorf("optText(api) = %+v", got)
	}
	if textOpt(pgtype.Text{}) != nil {
		t.Error("textOpt(NULL) = non-nil")
	}
	if got := textOpt(store.Text("api")); got == nil || *got != "api" {
		t.Errorf("textOpt(api) = %v", got)
	}
	// optTimestamptz/timestamptzOpt/timestamptzTime
	ts := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	if got := optTimestamptz(nil); got.Valid {
		t.Error("optTimestamptz(nil) = Valid")
	}
	if got := optTimestamptz(ptrt(ts)); !got.Valid || !got.Time.Equal(ts.UTC()) {
		t.Errorf("optTimestamptz(ts) = %+v", got)
	}
	if timestamptzOpt(pgtype.Timestamptz{}) != nil {
		t.Error("timestamptzOpt(zero) = non-nil")
	}
	if got := timestamptzOpt(pgtype.Timestamptz{Time: ts, Valid: true}); got == nil || !got.Equal(ts.UTC()) {
		t.Errorf("timestamptzOpt(ts) = %v", got)
	}
	if timestamptzTime(pgtype.Timestamptz{}).IsZero() != true {
		t.Error("timestamptzTime(zero) = non-zero")
	}
	if got := timestamptzTime(pgtype.Timestamptz{Time: ts, Valid: true}); !got.Equal(ts.UTC()) {
		t.Errorf("timestamptzTime(ts) = %v", got)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
