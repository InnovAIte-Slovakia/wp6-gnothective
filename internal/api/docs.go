// GET /docs — Swagger UI vestavaný priamo do binárky (requirement
// S5; "OpenAPI 3.1 z binary, Swagger UI na /docs, embedded, bez
// CDN — interné prostredie").
//
// Prečo vendované a nie CDN: gnothective beží v internom prostredí bez
// prístupu na verejné CDN a bez node buildu (kultúra jednej
// statickej binárky). Odkaz na externé úložisko by bol zároveň dodávateľský
// reťazec, ktorý nik nekontroluje — preto je asset priamo v repo a v binárke.
//
// Dodávateľský záznam (U2; o pinovaní hovorí decision record)
//
//	Zdroj:    npm registry, swagger-ui-dist@5.32.15 (2026-09-04)
//	Tarball:  https://registry.npmjs.org/swagger-ui-dist/-/swagger-ui-dist-5.32.15.tgz
//	sha512:   sha512-TSFER+rFQlf1nzk6WvKkMaHTxAPQ3eAAxigFThnxQedSREanfZgSbJFayZVs/ULnSbNdrJOb99vLD6xpb3R3eg==
//	        (integrity z registra, overená PREPOČÍTANÍM zo stiahnutého
//	         tarballu PRED rozbalením — zhoda je podmienka extrakcie)
//	shasum:   0bbaa62695104dbf2db06ad9bbbaaa127d830614 (sha1, druhá hodnota)
//	Licencia: Apache-2.0, LICENSE + NOTICE „swagger-ui Copyright 2020-2021
//	        SmartBear Software Inc.“ — obe vendované spolu s assetmi
//
// Vendovaná množina je prísne minimum (1 762 810 B, spolu s našim shellom 1 765 477 B); balík ako celok má
// 11,7 MB a navyše sourcemapy a alternatívne bundly:
//
//	swagger-ui-bundle.js                        1 552 209 B  (UMD, self-contained)
//	swagger-ui.css                                185 784 B
//	favicon-32x32.png                                 628 B
//	favicon-16x16.png                                 665 B
//	LICENSE                                        11 358 B
//	NOTICE                                             55 B
//	swagger-ui-bundle.js.LICENSE.txt                4 442 B
//	swagger-ui-es-bundle.js.LICENSE.txt             4 442 B
//	swagger-ui-standalone-preset.js.LICENSE.txt     1 732 B
//	swagger-ui-es-bundle-core.js.LICENSE.txt        1 495 B
//
// Štyri *.js.LICENSE.txt sú licenčné texty vnorených závislostí balíka — Apache-2.0
// vyžaduje, aby redistribúcia uniesla ich texty, preto sú vendované aj napriek
// tomu, že alternatívne bundly (es-bundle, standalone-preset) sme neodoberali.
//
// index.html (2 667 B) JE naša verzia, nie vendovaný súbor: originál volá
// index.css + swagger-ui-standalone-preset.js + initializer s verejným
// petstore dokumentom — to všetko sme zámerne nevzali.
//
// Pozn. k ceste v tarballe: 5.x už NEOBSAHUJE priečinok package/dist/ — assety
// ležia priamo v koreni balíka (package/swagger-ui-bundle.js). Extrahovali
// sme z týchto skutočných ciest; obsah súborov je ten, čo specifikácia
// zamýšľala (bundle.js, nie swagger-ui.js — ten nie je použiteľný v prehliadači).
//
// Montáž: /docs je MOUNT (nie route) — pod ním leží statický FS z desiatich
// vendovaných assetov plus náš shell. Vrstva 0 (guest): ani Swagger UI, ani
// jeho assety nevyžadujú token,
// RBAC vynucovanie prináša requirement.
package api

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
)

// docsMountPath — kanonická cesta Swagger UI; zhoduje sa s _links.docs
// (meta.go) aj s cestou deklarovanou v openapi.json (getDocs).
const docsMountPath = "/docs"

// docsuiFS — vendované assety v binárke. Smerová klauzula zahŕňa celý
// priečinok vrátane LICENSE/NOTICE (Apache-2.0 vyžaduje, aby licencia išla
// s redistributed kusom — teda aj v binárke, nie len v repo).
//
//go:embed docsui
var docsuiFS embed.FS

// docsuiRoot je FS koreň assetov (bez "docsui/" prefixa, inak by prvá
// zložka cesty unikalá z /docs). Zlyhanie fs.Sub znamená, že embed
// nezahŕnul priečinok — to je chyba montáže, nie prevádzkový stav, preto
// panic pri štarte (fail-fast kultúra requirement, žiadna tichá illúzia UI).
var docsuiRoot = mustDocsuiRoot()

func mustDocsuiRoot() fs.FS {
	sub, err := fs.Sub(docsuiFS, "docsui")
	if err != nil {
		panic("api: Swagger UI assety nie sú v binárke: " + err.Error())
	}
	return sub
}

// docsContentTypes — explicitné Content-Tpy pre vendovanú množinu. Go
// default pre .js je text/javascript (WHATWG), náš kontrakt a test drží
// application/javascript; serveContent (net/http/fs.go) prednastavenú
// hodnotu NEPREPÍŠE, preto stačí nastaviť pred FileServer volaním.
var docsContentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "application/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".png":  "image/png",
	".json": "application/json; charset=utf-8",
}

// docsAssetHandler — kompletný obslužný reťazec pre /docs nasadený jedným
// Mount-om: StripPrefix (FileServer vidí relatívne cesty), cache hlavičky,
// explicitné Content-Tpy, http.FileServer nad embed FS.
//
// 404 neexistujúceho assetu OBSLUHUJE FileServer (text/plain), nie
// writeProblem: statický súbor nie je REST operácia a problem+json by
// tu klamal konzumenta o type zdroja.
func docsAssetHandler() http.Handler {
	fileServer := http.FileServer(http.FS(docsuiRoot))
	return http.StripPrefix(docsMountPath, docsContentType(docsCacheControl(fileServer)))
}

// docsContentType nastaví Content-Type podľa prípony PRED odovzdaním
// FileServeru (práve kvôli .js, inak by Go vydal text/javascript).
// Neznáma prípona sa necháva na FileServer — ten má vlastný sniffing.
func docsContentType(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct, ok := docsContentTypes[path.Ext(r.URL.Path)]; ok {
			w.Header().Set("Content-Type", ct)
		}
		next.ServeHTTP(w, r)
	})
}

// docsCacheControl — assety sú content-addressed cez verziu balíka (menia sa
// iba commitom a tým aj binárka), preto max-age 1 h; shell (index.html) sa
// nedrží v cache, lebo jeho obsah sa mení bez zmeny assetov.
func docsCacheControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if docsIsIndexPath(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}
		next.ServeHTTP(w, r)
	})
}

// docsIsIndexPath — "/" (práve StripPrefix-om oříznuté /docs) a "/index.html"
// sú tá istá udalosť: shell, ktorý si Swagger UI vyžiada ako prvý.
func docsIsIndexPath(p string) bool {
	return p == "/" || p == "" || p == "/index.html"
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
