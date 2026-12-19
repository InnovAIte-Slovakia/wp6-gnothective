// JWT validácia + roľová rezolúcia pre OIDC (requirement
// §2.7.4).
//
// Tento balík robí dve veci: (1) lokálna validácia access tokenu (RS256 podpis
// z JWKS, iss/aud/exp/nbf) a (2) preklad Keycloak rolí na 4-vrstvovú RBAC
// úroveň. Nepozná HTTP (middleware to nasadí v S2) ani fetch kľúčov (JWTVerifier
// dostáva hotový JWKSClient).
//
// Bezpečnostné gardy sú ŠTRUKTÚRALNE (frozen-spec MUST NOT)
//   - alg confusion: jwt.ParseWithClaims + WithValidMethods([]string{"RS256"})
//     ⇒ none/HS256/akýkoľvek iný alg je zamietnutý ešte pred keyfunc (nie je v
//     povolenom zozname). HS256-forgery (útočník podpíše HMAC tajomstvom =
//     verejný kľúč) padne dvojnásobne: RS256 nie je povolený A keyfunc vracia
//     *rsa.PublicKey, nie []byte.
//   - iss: WithIssuer ⇒ exact-match.
//   - aud: WithAudience ⇒ aud musí obsahovať cfg.OIDCAudience.
//   - exp: WithExpirationRequired ⇒ exp povinné; nbf overuje validator vždy.
package api

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// --- roly a úrovne (balíčkové typy; §2.7.1 L373-427 matica) ---

// RoleLevel — 4-vrstvová RBAC hierarchia. Čím vyššie číslo, tým viac práv:
// admin ⊃ editor ⊃ viewer ⊃ guest. Guest (0) = vrstva bez tokenu / bez role.
type RoleLevel int

const (
	LevelGuest  RoleLevel = iota // vrstva 0: žiadna gnothective rola (alebo explicitný guest)
	LevelViewer                  // vrstva 1: čítanie (GET layer-1)
	LevelEditor                  // vrstva 2: mutácie (POST/PUT/DELETE)
	LevelAdmin                   // vrstva 3: admin endpointy
)

// String — kanonické meno úrovne (do problem+json required_role a do logov).
func (l RoleLevel) String() string {
	switch l {
	case LevelAdmin:
		return "admin"
	case LevelEditor:
		return "editor"
	case LevelViewer:
		return "viewer"
	default:
		return "guest"
	}
}

// Role — kanonické meno roly = suffix za prefixom "gnothective:".
type Role string

const (
	RoleAdmin  Role = "admin"
	RoleEditor Role = "editor"
	RoleViewer Role = "viewer"
	RoleGuest  Role = "guest"
)

// rolePrefix — prefix realm rolí v Keycloaku („realm_access.roles
// s prefixom gnothective:").
const rolePrefix = "gnothective:"

// resourceAPI — audience v resource_access, z ktorej berieme roly pre service
// accounty (client_credentials).
const resourceAPI = "gnothective-api"

// roleLevelOf — jedna rola → úroveň. Neznáma rola ⇒ -1 (mimo hierarchie,
// ignoruje sa). Guest je explicitná rola = úroveň 0 (nie „žiadna rola").
func roleLevelOf(r Role) RoleLevel {
	switch r {
	case RoleAdmin:
		return LevelAdmin
	case RoleEditor:
		return LevelEditor
	case RoleViewer:
		return LevelViewer
	case RoleGuest:
		return LevelGuest
	default:
		return RoleLevel(-1)
	}
}

// identity — overená identita volajúceho po validácii tokenu. Konzument
// (S2 middleware) z nej číta Level na RBAC enforcement a Subject/Email na audit
// (— každá mutácia zapisuje subject+email+rola).
type identity struct {
	Subject string
	Email   string
	Level   RoleLevel
	Nonce   string            // OIDC nonce z id tokenu (gui session middleware, S2)
	roles   map[Role]struct{} // rozpoznané gnothective roly (audit/debug)
}

// tokenClaims — claims z access tokenu ashlin realmu. RegisteredClaims nesie
// iss/aud/exp/nbf/sub/iat; realm_access + resource_access sú Keycloak-špecifické.
type tokenClaims struct {
	jwt.RegisteredClaims
	RealmAccess struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
	ResourceAccess map[string]struct {
		Roles []string `json:"roles"`
	} `json:"resource_access"`
	Email string `json:"email"`
	// Nonce — OIDC nonce z id tokenu (RFC 8693 / OIDC §3.1.3.7). Overený proti
	// nonce odoslanej v authorize requeste (gui_login.go callback), čím sa
	// viaže odpoveď realmu na konkrétny login pokus (replay ochraná PKCE flow).
	Nonce string `json:"nonce"`
}

// JWTVerifier — RS256 JWT validátor + roľová rezolúcia nad JWKS klientom.
//
// Single-responsibility: tento typ robí validáciu + roly, fetch kľúčov patrí
// JWKSClient (jwt.go ho len používa cez keyfunc). issuer/audience dostane z
// config (S4 wiring), clock je injectnuteľný (testy, WithTimeFunc).
type JWTVerifier struct {
	jwks     *JWKSClient
	issuer   string
	audience string
	clock    func() time.Time
}

// NewJWTVerifier — verifier nad JWKS klientom. clock == nil ⇒ time.Now.
func NewJWTVerifier(jwks *JWKSClient, issuer, audience string, clock func() time.Time) *JWTVerifier {
	if clock == nil {
		clock = time.Now
	}
	return &JWTVerifier{
		jwks:     jwks,
		issuer:   issuer,
		audience: audience,
		clock:    clock,
	}
}

