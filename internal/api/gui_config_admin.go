// gui_config_admin.go — requirement config/admin GUI views
// UC-13/14/15, frozen-spec D1/D3–D9).
//
// D1 (U1): rovnaký vzor ako gui_data.go/gui_investigation.go — Server-metóda
// skladá dáta zo seamov do pohľad-špecifického payloadu a odovzdá ho
// viewRenderer.render (gui_views.go). Nové súbory guiConfigData/guiAdminData
// (nie kostra v gui_views.go — pitfall note, tam sa placeholdre handleConfig/
// handleAdmin odstraňujú).
//
// Úprimná absencia (D3, tá istá zásada ako gui_data.go): chýbajúci (nil) seam ⇒
// príslušná sekcia ostane prázdna/„—", NIKDY nie 500 za chýbajúce dáta. GET view
// sú registrované vždy (D2), mutačné POST route gateuje vlastný seam (nil ⇒
// route sa neregistruje ⇒ 404, seam-kultúra server.go).
//
// D6: config sekcia = JSON textarea (ConfigControl ukladá RAW jsonb overlay,
// api deklaruje NO field schema — inventovať per-field formuláre by porušilo
// rule 1). QuorumCollisionWarning je statický reťazec z kompozičného
// koreňa (cmd), api NEimportuje core/modelconfig (§4.5).
//
// D8: žiadne hx-*, žiadny inline JS; server-side bannre cez ActionErr pole
// payloadu (zrkadlo guiRenderInvestigationActionFailure, gui_investigation.go).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// guiFormParseErrMsg — zdieľaný text chyby „form could not be parsed" (go:S1192:
// 5 výskytov v tomto súbore → jedna konštanta; text identický, len centralizovaný,
// správanie nezmenené — zrkadlo rovnakej inline správy v gui_data.go:482 a
// gui_investigation.go:222, ktoré pre spätnú kompatibilitu ostávajú literál).
const guiFormParseErrMsg = "form could not be parsed"

// ---- guiActionGuardLevel (D5) ------------------------------------------------
//
// guiActionGuardLevel — RBAC guard pre GUI mutujúce akcie s explicitnou
// požadovanou úrovňou. Univerzálna verzia guiActionGuard: unauth (Subject prázdny)
// ⇒ 302 /login; úroveň < want ⇒ 403 required_role; inak priechod. Admin POST
// akcie (runtime/maintenance/reprocess) volajú s LevelAdmin; editor+ akcie
// (config PUT / mute CRUD) volajú guiActionGuard, ktorý je tenká delegácia na
// LevelEditor (gui_views.go, call-sites requirements nezmenené). Rovnaký režim
// ako guiGuard (gui_views.go), ale pre mutácie (vrstva 2/3, POST).
func guiActionGuardLevel(w http.ResponseWriter, req *http.Request, want RoleLevel) (guiViewData, bool) {
	id := IdentityFrom(req.Context())
	if id.Subject == "" {
		// unauth pod HX-Request → 200 error toast namiesto 302 /login
		// P3 S3): inak by htmx swapol login HTML do #toast-stack (DEC-1). Message
		// = úprimné „reload the page" (session v taboch drží, unauth je zriedkavý).
		// Ne-htmx → 302 /login (nezmenené, guiActionGuard deleguje na túto funkciu).
		if guiIsHTMXRequest(req) {
			guiRenderActionToastError(w, "Session expired - reload the page")
			return guiViewData{}, false
		}
		http.Redirect(w, req, "/login", http.StatusFound)
		return guiViewData{}, false
	}
	if id.Level < want {
		// below-role pod HX-Request → 200 error toast namiesto 403 problem+json
		// (inak by htmx swapol problem+json do #toast-stack, DEC-1). Message =
		// „Forbidden - {role} role required" (want.String() = editor/admin).
		// Ne-htmx → 403 required_role (nezmenené, mirror auth.go forbidden).
		if guiIsHTMXRequest(req) {
			guiRenderActionToastError(w, fmt.Sprintf("Forbidden - %s role required", want.String()))
			return guiViewData{}, false
		}
		writeAuthProblem(w, http.StatusForbidden, "forbidden",
			"caller lacks the required role", want.String(), "")
		return guiViewData{}, false
	}
	return guiViewData{Level: int(id.Level), Email: id.Email, Role: id.Level.String(), Theme: guiThemeFromRequest(req)}, true
}

