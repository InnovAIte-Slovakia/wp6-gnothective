// GET /api/v1/review-queue + POST /api/v1/review-queue/{id}/{confirm,downgrade,
// reinvestigate,close} — fronta ľudskej revízie sporných verdiktov
// review finding S4, S-R2/S-R3/S-R4; F-404, §2.7.1 vrstva 1/2).
//
// Vrstenie (§4.5): api NESMIE importovať store. Seam ReviewQueueControl
// je preto deklarovaný TU (konzument) s api-lokálnou chybovou slovnou zásobou
// (ReviewQueueError) — implementáciu, store typy a transakcie nasadzuje
// kompozičný koreň cmd/gnothective adaptérom (reviewqueue_adapter.go). Rovnaký
// režim ako ClusterSplitControl/InvestigationFeedbackStore.
//
// Kontrakt (frozen-spec S4):
//   - GET — viewer+; filtre status/kind + bounded limit (muterules konvencia:
//     jednoduché pole v obálke, žiadny kurzor — fronta je ohraničená a mutuje
//     sa rozhodnutiami, nie stránkovaním); odpoveď {items[], calibration}.
//   - confirm — editor+; len disputed_proven; fronta → resolved
//     action=confirm_proven, report sa NEMENÍ (PROVEN ostáva, námietka
//     zamietnutá).
//   - downgrade — editor+; len disputed_proven; fronta → resolved
//     action=downgrade_unresolved + report root_cause_status → UNRESOLVED
//     s reason segmentom nesúcim reviewer note (bounded).
//   - reinvestigate — editor+; oba druhy; fronta → resolved action=reinvestigate
//   - nový beh nad podkladovým klastrom (existujúci trigger seam, štandardný
//     toolset v1 — rozšírený toolset je mimo rozsahu).
//   - close — editor+; len unproven_finding; fronta → resolved
//     action=close_as_finding, report ostáva UNPROVEN („uzavrieť ako nález").
//   - všetky POST idú protectMutating reťazcom (auth → ratelimit → idem → audit
//     → handler), takže každá akcia má audit_log stopu kto/kedy (EU AI Act
//     Art. 14, AK-5); „prečo" nesie note v tele (bounded) + fronta/verdict_reason.
//   - chyby RFC 9457: 404 neznámy bod, 409 už rozhodnuté / zlý druh / blokovaný
//     trigger, 400 validácia (dĺžka note, filtre, limit), 403 editor, 500.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
)

// reviewQueueNoteMax — strop dĺžky poznámky reviewera („prečo", AK-5; znaky,
// nie bajty — človek píše text). Poznámka ide do review_queue.note aj do
// verdict_reason segmentu pri downgrade (store cap 512 znakov; dlhšia poznámka
// sa v segmente skráti, v audit stope ostáva celá).
const reviewQueueNoteMax = 1024

// reviewKind*/reviewStatus* — api-lokálne kópie doménových hodnôt review_queue
// (migrácia 000036 CHECK; store konštanty sú jediný zdroj pravdy pre store).
// api ich drží vlastné, aby neimportoval store (§4.5) — rovnaký režim
// ako mute-rule doménové hodnoty v muterules.go.
const (
	reviewKindDisputedProven  = "disputed_proven"
	reviewKindUnprovenFinding = "unproven_finding"

	reviewStatusPending  = "pending"
	reviewStatusResolved = "resolved"
	reviewStatusExpired  = "expired"
)

// reviewQueueAction* — mená akcií pre chybové hlášky a výsledok (hodnoty
// zapisuje adaptér; api ich používa len v odpovedi/hintoch, nie ako doménu).
const (
	reviewQueueActionConfirm       = "confirm_proven"
	reviewQueueActionDowngrade     = "downgrade_unresolved"
	reviewQueueActionReinvestigate = "reinvestigate"
	reviewQueueActionClose         = "close_as_finding"
)

// reviewDecide* — KRÁTKE mená rozhodnutia z GUI (UI-10): telo
// formulára nesie `action=confirm|downgrade|reinvestigate|close`, kým doménový
// stĺpec review_queue.action nesie plné mená (reviewQueueAction*). Mapovanie drží
// reviewDecideDomainAction nižšie — dve slovné zásoby sa nesmú premiešať.
const (
	reviewDecideConfirm       = "confirm"
	reviewDecideDowngrade     = "downgrade"
	reviewDecideReinvestigate = "reinvestigate"
	reviewDecideClose         = "close"
)

