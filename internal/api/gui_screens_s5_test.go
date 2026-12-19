// GUI P2 S5 (D6) render testy — 5-fázový phase stepper v investigation
// detail (§5.4 / A6): Ingest→Triage→Agent→Verifier→Report, pending/active/
// done odvodené server-side (guiInvestigationStepper z InvestigationRow.State).
// Overené cez full ServeHTTP router s fake seamom (newGUIInvestigationServer /
// guiDetailE2EServer). Testy: (1) stepper má presne 5 krokov s kanonickými fázami
// (data-phase) + ľudskými názvami; (2) aktívny krok = aktuálna fáza (statePhaseOf),
// kroky pred ňou = done, po ňom = pending (seed→active mapping); (3) raw JSON phase
// chip odstránený (inverted: žiadny sse-swap ani „connecting…"); (4) live update =
// targeted partial (hx-trigger="sse:phase" + hx-select #invest-stepper) prítomný keď
// Live, neprítomný keď !Live; (5) guiInvestigationStepper unit — done/active/pending
// + fallback pre stavy mimo reťazca (stalled/failed/canceled ⇒ všetky pending).
package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// stepCount — koľko <li class="step ..."> je vo vykreslenom stepperi.
func stepCount(body string) int { return strings.Count(body, `class="step step--`) }

// hasStep — či stepper obsahuje krok s danou CSS podmienkou (napr. „step--active").
func hasStep(body, want string) bool { return strings.Contains(body, want) }

// --- (1+2) stepper = 5 krokov, aktívny = aktuálna fáza, pred=done, po=pending ---

func TestGUIE2E_S5_StepperFiveStepsActiveFromSeed(t *testing.T) {
	// seed → (očakávaný aktívny krok, počet done)
	cases := []struct {
		state    string
		active   string // step--active krok (data-phase)
		doneFrom int    // prvých doneFrom krokov = done (Ingest..), zvyšok pending
	}{
		{"new", "ingest", 0},
		{"queued", "triage", 1},
		{"investigating", "agent", 2},
		{"verifying", "verifier", 3},
		{"reported", "report", 4},
		{"closed", "report", 4}, // closed → report (statePhase map)
	}
	for _, c := range cases {
		id := guiTestInvestigationID
		s, store := newGUIInvestigationServer(t, &fakeInvDetail{
			byID: map[string]InvestigationRow{id: invDetailRow(id, c.state)},
		})
		cookie := guiMint(t, store, LevelViewer, "v")
		rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("state %s: status = %d, očakávame 200, telo=%s", c.state, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		// presne 5 krokov
		if got := stepCount(body); got != 5 {
			t.Errorf("state %s: stepper má %d krokov, očakávame 5 (Ingest→Report)", c.state, got)
		}
		// kanonické fázy (data-phase) aj ľudské názvy prítomné
		for _, want := range []string{
			`data-phase="ingest"`, `data-phase="triage"`, `data-phase="agent"`,
			`data-phase="verifier"`, `data-phase="report"`,
			">Ingest<", ">Triage<", ">Agent<", ">Verifier<", ">Report<",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("state %s: stepper chýba %q", c.state, want)
			}
		}
		// aktívny krok
		if !hasStep(body, `step--active" data-phase="`+c.active) {
			t.Errorf("state %s: aktívny krok nie je %q (statePhaseOf seed)", c.state, c.active)
		}
		// done/pending mapping: prvých doneFrom = done, zvyšok (po active) = pending
		phases := []string{"ingest", "triage", "agent", "verifier", "report"}
		for i, p := range phases {
			wantState := "pending"
			switch {
			case i < c.doneFrom:
				wantState = "done"
			case i == c.doneFrom:
				wantState = "active"
			}
			if !hasStep(body, `step--`+wantState+`" data-phase="`+p) {
				t.Errorf("state %s: krok %s má byť %s (doneFrom=%d)", c.state, p, wantState, c.doneFrom)
			}
		}
	}
}

// --- (3) raw JSON phase chip odstránený (inverted test) + stepper prítomný ---

