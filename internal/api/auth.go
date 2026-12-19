// RBAC middleware pre OIDC (requirement §2.7.4
// F-604).
//
// Čo to rieši: každý request chránenej route si overí Bearer JWT (RS256 z JWKS,
// iss/aud/exp/nbf — jwt.go) a preloží ho na 4-vrstvovú rolu; stačí úroveň
// vyžiadanú routou (RequireLevel). Middleware je chi-kompatibilný a montuje sa
// per-route v routes(), nie globálne: layer-0 route ho nedostanú vôbec.
//
// Kľúčová kultúra (seam, parita s idem/stream): authenticator je na Serveri
// voliteľný (WithAuthenticator). nil = nemontované ⇒ chránené route sa
// registrujú BEZ middleware (open správanie pred requirement). Preto unit testy bez
// WithAuthenticator prechádzajú nezmenené a 401/403 overujú až testy s
// nasadeným authenticatorom (frozen-spec: nesadiť = open).
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

const (
	// authorizationHeader — hlavička s Bearer tokenom (RFC 6750).
	authorizationHeader = "Authorization"
	// bearerPrefix — kanonická predpona schémy v authorizationHeader.
	bearerPrefix = "Bearer "
	// wwwAuthenticateHeader — výzva späť klientovi pri 401 (RFC 6750).
	wwwAuthenticateHeader = "WWW-Authenticate"
)

// identityKey — kontextový kľúč pre overenú identitu (S2 middleware). Typ je
// neexportovaný zámerne: zapisuje ho authenticator middleware, číta IdentityFrom
// (stream.go S3: skutočný subject; idempotency S3). Externý konzument do
// contextu nezapisuje — api si drží ownership tohto kľúča.
type identityKey struct{}

// Authenticator — RBAC enforcement nad JWTVerifier. Single-responsibility:
// preloží HTTP request (Bearer token) na overenú identitu + úroveň a vynúti
// požadovanú rolu (401 pri chýbajúcom/neplatnom tokene, 403 pri nízkej úrovni).
// Nepozná validáciu podpisu ani mapovanie rolí — tú robí JWTVerifier (jwt.go);
// tento typ ho len používa a rieši HTTP contract (problem+json + výzva).
type Authenticator struct {
	verifier *JWTVerifier
	// realm — realm vo WWW-Authenticate výzve = cfg.OIDCAudience (gnothective-api,
	// ADR D2). Norma (489) manduje len prítomnosť hlavičky, konkrétne
	// RFC 6750 parametre sú contractually open (research U5) → fixované tu.
	realm string
}

// NewAuthenticator — constructor nad hotovým verifierom (S4 wiring ho postaví z
// cfg.OIDCIssuer/Audience/JWKSCacheTTL). realm = cfg.OIDCAudience.
func NewAuthenticator(v *JWTVerifier, realm string) *Authenticator {
	return &Authenticator{verifier: v, realm: realm}
}

// WithAuthenticator — nasadí RBAC seam na Server (S2). nil = nemontované:
// chránené route ostanú bez middleware (rovnaká kultúra ako WithMetricsHandler,
// WithIdempotencyStore — otvorená parita s requirement).
func WithAuthenticator(a *Authenticator) ServerOption {
	return func(s *Server) { s.authenticator = a }
}

// RequireLevel — chi-kompatibilný middleware: najprv overí token (401 +
// WWW-Authenticate), potom požadovanú úroveň (403 + required_role). Pri platnom
// tokene vloží overenú identitu do contextu (IdentityFrom ju číta) a pustí
// ďalej. Montuje sa per-route; bez nasadeného authenticatoru sa route registruje
// bez neho (protectRead/protectMutating v routes()).
func (a *Authenticator) RequireLevel(want RoleLevel) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := a.authenticate(r)
			if !ok {
				a.unauthorized(w, r)
				return
			}
			if id.Level < want {
				a.forbidden(w, want)
				return
			}
			ctx := context.WithValue(r.Context(), identityKey{}, *id)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// authenticate — extrahuj Bearer token z Authorization hlavičky a over ho cez
