package citation

// D12 (review finding, item 12) — rozšírenie citation.Gate na povrchy
// reportu MIMO claims[]: root_cause.evidence_ids a hypotheses[].evidence_ids
// SURVIVING hypotéz (survived/active/proven — jediný zdroj definície je
// agentloop.IsSurvivingHypothesisStatus, pattern: žiadny druhý
// výklad slovníka).
//
// Prečo: claim-level gate chráni claims[], ale root_cause a hypotézy nesú
// vlastné evidence_ids, ktoré nič neverbuje — PROVEN záver môže stáť na
// neexistujúcom (fantómovom) ID alebo na prázdnej obálke bez jediného
// doslovného snippetu. D12 mirroruje claim mechanics: (1) EXISTENCIA každého
// ID (rovnaký kontrakt ako F-403/#146/#147: ne-UUID = neexistujúce ID) a
// (2) VERBATIM SNIPPET PRESENCE — citovaná evidence musí mať použiteľné
// doslovné telo (usableCited: nie syntakticky prázdna obálka, aspoň
// minUsableEvidenceTokens; citovateľná prázdna obálka o absencii je platný
// verbatim snippet — zrkadlí S-B/requirement výnimku claim cesty).
//
// Dôvody FAIL sa NEduplikujú: existujúce ReasonEvidenceNotFound /
// ReasonNoUsableEvidence nesú presne ten istý význam aj na povrchovej ceste
// (slovník gate ostáva jeden).
//
// eliminated_by eliminated hypotéz: D12 ho kryje tiež, ale s iným účelom —
// je to vstup Q7/B8 repair passu („eliminácia podložená gate-verified
// protidôkazom", B8). Eliminovaná hypotéza NIE JE survivor, takže
// jej evidence_ids sa v hlavnom Gate passe nekryjú; ak ju repair pass demuje
// na survivora, cmd adaptér pre ňu spustí cielený GateEvidenceIDs pass
// (invariant: každý FINÁLNY survivor má svoje evidence_ids pokryté D12).
//
// Layering (D5): čistá core funkcia nad portom EvidenceStore; žiadne I/O
// okrem Get; store chyba = error (gate nemôže validovať).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// Povrchy reportu, ktoré D12 kryje (identita verdiktu; stabilné stringy pre
// logy/verdict_reason — žiadne i18n).
const (
	// SurfaceRootCause — report.root_cause.evidence_ids.
	SurfaceRootCause = "root_cause"
	// SurfaceHypothesis — report.hypotheses[i].evidence_ids surviving hypotézy.
	SurfaceHypothesis = "hypothesis"
	// SurfaceEliminatedBy — report.hypotheses[i].eliminated_by eliminated
	// hypotézy (Q7/B8 backedness vstup).
	SurfaceEliminatedBy = "eliminated_by"
)

// SurfaceVerdict — D12 verdikt jedného evidence_id na povrchu reportu.
// Identita povrchu: Surface + HypothesisIndex (root_cause = -1) + HypothesisID
// (root_cause = ""); EvidenceID je overované ID.
type SurfaceVerdict struct {
	Surface         string // SurfaceRootCause | SurfaceHypothesis | SurfaceEliminatedBy
	HypothesisIndex int    // index do report.Hypotheses; -1 pre root_cause
	HypothesisID    string // hypotheses[i].id (root_cause = "")
	EvidenceID      string // overované evidence_id
	Pass            bool   // true = ID existuje a nesie použiteľný verbatim snippet
	Reason          string // "" pri PASS; inak ReasonEvidenceNotFound / ReasonNoUsableEvidence
	// AbsenceKind — review finding: trieda absencie z volajúcim dodaného
	// klasifikátora ("" = payload nie je absence, alebo decider chýba).
	AbsenceKind AbsenceKind
	// AbsenceReason — review finding: stabilný reason marker klasifikácie (diagnostika
	// report.absence_kinds[] a Detail()).
	AbsenceReason string
}

