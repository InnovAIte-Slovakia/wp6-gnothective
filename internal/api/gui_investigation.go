// gui_investigation.go — requirement S2/5 GUI detail investigácie (GitLab #50, D4).
//
// D4 (U2): detail investigácie skladá Server-metóda, ktorá má prístup k čítaciemu
// seamu s.investigations (InvestigationReadProvider), na rozdiel od requirement kostry
// viewRenderer.handleInvestigationDetail (gui_views.go:200). Zloží dáta do
// guiInvestigationData payloadu a odovzdá ho viewRenderer.render (gui_views.go) —
// rovnaký vzor ako gui_data.go handleGUIProblemDetail, expo komentáre v slovenčine.
//
// Úprimná absencia (D3, tá istá zásada ako gui_data.go): chýbajúci/chybujúci seam
// ⇒ sekcia „—", NIKDY nie 500 za dáta. Jadro (GetInvestigation) je jediný dôvod
// na 404/500; GetReport je volaný AŽ keď je investigácia terminálna (inak report
// neexistuje) a jeho zlyhanie report degraduje na „—", nie celú stránku.
//
// Žiadna business logika v šablóne: Server derivuje state label, terminal flag a
// verdict reťazec (guiVerdictDisplay), šablóna ich len zobrazuje (D4, žiadne hx-*).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

// guiInvestigationView — kanonické meno „investigation" view (gui_views.go render
// + guiViewMinRole kľúč, requirement #50). Jeden literál pre celý súbor (sonar go:S1192
// "investigation" ×4 v kóde: guiGuard lookup + renderStatus cieľ v oboch handleroch).
const guiInvestigationView = "investigation"

// guiInvestigationDone — GUI-only „je dokončená" predicate (DEC-1
// nález 3, §5.4). Pravda pre terminál (reported|failed|canceled) ALEBO
// closed: closed je housekeeping až po reported (state.go:68-70, dosiahnuteľný
// len z reported), takže done ⊇ terminal bez inventovania nového core-stavu.
// Použité IBA v tejto GUI vrstve: (a) verdict sekcia sa renderuje pre done (nie
// len terminal), aby closed happy-path investigácia ukazovala verdikt namiesto
// „Pending"; (b) feedback handler púšťa done, running (new/queued/investigating/
// verifying/stalled) vracia 409 „still running". stateTerminal (stream_mapper.go:93),
// core Terminal() (state.go:96) a guiTerminalInvestigationStates (gui_data.go:885,
// recently-finished query) zostávajú nezmenené — GUI-path-only semantika.
func guiInvestigationDone(state string) bool {
	return stateTerminal[state] || state == "closed"
}

// guiInvestigationStep — jeden uzol phase stepperu (§5.4). Name = ľudský
// názov fázy, Phase = kanonická fáza reťazca (PhaseIngest…, použité ako data-phase
// a na cielenie SSE swapu), State = pending/active/done (CSS trieda step--<State>).
type guiInvestigationStep struct {
	Name  string
	Phase string
	State string
}

// guiInvestigationStepper — zostaví 5 uzlov reťazca (Ingest→Triage→Agent→Verifier→
// Report) s vyznačeným postupom voči aktuálnej fáze (statePhaseOf). Pravidlo: krok
// pred aktuálnou fázou = done (✓), krok na aktuálnej fáze = active (● live), krok
// po nej = pending (○). Aktuálna fáza mimo reťazca (stalled/failed/canceled,
// statePhaseOf vracia vlastný názov stavu) nemá pozíciu (curIdx=-1) → všetky kroky
// pending (úprimné: z takéhoto stavu nederivujeme, ktorý krok reťazca bol dosiahnutý).
// Čisto z InvestigationRow.State — žiadny seam ani core (GUI-path-only, rovnaká zásada
// ako guiInvestigationDone).
func guiInvestigationStepper(state string) []guiInvestigationStep {
	chain := []struct{ phase, name string }{
		{PhaseIngest, "Ingest"},
		{PhaseTriage, "Triage"},
		{PhaseAgent, "Agent"},
		{PhaseVerifier, "Verifier"},
		{PhaseReport, "Report"},
	}
	curIdx := -1
	for i, c := range chain {
		if c.phase == statePhaseOf(state) {
			curIdx = i
			break
		}
	}
	steps := make([]guiInvestigationStep, len(chain))
	for i, c := range chain {
		st := "pending"
		switch {
		case curIdx > i:
			st = "done"
		case curIdx == i:
			st = "active"
		}
		steps[i] = guiInvestigationStep{Name: c.name, Phase: c.phase, State: st}
	}
	return steps
}

