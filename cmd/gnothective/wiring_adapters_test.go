// CT-1 DELIVERABLE 6 — mappingové adaptéry kompozičného koreňa
// (flowack, kapacitný dohľad, idempotency E-15, Orbit E-14, cursor/not-found
// pomôcky). Sú to tenké vrstvy bez logiky, práve preto sú nebezpečné ticho:
// prehoditené položia mut, klamú o hĺbke fronty alebo zrazia replikovanú
// mutáciu. Testy sú fake-based (žiadna DB), merajú VÝSTUP adaptéra.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestFlowAckStoreCreateAndDelete — E-10 rukoväť: Create vráti kanonické UUID
// (core nesmie vidieť pgtype), note "" = NULL (audit rozlíši „bez poznámky"),
// expires_at UTC, TTL mimo int32 = chyba EŠTE pred repom. Delete s neplatným
// ID nesmie ticho zmazať nič iné.
func TestFlowAckStoreCreateAndDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ackRepo := &ct6AckRepo{}
	s := flowAckStore{acks: ackRepo}

	expires := time.Date(2026, 9, 14, 10, 0, 0, 0, time.FixedZone("CEST", 2*3600))
	id, err := s.Create(ctx, triage.AckRecord{
		Flow: "prometheus_node_health", TTLHours: 24, CreatedBy: "ops",
		ExpiresAt: expires,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, pErr := store.ParseUUID(id); pErr != nil {
		t.Errorf("vrátená rukoväť = %q, chcem kanonické UUID", id)
	}
	rec := ackRepo.last
	if rec.Kind != flowAckKind || rec.Target != "prometheus_node_health" || rec.TTLHours != 24 {
		t.Errorf("riadok = %+v, chcem kind=flow/target=flow/ttl=24", rec)
	}
	if rec.Note.Valid {
		t.Errorf("prázdna nota musí byť NULL (audit), dostali sme %q", rec.Note.String)
	}
	if !rec.ExpiresAt.Equal(expires.UTC()) {
		t.Errorf("expires_at = %v, chcem UTC %v", rec.ExpiresAt, expires.UTC())
	}
	if rec.ID.String() != id {
		t.Errorf("ID riadku = %v, nesedí s rukoväťou %s", rec.ID, id)
	}

	// Nota sa musí líšiť od NULL (vedome prázdna poznámka je údaj).
	ackRepo.last = store.Acknowledgement{}
	if _, err := s.Create(ctx, triage.AckRecord{Flow: "f", Note: " ", ExpiresAt: expires}); err != nil {
		t.Fatalf("Create s notou: %v", err)
	}
	if got := ackRepo.last.Note; !got.Valid || got.String != " " {
		t.Errorf("nota = %+v, chcem text ' '", got)
	}

	// TTL outside int32: fail-fast, žiadny INSERT.
	calls := ackRepo.calls
	if _, err := s.Create(ctx, triage.AckRecord{Flow: "f", TTLHours: math.MaxInt32 + 1, ExpiresAt: expires}); err == nil {
		t.Error("TTL mimo int32 musí byť chyba (G115)")
	} else if !strings.Contains(err.Error(), "TTL") {
		t.Errorf("chyba musí meneť TTL: %v", err)
	}
	if ackRepo.calls != calls {
		t.Error("pri odmietnutom TTL sa nesmie nič zapísať")
	}

	// Chyba repa sa obalí s flowom (na linke inak nevíme, ktorý mut zlyhal).
	ackRepo.createErr = errors.New("db down")
	if _, err := s.Create(ctx, triage.AckRecord{Flow: "broken-flow", ExpiresAt: expires}); err == nil ||
		!strings.Contains(err.Error(), "broken-flow") {
		t.Errorf("chyba Create = %v, chcem obalenie s flowom", err)
	}

	// Delete: neplatné ID = chyba pred repom; chyba repa = chyba (ticho by
	// nechalo mut, ktorý nikto nevlastní).
	if err := s.Delete(ctx, "zle-id"); err == nil || !strings.Contains(err.Error(), "zle-id") {
		t.Errorf("delete neplatného ID = %v", err)
	}
	if ackRepo.deleted.Valid {
		t.Error("pri zle ID sa nesmaž nič")
	}
	ackRepo.deleteErr = store.ErrNotFound
	if err := s.Delete(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("delete chyba repa = %v, chcem ErrNotFound nahor", err)
	}
	ackRepo.deleteErr = nil
	if err := s.Delete(ctx, id); err != nil {
		t.Errorf("delete = %v, chcem nil", err)
	}
	if got := ackRepo.deleted.String(); got != id {
		t.Errorf("zmazané ID = %s, chcem %s", got, id)
	}
}

// TestFlowAckNotifierReArmIsVisible — re-arm musí ostať počuteľný (flow opäť
// produkuje počas mutu): WARN s podielom, dôvodom, počtom nových signatúr a
// časom UTC. nil logger = slog.Default (žiadny panic).
func TestFlowAckNotifierReArmIsVisible(t *testing.T) {
	t.Parallel()
	buf := &bytes.Buffer{}
	flowAckNotifier{log: slog.New(slog.NewJSONHandler(buf, nil))}.NotifyFlowReArmed(triage.ReArmNotice{
		Flow: "orbix_db", Reason: "new_signatures", NewShare: 0.42,
		NewSignatures: []triage.NewSignature{
			{Fingerprint: "fp-a", Events: 4, Severity: "high", Share: 0.3},
			{Fingerprint: "fp-b", Events: 1, Severity: "low", Share: 0.12},
		},
		At: time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC),
	})

	var ev map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &ev); err != nil {
		t.Fatalf("notifikácia nie je JSON záznam: %v (%s)", err, buf)
	}
	if ev["level"] != "WARN" {
		t.Errorf("úroveň = %v, chcem WARN", ev["level"])
	}
	for k, want := range map[string]any{"flow": "orbix_db", "reason": "new_signatures", "new_signatures": float64(2)} {
		if ev[k] != want {
			t.Errorf("pole %s = %v, chcem %v", k, ev[k], want)
		}
	}
	if ev["new_share"] != 0.42 {
		t.Errorf("new_share = %v, chcem 0.42", ev["new_share"])
	}
	if at, _ := ev["at"].(string); at != "2026-09-14T08:00:00Z" {
		t.Errorf("at = %v, chcem ASCII RFC3339 UTC", ev["at"])
	}

	flowAckNotifier{}.NotifyFlowReArmed(triage.ReArmNotice{Flow: "x"})
}

