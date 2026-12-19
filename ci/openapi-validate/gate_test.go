//go:build openapi

// gate_test.go — AK3 unit úroveň: sonda musí rozlíšiť 404 (endpoint
// neexistuje) od 200 s poškodeným dokumentom, a to bez binárky aj bez DB.
//
// Dôvod, prečo unit úroveň stačí na AK3: znenie hlášky je viazané na
// sentinel v gate.go, nie na prostredie. Integracný test potom overí,
// že reálna binary dnes vracia práve 404 (a teda práve túto vetvu).
package openapivalidate

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// gateClient — kratky timeout, aby nedostupna sonda neutiahla test
// do 10-min timeoutu CI jobu.
func gateClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second}
}

// isMissing — rozhodnutie na sentinel (errors.Is) v testovacej vetve.
func isMissing(err error) bool {
	return errors.Is(err, ErrMissingEndpoint)
}

// newStaticServer — httptest server, ktorý na CESTU openapiPath odpovie
// fixným stavom. Zvyšok ciest = 404, teda stav binary bez OpenAPI route
// (presne súčasný main). Server sa uzatvára cez t.Cleanup.
func newStaticServer(t *testing.T, status int, body string) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc(openapiPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestFetchMissingEndpoint — AK3: 404 → sentinel, a hláška musí obsahovať
// obe viazanosti AK (vetu "OpenAPI endpoint neexistuje" aj odkaz #42).
func TestFetchMissingEndpoint(t *testing.T) {
	base := newStaticServer(t, http.StatusNotFound, `{"status":"not found"}`)

	_, err := fetchSpec(t.Context(), gateClient(), base)
	if err == nil {
		t.Fatal("404 musi byt chyba (ziaden tichy success — PIT-2026-0076)")
	}
	if !isMissing(err) {
		t.Fatalf("ocakavam ErrMissingEndpoint, dostala sa ina chyba: %v", err)
	}

	msg := err.Error()
	if !strings.Contains(msg, "OpenAPI endpoint neexistuje") {
		t.Errorf("hlaska neobsahuje viazanu vetu AK3: %q", msg)
	}
	if !strings.Contains(msg, "#42") {
		t.Errorf("hlaska neobsahuje odkaz #42: %q", msg)
	}
	t.Logf("AK3 hlaska OK: %s", msg)
}

// TestFetchValidSpec — 200 + platny dokument → brána prejde (budúci stav
// po requirement; dnes táto vetva žije len z fixtúry).
func TestFetchValidSpec(t *testing.T) {
	base := newStaticServer(t, http.StatusOK, fixtureValid)

	if err := probeAndValidate(t.Context(), gateClient(), base); err != nil {
		t.Fatalf("200 + platny 3.1 dokument musi byt zeleny: %v", err)
	}
}

// TestFetchBrokenSpec — 200 + poškodený dokument → zlyhá s detailom
// validátora (AK2), NIE so sentinelom chýbajúceho endpointu (AK3).
// Zámena týchto dvoch stavov je presne to, čo brána nesmie urobiť.
func TestFetchBrokenSpec(t *testing.T) {
	base := newStaticServer(t, http.StatusOK, fixtureBrokenRef)

	err := probeAndValidate(t.Context(), gateClient(), base)
	if err == nil {
		t.Fatal("200 + poskodeny dokument musi zlyhat (AK2)")
	}
	if isMissing(err) {
		t.Fatalf("poskodeny dokument nesmie byt reportovany ako chybajuci endpoint: %v", err)
	}
	t.Logf("poskodeny dokument spravne odmietnuty: %v", err)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
