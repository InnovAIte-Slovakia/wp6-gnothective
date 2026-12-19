// POST /api/v1/clusters/{id}/split — operátorské rozdelenie klastra: presun
// vybraných členských inštancií zo zdrojového klastra do cieľového (requirement
// frozen-spec S1, §4.5 — vrstva 2, rola editor+).
//
// Vrstenie (§4.5): api NESMIE importovať store ani core. Mutovací seam
// ClusterSplitControl je preto deklarovaný TU (konzument) s vlastnou, api-lokálnou
// chybovou slovnou zásobou (SplitError) — implementáciu aj mapovanie store chýb
// (Get/RemoveMember/AddMember/Create transakcia, S3) nasadí kompozičný koreň
// cmd/gnothective adaptérom. Rovnaký režim ako FlowAckControl/MuteRuleControl/
// InvestigationActions: api drží kontraktnú mapu HTTP statusov, jazyk chýb
// store jazyka ostáva mimo balíka.
//
// Kontrakt (frozen-spec, F-205, §2.7.1)
//   - {id} = zdrojový klaster (mandatory); member_instance_ids = presúvané
//     inštancie (required, aspoň jedna); target_cluster_id = cieľ (voliteľné).
//   - target_cluster_id prázdny → VYTVORÍ sa nový klaster (201, kopíruje
//     kategóriu + shared_anchors zo zdroja); neprázdny → overí existenciu
//     cieľa, neznámy cieľ = 404, mutácia existujúceho = 200.
//   - member_instance_ids sa deduplikujú (tiché, poradím zachované): druhý
//     výskyt toho istého id by inak adaptér posunul na dvojnásobný
//     RemoveMember toho istého člena → falošný 409 „member not in source"
//     (frozen-spec U2: dedup BEFORE loop). Prázdne reťazce sa orežú.
//   - úspech: {target_cluster_id, moved, source_remaining}; moved = počet
//     presunutých (== počet deduplikovaných členov, ktoré boli v zdroji),
//     source_remaining = zostávajúci počet členov zdroja po presune.
package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// ClusterSplitControl — mutovací seam pre rozdelenie klastra (requirement
// frozen-spec S1). Deklarovaný konzumentom (api); adaptér v cmd/gnothective do
// neho obalí store transakciu (Get zdroja → cieľ Get-or-Create → per člen
// RemoveMember(source) + AddMember(target) → Commit) a mapovanie store chýb.
// Návratové chyby sú api-lokálne (SplitError), nie store sentinely — api tým
// nepozná jazyk chýb balíka store (§4.5, rovnaký režim ako
// InvestigationActions/ProblemAckControl).
type ClusterSplitControl interface {
	// Split — rozdelenie klastra. sourceClusterID je zdroj ({id} z URL),
	// targetClusterID je cieľ (prázdny = vytvoriť nový). memberInstanceIDs sú
	// už deduplikované a orezané (handler, nižšie). actor = acting subject
	// (overená identita z handler reťazca, IdentityFrom — E-03b merged_by stamp;
	// prázdny = neoverená identita, adaptér fallback na NULL merged_by). Úspech =
	// (Outcome, nil): cieľové ID + počty. Chyba = *SplitError: neplatná požiadavka
	// (400), zdroj neexistuje (404), cieľ neexistuje (404, len keď targetClusterID
	// neprázdny), člen nie je v zdroji (409), chyba perzistencie/transakcie (500).
	Split(ctx context.Context, sourceClusterID, targetClusterID string, memberInstanceIDs []string, actor string) (SplitOutcome, *SplitError)
}

// WithClusterSplitControl — nasadí ClusterSplitControl seam a ZAREGISTRUJE
// POST /api/v1/clusters/{id}/split (requirement S1). Bez nasadenia sa mutačná route
// NEREGISTRUJE (404, seam-kultúra server.go:259 — rovnaká ako idem/metrics/flows):
// endpoint, ktorý by len predierkoval neprítomnú schopnosť, by klamal operátora.
func WithClusterSplitControl(ctl ClusterSplitControl) ServerOption {
	return func(s *Server) { s.clusterSplitCtl = ctl }
}

