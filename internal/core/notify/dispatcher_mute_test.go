package notify

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeMuteRuleMatcher — MuteRuleMatcher v pamäti (requirement, AK-2). Vracia
// nastavené pravidlo alebo nil; volania počítá (dôkaz, že match beží pred
// ListRules) a vie hlásiť chybu (fail-loud).
type fakeMuteRuleMatcher struct {
	rule  *domain.MuteRule
	err   error
	calls int
}

func (f *fakeMuteRuleMatcher) MatchMute(_ context.Context, _ domain.NotificationContext, _ time.Time) (*domain.MuteRule, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.rule, nil
}

// countingRules — RulesReader, ktorý zaznamená, ČI sa vôbec volal. Ak sa mute
// pravidlo uplatní, ListRules sa NEMUSÍ zavolať (mute má prednosť pred
// tier/cooldown bránou, dispatcher.go:156-169).
type countingRules struct {
	views []domain.NotificationRuleView
	calls int
}

func (c *countingRules) ListRules(context.Context, int32) ([]domain.NotificationRuleView, error) {
	c.calls++
	return c.views, nil
}

func strptr(s string) *string { return &s }

// TestDispatchMuteRulePrecedesTierCooldown — AK-2: aktívne mute pravidlo
// pasujúce na kontext skráti celý tok na jediné skipped_mute rozhodnutie
// (Sent=false) a tier/cooldown stage (ListRules → EvaluateRules → decide) sa
// KÔ NEMU dostane. Dôkaz: ListRules sa nevolal (calls == 0), aj keď pravidlo
// by inak matchlo a poslalo.
func TestDispatchMuteRulePrecedesTierCooldown(t *testing.T) {
	rules := &countingRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, "fallback@x"),
	}}
	mute := &fakeMuteRuleMatcher{rule: &domain.MuteRule{
		ID: "mute-1", Service: strptr("appA"), TTLHours: 24,
	}}
	m := &fakeMetrics{}
	d := NewDispatcher(Deps{
		Rules:     rules,
		MuteRules: mute,
		Metrics:   m,
		Now:       fixedNow,
	})
	// baseCtx má Services [appA, appB], MaxSeverity high → mute service=appA
	// matchne (wildcard-NULL: nenulová dimenzia = rovnosť).
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || dec[0].Sent || dec[0].Result != ResultSkippedMute {
		t.Fatalf("rozhodnutie = %+v, očakávam jediné skipped_mute (Sent=false)", dec)
	}
	if dec[0].RuleID != "mute-1" {
		t.Errorf("RuleID = %q, očakávam id mute pravidla", dec[0].RuleID)
	}
	if rules.calls != 0 {
		t.Errorf("ListRules volaný %d×; mute má prednosť pred tier/cooldown (E-12 stage sa nekoná)", rules.calls)
	}
	if !reflect.DeepEqual(m.routes, []string{ResultSkippedMute}) {
		t.Errorf("metriky = %v, očakávam [skipped_mute]", m.routes)
	}
}

// TestDispatchMuteRuleNoMatchUnchanged — žiadne mute pravidlo (MatchMute vracia
// nil): tok pokračuje nezmenený na E-12 routy (matched, sent). Byte-identické
// so súčasným stavom bez mute pravidiel.
func TestDispatchMuteRuleNoMatchUnchanged(t *testing.T) {
	rules := &countingRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, "fallback@x"),
	}}
	mute := &fakeMuteRuleMatcher{rule: nil} // žiadny match
	d := NewDispatcher(Deps{
		Rules:     rules,
		MuteRules: mute,
		Now:       fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
	})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || !dec[0].Sent || dec[0].Result != ResultMatched {
		t.Fatalf("bez matchu má poslať: %+v", dec)
	}
	if rules.calls != 1 {
		t.Errorf("ListRules volaný %d×, očakávam 1 (mute neprekryl tok)", rules.calls)
	}
	if !reflect.DeepEqual(dec[0].Recipients, []string{"X"}) {
		t.Errorf("príjemcovia = %v", dec[0].Recipients)
	}
}

// TestDispatchMuteRuleExpiredNoMute — expirované pravidlo (MatchMute vracia
// nil, lebo store/adapter by ho už nevrátil: expires_at < now) → mute sa
// neuplatní, notifikácia prejde. Enforcement rešpektuje window/TTL exspiráciu
// cez to, že matcher už nevráti pasujúce pravidlo.
func TestDispatchMuteRuleExpiredNoMute(t *testing.T) {
	rules := &countingRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, "fallback@x"),
	}}
	// Matcher simuluje expirované pravidlo: pre "starý" čas by matchlo, ale
	// fixedNow je po expirárii → vracia nil (adapter už pravidlo nevráti).
	mute := &fakeMuteRuleMatcher{rule: nil}
	d := NewDispatcher(Deps{
		Rules:     rules,
		MuteRules: mute,
		Now:       fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
	})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || !dec[0].Sent {
		t.Fatalf("expirované mute pravidlo nesmie utíšiť: %+v", dec)
	}
	if dec[0].Result != ResultMatched {
		t.Errorf("result = %q, očakávam matched (mute expirované)", dec[0].Result)
	}
}

// TestDispatchMuteRuleNilMatcherByteIdentical — nil matcher = žiadne mute
// pravidlo = súčasné správanie (guard, nie pád). Rovnaký výsledok ako dispatcher
// bez Deps.MuteRules.
func TestDispatchMuteRuleNilMatcherByteIdentical(t *testing.T) {
	rules := &countingRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, "fallback@x"),
	}}
	withNil := NewDispatcher(Deps{
		Rules:     rules,
		MuteRules: nil, // explicitne nil
		Now:       fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
	})
	without := NewDispatcher(Deps{
		Rules:     rules,
		Now:       fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
	})
	a, err1 := withNil.Dispatch(context.Background(), baseCtx())
	b, err2 := without.Dispatch(context.Background(), baseCtx())
	if err1 != nil || err2 != nil {
		t.Fatalf("Dispatch: %v / %v", err1, err2)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("nil matcher nie je byte-identický s absenciou:\n%+v\n%+v", a, b)
	}
	if len(a) != 1 || !a[0].Sent || a[0].Result != ResultMatched {
		t.Fatalf("nil matcher má ponechať súčasný tok: %+v", a)
	}
}

// TestDispatchMuteRuleErrorPropagates — chyba matchera sa šíri ako chyba
// (fail-loud, nie tichý výpadok: AK-2 je viazaný, tiché ignorovanie mutenia by
// bolo klamlivé).
func TestDispatchMuteRuleErrorPropagates(t *testing.T) {
	rules := &countingRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, "x"),
	}}
	mute := &fakeMuteRuleMatcher{err: errors.New("db down")}
	d := NewDispatcher(Deps{Rules: rules, MuteRules: mute, Now: fixedNow})
	if _, err := d.Dispatch(context.Background(), baseCtx()); err == nil {
		t.Fatal("chyba MuteRuleMatcher sa musí propagovať (fail-loud)")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
