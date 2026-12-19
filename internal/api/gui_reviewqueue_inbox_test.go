// gui_reviewqueue_inbox_test.go — TDD kotva UI-12 (AK verbatim
// „Hlavička zobrazuje pending == db_count(pending) (seed 30, nie 10 ani 6)").
//
// PREČO reálna DB: pravé počty (D3) a D4 poradie sú vlastnosť SQL dotazu nad
// review_queue, nie šablóny. Test preto beží nad deterministickým M7 seedom
// (gui_seed_test_helpers_test.go, dedikovaná DB + testcontainers) a porovnáva
// číslo v hlavičke s COUNT(*) z tej istej databázy — NIKDY s konštantou, takže
// rast seedu (31 → 55 pending, LD4) test nerozbije, kým hlavička klame.
//
// api balík nesmie importovať store (§4.5) — výnimka je test-only
// adaptér nižšie (rovnaký precedens ako gui_seed_test_helpers_test.go, ktorý
// store importuje kvôli migráciám a poolu).
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// seedInboxControl — api.ReviewQueueControl nad reálnym store repozitárom.
// Všetko okrem Inbox dedí z fakeReviewQueueControl (akcie test nepotrebuje);
// mapovanie riadkov je mechanická kópia cmd adaptéra, aby test meral TO ISTÉ
// dáta, ktoré produkcia skladá zo seamu.
type seedInboxControl struct {
	*fakeReviewQueueControl
	repo *store.PgxReviewQueueRepository
}

// Inbox — stránka fronty + pravé počty + focus z DB (D3/D4).
func (c *seedInboxControl) Inbox(ctx context.Context, req ReviewQueueInboxRequest) (ReviewQueueInboxPage, *ReviewQueueError) {
	rows, err := c.repo.ListPendingPage(ctx, req.Offset, req.Limit)
	if err != nil {
		return ReviewQueueInboxPage{}, NewReviewQueueInternal()
	}
	counts, err := c.repo.InboxCounts(ctx)
	if err != nil {
		return ReviewQueueInboxPage{}, NewReviewQueueInternal()
	}
	cal, err := c.repo.Calibration(ctx)
	if err != nil {
		return ReviewQueueInboxPage{}, NewReviewQueueInternal()
	}
	page := ReviewQueueInboxPage{
		Items: make([]ReviewQueueInboxItem, 0, len(rows)),
		Counts: ReviewQueueCounts{
			PendingDisputed: counts.PendingDisputed,
			PendingUnproven: counts.PendingUnproven,
			Pending:         counts.PendingTotal,
			Decided:         counts.Decided,
		},
		Calibration: ReviewQueueCalibration{
			Confirmed:      cal.Confirmed,
			Downgraded:     cal.Downgraded,
			Reinvestigated: cal.Reinvestigated,
			Ratio:          cal.ConfirmShare,
		},
	}
	for _, row := range rows {
		page.Items = append(page.Items, seedInboxItem(row))
	}
	page.Remaining = page.Counts.Pending - int64(req.Offset) - int64(len(page.Items))
	if page.Remaining < 0 {
		page.Remaining = 0
	}
	if focus, ok := c.focus(ctx, req.ItemID, page.Items); ok {
		page.Focus = &focus
	}
	return page, nil
}

// focus — ?item= (aj mimo stránky) alebo prvý riadok D4 poradia.
func (c *seedInboxControl) focus(ctx context.Context, itemID string, items []ReviewQueueInboxItem) (ReviewQueueInboxItem, bool) {
	if id := strings.TrimSpace(itemID); id != "" {
		if uid, ok := seedInboxUUID(id); ok {
			if row, err := c.repo.GetInboxRow(ctx, uid); err == nil {
				return seedInboxItem(row), true
			}
		}
	}
	if len(items) == 0 {
		return ReviewQueueInboxItem{}, false
	}
	return items[0], true
}

// seedInboxItem — store riadok → api riadok (mechanická kópia adaptéra).
func seedInboxItem(row store.ReviewQueueInboxRow) ReviewQueueInboxItem {
	item := ReviewQueueItem{
		ID:                       row.ID.String(),
		InvestigationID:          row.InvestigationID.String(),
		Kind:                     row.Kind,
		Statement:                row.Statement,
		ContradictingEvidenceIDs: row.ContradictingEvidenceIDs,
		Status:                   row.Status,
		Actor:                    row.Actor,
		Note:                     row.Note,
		CreatedAt:                row.CreatedAt,
	}
	if row.VerifierObjection.Valid {
		objection := row.VerifierObjection.String
		item.VerifierObjection = &objection
	}
	if len(row.Survivors) > 0 {
		item.Survivors = json.RawMessage(row.Survivors)
	}
	if row.Action.Valid {
		item.Action = row.Action.String
	}
	if row.ExpiresAt.Valid {
		expires := row.ExpiresAt.Time
		item.ExpiresAt = &expires
	}
	if row.ResolvedAt.Valid {
		resolved := row.ResolvedAt.Time
		item.ResolvedAt = &resolved
	}
	return ReviewQueueInboxItem{
		ReviewQueueItem:      item,
		Band:                 "P" + strconv.Itoa(int(row.Priority)),
		InvestigationState:   row.InvState,
		InvestigationVerdict: row.InvVerdict,
		AgentModel:           row.AgentModel,
		VerifierModel:        row.VerifierModel,
	}
}

