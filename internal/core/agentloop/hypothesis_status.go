// review finding — normalizácia hypothesis statusu patrí do core.
//
// PREČO: mapovanie modelového slovníka na E-06 CHECK množinu je politika, nie
// adaptér — kým žila v cmd/gnothective, core ju netestoval a každé rozšírenie
// slovníka (Q7 #204 survived, review finding #209 lowercase, review finding #218 ABANDONED)
// riskovalo tichý rozchod s perzistenciou. Funkcia je čistá (žiadne I/O, jediná
// závislosť je Logger seam), preto patrí do agentloop vedľa survivor aritmetiky,
// ktorá tie isté statusy číta — jediný zdroj slovníka pre obe strany.
package agentloop

import (
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// HypothesisStatusEliminated — E-06 DB status eliminovanej hypotézy (000007
// CHECK: PROVEN, ELIMINATED, UNRESOLVED). Alias na internú konštantu survivor
// aritmetiky: jeden literál, dva pohľady (aritmetika + perzistenčný slovník).
const HypothesisStatusEliminated = hypothesisStatusEliminated

// HypothesisStatusSurvivedInput — Q7 (B7): model môže survivora
// pomenovať "survived" (slovník survived|eliminated|proven). DB množina E-06
// SURVIVED nepozná — survivor status je ACTIVE (#209 D1), preto sa mapuje tam.
// Pomenované "Input", lebo ide o vstupný dialekt modelu, nie o DB hodnotu.
const HypothesisStatusSurvivedInput = "survived"

// NormalizeHypothesisStatus — status hypotézy → DB CHECK množina (000007 +
// 000034 + 000040). Porovnáva case-insensitive a bez okrajových medzier: prompt
// žiada lowercase active/eliminated/proven (prompt.go HYPOTHESIS DISCIPLINE),
// DB CHECK uppercase — case-sensitive switch zhodil každý modelový status do
// UNRESOLVED (review finding #209: 75/75 riadkov v demo DB). Mapovanie vlastní čisté
// jadro normalizeHypothesisStatusCore (review finding, D2): tú istú politiku
// volá aj survivor aritmetika PRED lifecycle vetvami — tento wrapper pridáva
// LEN WARN pre neznámu NEPRÁZNU hodnotu (konvencia normalizeRootCauseStatus:
// prázdny status nemá čo normalizovať — syntetizovaný report). CHECK tak
// nemôže padnúť.
func NormalizeHypothesisStatus(s string, log investigate.Logger) string {
	normalized, known := normalizeHypothesisStatusCore(s)
	if !known && strings.TrimSpace(s) != "" && log != nil {
		log.Warn("hypothesis_status_normalized", map[string]any{
			"from": s, "to": StatusUnresolved,
		})
	}
	return normalized
}

// normalizeHypothesisStatusCore — review finding (D2): čisté jadro
// normalizácie hypothesis statusu (bez Loggera) — jediný zdroj slovníka pre
// perzistenciu AJ survivor aritmetiku. ACTIVE → ACTIVE (survivor, vstup Q7
// #204); PROVEN → PROVEN; ELIMINATED_ALL (model ju môže použiť aj pri
// hypotéze) a ELIMINATED → ELIMINATED; UNRESOLVED → UNRESOLVED; survived
// (Q7 #204 B7 slovník) → ACTIVE (survivor); ABANDONED → ABANDONED (review finding #218
// nález 7, close hook + re-run/backfill čítajú ten istý stav); REJECTED_CLAIM
// (review finding #209 D3) → REJECTED_CLAIM; neznáma hodnota (aj prázdna) → UNRESOLVED.
// Druhý návrat `known` = vstup patril do známeho slovníka: perzistenčný wrapper
// podľa neho loguje WARN, survivor aritmetika podľa neho fail-closed rozlíši
// nekanonický status (review finding D1).
func normalizeHypothesisStatusCore(s string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(s))
	switch norm {
	case strings.ToLower(StatusActive), HypothesisStatusSurvivedInput:
		return StatusActive, true
	case strings.ToLower(StatusProven):
		return StatusProven, true
	case strings.ToLower(StatusEliminatedAll), strings.ToLower(HypothesisStatusEliminated):
		return HypothesisStatusEliminated, true
	case strings.ToLower(StatusRejectedClaim):
		// review finding #209 D3: claim zamietnutý citation gate — NIE hypotéza, ale
		// E-06 CHECK (000034) ho pozná; backfill/re-run ho nesmie zhodnotiť
		// na UNRESOLVED (to by ho vrátilo medzi survivors-adjacent stav).
		return StatusRejectedClaim, true
	case strings.ToLower(StatusAbandoned):
		// review finding #218 nález 7: ABANDONED je platný E-06 stav (migrácia 000040).
		// Bez tohto case by default vetva tichú zhodila riadok na UNRESOLVED
		// + WARN — presne ten regres, ktorý close hook nesmie vyrobiť pri
		// re-run/backfille report.json s ABANDONED hypotézou.
		return StatusAbandoned, true
	case strings.ToLower(StatusUnresolved):
		return StatusUnresolved, true
	default:
		return StatusUnresolved, false
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
