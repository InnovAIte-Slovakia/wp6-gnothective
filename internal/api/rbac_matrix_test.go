// RBAC matica — akceptačný test rola × endpoint (requirement
// §2.7.1 vrstvy 0-2, F-604, research U4).
//
// Toto NIE je špecifikačný dokument; je to spustiteľná akceptancia frozen-spec
// S3: pre každú implementovanú cestu overí, ktorú HTTP odpoveď dostane každý
// typ volajúceho {žiadny token, guest, viewer, editor, admin}. Očakávané
// výsledky sú exaktne vrstvová matica (200/401/403/429), nie jednotlivé
// handlerové detaily (tie kryjú unit testy handlerov).
//
// Montáž simuluje cmd wiring: všetky seam-y nasadené naraz (authenticator +
// rate limiter + idempotency + čítacie/mutovacie seam-y + metrics + kurzorový
// kľúč pre /flows), aby chi zaregistroval každú implementovanú cestu. Tokeny sa
// podpisujú lokálnymi RSA kľúčmi (newTestRSAKey/signRS256 z jwt_test.go) a JWKS
// je zahriaty tým istým kľúčom (newWarmedJWKS) — žiadna sieť, žiadna DB, čisté
// httptest (frozen-spec MUST NOT: matrix test bez dockeru/testcontainers).
//
// Kľúčové invarianty, ktoré test dokumentuje:
//   - vrstva 0 (healthz/version/openapi.json/meta/docs/metrics) → 200 pre
//     VŠETKÝCH vrátane žiadneho tokenu (auth middleware sa na ne nemontuje);
//     metrics bez auth je zámerne, rieši NetworkPolicy.
//   - chránená cesta bez tokenu → 401 + WWW-Authenticate (RFC 6750);
//   - chránená cesta s tokenom pod požadovanou úrovňou → 403 + required_role
//     (kanonické meno úrovne, verbatim)
//   - guest je vrstva 0 (žiadna gnothective rola) → na viewer/editor cesty
//     dostane 403, nie 200 (guest < viewer).
//   - chi 404 pred middleware: plánované (x-status=planned, nezaregistrované)
//     cesty vracajú 404 pre všetkých rovnako — žiadna auth evaluácia (ani 401
//     pre žiadny token), lebo cesta v routes() nie je, teda nemá ani middleware.
//   - stream je viewer cesta s pre-auth lístkom: viewer+ síce prejde RBAC, ale
//     bez stream_ticket dostane 401 handlera (nie auth 401 → BEZ WWW-Authenticate).
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// callerRole — kto volá: žiadny token, alebo overený token danej úrovne.
type callerRole struct {
	name  string    // meno stĺpca matice
	level RoleLevel // úroveň tokenu (pre žiadny token = LevelGuest, token=false)
	token bool      // má platný Bearer token?
}

// callerRoles — päť typov volajúceho v pevnom poradí (index = stĺpec want[]).
var callerRoles = []callerRole{
	{"no-token", LevelGuest, false},
	{"guest", LevelGuest, true},
	{"viewer", LevelViewer, true},
	{"editor", LevelEditor, true},
	{"admin", LevelAdmin, true},
}

// rbacCase — jeden riadok matice: cesta × metóda × požadovaná úroveň.
type rbacCase struct {
	name    string
	method  string
	path    string
	need    RoleLevel // požadovaná úroveň (LevelGuest len pre layer0)
	layer0  bool      // vrstva 0: bez auth middleware → 200 pre všetkých
	planned bool      // x-status=planned: nezaregistrovaná cesta → 404 pre všetkých
	stream  bool      // pre-auth lístok: RBAC-priechod → 401 handlera (bez WWW-Authenticate)
	pass    int       // status keď RBAC priechodný (200/201/204/404)
	body    string    // voliteľné request telo — mutačné endpointy vyžadujúce telo (config/runtime PUT, reprocess POST) inak by editor/admin dostali 400 namiesto priechodu handlerom
	want    [5]int    // odvodené: HTTP status pre každý callerRole
}

