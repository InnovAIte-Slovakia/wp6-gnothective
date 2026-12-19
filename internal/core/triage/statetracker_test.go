// requirement — testy pasívneho StateTrackeru (F-202
// §2.2 "StateTracker — presný v1 scope").
//
// DETERMINIZMUS: žiadny wall clock ani spánky — hodiny idú cez
// StateTrackerConfig.Now (fakeClock nižšie). Jednotky (pitfall note)
// mins(n)/secs(n) násobia JEDENKRÁT, žiadny už-násobený Duration ďalej.
//
// Akceptačná väzba (requirement, AK): CONDITION eventy routedované
// L1 do kanála state_track AKTUALIZUJÚ inventár a NESPÚSTIA problem_instance
// ("NEtvorí problémy, investigácie ani notifikácie").
// TestAcceptanceConditionFlowPassiveInventory je dôkaz tejto vety.
package triage

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeClock — ručne ovládané hodiny (ON/OFF hranice bez spánkov).
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// mins/secs — jednotka NÁSobená práve raz (pitfall note).
func mins(n int) time.Duration { return time.Duration(n) * time.Minute }
func secs(n int) time.Duration { return time.Duration(n) * time.Second }

// stAt — tracker s vloženými hodinami a kratším tichým prahom (hraničné
// testy sa nedajú rozumne písať nad 5-min produkčnou defaultou).
func stAt(t *testing.T, clk *fakeClock, silence time.Duration) *StateTracker {
	t.Helper()
	return NewStateTracker(StateTrackerConfig{SilenceAfter: silence, Now: clk.Now})
}

// mustFlow — záznam musí existovať (inak Fatalf: test nemá zmysel ďalej).
func mustFlow(t *testing.T, st *StateTracker, name string) domain.FlowRecord {
	t.Helper()
	rec, ok := st.FlowByName(name)
	if !ok {
		t.Fatalf("inventár nepozná flow %q", name)
	}
	return rec
}

// ---- pozorovanie (ON, počítadlá, časy, fingerprint) ------------------------

func TestStateTrackerObserveCountsAndTimes(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))

	st.Observe(FlowEvent{Flow: "prometheus_node_health", Source: "prometheus",
		FlowType: domain.FlowTypeCondition, At: clk.Now(), Fingerprint: "aa11"})
	clk.Advance(mins(1))
	st.Observe(FlowEvent{Flow: "prometheus_node_health", Source: "prometheus",
		FlowType: domain.FlowTypeCondition, At: clk.Now(), Fingerprint: "bb22"})

	rec := mustFlow(t, st, "prometheus_node_health")
	if rec.Events != 2 {
		t.Errorf("events = %d, očakávam 2", rec.Events)
	}
	if want := clk.Now(); !rec.LastSeen.Equal(want) {
		t.Errorf("last_seen = %s, očakávam %s", rec.LastSeen, want)
	}
	if want := clk.Now().Add(-mins(1)); !rec.FirstSeen.Equal(want) {
		t.Errorf("first_seen = %s, očakávam %s", rec.FirstSeen, want)
	}
	if rec.LastFingerprint != "bb22" {
		t.Errorf("last_fingerprint = %q, očakávam bb22 (posledný event)", rec.LastFingerprint)
	}
	if rec.Category != "prometheus" {
		t.Errorf("category = %q, očakávam prometheus (E-01 source → filter docs/02:387)", rec.Category)
	}
	if rec.State != domain.FlowOn {
		t.Errorf("state = %s, očakávam on (čerstvý event)", rec.State)
	}
}