// reviewDecideConfirmStepSecond — druhé, explicitné potvrdenie 2-krokového
// PROVEN (krok 2): `confirm` na unproven_finding bez neho = 422.
// Jedna konštanta, aby guard aj hint hovorili to isté číslo.
const reviewDecideConfirmStepSecond = 2

// ReviewDecideConfirmStepSecond — exportovaná hodnota druhého potvrdenia pre
// kompozičný adaptér (guard 2-krokového PROVEN musí hovoriť to isté číslo ako
// handler; dve nezávislé konštanty by sa mohli rozísť).
const ReviewDecideConfirmStepSecond = reviewDecideConfirmStepSecond

// reviewDecideDomainAction — krátke meno z tela → doménová hodnota
// review_queue.action. Neznáme meno = („", false) → 400 (žiadne tiché
// defaultovanie rozhodnutia).
func reviewDecideDomainAction(short string) (string, bool) {
	switch short {
	case reviewDecideConfirm:
		return reviewQueueActionConfirm, true
	case reviewDecideDowngrade:
		return reviewQueueActionDowngrade, true
	case reviewDecideReinvestigate:
		return reviewQueueActionReinvestigate, true
	case reviewDecideClose:
		return reviewQueueActionClose, true
	default:
		return "", false
	}
}

// ReviewDecideDomainAction — exportovaná podoba reviewDecideDomainAction pre
// kompozičný adaptér (UI-10): cmd nemá prístup k neexportovanému
// identifikátoru, ale mapovanie krátke meno → doménová hodnota review_queue.action
// musí mať JEDNU pravdu (druhá kópia v adaptéri by sa rozišla s handlerom).
func ReviewDecideDomainAction(short string) (string, bool) { return reviewDecideDomainAction(short) }

// ReviewQueueFilter — filter zoznamu (prázdne pole = bez filtra; hodnoty
// overuje handler proti doméne, adaptér ich posiela do store.List).
type ReviewQueueFilter struct {
	Status string
	Kind   string
	Limit  int32
}

// ReviewQueueItem — jeden review bod v api jazyku (bez store typov). NULL
// voliteľné polia sú pointery/rezy: prázdny zoznam = NULL v DB (objection sa
// netýka tohto druhu), nie „objection bez evidence" (store konvencia).
type ReviewQueueItem struct {
	ID                       string
	InvestigationID          string
	Kind                     string
	Statement                string
	VerifierObjection        *string
	ContradictingEvidenceIDs []string
	Survivors                json.RawMessage
	Status                   string
	Action                   string
	Actor                    string
	Note                     string
	CreatedAt                time.Time
	ExpiresAt                *time.Time
	ResolvedAt               *time.Time
}

// ReviewQueueCalibration — S-R4 kalibračný metric (P2). Ratio = confirmed/
// (confirmed+downgraded); reinvestigated sa počíta zvlášť (nový beh nie je
// potvrdenie ani downgrade). Prahy (S-R4): >80 % potvrdzuje = verifier je
// prekalibrovaný (príliš zhovievavý); <20 % = verifier je zbytočný (príliš
// prísny). Cieľ M5 po #204 A1 feed fixe: ≤30 % podiel potvrdení (t. j. väčšina
// sporov sa má vyriešiť downgradom, nie potvrdením).
type ReviewQueueCalibration struct {
	Confirmed      int64
	Downgraded     int64
	Reinvestigated int64
	Ratio          float64
}

// ReviewQueueList — výsledok List: položky fronty + kalibrácia (jedna odpoveď,
// žiadne druhé volanie pre metric).
type ReviewQueueList struct {
	Items       []ReviewQueueItem
	Calibration ReviewQueueCalibration
}

// ReviewQueueActionResult — výsledok úspešnej akcie (handler ho mapuje na 200).
// NewInvestigationID nesie len reinvestigate (nový beh), ReportRootCauseStatus
// len downgrade („UNRESOLVED") — ostatné akcie report nemenia.
type ReviewQueueActionResult struct {
	ID                    string
	Status                string
	Action                string
	InvestigationID       string
	NewInvestigationID    string
	ReportRootCauseStatus string
}

