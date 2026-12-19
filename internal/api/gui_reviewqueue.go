// gui_reviewqueue.go — GUI fronta ľudskej revízie (review finding S5
// S-R2/S-R3/S-R4; §2.7.5). Ten istý house pattern ako gui_config_admin.go/
// gui_investigation.go: Server-metóda skladá dáta zo seamu do pohľad-špecifického
// payloadu a odovzdá ho viewRenderer.render — žiadna logika v šablóne.
//
// Jedna fronta, dva režimy (requirement feedback duality precedent): čítanie aj akcie
// idú cez TEN ISTÝ seam ReviewQueueControl ako /api/v1 (reviewqueue.go), takže
// GUI a API nemôžu vidieť iný stav. GUI cesty sú MIMO /api/v1 (F16 invariant):
// browser nikdy nevolá api.
//
// Úprimná absencia (D3 zásada): nil seam ⇒ čítací pohľad 200 s „—" (fronta nie
// je nasadená, nie je to chyba stránky); mutačné POST route sa pri nil seame
// NEREGISTRUJÚ (404, seam-kultúra server.go). Prázdna fronta má explicitný
// empty-state text — žiadne visiace „:." (pitfall note).
//
// Formuláre sú PLAIN HTML POST (žiadne hx-* atribúty, žiadny inline JS — requirement
// pravidlo pre form views). Úspech ⇒ 303 See Other na sanitizovaný referer
// (same-host, open-redirect ochrana); zlyhanie ⇒ re-render tej istej stránky
// s ActionErr bannerom a zrkadleným HTTP statusom.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
)

// guiReviewQueueView — kľúč view v guiViewMinRole/LoadTemplates cache
// (review_queue.html). Identita pre aria-current v navigácii (guiViewFromPath).
const guiReviewQueueView = "reviewqueue"

// guiReviewQueueFile — súbor šablóny fronty revízie: JEDEN zdroj pre per-view
// množinu (GET) aj pre samostatnú fragment množinu (HX odpoveď rozhodnutia,
// krok 7) — fragment a stránka tak nemôžu mať dva tvary položky.
const guiReviewQueueFile = "review_queue.html"

// guiReviewQueueThresholdNote — prahy S-R4 (konštanty z reviewqueue.go:
// >80 % potvrdení = verifier prekalibrovaný, <20 % = zbytočný, cieľ M5 ≤30 %).
// Renderuje sa server-side, žiadne klientske počítanie.
const guiReviewQueueThresholdNote = "Thresholds: >80 % confirmed means the verifier is over-calibrated (too lenient); " +
	"<20 % means it is unnecessary (too strict). M5 target: ≤30 % confirmed."

// guiStateMuted — neutrálny CSS state token pre chip (existujúca .chip trieda
// state-muted; S1192: jeden literál namiesto troch výskytov).
const guiStateMuted = "state-muted"

// guiReviewQueuePageSize — veľkosť stránky fronty (UI-12 krok
// „page 25 + hx-get offset"): 25 riadkov, ďalšie sa načítavajú po dvadsiatich
// piatich. Strop offsetu chráni dotaz pred neohraničeným číslom z URL.
const (
	guiReviewQueuePageSize  = 25
	guiReviewQueueMaxOffset = 2000
	guiReviewQueueMaxItemID = 64
)

// guiReviewQueueRowsBlock / guiReviewQueueFocusBlock — mená template blokov HX
// fragmentov inboxu (load-more riadky / focus karta). Jeden zdroj pravdy pre
// handler aj šablónu: preklep v mene bloku by inak zhodil render až v htmx
// odpovedi (chyba, ktorú route test nemusí vidieť).
const (
	guiReviewQueueRowsBlock  = "reviewQueueRowsFragment"
	guiReviewQueueFocusBlock = "reviewQueueFocus"
)

// guiReviewQueueOffsetParam / guiReviewQueueItemParam — query parametre inboxu
// (krok 5 + 6 akceptačných kritérií): `offset` = koľko riadkov je už
// zobrazených, `item` = ktorý bod má otvorenú focus kartu. Obe hodnoty idú do
// URL (hx-push-url), takže Back/F5 vráti tú istú stránku aj kartu.
const (
	guiReviewQueueOffsetParam = "offset"
	guiReviewQueueItemParam   = "item"
)

// guiReviewQueueCounts — pravé počty hlavičky (D3): pending per druh, pending
// celkom a rozhodnuté. Known=false ⇒ hlavička počty NEvypíše (úprimná
// absencia, nikdy falošná nula za nedostupný zdroj).
type guiReviewQueueCounts struct {
	PendingDisputed int64
	PendingUnproven int64
	Pending         int64
	Decided         int64
	Known           bool
}

// guiReviewQueueWhy* — „prečo sporný / prečo cenný" veta karty
// krok: karta nesie dôvod, nielen druh). Server-side konštanta: šablóna nesmie
// skladať vysvetlenie z viacerých polí (D4: 0 logiky v šablóne).
const (
	guiReviewQueueWhyDisputed = "Verifier objected to PROVEN: claims rest on evidence that does not belong to this investigation (citation failure without unknown_evidence)."
	guiReviewQueueWhyUnproven = "Valuable finding: at least 2 surviving hypotheses with backed citations — gnothective cannot decide it on its own."
)

