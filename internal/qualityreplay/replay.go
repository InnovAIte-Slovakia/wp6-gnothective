package qualityreplay

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// ReplayThreshold — prah citation gate pre replay. Produkcia ho číta z
// GNOT_CITATION_THRESHOLD (citation.LoadThreshold, default
// citation.DefaultThreshold = 0.95); replay ho PINUJE na produkčný default,
// pretože AK-1 vyžaduje determinizmus nezávislý od prostredia runnera.
// Zmena env prahu v produkcii je legitímna konfigurácia, nie vlastnosť
// korpusu — replay meria voči kanonickému prahu.
const ReplayThreshold = citation.DefaultThreshold

// ClaimReplay — verdikt jedného claimu (index = poradie v report.Claims).
type ClaimReplay struct {
	ClaimIndex int     `json:"claim_index"`
	Text       string  `json:"text"`
	Pass       bool    `json:"pass"`
	Reason     string  `json:"reason"`
	EvidenceID string  `json:"evidence_id"`
	Ratio      float64 `json:"ratio"`
}

// InvestigationReplay — replay jednej investigácie.
type InvestigationReplay struct {
	InvestigationID string `json:"investigation_id"`
	ClaimsTotal     int    `json:"claims_total"`
	ClaimsPass      int    `json:"claims_pass"`
	ClaimsFailed    int    `json:"claims_failed"`
	// PreGateClaimsTotal/Pass/Failed — populácia claimov PRED citation gate
	// (claims[], ktoré gate prepustil, ∪ rejected_claims[] a pre-#209 E-06
	// riadky so statusom REJECTED_CLAIM). M1a sa počíta z týchto počtov (issue
	// #207, note 7345 finding 1): post-gate populácia je tautologicky PASS,
	// lebo ApplyDowngrade odstráni zlyhané claimy ešte pred perzistenciou.
	PreGateClaimsTotal  int           `json:"pre_gate_claims_total"`
	PreGateClaimsPass   int           `json:"pre_gate_claims_pass"`
	PreGateClaimsFailed int           `json:"pre_gate_claims_failed"`
	Verdicts            []ClaimReplay `json:"verdicts"`
	// GateError — neprázdne = gate zlyhal (store chyba apod.); verdikty sa
	// potom nepočítajú ako PASS (fail-loud smer, nikdy tichý PASS).
	GateError string `json:"gate_error,omitempty"`
}

// ReplayResult — výsledok celého replayu (deterministické poradie: investigácie
// podľa ID, verdikty podľa indexu claimu; žiadne mapy).
type ReplayResult struct {
	CorpusDigest   string                `json:"corpus_digest"`
	Threshold      float64               `json:"threshold"`
	Investigations []InvestigationReplay `json:"investigations"`
	ClaimsTotal    int                   `json:"claims_total"`
	ClaimsPass     int                   `json:"claims_pass"`
	ClaimsFailed   int                   `json:"claims_failed"`
	// Pre-gate súčty (súčet per-investigácia polí vyššie) — vstup pre M1a.
	PreGateClaimsTotal  int `json:"pre_gate_claims_total"`
	PreGateClaimsPass   int `json:"pre_gate_claims_pass"`
	PreGateClaimsFailed int `json:"pre_gate_claims_failed"`
	GateErrorCount      int `json:"gate_error_count"`
}

// Replay spustí citation.Gate v produkčnej geometrii nad každou
// investigáciou korpusu (v poradí InvestigationID). Bez času, bez
// náhodnosti, bez iterácie máp — výstup je pre rovnaký korpus bajtovo rovnaký.
func (c *Corpus) Replay(ctx context.Context) (*ReplayResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("qualityreplay: nil context")
	}
	store := c.EvidenceStore()
	res := &ReplayResult{
		CorpusDigest:   c.Digest(),
		Threshold:      ReplayThreshold,
		Investigations: make([]InvestigationReplay, 0, len(c.Investigations)),
	}
	for _, inv := range c.Investigations {
		ir := replayInvestigation(ctx, inv, store)
		if ir.GateError != "" {
			res.GateErrorCount++
		}
		res.ClaimsTotal += ir.ClaimsTotal
		res.ClaimsPass += ir.ClaimsPass
		res.ClaimsFailed += ir.ClaimsFailed
		res.PreGateClaimsTotal += ir.PreGateClaimsTotal
		res.PreGateClaimsPass += ir.PreGateClaimsPass
		res.PreGateClaimsFailed += ir.PreGateClaimsFailed
		res.Investigations = append(res.Investigations, ir)
	}
	return res, nil
}

