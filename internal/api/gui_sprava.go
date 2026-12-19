// gui_sprava.go — konsolidovaná obrazovka Správa (UI-18
// vlna F5). Jedna stránka so sekčnými kotvami #outbox · #kalibracia · #kvalita ·
// #config · #admin namiesto troch starých obrazoviek (/admin, /config,
// /quality). Staré obrazovky sa stali partial-only šablónami (admin.html,
// config.html, quality.html = bloky sekcií) a ich GET routy 302 na
// /sprava#<sekcia> — bookmarky ostávajú funkčné, POST akcie sú NEZMENENÉ.
//
// Role gating (guiGuard, #275 role-DISPLAY seam NEZMENENÝ): /sprava = viewer+;
// sekcie sa renderujú per rola — #kalibracia a #kvalita viewer+, #config
// editor+, #outbox a #admin admin (obe boli predtým súčasťou admin-only
// obrazovky /admin ⇒ presun na /sprava NEROZŠIRUJE práva; meno
// roly pre #outbox neuvádza, preto platí pôvodný gate). Payload builder NIKDY
// nevolá seam, na ktorý rola nemá právo — dáta sa NENAČÍTAJÚ, nielen skryjú
// (rovnaká zásada ako handler-level guard vs. render-gating v layout.html).
//
// Kalibrácia (R3, decision record-001 bod 1 = PRIMARY): štyri COUNT-y nad
// investigation_feedback podľa akcie rozhodnutia (evidence[0].action zapisuje
// review Decide, cmd/gnothective/reviewqueue_adapter.go) + pending z review_queue
// — pending je TEN ISTÝ guiNavCounts, ktorý kreslí nav badge (jeden COUNT(*) na
// request, D3: žiadne odvodzovanie z dĺžky zoznamu). Referenčný pás 30–60 % je
// v šablóne označený ako diagnostická metrika, NIE target.
//
// D1: dáta sa neskladajú druhotne — sekcie volajú existujúce payload buildery
// (guiConfigPayload/guiAdminPayload/guiQualityPayload) a existujúce partial
// bloky (configSections/muteRulesTable/adminRuntime/adminMaintenance); tento
// súbor drží len kompozíciu, seam a redirect. D8: žiadny inline JS.
package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// guiSpravaView — kľúč view v guiViewMinRole/LoadTemplates cache (sprava.html)
// a identita pre aria-current v navigácii (guiViewFromPath).
const guiSpravaView = "sprava"

// guiSpravaSectionAnchor* — kotvy sekcií v issue-poradí (krok 1).
// Jediný zdroj pravdy pre redirect fragmenty aj pre id= v šablóne (testy
// TestSpravaRedirectsLegacyRoutes/TestSpravaSectionsRoleMatrix ich čítajú).
const (
	guiSpravaSectionOutbox     = "outbox"
	guiSpravaSectionKalibracia = "kalibracia"
	guiSpravaSectionKvalita    = "kvalita"
	guiSpravaSectionConfig     = "config"
	guiSpravaSectionAdmin      = "admin"
)

// guiCalibrationReadErr — banner chyby čítania kalibračných COUNTov. Detail sa
// nezosobňuje (mirror guiQualityReadErr); čítací pohľad nikdy nepadá na 500.
const guiCalibrationReadErr = "Calibration data could not be read; try again later."

// guiSpravaSectionFiles — partial-only súbory sekcií Správy (krok 1
// „Pôvodné obrazovky sa stanú partials"). Definujú len bloky sekcií
// (spravaOutbox/spravaAdmin/spravaConfig/spravaKvalita), žiadny title/body;
// LoadTemplates ich parsuje do každej per-view množiny rovnako ako partials.html
// (jediný zdroj pravdy pre sekcie Správy AJ pre standalone /partials routy).
var guiSpravaSectionFiles = []string{"admin.html", "config.html", "quality.html"}

// FeedbackActionCounts — počty rozhodnutí reviewera podľa doménovej akcie
// (R3 PRIMARY): zdroj = investigation_feedback, akcia =
// evidence[0]."action" (zapisuje review Decide: confirm_proven /
// downgrade_unresolved / reinvestigate / close_as_finding). Riadky bez akcie
// (formulár detailu investigácie) ani zmazané undo-om sa nepočítajú.
type FeedbackActionCounts struct {
	Confirmed      int64
	Downgraded     int64
	Reinvestigated int64
	Closed         int64
}

// FeedbackCalibrationProvider — konzument-deklarovaný čítací seam kalibrácie
// (R3). Deklarovaný v api (§4.5); cmd adaptér ho plní nad
// store.ReviewQueueRepository.FeedbackActionCounts. Nil seam ⇒ sekcia
// #kalibracia vykreslí úprimnú absenciu (D3, žiadne falošné nuly).
type FeedbackCalibrationProvider interface {
	FeedbackActionCounts(ctx context.Context) (FeedbackActionCounts, error)
}

// WithFeedbackCalibration — nasadí kalibračný čítací seam.
func WithFeedbackCalibration(p FeedbackCalibrationProvider) ServerOption {
	return func(s *Server) { s.calibration = p }
}

// guiCalibrationData — dáta sekcie #kalibracia: štyri COUNT-y + pending fronty
// (Pending/PendingKnown = ten istý guiNavCounts ako nav badge: 0/true =
// prázdna fronta, 0/false = seam nenasadnutý/chyba ⇒ „—", nie falošná nula).
type guiCalibrationData struct {
	Available      bool
	Err            string
	Confirmed      int64
	Downgraded     int64
	Reinvestigated int64
	Closed         int64
	Pending        int64
	PendingKnown   bool
}

