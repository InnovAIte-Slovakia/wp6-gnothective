// Triage funnel (requirement) — kompozičný koreň L1→L4.
//
// Vrstvenie §4.5: core/triage nepozná store, store nepozná core.
// Funnel je JEDINÉ miesto, kde sa skladajú triage čisté funkcie (L1Route,
// FingerprintFinding, StateTracker.Observe, FlowAck.Observe, OnRecurrence)
// nad store repository (E-02 problem_instance) a telemetry inštrumentami.
// Rovnaké pravidlo kompozície ako lokiPullStore (requirement), flowAckStore (requirement)
// a problemQueue (requirement): adaptér obsahuje len mapping + poradie volaní
// žiadne rozhodovacie pravidlá — tie ostávajú v core (testované v triage).
//
// Tvar (decision record rozhodnutie 3): buffered channel + samostatný worker
// (startOrbitSync shape, main.go). Blocking send AŽ po úspešnom CommitChunk
// tx (measure-after-success, lokipull.go:438-441 precedens) — rollback chunks
// funnel nikdy nevidia, at-least-once + dedup index ostávajú zachované.
//
// Dôležitá invariancia fingerprintov (pitfall note 0068 kontext): funnel
// počíta DVA rôzne fingerprinty vedome:
//   - triage.Fingerprint(ev) — per-EVENT, ten istý, čo píše lokiPullStore do
//     orbit_event.fingerprint (lokipull.go pullStoreEvent). FlowAck re-validácia
//     porovnáva observované id s agregáciou E-01 (flowAckStats), preto MUSÍ
//     ísť o tú istú hodnotu; inak by re-arm nikdy nenašiel novú signatúru.
//   - triage.FingerprintFinding(...) — per-FINDING, kanonická granularita
//     problému (fingerprint.go:133-145, §2.3 "1 267 findings →
//     468 problémov"). Problémová identita NIE je eventová identita.
//
// Hĺbka fronty: funnel NESMIE písať do triage.DepthGauge (R4, decision record) —
// jediný pisovateľ je RunCapacitySupervisor z DB CountQueue (single-writer
// invariancia, capacity_test.go:292).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// funnelQueueCapacity — kapacita vstupného bufferu. Odvodene z normy
	// záťaže (§2.3: ~6k riadkov/deň ≈ <1 event/s priemerne): 4096
	// udrie len pri dlhšom výpadku DB, nie pri bežnom lote. Blocking send
	// nad touto kapacitou spomalí ingest loop (žiadne tiché zahodenie —
	// kultúra F-101 DS-04).
	funnelQueueCapacity = 4096

	// funnelDrainTimeout — strop dočítania bufferu po zrušení ctx. Krátky:
	// reálne eventy v buffere sú desiatky, pool je počas drainu živý (WG
	// joined pred pool.Close(), main.go waitAll).
	funnelDrainTimeout = 5 * time.Second

	// funnelStateActive — počiatočný stav novej inštancie (§2.4b
	// recidíva/životný cyklus rieši triage.OnRecurrence + sweep, nie funnel).
	funnelStateActive = "active"
)