// guiReviewSurvivor — jeden survivor v tvare review_queue.survivors jsonb
// ([{id, evidence_ids}], migrácia 000036); dekóduje sa server-side, aby šablóna
// nelámala raw JSON (a aby každé evidence id bolo klikateľné na detail).
type guiReviewSurvivor struct {
	ID          string   `json:"id"`
	EvidenceIDs []string `json:"evidence_ids"`
}

// guiReviewQueueItem — jeden riadok fronty pripravený na render: labely a triedy
// sú server-side konštanty (žiadne logické vetvenie v šablóne), časy
// preformátované, expires humanizované z injektovaného clocku (s.now), aby
// render bol deterministický a bez klientskej časovej matematiky.
type guiReviewQueueItem struct {
	ID                       string
	InvestigationID          string
	Kind                     string
	KindLabel                string
	KindClass                string
	Band                     string
	Statement                string
	Objection                *string
	ContradictingEvidenceIDs []string
	Survivors                []guiReviewSurvivor
	EvidenceIDs              []string
	Why                      string
	InvestigationState       string
	InvestigationVerdict     string
	AgentModel               string
	VerifierModel            string
	Status                   string
	StatusLabel              string
	StatusClass              string
	ActionLabel              string
	Actor                    string
	Note                     string
	CreatedAt                string
	ResolvedAt               string
	ExpiresAt                *time.Time
	Pending                  bool
	CanConfirm               bool
	CanDowngrade             bool
	CanReinvestigate         bool
	CanClose                 bool
	PrimaryAction            string
	// ConfirmLabel / TwoStep — label potvrdenia a 2-krokový hook
	// UI-12 + #298/UI-13): unproven_finding potvrdzuje nález dvoma krokmi
	// (server-side 422 bez confirm_step=2), preto karta nesie label „POTVRĎ
	// ZNOVA (2/2)" a data-* hook; stavový stroj krokov žije v app.js (UI-13),
	// šablóna poskytuje len atribúty.
	ConfirmLabel string
	TwoStep      bool
}

// guiReviewQueueCalibration — S-R4 zhrnutie (počty + potvrdené ratio v % +
// prahová veta). Počty sú tie isté, ktoré vracia API DTO; GUI ich len renderuje.
type guiReviewQueueCalibration struct {
	Confirmed      int64
	Downgraded     int64
	Reinvestigated int64
	RatioPct       float64
	Note           string
}

// guiReviewQueueData — payload pre GET /review-queue. Ready = seam nasadený a
// čítanie prebehlo (odlišuje „fronta nie je nasadená" od skutočne prázdnej
// fronty — prázdna fronta má vlastný empty-state text). Items = zobrazené
// riadky fronty (full page ich kreslí offset+pageSize, aby F5 po „načieraj
// ďalších" ukázalo ten istý stav), Focus = karta vybraného bodu, Counts =
// pravé počty hlavičky, NextOffset = 0 keď už nie je čo načítať.
type guiReviewQueueData struct {
	Items       []guiReviewQueueItem
	Focus       *guiReviewQueueItem
	Counts      guiReviewQueueCounts
	Calibration guiReviewQueueCalibration
	Offset      int32
	PageSize    int32
	NextOffset  int
	Remaining   int64
	Shown       int
	FocusID     string
	CanAct      bool
	ActionErr   string
	Ready       bool
}

// guiReviewQueueFragmentData — payload HX fragmentu po úspešnom rozhodnutí
// (krok 7, tvar pre inbox UI-12). Focus = ďalšia pending položka v D4
// poradí (nil = fronta došla); Counts = PRAVÉ počty (D3: unknown sa nevykreslí
// vôbec, nie ako falošná nula) pre OOB swap hlavičky; Calibration = S-R4 počty
// z toho istého čítania ako GET (žiadna druhá pravda).
type guiReviewQueueFragmentData struct {
	DecidedID   string
	Focus       *guiReviewQueueItem
	Counts      guiReviewQueueCounts
	Calibration guiReviewQueueCalibration
	CanAct      bool
	Ready       bool
	ActionErr   string
}

// ---- GET /review-queue/{id}/evidence/{evidence_id} (viewer+, UI-11)
//
// Excerpt dôkazu viazaný na INVESTIGÁCIU review bodu (review_queue.investigation_id,
// migrácia 000036): cudzí dôkaz ⇒ 404, nikdy sa nenahrádza iným excerptom.
// Render a statusová matica sú spoločné s investigačnou vetvou
// (guiServeEvidenceExcerpt/guiRenderEvidenceExcerpt, gui_investigation.go) —
// jedna pravda pre obe cesty. Čítanie je viewer+ (D6), MIMO /api/v1 (F16).

// handleGUIReviewQueueEvidence — GET /review-queue/{id}/evidence/{evidence_id}.
// Reťaz: guiGuard(viewer) → pathCanonicalID (400) → seam (adaptér preloží
// review_queue.investigation_id a vynúti SQL väzbu) → m7-evidence-pop fragment.
func (s *Server) handleGUIReviewQueueEvidence(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	if _, ok := vr.guiGuard(w, r, LevelViewer); !ok {
		return
	}
	itemID, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	s.guiServeEvidenceExcerpt(w, r, EvidenceExcerpt{},
		func(ctx context.Context, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error) {
			return s.evidenceExcerpt.ReviewItemEvidenceExcerpt(ctx, itemID, evidenceID)
		})
}