// TestFlowAckCounterCountsMutedPerFlow — kontrakt gnothective_flow_ack_events_total
// {flow} („mute nič nestráca"): počítadlo MUSÍ mať label flow
// inak sa muty zlejú do jedného radu a tvrdenie sa nedá overiť.
func TestFlowAckCounterCountsMutedPerFlow(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	c := flowAckCounter{m: m}
	c.AddMutedFlowEvents("flow-a", 4)
	c.AddMutedFlowEvents("flow-a", 6)
	c.AddMutedFlowEvents("flow-b", 1)

	ex := parseExposition(t, tgt.scrape(t))
	got := map[string]float64{}
	for _, s := range ex.samplesNamed("gnothective_flow_ack_events_total") {
		got[s.labels["flow"]] += s.value
	}
	if got["flow-a"] != 10 || got["flow-b"] != 1 {
		t.Errorf("počty po flow = %v, chcem flow-a=10 flow-b=1", got)
	}
	flowAckCounter{}.AddMutedFlowEvents("flow-a", 1)
}

// TestQueueSnapshotMapping — kapacitný dohľad (requirement): príchody sa neptajú na
// nerovnako široké okno (prvý tik (now,now]), limit pre „všetky" sa nesmie
// preplížiť cez int32 a Score -1 musí rozlíšiť „bez skóre" od „skóre 0"
// (inak by neskórovaná položka vyzerala ako najnižšia priorita).
func TestQueueSnapshotMapping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	score := 3.5
	probRepo := &ct6ProblemRepo{
		depth: 7, arrivals: 2,
		oldest: []store.ProblemInstance{
			{ID: store.NewID(), Fingerprint: "fp-scored", FirstSeen: time.Now(), PriorityScore: &score},
			{ID: store.NewID(), Fingerprint: "fp-unscored", FirstSeen: time.Now()},
			{ID: store.NewID(), Fingerprint: "fp-nosev", FirstSeen: time.Now(),
				SeverityMedian: store.Text("high"), PriorityScore: &score},
		},
	}
	snap, err := problemQueue{repos: store.Repos{Problems: probRepo}}.Snapshot(ctx,
		time.Now().Add(-time.Hour), time.Now(), 5)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Depth != 7 || snap.Arrivals != 2 {
		t.Errorf("snapshot = %+v, chcem depth=7 arrivals=2", snap)
	}
	if probRepo.arrivalCalls != 1 || probRepo.oldestLimit != 5 {
		t.Errorf("volania: arrivals=%d limit=%d, chcem 1 a 5", probRepo.arrivalCalls, probRepo.oldestLimit)
	}
	if len(snap.Oldest) != 3 {
		t.Fatalf("položiek = %d, chcem 3", len(snap.Oldest))
	}
	if snap.Oldest[0].Score != 3.5 || snap.Oldest[0].ID == "" {
		t.Errorf("položka so skóre = %+v", snap.Oldest[0])
	}
	if snap.Oldest[1].Score != -1 {
		t.Errorf("bez skóre = %v, chcem -1 (nie 0)", snap.Oldest[1].Score)
	}
	if snap.Oldest[1].Severity != "" || snap.Oldest[2].Severity != "high" {
		t.Errorf("severity NULL sa nesmie vynájsť: %q / %q", snap.Oldest[1].Severity, snap.Oldest[2].Severity)
	}

	// nulové okno (now, now] = žiadny dopyt na príchody; oldest<=0 = MaxInt32.
	probRepo.arrivalCalls = 0
	now := time.Now()
	q := problemQueue{repos: store.Repos{Problems: probRepo}}
	if _, err := q.Snapshot(ctx, now, now, 0); err != nil {
		t.Fatalf("Snapshot nulové okno: %v", err)
	}
	if probRepo.arrivalCalls != 0 {
		t.Errorf("nulové okno musí vynechať dopyt na príchody (volania %d)", probRepo.arrivalCalls)
	}
	if probRepo.oldestLimit != math.MaxInt32 {
		t.Errorf("limit pre 'všetky' = %d, chcem MaxInt32", probRepo.oldestLimit)
	}

	// každá z troch ciest DB sa musí vrátiť s kontextom (inaky je alert na
	// linke neidentifikovateľný).
	for _, tc := range []struct {
		which string
		limit int
	}{
		{"depth", 5}, {"arrivals", 5}, {"oldest", 5},
	} {
		probRepo.fail = tc.which
		_, err := problemQueue{repos: store.Repos{Problems: probRepo}}.
			Snapshot(ctx, now.Add(-time.Hour), now, tc.limit)
		if err == nil || !strings.Contains(err.Error(), "cmd: queue") {
			t.Errorf("zlyhanie %s = %v, chcem obalenú chybu", tc.which, err)
		}
		probRepo.fail = ""
	}
}