// TestReviewQueueRendersAllPendingCount — hlavička inboxu musí zobrazovať
// pending == COUNT(*) z DB (D3: žiadny LIMIT sa nesmie dostať do počtu), fronta
// kreslí prvú stránku 25 riadkov v D4 poradí a „+ X ďalších" je pending −
// zobrazené. Karta cenného nálezu (?item=) má primár „Uzavrieť ako nález" a TTL
// „bez expirácie"; load-more fragment (HX + offset) vracia ďalšiu stránku s OOB
// pätičkou, nie plnú stránku.
func TestReviewQueueRendersAllPendingCount(t *testing.T) {
	pool := m7SeedPool(t)
	seedGUIM7(t, pool)
	repo := store.NewPgxReviewQueueRepository(pool)

	wantPending := m7SeedCount(t, pool, `SELECT count(*) FROM review_queue WHERE status = 'pending'`)
	if wantPending < 50 {
		t.Fatalf("seed pending = %d, LD4 žiada 55 (aspoň 50 pre scrollHeight AK)", wantPending)
	}
	counts := loadInboxSeedCounts(t, pool, wantPending)

	ctl := &seedInboxControl{fakeReviewQueueControl: &fakeReviewQueueControl{}, repo: repo}
	ctl.pending = wantPending
	s, tokens := guiCfgAdminServer(t, WithReviewQueueControl(ctl))
	editor := guiMint(t, tokens, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/review-queue", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /review-queue = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	assertInboxHeader(t, body, counts)
	shown := assertInboxFirstPage(t, body, wantPending)
	assertInboxD4Order(t, pool, body)
	assertUnprovenCard(t, s, editor, pool)
	assertInboxLoadMore(t, s, editor, wantPending, shown)
}

// inboxSeedCounts — pravé počty priamo z DB (test nesmie odvodzovať očakávanie
// z konštánt: seed sa môže rozrásť, hlavička musí sedieť s DB).
type inboxSeedCounts struct{ pending, disputed, unproven int64 }

// loadInboxSeedCounts — načíta inboxSeedCounts z DB (meno odlíšené od typu:
// Go nedovoľuje typ a funkciu s rovnakým menom v tom istom bloku balíka).
func loadInboxSeedCounts(t *testing.T, pool *pgxpool.Pool, pending int64) inboxSeedCounts {
	t.Helper()
	return inboxSeedCounts{
		pending: pending,
		disputed: m7SeedCount(t, pool,
			`SELECT count(*) FROM review_queue WHERE status = 'pending' AND kind = 'disputed_proven'`),
		unproven: m7SeedCount(t, pool,
			`SELECT count(*) FROM review_queue WHERE status = 'pending' AND kind = 'unproven_finding'`),
	}
}

// assertInboxHeader — hlavička nesie pravé počty (D3) vrátane „rozhodnutých".
func assertInboxHeader(t *testing.T, body string, c inboxSeedCounts) {
	t.Helper()
	pending := strconv.FormatInt(c.pending, 10)
	if !strings.Contains(body, `<span data-testid="review-pending-total">`+pending+`</span> pending`) {
		t.Errorf("hlavička neukazuje pending == db_count(%s)", pending)
	}
	if !strings.Contains(body, `data-testid="review-pending-disputed">⚠ disputed: `+strconv.FormatInt(c.disputed, 10)) {
		t.Errorf("hlavička nemá pravé počty disputed (%d)", c.disputed)
	}
	if !strings.Contains(body, `data-testid="review-pending-unproven">▲ findings: `+strconv.FormatInt(c.unproven, 10)) {
		t.Errorf("hlavička nemá pravé počty unproven (%d)", c.unproven)
	}
}

// assertInboxFirstPage — prvá stránka = min(page, pending) riadkov, „+ X ďalších"
// = pending − zobrazené a band tag namiesto zakázaného slova (D1).
func assertInboxFirstPage(t *testing.T, body string, pending int64) int {
	t.Helper()
	rows := strings.Count(body, `data-testid="review-queue-row"`)
	if int64(rows) != minInt64(int64(guiReviewQueuePageSize), pending) {
		t.Errorf("prvá stránka má %d riadkov, očakávame min(%d, %d)", rows, guiReviewQueuePageSize, pending)
	}
	more := "+ " + strconv.FormatInt(pending-int64(rows), 10) + " more"
	if !strings.Contains(body, more) {
		t.Errorf("pätička nemá %q (pending − zobrazené)", more)
	}
	if !strings.Contains(body, `data-testid="review-queue-row-band"`) || strings.Contains(body, "critical") {
		t.Error("riadok fronty nemá band tag alebo obsahuje zakázané slovo critical (D1)")
	}
	return rows
}

// assertInboxD4Order — poradie id v HTML musí presne zodpovedať D4 SQL dotazu
// (priorita ASC → expires_at ASC NULLS LAST → created_at ASC → id ASC). Poradie
// drží SQL, nie prehliadač; prvá karta (D4) nesie primár Downgrade.
func assertInboxD4Order(t *testing.T, pool *pgxpool.Pool, body string) {
	t.Helper()
	want := m7SeedIDs(t, pool, `
		SELECT rq.id::text FROM review_queue rq
		JOIN investigation i ON i.id = rq.investigation_id
		WHERE rq.status = 'pending'
		ORDER BY i.priority ASC, rq.expires_at ASC NULLS LAST, rq.created_at ASC, rq.id ASC
		LIMIT `+strconv.Itoa(guiReviewQueuePageSize))
	if got := rowIDsInOrder(body); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("poradie fronty nie je D4:\nhtml=%v\nsql =%v", got, want)
	}
	if !strings.Contains(body, `data-testid="review-action-downgrade-button"`) {
		t.Error("prvá karta (D4 = sporný PROVEN s najskorším TTL) nemá Downgrade")
	}
}