func TestGUIE2E_S5_RawJSONPhaseChipRemoved(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "investigating")},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// inverted: raw JSON chip (pôvodný sse-swap="phase,error" + „connecting…") je preč
	for _, mustNot := range []string{`sse-swap`, "connecting…", "connecting..."} {
		if strings.Contains(body, mustNot) {
			t.Errorf("raw JSON phase chip NEMÁ byť v šablóne (S5, A6): našlo sa %q", mustNot)
		}
	}
	// stepper je prítomný (data-phase + #invest-stepper container)
	if !strings.Contains(body, `id="invest-stepper"`) {
		t.Errorf("S5: chýba phase stepper container #invest-stepper")
	}
}

// --- (4) live update = targeted partial prítomný keď Live, neprítomný keď !Live ---

func TestGUIE2E_S5_PhaseSwapWiringOnlyWhenLive(t *testing.T) {
	id := guiTestInvestigationID

	// Live (ne-terminál + stream seam): hx-trigger="sse:phase" + hx-select/#invest-stepper
	// cielia swap IBA na stepper container (server-side re-render fázy, nie raw JSON).
	liveSrc := newFakeStreamSource(StreamEventRecord{
		Seq: 1, Type: "phase", Payload: []byte(`{"phase":"triage","state":"queued","attempt":0}`),
	})
	sLive, storeLive := guiDetailE2EServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "investigating")},
	}, liveSrc, &fakeInvestigationFeedbackStore{})
	live := guiMint(t, storeLive, LevelViewer, "v")
	bodyLive := guiReq(t, sLive, http.MethodGet, "/investigations/"+id, live).Body.String()
	for _, want := range []string{
		`hx-trigger="sse:phase"`,
		`hx-select="#invest-stepper"`,
		`hx-target="#invest-stepper"`,
		`hx-get="/investigations/` + id + `"`,
	} {
		if !strings.Contains(bodyLive, want) {
			t.Errorf("S5 Live: chýba targeted partial wiring %q (phase → stepper swap)", want)
		}
	}

	// !Live (terminál): žiadny sse:phase trigger (terminál už nedostáva phase eventy),
	// stepper je statický — overenie že live wiring netečie do terminálu.
	sTerm, storeTerm := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
	})
	term := guiMint(t, storeTerm, LevelViewer, "v")
	bodyTerm := guiReq(t, sTerm, http.MethodGet, "/investigations/"+id, term).Body.String()
	if strings.Contains(bodyTerm, `hx-trigger="sse:phase"`) {
		t.Errorf("S5 terminál: sse:phase live wiring sa NEMÁ renderovať (nie je čo streamovať)")
	}
	// stepper sa vykreslí aj v termináli (Report active/done)
	if stepCount(bodyTerm) != 5 {
		t.Errorf("S5 terminál: stepper má %d krokov, očakávame 5", stepCount(bodyTerm))
	}
}

// --- (5) guiInvestigationStepper unit — done/active/pending + fallback ---

func TestGUIInvestigationStepper_Unit(t *testing.T) {
	cases := []struct {
		state string
		// expected[i] = stav i-teho kroku v poradí Ingest,Triage,Agent,Verifier,Report
		expected [5]string
	}{
		{"new", [5]string{"active", "pending", "pending", "pending", "pending"}},
		{"queued", [5]string{"done", "active", "pending", "pending", "pending"}},
		{"investigating", [5]string{"done", "done", "active", "pending", "pending"}},
		{"verifying", [5]string{"done", "done", "done", "active", "pending"}},
		{"reported", [5]string{"done", "done", "done", "done", "active"}},
		{"closed", [5]string{"done", "done", "done", "done", "active"}},
		// stavy mimo reťazca (statePhaseOf vracia vlastný názov) ⇒ žiadna pozícia ⇒ všetky pending
		{"stalled", [5]string{"pending", "pending", "pending", "pending", "pending"}},
		{"failed", [5]string{"pending", "pending", "pending", "pending", "pending"}},
		{"canceled", [5]string{"pending", "pending", "pending", "pending", "pending"}},
	}
	names := [5]string{"Ingest", "Triage", "Agent", "Verifier", "Report"}
	phases := [5]string{"ingest", "triage", "agent", "verifier", "report"}
	for _, c := range cases {
		steps := guiInvestigationStepper(c.state)
		if len(steps) != 5 {
			t.Errorf("state %s: %d krokov, očakávame 5", c.state, len(steps))
			continue
		}
		for i := 0; i < 5; i++ {
			if steps[i].Name != names[i] {
				t.Errorf("state %s krok %d: názov %q, očakávame %q", c.state, i, steps[i].Name, names[i])
			}
			if steps[i].Phase != phases[i] {
				t.Errorf("state %s krok %d: fáza %q, očakávame %q", c.state, i, steps[i].Phase, phases[i])
			}
			if steps[i].State != c.expected[i] {
				t.Errorf("state %s krok %d (%s): stav %q, očakávame %q", c.state, i, phases[i], steps[i].State, c.expected[i])
			}
		}
	}
}