// replayInvestigation — gate replay jednej investigácie. Gate chyba =
// nedá sa validovať; claimy sa počítajú ako FAIL (konzervatívny smer, nikdy
// falošný PASS) a dôvod sa nesie v GateError.
func replayInvestigation(ctx context.Context, inv Investigation, store citation.EvidenceStore) InvestigationReplay {
	ir := InvestigationReplay{InvestigationID: inv.InvestigationID}
	postGate := inv.claims()
	preGate := preGateClaims(inv)
	ir.ClaimsTotal = len(postGate)
	ir.PreGateClaimsTotal = len(preGate)
	if inv.Report == nil {
		ir.GateError = "report_missing"
		ir.ClaimsFailed = ir.ClaimsTotal
		ir.PreGateClaimsFailed = ir.PreGateClaimsTotal
		return ir
	}
	verdicts, err := citation.Gate(ctx, inv.Report.Final, store, ReplayThreshold)
	if err != nil {
		ir.GateError = err.Error()
		ir.ClaimsFailed = ir.ClaimsTotal
		ir.PreGateClaimsFailed = ir.PreGateClaimsTotal
		return ir
	}
	ir.Verdicts = make([]ClaimReplay, 0, len(verdicts))
	for _, v := range verdicts {
		ir.Verdicts = append(ir.Verdicts, ClaimReplay{
			ClaimIndex: v.ClaimIndex,
			Text:       v.Text,
			Pass:       v.Pass,
			Reason:     v.Reason,
			EvidenceID: v.EvidenceID,
			Ratio:      v.Ratio,
		})
		if v.Pass {
			ir.ClaimsPass++
		} else {
			ir.ClaimsFailed++
		}
	}
	ir.fillPreGate(ctx, preGate, inv.Report.Final, store)
	return ir
}

// fillPreGate — pre-gate počty investigácie. Rovnaká dĺžka populácie znamená,
// že report nenesie žiadny odmietnutý claim (preGate je vždy claims[] ++
// rejected), takže pre-gate populácia == post-gate a gate sa NEpúšťa druhýkrát.
// Inak sa gate replayuje nad rekonštruovaným reportom (claims[] + rejected) v
// tej istej produkčnej geometrii; chyba store = všetky pre-gate claimy FAIL
// (konzervatívne, nikdy falošný PASS).
func (ir *InvestigationReplay) fillPreGate(ctx context.Context, preGate []agentloop.Claim, report agentloop.FinalReport, store citation.EvidenceStore) {
	if len(preGate) == len(report.Claims) {
		ir.PreGateClaimsPass = ir.ClaimsPass
		ir.PreGateClaimsFailed = ir.ClaimsFailed
		return
	}
	pass, failed, err := replayPreGate(ctx, preGate, report, store)
	ir.PreGateClaimsPass = pass
	ir.PreGateClaimsFailed = failed
	if err != nil && ir.GateError == "" {
		ir.GateError = "pre_gate: " + err.Error()
	}
}

// replayPreGate — gate beh nad rekonštruovanou pre-gate populáciou claimov;
// návrat (pass, fail, chyba store).
func replayPreGate(ctx context.Context, preGate []agentloop.Claim, report agentloop.FinalReport, store citation.EvidenceStore) (pass, failed int, err error) {
	reconstructed := report
	reconstructed.Claims = preGate
	verdicts, gateErr := citation.Gate(ctx, reconstructed, store, ReplayThreshold)
	if gateErr != nil {
		return 0, len(preGate), gateErr
	}
	for _, v := range verdicts {
		if v.Pass {
			pass++
		}
	}
	return pass, len(preGate) - pass, nil
}

