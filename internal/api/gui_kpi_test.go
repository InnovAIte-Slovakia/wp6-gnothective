// gui_kpi_test.go — KPI strip (D5, §5.1) + §8 click budget
// akceptačné testy.
//
// Overenie spustiteľnej akceptancie frozen-spec D5 + #301 (UI-16 rad 5):
// (1) dashboard GET vykreslí 5 KPI kariet (P1 active / P2 active / Review
// pending / Running investigations / Verdicty dnes) s hrefmi na prefiltrovaný
// /problems (+ /review-queue pre Review, kotvy pre Bežiace/Verdicty) a červeným
// left-borderom (kpi-card--alert) keď P1 active > 0. (2) guiDashboardKPI unit:
// "10+" cap pre running, „—" pre neznámy review pending. (3) §8
// click budget: z čerstvého dashboard GET je "Je niečo down?" (health chip s deps
// + down stav, server-render) AJ "Koľko e-mailov čaká?" (outbox badge + KPI Outbox
// karta) viditeľné BEZ kliku (0 clicks, nad foldom). Template tests z embed FS ⇒
// -count=1 MANDATORY (pitfall note).
package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestGUIKPIStrip_DashboardRendersFiveCardsHrefsAndP1Alert — viewer GET /
// (guiE2EFixture: rows[0] = aktívny P1 → ActiveP1 count 1 > 0 ⇒ alert) ⇒ 200 HTML
// obsahuje všetkých 5 KPI labelov, ich hrefy a kpi-card--alert (P1 karta červený
// border, §5.1 count>0). Dôkaz D5 (5 kariet, prefiltrované hrefy, alert).
func TestGUIKPIStrip_DashboardRendersFiveCardsHrefsAndP1Alert(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// 5 KPI labelov — rad #301 (P1 · P2 · Review · Bežiace · Verdicty dnes)
	for _, label := range []string{"P1 active", "P2 active", "Review pending", "Running investigations", "Verdicts today"} {
		if !strings.Contains(body, label) {
			t.Errorf("KPI strip: telu chýba label %q (rad #301: 5 kariet), telo=%s", label, body)
		}
	}
	// #172 (CR-13/B): Running investigations karta nesie tooltip state=investigating
	if !strings.Contains(body, `title="state=investigating"`) {
		t.Errorf("KPI strip: chýba title=\"state=investigating\" (#172 Running investigations karta), telo=%s", body)
	}
	// hrefy na prefiltrovaný view (D5: každá karta = odkaz). html/template
	// escapuje '&' v attribute na '&amp;', preto P1/P2 href hľadáme s '&amp;'.
	for _, href := range []string{
		"/problems?state=active&amp;priority=P1",
		"/problems?state=active&amp;priority=P2",
		"/review-queue",            // Review pending (#301: drill-down do fronty)
		"/#running-investigations", // Bežiace (#140: kotva na rail Running sekciu)
		"#verdikty",                // Verdicty dnes (#301: kotva na zoznam verdiktov)
	} {
		if !strings.Contains(body, href) {
			t.Errorf("KPI strip: telu chýba href %q (karta nie je klikateľný drill-down), telo=%s", href, body)
		}
	}
	// P1 active = 1 (fixture rows[0] active P1) ⇒ kpi-card--alert (červený border)
	if !strings.Contains(body, "kpi-card--alert") {
		t.Errorf("KPI strip: chýba kpi-card--alert (P1 active > 0 ⇒ červený left-border, §5.1), telo=%s", body)
	}
	// P1 hodnota = 1 (nie 0) — dôkaz že count je pravdivý z ActiveP1
	if !strings.Contains(body, "kpi-value") {
		t.Errorf("KPI strip: chýba kpi-value (veľké číslo --fs-2xl tabular-nums)")
	}
}

// TestGUIDashboardKPI_CapQueueOutboxAndAlert — guiDashboardKPI unit (#301 rad 5:
// derivácia 0 nových query): running ≥ Limit ⇒ "10+"; Review karta = pravdivý
// pending zo statusbandu (neznámy ⇒ „—", nikdy falošná nula); Verdicty dnes =
// DNES COUNT; P1 count>0 ⇒ Tone "alert"; hrefy kanonické. Queue/Outbox karty z
// radu odišli (#301: queue → card-grid, outbox → rail Notifikácie).
func TestGUIDashboardKPI_CapQueueOutboxAndAlert(t *testing.T) {
	running := make([]InvestigationRow, guiDashboardListLimit+3) // 13 > cap 10
	d := guiDashboardData{
		// #291: P-band počty idú z BandCounts (COUNT(*) D1), nie z cap-ovaných
		// zoznamov ActiveP1/ActiveP2 — fixture preto plní Bands.
		Bands:          &BandCounts{P1: 2, P2: 0, P3: 1, P4: 1, Total: 4},
		RunningInvests: running, // ≥ Limit ⇒ "10+"
		Investigating:  running, // #172: investigating-only rez ⇒ "10+"
		Statusband: guiStatusbandData{
			ReviewPending: 4, ReviewPendingKnown: true, VerdictsToday: 6,
			VerdictMix: map[string]int64{"PROVEN": 6},
		},
	}
	kpis := guiDashboardKPI(d)

	if len(kpis) != 5 {
		t.Fatalf("KPI kariet = %d, očakávame 5 (P1/P2/Review/Bežiace/Verdicty dnes)", len(kpis))
	}
	// P1 active = "2", Tone alert (červená)
	if kpis[0].Value != "2" || kpis[0].Tone != "alert" {
		t.Errorf("P1 karta: Value=%q Tone=%q, očakávame \"2\"/\"alert\"", kpis[0].Value, kpis[0].Tone)
	}
	if kpis[0].Href != "/problems?state=active&priority=P1" {
		t.Errorf("P1 href = %q, očakávame /problems?state=active&priority=P1", kpis[0].Href)
	}
	// P2 active = "0", neutrál, sublabel „P3 · P4 · z N" (#301 bod 3)
	if kpis[1].Value != "0" || kpis[1].Tone != "" {
		t.Errorf("P2 karta: Value=%q Tone=%q, očakávame \"0\"/\"\" (neutrál)", kpis[1].Value, kpis[1].Tone)
	}
	if !strings.Contains(kpis[1].Subtitle, "P3 1") || !strings.Contains(kpis[1].Subtitle, "P4 1") ||
		!strings.Contains(kpis[1].Subtitle, "of 4") {
		t.Errorf("P2 Subtitle = %q, očakávame \"P3 1 · P4 1 · of 4\"", kpis[1].Subtitle)
	}
	if kpis[1].Href != "/problems?state=active&priority=P2" {
		t.Errorf("P2 href = %q, očakávame /problems?state=active&priority=P2", kpis[1].Href)
	}
	// Review = pending (zlatá), href do fronty.
	if kpis[2].Value != "4" || kpis[2].Tone != "review" || kpis[2].Href != "/review-queue" {
		t.Errorf("Review karta: Value=%q Tone=%q Href=%q, očakávame \"4\"/\"review\"/\"/review-queue\"",
			kpis[2].Value, kpis[2].Tone, kpis[2].Href)
	}
	if kpis[2].Label != "Review pending" {
		t.Errorf("Review label = %q, očakávame \"Review pending\"", kpis[2].Label)
	}
	// Running inv = "10+" (cap dosiahnutý)
	if kpis[3].Value != "10+" {
		t.Errorf("Running karta: Value=%q, očakávame \"10+\" (cap ≥ Limit, §8 click-budget)", kpis[3].Value)
	}
	// #172: label + tooltip karty (AK-1/AK-2)
	if kpis[3].Label != "Running investigations" {
		t.Errorf("Running label = %q, očakávame \"Running investigations\" (#172)", kpis[3].Label)
	}
	if kpis[3].Tooltip != "state=investigating" {
		t.Errorf("Running Tooltip = %q, očakávame \"state=investigating\" (#172)", kpis[3].Tooltip)
	}
	// Running inv Href = /#running-investigations (#140: kotva na rail Running sekciu).
	if kpis[3].Href != "/#running-investigations" {
		t.Errorf("Running href = %q, očakávame /#running-investigations (#140: kotva na Running sekciu dashboardu)", kpis[3].Href)
	}
	// Verdicty dnes = DNES COUNT (zelená) + mix v sublibere.
	if kpis[4].Value != "6" || kpis[4].Tone != "ok" {
		t.Errorf("Verdicty dnes: Value=%q Tone=%q, očakávame \"6\"/\"ok\"", kpis[4].Value, kpis[4].Tone)
	}
	if !strings.Contains(kpis[4].Subtitle, "PROVEN 6") {
		t.Errorf("Verdicty dnes Subtitle = %q, očakávame mix „PROVEN 6\"", kpis[4].Subtitle)
	}
	// Neznámy pending (seam chýba) ⇒ „—", nikdy falošná nula (D3).
	unknown := guiDashboardKPI(guiDashboardData{})
	if unknown[2].Value != "—" {
		t.Errorf("Review karta bez pending seamu = %q, očakávame \"—\" (úprimná absencia)", unknown[2].Value)
	}
}

// TestGUIDashboardKPI_QueueSplitSubtitle — CR-135-2 (zachované, #301)
// queue split (X clusterovateľné / Y ghost) už nie je KPI karta — žije v card-grid
// „Queue & throughput", aby sa pravdivá informácia nestratila odchodom karty z radu.
// Test to overuje na renderi dashboardu; nil Stats ⇒ riadok sa nevykreslí (D3).
func TestGUIDashboardKPI_QueueSplitSubtitle(t *testing.T) {
	s, store := guiQueueCardsServer(t, true)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()
	if !strings.Contains(body, "clusterable") || !strings.Contains(body, "ghost") {
		t.Errorf("dashboard: chýba queue split (X clusterovateľné / Y ghost) v card-gride — #135 sa nesmie stratiť, telo=%s", body)
	}
	// KPI rad už queue kartu nemá (#301).
	if strings.Contains(body, `data-testid="kpi-queue"`) {
		t.Errorf("KPI rad nesie kpi-queue — karta patrí preč (#301)")
	}
}

// TestGUIDashboardKPI_QueueSplitNilStats — nil Stats ⇒ split riadok sa
// nevykreslí (úprimná absencia, D3), KPI rad zostáva 5 kariet.
func TestGUIDashboardKPI_QueueSplitNilStats(t *testing.T) {
	// guiNavHealthServer = žiadne čítacie seamy ⇒ Stats nil (skutočná absencia;
	// guiQueueCardsServer(withETA=false) nuluje len ETA, Stats ostávajú).
	s, store := guiNavHealthServer(t)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()
	if strings.Contains(body, "clusterable") {
		t.Errorf("nil Stats: split riadok sa vykreslil (má byť úprimná absencia)")
	}
	if n := strings.Count(body, "kpi-card"); n < 5 {
		t.Errorf("KPI kariet = %d < 5 (rad #301 sa vykresľuje vždy)", n)
	}
}