// Detail — čitateľný popis FAIL dôvodu (verdict_reason / log); jediné miesto
// skladania formátu (zrkadlí Verdict.Detail).
func (v SurfaceVerdict) Detail() string {
	switch v.Reason {
	case ReasonEvidenceNotFound:
		return fmt.Sprintf("citation gate: %s evidence_id %q not found in Evidence Store", v.Surface, v.EvidenceID)
	case ReasonNoUsableEvidence:
		return fmt.Sprintf("citation gate: %s evidence_id %q carries no verbatim snippet", v.Surface, v.EvidenceID)
	case ReasonToolErrorBacking:
		return fmt.Sprintf("citation gate: %s evidence_id %q is a tool_error record — tool failure cannot back elimination (issue #204 E15)", v.Surface, v.EvidenceID)
	case ReasonAbsenceBacking:
		detail := fmt.Sprintf("citation gate: %s evidence_id %q is a citable-empty absence envelope — absence of evidence cannot back elimination (issue #204 1b)", v.Surface, v.EvidenceID)
		// review finding: klasifikácia je forenzný detail FAIL dôvodu —
		// operátor musí vidieť, PREČO absencia nepodložila (vacuous vs partial).
		if v.AbsenceKind != "" {
			detail = fmt.Sprintf("%s (absence kind=%s, reason=%s)", detail, v.AbsenceKind, v.AbsenceReason)
		}
		return detail
	default:
		return "citation gate: surface evidence passed"
	}
}

// GateResult — úplný výsledok gate: claim verdikty (pôvodný kontrakt) +
// povrchové D12 verdikty. Gate (kompatibilný vstup) vracia len Claims;
// cmd adaptér používa GateReport, aby D12 výsledky mohol aplikovať (repair +
// survivor recompute). Replay číta Claims — povrchová časť výstup nezmení.
type GateResult struct {
	Claims   []Verdict
	Surfaces []SurfaceVerdict
	// QuoteSupportFlags — review finding (requirement I2): report-only podozrenia
	// quote_does_not_support z deterministického quote-support checku
	// (quote_support.go). NIKDY nemenia verdikt claimu ani status reportu —
	// GateResult ich len nesie von z GateReport, cmd adaptér ich zapíše do
	// report.json (FinalReport.QuoteSupportFlags je agentloop mirror typ,
	// D5: agentloop NESMIE importovať citation). Filter: iba claimy, ktorých
	// deterministický gate verdikt je PASS — FAIL claim už nesie failure
	// verdikt (fail je silnejší signál), flag by bol redundantný šum.
	QuoteSupportFlags []QuoteSupportFlag
	// QuoteSupportTolerances —: tolerant-pass záznamy (R-b/R-c) z
	// toho istého checku. NIE sú failure — claim je podporený; zapisujú sa do
	// report.json (quote_support_tolerances[]) pre merateľnosť tolerovanej
	// triedy budúcimi audítmi. Rovnaký PASS filter ako flagy.
	QuoteSupportTolerances []QuoteSupportTolerance
}

// GateReport — Gate + D12 povrchy + review finding quote-support flagy. Poradie: claim
// verdikty (pôvodné), potom povrchy v deterministickom poradí (root_cause →
// hypotheses v poradí reportu; v rámci hypotézy evidence_ids alebo
// eliminated_by). Quote-support flagy sa počítajú AŽ po gate (potrebujú PASS
// verdikty na filter) a sú čisto aditívne — Gate() (citation.go) číta len
// Claims, takže replay/metriky zostávajú bajtovo identické.
func GateReport(ctx context.Context, report agentloop.FinalReport, store EvidenceStore, threshold float64, recs ...AbsenceUnflaggedRecorder) (GateResult, error) {
	claims, err := gateClaims(ctx, report, store, threshold)
	if err != nil {
		return GateResult{}, err
	}
	surfaces, err := gateSurfaces(ctx, report, store, recs...)
	if err != nil {
		return GateResult{}, err
	}
	flags, tolerances := quoteSupportResultsForPassingClaims(report.Claims, claims)
	return GateResult{
		Claims:                 claims,
		Surfaces:               surfaces,
		QuoteSupportFlags:      flags,
		QuoteSupportTolerances: tolerances,
	}, nil
}

