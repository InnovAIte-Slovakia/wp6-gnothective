// Akceptačná matica use-case → endpoint (UC-01..UC-14, requirements
// frozen-spec S8, rule 3 „AK záväzné").
//
// Toto je AK-enumeračná vrstva, NIE duplikácia unit testov:
//   - handlerové mapovania (seam-výsledok → HTTP) už kryjú actions_test,
//     problemack_test, config_test, admin_test;
//   - rola × endpoint RBAC maticu kryje rbac_matrix_test;
//   - táto filea odpovedá na otázku „je každá use-case z v tejto zostave
//     dokázateľná na endpointovej úrovni" — jeden table-driven test, každý
//     riadok = jedna UC, každá UC = jej endpointový kontrakt cez stub seam-y.
//
// Tri kategórie riadkov (ucScope):
//   - ucScopeT606: requirement endpoint, overený cez nasadený stub seam (editor/admin)
//   - ucScopeRefProbe: requirements už implementované + otestované — len
//     reference-probe existujúcej čítacej cesty @200 (dôkaz že reťaz UC funguje
//     end-to-end aj v requirement zostave, bez duplikácie ich vlastných testov)
//   - ucScopeOutOfAPI: GUI/e-mail (BP-01/BP-04) — nemajú API route, t.Skip s
//     dôvodom (žiaden falošný assert na neexistujúci endpoint)
//
// Pôvodná štvrtá kategória ucScopePlanned404 (plánovaná route → assert 404) bola
// ZRUŠENÁ v requirement (#50): UC-07 feedback je implementovaný, preklopený na ucScopeT606
// (endpoint dosiahnuteľný editorom cez nasadený feedback seam → 200). Invariantu
// „chi 404 pred middleware" pre nezaregistrované route naďalej kryje rbac_matrix_test
// (planned riadky) a feedback_test:AbsentWithoutSeam.
//
// UC-01 je headline AC (anti-redundancia): plný reťazec cez auth → ratelimit →
// idempotency → handler → seam, štyri alternatívy z (allow→200
// anti-redundancia→429+Retry-After+link, muted→409, missing→404).
package api

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ucScope — kam patrí use-case vzhľadom na requirement a API povrch.
type ucScope int

const (
	ucScopeT606     ucScope = iota // requirement endpoint, overený cez nasadený stub seam
	ucScopeRefProbe                // requirements: reference-probe existujúcej čítacej cesty @200
	ucScopeOutOfAPI                // GUI/e-mail: nemajú API route → t.Skip s dôvodom
)

// ucCase — jeden riadok matice: use-case × jej endpointový kontrakt.
type ucCase struct {
	uc     string    // "UC-01" (z §1 katalóg)
	name   string    // slovenský názov z
	actor  string    // aktér z (Editor / Admin / Operátor / AI agent …)
	scope  ucScope   // kam patrí voči requirement API povrchu
	method string    // HTTP metóda endpointu (pre scope s route)
	path   string    // cesta endpointu (pre scope s route)
	need   RoleLevel // RBAC úroveň aktéra (pre refProbe / t606 / planned404)
	want   int       // očakávaný status keď handler dosiahnutý (pre refProbe / t606)
	chain  bool      // UC-01 špeciál: plný reťazec s 4 alternatívami
	body   string    // request telo pre mutujúce endpointy ktoré ho vyžadujú (requirement feedback: rating)
	note   string    // dôvod skipu / dokumentácia scope rozhodnutia
}

// Kanonické UUIDv7 z rbac_matrix_test (tie isté kľúče vo fake mapách matice,
// takže reference-probe čítacie cesty vracajú 200 a by-id cesty sú „známe").
const (
	ucProblemID       = matrixProblemID
	ucInvestigationID = matrixInvestigationID
	ucAckID           = matrixAckID
)