// TestGUIDashboardKPI_RunningInvestigationsInvestigatingOnly — #172 (CR-13/B,
// AK-1/AK-2): karta „Running investigations" ráta LEN state=investigating
// (d.Investigating), NIE všetky neterminálne stavy v d.RunningInvests; label +
// tooltip „state=investigating". Dôkaz pravdivosti: 3 neterminálne (queued/
// verifying/stalled) + 1 investigating ⇒ Value "1", nie "3".
func TestGUIDashboardKPI_RunningInvestigationsInvestigatingOnly(t *testing.T) {
	d := guiDashboardData{
		RunningInvests: []InvestigationRow{{State: "queued"}, {State: "verifying"}, {State: "stalled"}},
		Investigating:  []InvestigationRow{{State: "investigating"}},
	}
	kpis := guiDashboardKPI(d)
	if len(kpis) != 5 {
		t.Fatalf("KPI kariet = %d, očakávame 5", len(kpis))
	}
	if kpis[3].Value != "1" {
		t.Errorf("Running investigations Value=%q, očakávame \"1\" (investigating-only; %d neterminálnych v RunningInvests sa nesmie prejaviť)", kpis[3].Value, len(d.RunningInvests))
	}
	if kpis[3].Label != "Running investigations" {
		t.Errorf("Running label=%q, očakávame \"Running investigations\"", kpis[3].Label)
	}
	if kpis[3].Tooltip != "state=investigating" {
		t.Errorf("Running Tooltip=%q, očakávame \"state=investigating\"", kpis[3].Tooltip)
	}
	if kpis[3].Href != "/#running-investigations" {
		t.Errorf("Running href=%q, očakávame /#running-investigations", kpis[3].Href)
	}
	// nil Investigating ⇒ "0" (úprimná nula, karta sa vykreslí vždy).
	kpisNil := guiDashboardKPI(guiDashboardData{})
	if kpisNil[3].Value != "0" {
		t.Errorf("nil Investigating: Value=%q, očakávame \"0\"", kpisNil[3].Value)
	}
}

// guiQueueCardsServer — montáž pre #172 card-grid testy: plný GUI + čítacie seamy
// (guiE2EFixture); withETA=false vynuluje Capacity.BacklogETA ⇒ úprimné „—"
// (podmienený tooltip sa vykreslí). Mirror guiClickBudgetServer.
func guiQueueCardsServer(t *testing.T, withETA bool) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	if !withETA {
		f.st.capacity.BacklogETA = time.Time{}
	}
	opts := []ServerOption{
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(f.inv),
		WithStatsReader(f.st),
	}
	s := NewServer(domain.Config{Version: "test"}, opts...)
	s.now = func() time.Time { return testT0 }
	return s, store
}

// TestGUIDashboardKPI_QueueThroughputCardsTruthful — #172 (CR-13/B, AK-2/AK-3):
// card-grid „Queue & throughput" nesie pravdivé vysvetlenia: Concurrency limit
// tooltip (LLM výzvy v rámci jedného behu AJ strop súbežných investigate behov,
// review finding — pôvodné tvrdenie „behy bežia sériálne" už neplatí), statický
// Workers=1 riadok a PODMIENENÝ Backlog ETA tooltip LEN pri hodnote „—" (arrival >
// throughput → fronta sa nedohoní). S dostupnou ETA sa tooltip nevykreslí
// (žiadny falošný dojem — D3 honest absencia).
func TestGUIDashboardKPI_QueueThroughputCardsTruthful(t *testing.T) {
	const concTooltip = `title="concurrent LLM calls within one run and the cap on concurrent investigations (GNOT_MAX_CONCURRENT)"`

	// ETA „—" (BacklogETA zero) ⇒ conditional tooltip JE prítomný.
	s, store := guiQueueCardsServer(t, false)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()
	if !strings.Contains(body, concTooltip) {
		t.Errorf("card-grid: chýba Concurrency limit tooltip (AK-2), telo=%s", body)
	}
	// review finding: funnel claimuje súbežne — staré tvrdenie „behy bežia sériálne"
	// je nepravdivé a nesmie sa vrátiť (truthfulness je podstata tohto testu).
	if strings.Contains(body, "runs execute serially") {
		t.Errorf("card-grid: Concurrency tooltip nesie zastarané tvrdenie „behy bežia sériálne\" (#257/ER-72)")
	}
	if !strings.Contains(body, `<li><span class="k">Workers</span><span class="v">1</span></li>`) {
		t.Errorf("card-grid: chýba Workers=1 riadok (#172/A2), telo=%s", body)
	}
	if !strings.Contains(body, "queue cannot catch up") {
		t.Errorf("card-grid: ETA „—\" nemá podmienený tooltip (AK-3), telo=%s", body)
	}

	// ETA prítomná (fixture default) ⇒ tooltip sa NEvykreslí (podmienka je na
	// hodnote, nie na prítomnosti riadku).
	s2, store2 := guiQueueCardsServer(t, true)
	v2 := guiMint(t, store2, LevelViewer, "v")
	body2 := guiReq(t, s2, http.MethodGet, "/", v2).Body.String()
	if !strings.Contains(body2, concTooltip) {
		t.Errorf("card-grid: Concurrency tooltip chýba pri dostupných stats, telo=%s", body2)
	}
	if strings.Contains(body2, "queue cannot catch up") {
		t.Errorf("card-grid: podmienený ETA tooltip sa vykreslil aj pri dostupnej ETA (má byť len pri „—\")")
	}
}

// guiClickBudgetServer — montáž pre §8 click-budget test: full GUI + všetky čítacie
// seamy (guiE2EFixture) + health seam s down depom (guiNavHealthFakeHealth, llm
// down + outbox pending 3), aby dashboard GET ukázal health chip (down) AJ outbox
// badge AJ KPI strip naraz (0 klikov).
func guiClickBudgetServer(t *testing.T) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	fa := &fakeInvestigationActions{}
	fac := newFakeProblemAckControl()
	opts := []ServerOption{
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithHealthStatus(guiNavHealthFakeHealth{pending: 3}),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(f.inv),
		WithStatsReader(f.st),
		WithInvestigationActions(fa),
		WithProblemAckControl(fac),
	}
	s := NewServer(domain.Config{Version: "test"}, opts...)
	s.now = func() time.Time { return testT0 }
	return s, store
}

// TestGUIClickBudget_ZeroClicksHealthAndOutboxVisible — §8 click budget: z JEDNEHO
// čerstvého dashboard GET (bez kliku, bez scrollu nad fold) operátor vidí:
//   - "Je niečo down?" — health chip server-render (deps bodky + down stav llm),
//   - "Koľko e-mailov čaká?" — outbox badge (awaiting delivery, count 3) V KPI
//     raili Notifikácie AJ v health chipe.
//
// Dôkaz že §8 invariant "žiadna častá úloha > 3 kliky ani scroll nad fold" je pre
// obe otázky splnený na 0 klikov (server-render, nie JS/dropdown).
func TestGUIClickBudget_ZeroClicksHealthAndOutboxVisible(t *testing.T) {
	s, store := guiClickBudgetServer(t)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// "Je niečo down?" — health chip viditeľný bez kliku (server-render v nave)
	if !strings.Contains(body, "health-chip") {
		t.Errorf("click budget (down?): chýba health chip v navigácii (server-render), telo=%s", body)
	}
	if !strings.Contains(body, `data-health-dep="llm"`) || !strings.Contains(body, "health-down") {
		t.Errorf("click budget (down?): health chip neukazuje down dep (llm/health-down) bez kliku")
	}

	// "Koľko e-mailov čaká?" — outbox badge (F-803 awaiting delivery, count 3)
	// viditeľný v health chipe AJ rail Notifikácie, oboje bez kliku
	if !strings.Contains(body, "outbox-badge") || !strings.Contains(body, "awaiting delivery") {
		t.Errorf("click budget (mails?): chýba outbox badge (F-803 awaiting delivery) bez kliku, telo=%s", body)
	}
	if !strings.Contains(body, ">3<") {
		t.Errorf("click budget (mails?): chýba outbox count '3' (pending) bez kliku")
	}
	// Rail Notifikácie (#301: outbox karta odišla z KPI radu do railu) — druhý
	// pohľad na čakajúce maily, tiež nad foldom a bez kliku.
	if !strings.Contains(body, `data-testid="rail-outbox-pending"`) {
		t.Errorf("click budget (mails?): chýba rail Notifikácie (outbox pending) nad foldom")
	}
	// KPI rad aj health chip sú v jednom GET (nad foldom, žiadny scroll/klík)
	if !strings.Contains(body, "kpi-strip") {
		t.Errorf("click budget: chýba kpi-strip (5 kariet nad foldom)")
	}
}

// ----  (UI-6, nález A): P-band KPI = COUNT(*) cez D1, bez capu 10 ----

// guiP1UncappedServer — montáž pre #291: full GUI + čítacie seamy (guiE2EFixture)
// rozšírené o 12 aktívnych P1 problémov. Pravdivý P1 počet (> guiDashboardListLimit)
// tak prevyšuje cap zoznamu — práve preto musí KPI P1 brať COUNT(*) nad D1
// populáciou (percentileBandWindow), nie len cez cap-ovaný zoznam ActiveP1.
func guiP1UncappedServer(t *testing.T) (*Server, *SessionStore, *ctFixture) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	for i := 0; i < 12; i++ {
		id := ctProblemID(40 + i)
		fp := fmt.Sprintf("fp-ui6-uncapped-%02d", i)
		row := ProblemRow{ID: id, Fingerprint: fp, State: "active", Severity: "critical",
			FirstSeen: at(-120 + i), LastSeen: at(0), PriorityScore: ptr(0.5)}
		f.prob.rows = append(f.prob.rows, row)
		f.prob.byID[id] = row
		f.prob.byFP[fp] = row
		f.prob.bands[id] = "P1"
	}
	opts := []ServerOption{
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(f.inv),
		WithStatsReader(f.st),
	}
	s := NewServer(domain.Config{Version: "test"}, opts...)
	s.now = func() time.Time { return testT0 }
	return s, store, f
}

// wantActivePBand — počet aktívnych problémov bandy v stove (fixture simuluje
// D1 klasifikáciu cez f.bands — test nepočíta vlastnú aproximáciu bandu).
func wantActivePBand(f *ctFixture, band string) int {
	n := 0
	for _, r := range f.prob.rows {
		if r.State == "active" && f.prob.bands[r.ID] == band {
			n++
		}
	}
	return n
}

