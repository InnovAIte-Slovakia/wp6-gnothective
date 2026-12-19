// Kontraktové testy GET /docs (requirement, S5).
//
// Meria sa viac ako „handler vrátil 200": Swagger UI je dodávateľský kus a
// zároveň vrstva 0 bez authu, preto testy držia tri veci naraz:
//  1. shell je HTML a zavádza VENDOVANÝ bundle (nie CDN),
//  2. v obslúženom shelle nie je jediná externá adresa (interné prostredie),
//  3. čo je v binárke, to dostane konzument (objem obslúženého assetu ==
//     objem vendovaného súboru) a rozpočet binárky neprekročí strop
//     (S5 bol oprávnene namietaný ako „príliš ťažké na MR review").
//
// pitfall note: /docs je Mount, nie route — testuje sa aj default cesta
// (GET /docs bez parametrov a bez akýchkoľvek seamov), teda presne tá
// montáž, čo bootuje CI brána.
package api

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// docsEmbeddedBudgetBytes — strop vendovaných assetov (2,5 MB). Očakávaná
// hodnota je ~1,75 MB; strop je nad ňou. Keby ho niekedy prekročil upgrade
// balíka, je to eskalácia na človeka (S5, pravidlo 3), nie tiché zahodenie
// assetu — na to slúži tento test, nie dobrý pocit z review.
const docsEmbeddedBudgetBytes = 2_500_000

// TestDocsServesSwaggerUIIndex — default cesta: GET /docs (žiadny parameter,
// žiadny seam) vráti HTML shell, ktorý zavádza vendovaný bundle a míňa
// /openapi.json tej istej binárky.
func TestDocsServesSwaggerUIIndex(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	rec := do(t, s, http.MethodGet, "/docs")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /docs = %d, chceme 200 (telo: %.120s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, chceme text/html", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "swagger-ui-bundle.js") {
		t.Error("shell nezavádza swagger-ui-bundle.js — UI by sa nenakreslilo")
	}
	if !strings.Contains(body, "/openapi.json") {
		t.Error("shell neotvára /openapi.json — UI by nemalo čo vykresliť")
	}
	// Trailing slash je tá istá udalosť (FileServer presmerúva /index.html
	// na /, preto sa overuje len že obe cesty slúžia shell, nie presmerovanie).
	if rr := do(t, s, http.MethodGet, "/docs/"); rr.Code != http.StatusOK {
		t.Errorf("GET /docs/ = %d, chceme 200", rr.Code)
	}
}

// TestDocsIndexHasNoExternalReferences — S5 znie „bez CDN": v obslúženom
// shelle nesmie byť jediná absolútna URL. Kontroluje sa HTML shell, nie
// súbory tretej strany (tie majú vlastné texty, napr. w3.org namespace v CSS).
func TestDocsIndexHasNoExternalReferences(t *testing.T) {
	rec := do(t, NewServer(domain.Config{Version: "test"}), http.MethodGet, "/docs")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /docs = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, scheme := range []string{"http://", "https://"} {
		if i := strings.Index(body, scheme); i >= 0 {
			t.Errorf("shell obsahuje %s na indexe %d: %.80s", scheme, i, body[i:])
		}
	}
	for _, cdn := range []string{"unpkg", "cdnjs", "jsdelivr"} {
		if strings.Contains(body, cdn) {
			t.Errorf("shell odkazuje na verejné CDN (%s) — S5 vyžaduje vendované assety", cdn)
		}
	}
}

// docsLocalRefRe vyberie odkazy shellu na vlastné assety (href/src s
// „/docs/…"). Absolutne pod Mount, nie „./…": stránka sa servíruje aj na
// presnej ceste /docs a z tej by „./asset" rezolvovalo na /asset — mimo
// Mount, teda na 404 (a v prehliadači by to bola prázdna stránka).
var docsLocalRefRe = regexp.MustCompile(`(?:href|src)="(/docs/[^"]+)"`)

// TestDocsIndexLinksResolveToVendoredAssets — žiadne mŕtve odkazy: každý
// odkaz shellu musí (a) viesť pod /docs a (b) existovať vo vendovanej
// množine. Chytá presne ten defect, čo vznikne pri upgrad balíka, keď shell
// začne odkazovať na asset, ktorý sme zabudli zvendorovať.
func TestDocsIndexLinksResolveToVendoredAssets(t *testing.T) {
	body := do(t, NewServer(domain.Config{Version: "test"}), http.MethodGet, "/docs").Body.String()

	if strings.Contains(body, `"./`) || strings.Contains(body, `="./`) {
		t.Error(`shell používa relatívny odkaz "./…" — na ceste /docs by rezolvoval mimo Mount`)
	}
	refs := docsLocalRefRe.FindAllStringSubmatch(body, -1)
	if len(refs) < 4 {
		t.Fatalf("shell má len %d odkazov na /docs/*, čakali sme aspoň 4 (css, 2 favicons, bundle)", len(refs))
	}
	for _, m := range refs {
		name := strings.TrimPrefix(m[1], docsMountPath+"/")
		if _, err := fs.Stat(docsuiRoot, name); err != nil {
			t.Errorf("shell odkazuje na %q, ktorý nie je vo vendovanej množine: %v", name, err)
		}
	}
}