// SplitErrorKind — druh zlyhania Split (discriminator, S1 štýl ako
// TriggerErrorKind/AckErrorKind).
type SplitErrorKind int

const (
	// SplitErrValidation — neplatná požiadavka (chybajúce/zlé member_instance_ids,
	// malformed telo prichádza ako 400 už z decodeOptionalJSON, sem padá len
	// sémantická validácia handlera).
	SplitErrValidation SplitErrorKind = iota
	// SplitErrSourceNotFound — zdrojový klaster {id} neexistuje (→ 404).
	SplitErrSourceNotFound
	// SplitErrTargetNotFound — cieľový klaster (target_cluster_id) neexistuje (→ 404).
	SplitErrTargetNotFound
	// SplitErrMemberNotInSource — aspoň jedna member_instance_id nie je členom
	// zdrojového klastra (→ 409, konflikt so stavom prostriedku).
	SplitErrMemberNotInSource
	// SplitErrInternal — chyba perzistencie/transakcie, detail sa neodhaľuje (→ 500).
	SplitErrInternal
)

// SplitError — api-lokálny nosič zlyhania rozdelenia (jedna slovná zásoba pre
// handler aj cmd adaptér). Detail nesie offending identifikátor (zdroj/cieľ/
// člen) alebo popis validácie; platí pre príslušný Kind.
type SplitError struct {
	Kind   SplitErrorKind
	Detail string
}

// NewSplitValidation — constructor pre 400 (neplatná požiadavka, detail = popis).
func NewSplitValidation(detail string) *SplitError {
	return &SplitError{Kind: SplitErrValidation, Detail: detail}
}

// NewSplitSourceNotFound — constructor pre 404 (zdroj {id} neexistuje).
func NewSplitSourceNotFound(sourceID string) *SplitError {
	return &SplitError{Kind: SplitErrSourceNotFound, Detail: sourceID}
}

// NewSplitTargetNotFound — constructor pre 404 (cieľ neexistuje).
func NewSplitTargetNotFound(targetID string) *SplitError {
	return &SplitError{Kind: SplitErrTargetNotFound, Detail: targetID}
}

// NewSplitMemberNotInSource — constructor pre 409 (člen nie je v zdroji).
func NewSplitMemberNotInSource(memberID string) *SplitError {
	return &SplitError{Kind: SplitErrMemberNotInSource, Detail: memberID}
}

// NewSplitInternal — constructor pre 500 (chyba perzistencie, detail skrytý).
func NewSplitInternal() *SplitError { return &SplitError{Kind: SplitErrInternal} }

// invalidClusterID — trieda chyby pre prázdne {id} (chi {id} segment; defenzíva
// proti prázdnej norme). Rovnaký štýl ako invalidProblemID (actions.go:157) a
// invalidAckID (problemack.go:66) — identita chybovej triedy je kontrakt.
const invalidClusterID = "invalid cluster id"

// clusterSplitRequest — telo POST /api/v1/clusters/{id}/split.
//
// member_instance_ids je pole (required, overuje handler po dekode).
// target_cluster_id je VOLITEĽNÉ: prázdne = vytvoriť nový klaster, neprázdne =
// presunúť do existujúceho. Neznáme polia sa ODMIETAJÚ (decodeOptionalJSON:
// DisallowUnknownFields) — tiché prehliadnutie preklepu by znamenalo, že klient
// verí, že zadal cieľ/členov, ktorí sa ignorujú (klamlivá spokojnosť, rovnaký
// dôvod ako decodeMuteRuleBody, muterules.go:260).
type clusterSplitRequest struct {
	MemberInstanceIDs []string `json:"member_instance_ids"`
	TargetClusterID   string   `json:"target_cluster_id"`
}

