// Package notify — rules engine + authority matrix + dispatcher seam pre
// notifikačnú vrstvu (F-501/F-502, §2.6; requirement).
//
// Balík je NÚTNE import-free voči store/config/telemetry (vrstvenie
// §4.5): match engine aj authority matrix sú čisté funkcie nad rozhraniami,
// reálne transporty (otel metriky, store čítanie histórie E-13, config)
// montuje až cmd/gnothective adaptér. Nil závislosti = bezpečný no-op, nie
// pád (vzor CapacityNotifier, triage/supervisor.go:112).
package notify

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Match dimenzie (F-501, §2.6 riadok 349). Každá dimenzia je buď
// reťazec (exact membership) alebo množina reťazcov (OR membership v rámci
// dimenzie; viaceré dimenzie sa spájajú AND). `problem_recurrence` je jediná
// číselná dimenzia — prah, nie množina.
//
// Neznámy jsonb KĽÚČ = konfiguračná chyba (fail-loud, AK-501-1): pravidlo
// s dimenziou, ktorú engine nepozná, by ticho nematchovalo — to je presne to
// „tiché skipnutie", ktoré Fáza 5 zakazuje. Neznáma HODNOTA enumerov
// (severity/root_cause_status/quorum_status) je tiež chyba; hodnoty
// `service`/`flow`/`category` sú voľné reťazce (whitelist by bol drift voči
// Orbit inventáru), tie sa validujú len ako neprázdne položky.
const (
	dimSeverity        = "severity"
	dimService         = "service"
	dimFlow            = "flow"
	dimRootCauseStatus = "root_cause_status"
	dimQuorumStatus    = "quorum_status"
	dimProblemRecurr   = "problem_recurrence"
	dimCategory        = "category"
	dimWildcard        = "wildcard"
)

// stringSet — normalizovaná množina reťazcov jednej dimenzie (OR membership).
// Vstup môže byť JSON string alebo JSON pole stringov. Prázdna množina
// neexistuje: dimenzia bez hodnôt je konfiguračná chyba (nikdy nematchuje
// „všetko ticho").
type stringSet struct {
	values []string
	set    map[string]struct{}
}

func newStringSet(vals []string) stringSet {
	s := stringSet{set: make(map[string]struct{}, len(vals))}
	for _, v := range vals {
		if _, dup := s.set[v]; dup {
			continue
		}
		s.set[v] = struct{}{}
		s.values = append(s.values, v)
	}
	sort.Strings(s.values)
	return s
}

// contains — OR membership dimenzie.
func (s stringSet) contains(v string) bool {
	_, ok := s.set[v]
	return ok
}

// Match — rozparsované match pravidlá z notification_rule.match (jsonb).
// Zero value (bez wildcard) NEZODPOVEDÁ ničomu (AK-501-1) — pravidlo musí
// niesť aspoň jednu dimenziu alebo `"wildcard": true`.
type Match struct {
	RuleID   string
	Severity stringSet
	Service  stringSet
	// Flow — v1 GAP (verifier D3, requirement poznámka): dimenzia je
	// v matcheri podporovaná, ale produkčný provider ju NEPLNÍ (cmd adapter
	// flowSet je prázdny — žiadny flow anchor typ v triage fingerprint.go:72-76,
	// E-02 nemá flow stĺpec). Pravidlo s `flow` dimenziou sa v produkcii nikdy
	// nematche; poskytovateľ hodnôt je v2.
	Flow            stringSet
	RootCauseStatus stringSet
	QuorumStatus    stringSet
	// ProblemRecurrence — prah počtu recidív; match iff
	// ctx.RecurrenceCount >= N. nil = dimenzia nie je v pravidle.
	ProblemRecurrence *int
	Category          stringSet
	// Wildcard — explicitný `"wildcard": true`: prázdne dimenzie matchujú
	// všetko. Bez neho prázdny match nematchuje nič.
	Wildcard bool

	Channel     string
	Target      string
	Template    string
	MuteWindow  int
	MinInterval int
}

// knownDim — mapa známych kľúčov match objektu (fail-loud na zvyšok).
var knownDim = map[string]struct{}{
	dimSeverity: {}, dimService: {}, dimFlow: {},
	dimRootCauseStatus: {}, dimQuorumStatus: {},
	dimProblemRecurr: {}, dimCategory: {}, dimWildcard: {},
}

// severityValues — povolené hodnoty dimenzie severity (domain/types.go:155).
var severityValues = map[string]struct{}{
	string(domain.SeverityCritical): {},
	string(domain.SeverityHigh):     {},
	string(domain.SeverityMedium):   {},
	string(domain.SeverityLow):      {},
}