// guiInvestigationData — payload pre GET /investigations/{id} (D4). Investigation
// je jadro detailu (GetInvestigation; nil ⇒ 404), Report finálny verdikt
// (GetReport, iba terminál; nil ⇒ „—"), Hypotheses/Evidence sekundárne čítania
// (ListHypotheses/ListEvidence; degradujú sa na „—"). Zvyšné polia sú serverom
// derivované display helperY (žiadna logika v šablóne): StateLabel (fáza reťazca,
// statePhaseOf), Terminal (stav ∈ {reported,failed,canceled}, stateTerminal),
// VerdictText (zložený verdikt reportu, guiVerdictDisplay). Err nesie dôvod
// 404/500 keď sa jadro nedá zostaviť (zrkadlo guiProblemDetailData.Err).
type guiInvestigationData struct {
	Investigation *InvestigationRow
	Report        *ReportRow
	Hypotheses    []HypothesisRow
	Evidence      []EvidenceRow
	// Memory — investigation_memory (000044, review finding AK-7): modelom
	// zapísané fakty behu v poradí zápisu, každý s ≥1 evidence_id (vynútené
	// zápisom aj DB CHECK) a odvodeným FullBacked. Sekundárne čítanie: chyba
	// degraduje na prázdne (sekcia sa nevykreslí), nikdy 500. Zobrazuje sa aj
	// pred reportom — je to pracovný stav, nie verdikt.
	Memory []MemoryRow

	StateLabel  string
	Terminal    bool
	VerdictText string

	// Verdict block (D7, §5.4): VerdictLabel/VerdictState = zložený
	// verdict chip (RESOLVED/UNRESOLVED/FAILED + css state token) z root_cause_status
	// (guiVerdictResult), ConfidencePct = Confidence 0..1 → percentá 0..100.
	// UI-14: ConfidencePct sa už NERENDERUJE (holé % bez kontextu bolo
	// nálezom C; banner nesie coverage + certainty komponenty) — pole ostáva pre
	// kompatibilitu payloadu a testy helpera, šablóna ho nepoužíva.
	VerdictLabel  string
	VerdictState  string
	ConfidencePct int

	// VerdictReason — štruktúrovaný dôvod verdiktu (S3): verdict_reason
	// z report.json (ReportRow.Document jsonb verbatim, producerom "; "-joined
	// segmenty). Starý report bez poľa, chýbajúci/neplatný document ⇒ "" (šablóna
	// degraduje na „—" cez guiDash, nikdy chyba stránky). Plain string —
	// html/template ho auto-escapuje v text kontexte (LLM free-form text,
	// XSS seam flagnutý S2; NIE template.HTML).
	VerdictReason string

	// LayersConflict — requirement: rozpor vrstiev (verifier approved
	// citation gate odmietol ≥1 claim) z report.json Document (jsonb verbatim
	// cez guiLayersConflict). Starý report bez kľúča aj neplatný document ⇒
	// false; šablóna podľa toho renderuje warn-para (AK-1,
	// investigation_detail.html).
	LayersConflict bool

	// DataLimited/DataLimitedSources — requirement (AK-3): verdikt
	// „UNRESOLVED kvôli chýbajúcim zdrojom" — report.json data_limited +
	// mená zdrojov (data_limited_sources[].name) z ReportRow.Document (jsonb
	// verbatim cez guiDataLimited/guiDataLimitedSources). Document je jediný
	// zdroj pre flag AJ mená (legacy tvar sources bez flagu — v1.0 cite-only
	// dokument, ktorý v1.1 generátor už negeneruje — badge NEzapne: flag
	// riadi; sources sa nikdy neinferujú na flag).
	// Starý report bez polí aj neplatný document ⇒ false / prázdne; šablóna
	// podľa toho renderuje data-limited badge (investigation_detail.html).
	DataLimited        bool
	DataLimitedSources []string

	// ReportHTML — report markdown vykastrovaný server-side cez goldmark v
	// predvolenom (bezpečnom) profile na template.HTML (guiRenderReportMarkdown);
	// html/template ho už ďalej neescapuje. Prázdne ⇒ v šablóne placeholder
	// (report markdown prázdny alebo terminál bez reportu).
	ReportHTML template.HTML

	// Stepper — 5-fázový reťazec (§5.4: Ingest→Triage→Agent→Verifier→
	// Report) ako podklad pre phase stepper v šablóne (nahradzuje raw JSON chip,
	// A6). Každý krok nesie ľudský názov, kanonickú fázu (data-phase) a stav
	// pending/active/done odvodený server-side z aktuálnej fázy (statePhaseOf,
	// guiInvestigationStepper) — žiadna logika v šablóne (D4).
	Stepper []guiInvestigationStep

	// Live — či má detail zobrazovať živý SSE progress pane (requirement S3, UC-04).
	// Pravda IBA keď je nasadený stream seam (s.stream != nil, inak by route
	// /investigations/{id}/stream neexistovala → 404) A investigácia je
	// ne-terminálna (terminál = už niet čo streamovať, report je hotový).
	// Šablóna podľa toho zapne/vypne hx-ext sse-connect; nil seam ⇒ úprimné
	// Live=false (rovnaká zásada ako „—" sekcie).
	Live bool

	// Verdict banner (UI-14, vlna F4 — nález C z prototypu QA).
	// BannerVerdict = kanonický root_cause_status pre label „Prečo <VERDICT>
	// (1 veta):", BannerCause = causačná veta (prvý claim report.json alebo
	// úprimná veta z root_cause_status), BannerCertaintyText = certainty
	// komponenty okrem coverage (survivors · eliminácie s protidôkazom ·
	// citácie overené), BannerCoverage = coverage pct s vlastným testid,
	// BannerVerifier = verifier verdict reportu. Všetko derivované server-side
	// (gui_inv_banner.go), šablóna len zobrazuje — žiadna logika v HTML (D4).
	BannerVerdict       string
	BannerCause         string
	BannerCertaintyText string
	BannerCoverage      string
	BannerVerifier      string

	// HypCards — hypotézy ako render karty (survivor △ / eliminated ✓ +
	// protidôkaz + počet citácií). NEGATUJÚ gating na ReportHTML: hypotézy sú
	// samostatné riadky E-06 a protidôkaz musí byť viditeľný aj pri reporte.
	HypCards []guiHypCard

	// Beh — pravý stĺpec „Beh" (model/verifier/tokeny/volania-budget/trvanie/
	// coverage); renderuje sa aj pre bežiacu investigáciu (coverage „—").
	Beh guiBehPanel

	// ClaimCards / ReceiptRows — UI-15: claims report.json s chipmi
	// citácií (chip = tool + čas dôkazu, klik = excerpt TEJTO investigácie cez
	// UI-11) a receipt dôkazov zoradený podľa ts (čas · tool · 1-riadkový
	// excerpt). Derivované server-side v gui_inv_banner.go — šablóna len
	// zobrazuje, žiadna logika v HTML (D4).
	ClaimCards  []guiClaimCard
	ReceiptRows []guiReceiptRow

	// Budget/BudgetUsed/FallbackUsed — jsonb verbatim polia (InvestigationRow)
	// derivované na reťazec server-side (D4, žiadna konverzia v šablóne);
	// prázdne ⇒ „—" (guiDash).
	Budget       string
	BudgetUsed   string
	FallbackUsed string

	// Err — 404/500 dôvod keď sa jadro nedá zostaviť (zrkadlo guiProblemDetailData.Err).
	// ActionErr — chyba mutujúcej akcie (feedback, requirement S4): banner z
	// *FeedbackError (404/409/422/400/500 zrkadlo API handlerov). Dve samostatné
	// polia: iný zdroj + iný banner (S2, requirement, rovnaký dôvod ako guiProblemDetailData).
	Err       string
	ActionErr string
}

// handleGUIInvestigationDetail — GET /investigations/{id} (viewer+, D4).
// Server-metóda (má s.investigations seam, na rozdiel od pôvodnej viewRenderer
// kostry). Reťaz: guiGuard(viewer, guiViewMinRole[guiInvestigationView]) → pathCanonicalID
// (400 pri nekanonickom UUID, zrkadlo handleGUIProblemDetail) → GetInvestigation
// (nil-seam ⇒ 404, chyba ⇒ 500, neznámy ⇒ 404, zrkadlo guiProblemDetailPayload) →
// guiInvestigationDetailPayload → vr.render("investigation"). Min-rola viewer+.
func (s *Server) handleGUIInvestigationDetail(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole[guiInvestigationView])
	if !ok {
		return
	}
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return // 400 už zapísané (nekanonický UUID)
	}
	data.InvestigationID = id
	payload, status := s.guiInvestigationDetailPayload(r.Context(), id)
	data.Payload = payload
	vr.renderStatus(w, guiInvestigationView, status, data)
}