// handleGUIReviewQueue — GET /review-queue (viewer+), inbox dual-mode
// (UI-12): plná stránka, HX fragment riadkov („načieraj ďalších"
// offset v query) alebo HX fragment focus karty (?item= z UI-9 panelu).
// Zlyhanie čítania ⇒ 200 s úprimnou absenciou (čítací pohľad, nikdy 500).
func (s *Server) handleGUIReviewQueue(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole[guiReviewQueueView])
	if !ok {
		return
	}
	offset := guiReviewQueueOffset(r)
	focusID := guiReviewQueueItemID(r)
	// Akcie sú editor+ (D6): karta ich kreslí len editorovi, server ich aj tak
	// vynucuje v guiActionGuard — GUI nie je bezpečnostná hranica.
	canAct := data.Level >= int(LevelEditor)
	switch {
	case guiIsHTMXRequest(r) && offset > 0:
		// load-more: len nové riadky + OOB pätička (fronta sa appenduje).
		payload := s.guiReviewQueueRowsPayload(r.Context(), offset, focusID)
		payload.CanAct = canAct
		vr.renderReviewQueueBlock(w, guiReviewQueueRowsBlock, payload)
		return
	case guiIsHTMXRequest(r) && focusID != "":
		// výber bodu: len karta (fronta ostáva; URL nesie ?item=).
		payload := s.guiReviewQueuePayload(r.Context(), offset, focusID)
		payload.CanAct = canAct
		vr.renderReviewQueueBlock(w, guiReviewQueueFocusBlock, payload)
		return
	}
	payload := s.guiReviewQueuePayload(r.Context(), offset, focusID)
	payload.CanAct = canAct
	data.Payload = payload
	vr.render(w, guiReviewQueueView, data)
}

// guiReviewQueueOffset — query `offset` → počet už zobrazených riadkov.
// Neplatná/záporná hodnota = 0 (fronta od začiatku), príliš veľká sa stropuje
// (neohraničené číslo z URL by bol len spôsob, ako zaťažiť dotaz).
func guiReviewQueueOffset(r *http.Request) int32 {
	raw := strings.TrimSpace(r.URL.Query().Get(guiReviewQueueOffsetParam))
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n <= 0 {
		return 0
	}
	if n > int64(guiReviewQueueMaxOffset) {
		return guiReviewQueueMaxOffset
	}
	return int32(n)
}

// guiReviewQueueItemID — query `item` → id bodu pre focus kartu ("" = prvá
// položka D4 poradia). Id sa NEvaliduje na UUID: neexistujúce id nesmie rozbiť
// stránku — adaptér ho nenájde a karta padne na prvú položku fronty.
func guiReviewQueueItemID(r *http.Request) string {
	raw := strings.TrimSpace(r.URL.Query().Get(guiReviewQueueItemParam))
	if len(raw) > guiReviewQueueMaxItemID {
		return ""
	}
	return raw
}

// guiReviewQueuePayload — plná stránka / focus fragment: seam vráti RIADKY,
// pravé počty a focus bod jedným čítaním (D3: hlavička nemá vlastný count dotaz,
// takže nemôže ukázať iné číslo než fronta).
func (s *Server) guiReviewQueuePayload(ctx context.Context, shown int32, focusID string) guiReviewQueueData {
	d := guiReviewQueueData{Offset: shown, PageSize: guiReviewQueuePageSize, FocusID: focusID}
	if s.reviewQueue == nil {
		return d
	}
	// Full page kreslí všetko, čo už bolo načítané (offset + stránka), aby F5
	// po „načieraj ďalších" vrátil TEN ISTÝ stav fronty.
	page, rerr := s.reviewQueue.Inbox(ctx, ReviewQueueInboxRequest{
		Limit: shown + guiReviewQueuePageSize, ItemID: focusID,
	})
	if rerr != nil {
		d.ActionErr = guiReviewQueueReadErr(rerr)
		return d
	}
	return s.guiReviewQueueDataFrom(d, page, 0)
}

// guiReviewQueueRowsPayload — load-more fragment: len RIADKY od offsetu (fronta
// ich appenduje) + zvyšok; focus kartu fragment nekreslí (tá ostáva).
func (s *Server) guiReviewQueueRowsPayload(ctx context.Context, offset int32, focusID string) guiReviewQueueData {
	d := guiReviewQueueData{Offset: offset, PageSize: guiReviewQueuePageSize, FocusID: focusID}
	if s.reviewQueue == nil {
		return d
	}
	page, rerr := s.reviewQueue.Inbox(ctx, ReviewQueueInboxRequest{
		Offset: offset, Limit: guiReviewQueuePageSize, ItemID: focusID,
	})
	if rerr != nil {
		d.ActionErr = guiReviewQueueReadErr(rerr)
		return d
	}
	d = s.guiReviewQueueDataFrom(d, page, offset)
	d.Focus = nil
	return d
}