// funnel — L1→L2 montáž (L3/L4 tick je funnel_l4.go, S3).
//
// Zdieľané inštancie: flows je TEN ISTÝ *triage.StateTracker, čo montuje
// newFlowInventory (main.go) do GET /api/v1/flows — zápis odtiaľto je to, čo
// robí /flows reálnym (AC2, nula zmien v api vrstve). flowAck je TEN ISTÝ
// *triage.FlowAck z newFlowAck (Restore už prebehol pred štartom funnela).
type funnel struct {
	channels triage.L1Channels
	flows    *triage.StateTracker
	flowAck  *triage.FlowAck
	repos    store.Repos
	metrics  *telemetry.Metrics
	log      *slog.Logger

	// in — vstupné eventy z ingest tee; buffered, blocking (žiadny drop).
	in chan domain.OrbitEvent

	// fpFlow — fingerprint problemu → meno flowu. problem_instance NEMÁ
	// stĺpec flow (migrácia 000002, schema je fixná — requirement), a L4 needs
	// ch.PenaltyFor(flow) (§4.1 "noisy-flow penalty"). Registry je
	// in-memory čítací model rovnakej triedy ako StateTracker inventár
	// (research report R5: spec-povolený, prázdný po reštarte, doplní sa
	// prvým eventom). Bounded, žiadne DSN/anonymické dáta.
	fpFlow *flowRegistry

	// investigateTrigger — hook do vyšetrovacieho stavového stroja requirement.
	// Nastavuje ho startInvestigateWorker IBA keď je worker povolený
	// (GNOT_INVESTIGATE_ENABLED=true); inak nil a runInvestigateStage je
	// no-op (frozen spec: nové pole, newFunnel signature unchanged, testy
	// nedotknuté). Volajúci runInvestigateStage rieši P1/P2 bandy, duplicate
	// guard je vo vnútri Manager.Trigger.
	investigateTrigger investigate.TriggerFunc

	// fastPath — in-memory registrátor known-critical kôp z fast-path lookupu
	// (requirement S3, fastpath.go). Inicializuje ho newFunnel (vždy non-nil); zápis
	// robí mergeGroup pri vzniku novej kopy s matchom, čítanie robí notify
	// wiring v tierInputFor (KnownCriticalPattern). Nové pole, signature
	// newFunnel unchanged — rovnaký vzor ako investigateTrigger vyššie.
	fastPath *fastPathRegistry
	// fastPathEnabled — GNOT_NOTIFY_FASTPATH_TIER1 (default false, AK-502-1).
	// Nastaví ho startFunnelWorkers z configu (rovnaký vzor ako maintenanceGate).
	// Keď OFF, fastPathLookup je no-op bez čítania DB (regresia nula).
	fastPathEnabled bool

	// notifyEmitAtBirth — async emit Tier-1 rozhodnutia pre čerstvo vzniknutú
	// known-critical kopu (requirement S4): rešpektuje cooldown (Gate)
	// ide cez štandardnú cestu tierInputFor→Gate→applyTierDecision→markTierSent+
	// insertOutbox, nespúšťa ďalšiu investigáciu. Nastaví ho buildInvestigateRunner
	// (rovnaký vzor ako investigateTrigger: spätná väzba kompozičného koreňa do
	// wiringu, write-before-goroutine); nil = emit vypnutý (worker OFF / staršia
	// montáž / test) → fastPathLookup sa správa ako v S3 (len mark + agent).
	notifyEmitAtBirth func(ctx context.Context, clusterID string)

	// maintenanceGate — maintenance prepínač (requirement #47). Nastaví ho
	// startFunnelWorkers po newFunnel (signature nemenená, testy nedotknuté).
	// Keď enabled, recomputeTick je no-op (L3/L4 recomput pauza).
	maintenanceGate *maintenanceGate
}

// newFunnel — konštruktor montáže. in channel sa stáva tu (kapacita je
// konštanta kontraktu), aby main.go neposkladával vnútornosti.
func newFunnel(channels triage.L1Channels, flows *triage.StateTracker, flowAck *triage.FlowAck,
	repos store.Repos, metrics *telemetry.Metrics, log *slog.Logger) *funnel {
	if log == nil {
		log = slog.Default()
	}
	return &funnel{
		channels: channels,
		flows:    flows,
		flowAck:  flowAck,
		repos:    repos,
		metrics:  metrics,
		log:      log,
		in:       make(chan domain.OrbitEvent, funnelQueueCapacity),
		fpFlow:   newFlowRegistry(defaultFlowRegistryCap, triage.PercentileWindow),
		fastPath: newFastPathRegistry(),
	}
}

// l1ChannelsFromConfig — mapping config.Config → triage.L1Channels (R3:
// L1Channels NEMÁ produkčný konštruktor, triage nesmie importovať config —
// §4.5). Referenčná mappingová vrstva je l1_test.go channelsFromCfg
// toto je tá istá mapa pre produkciu.
func l1ChannelsFromConfig(cfg config.Config) triage.L1Channels {
	return triage.L1Channels{
		TestFlows:      cfg.TriageTestFlows,
		ConditionFlows: cfg.TriageConditionFlows,
		NoisyFlows:     cfg.TriageNoisyFlows,
		NoisePenalty:   cfg.TriageNoisePenalty,
	}
}

