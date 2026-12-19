package investigate

import (
	"testing"
)

// TestCanTransitionFullMatrix — 100 % matice: každá z 9×9 dvojíc (from,to)
// overená proti nezávislej kópii tabuľky (nezávisle od `transitions` mapy,
// aby sa neodhalili rovnaké chyby v teste aj v kóde).
func TestCanTransitionFullMatrix(t *testing.T) {
	legal := map[State]map[State]bool{
		StateNew:           {StateQueued: true, StateFailed: true, StateCanceled: true},
		StateQueued:        {StateInvestigating: true, StateStalled: true, StateFailed: true, StateCanceled: true},
		StateInvestigating: {StateVerifying: true, StateStalled: true, StateFailed: true, StateCanceled: true},
		StateVerifying:     {StateReported: true, StateStalled: true, StateFailed: true, StateCanceled: true},
		StateReported:      {StateClosed: true},
		StateStalled:       {StateQueued: true, StateFailed: true, StateCanceled: true},
		StateClosed:        {},
		StateFailed:        {},
		StateCanceled:      {},
	}
	for _, from := range allStates {
		for _, to := range allStates {
			want := legal[from][to]
			if got := CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s -> %s) = %v, want %v", from, to, got, want)
			}
		}
	}
}

// TestLegalTransitionsPositive — explicitné potvrdenie každej LEGÁLNEJ hrany
// z matice (dôkaz, že žiadna povolená dvojica nie je falošne zamietnutá).
func TestLegalTransitionsPositive(t *testing.T) {
	legalPairs := []struct{ from, to State }{
		{StateNew, StateQueued}, {StateNew, StateFailed}, {StateNew, StateCanceled},
		{StateQueued, StateInvestigating}, {StateQueued, StateStalled}, {StateQueued, StateFailed}, {StateQueued, StateCanceled},
		{StateInvestigating, StateVerifying}, {StateInvestigating, StateStalled}, {StateInvestigating, StateFailed}, {StateInvestigating, StateCanceled},
		{StateVerifying, StateReported}, {StateVerifying, StateStalled}, {StateVerifying, StateFailed}, {StateVerifying, StateCanceled},
		{StateReported, StateClosed},
		{StateStalled, StateQueued}, {StateStalled, StateFailed}, {StateStalled, StateCanceled},
	}
	for _, p := range legalPairs {
		if !CanTransition(p.from, p.to) {
			t.Errorf("pravoplatný LEGÁLNY prechod %s -> %s bol zamietnutý", p.from, p.to)
		}
		if err := CheckTransition(p.from, p.to); err != nil {
			t.Errorf("CheckTransition(%s -> %s) = %v, want nil", p.from, p.to, err)
		}
	}
}

// TestIllegalTransitionsRejected — reprezentatívne NELEGÁLNE dvojice: identita,
// preskok, návrat dozadu, oživenie terminálu.
func TestIllegalTransitionsRejected(t *testing.T) {
	illegal := []struct{ from, to State }{
		{StateNew, StateNew},
		{StateNew, StateVerifying},
		{StateQueued, StateNew},
		{StateVerifying, StateInvestigating},
		{StateReported, StateQueued},
		{StateReported, StateFailed},
		{StateClosed, StateQueued},
		{StateClosed, StateFailed},
		{StateFailed, StateQueued},
		{StateCanceled, StateInvestigating},
		{StateFailed, StateReported},
		{StateFailed, StateStalled},
		{StateCanceled, StateCanceled},
	}
	for _, c := range illegal {
		if CanTransition(c.from, c.to) {
			t.Errorf("nelegálny prechod %s -> %s nebol zamietnutý", c.from, c.to)
		}
		err := CheckTransition(c.from, c.to)
		if err == nil {
			t.Errorf("CheckTransition(%s -> %s) má vrátiť chybu", c.from, c.to)
		}
		var ie *ErrIllegalTransition
		if err == nil {
			continue
		}
		ie, ok := err.(*ErrIllegalTransition)
		if !ok {
			t.Errorf("CheckTransition(%s -> %s) vrátil %T, nie *ErrIllegalTransition", c.from, c.to, err)
			continue
		}
		if ie.From != c.from || ie.To != c.to {
			t.Errorf("ErrIllegalTransition{From=%s,To=%s}, want {%s,%s}", ie.From, ie.To, c.from, c.to)
		}
	}
}

// TestErrIllegalTransitionString — tvar Error() a polia nosiča.
func TestErrIllegalTransitionString(t *testing.T) {
	err := CheckTransition(StateNew, StateVerifying)
	ie, ok := err.(*ErrIllegalTransition)
	if !ok {
		t.Fatalf("očakávaná *ErrIllegalTransition, dostané %T", err)
	}
	if ie.From != StateNew || ie.To != StateVerifying {
		t.Errorf("polia: From=%s To=%s, want new/verifying", ie.From, ie.To)
	}
	if want := "illegal transition: new -> verifying"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if e := CheckTransition(StateQueued, StateInvestigating); e != nil {
		t.Errorf("CheckTransition(queued->investigating) = %v, want nil", e)
	}
}

// TestTerminal — terminálne {reported, failed, canceled}; closed=false,
// stalled=false (frozen spec l.50, explicitná oprava 000005:5).
func TestTerminal(t *testing.T) {
	cases := map[State]bool{
		StateReported:      true,
		StateFailed:        true,
		StateCanceled:      true,
		StateNew:           false,
		StateQueued:        false,
		StateInvestigating: false,
		StateVerifying:     false,
		StateClosed:        false,
		StateStalled:       false,
	}
	for s, want := range cases {
		if got := s.Terminal(); got != want {
			t.Errorf("%s.Terminal() = %v, want %v", s, got, want)
		}
	}
}

// TestTerminalStatesReachable — 100 % dosiahnuteľnosť terminálov z new
// (analóg AK „každá investigácia skončí v jednom z nich"): BFS nad legálnymi
// hranami dosiahne reported, failed aj canceled.
func TestTerminalStatesReachable(t *testing.T) {
	reach := map[State]bool{StateNew: true}
	stack := []State{StateNew}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, to := range allStates {
			if CanTransition(cur, to) && !reach[to] {
				reach[to] = true
				stack = append(stack, to)
			}
		}
	}
	for _, term := range []State{StateReported, StateFailed, StateCanceled} {
		if !reach[term] {
			t.Errorf("terminálny stav %s nie je dosiahnuteľný z new", term)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
