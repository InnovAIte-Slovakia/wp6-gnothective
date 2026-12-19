package main

// D4 (review finding AK-2) — kompozičný most: deps.Registry (down-since +
// prah) → api.HealthStatus.Reason, ktorý číta /healthz a GUI banner.
//
// Test ide cez REÁLNU montážnu tabuľku a reálny ping loop (žiadna napodobenina
// Snapshotu): smtp pinger zlyhá, registry zaznamená sériu a adaptér z nej
// poskladá vetu. Prah sa v testoch skracuje/naťahuje, aby boli obe strany
// hrany deterministické (pod prahom ticho, nad prahom dôvod s časom začiatku).

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/deps"
)

// smtpFailingRegistry — registry s padajúcim smtp pingerom a bežiacim ping
// loopom; vráti sa až keď registry smtp naozaj odmeral (inak by test
// asertoval na unknown).
func smtpFailingRegistry(t *testing.T, threshold time.Duration) *deps.Registry {
	t.Helper()
	cfg := depsTestConfig()
	cfg.SmtpDegradedAfter = threshold
	reg, pingers := stubRegistry(t, cfg, nil)
	pingers["smtp"].fail.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go deps.Run(ctx, reg, discardLogger())

	if !eventuallyTrue(5*time.Second, func() bool {
		for _, st := range reg.Snapshot() {
			if st.Name == "smtp" {
				return st.State != deps.StateUnknown
			}
		}
		return false
	}) {
		t.Fatal("smtp ping nenabehol — registry ostal unknown")
	}
	return reg
}

func TestHealthStatusAdapterReasonForSustainedSmtpOutage(t *testing.T) {
	reg := smtpFailingRegistry(t, time.Minute)
	// now posunuté za prah: dôvod musí vzniknúť bez čakania v reálnom čase.
	a := healthStatusAdapter{reg: reg, now: func() time.Time { return time.Now().Add(time.Hour) }}

	st := a.HealthStatus()
	const wantPrefix = "smtp unreachable >1m (since "
	if !strings.HasPrefix(st.Reason, wantPrefix) {
		t.Fatalf("reason = %q, chcem prefix %q", st.Reason, wantPrefix)
	}
	// Čas začiatku výpadku = RFC3339 v UTC (operátor ho porovná s logmi).
	tail := strings.TrimPrefix(st.Reason, wantPrefix)
	if !strings.HasSuffix(tail, "Z)") || len(tail) != len("2026-10-27T20:00:00Z)") {
		t.Errorf("čas začiatku výpadku nie je RFC3339 UTC: %q", st.Reason)
	}
	// Dôvod nesmie vytlačiť deps riadky — banner aj badge čítajú stav.
	var smtpState string
	for _, d := range st.Deps {
		if d.Name == "smtp" {
			smtpState = d.State
		}
	}
	if smtpState != deps.StateDown.String() && smtpState != deps.StateDegraded.String() {
		t.Fatalf("smtp stav v agregáte = %q, chcem degraded|down", smtpState)
	}
}

func TestHealthStatusAdapterNoReasonBelowThreshold(t *testing.T) {
	reg := smtpFailingRegistry(t, time.Hour)
	a := healthStatusAdapter{reg: reg, now: time.Now} // reálny čas << prah

	if got := a.HealthStatus().Reason; got != "" {
		t.Fatalf("pod prahom sa dôvod neuvádza, dostal som %q", got)
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (EN baseline — reason prefix flip „(od …)" → „(since …)"; asercia ide za deps.DegradationReason EN tvarom)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
