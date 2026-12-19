// Stall dôvody a oneskorenia retry (requirement F-301
// §2.3).
//
// ČISTÁ domain logika bez clocku, configu, store ani DB:
//   - StallReason enum = hodnoty DB CHECK investigation_stall_reason_check
//     (000005:25, migrácia 000033 pridala 'report_missing', 000039 pridala
//     'step_limit'),
//   - DelayFor(reason) = oneskorenie retry podľa dokumentovanej tabuľky,
//   - WithJitter(base, rng) = aplikácia ±20 % uniform jitteru
//     — jitter je záväzný, Nemotron S-26: rozbitie synchronnej thundering
//     herd pri hromadných stall/llm_unavailable).
//
// Determinizmus (pitfall note): WithJitter prijíma jitter func injekčne
// takže testy nasadia seed bez globálneho state a sú race-safe.
package investigate

import (
	crand "crypto/rand"
	"encoding/binary"
	"time"
)

// StallReason — klasifikovaný dôvod prečo investigácia uviazla (stalled/
// failed), priamo ako hodnota pre stĺpec stall_reason (DB CHECK
// investigation_stall_reason_check; 000005:25 + 000033 'report_missing' +
// 000039 'step_limit').
// Od triedenia retry rozhoduje, či a kedy retry má zmysel
// pred retry sa musí vedieť, či opätovný beh nemíňa peniaze/čas nadarmo.
type StallReason string

const (
	// StallReasonBudgetTokens — vyčerpaný token budget (E7).
	StallReasonBudgetTokens StallReason = "budget_tokens"
	// StallReasonBudgetWall — vyčerpaný wall-clock budget (hard 20 min).
	StallReasonBudgetWall StallReason = "budget_wall"
	// StallReasonBudgetCalls — vyčerpaný shared počet tool callov (default 50).
	StallReasonBudgetCalls StallReason = "budget_calls"
	// StallReasonStepLimit — vyčerpaný per-agent step limit (review finding
	// AK-1): po unifikácii LeadMaxSteps/TurnCap s GNOT_BUDGET_CALLS je to
	// VLASTNÝ dôvod, nie budget_calls — shared call pool nebol vyčerpaný,
	// zastavil per-agent guard alebo turn cap. Retryable ako budget_calls
	// (DelayFor 15 min, čerstvý budget resetuje počítadlá). Hodnota je
	// z migrácie 000039 (CHECK investigation_stall_reason_check rozšírený).
	StallReasonStepLimit StallReason = "step_limit"
	// StallReasonLLMUnavailable — model/endpoint neodpovedal (health-probe).
	StallReasonLLMUnavailable StallReason = "llm_unavailable"
	// StallReasonDatasourceUnavailable — Loki/Prom/k8s datasource down.
	StallReasonDatasourceUnavailable StallReason = "datasource_unavailable"
	// StallReasonProtocolError — model dodal nevalidný JSON po N repairoch.
	StallReasonProtocolError StallReason = "protocol_error"
	// StallReasonReportMissing — po closed neexistuje reportový riadok
	// (S-M3, review finding, AK-3): investigácia sa reklasifikuje na
	// failed, aby strata reportu neostala ticho v INFO logu. Hodnota je
	// z migrácie 000033 (CHECK investigation_stall_reason_check rozšírený);
	// nie je retryable — failed je terminálny a Recover ho neenumeruje.
	StallReasonReportMissing StallReason = "report_missing"
)

// delayProtocolError — oneskorenie retry pre protocol_error (rozhodnutie
// #101): 75 s namiesto pôvodných 5 min, aby sa aj s attempt capom 2 celý
// retry reťazec (3×75 s backoff + 3×~2 min beh ≈ 10,75 min) zmestil do
// 20-min p95 okna M3 exitu.
const delayProtocolError = 75 * time.Second