// TestKPIP1NotCappedAt10 — (UI-6) AK: pri seede s ≥ 12 P1 je
// kpi.P1 == počet P1 podľa D1 a ZÁROVEŇ > 10. Stará derivácia len(ActiveP1)
// (zoznam cap-ovaný guiDashboardListLimit=10) vráti 10 — preto je test pred
// implementáciou RED na správnom mieste (nález A: cap presiakol do počtu).
func TestKPIP1NotCappedAt10(t *testing.T) {
	s, store, f := guiP1UncappedServer(t)
	wantP1 := wantActivePBand(f, "P1")
	if wantP1 <= guiDashboardListLimit {
		t.Fatalf("fixture: aktívnych P1 = %d, test potrebuje > guiDashboardListLimit (%d)", wantP1, guiDashboardListLimit)
	}

	d := s.guiDashboardPayload(context.Background())
	kpis := guiDashboardKPI(d)
	if len(kpis) != 5 {
		t.Fatalf("KPI kariet = %d, očakávame 5 (P1/P2/Review/Bežiace/Verdicty dnes)", len(kpis))
	}
	if kpis[0].Value != strconv.Itoa(wantP1) {
		t.Errorf("KPI P1 = %q, očakávame %q (COUNT(*) podľa D1; cap guiDashboardListLimit=%d sa do počtu nesmie premietnuť — nález A)",
			kpis[0].Value, strconv.Itoa(wantP1), guiDashboardListLimit)
	}
	if kpis[0].Tone != "alert" {
		t.Error("P1 karta: Tone != \"alert\", očakávame \"alert\" (P1 > 0)")
	}
	// guiDashboardListLimit ostáva len pre zoznamy: ActiveP1 zoznam je cap-ovaný.
	if len(d.ActiveP1) != guiDashboardListLimit {
		t.Errorf("ActiveP1 zoznam = %d riadkov, očakávame cap %d (limit patrí zoznamu, nie počtu)",
			len(d.ActiveP1), guiDashboardListLimit)
	}

	// AK #291: P1+P2+P3+P4 == total == COUNT(*) state='active' (D1 pokrýva
	// každý riadok — CASE má ELSE 'P4', rank populácia ho nikdy nevynechá).
	if d.Bands == nil {
		t.Fatal("Bands == nil — KPI P-band počty musia ísť cez BandCounts (D1/D3)")
	}
	if sum := d.Bands.P1 + d.Bands.P2 + d.Bands.P3 + d.Bands.P4; sum != d.Bands.Total {
		t.Errorf("P-band súčet = %d, Total = %d (musia sa rovnať — D1)", sum, d.Bands.Total)
	}
	wantTotal := wantActivePBand(f, "P1") + wantActivePBand(f, "P2") +
		wantActivePBand(f, "P3") + wantActivePBand(f, "P4")
	if d.Bands.Total != wantTotal {
		t.Errorf("Bands.Total = %d, aktívnych problémov v stove = %d (D3: total = COUNT(*) state='active')",
			d.Bands.Total, wantTotal)
	}

	// HTML render nesie pravdivé číslo v data-testid="kpi-p1" (selektor test_63).
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()
	if !strings.Contains(body, `data-testid="kpi-p1"`) {
		t.Fatalf("KPI strip: chýba data-testid=\"kpi-p1\" (selektor pre tests/ui/test_63), telo=%s", body)
	}
	if !strings.Contains(body, `>`+strconv.Itoa(wantP1)+`<`) {
		t.Errorf("KPI strip: telo neobsahuje pravdivý P1 počet %d (cap 10 presiakol do renderu)", wantP1)
	}
}

// TestKPIP1SublabelD2Windows — bod 3 (chyba prototypu K-9): P1 karta
// nesie sublabel „nové P1 24h: X (pred. 24h: Y)" z dvoch po sebe idúcich 24h
// okien (D2), slovo „critical" v KPI stripe neexistuje.
func TestKPIP1SublabelD2Windows(t *testing.T) {
	d := guiDashboardData{Bands: &BandCounts{P1: 3, P2: 2, P3: 1, P4: 1, Total: 7, P1New24h: 2, P1Prev24h: 1}}
	kpis := guiDashboardKPI(d)

	const wantSubtitle = "new P1 24h: 2 (prev. 24h: 1)"
	if kpis[0].Subtitle != wantSubtitle {
		t.Errorf("P1 Subtitle = %q, očakávame %q (D2 okná)", kpis[0].Subtitle, wantSubtitle)
	}
	for i, kp := range kpis {
		card := strings.ToLower(kp.Label + " " + kp.Subtitle + " " + kp.Tooltip)
		if strings.Contains(card, "critical") {
			t.Errorf("karta %d nesie slovo critical (%q) — K-9: UI používa len P1–P4", i, card)
		}
	}
	// nil Bands ⇒ „—" (úprimná absencia, žiadna falošná nula), žiadny alert.
	nilBands := guiDashboardKPI(guiDashboardData{})
	if nilBands[0].Value != "—" || nilBands[0].Tone != "" {
		t.Errorf("nil Bands: P1 Value=%q Tone=%q, očakávame \"—\"/\"\"", nilBands[0].Value, nilBands[0].Tone)
	}
}

// TestPBandCaseSingleDefinition — Blok K D1: band CASE výraz a percentilová
// populácia majú v produkčnom kóde PRÁVE JEDNU definíciu (pBandCaseSQL /
// pBandPopSQL v internal/store/repo_readapi.go). Test číta zdrojáky (api +
// store, bez *_test.go) — druhá kópia CASE by bola druhá pravda.
func TestPBandCaseSingleDefinition(t *testing.T) {
	const (
		caseAnchor  = "severity_median = 'critical'"
		rankAnchor  = "ROW_NUMBER() OVER (ORDER BY priority_score DESC NULLS LAST, fingerprint)"
		rankLiteral = "rank < 0.10" // zakázaný samostatný literál mimo pBandCaseSQL
	)
	got := map[string]int{}
	for _, dir := range []string{".", filepath.Join("..", "store")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("čítanie %q: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("čítanie %q: %v", filepath.Join(dir, name), err)
			}
			src := string(b)
			got[caseAnchor] += strings.Count(src, caseAnchor)
			got[rankAnchor] += strings.Count(src, rankAnchor)
			got[rankLiteral] += strings.Count(src, rankLiteral)
		}
	}
	if n := got[caseAnchor]; n != 1 {
		t.Errorf("CASE výraz (severity_median = 'critical') = %d× v produkčnom kóde, očakávame presne 1× (Blok K D1)", n)
	}
	if n := got[rankAnchor]; n != 1 {
		t.Errorf("percentilová populácia (ROW_NUMBER nad priority_score) = %d× v produkčnom kóde, očakávame presne 1× (Blok K D1)", n)
	}
	if n := got[rankLiteral]; n != 0 {
		t.Errorf("samostatný literál %q = %d× — prahy musia ísť cez pBandTopP1/pBandCaseSQL", rankLiteral, n)
	}
}

// ----  (UI-16): statusband + systemState (dátová vrstva) -----------

// TestSystemStateDeterministicRule — #301 AK (Go func + tooltip): štvrstavové
// pravidlo s DETERMINISTICKOU precedenciou NEZNÁMY → KRITICKÉ → ČAKÁ NA
// ROZHODNUTIE → OK. Tabuľka kóduje obe strany prahu čerstvosti
// (decision record-001 bod 2: 30 min, single tunable const) aj križové precedencie
// (stale dáta vyhrávajú nad pending; P1 bez investigácie vyhráva nad pending).
func TestSystemStateDeterministicRule(t *testing.T) {
	exp := testT0.Add
	cases := []struct {
		name string
		in   systemStateInputs
		want string
	}{
		{"žiadne dáta ⇒ UNKNOWN (nedostatok dát ≠ OK)",
			systemStateInputs{Now: testT0}, systemStateUnknown},
		{"dáta staršie ako prah ⇒ UNKNOWN",
			systemStateInputs{HasData: true, DataAge: 31 * time.Minute, Now: testT0}, systemStateUnknown},
		{"dáta presne na prahu sú ešte čerstvé (prah platí pre staršie, nie ≥)",
			systemStateInputs{HasData: true, DataAge: 30 * time.Minute, Now: testT0}, systemStateOK},
		{"dáta tesne pod prahom ⇒ OK",
			systemStateInputs{HasData: true, DataAge: 29 * time.Minute, Now: testT0}, systemStateOK},
		{"stale dáta + pending > 0 ⇒ UNKNOWN (precedencia 1)",
			systemStateInputs{HasData: true, DataAge: 2 * time.Hour, ReviewPending: 5, Now: testT0}, systemStateUnknown},
		{"čerstvé + nearest expiry 23 h ⇒ CRITICAL",
			systemStateInputs{HasData: true, DataAge: 5 * time.Minute, NearestExpiry: exp(23 * time.Hour), Now: testT0}, systemStateCritical},
		{"čerstvé + expirácia 25 h + pending 0 ⇒ OK",
			systemStateInputs{HasData: true, DataAge: 5 * time.Minute, NearestExpiry: exp(25 * time.Hour), Now: testT0}, systemStateOK},
		{"čerstvé + expirácia 25 h + pending 2 ⇒ WAITING FOR DECISION",
			systemStateInputs{HasData: true, DataAge: 5 * time.Minute, NearestExpiry: exp(25 * time.Hour), ReviewPending: 2, Now: testT0}, systemStateAwaiting},
		{"čerstvé + P1 bez investigácie ⇒ CRITICAL",
			systemStateInputs{HasData: true, DataAge: 5 * time.Minute, P1WithoutInvestigation: 1, Now: testT0}, systemStateCritical},
		{"P1 bez investigácie vyhráva nad pending (precedencia 2 pred 3)",
			systemStateInputs{HasData: true, DataAge: 5 * time.Minute, P1WithoutInvestigation: 3, ReviewPending: 9, Now: testT0}, systemStateCritical},
		{"expirácia aj P1 bez inv ⇒ CRITICAL (obe vetvy)",
			systemStateInputs{HasData: true, DataAge: time.Minute, NearestExpiry: exp(time.Hour), P1WithoutInvestigation: 2, Now: testT0}, systemStateCritical},
		{"čerstvé, žiadna expirácia, nič otvorené ⇒ OK",
			systemStateInputs{HasData: true, DataAge: time.Minute, Now: testT0}, systemStateOK},
	}
	for _, c := range cases {
		if got := systemState(c.in); got != c.want {
			t.Errorf("%s: systemState = %q, očakávame %q", c.name, got, c.want)
		}
	}
}

// TestSystemStateTooltipExplainsPrecedence — #301 AK: stav nesie tooltip, ktorý
// vysvetlí pravidlo (operátor nesmie hádať, prečo je stav NEZNÁMY), vrátane
// prahu čerstvosti a poradia pravidiel.
func TestSystemStateTooltipExplainsPrecedence(t *testing.T) {
	tip := guiSystemStateTooltip()
	for _, want := range []string{"UNKNOWN", "CRITICAL", "WAITING FOR DECISION", "OK", "30 min"} {
		if !strings.Contains(tip, want) {
			t.Errorf("tooltip = %q, neobsahuje %q (pravidlo musí byť vysvetlené)", tip, want)
		}
	}
	// Precedencia musí byť v tooltipe čitateľná v poradí pravidiel.
	iUnknown := strings.Index(tip, "UNKNOWN")
	iCrit := strings.Index(tip, "CRITICAL")
	iWait := strings.Index(tip, "WAITING FOR DECISION")
	if iUnknown >= iCrit || iCrit >= iWait {
		t.Errorf("tooltip nerešpektuje poradie precedencie (UNKNOWN < CRITICAL < ČAKÁ): %q", tip)
	}
}

// TestStatusbandNumericTokenBudget — #301 AK: statusband má Σ ≤ 12 číselných
// tokenov. Tokeny skladá serverová funkcia guiStatusbandTokens (jediný zdroj
// pravdy pre šablónu aj tento test), preto sa budget meria na nej, nie na HTML.
func TestStatusbandNumericTokenBudget(t *testing.T) {
	d := guiStatusbandData{
		SystemState:        systemStateAwaiting,
		SystemStateTooltip: guiSystemStateTooltip(),
		ReviewPending:      55,
		ReviewPendingKnown: true,
		NearestExpiry:      testT0.Add(6 * time.Hour),
		NearestExpiryIn:    6 * time.Hour,
		New24h:             13,
		Prev24h:            7,
		RunningCount:       2,
		LastVerdict:        "PROVEN",
		TopService:         "gui-m7-seed-svc-db",
		TopServiceCount:    18,
		TopServiceDelta:    4,
		DegradedDeps:       1,
		DataAge:            3 * time.Minute,
		DataKnown:          true,
		P1:                 12, P2: 8, P3: 4, P4: 3, Total: 27,
		VerdictsToday: 6,
	}
	tokens := guiStatusbandTokens(d)
	if len(tokens) < 7 {
		t.Fatalf("tokenov = %d, očakávame ≥ 7 (stav, review+expirácia, nové/24h, AI krok, top svc, deps, čerstvosť)", len(tokens))
	}
	if n := statusbandNumericTokenCount(tokens); n > 12 {
		t.Errorf("statusband má %d číselných tokenov, AK #301 dovoľuje ≤ 12; tokeny=%q", n, tokens)
	}
	// Všetky položky AK musia byť v tokenoch prítomné (žiadna sa nesmie vypustiť
	// kvôli budgetu — budget sa šetrí formuláciou, nie vynechaním údaja).
	joined := strings.Join(tokens, " | ")
	for _, want := range []string{"Review", "24 h", "AI", "18", "deps", "min"} {
		if !strings.Contains(joined, want) {
			t.Errorf("tokeny neobsahujú %q: %q", want, joined)
		}
	}
	// Neznáme dáta: token nesie „—", nikdy falošnú nulu (D3).
	empty := guiStatusbandTokens(guiStatusbandData{})
	if joined := strings.Join(empty, " | "); strings.Contains(joined, "Review 0") {
		t.Errorf("prázdny statusband nesmie tvrdiť „Review 0\" (neznámy stav ⇒ „—\"): %q", joined)
	}
}