// WithQuorumCollisionWarning — nasadí statický reťazec varovania pred kolíziou
// kvóra do /config view (requirement, D6). Zrkadlo WithHealthStatus: kompozičný koreň
// (cmd/gnothective) computuje reťazec RAZ pri štarte z modelconfig.Load(...).
// QuorumCollisionGuaranteed() (investigate.go:587 precedent) a podáva ho hotový —
// api tým NEimportuje core/modelconfig (§4.5, vrstvenie). Prázdny reťazec
// = žiadne varovanie (nil-parita: bez tejto option ostáva s.guiQuorumWarning "" a
// config.html banner sa nevykreslí). Deterministická kolízia = KAŽDÝ člen
// verify reťaze == lead primár (#204 note 8341 item 3): kvórum potom degraduje
// na citation-gate-only.
// WithQuorumCollisionWarning — nasadí štruktúrované riadky varovania pred
// kolíziou kvóra do /config view (requirement, D6; P7). Zrkadlo
// WithHealthStatus: kompozičný koreň (cmd/gnothective) computuje 3 časti
// (príčina/dôsledok/akcia) RAZ pri štarte z modelconfig.Load(...).QuorumCollision-
// Guaranteed() (investigate.go:587 precedent) a podáva ho hotový — api tým
// NEimportuje core/modelconfig (§4.5, vrstvenie). Prázdny rez/nil =
// žiadne varovanie (nil-parita: bez tejto option ostáva s.guiQuorumWarningParts
// nil a config.html banner sa nevykreslí). Deterministická kolízia = KAŽDÝ člen
// verify reťaze == lead primár (#204 note 8341 item 3): kvórum potom degraduje
// na citation-gate-only.
func WithQuorumCollisionWarning(parts []string) ServerOption {
	return func(s *Server) { s.guiQuorumWarningParts = parts }
}

// ---- GET /config — editor+ ---------------------------------------------------

// guiConfigSectionOrder — kanonické poradie sekcií pre GUI editor. configSections
// je mapa (O(1) príslušnosť, config.go) bez poradia; na zápis zoznamu v pohľade
// treba stabilné poradie (triage → models → notifications).
var guiConfigSectionOrder = []ConfigSection{
	ConfigSectionTriage, ConfigSectionModels, ConfigSectionNotifications,
}

// guiConfigData — payload pre GET /config (UC-13, editor+). Sections = aktuálne
// overlay dokumenty troch sekcií (každá môže byť „—"/{} keď seam vráti prázdne),
// MuteRules = zoznam pravidiel (DTO, vždy pole), QuorumWarningParts = štruktúro-
// vané riadky admin varovania pred kolíziou kvóra (D6, P7; nil ⇒ žiadny
// banner), ActionErr = banner chyby mutujúcej akcie (config PUT / mute create/
// delete, zrkadlo ActionErr v guiProblemDetailData/guiInvestigationData).
type guiConfigData struct {
	Sections           []guiConfigSection
	MuteRules          []muteRuleDTO
	QuorumWarningParts []string
	ActionErr          string
	// MuteServicePrefill / MuteFlowPrefill — predvyplnené dimenzie nového mute
	// pravidla z query parametrov (S3, DEC-3): row-menu „Mute…" z
	// problému naviguje na /config/mute-rules?service=…&flow=… a táto hodnota sa
	// použije ako defaulta create formulára. GUI-path-only, prázdne = wildcard.
	MuteServicePrefill string
	MuteFlowPrefill    string
}

// guiConfigSection — jedna konfiguračná sekcia pre editor: Name (triage/models/
// notifications), Doc = raw overlay JSON (verbatim, {} keď GET-absent), UpdatedBy/
// UpdatedAt = ConfigMeta (prázdny UpdatedBy = systémový zápis, config.go ConfigMeta).
type guiConfigSection struct {
	Name      string
	Doc       string
	UpdatedBy string
	UpdatedAt string
}

// handleGUIConfigRedirect — GET /config → 302 /sprava#config (UI-18
// krok 2): stará obrazovka sa stala sekciou konsolidovanej Správy, bookmark
// ostáva funkčný. Guard = PÔVODNÁ úroveň (editor+), takže presun obrazovky
// nerozširuje práva; ?service/?flow sa prenáša do query /sprava (predvyplnenie
// mute formy, DEC-3 — číta ho guiSpravaPayload).
func (s *Server) handleGUIConfigRedirect(w http.ResponseWriter, r *http.Request) {
	s.guiViewRenderer.guiLegacyScreenRedirect(w, r, "config", guiSpravaSectionConfig)
}

// guiConfigPayload — zostaví /config zo seamov; každá sekcia je nil-strážená a
// pri chýbajúcom/chybujúcom seame ostane prázdna (úprimná absencia).
func (s *Server) guiConfigPayload(ctx context.Context) guiConfigData {
	d := guiConfigData{QuorumWarningParts: s.guiQuorumWarningParts}
	// config sekcie: GET-absent riadok ⇒ {} (configDocOrEmpty), ConfigErrNotFound
	// nie je 404 (config nie je zdroj, config.go). Iná chyba seamu ⇒ sekcia
	// degradovaná na {} (úprimne, nie 500 — čítací pohľad).
	if s.configControl != nil {
		for _, sec := range guiConfigSectionOrder {
			doc, meta, err := s.configControl.Get(ctx, sec)
			_ = err // ConfigErrNotFound ⇒ {} (configDocOrEmpty); internal ⇒ {} (degradované)
			d.Sections = append(d.Sections, guiConfigSection{
				Name:      string(sec),
				Doc:       string(configDocOrEmpty(doc)),
				UpdatedBy: meta.UpdatedBy,
				UpdatedAt: rfc3339UTC(meta.UpdatedAt),
			})
		}
	}
	// mute rules: nil seam ⇒ prázdne pole (úprimná absencia); chyba ⇒ pole ostane
	// nil (degradované, nie 500 — čítací pohľad, gui_data.go zásada).
	if s.muteRules != nil {
		rules, err := s.muteRules.ListMuteRules(ctx, muteRuleListLimit)
		if err == nil {
			d.MuteRules = toMuteRuleDTOs(rules)
		}
	}
	return d
}