// --- UI-18 (#303): /sprava — konsolidovaná obrazovka Správy -------------------
//
// AK (binding): GET starej obrazovky → 302 na /sprava#<sekcia>
// (bookmark zostáva funkčný; POST akcie sú nezmenené a testujú ich vlastné
// súbory), viewer NEMÁ sekciu #admin v DOM (admin ju má), kalibračné čísla
// = COUNT-y zo seamu nad investigation_feedback a pending = TEN ISTÝ zdroj ako
// nav badge (nav-review-count). Testy idú cez plný ServeHTTP router.

// guiSpravaFakeCalibration — čítací seam kalibračných COUNTov (R3
// PRIMARY = investigation_feedback). calls overuje, že stránka čítala JEDEN raz
// (žiadne duplicitné dotazy) a err simuluje nedostupný zdroj (úprimná absencia).
type guiSpravaFakeCalibration struct {
	counts FeedbackActionCounts
	err    error
	calls  int
}

func (f *guiSpravaFakeCalibration) FeedbackActionCounts(context.Context) (FeedbackActionCounts, error) {
	f.calls++
	return f.counts, f.err
}

// guiSpravaServer — plná montáž pre /sprava: GUI shell + voliteľné seamy
// (kalibrácia, review queue pending, config/admin/quality). Recykluje
// guiCfgAdminServer (rovnaký router + session store), aby test nevyrábal
// druhý montážny vzor.
func guiSpravaServer(t *testing.T, opts ...ServerOption) (*Server, *SessionStore) {
	t.Helper()
	return guiCfgAdminServer(t, opts...)
}

// TestSpravaRedirectsLegacyRoutes — krok 2 / TDD bod: GET /admin
// /config, /quality → 302 na /sprava#<sekcia> a cieľ sa vykreslí 200 (reťaz
// 302 → 200). Query sa prenáša PRED fragment (?days usage okno, ?service/?flow
// predvyplnenie mute formy) — redirect nesmie zahodiť stav obrazovky.
// Guard ostáva na PÔVODNEJ úrovni (žiadne rozšírenie práv).
func TestSpravaRedirectsLegacyRoutes(t *testing.T) {
	s, store := guiSpravaServer(t,
		WithFeedbackCalibration(&guiSpravaFakeCalibration{}),
		WithConfigControl(newFakeConfigControl()),
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}),
		WithRuntimeControl(newFakeRuntimeControl()),
	)

	cases := []struct {
		name    string
		path    string
		level   RoleLevel
		wantLoc string
	}{
		{"admin", "/admin", LevelAdmin, "/sprava#admin"},
		{"config", "/config", LevelEditor, "/sprava#config"},
		{"quality", "/quality", LevelViewer, "/sprava#kvalita"},
		{"admin days", "/admin?days=7", LevelAdmin, "/sprava?days=7#admin"},
		{"config prefill", "/config?service=api&flow=checkout", LevelEditor,
			"/sprava?service=api&flow=checkout#config"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cookie := guiMint(t, store, c.level, "x")
			rec := guiReq(t, s, http.MethodGet, c.path, cookie)
			if rec.Code != http.StatusFound {
				t.Fatalf("GET %s = %d, očakávame 302 (legacy presmerovanie), telo=%s",
					c.path, rec.Code, rec.Body.String())
			}
			if loc := rec.Header().Get("Location"); loc != c.wantLoc {
				t.Fatalf("GET %s Location = %q, očakávame %q", c.path, loc, c.wantLoc)
			}
			// reťaz 302 → 200: cieľ (bez fragmentu — fragment sa neposiela serveru)
			// sa vykreslí pre tú istú rolu.
			target := strings.SplitN(c.wantLoc, "#", 2)[0]
			recTarget := guiReq(t, s, http.MethodGet, target, cookie)
			if recTarget.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, očakávame 200 (cieľ redirectu), telo=%s",
					target, recTarget.Code, recTarget.Body.String())
			}
		})
	}

	// Guard sa NESMIE uvoľniť presunom obrazovky: unauth → /login, pod-roly → 403.
	recGuest := guiReq(t, s, http.MethodGet, "/admin", "")
	if recGuest.Code != http.StatusFound || recGuest.Header().Get("Location") != "/login" {
		t.Errorf("unauth GET /admin = %d Location=%q, očakávame 302 /login",
			recGuest.Code, recGuest.Header().Get("Location"))
	}
	viewer := guiMint(t, store, LevelViewer, "v")
	for _, path := range []string{"/admin", "/config"} {
		rec := guiReq(t, s, http.MethodGet, path, viewer)
		if rec.Code != http.StatusForbidden {
			t.Errorf("viewer GET %s = %d, očakávame 403 (guard pôvodnej obrazovky)", path, rec.Code)
		}
	}
	editor := guiMint(t, store, LevelEditor, "e")
	if rec := guiReq(t, s, http.MethodGet, "/admin", editor); rec.Code != http.StatusForbidden {
		t.Errorf("editor GET /admin = %d, očakávame 403 (admin-only obrazovka)", rec.Code)
	}
}

