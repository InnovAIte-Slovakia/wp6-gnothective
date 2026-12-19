package main

// feedback_e2e_test.go — AC4 e2e (requirement): overenie že OBE HTTP vstupné
// body feedbacku (API POST /api/v1/investigations/{id}/feedback + GUI
// POST /investigations/{id}/feedback) dosiahnu REÁLNY adaptér
// (newInvestigationFeedbackStoreAdapter) nad REÁLNYM store a zapíšu OBE trváce
// pamäte (known_pattern kandidát pri confirmed, correction_memory pri incorrect).
//
// Prečo reálny Postgres + reálny server (nie faky): feedbackadapter_test.go (S3+S4)
// overuje linkage logiku nad fakovacími repository — meria ROZHODOVACIU logiku
// adaptéra, nie jeho priechod cez HTTP handler + pgx store. AC4 vyžaduje dokázať
// end-to-end reťazec HTTP route → handler → api.InvestigationFeedbackStore seam →
// adapter.Record → pgx zápis do known_pattern/correction_memory. Fikcia by tento
// reťazec (najmä pgx INSERT + JSONB default '{}') neoverila — rovnaký dôvod ako
// ct1_store_db_test.go a funnel_golden_db_test.go (Docker-gated reálne store testy).
//
// ZVOLENÁ POSSIBLITA (z implementation_plan.md S6): (a) e2e v cmd balíku nad
// zdieľaným testcontainer poolom (startGoldenSchema). Dôvod: adaptér linkage žije
// v cmd (feedbackadapter.go), api ho NEmôže importovať (import cycle: cmd → api;
// §4.5 — api nikdy neimportuje store). Jediné miesto kde sa stretnú reálny
// adapter + reálny api.Server + reálny store je kompozičný koreň v cmd.
//
// GUI plný autentifikovaný round-trip z cmd NIE je možný: GUI feedback handler
// (handleGUIInvestigationFeedback) vyžaduje editor sedenie, ktoré sa mintuje cez
// api-privátne typy (identity, session — internal/api/session.go/auth.go, Mint
// prijíma *identity). Tieto typy nie sú z cmd prístupné. GUI „handler → seam →
// Record" reťazec preto dokazuje api-balík sám (gui_feedback_gui_test.go, S4/5:
// GUI handler dostane ID+subject+rating do s.feedback.Record). Tento cmd e2e dokazuje
// druhú polovicu reťazca: že GUI route je namontovaná práve keď je feedback seam
// nasadený (routesGUI gating na s.feedback != nil) — teda GUI vstupné dvere vedú
// do TOHO ISTÉHO adaptéra ako API vstupné dvere. Spolu (API round-trip overí
// adapter.Record→obe zápisy + GUI handler test overí GUI→Record + tento test overí
// GUI route→ten istý seam) uzavierajú AC4 pre obe vstupné cesty.
//
// Docker nie je tvrdá závislosť: bez daemona sa test SKIPNE s dôvodom (kultúra
// internal/store/main_test.go). DSN sa nikde nevypisuje (AGENTS.md).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// feedbackE2EQueryTimeout — strop jedného DB zásahu / HTTP volania testu.
const feedbackE2EQueryTimeout = 30 * time.Second

// feedbackE2ECtx — kontext s stropom pre jeden DB zásah (helper, nie fixný spánok).
func feedbackE2ECtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), feedbackE2EQueryTimeout)
	t.Cleanup(cancel)
	return ctx
}

// startFeedbackE2EServer — reálny api.Server nad migrovaným store: čítací seam
// investigácií (feedback terminál-check) + feedback seam = reálny adaptér + GUI
// web-stack (aby sa zaregistrovala GUI feedback route). readAPIOptions vracia
// chybu len keď store neniesol S1 read rozhrania — v produkcií nemožné
// (compile-time assert), preto tu fatálne zlyháme (úprimné, nie tichý green).
func startFeedbackE2EServer(t *testing.T, repos store.Repos) *api.Server {
	t.Helper()
	opts, err := readAPIOptions(repos, nil, 0)
	if err != nil {
		t.Fatalf("readAPIOptions montáž: %v", err)
	}
	// GUI stack: aby routesGUI zaregistrovala HTML feedback route (gateované na
	// prítomnosť feedback seamu). Issuer populovaný ⇒ WithWebGUI namontované
	// (guiServerOptions nil-seam parita, gui_test.go).
	guiIssuer := "https://kc.ashlin/realms/ashlin"
	opts = append(opts, guiServerOptions(config.Config{OIDCIssuer: guiIssuer}, guiTestJWKS(guiIssuer))...)
	return api.NewServer(domain.Config{Version: "test"}, opts...)
}