// finalize — vypočíta want z need/pass podľa vrstvy.
func (c *rbacCase) finalize() {
	switch {
	case c.layer0:
		c.want = [5]int{200, 200, 200, 200, 200}
	case c.planned:
		c.want = [5]int{404, 404, 404, 404, 404}
	default:
		for i, cr := range callerRoles {
			switch {
			case !cr.token:
				c.want[i] = http.StatusUnauthorized // žiadny token → 401
			case cr.level < c.need:
				c.want[i] = http.StatusForbidden // pod úrovňou → 403
			default:
				c.want[i] = c.pass // dostatočná úroveň → handler
			}
		}
	}
}

// Konštruktory riadkov (čitateľnosť matice, nie duplikácia čísel statusov).

func l0(method, path, name string) rbacCase {
	return rbacCase{name: name, method: method, path: path, layer0: true}
}

func viewer(method, path, name string) rbacCase {
	return rbacCase{name: name, method: method, path: path, need: LevelViewer, pass: http.StatusOK}
}

func editorRead(method, path, name string, pass int) rbacCase {
	return rbacCase{name: name, method: method, path: path, need: LevelEditor, pass: pass}
}

func editorMutate(method, path, name string, pass int, body string) rbacCase {
	return rbacCase{name: name, method: method, path: path, need: LevelEditor, pass: pass, body: body}
}

func streamCase(method, path, name string) rbacCase {
	// viewer+ prejde RBAC, ale bez lístka padne na 401 handlera (pass=401,
	// stream=true → overí sa ABSENCIA WWW-Authenticate, rozlíšenie od auth-401).
	return rbacCase{name: name, method: method, path: path, need: LevelViewer, pass: http.StatusUnauthorized, stream: true}
}

func adminRead(method, path, name string) rbacCase {
	// admin read vrstva 3: 401 bez tokenu, guest/viewer/editor 403
	// (need = LevelAdmin), admin 200. pass = 200 (GET bez tela).
	return rbacCase{name: name, method: method, path: path, need: LevelAdmin, pass: http.StatusOK}
}

func adminMutate(method, path, name string, pass int, body string) rbacCase {
	// admin mutácia vrstva 3: 401 bez tokenu, guest/viewer/editor 403 (need =
	// LevelAdmin), admin priechod. pass = status handlera (PUT/POST, môže niesť telo).
	return rbacCase{name: name, method: method, path: path, need: LevelAdmin, pass: pass, body: body}
}

// Kanonické UUIDv7 pre by-id cesty matice (pathCanonicalID vyžaduje lowercase
// UUID; „a-1" by vrátil 400). Tieto isté hodnoty sú kľúče vo fake mapách nižšie.
const (
	matrixAnomalyID       = "019a5f47-1d2e-7000-8000-000000000001"
	matrixProblemID       = "019a5f47-1d2e-7000-8000-000000000002"
	matrixInvestigationID = "019a5f47-1d2e-7000-8000-000000000003"
	// matrixAckID — kanonické UUIDv7 pre DELETE-ack riadok matice. Zámerne iné
	// než auto-generovaný ackID faku (…0001 z Acknowledge), takže Unacknowledge
	// vráti 404 (ack neexistuje) konzistentne pre editora AJ admina — DELETE je
	// deštruktívny, takže „úspešný" ackID by dal editorovi 200 a adminovi už 404.
	matrixAckID = "019a5f47-1d2e-7000-8000-000000000004"
	// matrixClusterID — kanonické UUIDv7 pre {id} rozdelenia klastra (requirement
	// Zámerne odlišné od matrixProblemID, aby split route mala vlastný
	// zdrojový klaster; fakeClusterSplitControl (clustersplit_test.go) naň
	// odpovedá úspechom (201, nový klaster).
	matrixClusterID = "019a5f47-1d2e-7000-8000-000000000005"
	// matrixDeadLetterID — kanonické UUIDv7 pre {id} DLQ requeue riadok (requirement
	// S3). fakeDeadLetterRequeue (gui_deadletters_test.go) je nil-err
	// ⇒ admin priechod = 200 (StatusCode z handlera).
	matrixDeadLetterID = "019a5f47-1d2e-7000-8000-000000000006"
	// matrixReviewID — kanonické UUIDv7 pre {id} review-queue akcie
	// S4). fakeReviewQueueControl (reviewqueue_test.go) vracia úspech pre
	// ľubovoľné id ⇒ editor/admin priechod = 200.
	matrixReviewID = "019a5f47-1d2e-7000-8000-000000000007"
)

