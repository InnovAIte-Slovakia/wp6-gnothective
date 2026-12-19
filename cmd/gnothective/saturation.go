// Saturation gauges (requirement) — kompozičný koreň.
//
// §2.8 zlaté signály → Saturation: gnothective_queue_depth
// (registrovaný už v capacity.go, requirement nad triage.DepthGauge)
// gnothective_agent_slots_busy a gnothective_outbox_depth. Tieto dve sú tu,
// lebo ich producentia prídu až v nadväzujúcich úlohách (requirementx semafor
// obsadených slotov, requirementx outbox drain). Existencia série je ale fáza-1
// kontrakt: dashboardy a alerting sa viažu na mená, nie na hodnoty.
//
// Hodnota pri registrácii je 0, nie absencia bodu: async gauge s callbackom,
// čo vráti jeden bod s nulou, emituje sériu už prvým scrape.
//
// Labele identity (project, service_namespace, service_name,
// deployment_environment_name) nedáva táto funkcia — pridáva ich
// WithResourceAsConstantLabels v metrics.go na každej sérii (§2.8).
//
// Kontraktový rozsah agent_slots_busy je 0..GNOT_MAX_CONCURRENT. Hornú
// medzeru drží runtime slider (config.RuntimeConfig); do metrického labelu
// nepatrí — label by bol zmenou kardinality kontraktu.
package main

import (
	"context"
	"fmt"
	"sync"

	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// slotBusyProvider — shared provider pre gnothective_agent_slots_busy gauge.
// Producer (requirement SlotAllocator) vzniká až keď je investigate worker povolený
// (buildInvestigateRunner, až PO tejto registrácii v serve), preto gauge
// číta provider, nie priamo allocator: worker do neho vloží alloc.BusySlots
// (set), gauge číta aktuálnu hodnotu (value). Worker vypnutý (default) →
// busy=nil → 0 (fáza-1 kontrakt: gauge prítomná vždy, hodnota 0 kým producer
// nebeží). Mutex chráni čítanie callbackom (OTel SDK thread) aj zápis workerom.
type slotBusyProvider struct {
	mu   sync.Mutex
	busy func() int
}

func (p *slotBusyProvider) set(busy func() int) {
	p.mu.Lock()
	p.busy = busy
	p.mu.Unlock()
}

func (p *slotBusyProvider) value() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy == nil {
		return 0
	}
	return float64(p.busy())
}

// outboxDepthProvider — producer gnothective_outbox_depth (requirement
// D5). Rovnaká úvaha ako slotBusyProvider: gauge sa registruje v serve fáze
// ešte pred montážou repo/producenta, preto číta provider a worker do neho
// vloží zdroj (outbox repo cez set), nie priamo hodnotu.
//
// Semantika pri výpadku (D5, „wire outage → gauge stays last value/0 + WARN"):
// `sample` vráti poslednú úspešne prečítanú hodnotu — nikdy nespadne na 0 pri
// chybe, lebo nula by na dashboarde L5 vyzerala ako „fronta prázdna" práve
// počas výpadku DB (tichý klam). Prvý scrape bez úspešného čítania = 0
// (fáza-1 kontrakt: séria existuje vždy) a chybu hlási worker WARN-om.
type outboxDepthProvider struct {
	mu   sync.Mutex
	last float64
	read func(context.Context) (int, error)
}

// setProducer — worker vloží funkciu čítania hĺbky (nil = worker nevznikol
// alebo outbox repo chýba → gauge ostáva na poslednej hodnote, default 0).
func (p *outboxDepthProvider) setProducer(read func(context.Context) (int, error)) {
	p.mu.Lock()
	p.read = read
	p.mu.Unlock()
}

// sample — aktuálna hĺbka pre gauge callback. Úspech → nová hodnota (a jej
// uloženie ako posledná známa); chyba alebo chýbajúci producer → posledná
// známa hodnota (nikdy nespadne na 0 — výpadok DB nie je prázdna fronta).
func (p *outboxDepthProvider) sample(ctx context.Context) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.read == nil {
		return p.last
	}
	n, err := p.read(ctx)
	if err != nil {
		return p.last
	}
	p.last = float64(n)
	return p.last
}

// registerSaturationGauges — gnothective_agent_slots_busy +
// gnothective_outbox_depth. agent_slots_busy číta slotBusyProvider (requirement
// SlotAllocator je jeho producent; worker vypnutý → 0); outbox_depth číta
// outboxDepthProvider (requirement D5 — producent je outbox worker
// kým nebeží → 0). Zlyhanie je fatálne v rovnakej kultúre (requirements) ako
// pri business metriách, queue_depth či deps_state: metrický kontrakt je časť
// identifikovateľnosti prevádzky, ticho bez gauge by klamalo kapacitné
// dashboardy a alerting na ne.
func registerSaturationGauges(meter metric.Meter, busy *slotBusyProvider,
	outbox *outboxDepthProvider) error {
	if _, err := telemetry.RegisterGauge(meter, telemetry.MetricAgentSlotsBusy,
		"Occupied agent slots 0..GNOT_MAX_CONCURRENT (saturation)",
		func(context.Context) ([]telemetry.GaugeSample, error) {
			return []telemetry.GaugeSample{{Value: busy.value()}}, nil
		}); err != nil {
		return fmt.Errorf("cmd: gauge %s: %w", telemetry.MetricAgentSlotsBusy, err)
	}
	if _, err := telemetry.RegisterGauge(meter, telemetry.MetricOutboxDepth,
		"Outbox queue depth (saturation; pending rows)",
		func(ctx context.Context) ([]telemetry.GaugeSample, error) {
			return []telemetry.GaugeSample{{Value: outbox.sample(ctx)}}, nil
		}); err != nil {
		return fmt.Errorf("cmd: gauge %s: %w", telemetry.MetricOutboxDepth, err)
	}
	return nil
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
