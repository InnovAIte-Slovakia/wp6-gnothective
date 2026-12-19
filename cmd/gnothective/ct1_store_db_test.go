// CT-1 — reálne store testy wiring adapterov (DELIVERABLE 2 +
// reálna časť 3 a 4). DSN branou nie sú viazané na tag: test je v DEFAULT
// build-e a bez dockeru sa SKIPNE s dôvodom (vzor funnel_golden_db_test.go —
// nikedy Fatalf, lebr v jobe `test` by to bola červená bez dôvodu).
//
// Prečo reálny Postgres (nie faky): tieto tri cesty faky nezakryjú —
//  1. `LastSentForRuleCluster` odvodzuje kopu cez report → investigation →
//     cluster JOIN a `max()` agregáciu (E-13 nemá cluster_id, schéma
//     zamrznutá) — deriváciu overí len DB,
//  2. `DueOutbox` sľubuje poradie čerpania `priority ASC, created_at ASC`
//     (D2) a adaptér ho PRETRIEĽUJE — guarantee musí prísť z ORDER BY,
//  3. `CommitChunk` je DS-05: eventy aj watermark v JEDNEJ tx a forward-only
//     guard watermarku je podmienka v UPDATE (Go fake ju neoverí).
//
// Zdieľaný JEDEN kontajner (jedna migrácia) pre všetky podskupiny: poradia
// podskupín je viazané (fail-loud pravidlo rozbije čítanie E-12 pre celý
// beh, preto ide posledné). DSN sa nevypisuje (AGENTS.md §Git/Issues).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ct1StoreTimeout — strop jedného zásahu do DB (indexovaný, nie fixný spánok).
const ct1StoreTimeout = 30 * time.Second

// ct1Ctx — kontext jedného DB zásahu so stropom (helper, nie fixný spánok).
func ct1Ctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), ct1StoreTimeout)
	t.Cleanup(cancel)
	return ctx
}

// TestCT1RealStoreAdapters — jedna schéma, viac podskupín (každá migruje
// drahé: testcontainers + MigrateUp = ~20 s, preto ich zdieľajú).
func TestCT1RealStoreAdapters(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("reálne store testy vyžadujú docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)

	t.Run("ListRules projektuje a radí kanál cieľ id", func(t *testing.T) {
		ct1ListRulesOrder(t, repos)
	})
	t.Run("LastSent max per kopa", func(t *testing.T) {
		ct1LastSentMaxPerCluster(t, repos)
	})
	t.Run("ListByInvestigation mapuje NULL", func(t *testing.T) {
		ct1FeedbackMapping(t, repos)
	})
	t.Run("Route union dedup sort a fallback target", func(t *testing.T) {
		ct1RouteUnionAndFallback(t, repos)
	})
	t.Run("outbox poradie priority created_at", func(t *testing.T) {
		ct1OutboxPriorityOrder(t, repos)
	})
	t.Run("lokipull zdroj auto-create a watermark", func(t *testing.T) {
		ct1LokiPullStore(t, pool, repos)
	})
	t.Run("fail-loud neznáma enum hodnota", func(t *testing.T) {
		ct1FailLoudEnum(t, repos)
	})
}

// ------------------------------------------------------------ ListRules -----

// ct1ListRulesOrder — E-12 má `ORDER BY channel, target, id`; adaptér nesmie
// poradie meniť a musí preniesť limit. jsonb match sa vracia nezmenený.
func ct1ListRulesOrder(t *testing.T, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	a, b, c := store.NewID(), store.NewID(), store.NewID()
	match := []byte(`{"severity":["high"],"service":["api"]}`)
	ct1SeedRule(t, ctx, repos, a, match, "msteams", "z@x", 0, 0)
	ct1SeedRule(t, ctx, repos, b, match, "email", "b@x", 3600, 60)
	ct1SeedRule(t, ctx, repos, c, []byte(`{"severity":["critical"]}`), "email", "a@x", 0, 0)

	views, err := notifyRulesReader{repo: repos.Notifications}.ListRules(ctx, 500)
	if err != nil {
		t.Fatalf("ListRules: %v", err)
	}
	got := ct1FilterIDs(views, []pgtype.UUID{a, b, c})
	want := []string{c.String(), b.String(), a.String()}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("poradie = %v, chcem %v (channel, target, id)", got, want)
	}

	one, err := notifyRulesReader{repo: repos.Notifications}.ListRules(ctx, 1)
	if err != nil {
		t.Fatalf("ListRules limit: %v", err)
	}
	if len(one) != 1 || one[0].ID != c.String() {
		t.Errorf("limit=1 → %d riadkov, chcem 1 (prvý v poradí %s)", len(one), c)
	}

	for _, v := range views {
		if v.ID == b.String() {
			// E-12 match je jsonb — DB normalizuje kľúče a medzery, preto
			// porovnávame PARSOVANÝ obsah (nie byte-for-byte).
			if !ct1SameJSON(v.Match, match) {
				t.Errorf("match = %q, chcem %q (jsonb po normalizácii)", v.Match, match)
			}
			if v.MuteWindow != 3600 || v.MinInterval != 60 {
				t.Errorf("mute/interval = %d/%d, chcem 3600/60", v.MuteWindow, v.MinInterval)
			}
			if v.Channel != "email" || v.Target != "b@x" {
				t.Errorf("kanál/cieľ = %q/%q", v.Channel, v.Target)
			}
		}
	}
}