// guiReviewQueueDataFrom — spoločné naplnenie payloadu zo seam stránky (jediné
// miesto, kde sa počty/riadky/karta skladajú — GET, load-more aj fragment po
// rozhodnutí vidia rovnaký tvar).
func (s *Server) guiReviewQueueDataFrom(d guiReviewQueueData, page ReviewQueueInboxPage, base int32) guiReviewQueueData {
	d.Ready = true
	d.Calibration = guiReviewQueueCalibrationFrom(page.Calibration)
	d.Counts = guiReviewQueueCounts{
		PendingDisputed: page.Counts.PendingDisputed,
		PendingUnproven: page.Counts.PendingUnproven,
		Pending:         page.Counts.Pending,
		Decided:         page.Counts.Decided,
		Known:           true,
	}
	items := make([]guiReviewQueueItem, 0, len(page.Items))
	for i := range page.Items {
		items = append(items, guiReviewQueueItemFrom(page.Items[i]))
	}
	d.Items = items
	if page.Focus != nil {
		row := guiReviewQueueItemFrom(*page.Focus)
		d.Focus = &row
	}
	d.Remaining = page.Remaining
	d.Shown = int(base) + len(items)
	if page.Remaining > 0 {
		// int (nie int32): počet zobrazených riadkov + stránka nemá dôvod na
		// zúženie — žiadna konverzia, žiadny G115. base ≤ guiReviewQueueMaxOffset.
		d.NextOffset = int(base) + len(items)
	}
	if d.Focus != nil {
		d.FocusID = d.Focus.ID
	}
	return d
}

// guiReviewQueueCalibrationFrom — seam kalibrácia → render dáta (ratio 0..1 →
// percentá, prahová veta = konštanta).
func guiReviewQueueCalibrationFrom(cal ReviewQueueCalibration) guiReviewQueueCalibration {
	return guiReviewQueueCalibration{
		Confirmed:      cal.Confirmed,
		Downgraded:     cal.Downgraded,
		Reinvestigated: cal.Reinvestigated,
		RatioPct:       cal.Ratio * 100,
		Note:           guiReviewQueueThresholdNote,
	}
}

// guiReviewQueueFragmentPayload — dáta HX fragmentu po akcii (krok 7
// tvar pre inbox UI-12). NextPending drží D4 poradie + vylúčené id (rozhodnuté
// body sa nesmú vrátiť), Inbox s tým id dodá kartu S KONTEXTOM investigácie a
// pravé počty pre OOB hlavičku. Zlyhanie čítania fragment NEROZBije: chýbajúca
// časť sa nevykreslí (úprimná absencia), rozhodnutie už prebehlo.
func (s *Server) guiReviewQueueFragmentPayload(ctx context.Context, excludeIDs []string) guiReviewQueueFragmentData {
	frag := guiReviewQueueFragmentData{}
	if len(excludeIDs) > 0 {
		frag.DecidedID = excludeIDs[0]
	}
	if s.reviewQueue == nil {
		return frag
	}
	focusID := ""
	if item, ok, rerr := s.reviewQueue.NextPending(ctx, excludeIDs); rerr == nil && ok {
		focusID = item.ID
	}
	page, perr := s.reviewQueue.Inbox(ctx, ReviewQueueInboxRequest{
		Limit: guiReviewQueuePageSize, ItemID: focusID,
	})
	if perr != nil {
		return frag
	}
	d := s.guiReviewQueueDataFrom(guiReviewQueueData{}, page, 0)
	if focusID == "" {
		// NextPending nič nevrátil ⇒ fronta došla: karta musí ukázať prázdny
		// stav, nie poslednú (práve rozhodnutú) položku z Inbox fallbacku.
		d.Focus = nil
	}
	frag.Focus, frag.Counts = d.Focus, d.Counts
	frag.Calibration, frag.Ready = d.Calibration, d.Ready
	// Fragment vzniká len po akcii (editor+), takže karta ďalšieho bodu nesie
	// akcie — operátor má po rozhodnutí rovno čo robiť s ďalším bodom.
	frag.CanAct = true
	return frag
}

// guiReviewQueueItemFrom — jeden seam bod inboxu → render riadok. Akcie sa
// ponúkajú len pre pending bod a len tie, ktoré patria druhu (disputed:
// confirm/downgrade/reinvestigate; unproven: confirm/reinvestigate/close) —
// rovnaké pravidlo vynucuje adaptér (409 WrongKind), GUI ho len nezobrazuje ako
// voľbu. PrimaryAction = D4 primár druhu (disputed → downgrade, unproven →
// close), ktorý karta zvýrazní; ostatné akcie ostávajú dostupné.
func guiReviewQueueItemFrom(item ReviewQueueInboxItem) guiReviewQueueItem {
	survivors := guiReviewQueueSurvivors(item.Survivors)
	row := guiReviewQueueItem{
		ID:                       item.ID,
		InvestigationID:          item.InvestigationID,
		Kind:                     item.Kind,
		KindLabel:                guiReviewQueueKindLabel(item.Kind),
		KindClass:                guiReviewQueueKindClass(item.Kind),
		Band:                     item.Band,
		Statement:                item.Statement,
		Objection:                item.VerifierObjection,
		ContradictingEvidenceIDs: item.ContradictingEvidenceIDs,
		Survivors:                survivors,
		Why:                      guiReviewQueueWhy(item.Kind),
		InvestigationState:       item.InvestigationState,
		InvestigationVerdict:     item.InvestigationVerdict,
		AgentModel:               item.AgentModel,
		VerifierModel:            item.VerifierModel,
		Status:                   item.Status,
		StatusLabel:              guiReviewQueueStatusLabel(item.Status),
		StatusClass:              guiReviewQueueStatusClass(item.Status),
		ActionLabel:              guiReviewQueueActionLabel(item.Action),
		Actor:                    item.Actor,
		Note:                     item.Note,
		CreatedAt:                guiTime(item.CreatedAt),
		ExpiresAt:                item.ExpiresAt,
		Pending:                  item.Status == reviewStatusPending,
	}
	row.EvidenceIDs = guiReviewQueueEvidenceIDs(row)
	if item.ResolvedAt != nil {
		row.ResolvedAt = guiTime(*item.ResolvedAt)
	}
	if row.Pending {
		switch item.Kind {
		case reviewKindDisputedProven:
			row.CanConfirm, row.CanDowngrade, row.CanReinvestigate = true, true, true
			row.PrimaryAction = reviewDecideDowngrade
			row.ConfirmLabel = guiReviewQueueConfirmLabel(1)
		case reviewKindUnprovenFinding:
			row.CanConfirm, row.CanReinvestigate, row.CanClose = true, true, true
			row.PrimaryAction = reviewDecideClose
			row.ConfirmLabel = guiReviewQueueConfirmLabel(reviewDecideConfirmStepSecond)
			row.TwoStep = true
		}
	}
	return row
}