// matrixRoutes — všetky implementované cesty (vrstvy 0–3) plus reprezentatívne
// plánované (nezaregistrované) cesty na dôkaz invariantu „chi 404 pred
// middleware". Poradie = vrstvy (L0 → L1 → L2 → planned → L3 admin).
func matrixRoutes() []rbacCase {
	routes := []rbacCase{
		// --- vrstva 0: exemptné, 200 pre každého (vrátane žiadneho tokenu) ---
		l0(http.MethodGet, "/healthz", "healthz"),
		l0(http.MethodGet, "/version", "version"),
		// readyz — readiness gate vrstva 0 (guest-exempt, requirement #56): nasadený
		// fakeReady seam (newMatrixServer) vracia pripravený → 200 pre každého
		// vrátane žiadneho tokenu; nil-seam → 503 je overený v readyz_test.go.
		l0(http.MethodGet, "/readyz", "readyz"),
		l0(http.MethodGet, "/openapi.json", "openapi.json"),
		l0(http.MethodGet, "/api/v1/meta", "meta"),
		l0(http.MethodGet, "/docs", "docs mount"),
		l0(http.MethodGet, "/metrics", "metrics (bez auth zámerne)"),

		// --- vrstva 1: čítanie (viewer+); žiadny token 401, guest 403 ---
		viewer(http.MethodGet, "/api/v1/anomalies", "list anomalies"),
		viewer(http.MethodGet, "/api/v1/anomalies/"+matrixAnomalyID, "anomaly detail"),
		viewer(http.MethodGet, "/api/v1/problems", "list problems"),
		viewer(http.MethodGet, "/api/v1/problems/"+matrixProblemID, "problem detail"),
		viewer(http.MethodGet, "/api/v1/problems/"+matrixProblemID+"/occurrences", "problem occurrences"),
		viewer(http.MethodGet, "/api/v1/investigations", "list investigations"),
		viewer(http.MethodGet, "/api/v1/investigations/"+matrixInvestigationID, "investigation detail"),
		viewer(http.MethodGet, "/api/v1/investigations/"+matrixInvestigationID+"/report", "investigation report"),
		viewer(http.MethodGet, "/api/v1/acknowledgements", "list acknowledgements"),
		viewer(http.MethodGet, "/api/v1/stats", "stats"),
		viewer(http.MethodGet, "/api/v1/flows", "list flows"),
		viewer(http.MethodGet, "/api/v1/flows/prometheus_node_health", "flow detail"),
		streamCase(http.MethodGet, "/api/v1/investigations/"+matrixInvestigationID+"/stream", "stream (pre-auth lístok)"),

		// --- vrstva 2: čítacie editor endpointy (config GET = editor, nie viewer) ---
		editorRead(http.MethodGet, "/api/v1/config/mute-rules", "list mute-rules", http.StatusOK),
		editorRead(http.MethodGet, "/api/v1/config/triage", "get triage config", http.StatusOK),
		editorRead(http.MethodGet, "/api/v1/config/models", "get models config", http.StatusOK),
		editorRead(http.MethodGet, "/api/v1/config/notifications", "get notifications config", http.StatusOK),

		// --- vrstva 2: mutácie (editor+); guest/viewer 403, editor/admin priechod ---
		editorMutate(http.MethodPost, "/api/v1/flows/prometheus_node_health/acknowledge", "flow acknowledge", http.StatusOK, ""),
		editorMutate(http.MethodPost, "/api/v1/flows/prometheus_node_health/rearm", "flow rearm", http.StatusOK, ""),
		editorMutate(http.MethodPost, "/api/v1/config/mute-rules", "create mute-rule", http.StatusCreated, ""),
		editorMutate(http.MethodPost, "/api/v1/clusters/"+matrixClusterID+"/split", "split cluster", http.StatusCreated, `{"member_instance_ids":["019a5f47-1d2e-7000-8000-000000000001"]}`),
		editorMutate(http.MethodDelete, "/api/v1/config/mute-rules/00000000-0000-0000-0000-000000000001", "delete mute-rule", http.StatusNoContent, ""),
		editorMutate(http.MethodPost, "/api/v1/problems/"+matrixProblemID+"/investigate", "investigate problem", http.StatusOK, ""),
		editorMutate(http.MethodPost, "/api/v1/investigations/"+matrixInvestigationID+"/cancel", "cancel investigation", http.StatusOK, ""),
		editorMutate(http.MethodPost, "/api/v1/investigations/"+matrixInvestigationID+"/feedback", "investigation feedback", http.StatusOK, `{"rating":"confirmed"}`),
		// Fronta revízie (review finding S4): GET viewer+, 4 akcie editor+.
		viewer(http.MethodGet, "/api/v1/review-queue", "review queue list"),
		editorMutate(http.MethodPost, "/api/v1/review-queue/"+matrixReviewID+"/confirm", "review confirm", http.StatusOK, `{"note":"ok"}`),
		editorMutate(http.MethodPost, "/api/v1/review-queue/"+matrixReviewID+"/downgrade", "review downgrade", http.StatusOK, `{"note":"ok"}`),
		editorMutate(http.MethodPost, "/api/v1/review-queue/"+matrixReviewID+"/reinvestigate", "review reinvestigate", http.StatusOK, `{"note":"ok"}`),
		editorMutate(http.MethodPost, "/api/v1/review-queue/"+matrixReviewID+"/close", "review close", http.StatusOK, `{"note":"ok"}`),
		// Kvalita arbitráže (review finding S4): GET najnovšieho behu viewer+
		// POST triggera editor+ (prázdne telo = defaulty adaptéra ⇒ 200 accepted).
		viewer(http.MethodGet, "/api/v1/quality/arbitration", "quality arbitration latest"),
		editorMutate(http.MethodPost, "/api/v1/quality/arbitration/run", "quality arbitration run", http.StatusOK, ""),
		editorMutate(http.MethodPost, "/api/v1/problems/"+matrixProblemID+"/acknowledge", "acknowledge problem", http.StatusOK, ""),
		editorMutate(http.MethodDelete, "/api/v1/acknowledgements/"+matrixAckID, "delete acknowledgement", http.StatusNotFound, ""),
		editorMutate(http.MethodPut, "/api/v1/config/triage", "set triage config", http.StatusOK, "{}"),
		editorMutate(http.MethodPut, "/api/v1/config/models", "set models config", http.StatusOK, "{}"),
		editorMutate(http.MethodPut, "/api/v1/config/notifications", "set notifications config", http.StatusOK, "{}"),

		// --- plánované cesty: chi 404 pre všetkých, žiadna auth evaluácia ---
		// readyz už NIE je planned (requirement #56: real readiness gate, vrstva 0
		// guest-exempt → presunutý medzi l0 vyššie). investigation feedback je od
		// requirement (#50) implementovaný (x-status implemented) → editorMutate riadok
		// nižšie; dôkaz invariantu „chi 404 pred middleware" zostáva na iných
		// nezaregistrovaných cestách (overené v feedback_test:AbsentWithoutSeam).

		// --- vrstva 3: admin (admin-only); guest/viewer/editor 403, admin priechod ---
		adminRead(http.MethodGet, "/api/v1/admin/runtime", "get runtime config"),
		adminMutate(http.MethodPut, "/api/v1/admin/runtime", "set runtime config", http.StatusOK, `{"max_concurrent":4}`),
		adminMutate(http.MethodPost, "/api/v1/admin/reprocess", "admin reprocess", http.StatusOK, `{"from":"2026-09-01T00:00:00Z","to":"2026-09-01T12:00:00Z"}`),
		adminMutate(http.MethodPost, "/api/v1/admin/maintenance", "admin maintenance", http.StatusOK, ""),
		adminRead(http.MethodGet, "/api/v1/admin/usage", "admin usage"),
		adminRead(http.MethodGet, "/api/v1/admin/audit", "admin audit"),
		// requirement (S1): DLQ prehľad — admin read (viewer/editor 403
		// admin 200), seam nasadený v newMatrixServer nižšie (AK-1).
		adminRead(http.MethodGet, "/api/v1/admin/dead-letters", "admin dead letters"),
		// requirement (S3): DLQ requeue — admin mutácia (viewer/editor
		// 403, admin 200), seam nasadený v newMatrixServer nižšie (AK-3).
		adminMutate(http.MethodPost, "/api/v1/admin/dead-letters/"+matrixDeadLetterID+"/requeue", "admin dead letter requeue", http.StatusOK, ""),
	}
	for i := range routes {
		routes[i].finalize()
	}
	return routes
}

