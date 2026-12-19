// requirement — akceptačné testy FlowAcknowledgementu
// F-203, §4.3, UC-11).
//
// DETERMINIZMUS: žiadny wall clock, žiadne spánky — hodiny idú cez
// FlowAckConfig.Now (fakeClock zdieľaný so statetracker_test.go). Jednotky
// (pitfall note): hrs/mins/secs násobia JEDENKRÁT, nikdy nie už-násobený
// Duration.
//
// Scenáre podľa dodávky (§4.3 veta po vete)
//
//	(a) mute počítá + fingerprintuje a NETVORÍ problem instances
//	(b) revalidačné okno = od posledného rechecku (staré eventy ignorované)
//	(c) ≥ 95 % známých signatúr → mute zostáva (recheck_ok)
//	(d) auto re-arm: nová signatúra ≥ 5 % ALEBO severity ≥ high; hranica
//	    95/5 rozhoduje v prospech re-armu
//	(e) zmena config-hashu → okamžitá revalidácia (bez čakania na tick)
//	(f) TTL: default 24 h, > max 168 h → ErrAckTTLTooLong, ≤ 0 → ErrAckTTLNonPositive
//	(g) Restore z E-10 prežije reštart procesu
//	(h) bootstrap: mute bez histórie ustanoví baseline prvným oknom
//
// I/O je výhradne cez seam-y (memAcks / fakeStats / recNotifier / recCounter)
// — presne tie montuje kompozičný koreň cmd/gnothective/flowack.go.
package triage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// hrs — jednotka NÁSobená práve raz (pitfall note); fakeClock/mins/secs
// pochádzajú z statetracker_test.go a quietLogger zo supervisor_test.go
// (ten istý balík, žiadna duplicitná helper definícia).
func hrs(n int) time.Duration { return time.Duration(n) * time.Hour }

// ---- fake-y seam-ov --------------------------------------------------------

// statsCall — jeden dotaz na distribúciu (okno je súčasť kontraktu, testuje sa).
type statsCall struct {
	flow  string
	since time.Time
	until time.Time
}

// fakeStats — FlowEventStats s voliteľnou chybou. Rozlíšenie baseline/okno je
// podľa DOLNEJ hranice: baselineFor sa pýta „všetko pred ack" (nulový since),
// revalidácia vždy podá lastRecheck alebo created_at.
type fakeStats struct {
	mu          sync.Mutex
	calls       []statsCall
	baseline    []FingerprintSample
	window      []FingerprintSample
	baselineErr error
	windowErr   error
}

func (f *fakeStats) FlowFingerprintStats(_ context.Context, flow string, since, until time.Time) ([]FingerprintSample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, statsCall{flow: flow, since: since, until: until})
	if since.IsZero() {
		if f.baselineErr != nil {
			return nil, f.baselineErr
		}
		return f.baseline, nil
	}
	if f.windowErr != nil {
		return nil, f.windowErr
	}
	return f.window, nil
}

func (f *fakeStats) callsSnapshot() []statsCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]statsCall(nil), f.calls...)
}

// fpSample — štvorec na fixtúru distribúcie (sev "" = event bez nálezu).
func fpSample(fp string, events int64, sev string) FingerprintSample {
	return FingerprintSample{Fingerprint: fp, Events: events, Severity: domain.Severity(sev)}
}

// memAcks — AckStore v pamäti (E-10 kind='flow' perzistencia). Drži poradie
// vytvárania, aby ListActive bol deterministický (map iteration by nebol).
type memAcks struct {
	mu        sync.Mutex
	rows      map[string]AckRecord
	order     []string
	creates   int
	deletes   []string
	createErr error
	deleteErr error
}

func newMemAcks() *memAcks { return &memAcks{rows: make(map[string]AckRecord)} }

func (m *memAcks) Create(_ context.Context, rec AckRecord) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createErr != nil {
		return "", m.createErr
	}
	m.creates++
	id := fmt.Sprintf("ack-%03d", m.creates)
	rec.ID = id
	m.rows[id] = rec
	m.order = append(m.order, id)
	return id, nil
}

// ListActive — expires_at > now (lenivá expirácia na strane úschovne;
// reaper neexistuje na žiadnej strane).
func (m *memAcks) ListActive(_ context.Context, now time.Time) ([]AckRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AckRecord, 0, len(m.order))
	for _, id := range m.order {
		if r := m.rows[id]; r.ExpiresAt.After(now) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memAcks) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleteErr != nil {
		return m.deleteErr
	}
	if _, ok := m.rows[id]; !ok {
		return fmt.Errorf("ack riadok %s neexistuje", id)
	}
	delete(m.rows, id)
	m.deletes = append(m.deletes, id)
	return nil
}

func (m *memAcks) remaining() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

func (m *memAcks) createCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.creates
}

func (m *memAcks) deletedIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.deletes...)
}

// recNotifier — AckNotifier, ktorý si pamätá notifikácie (auto re-arm).
type recNotifier struct {
	mu      sync.Mutex
	notices []ReArmNotice
}

func (n *recNotifier) NotifyFlowReArmed(e ReArmNotice) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notices = append(n.notices, e)
}

func (n *recNotifier) snapshot() []ReArmNotice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]ReArmNotice(nil), n.notices...)
}

// recCounter — AckEventCounter (zrkadlo gnothective_flow_ack_events_total).
type recCounter struct {
	mu     sync.Mutex
	byFlow map[string]int64
}

func newRecCounter() *recCounter { return &recCounter{byFlow: make(map[string]int64)} }

func (c *recCounter) AddMutedFlowEvents(flow string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byFlow[flow] += n
}

func (c *recCounter) count(flow string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byFlow[flow]
}

// ackFix — montáž stroja so všetkými fake-y (žiadny skutočný store, žiadne
// hodiny mimoclk, žiadny telegram).
type ackFix struct {
	ack      *FlowAck
	acks     *memAcks
	stats    *fakeStats
	notifier *recNotifier
	counter  *recCounter
}

// newAckFix — FlowAck na hodinách clk s normovanými defaultami (cfg.Now sa
// podáva automaticky, aby test nemohol zabudnúť a nesčítavať wall clock).
func newAckFix(clk *fakeClock, cfg FlowAckConfig) *ackFix {
	if cfg.Now == nil {
		cfg.Now = clk.Now
	}
	f := &ackFix{
		acks:     newMemAcks(),
		stats:    &fakeStats{},
		notifier: &recNotifier{},
		counter:  newRecCounter(),
	}
	f.ack = NewFlowAck(cfg, FlowAckDeps{
		Acks:     f.acks,
		Stats:    f.stats,
		Notifier: f.notifier,
		Counter:  f.counter,
		Logger:   quietLogger(),
	})
	return f
}

// knownFPs — baseline signatúry, ktoré operátor uznal za šum.
var knownFPs = []FingerprintSample{fpSample("known1", 40, "low"), fpSample("known2", 12, "medium")}