// seedFeedbackChain — kopa (category) → člen (fingerprint) → investigácia
// (state=reported, terminál pre API handler) → report (RootCauseStatus=PROVEN).
// Poradie viazané FK (rovnaký dôvod ako ct1SeedChain). Vracia ID investigácie +
// fingerprint člena (na priame aserty známych vzorov).
func seedFeedbackChain(t *testing.T, ctx context.Context, repos store.Repos, category string) (pgtype.UUID, string) {
	t.Helper()
	now := time.Now().UTC()
	clusterID, invID, reportID := store.NewID(), store.NewID(), store.NewID()
	memberID := store.NewID()
	if err := repos.Clusters.Create(ctx, store.ProblemCluster{
		ID: clusterID, Category: category, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed kopa: %v", err)
	}
	fp := "feedback-e2e-fp-" + memberID.String()
	if err := repos.Problems.Create(ctx, store.ProblemInstance{
		ID: memberID, Fingerprint: fp, FirstSeen: now, LastSeen: now,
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
		ID: invID, ProblemClusterID: clusterID, State: "reported", Attempt: 1,
	}); err != nil {
		t.Fatalf("seed investigácia: %v", err)
	}
	if err := repos.Reports.Create(ctx, store.Report{
		ID: reportID, InvestigationID: invID, RootCauseStatus: domain.RootCauseProven,
		Markdown: "root cause found", JSON: []byte(`{}`), CreatedAt: now,
	}); err != nil {
		t.Fatalf("seed report: %v", err)
	}
	return invID, fp
}

// feedbackE2EPostAPI — POST JSON feedback cez API route (anonymous subject,
// žiadna auth — API feedback route nie je gateovaná authenticatorom).
func feedbackE2EPostAPI(t *testing.T, srv *api.Server, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/investigations/"+id+"/feedback", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// feedbackE2EPostGUI — POST form feedback cez GUI route (bez session cookie =
// unauthenticated ⇒ 302 /login; to je očakávané, route-gating overenie).
func feedbackE2EPostGUI(t *testing.T, srv *api.Server, id, form string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/investigations/"+id+"/feedback", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// countKnownPatterns — kandidáty v DB (source=human_confirmed, activated=false).
func feedbackE2EKnownPatterns(t *testing.T, ctx context.Context, repos store.Repos) []store.KnownPattern {
	t.Helper()
	all, err := repos.KnownPatterns.List(ctx, false, 500)
	if err != nil {
		t.Fatalf("KnownPatterns.List: %v", err)
	}
	out := []store.KnownPattern{}
	for _, p := range all {
		if p.Source == "human_confirmed" && !p.Activated {
			out = append(out, p)
		}
	}
	return out
}

// countCorrections — correction_memory riadky viazané na investigáciu.
func feedbackE2ECorrections(t *testing.T, ctx context.Context, repos store.Repos, invID pgtype.UUID) []store.CorrectionMemory {
	t.Helper()
	rows, err := repos.CorrectionMemory.ListByInvestigation(ctx, invID)
	if err != nil {
		t.Fatalf("CorrectionMemory.ListByInvestigation: %v", err)
	}
	return rows
}

// -- AC4: API confirmed → known_pattern kandidát (S-07: activated=false) -------

// TestFeedbackE2EAPIConfirmedCreatesCandidate — POST /api/v1/investigations/{id}/
// feedback rating=confirmed cez reálny server + reálny adaptér + reálny store →
// vznikne known_pattern kandidát (source=human_confirmed, activated=false,
// confirmed_by=anonymous, category + resolution z reťazca) a ŽIADNY correction_memory
// riadok (confirmed ≠ incorrect). AC1 + AC4 (API entry, obe overené nad DB).
func TestFeedbackE2EAPIConfirmedCreatesCandidate(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("reálny store e2e vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := feedbackE2ECtx(t)

	invID, fp := seedFeedbackChain(t, ctx, repos, "feedback-e2e-confirmed")
	srv := startFeedbackE2EServer(t, repos)

	rec := feedbackE2EPostAPI(t, srv, invID.String(), `{"rating":"confirmed","corrected_root_cause":"H2 sedí","note":"INC-42"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("API confirmed status = %d, očakávam 200, telo=%s", rec.Code, rec.Body.String())
	}

	// known_pattern kandidát existuje pre fingerprint člena
	cands := feedbackE2EKnownPatterns(t, ctx, repos)
	if len(cands) != 1 {
		t.Fatalf("known_pattern kandidátov = %d, očakávam 1 (confirmed → jeden na fingerprint %s)", len(cands), fp)
	}
	c := cands[0]
	if c.PatternSignature != fp {
		t.Errorf("pattern_signature = %q, očakávam fingerprint člena %q", c.PatternSignature, fp)
	}
	if c.Source != "human_confirmed" {
		t.Errorf("source = %q, očakávam human_confirmed (S-07 fast-path exclusivita)", c.Source)
	}
	if c.Activated {
		t.Errorf("activated = true, očakávam false (S-07: NIKDY neaktivuj z feedback cesty)")
	}
	if !c.ConfirmedBy.Valid || c.ConfirmedBy.String != "anonymous" {
		t.Errorf("confirmed_by = %q, očakávam anonymous (API nil-auth subject)", c.ConfirmedBy.String)
	}
	if c.Category != "feedback-e2e-confirmed" {
		t.Errorf("category = %q, očakávam category kopy", c.Category)
	}
	if c.Resolution != domain.RootCauseProven {
		t.Errorf("resolution = %q, očakávam root_cause_status reportu %q", c.Resolution, domain.RootCauseProven)
	}
	// confidence NULL (o dôvere rozhodne človek až pri aktivácii)
	if c.Confidence.Valid {
		t.Errorf("confidence = %v, očakávam NULL (human rozhodne pri aktivácii)", c.Confidence.Float64)
	}

	// confirmed NEmal zapísať correction_memory
	if corr := feedbackE2ECorrections(t, ctx, repos, invID); len(corr) != 0 {
		t.Errorf("confirmed zapísal %d correction_memory riadkov, očakávam 0", len(corr))
	}
}

// -- AC4: API incorrect → correction_memory, ŽIADNY known_pattern --------------

// TestFeedbackE2EAPIIncorrectCreatesCorrection — POST rating=incorrect → vznikne
// correction_memory (všetky polia zmapované: original_verdict=root_cause_status,
// corrected_verdict, correction_text=note, evidence='{}' default, created_by),
// a ŽIADNY known_pattern kandidát (incorrect ≠ confirmed). AC2 + AC4 (API entry).
func TestFeedbackE2EAPIIncorrectCreatesCorrection(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("reálny store e2e vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := feedbackE2ECtx(t)

	invID, _ := seedFeedbackChain(t, ctx, repos, "feedback-e2e-incorrect")
	srv := startFeedbackE2EServer(t, repos)

	rec := feedbackE2EPostAPI(t, srv, invID.String(), `{"rating":"incorrect","corrected_root_cause":"bola to sieť","note":"zlý smer"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("API incorrect status = %d, očakávam 200, telo=%s", rec.Code, rec.Body.String())
	}

	// correction_memory riadok viazaný na investigáciu
	corr := feedbackE2ECorrections(t, ctx, repos, invID)
	if len(corr) != 1 {
		t.Fatalf("correction_memory riadkov = %d, očakávam 1 (incorrect → jeden zápis)", len(corr))
	}
	cm := corr[0]
	if cm.InvestigationID != invID {
		t.Errorf("investigation_id = %v, očakávam %v", cm.InvestigationID, invID)
	}
	// original_verdict = root_cause_status reportu v čase feedbacku (fingerprint resolvovaný)
	if !cm.OriginalVerdict.Valid || cm.OriginalVerdict.String != domain.RootCauseProven {
		t.Errorf("original_verdict = %q, očakávam %q", cm.OriginalVerdict.String, domain.RootCauseProven)
	}
	if !cm.CorrectedVerdict.Valid || cm.CorrectedVerdict.String != "bola to sieť" {
		t.Errorf("corrected_verdict = %q, očakávam corrected_root_cause", cm.CorrectedVerdict.String)
	}
	if !cm.CorrectionText.Valid || cm.CorrectionText.String != "zlý smer" {
		t.Errorf("correction_text = %q, očakávam note", cm.CorrectionText.String)
	}
	// evidence jsonb DEFAULT '{}' keď GUI/API nepošle evidence (jsonbParam)
	if got := string(cm.Evidence); got != "{}" {
		t.Errorf("evidence = %q, očakávam '{}' (jsonb default pre prázdne evidence)", got)
	}
	if cm.CreatedBy != "anonymous" {
		t.Errorf("created_by = %q, očakávam anonymous (API subject)", cm.CreatedBy)
	}
	// incorrect NEmal zapísať known_pattern kandidáta
	if cands := feedbackE2EKnownPatterns(t, ctx, repos); len(cands) != 0 {
		t.Errorf("incorrect zapísal %d known_pattern kandidátov, očakávam 0", len(cands))
	}
}

// -- AC4 negatívna kontrola: partial → ani known_pattern, ani correction -------

// TestFeedbackE2EAPIPartialNoOp — POST rating=partial → ŽIADNY zápis do known_pattern
// AJ correction_memory (frozen_spec: partial = čistý dokumentovaný skip).
func TestFeedbackE2EAPIPartialNoOp(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("reálny store e2e vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := feedbackE2ECtx(t)

	invID, _ := seedFeedbackChain(t, ctx, repos, "feedback-e2e-partial")
	srv := startFeedbackE2EServer(t, repos)

	rec := feedbackE2EPostAPI(t, srv, invID.String(), `{"rating":"partial"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("API partial status = %d, očakávam 200, telo=%s", rec.Code, rec.Body.String())
	}
	if cands := feedbackE2EKnownPatterns(t, ctx, repos); len(cands) != 0 {
		t.Errorf("partial zapísal %d known_pattern kandidátov, očakávam 0", len(cands))
	}
	if corr := feedbackE2ECorrections(t, ctx, repos, invID); len(corr) != 0 {
		t.Errorf("partial zapísal %d correction_memory riadkov, očakávam 0", len(corr))
	}
}

// -- AC4 GUI entry: route vedie do toho istého feedback seamu (adaptér) --------

// TestFeedbackE2EGUIRouteWiredToFeedbackSeam — GUI POST /investigations/{id}/feedback
// je zaregistrovaná (NIE 404) práve keď je feedback seam nasadený (reálny adaptér),
// a NIE je zaregistrovaná (404) keď seam chýba (routesGUI gating na s.feedback != nil).
// Dôkaz že GUI vstupné dvere otvárajú ten istý adapter.Record ako API vstupné dvere
// (GUI autentifikovaný handler→Record→zápis overuje api-balík: gui_feedback_gui_test.go).
func TestFeedbackE2EGUIRouteWiredToFeedbackSeam(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("reálny store e2e vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := feedbackE2ECtx(t)
	invID, _ := seedFeedbackChain(t, ctx, repos, "feedback-e2e-gui")

	// So seamom (reálny adaptér): GUI route odpovedá (nie 404). Bez editor session
	// je to 302 /login (unauth) — dôležité je že route EXISTUJE (nie 404).
	srv := startFeedbackE2EServer(t, repos)
	rec := feedbackE2EPostGUI(t, srv, invID.String(), "rating=confirmed")
	if rec.Code == http.StatusNotFound {
		t.Fatalf("GUI feedback route = 404, očakávam registrovanú route (feedback seam nasadený); telo=%s", rec.Body.String())
	}

	// Bez feedback seamu: GUI route sa NEREGISTRUJE ⇒ 404 (seam-gating invariant,
	// rovnaký ako API vetva TestInvestigationFeedbackRoutes_AbsentWithoutSeam).
	noSeamOpts := make([]api.ServerOption, 0, 2)
	noSeamOpts = append(noSeamOpts,
		api.WithInvestigationReader(investigationReadAdapter{
			read: mustInvRead(t, repos), inv: repos.Investigations,
			hyp: repos.Hypotheses, ev: repos.Evidence, mem: repos.InvestigationMemory,
			rep: repos.Reports,
		}),
	)
	noSeamOpts = append(noSeamOpts, guiServerOptions(config.Config{OIDCIssuer: "https://kc.ashlin/realms/ashlin"}, guiTestJWKS("https://kc.ashlin/realms/ashlin"))...)
	srvNoSeam := api.NewServer(domain.Config{Version: "test"}, noSeamOpts...)
	rec2 := feedbackE2EPostGUI(t, srvNoSeam, invID.String(), "rating=confirmed")
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("GUI feedback route bez seamu = %d, očakávam 404 (route nezaregistrovaná bez feedback seamu)", rec2.Code)
	}
}

// mustInvRead — type-assert repos.Investigations na InvestigationReadRepository
// (produkčná istota cez compile-time assert; tu hlasný fallback).
func mustInvRead(t *testing.T, repos store.Repos) store.InvestigationReadRepository {
	t.Helper()
	r, ok := repos.Investigations.(store.InvestigationReadRepository)
	if !ok {
		t.Fatalf("repos.Investigations neniesol InvestigationReadRepository rozhranie")
	}
	return r
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