// quoteSupportFlagsForPassingClaims — review finding (requirement I2): quote-support
// check zúžený na claimy, ktoré deterministický gate PUSTIL. FAIL claim nesie
// vlastný failure verdikt (evidence_not_found/excerpt_mismatch/entity_mismatch/
// number_mismatch) — ten je pre čitateľa aj review front silnejší signál než
// flag, ktorý by naň pridával druhý, slabší dôvod (šum). Flag je teda presne
// to, čo gate NEVIDÍ: citát je doslovný (prejde excerpt prahom) a claim
// formálne prejde, ale citát claim nepodopiera.
//
// Prázdny výsledok = nil (report.json kľúč chýba — omitempty).
//
// Issue #328: vracia aj tolerant-pass záznamy (R-b/R-c) — tiež len pre PASS
// claimy (rovnaká identita indexov; FAIL claim nemá quote-support verdikt).
func quoteSupportResultsForPassingClaims(claims []agentloop.Claim, verdicts []Verdict) ([]QuoteSupportFlag, []QuoteSupportTolerance) {
	flags, tolerances := QuoteSupportCheckDetailed(claims)
	if len(flags) == 0 && len(tolerances) == 0 {
		return nil, nil
	}
	passing := make(map[int]bool, len(verdicts))
	for _, v := range verdicts {
		if v.Pass {
			passing[v.ClaimIndex] = true
		}
	}
	outFlags := make([]QuoteSupportFlag, 0, len(flags))
	for _, f := range flags {
		if passing[f.ClaimIndex] {
			outFlags = append(outFlags, f)
		}
	}
	outTolerances := make([]QuoteSupportTolerance, 0, len(tolerances))
	for _, t := range tolerances {
		if passing[t.ClaimIndex] {
			outTolerances = append(outTolerances, t)
		}
	}
	if len(outFlags) == 0 {
		outFlags = nil
	}
	if len(outTolerances) == 0 {
		outTolerances = nil
	}
	return outFlags, outTolerances
}

// gateSurfaces — D12 povrchová časť gate: root_cause.evidence_ids vždy,
// surviving hypotheses[].evidence_ids, eliminated_by eliminated hypotéz.
// Hypotézy bez lifecycle statusu (prázdny/neznámy status — staršie reporty)
// sa nekryjú: nemajú definovaný survivor význam a D12 nesmie zaviesť nový
// výklad (zero-diff pre reporty pred #204).
func gateSurfaces(ctx context.Context, report agentloop.FinalReport, store EvidenceStore, recs ...AbsenceUnflaggedRecorder) ([]SurfaceVerdict, error) {
	out := make([]SurfaceVerdict, 0, len(report.RootCause.EvidenceIDs)+len(report.Hypotheses))
	root, err := gateEvidenceIDs(ctx, store, SurfaceCheck{
		Surface:     SurfaceRootCause,
		EvidenceIDs: report.RootCause.EvidenceIDs,
	}, recs...)
	if err != nil {
		return nil, err
	}
	out = append(out, root...)
	for i := range report.Hypotheses {
		h := report.Hypotheses[i]
		var surface string
		var ids []string
		switch {
		case agentloop.IsSurvivingHypothesisStatus(h.Status):
			surface, ids = SurfaceHypothesis, h.EvidenceIDs
		case agentloop.IsEliminatedHypothesisStatus(h.Status):
			// Eliminovaná hypotéza nie je survivor — jej evidence_ids D12
			// nekryje; kryjeme eliminated_by (B8 protidôkaz).
			surface, ids = SurfaceEliminatedBy, h.EliminatedBy
		default:
			continue
		}
		if len(ids) == 0 {
			continue
		}
		verdicts, err := gateEvidenceIDs(ctx, store, SurfaceCheck{
			Surface:         surface,
			HypothesisIndex: i,
			HypothesisID:    h.ID,
			EvidenceIDs:     ids,
		}, recs...)
		if err != nil {
			return nil, err
		}
		out = append(out, verdicts...)
	}
	return out, nil
}

