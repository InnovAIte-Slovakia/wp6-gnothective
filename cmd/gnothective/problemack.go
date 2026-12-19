// POST /api/v1/problems/{id}/acknowledge + DELETE /api/v1/acknowledgements/{id} —
// kompozičný koreň (requirement frozen-spec S7a). Jediné miesto, kde sa
// api-seam ProblemAckControl (api/problemack.go, konzument) stretne so store
// AcknowledgementRepository (E-10) — vrstvenie §4.5: api nepozná store
// preto seam deklarovaný konzumentom a implementáciu + mapovanie doménových chýb
// nasadzuje tento adaptér (rovnaký režim ako flowAckStore, auditStore).
//
// Disciplína: wiring-only. Adaptér mapuje typy + obalí doménové chyby do
// api-lokálnej slovnej zásoby (AckError). Perzistenciu (create/delete) a mute
// inventár (ListActive) drží store; tu je len preklad + create-or-replace
// semantika (E-10 nemá Update metódu).
package main

import (
	"context"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakt: adaptér plní práve svoj api seam.
var _ api.ProblemAckControl = problemAckAdapter{}

// problemAckAdapter — api.ProblemAckControl nad store.AcknowledgementRepository
// (E-10). kind-agnostic DELETE (re-arm): cieľom môže byť problem-ack AJ flow-ack
// (frozen-spec: "Target flow or problem both allowed").
type problemAckAdapter struct {
	problems   store.ProblemRepository // Get (404), State (mute-over-state)
	acks       store.AcknowledgementRepository
	defaultTTL int // DefaultAckTTLMaxHours (config), serverom vynútená defaulta
	maxTTL     int // MaxAckTTLMaxHours (config), serverom vynútené maximum
	now        func() time.Time
}

// newProblemAckAdapter — konštrukcia. now nil → time.Now. defaultTTL/maxTTL sú
// serverom vynútené TTL hranice (config konštanty, overené v api pred volaním).
// defaultTTL je dnes vždy config.DefaultAckTTLMaxHours (symetria s maxTTL,
// flowAckControl precedent) — parameter ostáva pre budúcu default/max asymetriu,
// nie je refaktorovaný na konštantu.
func newProblemAckAdapter(repos store.Repos, defaultTTL, maxTTL int, //nolint:unparam // defaultTTL symetrický s maxTTL (flowAckControl, flowack.go); parameter ostáva pre budúcu default/max asymetriu, nie konštanta
	now func() time.Time) problemAckAdapter {
	if now == nil {
		now = time.Now
	}
	return problemAckAdapter{
		problems:   repos.Problems,
		acks:       repos.Acks,
		defaultTTL: defaultTTL,
		maxTTL:     maxTTL,
		now:        now,
	}
}

// DefaultTTLHours / MaxTTLHours — TTL hranice, ktoré handler potrebuje pre hint
// (rovnaká úloha ako flowAckControl, flowack.go:66).
func (a problemAckAdapter) DefaultTTLHours() int { return a.defaultTTL }
func (a problemAckAdapter) MaxTTLHours() int     { return a.maxTTL }

// Acknowledge — frozen-spec S3: utlmi problém na TTL. (1) problém existuje (404),
// (2) trvalý mute (state==muted → 409 Conflict), (3) create-or-replace aktívneho
// problem-ack (E-10 nemá Update → existujúci ack sa DELETE + CREATE, "extension"
// = reset expires_at od teraz). Opakovanie na aktívnom probléme = 200 (predĺženie
// TTL, flow-ack precedent), nie 409.
func (a problemAckAdapter) Acknowledge(ctx context.Context, problemID, kind, note string, ttlHours int) (api.AckOutcome, error) {
	if problemID == "" {
		return api.AckOutcome{}, api.NewAckProblemNotFound(problemID)
	}
	uid, perr := store.ParseUUID(problemID)
	if perr != nil {
		return api.AckOutcome{}, api.NewAckProblemNotFound(problemID)
	}

	// (1) problém existuje?
	p, err := a.problems.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.AckOutcome{}, api.NewAckProblemNotFound(problemID)
		}
		return api.AckOutcome{}, api.NewAckInternal()
	}

	// (2) trvalý mute (state==muted) = konflikt s aktívnym mute-pravidlom (409).
	// Aktívny problem-ack (nie trvalý mute) sem NEPATRÍ — to je legitímne opakovanie.
	if p.State == "muted" {
		return api.AckOutcome{}, api.NewAckConflict()
	}

	// (3) create-or-replace: TTL už overené handlerom (1..max → 422), tu len
	// obrana; prázdna nota = NULL (audit "prečo" rozlíši, flowack.go:57 precedens).
	if ttlHours < 1 {
		return api.AckOutcome{}, api.NewAckTTLNonPositive(ttlHours)
	}
	if ttlHours > a.maxTTL {
		return api.AckOutcome{}, api.NewAckTTLTooLong(ttlHours, a.maxTTL)
	}
	// (4) extend-or-create (E-10 nemá Update): aktívny problem-ack = DELETE +
	// CREATE (reset expires_at od teraz), inak čistý CREATE — v acknowledgeExtend,
	// aby Acknowledge zostal pod funlen limitom. Validation ladder (404 problém →
	// 409 muted → 422 TTL) ostáva v Acknowledge pred týmto volaním, poradie returnov
	// identické s pôvodným inline blokom.
	return a.acknowledgeExtend(ctx, p.ID.String(), problemID, kind, note, ttlHours, a.now().UTC())
}

