package citation

// review finding — quote_does_not_support sa stáva VSTUPOM adjudikátora.
//
// review finding flag bol report-only (GateResult.QuoteSupportFlags); arm W1 ukázal, že
// report 52fae1c2 ostal PROVEN s poznámkou „review-only, no status impact",
// hoci deterministický check označil jeho claim za nepodložený citáciou.
// Tento súbor robí z flagu claim-scoped failure pre adjudikátor: claim s
// flagom = UNVERIFIED rola, teda blokuje PROVEN rovnako ako verifier failure
// (#267). Flagy samotné ostávajú v reporte (QuoteSupportFlags) ako forenzný
// záznam — mení sa len ich váha pre verdikt.
//
// Identita: QuoteSupportFlag.ClaimIndex je index do claims[] DRAFTU (gate bežal
// pred ApplyDowngrade, ktorý claims[] skracuje). Failure musí ukazovať na
// FINÁLNY claim, inak by adjudikátor čítal touch-set z iného claimu. Preto sa
// mapovanie robí cez claimIdentityHash (Stage A review finding): flag je platný len
// keď finálne claims[] nesú claim s rovnakým hashom; prepísaný/odstránený
// claim sa zahodí (bol prehodnotený v tomto gate behu).

import (
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// QuoteSupportVerifierFailures — prevedie quote-support flagy na claim-scoped
// failures s ClaimIndex do FINÁLNYCH claims[] (identita = SHA-256 obsahu
// claimu). Prázdny vstup = nil (zero-diff pre reporty bez flagov). Flag pre
// claim, ktorý v finálnych claims[] už nie je (downgrade/rewrite), sa zahodí.
func QuoteSupportVerifierFailures(flags []QuoteSupportFlag, gatedClaims, finalClaims []agentloop.Claim) []agentloop.VerifierCitationFailure {
	if len(flags) == 0 || len(gatedClaims) == 0 || len(finalClaims) == 0 {
		return nil
	}
	byHash := finalClaimIndexesByHash(finalClaims)
	out := make([]agentloop.VerifierCitationFailure, 0, len(flags))
	for _, flag := range flags {
		if flag.ClaimIndex < 0 || flag.ClaimIndex >= len(gatedClaims) {
			continue
		}
		finalIndex, ok := byHash[claimIdentityHash(gatedClaims[flag.ClaimIndex])]
		if !ok {
			continue
		}
		out = append(out, agentloop.VerifierCitationFailure{
			ClaimIndex: finalIndex,
			EvidenceID: flag.EvidenceID,
			Kind:       flag.Kind,
			Quote:      flag.Quote,
		})
	}
	return out
}

// finalClaimIndexesByHash — hash obsahu claimu → prvý index vo finálnych
// claims[]. Prvý výskyt (deterministické): duplicitné identické claimy sú
// nerozoznateľné, adjudikátor potrebuje jednu stabilnú stopu.
func finalClaimIndexesByHash(claims []agentloop.Claim) map[string]int {
	byHash := make(map[string]int, len(claims))
	for i := range claims {
		hash := claimIdentityHash(claims[i])
		if hash == "" {
			continue
		}
		if _, exists := byHash[hash]; !exists {
			byHash[hash] = i
		}
	}
	return byHash
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