// Submit — tee bod: ingest posiela eventy CHUNKU po úspešnom CommitChunk.
// Blocking (žiadny drop); ctx zrušený = funnel sa práve uzatvára a vrátime
// chybu, ktorú volajúci LOGNE — CommitChunk už bol úspešný, data sú v E-01,
// takže ide o pod counts funnela, nie o stratu dát (at-least-once + dedup).
//
// Kontrola ctx je PRED sendom zámerne: select by pri prázdnom bufferi mohol
// nechať prechod aj po zrušení (výber medzi dvoma pripravenými vétami je
// nedeterministický) a event by skončil v buffere, z ktorého už Run nečíta
// (drain beží raz, pred návratom) — tiché zahodenie, ktoré kultúra DS-04
// pripúšťa len hlasne.
func (f *funnel) Submit(ctx context.Context, events []domain.OrbitEvent) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cmd: funnel submit zamietnutý (%d eventov): %w", len(events), err)
	}
	sent := 0
	for _, ev := range events {
		select {
		case f.in <- ev:
			sent++
		case <-ctx.Done():
			return fmt.Errorf("cmd: funnel submit zamietnutý (%d eventov neodoslaných z %d): %w",
				len(events)-sent, len(events), ctx.Err())
		}
	}
	return nil
}

// Run — worker: spracováva vstup, po zrušení ctx DOČÍTA buffer a vráti sa.
// Tvar = startOrbitSync (main.go:335-344): wg.Add/go/defer Done mimo, tu len
// telo vlákna. crash-nesmie: každý event je izolovaný, chyba DB sa len loguje.
func (f *funnel) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			f.drain(ctx)
			return
		case ev := <-f.in:
			f.processEvent(ctx, ev)
		}
	}
}

// drain — dočítanie zvyšného bufferu po zrušení signal ctx. DB práca potrebuje
// NEzrušený kontext (pool je stále živý — waitAll beží pred pool.Close()),
// preto WithoutCancel + vlastný časový strop (K8s grace 30 s, §4.4).
func (f *funnel) drain(ctx context.Context) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), funnelDrainTimeout)
	defer cancel()
	for {
		select {
		case ev := <-f.in:
			f.processEvent(dctx, ev)
		default:
			return
		}
	}
}

// processEvent — jeden event celým funnelom, v PORADÍ, ktoré viaže kontrakty:
//
//  1. FlowAck.Observe na KAŽDOM evente (flowack.go:673) — muted alebo nie.
//     Mute nesmie prís o dáta: E-01 zápis urobil ingest pred routingom
//     (flowack.go:17-18), tu sa len potichu preskočí problem instance.
//  2. L1Route — rozhodnutie o vetve (meno flowu pred enumom, l1.go:66).
//  3. StateTrack → StateTracker.Observe (IBA táto vetva, statetracker.go:158).
//  4. Blacklist → počítadlo ("drop + counter").
//  5. Full-triage → per-finding dedup + E-02 write.
func (f *funnel) processEvent(ctx context.Context, ev domain.OrbitEvent) {
	// (1) per-event fingerprint = tá istá hodnota ako orbit_event.fingerprint.
	evFP := triage.Fingerprint(ev)
	fe := triage.FlowEventFromOrbit(ev, evFP)

	muted := false
	if f.flowAck != nil {
		muted = f.flowAck.Observe(fe)
	}

	// (2) routing
	route := triage.L1Route(ev, f.channels)
	switch route {
	case domain.L1StateTrack:
		// (3) CONDITION → zdieľaný inventár (AC2: /api/v1/flows reálny)
		if f.flows != nil {
			f.flows.Observe(fe)
		}
		f.countL1(ctx, l1Condition)
	case domain.L1Blacklist:
		// (4) TEST/JS — žiadna problem instance, len počítadlo
		f.countL1(ctx, l1Blacklist)
	case domain.L1FullTriage:
		f.countL1(ctx, l1Routed)
		if muted {
			// utlmený flow: eventy sa počítajú a ukladajú (E-01), len
			// nevytvárajú problem instances
			return
		}
		f.upsertFindings(ctx, ev)
	default:
		// L1Drop súčasný L1Route nevracia (l1.go:66-83); obranna vetva bez
		// počítadla — ak by sa veto pridalo, nesmie skončiť ticho.
		f.log.Debug("funnel: neznáma L1 vetva", "route", string(route), "flow", ev.Flow)
	}
}