// Out-of-order event (staršia pečiatka neskôr) MUSÍ zvýšiť počítadlo, ale
// nesmie potlačiť last_seen: last_seen je čas výskytu, nie čas dočítania.
func TestStateTrackerOutOfOrderDoesNotRegressLastSeen(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))
	late := clk.Now().Add(-mins(3))

	st.Observe(FlowEvent{Flow: "f_a", At: clk.Now(), Fingerprint: "new"})
	clk.Advance(mins(1))
	st.Observe(FlowEvent{Flow: "f_a", At: late, Fingerprint: "old"})

	rec := mustFlow(t, st, "f_a")
	if rec.Events != 2 {
		t.Errorf("events = %d, očakávam 2", rec.Events)
	}
	if want := clk.Now().Add(-mins(1)); !rec.LastSeen.Equal(want) {
		t.Errorf("last_seen %s sa nesmie vrátiť na %s", rec.LastSeen, want)
	}
	if !rec.FirstSeen.Equal(late) {
		t.Errorf("first_seen = %s, očakávam starší výskyt %s", rec.FirstSeen, late)
	}
	if rec.LastFingerprint != "old" {
		t.Errorf("last_fingerprint = %q, očakávam posledný prijatý (old)", rec.LastFingerprint)
	}
}

// Nulová pečiatka = wiring chyba volajúceho: nahradiť ju hodinami, nie
// nechať ju v zázname (nulový last_seen by sa odvodil ako OFF).
func TestStateTrackerZeroTimestampUsesClock(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))

	st.Observe(FlowEvent{Flow: "f_zero"})

	rec := mustFlow(t, st, "f_zero")
	if rec.LastSeen.IsZero() || !rec.LastSeen.Equal(clk.Now()) {
		t.Errorf("last_seen = %s, očakávam hodiny trackeru %s", rec.LastSeen, clk.Now())
	}
	if rec.State != domain.FlowOn {
		t.Errorf("state = %s, očakávam on (nie falošné OFF z nultej pečiatky)", rec.State)
	}
}

// Prázdne meno flowu sa nezakladá (strážca proti tichému dropu):
// inventár zostáva prázdny, žiadna anonymná položka.
func TestStateTrackerEmptyFlowIgnored(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	st.Observe(FlowEvent{Flow: "   ", At: time.Now()})
	st.Silence("", time.Now())
	if got := len(st.ListFlows()); got != 0 {
		t.Errorf("inventár má %d položiek, očakávam 0 (prázdne meno sa nezakladá)", got)
	}
}

// Meno flowu sa normalizuje rovnako ako v L1 (containsFlowName):
// "Prometheus_Node_Health" a "prometheus_node_health" sú JEDEN záznam.
func TestStateTrackerNameNormalization(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	st.Observe(FlowEvent{Flow: "Prometheus_Node_Health", At: time.Now()})
	st.Observe(FlowEvent{Flow: " prometheus_node_health ", At: time.Now()})

	all := st.ListFlows()
	if len(all) != 1 {
		t.Fatalf("inventár má %d položiek, očakávam 1 (zdieľaná normalizácia s L1)", len(all))
	}
	if all[0].Events != 2 {
		t.Errorf("events = %d, očakávam 2", all[0].Events)
	}
	if _, ok := st.FlowByName("PROMETHEUS_NODE_HEALTH"); !ok {
		t.Error("FlowByName(normalizované) musí nájsť ten istý záznam")
	}
}

// ---- ON/OFF odvodenie ------------------------------------------------------

// Hranica prahu je INKLUZÍVNA (rovnaká konvencia ako NextState v
// lifecycle.go): ticho >= prah = OFF.
func TestStateTrackerOffAfterSilenceWindow(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))
	st.Observe(FlowEvent{Flow: "f_s", At: clk.Now()})

	clk.Advance(mins(4) + secs(59))
	if got := mustFlow(t, st, "f_s").State; got != domain.FlowOn {
		t.Errorf("tesne pod prahom: state = %s, očakávam on", got)
	}
	clk.Advance(secs(1))
	if got := mustFlow(t, st, "f_s").State; got != domain.FlowOff {
		t.Errorf("na presnom prahu (5 min): state = %s, očakávam off (hranica inkluzívna)", got)
	}
	clk.Advance(mins(30))
	if got := mustFlow(t, st, "f_s").State; got != domain.FlowOff {
		t.Errorf("dlho po prahu: state = %s, očakávam off", got)
	}
}