// assertUnprovenCard — karta cenného nálezu cez ?item=: primár „Uzavrieť ako
// nález", TTL „bez expirácie" (nikdy „0d 0h", AK #1) a 2-krokový hook pre app.js.
func assertUnprovenCard(t *testing.T, s *Server, editor string, pool *pgxpool.Pool) {
	t.Helper()
	unprovenID := m7SeedScalar(t, pool, `
		SELECT id::text FROM review_queue
		WHERE kind = 'unproven_finding' AND status = 'pending'
		ORDER BY id LIMIT 1`)
	if unprovenID == "" {
		t.Fatal("seed nemá pending unproven_finding (potrebný pre kartu cenného nálezu)")
	}
	card := guiReq(t, s, http.MethodGet, "/review-queue?item="+unprovenID, editor)
	cardBody := card.Body.String()
	for _, want := range []string{
		`data-testid="review-focus-card" data-id="` + unprovenID + `"`,
		"▲ VALUABLE FINDING",
		`data-testid="review-action-close-button"`, "review-primary",
		`data-testid="review-focus-ttl"`, "no expiry",
		`data-review-two-step="1"`, "CONFIRM AGAIN (2/2)",
	} {
		if !strings.Contains(cardBody, want) {
			t.Errorf("karta cenného nálezu: chýba %q", want)
		}
	}
	if strings.Contains(cardBody, "0d 0h") {
		t.Error(`karta cenného nálezu zobrazuje „0d 0h" (AK #1)`)
	}
}

// assertInboxLoadMore — HX + offset ⇒ fragment riadkov + OOB pätička (ďalší klik
// nesmie stratiť offset); počet riadkov druhej stránky = min(page, pending−page).
func assertInboxLoadMore(t *testing.T, s *Server, editor string, pending int64, shown int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		"/review-queue?offset="+strconv.Itoa(shown), nil)
	req.Host = "localhost"
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: editor})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("load-more = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	frag := rec.Body.String()
	if strings.Contains(frag, "<html") {
		t.Error("load-more fragment nesie plnú stránku (HX dualita porušená)")
	}
	if !strings.Contains(frag, `hx-swap-oob="true"`) {
		t.Error("load-more fragment nemá OOB pätičku (ďalší klik by stratil offset)")
	}
	want := minInt64(int64(guiReviewQueuePageSize), pending-int64(shown))
	if got := strings.Count(frag, `data-testid="review-queue-row"`); int64(got) != want {
		t.Errorf("druhá stránka má %d riadkov, očakávame %d", got, want)
	}
}

// m7SeedIDs — prvý stĺpec dotazu ako zoznam textov v poradí riadkov (D4 test).
func m7SeedIDs(t *testing.T, pool *pgxpool.Pool, sql string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m7SeedQueryTimeout)
	defer cancel()
	rows, err := pool.Query(ctx, sql)
	if err != nil {
		t.Fatalf("dotaz poradia zlyhal: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan poradia: %v", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterácia poradia: %v", err)
	}
	return out
}

// rowIDsInOrder — data-id hodnôt riadkov fronty v poradí, v akom ich HTML kreslí.
func rowIDsInOrder(body string) []string {
	const marker = `data-testid="review-queue-row" data-id="`
	var out []string
	rest := body
	for {
		i := strings.Index(rest, marker)
		if i < 0 {
			return out
		}
		rest = rest[i+len(marker):]
		j := strings.IndexByte(rest, '"')
		if j < 0 {
			return out
		}
		out = append(out, rest[:j])
		rest = rest[j:]
	}
}

// seedInboxUUID — textové id z ?item= → pgtype.UUID (test-only; neplatné id
// znamená „nenájdené", nie chybu stránky — rovnaká sémantika ako adaptér).
func seedInboxUUID(id string) (pgtype.UUID, bool) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return pgtype.UUID{}, false
	}
	return uid, uid.Valid
}

// minInt64 — malý helper pre očakávané počty stránok (test-only).
func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