// upsertFindings — L2 per-finding dedup + E-02 write (kanonická granularita,
// fingerprint.go:133-145). Event bez findings netvorí problém (nie je čo
// deduplikovať), ale počítadlo routed ho už zapísalo.
func (f *funnel) upsertFindings(ctx context.Context, ev domain.OrbitEvent) {
	if f.repos.Problems == nil {
		return
	}
	// Ghost instances (decision record-001): anchorless nálezy
	// (finding-text anchors=∅) nemajú stabilnú entitu, takže per-finding
	// fallback fingerprint by sa v reálnych dátach rozpadol na desiatky
	// unikátnych kľúčov bez zdroja v orbit_event. Kľúčujeme ich preto na
	// event-level fingerprint (ten istý, čo ide do orbit_event.fingerprint),
	// čím sa dedup zrovná so zdrojom a parafrázy toho istého javu sa zlúčia.
	// (F-105: ghost s flow dostane `proc` kotvu — anchors nie je
	// prázdne, takže ide F-105 anchor path; event-level fallback ostáva len
	// pre zdroje bez flow identity.)
	evFP := triage.Fingerprint(ev)
	for _, fi := range ev.Findings {
		text := findingText(fi)
		anchors := triage.ExtractAnchors(domain.OrbitEvent{Flow: ev.Flow, Findings: []domain.Finding{fi}})
		var fp string
		if len(anchors) == 0 {
			fp = evFP // anchorless → identita na úrovni eventu (pozri vyššie)
		} else {
			fp = triage.FingerprintFinding(ev.Flow, ev.Summary, text) // per-finding v3
		}
		if anchors == nil {
			anchors = []domain.Anchor{} // prázdny jsonb pole, NIE literal null
		}
		sev := findingSeverity(fi, ev)
		f.fpFlow.note(fp, ev.Flow, time.Now().UTC())
		if err := f.upsertOne(ctx, ev, fp, anchors, sev); err != nil {
			// jeden zlyhajúci finding nesmie zastaviť event ani worker
			// (crash-nesmie, kultúra F-101 DS-04: hlasno, nie ticho)
			telemetry.LogError(ctx, f.log, "funnel: problem_instance zápis zlyhal", err)
		}
	}
}

// upsertOne — dedup cesta: GetByFingerprint → Create (nový) | OnRecurrence →
// Update (recidíva). Žiadna logika navyše: lifecycle rozhoduje triage,
// perzistenciu robí store.
func (f *funnel) upsertOne(ctx context.Context, ev domain.OrbitEvent, fp string,
	anchors []domain.Anchor, sev pgtype.Text) error {
	ab, err := json.Marshal(anchors)
	if err != nil {
		return fmt.Errorf("cmd: funnel anchors %s: %w", fp, err)
	}
	at := ev.Timestamp
	if at.IsZero() {
		at = time.Now().UTC()
	}

	inst, err := f.repos.Problems.GetByFingerprint(ctx, fp)
	if errors.Is(err, store.ErrNotFound) {
		return f.repos.Problems.Create(ctx, store.ProblemInstance{
			ID:              store.NewID(),
			Fingerprint:     fp,
			FirstSeen:       at.UTC(),
			LastSeen:        at.UTC(),
			RecurrenceCount: 0,
			SeverityMedian:  sev,
			State:           funnelStateActive,
			Anchors:         ab,
		})
	}
	if err != nil {
		return fmt.Errorf("cmd: funnel get by fingerprint %s: %w", fp, err)
	}

	// "changed" robí VOLAJÚCI (lifecycle.go:149): zmena severity alebo
	// anchorov oproti perzistentnému stavu.
	changed := severityChanged(inst, sev) || anchorsChanged(inst, anchors)
	snap := triage.ProblemSnapshot{
		State:      domain.ProblemState(inst.State),
		FirstSeen:  inst.FirstSeen,
		LastSeen:   inst.LastSeen,
		LastChange: inst.LastChange,
		Recurrence: int(inst.RecurrenceCount),
	}
	out := triage.OnRecurrence(snap, changed, at.UTC())

	// G115 guard: out.Recurrence prichádza z triage.OnRecurrence, ktoré len
	// pripočíta jednotku k prečítanému rec_count (int32 stĺpec E-02), takže
	// hodnota je v praxi bezpečná — jediné prekročenie je wrap pri MaxInt32
	// recidívach tej ktorej inštancie. Guard je fail-fast poistka: tichý
	// zápor v rec_count by klamlivo rozhodol L4 skóre aj stale hranicu.
	if out.Recurrence < 0 || out.Recurrence > math.MaxInt32 {
		return fmt.Errorf("cmd: funnel upsert %s: recurrence %d mimo rozsahu int32", fp, out.Recurrence)
	}
	inst.LastSeen = out.LastSeen.UTC()
	inst.RecurrenceCount = int32(out.Recurrence)
	inst.State = string(out.State)
	if changed {
		inst.LastChange = out.LastChange.UTC()
	}
	// Udržiavame konzervatívnu definíciu severity_median pre inštanciu:
	// median jednej vzorky = tá vzorka; pri recidíve držíme ťažšiu severitu,
	// aby eskalácia nezmizla (F-210 median platí pre agregát clustra, nie
	// pre jednu inštanciu — agregáciu počíta L4 volajúci).
	inst.SeverityMedian = maxSeverity(inst.SeverityMedian, sev)
	inst.Anchors = ab
	// PriorityScore sa zapisuje z prečítaného riadku (Update prepisuje aj
	// tento stĺpec): nil by zmazal existujúce L4 skóre.
	return f.repos.Problems.Update(ctx, inst)
}