// ---- POST /config/{section} — editor+ (config overlay save, D3/D6) -----------

// handleGUIConfigPut — POST /config/{section} (editor+, D3). section z chi URL
// parametra {section}; neznáma sekcia ⇒ 400 banner (configSections whitelist,
// rovnaký výsledok ako neznáma cesta). Telo = form textarea „doc": prázdne ⇒
// {} (overlay defaulta), inak json.Valid check ⇒ 400 banner ak neplatný JSON.
// Deleguje ConfigControl.Put(section, doc, updatedBy=identity email) — updatedBy
// je email overenej session identity (IdentityFrom, config.go handleConfigPut
// berie subject; GUI úprimne email, lebo divák sa identifikuje emailom). Úspech
// ⇒ 303 späť na sanitizovaný referer (guiConfigReturnPath, open-redirect ochrana);
// zlyhanie ⇒ re-render config view s ActionErr bannerom (zrkadlo
// guiRenderInvestigationActionFailure).
func (s *Server) handleGUIConfigPut(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	section := ConfigSection(strings.TrimSpace(chi.URLParam(r, "section")))
	if !configSections[section] {
		msg := fmt.Sprintf("unknown configuration section %q", section)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderConfigActionFailure(w, r, data, http.StatusBadRequest, msg)
		})
		return
	}
	if err := r.ParseForm(); err != nil {
		s.guiActionError(w, r, guiFormParseErrMsg, func() {
			s.guiRenderConfigActionFailure(w, r, data, http.StatusBadRequest, guiFormParseErrMsg)
		})
		return
	}
	text := strings.TrimSpace(r.FormValue("doc"))
	if text == "" {
		text = "{}" // prázdny overlay = žiadna konfigurácia (D6, {} defaulta)
	}
	if !json.Valid([]byte(text)) {
		s.guiActionError(w, r, "configuration body must be valid JSON", func() {
			s.guiRenderConfigActionFailure(w, r, data, http.StatusBadRequest, "configuration body must be valid JSON")
		})
		return
	}
	doc := json.RawMessage(text)
	if s.configControl == nil {
		s.guiActionError(w, r, "config unavailable", func() {
			s.guiRenderConfigActionFailure(w, r, data, http.StatusInternalServerError, "config unavailable")
		})
		return
	}
	updatedBy := strings.TrimSpace(IdentityFrom(r.Context()).Email)
	_, _, err := s.configControl.Put(r.Context(), section, doc, updatedBy)
	if err != nil {
		status, msg := guiConfigPutBanner(configErrorAs(err))
		s.guiActionError(w, r, msg, func() {
			s.guiRenderConfigActionFailure(w, r, data, status, msg)
		})
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast do
	// #toast-stack (nie 303); ne-htmx fallback → 303 See Other (zachovaný).
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshConfigSection) // G1: po toast bubblujúci event → config sections card-grid (hx-trigger="refreshConfigSection from:body") znovu načíta /partials/config-sections (čerstvý doc/updatedBy/updatedAt)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Config section updated"})
		return
	}
	http.Redirect(w, r, guiConfigReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiConfigReturnPath→guiSanitizeReferer garantuje same-origin vždy (výsledok vždy začína "/", len Path+RawQuery; cudzí host/ne-http schéma ⇒ konštanta "/config"); taint false positive — analyzer nemodeluje interprocedurálny sanitizér (kultúra 97826f1)
}

// guiConfigPutBanner — ConfigError → (HTTP status, banner text) pre GUI. Zrkadlo
// writeConfigError (config.go) ale namiesto problem+json vracia úprimný text do
// HTML banneru (English UI). Validation ⇒ 400, TooLarge ⇒ 422, Conflict ⇒ 409,
// NotFound/Internal ⇒ 500 (detail sa neodhaľuje, mirror writeInternalError).
func guiConfigPutBanner(cerr *ConfigError) (int, string) {
	switch cerr.Kind {
	case ConfigErrValidation:
		return http.StatusBadRequest, "Invalid configuration body: " + cerr.Detail
	case ConfigErrTooLarge:
		return http.StatusUnprocessableEntity, cerr.Detail
	case ConfigErrConflict:
		return http.StatusConflict, "Configuration is in conflict; read the current value and retry."
	default: // ConfigErrNotFound / ConfigErrInternal
		return http.StatusInternalServerError, "Configuration could not be saved; try again later."
	}
}

// guiConfigReturnPath — cieľ po config akcii: sanitizovaný referer (iba same-host
// relatívne cesty, mirror guiActionReturnPath), inak "/config".
func guiConfigReturnPath(r *http.Request) string {
	if p := guiSanitizeReferer(r); p != "" {
		return p
	}
	return "/config"
}