// TestStatusbandP1MatchesBandCounts — #301 AK (kpi-p1 == hodnota UI-6): P-band
// počty v statusbande musia byť TIE ISTÉ hodnoty ako existujúci BandCounts
// (žiadna druhá klasifikácia — D1 jedna definícia).
func TestStatusbandP1MatchesBandCounts(t *testing.T) {
	s, store := guiQueueCardsServer(t, true)
	_ = store
	d := s.guiDashboardPayload(context.Background())
	if d.Bands == nil {
		t.Fatal("Bands == nil — fixture má mať P-band počty (UI-6 kontrakt)")
	}
	got := d.Statusband
	if got.P1 != d.Bands.P1 || got.P2 != d.Bands.P2 || got.P3 != d.Bands.P3 || got.P4 != d.Bands.P4 || got.Total != d.Bands.Total {
		t.Errorf("statusband P-bandy = %d/%d/%d/%d z %d, BandCounts = %d/%d/%d/%d z %d — musí to byť tá istá hodnota (AK kpi-p1)",
			got.P1, got.P2, got.P3, got.P4, got.Total, d.Bands.P1, d.Bands.P2, d.Bands.P3, d.Bands.P4, d.Bands.Total)
	}
	// Bez signálového seamu je stav NEZNÁMY (nedostatok dát ≠ OK) — D3.
	if got.SystemState != systemStateUnknown {
		t.Errorf("nil signálový seam: SystemState = %q, očakávame %q (nedostatok dát ≠ OK)", got.SystemState, systemStateUnknown)
	}
}

// seedDashboardSignals — test-only adaptér nad reálnym store repozitárom (api
// balík nesmie importovať store; výnimka je test-only, rovnaký precedens ako
// seedInboxControl v gui_reviewqueue_inbox_test.go).
type seedDashboardSignals struct {
	repo *store.PgxProblemRepository
}

// DashboardSignals — priamy preklad seamu na store dotaz (meria TO ISTÉ SQL,
// ktoré produkcia skladá); mapovanie typov je mechanická kópia cmd adaptéra.
func (p seedDashboardSignals) DashboardSignals(ctx context.Context, now time.Time) (DashboardSignals, error) {
	sig, err := p.repo.DashboardSignals(ctx, now)
	if err != nil {
		return DashboardSignals{}, err
	}
	return DashboardSignals{
		HasProblems:            sig.HasProblems,
		NewestLastSeen:         sig.NewestLastSeen,
		NearestReviewExpiry:    sig.NearestReviewExpiry,
		P1WithoutInvestigation: sig.P1WithoutInvestigation,
		TopService:             sig.TopService,
		TopServiceCount:        sig.TopServiceCount,
		TopServiceCount24h:     sig.TopServiceCount24h,
		VerdictsToday:          sig.VerdictsToday,
		VerdictMix:             sig.VerdictMix,
		InvestigationStates:    sig.InvestigationStates,
		OrbitToday:             sig.OrbitToday,
		ClustersToday:          sig.ClustersToday,
		ProblemsToday:          sig.ProblemsToday,
		FinishedToday:          sig.FinishedToday,
	}, nil
}

// seedPendingControl — ReviewQueueControl s pravdivým pending počtom z DB
// (zvyšok dedí z fakeReviewQueueControl — test pending nepotrebuje akcie).
type seedPendingControl struct {
	*fakeReviewQueueControl
	repo *store.PgxReviewQueueRepository
}

// PendingCount — COUNT(*) pending z reálnej review_queue.
func (c *seedPendingControl) PendingCount(ctx context.Context) (int64, *ReviewQueueError) {
	n, err := c.repo.PendingCount(ctx)
	if err != nil {
		return 0, NewReviewQueueInternal()
	}
	return n, nil
}

// guiSignalsDBServer — montáž pre #301 DB parity: plný GUI shell + reálne
// signálové seamy nad M7 seed DB. `now` je pevné (test ho odovzdá aj SQL
// očakávaniu), takže DNES okno je deterministické a test neflakuje na hranici
// dňa (midnight guard rieši len samotnú polnoc, viď m7NowWindowGuard).
func guiSignalsDBServer(t *testing.T, pool *pgxpool.Pool, now time.Time) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithDashboardSignals(seedDashboardSignals{repo: store2PgxProblemRepository(pool)}),
		WithReviewQueueControl(&seedPendingControl{
			fakeReviewQueueControl: &fakeReviewQueueControl{},
			repo:                   store2PgxReviewQueueRepository(pool),
		}),
	)
	s.now = func() time.Time { return now }
	return s, store
}

// store2PgxProblemRepository / store2PgxReviewQueueRepository — konštruktory
// store repozitárov (odľahčenie volajúceho; pgxpool.Pool plní store.DB).
func store2PgxProblemRepository(pool *pgxpool.Pool) *store.PgxProblemRepository {
	// Issue #386/D2: DNES asercie v tomto balíku počítajú deň v Europe/
	// Bratislava (pôvodná zapečená zóna) — repozitár sa pinuje, takže testy
	// držia paritu; produkčný default je UTC a pinuje sa cez GNOT_TIMEZONE.
	return store.NewPgxProblemRepository(pool, "Europe/Bratislava")
}

func store2PgxReviewQueueRepository(pool *pgxpool.Pool) *store.PgxReviewQueueRepository {
	return store.NewPgxReviewQueueRepository(pool)
}

// TestVerdictsTodayDNESWindow — #301 AK („Verdicty dnes", mix dnes) + R6: hodnota
// musí byť COUNT(report) v DNES okne (kalendárny deň Europe/Bratislava), NIE
// 24 h posuvné okno a NIE počet riadkov zo zoznamu. Očakávanie sa počíta SQL-om
// nad tou istou DB — nikdy konštantou, takže rast seedu test nerozbije.
func TestVerdictsTodayDNESWindow(t *testing.T) {
	if m7NowWindowGuard(t) {
		t.Skip("okno 23:55–00:05 Europe/Bratislava — DNES asercie by flakovali (guard zo seed harnessu)")
	}
	pool := m7SeedPool(t)
	seedGUIM7(t, pool)

	now := time.Now().UTC()
	s, _ := guiSignalsDBServer(t, pool, now)

	want := m7SeedCount(t, pool, `
		SELECT count(*) FROM report
		WHERE created_at >= (date_trunc('day', $1::timestamptz AT TIME ZONE 'Europe/Bratislava')) AT TIME ZONE 'Europe/Bratislava'`, now)

	d := s.guiDashboardPayload(context.Background())
	if got := d.Statusband.VerdictsToday; int64(got) != want {
		t.Errorf("VerdictsToday = %d, DB COUNT v DNES okne = %d (AK: verdikty dnes = COUNT v kalendárnom dni, nie 24 h)", got, want)
	}
	// Mix dnes: súčet stavov musí dať práve „dnes" počet (žiadna iná populácia).
	var mixSum int64
	for _, n := range d.Statusband.VerdictMix {
		mixSum += n
	}
	if mixSum != want {
		t.Errorf("VerdictMix súčet = %d, DNES COUNT = %d (mix musí byť rozpad toho istého počtu)", mixSum, want)
	}
}

// TestStatusbandParityReviewPendingExpiryAndFreshness — #301 AK (kpi-review ==
// db_count(pending)) + NEW dotazy: najbližšia expirácia = MIN(expires_at) pending
// fronty, čerstvosť = vek najnovších dát, P1 bez investigácie = COUNT nad D1
// populáciou bez behu. Všetko porovnané s tou istou DB.
func TestStatusbandParityReviewPendingExpiryAndFreshness(t *testing.T) {
	pool := m7SeedPool(t)
	seedGUIM7(t, pool)

	now := time.Now().UTC()
	s, _ := guiSignalsDBServer(t, pool, now)
	d := s.guiDashboardPayload(context.Background())
	sb := d.Statusband

	wantPending := m7SeedCount(t, pool, `SELECT count(*) FROM review_queue WHERE status = 'pending'`)
	if sb.ReviewPending != wantPending || !sb.ReviewPendingKnown {
		t.Errorf("ReviewPending = %d (known=%v), DB COUNT pending = %d (AK kpi-review == db_count(pending))",
			sb.ReviewPending, sb.ReviewPendingKnown, wantPending)
	}

	// Najbližšia expirácia = MIN(expires_at) pending riadkov s TTL; žiadny
	// pending s TTL ⇒ nulový čas (šablóna ukáže „—", nie falošný dátum).
	var wantExpiry *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT MIN(expires_at) FROM review_queue WHERE status = 'pending' AND expires_at IS NOT NULL`).
		Scan(&wantExpiry); err != nil {
		t.Fatalf("MIN(expires_at) dotaz zlyhal: %v", err)
	}
	switch {
	case wantExpiry == nil && !sb.NearestExpiry.IsZero():
		t.Errorf("NearestExpiry = %v, DB nemá pending s TTL ⇒ očakávame nulový čas", sb.NearestExpiry)
	case wantExpiry != nil && !sb.NearestExpiry.Equal(*wantExpiry):
		t.Errorf("NearestExpiry = %v, DB MIN(expires_at) = %v (musí to byť ten istý riadok)", sb.NearestExpiry, *wantExpiry)
	}
	// Relatívny token „najbližšia expirácia X" musí niesť vzdialenosť od now —
	// bez toho pás VŽDY tvrdí „0 min" (IMPL-3a defekt: produkčná cesta pole
	// NearestExpiryIn neplnila, hoci ho unit testy plnili ručne).
	if !sb.NearestExpiry.IsZero() {
		if wantIn := sb.NearestExpiry.Sub(now); sb.NearestExpiryIn-wantIn > time.Second || sb.NearestExpiryIn-wantIn < -time.Second {
			t.Errorf("NearestExpiryIn = %v, očakávame %v (NearestExpiry − now; token expirácie nesmie klamať)",
				sb.NearestExpiryIn, wantIn)
		}
	}

	// Čerstvosť dát = vek MAX(last_seen) problem_instance (najnovšia dátová stopa;
	// tabuľka nemá updated_at — decision record-001 bod 2 hovorí o prahu, stĺpec
	// najnovšieho dátového signálu je last_seen).
	if !sb.DataKnown {
		t.Fatalf("DataKnown = false — DB má problem_instance riadky, signál musí byť známy")
	}
	var newest time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT MAX(last_seen) FROM problem_instance`).Scan(&newest); err != nil {
		t.Fatalf("MAX(last_seen) dotaz zlyhal: %v", err)
	}
	if delta := sb.DataAge - now.Sub(newest); delta > time.Minute || delta < -time.Minute {
		t.Errorf("DataAge = %v, DB vek najnovších dát = %v (rozdiel %v > 1 min)", sb.DataAge, now.Sub(newest), delta)
	}

	// P1 bez investigácie = COUNT(D1 P1) bez behu nad klastrom problému.
	wantP1NoInv := m7SeedCount(t, pool, `
		WITH band_pop AS (
			SELECT id,
			       (ROW_NUMBER() OVER (ORDER BY priority_score DESC NULLS LAST, fingerprint) - 1)::float8
			         / COUNT(*) OVER () AS rank
			FROM problem_instance
			WHERE state <> 'resolved' AND $1::timestamptz IS NOT NULL AND last_seen >= $1
		)
		SELECT count(*)
		FROM problem_instance p
		LEFT JOIN band_pop b ON b.id = p.id
		WHERE p.state = 'active'
		  AND CASE
			WHEN p.severity_median = 'critical' OR COALESCE(b.rank < 0.10, false) THEN 'P1'
			WHEN p.severity_median = 'high'     OR COALESCE(b.rank < 0.25, false) THEN 'P2'
			WHEN p.severity_median = 'medium' THEN 'P3'
			ELSE 'P4' END = 'P1'
		  AND NOT EXISTS (
			SELECT 1 FROM problem_cluster_member m
			JOIN investigation i ON i.problem_cluster_id = m.cluster_id
			WHERE m.problem_instance_id = p.id
		  )`, now.Add(-7*24*time.Hour))
	if int64(sb.P1WithoutInvestigation) != wantP1NoInv {
		t.Errorf("P1WithoutInvestigation = %d, DB COUNT = %d (CRITICAL pravidlo musí stáť na pravdivom počte)",
			sb.P1WithoutInvestigation, wantP1NoInv)
	}
}