// findingText — text jedného findingu pre fingerprint aj anchor extrakciu.
// Poradie description+evidence = tá istá spojnica ako ExtractAnchors
// (fingerprint.go:42-48), čiže fingerprint a anchors sú z TOHO ISTÉHO textu.
func findingText(fi domain.Finding) string {
	return fi.Description + "\n" + fi.Evidence
}

// findingSeverity — severita nálezu; prázdna = preberáme MaxSeverity eventu
// (parser ho počíta z findings, takže ide o konzistentný fallback, nie invent).
func findingSeverity(fi domain.Finding, ev domain.OrbitEvent) pgtype.Text {
	s := fi.Severity
	if s == "" {
		s = ev.MaxSeverity
	}
	if s == "" {
		return store.NullText()
	}
	return store.Text(string(s))
}

// severityChanged — zmena severity oproti perzistentnému záznamu.
func severityChanged(inst store.ProblemInstance, now pgtype.Text) bool {
	return inst.SeverityMedian.String != now.String
}

// anchorsChanged — porovnanie anchorov ŠTRUKTÚROU, nie bajtmi: stĺpec je
// jsonb, ktoré normalizuje medzery aj poradie kľúčov, takže byte-compare by
// hlásil zmenu pri každom ticku (a staleness kotva by sa nikam neposúvala).
func anchorsChanged(inst store.ProblemInstance, now []domain.Anchor) bool {
	var stored []domain.Anchor
	if len(inst.Anchors) > 0 {
		if err := json.Unmarshal(inst.Anchors, &stored); err != nil {
			return true // nečitateľný jsonb = radšej posuň kotvu ako ticho
		}
	}
	if len(stored) != len(now) {
		return true
	}
	for i := range stored {
		if stored[i] != now[i] {
			return true
		}
	}
	return false
}

// maxSeverity — ťažšia z dvoch severít podľa domain.Weight (NULL = najľahšia).
func maxSeverity(a, b pgtype.Text) pgtype.Text {
	if !b.Valid {
		return a
	}
	if !a.Valid || domain.Severity(b.String).Weight() >= domain.Severity(a.String).Weight() {
		return b
	}
	return a
}

// -- počítadlá -------------------------------------------------------------

// l1Vetva — identifikátor L1 vetvy pre počítadlo (mapovanie na kontraktové
// inštrumenty je jediné miesto, aby sa meno nedalo pomýliť s inou vetvou).
type l1Vetva int

const (
	l1Routed l1Vetva = iota
	l1Condition
	l1Blacklist
)

func (f *funnel) instrument(v l1Vetva) metric.Int64Counter {
	if f.metrics == nil {
		return nil
	}
	switch v {
	case l1Routed:
		return f.metrics.FunnelL1RoutedTotal
	case l1Condition:
		return f.metrics.FunnelL1ConditionTotal
	case l1Blacklist:
		return f.metrics.FunnelL1BlacklistTotal
	}
	return nil
}

// countL1 — jeden routed/condition/blacklist event. Počítadlo je
// fire-and-forget (flowAckCounter precedents: bez rušenia).
func (f *funnel) countL1(ctx context.Context, v l1Vetva) {
	c := f.instrument(v)
	if c == nil {
		return
	}
	c.Add(ctx, 1)
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: funnel fast-path wiring — funnel.fastPath (fastPathRegistry) + funnel.fastPathEnabled prid. v newFunnel (signature unchanged), nastavené v startFunnelWorkers z GNOT_NOTIFY_FASTPATH_TIER1)
// Modified by AI Kilo, used model litellm/ornith-1.5 (B-135-1: anchorless findings → event-level fingerprint v upsertFindings (hoist evFP mimo loop, anchorless vetva), FingerprintVersion 3→4)
// Generated/modified by AI Kilo, used model litellm/glm-5.3
