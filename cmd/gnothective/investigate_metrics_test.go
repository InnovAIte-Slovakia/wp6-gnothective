// CT-1 DELIVERABLE 5 — investigate metrika nad REALNOU telemetriou
// (scrape kontrakt). Existujúce testy stavaninštrumenty priamo; toto je jediná
// cesta, ktorá overí, že montáž workera emituje kontraktové family mená
// (§2.8) a že gauge číta živú hodnotu, nie default pri registrácii.
package main

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// TestInvestigateMetricsCountersOverScrape — created→investigations_total,
// failed→investigations_failed_total, terminal→ŽIADNA séria (frozen: dedikovaný
// counter na úspešnú termináciu neexistuje, requirement). Rodičia skúmajú skutočný
// scrape, nie inštrument v pamäti.
func TestInvestigateMetricsCountersOverScrape(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := newInvestigateMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("newInvestigateMetrics: %v", err)
	}

	m.IncInvestigation(investigate.KindCreated)
	m.IncInvestigation(investigate.KindCreated)
	m.IncInvestigation(investigate.KindFailed)
	m.IncInvestigation(investigate.KindTerminal)
	m.IncInvestigation("neznama-kind")

	ex := parseExposition(t, tgt.scrape(t))
	for _, tc := range []struct {
		family string
		want   float64
	}{
		{"gnothective_investigations_total", 2},
		{"gnothective_investigations_failed_total", 1},
	} {
		typ, ok := ex.familyType(tc.family)
		if !ok {
			t.Errorf("chýba kontraktová family %s, scrape má %v", tc.family, ex.familyNames())
			continue
		}
		if typ != "counter" {
			t.Errorf("%s druh = %q, chcem counter", tc.family, typ)
		}
		sum := 0.0
		for _, s := range ex.samplesNamed(tc.family) {
			sum += s.value
		}
		if sum != tc.want {
			t.Errorf("%s súčet = %v, chcem %v", tc.family, sum, tc.want)
		}
	}
	// terminal a neznámý kind nesmú vytvoriť vlastnú family (kardinalita §2.8).
	for _, name := range ex.familyNames() {
		if name == "gnothective_investigations_terminal_total" {
			t.Error("terminal musí byť no-op (zadokumentovaný gap §2.8), nie nový counter")
		}
	}
}

// TestInvestigateStalledGaugeReadsLiveValue — gauge je async observable:
// scrape MUSÍ vidieť poslednú hodnotu producenta (Q-203 norma should-be-0),
// nie nulu pri registrácii. Nula po registrácii by bola tichá diera.
func TestInvestigateStalledGaugeReadsLiveValue(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := newInvestigateMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("newInvestigateMetrics: %v", err)
	}
	m.SetNonTerminalStalledGauge(3)
	reg, err := m.registerStalledGauge(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("registerStalledGauge: %v", err)
	}
	if reg == nil {
		t.Fatal("s meterom musí vrátiť registráciu (inak gauge nikto neodoberá)")
	}

	ex := parseExposition(t, tgt.scrape(t))
	if _, ok := ex.familyType("gnothective_investigations_stalled"); !ok {
		t.Fatalf("chýba gauge family, scrape má %v", ex.familyNames())
	}
	if got := ct5GaugeValue(ex, "gnothective_investigations_stalled"); got != 3 {
		t.Errorf("gauge = %v, chcem 3 (živá hodnota producenta)", got)
	}

	// Producent vidí nápravu → gauge klesne na nulu (norma should-be-0).
	m.SetNonTerminalStalledGauge(0)
	if got := ct5GaugeValue(parseExposition(t, tgt.scrape(t)), "gnothective_investigations_stalled"); got != 0 {
		t.Errorf("po náprave gauge = %v, chcem 0", got)
	}
}

// TestInvestigateMetricsNilSafe — montáž bez telemetrie (meter nil) a totally
// nil recorder MUSÍ byť použiteľný: worker beží aj pred inicializáciou
// telemetrie a smoke test bez metera nesmie spadnúť na nil dereference.
func TestInvestigateMetricsNilSafe(t *testing.T) {
	t.Parallel()
	m, err := newInvestigateMetrics(nil)
	if err != nil {
		t.Fatalf("meter nil: %v", err)
	}
	if m == nil {
		t.Fatal("meter nil musí vrátiť no-op adaptér, nie nil")
	}
	m.IncInvestigation(investigate.KindCreated)
	m.IncInvestigation(investigate.KindFailed)
	m.SetNonTerminalStalledGauge(1)
	reg, err := m.registerStalledGauge(nil)
	if err != nil || reg != nil {
		t.Errorf("meter nil = žiadna registrácia, dostali sme %v/%v", reg, err)
	}

	var nilRec *investigateMetrics
	nilRec.IncInvestigation(investigate.KindCreated)
	nilRec.SetNonTerminalStalledGauge(2)
}

// ct5GaugeValue — hodnota jedine vzorky gauge family (-1 ak chýba).
func ct5GaugeValue(ex exposition, name string) float64 {
	for _, s := range ex.samplesNamed(name) {
		return s.value
	}
	return -1
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