// TestSpravaSectionsRoleMatrix — AK: /sprava je viewer+, sekcie sa
// renderujú per rola. Viewer NEMÁ #admin v DOM vôbec (ani prázdny wrapper),
// editor má #config ale nie #admin/#outbox, admin má všetkých 5 sekcií
// v issue-poradí (#outbox · #kalibracia · #kvalita · #config · #admin).
func TestSpravaSectionsRoleMatrix(t *testing.T) {
	cal := &guiSpravaFakeCalibration{counts: FeedbackActionCounts{Confirmed: 1, Downgraded: 1, Closed: 1}}
	s, store := guiSpravaServer(t,
		WithFeedbackCalibration(cal),
		WithConfigControl(newFakeConfigControl()),
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}),
		WithRuntimeControl(newFakeRuntimeControl()),
		WithDeadLetterReader(&fakeDeadLetterRead{}),
	)

	sections := []string{"outbox", "kalibracia", "kvalita", "config", "admin"}
	cases := []struct {
		name  string
		level RoleLevel
		want  []string
		deny  []string
	}{
		{"viewer", LevelViewer, []string{"kalibracia", "kvalita"}, []string{"outbox", "config", "admin"}},
		{"editor", LevelEditor, []string{"kalibracia", "kvalita", "config"}, []string{"outbox", "admin"}},
		{"admin", LevelAdmin, sections, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cookie := guiMint(t, store, c.level, "x")
			rec := guiReq(t, s, http.MethodGet, "/sprava", cookie)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /sprava = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, sec := range c.want {
				if !strings.Contains(body, `id="`+sec+`"`) {
					t.Errorf("%s: chýba sekcia #%s (má sa renderovať pre túto rolu)", c.name, sec)
				}
			}
			for _, sec := range c.deny {
				if strings.Contains(body, `id="`+sec+`"`) || strings.Contains(body, `data-testid="sprava-`+sec+`"`) {
					t.Errorf("%s: sekcia #%s je v DOM, hoci na ňu nemá rolu (AK: nesmie byť vôbec)", c.name, sec)
				}
			}
			if c.name != "admin" {
				return
			}
			// issue-poradie sekcií (krok 1) — indexy musia rásť.
			prev := -1
			for _, sec := range sections {
				idx := strings.Index(body, `id="`+sec+`"`)
				if idx <= prev {
					t.Fatalf("poradie sekcií: #%s (index %d) nie je za predchádzajúcou (index %d)", sec, idx, prev)
				}
				prev = idx
			}
		})
	}
}