// verifier. Návrat: (*identity, true) pri platnom tokene; (nil, false) pri
// chýbajúcej hlavičke, inej schéme, prázdnom tokene alebo akejkoľvek chybe
// validácie (alg/iss/aud/exp/nbf/kid/podpis). Middleware neúspech preloží na
// 401 + WWW-Authenticate (rozhodnutie missing-vs-invalid podľa prítomnosti
// Bearer predpony).
func (a *Authenticator) authenticate(r *http.Request) (*identity, bool) {
	h := strings.TrimSpace(r.Header.Get(authorizationHeader))
	if !isBearer(h) {
		return nil, false
	}
	token := strings.TrimSpace(h[len(bearerPrefix):])
	if token == "" {
		return nil, false
	}
	id, err := a.verifier.Verify(token)
	if err != nil {
		return nil, false
	}
	return id, true
}

// isBearer — true ak hlavička začína „Bearer " (case-insensitive, RFC 6750).
// Rozlišuje „chýbajúci token" (žiadna Bearer schéma) od „neplatný token"
// (Bearer prítomný, ale verify zlyhal) — podľa toho sa líši WWW-Authenticate.
func isBearer(h string) bool {
	return len(h) > len(bearerPrefix) && strings.EqualFold(h[:len(bearerPrefix)], bearerPrefix)
}

// unauthorized — 401 + WWW-Authenticate. Tvar výzvy podľa prítomnosti Bearer
// tokenu (RFC 6750): chýbajúca schéma ⇒ len realm; Bearer prítomný ale token
// neplatný ⇒ navyše error="invalid_token". Telo = RFC 9457 problem+json.
func (a *Authenticator) unauthorized(w http.ResponseWriter, r *http.Request) {
	challenge := bearerPrefix + `realm="` + a.realm + `"`
	if isBearer(strings.TrimSpace(r.Header.Get(authorizationHeader))) {
		challenge += `, error="invalid_token"`
	}
	w.Header().Set(wwwAuthenticateHeader, challenge)
	writeAuthProblem(w, http.StatusUnauthorized, "unauthorized",
		"request requires a valid bearer access token", "", challenge)
}

// forbidden — 403 + required_role pre volajúceho s nedostatočnou úrovňou.
// required_role = kanonické meno požadovanej úrovne; norma manduje verbatim
// („403 vráti required_role"; identicky), property sa
// preto volá required_role (nie required — research U5).
func (a *Authenticator) forbidden(w http.ResponseWriter, want RoleLevel) {
	writeAuthProblem(w, http.StatusForbidden, "forbidden",
		"caller lacks the required role", want.String(), "")
}

// IdentityFrom — overená identita z contextu požiadavky; neprítomná ⇒ nulová
// identita (guest úroveň, prázdny subject). Exportované pre stream.go (S3:
// skutočný subject z auth kontextu, nie anonymousSubject) a pre budúcich
// konzumentov v balíku.
func IdentityFrom(ctx context.Context) identity {
	if id, ok := ctx.Value(identityKey{}).(identity); ok {
		return id
	}
	return identity{}
}

// writeAuthProblem — 401/403/429 chyba: RFC 9457 application/problem+json s
// voliteľným required_role (403) a voliteľnou WWW-Authenticate hlavičkou (401).
// writeProblem (server.go) nestačí: nepozná required_role ani WWW-Authenticate,
// preto špecializovaný helper pre auth/rate-limit cestu (nie pre bežné chyby).
func writeAuthProblem(w http.ResponseWriter, status int, title, detail, requiredRole, wwwAuth string) {
	w.Header().Set("Content-Type", "application/problem+json")
	if wwwAuth != "" {
		w.Header().Set(wwwAuthenticateHeader, wwwAuth)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problemDoc{
		Type:         "about:blank",
		Title:        title,
		Status:       status,
		Detail:       detail,
		RequiredRole: requiredRole,
	})
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
