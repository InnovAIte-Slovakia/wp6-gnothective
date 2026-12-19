// gui_apiaccess.go — GET /api-access (variant 1).
//
// Problém: používateľ s GUI loginom nemal ŽIADNU cestu k tokenu — v UI nebol
// odkaz, obrazovka ani návod; prvé volanie API skončilo na 401 bez vysvetlenia.
// Riešenie (variant 1, schválené rozhodnutie): UI token NEVYDÁVA a NEZOBRAZUJE.
// Zobrazí krok-za-krokom návod „z nuly na funkčný curl" + odkazy na Keycloak
// (client_credentials pre stroje, existujúci login pre ľudí) + copy-to-clipboard
// hotového curl príkazu s `Authorization: Bearer` placeholderom. Gnothective
// NEMÁ vlastné API kľúče (§2.7.4:556) — machine identity patrí Keycloaku.
//
// Viditeľnosť: viewer+ (každá prihlásená rola). Keď auth nie je namontovaný
// (issuer prázdny), sekcia AJ jej navigačný odkaz sú skryté (viewRenderer
// apiAccessIssuer == "" ⇒ guiGuard nastaví APIAccess=false a handler vráti 404;
// v produkcii sa GUI bez issuera vôbec neregistruje — guiServerOptions).
//
// Obsah je environment-correct: token endpoint sa skladá zo SERVEROVÉHO issuera
// (žiadne hardcoded URL v šablóne), audience z OIDC konfigurácie a API base URL
// z requestu (X-Forwarded-Proto + Host, rovnaký D5 seam ako login redirect).
package api

import (
	"net/http"
	"strings"
)

const (
	// guiAPIAccessView — kľúč per-view template cache (api_access.html).
	guiAPIAccessView = "apiaccess"
	// guiAPIAccessClientID — §2.1: confidential service-account client
	// pre machine identity; UI ho len odporúča, nevydáva žiadny token.
	guiAPIAccessClientID = "gnothective-ci"
	// guiAPIAccessTokenPath — Keycloak realm token endpoint (relatívne k issueru).
	guiAPIAccessTokenPath = "/protocol/openid-connect/token"
	// guiAPIAccessDefaultAudience — fallback keď cfg.OIDCAudience chýba
	// (API audience podľa; api balík neimportuje config, preto lokálna
	// konštanta — zdroj pravdy zostáva GNOT_OIDC_AUDIENCE / config).
	guiAPIAccessDefaultAudience = "gnothective-api"
)

// guiAPIAccessData — payload GET /api-access. Všetky polia sú server-side
// odvodené (issuer + audience + request origin); šablóna ich len vykreslí
// (D4: žiadna business logika v šablóne). TokenCurl/APICurl = presný text
// copy-to-clipboard tlačidiel (data-copy; app.js delegácia, žiadny inline JS).
type guiAPIAccessData struct {
	TokenURL  string // {issuer}/protocol/openid-connect/token
	ClientID  string // gnothective-ci (hint pre realm admina)
	Audience  string // gnothective-api (aud kontrola)
	TokenCurl string // client_credentials → $TOKEN (jednoriadkový shell príkaz)
	APICurl   string // curl -H "Authorization: Bearer $TOKEN" …
}

// WithAPIAccessInfo — nasadí issuer/audience pre sekciu API access.
// Musí ísť PO WithWebGUI (renderer musí existovať); guiServerOptions ich skladá
// v tomto poradí. Prázdny issuer ⇒ sekcia aj nav odkaz ostávajú skryté
// (úprimná absencia, mirror auth/gui seam-kultúry).
func WithAPIAccessInfo(issuer, audience string) ServerOption {
	return func(s *Server) {
		if s.guiViewRenderer == nil {
			return
		}
		s.guiViewRenderer.apiAccessIssuer = strings.TrimSuffix(strings.TrimSpace(issuer), "/")
		s.guiViewRenderer.apiAccessAudience = strings.TrimSpace(audience)
	}
}

// handleGUIAPIAccess — GET /api-access (session-auth viewer+). Reťaz je rovnaká
// ako pri ostatných GET views: session middleware (routesGUI) → guiGuard
// (unauth ⇒ 302 /login, below ⇒ 403 required_role) → render. Issuer prázdny ⇒
// 404 (sekcia nemá čo ukázať; auth nie je namontovaný).
func (s *Server) handleGUIAPIAccess(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole[guiAPIAccessView])
	if !ok {
		return
	}
	issuer := strings.TrimSuffix(strings.TrimSpace(vr.apiAccessIssuer), "/")
	if issuer == "" {
		// auth not mounted: section AND its nav link stay hidden.
		http.NotFound(w, r)
		return
	}
	audience := vr.apiAccessAudience
	if audience == "" {
		audience = guiAPIAccessDefaultAudience
	}
	tokenURL := issuer + guiAPIAccessTokenPath
	apiBase := s.guiAPIAccessBaseURL(r)
	data.Payload = guiAPIAccessData{
		TokenURL: tokenURL,
		ClientID: guiAPIAccessClientID,
		Audience: audience,
		// Jednoriadkové shell príkazy: $GNOT_CLIENT_SECRET drží realm admin mimo
		// repozitára, $TOKEN je výstup token requestu (nikdy sa neloguje).
		TokenCurl: `TOKEN=$(curl -s -X POST "` + tokenURL + `" -H "Content-Type: application/x-www-form-urlencoded" -d "grant_type=client_credentials&client_id=` + guiAPIAccessClientID + `&client_secret=$GNOT_CLIENT_SECRET" | jq -r .access_token)`,
		// #357: chránený read endpoint (readapi.go parsuje ?limit= 1..200) — na
		// /api/v1/meta by curl prešiel aj s neplatným tokenom, čo auth nedokazuje.
		APICurl: `curl -s -H "Authorization: Bearer $TOKEN" "` + apiBase + `/api/v1/problems?limit=1"`,
	}
	vr.render(w, guiAPIAccessView, data)
}

// guiAPIAccessBaseURL — API base URL z requestu (X-Forwarded-Proto + Host), ten
// istý D5 seam ako login redirectURI (gui_login.go). Login flow je v produkcii
// vždy namontovaný spolu s GUI; fallback https drží bezpečný default v testoch.
func (s *Server) guiAPIAccessBaseURL(r *http.Request) string {
	scheme := "https"
	if s.guiLoginFlow != nil {
		scheme = s.guiLoginFlow.scheme(r)
	}
	return scheme + "://" + r.Host
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