// acknowledged — fixture s už utlmeným flowom (baseline known1/known2, okno
// voliteľné: windowArg nil = „len známe signatúry").
func acknowledged(t *testing.T, clk *fakeClock, flow string, window []FingerprintSample) *ackFix {
	t.Helper()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = knownFPs
	f.stats.window = window
	if _, err := f.ack.Acknowledge(context.Background(), flow, DefaultAckTTLHours, "známy false-positive", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	return f
}

// mustRec — read-model stavu musí existovať.
func mustRec(t *testing.T, a *FlowAck, flow string) domain.FlowAckRecord {
	t.Helper()
	rec, ok := a.FlowAckByName(flow)
	if !ok {
		t.Fatalf("stroj nepozná flow %q", flow)
	}
	return rec
}

const testFlow = "prometheus_node_health"

// ---- (a) mute počítá, nefarbí, nevytvára problémy --------------------------

func TestFlowAckMuteCountsEventsAndKeepsFingerprint(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)

	if !f.ack.Muted(testFlow) {
		t.Fatal("po acknowledge musí byť flow utlmený")
	}
	for i := range 7 {
		ev := FlowEvent{Flow: testFlow, Source: "prometheus",
			FlowType: domain.FlowTypeCondition, At: clk.Now(), Fingerprint: fmt.Sprintf("nh%02d", i)}
		if !f.ack.Observe(ev) {
			t.Fatalf("event #%d: Observe = false, utlmený flow musí vrátiť true", i)
		}
	}

	if got := f.counter.count(testFlow); got != 7 {
		t.Errorf("meter gnothective_flow_ack_events_total = %d, očakávam 7 (mute.POČÍTA, docs/03:258)", got)
	}
	rec := mustRec(t, f.ack, testFlow)
	if rec.State != domain.FlowAckNoise {
		t.Errorf("state = %s, očakávam acknowledged_noise", rec.State)
	}
	if rec.EventsWhileMuted != 7 {
		t.Errorf("events_while_muted = %d, očakávam 7", rec.EventsWhileMuted)
	}
	if rec.LastReason != AckReasonAcknowledged {
		t.Errorf("last_reason = %q, očakávam %q", rec.LastReason, AckReasonAcknowledged)
	}
	// Utlmený flow sa NEZMIZNÍ z inventára ani z počítadla — revalidácia má
	// čo počítať (fingerprinty sú E-01 fakt, mut ich nemaže).
	if got := f.counter.count("iný_flow"); got != 0 {
		t.Errorf("cudzí flow má počítadlo %d, očakávam 0", got)
	}
}

// muteFunnel — napodobnený ingest funnel: Observe je JEDINÁ brána, ktorou sa
// rozhoduje o problem_instance (rovnaký princíp sinku ako passiveFunnel
// v statetracker_test.go). Utlmený event → brána vráti true → žiadny problém.
type muteFunnel struct {
	ack      *FlowAck
	problems []domain.Problem
}

func (m *muteFunnel) ingest(ev FlowEvent) {
	if m.ack.Observe(ev) {
		return // mute: počítadlo + fingerprint ostali, problém NEVZNIKOL
	}
	m.problems = append(m.problems, domain.Problem{
		Fingerprint: ev.Fingerprint, Flow: ev.Flow, FirstSeen: ev.At, LastSeen: ev.At,
	})
}

// TestFlowAckMuteHasNoProblemSideEffects — AK „mut nevytvára problem
// instances, investigácie ani notifikácie" (§4.3). Kontrolný prúd
// (neutlmený flow) do sinku ZAPÍŠE — inak by „0" bol prázdny výrok.
func TestFlowAckMuteHasNoProblemSideEffects(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	m := &muteFunnel{ack: f.ack}

	for i := range 5 {
		m.ingest(FlowEvent{Flow: testFlow, Source: "prometheus", At: clk.Now(), Fingerprint: fmt.Sprintf("m%02d", i)})
	}
	// Kontrolný prúd: flow, ktorý nikto neacknul → problém vzniknúť MUSÍ.
	for i := range 2 {
		m.ingest(FlowEvent{Flow: "loki_app_logs", Source: "loki", At: clk.Now(), Fingerprint: fmt.Sprintf("p%02d", i)})
	}

	if len(m.problems) != 2 {
		t.Fatalf("problem instances = %d, očakávam 2 (len kontrolný neutlmený prúd)", len(m.problems))
	}
	for _, p := range m.problems {
		if p.Flow == testFlow {
			t.Errorf("utlmený flow vytvoril problem instance %s (AK porušená)", p.Fingerprint)
		}
	}
	if got := f.counter.count(testFlow); got != 5 {
		t.Errorf("počet utlmených eventov = %d, očakávam 5 — mute nesmie zahodiť ani počítadlo", got)
	}
	t.Logf("AK mute: 5 eventov spočítaných, 0 problem instances, kontrolný prúd %d", len(m.problems))
}

// Architektonická poistka (precedens TestStateTrackerHasNoProblemCreatingAPI):
// FlowAck nemá cestu k problému/notifikácii — re-arm oznamuje VÝHRADNE cez
// seam AckNotifier, ktorý plní kompozičný koreň. Rozhranie-seam nie je
// „func" riadok, preto Notifier v zoznam zakázaných slov nevadí.
func TestFlowAckHasNoProblemCreatingAPI(t *testing.T) {
	src, err := os.ReadFile("flowack.go")
	if err != nil {
		t.Fatalf("načítanie flowack.go: %v", err)
	}
	forbidden := []string{"problem", "investigac", "notif", "alert", "email", "smtp"}
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "func ") {
			continue
		}
		low := strings.ToLower(trimmed)
		for _, w := range forbidden {
			if strings.Contains(low, w) {
				t.Errorf("flowack.go deklaruje signatúru mimo rozsahu F-203: %s", trimmed)
			}
		}
	}
}

// ---- (b) revalidačné okno = od posledného rechecku -------------------------