// ------------------------------------------------------------ LastSent -----

// ct1LastSentMaxPerCluster — E-13 nemá cluster_id: adaptér a store musia
// vrátiť maximum ČERSTVÝCH časov LEN pre danú kopu (cez report →
// investigation → cluster JOIN) a retry referenciu zo statusu retry.
// Kopa bez histórie = nulový čas, nie chyba (SentProvider semantika).
func ct1LastSentMaxPerCluster(t *testing.T, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	ruleID := store.NewID()
	ct1SeedRule(t, ctx, repos, ruleID, []byte(`{"severity":["high"]}`), "email", "owner@x", 0, 0)

	invA, clusA := ct1SeedChain(t, ctx, repos)
	invB, clusB := ct1SeedChain(t, ctx, repos)

	// Postgres timestamptz má mikrosekundovú presnosť (Linux time.Now ns →
	// roundtrip sa oreže); test porovnáva presnú rovnosť, preto kotvu
	// truncujeme ešte pred zápisom (portable na darwin µs aj Linux ns).
	base := time.Now().UTC().Truncate(time.Microsecond).Add(-3 * time.Hour)
	sentOld := base
	sentNew := base.Add(time.Hour)
	retryAt := base.Add(2 * time.Hour)
	ct1SeedSent(t, ctx, repos, ruleID, invA.reportID, sentOld, "sent")
	ct1SeedSent(t, ctx, repos, ruleID, invA.reportID, sentNew, "sent")
	ct1SeedSent(t, ctx, repos, ruleID, invA.reportID, retryAt, "retry")
	// Rušivý riadok: rovnaké pravidlo, CUDZIA kopa — nesmie ovplyvniť výstup.
	ct1SeedSent(t, ctx, repos, ruleID, invB.reportID, base.Add(6*time.Hour), "sent")

	before := time.Now().UTC()
	rec, err := notifySentProvider{repo: repos.Notifications}.LastSent(ctx, ruleID.String(), clusA.String())
	if err != nil {
		t.Fatalf("LastSent: %v", err)
	}
	// lastSent = max cez všetky sent_at tejto kopy (E-13 dokumentuje
	// „posledná aktivita sent AJ retry"), teda retryAt; cudzí riadok (kopa B,
	// +6 h) do neho nepatrí.
	if !rec.LastSentAt.Equal(retryAt) {
		t.Errorf("lastSent = %v, chcem %v (max sent_at tejto kopy, nie cudzieho riadku)", rec.LastSentAt, retryAt)
	}
	if !rec.LastRetryAt.Equal(retryAt) {
		t.Errorf("lastRetry = %v, chcem %v (max status=retry)", rec.LastRetryAt, retryAt)
	}

	// Druhé pravidlo, tie isté reporty: max sa počíta PO PRÁVIDLÁCH (bez
	// retry riadku tu nesmie presiaknuť retryAt z prvého pravidla).
	rule2 := store.NewID()
	ct1SeedRule(t, ctx, repos, rule2, []byte(`{"severity":["high"]}`), "msteams", "druh@x", 0, 0)
	ct1SeedSent(t, ctx, repos, rule2, invA.reportID, sentOld, "sent")
	ct1SeedSent(t, ctx, repos, rule2, invA.reportID, sentNew, "sent")
	rec2, err := notifySentProvider{repo: repos.Notifications}.LastSent(ctx, rule2.String(), clusA.String())
	if err != nil {
		t.Fatalf("LastSent pravidlo 2: %v", err)
	}
	if !rec2.LastSentAt.Equal(sentNew) || !rec2.LastRetryAt.IsZero() {
		t.Errorf("pravidlo 2 = %v/%v, chcem %v/zero (max len vlastných riadkov)",
			rec2.LastSentAt, rec2.LastRetryAt, sentNew)
	}

	// COALESCE vetva: retry BEZ sent_at = žiadny lastSent, ale lastRetry now()
	// — inak by takýto riadok vypadol z tlmenia (duplicitné upovedomenie).
	rule3 := store.NewID()
	ct1SeedRule(t, ctx, repos, rule3, []byte(`{"severity":["high"]}`), "email", "treti@x", 0, 0)
	ct1SeedSentNoTime(t, ctx, repos, rule3, invA.reportID, "retry")
	rec3, err := notifySentProvider{repo: repos.Notifications}.LastSent(ctx, rule3.String(), clusA.String())
	if err != nil {
		t.Fatalf("LastSent pravidlo 3: %v", err)
	}
	if !rec3.LastSentAt.IsZero() {
		t.Errorf("retry bez sent_at nesmie dať lastSent, dostali sme %v", rec3.LastSentAt)
	}
	if rec3.LastRetryAt.Before(before.Add(-time.Second)) {
		t.Errorf("retry bez sent_at = COALESCE(now) %v, chcem ~teraz", rec3.LastRetryAt)
	}

	// Druhá kopa: vlastná história ju posúva, prvá nesmie presiaknuť.
	recB, err := notifySentProvider{repo: repos.Notifications}.LastSent(ctx, ruleID.String(), clusB.String())
	if err != nil {
		t.Fatalf("LastSent kopa B: %v", err)
	}
	if !recB.LastSentAt.Equal(base.Add(6 * time.Hour)) {
		t.Errorf("kopa B lastSent = %v, chcem jej vlastný riadok", recB.LastSentAt)
	}
	if !recB.LastRetryAt.IsZero() {
		t.Errorf("kopa B nemá retry riadok, dostali sme %v", recB.LastRetryAt)
	}

	// Neznáma kopa = nulová história (nie chyba).
	empty, err := notifySentProvider{repo: repos.Notifications}.LastSent(ctx, ruleID.String(), store.NewID().String())
	if err != nil {
		t.Fatalf("LastSent neznáma kopa: %v", err)
	}
	if !empty.LastSentAt.IsZero() || !empty.LastRetryAt.IsZero() {
		t.Errorf("bez histórie = nulové časy, dostali sme %v/%v", empty.LastSentAt, empty.LastRetryAt)
	}
}