// ReviewDecideRequest — jedno rozhodnutie z GUI (UI-10). ID je
// VÝHRADNE z path (handler ho sem posúva po odmietnutí index/poradových
// parametrov); Action je KRÁTKE meno z tela (reviewDecide*), ktoré adaptér
// prekladá na doménovú hodnotu. ConfirmStep nesie 1 (jednokrokové) alebo 2
// (explicitné druhé potvrdenie — povinné pre `confirm` na unproven_finding).
// Note = „prečo" reviewera (bounded v handleri, zrkadlo reviewQueueNoteMax).
type ReviewDecideRequest struct {
	ID          string
	Action      string
	ConfirmStep int
	Note        string
	Actor       string
}

// ReviewQueueInboxRequest — jeden pohľad na inbox frontu (UI-12).
// Offset = koľko riadkov je už zobrazených (load-more), Limit = veľkosť stránky
// (0 = adaptérová defaulta), ItemID = ?item= deep-link (prázdne = prvá položka
// D4 poradia). Filtre status/kind tu NIE SÚ: inbox je fronta pending bodov.
type ReviewQueueInboxRequest struct {
	Offset int32
	Limit  int32
	ItemID string
}

// ReviewQueueInboxItem — riadok fronty + kontext investigácie, ktorý kreslí
// focus karta (UI-12): band z investigation.priority (D4 poradie)
// stav + verdikt + modely investigácie. Vložený ReviewQueueItem drží všetky
// pôvodné polia (statement/objection/survivors/TTL/stav).
type ReviewQueueInboxItem struct {
	ReviewQueueItem
	Band                 string
	InvestigationState   string
	InvestigationVerdict string
	AgentModel           string
	VerifierModel        string
}

// ReviewQueueCounts — pravdivé počty hlavičky (D3): pending per druh, pending
// celkom a rozhodnuté (resolved). Nikdy sa neodvodzujú z dĺžky stránky.
type ReviewQueueCounts struct {
	PendingDisputed int64
	PendingUnproven int64
	Pending         int64
	Decided         int64
}

// ReviewQueueInboxPage — jedna stránka inboxu: riadky v D4 poradí, focus bod
// (ItemID alebo prvý riadok), počty, zvyšok nad rámec stránky (Remaining =
// Pending − zobrazené) a S-R4 kalibrácia z toho istého čítania.
type ReviewQueueInboxPage struct {
	Items       []ReviewQueueInboxItem
	Focus       *ReviewQueueInboxItem
	Counts      ReviewQueueCounts
	Remaining   int64
	Calibration ReviewQueueCalibration
}

// ReviewQueueControl — čítací + mutovací seam fronty revízie (S4).
// Deklarovaný konzumentom; cmd adaptér ho plní nad store.ReviewQueueRepository
// + report downgrade op + existujúcim trigger seamom. Všetky metódy vracajú
// *ReviewQueueError (api-lokálny typ, nie store sentinel) — api nepozná jazyk
// chýb balíka store (§4.5).
type ReviewQueueControl interface {
	// List — filtrovaný zoznam + kalibrácia (bounded limit, default v adaptéri).
	List(ctx context.Context, filter ReviewQueueFilter) (ReviewQueueList, *ReviewQueueError)
	// PendingCount — PRAVDIVÝ počet pending bodov fronty (COUNT(*) WHERE
	// status='pending'; UI-4 nav badge). Zámerne oddelené od List
	// List je bounded (default reviewQueueDefaultLimit=100), takže len(Items)
	// NIE JE počet fronty — badge nad capnutým zoznamom by klamal operátora
	// (D3 zásada, žiadna capka sa nesmie dostať do počtu).
	PendingCount(ctx context.Context) (int64, *ReviewQueueError)
	// Confirm — potvrdenie sporného PROVEN (len disputed_proven); report
	// zostáva PROVEN, fronta → resolved action=confirm_proven.
	Confirm(ctx context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError)
	// Downgrade — zhodenie sporného PROVEN na UNRESOLVED (len disputed_proven);
	// fronta → resolved action=downgrade_unresolved + report UNRESOLVED
	// s reason segmentom z poznámky.
	Downgrade(ctx context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError)
	// Reinvestigate — nový beh nad podkladovým klastrom (oba druhy); fronta →
	// resolved action=reinvestigate.
	Reinvestigate(ctx context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError)
	// Close — uzavretie cenného nálezu ako nálezu (len unproven_finding);
	// report zostáva UNPROVEN, fronta → resolved action=close_as_finding.
	Close(ctx context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError)
	// Decide — konsolidované rozhodnutie GUI (UI-10, LD3): review_queue
	// update + investigation_feedback insert v JEDNEJ transakcii. 2-krokové
	// PROVEN pre unproven_finding vynucuje ADAPTÉR (potrebuje poznať kind;
	// ReviewQueueErrTwoStepRequired → 422). reinvestigate sa NEspúšťa tu —
	// dispatch robí scheduler až po 5 s undo okne (LD2).
	Decide(ctx context.Context, req ReviewDecideRequest) (ReviewQueueActionResult, *ReviewQueueError)
	// Undo — vrátenie rozhodnutia do pending (krok 4): len ten istý
	// actor a len do 5 s od resolved_at, inak ReviewQueueErrUndoWindow (409).
	// Zmaže aj investigation_feedback riadok zapísaný rozhodnutím.
	Undo(ctx context.Context, id, actor string) *ReviewQueueError
	// Claim — prevzatie pending bodu (krok 6): zapíše review_queue.actor.
	// Cudzí claim = ReviewQueueErrClaimed (409); ten istý actor = idempotentné OK.
	Claim(ctx context.Context, id, actor string) (ReviewQueueActionResult, *ReviewQueueError)
	// NextPending — ďalší pending bod v D4 poradí (P-band ASC → expires_at ASC
	// NULLS LAST → created_at ASC) okrem zadaných id (krok 7: HX
	// odpoveď = fragment ďalšej položky). Okrem už rozhodnutých id sa vylučuje
	// aj ten, ktorý práve dostal rozhodnutie.
	NextPending(ctx context.Context, excludeIDs []string) (ReviewQueueItem, bool, *ReviewQueueError)
	// Inbox — stránkovaná pending fronta v D4 poradí + pravdivé počty + focus bod
	// (UI-12). JEDNO čítanie drží riadky, počty aj kalibráciu, takže
	// hlavička, fronta a karta nemôžu ukazovať tri rôzne stavy fronty.
	Inbox(ctx context.Context, req ReviewQueueInboxRequest) (ReviewQueueInboxPage, *ReviewQueueError)
}