// guiInvestigationDetailPayload — jadro (GetInvestigation) + sekundárne čítania
// (hypotézy/dôkazy) + terminálny verdikt (GetReport). GetInvestigation chyba ⇒
// 500, neznámy ⇒ 404 (HTML stránka s Err, zrkadlo guiProblemDetailPayload). Nil
// seam ⇒ 404 (úprimná absencia schopnosti — route by sa inak ani neregistrovala,
// ale defensively, nie 500). Hypotézy/dôkazy sa pri chybe degradujú (úprimne
// parciálne, detail sa renderuje ďalej, lebo jadro už máme). Report sa číta IBA
// pre terminál (report produkuje až koncový stav) a jeho zlyhanie report degraduje
// na „—", nie stránku.
func (s *Server) guiInvestigationDetailPayload(ctx context.Context, id string) (guiInvestigationData, int) {
	d := guiInvestigationData{}
	if s.investigations == nil {
		d.Err = "investigation data unavailable"
		return d, http.StatusNotFound
	}
	row, found, err := s.investigations.GetInvestigation(ctx, id)
	if err != nil {
		d.Err = "investigation could not be read"
		return d, http.StatusInternalServerError
	}
	if !found {
		d.Err = "investigation not found"
		return d, http.StatusNotFound
	}
	d.Investigation = &row
	// Terminál pre verdict/display = GUI done predicate (DEC-1): closed ⊂ done,
	// takže closed happy-path investigácia ukáže verdikt (GetReport) namiesto
	// „Pending". stateTerminal zostáva nezmenený (GUI-path-only semantika).
	d.Terminal = guiInvestigationDone(row.State)
	d.StateLabel = statePhaseOf(row.State)
	// Stepper — 5-fázový reťazec s vyznačenou aktuálnou fázou (pending/active/
	// done), z ktorého šablóna vykreslí phase stepper namiesto raw JSON chipu
	// (A6, §5.4). SSE `phase` event prepíše celý stepper serverovým
	// re-renderom detailu (hx-select #invest-stepper), takže živý update nesie
	// už túto odvodenú štruktúru, nie surový JSON (raw chip odstránený).
	d.Stepper = guiInvestigationStepper(row.State)
	// Live pane: ukazujeme ho len keď beží investigácia (ne-terminál) a keď je
	// nasadený SSE stream seam — inak by /investigations/{id}/stream neexistoval
	// (404) a pane by nemal kam pripojiť. Nil seam ⇒ úprimné false.
	d.Live = s.stream != nil && !d.Terminal
	// jsonb verbatim budget polia → reťazec na zobrazenie (prázdne ⇒ „—").
	d.Budget = guiDash(string(row.Budget))
	d.BudgetUsed = guiDash(string(row.BudgetUsed))
	d.FallbackUsed = guiDash(string(row.FallbackUsed))
	// Sekundárne čítania: degradujú sa na prázdne (úprimná absencia), lebo nie sú
	// jadrom — jadro (Investigation) už máme, takže detail sa renderuje aj bez nich.
	if hyps, herr := s.investigations.ListHypotheses(ctx, id); herr == nil {
		d.Hypotheses = hyps
	}
	if evs, eerr := s.investigations.ListEvidence(ctx, id); eerr == nil {
		d.Evidence = evs
	}
	// Pamäť investigácie (review finding AK-7): sekundárne čítanie, rovnaká
	// úprimná degradácia ako hypotézy/dôkazy — chyba ⇒ prázdne pole ⇒ sekcia sa
	// nevykreslí, jadro detailu ide ďalej. Šablóna gátuje sekciu na
	// .Payload.Memory (empty ⇒ žiadny layout shift pre staré investigácie).
	if mem, merr := s.investigations.ListInvestigationMemory(ctx, id); merr == nil {
		d.Memory = mem
	}
	// Verdikt/report: iba terminál (report neexistuje kým investigácia beží).
	// Zlyhanie GetReport ⇒ Report ostáva nil ⇒ sekcia „—" (degradované, nie 500).
	// doc = minimálny mirror report.json pre banner (claims + coverage); bez
	// reportu ostáva nulový a banner sa nerenderuje (šablóna gátuje na .Report).
	doc := guiReportDoc{}
	if d.Terminal {
		doc = s.guiApplyReportPayload(ctx, &d, id)
	}
	// Banner + hypotézy + Beh panel (UI-14): derivácie z už
	// prečítaných dát (žiadne nové query). Hypotézy sa kreslia aj bez reportu
	// (E-06 je samostatný zdroj), Beh aj pre bežiacu investigáciu.
	guiInvestigationBanner(&d, doc, row)
	return d, http.StatusOK
}

// guiApplyReportPayload — terminálny report → display polia payloadu: GetReport
// (zlyhanie alebo neexistencia ⇒ Report ostáva nil, sekcia „—", nie 500) a jeho
// derivácie (verdikt chip/confidence, dôvod, layers, data_limited, report HTML).
// Vracia banner mirror report.json (claims + coverage) pre guiInvestigationBanner;
// bez reportu nulový mirror, takže banner sa nerenderuje. Vytiahnuté z
// guiInvestigationDetailPayload, ktorý inak prekročí funlen limit (CI).
func (s *Server) guiApplyReportPayload(ctx context.Context, d *guiInvestigationData, id string) guiReportDoc {
	doc := guiReportDoc{}
	rep, rok, rerr := s.investigations.GetReport(ctx, id)
	if rerr != nil || !rok {
		return doc
	}
	d.Report = &rep
	d.VerdictText = guiVerdictDisplay(rep)
	// Verdict chip + confidence bar (D7, §5.4): display klasifikácia
	// z root_cause_status (guiVerdictResult) a percentá z Confidence
	// (guiConfidencePct) — derivované server-side, šablóna len zobrazuje.
	vr := guiVerdictClassify(rep)
	d.VerdictLabel = vr.Label
	d.VerdictState = vr.State
	d.ConfidencePct = guiConfidencePct(rep.Confidence)
	// Verdict reason (S3): verdict_reason z report.json verbatim
	// (Document jsonb). Chýbajúce pole (starý report), {} aj neplatný JSON
	// ⇒ "" (šablóna fallback „—"), nie chyba — zrkadlo úprimnej degradácie.
	d.VerdictReason = guiVerdictReason(rep.Document)
	// Layers conflict (requirement): layers_conflict z report.json
	// verbatim (Document jsonb); starý report bez kľúča ⇒ false.
	d.LayersConflict = guiLayersConflict(rep.Document)
	// Data limited (requirement, AK-3): data_limited + mená
	// zdrojov z report.json verbatim (Document jsonb). Flag aj mená
	// z Document (document-first, jediný zdroj) — legacy dokument
	// (sources bez flagu, v1.0 tvar) badge nezapne (flag riadi);
	// chýbajúce pole/neplatné JSON ⇒ false / prázdne.
	d.DataLimited = guiDataLimited(rep.Document)
	d.DataLimitedSources = guiDataLimitedSources(rep.Document)
	// Report markdown → bezpečné HTML (goldmark default profile, DEC-2).
	d.ReportHTML = guiRenderReportMarkdown(rep.Markdown)
	// Banner mirror (UI-14): claims + data_coverage.ratio
	// z report.json — podklad pre causačnú vetu a certainty riadok.
	return guiParseReportDoc(rep.Document)
}

// ---- Item-bound excerpt dôkazu (UI-11) --------------------------
//
// Dôkaz sa vydá LEN vtedy, keď patrí investigácii danej položky (väzba
// `evidence.investigation_id`, migrácia 000006). Cudzí dôkaz = 404 a NIKDY sa
// nenahrádza iným excerptom (Blok K, nálezy D; „fallback na prvý dôkaz" je
// zakázaný vzor). Dve čítacie GET cesty (viewer+, D6; MIMO /api/v1 — F16),
// jeden render:
//   GET /review-queue/{id}/evidence/{evidence_id}    → review_queue.investigation_id
//   GET /investigations/{id}/evidence/{evidence_id}  → investigation.id
//
// Odpoveď je fragment m7-evidence-pop (partials.html; hx-get cieľ karty review
// v UI-12), ktorý nesie identitu dôkazu (tool/ts/id) + data-investigation
// väzbu. Stavy: vlastný ⇒ 200 s excerptom; neznámy dôkaz (retention) ⇒ 200
// „dôkaz nedostupný"; cudzí dôkaz alebo neznáma položka ⇒ 404.

// EvidenceExcerptStatus — výsledok item-bound lookupu (zrkadlí store
// EvidenceExcerptBinding; api má vlastný typ, lebo nesmie importovať store).
type EvidenceExcerptStatus int

const (
	// EvidenceExcerptFound — dôkaz patrí investigácii položky; excerpt sa vydá.
	EvidenceExcerptFound EvidenceExcerptStatus = iota
	// EvidenceExcerptItemNotFound — review bod / investigácia neexistuje → 404.
	EvidenceExcerptItemNotFound
	// EvidenceExcerptForeign — dôkaz existuje, ale patrí INEJ investigácii →
	// 404 (nikdy sa nenahrádza iným excerptom).
	EvidenceExcerptForeign
	// EvidenceExcerptMissing — dôkaz vôbec neexistuje (retention) → 200
	// s prázdnym excerptom a textom „dôkaz nedostupný".
	EvidenceExcerptMissing
)

// EvidenceExcerpt — dôkaz pripravený na render: identita fragmentu (id, tool,
// ts) + normalizovaný bounded text zo seamu (SQL `[[:space:]]+` + trim 2000,
// K-11). Text je plain string — html/template ho auto-escapuje.
type EvidenceExcerpt struct {
	EvidenceID      string
	InvestigationID string
	Tool            string
	Ts              time.Time
	Text            string
}