// TestIdempotencyClaimStateTranslation — E-15 → api preklad bez interpretácie:
// neznámy stav MUSÍ byť chyba (tichý default by povolil mutáciu v stave,
// ktorý nepoznám); completed prenáša response_hash; chyba repa sa obalí.
func TestIdempotencyClaimStateTranslation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	idem := &ct6IdemRepo{}
	s := idempotencyStore{repo: idem}

	for _, tc := range []struct {
		state    store.IdempotencyClaimState
		want     api.ClaimStatus
		wantHash string
	}{
		{store.IdempotencyClaimed, api.ClaimClaimed, ""},
		{store.IdempotencyInFlight, api.ClaimPending, ""},
		{store.IdempotencyCompleted, api.ClaimCompleted, "sha256:ab"},
	} {
		idem.claim = store.IdempotencyClaim{State: tc.state, ResponseHash: tc.wantHash}
		got, err := s.Claim(ctx, "k", "sub", "/v1/ack", time.Minute)
		if err != nil {
			t.Fatalf("Claim(%s): %v", tc.state, err)
		}
		if got.Status != tc.want || got.ResponseHash != tc.wantHash {
			t.Errorf("stav %s → %+v, chcem %v/hash %q", tc.state, got, tc.want, tc.wantHash)
		}
	}

	idem.claim = store.IdempotencyClaim{State: store.IdempotencyClaimState("neznamy")}
	if _, err := s.Claim(ctx, "k", "sub", "/v1/ack", time.Minute); err == nil ||
		!strings.Contains(err.Error(), "neznamy") {
		t.Errorf("neznámy stav = %v, chcem chybu s hodnotou", err)
	}

	idem.tryErr = errors.New("db down")
	if _, err := s.Claim(ctx, "k", "sub", "/v1/ack", time.Minute); err == nil {
		t.Error("chyba repa musí prejsť nahor")
	}
	idem.tryErr = nil

	idem.setErr = store.ErrNotFound
	if err := s.Complete(ctx, "k", "sub", "sha256:cd"); err == nil ||
		!errors.Is(err, store.ErrNotFound) {
		t.Errorf("Complete po purge = %v, chcem ErrNotFound obalené", err)
	}
	idem.setErr = nil
	if err := s.Complete(ctx, "k", "sub", "sha256:cd"); err != nil {
		t.Errorf("Complete = %v, chcem nil", err)
	}
	if idem.savedHash != "sha256:cd" {
		t.Errorf("uložený hash = %q", idem.savedHash)
	}
}