// acknowledgeExtend — "extend-or-create" aktívneho problem-ack (E-10 nemá Update):
// ak už existuje aktívny problem-ack na cieľ, DELETE + CREATE (reset expires_at
// od teraz, nie sčítanie — "acknowledge now"); inak čistý CREATE. Volajúci
// (Acknowledge) už overil existenciu problému (404 ladder), trvalý mute (409) aj
// TTL (1..maxTTL → 422) — sem vstupuje až po tejto validácii, takže poradie
// returnov je identické s pôvodným inline blokom. kind/note sa dorábajú tu
// (prázdny kind → problemAckKind, prázdna note → NULL; flowack.go:57 precedent).
func (a problemAckAdapter) acknowledgeExtend(ctx context.Context, target, problemID, kind, note string, ttlHours int, now time.Time) (api.AckOutcome, error) {
	k := kind
	if k == "" {
		k = problemAckKind // FlowAcknowledgement nemá required kind (openapi.go:1545)
	}
	noteText := store.NullText()
	if note != "" {
		noteText = store.Text(note)
	}
	expires := now.Add(time.Duration(ttlHours) * time.Hour)
	id := store.NewID()
	// Existujúci aktívny problem-ack = predĺženie: DELETE + CREATE.
	if existing, ok := a.findActiveProblemAck(ctx, target); ok {
		if derr := a.acks.Delete(ctx, existing.ID); derr != nil && !isNotFound(derr) {
			return api.AckOutcome{}, api.NewAckInternal()
		}
	}
	if err := a.acks.Create(ctx, store.Acknowledgement{
		ID:        id,
		Kind:      k,
		Target:    target,
		TTLHours:  int32(ttlHours), // #nosec G115 -- ttlHours ∈ <1,168> (validácia v Acknowledge: NewAckTTLNonPositive <1 / NewAckTTLTooLong > maxTTL), bezpečné zúženie — precedens requirement no. 46 audit.go:214, config.go boundedInt32Var
		Note:      noteText,
		CreatedBy: "", // requirement auth mimo rozsahu: systémový zápis (anon), rovnaký fallback ako anonymousSubject
		ExpiresAt: expires,
	}); err != nil {
		return api.AckOutcome{}, api.NewAckInternal()
	}
	return api.AckOutcome{
		AckID:     id.String(),
		Kind:      k,
		Target:    problemID,
		TTLHours:  ttlHours,
		Note:      note,
		ExpiresAt: expires,
		AckedAt:   now,
	}, nil
}

// Unacknowledge — frozen-spec S3: predčasné zrušenie ack (re-arm). kind-agnostic
// (problem AJ flow ack): (1) ack existuje (404), (2) je aktívny (inak 409
// Inactive), (3) DELETE. Úspech = 200 s telom, ExpiresAt nulový ("ack už neplatí").
func (a problemAckAdapter) Unacknowledge(ctx context.Context, ackID string) (api.AckOutcome, error) {
	if ackID == "" {
		return api.AckOutcome{}, api.NewAckNotFound(ackID)
	}
	uid, perr := store.ParseUUID(ackID)
	if perr != nil {
		return api.AckOutcome{}, api.NewAckNotFound(ackID)
	}
	ack, err := a.acks.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.AckOutcome{}, api.NewAckNotFound(ackID)
		}
		return api.AckOutcome{}, api.NewAckInternal()
	}
	// Už neaktívny/expirovaný → 409 (nie je čo re-armovať; flow-ack precedent).
	if !ack.ExpiresAt.After(a.now().UTC()) {
		return api.AckOutcome{}, api.NewAckInactive(ackID)
	}
	if derr := a.acks.Delete(ctx, uid); derr != nil {
		if isNotFound(derr) {
			return api.AckOutcome{}, api.NewAckNotFound(ackID)
		}
		return api.AckOutcome{}, api.NewAckInternal()
	}
	// Target je UUID text (problem-ack) alebo flow meno (flow-ack) — vracia sa
	// verbatim, kind-agnostic route (frozen-spec: "Target flow or problem both
	// allowed"). ExpiresAt zámerne nulový: re-arm = ack už neplatí → DTO pole
	// vynechané (omitempty, problemack.go:218).
	return api.AckOutcome{
		AckID:  ack.ID.String(),
		Kind:   ack.Kind,
		Target: ack.Target,
	}, nil
}

// findActiveProblemAck — aktívny problem-ack pre cieľ (mute inventár). Vráti
// prvý nájdený neprekročený ack kind==problem, target==problemID. Chyba čítania
// → (zero,false) = "žiadny aktívny" (nezablokujeme ack pre chybu inventára).
func (a problemAckAdapter) findActiveProblemAck(ctx context.Context, target string) (store.Acknowledgement, bool) {
	acks, err := a.acks.ListActive(ctx, a.now().UTC(), maxAckListLimit)
	if err != nil {
		return store.Acknowledgement{}, false
	}
	for _, ack := range acks {
		if ack.Kind == problemAckKind && ack.Target == target {
			return ack, true
		}
	}
	return store.Acknowledgement{}, false
}

// maxAckListLimit — strop ListActive (prakticky neobmedzene; precedens
// MaxInt32 ackReadAdapter/listActive — viazaná tabuľa mutov, desiatky riadkov).
const maxAckListLimit = 1000

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