// EvidenceExcerptProvider — čítací seam item-bound excerptu dôkazu (issue
// #296/UI-11). Dve metódy = dve cesty; väzbu vynucuje adaptér V SQL (store
// `WHERE id=$1 AND investigation_id=$2`), api ju len premieta na HTTP statusy.
type EvidenceExcerptProvider interface {
	ReviewItemEvidenceExcerpt(ctx context.Context, reviewQueueID, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error)
	InvestigationEvidenceExcerpt(ctx context.Context, investigationID, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error)
}

// WithEvidenceExcerptReader — nasadí seam; bez neho sa obe GET cesty
// NEREGISTRUJÚ (404, seam-kultúra server.go). Definícia je v server.go
// (kanonické miesto seam optionov); komentár tu drží čitateľnosť bloku.

// guiEvidencePopData — payload fragmentu m7-evidence-pop. Available/Empty/
// Unavailable sú server-side predpočítané stavy (šablóna nevynucuje logiku):
//   - Available: dôkaz patrí položke → excerpt + tool/ts/id;
//   - Empty: 200, dôkaz neexistuje (retention) → „dôkaz nedostupný";
//   - Unavailable: 404 (cudzí dôkaz / neznáma položka) → rovnaký text, žiadny
//     excerpt (nikdy iný excerpt — náhrada je zakázaná).
type guiEvidencePopData struct {
	EvidenceID      string
	InvestigationID string
	Tool            string
	Ts              string
	TsISO           string
	Excerpt         string
	Available       bool
	Empty           bool
	Unavailable     bool
	// StateTestID — stabilný data-testid stavovej vety (pytest kontrakt;
	// šablóna nesmie skladať atribút z viacerých podmienok).
	StateTestID string
}

// guiEvidencePopFound — vlastný dôkaz → fragment s excerptom.
func guiEvidencePopFound(ex EvidenceExcerpt) guiEvidencePopData {
	return guiEvidencePopData{
		EvidenceID: ex.EvidenceID, InvestigationID: ex.InvestigationID,
		Tool: ex.Tool, Ts: guiTime(ex.Ts), TsISO: guiEvidenceTSISO(ex.Ts),
		Excerpt: ex.Text, Available: true,
	}
}

// guiEvidencePopMissingEvidence — 200 bez excerptu (dôkaz už neexistuje).
func guiEvidencePopMissingEvidence(ex EvidenceExcerpt) guiEvidencePopData {
	return guiEvidencePopData{
		EvidenceID: ex.EvidenceID, InvestigationID: ex.InvestigationID,
		Empty: true, StateTestID: "m7-evidence-pop-empty",
	}
}

// guiEvidencePopUnavailable — 404 (cudzí dôkaz alebo neznáma položka).
func guiEvidencePopUnavailable(ex EvidenceExcerpt) guiEvidencePopData {
	return guiEvidencePopData{
		EvidenceID: ex.EvidenceID, InvestigationID: ex.InvestigationID,
		Unavailable: true, StateTestID: "m7-evidence-pop-foreign",
	}
}

// guiEvidenceTSISO — strojový čas dôkazu (RFC 3339) pre <time datetime>;
// prázdny čas → "" (atribút sa nevykreslí, žiadny falošný rok 1).
func guiEvidenceTSISO(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}

// handleGUIInvestigationEvidence — GET /investigations/{id}/evidence/{evidence_id}
// (viewer+). Reťaz: guiGuard(viewer) → pathCanonicalID (400 nekanonický UUID) →
// guiEvidenceIDParam (400) → seam → fragment. Nil seam ⇒ 404 fragment
// (defenzívne; route sa bez seamu neregistruje).
func (s *Server) handleGUIInvestigationEvidence(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	if _, ok := vr.guiGuard(w, r, LevelViewer); !ok {
		return
	}
	invID, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	s.guiServeEvidenceExcerpt(w, r, EvidenceExcerpt{InvestigationID: invID},
		func(ctx context.Context, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error) {
			return s.evidenceExcerpt.InvestigationEvidenceExcerpt(ctx, invID, evidenceID)
		})
}

// guiServeEvidenceExcerpt — spoločná kostra oboch ciest: {evidence_id} → seam
// → fragment so správnym statusom. Funkcia berie lookup ako parameter, takže
// review aj investigačná vetva zdieľajú JEDEN render a jednu maticu statusov.
func (s *Server) guiServeEvidenceExcerpt(w http.ResponseWriter, r *http.Request,
	base EvidenceExcerpt,
	lookup func(ctx context.Context, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error),
) {
	evID, ok := guiEvidenceIDParam(w, r)
	if !ok {
		return
	}
	base.EvidenceID = evID
	vr := s.guiViewRenderer
	if s.evidenceExcerpt == nil {
		// Route sa bez seamu neregistruje (routesGUI/routesGUIReviewQueue);
		// defensívne úprimná 404, nikdy pád na nil seam.
		vr.renderEvidencePop(w, http.StatusNotFound, guiEvidencePopUnavailable(base))
		return
	}
	ex, status, err := lookup(r.Context(), evID)
	if ex.EvidenceID == "" {
		ex.EvidenceID = evID
	}
	if ex.InvestigationID == "" {
		ex.InvestigationID = base.InvestigationID
	}
	s.guiRenderEvidenceExcerpt(w, ex, status, err)
}

// guiRenderEvidenceExcerpt — statusová matica oboch ciest (jediná pravda):
// Found ⇒ 200 excerpt; Missing ⇒ 200 „dôkaz nedostupný"; ItemNotFound/Foreign
// ⇒ 404 (žiadny excerpt); chyba čítania ⇒ 500 bez excerptu (úprimné zlyhanie,
// nikdy falošný excerpt).
func (s *Server) guiRenderEvidenceExcerpt(w http.ResponseWriter, ex EvidenceExcerpt,
	status EvidenceExcerptStatus, err error,
) {
	vr := s.guiViewRenderer
	switch {
	case err != nil:
		vr.renderEvidencePop(w, http.StatusInternalServerError, guiEvidencePopUnavailable(ex))
	case status == EvidenceExcerptFound:
		vr.renderEvidencePop(w, http.StatusOK, guiEvidencePopFound(ex))
	case status == EvidenceExcerptMissing:
		vr.renderEvidencePop(w, http.StatusOK, guiEvidencePopMissingEvidence(ex))
	default: // EvidenceExcerptItemNotFound, EvidenceExcerptForeign
		vr.renderEvidencePop(w, http.StatusNotFound, guiEvidencePopUnavailable(ex))
	}
}

// guiEvidenceIDParam — {evidence_id} v kanonickom UUID tvare (400 inak;
// zrkadlo pathCanonicalID pre druhý path parameter).
func guiEvidenceIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := strings.TrimSpace(chi.URLParam(r, "evidence_id"))
	if !isCanonicalUUIDText(raw) {
		writeValidationProblem(w, "evidence_id",
			fmt.Sprintf("%q is not a canonical lowercase UUID", raw),
			"canonical lowercase UUID, e.g. 019a5f47-1d2e-7a4c-9f60-3b1c0d9e2f77 (UUIDv7)")
		return "", false
	}
	return raw, true
}