// preGateClaims — populácia claimov PRED citation gate (M1a, note
// 7345 finding 1). Zdroje downgradovaných claimov (obe cesty, ktoré claim
// vyradia z claims[]):
//  1. report.json rejected_claims[] (review finding #209 D3) — citation gate FAIL alebo
//     fantómová demócia; text/evidence_ids/quoted_evidence sú zachované.
//  2. E-06 hypotéza so statusom REJECTED_CLAIM — pre-#209 dumpy ukladali ten
//     istý claim ako hypotézu; post-#209 ho nesie aj rejected_claims[], preto
//     dedup podľa (text, evidence_ids).
//
// Poradie: claims[], rejected_claims[], potom REJECTED_CLAIM riadky v poradí
// korpusu — deterministické, bez iterácie mapy do výstupu.
func preGateClaims(inv Investigation) []agentloop.Claim {
	if inv.Report == nil {
		return nil
	}
	claims := make([]agentloop.Claim, 0, len(inv.Report.Final.Claims)+len(inv.Report.Final.RejectedClaims))
	claims = append(claims, inv.Report.Final.Claims...)
	seen := make(map[string]bool, len(inv.Report.Final.RejectedClaims)+len(inv.Hypotheses))
	for _, h := range inv.Report.Final.RejectedClaims {
		seen[rejectedClaimKey(h.Text, h.EvidenceIDs)] = true
		claims = append(claims, agentloop.Claim{
			Text:           h.Text,
			EvidenceIDs:    h.EvidenceIDs,
			QuotedEvidence: h.QuotedEvidence,
		})
	}
	for _, h := range inv.Hypotheses {
		if h.Status != agentloop.StatusRejectedClaim {
			continue
		}
		key := rejectedClaimKey(h.Text, h.EvidenceIDs)
		if seen[key] {
			continue
		}
		seen[key] = true
		claims = append(claims, agentloop.Claim{
			Text:           h.Text,
			EvidenceIDs:    h.EvidenceIDs,
			QuotedEvidence: quotedStrings(h.QuotedEvidence),
		})
	}
	return claims
}

// rejectedClaimKey — dedup kľúč rekonštruovaného claimu: post-#209 report nesie
// ten istý odmietnutý claim v rejected_claims[] AJ v E-06 (REJECTED_CLAIM).
// Text aj evidence_ids sú súčasťou kľúča (dva rôzne claimy s rovnakým textom
// nespadnú pod seba, ak citujú iné dôkazy).
func rejectedClaimKey(text string, evidenceIDs []string) string {
	return text + "\x00" + strings.Join(evidenceIDs, ",")
}

// quotedStrings — jsonb quoted_evidence stĺpec (pole raw JSON hodnôt) na
// []string; ne-reťazcový element sa preskočí (nemá čo citovať), poradie sa
// zachováva.
func quotedStrings(raw []json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		var s string
		if err := json.Unmarshal(r, &s); err != nil {
			continue
		}
		out = append(out, s)
	}
	return out
}

// claims — claims report.json v poradí reportu (prázdne bez reportu).
func (inv Investigation) claims() []ClaimReplay {
	if inv.Report == nil {
		return nil
	}
	out := make([]ClaimReplay, 0, len(inv.Report.Final.Claims))
	for i, cl := range inv.Report.Final.Claims {
		out = append(out, ClaimReplay{ClaimIndex: i, Text: cl.Text})
	}
	return out
}

// InvestigationReplay — lookup replay výsledku podľa investigation_id
// (metríky ho potrebujú per-report; lineárny prieskum je pri 10² záznamoch
// lacnejší a deterministickejší než mapa v štruktúre výsledku).
func (r *ReplayResult) InvestigationReplay(id string) (InvestigationReplay, bool) {
	for _, ir := range r.Investigations {
		if ir.InvestigationID == id {
			return ir, true
		}
	}
	return InvestigationReplay{}, false
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
