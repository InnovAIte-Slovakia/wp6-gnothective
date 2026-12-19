package citation

// review finding — citačné zlyhania gate viazané na IDENTITU CLAIMU.
//
// Problém (W2, build 8bdf074): 5 z 13 reportov UNRESOLVED s dôvodom
// `citation_failures_block_proven`, pričom failure string odkazoval na
// `evidence_id`, ktorý v záverečných `claims[]` už nie je. Mechanika: gate
// beží nad DRAFTOM reportu, ApplyDowngrade odstráni FAIL claim z claims[]
// (rozhodovacia vetva → rejected_claims[], okrajová → drop), ale survivor
// recompute dostal failure zoznam VŠETKÝCH gate FAIL verdiktov — vrátane
// claimov, ktoré v uloženom reporte už nie sú. Verdikt tak nebol
// re-konštruovateľný z uložených dát (porušenie invariantu „verdikt musí byť
// re-konštruovateľný z uloženého dát").
//
// Fix: failure nesie identitu claimu — `ClaimIndex` + `ClaimHash` (SHA-256
// kanonického tvaru claimu: text, evidence_ids, derived_from,
// quoted_evidence) — a `EvidenceID` ostáva LEN diagnostika, nikdy kľúč.
// Liveness pravidlo (`LiveClaimFailures`): failure je platný IBA keď finálne
// `claims[]` nesú na tom istom indexe claim s ROVNAKÝM hashom. Taký failure je
// deterministicky re-konštruovateľný z uloženého reportu (gate je čistý kód
// nad claimom + Evidence Store). Neexistujúci index, prepísaný text, zmenený
// citovaný dôkaz alebo zmenené quoted_evidence = claim bol prepísaný →
// failure sa ZAHODÍ a claim sa prehodnotí (gate beží nad aktuálnym draftom);
// žiadny blind flip — status určuje až recompute adjudikátora nad podloženými
// claimami (PASS claim nesie overený quote).
//
// Žiadny nový status, žiadny nový turn, žiadna zmena promptu: ide o čistú
// dátovú väzbu failure → claim identita + prune pred verdiktom.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// ClaimCitationFailure — jedno citačné zlyhanie gate viazané na identitu
// claimu. ClaimIndex + ClaimHash tvoria identitu (index + hash obsahu claimu);
// EvidenceID/Detail sú diagnostika (snapshot, nie kľúč).
type ClaimCitationFailure struct {
	// ClaimIndex — index do claims[] DRAFTU, nad ktorým gate bežal.
	ClaimIndex int
	// ClaimHash — SHA-256 (16 hex) kanonického tvaru claimu pri gate čase:
	// text + evidence_ids + derived_from + quoted_evidence. Zhoda s finálnym
	// claimom na tom istom indexe = failure je platný (re-konštruovateľný).
	ClaimHash string
	// EvidenceID — snapshot priestupného/chybajúceho evidence_id (diagnostika
	// do Detail; NIE identita failure).
	EvidenceID string
	// Reason — gate reason marker (evidence_not_found, excerpt_mismatch, …).
	Reason string
	// Detail — čitateľný popis zlyhania (Verdict.Detail v čase gate).
	Detail string
	// ClaimText — text claimu v čase gate (verdict_reason segment).
	ClaimText string
}

// claimIdentityPayload — kanonický tvar claimu pre identitu failure. Polia sú
// presne tie, ktoré vstupujú do claim gate rozhodnutia; poradie je fixné
// (struct), takže hash je deterministický.
type claimIdentityPayload struct {
	Text           string   `json:"text"`
	EvidenceIDs    []string `json:"evidence_ids,omitempty"`
	DerivedFrom    []string `json:"derived_from,omitempty"`
	QuotedEvidence []string `json:"quoted_evidence,omitempty"`
}

// claimIdentityHash — stabilný hash identity claimu (16 hex znakov SHA-256).
// json.Marshal nad structom nemôže zlyhať pre tieto typy; fail-safe prázdny
// hash znamená „identita neznáma" → failure sa nikdy nevyhodnotí ako live.
func claimIdentityHash(cl agentloop.Claim) string {
	raw, err := json.Marshal(claimIdentityPayload{
		Text:           cl.Text,
		EvidenceIDs:    cl.EvidenceIDs,
		DerivedFrom:    cl.DerivedFrom,
		QuotedEvidence: cl.QuotedEvidence,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// ClaimFailures — z gate verdiktov (FAIL) + claimov, nad ktorými gate bežal,
// postaví failures viazané na identitu claimu. PASS verdikty sa preskakujú;
// failure pre ClaimIndex mimo gatedClaims nesie prázdny hash (nikdy live).
func ClaimFailures(verdicts []Verdict, gatedClaims []agentloop.Claim) []ClaimCitationFailure {
	out := make([]ClaimCitationFailure, 0)
	for _, v := range verdicts {
		if v.Pass {
			continue
		}
		f := ClaimCitationFailure{
			ClaimIndex: v.ClaimIndex,
			EvidenceID: v.EvidenceID,
			Reason:     v.Reason,
			Detail:     v.Detail(),
		}
		if v.ClaimIndex >= 0 && v.ClaimIndex < len(gatedClaims) {
			f.ClaimHash = claimIdentityHash(gatedClaims[v.ClaimIndex])
			f.ClaimText = gatedClaims[v.ClaimIndex].Text
		}
		out = append(out, f)
	}
	return out
}

// LiveClaimFailures — ponechá iba failures, ktorých identita (ClaimIndex +
// ClaimHash) existuje vo FINÁLNYCH claims[] reportu. Failures pre claimy,
// ktoré gate odmietol a ApplyDowngrade ich odstránil (rejected_claims[]/drop),
// alebo ktoré model prepísal (zmenený text/dôkaz/quote → iný hash), sa
// ZAHODIA — verdikt sa počíta len z failure-ov re-konštruovateľných z
// uloženého reportu. Claim so zmeneným citovaným dôkazom sa prehodnotil v
// tomto gate behu; jeho aktuálny verdikt je autoritatívny.
func LiveClaimFailures(failures []ClaimCitationFailure, finalClaims []agentloop.Claim) []ClaimCitationFailure {
	out := make([]ClaimCitationFailure, 0, len(failures))
	for _, f := range failures {
		if f.ClaimHash == "" || f.ClaimIndex < 0 || f.ClaimIndex >= len(finalClaims) {
			continue
		}
		if claimIdentityHash(finalClaims[f.ClaimIndex]) != f.ClaimHash {
			continue
		}
		out = append(out, f)
	}
	return out
}

// ClaimFailureDetails — detail stringy live failures pre
// AdjudicationInput.CitationFailures (agentloop ostáva bez novej závislosti —
// identita sa vyhodnocuje tu, adjudikátor dostáva len platné failures).
func ClaimFailureDetails(failures []ClaimCitationFailure) []string {
	out := make([]string, 0, len(failures))
	for _, f := range failures {
		out = append(out, f.Detail)
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