// handleGUIInvestigationStream — GET /investigations/{id}/stream (requirement S3
// UC-04): živý SSE log pre GUI, CELÝ mimo /api/v1 (invarianta F16 — browser
// nevolá /api/v1). Na rozdiel od api/v1 handleStream (jednorazový lístok,
// 401 bez neho + 410 po single-use konzume) sa táto GUI route overuje SESSION
// identitou: EventSource nevie posielať Authorization hlavičky a single-use
// lístok by rozbil automatický reconnect (druhý pokus = 410), takže session
// cookie = UC-04 „viewer+ token" arm (U4). Reťaz je transportný, nie HTML:
//  1. guiGuard(viewer) — session identita, unauth ⇒ 302 /login, below ⇒ 403;
//  2. pathCanonicalID — nekanonický {id} ⇒ 400 PLAIN problem+json (nie HTML,
//     lebo toto je SSE transport, nie stránka);
//  3. GetInvestigation — nil seam ⇒ 500, neznámy ⇒ 404 (plain problem+json);
//  4. parseStreamAfter — Last-Event-ID/after_event ⇒ 400 pri neplatnom kurze;
//  5. s.runStream — commit text/event-stream + replay + live-tail (per-frame
//     flush, F16 + session identita, U4). Handler NEpoužíva lístok ani
//     handleStream (ticket steps sú /api/v1 kontrakt, nie runStream závislosť).
func (s *Server) handleGUIInvestigationStream(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	if _, ok := vr.guiGuard(w, r, guiViewMinRole[guiInvestigationView]); !ok {
		return // 302 /login (unauth) alebo 403 required_role (below) už zapísané
	}
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return // 400 plain problem+json už zapísané
	}
	// bez seamu by route nemala byť registrovaná (gate v routesGUI); defenzívne 500.
	if s.investigations == nil {
		writeInternalError(w, "gui stream investigation lookup (reader not wired)")
		return
	}
	if _, found, err := s.investigations.GetInvestigation(r.Context(), id); err != nil {
		writeInternalError(w, "gui stream investigation lookup")
		return
	} else if !found {
		writeProblem(w, http.StatusNotFound, "investigation not found",
			fmt.Sprintf("no investigation %q", id), nil)
		return
	}
	afterSeq, ok := s.parseStreamAfter(w, r)
	if !ok {
		return // 400 plain problem+json už zapísané
	}
	s.runStream(w, r, id, afterSeq)
}

// guiFeedbackNotClosedBanner — DEC-1 done-gate pre GUI feedback (nález
// 3): feedback sa pustí len pre done stavy (reported|failed|canceled|closed),
// running vracia 409. Zrkadlo API feedbackTerminalGate (feedback.go:241) ale s
// guiInvestigationDone namiesto stateTerminal (closed prijatý). Iba keď sa stav dá
// prečítať A nie je done ⇒ (status, msg, true) — handler vykreslí dual-mode banner;
// nil seam / NotFound / už done ⇒ (0, "", false) ⇒ priechod na existujúci seam.
func (s *Server) guiFeedbackNotClosedBanner(ctx context.Context, id string) (int, string, bool) {
	if s.investigations == nil {
		return 0, "", false
	}
	row, found, gerr := s.investigations.GetInvestigation(ctx, id)
	if gerr == nil && found && !guiInvestigationDone(row.State) {
		status, msg := guiFeedbackBanner(id, NewFeedbackNotClosed(row.State))
		return status, msg, true
	}
	return 0, "", false
}

// guiFeedbackRequest — zostaví FeedbackRequest pre s.feedback.Record z formulára
// (requirement S4, frozen-spec D2): evidence = nil, lebo browser formulár ich v v1
// nezbiera (úprimné, nefabrikované; feedback.go:54); Subject z identity requestu.
func guiFeedbackRequest(r *http.Request, id string, rating string) FeedbackRequest {
	return FeedbackRequest{
		InvestigationID:    id,
		Subject:            identityFromRequest(r),
		Rating:             rating,
		CorrectedRootCause: strings.TrimSpace(r.FormValue("corrected_root_cause")),
		Note:               strings.TrimSpace(r.FormValue("note")),
		Evidence:           nil,
	}
}

// handleGUIInvestigationFeedback — POST /investigations/{id}/feedback (requirement S4
// editor+, MIMO /api/v1 — F16). Server-metóda (má s.feedback seam).
// Reťaz je totožný s GUI akciami (gui_data.go handleGUIProblemAcknowledge):
// session→audit→guiActionGuard (editor+, unauth ⇒ 302 /login, below ⇒ 403
// required_role) → pathCanonicalID (400 pri nekanonickom UUID) → ParseForm
// (malformed ⇒ 400) → rating validácia (povinný enum {confirmed,incorrect|partial},
// inak 422, mirror feedback.go:159) → s.feedback.Record. Rozhodnutie o existencii +
// terminále NEROBÍ tento handler (na rozdiel od API handlera, feedback.go:167, ktorý
// overuje GetInvestigation+stateTerminal) — GUI reťaz (frozen-spec D2b) ho deleguje
// na seam: ten vráti NotFound ⇒ 404 alebo NotClosed ⇒ 409 (guiFeedbackBanner). Handler
// je úprimne tenký: rating → seam → mapovanie chyby. Record dostáva evidence = nil,
// lebo formulár ich v v1 nezbiera — úprimné, nefabrikujeme (feedback.go:54).
//
// Úspech → duálny režim (S7, §5.4): htmx request (HX-Request: true)
// vráti inline „Ďakujeme" fragment (200, renderFeedbackThankYouWithToast, bez redirectu,
// hx-swap do #feedback-form); ne-htmx fallback → 303 See Other späť na sanitizovaný
// referer (guiInvestigationReturnPath, open-redirect ochrana, #nosec G710).
// Zlyhanie → vykreslí pôvodnú detail stránku späť s ActionErr bannerom
// (guiRenderInvestigationActionFailure, zrkadlo guiRenderActionFailure pre
// problémové stránky). Cieľový stav je „feedback zaznamenaný" k existujúcej
// done investigácii (rovnaký dôvod ako api handler, feedback.go:140).
func (s *Server) handleGUIInvestigationFeedback(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return // 400 už zapísané (nekanonický UUID)
	}
	if err := r.ParseForm(); err != nil {
		// Malformed formulár = 400 (zrkadlo handleGUIProblemAcknowledge,
		// gui_data.go:470), detail stránka späť s bannerom.
		s.guiActionError(w, r, "form could not be parsed", func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, http.StatusBadRequest, "form could not be parsed")
		})
		return
	}
	// rating je povinný enum (openapi required + DB CHECK, feedback.go:116).
	// Chýbajúci aj neznámy = 422 (well-formed hodnota mimo domény, nie malformed).
	rating := strings.TrimSpace(r.FormValue("rating"))
	if !feedbackRatings[rating] {
		status, msg := guiFeedbackBanner(id, NewFeedbackValidation("rating", "enum: confirmed | incorrect | partial"))
		s.guiActionError(w, r, msg, func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, status, msg)
		})
		return
	}
	if s.feedback == nil {
		// Seam nenasadený: route by sa ani neregistrovala (routesGUI gating),
		// ale defensively — úprimná absencia schopnosti, nie 500.
		s.guiActionError(w, r, "feedback unavailable", func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, http.StatusInternalServerError, "feedback unavailable")
		})
		return
	}
	// Done-gate (DEC-1, nález 3): feedback len pre done stavy, inak 409
	// (running); detail v guiFeedbackNotClosedBanner, tu už len dual-mode banner.
	if status, msg, blocked := s.guiFeedbackNotClosedBanner(r.Context(), id); blocked {
		s.guiActionError(w, r, msg, func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, status, msg)
		})
		return
	}
	ferr := s.feedback.Record(r.Context(), guiFeedbackRequest(r, id, rating))
	if ferr != nil {
		status, msg := guiFeedbackBanner(id, ferr)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, status, msg)
		})
		return
	}
	// Úspech: duálny režim (S7, §5.4). htmx request (štandardná hlavička
	// HX-Request: true) → inline „Ďakujeme" fragment (200, bez redirectu, hx-swap
	// do lokálneho targetu #feedback-form). Ne-htmx fallback (bežný formulár bez
	// hx-*) → 303 späť na sanitizovaný referer — zachovaná kompatibilita a safety
	// pre flow continuity (rovnaký dôvod ako doterajší 303).
	if guiIsHTMXRequest(r) {
		// htmx úspech (P3 S3): zachovaný inline „Ďakujeme" fragment
		// (#feedback-form outerHTML) ROZŠÍRENÝ o OOB toast do #toast-stack
		// (hx-swap-oob="beforeend:#toast-stack"). Toast = toasts.html block
		// "toastItem" (Type=success). Ne-htmx → 303 (nezmenené).
		s.guiViewRenderer.renderFeedbackThankYouWithToast(w, guiToast{Type: "success", Message: "Feedback recorded — thank you."})
		return
	}
	http.Redirect(w, r, guiInvestigationReturnPath(r, id), http.StatusSeeOther) // #nosec G710 -- guiInvestigationReturnPath→guiSanitizeReferer garantuje same-origin vždy (výsledok vždy začína "/", len Path+RawQuery; cudzí host/ne-http schéma ⇒ cesta k investigácii "/investigations/{id}", gui_data.go); taint false positive — analyzer nemodeluje interprocedurálny sanitizér (kultúra 97826f1)
}