// SurfaceCheck — vstup jedného povrchového D12 gate behu (review finding
// struct namiesto ďalších pozičných parametrov — GateEvidenceIDsWithDecider
// by inak prekročil S107 strop).
type SurfaceCheck struct {
	Surface         string
	HypothesisIndex int
	HypothesisID    string
	EvidenceIDs     []string
}

// GateEvidenceIDs — D12 kontrola jedného povrchu (zoznam evidence_ids):
// existencia + verbatim snippet presence per ID, deterministické poradie
// vstupu, duplicitné ID sa overí raz (prvý výskyt). EXPORTOVANÉ pre cmd
// adaptér: cielený pass nad hypotézou, ktorú B8 repair pass práve demoval na
// survivora (invariant pokrytia finálnych survivorov; option (a) S3).
//
// Prázdny zoznam = prázdne verdikty (no-op, žiadny store call).
func GateEvidenceIDs(ctx context.Context, surface string, hypothesisIndex int, hypothesisID string, ids []string, store EvidenceStore, recs ...AbsenceUnflaggedRecorder) ([]SurfaceVerdict, error) {
	return gateEvidenceIDs(ctx, store, SurfaceCheck{
		Surface:         surface,
		HypothesisIndex: hypothesisIndex,
		HypothesisID:    hypothesisID,
		EvidenceIDs:     ids,
	}, recs...)
}

// gateEvidenceIDs — spoločná implementácia povrchového passu.
func gateEvidenceIDs(ctx context.Context, store EvidenceStore, check SurfaceCheck, recs ...AbsenceUnflaggedRecorder) ([]SurfaceVerdict, error) {
	verdicts := make([]SurfaceVerdict, 0, len(check.EvidenceIDs))
	seen := make(map[string]bool, len(check.EvidenceIDs))
	for _, eid := range check.EvidenceIDs {
		if seen[eid] {
			continue
		}
		seen[eid] = true
		v := SurfaceVerdict{
			Surface:         check.Surface,
			HypothesisIndex: check.HypothesisIndex,
			HypothesisID:    check.HypothesisID,
			EvidenceID:      eid,
		}
		mat, found, err := store.Get(ctx, eid)
		if err != nil {
			return nil, fmt.Errorf("citation: evidence store unavailable: %w", err)
		}
		switch {
		case !found:
			// Rovnaký kontrakt ako claim existencia (F-403/#147): neexistujúce
			// (vrátane ne-UUID) ID = deterministický FAIL, nie store chyba.
			// AK-3 ostáva nedotknuté: fantóm NIKDY neprejde kalibráciou.
			v.Reason = ReasonEvidenceNotFound
		case IsToolErrorEnvelope(mat.Raw) && v.Surface == SurfaceEliminatedBy:
			// E15 (item 15): zlyhaný tool call (tool_error obálka
			// E14) NIKDY nepodloží elimináciu — „error = absence" zákaz.
			// Rozsah je zámerne len eliminated_by: na claim/root_cause/
			// surviving povrchu je ten istý záznam citovateľné tvrdenie o
			// zlyhaní (AK-1), preto tam rozhoduje štandardná snippet cesta.
			v.Reason = ReasonToolErrorBacking
		default:
			// #204 rezíduum 1b + review finding (#234) + review finding (#236): absencia dôkazu
			// nie je protidôkaz — POKIAĽ ju volajúcim dodaný klasifikátor
			// nevyhodnotí ako konkluzívnu. Rozhodnutie drží helper nižšie.
			absenceFail, kind, reason := absenceBackingVerdict(ctx, v.Surface, mat.Raw, recs)
			v.AbsenceKind, v.AbsenceReason = kind, reason
			switch {
			case absenceFail:
				v.Reason = ReasonAbsenceBacking
			case hasVerbatimSnippet(mat.Raw):
				v.Pass = true
			case surfaceAbsenceRecord(mat.Raw) && v.Surface != SurfaceEliminatedBy:
				// D12-C1 (kalibrácia, S3.6): absence record — viď helper.
				v.Pass = true
			case surfacePresenceBody(mat.Raw):
				// D12-C2 (kalibrácia, S3.6): surface presence — viď helper.
				v.Pass = true
			default:
				v.Reason = ReasonNoUsableEvidence
			}
		}
		verdicts = append(verdicts, v)
	}
	return verdicts, nil
}