// guiRenderConfigActionFailure — zlyhanie config/mute akcie: vykreslí
// konsolidovanú Správu (#303) s chybovým bannerom v sekcii #config (ActionErr)
// a zrkadleným HTTP statusom. Payload sa zostaví tým istým builderom ako GET
// /sprava (single source of truth); View/NavCounts sa dopĺňajú, lebo
// guiActionGuardLevel ich nenastavuje (guard pre mutácie). Status nastaví
// renderStatus.
func (s *Server) guiRenderConfigActionFailure(w http.ResponseWriter, r *http.Request, data guiViewData, status int, msg string) {
	nav := guiNavCountsFrom(r.Context(), s.reviewQueue)
	payload := s.guiSpravaPayload(r.Context(), r, RoleLevel(data.Level), nav)
	if payload.Config != nil {
		payload.Config.ActionErr = msg
	}
	data.Payload = payload
	data.View = guiSpravaView
	data.NavCounts = nav
	// health chip (D2): data prišiel z guiActionGuardLevel (choke point 2, Theme už
	// nastavil, HealthChip nie) ⇒ doplníme z toho istého seamu čo guiGuard/get +
	// /admin, aby re-render mal chip v navigácii (konzistencia S3).
	data.HealthChip = guiHealthChipFrom(s.health, RoleLevel(data.Level))
	s.guiViewRenderer.renderStatus(w, guiSpravaView, status, data)
}

// ---- POST /config/mute-rules + /config/mute-rules/{id}/delete — editor+ ------

// guiMuteRuleFromForm — z PARSED formulára POST /config/mute-rules zostaví
// domain.MuteRule a overí ho (zrkadlo api handleMuteRuleCreate: guiOptFormString
// wildcard-clean, parseOptTime UTC okno, ttl empty ⇒ DefaultMuteTTLHours), RBAC
// guard permanent && !isAdmin ⇒ 403 (callerIsAdmin, AK-3) + domain.ValidateMuteRule.
// Návrat: (rule, isAdmin, 0, "", true) pri úspechu, inak (rule, isAdmin, status,
// banner, false) — status/banner hotové priamo na guiRenderConfigActionFailure
// (rovnaké HTTP kódy + správy ako pôvodný inline kód, len presunuté von z handlera,
// aby ten ne prekročil funlen; callerIsAdmin sa volá raz tu a výsledok vracia).
func guiMuteRuleFromForm(r *http.Request) (rule domain.MuteRule, isAdmin bool, status int, msg string, ok bool) {
	isAdmin = callerIsAdmin(r)
	rule = domain.MuteRule{
		Service:   guiOptFormString(r, "service"),
		Flow:      guiOptFormString(r, "flow"),
		Severity:  guiOptFormString(r, "severity"),
		Permanent: r.FormValue("permanent") != "",
	}
	startsAt, ferr := parseOptTime(r.FormValue("starts_at"), "starts_at")
	if ferr != nil {
		return rule, isAdmin, http.StatusBadRequest, "invalid starts_at: " + ferr.Error(), false
	}
	endsAt, ferr := parseOptTime(r.FormValue("ends_at"), "ends_at")
	if ferr != nil {
		return rule, isAdmin, http.StatusBadRequest, "invalid ends_at: " + ferr.Error(), false
	}
	rule.StartsAt = startsAt
	rule.EndsAt = endsAt
	ttlRaw := strings.TrimSpace(r.FormValue("ttl_hours"))
	if ttlRaw == "" {
		rule.TTLHours = domain.DefaultMuteTTLHours // vynechané ⇒ defaulta (E6, F-211)
	} else {
		n, err := strconv.Atoi(ttlRaw)
		if err != nil {
			return rule, isAdmin, http.StatusBadRequest,
				fmt.Sprintf("ttl_hours %q is not an integer", ttlRaw), false
		}
		rule.TTLHours = n
	}
	if rule.Permanent && !isAdmin {
		return rule, isAdmin, http.StatusForbidden, "permanent mute requires admin role (audited)", false
	}
	if err := domain.ValidateMuteRule(rule, isAdmin); err != nil {
		bStatus, bMsg := guiMuteRuleBanner(err)
		return rule, isAdmin, bStatus, bMsg, false
	}
	return rule, isAdmin, 0, "", true
}