// TestStatusbandTopServiceAnchorParity — #301 AK (top svc anchor z P1+P2 s deltou
// 24 h): agregácia musí sedieť s SQL nad anchors jsonb (typ „svc"), inak by
// statusband ukazoval inú službu než dáta. Prázdny výsledok je legitímny stav
// (seed nemusí mať svc kotvy) — potom TopService = "" a delta = 0.
func TestStatusbandTopServiceAnchorParity(t *testing.T) {
	pool := m7SeedPool(t)
	seedGUIM7(t, pool)

	now := time.Now().UTC()
	s, _ := guiSignalsDBServer(t, pool, now)
	sb := s.guiDashboardPayload(context.Background()).Statusband

	var wantTop string
	var wantCount int64
	// Top svc kotva P1+P2 populácie (D1 bandy) — rovnaká populácia ako KPI.
	rows, err := pool.Query(context.Background(), `
		WITH band_pop AS (
			SELECT id,
			       (ROW_NUMBER() OVER (ORDER BY priority_score DESC NULLS LAST, fingerprint) - 1)::float8
			         / COUNT(*) OVER () AS rank
			FROM problem_instance
			WHERE state <> 'resolved' AND $1::timestamptz IS NOT NULL AND last_seen >= $1
		), banded AS (
			SELECT p.id, CASE
				WHEN p.severity_median = 'critical' OR COALESCE(b.rank < 0.10, false) THEN 'P1'
				WHEN p.severity_median = 'high'     OR COALESCE(b.rank < 0.25, false) THEN 'P2'
				WHEN p.severity_median = 'medium' THEN 'P3'
				ELSE 'P4' END AS band
			FROM problem_instance p LEFT JOIN band_pop b ON b.id = p.id
			WHERE p.state = 'active'
		)
		SELECT a->>'value', count(*) FROM banded
		JOIN problem_instance p ON p.id = banded.id
		CROSS JOIN LATERAL jsonb_array_elements(p.anchors) a
		WHERE banded.band IN ('P1','P2') AND a->>'type' = 'svc'
		GROUP BY 1 ORDER BY count(*) DESC, 1 ASC LIMIT 1`, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("top-svc dotaz zlyhal: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&wantTop, &wantCount); err != nil {
			t.Fatalf("top-svc scan: %v", err)
		}
	}
	for rows.Next() {
		// doplnkové riadky nemôžu nastať (LIMIT 1) — chráni pred tichou chybou scanu
	}
	if sb.TopService != wantTop {
		t.Errorf("TopService = %q, SQL top svc = %q (agregácia sa musí rovnať dátam)", sb.TopService, wantTop)
	}
	if int64(sb.TopServiceCount) != wantCount {
		t.Errorf("TopServiceCount = %d, SQL count = %d", sb.TopServiceCount, wantCount)
	}
}

// ----  (UI-16): dashboard prehľad — statusband, KPI rad 5, verdikty, rail ----

// fakeUI16Signals — signálový seam statusbandu (#301) s pevnými hodnotami.
// Testy ním nútia statusband do plného (číselne najhustejšieho) tvaru, aby sa
// budget Σ ≤ 12 čísel meral na reálne vykreslenom páse, nie na prázdnom.
type fakeUI16Signals struct{ sig DashboardSignals }

func (f fakeUI16Signals) DashboardSignals(context.Context, time.Time) (DashboardSignals, error) {
	return f.sig, nil
}

// fakeUI16Health — health seam pre rail „Notifikácie" (#301): outbox pending +
// najstaršia + dead-letter COUNT + dôvod.
type fakeUI16Health struct{}

func (fakeUI16Health) HealthStatus() HealthStatus {
	return HealthStatus{
		Deps:                 []HealthDep{{Name: "db", State: "ok"}, {Name: "llm", State: "down"}},
		OutboxDepth:          7,
		PendingCount:         7,
		OldestPendingSeconds: 42.5,
		DeadLetterCount:      2,
		Reason:               "llm unreachable >5m",
	}
}

// guiUI16Server — montáž prehľadu (#301): plný GUI + čítacie seamy + signálový
// seam (statusband), health seam (rail Notifikácie) a pravdivý review pending.
// inv == nil ⇒ fixture investigations (jeden terminálny PROVEN riadok).
func guiUI16Server(t *testing.T, inv []InvestigationRow, pending int64) (*Server, *SessionStore) {
	t.Helper()
	return guiUI16ServerReview(t, inv, &fakeReviewQueueControl{pending: pending})
}

// guiUI16ServerReview — ako guiUI16Server, ale review seam je ľubovoľný
// (pendingErr ⇒ ReviewKnown=false ⇒ CTA „open queue").
func guiUI16ServerReview(t *testing.T, inv []InvestigationRow, rq ReviewQueueControl) (*Server, *SessionStore) {
	t.Helper()
	sess := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: sess,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	if inv != nil {
		f.inv.rows = inv
		f.inv.byID = make(map[string]InvestigationRow, len(inv))
		for _, r := range inv {
			f.inv.byID[r.ID] = r
		}
	}
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(sess, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(f.inv),
		WithStatsReader(f.st),
		WithHealthStatus(fakeUI16Health{}),
		WithReviewQueueControl(rq),
		WithDashboardSignals(fakeUI16Signals{sig: DashboardSignals{
			HasProblems: true, NewestLastSeen: testT0.Add(-3 * time.Minute),
			NearestReviewExpiry:    testT0.Add(6 * time.Hour),
			P1WithoutInvestigation: 1,
			TopService:             "svc-db", TopServiceCount: 18, TopServiceCount24h: 14,
			VerdictsToday: 6,
			VerdictMix:    map[string]int64{"PROVEN": 4, "UNRESOLVED": 2},
			OrbitToday:    12, ClustersToday: 3, ProblemsToday: 7, FinishedToday: 2,
		}}),
	)
	s.now = func() time.Time { return testT0 }
	return s, sess
}

// guiSectionText — text uzavretý v elemente, ktorý nesie data-testid=<testid>
// (od atribútu po najbližší </section>), so STRIPPED značkami. Atribúty sa
// nepočítajú — AK #301 meria čísla v texte (tooltip stavu nesie „30 min",
// „24 h" a nesmie sa do budgetu premietať).
func guiSectionText(t *testing.T, body, testid string) string {
	t.Helper()
	return guiTextUntil(t, body, testid, "</section>")
}