// WithReviewQueueControl — nasadí seam a ZAREGISTRUJE GET + 4 POST
// api/v1/review-queue… (S4). Bez nasadenia sa route NEREGISTRUJÚ
// (404, seam-kultúra server.go — rovnaká ako clusterSplit/feedback): endpoint
// nad neprítomnou schopnosťou by klamal operátora.
func WithReviewQueueControl(ctl ReviewQueueControl) ServerOption {
	return func(s *Server) { s.reviewQueue = ctl }
}

// ReviewQueueErrorKind — druh zlyhania review akcie (discriminator).
type ReviewQueueErrorKind int

const (
	// ReviewQueueErrValidation — neplatný vstup (filtre/limit/poznámka) → 400.
	ReviewQueueErrValidation ReviewQueueErrorKind = iota
	// ReviewQueueErrNotFound — review bod neexistuje → 404.
	ReviewQueueErrNotFound
	// ReviewQueueErrAlreadyResolved — bod je už resolved/expired → 409
	// (rozhodnutie je jednorazové; TTL expire je tiež rozhodnutie času).
	ReviewQueueErrAlreadyResolved
	// ReviewQueueErrWrongKind — akcia nepatrí druhu bodu (confirm/close na
	// opačnom druhu) → 409.
	ReviewQueueErrWrongKind
	// ReviewQueueErrConflict — akciu blokuje stav podkladu (trigger zamietnutý:
	// utlmený problém, anti-redundancy okno, chýbajúci člen klastra) → 409.
	ReviewQueueErrConflict
	// ReviewQueueErrTwoStepRequired — `confirm` na unproven_finding bez
	// confirm_step=2 (krok 2: server-side obrana 2-krokového PROVEN)
	// → 422.
	ReviewQueueErrTwoStepRequired
	// ReviewQueueErrUndoWindow — undo mimo okna (iný actor alebo > 5 s od
	// resolved_at, alebo bod nie je resolved) → 409.
	ReviewQueueErrUndoWindow
	// ReviewQueueErrClaimed — bod si prevzal INÝ editor → 409.
	ReviewQueueErrClaimed
	// ReviewQueueErrInternal — chyba perzistencie/seamu → 500 (detail skrytý).
	ReviewQueueErrInternal
)