func TestFlowAckRevalidateWindowStartsAtLastRecheck(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	ackedAt := clk.Now()

	if got := f.stats.callsSnapshot(); len(got) != 1 || !got[0].since.IsZero() {
		t.Fatalf("ack musi ustanoviti baseline dotazom bez dolnej hranice, volania: %+v", got)
	}

	// Prvé okno siaha po created_at (= expires_at − ttl), nie po reštart
	// procesu: od ack nesmie stratiť ani jeden event.
	clk.Advance(hrs(1))
	res, err := f.ack.Revalidate(context.Background(), testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if !res.Stays || res.ReArmed {
		t.Fatalf("známe signatúry → mute zostáva, dostali sme %+v", res)
	}
	calls := f.stats.callsSnapshot()
	if len(calls) != 2 {
		t.Fatalf("dotazov = %d, očakávam 2 (baseline + okno)", len(calls))
	}
	if !calls[1].since.Equal(ackedAt) {
		t.Errorf("prvé okno since = %s, očakávam created_at %s", calls[1].since, ackedAt)
	}
	if !calls[1].until.Equal(clk.Now()) {
		t.Errorf("prvé okno until = %s, očakávam teraz %s", calls[1].until, clk.Now())
	}
	firstRecheck := clk.Now()
	if rec := mustRec(t, f.ack, testFlow); !rec.LastRecheck.Equal(firstRecheck) {
		t.Errorf("last_recheck = %s, očakávam %s", rec.LastRecheck, firstRecheck)
	}

	// Druhé okno MUSÍ začínať na last_recheck: eventy pred ním už boli
	// posúdené (inak by sa ten istý šum počítal donekonečna a mute sa
	// hodnotil čoraz drahšie). Perióda ostáva pod TTL, inak by test meril
	// expiráciu a nie okno.
	clk.Advance(hrs(6))
	if _, err := f.ack.Revalidate(context.Background(), testFlow); err != nil {
		t.Fatalf("druhá Revalidate: %v", err)
	}
	calls = f.stats.callsSnapshot()
	if len(calls) != 3 {
		t.Fatalf("dotazov = %d, očakávam 3", len(calls))
	}
	if !calls[2].since.Equal(firstRecheck) {
		t.Errorf("druhé okno since = %s, očakávam last_recheck %s (staré eventy ignorované)",
			calls[2].since, firstRecheck)
	}
	if rec := mustRec(t, f.ack, testFlow); !rec.LastRecheck.Equal(clk.Now()) {
		t.Errorf("last_recheck = %s, očakávam %s", rec.LastRecheck, clk.Now())
	}
}

// ---- (c)+(d) prahy 95 % / 5 % a severity ------------------------------------

func TestFlowAckRevalidateShareThresholds(t *testing.T) {
	// known = eventy na acknowledged signatúrach, new = nová signatúra
	// (severity low → absolútna podmienka ≥ high nezasiahne).
	cases := []struct {
		name       string
		known      int64
		newEvents  int64
		wantStays  bool
		wantReason string
	}{
		{"100 % známe → recheck_ok", 100, 0, true, AckReasonRecheckOK},
		{"96 % známe (4 % nová < 5 %) → zostáva", 96, 4, true, AckReasonRecheckOK},
		{"95 % známe = hranica → RE-ARM (voľba v prospech re-armu)", 95, 5, false, AckReasonNewSignatureShare},
		{"94 % známe (6 % nová ≥ 5 %) → re-arm", 94, 6, false, AckReasonNewSignatureShare},
		{"50 % nová signatúra → re-arm", 50, 50, false, AckReasonNewSignatureShare},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clk := newFakeClock()
			window := []FingerprintSample{fpSample("known1", c.known, "low")}
			if c.newEvents > 0 {
				window = append(window, fpSample("new1", c.newEvents, "low"))
			}
			f := acknowledged(t, clk, testFlow, window)

			res, err := f.ack.Revalidate(context.Background(), testFlow)
			if err != nil {
				t.Fatalf("Revalidate: %v", err)
			}
			if res.Stays != c.wantStays || res.ReArmed == c.wantStays {
				t.Errorf("rozhodnutie = stays %v / re_armed %v, očakávam stays %v (reason %s)",
					res.Stays, res.ReArmed, c.wantStays, res.Reason)
			}
			if res.Reason != c.wantReason {
				t.Errorf("reason = %q, očakávam %q", res.Reason, c.wantReason)
			}
			if got := f.ack.Muted(testFlow); got != c.wantStays {
				t.Errorf("Muted = %v, očakávam %v", got, c.wantStays)
			}
		})
	}
}

// TestFlowAckRevalidateExactBoundaryPrefersRearm — hranica 95/5 je JEDINÝ
// bod, kde si pravidlá protirečia („≥95 % zostáva" AND „≥5 %
// nová → re-arm"). Rozhodnutie je re-arm: omyl je lacný (eventy sa počítajú
// ďalej, len sa na chvíľu otvoria), falošný mute signál stratí.
func TestFlowAckRevalidateExactBoundaryPrefersRearm(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, []FingerprintSample{
		fpSample("known1", 95, "low"), fpSample("known2", 0, "low"), fpSample("new1", 5, "low"),
	})

	res, err := f.ack.Revalidate(context.Background(), testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if res.Total != 100 || res.NewEvents != 5 {
		t.Fatalf("total/new = %d/%d, očakávam 100/5", res.Total, res.NewEvents)
	}
	if res.NewShare != AckNewSignatureShare {
		t.Errorf("new_share = %v, očakávam presne %v", res.NewShare, AckNewSignatureShare)
	}
	if !res.ReArmed || res.Stays {
		t.Fatalf("na bode 95/5 musí vyhrať re-arm, dostali sme %+v", res)
	}
	if res.Reason != AckReasonNewSignatureShare {
		t.Errorf("reason = %q, očakávam %q", res.Reason, AckReasonNewSignatureShare)
	}
	if f.ack.Muted(testFlow) {
		t.Error("re-armed flow nesmie byť utlmený")
	}
	if rec := mustRec(t, f.ack, testFlow); rec.State != domain.FlowAckActive {
		t.Errorf("state = %s, očakávam active", rec.State)
	}
}

func TestFlowAckRevalidateSeverityRearmsRegardlessOfShare(t *testing.T) {
	cases := []struct {
		name       string
		sev        string
		wantReason string
	}{
		{"high pri 1 % podiele", "high", AckReasonNewSignatureSev},
		{"critical pri 1 % podiele", "critical", AckReasonNewSignatureSev},
		{"medium NIE je ≥ high → zostáva", "medium", AckReasonRecheckOK},
		{"low NIE je ≥ high → zostáva", "low", AckReasonRecheckOK},
		{"bez nálezu (NULL severity) → zostáva", "", AckReasonRecheckOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clk := newFakeClock()
			// 1 % nová signatúra = pod individuálnym práhom 5 %: rozhoduje
			// jedine Absolútna podmienka severity.
			f := acknowledged(t, clk, testFlow, []FingerprintSample{
				fpSample("known1", 99, "low"), fpSample("new1", 1, c.sev),
			})

			res, err := f.ack.Revalidate(context.Background(), testFlow)
			if err != nil {
				t.Fatalf("Revalidate: %v", err)
			}
			if res.Reason != c.wantReason {
				t.Errorf("reason = %q, očakávam %q (rozhodnutie %+v)", res.Reason, c.wantReason, res)
			}
			wantMuted := c.wantReason == AckReasonRecheckOK
			if got := f.ack.Muted(testFlow); got != wantMuted {
				t.Errorf("Muted = %v, očakávam %v", got, wantMuted)
			}
		})
	}
}

// TestFlowAckRearmUsesWeightNotLexicographic — strážca proti úprave na
// porovnanie reťazcami („low" > „high" lexikograficky = klam, flowack.go
// to dokumentuje pri AckReArmSeverity).
func TestFlowAckRearmUsesWeightNotLexicographic(t *testing.T) {
	if "low" <= "high" {
		t.Fatal("očakávanie testu: lexikograficky je low > high (preto Weight())")
	}
	if domain.SeverityLow.Weight() >= domain.SeverityHigh.Weight() {
		t.Fatal("Weight() rebríček je pomýlený")
	}
}

// ---- notifikácia: len AUTO re-arm ------------------------------------------