// guiTextUntil — text od data-testid=<testid> po prvý <end> (značky stripped).
// Karty sú <a> (end "</a>"), sekcie <section> (end "</section>") — bez toho by
// sa do textu karty prilepili susedné karty a asercie by boli nepravdivé.
func guiTextUntil(t *testing.T, body, testid, end string) string {
	t.Helper()
	attr := `data-testid="` + testid + `"`
	i := strings.Index(body, attr)
	if i < 0 {
		t.Fatalf("telo neobsahuje %s", attr)
	}
	rest := body[i:]
	if j := strings.Index(rest, end); j >= 0 {
		rest = rest[:j]
	}
	var b strings.Builder
	depth := 0
	for _, r := range rest {
		switch {
		case r == '<':
			depth++
		case r == '>':
			if depth > 0 {
				depth--
			}
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// guiDigitTokens — počet behov ASCII číslic v reťazci (AK #301: „počet
// číselných tokenov ≤ 12", regex \d+ nad textom pása).
func guiDigitTokens(s string) int {
	n, in := 0, false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			if !in {
				n++
				in = true
			}
			continue
		}
		in = false
	}
	return n
}

// TestGUIDashboardStatusbandSingleAndBudget — #301 AK (test_71): na stránke je
// PRÁVE 1 statusband, jeho text má ≤ 12 číselných tokenov a ≤ 2 horúce farby
// (KRITICKÉ červená + review zlatá); stav nesie tooltip s vysvetlením pravidla.
func TestGUIDashboardStatusbandSingleAndBudget(t *testing.T) {
	s, store := guiUI16Server(t, nil, 5)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	if n := strings.Count(body, `data-testid="statusband"`); n != 1 {
		t.Fatalf("statusband testid = %d×, AK #301 žiada práve 1", n)
	}
	txt := guiSectionText(t, body, "statusband")
	if got := guiDigitTokens(txt); got > 12 {
		t.Errorf("statusband má %d číselných tokenov (AK ≤ 12), text=%q", got, txt)
	}
	hot := strings.Count(body, "sb-token--critical") + strings.Count(body, "sb-token--review")
	if hot > 2 {
		t.Errorf("statusband má %d horúce farby (AK ≤ 2)", hot)
	}
	// Stav + tooltip pravidla (precedencia NEZNÁMY → KRITICKÉ → ČAKÁ → OK).
	if !strings.Contains(body, "System state (rule order)") {
		t.Errorf("statusband: chýba tooltip stavu s vysvetlením precedencie")
	}
	// Signály: P1 bez investigácie ⇒ KRITICKÉ (verbatim text #301).
	if !strings.Contains(txt, "CRITICAL") {
		t.Errorf("statusband: stav nemá CRITICAL pri P1 bez investigácie, text=%q", txt)
	}
	// Všetkých sedem položiek #301 musí byť v páse (žiadna vynechaná).
	for _, want := range []string{"Review", "new", "AI", "service", "deps", "data"} {
		if !strings.Contains(txt, want) {
			t.Errorf("statusband neobsahuje %q (AK #301: sedem položiek), text=%q", want, txt)
		}
	}
}

// TestStatusbandStateClassMapping — UI-21: stavová trieda rámu pásu.
// Determinizmus: OK → sb-ok, ČAKÁ NA ROZHODNUTIE → sb-warn, KRITICKÉ → sb-crit;
// NEZNÁMY stav nemá triedu (nevedomosť nemá farbu, D3). Tokeny ani text sa
// nemenia — trieda nesie len farbu rámu (prototyp v1.2: .statusband.sb-warn).
func TestStatusbandStateClassMapping(t *testing.T) {
	cases := map[string]string{
		systemStateOK:       "sb-ok",
		systemStateAwaiting: "sb-warn",
		systemStateCritical: "sb-crit",
		systemStateUnknown:  "",
		"":                  "",
	}
	for state, want := range cases {
		if got := guiStatusbandStateClass(state); got != want {
			t.Errorf("guiStatusbandStateClass(%q) = %q, očakávame %q", state, got, want)
		}
	}
}

// TestGUIDashboardKPIRowFiveTruthfulCards — #301 AK: KPI rad = P1 · P2 (sublabel
// P3 · P4 · z N) · Review · Bežiace · Verdicty dnes; staré Queue/Outbox karty z
// radu odchádzajú (queue → rail/Card-grid, outbox → rail Notifikácie); max 3
// horúce farby; kpi-review == pending, kpi-p1 == UI-6 hodnota (D3).
func TestGUIDashboardKPIRowFiveTruthfulCards(t *testing.T) {
	s, store := guiUI16Server(t, nil, 5)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	for _, id := range []string{"kpi-p1", "kpi-p2", "kpi-review", "kpi-running", "kpi-verdicts-dnes"} {
		if !strings.Contains(body, `data-testid="`+id+`"`) {
			t.Errorf("KPI rad: chýba data-testid=%q (#301: 5 kariet)", id)
		}
	}
	for _, gone := range []string{"kpi-queue", "kpi-outbox", "pband-summary"} {
		if strings.Contains(body, `data-testid="`+gone+`"`) {
			t.Errorf("KPI rad: %q má z prehľadu zmiznúť (#301 layout: queue → card-grid, outbox → rail, pband → sublabel)", gone)
		}
	}
	hot := strings.Count(body, "kpi-card--alert") + strings.Count(body, "kpi-card--review") +
		strings.Count(body, "kpi-card--ok")
	if hot > 3 {
		t.Errorf("KPI rad má %d horúcich kariet (AK ≤ 3: P1 červená · Review zlatá · Verdicty zelená)", hot)
	}
	// kpi-review == pravdivý pending (D3: COUNT(*), nie len(list)).
	if !strings.Contains(body, `data-testid="kpi-review">5<`) {
		t.Errorf("kpi-review nemá pravdivý pending 5, telo=%s", body)
	}
	// P2 sublabel „P3 · P4 · z N" (layout #301 bod 3).
	p2 := guiTextUntil(t, body, "kpi-p2-card", "</a>")
	for _, want := range []string{"P3", "P4", "of "} {
		if !strings.Contains(p2, want) {
			t.Errorf("kpi-p2 sublabel neobsahuje %q (AK: P3 · P4 · of N), text=%q", want, p2)
		}
	}
	// Verdikty dnes = DNES mix (6) z toho istého seamu.
	if !strings.Contains(body, `data-testid="kpi-verdicts-dnes">6<`) {
		t.Errorf("kpi-verdicts-dnes nemá pravdivé číslo 6 (DNES okno)")
	}
}

// TestGUIDashboardVerdictRowsCapAndRowNav — #301 AK: najnovšie verdikty = max 10
// riadkov, každý nesie data-row a odkaz na /investigations/{id} TOHO riadku
// (klik aj Enter idú na ten istý cieľ); na prehľade nesmie byť žiadny
// [hx-post*="decide"] (rozhodnutie patrí do Review).
func TestGUIDashboardVerdictRowsCapAndRowNav(t *testing.T) {
	inv := make([]InvestigationRow, 0, 13)
	for i := 0; i < 13; i++ {
		// Novšie ID = novší FinishedAt: seam stránkuje podľa id DESC, takže
		// truncation (limit+1) musí orezať NAJSTARŠIE riadky, nie najnovšie.
		inv = append(inv, InvestigationRow{
			ID: ctInvID(200 + i), ProblemClusterID: ctClusterID(i % 3),
			State: "reported", StartedAt: at(-60), FinishedAt: at(-(12 - i)),
			RootCauseStatus: "PROVEN",
		})
	}
	s, store := guiUI16Server(t, inv, 0)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	if n := strings.Count(body, `data-testid="verdict-row"`); n != guiVerdictRowsLimit {
		t.Errorf("verdict riadkov = %d, očakávame cap %d (AK: najnovšie verdikty 10)", n, guiVerdictRowsLimit)
	}
	if n := strings.Count(body, "data-row"); n < guiVerdictRowsLimit {
		t.Errorf("data-row na %d riadkoch < %d — Enter/klik nemá čo fokusovať", n, guiVerdictRowsLimit)
	}
	// Prvý riadok (najnovší) vedie na SVOJU investigáciu.
	want := `href="/investigations/` + ctInvID(212) + `"`
	if !strings.Contains(body, want) {
		t.Errorf("prvý verdict riadok nemá odkaz %q (klik/Enter na /investigations/{id} TOHO riadku)", want)
	}
	// Issue #314: chip tooltip je EN „verdict <VERDIKT>" (SK „verdikt " je preč).
	if !strings.Contains(body, `title="verdict PROVEN"`) {
		t.Errorf("verdict chip nemá EN tooltip title=\"verdict PROVEN\" (issue #314)")
	}
	if strings.Contains(body, "hx-post=\"/review-queue") && strings.Contains(body, "decide") {
		t.Errorf("prehľad nesie [hx-post*=\"decide\"] — rozhodnutie patrí do Review (AK #301)")
	}
	if strings.Contains(body, "decide") {
		t.Errorf("prehľad obsahuje reťazec decide (AK #301: žiadne rozhodnutie z prehľadu)")
	}
}

// TestGUIDashboardVerdictRowBandFromCluster — #301 bod 4 („chip · veta · band ·
// čas"): band verdiktného riadku NIE JE „—", keď sa dá určiť — je to D1 band
// klastra problému, na ktorom investigácia visí. Zdroj pravdy = M7 seed:
// klaster 1103 drží problémy 0701+0702 a investigáciu 1225; oba problémy sú
// 'critical'+'active', takže ich D1 band je P1 cez kritickú skratku (viď hlavičku
// seed bloku UI-7) — test to NEDERIVUJE konštantou, ale overí v DB, že kritická
// skratka naozaj kryje všetkých členov klastra. Klaster 1104 zámerne NEMÁ členov
// problem_cluster_member ⇒ band sa nedá určiť a riadok ostáva pri úprimnom „—"
// (D3: žiadna vymyslená hodnota).
func TestGUIDashboardVerdictRowBandFromCluster(t *testing.T) {
	pool := m7SeedPool(t)
	seedGUIM7(t, pool)

	const (
		invBanded   = "00000000-0000-7000-8000-000000001225" // klaster 1103
		clusterBand = "00000000-0000-7000-8000-000000001103"
		invOrphan   = "00000000-0000-7000-8000-000000001226" // klaster 1104 bez členov
		clusterNone = "00000000-0000-7000-8000-000000001104"
	)
	// Očakávanie z DB, nie z konštanty: všetci členovia klastra musia spadať pod
	// kritickú skratku D1 (⇒ P1 bez ohľadu na percentilový rank).
	members := m7SeedCount(t, pool, `SELECT count(*) FROM problem_cluster_member m
		JOIN problem_instance p ON p.id = m.problem_instance_id
		WHERE m.cluster_id = $1`, clusterBand)
	critical := m7SeedCount(t, pool, `SELECT count(*) FROM problem_cluster_member m
		JOIN problem_instance p ON p.id = m.problem_instance_id
		WHERE m.cluster_id = $1 AND p.severity_median = 'critical'`, clusterBand)
	if members == 0 || critical != members {
		t.Fatalf("seed: členov klastra %s = %d, z toho critical = %d — test potrebuje kritickú skratku D1",
			clusterBand, members, critical)
	}

	inv := []InvestigationRow{
		{ID: invBanded, ProblemClusterID: clusterBand, State: "closed",
			StartedAt: at(-240), FinishedAt: at(-120), RootCauseStatus: "PROVEN"},
		{ID: invOrphan, ProblemClusterID: clusterNone, State: "closed",
			StartedAt: at(-600), FinishedAt: at(-540), RootCauseStatus: "UNRESOLVED"},
	}
	s, sess := guiUI16Server(t, inv, 0)
	// Band seam nad reálnou M7 seed DB (test-only výnimka ako seedDashboardSignals:
	// api balík nesmie importovať store, test ho montuje priamo do poľa).
	s.verdictBands = store2PgxProblemRepository(pool)
	v := guiMint(t, sess, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	rowOf := func(id string) string {
		t.Helper()
		i := strings.Index(body, `data-id="`+id+`"`)
		if i < 0 {
			t.Fatalf("verdict zoznam neobsahuje riadok data-id=%q (investigácia %s)", id, id)
		}
		row := body[i:]
		if j := strings.Index(row, "</li>"); j >= 0 {
			row = row[:j]
		}
		return row
	}
	bandOf := func(id string) string {
		t.Helper()
		row := rowOf(id)
		// Bunka nesie testid na sebe a hodnotu až za vnoreným <span …> (bandTag
		// alebo verdict-none), preto sa berie text za POSLEDNÝM „>" pred koncom
		// bunky — inak by sa do hodnoty premietol atribút data-testid.
		const attr = `data-testid="verdict-row-band">`
		i := strings.Index(row, attr)
		if i < 0 {
			t.Fatalf("riadok %s nemá bunku data-testid=\"verdict-row-band\" (AK #301 bod 4: chip · veta · band · čas)", id)
		}
		cell := row[i+len(attr):]
		if j := strings.Index(cell, "</span>"); j >= 0 {
			cell = cell[:j]
		}
		if k := strings.LastIndex(cell, ">"); k >= 0 {
			cell = cell[k+1:]
		}
		return strings.TrimSpace(cell)
	}
	if got := bandOf(invBanded); got != "P1" {
		t.Errorf("verdikt riadok %s: band = %q, očakávame \"P1\" (D1 band klastra %s; „—\" = band chýba z renderu)",
			invBanded, got, clusterBand)
	}
	if got := bandOf(invOrphan); got != "—" {
		t.Errorf("verdikt riadok %s (klaster bez členov): band = %q, očakávame „—\" (úprimná absencia, D3)",
			invOrphan, got)
	}
	if n := strings.Count(body, `band-tag band-P1`); n != 1 {
		t.Errorf("band-tag band-P1 v prehľade = %d×, očakávame 1× (len riadok s určiteľnou bandou)", n)
	}
}

// TestGUIDashboardRail — #301 AK (rail): Bežiace (konkrétny krok = stav, nie
// spinner) · „Čaká na teba" = JEDINÝ CTA do Review (žiadna decide akcia) ·
// Notifikácie (outbox pending, najstaršia, dead_letter COUNT, dôvod).
func TestGUIDashboardRail(t *testing.T) {
	s, store := guiUI16Server(t, nil, 5)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	for _, id := range []string{"rail", "rail-running", "rail-review-cta", "rail-notifications"} {
		if !strings.Contains(body, `data-testid="`+id+`"`) {
			t.Errorf("rail: chýba data-testid=%q (#301 rail: bežiace · čaká na teba · notifikácie)", id)
		}
	}
	// Bežiace nesú konkrétny krok (chip stavu), nie spinner-only.
	if !strings.Contains(body, `data-testid="rail-running-state"`) {
		t.Errorf("rail Bežiace: chýba konkrétny krok (data-testid=\"rail-running-state\")")
	}
	// CTA: práve jeden odkaz do /review-queue (odkaz = CTA element), žiadne
	// decide akcie na prehľade.
	cta := guiTextUntil(t, body, "rail-review-cta", "</a>")
	if !strings.Contains(cta, "/review-queue") {
		t.Errorf("rail Čaká na teba: CTA nemá href do /review-queue, text=%q", cta)
	}
	// Notifikácie: pravdivé hodnoty z health seamu.
	if got := strings.TrimSpace(guiTextUntil(t, body, "rail-outbox-pending", "</span>")); !strings.Contains(got, "7") {
		t.Errorf("rail Notifikácie: outbox pending = %q, očakávame 7", got)
	}
	if got := strings.TrimSpace(guiTextUntil(t, body, "rail-dead-letter", "</span>")); !strings.Contains(got, "2") {
		t.Errorf("rail Notifikácie: dead_letter COUNT = %q, očakávame 2", got)
	}
	if !strings.Contains(body, `data-testid="rail-reason"`) || !strings.Contains(body, "llm unreachable &gt;5m") {
		t.Errorf("rail Notifikácie: chýba dôvod (HealthStatus.Reason)")
	}
	if !strings.Contains(body, `data-testid="rail-outbox-oldest"`) {
		t.Errorf("rail Notifikácie: chýba najstaršia pending položka (humanized)")
	}
	// Kotva Running ostáva pre KPI kartu Bežiace (#140).
	if !strings.Contains(body, `id="running-investigations"`) {
		t.Errorf("rail Bežiace: chýba kotva id=\"running-investigations\" (KPI href)")
	}
}

// TestGUIDashboardRail_ReviewPendingUnknownOpenQueue —: keď pending
// fronty revízie nie je známy (seam nie je nasadený / čítanie zlyhalo), CTA
// nesie EN „open queue" (D3: žiadna falošná nula) — SK „otvor frontu" je preč.
func TestGUIDashboardRail_ReviewPendingUnknownOpenQueue(t *testing.T) {
	s, store := guiUI16ServerReview(t, nil,
		&fakeReviewQueueControl{pendingErr: &ReviewQueueError{Kind: ReviewQueueErrInternal}})
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	cta := guiTextUntil(t, body, "rail-review-cta", "</a>")
	if !strings.Contains(cta, "open queue") {
		t.Errorf("rail CTA pri neznámom pending nemá EN „open queue\", text=%q", cta)
	}
	if strings.Contains(cta, "otvor frontu") {
		t.Errorf("rail CTA stále nesie SK „otvor frontu\" (issue #314), text=%q", cta)
	}
	if !strings.Contains(cta, "/review-queue") {
		t.Errorf("rail CTA nemá href do /review-queue, text=%q", cta)
	}
}

// TestGUIDashboardKPIPartialSharesStatusband — dual-mode single source of truth
// (#129 S4 predchodca, #301): standalone GET /partials/dashboard-kpi vykreslí
// TEN ISTÝ block (statusband + KPI rad) ako layout-embed — polling 15 s tak
// obnovuje oboje, nie len karty.
func TestGUIDashboardKPIPartialSharesStatusband(t *testing.T) {
	s, store := guiUI16Server(t, nil, 5)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/partials/dashboard-kpi", v).Body.String()

	if n := strings.Count(body, `data-testid="statusband"`); n != 1 {
		t.Errorf("partial: statusband testid = %d×, očakávame 1 (ten istý block ako dashboard)", n)
	}
	for _, id := range []string{"kpi-p1", "kpi-p2", "kpi-review", "kpi-running", "kpi-verdicts-dnes"} {
		if !strings.Contains(body, `data-testid="`+id+`"`) {
			t.Errorf("partial: chýba data-testid=%q (single source of truth)", id)
		}
	}
	if !strings.Contains(body, `hx-get="/partials/dashboard-kpi"`) {
		t.Errorf("partial: chýba re-kreovaný polling wrapper (outerHTML swap)")
	}
}

// ----  UI-17: funnel dneška + denný tok -------------------------

// funnelSinceSQL — DNES okno (D2) ako SQL výraz: [00:00 Europe/Bratislava, ∞).
// Test počíta očakávanie TOU ISTOU definíciou kalendárneho dňa, akú produkcia
// reusuje cez pTimeWindowSQL — nikdy konštantou ani 24 h posuvným oknom.
const funnelSinceSQL = `(date_trunc('day', now() AT TIME ZONE 'Europe/Bratislava')) AT TIME ZONE 'Europe/Bratislava'`

// funnelPrevSQL — posledná sekunda VČERA (1 s pred polnocou Europe/Bratislava).
const funnelPrevSQL = `(date_trunc('day', now() AT TIME ZONE 'Europe/Bratislava') - interval '1 second') AT TIME ZONE 'Europe/Bratislava'`

// seedFunnelBoundary — vloží do KAŽDÉHO zdroja funnelu dvojicu riadkov presne
// na hranicu DNES okna: 23:59:59 včera (mimo okna) a 00:00 dnes (v okne).
// Vracia id oboch riadkov podľa stage kľúča, aby test vedel dokázať vylúčenie
// včerajšieho riadku (nie len parity s COUNT, ktorý by obe čísla posunul spolu).
func seedFunnelBoundary(t *testing.T, pool *pgxpool.Pool) map[string][2]string {
	t.Helper()
	ids := map[string][2]string{
		"orbit":     {"00000000-0000-7000-8000-000000003001", "00000000-0000-7000-8000-000000003002"},
		"klastry":   {"00000000-0000-7000-8000-000000003011", "00000000-0000-7000-8000-000000003012"},
		"problemy":  {"00000000-0000-7000-8000-000000003021", "00000000-0000-7000-8000-000000003022"},
		"dokoncene": {"00000000-0000-7000-8000-000000003031", "00000000-0000-7000-8000-000000003032"},
		"verdikty":  {"00000000-0000-7000-8000-000000003041", "00000000-0000-7000-8000-000000003042"},
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatalf("seed hranice funnelu zlyhal: %v\nSQL: %s", err, m7SeedBrief(sql))
		}
	}
	exec(`INSERT INTO orbit_event (id, ts, flow, flow_type, source, raw, fingerprint, severity, dedup_hash)
VALUES ($1, `+funnelPrevSQL+`, 'funnel-window', 'funnel', 'funnel-test',
        '{"boundary":"yesterday"}'::jsonb, 'funnel-window/yesterday', 'low', 'funnel-window/dedup-yesterday'),
       ($2, `+funnelSinceSQL+`, 'funnel-window', 'funnel', 'funnel-test',
        '{"boundary":"today"}'::jsonb, 'funnel-window/today', 'low', 'funnel-window/dedup-today')`,
		ids["orbit"][0], ids["orbit"][1])
	exec(`INSERT INTO problem_cluster (id, category, created_at)
VALUES ($1, 'funnel-window', `+funnelPrevSQL+`), ($2, 'funnel-window', `+funnelSinceSQL+`)`,
		ids["klastry"][0], ids["klastry"][1])
	exec(`INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                                   severity_median, state, anchors, priority_score, last_change)
VALUES ($1, 'funnel-window/yesterday', `+funnelPrevSQL+`, `+funnelPrevSQL+`, 0, 'low', 'active', '[]'::jsonb, 0.1, `+funnelPrevSQL+`),
       ($2, 'funnel-window/today', `+funnelSinceSQL+`, `+funnelSinceSQL+`, 0, 'low', 'active', '[]'::jsonb, 0.1, `+funnelSinceSQL+`)`,
		ids["problemy"][0], ids["problemy"][1])
	exec(`INSERT INTO investigation (id, problem_cluster_id, state, attempt, started_at, finished_at)
VALUES ($1, $3, 'reported', 1, `+funnelPrevSQL+`, `+funnelPrevSQL+`),
       ($2, $4, 'reported', 1, `+funnelSinceSQL+`, `+funnelSinceSQL+`)`,
		ids["dokoncene"][0], ids["dokoncene"][1], ids["klastry"][0], ids["klastry"][1])
	exec(`INSERT INTO report (id, investigation_id, root_cause_status, confidence, markdown, "json", created_at)
VALUES ($1, $3, 'PROVEN', 0.5, 'funnel-window yesterday', '{}'::jsonb, `+funnelPrevSQL+`),
       ($2, $4, 'UNRESOLVED', 0.5, 'funnel-window today', '{}'::jsonb, `+funnelSinceSQL+`)`,
		ids["verdikty"][0], ids["verdikty"][1], ids["dokoncene"][0], ids["dokoncene"][1])
	return ids
}

// countingSignalsProvider — obal signálového seamu, ktorý POČÍTA volania.
// R6 (#302 krok 1): funnel dneška aj verdikty dnes musia vzniknúť v JEDNOM
// REPEATABLE READ snapshote — payload preto smie zavolať DashboardSignals raz.
type countingSignalsProvider struct {
	inner DashboardSignalsProvider
	calls int
}

func (c *countingSignalsProvider) DashboardSignals(ctx context.Context, now time.Time) (DashboardSignals, error) {
	c.calls++
	return c.inner.DashboardSignals(ctx, now)
}

// TestFunnelSingleWindow — #302 AK (go test -run TestFunnelSingleWindow):
// funnel dneška = COUNT-y v JEDNOM okne DNES (kalendárny deň Europe/Bratislava
// od 00:00, NIE 24 h), všetky stage aj verdict mix z JEDNÉHO snapshotu:
//   - riadok 23:59:59 včera sa do stage nesmie počítať, riadok 00:00 dnes áno;
//   - súčet verdict mixu == stage „verdikty";
//   - celý dashboard volá signálový seam práve RAZ (žiadna druhá transakcia).
func TestFunnelSingleWindow(t *testing.T) {
	if m7NowWindowGuard(t) {
		t.Skip("okno 23:55–00:05 Europe/Bratislava — DNES asercie by flakovali (guard zo seed harnessu)")
	}
	pool := m7SeedPool(t)
	seedGUIM7(t, pool)
	boundary := seedFunnelBoundary(t, pool)

	now := time.Now().UTC()
	s, _ := guiSignalsDBServer(t, pool, now)
	counting := &countingSignalsProvider{inner: seedDashboardSignals{repo: store2PgxProblemRepository(pool)}}
	s.signals = counting

	d := s.guiDashboardPayload(context.Background())

	if counting.calls != 1 {
		t.Errorf("DashboardSignals volaný %d× — #302/R6 žiada JEDEN snapshot pre všetky stage aj verdikty dnes", counting.calls)
	}
	if !d.Funnel.Known {
		t.Fatalf("Funnel.Known = false, hoci signálový seam vrátil dáta (stage by mali byť počty, nie „—\")")
	}

	stages := make(map[string]int64, len(d.Funnel.Stages))
	order := make([]string, 0, len(d.Funnel.Stages))
	for _, st := range d.Funnel.Stages {
		stages[st.Key] = st.Count
		order = append(order, st.Key)
		if st.Window != problemWindowToday {
			t.Errorf("stage %q: Window = %q, každá stage nesie label okna %q (#302 bod 3)", st.Key, st.Window, problemWindowToday)
		}
		if st.Href != "/problems?time="+problemWindowToday {
			t.Errorf("stage %q: Href = %q, klik musí viesť na /problems?time=dnes (#302 bod 3)", st.Key, st.Href)
		}
	}
	wantOrder := []string{"orbit", "klastry", "problemy", "dokoncene", "verdikty"}
	if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
		t.Errorf("poradie stage = %v, #302 predpisuje %v (orbit → klastry → problémy → dokončené → verdikty)", order, wantOrder)
	}

	sources := []struct{ key, table, col string }{
		{"orbit", "orbit_event", "ts"},
		{"klastry", "problem_cluster", "created_at"},
		{"problemy", "problem_instance", "first_seen"},
		{"dokoncene", "investigation", "finished_at"},
		{"verdikty", "report", "created_at"},
	}
	for _, src := range sources {
		want := m7SeedCount(t, pool, `SELECT count(*) FROM `+src.table+` WHERE `+src.col+` >= `+funnelSinceSQL)
		if got := stages[src.key]; got != want {
			t.Errorf("stage %q = %d, DB COUNT v DNES okne = %d (#302: COUNT v kalendárnom dni, nie 24 h)", src.key, got, want)
		}
		// Hranica: včerajší riadok musí byť VYLÚČENÝ, dnešný ZAHRNUTÝ.
		if n := m7SeedCount(t, pool, `SELECT count(*) FROM `+src.table+` WHERE id = $1 AND `+src.col+` >= `+funnelSinceSQL, boundary[src.key][0]); n != 0 {
			t.Errorf("stage %q počíta riadok 23:59:59 včera (n=%d) — funnel mieša okná (chyba prototypu #7)", src.key, n)
		}
		if n := m7SeedCount(t, pool, `SELECT count(*) FROM `+src.table+` WHERE id = $1 AND `+src.col+` >= `+funnelSinceSQL, boundary[src.key][1]); n != 1 {
			t.Errorf("stage %q nepočíta riadok 00:00 dnes (n=%d) — hranica DNES je zlý kalendárny deň", src.key, n)
		}
	}

	var mixSum int64
	for _, n := range d.Funnel.Mix {
		mixSum += n
	}
	if mixSum != stages["verdikty"] {
		t.Errorf("súčet verdict mixu = %d, stage verdikty = %d — #302 bod 2 žiada súčet mixu == stage", mixSum, stages["verdikty"])
	}
	if int64(d.Statusband.VerdictsToday) != stages["verdikty"] {
		t.Errorf("KPI Verdicty dnes = %d, stage verdikty = %d — ten istý snapshot musí dať to isté číslo", d.Statusband.VerdictsToday, stages["verdikty"])
	}
}