// ReviewQueueError — api-lokálny nosič zlyhania review akcie. Detail platí pre
// Validation/WrongKind/Conflict/TwoStep/UndoWindow/Claimed (ľudské vysvetlenie
// pre hint); identita sedí v Kind, nie v texte (rovnaká disciplína ako
// SplitError/FeedbackError). State nesie AKTUÁLNY stav bodu pri 409
// krok 1: „non-pending status → 409 with current state in body") — operátor má
// vidieť, čo s bodom medzitým urobil niekto iný.
type ReviewQueueError struct {
	Kind   ReviewQueueErrorKind
	Detail string
	State  string
	// Actor — pri Claimed: kto si bod prevzal (meno aktéra z review_queue.actor).
	Actor string
}

// NewReviewQueueValidation — constructor pre 400.
func NewReviewQueueValidation(detail string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrValidation, Detail: detail}
}

// NewReviewQueueNotFound — constructor pre 404.
func NewReviewQueueNotFound() *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrNotFound}
}

// NewReviewQueueAlreadyResolved — constructor pre 409 (už rozhodnuté).
func NewReviewQueueAlreadyResolved() *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrAlreadyResolved}
}

// NewReviewQueueAlreadyResolvedState — 409 so stavom, ktorý bod má
// krok 1: telo 409 nesie aktuálny stav, napr. „resolved"/„expired").
func NewReviewQueueAlreadyResolvedState(state string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrAlreadyResolved, State: state}
}

// NewReviewQueueWrongKind — constructor pre 409 (akcia nepatrí druhu).
func NewReviewQueueWrongKind(detail string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrWrongKind, Detail: detail}
}

// NewReviewQueueConflict — constructor pre 409 (trigger/stav podkladu blokuje).
func NewReviewQueueConflict(detail string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrConflict, Detail: detail}
}

// NewReviewQueueTwoStepRequired — constructor pre 422 (krok 2
// `confirm` na unproven_finding bez confirm_step=2).
func NewReviewQueueTwoStepRequired(detail string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrTwoStepRequired, Detail: detail}
}

// NewReviewQueueUndoWindow — constructor pre 409 (krok 4: undo mimo
// 5 s okna alebo cudzím actorom).
func NewReviewQueueUndoWindow(detail string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrUndoWindow, Detail: detail}
}

// NewReviewQueueClaimed — constructor pre 409 (krok 6: cudzí claim).
// actor = kto si bod prevzal (meno z review_queue.actor).
func NewReviewQueueClaimed(actor string) *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrClaimed, Actor: actor}
}

// NewReviewQueueInternal — constructor pre 500 (detail skrytý).
func NewReviewQueueInternal() *ReviewQueueError {
	return &ReviewQueueError{Kind: ReviewQueueErrInternal}
}

// reviewQueueItemDTO — review bod vo formáte API. Voliteľné časy sú null, keď
// neexistujú (pending nemá resolved_at, unproven nemá expires_at) — null je
// úprimnejší než vymyslený čas. action/actor/note sú prítomné vždy (pending
// nesie prázdne reťazce — žiadne rozhodnutie pred rozhodnutím).
type reviewQueueItemDTO struct {
	ID                       string          `json:"id"`
	InvestigationID          string          `json:"investigation_id"`
	Kind                     string          `json:"kind"`
	Statement                string          `json:"statement"`
	VerifierObjection        *string         `json:"verifier_objection"`
	ContradictingEvidenceIDs []string        `json:"contradicting_evidence_ids"`
	Survivors                json.RawMessage `json:"survivors"`
	Status                   string          `json:"status"`
	Action                   string          `json:"action"`
	Actor                    string          `json:"actor"`
	Note                     string          `json:"note"`
	CreatedAt                string          `json:"created_at"`
	ExpiresAt                *string         `json:"expires_at"`
	ResolvedAt               *string         `json:"resolved_at"`
}

// reviewQueueCalibrationDTO — kalibračný metric vo formáte API (S-R4).
type reviewQueueCalibrationDTO struct {
	Confirmed      int64   `json:"confirmed"`
	Downgraded     int64   `json:"downgraded"`
	Reinvestigated int64   `json:"reinvestigated"`
	ConfirmedRatio float64 `json:"confirmed_ratio"`
}

// reviewQueueListDTO — obálka GET /api/v1/review-queue: items sú VŽDY pole
// (prázdna fronta = [], nie null), kalibrácia je vždy prítomná.
type reviewQueueListDTO struct {
	Items       []reviewQueueItemDTO      `json:"items"`
	Calibration reviewQueueCalibrationDTO `json:"calibration"`
}

