// FlowAck adaptéry (requirement) — kompozičný koreň.
//
// Vrstvenie §4.5: core/triage nepozná store ani telemetry, store
// nepozná core. triage.FlowAck pracuje výhradne nad vlastnými seam-y
// (AckStore, FlowEventStats, AckNotifier, AckEventCounter) a nad vlastnými
// typmi (AckRecord, FingerprintSample, ReArmNotice); tento súbor je JEDINÉ
// miesto, kde sa skladajú na store repository a telemetry inštrumenty.
// Rovnaké pravidlo kompozície ako orbitEnvStore (requirement), lokiPullStore
// (requirements) a problemQueue (requirement): adaptér obsahuje len mapping
// žiadnu rozhodovaciu logiku — jediný kontrolný bod je kompilácia.
//
// Perzistencia ack („Stav per flow perzistentný v DB"): E-10
// acknowledgement, kind='flow' (migrácia 000011). ŽIADNA nová tabuľa:
// acknowledge = INSERT riadku, mute stav = prítomnosť neprekročeného riadku,
// re-arm = DELETE. Problem-ack (F-211, lifecycle.go) zdieľa tú istú tabuľu,
// preto ListActive filtruje kind='flow' — ostatné riadky nie sú naša
// zodpovednosť a museli by sa vrátiť ako cudzie muty.
//
// CreatedAt E-10 NEMÁ — core si ho odvodzuje ako expires_at − ttl_hours
// (triage.AckRecord.createdAt), preto ho adapter nikde neinventuje.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// flowAckKind — diskriminátor E-10 pre flow-ack (migrácia 000011 CHECK
// kind IN ('flow','problem')). problem-ack (F-211) má inú hodnotu.
const flowAckKind = "flow"

// flowAckStore — triage.AckStore nad store.AcknowledgementRepository (E-10).
//
// ID sa navonok prevádza na kanonický UUID text (core nesmie importovať
// pgtype, §4.5) a pri Create sa generuje tu (store.NewID = UUIDv7
// §5), lebo core potrebuje rukoväť na neskorší DELETE pri re-arme.
type flowAckStore struct {
	acks store.AcknowledgementRepository
}

func (s flowAckStore) Create(ctx context.Context, rec triage.AckRecord) (string, error) {
	id := store.NewID()
	// Prázdna nota = NULL (NULL-able stĺpec), nie empty string: audit
	// „prečo" rozlíši „bez poznámky" od „vedome prázdna poznámka".
	note := store.NullText()
	if rec.Note != "" {
		note = store.Text(rec.Note)
	}
	// G115 guard: TTL je v core validovaný (0 < ttl ≤ TTLMaxHours, default 168),
	// takže do int32 v E-10 schéme sa zmestí vždy — guard je fail-fast
	// poistka pre prípad budúceho uvoľnenia konfigurácie.
	if rec.TTLHours < 0 || rec.TTLHours > math.MaxInt32 {
		return "", fmt.Errorf("cmd: flowack create %s: TTL %d mimo rozsahu int32", rec.Flow, rec.TTLHours)
	}
	if err := s.acks.Create(ctx, store.Acknowledgement{
		ID:        id,
		Kind:      flowAckKind,
		Target:    rec.Flow,
		TTLHours:  int32(rec.TTLHours),
		Note:      note,
		CreatedBy: rec.CreatedBy,
		ExpiresAt: rec.ExpiresAt.UTC(),
	}); err != nil {
		return "", fmt.Errorf("cmd: flowack create %s: %w", rec.Flow, err)
	}
	return id.String(), nil
}

// ListActive — neprekročené ACK riadky (expires_at > now). Repo má povinný
// limit; core chce „všetky", preto MaxInt32 (prakticky neobmedzene — reálne
// utlmených flowov je desiatky, §1.2). kind filtrujeme tu: tabuľa
// drží aj problem-ack, ktoré sem nepatria.
func (s flowAckStore) ListActive(ctx context.Context, now time.Time) ([]triage.AckRecord, error) {
	rows, err := s.acks.ListActive(ctx, now.UTC(), math.MaxInt32)
	if err != nil {
		return nil, fmt.Errorf("cmd: flowack list active: %w", err)
	}
	out := make([]triage.AckRecord, 0, len(rows))
	for _, r := range rows {
		if r.Kind != flowAckKind {
			continue
		}
		out = append(out, triage.AckRecord{
			ID:        r.ID.String(),
			Flow:      r.Target,
			TTLHours:  int(r.TTLHours),
			Note:      r.Note.String, // NULL → "" (core rozlíši podľa prázdneho textu)
			CreatedBy: r.CreatedBy,
			ExpiresAt: r.ExpiresAt,
		})
	}
	return out, nil
}

// Delete — re-arm: ack riadok už neplatí. store vráti ErrNotFound pri 0
// riadkoch; core volá len pre IDs, ktoré sám dostal z Create/ListActive,
// takže nenájdený riadok je ozajstná anomália (nie bežná vetva) a šíri sa
// ako chyba — ticho by nechalo mut, ktorý nikdo nevlastní.
func (s flowAckStore) Delete(ctx context.Context, id string) error {
	uuid, err := store.ParseUUID(id)
	if err != nil {
		return fmt.Errorf("cmd: flowack delete id %q: %w", id, err)
	}
	if err := s.acks.Delete(ctx, uuid); err != nil {
		return fmt.Errorf("cmd: flowack delete %s: %w", id, err)
	}
	return nil
}

