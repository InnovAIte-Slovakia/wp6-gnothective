package notify

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeRules — RulesReader v pamäti (žiadna DB).
type fakeRules struct {
	views []domain.NotificationRuleView
	err   error
}

func (f *fakeRules) ListRules(context.Context, int32) ([]domain.NotificationRuleView, error) {
	return f.views, f.err
}

// fakeSent — SentProvider v pamäti.
type fakeSent struct {
	records map[string]SentRecord
	err     error
}

func (f *fakeSent) LastSent(_ context.Context, ruleID, clusterID string) (SentRecord, error) {
	if f.err != nil {
		return SentRecord{}, f.err
	}
	return f.records[ruleID+"|"+clusterID], nil
}

// fakeMetrics — zachytí volania metrík.
type fakeMetrics struct {
	routes     []string
	recipients []int
	// tier/digest (requirement, decision record D8): dispatcher ich nevolá, ale seam
	// MetricsRecorder ich nesie — fake ich musí implementovať, inak by
	// nezodpovedal rozhraniu.
	tiers         []string
	digestEntries []int
	links         []string
}

func (f *fakeMetrics) Route(result string)  { f.routes = append(f.routes, result) }
func (f *fakeMetrics) Recipients(count int) { f.recipients = append(f.recipients, count) }

func (f *fakeMetrics) Tier(tier, result string) { f.tiers = append(f.tiers, tier+"/"+result) }

func (f *fakeMetrics) DigestEntries(count int) { f.digestEntries = append(f.digestEntries, count) }

// Link — dispatcher odkazové metriky neemituje; fake musí metódu niesť,
// inak by nezodpovedal rozhraniu (#359).
func (f *fakeMetrics) Link(kind string) { f.links = append(f.links, kind) }

func view(id, match string, mute, minInterval int, target string) domain.NotificationRuleView {
	return domain.NotificationRuleView{
		ID: id, Match: []byte(match), Channel: "email", Target: target,
		Template: "tpl", MuteWindow: mute, MinInterval: minInterval,
	}
}

func fixedNow() time.Time { return time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC) }

func TestDispatchMatched(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, "fallback@x"),
	}}
	d := NewDispatcher(Deps{
		Rules:     rules,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
		Now:       fixedNow,
	})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || !dec[0].Sent || dec[0].Result != ResultMatched {
		t.Fatalf("rozhodnutie = %+v", dec)
	}
	if !reflect.DeepEqual(dec[0].Recipients, []string{"X"}) {
		t.Fatalf("príjemcovia = %v", dec[0].Recipients)
	}
}

func TestDispatchNoRule(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"critical"}`, 0, 0, "x"),
	}}
	m := &fakeMetrics{}
	d := NewDispatcher(Deps{Rules: rules, Metrics: m, Now: fixedNow})
	dec, err := d.Dispatch(context.Background(), baseCtx()) // baseCtx má high
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 0 {
		t.Fatalf("chcem 0 rozhodnutí, dostal %+v", dec)
	}
	if !reflect.DeepEqual(m.routes, []string{ResultNoRule}) {
		t.Fatalf("metriky = %v, chcem [no_rule]", m.routes)
	}
}

func TestDispatchSkippedMute(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 3600, 0, "x"),
	}}
	sent := &fakeSent{records: map[string]SentRecord{
		"r1|cl-1": {RuleID: "r1", ClusterID: "cl-1", LastSentAt: fixedNow().Add(-10 * time.Minute)},
	}}
	m := &fakeMetrics{}
	d := NewDispatcher(Deps{Rules: rules, Sent: sent, Metrics: m, Now: fixedNow})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || dec[0].Sent || dec[0].Result != ResultSkippedMute {
		t.Fatalf("mute skip = %+v", dec)
	}
	if !reflect.DeepEqual(m.routes, []string{ResultSkippedMute}) {
		t.Fatalf("metriky = %v, chcem [skipped_mute]", m.routes)
	}
}

func TestDispatchSkippedInterval(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 600, "x"),
	}}
	sent := &fakeSent{records: map[string]SentRecord{
		"r1|cl-1": {RuleID: "r1", ClusterID: "cl-1", LastSentAt: fixedNow().Add(-60 * time.Second)},
	}}
	m := &fakeMetrics{}
	d := NewDispatcher(Deps{Rules: rules, Sent: sent, Metrics: m, Now: fixedNow})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || dec[0].Sent || dec[0].Result != ResultSkippedInterval {
		t.Fatalf("interval skip = %+v", dec)
	}
	if !reflect.DeepEqual(m.routes, []string{ResultSkippedInterval}) {
		t.Fatalf("metriky = %v, chcem [skipped_interval]", m.routes)
	}
}

func TestDispatchWindowExpiredSends(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 3600, 600, "x"),
	}}
	// 2 h dozadu → obe okná vypršali → send.
	sent := &fakeSent{records: map[string]SentRecord{
		"r1|cl-1": {RuleID: "r1", ClusterID: "cl-1", LastSentAt: fixedNow().Add(-2 * time.Hour)},
	}}
	d := NewDispatcher(Deps{
		Rules: rules, Sent: sent, Now: fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
	})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(dec) != 1 || !dec[0].Sent || dec[0].Result != ResultMatched {
		t.Fatalf("po okne má poslať: %+v", dec)
	}
}

func TestDispatchIntervalUsesRetryWhenNoSent(t *testing.T) {
	// pitfall note: retry záznam (sent_at NULL) je tiež aktivita okna.
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 600, "x"),
	}}
	sent := &fakeSent{records: map[string]SentRecord{
		"r1|cl-1": {RuleID: "r1", ClusterID: "cl-1", LastRetryAt: fixedNow().Add(-30 * time.Second)},
	}}
	d := NewDispatcher(Deps{Rules: rules, Sent: sent, Now: fixedNow})
	dec, _ := d.Dispatch(context.Background(), baseCtx())
	if dec[0].Result != ResultSkippedInterval {
		t.Fatalf("retry má držať interval: %+v", dec)
	}
}

func TestDispatchNoTargetSkip(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 0, 0, ""), // prázdny target
	}}
	m := &fakeMetrics{}
	d := NewDispatcher(Deps{Rules: rules, Metrics: m, Now: fixedNow})
	dec, _ := d.Dispatch(context.Background(), domain.NotificationContext{
		MaxSeverity: domain.SeverityHigh,
		Services:    []string{"unmapped"},
	})
	if len(dec) != 1 || dec[0].Sent || dec[0].Result != ResultSkippedNoTarget {
		t.Fatalf("no-target skip = %+v", dec)
	}
	if !reflect.DeepEqual(m.routes, []string{ResultSkippedNoTarget}) {
		t.Fatalf("metriky = %v", m.routes)
	}
}

func TestDispatchMetricsRecipientsHistogram(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"wildcard":true}`, 0, 0, "fallback@x"),
	}}
	m := &fakeMetrics{}
	d := NewDispatcher(Deps{
		Rules: rules, Metrics: m, Now: fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X", "appB": "Y"}},
	})
	ctx := baseCtx()
	ctx.Services = []string{"appA", "appB"}
	ctx.MemberCategories = nil
	if _, err := d.Dispatch(context.Background(), ctx); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(m.recipients) == 0 || m.recipients[0] != 2 {
		t.Fatalf("histogram príjemcov = %v, chcem prvý 2 (X,Y)", m.recipients)
	}
}