// TestOrbitEnvSnapshotNullSeverity — "" z API je „žiadny nedávny nález" = NULL
// (agregácie majú NULL ako neznáme), nie empty string.
func TestOrbitEnvSnapshotNullSeverity(t *testing.T) {
	t.Parallel()
	envRepo := &ct6OrbitEnvRepo{}
	s := orbitEnvStore{repos: store.Repos{OrbitEnv: envRepo}}
	synced := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)

	if err := s.UpsertEnvSnapshot(t.Context(), ingest.EnvSnapshot{
		Source: "orbit-dev", State: "ok", Trend: []byte(`{"d":"flat"}`),
		LastFinding: []byte(`{"id":"x"}`), SyncedAt: synced,
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if envRepo.last.MaxSeverityRecent.Valid {
		t.Errorf("bez nálezu = NULL, dostali sme %q", envRepo.last.MaxSeverityRecent.String)
	}
	// jsonb polia (trend/last_finding) musia prejsť bez úpravy — core ich
	// serializuje, adaptér nesmie nič preparsovať.
	if string(envRepo.last.Trend) != `{"d":"flat"}` || string(envRepo.last.LastFinding) != `{"id":"x"}` {
		t.Errorf("jsonb polia = %s/%s, chcem bez zmeny", envRepo.last.Trend, envRepo.last.LastFinding)
	}

	if err := s.UpsertEnvSnapshot(t.Context(), ingest.EnvSnapshot{
		Source: "orbit-dev", State: "ok", MaxSeverityRecent: "high", SyncedAt: synced,
	}); err != nil {
		t.Fatalf("Upsert so závažnosťou: %v", err)
	}
	if got := envRepo.last; got.MaxSeverityRecent.String != "high" || got.Source != "orbit-dev" ||
		!got.SyncedAt.Equal(synced) {
		t.Errorf("snapshot = %+v", got)
	}
}

// TestAckAfterCursorStrictlyAfter — keyset paginácia musí byť PRÍSNE za
// kurzorom (inak sa posledná položka opakuje donekonečna) a pri rovnosti času
// musi rozhodovať lexikálne poradie UUID (rovnaké ako DB triedenie).
func TestAckAfterCursorStrictlyAfter(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	low := ct6UUID("00000000-0000-0000-0000-000000000001")
	high := ct6UUID("ffffffff-ffff-ffff-ffff-ffffffffffff")
	cursor := &api.ReadCursor{Ts: ts, ID: uuidText(low)}

	cases := []struct {
		name string
		row  store.Acknowledgement
		want bool
	}{
		{"neskorší čas", store.Acknowledgement{ID: low, ExpiresAt: ts.Add(time.Minute)}, true},
		{"starší čas", store.Acknowledgement{ID: high, ExpiresAt: ts.Add(-time.Minute)}, false},
		{"rovnaký čas väčšie id", store.Acknowledgement{ID: high, ExpiresAt: ts}, true},
		{"rovnaký čas menšie id", store.Acknowledgement{ID: low, ExpiresAt: ts}, false},
		{"úplne rovnaká pozícia", store.Acknowledgement{ID: low, ExpiresAt: ts}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ackAfterCursor(cursor, tc.row); got != tc.want {
				t.Errorf("ackAfterCursor = %v, chcem %v", got, tc.want)
			}
		})
	}
}

// TestIsNotFoundReadsStoreWrapping — čítanie E-04/E-05 rozlišuje 404 od 500
// iba cez errors.Is; store chybu obaľuje, preto musí fungovať aj obalená.
func TestIsNotFoundReadsStoreWrapping(t *testing.T) {
	t.Parallel()
	if !isNotFound(store.ErrNotFound) {
		t.Error("nahá ErrNotFound musí byť not-found")
	}
	if !isNotFound(fmt.Errorf("store: nejaky read: %w", store.ErrNotFound)) {
		t.Error("obrazená ErrNotFound musí byť not-found (inak 404 → 500)")
	}
	if isNotFound(errors.New("connection refused")) || isNotFound(nil) {
		t.Error("iná chyba nesmie byť not-found (inak výpadok DB zmizne 500)")
	}
}