// flowAckStats — triage.FlowEventStats nad FlowFingerprintStatsRepository
// (E-01 agregácia, repo_events.go).
//
// Store vracia riadky GROUP BY (fingerprint, severity) — rebríček severít
// pozná len domain (Weight), store ho nesmie importovať (§4.5)
// preto sa neagregujú v SQL (max() na texte by triedil lexikograficky:
// „low" > „high" = klam). Tu sa riadky zlučujú per fingerprint: eventy sa
// SČÍTAJÚ a severita je MAXIMUM podľa Weight — presne FingerprintSample.
type flowAckStats struct {
	stats store.FlowFingerprintStatsRepository
}

func (s flowAckStats) FlowFingerprintStats(ctx context.Context, flow string, since, until time.Time) ([]triage.FingerprintSample, error) {
	rows, err := s.stats.FingerprintStats(ctx, flow, since, until)
	if err != nil {
		return nil, fmt.Errorf("cmd: flowack fingerprint stats %s: %w", flow, err)
	}

	type agg struct {
		events int64
		sev    domain.Severity
	}
	byFP := make(map[string]*agg, len(rows))
	order := make([]string, 0, len(rows)) // poradie príchodu = deterministický výstup
	for _, r := range rows {
		a := byFP[r.Fingerprint]
		if a == nil {
			a = &agg{sev: domain.Severity(r.Severity)}
			byFP[r.Fingerprint] = a
			order = append(order, r.Fingerprint)
		}
		a.events += r.Events
		if cand := domain.Severity(r.Severity); cand.Weight() > a.sev.Weight() {
			a.sev = cand
		}
	}

	out := make([]triage.FingerprintSample, 0, len(byFP))
	for _, fp := range order {
		a := byFP[fp]
		out = append(out, triage.FingerprintSample{Fingerprint: fp, Events: a.events, Severity: a.sev})
	}
	return out, nil
}

// flowAckNotifier — triage.AckNotifier nad slog (requirement
// „notifikácia acknowledged flow produkuje nový signál"). Frozen-spec
// predpoklad 4: SMTP/SSE transport NIE je súčasť requirement — tu je len hlas no
// (logový riadok), ktorý nadväzujúca úloha povýši na skutočnú notifikáciu.
// Ručný re-arm sa neoznamuje (core ho cez seam neposiela).
type flowAckNotifier struct{ log *slog.Logger }

func (n flowAckNotifier) logger() *slog.Logger {
	if n.log != nil {
		return n.log
	}
	return slog.Default()
}

func (n flowAckNotifier) NotifyFlowReArmed(e triage.ReArmNotice) {
	n.logger().Warn("acknowledged flow produkuje nový signál — auto re-arm (mute zrušený)",
		"flow", e.Flow,
		"reason", e.Reason,
		"new_share", e.NewShare,
		"new_signatures", len(e.NewSignatures),
		"at", e.At.UTC().Format(time.RFC3339))
}

// flowAckCounter — triage.AckEventCounter nad gnothective_flow_ack_events_total
// {flow} (kontrakt §2.8). Miera „mute nič nestráca": utlmený flow
// naďalej produkuje a počítá sa. Label flow je bounded (mená dodáva Orbit,
// desiatky — §1.2), rovnako ako label source pri truncáciách.
//
// Observe beží na hot path bez contextu → sčítanie ide cez Background ctx
// (počítadlo je fire-and-forget, žiadna požiadavka na rušenie).
type flowAckCounter struct{ m *telemetry.Metrics }

func (c flowAckCounter) AddMutedFlowEvents(flow string, n int64) {
	if c.m == nil {
		return
	}
	c.m.FlowAckEventsTotal.Add(context.Background(), n,
		metric.WithAttributes(attribute.String("flow", flow)))
}

// newFlowAck — montáž FlowAck stroja na store + telemetry + config. Kompozičný
// koreň je jediné miesto, kde sa stretáva triage so store a telemetry
// (§4.5). Obnaženie revalidačných parametrov
//   - TTLMaxHours ← config.AckTTLMaxHours (GNOT_ACK_TTL_MAX, E6)
//   - RevalidateEvery ← config.TriageAckRevalidate (GNOT_TRIAGE_ACK_REVALIDATE,
//     defaulta viazaná)
//
// Restore (obnova ack stavu z E-10) je SÚČASŤ montáže a vracia chybu:
// volajúci (serve) ju berie fatálne, lebo bez obnoveného muty by prvé okno
// po reštarte tieklo neutlmené.
func newFlowAck(ctx context.Context, appCfg config.Config, pool *pgxpool.Pool,
	metrics *telemetry.Metrics, log *slog.Logger) (*triage.FlowAck, error) {
	repos := store.NewRepos(pool)
	flowAck := triage.NewFlowAck(
		triage.FlowAckConfig{
			TTLMaxHours:     appCfg.AckTTLMaxHours,
			RevalidateEvery: appCfg.TriageAckRevalidate,
		},
		triage.FlowAckDeps{
			Acks:     flowAckStore{acks: repos.Acks},
			Stats:    flowAckStats{stats: store.NewPgxEventRepository(pool)},
			Notifier: flowAckNotifier{log: log},
			Counter:  flowAckCounter{m: metrics},
			Logger:   log,
		},
	)
	if err := flowAck.Restore(ctx); err != nil {
		return nil, err
	}
	return flowAck, nil
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