// matrixTokens — vyrobí tokeny každej úrovne s RÔZNYMI subjectmi (aby sa
// per-subject rate limiter v matici nemiešal: každý stĺpec má vlastný bucket).
// Všetky podpisuje tým istým kľúčom, akým je zahriaty JWKS verifier servera.
func matrixTokens(t *testing.T, key *testRSAKey) map[RoleLevel]string {
	t.Helper()
	sign := func(level RoleLevel, subject string) string {
		claims := baseClaims()
		claims.Subject = subject
		if level > LevelGuest {
			claims.RealmAccess.Roles = []string{"gnothective:" + level.String()}
		}
		return signRS256(t, key, claims)
	}
	tokens := map[RoleLevel]string{
		LevelGuest:  sign(LevelGuest, "subj-guest"),
		LevelViewer: sign(LevelViewer, "subj-viewer"),
		LevelEditor: sign(LevelEditor, "subj-editor"),
		LevelAdmin:  sign(LevelAdmin, "subj-admin"),
	}
	// rate-limit hammer: vlastný editor subject, čerstvý bucket (30 tok).
	tokens[hammerRole] = sign(LevelEditor, "subj-rl")
	return tokens
}

// hammerRole — fiktívny index v tokens mape pre rate-limit hammer subject
// (LevelAdmin+1 len ako map kľúč, nie ako porovnateľná úroveň).
const hammerRole = RoleLevel(99)