// DelayFor — oneskorenie do ďalšieho retry podľa klasifikovaného dôvodu:
//   - llm_unavailable          → 5 min (hneď po health-probe úspechu),
//   - datasource_unavailable   → 15 min,
//   - protocol_error           → 75 s (delayProtocolError; rozhodnutie #101:
//     3×75 s backoff + 3×~2 min beh ≈ 10,75 min < 20-min p95 okno M3 exitu,
//     aj s attempt capom 2),
//   - budget_tokens|budget_wall|budget_calls → 1 h,
//   - step_limit → 15 min (rozhodnutie ownera #217 note 7943: tabuľková 1 h
//     s jitterom držala blokáciu ~69 min, čo protirečilo zámeru rýchleho
//     odblokovania; NextRetryAt = now + WithJitter(DelayFor) s max ×1,2 preto
//     znamená efektívnu blokáciu ≤ ~18 min).
//
// Parita protocol_error s llm_unavailable z rozhodnutia #81/A je zrušená
// (rozhodnutie #101): protocol_error nie je infra výpadok, ale modelový
// output error s vysokou P(oprava pri retre), takže nižšia latencia retru
// zvyšuje Pravdepodobnosť dokončenia v okne.
//
// Neznámy dôvod (obrana: cudzia/NULL hodnota) vracia 1 h — konzervatívny
// default (zlý reason neotvorí lacný rýchly retry).
func DelayFor(reason StallReason) time.Duration {
	switch reason {
	case StallReasonLLMUnavailable:
		return 5 * time.Minute
	case StallReasonDatasourceUnavailable:
		return 15 * time.Minute
	case StallReasonProtocolError:
		return delayProtocolError
	case StallReasonStepLimit:
		return 15 * time.Minute
	default:
		// budget_tokens, budget_wall, budget_calls.
		return time.Hour
	}
}

// NonTransient — true pre stall dôvody, kde retry deterministicky opakuje
// ten istý osud (RC-E, CR-10(e)): token budget je per-attempt
// fresh guard, ktorý by na rovnakom workloade exhaustol znova (žiadny
// medzibeh neublíži) → retry je čisté pálenie tokenov (3×600K na cluster
// pred DLQ). budget_wall ostáva retryable (wall exhaustion môže ustúpiť pri
// nižšej LLM latencii), budget_calls aj step_limit tiež (čerstvý budget
// resetuje counter — deliberate semantics stall_classifier.go).
func (r StallReason) NonTransient() bool {
	return r == StallReasonBudgetTokens
}

// jitterFraction — rozsah jitteru ako zlomok základu: ±20 %.
const jitterFraction = 0.2

// WithJitter — vráti base ±20 % uniformnou perturbáciou: výsledok ∈
// [0.8·base, 1.2·base). Overenie: jitter() ∈ [0,1) dáva
// result = 0.8·base + 0.4·base·[0,1) = [0.8·base, 1.2·base).
//
// jitter je injekčný zdroj uniformnej premennej — testy nasadzujú
// deterministickú funkciu (race-safe, žiadny globálny rand). Nil znamená
// produkčný default: crypto/rand (gosec G404 blokuje math/rand; jitter nie
// je kryptografická potreba, ale jediný zdroj, ktorý gate akceptuje).
func WithJitter(base time.Duration, jitter func() float64) time.Duration {
	if jitter == nil {
		jitter = cryptoFloat64
	}
	if base < 0 {
		base = 0
	}
	b := float64(base)
	lo := b * (1.0 - jitterFraction)   // 0.8·base
	span := b * (2.0 * jitterFraction) // 0.4·base
	return time.Duration(lo + span*jitter())
}

// cryptoFloat64 — uniformná [0,1) z crypto/rand (8 bajtov → uint64, shift
// 11 bitov → 53-bit mantisa; malé FK koncentrácie sú pre jitter irelevantné).
func cryptoFloat64() float64 {
	var b [8]byte
	_, _ = crand.Read(b[:]) // chyba sa hlavne ignoruje degradáciu na 0 → dolná hranica 0.8·base (stále v platnom rozpätí); jitter nie je kryptografická potreba
	u := binary.LittleEndian.Uint64(b[:]) >> 11
	return float64(u) / (1 << 53)
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