// guiReviewQueueConfirmLabel — label tlačidla potvrdenia: jednokrokové pre
// disputed_proven (krok 1), dvojkrokové pre cenný nález („POTVRĎ
// ZNOVA (2/2)"), kde druhý stisk posiela confirm_step=2.
func guiReviewQueueConfirmLabel(step int) string {
	if step == reviewDecideConfirmStepSecond {
		return "CONFIRM AGAIN (2/2)"
	}
	return "Confirm PROVEN"
}

// guiReviewQueueWhy — „prečo sporný / prečo cenný" veta karty. Neznámy druh ⇒
// prázdne (karta vetu nevykreslí, úprimná absencia).
func guiReviewQueueWhy(kind string) string {
	switch kind {
	case reviewKindDisputedProven:
		return guiReviewQueueWhyDisputed
	case reviewKindUnprovenFinding:
		return guiReviewQueueWhyUnproven
	default:
		return ""
	}
}

// guiReviewQueueEvidenceIDs — dôkazy, ktoré karta ponúka na klik (UI-11 excerpt
// endpoint): pri disputed sú to contradicting_evidence_ids, pri unproven dôkazy
// prežívajúcich hypotéz. Deduplikované a v stabilnom poradí (karta nesmie mať
// ten istý dôkaz dvakrát).
func guiReviewQueueEvidenceIDs(row guiReviewQueueItem) []string {
	seen := make(map[string]struct{}, len(row.ContradictingEvidenceIDs))
	out := make([]string, 0, len(row.ContradictingEvidenceIDs))
	add := func(ids []string) {
		for _, id := range ids {
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	add(row.ContradictingEvidenceIDs)
	for _, s := range row.Survivors {
		add(s.EvidenceIDs)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// guiReviewQueueKindLabel — druh bodu v reči fronty (mirror verdict chip štýlu:
// veľké písmená, žiadny nový slovník pre guiVerdictClassify).
func guiReviewQueueKindLabel(kind string) string {
	switch kind {
	case reviewKindDisputedProven:
		return "DISPUTED PROVEN"
	case reviewKindUnprovenFinding:
		return "VALUABLE FINDING"
	default:
		return guiDash(kind)
	}
}

// guiReviewQueueKindClass — CSS state token pre kind chip (existujúce .chip
// triedy, žiadna nová CSS).
func guiReviewQueueKindClass(kind string) string {
	switch kind {
	case reviewKindDisputedProven:
		return "state-stale"
	case reviewKindUnprovenFinding:
		return "state-investigating"
	default:
		return guiStateMuted
	}
}

// guiReviewQueueStatusLabel / guiReviewQueueStatusClass — stav bodu pre chip.
func guiReviewQueueStatusLabel(status string) string {
	switch status {
	case reviewStatusPending:
		return "Waiting for decision"
	case reviewStatusResolved:
		return "Decided"
	case reviewStatusExpired:
		return "Expired"
	default:
		return guiDash(status)
	}
}

func guiReviewQueueStatusClass(status string) string {
	switch status {
	case reviewStatusPending:
		return "state-queued"
	case reviewStatusResolved:
		return "state-resolved"
	case reviewStatusExpired:
		return guiStateMuted
	default:
		return guiStateMuted
	}
}

// guiReviewQueueActionLabel — rozhodnutie zapísané adaptérom v reči operátora.
func guiReviewQueueActionLabel(action string) string {
	switch action {
	case reviewQueueActionConfirm:
		return "Confirmed PROVEN"
	case reviewQueueActionDowngrade:
		return "Downgrade → UNRESOLVED"
	case reviewQueueActionReinvestigate:
		return "Re-investigation"
	case reviewQueueActionClose:
		return "Closed as finding"
	case "":
		return "—"
	default:
		return action
	}
}

// guiReviewQueueSurvivors — jsonb survivors → []guiReviewSurvivor. Neplatný/prázdny
// JSON ⇒ nil (úprimná absencia, riadok sa vykreslí bez survivorov, nie 500).
func guiReviewQueueSurvivors(raw json.RawMessage) []guiReviewSurvivor {
	if len(raw) == 0 {
		return nil
	}
	var survivors []guiReviewSurvivor
	if err := json.Unmarshal(raw, &survivors); err != nil {
		return nil
	}
	return survivors
}

// ---- POST /review-queue/{id}/{decide,undo,claim} (editor+, UI-10) --
//
// LD3 konsolidácia: 4 pôvodné cesty /confirm /downgrade /reinvestigate /close
// (requirement) sú NAHRADENÉ jednou cestou /decide s akciou v tele — id je VÝHRADNE
// z path (poradové/indexové parametre sa odmietajú 400, prototyp-1.2 trieda chýb
// „akcia podľa indexu riadku"), takže rozhodnutie sa nikdy nemôže vykonať nad
// susedným riadkom. Pribudli /undo (5 s okno, ten istý actor, zmaže feedback) a
// /claim (prevzatie bodu, `p` klávesa v UI-13).

// guiReviewDecide* — názvy formulárových polí rozhodnutia (jedna pravda pre
// handler aj šablónu; telo nesie KRÁTKE meno akcie, mapovanie na doménu drží
// reviewDecideDomainAction v reviewqueue.go).
const (
	guiReviewDecideField        = "action"
	guiReviewDecideStepField    = "confirm_step"
	guiReviewDecideNoteField    = "note"
	guiReviewDecideDecidedField = "decided"
)

// guiReviewQueueMsg* — texty opakované na viacerých miestach (sonar go:S1192,
// mirror guiStateMuted konvencie).
const (
	guiReviewQueueIDRequiredMsg  = "review queue id is required"
	guiReviewQueueUnavailableMsg = "review queue unavailable"
)

// reviewUndoCall / reviewClaimCall — mená id-only operácií UI-10 (undo, claim)
// pre prepínač handleGUIReviewQueueIDOnly. Žijú v produkčnom kóde (nie v _test.go),
// lebo ich volá handler; testy ich čítajú odtiaľ a nesmú ich deklarovať znova
// (dvojitá deklarácia v balíku = build break testov).
const (
	reviewUndoCall  = "undo"
	reviewClaimCall = "claim"
)

// guiReviewDecideForbiddenFields — polia, ktoré by tvrdili, že cieľ rozhodnutia
// je niečo iné než review_queue.id z path. krok 1 hovorí „poradové či
// indexové parametre sa ignorujú alebo dávajú 400" — volíme 400: ticho ignorovaný
// `index` by operátorovi dovolil myslieť si, že rozhodol riadok, ktorý nevidel.
var guiReviewDecideForbiddenFields = []string{"id", "index", "ordinal", "pos", "position", "idx"}

// handleGUIReviewQueueDecide — POST /review-queue/{id}/decide (editor+).
// Telo: action=confirm|downgrade|reinvestigate|close, confirm_step (2 = druhé
// potvrdenie), note (bounded), decided (voliteľný zoznam už rozhodnutých id pre
// HX fragment). Úspech: HX ⇒ fragment ďalšej položky + OOB počítadlá; inak 303
// (pôvodný form-flow requirement). Zlyhanie: HX ⇒ fragment chyby s reálnym statusom
// inak re-render fronty s ActionErr bannerom.
func (s *Server) handleGUIReviewQueueDecide(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		s.guiRenderReviewQueueFailure(w, r, data, http.StatusBadRequest, guiReviewQueueIDRequiredMsg)
		return
	}
	req, msg := guiReviewQueueDecideRequest(r, id)
	if msg != "" {
		s.guiRenderReviewQueueFailure(w, r, data, http.StatusBadRequest, msg)
		return
	}
	if s.reviewQueue == nil {
		// Route sa pri nil seame neregistruje (routesGUIReviewQueue); defensívne.
		s.guiRenderReviewQueueFailure(w, r, data, http.StatusInternalServerError, guiReviewQueueUnavailableMsg)
		return
	}
	if _, rerr := s.reviewQueue.Decide(r.Context(), req); rerr != nil {
		s.guiReviewQueueActionFailure(w, r, data, rerr)
		return
	}
	s.guiReviewQueueActionDone(w, r, req.ID)
}

// guiReviewQueueDecideRequest — telo rozhodnutia → seam request ("" = OK).
// Poradie kontrol: ParseForm → zákaz id/index polôh → akcia → poznámka → krok →
// actor. Každá chyba nesie vetu pre banner (konkrétna, nie „invalid form").
func guiReviewQueueDecideRequest(r *http.Request, id string) (ReviewDecideRequest, string) {
	if err := r.ParseForm(); err != nil {
		return ReviewDecideRequest{}, guiFormParseErrMsg
	}
	if field := guiReviewDecideSmuggledField(r); field != "" {
		return ReviewDecideRequest{}, fmt.Sprintf(
			"%s is not accepted in the body: the decision target is the review id in the path", field)
	}
	short := strings.TrimSpace(r.FormValue(guiReviewDecideField))
	if _, ok := reviewDecideDomainAction(short); !ok {
		return ReviewDecideRequest{}, "action is required and must be one of confirm, downgrade, reinvestigate, close"
	}
	note := strings.TrimSpace(r.FormValue(guiReviewDecideNoteField))
	if utf8.RuneCountInString(note) > reviewQueueNoteMax {
		return ReviewDecideRequest{}, fmt.Sprintf("note is %d characters; the limit is %d",
			utf8.RuneCountInString(note), reviewQueueNoteMax)
	}
	step, ok := guiReviewDecideConfirmStep(r.FormValue(guiReviewDecideStepField))
	if !ok {
		return ReviewDecideRequest{}, fmt.Sprintf("confirm_step must be 1 or %d", reviewDecideConfirmStepSecond)
	}
	return ReviewDecideRequest{
		ID:          id,
		Action:      short,
		ConfirmStep: step,
		Note:        note,
		Actor:       actorFromRequest(r), // prázdny ⇒ seam dostane anonymousSubject
	}, ""
}

// guiReviewDecideSmuggledField — vráti prvé zakázané pole prítomné v tele (""
// = žiadne). Prázdna hodnota sa počíta tiež: samotná prítomnosť poľa je pokus
// viazať rozhodnutie na niečo iné než path.
func guiReviewDecideSmuggledField(r *http.Request) string {
	for _, field := range guiReviewDecideForbiddenFields {
		if _, present := r.Form[field]; present {
			return field
		}
	}
	return ""
}

// guiReviewDecideConfirmStep — confirm_step → 1|2 (chýbajúce/prázdne = 1, teda
// jednokrokové rozhodnutie; všetko iné = neplatné). Krok sa NEdefaultuje na 2:
// druhé potvrdenie musí byť explicitné (krok 2).
func guiReviewDecideConfirmStep(raw string) (int, bool) {
	switch strings.TrimSpace(raw) {
	case "", "1":
		return 1, true
	case "2":
		return reviewDecideConfirmStepSecond, true
	default:
		return 0, false
	}
}

// guiReviewQueueExcludeIDs — id na vylúčenie z fragmentu ďalšej položky: práve
// rozhodnuté id + voliteľný zoznam `decided` (klient posiela id, ktoré už videl;
// UI-13 auto-advance). Strop guiReviewDecideMaxExcluded chráni dotaz pred
// neohraničeným zoznamom z tela.
func guiReviewQueueExcludeIDs(r *http.Request, decidedID string) []string {
	out := []string{decidedID}
	raw := r.FormValue(guiReviewDecideDecidedField)
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" || part == decidedID {
			continue
		}
		out = append(out, part)
		if len(out) >= guiReviewDecideMaxExcluded {
			break
		}
	}
	return out
}

// guiReviewDecideMaxExcluded — strop zoznamu vylúčených id (fronta je ohraničená
// rozhodnutiami; väčší zoznam z tela by bol len pokus o zaťaženie dotazu).
const guiReviewDecideMaxExcluded = 200

// handleGUIReviewQueueUndo — POST /review-queue/{id}/undo (editor+
// krok 4): vráti rozhodnutie do pending a zmaže feedback; okno 5 s a ten istý
// actor vynucuje adaptér (409 ReviewQueueErrUndoWindow). Bez tela — id z path.
func (s *Server) handleGUIReviewQueueUndo(w http.ResponseWriter, r *http.Request) {
	s.handleGUIReviewQueueIDOnly(w, r, reviewUndoCall)
}

// handleGUIReviewQueueClaim — POST /review-queue/{id}/claim (editor+
// krok 6): zapíše review_queue.actor; cudzí claim = 409, ten istý actor =
// idempotentné OK (rozhodnutie: prevzatie je viazanosť na prácu, nie rozhodnutie,
// takže opakované prevzatie tým istým editorom nemá čo pokaziť).
func (s *Server) handleGUIReviewQueueClaim(w http.ResponseWriter, r *http.Request) {
	s.handleGUIReviewQueueIDOnly(w, r, reviewClaimCall)
}

// handleGUIReviewQueueIDOnly — kostra undo/claim: guard → {id} → seam → 303 /
// HX fragment / banner. Actor = overený OIDC subject (rovnaký fallback ako API).
func (s *Server) handleGUIReviewQueueIDOnly(w http.ResponseWriter, r *http.Request, op string) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		s.guiRenderReviewQueueFailure(w, r, data, http.StatusBadRequest, guiReviewQueueIDRequiredMsg)
		return
	}
	if s.reviewQueue == nil {
		s.guiRenderReviewQueueFailure(w, r, data, http.StatusInternalServerError, guiReviewQueueUnavailableMsg)
		return
	}
	actor := actorFromRequest(r)
	var rerr *ReviewQueueError
	switch op {
	case reviewUndoCall:
		rerr = s.reviewQueue.Undo(r.Context(), id, actor)
	case reviewClaimCall:
		_, rerr = s.reviewQueue.Claim(r.Context(), id, actor)
	default:
		s.guiRenderReviewQueueFailure(w, r, data, http.StatusInternalServerError, guiReviewQueueUnavailableMsg)
		return
	}
	if rerr != nil {
		s.guiReviewQueueActionFailure(w, r, data, rerr)
		return
	}
	s.guiReviewQueueActionDone(w, r, id)
}