// absenceBackingVerdict — rozhodnutie o absence payloade na eliminated_by
// povrchu. Pôvodné pravidlo (#204 rezíduum 1b + review finding #234): kanonická
// citovateľná prázdna obálka (IsCitableEmpty) alebo kanonický absence text
// BEZ flagu empty:true (IsAbsenceLike) nesmie podložiť elimináciu. Bez
// klasifikátora citation nemá kontext → partial → FAIL (back-compat: každá
// absencia na eliminated_by FAILuje).
//
// #244 follow-up (audit 2026-11-25, F8): NEklasifikovaný prázdnotový text
// (IsUnclassifiedAbsenceText — absence marker + žiadny merateľný obsah,
// mimo kanonického registra foriem) dostáva ROVNAKÉ zaobchádzanie ako
// kanonická absencia: FAIL + partial + reason unclassified_absence_text.
// Pred týmto fixom ho gate pustil ako verbatim dôkaz (PASS=gate-verified),
// kým adjudikácia (PayloadRoleOf) ho klasifikovala ako partial — gate a
// adjudikácia teraz používajú tú istú heuristiku (komentár role.go o
// zdieľaní konečne platí). Unflagged detekcia sa počíta aj tu (obídenie
// kanonického kanála je merateľné — AK-3 merateľnosť, číslovanie podľa
// zadania #244).
//
// Návrat: fail=true → FAIL absence_backing; kind/reason = konzervatívna
// klasifikácia pre Detail() a report.absence_kinds[] ("" = payload nie je
// absencia).
func absenceBackingVerdict(ctx context.Context, surface string, raw []byte, recs []AbsenceUnflaggedRecorder) (bool, AbsenceKind, string) {
	if surface != SurfaceEliminatedBy {
		return false, "", ""
	}
	citableEmpty := IsCitableEmpty(raw)
	if !citableEmpty {
		if !IsAbsenceLike(string(raw)) {
			if !IsUnclassifiedAbsenceText(raw) {
				return false, "", ""
			}
			// Neklasifikovaný prázdnotový text (#244): rovnaké pravidlo ako
			// kanonická absencia — nemôže podložiť elimináciu (fail-closed),
			// reason zdieľaný s adjudikáciou (PayloadRoleOf).
			recordAbsenceUnflagged(ctx, recs)
			return true, AbsencePartial, AbsenceReasonUnclassifiedAbsenceText
		}
		// Unflagged detekcia sa počíta: obídenie kanonického kanála
		// musí byť merateľné — nezávisle od konkluzívnosti klasifikácie.
		recordAbsenceUnflagged(ctx, recs)
	}
	return true, AbsencePartial, absenceReasonNoClassifier
}

// hasVerbatimSnippet — true keď Material.Raw nesie použiteľné doslovné telo
// (usableCited: syntakticky prázdna obálka vylúčená, token floor platí,
// citovateľná prázdna obálka o absencii zostáva platná — S-B/requirement).
func hasVerbatimSnippet(raw []byte) bool {
	return len(usableCited([]cited{{raw: raw}})) > 0
}