// clusterSplitOutcomeDTO — úspešné rozdelenie vo formáte API (201 pri novom
// klastri, 200 pri presune do existujúceho). target_cluster_id je vždy plné
// (aj pri novom klastri = vygenerované ID nového klastra); moved a
// source_remaining sú kanonické počty (frozen-spec: {target_cluster_id, moved,
// source_remaining}).
type clusterSplitOutcomeDTO struct {
	TargetClusterID string `json:"target_cluster_id"`
	Moved           int    `json:"moved"`
	SourceRemaining int    `json:"source_remaining"`
}

// SplitOutcome — kanonický výsledok úspešného rozdelenia (handler ho mapuje na
// 201/200 telo). TargetClusterID = ID cieľa (nový alebo existujúci); Moved =
// počet presunutých členov; SourceRemaining = zostatok členov zdroja po presune.
type SplitOutcome struct {
	TargetClusterID string
	Moved           int
	SourceRemaining int
}

// actorFromRequest — acting subject z overenej identity (IdentityFrom, ten istý
// zdroj ako audit záznam audit.go:125). Mutácia beží za protectMutating, kde je
// auth outermost, takže po prechode RBAC je identita v kontexte už overená;
// nemontovaný authenticator (open parita) ⇒ nulová identita ⇒ prázdny subject
// (adaptér fallback na NULL merged_by). Trimmed reťazec = kanonický kontrakt pre
// seam (rovnaký dôvod ako TrimSpace {id}, vyššie).
func actorFromRequest(r *http.Request) string {
	return strings.TrimSpace(IdentityFrom(r.Context()).Subject)
}

// handleClusterSplit — POST /api/v1/clusters/{id}/split (editor+, idempotentné
// cez protectMutating, frozen-spec S1).
//
// 201 a nie 200 keď target_cluster_id chýba: vzniká NOVÝ klaster s vlastným id
// (rovnaký dôvod ako mute-rule create → 201, muterules.go:226 — podriadený
// prostriedok s vlastným id). 200 keď cieľ existuje: mutuje sa existujúci cieľ
// (rovnaký dôvod ako acknowledge → 200, flowack.go:137).
func (s *Server) handleClusterSplit(w http.ResponseWriter, r *http.Request) {
	sourceClusterID := strings.TrimSpace(chi.URLParam(r, "id"))
	if sourceClusterID == "" {
		writeProblem(w, http.StatusBadRequest, invalidClusterID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "source cluster UUIDv7"}})
		return
	}
	req, ok := decodeClusterSplitBody(w, r)
	if !ok {
		return
	}
	// member_instance_ids: required + dedup. Prázdne pole = 400 (nie je čo
	// presunúť — rovnaká úprimnosť ako prázdny flow name, flowack.go:212).
	// Deduplikácia pred seamom: inak by druhý výskyt toho istého člena adaptér
	// posunul na dvojnásobný RemoveMember → falošný 409 (frozen-spec U2).
	members := dedupeMemberIDs(req.MemberInstanceIDs)
	if len(members) == 0 {
		writeProblem(w, http.StatusBadRequest, "invalid member_instance_ids",
			"at least one member_instance_id is required",
			[]fieldError{{Field: "member_instance_ids", Hint: "non-empty array of member instance UUIDv7"}})
		return
	}
	targetClusterID := strings.TrimSpace(req.TargetClusterID)
	// actor = acting subject pre E-03b merged_by stamp (IdentityFrom z auth
	// reťazca, ten istý zdroj ako audit záznam audit.go:125; mutácia je za
	// protectMutating → auth outermost, identita je v kontexte už overená).
	// Strojový merge stampuje "l3-correlation" (funnel_l4.go:59), manuálny split
	// preto stampuje živého operátora ("kedy-kým-prečo"). Prázdny
	// subject = neoverená identita (nemontovaný authenticator, open parita) →
	// adaptér fallback na NULL merged_by (nižšie, actorFromRequest).
	actor := actorFromRequest(r)
	ctl := s.clusterSplitCtl
	outcome, serr := ctl.Split(r.Context(), sourceClusterID, targetClusterID, members, actor)
	if serr != nil {
		if writeClusterSplitError(w, sourceClusterID, serr) {
			return
		}
	}
	// 201 = nový klaster (targetClusterID prázdny → seam ho vytvoril), 200 =
	// presun do existujúceho cieľa (frozen-spec: 201 new-cluster, 200 given-target).
	status := http.StatusOK
	if targetClusterID == "" {
		status = http.StatusCreated
	}
	// clusterSplitOutcomeDTO je štrukturálne identický so SplitOutcome (rovnaké
	// mená/typy/poradie polí, líšia sa len JSON tagmi) → priama konverzia namiesto
	// kopírovania poľa po poli (staticcheck S1019: zbytočný struct literal).
	writeJSON(w, status, clusterSplitOutcomeDTO(outcome))
}

