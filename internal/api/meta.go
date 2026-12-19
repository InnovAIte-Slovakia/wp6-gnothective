// GET /api/v1/meta — self-description služby (requirement
// F-601).
//
// Účel: strojovo čitateľný katalóg pre LLM agenta — konzument, ktorý o
// gnothective nič nevie, si tu zistí názov a verziu služby, ktoré schopnosti
// už kontrakt drží, aké role existujú a kde nájde zvyšok kontraktu (OpenAPI
// dokument, Swagger UI). Bez ľudskej dokumentácie, bez pýtania sa.
//
// Vrstva 0 (guest, §2.7.1): registruje sa BEZ PODMIENKY, na žiadnom
// seame nezávisí — na rozdiel od flows/metrics tu nie je čo nenasadíť.
//
// `_links` musia zodpovedať SKUTOČNE namontovaným cestám (self je táto
// cesta, openapi je /openapi.json). Položka docs ukazuje na kanonickú /docs
// cestu tohto kontraktu: Swagger UI je súčasťou tej istej úlohy (requirement
// vendored assety) a je namontované (docs.go), preto je v openapi.json
// deklarované ako implemented — kanonické umiestnenie je fixné a konzument
// si naň môže zvykať.
//
// Hierarchia rolí (§2.7.1): guest ⊂ viewer ⊂ editor ⊂ admin —
// vyššia rola deduje nižšiu. Gnothective roly IBA konzumuje (pridáva
// výhradne Keycloak realm ashlin), preto v API neexistuje cesta, ako si
// vyrobiť vyššiu rolu (žiadny privilege-escalation povrch).
package api

import (
	"net/http"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// metaCapabilities — schopnosti API platformy, ktoré TENTO kontrakt drží.
// Prípona _planned nie je ospravedlnenie, ale popisek: ability, ktorú má
// priniesť nasledujúca úloha tej istej kostry (requirement..requirement), aby agent
// neliechal, že ju už môže používať.
var metaCapabilities = []string{
	"rest",
	"openapi",
	"rfc9457_errors",
	"cursor_pagination_hmac",
	"sort",
	"idempotency_key",
	"sse_planned",
	"rbac_planned",
}

// metaRoles — roly vo vrstvenom poradí od najnižšej (guest ⊂ viewer ⊂
// editor ⊂ admin). Poradie je súčasťou kontraktu: konzument číta hierarchiu
// z neho, nie z vedľajšej dokumentácie.
var metaRoles = []string{"guest", "viewer", "editor", "admin"}

// metaLinks — navigačné odkazy katalógu; musia sedieť na skutočné montáže
// (server.go routes()).
type metaLinks struct {
	Self    string `json:"self"`
	OpenAPI string `json:"openapi"`
	Docs    string `json:"docs"`
}

// metaResponse — telo self-description. Dáta, nie logika
// handler nič nerozhoduje, len vystaví stav služby.
type metaResponse struct {
	Service      string    `json:"service"`
	Version      string    `json:"version"`
	Capabilities []string  `json:"capabilities"`
	Roles        []string  `json:"roles"`
	Links        metaLinks `json:"_links"`
}

// handleMeta — GET /api/v1/meta. Verzia sa číta z domain.ServiceVersion pri
// KAŽDOM požiadavky (nie pri montáži): release build prepisuje hodnotu
// -ldflags a reštart by mal byť jediný spôsob, ako by sa mohla meniť —
// tu ju preto nedržíme v uzatvorenej premenné.
func (s *Server) handleMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, metaResponse{
		Service:      domain.ServiceName,
		Version:      domain.ServiceVersion,
		Capabilities: metaCapabilities,
		Roles:        metaRoles,
		Links: metaLinks{
			Self:    "/api/v1/meta",
			OpenAPI: "/openapi.json",
			Docs:    "/docs",
		},
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
