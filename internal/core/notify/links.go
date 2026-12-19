package notify

import (
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Priame odkazy do GUI v notifikačnom obsahu (#359). JEDEN zdroj pravdy pre
// stavbu URL, action-row labely aj bounded `kind` slovník metriky
// gnothective_notify_links_total{kind} — ďalšie notifikačné zmeny (napr.
// zjednotenie textov v tele) tieto helpery KONZUMUJÚ, neduplikujú ich.
//
// Vrstvenie ostáva nezmenené: notify neimportuje store/config/telemetry,
// skladá len deterministické URL z base + ID, ktoré dodá cmd (AK-502-8).
// Prázdny base alebo chýbajúce ID = prázdny odkaz (žiadny vymyslený host —
// rovnaká úmluva ako ContentUILinkFallback).

// LinkKind* — ohraničené hodnoty labelu `kind` metriky
// gnothective_notify_links_total (bounded množina 4 hodnôt; §2.8: žiadne
// URL ani UUID v labeloch — kardinalita nesmie rásť s počtom investigácií).
const (
	// LinkKindProblem — odkaz na detail problému (/problems/<cluster>).
	LinkKindProblem = "problem"
	// LinkKindInvestigation — odkaz na detail investigácie
	// (/investigations/<investigation>).
	LinkKindInvestigation = "investigation"
	// LinkKindReviewQueue — odkaz na review queue (/review-queue).
	LinkKindReviewQueue = "review_queue"
	// LinkKindEvidence — odkaz na konkrétny dôkaz
	// (/investigations/<investigation>/evidence/<evidence>).
	LinkKindEvidence = "evidence"
)

// Action-row labely (#359): viditeľné mená odkazov v akčnom riadku e-mailu.
// Angličtina — runtime jazyk notifikácií je angličtina (rozhodnutie vlastníka
// 2026-12-14: predmet aj telo e-mailu čítá príjemca; rovnaká kultúra ako
// ContentUILinkFallback a sekcie tela). Zdieľané konštanty, aby ďalšie
// notifikačné zmeny nelámali text na dvoch miestach.
const (
	// ActionLabelOpenGUI — „otvor detail investigácie v GUI".
	ActionLabelOpenGUI = "Open in GUI"
	// ActionLabelProblem — „otvor problém (problematickú kopu) v GUI".
	ActionLabelProblem = "Problem"
	// ActionLabelReviewQueue — „otvor review queue v GUI".
	ActionLabelReviewQueue = "Review queue"
)

// GUI path segmenty (jedno miesto pravdy pre stavbu URL; zmena route
// vyžaduje zmenu TU, nie v každom builderi).
const (
	linkPathInvestigations = "/investigations/"
	linkPathProblems       = "/problems/"
	linkPathReviewQueue    = "/review-queue"
	linkPathEvidence       = "/evidence/"
)

// ContentLink — jeden emitovaný GUI odkaz notifikačného obsahu. `Kind` je
// z bounded LinkKind* slovníka — presne to ide do metriky
// gnothective_notify_links_total{kind}; `Label` je viditeľný text action
// riadku (pri dôkazoch evidence ID).
type ContentLink struct {
	// Label — viditeľný text odkazu (action label alebo evidence ID).
	Label string
	// URL — absolútna URL GUI (prázdna sa nikdy neemituje).
	URL string
	// Kind — bounded druh odkazu (LinkKind*).
	Kind string
}

// uiBase — normalizovaná základná URL GUI: trim medzier a koncových lomítok
// (spojenie `base + path` nesmie vyrobiť dvojité lomítko).
func uiBase(base string) string {
	return strings.TrimRight(strings.TrimSpace(base), "/")
}

// BuildInvestigationLink — base + `/investigations/<investigationID>`.
// Prázdny base ALEBO investigationID → "" (žiadny vymyslený host ani visiaci
// odkaz). investigationID je E-04 investigation id, NIKDY cluster id.
func BuildInvestigationLink(base, investigationID string) string {
	base = uiBase(base)
	if base == "" || investigationID == "" {
		return ""
	}
	return base + linkPathInvestigations + investigationID
}

// BuildProblemLink — base + `/problems/<clusterID>`. GUI route
// /problems/{id} prijíma aj ID KOPY a presmeruje na prvú členskú inštanciu
// (guiProblemMissingPayload), takže notifikácia môže linkovať kopu, ktorú
// reálne nesie NotificationContext (problem_instance id v kontexte nie je).
func BuildProblemLink(base, clusterID string) string {
	base = uiBase(base)
	if base == "" || clusterID == "" {
		return ""
	}
	return base + linkPathProblems + clusterID
}

// BuildReviewQueueLink — base + `/review-queue` (statická GUI route).
func BuildReviewQueueLink(base string) string {
	base = uiBase(base)
	if base == "" {
		return ""
	}
	return base + linkPathReviewQueue
}

// BuildEvidenceLink — base + `/investigations/<investigationID>/evidence/
// <evidenceID>` (item-bound excerpt route; cudzí dôkaz vracia 404, preto
// musí byť investigationID presne tá investigácia, ktorej dôkaz patrí).
func BuildEvidenceLink(base, investigationID, evidenceID string) string {
	base = uiBase(base)
	if base == "" || investigationID == "" || evidenceID == "" {
		return ""
	}
	return base + linkPathInvestigations + investigationID +
		linkPathEvidence + evidenceID
}

// BuildActionLinks — akčný riadok e-mailu (#359): Otvoriť v GUI (investigation),
// Problém (problem cluster), Review queue. Prázdny base = žiadne odkazy
// (telo nesie fallback text, nikdy slepú URL). Poradie je stabilné:
// investigation, problem, review queue — príjemca čítá najprv detail behu.
func BuildActionLinks(base, investigationID, clusterID string) []ContentLink {
	links := make([]ContentLink, 0, 3)
	if url := BuildInvestigationLink(base, investigationID); url != "" {
		links = append(links, ContentLink{
			Label: ActionLabelOpenGUI, URL: url, Kind: LinkKindInvestigation})
	}
	if url := BuildProblemLink(base, clusterID); url != "" {
		links = append(links, ContentLink{
			Label: ActionLabelProblem, URL: url, Kind: LinkKindProblem})
	}
	if url := BuildReviewQueueLink(base); url != "" {
		links = append(links, ContentLink{
			Label: ActionLabelReviewQueue, URL: url, Kind: LinkKindReviewQueue})
	}
	return links
}

// EvidenceLinks — odkazy na dôkazy survivorov „cenného nálezu" (#359):
// každý evidence ID dostane URL na item-bound excerpt. Vstup je už
// gate-verified pool (Survivor.EvidenceIDs), poradie sa zachovává
// (determinizmus: rovnaký vstup = rovnaké poradie). Bez base (alebo bez
// investigationID) vracia nil — poznámky potom nesú holé evidence ID.
func EvidenceLinks(survivors []domain.Survivor, base, investigationID string) []ContentLink {
	if uiBase(base) == "" || investigationID == "" {
		return nil
	}
	var out []ContentLink
	for _, s := range survivors {
		for _, id := range s.EvidenceIDs {
			if url := BuildEvidenceLink(base, investigationID, id); url != "" {
				out = append(out, ContentLink{Label: id, URL: url, Kind: LinkKindEvidence})
			}
		}
	}
	return out
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