// dedupeMemberIDs — oreže a deduplikuje member_instance_ids, poradím zachované
// (prvý výskyt vyhráva). Prázdne reťazce po orezaní sa vypúšťajú (nemajú zmysel
// ako člen; formát UUID overí až store, nie handler). Čistý vstup = čistý
// kontrakt pre seam (rovnaký dôvod ako normalizeFlowName pred mutáciou, l1.go).
func dedupeMemberIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		key := strings.TrimSpace(id)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

// decodeClusterSplitBody — telo + syntaktická validácia pred volaním core.
// Neznáme polia sa ODMIETAJÚ (decodeOptionalJSON: DisallowUnknownFields) —
// tiché prehliadnutie preklepu by znamenalo, že klient dostal defaultu a verí,
// že zadal iný cieľ/členov (klamlivá spokojnosť, rovnaký režim ako
// decodeProblemAckBody, problemack.go:284). Sémantiku (member_instance_ids
// required) overí AŽ handler — tu padáme len na nePARSOVATEĽNý tvar (400).
func decodeClusterSplitBody(w http.ResponseWriter, r *http.Request) (clusterSplitRequest, bool) {
	var req clusterSplitRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: `{"member_instance_ids": ["..."], "target_cluster_id": "..."}`}})
		return req, false
	}
	return req, true
}

// writeClusterSplitError — mapovanie SplitError na HTTP (frozen-spec S1, RFC 9457).
// Identita sedí v Kind (api-lokálny typ, nie store sentinel), nie v texte —
// rovnaká disciplína ako writeProblemAckError (problemack.go:297). Vráti true,
// keď chybu spotrebovalo; false pre SplitErrInternal (→ writeInternalError,
// detail sa neodhaľuje — OpenAPI InternalError).
func writeClusterSplitError(w http.ResponseWriter, sourceID string, serr *SplitError) bool {
	switch serr.Kind {
	case SplitErrValidation:
		writeProblem(w, http.StatusBadRequest, "invalid split request", serr.Detail,
			[]fieldError{{Field: "body", Hint: serr.Detail}})
		return true
	case SplitErrSourceNotFound:
		writeProblem(w, http.StatusNotFound, "source cluster not found",
			fmt.Sprintf("no source cluster with id %q to split", sourceID), nil)
		return true
	case SplitErrTargetNotFound:
		writeProblem(w, http.StatusNotFound, "target cluster not found",
			fmt.Sprintf("no target cluster with id %q to split into", serr.Detail),
			[]fieldError{{Field: "target_cluster_id", Hint: "existing cluster UUIDv7"}})
		return true
	case SplitErrMemberNotInSource:
		writeProblem(w, http.StatusConflict, "member not in source",
			fmt.Sprintf("member instance %q is not a member of source cluster %q", serr.Detail, sourceID),
			[]fieldError{{Field: "member_instance_id", Hint: "member must belong to the source cluster before split"}})
		return true
	case SplitErrInternal:
		writeInternalError(w, "cluster split")
		return true
	}
	return false
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