// rootCauseValues — povolené hodnoty dimenzie root_cause_status
// (agentloop/protocol.go:310, zrkadlené v doméne).
//
// ROZHODOVACÍ SEAM pre #208 (C11): `root_cause_status: ["UNPROVEN"]`
// v `notification_rule.match` je ROUTING ATRIBÚT, ktorým sa review queue #208
// prihlási na odber „cenných nálezov" — bez novej schémy a bez duplikácie
// mapovania (mapa stavov žije v #204 A4 / Decide, nie tu). Bez tejto hodnoty
// by ParseMatch na takú rule zlyhal fail-loud (enumDims nižšie) a #208 by
// nemal ako sa pripojiť.
var rootCauseValues = map[string]struct{}{
	domain.RootCauseProven:        {},
	domain.RootCauseEliminatedAll: {},
	domain.RootCauseUnresolved:    {},
	domain.RootCauseUnproven:      {},
	// review finding: POTENTIAL_CANDIDATE je routing atribút rovnako ako
	// UNPROVEN — review queue sa prihlasuje na odber rozpoznaných kandidátov.
	domain.RootCausePotentialCandidate: {},
}

// quorumValues — povolené hodnoty dimenzie quorum_status (E8, §2.6).
var quorumValues = map[string]struct{}{
	domain.QuorumFull:     {},
	domain.QuorumDegraded: {},
}

// enumDims — dimenzie s ohraničeným enumerom hodnôt (fail-loud na neznámu
// hodnotu): kľúč jsonb → množina povolených hodnôt (F-501, AK-501-1).
var enumDims = map[string]map[string]struct{}{
	dimSeverity:        severityValues,
	dimRootCauseStatus: rootCauseValues,
	dimQuorumStatus:    quorumValues,
}

// setDim — priradí rozparsovanú množinu hodnôt príslušnému poľu Match
// (všetky množinové dimenzie: enum + service/flow/category). Neznámy kľúč sem
// nedorazí — kontroluje ho ParseMatch cez knownDim.
func (m *Match) setDim(key string, vals []string) {
	switch key {
	case dimSeverity:
		m.Severity = newStringSet(vals)
	case dimRootCauseStatus:
		m.RootCauseStatus = newStringSet(vals)
	case dimQuorumStatus:
		m.QuorumStatus = newStringSet(vals)
	case dimService:
		m.Service = newStringSet(vals)
	case dimFlow:
		m.Flow = newStringSet(vals)
	case dimCategory:
		m.Category = newStringSet(vals)
	}
}

// parseSetDim — spoločná cesta pre string/[]string dimenzie: rozparsuj, over
// neprázdnosť, prípadne validuj enum, potom priraď. Enum dimenzie majú
// povinnú validáciu hodnôt (fail-loud), ostatné len neprázdnosť.
func (m *Match) parseSetDim(key string, val json.RawMessage, ruleID string) error {
	vals, err := parseStringOrArray(val)
	if err != nil {
		return fmt.Errorf("notify: dimenzia %q v pravidle %s: %w", key, ruleID, err)
	}
	if len(vals) == 0 {
		return fmt.Errorf("notify: dimenzia %q v pravidle %s je prázdna (nikdy nematchuje — vynechaj ju alebo použi wildcard)", key, ruleID)
	}
	if allowed, ok := enumDims[key]; ok {
		if err := validateEnum(vals, allowed, key, ruleID); err != nil {
			return err
		}
	}
	m.setDim(key, vals)
	return nil
}

// parseWildcardDim — `"wildcard": true|false`.
func (m *Match) parseWildcardDim(val json.RawMessage, ruleID string) error {
	var b bool
	if err := json.Unmarshal(val, &b); err != nil {
		return fmt.Errorf("notify: wildcard v pravidle %s musí byť bool: %w", ruleID, err)
	}
	m.Wildcard = b
	return nil
}

// parseRecurrenceDim — `problem_recurrence` = celočíselný prah (≥ N).
func (m *Match) parseRecurrenceDim(val json.RawMessage, ruleID string) error {
	var n int
	if err := json.Unmarshal(val, &n); err != nil {
		return fmt.Errorf("notify: problem_recurrence v pravidle %s musí byť celé číslo: %w", ruleID, err)
	}
	m.ProblemRecurrence = &n
	return nil
}

// ParseMatch — jsonb []byte → Match. Neznámy kľúč alebo neznáma enum hodnota
// = error (konfiguračná chyba, AK-501-1). ruleID/channel/target/template/
// muteWindow/minInterval dodáva volajúci z E-12 stĺpcov (nie z jsonb).
// Tenký orchester: rozpad jsonb → mapa kľúčov a dispatch na per-dimenzia
// parsery (wildcard/problem_recurrence/množiny); fail-loud sémantika je
// v pomocníkoch vyššie.
func ParseMatch(raw []byte, ruleID, channel, target, template string, muteWindow, minInterval int) (Match, error) {
	m := Match{
		RuleID:      ruleID,
		Channel:     channel,
		Target:      target,
		Template:    template,
		MuteWindow:  muteWindow,
		MinInterval: minInterval,
	}
	// Prázdny/`{}`/NULL match = bez dimenzií a bez wildcard → nematchuje nič
	// (platné, len inertné pravidlo). NIE je to chyba parsovania.
	if len(raw) == 0 {
		return m, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Match{}, fmt.Errorf("notify: match jsonb pravidla %s: %w", ruleID, err)
	}
	for key, val := range obj {
		if _, ok := knownDim[key]; !ok {
			return Match{}, fmt.Errorf("notify: neznáma match dimenzia %q v pravidle %s (AK-501-1)", key, ruleID)
		}
		if err := m.parseDim(key, val, ruleID); err != nil {
			return Match{}, err
		}
	}
	return m, nil
}