// Verify — validuj Bearer JWT a rezolvuj identitu.
//
// Návrat: (*identity, nil) pri platnom tokene; (nil, error) pri akejkoľvek
// chybe (malformed, alg, iss, aud, exp, nbf, neznámy kid, podpis). Middleware
// (S2) preloží chybu na 401 + WWW-Authenticate.
func (v *JWTVerifier) Verify(tokenString string) (*identity, error) {
	claims := &tokenClaims{}
	token, err := jwt.ParseWithClaims(tokenString, claims, v.keyFunc,
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(v.clock),
	)
	if err != nil {
		return nil, err
	}
	if !token.Valid {
		// ParseWithClaims už vrátil chybu pri nevalidnom tokene; táto vetva je
		// defensívna (token.Valid == false bez err by bol rozpor).
		return nil, fmt.Errorf("token neplatný")
	}
	return &identity{
		Subject: claims.Subject,
		Email:   claims.Email,
		Level:   resolveLevel(claims),
		Nonce:   claims.Nonce,
		roles:   collectRoles(claims),
	}, nil
}

// keyFunc — vráti RSA verejný kľúč z JWKS podľa kid z hlavičky tokenu. Neznámy
// kid / žiadny kid ⇒ chyba ⇒ token sa zamietne (middleware ⇒ 401). Vracia
// *rsa.PublicKey: aj keby token deklaroval HS256, golang-jwt by vyžadoval []byte
// kľúč a zlyhal na type — navyše RS256 je jediný povolený alg (WithValidMethods).
func (v *JWTVerifier) keyFunc(t *jwt.Token) (any, error) {
	kid, _ := t.Header["kid"].(string)
	key, ok := v.jwks.Key(kid)
	if !ok {
		return nil, fmt.Errorf("neznámy kid %q v JWKS", kid)
	}
	return key, nil
}

// resolveLevel — najvyššia gnothective úroveň z claimov. Zdroje rolí
// realm_access.roles (prefix "gnothective:") +
// resource_access["gnothective-api"].roles (service accounty). Zero rozpoznaných
// rolí ⇒ guest (vrstva 0). Hierarchia: berieme MAX z rozpoznaných rolí.
func resolveLevel(claims *tokenClaims) RoleLevel {
	max := LevelGuest
	for _, r := range gnothectiveRoles(claims) {
		if lvl := roleLevelOf(r); lvl > max {
			max = lvl
		}
	}
	return max
}

// collectRoles — set rozpoznaných gnothective rolí (pre audit; neznáme roly sa
// zahadzujú, lebo nepatria do hierarchie).
func collectRoles(claims *tokenClaims) map[Role]struct{} {
	set := make(map[Role]struct{})
	for _, r := range gnothectiveRoles(claims) {
		set[r] = struct{}{}
	}
	return set
}

// gnothectiveRoles — zoznam rozpoznaných gnothective rolí z oboch zdrojov,
// normalizovaný (prefix "gnothective:" stripping). Roly mimo hierarchie
// (napr. iné "gnothective:xyz") sa zahadzujú — resolveLevel/collectRoles
// pracujú len s admin/editor/viewer/guest.
//
// Zdroje majú ODLIŠNÉ pravidlá normalizácie (fail-closed, #275, audit
// 2026-11-22): realm_access.roles akceptuje výhradne roly S prefixom
// "gnothective:" — neprefixovaná realm rola ("admin", "editor"…) sa zahodí,
// lebo realm zdieľajú všetky client aplikácie a hociktorá z nich si môže
// definovať rolu s kolíznym menom (privilege escalation povrch). Naopak
// resource_access["gnothective-api"].roles je náš vlastný audience pre
// service accounty — tam sa prefix strippne aj keď chýba (pin
// jwt_test.go "resource admin (bez prefixu)").
func gnothectiveRoles(claims *tokenClaims) []Role {
	out := appendRealmRoles(nil, claims.RealmAccess.Roles)
	if ra, ok := claims.ResourceAccess[resourceAPI]; ok {
		out = appendResourceRoles(out, ra.Roles)
	}
	return out
}

// appendRealmRoles — recognized roles from realm_access.roles. Fail-closed
// (#275): only roles carrying the "gnothective:" prefix are accepted; an
// unprefixed realm role is always dropped, but first reported via slog so a
// silent loss of permissions stays diagnosable.
func appendRealmRoles(out []Role, raw []string) []Role {
	for _, s := range raw {
		if !strings.HasPrefix(s, rolePrefix) {
			// #275 step 2: log level split keeps the noise down. Keycloak
			// system roles (offline_access, uma_authorization, default-roles-*)
			// arrive on EVERY request → Debug; an ambiguous name (it maps to a
			// real gnothective role, i.e. the operator just lost access) →
			// Warn. The token itself is never logged.
			if roleLevelOf(Role(s)) >= 0 {
				slog.Warn("unrecognized_realm_role", "role", s,
					"hint", "realm role requires gnothective: prefix — access denied")
				continue
			}
			slog.Debug("unrecognized_realm_role", "role", s)
			continue
		}
		name := strings.TrimPrefix(s, rolePrefix)
		if roleLevelOf(Role(name)) >= 0 {
			out = append(out, Role(name))
		}
	}
	return out
}

// appendResourceRoles — recognized roles from the service-account audience
// (resource_access["gnothective-api"].roles). This audience is our own, so the
// prefix is stripped whether present or not (pin: jwt_test.go
// "resource admin (bez prefixu)").
func appendResourceRoles(out []Role, raw []string) []Role {
	for _, s := range raw {
		name := strings.TrimPrefix(s, rolePrefix)
		if roleLevelOf(Role(name)) >= 0 {
			out = append(out, Role(name))
		}
	}
	return out
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #48 S2: tokenClaims + identity rozšírené o OIDC nonce claim; Verify ju prepíše — GUI callback nonce overenie, gui_login.go)