// ucCases — enumerácia UC-01..UC-14 (§1 + §2 detaily). Poradie = katalóg.
func ucCases() []ucCase {
	p := "/api/v1/problems/" + ucProblemID
	i := "/api/v1/investigations/" + ucInvestigationID
	return []ucCase{
		// --- UC-01: headline AC (anti-redundancia), plný reťazec ---
		{uc: "UC-01", name: "Spustiť investigáciu manuálne", actor: "Editor",
			scope: ucScopeT606, method: http.MethodPost, path: p + "/investigate",
			need: LevelEditor, chain: true,
			note: "frozen-spec S8 bod 1: allow→200, anti-redundancia→429+Retry-After+link (headline AC), muted→409, missing→404"},

		// --- UC-02: requirement editor mutácia (cancel) ---
		{uc: "UC-02", name: "Zrušiť bežiacu investigáciu", actor: "Editor",
			scope: ucScopeT606, method: http.MethodPost, path: i + "/cancel",
			need: LevelEditor, want: http.StatusOK,
			note: "idempotentné zrušenie (frozen-spec D1); cancel seam vracia canceled → 200"},

		// --- UC-03: GUI/e-mail, mimo API povrchu ---
		{uc: "UC-03", name: "Reagovať na Tier 1 alert (remediation)", actor: "Operátor/Editor",
			scope: ucScopeOutOfAPI,
			note:  "BP-01 remediation je GUI/e-mail kanál, nie backend API route (ana/05:17, RBAC vrstva neurčená); žiadny T-606 endpoint na assert - dokumentované t.Skip, nie falošny assert"},

		// --- UC-04..UC-09: requirements už implementované + testované → reference-probe ---
		{uc: "UC-04", name: "Sledovať live priebeh (SSE)", actor: "Operátor/AI agent",
			scope: ucScopeRefProbe, method: http.MethodGet, path: i,
			need: LevelViewer, want: http.StatusOK,
			note: "SSE /stream (T-603) potrebuje stream-ticket (bez neho 401 handlera); reference-probe detail investigácie, ku ktorej sa stream pripája — čítací reťaz live v T-606 zostave"},
		{uc: "UC-05", name: "Čítať finálny report", actor: "Operátor",
			scope: ucScopeRefProbe, method: http.MethodGet, path: i + "/report",
			need: LevelViewer, want: http.StatusOK,
			note: "report GET (T-602), priamy endpoint UC-05"},
		{uc: "UC-06", name: "Sledovať progres (polling kontrakt)", actor: "AI agent",
			scope: ucScopeRefProbe, method: http.MethodGet, path: "/api/v1/investigations",
			need: LevelViewer, want: http.StatusOK,
			note: "polling + stall_reason (T-602); AI agent číta stav investigácií — čítací reťaz live"},
		{uc: "UC-07", name: "Pridať feedback na uzavretú investigáciu", actor: "Editor",
			scope: ucScopeT606, method: http.MethodPost, path: i + "/feedback",
			need: LevelEditor, want: http.StatusOK, body: `{"rating":"confirmed"}`,
			note: "feedback route (T-703 #50, x-status implemented); rating enum {confirmed|incorrect|partial}, terminál overený cez GetInvestigation; feedback seam (nasadený v newMatrixServer) vracia success → 200"},
		{uc: "UC-08", name: "Prezerať triage výstup (problems/anomalies)", actor: "Operátor",
			scope: ucScopeRefProbe, method: http.MethodGet, path: "/api/v1/problems",
			need: LevelViewer, want: http.StatusOK,
			note: "čítanie triage výstupu (T-602), viewer read reťaz live"},
		{uc: "UC-09", name: "Filtrovať a triediť zoznamy", actor: "Operátor",
			scope: ucScopeRefProbe, method: http.MethodGet, path: "/api/v1/anomalies",
			need: LevelViewer, want: http.StatusOK,
			note: "filter/trieďenie zoznamov (T-602), viewer read reťaz live"},

		// --- UC-10: externý e-mail, mimo API povrchu ---
		{uc: "UC-10", name: "Prijmú notifikáciu s routingom", actor: "Operátor (externý e-mail)",
			scope: ucScopeOutOfAPI,
			note:  "BP-04 notifikačný kanál = externý e-mail, nie backend API route (ana/05:24, RBAC vrstva neurčená); žiadny T-606 endpoint na assert - dokumentované t.Skip"},

		// --- UC-11..UC-14: requirement endpointy, overené cez nasadený stub seam ---
		{uc: "UC-11", name: "Acknowledge/mute problému alebo flowu", actor: "Editor",
			scope: ucScopeT606, method: http.MethodPost, path: p + "/acknowledge",
			need: LevelEditor, want: http.StatusOK,
			note: "ack POST (T-606); kind/ttl_hours/note, TTL default 24 max 168; ack seam vracia success → 200"},
		{uc: "UC-12", name: "Re-arm acknowledgementu", actor: "Editor",
			scope: ucScopeT606, method: http.MethodDelete, path: "/api/v1/acknowledgements/" + ucAckID,
			need: LevelEditor, want: http.StatusNotFound,
			note: "DELETE ack (T-606, žiadna idempotency wrap); ucAckID v stub neexistuje → handler 404 (re-arm vyžaduje existujúci ack); route registrovaná = dokázané v rbac_matrix gradientom editor≠chi-404"},
		{uc: "UC-13", name: "Konfigurovať triage/modely/notifikácie", actor: "Editor/Admin",
			scope: ucScopeT606, method: http.MethodGet, path: "/api/v1/config/triage",
			need: LevelEditor, want: http.StatusOK,
			note: "config CRUD (T-606); GET triage = editor read, config seam vracia effective doc → 200 (PUT {triage,models,notifications} viaže ten istý ConfigControl)"},
		{uc: "UC-14", name: "Spravovať runtime (slider, maintenance, reprocess)", actor: "Admin",
			scope: ucScopeT606, method: http.MethodGet, path: "/api/v1/admin/runtime",
			need: LevelAdmin, want: http.StatusOK,
			note: "admin runtime (T-606); GET runtime = admin read, runtime seam vracia {max_concurrent,ingest_interval_seconds,maintenance,rate_limit_per_minute} → 200 (PUT/reprocess/maintenance/usage viaže tie isté admin seam-y)"},

		// --- UC-15: DLQ prehľad (requirement rozšírenie UC-15) ---
		{uc: "UC-15", name: "Prezerať usage a audit log (od #176 aj DLQ)", actor: "Admin",
			scope: ucScopeT606, method: http.MethodGet, path: "/api/v1/admin/dead-letters",
			need: LevelAdmin, want: http.StatusOK,
			note: "T-930/issue #176: zahodené investigations (E-17) boli write-only do #176, operátor ich bez psql nevidel — GET /api/v1/admin/dead-letters cez nasadený seam (newMatrixServer) → 200; requeue mutácia (POST …/{id}/requeue) krytá deadletter_test + rbac_matrix riadkom"},
	}
}