// reviewQueueActionResultDTO — telo úspešnej akcie (200). Voliteľné polia sa
// vynechávajú, keď ich akcia nenastavuje (confirm/close nemenia report).
type reviewQueueActionResultDTO struct {
	ID                    string `json:"id"`
	Status                string `json:"status"`
	Action                string `json:"action"`
	InvestigationID       string `json:"investigation_id"`
	NewInvestigationID    string `json:"new_investigation_id,omitempty"`
	ReportRootCauseStatus string `json:"report_root_cause_status,omitempty"`
}

// reviewQueueActionRequest — telo akčných POSTov; jediné pole note = „prečo"
// (AK-5). Neznáme polia sa ODMIETAJÚ (decodeOptionalJSON) — tichý preklep by
// znamenal rozhodnutie bez dôvodu.
type reviewQueueActionRequest struct {
	Note string `json:"note"`
}

// reviewQueueActionBodyHint — ukážkové telo pre fieldError.Hint (jedna pravda
// pre 400 malformed aj validation vetvu).
const reviewQueueActionBodyHint = `{"note": "why the reviewer decided (max 1024 characters)"}`

// invalidReviewQueueID — trieda chyby pre prázdne {id} (chi segment; rovnaký
// štýl ako invalidClusterID/invalidInvestigationFeedbackID).
const invalidReviewQueueID = "invalid review id"

// reviewQueueInternalContext — jednotný „what" pre writeInternalError (sonar
// S1192: rovnaký literál na viacerých miestach).
const reviewQueueInternalContext = "review queue"

// handleReviewQueueList — GET /api/v1/review-queue (viewer+).
//
// Filtre status/kind sa validujú proti doméne (400, nie tichá prázdna strana:
// preklep „pendig" by inak vyzeral ako prázdna fronta). Limit = house read
// limit 1..200 default 50; kurzor sa NEpoužíva (muterules konvencia — fronta
// je ohraničená a rozhodnutia ju zmenšujú, stránkovanie by pridalo HMAC kurzor
// bez úžitku a route by bez GNOT_CURSOR_HMAC_KEY padala na 500).
func (s *Server) handleReviewQueueList(w http.ResponseWriter, r *http.Request) {
	status, ok := reviewQueueFilterValue(w, "status", r.URL.Query().Get("status"),
		reviewStatusPending, reviewStatusResolved, reviewStatusExpired)
	if !ok {
		return
	}
	kind, ok := reviewQueueFilterValue(w, "kind", r.URL.Query().Get("kind"),
		reviewKindDisputedProven, reviewKindUnprovenFinding)
	if !ok {
		return
	}
	limit, err := parseReadLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return
	}
	result, rerr := s.reviewQueue.List(r.Context(), ReviewQueueFilter{
		Status: status, Kind: kind, Limit: int32(limit), // #nosec G115 -- limit ∈ <1,200> ⊂ int32 (parseReadLimit clamp)
	})
	if rerr != nil {
		writeReviewQueueError(w, rerr)
		return
	}
	writeJSON(w, http.StatusOK, toReviewQueueListDTO(result))
}

// reviewQueueFilterValue — validácia jedného query filtra proti doméne.
// Prázdna hodnota = bez filtra (""); známa hodnota prejde; neznáma = 400 s
// hintom množiny. Vracia (value, true) pri priechode.
func reviewQueueFilterValue(w http.ResponseWriter, field, raw string, allowed ...string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", true
	}
	for _, a := range allowed {
		if value == a {
			return value, true
		}
	}
	writeProblem(w, http.StatusBadRequest, "invalid "+field,
		fmt.Sprintf("%s %q is not one of %s", field, value, strings.Join(allowed, ", ")),
		[]fieldError{{Field: field, Hint: strings.Join(allowed, " | ")}})
	return "", false
}

// handleReviewQueueConfirm — POST /api/v1/review-queue/{id}/confirm (editor+).
func (s *Server) handleReviewQueueConfirm(w http.ResponseWriter, r *http.Request) {
	s.handleReviewQueueAction(w, r, reviewQueueActionConfirm)
}

// handleReviewQueueDowngrade — POST /api/v1/review-queue/{id}/downgrade (editor+).
func (s *Server) handleReviewQueueDowngrade(w http.ResponseWriter, r *http.Request) {
	s.handleReviewQueueAction(w, r, reviewQueueActionDowngrade)
}

