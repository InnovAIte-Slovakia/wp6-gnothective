package domain

import (
	"errors"
	"fmt"
	"time"
)

// MuteRule — pravidlo utíšenia triedy alertov (requirement
// decision record). Config-layer objekt (— /api/v1/config/mute-rules
// vrstva 2), NIE E-12 notification_rule (D1: schéma notification_rule je
// zamrznutá). Utíšenie má prednosť pred cooldownmi
// AK-2).
//
// Match dimenzie service/flow/severity sú WILDCARD: nil = platí pre ľubovoľnú
// hodnotu (D6). "window" je vlastný UTC interval pravidla (D3 — plánované
// maintenance), nie CRON: starts_at/ends_at nullable, null = platí od vytvorenia
// po TTL expiráciu.
type MuteRule struct {
	// ID — PK (UUID ako text, kanonická UUIDv7 reprezentácia, store/ids.go).
	// Rovnaká úvaha ako NotificationRuleView/InvestigationFeedbackView: core
	// neimportuje pgtype (§4.5 — api → core → store).
	ID string
	// Service — match dimenzia; nil = wildcard (platí pre ľubovoľnú službu).
	Service *string
	// Flow — match dimenzia; nil = wildcard.
	Flow *string
	// Severity — match dimenzia; nil = wildcard.
	Severity *string
	// StartsAt — začiatok vlastného okna (UTC); nil = platí od vytvorenia.
	StartsAt *time.Time
	// EndsAt — koniec vlastného okna (UTC); nil = platí do TTL expirácie.
	EndsAt *time.Time
	// TTLHours — dĺžka utíšenia v hodinách (1..MaxMuteTTLHours). Default 24 h
	// pri POST bez poľa rieši API vrstva (S4); sem prichádza už konkrétna
	// hodnota. Permanent pravidlo TTL ignoruje (platí do explicitného DELETE).
	TTLHours int
	// Permanent — trvalé utíšenie; povolené len admin roli (D2, F-211,
	// Od ne-admina → ErrMutePermanentNotAllowed (403, auditované).
	Permanent bool
	// CreatedBy — identita tvorca pravidla (auditovateľnosť).
	CreatedBy string
	// CreatedAt — čas vytorenia.
	CreatedAt time.Time
	// ExpiresAt — čas exspirácie (CreatedAt + TTL); pre permanent zostáva
	// nulový (pravidlo platí do explicitného zrušenia — DELETE).
	ExpiresAt time.Time
}

// Mute TTL limity (normatívny strop E6, UC-11). Hodnoty zrkadlia
// normatívnu konštantu triage.MaxAckTTLHours / config.MaxAckTTLMaxHours = 168
// (pitfall note). domain drží vlastnú kópiu: domain je
// najvnútornejšia vrstva a NEMÔŽE importovať triage/config (§4.5 —
// import by vytvoril cyklus, lebo triage závisí od domain).
const (
	// MaxMuteTTLHours — horná hranica ttl_hours (168 = 7 dní). Viaže AK-1
	// („422 pri TTL > 168 h") na normatívny strop, nie na env default 24 (D2).
	MaxMuteTTLHours = 168
	// DefaultMuteTTLHours — predvolená dĺžka pri POST bez poľa (24 h).
	// Aplikuje sa v API vrstve (S4), nie vo validácii.
	DefaultMuteTTLHours = 24
	// MinMuteTTLHours — spodná hranica ttl_hours (1 h); TTL < 1 → 400.
	MinMuteTTLHours = 1
)

// ErrMute — chybové identity pre validáciu mute pravidla (requirement).
// Sedia v domain z toho istého dôvodu ako ErrAckTTL* (types.go:138-148): api
// podľa nich mapuje HTTP stav (UC-11), core ich vracia — a api nesmie
// importovať store (§4.5). Zdieľané identity teda musia byť vo vrstve
// ktorú poznajú obe. errors je stdlib, nie susedná vrstva (rovnako ako
// encoding/json/time v types.go).
var (
	// ErrMuteTTLTooLong — ttl_hours nad normatívny strop MaxMuteTTLHours (168)
	// → 422 (AK-1). Zrkadlí ErrAckTTLTooLong (types.go:145).
	ErrMuteTTLTooLong = errors.New("mute TTL exceeds the maximum limit")
	// ErrMutePermanentNotAllowed — trvalé utíšenie od ne-admina (D2, F-211:
	// „trvalé utíšenie len admin") → 403 (auditované).
	ErrMutePermanentNotAllowed = errors.New("permanent mute requires the admin role")
)

// ValidateMuteRule — overí mute pravidlo pred zápisom (requirement).
// isAdmin: trvalé utíšenie povolené len admin roli (D2, F-211).
//
// Pravidlá (requirement, AK-1/AK-3/AK-4)
//   - ttl_hours v norme MinMuteTTLHours..MaxMuteTTLHours (1..168) — horná
//     hranica viaže AK-1 na normatívny strop (D2, nie env default 24);
//   - permanent && !isAdmin → ErrMutePermanentNotAllowed (403);
//   - ak starts_at aj ends_at: ends_at > starts_at (D3 — kladný interval).
//
// Default 24 h pri vynechanom poli rieši až API POST vrstva (S4); sem pravidlo
// prichádza už s konkrétnym ttl_hours.
func ValidateMuteRule(rule MuteRule, isAdmin bool) error {
	if rule.TTLHours > MaxMuteTTLHours {
		return fmt.Errorf("%w: %d h, max %d h", ErrMuteTTLTooLong, rule.TTLHours, MaxMuteTTLHours)
	}
	if rule.TTLHours < MinMuteTTLHours {
		return fmt.Errorf("mute TTL must be at least %d h, got %d h", MinMuteTTLHours, rule.TTLHours)
	}
	if rule.Permanent && !isAdmin {
		return ErrMutePermanentNotAllowed
	}
	if rule.StartsAt != nil && rule.EndsAt != nil && !rule.EndsAt.After(*rule.StartsAt) {
		return errors.New("mute: ends_at must be later than starts_at")
	}
	return nil
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: serve-text translation of the mute validation errors — they reach the client verbatim through the 400 body and the GUI banner, so the sentinel texts are now English; identities and errors.Is semantics unchanged).

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L1: CreatedBy komentár — misspell golangci nález, preformulovaný na identitu tvorca)
