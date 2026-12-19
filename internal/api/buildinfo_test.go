// Kontrakt build identity (review finding D-1): /healthz aj /version nesú
// build_sha, build_time a schema_version.
//
// PREČO test: demo beh 2026-10-21 bežal image ccedec0f, kým fix #209 bol
// zmergovaný 2026-10-22 — regresia ostala bez signálu práve preto, že odpovede
// nevedeli povedať, ktorý commit beží. Test stráži tri veci: polia sú VŽDY
// prítomné (žiadny omitempty), ldflag hodnoty sa premietnu do oboch odpovedí
// a schema_version ide zo seamu (bez neho "unknown", nikdy prázdny reťazec).
package api

import (
	"net/http"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// stubSchemaVersion — testovací seam: hodnota, ktorú by inak dodal kompozičný
// koreň z store.LatestMigration.
type stubSchemaVersion string

func (s stubSchemaVersion) SchemaVersion() string { return string(s) }

// buildIdentityKeys — polia, ktoré musia byť v oboch telách (D-1).
var buildIdentityKeys = []string{"build_sha", "build_time", "schema_version"}

// healthBody — GET cesta → dekódované telo (rovnaký dekodér ako infra_test.go,
// teda kľúče na drôte, nie Go štruktúra).
func healthBody(t *testing.T, srv http.Handler, path string) map[string]any {
	t.Helper()
	rec := do(t, srv, http.MethodGet, path)
	return decodeJSONMap(t, rec.Code, rec.Body.Bytes())
}

// assertBuildIdentity — jedno miesto pre obe cesty (/healthz aj /version):
// kľúč existuje a má očakávanú hodnotu (chýbajúci kľúč = regresia kontraktu).
func assertBuildIdentity(t *testing.T, path string, body map[string]any, wantSHA, wantTime, wantSchema string) {
	t.Helper()
	for _, key := range buildIdentityKeys {
		if _, ok := body[key]; !ok {
			t.Fatalf("%s: chýba pole %q (D-1 kontrakt: identita buildu je VŽDY v tele)", path, key)
		}
	}
	if body["build_sha"] != wantSHA {
		t.Errorf("%s: build_sha = %v, chceme %q", path, body["build_sha"], wantSHA)
	}
	if body["build_time"] != wantTime {
		t.Errorf("%s: build_time = %v, chceme %q", path, body["build_time"], wantTime)
	}
	if body["schema_version"] != wantSchema {
		t.Errorf("%s: schema_version = %v, chceme %q", path, body["schema_version"], wantSchema)
	}
}

// TestBuildIdentityDefaults — lokálny build bez ldflags a bez seamu: polia sú
// prítomné a nesú "unknown" (merateľný stav, nie vynechané pole).
func TestBuildIdentityDefaults(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"})
	for _, path := range []string{"/healthz", "/version"} {
		body := healthBody(t, srv, path)
		assertBuildIdentity(t, path, body, domain.UnknownBuildValue, domain.UnknownBuildValue, domain.UnknownBuildValue)
	}
}

// TestBuildIdentityInjected — simulácia ldflags + nasadeného seamu: hodnoty
// musia byť v OBIDVOCH odpovediach rovnaké (jediný zdroj identity). Presne
// túto hodnotu porovnáva post-deploy kontrola s docker labelom image.
func TestBuildIdentityInjected(t *testing.T) {
	prevSHA, prevTime := domain.ServiceBuildSHA, domain.ServiceBuildTime
	domain.ServiceBuildSHA = "9eb3bc5e1f0a2b3c4d5e6f708192a3b4c5d6e7f8"
	domain.ServiceBuildTime = "2026-10-25T08:38:42Z"
	t.Cleanup(func() { domain.ServiceBuildSHA, domain.ServiceBuildTime = prevSHA, prevTime })

	srv := NewServer(domain.Config{Version: "test"}, WithSchemaVersion(stubSchemaVersion("32")))
	for _, path := range []string{"/healthz", "/version"} {
		body := healthBody(t, srv, path)
		assertBuildIdentity(t, path, body, domain.ServiceBuildSHA, domain.ServiceBuildTime, "32")
	}
}

// TestBuildIdentityEmptySeamIsUnknown — seam nasadený, ale bez hodnoty: pole
// nesie "unknown", nikdy prázdny reťazec (konzument nesmie vidieť „verzia
// schémy = []").
func TestBuildIdentityEmptySeamIsUnknown(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"}, WithSchemaVersion(stubSchemaVersion("")))
	body := healthBody(t, srv, "/healthz")
	if body["schema_version"] != domain.UnknownBuildValue {
		t.Errorf("schema_version = %v, chceme %q pri prázdnom seame", body["schema_version"], domain.UnknownBuildValue)
	}
}

// TestBuildIdentityContentType — telá ostávajú application/json (nové polia
// nesmú zmeniť hlavičku; parity s infra_test.go default cestou).
func TestBuildIdentityContentType(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"})
	for _, path := range []string{"/healthz", "/version"} {
		rec := do(t, srv, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d, chceme 200", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q, chceme application/json", path, ct)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