// TestSlotBusyProviderSetSwapsProducer — gauge sa registruje skôr, než vznikne
// allocator; `set` musí producer vymeniť bez data race a `value` musí čítať
// aktuálny zdroj (inak gauge navždy klame nulou).
func TestSlotBusyProviderSetSwapsProducer(t *testing.T) {
	t.Parallel()
	p := &slotBusyProvider{}
	if got := p.value(); got != 0 {
		t.Errorf("pred produkentom = %v, chcem 0", got)
	}
	p.set(func() int { return 3 })
	if got := p.value(); got != 3 {
		t.Errorf("s producentom = %v, chcem 3", got)
	}
	p.set(func() int { return 0 })
	if got := p.value(); got != 0 {
		t.Errorf("po uvoľnení slotov = %v, chcem 0", got)
	}
	p.set(nil)
	if got := p.value(); got != 0 {
		t.Errorf("po zrušení produkenta = %v, chcem 0", got)
	}
}

// ------------------------------------------------------------- faky ---------

// ct6UUID — kanonický UUID z textu (kvôli deterministickému kurzoru).
func ct6UUID(text string) pgtype.UUID {
	id, err := store.ParseUUID(text)
	if err != nil {
		panic(err)
	}
	return id
}

// ct6AckRepo — riaditeľné E-10 úložisko (Create/Delete chyby, zachytí riadok).
type ct6AckRepo struct {
	store.AcknowledgementRepository

	last       store.Acknowledgement
	calls      int
	createErr  error
	deleteErr  error
	deleted    pgtype.UUID
	listActive []store.Acknowledgement
	listCalls  int
}

func (r *ct6AckRepo) Create(_ context.Context, a store.Acknowledgement) error {
	r.calls++
	r.last = a
	return r.createErr
}

func (r *ct6AckRepo) Delete(_ context.Context, id pgtype.UUID) error {
	r.deleted = id
	return r.deleteErr
}

func (r *ct6AckRepo) ListActive(context.Context, time.Time, int32) ([]store.Acknowledgement, error) {
	r.listCalls++
	return r.listActive, nil
}

// ct6ProblemRepo — fronta s riaditeľnými chybami a zachyteným limitom.
type ct6ProblemRepo struct {
	store.ProblemRepository

	depth        int64
	arrivals     int64
	oldest       []store.ProblemInstance
	arrivalCalls int
	oldestLimit  int32
	fail         string // depth|arrivals|oldest
}

func (r *ct6ProblemRepo) CountQueue(context.Context) (int64, error) {
	if r.fail == "depth" {
		return 0, errors.New("stub: count queue")
	}
	return r.depth, nil
}

func (r *ct6ProblemRepo) CountCreatedBetween(context.Context, time.Time, time.Time) (int64, error) {
	r.arrivalCalls++
	if r.fail == "arrivals" {
		return 0, errors.New("stub: count created")
	}
	return r.arrivals, nil
}

func (r *ct6ProblemRepo) ListQueueOldest(_ context.Context, limit int32) ([]store.ProblemInstance, error) {
	r.oldestLimit = limit
	if r.fail == "oldest" {
		return nil, errors.New("stub: list oldest")
	}
	return r.oldest, nil
}

// ct6IdemRepo — E-15 tabuľa s riaditeľným stavom claimu.
type ct6IdemRepo struct {
	store.IdempotencyRepository

	claim     store.IdempotencyClaim
	tryErr    error
	setErr    error
	savedHash string
}

func (r *ct6IdemRepo) TryClaim(context.Context, string, string, string, time.Duration) (store.IdempotencyClaim, error) {
	return r.claim, r.tryErr
}

func (r *ct6IdemRepo) SetResponse(_ context.Context, _, _, hash string) error {
	r.savedHash = hash
	return r.setErr
}

// ct6OrbitEnvRepo — E-14 snapshot, nechá sa prečítať späť.
type ct6OrbitEnvRepo struct {
	store.OrbitEnvRepository

	last store.OrbitEnvSnapshot
}

func (r *ct6OrbitEnvRepo) UpsertEnvSnapshot(_ context.Context, snap store.OrbitEnvSnapshot) error {
	r.last = snap
	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