// newMatrixServer — montáž s nasadenými všetkými seamami (simulácia cmd wiring)
// + authenticator + rate limiter (pevný clock, aby refill neriešil maticu).
// fakeReadiness — ReadinessProvider stub pre maticu: pripravený (200). Overenie
// 503 vetvy (false + nil seam) patrí do readyz_test.go, nie do RBAC matice.
type fakeReadiness struct{}

func (fakeReadiness) Ready() bool { return true }

func newMatrixServer(t *testing.T) (*Server, map[RoleLevel]string) {
	t.Helper()
	key := newTestRSAKey(t, "kid-1")
	jwks := newWarmedJWKS(t, fixedClock(), key)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)

	// čítacie seam-y s minimálnymi dátami, aby viewer GET cesty vrátili 200
	// (by-id cesty potrebujú „známy" záznam; occurrences potrebuje fingerprint).
	anomalies := &fakeAnomalyRead{
		byID: map[string]AnomalyRow{matrixAnomalyID: {ID: matrixAnomalyID, Ts: testT0, Fingerprint: "fp-1"}},
		occ:  map[string][]AnomalyRow{"fp-1": {}},
	}
	problems := &fakeProblemRead{
		byID: map[string]ProblemRow{matrixProblemID: {ID: matrixProblemID, Fingerprint: "fp-1"}},
		byFP: map[string]ProblemRow{"fp-1": {ID: matrixProblemID, Fingerprint: "fp-1"}},
	}
	investigations := &fakeInvestigationRead{
		// matrixInvestigationID je terminálna (reported) — požiadavka feedback
		// route (requirement #50): handler overí terminál cez GetInvestigation, takže
		// editor+ feedback požiadavka prejde do seamu (200), nie 409. Zároveň
		// report GET (line 176) ostáva 200 (report prítomný, stav irelevantný).
		byID: map[string]InvestigationRow{matrixInvestigationID: {ID: matrixInvestigationID, State: "reported"}},
		reps: map[string]ReportRow{matrixInvestigationID: {InvestigationID: matrixInvestigationID}},
	}

	s := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a),
		WithRateLimiter(NewRateLimiter(fixedClock())),
		WithIdempotencyStore(newFakeIdemStore()),
		WithMetricsHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("up 1\n"))
		})),
		WithCursorHMACKey(testCursorKey), // GET /api/v1/flows inak 500 (cursorGuard)
		WithFlowInventory(sampleInventory()),
		WithFlowAcks(&ackReaderStub{}, newAckCtlStub(&ackReaderStub{})),
		WithAnomalyReader(anomalies),
		WithProblemReader(problems),
		WithInvestigationReader(investigations),
		WithAcknowledgementReader(&fakeAckRead{}),
		WithStatsReader(&fakeStatsRead{}),
		WithAuditStore(newFakeAuditStore()), // GET /api/v1/admin/audit inak 404 (nezaregistrovaná route)
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}),
		// requirement seam-y nasadené naraz, aby chi zaregistroval každú novú cestu
		// (inak by nezapojený seam = nezaregistrovaná route = matica červená):
		WithInvestigationActions(&fakeInvestigationActions{}),             // POST investigate + POST cancel (editor+)
		WithInvestigationFeedbackStore(&fakeInvestigationFeedbackStore{}), // POST /api/v1/investigations/{id}/feedback (editor+, requirement #50)
		WithProblemAckControl(newFakeProblemAckControl()),                 // POST acknowledge + DELETE ack (editor+)
		WithClusterSplitControl(&fakeClusterSplitControl{}),               // POST /api/v1/clusters/{id}/split (editor+, requirement #17)
		WithReviewQueueControl(&fakeReviewQueueControl{}),                 // GET + 4 akcie /api/v1/review-queue… (review finding S4)
		WithQualityArbitrationRead(&fakeQualityArbitrationRead{}),         // GET /api/v1/quality/arbitration (review finding S4)
		WithQualityArbitrationRunner(&fakeQualityArbitrationRun{}),        // POST /api/v1/quality/arbitration/run (review finding S4)
		WithConfigControl(newFakeConfigControl()),                         // GET/PUT /api/v1/config/{triage,models,notifications} (editor+)
		WithRuntimeControl(newFakeRuntimeControl()),                       // GET/PUT /api/v1/admin/runtime (admin)
		WithReprocessControl(newFakeReprocessControl()),                   // POST /api/v1/admin/reprocess (admin)
		WithMaintenanceControl(&fakeMaintenanceControl{}),                 // POST /api/v1/admin/maintenance (admin)
		WithUsageReader(newFakeUsageReader()),                             // GET /api/v1/admin/usage (admin)
		WithDeadLetterReader(&fakeDeadLetterRead{}),                       // GET /api/v1/admin/dead-letters (admin, requirement #176)
		WithDeadLetterRequeuer(&fakeDeadLetterRequeue{}),                  // POST /api/v1/admin/dead-letters/{id}/requeue (admin, requirement #176 S3)
		WithStreamEventSource(newFakeStreamSource()),
		WithStreamTicketStore(NewStreamTicketStore(fixedClock())),
		WithReadinessProvider(fakeReadiness{}), // readyz vrstva 0: pripravený → 200 (requirement #56)
	)
	return s, matrixTokens(t, key)
}