// Explicitný verdikt ticha (env-summary SILENT / tick) OFF ihneď;
// event PO ňom vyhráva späť na ON.
func TestStateTrackerExplicitSilenceThenReArm(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))
	st.Observe(FlowEvent{Flow: "f_e", At: clk.Now()})

	clk.Advance(mins(1))
	st.Silence("f_e", clk.Now())
	if got := mustFlow(t, st, "f_e").State; got != domain.FlowOff {
		t.Errorf("po explicitnom tichu: state = %s, očakávam off", got)
	}

	clk.Advance(mins(1))
	st.Observe(FlowEvent{Flow: "f_e", At: clk.Now()})
	if got := mustFlow(t, st, "f_e").State; got != domain.FlowOn {
		t.Errorf("event po tichu: state = %s, očakávam on (novší výskyt vyhráva)", got)
	}
}

// Silence neznámeho flowu inventár ZALOŽÍ (OFF, 0 eventov): „zdroj mlčí"
// je informácia, nie dôvod niečo zahodiť.
func TestStateTrackerSilenceCreatesUnknownFlow(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))

	st.Silence("prometheus_litellm_failed_requests", clk.Now())

	rec := mustFlow(t, st, "prometheus_litellm_failed_requests")
	if rec.State != domain.FlowOff {
		t.Errorf("state = %s, očakávam off", rec.State)
	}
	if rec.Events != 0 {
		t.Errorf("events = %d, očakávam 0 (založený len tichom)", rec.Events)
	}
	if !rec.FirstSeen.IsZero() || !rec.LastSeen.IsZero() {
		t.Errorf("first/last_seen %s/%s majú ostať nulové (žiadny výskyt)", rec.FirstSeen, rec.LastSeen)
	}
}

// Stav sa odvodzuje v čase čítania, nie pozadím tickom: ten istý tracker
// dá ON a OFF len posunom hodinového ručičky.
func TestStateTrackerStateIsReadTimeDerived(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))
	st.Observe(FlowEvent{Flow: "f_d", At: clk.Now()})

	first := mustFlow(t, st, "f_d").State
	clk.Advance(mins(6))
	second := mustFlow(t, st, "f_d").State
	if first != domain.FlowOn || second != domain.FlowOff {
		t.Errorf("stav pri čítaní: %s → %s, očakávam on → off", first, second)
	}
}

// ---- trend (Orbit environment-summary, verbatim) ---------------------------

func jsonPoints(s ...string) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(s))
	for _, v := range s {
		out = append(out, json.RawMessage(v))
	}
	return out
}

// Trend sa drží VERBATIM (prvky majú Unknown tvar, ingest/orbit.go:111) a je
// to SNAPSHOT (prepis ďalší sync), nie naša kronika (migrácia 000020).
func TestStateTrackerTrendIsVerbatimSnapshot(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	st.Observe(FlowEvent{Flow: "f_t", Source: "prometheus", At: time.Now()})

	st.SetTrend("f_t", jsonPoints(`{"state":"TROUBLED","seen_at":"2026-09-06T11:00:00Z"}`))
	rec := mustFlow(t, st, "f_t")
	if len(rec.Trend) != 1 || string(rec.Trend[0]) != `{"state":"TROUBLED","seen_at":"2026-09-06T11:00:00Z"}` {
		t.Fatalf("trend = %v, očakávam verbatim bod z Orbitu", rec.Trend)
	}

	st.SetTrend("f_t", jsonPoints(`{"state":"NOISY"}`))
	rec = mustFlow(t, st, "f_t")
	if len(rec.Trend) != 1 || string(rec.Trend[0]) != `{"state":"NOISY"}` {
		t.Errorf("trend = %v, očakávam prepis (snapshot, nie akumulácia)", rec.Trend)
	}

	// Prázdny trend = zdroj už trend neposiela → pole vymazať, nedržať staré.
	st.SetTrend("f_t", nil)
	if rec = mustFlow(t, st, "f_t"); len(rec.Trend) != 0 {
		t.Errorf("trend = %v, očakávam prázdny po vymazaní", rec.Trend)
	}
}