// guiReviewQueueActionFailure — zlyhanie akcie bez ohľadu na transport: HX ⇒
// fragment chyby s reálnym statusom (htmx error cestou; UI-12 číta 409 pre toast
// „už rozhodnuté (actor)"), bežný formulár ⇒ re-render fronty s ActionErr.
func (s *Server) guiReviewQueueActionFailure(w http.ResponseWriter, r *http.Request, data guiViewData, rerr *ReviewQueueError) {
	status, msg := guiReviewQueueActionBanner(rerr)
	if guiIsHTMXRequest(r) {
		s.guiViewRenderer.renderReviewQueueActionError(w, status, msg)
		return
	}
	s.guiRenderReviewQueueFailure(w, r, data, status, msg)
}

// guiReviewQueueActionDone — úspech akcie: HX ⇒ fragment ĎALŠEJ pending položky
// (D4 poradie, rozhodnuté id vylúčené) + OOB swap počítadiel (krok 7)
// bežný formulár ⇒ 303 na sanitizovaný referer (requirement flow ostáva).
func (s *Server) guiReviewQueueActionDone(w http.ResponseWriter, r *http.Request, decidedID string) {
	if guiIsHTMXRequest(r) {
		frag := s.guiReviewQueueFragmentPayload(r.Context(), guiReviewQueueExcludeIDs(r, decidedID))
		s.guiViewRenderer.renderReviewQueueNext(w, frag)
		return
	}
	http.Redirect(w, r, guiReviewQueueReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiReviewQueueReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// guiReviewQueueReturnPath — cieľ po akcii: sanitizovaný referer (same-host),
// inak "/review-queue".
func guiReviewQueueReturnPath(r *http.Request) string {
	if p := guiSanitizeReferer(r); p != "" {
		return p
	}
	return "/review-queue"
}

// guiRenderReviewQueueFailure — zlyhanie akcie: re-render fronty s ActionErr
// bannerom a zrkadleným statusom (mirror guiRenderConfigActionFailure), takže
// operátor vidí aktuálny stav aj dôvod. Payload sa skladá znovu (offset 0, bez
// focusu — referer sa neparsuje; úprimne celá prvá stránka fronty).
func (s *Server) guiRenderReviewQueueFailure(w http.ResponseWriter, r *http.Request, data guiViewData, status int, msg string) {
	payload := s.guiReviewQueuePayload(r.Context(), 0, "")
	payload.ActionErr = msg
	payload.Ready = false // chybový stav: frontu nevykresľujeme, banner je hlavný signál
	data.Payload = payload
	data.HealthChip = guiHealthChipFrom(s.health, RoleLevel(data.Level))
	s.guiViewRenderer.renderStatus(w, guiReviewQueueView, status, data)
}

// guiReviewQueueActionBanner — ReviewQueueError → (HTTP status, banner text).
// Zrkadlí writeReviewQueueError (reviewqueue.go) do HTML banneru: NotFound ⇒ 404,
// AlreadyResolved/WrongKind/Conflict ⇒ 409, Validation ⇒ 400, iné ⇒ 500 bez
// detailu (mirror writeInternalError).
func guiReviewQueueActionBanner(rerr *ReviewQueueError) (int, string) {
	switch rerr.Kind {
	case ReviewQueueErrValidation:
		return http.StatusBadRequest, "Invalid review request: " + rerr.Detail
	case ReviewQueueErrNotFound:
		return http.StatusNotFound, "No review queue item with that id."
	case ReviewQueueErrAlreadyResolved:
		if rerr.State != "" {
			return http.StatusConflict, fmt.Sprintf("The review item is already %s; a decision is one-shot.", rerr.State)
		}
		return http.StatusConflict, "The review item was already decided (or expired); a decision is one-shot — re-run the investigation to create a new pending review item."
	case ReviewQueueErrWrongKind:
		return http.StatusConflict, "This action does not apply to this review kind. " + rerr.Detail
	case ReviewQueueErrConflict:
		return http.StatusConflict, "Review action blocked: " + rerr.Detail
	case ReviewQueueErrTwoStepRequired:
		return http.StatusUnprocessableEntity, "This finding needs a second confirmation (confirm_step=2). " + rerr.Detail
	case ReviewQueueErrUndoWindow:
		return http.StatusConflict, "Undo is not possible: " + rerr.Detail + " (only the deciding actor may undo within 5 s)."
	case ReviewQueueErrClaimed:
		return http.StatusConflict, fmt.Sprintf("The review item is already claimed by %q.", rerr.Actor)
	default: // ReviewQueueErrInternal
		return http.StatusInternalServerError, "Review action could not be completed; try again later."
	}
}

// guiReviewQueueReadErr — chyba čítania fronty → banner text (validácia filtra
// by sem nemala prejsť — handler ju overuje skôr; internal = všeobecný text).
func guiReviewQueueReadErr(rerr *ReviewQueueError) string {
	if rerr.Kind == ReviewQueueErrValidation {
		return "Invalid filter: " + rerr.Detail
	}
	return "Review queue could not be read; try again later."
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-10 M1a: GUI akcie konsolidované na /review-queue/{id}/decide (akcia v tele, id výhradne z path) + /undo + /claim; LD3 nahradila 4 pôvodné cesty /confirm /downgrade /reinvestigate /close (tie sú pre GUI zrušené, JSON /api/v1 kontrakt ostáva); HX vetva po rozhodnutí vykreslí fragment ďalšej pending položky (NextPending, rozhodnuté id vylúčené) a chybová vetva fragment s reálnym statusom)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// (UI-12 M3a: GET /review-queue je triage inbox — guiReviewQueueData nesie
// zobrazené riadky, focus kartu, PRAVÉ počty (D3) a kalibráciu z jedného seam čítania
// (ReviewQueueControl.Inbox), offset/page 25 + NextOffset/Remaining pre „+ X ďalších",
// ?item= deep-link, HX dualita (plná stránka / reviewQueueRowsFragment / reviewQueueFocus);
// karta nesie band z investigation.priority, „prečo" vetu, námietku, survivorov s citáciami,
// zviazanú investigáciu (stav·verdikt·modely), TTL cez ttlFmt (nil+unproven ⇒ „bez
// expirácie") a primár druhu (disputed → downgrade, unproven → close); filtre status/kind
// zrušené spolu s requirement form-viewerom (inbox je fronta pending bodov))
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (guiHealthChipFrom dostáva úroveň session a odvodzuje HealthStatus.OutboxBadgeAdminLink (admin+ ⇒ badge odkaz na /admin, nižšie roly ⇒ neodkazový indikátor); action-failure re-rendery volajú s RoleLevel(data.Level))
