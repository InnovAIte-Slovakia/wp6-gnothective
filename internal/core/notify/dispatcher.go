package notify

import (
	"context"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Dispatcher — seam notifikačnej vrstvy (requirement, AK-501-4). Rozhoduje KAM a ČI
// sa notifikácia pošle (routing + enforcement), NIE odosielanie (SMTP/outbox
// je requirement). Montuje ho cmd/gnothective; nil je platný (WARN, nie pád —
// CapacityNotifier vzor, triage/supervisor.go:112).
type Dispatcher interface {
	// Dispatch — vyhodnotí pravidlá nad kontextom kopy a vráti rozhodnutia
	// (routing + príjemcovia + enforcement skip).
	Dispatch(ctx context.Context, nctx domain.NotificationContext) ([]RoutingDecision, error)
}

// Result — výsledok jedného pravidla (match dimenzia metriky notify_route_total).
const (
	ResultMatched         = "matched"
	ResultSkippedMute     = "skipped_mute"
	ResultSkippedInterval = "skipped_interval"
	ResultNoRule          = "no_rule"
	ResultSkippedNoTarget = "skipped_no_target"
)

// RoutingDecision — rozhodnutie o jednom pravidle. Sent=false znamená skip
// (Result vysvetľuje prečo) — volajúci NESMIE skipnutý rozhodnutie odoslať.
type RoutingDecision struct {
	RuleID       string
	Channel      string
	Template     string
	Recipients   []string
	MultiService bool
	MuteWindow   int
	MinInterval  int
	// Sent — false = enforcement skip (Result != matched).
	Sent   bool
	Result string
}

// RulesReader — zdroj E-12 pravidiel (store adapter v cmd; core neimportuje
// store — vrstvenie §4.5).
type RulesReader interface {
	ListRules(ctx context.Context, limit int32) ([]domain.NotificationRuleView, error)
}

// MuteRuleMatcher — config-layer mute pravidlá (requirement
// decision record). Store adapter v cmd; core neimportuje store (§4.5).
// Nil = žiadne mute pravidlo (enforcement sa neuplatní, správanie byte-identické
// so súčasným stavom — guard, nie pád, CapacityNotifier vzor).
//
// Match na nctx dimenzie service/flow/severity + aktuálny čas voči window/TTL,
// rovnaká wildcard-NULL semantika ako store.MuteRuleRepository.IsMuted:
// nulová dimenzia pravidla matchne ľubovoľnú hodnotu vstupu, nenulová matchne
// rovnosť. Severity dimenzia sa porovnáva EXACT voči ctx.MaxSeverity (rovnaká
// sémantika ako MatchRule/rules.go:311 — severity trieda kopy sa porovnáva
// voči maximu členov; aby pravidlo severity=high matchlo, MaxSeverity kopy
// musí byť presne "high").
type MuteRuleMatcher interface {
	// MatchMute — nájde aktívne mute pravidlo pasujúce na kontext kopy + now.
	// Návrat: pasujúce pravidlo (pre logging/enforcement) alebo nil = nič
	// neutíšené (rovnaká sémantika ako SentProvider: chýbajúce pravidlo nie je
	// chyba, je to „mute sa neuplatní").
	MatchMute(ctx context.Context, nctx domain.NotificationContext, now time.Time) (*domain.MuteRule, error)
}

// SentRecord — posledný záznam E-13 pre pravidlo+kopu (enforcement vstup).
type SentRecord struct {
	RuleID    string
	ClusterID string
	// LastSentAt — čas posledného ÚSPEŠNÉHO odoslania; nulová hodnota =
	// žiadna história.
	LastSentAt time.Time
	// LastRetryAt — čas posledného pokusu (retry), ak existuje.
	LastRetryAt time.Time
}

// SentProvider — čítanie histórie odoslaní (E-13) pre enforcement. Store
// adapter v cmd; nil provider = bez histórie (mute/interval sa neuplatnia,
// dokumentovaný gap).
type SentProvider interface {
	// LastSent(ctx, ruleID, clusterID) — posledný záznam pravidla+kopy.
	// Nenájdené = zero SentRecord, nil error.
	LastSent(ctx context.Context, ruleID, clusterID string) (SentRecord, error)
}

// MetricsRecorder — business metriky notify (core seam, otel adaptér v cmd;
// vzor investigate/metrics.go:6). Nil = no-op.
type MetricsRecorder interface {
	// Route — inkrementácia gnothective_notify_route_total{result}.
	Route(result string)
	// Recipients — histogram gnothective_notify_recipients (počet príjemcov).
	Recipients(count int)
	// Tier — inkrementácia gnothective_notify_tier_total{tier,result}
	// (requirement, decision record D8). `tier` aj `result` sú hodnoty z Tier*/
	// Result* konštánt tier.go — OBA bounded, žiadne cluster ID v labeloch.
	Tier(tier, result string)
	// DigestEntries — histogram gnothective_notify_digest_entries (počet
	// záznamov jedného denného digestu, unit "1"; requirement). Volá sa pri
	// KAŽDOM behu agregátu vrátane prázdneho — prázdny digest je merateľný
	// stav, nie ticho (deň-mark sa pritom NErobí, ADR rev. 1 D11).
	DigestEntries(count int)
	// Link — inkrementácia gnothective_notify_links_total{kind} (#359):
	// každý emitovaný priamy GUI odkaz notifikačného obsahu. `kind` je
	// bounded hodnota z LinkKind* slovníka (links.go) — problem |
	// investigation | review_queue | evidence; nikdy URL ani ID (kardinalita
	// nesmie rásť s počtom investigácií, §2.8).
	Link(kind string)
}

// Deps — závislosti dispatcherа. Rules a Authority sú povinné pre reálny
// routing; Sent a Metrics sú voliteľné (nil = bez histórie/metrík).
type Deps struct {
	Rules RulesReader
	// MuteRules — config-layer mute pravidlá (requirement, AK-2): kontrola pred
	// tier/cooldown bránou. Nil = žiadne mute pravidlo = súčasné
	// správanie (byte-identické, guard nižšie).
	MuteRules MuteRuleMatcher
	Sent      SentProvider
	Authority AuthorityConfig
	Metrics   MetricsRecorder
	// RulesLimit — strop čítania E-12 (default 500).
	RulesLimit int32
	// Now — injektovateľný zdroj času (deterministické testy enforcement).
	Now func() time.Time
}

// dispatcher — deterministická implementácia Dispatcher.
type dispatcher struct {
	deps Deps
}

// NewDispatcher — vytvorí dispatcher; nil Rules → no-op (žiadne pravidlá,
// žiadny pád).
func NewDispatcher(deps Deps) Dispatcher {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.RulesLimit <= 0 {
		deps.RulesLimit = 500
	}
	return &dispatcher{deps: deps}
}

// Dispatch — vyhodnotí pravidlá a aplikuje enforcement (mute_window,
// min_interval) deterministicky podľa E-13 histórie (AK-501-3).
func (d *dispatcher) Dispatch(ctx context.Context, nctx domain.NotificationContext) ([]RoutingDecision, error) {
	if d.deps.Rules == nil {
		return nil, nil
	}
	// AK-2: config-layer mute pravidlo (requirement) má prednosť pred tier/cooldown
	// bránou (— mute windows majú prednosť pred cooldownmi). Kontrola
	// beží EŠTE pred načítaním E-12 pravidiel a enforcementSkip: ak trieda alertov
	// spadá pod aktívne mute pravidlo, notifikácia sa preskočí celá a tier/cooldown
	// stage sa k nej nedostane. Guard: nil matcher ALEBO žiadny match = súčasný
	// tok (byte-identický); match = jediné skipped_mute rozhodnutie (Sent=false).
	// Chyba matchera sa šíri ako chyba (fail-loud, rovnako ako ListRules — AK-2 je
	// viazaný, tichý výpadok mutenia by bol klamlivý).
	if d.deps.MuteRules != nil {
		matched, err := d.deps.MuteRules.MatchMute(ctx, nctx, d.deps.Now())
		if err != nil {
			return nil, err
		}
		if matched != nil {
			d.metric(func(m MetricsRecorder) { m.Route(ResultSkippedMute) })
			return []RoutingDecision{{
				RuleID: matched.ID,
				Result: ResultSkippedMute,
				Sent:   false,
			}}, nil
		}
	}
	views, err := d.deps.Rules.ListRules(ctx, d.deps.RulesLimit)
	if err != nil {
		return nil, err
	}
	rules, err := ParseRules(views)
	if err != nil {
		return nil, err
	}
	matched := EvaluateRules(rules, nctx)
	if len(matched) == 0 {
		d.metric(func(m MetricsRecorder) { m.Route(ResultNoRule) })
		return nil, nil
	}
	now := d.deps.Now()
	out := make([]RoutingDecision, 0, len(matched))
	for _, rule := range matched {
		out = append(out, d.decide(ctx, rule, nctx, now))
	}
	return out, nil
}

// decide — jedno pravidlo: enforcement → príjemcovia → rozhodnutie.
func (d *dispatcher) decide(ctx context.Context, rule Match, nctx domain.NotificationContext, now time.Time) RoutingDecision {
	dec := RoutingDecision{
		RuleID:      rule.RuleID,
		Channel:     rule.Channel,
		Template:    rule.Template,
		MuteWindow:  rule.MuteWindow,
		MinInterval: rule.MinInterval,
	}
	if result, skip := d.enforcementSkip(ctx, rule, nctx.ClusterID, now); skip {
		dec.Result = result
		d.metric(func(m MetricsRecorder) { m.Route(result) })
		return dec
	}
	rec := FinalRecipients(nctx, d.deps.Authority, rule.Target)
	if len(rec.Addresses) == 0 {
		dec.Result = ResultSkippedNoTarget
		d.metric(func(m MetricsRecorder) { m.Route(ResultSkippedNoTarget) })
		return dec
	}
	dec.Recipients = rec.Addresses
	dec.MultiService = rec.MultiService
	dec.Sent = true
	dec.Result = ResultMatched
	d.metric(func(m MetricsRecorder) {
		m.Route(ResultMatched)
		m.Recipients(len(rec.Addresses))
	})
	return dec
}

// enforcementSkip — vyhodnotí mute_window/min_interval z poslednej E-13
// aktivity pravidla+kopy (AK-501-3). Vráti (result, true) keď sa má
// notifikácia preskočiť; („", false) keď sú okná vypršané (alebo história
// neexistuje). Determinizmus drží: jediný vstup času je `now`.
func (d *dispatcher) enforcementSkip(ctx context.Context, rule Match, clusterID string, now time.Time) (string, bool) {
	sent, ok := d.lastSent(ctx, rule.RuleID, clusterID)
	if !ok {
		return "", false
	}
	ref := lastActivity(sent)
	if ref.IsZero() {
		return "", false
	}
	// min_interval: od poslednej aktivity ubehlo menej než min_interval →
	// skip (Tier 1 cooldown je requirement; tu je len pravidlový interval).
	if rule.MinInterval > 0 && now.Sub(ref) < time.Duration(rule.MinInterval)*time.Second {
		return ResultSkippedInterval, true
	}
	// mute_window: aktivita v rámci okna → skip + WARN (log v cmd adaptéri).
	if rule.MuteWindow > 0 && now.Sub(ref) < time.Duration(rule.MuteWindow)*time.Second {
		return ResultSkippedMute, true
	}
	return "", false
}

// lastSent — bezpečné čítanie histórie (nil provider / chyba = žiadna
// história; enforcement je best-effort, nie hard-fail).
func (d *dispatcher) lastSent(ctx context.Context, ruleID, clusterID string) (SentRecord, bool) {
	if d.deps.Sent == nil {
		return SentRecord{}, false
	}
	sent, err := d.deps.Sent.LastSent(ctx, ruleID, clusterID)
	if err != nil {
		return SentRecord{}, false
	}
	if sent.LastSentAt.IsZero() && sent.LastRetryAt.IsZero() {
		return SentRecord{}, false
	}
	return sent, true
}

// metric — nil-safe volanie metrík.
func (d *dispatcher) metric(f func(MetricsRecorder)) {
	if d.deps.Metrics == nil {
		return
	}
	f(d.deps.Metrics)
}

// lastActivity — referencia pre okno: posledné odoslanie, inak posledný retry.
func lastActivity(s SentRecord) time.Time {
	if !s.LastSentAt.IsZero() {
		return s.LastSentAt
	}
	return s.LastRetryAt
}

// NoopDispatcher — nil-ekvivalentný dispatcher (WARN log robí cmd wiring).
type NoopDispatcher struct{}

// Dispatch — no-op: žiadne rozhodnutia, žiadna chyba.
func (NoopDispatcher) Dispatch(context.Context, domain.NotificationContext) ([]RoutingDecision, error) {
	return nil, nil
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: MetricsRecorder rozšírený o Tier(tier,result) + DigestEntries(count) — nil-safe seam, notify zostáva import-free)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 S5: AK-2 mute precedence — MuteRuleMatcher seam + Deps.MuteRules, mute-rule check pred tier/cooldown bránou, skipped_mute result; byte-identický guard pre nil/žiadne pravidlo)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: MetricsRecorder.Link(kind) — gnothective_notify_links_total{kind}, bounded LinkKind* slovník v links.go)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