// SetTrend neznámy flow nezakladá (trend bez flowu nemá kam prirásť) a
// vrátený rez je súkromná kópia (volajúci ani čitateľ nemôže prepísať stav trackeru).
func TestStateTrackerTrendUnknownFlowAndCopy(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	st.SetTrend("neexistuje", jsonPoints(`{"state":"SILENT"}`))
	if len(st.ListFlows()) != 0 {
		t.Error("SetTrend nesmie založiť flow")
	}

	st.Observe(FlowEvent{Flow: "f_c", At: time.Now()})
	src := jsonPoints(`{"state":"NOISY"}`)
	st.SetTrend("f_c", src)
	src[0] = json.RawMessage(`{"state":"HACKED"}`)
	if got := mustFlow(t, st, "f_c"); string(got.Trend[0]) != `{"state":"NOISY"}` {
		t.Errorf("po zásahu do vloženého řezu: trend = %s, očakávam obranenú kópiu", got.Trend[0])
	}

	got := mustFlow(t, st, "f_c")
	got.Trend[0] = json.RawMessage(`{"state":"MUTATED"}`)
	if again := mustFlow(t, st, "f_c"); string(again.Trend[0]) != `{"state":"NOISY"}` {
		t.Errorf("po zásahu do vráteného rezu: trend = %s, očakávam živú hodnotu trackeru", again.Trend[0])
	}
}

// Obranný strop: pri dlhom trende zostávajú NAJMLADŠIE body (nie staré).
func TestStateTrackerTrendKeepsNewestPoints(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{TrendKeep: 3})
	st.Observe(FlowEvent{Flow: "f_k", At: time.Now()})

	pts := make([]json.RawMessage, 0, 5)
	for i := range 5 {
		pts = append(pts, json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)))
	}
	st.SetTrend("f_k", pts)

	rec := mustFlow(t, st, "f_k")
	if len(rec.Trend) != 3 {
		t.Fatalf("trend má %d bodov, očakávam 3 (strop FlowTrendMaxPoints mechanizmus)", len(rec.Trend))
	}
	if string(rec.Trend[0]) != `{"i":2}` || string(rec.Trend[2]) != `{"i":4}` {
		t.Errorf("trend = %v, očakávam najmladšie body i=2..4", rec.Trend)
	}
	if string(pts[0]) != `{"i":0}` {
		t.Error("vložené pole sa nesmie mutovať")
	}
}

// Env-summary resumuje PO ZDROJOCH, inventár po flowoch — ApplyEnvTrend
// je jediná cesta, ktorou sa k sebe dostanú (kľúč = category/source).
// Stav SILENT navyše značí OFF.
func TestStateTrackerApplyEnvTrendFanOut(t *testing.T) {
	clk := newFakeClock()
	st := stAt(t, clk, mins(5))
	st.Observe(FlowEvent{Flow: "prometheus_node_health", Source: "prometheus", At: clk.Now()})
	st.Observe(FlowEvent{Flow: "prometheus_litellm_failed_requests", Source: "prometheus", At: clk.Now()})
	st.Observe(FlowEvent{Flow: "loki_app_logs", Source: "loki", FlowType: domain.FlowTypeLLM, At: clk.Now()})

	n := st.ApplyEnvTrend(EnvTrend{Source: "prometheus", State: "TROUBLED",
		Trend: jsonPoints(`{"state":"TROUBLED","seen_at":"2026-09-06T12:00:00Z"}`), At: clk.Now()})
	if n != 2 {
		t.Errorf("fan-out = %d flowov, očakávam 2 (len category=prometheus)", n)
	}
	for _, name := range []string{"prometheus_node_health", "prometheus_litellm_failed_requests"} {
		rec := mustFlow(t, st, name)
		if len(rec.Trend) != 1 {
			t.Errorf("%s: trend = %v, očakávam 1 bod", name, rec.Trend)
		}
	}
	if rec := mustFlow(t, st, "loki_app_logs"); len(rec.Trend) != 0 {
		t.Errorf("loki flow dostal prometheus trend: %v", rec.Trend)
	}
	// TROUBLED nie je SILENT → OFF nevynucuje (hovorí o hluku, nie o tichu).
	if got := mustFlow(t, st, "prometheus_node_health").State; got != domain.FlowOn {
		t.Errorf("state = %s, očakávam on (TROUBLED nesmie znamenať OFF)", got)
	}

	if n := st.ApplyEnvTrend(EnvTrend{Source: "NEZNAME_ZDROJ", State: "SILENT"}); n != 0 {
		t.Errorf("fan-out neznámeho zdroja = %d, očakávam 0 (bez flowu nič nevymýšľame)", n)
	}
	if len(st.ListFlows()) != 3 {
		t.Errorf("inventár má %d flowov, očakávam 3 (env-summary nezakladá flowy)", len(st.ListFlows()))
	}

	clk.Advance(mins(1))
	if n := st.ApplyEnvTrend(EnvTrend{Source: "prometheus", State: "silent", Trend: jsonPoints(`{"state":"SILENT"}`), At: clk.Now()}); n != 2 {
		t.Errorf("SILENT fan-out = %d, očakávam 2", n)
	}
	if got := mustFlow(t, st, "prometheus_node_health").State; got != domain.FlowOff {
		t.Errorf("po SILENT: state = %s, očakávam off", got)
	}
	if got := mustFlow(t, st, "loki_app_logs").State; got != domain.FlowOn {
		t.Errorf("loki flow: state = %s, očakávam on (SILENT sa vzťahuje na zdroj)", got)
	}
}