// guiSpravaData — payload GET /sprava. Config/Admin sú POINTERY: nil = rola na
// sekciu nemá právo (payload sa ani nepostavil) ⇒ šablóna sekciu vôbec
// nevykreslí (AK: #admin nesmie byť v DOM). Calibration/Quality sú hodnoty
// (viewer+ vždy) — ich Available/placeholder rieši úprimnú absenciu.
type guiSpravaData struct {
	Calibration guiCalibrationData
	Quality     guiQualityData
	Config      *guiConfigData
	Admin       *guiAdminData
}

// handleGUISprava — GET /sprava (viewer+, krok 1). Reťaz
// session→guiGuard(viewer+)→payload→render; sekcie sa skladajú per rola.
func (s *Server) handleGUISprava(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole[guiSpravaView])
	if !ok {
		return
	}
	data.Payload = s.guiSpravaPayload(r.Context(), r, RoleLevel(data.Level), data.NavCounts)
	vr.render(w, guiSpravaView, data)
}

// guiSpravaPayload — kompozícia sekcií z EXISTUJÚCICH payload builderov (D1,
// žiadna duplicitná logika): kalibrácia + kvalita vždy (viewer+), config
// editor+, outbox+admin admin. Query parametre starých obrazoviek sa čítajú
// tu, lebo /sprava je ich nový domov (?service/?flow predvyplnenie mute formy —
// DEC-3; ?days usage okno — guiAdminPayload).
func (s *Server) guiSpravaPayload(ctx context.Context, r *http.Request, level RoleLevel, nav guiNavCounts) guiSpravaData {
	d := guiSpravaData{
		Calibration: s.guiCalibrationPayload(ctx, nav),
		Quality:     s.guiQualityPayload(ctx),
	}
	if level >= LevelEditor {
		cfg := s.guiConfigPayload(ctx)
		if q := r.URL.Query(); q.Get("service") != "" || q.Get("flow") != "" {
			cfg.MuteServicePrefill = strings.TrimSpace(q.Get("service"))
			cfg.MuteFlowPrefill = strings.TrimSpace(q.Get("flow"))
		}
		d.Config = &cfg
	}
	if level >= LevelAdmin {
		admin := s.guiAdminPayload(ctx, r)
		d.Admin = &admin
	}
	return d
}

// guiCalibrationPayload — sekcia #kalibracia (krok 3). Pending sa
// NEČÍTA znovu: berie sa z guiNavCounts, ktorý guiGuard už spočítal (jeden
// COUNT(*) na request, AK „Pending == nav-review-count"). Nil/chyba seamu ⇒
// Available=false (úprimná absencia / banner), nikdy vymyslené nuly.
func (s *Server) guiCalibrationPayload(ctx context.Context, nav guiNavCounts) guiCalibrationData {
	d := guiCalibrationData{Pending: nav.ReviewPending, PendingKnown: nav.ReviewKnown}
	if s.calibration == nil {
		return d
	}
	counts, err := s.calibration.FeedbackActionCounts(ctx)
	if err != nil {
		d.Err = guiCalibrationReadErr
		return d
	}
	d.Available = true
	d.Confirmed = counts.Confirmed
	d.Downgraded = counts.Downgraded
	d.Reinvestigated = counts.Reinvestigated
	d.Closed = counts.Closed
	return d
}

// guiSectionData — zabalí sekčný payload do guiViewData pre ZDIEĽANÉ partial
// bloky (configSections/muteRulesTable/adminRuntime/adminMaintenance čítajú
// .Payload.* a $.Level z rootu). Čistý obal bez IO (D4: žiadna logika
// v šablóne; single source of truth pre sekcie aj standalone /partials routy).
func guiSectionData(level int, payload any) guiViewData {
	return guiViewData{Level: level, Payload: payload}
}

// guiLegacyScreenRedirect — GET starej obrazovky → 302 /sprava#<sekcia>
// (krok 2). Guard ostáva na PÔVODNEJ úrovni obrazovky
// (admin/editor/viewer): presun obrazovky nesmie rozšíriť práva — pod-roly
// dostanú to isté 403 required_role, unauth 302 /login. Query sa prenáša PRED
// fragment (?days, ?service/?flow), inak by redirect zahodil stav, ktorý stará
// obrazovka poznala. Cieľ sa cez server nedá overiť (fragment nechodí na
// server) — zhodu Location overuje TestSpravaRedirectsLegacyRoutes.
func (r *viewRenderer) guiLegacyScreenRedirect(w http.ResponseWriter, req *http.Request, oldView, section string) {
	if _, ok := r.guiGuard(w, req, guiViewMinRole[oldView]); !ok {
		return
	}
	// Location sa skladá cez url.URL: cesta je konštanta "/sprava", mení sa
	// len query (RawQuery — prenos stavu starej obrazovky) a fragment (kotva
	// sekcie, konštanta volajúceho). Schému/host nemožno podstrčiť, keďže
	// Path je vždy absolútna cesta servera; String() ju navyše normalizuje
	// (G710 open redirect je tu štrukturálne vylúčený, nie len neošetrený).
	target := (&url.URL{Path: "/sprava", RawQuery: req.URL.RawQuery, Fragment: section}).String()
	http.Redirect(w, req, target, http.StatusFound)
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)