// handleReviewQueueReinvestigate — POST /api/v1/review-queue/{id}/reinvestigate (editor+).
func (s *Server) handleReviewQueueReinvestigate(w http.ResponseWriter, r *http.Request) {
	s.handleReviewQueueAction(w, r, reviewQueueActionReinvestigate)
}

// handleReviewQueueClose — POST /api/v1/review-queue/{id}/close (editor+).
func (s *Server) handleReviewQueueClose(w http.ResponseWriter, r *http.Request) {
	s.handleReviewQueueAction(w, r, reviewQueueActionClose)
}

// handleReviewQueueAction — spoločná kostra 4 akčných POSTov: {id} → telo
// (note, bounded) → actor z overenej identity → seam → 200/chyba. Rozdiel je
// len v metóde seamu, ktorú volá podľa action; doménové obmedzenia druhu
// (confirm/close len jeden kind) vynucuje adaptér (409 WrongKind).
func (s *Server) handleReviewQueueAction(w http.ResponseWriter, r *http.Request, action string) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeProblem(w, http.StatusBadRequest, invalidReviewQueueID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "review queue UUIDv7"}})
		return
	}
	req, ok := decodeReviewQueueActionBody(w, r)
	if !ok {
		return
	}
	note := strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(note) > reviewQueueNoteMax {
		writeProblem(w, http.StatusBadRequest, "invalid note",
			fmt.Sprintf("note is %d characters; the limit is %d", utf8.RuneCountInString(note), reviewQueueNoteMax),
			[]fieldError{{Field: "note", Hint: fmt.Sprintf("max %d characters", reviewQueueNoteMax)}})
		return
	}
	// actor = overený OIDC subject (IdentityFrom precedent, audit.go). Prázdny
	// subject = nemontovaný authenticator (open parita) → fallback anonymous,
	// rovnaký ako audit stopa (žiadne tiché prázdne „kto").
	actor := actorFromRequest(r)
	if actor == "" {
		actor = anonymousSubject
	}
	var result ReviewQueueActionResult
	var rerr *ReviewQueueError
	switch action {
	case reviewQueueActionConfirm:
		result, rerr = s.reviewQueue.Confirm(r.Context(), id, actor, note)
	case reviewQueueActionDowngrade:
		result, rerr = s.reviewQueue.Downgrade(r.Context(), id, actor, note)
	case reviewQueueActionReinvestigate:
		result, rerr = s.reviewQueue.Reinvestigate(r.Context(), id, actor, note)
	case reviewQueueActionClose:
		result, rerr = s.reviewQueue.Close(r.Context(), id, actor, note)
	default:
		// Sem sa nedá dostať (registrované sú len 4 akcie); defenzívna 500.
		writeInternalError(w, reviewQueueInternalContext)
		return
	}
	if rerr != nil {
		writeReviewQueueError(w, rerr)
		return
	}
	// S1016: polia seam výsledku a DTO sú totožné (poradie aj typy) — konverzia
	// namiesto literálu; json tagy sa menia len pri serializácii.
	writeJSON(w, http.StatusOK, reviewQueueActionResultDTO(result))
}

// decodeReviewQueueActionBody — telo akcie (voliteľné; prázdne = note "").
// Neznáme polia sa ODMIETAJÚ (decodeOptionalJSON) — rovnaký dôvod ako
// decodeMuteRuleBody.
func decodeReviewQueueActionBody(w http.ResponseWriter, r *http.Request) (reviewQueueActionRequest, bool) {
	var req reviewQueueActionRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: reviewQueueActionBodyHint}})
		return req, false
	}
	return req, true
}

// toReviewQueueListDTO — seam výsledok → JSON obálka (items vždy pole).
func toReviewQueueListDTO(result ReviewQueueList) reviewQueueListDTO {
	items := make([]reviewQueueItemDTO, 0, len(result.Items))
	for _, item := range result.Items {
		items = append(items, toReviewQueueItemDTO(item))
	}
	return reviewQueueListDTO{
		Items: items,
		Calibration: reviewQueueCalibrationDTO{
			Confirmed:      result.Calibration.Confirmed,
			Downgraded:     result.Calibration.Downgraded,
			Reinvestigated: result.Calibration.Reinvestigated,
			ConfirmedRatio: result.Calibration.Ratio,
		},
	}
}