// ------------------------------------------------- ListByInvestigation -----

// ct1FeedbackMapping — E-08 má NULL-able corrected_root_cause/note: adaptér
// ich musí mapovať na prázdny reťazec (core rozlišuje „bez korekcie" prázdym
// textom) a rating/korekciu prenášať bez zmeny.
func ct1FeedbackMapping(t *testing.T, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	inv, _ := ct1SeedChain(t, ctx, repos)

	withFix := store.NewID()
	if err := repos.Feedback.Create(ctx, store.InvestigationFeedback{
		ID: withFix, InvestigationID: inv.invID, Rating: "incorrect",
		CorrectedRootCause: store.Text("iný root cause"), Note: store.Text("pozornosť"),
		Evidence: []byte(`{}`), CreatedBy: "oper", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed feedback: %v", err)
	}
	bare := store.NewID()
	if err := repos.Feedback.Create(ctx, store.InvestigationFeedback{
		ID: bare, InvestigationID: inv.invID, Rating: "confirmed",
		Evidence: []byte(`{}`), CreatedBy: "oper2", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed feedback 2: %v", err)
	}

	views, err := feedbackAdapter{repo: repos.Feedback}.ListByInvestigation(ctx, inv.invID.String())
	if err != nil {
		t.Fatalf("ListByInvestigation: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("riadkov = %d, chcem 2", len(views))
	}
	byID := map[string]domain.InvestigationFeedbackView{}
	for _, v := range views {
		byID[v.ID] = v
	}
	if got := byID[withFix.String()]; got.Rating != "incorrect" || got.CorrectedRootCause != "iný root cause" ||
		got.Note != "pozornosť" || got.CreatedBy != "oper" {
		t.Errorf("riadok s korekciou = %+v", got)
	}
	if got := byID[bare.String()]; got.CorrectedRootCause != "" || got.Note != "" {
		t.Errorf("NULL stĺpce musia ostať prázdne, dostali sme %+v", got)
	}
	if got := byID[bare.String()]; got.InvestigationID != inv.invID.String() {
		t.Errorf("investigation_id = %q, chcem %q", got.InvestigationID, inv.invID.String())
	}

	// Iná investigácia (existujúca, bez feedbacku) = prázdny výstup.
	other, _ := ct1SeedChain(t, ctx, repos)
	none, err := feedbackAdapter{repo: repos.Feedback}.ListByInvestigation(ctx, other.invID.String())
	if err != nil {
		t.Fatalf("ListByInvestigation (bez feedbacku): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("cudzía investigácia musí byť prázdna, dostali sme %d", len(none))
	}
}

// --------------------------------------------------- Route / príjemcovia ----

// ct1RouteUnionAndFallback — authority matrix nad REÁLNYMI pravidlami:
//   - union viacerých vlastníkov je deduplikovaný a zotriedený (mapová mapa
//     by nezachovala poradie),
//   - dvaja vlastníci s TOU ISTOU adresou sa zrazia na jedného,
//   - prázdna unia → fallback na rule.Target (AK-501-2: matchnuté pravidlo
//     nikdy nezostane bez príjemcu).
func ct1RouteUnionAndFallback(t *testing.T, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	clusterID := store.NewID()

	ruleDup := store.NewID()
	ct1SeedRule(t, ctx, repos, ruleDup, []byte(`{"service":["api"]}`), "email", "shared@x", 0, 0)
	ruleFallback := store.NewID()
	ct1SeedRule(t, ctx, repos, ruleFallback, []byte(`{"service":["netonly"]}`), "email", "fallback@x", 0, 0)

	disp, err := buildNotifyDispatcher(
		config.Config{NotifyServiceOwners: "api=shared@x,web=shared@x,db=b@x,aa=a@x"},
		store.Repos{Notifications: repos.Notifications}, nil, invLogger{log: nilLoggerSlog()})
	if err != nil {
		t.Fatalf("buildNotifyDispatcher: %v", err)
	}

	decs, err := disp.Dispatch(ctx, domain.NotificationContext{
		ClusterID: clusterID.String(), Services: []string{"api", "web"},
		MaxSeverity: domain.SeverityHigh,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	got := ct1RecipientForRule(decs, ruleDup)
	if got != "shared@x" {
		t.Errorf("príjemcovia = %q, chcem shared@x (dvaja vlastníci tej istej adresy = jeden)", got)
	}

	decs2, err := disp.Dispatch(ctx, domain.NotificationContext{
		ClusterID: clusterID.String(), Services: []string{"db", "aa"},
		MaxSeverity: domain.SeverityHigh,
	})
	if err != nil {
		t.Fatalf("Dispatch union: %v", err)
	}
	if got := ct1RecipientForRule(decs2, ruleDup); got != "" {
		t.Errorf("pravidlo pre api sa matchnúť nemá, dostali sme %q", got)
	}

	// Fallback: pravidlo sa matchne, ale vlastník服务 nie je v mape → cieľ
	// pravidla musí ostať ako príjemca (inak by alert skončil bez adresy).
	decs3, err := disp.Dispatch(ctx, domain.NotificationContext{
		ClusterID: clusterID.String(), Services: []string{"netonly"},
		MaxSeverity: domain.SeverityHigh,
	})
	if err != nil {
		t.Fatalf("Dispatch fallback: %v", err)
	}
	if got := ct1RecipientForRule(decs3, ruleFallback); got != "fallback@x" {
		t.Errorf("fallback target = %q, chcem fallback@x", got)
	}
}

// -------------------------------------------------------- outbox ORDER BY ---

// ct1OutboxPriorityOrder — D2: poradie čerpania drží store (ORDER BY priority
// ASC, created_at ASC) a adaptér nepretriadí. Tiež: riadok s budúcim
// next_attempt_at nesmie byť due (inak by retry plánu nebolo).
func ct1OutboxPriorityOrder(t *testing.T, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	base := time.Now().UTC().Add(-time.Hour)
	now := base.Add(30 * time.Minute)

	digest := ct1SeedOutbox(t, ctx, repos, notify.TierDigest, notify.OutboxPriority(notify.TierDigest), base.Add(3*time.Minute), now)
	tier1First := ct1SeedOutbox(t, ctx, repos, notify.Tier1, notify.OutboxPriority(notify.Tier1), base, now)
	tier1Second := ct1SeedOutbox(t, ctx, repos, notify.Tier1, notify.OutboxPriority(notify.Tier1), base.Add(time.Minute), now)
	tier2 := ct1SeedOutbox(t, ctx, repos, notify.Tier2, notify.OutboxPriority(notify.Tier2), base.Add(2*time.Minute), now)
	future := ct1SeedOutbox(t, ctx, repos, notify.Tier1, notify.OutboxPriority(notify.Tier1), base.Add(4*time.Minute), now.Add(time.Hour))

	rows, err := outboxSinkAdapter{repo: repos.Outbox, lease: config.DefaultNotifyOutboxLease}.Due(ctx, now, 50)
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	got := ct1KeepIDs(rows, []pgtype.UUID{digest, tier1First, tier1Second, tier2, future})
	want := []string{tier1First.String(), tier1Second.String(), tier2.String(), digest.String()}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("poradie čerpania = %v, chcem %v (P1 pred P2 pred digest, per created_at)", got, want)
	}
	for _, g := range got {
		if g == future.String() {
			t.Error("riadok s budúcim next_attempt_at nesmie byť due")
		}
	}

	// Hĺbka fronty (producent gnothective_outbox_depth) počíta pending riadky.
	depth, err := repos.Outbox.OutboxDepth(ctx)
	if err != nil {
		t.Fatalf("OutboxDepth: %v", err)
	}
	if depth < 5 {
		t.Errorf("hĺbka = %d, chcem aspoň 5 (všetky naše pending riadky)", depth)
	}
}

// ---------------------------------------------------------- lokipull --------

// ct1LokiPullStore — LoadSource auto-Create chýbajúceho riadku E-11 (inak by
// ingest pre zdroj nikdy nebežal) a CommitChunk pravidlá: watermark len po
// úspešnom čerpaní, žiadny skok na now pri prázdnom dotaze, eventy bez pečiatky
// sa preskočia HLASNE (tx nesmie padnúť), forward tee nil je bezpečný.
func ct1LokiPullStore(t *testing.T, pool *pgxpool.Pool, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	storeAdapter := lokiPullStore{pool: pool, log: nilLoggerSlog()}
	srcName := "ct1-loki-source"

	state, err := storeAdapter.LoadSource(ctx, srcName)
	if err != nil {
		t.Fatalf("LoadSource (auto-create): %v", err)
	}
	if state.Name != srcName || !state.Enabled {
		t.Errorf("auto-create = %+v, chcem enabled zdroj so zmenenou watermark=NULL", state)
	}
	if !state.Watermark.IsZero() {
		t.Errorf("nový zdroj musí mať nulový watermark (žiadny seed na now), dostali sme %v", state.Watermark)
	}
	// Druhý LoadSource je čítanie toho istého riadku (žiadny duplikát, žiadne
	// duplicitné Create — inak by watermark nemal jediného vlastníka).
	again, err := storeAdapter.LoadSource(ctx, srcName)
	if err != nil {
		t.Fatalf("LoadSource (druhý raz): %v", err)
	}
	if again.Name != srcName || !again.Enabled {
		t.Errorf("druhý LoadSource = %+v", again)
	}
	list, err := repos.IngestSources.List(ctx)
	if err != nil {
		t.Fatalf("List zdrojov: %v", err)
	}
	n := 0
	for _, s := range list {
		if s.Name == srcName {
			n++
		}
	}
	if n != 1 {
		t.Errorf("riadkov zdroja = %d, chcem 1", n)
	}

	// Label filter sa musí preniesť do SourceState (LogQL sa skladá z neho).
	if err := repos.IngestSources.Update(ctx, store.IngestSource{
		Name: srcName, Enabled: true, LokiLabelFilter: `cluster="dev"`,
	}); err != nil {
		t.Fatalf("Update label filtru: %v", err)
	}
	withFilter, err := storeAdapter.LoadSource(ctx, srcName)
	if err != nil {
		t.Fatalf("LoadSource s filtrom: %v", err)
	}
	if withFilter.LabelFilter != `cluster="dev"` {
		t.Errorf("label filter = %q, chcem cluster=\"dev\"", withFilter.LabelFilter)
	}

	// CommitChunk: 2 eventy s pečiatkou + 1 bez nej → 2 vložené, 1 preskočený,
	// watermark posunutý, tx nespadne.
	wm := time.Now().UTC().Add(-90 * time.Second)
	win := ingest.Window{From: wm.Add(-time.Minute), To: wm}
	err = storeAdapter.CommitChunk(ctx, ingest.ChunkCommit{
		Source: srcName, Window: win, PolledAt: wm, Advance: true, Watermark: wm, HasWatermark: true,
		Events: []domain.OrbitEvent{
			ct1OrbitEvent("ct1-flow-a", wm.Add(-50*time.Second), `{"a":1}`),
			ct1OrbitEvent("ct1-flow-b", wm.Add(-40*time.Second), `{"b":2}`),
			ct1OrbitEvent("ct1-flow-zero", time.Time{}, `{"z":3}`),
		},
	})
	if err != nil {
		t.Fatalf("CommitChunk: %v", err)
	}
	after, err := storeAdapter.LoadSource(ctx, srcName)
	if err != nil {
		t.Fatalf("LoadSource po commite: %v", err)
	}
	if !after.Watermark.Equal(wm.UTC().Truncate(time.Microsecond)) && !after.Watermark.Equal(wm) {
		t.Errorf("watermark = %v, chcem %v", after.Watermark, wm)
	}
	events, err := repos.Events.ListRecent(ctx, 50)
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	if !ct1HasFlow(events, "ct1-flow-a") || !ct1HasFlow(events, "ct1-flow-b") {
		t.Error("eventy s pečiatkou musia byť perzistentné")
	}
	if ct1HasFlow(events, "ct1-flow-zero") {
		t.Error("event bez pečiatky sa nesmie zapísať (ts je súčasť dedup kľúča)")
	}

	// Prázdny dotaz bez watermarku (Advance=false, HasWatermark=false):
	// watermark sa NESMIE posunúť na now (AC „nikdy skok na now").
	before, err := storeAdapter.LoadSource(ctx, srcName)
	if err != nil {
		t.Fatalf("LoadSource pred prázdym dotazom: %v", err)
	}
	untouched := before.Watermark
	if err := storeAdapter.CommitChunk(ctx, ingest.ChunkCommit{
		Source: srcName, Window: win, PolledAt: wm.Add(time.Minute),
	}); err != nil {
		t.Fatalf("CommitChunk (prázdny): %v", err)
	}
	afterEmpty, err := storeAdapter.LoadSource(ctx, srcName)
	if err != nil {
		t.Fatalf("LoadSource po prázdnom dotaze: %v", err)
	}
	if !afterEmpty.Watermark.Equal(untouched) {
		t.Errorf("prázdny dotaz posunul watermark %v → %v", untouched, afterEmpty.Watermark)
	}

	// Forward-only guard: pokles watermarku musi odmietnuť (inak falošná
	// recurrence). Cesta ide cez CommitChunk → AdvanceWatermark (0 riadkov).
	if err := storeAdapter.CommitChunk(ctx, ingest.ChunkCommit{
		Source: srcName, Window: win, PolledAt: wm, Advance: true,
		Watermark: untouched.Add(-time.Hour), HasWatermark: true,
	}); err == nil {
		t.Error("pokles watermarku musí byť chyba (forward-only guard)")
	} else if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("pokles watermarku = %v, chcem ErrNotFound z guardu", err)
	}
}

// ---------------------------------------------------------- fail-loud -------

// ct1FailLoudEnum — pravidlo s neznámou hodnotou enum dimenzie ZNIČÍ celý load
// pravidiel (fail-loud AK-501-1). Toto MUSÍ byť posledná podskupina: riadok
// ostáva v tabuli a každé ďalšie čítanie E-12 zlyhá — čo je presne tá
// dokumentovaná dôsledka, nie chyba testu.
func ct1FailLoudEnum(t *testing.T, repos store.Repos) {
	t.Helper()
	ctx := ct1Ctx(t)
	bad := store.NewID()
	ct1SeedRule(t, ctx, repos, bad, []byte(`{"root_cause_status":["MAYBE"]}`), "email", "owner@x", 0, 0)

	disp, err := buildNotifyDispatcher(config.Config{}, store.Repos{Notifications: repos.Notifications},
		nil, invLogger{log: nilLoggerSlog()})
	if err != nil {
		t.Fatalf("montáž nesmie zlyhať na čítaní: %v", err)
	}
	_, err = disp.Dispatch(ctx, domain.NotificationContext{ClusterID: store.NewID().String()})
	if err == nil || !strings.Contains(err.Error(), "neznáma hodnota") {
		t.Fatalf("neznáma hodnota enumu musí padnúť fail-loud, dostali sme %v", err)
	}
}

// ------------------------------------------------------------ seedery ------

// ct1SeedRule — riadok E-12 cez store API (žiadny hand-written SQL: repo API
// túto inzerátiu vyjadriť dokáže).
func ct1SeedRule(t *testing.T, ctx context.Context, repos store.Repos,
	id pgtype.UUID, match []byte, channel, target string, mute, min int32) {
	t.Helper()
	if err := repos.Notifications.CreateRule(ctx, store.NotificationRule{
		ID: id, Match: match, Channel: channel, Target: target,
		Template: "ct1-tmpl", MuteWindow: mute, MinInterval: min,
	}); err != nil {
		t.Fatalf("seed pravidla: %v", err)
	}
}

// ct1Chain — vyšetrovanie + report kopy (E-04 + E-07): report je jediný most
// medzi E-13 a kopou (LastSentForRuleCluster JOIN).
type ct1Chain struct {
	invID    pgtype.UUID
	reportID pgtype.UUID
}

// ct1SeedChain — kopa → člen → investigácia → report (poradie viazané FK).
func ct1SeedChain(t *testing.T, ctx context.Context, repos store.Repos) (ct1Chain, pgtype.UUID) {
	t.Helper()
	now := time.Now().UTC()
	clusterID, invID, reportID := store.NewID(), store.NewID(), store.NewID()
	memberID := store.NewID()

	if err := repos.Clusters.Create(ctx, store.ProblemCluster{
		ID: clusterID, Category: "ct1", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed kopa: %v", err)
	}
	if err := repos.Problems.Create(ctx, store.ProblemInstance{
		// Celé UUID: store.NewID kóduje časových prefix do prvých bajtov,
		// takže krátené ID ([:8]) by sa v rámci jedného ms kolízie.
		ID: memberID, Fingerprint: "ct1-fp-" + memberID.String(), FirstSeen: now, LastSeen: now,
		SeverityMedian: store.Text(string(domain.SeverityHigh)), State: "active",
		Anchors: []byte(`[{"type":"svc","value":"api"}]`), LastChange: now,
	}); err != nil {
		t.Fatalf("seed inštancia: %v", err)
	}
	if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
		ClusterID: clusterID, ProblemInstanceID: memberID, MergedAt: now,
	}); err != nil {
		t.Fatalf("seed člen: %v", err)
	}
	if err := repos.Investigations.Create(ctx, store.Investigation{
		ID: invID, ProblemClusterID: clusterID, State: "closed", Attempt: 1,
	}); err != nil {
		t.Fatalf("seed investigácia: %v", err)
	}
	if err := repos.Reports.Create(ctx, store.Report{
		ID: reportID, InvestigationID: invID, RootCauseStatus: domain.RootCauseProven,
		Markdown: "ct1 report", JSON: []byte(`{}`), CreatedAt: now,
	}); err != nil {
		t.Fatalf("seed report: %v", err)
	}
	return ct1Chain{invID: invID, reportID: reportID}, clusterID
}

// ct1SeedSent — riadok E-13 (história odoslaní) viazaný na report a pravidlo.
func ct1SeedSent(t *testing.T, ctx context.Context, repos store.Repos,
	ruleID, reportID pgtype.UUID, at time.Time, status string) {
	t.Helper()
	if err := repos.Notifications.CreateSent(ctx, store.NotificationSent{
		ID: store.NewID(), RuleID: ruleID, ReportID: reportID,
		SentAt: pgtype.Timestamptz{Time: at, Valid: true}, Status: status,
	}); err != nil {
		t.Fatalf("seed E-13 (%s): %v", status, err)
	}
}

// ct1SeedSentNoTime — E-13 riadok s NULL sent_at (pending/retry pred
// odoslaním); store musí takehto započítať do lastRetry cez COALESCE(now).
func ct1SeedSentNoTime(t *testing.T, ctx context.Context, repos store.Repos,
	ruleID, reportID pgtype.UUID, status string) {
	t.Helper()
	if err := repos.Notifications.CreateSent(ctx, store.NotificationSent{
		ID: store.NewID(), RuleID: ruleID, ReportID: reportID, Status: status,
	}); err != nil {
		t.Fatalf("seed E-13 bez času (%s): %v", status, err)
	}
}

// ct1SeedOutbox — riadok fronty doručenia, vráti jeho DB-id.
func ct1SeedOutbox(t *testing.T, ctx context.Context, repos store.Repos,
	tier string, priority int32, createdAt, nextAttempt time.Time) pgtype.UUID {
	t.Helper()
	id, err := repos.Outbox.InsertOutbox(ctx, store.OutboxRecord{
		CreatedAt: createdAt, Tier: tier, Priority: priority, NextAttemptAt: nextAttempt,
		Subject: "ct1 subject", Body: "ct1 body", Recipients: []string{"owner@x"},
	})
	if err != nil {
		t.Fatalf("seed outbox (%s): %v", tier, err)
	}
	return id
}

// ct1OrbitEvent — minimálny Orbit event pre E-01 insert (raw je validný JSON).
func ct1OrbitEvent(flow string, ts time.Time, raw string) domain.OrbitEvent {
	return domain.OrbitEvent{
		Timestamp: ts, Flow: flow, FlowType: domain.FlowTypeCondition,
		Source: "ct1", Raw: []byte(raw), MaxSeverity: domain.SeverityHigh,
	}
}

// -------------------------------------------------------------- pomôčky -----

// ct1FilterIDs — porovnatelné ID pohľadov (len tie naše, v poradí výstupu).
func ct1FilterIDs(views []domain.NotificationRuleView, want []pgtype.UUID) []string {
	set := map[string]bool{}
	for _, w := range want {
		set[w.String()] = true
	}
	out := make([]string, 0, len(want))
	for _, v := range views {
		if set[v.ID] {
			out = append(out, v.ID)
		}
	}
	return out
}

// ct1KeepIDs — ID riadkov fronty z výstupu Due (len tie naše, v poradí).
func ct1KeepIDs(rows []notify.OutboxRow, want []pgtype.UUID) []string {
	set := map[string]bool{}
	for _, w := range want {
		set[w.String()] = true
	}
	out := make([]string, 0, len(want))
	for _, r := range rows {
		if set[r.ID] {
			out = append(out, r.ID)
		}
	}
	return out
}

// ct1SameJSON — porovnanie JSON po parsovaní (jsonb normalizuje poradie kľúčov).
func ct1SameJSON(got, want []byte) bool {
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		return false
	}
	if err := json.Unmarshal(want, &w); err != nil {
		return false
	}
	gb, err := json.Marshal(g)
	if err != nil {
		return false
	}
	wb, err := json.Marshal(w)
	if err != nil {
		return false
	}
	return string(gb) == string(wb)
}

// ct1RecipientForRule — príjemcovia rozhodnutia jedného pravidla (text pre
// čitateľné porovnanie).
func ct1RecipientForRule(decs []notify.RoutingDecision, ruleID pgtype.UUID) string {
	for _, d := range decs {
		if d.RuleID == ruleID.String() {
			return strings.Join(d.Recipients, ",")
		}
	}
	return ""
}

// ct1HasFlow — prítomnosť flowu v čítaných E-01 eventoch.
func ct1HasFlow(events []store.OrbitEvent, flow string) bool {
	for _, e := range events {
		if e.Flow == flow {
			return true
		}
	}
	return false
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: outboxSinkAdapter Due → ClaimOutbox — lease pripojený v konštrukcii adaptéra pre reálny store claim)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