// handleGUIConfigMuteCreate — POST /config/mute-rules (editor+, D3). Form →
// rule+validácia deleguje guiMuteRuleFromForm (status/banner pri chybe), inak
// deleguje CreateMuteRule(ctx, rule, isAdmin). Úspech ⇒ 303 späť; zlyhanie ⇒
// re-render config view s ActionErr bannerom (správanie identické s pôvodným
// inline kódom, funlen korigovaný extrakciou helpera).
func (s *Server) handleGUIConfigMuteCreate(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		if guiIsHTMXRequest(r) {
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: guiFormParseErrMsg})
			return
		}
		s.guiRenderConfigActionFailure(w, r, data, http.StatusBadRequest, guiFormParseErrMsg)
		return
	}
	rule, isAdmin, status, msg, ok := guiMuteRuleFromForm(r)
	if !ok {
		if guiIsHTMXRequest(r) {
			// htmx pod HX-Request: 200 error toast (rovnaký banner text z
			// guiMuteRuleFromForm/ValidateMuteRule), nie full-page re-render.
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: msg})
			return
		}
		s.guiRenderConfigActionFailure(w, r, data, status, msg)
		return
	}
	if s.muteRuleCtl == nil {
		if guiIsHTMXRequest(r) {
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: "mute rule create unavailable"})
			return
		}
		s.guiRenderConfigActionFailure(w, r, data, http.StatusInternalServerError, "mute rule create unavailable")
		return
	}
	if _, err := s.muteRuleCtl.CreateMuteRule(r.Context(), rule, isAdmin); err != nil {
		if guiIsHTMXRequest(r) {
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: "mute rule could not be created"})
			return
		}
		s.guiRenderConfigActionFailure(w, r, data, http.StatusInternalServerError, "mute rule could not be created")
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast; ne-htmx → 303.
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshMuteRules) // G1: po toast bubblujúci event → mute-rules section (hx-trigger="refreshMuteRules from:body") znovu načíta /partials/mute-rules-table (pridané/odobraté pravidlo)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Mute rule created"})
		return
	}
	http.Redirect(w, r, guiConfigReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiConfigReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// guiMuteDeleteError — DeleteMuteRule chyba → (HTTP status, banner text) pre GUI.
// ErrMuteRuleNotFound ⇒ 404 ("no mute rule with id %q"), iná chyba ⇒ 500
// ("mute rule could not be deleted"). Status a msg identické pre toast (htmx) aj
// failure (ne-htmx) cestu v guiActionError.
func guiMuteDeleteError(id string, err error) (int, string) {
	if errors.Is(err, ErrMuteRuleNotFound) {
		return http.StatusNotFound, fmt.Sprintf("no mute rule with id %q", id)
	}
	return http.StatusInternalServerError, "mute rule could not be deleted"
}

// handleGUIConfigMuteDelete — POST /config/mute-rules/{id}/delete (editor+, D3).
// {id} z chi URL parametra; prázdny ⇒ 400 banner. Deleguje DeleteMuteRule;
// ErrMuteRuleNotFound ⇒ 404 banner, iná chyba ⇒ 500. Úspech ⇒ 303 späť.
func (s *Server) handleGUIConfigMuteDelete(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		s.guiActionError(w, r, "mute rule id is required", func() {
			s.guiRenderConfigActionFailure(w, r, data, http.StatusBadRequest, "mute rule id is required")
		})
		return
	}
	if s.muteRuleCtl == nil {
		s.guiActionError(w, r, "mute rule delete unavailable", func() {
			s.guiRenderConfigActionFailure(w, r, data, http.StatusInternalServerError, "mute rule delete unavailable")
		})
		return
	}
	if err := s.muteRuleCtl.DeleteMuteRule(r.Context(), id); err != nil {
		status, msg := guiMuteDeleteError(id, err)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderConfigActionFailure(w, r, data, status, msg)
		})
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast; ne-htmx → 303.
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshMuteRules) // G1: po toast bubblujúci event → mute-rules section (hx-trigger="refreshMuteRules from:body") znovu načíta /partials/mute-rules-table (pridané/odobraté pravidlo)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Mute rule deleted"})
		return
	}
	http.Redirect(w, r, guiConfigReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiConfigReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// guiOptFormString — form hodnota → wildcard-cleaná *string (mirror optString,
// muterules.go): nil alebo prázdny reťazec = nil (wildcard dimenzia), inak
// TrimSpace.
func guiOptFormString(r *http.Request, field string) *string {
	s := strings.TrimSpace(r.FormValue(field))
	if s == "" {
		return nil
	}
	return &s
}

// guiMuteRuleBanner — ValidateMuteRule chyba → (HTTP status, banner text) pre
// GUI. Zrkadlo writeMuteRuleValidationError (muterules.go) do úprimného HTML
// banneru: TTLTooLong ⇒ 422, PermanentNotAllowed ⇒ 403, zvyšok ⇒ 400.
func guiMuteRuleBanner(err error) (int, string) {
	switch {
	case errors.Is(err, domain.ErrMuteTTLTooLong):
		return http.StatusUnprocessableEntity,
			fmt.Sprintf("ttl_hours exceeds the normative cap of %d h (max 7 days)", domain.MaxMuteTTLHours)
	case errors.Is(err, domain.ErrMutePermanentNotAllowed):
		return http.StatusForbidden, "permanent muting requires the admin role (audited)"
	default:
		return http.StatusBadRequest, "invalid mute rule: " + err.Error()
	}
}

// ---- GET /admin — admin ------------------------------------------------------

// guiAdminData — payload pre GET /admin (UC-14/15, admin). Runtime = aktuálny
// runtime profil (nil ⇒ sekcia „—"), UsageDays/Usage = spotreba tokenov (?days=
// 1..90 default 30, tri tabuľky), AuditRows = posledných 20 audit záznamov
// (plain, bez paginácie v v1 — úprimné, D7), Health = outbox badge (nil ⇒ skip),
// ActionErr = banner chyby mutujúcej akcie (runtime/maintenance/reprocess).
type guiAdminData struct {
	Runtime   *runtimeProfileDTO
	UsageDays int
	Usage     usageReportDTO
	AuditRows []AuditEntry
	Health    *healthResponse
	// DLQ karta (requirement): view riadky posledných zlyhaní (E-17)
	// DeadLettersReady=false ⇒ úprimný placeholder (seam nenasadnutý ALEBO
	// čítanie zlyhalo — dáta nie sú k dispozícii, nikdy 500 za chýbajúci zdroj).
	DeadLetters      []guiDeadLetterRow
	DeadLettersReady bool
	UsageErr         string
	ActionErr        string
}

// handleGUIAdminRedirect — GET /admin → 302 /sprava#admin (UI-18
// krok 2). Guard = PÔVODNÁ úroveň (admin) — /sprava síce je viewer+, ale
// #outbox/#admin sekcie sú admin-only (rovnaké práva ako stará obrazovka);
// ?days= (usage okno) sa prenáša do query /sprava.
func (s *Server) handleGUIAdminRedirect(w http.ResponseWriter, r *http.Request) {
	s.guiViewRenderer.guiLegacyScreenRedirect(w, r, "admin", guiSpravaSectionAdmin)
}

// guiAdminPayload — zostaví /admin zo seamov; každá sekcia nil-strážená (úprimná
// absencia). Usage ?days= ako handleAdminUsage (parseUsageDays, default 30);
// bad ?days= ⇒ UsageErr banner + default na tabuľku.
func (s *Server) guiAdminPayload(ctx context.Context, r *http.Request) guiAdminData {
	d := guiAdminData{UsageDays: usageDaysDefault}
	// usage: ?days= 1..90 default 30 (zrkadlo handleAdminUsage, admin.go).
	days, derr := parseUsageDays(r.URL.Query().Get("days"))
	if derr != nil {
		d.UsageErr = derr.detail
		days = usageDaysDefault // tabuľka zostane zmysluplná, banner rieši chybu
	}
	d.UsageDays = days
	if s.usageReader != nil {
		report, err := s.usageReader.Usage(ctx, days)
		if err == nil {
			d.Usage = toUsageReportDTO(report)
		}
	}
	// audit: posledných 20, plain first page (limit 20, after=nil — úprimné v1,
	// D7). Chyba ⇒ rows nil (degradované, nie 500).
	if s.audit != nil {
		rows, err := s.audit.ListRecent(ctx, 20, nil)
		if err == nil {
			d.AuditRows = rows
		}
	}
	// runtime profil: nil seam ⇒ skip (úprimná absencia).
	if s.runtimeControl != nil {
		profile, err := s.runtimeControl.Runtime()
		if err == nil {
			dto := toRuntimeProfileDTO(profile)
			d.Runtime = &dto
		}
	}
	// health badge: nil seam ⇒ skip (úprimná absencia).
	if s.health != nil {
		resp := healthResponseFrom(s.health.HealthStatus())
		d.Health = &resp
	}
	// DLQ karta (requirement S2): nil seam / chyba čítania ⇒ ready=false (placeholder).
	d.DeadLetters, d.DeadLettersReady = s.guiAdminDeadLetterRows(ctx)
	return d
}

// ---- POST /admin/runtime — admin (D3/D7) -------------------------------------

// handleGUIAdminRuntime — POST /admin/runtime (admin, D7). form max_concurrent
// → int parse: prázdne ⇒ 400, malformed ⇒ 400, mimo 1..runtimeConcurrencyMax ⇒
// 422 (bounds mirror runtime PUT, admin.go). Deleguje s.runtimeControl.SetRuntime.
// Úspech ⇒ 303 späť; zlyhanie ⇒ re-render admin view s ActionErr bannerom.
func (s *Server) handleGUIAdminRuntime(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuardLevel(w, r, LevelAdmin)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.guiActionError(w, r, guiFormParseErrMsg, func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusBadRequest, guiFormParseErrMsg)
		})
		return
	}
	raw := strings.TrimSpace(r.FormValue("max_concurrent"))
	if raw == "" {
		s.guiActionError(w, r, "max_concurrent is required", func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusBadRequest, "max_concurrent is required")
		})
		return
	}
	mc, err := strconv.Atoi(raw)
	if err != nil {
		msg := fmt.Sprintf("max_concurrent %q is not an integer", raw)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusBadRequest, msg)
		})
		return
	}
	if mc < runtimeConcurrencyMin || mc > runtimeConcurrencyMax {
		msg := fmt.Sprintf("max_concurrent must be an integer %d..%d, got %d", runtimeConcurrencyMin, runtimeConcurrencyMax, mc)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusUnprocessableEntity, msg)
		})
		return
	}
	if s.runtimeControl == nil {
		s.guiActionError(w, r, "runtime control unavailable", func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusInternalServerError, "runtime control unavailable")
		})
		return
	}
	if _, err := s.runtimeControl.SetRuntime(r.Context(), mc); err != nil {
		s.guiActionError(w, r, "runtime could not be updated", func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusInternalServerError, "runtime could not be updated")
		})
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast; ne-htmx → 303.
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshAdminRuntime) // G1: po toast bubblujúci event → runtime card (hx-trigger="refreshAdminRuntime from:body") znovu načíta /partials/admin-runtime (čerstvý max_concurrent)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Runtime profile updated"})
		return
	}
	http.Redirect(w, r, guiAdminReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiAdminReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// ---- POST /admin/maintenance — admin (D3/D7) ---------------------------------

// handleGUIAdminMaintenance — POST /admin/maintenance (admin, D7). form „enabled"
// checkbox ⇒ bool (prítomná hodnota = true, mirror maintenanceRequest D6: absent
// ⇒ true). Deleguje s.maintenanceControl.SetMaintenance. Úspech ⇒ 303 späť;
// zlyhanie ⇒ re-render admin view s ActionErr bannerom.
func (s *Server) handleGUIAdminMaintenance(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuardLevel(w, r, LevelAdmin)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		if guiIsHTMXRequest(r) {
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: guiFormParseErrMsg})
			return
		}
		s.guiRenderAdminActionFailure(w, r, data, http.StatusBadRequest, guiFormParseErrMsg)
		return
	}
	enabled := r.FormValue("enabled") != "" // checkbox: „on" ⇒ true (D6 summary)
	if s.maintenanceControl == nil {
		if guiIsHTMXRequest(r) {
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: "maintenance control unavailable"})
			return
		}
		s.guiRenderAdminActionFailure(w, r, data, http.StatusInternalServerError, "maintenance control unavailable")
		return
	}
	if _, err := s.maintenanceControl.SetMaintenance(r.Context(), enabled); err != nil {
		if guiIsHTMXRequest(r) {
			s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: "maintenance state could not be set"})
			return
		}
		s.guiRenderAdminActionFailure(w, r, data, http.StatusInternalServerError, "maintenance state could not be set")
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast
	// („enabled"/„disabled" podľa checkboxu); ne-htmx → 303 (zachovaný).
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshAdminMaintenance) // G1: po toast bubblujúci event → maintenance card (hx-trigger="refreshAdminMaintenance from:body") znovu načíta /partials/admin-maintenance (čerstvý stav + checkbox)
		msg := "Maintenance mode disabled"
		if enabled {
			msg = "Maintenance mode enabled"
		}
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: msg})
		return
	}
	http.Redirect(w, r, guiAdminReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiAdminReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// ---- POST /admin/reprocess — admin (D3/D7) -----------------------------------

// guiReprocessError — Reprocess chyba → (HTTP status, banner text) pre GUI.
// ReprocessErrMaintenanceActive ⇒ 409 ("maintenance mode aktívny — re-ingest
// zamietnutý"), inak ⇒ 500 ("reprocess could not be started"). Status a msg sú
// identické pre toast (htmx) aj failure (ne-htmx) cestu v guiActionError.
func guiReprocessError(err error) (int, string) {
	var re *ReprocessError
	if errors.As(err, &re) && re.Kind == ReprocessErrMaintenanceActive {
		return http.StatusConflict, "maintenance mode active — re-ingest rejected"
	}
	return http.StatusInternalServerError, "reprocess could not be started"
}

// handleGUIAdminReprocess — POST /admin/reprocess (admin, D7). form from/to
// (datetime-local) → UTC RFC3339 (guiParseDateTimeLocal), validácia from<to +
// cap 24h (reprocessWindowCap, zrkadlo handleAdminReprocess). Deleguje
// s.reprocessControl.Reprocess; *ReprocessError maintenance ⇒ 409 banner, inak
// 500. Úspech ⇒ 303 späť; zlyhanie ⇒ re-render admin view s ActionErr bannerom.
func (s *Server) handleGUIAdminReprocess(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuardLevel(w, r, LevelAdmin)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.guiActionError(w, r, guiFormParseErrMsg, func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusBadRequest, guiFormParseErrMsg)
		})
		return
	}
	from, to, status, msg, ok := guiParseReprocessWindow(r.FormValue("from"), r.FormValue("to"))
	if !ok {
		s.guiActionError(w, r, msg, func() {
			s.guiRenderAdminActionFailure(w, r, data, status, msg)
		})
		return
	}
	if s.reprocessControl == nil {
		s.guiActionError(w, r, "reprocess control unavailable", func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusInternalServerError, "reprocess control unavailable")
		})
		return
	}
	outcome, err := s.reprocessControl.Reprocess(r.Context(), from, to)
	if err != nil {
		status, msg := guiReprocessError(err)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderAdminActionFailure(w, r, data, status, msg)
		})
		return
	}
	_ = outcome
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast; ne-htmx → 303.
	if guiIsHTMXRequest(r) {
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Reprocess scheduled"})
		return
	}
	http.Redirect(w, r, guiAdminReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiAdminReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// guiAdminReturnPath — cieľ po admin akcii: sanitizovaný referer (mirror
// guiActionReturnPath), inak "/admin".
func guiAdminReturnPath(r *http.Request) string {
	if p := guiSanitizeReferer(r); p != "" {
		return p
	}
	return "/admin"
}

// guiRenderAdminActionFailure — zlyhanie admin akcie: vykreslí konsolidovanú
// Správu (#303) s chybovým bannerom v sekcii #admin (ActionErr) a zrkadleným
// HTTP statusom; payload sa zostaví tým istým builderom ako GET /sprava, takže
// operátor vidí aktuálny runtime/usage/audit/health stav aj banner.
func (s *Server) guiRenderAdminActionFailure(w http.ResponseWriter, r *http.Request, data guiViewData, status int, msg string) {
	nav := guiNavCountsFrom(r.Context(), s.reviewQueue)
	payload := s.guiSpravaPayload(r.Context(), r, RoleLevel(data.Level), nav)
	if payload.Admin != nil {
		payload.Admin.ActionErr = msg
	}
	data.Payload = payload
	data.View = guiSpravaView
	data.NavCounts = nav
	// health chip (D2): data prišiel z guiActionGuardLevel (choke point 2, Theme už
	// nastavil, HealthChip nie) ⇒ doplníme z toho istého seamu čo guiGuard/get +
	// /admin, aby re-render mal chip v navigácii (konzistencia S3).
	data.HealthChip = guiHealthChipFrom(s.health, RoleLevel(data.Level))
	s.guiViewRenderer.renderStatus(w, guiSpravaView, status, data)
}

// guiParseReprocessWindow — from/to (datetime-local) → (time.Time, time.Time,
// status, msg, ok). Rozhodovací rebríček mirror parseReprocessWindow (admin.go):
// (1) prázdne ⇒ 400; (2) nePARSOVATEĽNý ⇒ 400; (3) from>=to ⇒ 400; (4) okno >
// 24h cap ⇒ 422. Časy interpretované ako UTC (datetime-local nemá offset).
func guiParseReprocessWindow(fromStr, toStr string) (time.Time, time.Time, int, string, bool) {
	fromStr = strings.TrimSpace(fromStr)
	toStr = strings.TrimSpace(toStr)
	if fromStr == "" || toStr == "" {
		return time.Time{}, time.Time{}, http.StatusBadRequest, "from and to are required UTC timestamps", false
	}
	from, ok := guiParseDateTimeLocal(fromStr)
	if !ok {
		return time.Time{}, time.Time{}, http.StatusBadRequest,
			fmt.Sprintf("from must be a valid datetime (RFC 3339 UTC), got %q", fromStr), false
	}
	to, ok := guiParseDateTimeLocal(toStr)
	if !ok {
		return time.Time{}, time.Time{}, http.StatusBadRequest,
			fmt.Sprintf("to must be a valid datetime (RFC 3339 UTC), got %q", toStr), false
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, http.StatusBadRequest, "from must be strictly before to", false
	}
	if to.Sub(from) > reprocessWindowCap {
		return time.Time{}, time.Time{}, http.StatusUnprocessableEntity,
			"re-ingest window must be ≤ 24 h (re-ingest window cap)", false
	}
	return from, to, 0, "", true
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-2: servirvaná hláška re-ingest okna zbavená internej referencie — patrí medzi runtime texty; technický obsah (24 h cap) nezmenený).

// guiParseDateTimeLocal — datetime-local / RFC 3339 reťazec → UTC time.Time.
// datetime-local (HTML input) nemá timezone offset („2006-01-02T15:04"), preto
// sa interpretuje ako UTC (frozen-spec D7 „submitted UTC RFC3339"). Skúša RFC3339
// (s offsetom/Z) aj čisté datetime-local tvary; neplatný ⇒ (zero, false).
func guiParseDateTimeLocal(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S1: GUI téma (D3) — guiActionGuardLevel populate guiViewData.Theme (druhý choke point, layout data-theme aj pre config/admin view + mutačný POST re-render), volá guiThemeFromRequest z gui_views.go)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S3: health chip (D2, F-803) — guiRenderConfigActionFailure + guiRenderAdminActionFailure populate guiViewData.HealthChip z guiHealthChipFrom(s.health) (ten istý HealthStatus seam čo GET views guiGuard + /admin); druhý choke point (guiActionGuardLevel cesta) pre config/admin action-failure re-render, aby health chip v navigácii zostal konzistentný aj po POST zlyhaní)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D3/S3 (MR-2 stacked, branch feat/128-gui-p2-screens, base ba92f49): guiConfigData.MuteServicePrefill/MuteFlowPrefill — handleGUIConfig číta ?service=&flow= z query (row-menu „Mute…" z problému, DEC-3) a predvyplní create formulár; GUI-path-only, prázdne=wildcard)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2 P7: guiConfigData.QuorumWarning string→QuorumWarningParts []string (3 časti príčina/dôsledok/akcia), Server.guiQuorumWarning string→guiQuorumWarningParts []string, WithQuorumCollisionWarning(string)→([]string), guiConfigPayload wiring; config.html vykreslí zoznam — api NEimportuje core/modelconfig)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S4 G1: SUCCESS HTMX vetvy handleGUIConfigPut (guiHXTrigger guiEventRefreshConfigSection), handleGUIConfigMuteCreate + handleGUIConfigMuteDelete (guiHXTrigger guiEventRefreshMuteRules), handleGUIAdminRuntime (guiHXTrigger guiEventRefreshAdminRuntime), handleGUIAdminMaintenance (guiHXTrigger guiEventRefreshAdminMaintenance) — všetko PRED renderToast; ne-htmx 303 fallback + error toast vetvy nezmenené, HX-Trigger hlavičku NEmajú)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S2: guiAdminData.DeadLetters/DeadLettersReady (DLQ karta) + guiAdminPayload wiring cez guiAdminDeadLetterRows (nil seam / chyba ⇒ ready=false, úprimný placeholder))
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: WithQuorumCollisionWarning komentár — deterministická kolízia = KAŽDÝ člen verify reťaze == lead primár)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (guiHealthChipFrom dostáva úroveň session a odvodzuje HealthStatus.OutboxBadgeAdminLink (admin+ ⇒ badge odkaz na /admin, nižšie roly ⇒ neodkazový indikátor); action-failure re-rendery volajú s RoleLevel(data.Level))
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