// guiIsHTMXRequest — true ak požiadavka prišla z htmx klienta (štandardná
// hlavička htmx „HX-Request: true", https://htmx.org/reference/#request_headers).
// Rozlišuje inline fragment (htmx, S7) od 303 redirectu (bežný browser formulár)
// v handleGUIInvestigationFeedback. Čisto transportná detekcia, žiadna doména.
func guiIsHTMXRequest(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("HX-Request")) == "true"
}

// guiRenderInvestigationActionFailure — zlyhanie GUI feedback akcie: vykreslí
// pôvodnú detail stránku investigácie späť s chybovým bannerom (ActionErr) a
// zrkadleným HTTP statusom (zrkadlo guiRenderActionFailure, gui_data.go:521, ale
// pre „investigation" view namiesto „problem_detail"). Payload sa pre detail znovu
// zostaví (guiInvestigationDetailPayload) aby stránka ukazovala investigáciu aj
// banner; status nastaví renderStatus. Feedback je vždy na detail stránke (nie na
// list), takže neexistuje list-varianta — vždy re-render detailu.
func (s *Server) guiRenderInvestigationActionFailure(w http.ResponseWriter, r *http.Request, data guiViewData, id string, status int, msg string) {
	payload, _ := s.guiInvestigationDetailPayload(r.Context(), id)
	payload.ActionErr = msg
	data.Payload = payload
	s.guiViewRenderer.renderStatus(w, guiInvestigationView, status, data)
}

// guiEventRefreshInvestigation — htmx event pre samoobnovu akčného bloku detailu
// Po úspešnom canceli sa #inv-actions znovu načíta TOU ISTOU GET
// route /investigations/{id} s hx-select="#inv-actions" (rovnaký mechanizmus,
// akým sse:phase re-renderuje #invest-stepper — žiadna nová route, žiadny
// duplicitný render kód). Konštanta žije tu (nie v gui_views.go) zámerne:
// #311 scope drží zmeny v gui_investigation.go.
const guiEventRefreshInvestigation = "refreshInvestigation"

// guiCancelBanner — seam CancelError → (HTTP status, úprimná EN veta) pre GUI
// Statusy zrkadlia writeCancelError (actions.go:276-296): 404
// investigácia neexistuje, 409 už iný terminál, 500 chyba perzistencie. Text je
// EN — nové stringy #311 idú rovno EN (koordinácia s #312, žiadny SK medzikrok).
func guiCancelBanner(cerr *CancelError) (int, string) {
	switch cerr.Kind {
	case CancelErrNotFound:
		return http.StatusNotFound, "Investigation not found"
	case CancelErrTerminal:
		return http.StatusConflict, "Investigation already finished"
	}
	return http.StatusInternalServerError, "Investigation could not be canceled"
}

// handleGUIInvestigationCancel — POST /investigations/{id}/cancel (editor+,
// MIMO /api/v1 — F16). Reťaz ako ostatné GUI akcie
// session→guiProtectAction→guiActionGuard → pathCanonicalID (400) → seam
// s.investigationActions.CancelInvestigation. ŽIADNA doménová logika tu:
// stavový stroj, idempotencia (už canceled) aj terminál/404 sémantika patria
// seamu (manager.Cancel, core); handler len mapuje výsledok na HTTP presne ako
// writeCancelError (actions.go:254-275) — žiadna druhá pravda.
//
// Úspech → duálny režim (mirror handleGUIProblemInvestigate): htmx (HX-Request)
// = 200 toast "Investigation canceled" + guiHXTrigger(refreshInvestigation),
// ktorý prekreslí #inv-actions na disabled stav; ne-htmx = 303 See Other späť na
// detail (sanitizovaný referer), kde je nový stav vidieť priamo v hlavičke.
func (s *Server) handleGUIInvestigationCancel(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return // 400 už zapísané (nekanonický UUID)
	}
	if s.investigationActions == nil {
		// Seam nenasadený: route by sa ani neregistrovala (server.go gating),
		// ale defensively — úprimná absencia schopnosti, nie tichý úspech.
		s.guiActionError(w, r, "investigation unavailable", func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, http.StatusInternalServerError, "investigation unavailable")
		})
		return
	}
	if _, cerr := s.investigationActions.CancelInvestigation(r.Context(), id); cerr != nil {
		status, msg := guiCancelBanner(cerr)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderInvestigationActionFailure(w, r, data, id, status, msg)
		})
		return
	}
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshInvestigation)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Investigation canceled"})
		return
	}
	http.Redirect(w, r, guiInvestigationReturnPath(r, id), http.StatusSeeOther) // #nosec G710 -- guiInvestigationReturnPath→guiSanitizeReferer garantuje same-origin vždy (relatívna cesta alebo fallback "/investigations/{id}"); taint false positive — analyzer nemodeluje interprocedurálny sanitizér
}

// guiVerdictDisplay — verdikt investigácie pre GUI (D4, §2.6 viditeľné
// značenie nedôveryhodného verdiktu). Zloží root_cause_status + verifier_verdict
// do jedného reťazca; degradované kvórum (QuorumDegraded) označí príponou
// „ (provisional — degraded verification)" — úprimné značenie, nie tiché „OK".
// Prázdny root_cause_status ⇒ „—"; prázdny verifier_verdict sa vypustí ("" =
// verifier skipped, agentloop/quorum.go:73-82).
func guiVerdictDisplay(rep ReportRow) string {
	status := guiDash(rep.RootCauseStatus)
	if strings.TrimSpace(rep.VerifierVerdict) == "" {
		return status // verifier skipped ("" = preskočený)
	}
	out := status + " · verifier " + guiDash(rep.VerifierVerdict)
	if rep.QuorumDegraded {
		out += " (provisional — degraded verification)"
	}
	return out
}

// guiVerdictCauseText — text pod "Root cause" (P4, §5.4): veľký verdict
// chip už zobrazuje status (VerdictLabel), takže dd ukáže iba cause-detail bez
// úvodného "<STATUSWORD> · " prefixu, ktorý by inak duplikoval chip. `state` =
// chip label z guiVerdictClassify; ak text ním nezačína doslovne (PROVEN/
// ELIMINATED_ALL sa klasifikujú ako RESOLVED), odreže sa prvý token pred " · ".
// Zvyšok ponechaný case-preserving; bez " · " (verifier skipped) sa text nemení.
func guiVerdictCauseText(state string, text string) string {
	text = strings.TrimSpace(text)
	prefix := state + " · "
	if strings.HasPrefix(text, prefix) {
		return text[len(prefix):]
	}
	if i := strings.Index(text, " · "); i >= 0 {
		return strings.TrimSpace(text[i+len(" · "):])
	}
	return text
}

