// Mute-rule adaptéry (requirement, decision record) — kompozičný
// koreň. JEDINÉ miesto, kde sa api stretne so store.MuteRuleRepository
// (api nesmie importovať store, §4.5): tento súbor mapuje pgtype typy
// store.MuteRule na doménový/api jazyk a plní api.MuteRuleReader +
// api.MuteRuleControl seam-y deklarované konzumentom (rovnaký režim ako
// readapi.go read adaptéry a flowack.go flowAckStore — jediný kontrolný bod je
// kompilácia, žiadna rozhodovacia logika).
package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakty: adaptér plní práve api seam-y mute rules.
var (
	_ api.MuteRuleReader  = muteRuleReader{}
	_ api.MuteRuleControl = muteRuleControl{}
)

// muteRuleOptions — montáž mute-rule seam-ov pre api.Server (requirement). Rovnaký
// režim ako readAPIOptions: store.MuteRules je vždy prítomný (NewRepos,
// repos.go:103) a mute_rule tabuľu garantuje migrácia 000024, preto sa seam
// nasadzuje bezpodmienečne (na rozdiel od read seam-ov, ktoré vyžadujú typový
// assert).
func muteRuleOptions(repos store.Repos) []api.ServerOption {
	return []api.ServerOption{
		api.WithMuteRules(
			muteRuleReader{repo: repos.MuteRules},
			muteRuleControl{repo: repos.MuteRules},
		),
	}
}

// muteRuleMatchLimit — strop čítania pravidiel pre MatchMute (config objekt:
// stovky riadkov max, nie vysoká frekvencia). Bounded, nie ladený.
const muteRuleMatchLimit = int32(500)

// muteRuleMatcher — notify.MuteRuleMatcher nad store.MuteRuleRepository (requirement
// AK-2). JEDINÉ miesto, kde notify stretne mute_rule store pre enforcement;
// rovnaký režim ako notifyRulesReader (mapovanie typov, žiadna rozhodovacia
// logika okrem matchu, ktorý je nutný — nctx nesie ZOZNAM služieb/flowov a
// MaxSeverity, nie single hodnoty ako store.IsMuted, preto match vyžaduje
// členstvo v zozname v Go).
type muteRuleMatcher struct {
	repo  store.MuteRuleRepository
	limit int32
}

var _ notify.MuteRuleMatcher = muteRuleMatcher{}

// MatchMute — nájde aktívne mute pravidlo pasujúce na kontext kopy + now.
// Pravidlo matchne keď (každá nenulová dimenzia matchne) A (now v okne) —
// wildcard-NULL semantika (D6) + window/TTL (IsMuted logika, repo_mute.go:108).
func (m muteRuleMatcher) MatchMute(ctx context.Context, nctx domain.NotificationContext, now time.Time) (*domain.MuteRule, error) {
	if m.repo == nil {
		return nil, nil // guard, nie pád: žiadne repo = žiadne mute (CapacityNotifier vzor)
	}
	rows, err := m.repo.List(ctx, m.limit)
	if err != nil {
		return nil, fmt.Errorf("cmd: mute match list: %w", err)
	}
	for i := range rows {
		r := storeMuteRuleToDomain(rows[i])
		if muteRuleMatches(r, nctx, now) {
			matched := r
			return &matched, nil
		}
	}
	return nil, nil // nič neutíšené — nie chyba (rovnaká sémantika ako SentProvider)
}

// muteRuleMatches — wildcard dimenzie + window + severity (requirement, AK-2/AK-4).
func muteRuleMatches(r domain.MuteRule, nctx domain.NotificationContext, now time.Time) bool {
	if !muteWindowActive(r, now) {
		return false
	}
	// service/flow: nenulová dimenzia matchne členstvo v zozname kopy,
	// nulová = wildcard (platí pre ľubovoľnú hodnotu, D6).
	if r.Service != nil && !stringInSlice(nctx.Services, *r.Service) {
		return false
	}
	if r.Flow != nil && !stringInSlice(nctx.Flows, *r.Flow) {
		return false
	}
	// severity: EXACT match voči MaxSeverity kopy — rovnaká sémantika ako
	// notify/rules.go matchDimensions (rules.go:311), kde sa severity porovnáva
	// voči ctx.MaxSeverity (max za kopu), nie voči jednotlivým členom. Trieda
	// severity="high" teda matchne len keď MaxSeverity celej kopy je presne
	// "high" (domain.Severity vocabulary: critical|high|medium|low).
	if r.Severity != nil && string(nctx.MaxSeverity) != *r.Severity {
		return false
	}
	return true
}

// muteWindowActive — aktívne = trvalé ALEBO neexpirované (expires_at > now),
// plus vlastné okno (starts_at <= now <= ends_at, NULL = otvorená hranica, D3).
// Rovnaká logika ako store IsMuted SQL (repo_mute.go:108), nad doménovým typom
// (core nesmie importovať store, §4.5).
func muteWindowActive(r domain.MuteRule, now time.Time) bool {
	if !r.Permanent && !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now) {
		return false
	}
	if r.StartsAt != nil && now.Before(*r.StartsAt) {
		return false
	}
	if r.EndsAt != nil && now.After(*r.EndsAt) {
		return false
	}
	return true
}