// ---- čítací model ----------------------------------------------------------

func TestStateTrackerListSortedAndLookup(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	for _, name := range []string{"zebra_flow", "alpha_flow", "miso_flow"} {
		st.Observe(FlowEvent{Flow: name, At: time.Now()})
	}
	all := st.ListFlows()
	if len(all) != 3 {
		t.Fatalf("inventár má %d, očakávam 3", len(all))
	}
	want := []string{"alpha_flow", "miso_flow", "zebra_flow"}
	for i, w := range want {
		if all[i].Name != w {
			t.Errorf("poradie %d = %q, očakávam %q (name ASC = kontrakt seamu pre keyset)", i, all[i].Name, w)
		}
	}
	if _, ok := st.FlowByName("no_existnuuci_flow"); ok {
		t.Error("neexistujúci flow sa musí vrátiť false (API z toho robí 404)")
	}
	if _, ok := st.FlowByName("  "); ok {
		t.Error("prázdne meno sa musí vrátiť false")
	}
}

func TestStateTrackerSilenceWindowAccessor(t *testing.T) {
	if got := NewStateTracker(StateTrackerConfig{}).SilenceWindow(); got != DefaultFlowSilenceAfter {
		t.Errorf("SilenceWindow = %s, očakávam defaultu %s", got, DefaultFlowSilenceAfter)
	}
	if got := NewStateTracker(StateTrackerConfig{SilenceAfter: secs(30)}).SilenceWindow(); got != secs(30) {
		t.Errorf("SilenceWindow = %s, očakávam vloženú hodnotu", got)
	}
}

// Kotva cez balíky (rovnaký vzor ako TestL1RouteDefaults): tichý prah je
// ingest tick z normy, nie číslo z hlavy (pravidlo 1).
func TestStateTrackerSilenceAnchoredToIngestInterval(t *testing.T) {
	if DefaultFlowSilenceAfter != config.DefaultIngestInterval {
		t.Errorf("DefaultFlowSilenceAfter = %s, viazané na %s (F-104/T-101)",
			DefaultFlowSilenceAfter, config.DefaultIngestInterval)
	}
}

// ---- Muted pole (kontrakt requirement, výplň až requirement) ---------------------------

func TestStateTrackerMutedAlwaysFalseInT202(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	st.Observe(FlowEvent{Flow: "f_m", At: time.Now()})
	st.Silence("f_silent", time.Now())
	for _, rec := range st.ListFlows() {
		if rec.Muted {
			t.Errorf("%s: muted = true, v T-202 musí byť sempre false (T-203 to vypní)", rec.Name)
		}
	}
}

// ---- thread-safety smoke (beží pod -race) ---------------------------------