// guiVerdictReason — verdict_reason z report.json (S3): ReportRow.Document
// je jsonb verbatim a jeho štruktúru vlastní producer (readapi.go:627 — api ju
// nepretláča), takže sa odtiaľ číta IBA jedno kľúčové pole. Prázdny/chýbajúci
// document, starý report bez poľa aj neplatné JSON ⇒ "" (degradácia na „—"
// v šablóne cez guiDash, nikdy 500 za pozadie detailu). Návratová hodnota je
// plain string — html/template ju auto-escapuje v text kontexte (LLM free-form
// text, XSS seam flagnutý S2; zámerne NIE template.HTML).
func guiVerdictReason(doc json.RawMessage) string {
	if len(bytes.TrimSpace(doc)) == 0 {
		return "" // nil/empty RawMessage by json.Unmarshal chyboval — úprimné ""
	}
	var p struct {
		VerdictReason string `json:"verdict_reason"`
	}
	if err := json.Unmarshal(doc, &p); err != nil {
		return "" // neplatný/cudzí JSON ⇒ degradácia, nie chyba
	}
	return p.VerdictReason
}

// guiLayersConflict — layers_conflict z report.json (requirement): zrkadlo
// guiVerdictReason — číta IBA jedno kľúčové pole z ReportRow.Document (jsonb
// verbatim; readapi ju nepretláča). Prázdny/chýbajúci document, starý report
// bez poľa, neplatné JSON aj ne-bool hodnota ⇒ false (úprimná degradácia —
// nikdy 500 za pozadie detailu; false = pôvodné správanie bez warn-para).
func guiLayersConflict(doc json.RawMessage) bool {
	if len(bytes.TrimSpace(doc)) == 0 {
		return false // nil/empty RawMessage by json.Unmarshal chyboval — úprimné false
	}
	var p struct {
		LayersConflict bool `json:"layers_conflict"`
	}
	if err := json.Unmarshal(doc, &p); err != nil {
		return false // neplatný/cudzí JSON ⇒ degradácia, nie chyba
	}
	return p.LayersConflict
}

// guiDataLimited — data_limited z report.json (requirement, AK-3): zrkadlo
// guiLayersConflict — číta IBA jedno kľúčové pole z ReportRow.Document (jsonb
// verbatim; readapi ju nepretláča). Prázdny/chýbajúci document, starý report
// bez poľa, neplatné JSON aj ne-bool hodnota ⇒ false (úprimná degradácia —
// nikdy 500 za pozadie detailu; false = pôvodné správanie bez badge). Cite-only
// lock (C2): prítomnosť sources flag NIKDY neinferuje — flag je jediný spínač.
func guiDataLimited(doc json.RawMessage) bool {
	if len(bytes.TrimSpace(doc)) == 0 {
		return false // nil/empty RawMessage by json.Unmarshal chyboval — úprimné false
	}
	var p struct {
		DataLimited bool `json:"data_limited"`
	}
	if err := json.Unmarshal(doc, &p); err != nil {
		return false // neplatný/cudzí JSON ⇒ degradácia, nie chyba
	}
	return p.DataLimited
}

