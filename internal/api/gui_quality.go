// gui_quality.go — GUI stránka kvality (review finding S6: AK-2 trigger
// arbitráže z UI, FS-4 posledná arbitráž + trigger). Ten istý house pattern ako
// gui_reviewqueue.go/gui_config_admin.go: Server-metóda skladá dáta zo seamu do
// pohľad-špecifického payloadu a odovzdá ho viewRenderer.render — žiadna
// logika v šablóne.
//
// Čítanie aj trigger idú cez TEN ISTÝ seam ako /api/v1 (quality.go), takže GUI
// a API nemôžu vidieť iný stav. GUI cesty sú MIMO /api/v1 (F16 invariant):
// browser nikdy nevolá api.
//
// Úprimná absencia (D3 zásada): nil čítací seam ⇒ čítací pohľad 200 s „-" (nie
// je to chyba stránky); ErrQualityArbitrationNotFound ⇒ „žiadny uložený beh",
// nikdy 500. Mutačný POST sa pri nil run seame NEREGISTRUJE (404, seam-kultúra
// server.go).
//
// Formuláre sú PLAIN HTML POST (žiadne hx-* atribúty, žiadny inline JS — requirement
// pravidlo pre form views). Úspech ⇒ 303 See Other na /quality; zlyhanie ⇒
// re-render tej istej stránky s ActionErr bannerom a zrkadleným HTTP statusom
// (ErrQualityArbitrationRunning ⇒ 409, CorpusUnavailable ⇒ 503, validácia ⇒ 400,
// iné ⇒ 500).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// guiQualityView — kľúč view v guiViewMinRole/LoadTemplates cache (quality.html).
// Identita pre aria-current v navigácii (guiViewFromPath).
const guiQualityView = "quality"

// guiQualityReadErr — všeobecný text čítacej chyby (detail sa nezosobňuje;
// ErrNotFound nie je chyba — je to úprimná absencia „žiadny beh").
const guiQualityReadErr = "Quality data could not be read; try again later."

// guiQualityRunStatus — stav triggera v reči operátora (Running/StartedBy/
// StartedAt/LastError). StartedAt je už preformátovaný (guiTime), aby šablóna
// nerobila časovú matematiku.
type guiQualityRunStatus struct {
	Running   bool
	StartedBy string
	StartedAt string
	LastError string
}

// guiQualityArbitration — jeden beh arbitráže pripravený na render: metriky
// formátované server-side, zoznamy ID spojené do čitateľného reťazca, jsonb
// entries zredukované na počet. Prázdne hodnoty ⇒ „-" (úprimná absencia).
type guiQualityArbitration struct {
	ID              int64
	CreatedAt       string
	CorpusDigest    string
	Scope           string
	Model           string
	M1a             string
	M1b             string
	M8              string
	FalseProvenIDs  string
	MissedProvenIDs string
	Entries         string
	Actor           string
	Note            string
}

// guiQualityData — payload pre GET /quality. Available = čítací seam nasadený
// (odlišuje „schopnosť nie je nasadená" od skutočne žiadneho uloženého behu).
type guiQualityData struct {
	Available bool
	Run       guiQualityRunStatus
	Latest    *guiQualityArbitration
	ActionErr string
}

// handleGUIQualityRedirect — GET /quality → 302 /sprava#kvalita (UI-18
// krok 2): stará obrazovka sa stala sekciou konsolidovanej Správy, bookmark
// ostáva funkčný. Guard = PÔVODNÁ úroveň (viewer+), takže presun obrazovky
// nerozširuje práva.
func (s *Server) handleGUIQualityRedirect(w http.ResponseWriter, r *http.Request) {
	s.guiViewRenderer.guiLegacyScreenRedirect(w, r, guiQualityView, guiSpravaSectionKvalita)
}

// guiQualityPayload — zostaví payload zo seamu. RunStatus sa číta vždy, keď je
// seam nasadený (aj keď beh ešte neexistuje); neúspešné čítanie behu ⇒
// ActionErr banner (degradované, nikdy 500 za nedostupný zdroj).
func (s *Server) guiQualityPayload(ctx context.Context) guiQualityData {
	d := guiQualityData{}
	if s.qualityArbitration == nil {
		return d
	}
	d.Available = true
	d.Run = guiQualityRunStatusFrom(s.qualityArbitration.RunStatus())
	info, err := s.qualityArbitration.Latest(ctx, "")
	if err != nil {
		// ErrNotFound = žiadny uložený beh (úprimné „—"); iné chyby = banner.
		if !errors.Is(err, ErrQualityArbitrationNotFound) {
			d.ActionErr = guiQualityReadErr
		}
		return d
	}
	latest := guiQualityArbitrationFrom(info)
	d.Latest = &latest
	return d
}

// guiQualityRunStatusFrom — seam stav → render dáta (nil StartedAt ⇒ „—" cez
// guiTime, žiadny vymyslený čas).
func guiQualityRunStatusFrom(st QualityArbitrationRunStatus) guiQualityRunStatus {
	out := guiQualityRunStatus{
		Running:   st.Running,
		StartedBy: st.StartedBy,
		LastError: st.LastError,
	}
	if st.StartedAt != nil {
		out.StartedAt = guiTime(*st.StartedAt)
	}
	return out
}