// parseDim — dispatch jednej dimenzie na jej parser (neznámy kľúč nepríde).
func (m *Match) parseDim(key string, val json.RawMessage, ruleID string) error {
	switch key {
	case dimWildcard:
		return m.parseWildcardDim(val, ruleID)
	case dimProblemRecurr:
		return m.parseRecurrenceDim(val, ruleID)
	default:
		return m.parseSetDim(key, val, ruleID)
	}
}

// parseStringOrArray — dimenzia ako JSON string alebo JSON pole stringov.
func parseStringOrArray(raw json.RawMessage) ([]string, error) {
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if one == "" {
			return nil, fmt.Errorf("prázdny reťazec")
		}
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, fmt.Errorf("očakávam string alebo []string: %w", err)
	}
	for _, v := range many {
		if v == "" {
			return nil, fmt.Errorf("prázdna položka v množine")
		}
	}
	return many, nil
}

// validateEnum — fail-loud na hodnotu mimo povoleného enumeru.
func validateEnum(vals []string, allowed map[string]struct{}, key, ruleID string) error {
	for _, v := range vals {
		if _, ok := allowed[v]; !ok {
			return fmt.Errorf("notify: neznáma hodnota %q dimenzie %q v pravidle %s (AK-501-1)", v, key, ruleID)
		}
	}
	return nil
}

// ParseRules — prevod riadkov E-12 na rozparsované pravidlá (jeden zlý riadok
// = chyba celého loadu, nie tichý skip — fail-loud).
func ParseRules(rules []domain.NotificationRuleView) ([]Match, error) {
	out := make([]Match, 0, len(rules))
	for _, r := range rules {
		m, err := ParseMatch(r.Match, r.ID, r.Channel, r.Target, r.Template, r.MuteWindow, r.MinInterval)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// MatchRule — deterministický test jedného pravidla voči kontextu kopy.
// Prázdny match bez wildcard NEZODPOVEDÁ ničomu (AK-501-1). Všetky prítomné
// dimenzie sa spájajú AND; v rámci dimenzie platí OR.
func MatchRule(rule Match, ctx domain.NotificationContext) bool {
	if !rule.hasAnyDimension() {
		// Prázdny match: matchuje len s explicitným `"wildcard": true`.
		return rule.Wildcard
	}
	// Wildcard nemení nič pri neprázdnom pravidle — je „prázdna množina
	// matchuje všetko", nie „ignoruj dimenzie".
	return rule.matchDimensions(ctx)
}

// hasAnyDimension — či pravidlo nesie aspoň jednu match dimenziu.
func (r Match) hasAnyDimension() bool {
	return len(r.Severity.values) > 0 || len(r.Service.values) > 0 ||
		len(r.Flow.values) > 0 || len(r.RootCauseStatus.values) > 0 ||
		len(r.QuorumStatus.values) > 0 || r.ProblemRecurrence != nil ||
		len(r.Category.values) > 0
}

// matchDimensions — každá prítomná dimenzia musí sadnúť (AND).
func (r Match) matchDimensions(ctx domain.NotificationContext) bool {
	if len(r.Severity.values) > 0 && !r.Severity.contains(string(ctx.MaxSeverity)) {
		return false
	}
	if len(r.Service.values) > 0 && !anyInSet(r.Service, ctx.Services) {
		return false
	}
	if len(r.Flow.values) > 0 && !anyInSet(r.Flow, ctx.Flows) {
		return false
	}
	if len(r.RootCauseStatus.values) > 0 && !r.RootCauseStatus.contains(ctx.RootCauseStatus) {
		return false
	}
	if len(r.QuorumStatus.values) > 0 && !r.QuorumStatus.contains(ctx.QuorumStatus()) {
		return false
	}
	if r.ProblemRecurrence != nil && ctx.RecurrenceCount < *r.ProblemRecurrence {
		return false
	}
	if len(r.Category.values) > 0 && !anyInSet(r.Category, ctx.MemberCategories) {
		return false
	}
	return true
}

// anyInSet — OR membership množiny voči zoznamu hodnôt kontextu.
func anyInSet(set stringSet, values []string) bool {
	for _, v := range values {
		if set.contains(v) {
			return true
		}
	}
	return false
}

// EvaluateRules — deterministicky zoradí VŠETKY matchujúce pravidlá (routing
// môže skončiť vo viacerých kanáloch; výber tieru je requirement). Poradie je dané
// vstupom (stabilné — volajúci triedi podľa E-12 kanonického ORDER BY).
func EvaluateRules(rules []Match, ctx domain.NotificationContext) []Match {
	var out []Match
	for _, r := range rules {
		if MatchRule(r, ctx) {
			out = append(out, r)
		}
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