// toReviewQueueItemDTO — jeden bod → DTO. Časy RFC 3339 UTC; voliteľné časy
// null, keď neexistujú.
func toReviewQueueItemDTO(item ReviewQueueItem) reviewQueueItemDTO {
	return reviewQueueItemDTO{
		ID:                       item.ID,
		InvestigationID:          item.InvestigationID,
		Kind:                     item.Kind,
		Statement:                item.Statement,
		VerifierObjection:        item.VerifierObjection,
		ContradictingEvidenceIDs: item.ContradictingEvidenceIDs,
		Survivors:                item.Survivors,
		Status:                   item.Status,
		Action:                   item.Action,
		Actor:                    item.Actor,
		Note:                     item.Note,
		CreatedAt:                rfc3339UTC(item.CreatedAt),
		ExpiresAt:                optTimeString(item.ExpiresAt),
		ResolvedAt:               optTimeString(item.ResolvedAt),
	}
}

// optTimeString — *time.Time → *RFC3339 UTC reťazec; nil ostáva nil (JSON null).
func optTimeString(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := rfc3339UTC(*t)
	return &s
}

// writeReviewQueueError — mapovanie ReviewQueueError na HTTP (RFC 9457).
// Identita sedí v Kind (api-lokálny typ), nie v texte.
func writeReviewQueueError(w http.ResponseWriter, rerr *ReviewQueueError) {
	switch rerr.Kind {
	case ReviewQueueErrValidation:
		writeProblem(w, http.StatusBadRequest, "invalid review request", rerr.Detail,
			[]fieldError{{Field: "body", Hint: reviewQueueActionBodyHint}})
	case ReviewQueueErrNotFound:
		writeProblem(w, http.StatusNotFound, "review item not found",
			"no review queue item with that id", nil)
	case ReviewQueueErrAlreadyResolved:
		detail := "the review item was already decided (or expired); a decision is one-shot"
		hint := "re-run the investigation to create a new pending review item"
		if rerr.State != "" {
			// krok 1: 409 nesie AKTUÁLNY stav bodu (operátor vidí
			// čo s bodom medzitým urobil niekto iný).
			detail = fmt.Sprintf("the review item is already in state %q; a decision is one-shot", rerr.State)
			hint = "current state: " + rerr.State
		}
		writeProblem(w, http.StatusConflict, "review already resolved", detail,
			[]fieldError{{Field: "status", Hint: hint}})
	case ReviewQueueErrTwoStepRequired:
		writeProblem(w, http.StatusUnprocessableEntity, "two-step confirmation required", rerr.Detail,
			[]fieldError{{Field: "confirm_step", Hint: fmt.Sprintf("send confirm_step=%d to confirm an unproven finding", reviewDecideConfirmStepSecond)}})
	case ReviewQueueErrUndoWindow:
		writeProblem(w, http.StatusConflict, "undo not allowed", rerr.Detail,
			[]fieldError{{Field: "undo", Hint: "undo is allowed only for the deciding actor within 5 s of the decision"}})
	case ReviewQueueErrClaimed:
		writeProblem(w, http.StatusConflict, "review already claimed",
			fmt.Sprintf("the review item is claimed by %q", rerr.Actor),
			[]fieldError{{Field: "actor", Hint: "claimed by " + rerr.Actor}})
	case ReviewQueueErrWrongKind:
		writeProblem(w, http.StatusConflict, "review kind mismatch", rerr.Detail,
			[]fieldError{{Field: "kind", Hint: rerr.Detail}})
	case ReviewQueueErrConflict:
		writeProblem(w, http.StatusConflict, "review action blocked", rerr.Detail,
			[]fieldError{{Field: "action", Hint: rerr.Detail}})
	case ReviewQueueErrInternal:
		writeInternalError(w, reviewQueueInternalContext)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-10 M1a: seam rozšírený o konsolidované rozhodnutie — ReviewDecideRequest (ID/action/confirm_step/note/actor), ReviewDecideDomainAction (jediná pravda mapovania krátke meno → review_queue.action, exportované pre cmd adaptér), nové kindy ReviewQueueErrTwoStepRequired/UndoWindow/Claimed + AlreadyResolvedState(state) a ReviewQueueError.State/Actor (409 nesie aktuálny stav bodu a držiteľa claimu))

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// (UI-12: seam Inbox — ReviewQueueInboxRequest/Item/Page + ReviewQueueCounts
// (D3 pravé počty pending per druh / celkom / rozhodnuté) a metóda Inbox na
// ReviewQueueControl; riadok nesie band z investigation.priority, stav, verdikt
// a modely investigácie pre focus kartu; filtre status/kind inbox nemá — je to
// fronta pending bodov)
