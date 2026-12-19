// GUI wiring — montáž HTML GUI seamov pre binárku (requirement
// §2.7.5 + §2.7.4). Zrkadlí authServerOptions: rovnaká seam-kultúra
// (nil = nemontované ⇒ HTML route 404 parita) a rovnaká spúšť (OIDC issuer
// nakonfigurovaný, §4.3).
//
// VRSTVENIE (§4.5): tento kompozičný koreň pozná config aj api — skladá
// GUI id_token verifier (druhá JWTVerifier inštancia, audience = GUI client) nad
// ZDIEĽANÝM JWKS klientom (ten istý realm = tie isté verejné kľúče, žiadny druhý
// warm/refresh cyklus proti jednému realmu), SessionStore (in-memory, cookie
// identity) a viewRenderer (web templates), a podáva ich ako api.WithWebGUI.
// api balík týmto smerom neimportuje config; mapovanie cfg → GUIConfig je tu.
package main

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// newSharedOIDCJWKSClient — zostaví JEDEN JWKS klient pre OIDC realm a zahreje ho
// ASYNCHRÓNNE (gorutína, nie blocking Warm) + naštartuje background refresh
// (stale-keep, merge-by-kid — jwks.go). Chyba zahrievania/refreshu je WARN, nie
// fatálna: binárka musí nabehnúť aj keď realm nie je dosiahnuteľný (kube
// liveness + vrstva-0 route sú bez auth), kým sa kľúče nenačítajú
// chránené route vracajú 401 (fail-closed na volajúcom, nie tichá illúzia).
//
// Klient je ZDIEĽANÝ medzi authServerOptions (API authenticator, audience =
// OIDCAudience) a guiServerOptions (GUI id_token verifier, audience =
// GUIOIDCClient): obe overujú RS256 tokeny z TOHO ISTÉHO realmu, takže jeden
// klient + jedna cache + jeden refresh cyklus stačí (žiadny dvojitý HTTP fetch
// jwks_uri, žiadna druhá zahrievacia gorutína). Nil issuer ⇒ nil klient (seam
// nemontovaný, parita authServerOptions). ŽIADNA nová env: issuer =
// cfg.OIDCIssuer, cacheTTL = cfg.JWKSCacheTTL (default 5 min).
func newSharedOIDCJWKSClient(cfg config.Config, logger *slog.Logger, ctx context.Context) *api.JWKSClient {
	issuer := strings.TrimSpace(cfg.OIDCIssuer)
	if issuer == "" {
		return nil // OIDC issuer nenastavený ⇒ JWKS klient nemontovaný
	}
	cacheTTL := cfg.JWKSCacheTTL
	if cacheTTL <= 0 {
		cacheTTL = config.DefaultJWKSCacheTTL
	}
	client := api.NewJWKSClient(issuer, nil, cacheTTL, nil)
	// Async warm: fetch {issuer}/.well-known/openid-configuration → jwks_uri +
	// RSA kľúče beží v gorutine, chyba je len WARN (štart neblokuje).
	go func() {
		if err := client.Warm(ctx); err != nil {
			telemetry.LogError(ctx, logger,
				"oidc: JWKS cache sa nenačítala — chránené route odmietajú tokeny, kým sa kľúče nenačítajú", err)
		}
	}()
	// Background refresh (stale-keep, merge-by-kid — jwks.go); ctx-drivený,
	// zastaví sa pri graceful shutdown.
	client.StartRefreshLoop(ctx, func(err error) {
		telemetry.LogError(ctx, logger,
			"oidc: background JWKS refresh zlyhal — staré kľúče ostávajú použiteľné (stale-keep)", err)
	})
	return client
}