// TestUCAcceptanceMatrix — jedna table-driven akceptancia UC-01..UC-14.
// Montáž = newMatrixServer (všetky seam-y nasadené naraz, simulácia cmd wiring),
// takže každý requirement reference riadok ide cez skutočný middleware reťazec.
func TestUCAcceptanceMatrix(t *testing.T) {
	s, tokens := newMatrixServer(t)

	for _, c := range ucCases() {
		t.Run(c.uc+" "+c.name, func(t *testing.T) {
			switch c.scope {
			case ucScopeOutOfAPI:
				// GUI/e-mail: nemajú API route, nič na assert — dokumentujeme dôvod.
				t.Skip("mimo API povrchu (GUI/e-mail, frozen-spec CANNOT): " + c.note)

			case ucScopeRefProbe:
				// requirements už implementované: reference-probe @200 ako dôkaz že
				// čítací reťaz je live v requirement zostave (nie duplikácia ich testov).
				rec := matrixDo(t, s, rbacCase{method: c.method, path: c.path}, bearerPrefix+tokens[c.need])
				if rec.Code != c.want {
					t.Errorf("%s %s (%s): status %d, očakávam %d (reference-probe; telo=%s)",
						c.uc, c.method, c.path, rec.Code, c.want, rec.Body.String())
				}

			case ucScopeT606:
				if c.chain {
					// UC-01 headline: plný reťazec s 4 alternatívami.
					runUC01Chain(t)
					return
				}
				// Ostatné requirement: endpoint dosiahnuteľný aktérom, očakávaný status.
				// c.body: mutujúce endpointy ktoré vyžadujú telo (requirement feedback
				// rating) inak by editor dostal 422 namiesto priechodu handlerom.
				rec := matrixDo(t, s, rbacCase{method: c.method, path: c.path, body: c.body}, bearerPrefix+tokens[c.need])
				if rec.Code != c.want {
					t.Errorf("%s %s (%s): status %d, očakávam %d (T-606 endpoint cez seam; telo=%s)",
						c.uc, c.method, c.path, rec.Code, c.want, rec.Body.String())
				}
			}
		})
	}
}