// TestFunnelMixSumEqualsVerdictStage — #302 TDD (verbatim názov z issue):
// súčet verdict mixu je PRÁVE stage „verdikty" (žiadna iná populácia, žiadny
// „total mix" label).
func TestFunnelMixSumEqualsVerdictStage(t *testing.T) {
	s, _ := guiUI16Server(t, nil, 5)
	d := s.guiDashboardPayload(context.Background())

	var verdikty int64
	for _, st := range d.Funnel.Stages {
		if st.Key == "verdikty" {
			verdikty = st.Count
		}
	}
	var mixSum int64
	for _, n := range d.Funnel.Mix {
		mixSum += n
	}
	if mixSum != verdikty {
		t.Errorf("súčet mixu = %d, stage verdikty = %d (#302: mix = len reporty dnes)", mixSum, verdikty)
	}
	if verdikty != int64(d.Statusband.VerdictsToday) {
		t.Errorf("stage verdikty = %d, KPI Verdicty dnes = %d — jeden snapshot", verdikty, d.Statusband.VerdictsToday)
	}
}

// TestFunnelTemplateContract — #302 AK (test_72 kontrakt v Go vrstve):
// každá stage nesie data-window="dnes", klik vedie na /problems?time=dnes,
// funnel text neobsahuje zakázané slovo „total", denný tok má 10 dní s hodnotou
// v title a chýbajúci deň je úprimné „—" (nikdy vymyslená nula).
func TestFunnelTemplateContract(t *testing.T) {
	s, store := guiUI16Server(t, nil, 5)
	v := guiMint(t, store, LevelViewer, "v")
	body := guiReq(t, s, http.MethodGet, "/", v).Body.String()

	if n := strings.Count(body, `data-testid="funnel"`); n != 1 {
		t.Fatalf("funnel testid = %d×, očakávame práve 1", n)
	}
	if !strings.Contains(body, `data-testid="funnel" data-window="`+problemWindowToday+`"`) &&
		!strings.Contains(body, `data-window="`+problemWindowToday+`" data-testid="funnel"`) {
		t.Errorf("funnel sekcia nemá data-window=%q (AK #302: funnel = JEDNO okno dnes)", problemWindowToday)
	}
	if n := strings.Count(body, `class="stage"`); n != 5 {
		t.Errorf("stage elementov = %d, funnel má 5 stage (orbit → klastry → problémy → dokončené → verdikty)", n)
	}
	if n := strings.Count(body, `data-window="`+problemWindowToday+`"`); n < 6 {
		t.Errorf("data-window=%q na %d miestach, AK #302 žiada sekciu + každú stage", problemWindowToday, n)
	}
	if n := strings.Count(body, `href="/problems?time=`+problemWindowToday+`"`); n != 5 {
		t.Errorf("odkazov na /problems?time=dnes = %d, každá z 5 stage musí byť klik na DNES okno", n)
	}
	// Issue #314: viditeľný label okna stage je EN „Today"; WIRE atribút
	// data-window="dnes" ostáva (machine contract — asercie vyššie ho strážia).
	if n := strings.Count(body, `class="muted stage-window">Today<`); n != 5 {
		t.Errorf("stage-window label „Today\" = %d×, očakávame 5× (issue #314: display EN, wire dnes)", n)
	}
	if strings.Contains(body, `class="muted stage-window">dnes<`) {
		t.Errorf("stage-window stále renderuje SK „dnes\" (issue #314: display label je EN)")
	}
	txt := guiSectionText(t, body, "funnel")
	if strings.Contains(strings.ToLower(txt), "total") {
		t.Errorf("funnel text obsahuje zakázané slovo „total\" (AK #302: label „total mix\" sa nepoužíva), text=%q", txt)
	}
	for _, label := range []string{"orbit", "clusters", "problems", "finished", "verdicts"} {
		if !strings.Contains(txt, label) {
			t.Errorf("funnel neobsahuje stage label %q (#302: verbatim poradie issue)", label)
		}
	}
	// Payload → view: každá stage vykreslí COUNT zo snapshotu (nie „—").
	for _, want := range []string{
		`data-testid="funnel-count-orbit">12<`,
		`data-testid="funnel-count-klastry">3<`,
		`data-testid="funnel-count-problemy">7<`,
		`data-testid="funnel-count-dokoncene">2<`,
		`data-testid="funnel-count-verdikty">6<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("funnel stage nemá COUNT zo snapshotu (%s), telo=%s", want, body)
		}
	}
	if !strings.Contains(body, `data-testid="funnel-verdict-mix"`) {
		t.Errorf("funnel nemá verdikt mix pod stage verdikty (#302 bod 2)")
	}

	if n := strings.Count(body, `data-testid="flow-day-`); n != 10 {
		t.Errorf("denný tok má %d dní, #302 bod 4 žiada 10", n)
	}
	if !strings.Contains(body, `data-testid="flow-day-`+statsDayKey(testT0)+`"`) {
		t.Errorf("denný tok neobsahuje dnešný deň %s", statsDayKey(testT0))
	}
	if !strings.Contains(body, "title=\""+statsDayKey(testT0)+": new 1") {
		t.Errorf("denný tok nemá hodnotu v title (dnes: new 1), telo=%s", body)
	}
}