// TestSpravaKalibraciaCountsParity — AK: kalibračné čísla = počty zo
// seamu (R3 PRIMARY = COUNT-y nad investigation_feedback podľa akcie; presnú
// zhodu so SQL overuje store test TestReviewQueueFeedbackActionCounts) a pending
// = nav-review-count (TEN ISTÝ zdroj, jeden COUNT na request). Referenčný pás
// 30–60 % je v UI označený ako diagnostická metrika, nie target.
func TestSpravaKalibraciaCountsParity(t *testing.T) {
	counts := FeedbackActionCounts{Confirmed: 7, Downgraded: 3, Reinvestigated: 2, Closed: 4}
	cal := &guiSpravaFakeCalibration{counts: counts}
	pending := &fakeReviewQueueControl{pending: 5}
	s, store := guiSpravaServer(t,
		WithFeedbackCalibration(cal),
		WithReviewQueueControl(pending),
	)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/sprava", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sprava = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-testid="kalibracia-confirmed">7<`,
		`data-testid="kalibracia-downgraded">3<`,
		`data-testid="kalibracia-reinvestigated">2<`,
		`data-testid="kalibracia-closed">4<`,
		`data-testid="kalibracia-pending">5<`,
		`data-testid="nav-review-count">5<`, // pending = nav badge (jeden zdroj, D3)
		"30–60", "diagnostic", "not a target",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("kalibrácia: telu chýba %q (seam→DOM parita / diagnosticá nota), telo=%s", want, body)
		}
	}
	if cal.calls != 1 {
		t.Errorf("kalibračný seam volaný %d×, očakávame 1 (jeden COUNT na stránku)", cal.calls)
	}

	// Nil seam ⇒ úprimná absencia (žiadne vymyslené nuly, D3).
	sNil, storeNil := guiSpravaServer(t)
	viewerNil := guiMint(t, storeNil, LevelViewer, "v")
	bodyNil := guiReq(t, sNil, http.MethodGet, "/sprava", viewerNil).Body.String()
	if !strings.Contains(bodyNil, "Calibration data unavailable") {
		t.Errorf("nil kalibračný seam: chýba úprimná absencia, telo=%s", bodyNil)
	}
	if strings.Contains(bodyNil, `data-testid="kalibracia-confirmed"`) {
		t.Errorf("nil kalibračný seam: čísla sa NEMAJÚ renderovať, telo=%s", bodyNil)
	}

	// Chyba čítania ⇒ banner, nie falošné nuly.
	sErr, storeErr := guiSpravaServer(t, WithFeedbackCalibration(&guiSpravaFakeCalibration{err: errSpravaRead}))
	viewerErr := guiMint(t, storeErr, LevelViewer, "v")
	bodyErr := guiReq(t, sErr, http.MethodGet, "/sprava", viewerErr).Body.String()
	if !strings.Contains(bodyErr, "Calibration data could not be read") {
		t.Errorf("chyba čítania: chýba banner, telo=%s", bodyErr)
	}
}

// TestSpravaQueryPassthrough — query parametre starých obrazoviek ostávajú
// funkčné aj na /sprave: ?service/?flow predvyplní mute create formu
// DEC-3) a ?days= riadi usage okno (neplatné days ⇒ UsageErr banner).
func TestSpravaQueryPassthrough(t *testing.T) {
	s, store := guiSpravaServer(t,
		WithFeedbackCalibration(&guiSpravaFakeCalibration{}),
		WithConfigControl(newFakeConfigControl()),
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}),
		WithUsageReader(newFakeUsageReader()),
	)
	editor := guiMint(t, store, LevelEditor, "e")

	recCfg := guiReq(t, s, http.MethodGet, "/sprava?service=api&flow=checkout", editor)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("GET /sprava?service… = %d, očakávame 200, telo=%s", recCfg.Code, recCfg.Body.String())
	}
	cfgBody := recCfg.Body.String()
	for _, want := range []string{`name="service" value="api"`, `name="flow" value="checkout"`} {
		if !strings.Contains(cfgBody, want) {
			t.Errorf("config prefill: telu chýba %q (query sa má preniesť z /config)", want)
		}
	}

	admin := guiMint(t, store, LevelAdmin, "a")
	recDays := guiReq(t, s, http.MethodGet, "/sprava?days=0", admin)
	if recDays.Code != http.StatusOK {
		t.Fatalf("GET /sprava?days=0 = %d, očakávame 200 (banner), telo=%s", recDays.Code, recDays.Body.String())
	}
	if !strings.Contains(recDays.Body.String(), "days must be an integer 1..90") {
		t.Errorf("usage days: telu chýba UsageErr banner (query ?days= sa nemá zahodiť)")
	}
}