func TestStateTrackerConcurrentReadWrite(t *testing.T) {
	st := NewStateTracker(StateTrackerConfig{})
	// Produkčná kombinácia: ingest loop píše, HTTP gorotiny čítajú.
	const writers, readers, per = 4, 4, 200

	var wg sync.WaitGroup
	wg.Add(writers + readers)
	for w := range writers {
		go func(w int) {
			defer wg.Done()
			flow := fmt.Sprintf("prometheus_flow_%d", w%2)
			for i := range per {
				st.Observe(FlowEvent{Flow: flow, Source: "prometheus",
					FlowType: domain.FlowTypeCondition, At: time.Now(), Fingerprint: fmt.Sprintf("fp%d", i)})
				if i%10 == 0 {
					st.Silence(flow, time.Now())
					st.ApplyEnvTrend(EnvTrend{Source: "prometheus", State: "NOISY",
						Trend: jsonPoints(`{"state":"NOISY"}`)})
				}
			}
		}(w)
	}
	for r := range readers {
		go func(r int) {
			defer wg.Done()
			for i := range per {
				_ = st.ListFlows()
				_, _ = st.FlowByName("prometheus_flow_0")
				if i%7 == 0 {
					_, _ = st.FlowByName("PROMETHEUS_FLOW_1")
				}
			}
		}(r)
	}
	wg.Wait()

	if got := st.ListFlows(); len(got) != 2 {
		t.Errorf("inventár má %d flowov, očakávam 2", len(got))
	}
}

// ---- AKCEPTAČNÝ TEST (requirement,  AK) --------------------------

// passiveFunnel — napodobnený composition root: L1 routing → (a) state_track
// do StateTrackeru, (b) full_triage do problem sinku (miesto, kde vzniká
// problem_instance). Sink je jediná cesta, ktorou sa v teste dá dokazovať
// "vznikol problém" — rovnaký princíp počítadiel ako gfTally v l1_test.go.
type passiveFunnel struct {
	channels L1Channels
	tracker  *StateTracker
	problems []domain.Problem
}

func newPassiveFunnel(st *StateTracker) *passiveFunnel {
	return &passiveFunnel{channels: DefaultL1Channels(), tracker: st}
}

// route — jedno L1 rozhodnutie a jeho dôsledok (žiadna logika navyše):
// state_track → inventár, full_triage → fronta problémov, blacklist/drop →
// nič (nikde sa nekresli; L1 testy kryjú počet, tu ide o to, že
// state_track kanál NEMÁ cestu k sinku).
func (f *passiveFunnel) route(ev domain.OrbitEvent, fingerprint string) domain.L1Route {
	r := L1Route(ev, f.channels)
	switch r {
	case domain.L1StateTrack:
		f.tracker.Observe(FlowEventFromOrbit(ev, fingerprint))
	case domain.L1FullTriage:
		// Full triage kanál: tu (a len tu) vzniká problém.
		f.problems = append(f.problems, domain.Problem{
			Fingerprint: fingerprint, Flow: ev.Flow,
			FirstSeen: ev.Timestamp, LastSeen: ev.Timestamp,
		})
	}
	return r
}