func TestFlowAckAutoRearmNotifiesAndDeletesAckRows(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, []FingerprintSample{
		fpSample("known1", 60, "low"), fpSample("new1", 40, "high"),
	})

	res, err := f.ack.Revalidate(context.Background(), testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if !res.ReArmed {
		t.Fatalf("re-arm nebežal: %+v", res)
	}
	notices := f.notifier.snapshot()
	if len(notices) != 1 {
		t.Fatalf("notifikácií = %d, očakávam 1 (docs/03:261)", len(notices))
	}
	n := notices[0]
	if n.Flow != testFlow || n.Reason != AckReasonNewSignatureSev {
		t.Errorf("noticia = %+v, očakávam flow %s / reason %s", n, testFlow, AckReasonNewSignatureSev)
	}
	if n.NewShare <= 0 || len(n.NewSignatures) != 1 {
		t.Errorf("notícia neunesie doklad: share %v, signatúry %+v", n.NewShare, n.NewSignatures)
	}
	if got := n.NewSignatures[0]; got.Fingerprint != "new1" || got.Events != 40 || got.Severity != domain.SeverityHigh {
		t.Errorf("nová signatúra v notícii = %+v, očakávam new1/40/high", got)
	}
	if !n.At.Equal(clk.Now()) {
		t.Errorf("čas notície = %s, očakávam %s", n.At, clk.Now())
	}
	// Re-arm = mute neplatí → E-10 riadok preč (žiadny osamotený mut).
	if got := f.acks.remaining(); got != 0 {
		t.Errorf("ack riadkov ostalo %d, očakávam 0", got)
	}
}

// TestFlowAckRearmAfterAutoRearmIsIdempotent — strážca driftu: auto re-arm zmazal
// E-10 riadky, ale rukoväť (ids) musel vymazať tiež. Inak by operátorov
// re-arm (typický zásah po notifikácii „flow produkuje nový signál") mazal
// ten istý ID znova → store ErrNotFound → 500 na endpointe, ktorý je
// deklarovaný idempotentný (flowack.go Rearm).
func TestFlowAckRearmAfterAutoRearmIsIdempotent(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, []FingerprintSample{fpSample("new1", 30, "high")})

	res, err := f.ack.Revalidate(ctx, testFlow)
	if err != nil || !res.ReArmed {
		t.Fatalf("auto re-arm nebežal: %+v/%v", res, err)
	}
	rec, err := f.ack.Rearm(ctx, testFlow, "op")
	if err != nil {
		t.Fatalf("ručný re-arm po auto re-arme = %v, očakávam žiadnu chybu (cieľový stav už platí)", err)
	}
	if rec.State != domain.FlowAckActive {
		t.Errorf("stav = %s, očakávam active", rec.State)
	}
	if got := f.acks.remaining(); got != 0 {
		t.Errorf("riadkov ostalo %d, očakávam 0", got)
	}
}

func TestFlowAckManualRearmDoesNotNotify(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)

	if _, err := f.ack.Rearm(ctx, testFlow, "op"); err != nil {
		t.Fatalf("Rearm: %v", err)
	}
	if got := f.notifier.snapshot(); len(got) != 0 {
		t.Errorf("ručný re-arm notifikuje %d-krát, očakávam 0 (operátor ho spôsobil sám)", len(got))
	}
	if f.ack.Muted(testFlow) {
		t.Error("po ručnom re-arme musí byť flow aktívny")
	}
	rec := mustRec(t, f.ack, testFlow)
	if rec.State != domain.FlowAckActive || rec.LastReason != AckReasonManualRearm {
		t.Errorf("rekord = %s/%s, očakávam active/%s", rec.State, rec.LastReason, AckReasonManualRearm)
	}
	if got := f.acks.remaining(); got != 0 {
		t.Errorf("ack riadkov ostalo %d, očakávam 0 (re-arm mažE)", got)
	}

	// Idempotencia: opakovaný re-arm nie je chyba (cieľový stav už platí).
	again, err := f.ack.Rearm(ctx, testFlow, "op")
	if err != nil {
		t.Fatalf("druhý Rearm: %v", err)
	}
	if again.State != domain.FlowAckActive {
		t.Errorf("idempotentný re-arm = %s, očakávam active", again.State)
	}
}

// Re-arm flowu, ktorý stroj nemá v pamäti (riadok od iného procesu/pred
// Restore): MUSÍ vymazať DB riadok, inak by mut prežil donekonečna.
func TestFlowAckRearmCleansStoredRowWithoutMemoryEntry(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	store := newMemAcks()
	if _, err := store.Create(ctx, AckRecord{
		Flow: "cudzí_flow", TTLHours: 24, CreatedBy: "iný proces", ExpiresAt: clk.Now().Add(hrs(24)),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	a := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{Acks: store, Logger: quietLogger()})

	rec, err := a.Rearm(ctx, "cudzí_flow", "op")
	if err != nil {
		t.Fatalf("Rearm: %v", err)
	}
	if rec.State != domain.FlowAckActive || rec.Flow != "cudzí_flow" {
		t.Errorf("rekord = %+v, očakávam active/cudzí_flow", rec)
	}
	if got := store.remaining(); got != 0 {
		t.Errorf("riadkov ostalo %d, očakávam 0", got)
	}
}

// ---- (e) config-hash trigger ------------------------------------------------

func TestFlowAckConfigHashChangeTriggersImmediateRevalidation(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	before := len(f.stats.callsSnapshot())

	// Prvý videný hash sa LEN zapamätá — „zmena" bez predchádzajúcej hodnoty
	// by znamenala revalidáciu pri každom štarte (klam).
	if changed, err := f.ack.ConfigHashChanged(ctx, testFlow, "hash-1"); err != nil || changed {
		t.Fatalf("prvý hash = %v/%v, očakávam false/nil", changed, err)
	}
	if got := len(f.stats.callsSnapshot()); got != before {
		t.Errorf("prvý hash spustil %d dotazov, očakávam 0", got-before)
	}
	// Ten istý hash = žiadna zmena (5-min sync vola periodicky).
	if changed, err := f.ack.ConfigHashChanged(ctx, testFlow, "hash-1"); err != nil || changed {
		t.Fatalf("zhodný hash = %v/%v, očakávam false/nil", changed, err)
	}
	if got := len(f.stats.callsSnapshot()); got != before {
		t.Errorf("zhodný hash spustil %d dotazov, očakávam 0", got-before)
	}

	// Zmena → okamžitá revalidácia (bez čakania na 24-h tick).
	changed, err := f.ack.ConfigHashChanged(ctx, testFlow, "hash-2")
	if err != nil || !changed {
		t.Fatalf("zmena hashu = %v/%v, očakávam true/nil", changed, err)
	}
	calls := f.stats.callsSnapshot()
	if len(calls) != before+1 {
		t.Fatalf("dotazov = %d, očakávam %d (okamžitá revalidácia)", len(calls), before+1)
	}
	if rec := mustRec(t, f.ack, testFlow); rec.LastReason != AckReasonConfigHashChanged {
		t.Errorf("last_reason = %q, očakávam %q (mut bol preskúmaný kvôli hashu)",
			rec.LastReason, AckReasonConfigHashChanged)
	}
	if !f.ack.Muted(testFlow) {
		t.Error("známe signatúry → mut po config-hash zmene zostáva")
	}
}

func TestFlowAckConfigHashChangeOnActiveFlowSkipsStats(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})

	if changed, err := f.ack.ConfigHashChanged(ctx, testFlow, "a"); err != nil || changed {
		t.Fatalf("prvý hash = %v/%v, očakávam false/nil", changed, err)
	}
	if changed, err := f.ack.ConfigHashChanged(ctx, testFlow, "b"); err != nil || !changed {
		t.Fatalf("zmena = %v/%v, očakávam true/nil", changed, err)
	}
	if got := len(f.stats.callsSnapshot()); got != 0 {
		t.Errorf("neutlmený flow spustil %d dotazov, očakávam 0 (niečo revalidovať ≠ niečo mutovať)", got)
	}
}