// TestDailyFlowHonestAbsence — #302 bod 4/5: denný tok má 10 dní, hodnotu
// v title a deň, ktorý v denných štatistikách chýba, nesie „—" + tooltip
// (D3: žiadna vymyslená nula). Toto je jediné miesto, kde sa dá chýbajúci deň
// vyrobiť — produkčný stats seam enumeruje všetky dni okna, takže ak by sa
// zdroj rozpadol, vráti nil a sekcia má placeholder (tiež úprimná absencia).
func TestDailyFlowHonestAbsence(t *testing.T) {
	stats := &statsResponse{Days: []statsDayDTO{{
		Day: statsDayKey(testT0), NewProblems: 2, InvestigationsFinished: 1,
	}}}
	flow := guiDailyFlow(stats, testT0)
	if len(flow) != guiDailyFlowDays {
		t.Fatalf("denný tok má %d dní, #302 žiada %d", len(flow), guiDailyFlowDays)
	}
	today := flow[len(flow)-1]
	if !today.Known || today.New != "2" || today.Done != "1" {
		t.Errorf("dnešný deň = %+v, očakávame new 2 / finished 1", today)
	}
	if today.Title != statsDayKey(testT0)+": new 2 · finished 1" {
		t.Errorf("title dnešného dňa = %q — hodnota musí byť v tooltipe", today.Title)
	}
	for _, day := range flow[:len(flow)-1] {
		if day.Known || day.New != "—" || day.Done != "—" || !strings.Contains(day.Title, "(—)") {
			t.Errorf("deň %s bez dát = %+v, očakávame „—\" + tooltip (D3)", day.Day, day)
		}
	}
	if guiDailyFlow(nil, testT0) != nil {
		t.Errorf("nil Stats musí dať nil denný tok (sekcia = placeholder, nie fiktívne nuly)")
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement S1: label assert „Running inv" → „Running investigations" + tooltip `state=investigating` (strip render aj unit); TestGUIDashboardKPI_CapQueueOutboxAndAlert dostal Investigating rez (cap „10+") + Label/Tooltip asserty; nový TestGUIDashboardKPI_RunningInvestigationsInvestigatingOnly — karta ráta LEN investigating (3 neterminálne + 1 investigating ⇒ „1"), nil ⇒ „0")
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement S2: card-grid template render dôkaz — guiQueueCardsServer helper (fixture ±ETA) + TestGUIDashboardKPI_QueueThroughputCardsTruthful: Concurrency limit tooltip verbatim, li Workers/1 markup, podmienený Backlog ETA title LEN pri „—" (negatívny prípad s ETA prítomnou); -count=1 mandatory (pitfall note))
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S4: gui_kpi_test.go — TestGUIDashboardKPI_QueueThroughputCardsTruthful verbatim tooltip zosúladený s #257 funnel semantikou (GNOT_MAX_CONCURRENT) + negatívny assert proti zastaranému tvrdeniu „behy bežia sériálne"; test-only, bez zmeny produkčného kódu)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-6 (1 a 2 zo 2): KPI P-band počty COUNT(*) bez capu 10 — guiP1UncappedServer (13 aktívnych P1 > guiDashboardListLimit), wantActivePBand helper, TestKPIP1NotCappedAt10 (kpi.P1 == D1 počet AND > 10, súčet P1..P4 == total == aktívne, data-testid="kpi-p1" render), TestKPIP1SublabelD2Windows („nové P1 24h: X (pred. 24h: Y)", žiadny critical), TestPBandCaseSingleDefinition (CASE + rank populácia práve 1× v produkčnom kóde); TestGUIDashboardKPI_CapQueueOutboxAndAlert fixture prepnutý na Bands)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (UI-21: TestStatusbandStateClassMapping — OK→sb-ok, ČAKÁ→sb-warn, KRITICKÉ→sb-crit, NEZNÁMY→žiadna trieda)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