// TestDocsServesVendoredAssets — assety majú správny Content-Type a obslúžený
// objem sa rovná vendovanému súboru (teda ideme z embedu, nie z templateu).
func TestDocsServesVendoredAssets(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	cases := []struct {
		path  string
		ctype string
	}{
		{"/docs/swagger-ui-bundle.js", "application/javascript; charset=utf-8"},
		{"/docs/swagger-ui.css", "text/css; charset=utf-8"},
		{"/docs/favicon-32x32.png", "image/png"},
		{"/docs/favicon-16x16.png", "image/png"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			rec := do(t, s, http.MethodGet, c.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, chceme 200", c.path, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != c.ctype {
				t.Errorf("Content-Type = %q, chceme %q", ct, c.ctype)
			}
			st, err := fs.Stat(docsuiRoot, strings.TrimPrefix(c.path, docsMountPath+"/"))
			if err != nil {
				t.Fatalf("asset nie je v binárke: %v", err)
			}
			if rec.Body.Len() != int(st.Size()) {
				t.Errorf("obslúžených %d B != vendovaných %d B", rec.Body.Len(), st.Size())
			}
		})
	}
}

// TestDocsUnknownAssetIs404 — poctivá neprítomnosť: Mount nesmie vymýšľať
// náhradu, najmä nie HTML odpoveď pre .js požiadavku (browser by ju prijal
// a padol až na parsovaní — ťažko chytiteľný defect).
func TestDocsUnknownAssetIs404(t *testing.T) {
	rec := do(t, NewServer(domain.Config{Version: "test"}), http.MethodGet, "/docs/neexistujuci.js")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET neexistujúci asset = %d, chceme 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "application/javascript") {
		t.Errorf("404 má Content-Type %q — chyba sa tvári ako JavaScript", ct)
	}
}

// TestDocsIsGuestLayer — vrstva 0: shell aj asset vracajú 200 bez tokena,
// lebo assety nie sú údaj. RBAC prináša requirement a medzitým sa nesmie tváriť
// chránené to, čo chránené nie je.
func TestDocsIsGuestLayer(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	for _, path := range []string{"/docs", "/docs/swagger-ui.css"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer not-a-real-token")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s s tokenom = %d, chceme 200 (guest vrstva)", path, rec.Code)
		}
	}
}

// TestDocsDoesNotShadowOpenapi — Mount pod /docs nesmie ukradnúť ani jednu
// cestu mimo neho: /openapi.json ostáva route vrstvy 0 (susedská sanitka).
func TestDocsDoesNotShadowOpenapi(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	rec := do(t, s, http.MethodGet, "/openapi.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d, chceme 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"openapi": "3.1.0"`) {
		t.Error("/openapi.json po Mount-i neslúži OpenAPI 3.1 dokument")
	}
	if rr := do(t, s, http.MethodGet, "/docs/openapi.json"); rr.Code != http.StatusNotFound {
		t.Errorf("GET /docs/openapi.json = %d, chceme 404 (dokument patrí pod koreň)", rr.Code)
	}
}

// TestDocsEmbeddedSizeBudget — S5 rozpočet: koľko bajtov pribudlo do
// binárky. Hodnota sa loguje (dôkaz pre review), strop je tvrdý.
func TestDocsEmbeddedSizeBudget(t *testing.T) {
	total, files, licenseTexts := 0, 0, 0
	err := fs.WalkDir(docsuiRoot, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += int(info.Size())
		files++
		if strings.HasSuffix(p, ".LICENSE.txt") {
			licenseTexts++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk po assetoch: %v", err)
	}
	t.Logf("vendované Swagger UI assety: %d súborov, %d B (strop %d B)",
		files, total, docsEmbeddedBudgetBytes)
	if total >= docsEmbeddedBudgetBytes {
		t.Errorf("assety majú %d B, strop je %d B — treba eskalovať, nie zahodiť asset",
			total, docsEmbeddedBudgetBytes)
	}
	if files < 6 {
		t.Errorf("v binárke je len %d assetov, čakali sme aspoň 6 (bundle, css, 2 favicons, LICENSE, NOTICE)", files)
	}
	// Apache-2.0 hygiene: balík dodáva 4 licenčné texty vnorených závislostí
	// (bundle, es-bundle, es-bundle-core, standalone-preset) — počet v binárke
	// musí sedieť s tarballom, inak redistribúcia neunesie požadované texty.
	if licenseTexts != 4 {
		t.Errorf("v binárke je %d *.LICENSE.txt, tarball swagger-ui-dist@5.32.15 dodáva 4 — licenčná hygiena porušená", licenseTexts)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