// ---- (f) TTL ---------------------------------------------------------------

func TestFlowAckTTLDefaultsAndBounds(t *testing.T) {
	clk := newFakeClock()
	ctx := context.Background()

	f := newAckFix(clk, FlowAckConfig{})
	if got := f.ack.DefaultTTLHours(); got != DefaultAckTTLHours || DefaultAckTTLHours != 24 {
		t.Errorf("default TTL = %d h, očakávam 24 (ana/05 UC-11)", got)
	}
	if got := f.ack.TTLMaxHours(); got != MaxAckTTLHours || MaxAckTTLHours != 168 {
		t.Errorf("max TTL = %d h, očakávam 168 (E6: 7 dní)", got)
	}
	if got := f.ack.RevalidateEvery(); got != DefaultAckRevalidateEvery || DefaultAckRevalidateEvery != hrs(24) {
		t.Errorf("revalidačná perióda = %s, očakávam 24 h (docs/03:257)", got)
	}

	rec, err := f.ack.Acknowledge(ctx, testFlow, f.ack.DefaultTTLHours(), "", "op")
	if err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if !rec.ExpiresAt.Equal(clk.Now().Add(hrs(24))) {
		t.Errorf("expires_at = %s, očakávam %s", rec.ExpiresAt, clk.Now().Add(hrs(24)))
	}
	if !rec.AckedAt.Equal(clk.Now()) {
		t.Errorf("acked_at = %s, očakávam %s", rec.AckedAt, clk.Now())
	}

	for _, c := range []struct {
		name string
		ttl  int
		want error
	}{
		{"nula nie je tichá defaulta", 0, ErrAckTTLNonPositive},
		{"záporné TTL", -5, ErrAckTTLNonPositive},
		{"nad stropom (169 h)", 169, ErrAckTTLTooLong},
		{"presne na strop (168 h) je platné", 168, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := f.acks.createCount()
			_, err := f.ack.Acknowledge(ctx, "iny_flow", c.ttl, "", "op")
			if !errors.Is(err, c.want) {
				t.Fatalf("chyba = %v, očakávam %v", err, c.want)
			}
			if c.want != nil && f.acks.createCount() != before {
				t.Error("neplatné TTL zapísalo ack riadok (validácia musí pred DB zápisom)")
			}
		})
	}

	// Strop je prevádzkovo prepínateľný (GNOT_ACK_TTL_MAX) → rešpektuje ho.
	tight := newAckFix(clk, FlowAckConfig{TTLMaxHours: 48})
	if _, err := tight.ack.Acknowledge(ctx, testFlow, 49, "", "op"); !errors.Is(err, ErrAckTTLTooLong) {
		t.Errorf("TTL 49 pri strope 48 = %v, očakávam ErrAckTTLTooLong", err)
	}
	if _, err := tight.ack.Acknowledge(ctx, testFlow, 48, "", "op"); err != nil {
		t.Errorf("TTL 48 pri strope 48 = %v, očakávam platné", err)
	}
}