// guiServerOptions — montáž HTML GUI seamov pre binárku (requirement
// §2.7.5). Zrkadlí authServerOptions seam-paritu: prázdny OIDC issuer ⇒
// nil (GUI route sa NEREGISTRUJÚ, 404 parita, rovnaká kultúra ako WithMetricsHandler).
//
// Keď je issuer nakonfigurovaný, zostaví:
//   - GUI id_token verifier nad ZDIEĽANÝM JWKS klientom (authServerOptions ho
//     stavia z toho istého realmu; druhá inštancia lebo audience = GUI client =
//     cfg.GUIOIDCClient, nie API audience — jwt.go NewJWTVerifier berie audience
//     ako parameter, rovnaký realm/issuer).
//   - SessionStore (in-memory, httpOnly cookie identity, session.go) a loginFlow
//     (PKCE redirect na Keycloak, gui_login.go NewGUILoginFlow).
//   - viewRenderer (5 role-gated skeleton views, gui_views.go NewGUIViewRenderer).
//
// Všetko ide ako api.WithWebGUI; GUI route sú CELÉ mimo /api/v1 (F16: browser
// nikdy nevolá /api/v1), takže montáž GUI NENARÚŠA bearer /api/v1 flow. ŽIADNA
// nová env (rule 1): issuer + GUI client id sú cfg (GNOT_OIDC_ISSUER +
// GNOT_GUI_OIDC_CLIENT, §4.3), redirect URI sa derivuje z request Host +
// X-Forwarded-Proto (D5). GUIOIDCClient prázdny ⇒ default gnothective-gui.
func guiServerOptions(cfg config.Config, jwks *api.JWKSClient) []api.ServerOption {
	issuer := strings.TrimSpace(cfg.OIDCIssuer)
	if issuer == "" || jwks == nil {
		return nil // seam nemontovaný (parita authServerOptions: issuer ⇒ GUI off)
	}
	audience := strings.TrimSpace(cfg.GUIOIDCClient)
	if audience == "" {
		audience = config.DefaultGUIOIDCClient
	}
	store := api.NewSessionStore(nil) // now=nil ⇒ time.Now (produkcia; testy vkladajú fake clock)
	verifier := api.NewJWTVerifier(jwks, issuer, audience, nil)
	flow := api.NewGUILoginFlow(store, verifier, api.GUIConfig{Issuer: issuer, ClientID: audience}, nil)
	renderer := api.NewGUIViewRenderer()
	// variant 1: /api-access guide needs the REAL mounted issuer
	// (token endpoint) and API audience — same cfg mapping as authServerOptions
	// (GNOT_OIDC_ISSUER / GNOT_OIDC_AUDIENCE, default gnothective-api).
	apiAudience := strings.TrimSpace(cfg.OIDCAudience)
	if apiAudience == "" {
		apiAudience = config.DefaultOIDCAudience
	}
	return []api.ServerOption{
		api.WithWebGUI(store, flow, renderer),
		api.WithAPIAccessInfo(issuer, apiAudience),
		// requirement D6: admin varovanie pred kolíziou kvóra pre /config view. Reťazec
		// computovaný RAZ tu (modelconfig.Load je pure + cheap, deterministic z env),
		// nie v api (api NEimportuje core/modelconfig, §4.5). Prázdny ⇒
		// banner sa nevykreslí (nil-parita, WithQuorumCollisionWarning trimuje).
		api.WithQuorumCollisionWarning(guiQuorumCollisionWarning()),
	}
}

// guiQuorumCollisionWarning — štruktúrovaný admin warning pre /config (requirement D6
// P7). RECYKLUJE presné znenie z investigate.go:588-592 (neinventovať
// wording) ale rozložené na 3 časti príčina/dôsledok/akcia, ktoré config.html
// vykreslí ako zoznam s ⚠ ikonou (text v angličtine — servirvaná obrazovka,
// znenie zosúladené s
// all-members semantikou kolízie, #204 note 8341 item 3). Ak
// chains.QuorumCollisionGuaranteed() vráti true, KAŽDÝ člen verify
// reťaze == lead primár → kolízia deterministicky garantovaná (kvórum degraduje
// na citation-gate-only; #204 note 8341 item 3). modelconfig.Load(os.LookupEnv)
// je pure metadata z env (single source, §2.3b defaulty), takže volanie navyše
// oproti investigate buildInvestigateExecutor je bez vedľajších účinkov.
// Návrat nil = kolízia negarantovaná ⇒ žiadny banner (nil-parita).
func guiQuorumCollisionWarning() []string {
	chains := modelconfig.Load(os.LookupEnv)
	if collides, model := chains.QuorumCollisionGuaranteed(); collides {
		return []string{
			"quorum: collision deterministically guaranteed — verify chain (all members) == lead primary (" + model + ")",
			"the verifier would land on the producer model → quorum degraded (citation-gate-only)",
			"if quorum is required, set the verify chain to a model different from the lead primary",
		}
	}
	return nil
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-1: guiQuorumCollisionWarning text preložený do angličtiny a zbavený internej referencie — banner sa vykresľuje na servirvanom /config, takže patrí medzi runtime texty; technický obsah (kolízia verify == lead primár, degradácia kvóra, náprava) zostal nezmenený).

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #51: config/admin GUI views — S1–S6: guiQuorumCollisionWarning computed RAZ pri štarte z modelconfig.Load(os.LookupEnv).QuorumCollisionGuaranteed (investigate.go:587 precedent) + nasadené do guiServerOptions cez api.WithQuorumCollisionWarning; api NEimportuje core/modelconfig (§4.5))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2 P7: guiQuorumCollisionWarning string → []string (3 časti príčina/dôsledok/akcia, text nezmenený, žiadny preklad), nil = kolízia negarantovaná ⇒ žiadny banner; WithQuorumCollisionWarning volanie nasadí rez do api; startup WARN log investigate.go nezmenený)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: guiQuorumCollisionWarning znenie na all-members semantiku — verify reťaz (všetci členovia) == lead primár)

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (variant 1: guiServerOptions nasadzuje api.WithAPIAccessInfo(issuer, API audience) — token endpoint pre /api-access z mounted cfg.OIDCIssuer, audience cfg.OIDCAudience s defaultom config.DefaultOIDCAudience; žiadna nová env)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