// guiDataLimitedSources — mená nedostupných zdrojov z report.json (issue
// requirement, AK-3): zrkadlo guiDataLimited — číta IBA jedno kľúčové pole
// z ReportRow.Document. Producer zapisuje data_limited_sources ako pole
// objektov {name, provenance}; GUI zobrazuje mená (provenance je diagnostika,
// nie UI). Prázdny/chýbajúci document, starý report bez poľa, neplatné JSON,
// ne-array hodnota aj položka bez mena ⇒ prázdne (úprimná degradácia, nikdy
// 500). Vrátené mená sa NIKDY nepoužívajú na odvodenie flagu — legacy
// dokument (sources bez flagu, v1.0 cite-only tvar; v1.1 generátor ho už
// negeneruje) vráti mená, ale guiDataLimited ostáva false.
func guiDataLimitedSources(doc json.RawMessage) []string {
	if len(bytes.TrimSpace(doc)) == 0 {
		return nil // nil/empty RawMessage by json.Unmarshal chyboval — úprimné prázdno
	}
	var p struct {
		Sources []struct {
			Name string `json:"name"`
		} `json:"data_limited_sources"`
	}
	if err := json.Unmarshal(doc, &p); err != nil {
		return nil // neplatný/cudzí JSON ⇒ degradácia, nie chyba
	}
	var names []string
	for _, s := range p.Sources {
		if name := strings.TrimSpace(s.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// guiVerdictResult — display klasifikácia verdiktu (D7, §5.4): root_cause_status
// → RESOLVED(green)/UNRESOLVED(amber)/NEEDS DEEPER ANALYSIS(neutral)/FAILED(red) chip + css
// state token. PROVEN a ELIMINATED_ALL = vyriešené (zelené), UNRESOLVED = nevyriešené (amber),
// UNPROVEN = „cenný nález" (review finding Q8 C10, #208 S-R2): ≥2 survivors s podloženými
// citáciami — gnothective nevie rozhodnúť, ktorá platí, takže chip je ZÁMERNE neutrálny:
// zelená by tvrdila nález, ktorý nemáme, červená by tvrdila vyvrátenie, ktoré nemáme.
// všetko ostatné (prázdne aj testovacie „confirmed"/"probable") = zlyhané overenie
// (červené) — neznámy status nezelenáme (úprimné). Kanonické hodnoty root_cause_status
// sú PROVEN/ELIMINATED_ALL/UNRESOLVED/UNPROVEN a od migrácie 000035 ich drží aj DB CHECK
// (report_root_cause_status_check); neznáma hodnota preto nemá ako vzniknúť v produkcii,
// default vetva ostáva pre staré/hand-made riadky.
type guiVerdictResult struct {
	Label string // RESOLVED / UNRESOLVED / NEEDS DEEPER ANALYSIS / FAILED
	State string // css state token pre chip: resolved / unresolved / unproven / failed
}

func guiVerdictClassify(rep ReportRow) guiVerdictResult {
	switch strings.ToUpper(strings.TrimSpace(rep.RootCauseStatus)) {
	case "PROVEN", "ELIMINATED_ALL":
		return guiVerdictResult{Label: "RESOLVED", State: "resolved"}
	case "UNRESOLVED":
		return guiVerdictResult{Label: "UNRESOLVED", State: "unresolved"}
	case "UNPROVEN":
		// Q8 (C10): survivor-ambiguity nie je úspech ani zlyhanie —
		// vlastný label + vlastný css token (neutrálny akcent), aby operátor
		// videl „treba hlbší prieskum" bez toho, aby ho UI tlačilo do PROVEN
		// alebo FAILED narrative. Routing na review queue je vec #208.
		return guiVerdictResult{Label: "NEEDS DEEPER ANALYSIS", State: "unproven"}
	case "POTENTIAL_CANDIDATE":
		// review finding: rozpoznaný kandidát s nevyvráteným rivalom.
		// Neutral accent (UNPROVEN precedent) — nie resolved, nie failed;
		// operátor musí vidieť, že chýba protidôkaz proti rivalovi.
		return guiVerdictResult{Label: "POTENTIAL CANDIDATE", State: "potential-candidate"}
	default:
		return guiVerdictResult{Label: "FAILED", State: "failed"}
	}
}

// guiConfidencePct — Confidence *float64 (0..1) → celé percentá 0..100 pre šírku
// baru (§5.4 confidence bar); nil ⇒ 0, mimo rozsahu orezané na 0..100.
func guiConfidencePct(conf *float64) int {
	if conf == nil {
		return 0
	}
	p := int(*conf*100 + 0.5)
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// guiRenderReportMarkdown — report markdown → bezpečné HTML pre GUI (D7, DEC-2 v2,
// §5.4). Konvertuje server-side cez goldmark s GFM rozšírením v bezpečnom
// profile — BEZ WithUnsafe(), takže raw HTML v markdown zostáva escapovaná
// (<script>alert(1)</script> → komentár „raw HTML omitted", nie živý DOM tag) a
// výsledok je template.HTML (html/template ho už ďalej neescapuje).
//
// Nebezpečné URL schémy: goldmark v tomto profile renderuje odkazy <a href="…">
// a nebezpečné schémy (napr. javascript:) pasívne neutralizuje na prázdny href
// (overené empiricky v gui_report_markdown_test.go) — žiadny javascript: href
// footgun, žiadny extra sanitizer dep (DEC-2:Unsafe nie je potrebné).
//
// GFM rozšírenie (DEC-2 v2): okrem hlavičiek/odsekov/odkazov renderuje aj GFM
// tabuľky (<table>), strikethrough, tasklist a linkify — všetky cez bezpečné
// default renderovacie pravidlá goldmarku (BEZ WithUnsafe), takže tabuľková
// syntax sa zobrazí ako <table>, nie ako obyčajný text. Rozšírenie nemení
// sanitizačné správanie: raw HTML aj nebezpečné URL schémy zostávajú neutralizované
// (overené v gui_report_markdown_test.go; §5.4 požaduje v reporte tabuľky).
func guiRenderReportMarkdown(md string) template.HTML {
	if strings.TrimSpace(md) == "" {
		return ""
	}
	var buf bytes.Buffer
	// GFM (DEC-2 v2): tabuľky + linkify + strikethrough + tasklist; bezpečný
	// default render zostáva (BEZ WithUnsafe).
	markdown := goldmark.New(goldmark.WithExtensions(extension.GFM))
	if err := markdown.Convert([]byte(md), &buf); err != nil {
		// Zlyhanie konverzie (neočakávané): úprimne escapovaný plain text namiesto
		// 500 za report (degradácia, nie chyba stránky).
		return template.HTML(html.EscapeString(md))
	}
	return template.HTML(buf.String())
}

// guiInvestigationVerdict — verdikt investigácie pre zoznam/históriu (D5
// §5.3). Bežiaca investigácia (nie done) ⇒ "Pending" (ešte nemá terminálny
// verdikt); done investigácia (guiInvestigationDone: reported|failed|canceled|
// closed) ⇒ zložený verdikt z root_cause_status + verifier_verdict (guiVerdictDisplay,
// tá istá mapa ako detail). Derivované čisto z InvestigationRow — zoznam report
// neloaduje (ReportRow tu ešte nemusí byť prečítaný). Rovnaká done-semantika ako
// S1 detail (guiInvestigationDone), len v listovom kontexte.
func guiInvestigationVerdict(inv InvestigationRow) string {
	if !guiInvestigationDone(inv.State) {
		return "Pending"
	}
	return guiVerdictDisplay(ReportRow{RootCauseStatus: inv.RootCauseStatus, VerifierVerdict: inv.VerifierVerdict})
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #50 S3/5: GUI SSE live stream — handleGUIInvestigationStream Server-metóda (GET /investigations/{id}/stream mimo /api/v1, F16; session identita namiesto jednorazového lístka U4, guiGuard viewer+ → pathCanonicalID 400 → GetInvestigation 404 → parseStreamAfter → s.runStream), guiInvestigationData.Live pole (s.stream != nil && !terminal) pre SSE pane gate v šablóne)
//
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #50 S4/5: GUI feedback form — Server-metóda handleGUIInvestigationFeedback (POST /investigations/{id}/feedback mimo /api/v1, editor+; reťaz session→guiProtectAction→guiActionGuard→pathCanonicalID 400→ParseForm malformed→400→rating enum validácia (confirmed|incorrect|partial) invalid→422→s.feedback.Record(evidence=nil, v1 formulár evidence nezbiera, úprimné)→303 sanitizovaný referer /guiRenderInvestigationActionFailure re-render "investigation" view s ActionErr bannerom); guiRenderInvestigationActionFailure helper; guiInvestigationData.ActionErr pole)
// Modified by AI Kilo, used model litellm/ornith-1.5 (#125 nález 3 S1/8 (DEC-1): GUI-only done predicate guiInvestigationDone(state)=stateTerminal[state]||closed; verdict gate d.Terminal=guiInvestigationDone (closed už nie "Pending", GetReport sa volá pre closed); handleGUIInvestigationFeedback done-gate — running→409 "still running" (guiInvestigationDone, zrkadlo feedback.go:241), done (reported|failed|canceled|closed) prijatý; stateTerminal/core Terminal/guiTerminalInvestigationStates nezmenené — GUI-path-only)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D7/S6 (MR-2 stacked, branch feat/128-gui-p2-screens): verdict block + report markdown render — guiInvestigationData.VerdictLabel/VerdictState/ConfidencePct/ReportHTML polia; guiVerdictClassify (root_cause_status → RESOLVED/UNRESOLVED/FAILED + css state token, §5.4), guiConfidencePct (Confidence 0..1 → percentá 0..100), guiRenderReportMarkdown (goldmark v1.7.17 default profile, DEC-2: <script> inertný + javascript: URL neutralizovaná, hlavičky/odseky/odkazy sanitizované; template.HTML); guiInvestigationDetailPayload derivuje verdict block + ReportHTML pre terminál (guiInvestigationDone); nové importy bytes/html/html/template/goldmark)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D8/S7 (MR-2 stacked, branch feat/128-gui-p2-screens): feedback handler dual-response — handleGUIInvestigationFeedback úspech: HX-Request ⇒ inline „Ďakujeme" fragment 200 (guiRenderFeedbackThankYou, hx-swap #feedback-form outerHTML), ne-htmx ⇒ 303 sanitizovaný referer (zachovaný fallback); nový helper guiIsHTMXRequest (HX-Request: true detekcia); English Go komentáre, žiadna nová route, tá istá POST /investigations/{id}/feedback)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D7 — CSA Phase 4 remediation cycle 1: DEC-2 v2 GFM rozšírenie pre render reportovacích tabuliek — guiRenderReportMarkdown zmenený z goldmark.Convert na goldmark.New(goldmark.WithExtensions(extension.GFM)); nový import github.com/yuin/goldmark/extension; DEC-2 default-profile sanitization BEZ WithUnsafe nezmenená (<script> inertný, javascript: URL neutralizovaná); §5.4 požaduje tabuľky)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S3: P4b guiVerdictCauseText(state, text) helper — Root cause dd strips leading "<STATUSWORD> · " prefix (verdict chip už nesie status, §5.4), case-preserving remainder + fallback first-token strip pre PROVEN/ELIMINATED_ALL→RESOLVED classify mismatch; bez " · " (verifier skipped) text nezmenený; plain funkcia, žiadna business logika)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding Q8 C10: guiVerdictClassify — case UNPROVEN → label "NEEDS DEEPER ANALYSIS" + css state token "unproven" (neutrálny chip, ani success ani fail); komentár zosúladený s migráciou 000035 (CHECK existuje, default vetva len pre staré/hand-made riadky))

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (handleGUIInvestigationCancel (POST /investigations/{id}/cancel, editor+, MIMO /api/v1) — tenký handler nad existujúcim investigationActions seamom, guiCancelBanner zrkadlí writeCancelError statusy (404/409/500), htmx = toast "Investigation canceled" + refreshInvestigation event, ne-htmx = 303 na detail; guiEventRefreshInvestigation)