// surfaceAbsenceRecord — D12-C1 (kalibrácia S3.6 precedens D13
// pravidlá A–D z MR !200): evidence riadok EXISTUJE a jeho telo je kanonický
// syntakticky prázdny stamp (`IsEmptyEvidence && !IsCitableEmpty`), teda
// záznam o ABSENCII („tool zbehol, nič nevrátil"), nie obsahová citácia.
//
// PREČO kalibrácia nie je oslabenie: legacy reporty (pred #204) nesú v
// root_cause.evidence_ids EVIDENČNÝ POOL (15–31 ID; overené na korpuse — 16
// z 20 `no_usable_evidence` FAILov sú tieto stampy v pooloch, ktorých
// statement stojí na iných ID), nie zoznam obsahových citácií. Aplikovať
// claim-comparison predikát (usableCited) na pool znamená vyhlásiť reálny
// existujúci záznam o absencii za citation failure — to je falošný FAIL,
// ktorý by zhodil PROVEN reporty bez toho, aby čokoľvek dokazoval.
//
// Hranice pravidla (zámerne úzke):
//   - FANTÓM (ID neexistuje v store) ostáva FAIL `evidence_not_found` — AK-3
//     hard reject sa NIKDY nekalibruje (phantom = halucinácia).
//   - Pravidlo NEPLATÍ na SurfaceEliminatedBy: eliminácia podložená absenciou
//     by bola „error = absence" (item 15) — neprítomnosť dôkazu
//     nesmie byť protidôkaz.
//   - Prázdne/whitespace-only telo (žiadny záznam) ostáva FAIL.
func surfaceAbsenceRecord(raw []byte) bool {
	if !IsEmptyEvidence(raw) || IsCitableEmpty(raw) {
		return false
	}
	var v any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &v); err != nil {
		return false
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return false
	}
	// Iba textová obálka (storage choke point jsonbSafeEvidence) je absence
	// record; `null`/`[]`/`{}`/`""`/whitespace nič neevidujú → zostávajú FAIL.
	_, hasText := obj["text"]
	return hasText
}

// surfacePresenceBody — D12-C2 (kalibrácia S3.6): povrchová cesta overuje
// PRÍTOMNOSŤ doslovného tela, nie jeho použiteľnosť ako porovnávacej bázy.
// `minUsableEvidenceTokens` (3) existuje pre claim token-ratio krok — na
// povrchu sa žiadne ratio nepočíta. Krátke, ale reálne telá (bool `true`,
// zoznam labelov `alert\nlog`, log riadok s časovou pečiatkou) boli preto
// falošné `no_usable_evidence`; kalibrácia ich prijíma, kým syntakticky
// prázdny stamp rieši výlučne D12-C1 (a whitespace-only telo ostáva FAIL).
// Token floor claim cesty sa NEMENÍ (minUsableEvidenceTokens nedotknuté).
// Syntakticky prázdny stamp je z D12-C2 VYLÚČENÝ (inak by JSON kľúče stampu
// vyzerali ako telo): ten patrí výlučne D12-C1, ktorá na eliminated_by
// neplatí — absencia nesmie podložiť elimináciu.
func surfacePresenceBody(raw []byte) bool {
	if IsEmptyEvidence(raw) {
		return false
	}
	return len(normalizeTokens(string(raw))) > 0
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S1: GateReport/gateSurfaces/GateEvidenceIDs — voliteľný AbsenceUnflaggedRecorder seam; eliminated_by vetva prijíma IsCitableEmpty || IsAbsenceLike (absence klasifikácia nezávislá od empty flagu) a unflagged detekciu počíta cez recordAbsenceUnflagged; ostatné povrchy a D12-C1/E15 hranice nedotknuté)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S1 follow-up: absenceBackingVerdict helper — klasifikácia extracted z GateEvidenceIDs, gocyclo advisory späť pod prah (>15), správanie identické: surface check → IsCitableEmpty → IsAbsenceLike + recordAbsenceUnflagged)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