func stringInSlice(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// muteRuleReader — api.MuteRuleReader nad store.MuteRuleRepository (GET list).
type muteRuleReader struct {
	repo store.MuteRuleRepository
}

func (r muteRuleReader) ListMuteRules(ctx context.Context, limit int32) ([]domain.MuteRule, error) {
	rows, err := r.repo.List(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("cmd: mute rules list: %w", err)
	}
	out := make([]domain.MuteRule, 0, len(rows))
	for _, row := range rows {
		out = append(out, storeMuteRuleToDomain(row))
	}
	return out, nil
}

// muteRuleControl — api.MuteRuleControl nad store.MuteRuleRepository
// (POST create / DELETE). Permanent guard (AK-3) je obrana do hĺbky: guarduje
// handler (ValidateMuteRule) aj persistencia — nikdy tiché trvalé utíšenie bez
// auditu.
type muteRuleControl struct {
	repo store.MuteRuleRepository
}

func (c muteRuleControl) CreateMuteRule(ctx context.Context, rule domain.MuteRule, isAdmin bool) (domain.MuteRule, error) {
	// Posledná hranica proti trvalému utíšeniu od ne-admina (AK-3): aj keď by
	// handler guard zlyhal, persistencia permanent od ne-admina zamietne.
	if rule.Permanent && !isAdmin {
		return domain.MuteRule{}, domain.ErrMutePermanentNotAllowed
	}
	// G115 guard: TTL je v domain/handleri validovaný (1..168), do int32 E-10
	// schémy sa zmestí vždy — guard je fail-fast poistka pre prípad budúceho
	// uvoľnenia konfigurácie (rovnaká úvaha ako flowack.go:71).
	if rule.TTLHours < 0 || rule.TTLHours > math.MaxInt32 {
		return domain.MuteRule{}, fmt.Errorf("cmd: mute rule ttl %d mimo rozsahu int32", rule.TTLHours)
	}
	now := time.Now().UTC()
	sr := store.MuteRule{
		ID:        store.NewID(),
		CreatedAt: now,
		Service:   optText(rule.Service),
		Flow:      optText(rule.Flow),
		Severity:  optText(rule.Severity),
		StartsAt:  optTimestamptz(rule.StartsAt),
		EndsAt:    optTimestamptz(rule.EndsAt),
		TTLHours:  int32(rule.TTLHours),
		Permanent: rule.Permanent,
		CreatedBy: rule.CreatedBy,
	}
	// ExpiresAt = created_at + ttl pre dočasné pravidlo; permanent pravidlo
	// nemá expiráciu (NULL, platí do DELETE).
	if !rule.Permanent && rule.TTLHours > 0 {
		sr.ExpiresAt = pgtype.Timestamptz{Time: now.Add(time.Duration(rule.TTLHours) * time.Hour), Valid: true}
	}
	if err := c.repo.Create(ctx, sr); err != nil {
		return domain.MuteRule{}, fmt.Errorf("cmd: mute rule create: %w", err)
	}
	return storeMuteRuleToDomain(sr), nil
}

func (c muteRuleControl) DeleteMuteRule(ctx context.Context, id string) error {
	uid, err := store.ParseUUID(id)
	if err != nil {
		// Nekanonické UUID = prostriedok s takým id neexistuje → 404
		// (rovnaký dôsledok ako ErrNotFound: klient s formátom nič nevie).
		return api.ErrMuteRuleNotFound
	}
	if err := c.repo.Delete(ctx, uid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.ErrMuteRuleNotFound
		}
		return fmt.Errorf("cmd: mute rule delete %s: %w", id, err)
	}
	return nil
}

// ---- mapovanie store.MuteRule (pgtype) ↔ domain.MuteRule -------------------

func storeMuteRuleToDomain(r store.MuteRule) domain.MuteRule {
	return domain.MuteRule{
		ID:        uuidString(r.ID),
		CreatedAt: r.CreatedAt.UTC(),
		Service:   textOpt(r.Service),
		Flow:      textOpt(r.Flow),
		Severity:  textOpt(r.Severity),
		StartsAt:  timestamptzOpt(r.StartsAt),
		EndsAt:    timestamptzOpt(r.EndsAt),
		TTLHours:  int(r.TTLHours),
		Permanent: r.Permanent,
		CreatedBy: r.CreatedBy,
		ExpiresAt: timestamptzTime(r.ExpiresAt),
	}
}

// optText — *string → pgtype.Text (nil = NULL = wildcard, D6).
func optText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return store.Text(*s)
}

// textOpt — pgtype.Text → *string (NULL = nil = wildcard).
func textOpt(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	s := t.String
	return &s
}

// optTimestamptz — *time.Time → pgtype.Timestamptz (nil = NULL = otvorená
// hranica okna, D3).
func optTimestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

// timestamptzOpt — pgtype.Timestamptz → *time.Time (NULL = nil).
func timestamptzOpt(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	tm := t.Time.UTC()
	return &tm
}

// timestamptzTime — pgtype.Timestamptz → time.Time (NULL = nulový čas;
// domain.ExpiresAt je hodnota, nie pointer — permanent = nulový čas = vynechané
// v DTO cez omitempty).
func timestamptzTime(t pgtype.Timestamptz) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time.UTC()
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