func TestDispatchNilRulesIsNoop(t *testing.T) {
	d := NewDispatcher(Deps{})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil || dec != nil {
		t.Fatalf("nil Rules má byť no-op: %v %v", dec, err)
	}
}

func TestDispatchRulesErrorPropagates(t *testing.T) {
	d := NewDispatcher(Deps{Rules: &fakeRules{err: errors.New("boom")}})
	if _, err := d.Dispatch(context.Background(), baseCtx()); err == nil {
		t.Fatal("chyba Rules sa musí propagovať (fail-loud)")
	}
}

func TestDispatchUnknownDimFailsLoud(t *testing.T) {
	d := NewDispatcher(Deps{Rules: &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"bogus":"x"}`, 0, 0, "t"),
	}}})
	if _, err := d.Dispatch(context.Background(), baseCtx()); err == nil {
		t.Fatal("neznáma dimenzia musí zhodiť Dispatch (AK-501-1)")
	}
}

func TestDispatchSentProviderErrorIsBestEffort(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{view("r1", `{"severity":"high"}`, 3600, 600, "t")}}
	d := NewDispatcher(Deps{
		Rules: rules, Sent: &fakeSent{err: errors.New("db down")}, Now: fixedNow,
		Authority: AuthorityConfig{ServiceOwners: map[string]string{"appA": "X"}},
	})
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil {
		t.Fatalf("chyba histórie nesmie zhodiť dispatch: %v", err)
	}
	if !dec[0].Sent {
		t.Fatalf("bez histórie sa má poslať: %+v", dec[0])
	}
}

func TestNoopDispatcher(t *testing.T) {
	var d Dispatcher = NoopDispatcher{}
	dec, err := d.Dispatch(context.Background(), baseCtx())
	if err != nil || dec != nil {
		t.Fatalf("noop = nil/nil, dostal %v/%v", dec, err)
	}
}

func TestDispatcherDeterministic(t *testing.T) {
	rules := &fakeRules{views: []domain.NotificationRuleView{
		view("r1", `{"severity":"high"}`, 3600, 600, "fallback@x"),
	}}
	sent := &fakeSent{records: map[string]SentRecord{
		"r1|cl-1": {RuleID: "r1", ClusterID: "cl-1", LastSentAt: fixedNow().Add(-10 * time.Minute)},
	}}
	d := NewDispatcher(Deps{Rules: rules, Sent: sent, Now: fixedNow})
	a, _ := d.Dispatch(context.Background(), baseCtx())
	b, _ := d.Dispatch(context.Background(), baseCtx())
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("dispatch nie je deterministický:\n%+v\n%+v", a, b)
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: fakeMetrics implementuje rozšírený MetricsRecorder seam — Tier/DigestEntries)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: fakeMetrics implementuje Link(kind) — rozhranie MetricsRecorder rozšírené o odkazovú metriku)
// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