// authzFor — Authorization hlavička pre callerRole (prázdna = žiadny token).
func authzFor(cr callerRole, tokens map[RoleLevel]string) string {
	if !cr.token {
		return ""
	}
	return bearerPrefix + tokens[cr.level]
}

// matrixDo — jedna požiadavka matice; na rozdiel od doAuth (auth_test.go, bez
// tela) posiela aj request telo tam, kde ho handler vyžaduje (config/runtime PUT,
// reprocess POST), inak by editor/admin namiesto priechodu handlerom dostali 400.
func matrixDo(t *testing.T, s *Server, c rbacCase, authz string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(c.method, c.path, nil)
	if c.body != "" {
		req = httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	}
	if authz != "" {
		req.Header.Set(authorizationHeader, authz)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// TestRBACMatrix_RolesXEndpoints — jadro akceptancie: rola × endpoint matica.
func TestRBACMatrix_RolesXEndpoints(t *testing.T) {
	s, tokens := newMatrixServer(t)

	for _, c := range matrixRoutes() {
		for i, cr := range callerRoles {
			rec := matrixDo(t, s, c, authzFor(cr, tokens))
			if rec.Code != c.want[i] {
				t.Errorf("[%s] %s %s caller=%s: status %d, chceme %d (telo=%s)",
					c.name, c.method, c.path, cr.name, rec.Code, c.want[i], rec.Body.String())
				continue
			}
			// kontraktné hlavičky/telo podľa typu odpovede
			switch {
			case c.layer0:
				// exempt: overíme že auth NEnaskočil (žiadna výzva ani required_role)
				if rec.Header().Get(wwwAuthenticateHeader) != "" {
					t.Errorf("[%s] layer0 %s %s nesmie niesť WWW-Authenticate", c.name, c.method, c.path)
				}
			case c.planned:
				// 404 pre každého identicky = dôkaz že chi 404 pred middleware;
				// žiadna auth evaluácia (ani 401 pre žiadny token).
				if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
					t.Errorf("[%s] planned %s %s: neočakávaná auth odpoveď %d (chi 404 musí predchádzať middleware)",
						c.name, c.method, c.path, rec.Code)
				}
			case c.want[i] == http.StatusUnauthorized:
				if c.stream && cr.token {
					// stream: RBAC priechod, chýba lístok → 401 handlera BEZ výzvy
					if rec.Header().Get(wwwAuthenticateHeader) != "" {
						t.Errorf("[%s] stream 401 (caller=%s, chýba lístok) nesmie niesť WWW-Authenticate",
							c.name, cr.name)
					}
				} else {
					// auth-401 (žiadny token): RFC 6750 výzva musí byť prítomná
					if rec.Header().Get(wwwAuthenticateHeader) == "" {
						t.Errorf("[%s] 401 missing token (caller=%s) musí niesť WWW-Authenticate", c.name, cr.name)
					}
				}
			case c.want[i] == http.StatusForbidden:
				// 403: required_role = kanonické meno požadovanej úrovne
				body := decodeProblemMap(t, rec)
				if got := body["required_role"]; got != c.need.String() {
					t.Errorf("[%s] 403 (caller=%s) required_role = %v, chceme %q",
						c.name, cr.name, got, c.need.String())
				}
			}
		}
	}
}

// TestRBACMatrix_RateLimit_Hammer — jedna reprezentatívna bunka: ten istý
// subject hammeruje mutujúci endpoint až po 429 + Retry-After (per-subject
// token bucket, capacity 30, pevný clock ⇒ žiadny refill počas hammeru).
func TestRBACMatrix_RateLimit_Hammer(t *testing.T) {
	s, tokens := newMatrixServer(t)
	authz := bearerPrefix + tokens[hammerRole] // editor subject "subj-rl"
	const target = "/api/v1/flows/prometheus_node_health/acknowledge"

	const capacity = rateLimitCapacity // 30
	for i := 1; i <= int(capacity)+1; i++ {
		rec := doAuth(t, s, http.MethodPost, target, authz)
		if i <= int(capacity) {
			if rec.Code != http.StatusOK {
				t.Fatalf("dážď %d: status %d, chceme 200 (bucket ešte má token), telo=%s",
					i, rec.Code, rec.Body.String())
			}
			continue
		}
		// posledný zásah (31.) musí byť vyčerpaný bucket
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("dážď %d: status %d, chceme 429 (bucket vyčerpaný)", i, rec.Code)
		}
		if ra := rec.Header().Get(retryAfterHeader); ra == "" {
			t.Errorf("429 musí niesť Retry-After")
		}
		body := decodeProblemMap(t, rec)
		if body["title"] == "" {
			t.Errorf("429 problem+json musí niesť title")
		}
	}
}