// guiQualityArbitrationFrom — seam beh → render riadok. Metriky na 4 desatinné
// miesta (meranie, nie skóre), jsonb entries len na počet (obsah patrí API/CLI,
// GUI nemá renderovať per-entry detail).
func guiQualityArbitrationFrom(info QualityArbitrationInfo) guiQualityArbitration {
	return guiQualityArbitration{
		ID:              info.ID,
		CreatedAt:       guiTime(info.CreatedAt),
		CorpusDigest:    guiDash(info.CorpusDigest),
		Scope:           info.Scope,
		Model:           info.Model,
		M1a:             fmt.Sprintf("%.4f", info.M1a),
		M1b:             fmt.Sprintf("%.4f", info.M1b),
		M8:              fmt.Sprintf("%.4f", info.M8),
		FalseProvenIDs:  guiQualityIDList(info.FalseProvenIDs),
		MissedProvenIDs: guiQualityIDList(info.MissedProvenIDs),
		Entries:         guiQualityEntriesCount(info.Entries),
		Actor:           info.Actor,
		Note:            info.Note,
	}
}

// guiQualityIDList — zoznam ID → čitateľný reťazec; prázdny ⇒ „-" (stĺpce sú
// NOT NULL DEFAULT '{}', prázdne pole je legitímny výsledok).
func guiQualityIDList(ids []string) string {
	if len(ids) == 0 {
		return "—"
	}
	return strings.Join(ids, ", ")
}

// guiQualityEntriesCount — jsonb entries → počet; neplatný/prázdny JSON ⇒ „-"
// (úprimná absencia, nie vymyslená nula).
func guiQualityEntriesCount(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "—"
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return "—"
	}
	return strconv.Itoa(len(entries))
}

// handleGUIQualityArbitrationRun — POST /quality/arbitration/run (editor+).
// Kostra: guard (editor+) → telo (voliteľný model/scope, bound zrkadlí API) →
// actor zo session identity → seam → 303/chybový banner. Doménové pravidlá
// (single-flight, korpus) ostávajú v adaptéri; GUI mapuje jeho typované chyby
// na status + banner.
func (s *Server) handleGUIQualityArbitrationRun(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.guiRenderQualityFailure(w, r, data, http.StatusBadRequest, guiFormParseErrMsg)
		return
	}
	model := strings.TrimSpace(r.FormValue("model"))
	if utf8.RuneCountInString(model) > qualityArbitrationModelMax {
		s.guiRenderQualityFailure(w, r, data, http.StatusBadRequest,
			fmt.Sprintf("Invalid trigger: model is %d characters; the limit is %d",
				utf8.RuneCountInString(model), qualityArbitrationModelMax))
		return
	}
	scope := strings.TrimSpace(r.FormValue("scope"))
	if scope != "" && scope != qualityArbitrationScopeProven && scope != qualityArbitrationScopeAll {
		s.guiRenderQualityFailure(w, r, data, http.StatusBadRequest,
			fmt.Sprintf("Invalid trigger: scope %q is not one of %s", scope,
				strings.Join([]string{qualityArbitrationScopeProven, qualityArbitrationScopeAll}, ", ")))
		return
	}
	if s.qualityArbitrationRunner == nil {
		// Route sa pri nil seame neregistruje (routesGUIQuality); defensívne.
		s.guiRenderQualityFailure(w, r, data, http.StatusInternalServerError, "quality arbitration trigger unavailable")
		return
	}
	// actor = overený OIDC subject (rovnaký fallback ako API handler a audit).
	actor := actorFromRequest(r)
	if actor == "" {
		actor = anonymousSubject
	}
	if _, err := s.qualityArbitrationRunner.StartRun(r.Context(), QualityArbitrationRunInput{
		Model: model, Scope: scope, Actor: actor,
	}); err != nil {
		status, msg := guiQualityRunBanner(err)
		s.guiRenderQualityFailure(w, r, data, status, msg)
		return
	}
	http.Redirect(w, r, "/quality", http.StatusSeeOther)
}

// guiRenderQualityFailure — zlyhanie triggera: re-render konsolidovanej Správy
// (#303) s ActionErr bannerom v sekcii #kvalita a zrkadleným statusom (mirror
// guiRenderReviewQueueFailure). Payload sa skladá tým istým builderom ako GET
// /sprava, takže operátor vidí aktuálny stav aj dôvod.
func (s *Server) guiRenderQualityFailure(w http.ResponseWriter, r *http.Request, data guiViewData, status int, msg string) {
	nav := guiNavCountsFrom(r.Context(), s.reviewQueue)
	payload := s.guiSpravaPayload(r.Context(), r, RoleLevel(data.Level), nav)
	payload.Quality.ActionErr = msg
	data.Payload = payload
	data.View = guiSpravaView
	data.NavCounts = nav
	data.HealthChip = guiHealthChipFrom(s.health, RoleLevel(data.Level))
	s.guiViewRenderer.renderStatus(w, guiSpravaView, status, data)
}

// guiQualityRunBanner — chyba triggera → (HTTP status, banner text). Zrkadlí
// writeQualityArbitrationRunError (quality.go) do HTML banneru: single-flight ⇒
// 409, nedostupný korpus ⇒ 503, iné ⇒ 500 bez detailu (mirror writeInternalError).
func guiQualityRunBanner(err error) (int, string) {
	switch {
	case errors.Is(err, ErrQualityArbitrationRunning):
		return http.StatusConflict, "Arbitration is already running; wait for the current run to finish."
	case errors.Is(err, ErrQualityArbitrationCorpusUnavailable):
		return http.StatusServiceUnavailable, "Corpus is unavailable (GNOT_QUALITY_CORPUS_DIR); the run was not started."
	default:
		return http.StatusInternalServerError, "Arbitration could not be started; try again later."
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (guiHealthChipFrom dostáva úroveň session a odvodzuje HealthStatus.OutboxBadgeAdminLink (admin+ ⇒ badge odkaz na /admin, nižšie roly ⇒ neodkazový indikátor); action-failure re-rendery volajú s RoleLevel(data.Level))