func TestFlowAckTTLExpiryIsLazy(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	expiry := clk.Now().Add(hrs(24))

	clk.Advance(hrs(24) - secs(1))
	if !f.ack.Muted(testFlow) {
		t.Error("tesne pred expiráciou musí mut platiť")
	}
	clk.Advance(secs(1))
	if f.ack.Muted(testFlow) {
		t.Errorf("na expires_at (%s) už musí byť active (lenivé odvodenie, žiadny reaper)", expiry)
	}
	rec := mustRec(t, f.ack, testFlow)
	if rec.State != domain.FlowAckActive || rec.LastReason != AckReasonTTLExpired {
		t.Errorf("rekord = %s/%s, očakávam active/%s", rec.State, rec.LastReason, AckReasonTTLExpired)
	}
	// Event po expirácii: funnel ho pustí ďalej (problem instance opäť vzniká)
	// a stroj prepíše záznam — dôvod je ttl_expired, nie manual_rearm.
	if f.ack.Observe(FlowEvent{Flow: testFlow, At: clk.Now(), Fingerprint: "after"}) {
		t.Error("po expirácii musí Observe vrátiť false (event ide štandardnou pipeline)")
	}
	if got := f.counter.count(testFlow); got != 0 {
		t.Errorf("meter po expirácii = %d, očakávam 0 (expírovaný mut nepočíta)", got)
	}
	res, err := f.ack.Revalidate(context.Background(), testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if !res.Skipped || res.Reason != AckReasonNotMuted {
		t.Errorf("revalidácia vypršaného mutu = %+v, očakávam skipped/%s", res, AckReasonNotMuted)
	}
}

// TestFlowAckRevalidateAllSweepsExpirations — sweep + poradie podľa mena
// (engine volá tento vstup, nie hodinové ručičky).
func TestFlowAckRevalidateAllSweepsExpirations(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = knownFPs
	f.stats.window = knownFPs
	for _, flow := range []string{"zebra_flow", "alpha_flow"} {
		if _, err := f.ack.Acknowledge(ctx, flow, 24, "", "op"); err != nil {
			t.Fatalf("Acknowledge %s: %v", flow, err)
		}
	}
	clk.Advance(hrs(25)) // oba vypršané

	results, err := f.ack.RevalidateAll(ctx)
	if err != nil {
		t.Fatalf("RevalidateAll: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("výsledkov = %d, očakávam 0 (vypršané flowy sa preskočia, nie revalidujú)", len(results))
	}
	for _, flow := range []string{"zebra_flow", "alpha_flow"} {
		if f.ack.Muted(flow) {
			t.Errorf("%s: po expirácii stále utlmený", flow)
		}
	}

	// Živý mut: RevalidateAll ho revaliduje a výsledky idú podľa mena ASC.
	if _, err := f.ack.Acknowledge(ctx, "beta_flow", 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if _, err := f.ack.Acknowledge(ctx, "alpha_flow2", 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	results, err = f.ack.RevalidateAll(ctx)
	if err != nil {
		t.Fatalf("RevalidateAll (živé muty): %v", err)
	}
	if len(results) != 2 || results[0].Flow != "alpha_flow2" || results[1].Flow != "beta_flow" {
		t.Errorf("výsledky = %+v, očakávam 2 utriedené podľa mena", results)
	}
}

// ---- (g) Restore cez reštart procesu ---------------------------------------

func TestFlowAckRestoreSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()

	// „Proces A": acknowledge + pár eventov.
	a1 := newAckFix(clk, FlowAckConfig{})
	a1.stats.baseline = knownFPs
	if _, err := a1.ack.Acknowledge(ctx, testFlow, 24, "známy šum", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	for i := range 3 {
		a1.ack.Observe(FlowEvent{Flow: testFlow, At: clk.Now(), Fingerprint: fmt.Sprintf("r%02d", i)})
	}

	// „Proces B": nový stroj, TEN ISTÝ store, žiadna pamäť. Bez Restore by
	// prvé okno po reštarte tieklo neutlmené.
	a2 := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{
		Acks:   a1.acks,
		Stats:  a1.stats,
		Logger: quietLogger(),
	})
	if a2.Muted(testFlow) {
		t.Fatal("pred Restore nový stroj nesmie nič vedieť (inal by sme o reštarte klamali)")
	}
	if err := a2.Restore(ctx); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !a2.Muted(testFlow) {
		t.Fatal("po Restore musí mut platiť")
	}
	rec := mustRec(t, a2, testFlow)
	if rec.State != domain.FlowAckNoise || rec.TTLHours != 24 || rec.Note != "známy šum" || rec.CreatedBy != "op" {
		t.Errorf("obnovený rekord = %+v, očakávam ack 24 h s poznámkou a autorom", rec)
	}
	if !rec.ExpiresAt.Equal(clk.Now().Add(hrs(24))) {
		t.Errorf("obnovený expires_at = %s, očakávam %s", rec.ExpiresAt, clk.Now().Add(hrs(24)))
	}
	// Po reštarte počítadlo NULÁ (žije v procese), ale DB rozhodnutie áno —
	// smer omylu je fail-safe (revalidácia prebehne skôr, nie neskôr).
	if rec.EventsWhileMuted != 0 {
		t.Errorf("events_while_muted = %d, očakávam 0 (počítadlo je procesový stav)", rec.EventsWhileMuted)
	}
	if !rec.LastRecheck.IsZero() {
		t.Errorf("last_recheck = %s, očakávam nulový (prvá revalidácia po reštarte je okamžitá)", rec.LastRecheck)
	}

	// Baseline sa po reštarte ODVODZUJE dotazom pred created_at (perzistentná
	// nie je — definícia známeho šumu v čase ack sa dá zmerať znova).
	calls := a1.stats.callsSnapshot()
	if len(calls) != 2 || !calls[1].since.IsZero() || !calls[1].until.Equal(clk.Now()) {
		t.Errorf("restore baseline volania = %+v, očakávam baseline dotaz bez dolnej hranice", calls)
	}

	// Expirácia je viazaná na obnovený expires_at, nie na čas reštartu.
	clk.Advance(hrs(24))
	if a2.Muted(testFlow) {
		t.Error("po TTL musí obnovený mut skončiť")
	}
}

func TestFlowAckRestoreGroupsRowsAndDeletesAllOnRearm(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	store := newMemAcks()
	// Re-acknowledge = viac riadkov: žije najneskorší expires_at, mažú sa všetky.
	for _, ttl := range []int{8, 24, 12} {
		if _, err := store.Create(ctx, AckRecord{
			ID: "", Flow: testFlow, TTLHours: ttl, CreatedBy: "op", ExpiresAt: clk.Now().Add(hrs(ttl)),
		}); err != nil {
			t.Fatalf("seed ttl %d: %v", ttl, err)
		}
	}
	if _, err := store.Create(ctx, AckRecord{
		Flow: "iný_flow", TTLHours: 6, CreatedBy: "op", ExpiresAt: clk.Now().Add(hrs(6)),
	}); err != nil {
		t.Fatalf("seed druhý flow: %v", err)
	}

	a := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{Acks: store, Logger: quietLogger()})
	if err := a.Restore(ctx); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rec := mustRec(t, a, testFlow)
	if rec.TTLHours != 24 || !rec.ExpiresAt.Equal(clk.Now().Add(hrs(24))) {
		t.Errorf("víťazný rekord = %+v, očakávam najneskorší expires_at (24 h)", rec)
	}
	if got := len(a.ListFlowAcks()); got != 2 {
		t.Errorf("obnovených flowov = %d, očakávam 2", got)
	}

	if _, err := a.Rearm(ctx, testFlow, "op"); err != nil {
		t.Fatalf("Rearm: %v", err)
	}
	if got := store.remaining(); got != 1 {
		t.Errorf("riadkov ostalo %d, očakávam 1 (iný_flow nesmie byť dotknutý)", got)
	}
}

func TestFlowAckRestoreSkipsExpiredAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	store := newMemAcks()
	// Vypršaný riadok (expires_at ≤ now) sa neobnovuje — E-10 ho má, no
	// rozhodnutie už neplatí (UC-11 expirácia → active).
	if _, err := store.Create(ctx, AckRecord{
		Flow: "vypršany_flow", TTLHours: 24, CreatedBy: "op", ExpiresAt: clk.Now().Add(-secs(1)),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	a := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{Acks: store, Logger: quietLogger()})
	if err := a.Restore(ctx); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(a.ListFlowAcks()) != 0 {
		t.Errorf("vypršaný ack obnovený, očakávam prázdny stav")
	}

	// Druhý Restore neprepíše živý stav (ochrana voči pretekárskemu
	// Acknowledge): predĺžené TTL musí ostať.
	if _, err := a.Acknowledge(ctx, testFlow, 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if _, err := a.Acknowledge(ctx, testFlow, 48, "", "op"); err != nil {
		t.Fatalf("re-Acknowledge: %v", err)
	}
	if err := a.Restore(ctx); err != nil {
		t.Fatalf("druhý Restore: %v", err)
	}
	if rec := mustRec(t, a, testFlow); rec.TTLHours != 48 {
		t.Errorf("Restore prepísal živé TTL na %d h, očakávam 48 h", rec.TTLHours)
	}
}

func TestFlowAckMissingStoreIsFatalWiring(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	a := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{Logger: quietLogger()})

	if err := a.Restore(ctx); !errors.Is(err, ErrAckNoStore) {
		t.Errorf("Restore bez store = %v, očakávam ErrAckNoStore", err)
	}
	if _, err := a.Acknowledge(ctx, testFlow, 24, "", "op"); !errors.Is(err, ErrAckNoStore) {
		t.Errorf("Acknowledge bez store = %v, očakávam ErrAckNoStore", err)
	}
	if _, err := a.Rearm(ctx, testFlow, "op"); !errors.Is(err, ErrAckNoStore) {
		t.Errorf("Rearm bez store = %v, očakávam ErrAckNoStore", err)
	}
	// Mutáciu nemožno sľúbiť bez perzistencie → mut nik nevznikne.
	if a.Muted(testFlow) {
		t.Error("bez store nesmie vzniknúť mut (docs/03:248 perzistentný v DB)")
	}
}

// ---- (h) bootstrap: mute bez histórie --------------------------------------

func TestFlowAckBootstrapWithoutHistory(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()

	// Flow bez akejkoľvek histórie (baseline dotaz vráti prázdno): bez
	// známej množiny nemôže existovať „nová" signatúra v zmysle prahu.
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = nil
	f.stats.window = []FingerprintSample{fpSample("s1", 10, "low"), fpSample("s2", 5, "low")}
	if _, err := f.ack.Acknowledge(ctx, testFlow, 24, "bez histórie", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}

	res, err := f.ack.Revalidate(ctx, testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if !res.Stays || res.ReArmed || !res.BaselineBootstrapped {
		t.Fatalf("prvé okno bez histórie musí bootstrapnúť baseline, dostali sme %+v", res)
	}
	if res.Reason != AckReasonBaselineBootstrap {
		t.Errorf("reason = %q, očakávam %q", res.Reason, AckReasonBaselineBootstrap)
	}
	if !f.ack.Muted(testFlow) {
		t.Error("bootstrap nesmie sám seba re-armnúť (norma to nežiada)")
	}
	if got := len(f.notifier.snapshot()); got != 0 {
		t.Errorf("bootstrap notifikuje %d-krát, očakávam 0", got)
	}
	if res.Total != 15 || res.NewShare != 1.0 {
		t.Errorf("metrika = %d/%v, očakávam 15/1 (všetko je nové, len to nie je dôvod re-armu)", res.Total, res.NewShare)
	}

	// Druhé okno Už má s čím porovnávať: skutočne nová signatúra (9 % > 5 %)
	// re-arme — bootstrap nie je oslobodenie od kontroly.
	f.stats.window = []FingerprintSample{fpSample("s1", 10, "low"), fpSample("s2", 5, "low"), fpSample("s3", 2, "low")}
	res2, err := f.ack.Revalidate(ctx, testFlow)
	if err != nil {
		t.Fatalf("druhá Revalidate: %v", err)
	}
	if !res2.ReArmed || res2.Reason != AckReasonNewSignatureShare {
		t.Errorf("po bootstrape = %+v, očakávam re-arm/new_signature_share", res2)
	}
	if f.ack.Muted(testFlow) {
		t.Error("re-armed flow nesmie ostať utlmený")
	}
}

func TestFlowAckBootstrapSeverityStillRearms(t *testing.T) {
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = nil
	f.stats.window = []FingerprintSample{fpSample("s1", 20, "critical")}
	if _, err := f.ack.Acknowledge(context.Background(), testFlow, 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}

	res, err := f.ack.Revalidate(context.Background(), testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	// Absolútna podmienka severity platí aj pri bootstrapovej baseline:
	// kritický signál na utlmenom flowe je presne to, čoho sa mute môže
	// stať slepým.
	if !res.ReArmed || res.Reason != AckReasonNewSignatureSev || res.BaselineBootstrapped {
		t.Errorf("bootstrap + critical = %+v, očakávam re-arm/new_signature_severity", res)
	}
	if f.ack.Muted(testFlow) {
		t.Error("critical signál musí mut zrušiť")
	}
	if got := len(f.notifier.snapshot()); got != 1 {
		t.Errorf("notifikácií = %d, očakávam 1", got)
	}
}

// ---- degradácie a chyby ----------------------------------------------------

func TestFlowAckStatsUnavailableKeepsMuteAndReports(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	f.stats.windowErr = errors.New("agregácia nedostupná")

	res, err := f.ack.Revalidate(ctx, testFlow)
	if err == nil {
		t.Fatal("chyba agregácie sa musí vrátiť (žiadna tichá degradácia, F-101 DS-04)")
	}
	if !res.Skipped || res.Reason != AckReasonStatsUnavailable || !res.Stays {
		t.Errorf("rozhodnutie = %+v, očakávam skipped/stats_unavailable/stays", res)
	}
	if !f.ack.Muted(testFlow) {
		t.Error("nedostupný dotaz NESMIE ticho re-armnúť (rozhodnutie operátora sedí v E-10)")
	}
	if got := len(f.notifier.snapshot()); got != 0 {
		t.Errorf("notifikácií = %d, očakávam 0", got)
	}
}

func TestFlowAckBaselineUnavailableContinuesWithBootstrap(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baselineErr = errors.New("dotaz zlyhal")
	f.stats.window = knownFPs

	if _, err := f.ack.Acknowledge(ctx, testFlow, 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge musí prebehnúť aj bez baseline: %v", err)
	}
	if !f.ack.Muted(testFlow) {
		t.Fatal("mut je platný, len prvá revalidácia nemá s čím porovnávať")
	}
	res, err := f.ack.Revalidate(ctx, testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if !res.BaselineBootstrapped || !res.Stays {
		t.Errorf("degradácia baseline = %+v, očakávam bootstrap/stays", res)
	}
}

func TestFlowAckStatsNilDegradesLoudly(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	a := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{Acks: newMemAcks(), Logger: quietLogger()})

	if _, err := a.Acknowledge(ctx, testFlow, 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge bez Stats: %v", err)
	}
	res, err := a.Revalidate(ctx, testFlow)
	if err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if !res.Skipped || res.Reason != AckReasonStatsUnavailable || !res.Stays {
		t.Errorf("bez Stats = %+v, očakávam skipped/stats_unavailable/stays", res)
	}
	if !a.Muted(testFlow) {
		t.Error("bez agregácie mut zostáva (len nie je kontrolovaný — NewFlowAck to HLÁSI logom)")
	}
}

func TestFlowAckDBFailureLeavesNoMemoryMute(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = knownFPs
	f.acks.createErr = errors.New("DB nedostupná")

	if _, err := f.ack.Acknowledge(ctx, testFlow, 24, "", "op"); err == nil {
		t.Fatal("chyba DB sa musí vrátiť")
	}
	if f.ack.Muted(testFlow) {
		t.Error("DB zlyhanie NESMIE zanechať mut v pamäti (klamlivý stav, tichá strata rozhodnutia)")
	}
	if len(f.acks.deletedIDs()) != 0 {
		t.Error("pri zlyhaní Create sa nič nemaže")
	}
}

func TestFlowAckRearmDeleteFailurePropagates(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	f.acks.deleteErr = errors.New("DB nedostupná")

	if _, err := f.ack.Rearm(ctx, testFlow, "op"); err == nil {
		t.Fatal("Rearm musí nahlásiť, že sa nepodarilo zmazať ack riadok")
	}
	// Rozhodnutie je v pamäti aplikované pred Delete — re-arm platí, riadok
	// vyprší v TTL (mute sa nevráti; smer omylu je otvorený, nie tichý).
	if f.ack.Muted(testFlow) {
		t.Error("re-arm musí platiť aj pri zlyhaní mazania (riadok vyprší v TTL)")
	}
}

// ---- re-acknowledge a normalizácia -----------------------------------------

func TestFlowAckReAcknowledgeResetsCountersAndKeepsAuditRows(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)
	for i := range 3 {
		f.ack.Observe(FlowEvent{Flow: testFlow, At: clk.Now(), Fingerprint: fmt.Sprintf("x%02d", i)})
	}
	if _, err := f.ack.Revalidate(ctx, testFlow); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}

	clk.Advance(hrs(2))
	if _, err := f.ack.Acknowledge(ctx, testFlow, 12, "predĺžené", "op2"); err != nil {
		t.Fatalf("re-Acknowledge: %v", err)
	}
	rec := mustRec(t, f.ack, testFlow)
	if rec.EventsWhileMuted != 0 {
		t.Errorf("events_while_muted = %d, očakávam 0 (nové kolo sa počíta od nuly)", rec.EventsWhileMuted)
	}
	if !rec.LastRecheck.IsZero() {
		t.Errorf("last_recheck = %s, očakávam nulový (nové okno od created_at)", rec.LastRecheck)
	}
	if rec.TTLHours != 12 || !rec.ExpiresAt.Equal(clk.Now().Add(hrs(12))) {
		t.Errorf("rekord = %+v, očakávam ttl 12 h / expires %s", rec, clk.Now().Add(hrs(12)))
	}
	if got := f.acks.createCount(); got != 2 {
		t.Errorf("ack riadkov = %d, očakávam 2 (starý ostáva na audit kedy-kým-prečo)", got)
	}
	if _, err := f.ack.Rearm(ctx, testFlow, "op"); err != nil {
		t.Fatalf("Rearm: %v", err)
	}
	if got := len(f.acks.deletedIDs()); got != 2 {
		t.Errorf("mazaných riadkov = %d, očakávam 2 (mažú sa všetky)", got)
	}
}

func TestFlowAckNameNormalizationAndEmptyNames(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = knownFPs

	if _, err := f.ack.Acknowledge(ctx, "  Prometheus_Node_Health ", 24, "", "op"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if !f.ack.Muted("prometheus_node_health") {
		t.Error("normalizácia sa musí zhodovať s L1 (l1.go normalizeFlowName)")
	}
	if !f.ack.Observe(FlowEvent{Flow: "PROMETHEUS_NODE_HEALTH", At: clk.Now()}) {
		t.Error("Observe s inou formou mena musí trafiť ten istý záznam")
	}
	if rec := mustRec(t, f.ack, "prometheus_node_health"); rec.Flow != "prometheus_node_health" {
		t.Errorf("display name = %q, očakávam normalizovaný tvar", rec.Flow)
	}

	empty := []string{"", "   ", "\t"}
	for _, name := range empty {
		if f.ack.Muted(name) {
			t.Errorf("Muted(%q) = true, očakávam false", name)
		}
		if f.ack.Observe(FlowEvent{Flow: name, At: clk.Now()}) {
			t.Errorf("Observe(%q) = true, očakávam false (prázdne meno sa nezakladá)", name)
		}
		if _, err := f.ack.Acknowledge(ctx, name, 24, "", "op"); !errors.Is(err, ErrAckFlowName) {
			t.Errorf("Acknowledge(%q) = %v, očakávam ErrAckFlowName", name, err)
		}
		if _, err := f.ack.Rearm(ctx, name, "op"); !errors.Is(err, ErrAckFlowName) {
			t.Errorf("Rearm(%q) = %v, očakávam ErrAckFlowName", name, err)
		}
		if _, err := f.ack.ConfigHashChanged(ctx, name, "h"); !errors.Is(err, ErrAckFlowName) {
			t.Errorf("ConfigHashChanged(%q) = %v, očakávam ErrAckFlowName", name, err)
		}
		res, err := f.ack.Revalidate(ctx, name)
		if err != nil || !res.Skipped || res.Reason != AckReasonNotMuted {
			t.Errorf("Revalidate(%q) = %+v/%v, očakávam skipped/not_muted", name, res, err)
		}
	}
	if _, err := f.ack.Revalidate(ctx, "nikto_neacknul"); err != nil {
		t.Errorf("Revalidate neznámeho flowu = %v, očakávam nil (nie je to chyba)", err)
	}
}

func TestFlowAckListSortedAndReadModel(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := newAckFix(clk, FlowAckConfig{})
	f.stats.baseline = knownFPs
	for _, flow := range []string{"zebra_flow", "alpha_flow", "miso_flow"} {
		if _, err := f.ack.Acknowledge(ctx, flow, 24, "pozn", "op"); err != nil {
			t.Fatalf("Acknowledge %s: %v", flow, err)
		}
	}
	got := f.ack.ListFlowAcks()
	if len(got) != 3 {
		t.Fatalf("záznamov = %d, očakávam 3", len(got))
	}
	want := []string{"alpha_flow", "miso_flow", "zebra_flow"}
	for i, w := range want {
		if got[i].Flow != w {
			t.Errorf("poradie %d = %q, očakávam %q (name ASC = kontrakt seamu)", i, got[i].Flow, w)
		}
		if got[i].State != domain.FlowAckNoise || got[i].Note != "pozn" {
			t.Errorf("záznam %d = %+v, očakávam acknowledged_noise s poznámkou", i, got[i])
		}
	}
	if _, ok := f.ack.FlowAckByName("neexistujúci"); ok {
		t.Error("neznámy ack musí vrátiť false (API z toho NEROBÍ 404)")
	}
}

// ---- engine (RunFlowAck) ---------------------------------------------------

func TestRunFlowAckImmediateFirstTick(t *testing.T) {
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunFlowAck(ctx, f.ack, hrs(24))
	}()

	// Okamžitý prvý tick: reštart nesmie čakať deň, kým sa na mut prvý raz
	// pozrie (baseline dotod bol 1 volanie z Acknowledge).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.stats.callsSnapshot()) >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(f.stats.callsSnapshot()); got < 2 {
		t.Errorf("dotazov = %d, očakávam ≥2 (okamžitý prvý tick bez čakania na periódu)", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunFlowAck sa neukončil po zrušení ctx")
	}
}

func TestRunFlowAckNilGuards(t *testing.T) {
	RunFlowAck(context.Background(), nil, hrs(1)) // nil stroj: hlasný log, žiadny panic

	clk := newFakeClock()
	noStore := NewFlowAck(FlowAckConfig{Now: clk.Now}, FlowAckDeps{Logger: quietLogger()})
	RunFlowAck(context.Background(), noStore, hrs(1)) // bez AckStore sa worker nespustí (wiring chyba)
}

// ---- thread-safety smoke (beží pod -race) ----------------------------------

func TestFlowAckConcurrentObserveReadRearm(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	f := acknowledged(t, clk, testFlow, knownFPs)

	const writers, readers, per = 4, 4, 200
	var wg sync.WaitGroup
	wg.Add(writers + readers + 2)
	for w := range writers {
		go func(w int) {
			defer wg.Done()
			for i := range per {
				f.ack.Observe(FlowEvent{Flow: testFlow, Source: "prometheus",
					At: clk.Now(), Fingerprint: fmt.Sprintf("c%d-%d", w, i)})
			}
		}(w)
	}
	for r := range readers {
		go func(r int) {
			defer wg.Done()
			for i := range per {
				_ = f.ack.Muted(testFlow)
				_ = f.ack.ListFlowAcks()
				_, _ = f.ack.FlowAckByName(testFlow)
				if i%20 == 0 {
					_, _ = f.ack.Revalidate(ctx, testFlow)
					_, _ = f.ack.ConfigHashChanged(ctx, testFlow, fmt.Sprintf("h%d", i))
				}
			}
		}(r)
	}
	go func() { defer wg.Done(); _, _ = f.ack.Acknowledge(ctx, "raci_flow_1", 24, "", "op") }()
	go func() { defer wg.Done(); _, _ = f.ack.Acknowledge(ctx, "raci_flow_2", 24, "", "op") }()
	wg.Wait()

	if got := f.counter.count(testFlow); got == 0 {
		t.Error("žiadny utlmený event nezapočítaný (race alebo logika)")
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
