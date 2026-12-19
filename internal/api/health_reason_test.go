package api

// D4 (review finding AK-2): `reason` v tele /healthz. Test drží JSON
// kontrakt, nie internú štruktúru: prítomný dôvod musí byť v tele, prázdny
// sa NESMIE objaviť (starý tvar odpovede a čistý stav ostávajú bez poľa —
// `reason` znamená „toto je trvajúci výpadok").
//
// Asercia ide cez DEKÓDOVANÉ telo, nie cez surové bajty: encoding/json
// escapuje „>" na \u003e (HTML-safe default), takže porovnanie reťazca
// v bajtoch by testovalo escapovanie, nie kontrakt.

import (
	"encoding/json"
	"testing"
)

func decodeBody(t *testing.T, st HealthStatus) map[string]any {
	t.Helper()
	body, err := json.Marshal(healthResponseFrom(st))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return decoded
}

func TestHealthResponseCarriesSustainedOutageReason(t *testing.T) {
	const reason = "smtp unreachable >5m (since 2026-10-27T20:00:00Z)"

	decoded := decodeBody(t, HealthStatus{
		Deps:   []HealthDep{{Name: "smtp", State: "down"}},
		Reason: reason,
	})
	got, ok := decoded["reason"].(string)
	if !ok {
		t.Fatalf("telo /healthz nemá reason: %v", decoded)
	}
	if got != reason {
		t.Errorf("reason = %q, chcem %q", got, reason)
	}
	// Dôvod nesmie vytlačiť deps mapu — operátor potrebuje oboje.
	depsMap, ok := decoded["deps"].(map[string]any)
	if !ok || depsMap["smtp"] != "down" {
		t.Errorf("deps mapa chýba v tele s dôvodom: %v", decoded["deps"])
	}
}

func TestHealthResponseOmitsReasonWhenHealthy(t *testing.T) {
	decoded := decodeBody(t, HealthStatus{Deps: []HealthDep{{Name: "smtp", State: "ok"}}})
	if _, present := decoded["reason"]; present {
		t.Fatalf("zdravý stav nesmie niesť reason (omitempty): %v", decoded)
	}
}

// TestHealthResponseCarriesDeadLetterCount — D6 (review finding AK-1/AK-2)
// `/healthz` telo nesie `dead_letter_count` z toho istého agregátu, ktorý číta
// admin karta aj globálny banner. Nula je MERATEĽNÝ stav (žiadne terminal
// zlyhanie), nie chýbajúce pole — inak by operátor nevedel rozlíšiť „nemáme
// dead-lettery" od „toto nasadenie to nesleduje".
func TestHealthResponseCarriesDeadLetterCount(t *testing.T) {
	decoded := decodeBody(t, HealthStatus{DeadLetterCount: 3})
	got, ok := decoded["dead_letter_count"].(float64)
	if !ok {
		t.Fatalf("telo /healthz nemá dead_letter_count: %v", decoded)
	}
	if int(got) != 3 {
		t.Errorf("dead_letter_count = %v, chcem 3", got)
	}

	zero := decodeBody(t, HealthStatus{})
	v, present := zero["dead_letter_count"]
	if !present {
		t.Fatalf("nula musí byť v tele explicitne (merateľný stav): %v", zero)
	}
	if n, isNum := v.(float64); !isNum || int(n) != 0 {
		t.Errorf("dead_letter_count pri nule = %v, chcem 0", v)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