// TestRBACMatrix_MuteRulePermanentAdminGuard — samostatná bunka matice pre
// trvalé (permanent) mute-rules. Na rozdiel od route-level RBAC (na obyčajné
// vytvorenie stačí editor — riadok editorMutate "create mute-rule" 201 s prázdnym
// telom = permanent=false, zostáva nezmenený) vyžaduje permanent guard admina.
// Táto guard vrstva je handler-level (handleMuteRuleCreate: rule.Permanent &&
// !isAdmin -> 403 required_role=admin), NIE route-level need — preto ju framework
// finalize() nevyjadrí (finalize by tvrdil c.need.String() = LevelEditor), a preto
// je test samostatný, nie ďalší modelovaný riadok v matrixRoutes().
//
// Štyri bunky overujú obe vrstvy naraz:
//   - admin token: permanent guard priechodný -> handler vytvorí -> 201 (AK-1)
//   - editor token: route-level púšťa (LevelEditor), ale handler-level permanent
//     guard vyžaduje admina -> 403 required_role=admin (nie route need "editor")
//   - viewer token: padne už na route-level need LevelEditor (middleware skôr než
//     handler) -> 403 required_role=editor; dôkaz že guard-vrstvy koexistujú
//   - žiadny token: 401 (route-level auth vyžaduje token ešte pred RBAC evaluáciou)
//
// Per-subject rate limiter nie je predmetom: 2-4 požiadavky na distinct subject
// (matrixTokens) sú ďaleko pod kapacitou 30, takže hammer nie je potrebný.
func TestRBACMatrix_MuteRulePermanentAdminGuard(t *testing.T) {
	s, tokens := newMatrixServer(t)
	const target = "/api/v1/config/mute-rules"
	const body = `{"permanent":true}`

	// 1) admin: permanent guard priechodný -> handler vytvorí permanent mute -> 201
	adminRec := postKeyAuthz(t, s, target, body, "", bearerPrefix+tokens[LevelAdmin])
	if adminRec.Code != http.StatusCreated {
		t.Fatalf("admin permanent: status %d, chceme 201 (guard priechodný), telo=%s",
			adminRec.Code, adminRec.Body.String())
	}

	// 2) editor: route-level by editora pustil (need LevelEditor), ale handler-level
	//    permanent guard vyžaduje admina -> 403 required_role=admin. Toto je tá
	//    handler-level špecifičnosť, ktorú finalize() (c.need=LevelEditor) nevidí.
	editorRec := postKeyAuthz(t, s, target, body, "", bearerPrefix+tokens[LevelEditor])
	if editorRec.Code != http.StatusForbidden {
		t.Fatalf("editor permanent: status %d, chceme 403 (handler-level admin guard), telo=%s",
			editorRec.Code, editorRec.Body.String())
	}
	if got := decodeProblemMap(t, editorRec)["required_role"]; got != "admin" {
		t.Errorf("editor permanent: required_role = %v, chceme \"admin\" (handler-level guard)", got)
	}

	// 3) viewer: padne skôr na route-level need LevelEditor (middleware pred handlerom)
	//    -> 403 required_role=editor; guard-vrstvenie: route RBAC pred handler guardom.
	viewerRec := postKeyAuthz(t, s, target, body, "", bearerPrefix+tokens[LevelViewer])
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("viewer permanent: status %d, chceme 403 (route-level need LevelEditor), telo=%s",
			viewerRec.Code, viewerRec.Body.String())
	}
	if got := decodeProblemMap(t, viewerRec)["required_role"]; got != "editor" {
		t.Errorf("viewer permanent: required_role = %v, chceme \"editor\" (route-level need)", got)
	}

	// 4) žiadny token: route-level auth vyžaduje token ešte pred akoukoľvek RBAC
	//    evaluáciou -> 401 (rovnaké pre všetky chránené cesty matice).
	noTokenRec := postKeyAuthz(t, s, target, body, "", "")
	if noTokenRec.Code != http.StatusUnauthorized {
		t.Fatalf("permanent bez tokenu: status %d, chceme 401 (auth pred RBAC), telo=%s",
			noTokenRec.Code, noTokenRec.Body.String())
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#46 requirement S3: /api/v1/admin/audit z planned → adminRead (need LevelAdmin, pass 200) + adminRead konštruktor + WithAuditStore(newFakeAuditStore) v newMatrixServer)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S1: DLQ admin read riadok — adminRead GET /api/v1/admin/dead-letters + WithDeadLetterReader(&fakeDeadLetterRead{}) v newMatrixServer, aby chi registroval route)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: rbac matrix — adminMutate riadok POST /api/v1/admin/dead-letters/{id}/requeue (200 pre admina) + matrixDeadLetterID + WithDeadLetterRequeuer(&fakeDeadLetterRequeue{}) montáž)

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
