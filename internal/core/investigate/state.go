// Package investigate — stavový stroj vyšetrovacieho orchestratora (requirement
// F-301, §2.3).
//
// Tento balík je ČISTÉ core domain jadro: nedefinuje žiadny store, DB,
// config ani cmd wiring (§4.5). Importuje výlučne stdlib. Stavové
// hodnoty, oneskorenia retry, JSON payload-y investigation_event a seam-y
// (Executor, StallClassifier, TriggerPolicy) sú hodnotové rozhrania;
// ich adaptéry (store, agent loop, triage.AntiRedundancyGate) nasadzuje
// až kompozičný koreň cmd/gnothective v neskorších krokoch (Step 3+).
//
// Stavový priestor je doslovne z DB CHECK 000005:22–25:
//
//	state IN ('new','queued','investigating','verifying','reported',
//	         'closed','stalled','failed','canceled')  -- lowercase
//	stall_reason IN ('budget_tokens','budget_wall','budget_calls',
//	         'step_limit','llm_unavailable','datasource_unavailable',
//	         'protocol_error','report_missing')
//	         -- 000033 (report_missing, S-M3 #199) + 000039 (step_limit, #217)
//
// Terminálne stavy (frozen spec l.50): {reported, failed
// canceled}. `closed` je housekeeping prechod po reported a NIE je
// terminálny. 000005:5 SQL komentár tvrdiaci, že terminálny zahŕňa
// `stalled`, je CHYBA — neprenáša sa sem; stall je ne-terminálny, retryable.
package investigate

// State — stav investigácie v stavovom stroji requirement. Hodnota je kanonický
// lowercase reťazec zhodný s DB CHECK 000005:23, takže sa dá priamo ukladať
// do stĺpca state bez konverzie (store adaptér v Step 3).
type State string

const (
	StateNew           State = "new"
	StateQueued        State = "queued"
	StateInvestigating State = "investigating"
	StateVerifying     State = "verifying"
	StateReported      State = "reported"
	StateClosed        State = "closed"
	StateStalled       State = "stalled"
	StateFailed        State = "failed"
	StateCanceled      State = "canceled"
)

// transitions — matica LEGÁLNYCH prechodov (frozen spec l.52–60). from→to
// je povolený práve vtedy, keď to ∈ transitions[from]. Všetky ostatné dvojice
// (vrátane identity from==to a tranzitívnych skokov) sú nelegálne.
var transitions = map[State]map[State]bool{
	StateNew: { // new → queued | failed | canceled
		StateQueued:   true,
		StateFailed:   true,
		StateCanceled: true,
	},
	StateQueued: { // queued → investigating | stalled | failed | canceled
		StateInvestigating: true,
		StateStalled:       true,
		StateFailed:        true,
		StateCanceled:      true,
	},
	StateInvestigating: { // investigating → verifying | stalled | failed | canceled
		StateVerifying: true,
		StateStalled:   true,
		StateFailed:    true,
		StateCanceled:  true,
	},
	StateVerifying: { // verifying → reported | stalled | failed | canceled
		StateReported: true,
		StateStalled:  true,
		StateFailed:   true,
		StateCanceled: true,
	},
	StateReported: { // reported → closed (housekeeping)
		StateClosed: true,
	},
	StateStalled: { // stalled → queued (retry ≤ attempt max) | failed | canceled
		StateQueued:   true,
		StateFailed:   true,
		StateCanceled: true,
	},
	// StateClosed, StateFailed, StateCanceled — prázdne (sink):
	// z terminálnych/housekeeping stavov niet ďalšieho LEGÁLNEHO prechodu.
}

// CanTransition — či je prechod from→to povolený maticou. Neznámy from/to
// (napr. cudzia hodnota z DB, ktorej sa nedarí namapovať) vracia false —
// defenzívny default, nie panic.
func CanTransition(from, to State) bool {
	tos, ok := transitions[from]
	if !ok {
		return false
	}
	return tos[to]
}

// Terminal — true pre terminálne stavy {reported, failed, canceled}
// (frozen spec l.50 +: „každá investigácia skončí v jednom z
// nich"). closed je false (housekeeping po reported, nie koniec práce) a
// stalled je false (ne-terminálny, retryable) — zámerne NIE podľa chybného
// 000005:5 SQL komentára.
func (s State) Terminal() bool {
	switch s {
	case StateReported, StateFailed, StateCanceled:
		return true
	default:
		return false
	}
}

// ErrIllegalTransition — typizovaná chyba zamietnutého prechodu z→k. Nesie
// obe strany pre štruktúrovaný záznam (manager v Step 3); manager ju použije
// ako carrier pre WARN/ERROR log aj pre ďalšie spracovanie.
type ErrIllegalTransition struct {
	From State
	To   State
}

// Error — reťazcová reprezentácia (bez balíka fmt, čisté core).
func (e *ErrIllegalTransition) Error() string {
	return "illegal transition: " + string(e.From) + " -> " + string(e.To)
}

// CheckTransition — overí prechod a vráti *ErrIllegalTransition pri zamietnutí,
// inak nil. Ekvivalent CanTransition s nosičom chyby pre priame použitie
// managerom (avoid = if err := CheckTransition(...); err != nil { ... }).
func CheckTransition(from, to State) error {
	if CanTransition(from, to) {
		return nil
	}
	return &ErrIllegalTransition{From: from, To: to}
}

// allStates — úplný zoznam stavov na enumeráciu v testoch (100 % matrix +
// dosiahnuteľnosť terminálov). Neexportovaný pomocný zoznam.
var allStates = []State{
	StateNew,
	StateQueued,
	StateInvestigating,
	StateVerifying,
	StateReported,
	StateClosed,
	StateStalled,
	StateFailed,
	StateCanceled,
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