// errSpravaRead — deterministická chyba čítacieho seamu kalibrácie (test).
var errSpravaRead = &guiSpravaReadError{}

// guiSpravaReadError — jednoduchý error typ (bez importu errors do test súboru,
// ktorý inak errory nepotrebuje).
type guiSpravaReadError struct{}

func (*guiSpravaReadError) Error() string { return "kalibrácia: čítanie zlyhalo" }

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// (UI-18 S9: /sprava TDD — TestSpravaRedirectsLegacyRoutes (302
// /sprava#<sekcia> + query pred fragmentom + pôvodné guardy), TestSpravaSectionsRoleMatrix
// (viewer bez #admin/#config/#outbox v DOM, admin všetkých 5 v issue-poradí),
// TestSpravaKalibraciaCountsParity (R3 seam→DOM parita + pending == nav-review-count +
// diagnostická nota 30–60 %) a TestSpravaQueryPassthrough (?service/?flow/?days))
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)

// --- UI-19 (#304): wall-display režim /?wall=1 (TDD RED) ----------------------
//
// AK (audit 2026-11-22 „Doplnenie zadania"): GET /?wall=1 = wall
// režim pre NOC TV (maximalizované KPI + fronta čitateľné z 3–5 m, ovládacie
// detaily skryté), S TEN ISTÝM dátovým modelom ako UI-16 dashboard. Bez
// parametra sa štandardný PREHLAD nemení. KPI MUSÍ ísť z bloku "dashboardKPI"
// (partials.html) — žiadny druhý zdroj čísel. Tento test je RED fáza: asercie
// sú prvé, implementácia (wall.html + .wall-mode CSS + handler) v ďalšom kroku.