// TestAcceptanceConditionFlowPassiveInventory — AK: CONDITION
// eventy prúdiace L1 kanálom state_track AKTUALIZUJÚ inventár A ZÁROVEŃ
// nevznikol ani jeden problem_instance ("NEtvorí problémy
// investigácie ani notifikácie"). Kontrolný prúd (LLM flow) do sinku PRIDÁ —
// dôkaz, že sink nie je len vypnutý vypínač (bez neho by AK bol prázdny
// výrok "0 != 0").
func TestAcceptanceConditionFlowPassiveInventory(t *testing.T) {
	t0 := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	// Hodiny sa viažu na posledný výskyt: bez nich by defaulta trackeru
	// (time.Now) hodnotila fixtúru z minulosti ako ticho a test by meral
	// čas hodín testrunnera, nie stav flowu (determinizmus bez spánkov).
	st := NewStateTracker(StateTrackerConfig{Now: func() time.Time { return t0.Add(mins(4)) }})
	f := newPassiveFunnel(st)

	// CONDITION (golden mená §1.2): 5x node_health, 3x litellm_failed.
	for i := range 5 {
		ev := domain.OrbitEvent{Flow: "prometheus_node_health", FlowType: domain.FlowTypeCondition,
			Source: "prometheus", Timestamp: t0.Add(mins(i))}
		if got := f.route(ev, fmt.Sprintf("nh%02d", i)); got != domain.L1StateTrack {
			t.Fatalf("node_health #%d route = %s, očakávam state_track", i, got)
		}
	}
	for i := range 3 {
		ev := domain.OrbitEvent{Flow: "prometheus_litellm_failed_requests", FlowType: domain.FlowTypeCondition,
			Source: "prometheus", Timestamp: t0.Add(mins(i))}
		if got := f.route(ev, fmt.Sprintf("lf%02d", i)); got != domain.L1StateTrack {
			t.Fatalf("litellm_failed #%d route = %s, očakávam state_track", i, got)
		}
	}
	// Kontrolný prúd: nie CONDITION → full triage (a tam problém vzniká).
	for i := range 2 {
		ev := domain.OrbitEvent{Flow: "loki_app_logs", FlowType: domain.FlowTypeLLM,
			Source: "loki", Timestamp: t0.Add(mins(i))}
		f.route(ev, fmt.Sprintf("llm%02d", i))
	}

	conditionFlows := map[string]bool{
		"prometheus_node_health":             true,
		"prometheus_litellm_failed_requests": true,
	}
	leaked := make([]string, 0, len(f.problems))
	for _, p := range f.problems {
		if conditionFlows[p.Flow] {
			leaked = append(leaked, p.Fingerprint+"@"+p.Flow)
		}
	}
	if len(leaked) != 0 {
		t.Errorf("AK porušená (docs/02:127): CONDITION kanál vytvoril %d problem_instance: %s",
			len(leaked), strings.Join(leaked, ", "))
	}
	// Živosť sinku: kontrolný LLM prúd doň zapísal (inak by "0" nic netvrdil).
	if got := len(f.problems); got != 2 {
		t.Errorf("kontrolný full-triage prúd = %d problémov, očakávam 2 (inak je sink mŕtvy a AK je prázdny výrok)", got)
	}

	nh := mustFlow(t, st, "prometheus_node_health")
	if nh.Events != 5 {
		t.Errorf("node_health events = %d, očakávam 5", nh.Events)
	}
	if nh.State != domain.FlowOn {
		t.Errorf("node_health state = %s, očakávam on", nh.State)
	}
	if nh.LastFingerprint != "nh04" {
		t.Errorf("node_health last_fingerprint = %q, očakávam nh04", nh.LastFingerprint)
	}
	lf := mustFlow(t, st, "prometheus_litellm_failed_requests")
	if lf.Events != 3 || lf.State != domain.FlowOn {
		t.Errorf("litellm_failed = %d/%s, očakávam 3/on", lf.Events, lf.State)
	}
	if _, ok := st.FlowByName("loki_app_logs"); ok {
		t.Error("loki_app_logs nepatrí do inventára CONDITION flowov (route full_triage)")
	}
	t.Logf("AK #13: state_track=%d+%d eventov, problem_instances=0, inventár=%d flowov",
		nh.Events, lf.Events, len(st.ListFlows()))
}

// Inventár NEMÁ žiadnu cestu k Problem Store: jediné mutujúce API sú
// Observe/Silence/SetTrend/ApplyEnvTrend. Test uzamyká povrch typu —
// budúci PR, ktorý sem pridá "CreateProblem"/"Notify", ho rozbije.
// (Behaviorálny dôkaz je AK vyššie; toto je architektonická poistka,
// aby pasivita neunikla cez novú metódu o rok neskôr.)
func TestStateTrackerHasNoProblemCreatingAPI(t *testing.T) {
	src, err := os.ReadFile("statetracker.go")
	if err != nil {
		t.Fatalf("načítanie statetracker.go: %v", err)
	}
	forbidden := []string{"problem", "investigac", "notif", "alert", "email", "smtp"}
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		// Komentáre SMÚ tieto slová obsahovať — dokumentujú, čo tracker NEROBÍ.
		if !strings.HasPrefix(trimmed, "func ") {
			continue
		}
		low := strings.ToLower(trimmed)
		for _, w := range forbidden {
			if strings.Contains(low, w) {
				t.Errorf("statetracker.go deklaruje signatúru mimo pasívneho rozsahu F-202: %s", trimmed)
			}
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