// newUC01Server — montáž plného reťazca pre UC-01 (auth → ratelimit → idempotency
// → handler → seam), bez audit (nil = neaplikuje sa, protectMutating parita).
// Vlastný JWKS/verifier/key aby editor token platil proti tejto zostave.
func newUC01Server(t *testing.T, actions *fakeInvestigationActions) (*Server, map[RoleLevel]string) {
	t.Helper()
	key := newTestRSAKey(t, "kid-uc01")
	jwks := newWarmedJWKS(t, fixedClock(), key)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	s := NewServer(domainConfigTest(),
		WithAuthenticator(a),
		WithRateLimiter(NewRateLimiter(fixedClock())),
		WithIdempotencyStore(newFakeIdemStore()),
		WithInvestigationActions(actions),
	)
	return s, matrixTokens(t, key)
}

// runUC01Chain — UC-01 headline AC: plný reťazec, 4 alternatívy z
// Každá alternatíva = iný seam-výsledok → iný HTTP status cez auth+RBAC+idem.
func runUC01Chain(t *testing.T) {
	t.Helper()
	path := "/api/v1/problems/" + ucProblemID + "/investigate"

	t.Run("allow-200", func(t *testing.T) {
		s, tokens := newUC01Server(t, &fakeInvestigationActions{triggerOutcome: TriggerOutcome{
			InvestigationID: ucInvestigationID, State: string(stateQueuedTest), Started: true}})
		rec := matrixDo(t, s, rbacCase{method: http.MethodPost, path: path}, bearerPrefix+tokens[LevelEditor])
		if rec.Code != http.StatusOK {
			t.Fatalf("allow (problem existuje, nie muted): status %d, očakávam 200; telo=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("anti-redundancy-429", func(t *testing.T) {
		// HEADLINE AC (frozen-spec D3, rule 3): bežiaca investigácia <12 h →
		// 429 + Retry-After (>0) + link na bežiacu investigáciu v problem+json.
		s, tokens := newUC01Server(t, &fakeInvestigationActions{
			triggerErr: NewTriggerAntiRedundancy(ucInvestigationID, 30*time.Second)})
		rec := matrixDo(t, s, rbacCase{method: http.MethodPost, path: path}, bearerPrefix+tokens[LevelEditor])
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("anti-redundancia: status %d, očakávam 429 (headline AC); telo=%s", rec.Code, rec.Body.String())
		}
		ra := rec.Header().Get(retryAfterHeader)
		if secs, err := strconv.Atoi(ra); err != nil || secs <= 0 {
			t.Errorf("Retry-After = %q, očakávam kladné celé sekundy (D3 normalizácia)", ra)
		}
		doc := decodeProblem(t, rec)
		linked := false
		for _, fe := range doc.Errors {
			if fe.Field == "investigation_id" && strings.Contains(fe.Hint, "/api/v1/investigations/"+ucInvestigationID) {
				linked = true
			}
		}
		if !linked {
			t.Errorf("429 (headline AC) musí niesť link na bežiacu investigáciu %q; errors=%+v", ucInvestigationID, doc.Errors)
		}
	})

	t.Run("muted-409", func(t *testing.T) {
		s, tokens := newUC01Server(t, &fakeInvestigationActions{triggerErr: NewTriggerProblemMuted()})
		rec := matrixDo(t, s, rbacCase{method: http.MethodPost, path: path}, bearerPrefix+tokens[LevelEditor])
		if rec.Code != http.StatusConflict {
			t.Fatalf("muted: status %d, očakávam 409; telo=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("missing-404", func(t *testing.T) {
		s, tokens := newUC01Server(t, &fakeInvestigationActions{triggerErr: NewTriggerProblemNotFound()})
		rec := matrixDo(t, s, rbacCase{method: http.MethodPost, path: path}, bearerPrefix+tokens[LevelEditor])
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing (problem neexistuje): status %d, očakávam 404; telo=%s", rec.Code, rec.Body.String())
		}
	})
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S1: UC-15 riadok — GET /api/v1/admin/dead-letters admin read → 200 cez nasadený DLQ seam (DLQ prehľad rozširuje UC-15 „usage a audit log"))