// guiWallKPIValue — textová hodnota KPI karty (span.kpi-value) pre data-testid
// karty; prázdny reťazec znamená, že karta v tele chýba (test to hlási).
func guiWallKPIValue(body, testID string) string {
	marker := `data-testid="` + testID + `">`
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	rest := body[i+len(marker):]
	j := strings.Index(rest, "<")
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// guiWallTagHref — href atribút elementu s daným data-testid ("" ak chýba);
// hľadá sa v celom otváracom tagu, aby poradie atribútov nebolo kontraktom.
func guiWallTagHref(body, testID string) string {
	marker := `data-testid="` + testID + `"`
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	start := strings.LastIndex(body[:i], "<")
	if start < 0 {
		return ""
	}
	end := strings.Index(body[i:], ">")
	if end < 0 {
		return ""
	}
	tag := body[start : i+end]
	const attr = `href="`
	h := strings.Index(tag, attr)
	if h < 0 {
		return ""
	}
	rest := tag[h+len(attr):]
	q := strings.Index(rest, `"`)
	if q < 0 {
		return ""
	}
	return rest[:q]
}

// TestGUIWallDisplayMode — wall režim: (1) GET /?wall=1 ⇒ 200 +
// testid wall-root (id wall-root je cieľom hx-select); (2) tichý refresh
// hx-get="/?wall=1" + every 15s + hx-select/hx-target #wall-root + outerHTML;
// (3) čítací režim: 0 formulárov a 0 hx-post; (4) exit link wall-exit → "/";
// (5) KPI karty nesú IDENTICKÉ hodnoty ako dashboard (ten istý block
// dashboardKPI, žiadny druhý zdroj čísel) + statusband ide s blokom;
// (6) bez parametra (aj ?wall=0) sa dashboard nemení: dash-overview je tam,
// wall-root nie je. Beží cez plný ServeHTTP router s fake seamom.
func TestGUIWallDisplayMode(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	// (1) wall režim sa vykreslí a nesie wall-root.
	recWall := guiReq(t, s, http.MethodGet, "/?wall=1", viewer)
	if recWall.Code != http.StatusOK {
		t.Fatalf("GET /?wall=1 = %d, očakávame 200, telo=%s", recWall.Code, recWall.Body.String())
	}
	wall := recWall.Body.String()
	if !strings.Contains(wall, `data-testid="wall-root"`) {
		t.Errorf("wall: telu chýba data-testid=\"wall-root\" (issue #304: s parametrom je koreň wall-root, nie dash-overview)")
	}
	if !strings.Contains(wall, `id="wall-root"`) {
		t.Errorf("wall: telu chýba id=\"wall-root\" (hx-select=\"#wall-root\" potrebuje id, nielen testid)")
	}

	// (2) tichý refresh celého wall rootu (žiadny meta refresh).
	for _, want := range []string{
		`hx-get="/?wall=1"`,
		`hx-trigger="every 15s"`,
		`hx-select="#wall-root"`,
		`hx-target="#wall-root"`,
		`hx-swap="outerHTML"`,
	} {
		if !strings.Contains(wall, want) {
			t.Errorf("wall: chýba refresh wiring %q (silent refresh bez meta refresh)", want)
		}
	}
	if strings.Contains(strings.ToLower(wall), "http-equiv=\"refresh\"") {
		t.Errorf("wall: nesmie obsahovať meta refresh (refresh rieši htmx, inak bliká celá stránka)")
	}

	// (3) čítací režim — žiadne mutačné ovládanie (search/actions/footer preč).
	if n := strings.Count(wall, "<form"); n != 0 {
		t.Errorf("wall: %d× <form>, očakávame 0 (AK: 0 mutačných formulárov, ovládanie skryté)", n)
	}
	if strings.Contains(wall, "hx-post") {
		t.Errorf("wall: obsahuje hx-post — wall je čítací režim, žiadne mutačné akcie")
	}

	// (4) exit link späť do štandardného prehľadu.
	if href := guiWallTagHref(wall, "wall-exit"); href != "/" {
		t.Errorf("wall: exit link data-testid=\"wall-exit\" href = %q, očakávame \"/\"", href)
	}

	// (5) KPI = ten istý zdroj ako dashboard (block dashboardKPI).
	recDash := guiReq(t, s, http.MethodGet, "/", viewer)
	if recDash.Code != http.StatusOK {
		t.Fatalf("GET / = %d, očakávame 200, telo=%s", recDash.Code, recDash.Body.String())
	}
	dash := recDash.Body.String()
	if !strings.Contains(wall, `data-testid="statusband"`) {
		t.Errorf("wall: chýba statusband — KPI blok dashboardKPI nesie pás aj karty spolu")
	}
	stripAt := strings.Index(wall, `id="kpi-strip"`)
	if stripAt < 0 {
		t.Errorf("wall: chýba #kpi-strip — KPI rad musí prísť z bloku dashboardKPI (single source)")
	} else {
		strip := wall[stripAt:]
		if end := strings.Index(strip, "</section>"); end >= 0 {
			strip = strip[:end]
		}
		if n := strings.Count(strip, `class="kpi-value"`); n != 5 {
			t.Errorf("wall: KPI rad v #kpi-strip má %d hodnôt, očakávame 5 (rad #301: P1 · P2 · Review · Running · Verdicts today)", n)
		}
	}
	for _, testID := range []string{"kpi-p1", "kpi-p2", "kpi-review", "kpi-running", "kpi-verdicts-dnes"} {
		dashVal, wallVal := guiWallKPIValue(dash, testID), guiWallKPIValue(wall, testID)
		if dashVal == "" {
			t.Errorf("dashboard: KPI karta %q sa nevykreslila (testovací predpoklad)", testID)
		}
		if wallVal != dashVal {
			t.Errorf("wall KPI %q = %q, dashboard = %q (tie isté seamy ⇒ ten istý dashboardKPI blok)", testID, wallVal, dashVal)
		}
	}

	// (6) bez parametra sa štandardný prehľad nemení.
	for _, path := range []string{"/", "/?wall=0"} {
		body := guiReq(t, s, http.MethodGet, path, viewer).Body.String()
		if !strings.Contains(body, `data-testid="dash-overview"`) {
			t.Errorf("GET %s: chýba dash-overview — štandardný prehľad sa nesmie meniť", path)
		}
		if strings.Contains(body, `data-testid="wall-root"`) {
			t.Errorf("GET %s: wall-root sa NESMIE vykresliť bez ?wall=1 (žiadny regres prehľadu)", path)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
