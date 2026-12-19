// Kontraktové testy rozdelenia klastra (requirement frozen-spec S1
// §4.5/§2.7.2).
//
// Rovnaký režim ako actions_test.go / flowack_test.go: api nesmie importovať
// store/core (§4.5), preto testy pracujú s fake ClusterSplitControl
// seamom (api-lokálna chybová slovná zásoba SplitError), nie so skutočnou store
// transakciou. Rozhodovacia logika (Get/RemoveMember/AddMember transakcia,
// dedup BEFORE loop) patrí pod cmd/store testy (S3/S4); tu meriame IBA mapovanie
// seam-výsledok → HTTP + validáciu handlera (handler kontrakt).
//
// TRIE VETVY MONTÁŽE: server bez WithClusterSplitControl (mutačná route sa
// NEREGISTRUJE → 404), server so seamom bez middleware (čistý handler kontrakt)
// aj server so seamom + audit/idem/auth (reťazec protectMutating). Testovať len
// injectovanú vetvu by nechalo defaultnú cestu ujsť do produkcie.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeClusterSplitControl — ClusterSplitControl nad pamäťou. Vracia vopred
// nastavený outcome/chybu a zaznamenáva volania (overenie že handler posunul
// zdroj/cieľ + deduplikovaných členov až do seamu). Rozhodnutie podľa ID
// NEmodeluje skutočnú transakciu — tú kryjú unit testy cmd/store balíka; stub
// len doručí kontraktný výsledok (rovnaký dôvod ako fakeInvestigationActions).
type fakeClusterSplitControl struct {
	out   SplitOutcome
	err   *SplitError
	calls []splitCall
}

// splitCall — zaznamenané volanie seamu (overenie že handler deduplikoval členov
// a posunul kanonické ID až do Split). actor = acting subject doručený do seamu
// (E-03b merged_by stamp; overenie že handler posunul identitu, nie NULL).
type splitCall struct {
	source  string
	target  string
	members []string
	actor   string
}

func (f *fakeClusterSplitControl) Split(_ context.Context, source, target string, members []string, actor string) (SplitOutcome, *SplitError) {
	f.calls = append(f.calls, splitCall{source: source, target: target, members: members, actor: actor})
	return f.out, f.err
}

// splitServer — montáž podľa toho, ktoré seam-y/middleware sú nasadené
// (nil = nenasadené, open parita). clusterSplitCtl je jadro (route sa bez neho
// neregistruje); audit/idem/auth = voliteľné, testujú reťazec protectMutating.
func splitServer(ctl ClusterSplitControl, idem IdempotencyStore, audit AuditStore, auth *Authenticator) *Server {
	var opts []ServerOption
	if ctl != nil {
		opts = append(opts, WithClusterSplitControl(ctl))
	}
	if idem != nil {
		opts = append(opts, WithIdempotencyStore(idem))
	}
	if audit != nil {
		opts = append(opts, WithAuditStore(audit))
	}
	if auth != nil {
		opts = append(opts, WithAuthenticator(auth))
	}
	return NewServer(domain.Config{Version: "test"}, opts...)
}

// splitTarget — kanonická cieľová cesta rozdelenia so zdrojovým {id}.
const splitTarget = "/api/v1/clusters/" + matrixClusterID + "/split"

// ---- handler kontrakt: validácia + mapovanie SplitError → HTTP --------------

func TestHandleClusterSplit(t *testing.T) {
	moved1, moved2 := 1, 2
	oneCall := 1
	zeroCall := 0

	cases := []struct {
		name        string
		path        string
		body        string
		out         SplitOutcome
		splitErr    *SplitError
		wantStatus  int
		wantTitle   string
		wantMoved   *int
		wantMembers []string // nil = neoverovať (handler sa nedostal k seamu)
		wantCalls   *int     // nil = neoverovať počet volaní seamu
	}{
		{
			name:       "prázdne {id} (biely znak) → 400",
			path:       "/api/v1/clusters/%20/split",
			body:       `{"member_instance_ids":["m1"]}`,
			wantStatus: http.StatusBadRequest,
			wantTitle:  invalidClusterID,
			wantCalls:  &zeroCall,
		},
		{
			name:       "prázdne telo → 400 (member_instance_ids required)",
			path:       splitTarget,
			body:       "",
			wantStatus: http.StatusBadRequest,
			wantTitle:  "invalid member_instance_ids",
			wantCalls:  &zeroCall,
		},
		{
			name:       "neúplný JSON → 400 (decodeOptionalJSON)",
			path:       splitTarget,
			body:       `{"member_instance_ids":`,
			wantStatus: http.StatusBadRequest,
			wantTitle:  "invalid body",
			wantCalls:  &zeroCall,
		},
		{
			name:       "neznáme pole → 400 (DisallowUnknownFields)",
			path:       splitTarget,
			body:       `{"member_instance_ids":["m1"],"typo":true}`,
			wantStatus: http.StatusBadRequest,
			wantTitle:  "invalid body",
			wantCalls:  &zeroCall,
		},
		{
			name:        "duplikáty členov → tichá deduplikácia (201 nový klaster)",
			path:        splitTarget,
			body:        `{"member_instance_ids":["m1","m1"," m1 "]}`,
			out:         SplitOutcome{TargetClusterID: "new-1", Moved: 1, SourceRemaining: 4},
			wantStatus:  http.StatusCreated,
			wantMoved:   &moved1,
			wantMembers: []string{"m1"},
			wantCalls:   &oneCall,
		},
		{
			name:        "zdroj neexistuje → 404",
			path:        splitTarget,
			body:        `{"member_instance_ids":["m1"]}`,
			splitErr:    NewSplitSourceNotFound(matrixClusterID),
			wantStatus:  http.StatusNotFound,
			wantTitle:   "source cluster not found",
			wantMembers: []string{"m1"},
			wantCalls:   &oneCall,
		},
		{
			name:        "cieľ neexistuje → 404 (target_cluster_id supplied)",
			path:        splitTarget,
			body:        `{"member_instance_ids":["m1"],"target_cluster_id":"neznamy"}`,
			splitErr:    NewSplitTargetNotFound("neznamy"),
			wantStatus:  http.StatusNotFound,
			wantTitle:   "target cluster not found",
			wantMembers: []string{"m1"},
			wantCalls:   &oneCall,
		},
		{
			name:        "člen nie je v zdroji → 409",
			path:        splitTarget,
			body:        `{"member_instance_ids":["cudzí"]}`,
			splitErr:    NewSplitMemberNotInSource("cudzí"),
			wantStatus:  http.StatusConflict,
			wantTitle:   "member not in source",
			wantMembers: []string{"cudzí"},
			wantCalls:   &oneCall,
		},
		{
			name:        "perzistenčná chyba → 500 (detail skrytý)",
			path:        splitTarget,
			body:        `{"member_instance_ids":["m1"]}`,
			splitErr:    NewSplitInternal(),
			wantStatus:  http.StatusInternalServerError,
			wantTitle:   "internal error",
			wantMembers: []string{"m1"},
			wantCalls:   &oneCall,
		},
		{
			name:        "daný cieľ → 200 (existujúci klaster, nie nový)",
			path:        splitTarget,
			body:        `{"member_instance_ids":["m1","m2"],"target_cluster_id":"cieľ-1"}`,
			out:         SplitOutcome{TargetClusterID: "cieľ-1", Moved: 2, SourceRemaining: 3},
			wantStatus:  http.StatusOK,
			wantMoved:   &moved2,
			wantMembers: []string{"m1", "m2"},
			wantCalls:   &oneCall,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClusterSplitControl{out: tc.out, err: tc.splitErr}
			srv := splitServer(f, nil, nil, nil)

			rec := postBody(t, srv, tc.path, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, telo = %s, očakávam %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
			// chybové odpovede: RFC 9457 titulok; úspech: JSON DTO
			if tc.wantStatus >= 400 {
				doc := decodeProblem(t, rec)
				if doc.Title != tc.wantTitle {
					t.Errorf("titulok = %q, očakávam %q", doc.Title, tc.wantTitle)
				}
			}
			// overenie počtu volaní seamu (0 = handler validácia, 1 = seam doručený)
			if tc.wantCalls != nil && len(f.calls) != *tc.wantCalls {
				t.Errorf("volania seamu = %d, očakávam %d", len(f.calls), *tc.wantCalls)
			}
			// overenie že handler posunul deduplikovaných členov + kanonické ID do Split
			if tc.wantMembers != nil {
				if len(f.calls) != 1 {
					t.Fatalf("volania seamu = %d, očakávam 1 (overenie členov)", len(f.calls))
				}
				got := f.calls[0]
				if got.source != matrixClusterID {
					t.Errorf("zdroj = %q, očakávam %q (handler posunul {id})", got.source, matrixClusterID)
				}
				if !equalStrings(got.members, tc.wantMembers) {
					t.Errorf("členovia = %v, očakávam %v (deduplikácia/orezanie zlyhali)", got.members, tc.wantMembers)
				}
			}
			// úspech: overenie vyžarovaného DTO tvaru
			if tc.wantMoved != nil {
				var dto clusterSplitOutcomeDTO
				if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
					t.Fatalf("DTO nie je JSON: %v (%s)", err, rec.Body.String())
				}
				if dto.Moved != *tc.wantMoved {
					t.Errorf("moved = %d, očakávam %d", dto.Moved, *tc.wantMoved)
				}
				if dto.TargetClusterID != tc.out.TargetClusterID {
					t.Errorf("target_cluster_id = %q, očakávam %q", dto.TargetClusterID, tc.out.TargetClusterID)
				}
				if dto.SourceRemaining != tc.out.SourceRemaining {
					t.Errorf("source_remaining = %d, očakávam %d", dto.SourceRemaining, tc.out.SourceRemaining)
				}
			}
		})
	}
}

// equalStrings — porovnanie dvoch reťazcových rezov (pomocník pre member check).
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// 201 vs 200: nový klaster (bez target_cluster_id) = 201, daný cieľ = 200.
// Samostatná bunka dokumentuje status-rozhodovanie handlera (frozen-spec:
// 201 new-cluster, 200 given-target), nie len všeobecný kontrakt.
func TestHandleClusterSplit_StatusNewVsGiven(t *testing.T) {
	srv := splitServer(&fakeClusterSplitControl{out: SplitOutcome{TargetClusterID: "novy"}}, nil, nil, nil)

	// bez target_cluster_id → 201 (vzniká nový klaster)
	rec := postBody(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("nový klaster = %d, očakávam 201, telo = %s", rec.Code, rec.Body.String())
	}
	var dto map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("DTO nie je JSON: %v (%s)", err, rec.Body.String())
	}
	if dto["target_cluster_id"] != "novy" {
		t.Errorf("target_cluster_id = %v, očakávam vygenerované ID nového klastra", dto["target_cluster_id"])
	}

	// s target_cluster_id → 200 (presun do existujúceho)
	rec2 := postBody(t, srv, splitTarget, `{"member_instance_ids":["m1"],"target_cluster_id":"exist"}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("daný cieľ = %d, očakávam 200, telo = %s", rec2.Code, rec2.Body.String())
	}
}

// ---- route prítomnosť (seam kultúra: nil ⇒ route sa NEREGISTRUJE ⇒ 404) -----

// Bez ClusterSplitControl seamu: route vracia chi 404 (nezaregistrovaná) pre
// každého rovnako — žiadna auth evaluácia (rovnaký invariant ako planned cesty
// v rbac_matrix_test a InvestigationActionsRoutes_AbsentWithoutSeam).
func TestClusterSplitRoutes_AbsentWithoutSeam(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"}) // bez WithClusterSplitControl

	rec := postBody(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("split route = %d, očakávam 404 (route nezaregistrovaná bez seamu)", rec.Code)
	}
}

// ---- reťazec protectMutating: auth / idem / audit --------------------------

// 403 required_role: viewer token na editor mutácii → 403 + required_role=editor
// (kanonické meno úrovne, verbatim). Overené cez skutočný auth
// reťazec (newAuthServer vzorka, auth_test.go): RBAC padá SKÔR než handler.
func TestHandleClusterSplit_ForbiddenWithoutEditorRole(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims()
	claims.RealmAccess.Roles = []string{"gnothective:viewer"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	srv := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a),
		WithClusterSplitControl(&fakeClusterSplitControl{out: SplitOutcome{TargetClusterID: "x"}}))
	viewerToken := signRS256(t, k1, claims)

	rec := postKeyAuthz(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`, "", bearerPrefix+viewerToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer split = %d, očakávam 403, telo = %s", rec.Code, rec.Body.String())
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("required_role = %v, očakávam \"editor\" (route-level need LevelEditor)", got)
	}
}

// actor forwarding: manuálny split stampuje acting subject do seamu (E-03b
// merged_by). handler číta identitu z request kontextu rovnako ako handleConfigPut
// (config.go:242: IdentityFrom(r.Context()).Subject → TrimSpace), takže za
// nasadeným authenticatorom + editor rolou je actor = subject tokenu (nie prázdny
// ani NULL). Overené cez skutočný auth reťazec (newTestRSAKey/baseClaims/signRS256,
// auth_test.go), nie injectnutím identity — tak testuje reálny handler mechanizmus.
func TestHandleClusterSplit_ActorForwardedFromIdentity(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims() // Subject = "user-123" (jwt_test.go:35)
	claims.RealmAccess.Roles = []string{"gnothective:editor"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	f := &fakeClusterSplitControl{out: SplitOutcome{TargetClusterID: "novy"}}
	srv := splitServer(f, nil, nil, a) // authenticator nasadený → identita overená

	rec := postKeyAuthz(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`, "",
		bearerPrefix+signRS256(t, k1, claims))
	if rec.Code != http.StatusCreated {
		t.Fatalf("editor split = %d, očakávam 201, telo = %s", rec.Code, rec.Body.String())
	}
	if len(f.calls) != 1 {
		t.Fatalf("volania seamu = %d, očakávam 1 (handler sa dostal k seamu)", len(f.calls))
	}
	// actor = subject overenej identity (user-123), nie prázdny: za auth je identita
	// v kontexte už overená (protectMutating → auth outermost) a handler ju posúva
	// do seamu ako merged_by stamp (config.go:242 precedent, E-03b merged_by).
	if got := f.calls[0].actor; got != "user-123" {
		t.Errorf("actor = %q, očakávam \"user-123\" (subject z IdentityFrom, merged_by stamp)", got)
	}
}

// 409 Idempotency-Key replay: druhý zásah s tým istým kľúčom (in-flight, bez
// Complete) padne v idem SKÔR než handler → 409 + žiadne druhé volanie seamu
// (claim-before-process, rovnaký invariant ako idempotency_test.go).
func TestHandleClusterSplit_IdempotencyReplayIs409(t *testing.T) {
	idem := newFakeIdemStore()
	f := &fakeClusterSplitControl{out: SplitOutcome{TargetClusterID: "novy"}}
	srv := splitServer(f, idem, nil, nil)

	rec1 := postKeyAuthz(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`, "k-1", "")
	if rec1.Code != http.StatusCreated {
		t.Fatalf("prvý split = %d, očakávam 201, telo = %s", rec1.Code, rec1.Body.String())
	}
	rec2 := postKeyAuthz(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`, "k-1", "")
	if rec2.Code != http.StatusConflict {
		t.Fatalf("replay = %d, očakávam 409 (in-flight claim)", rec2.Code)
	}
	wantFieldError(t, decodeProblem(t, rec2), idempotencyKeyHeader)
	// replay 409 = žiadne druhé volanie seamu (idem padá skôr než handler)
	if len(f.calls) != 1 {
		t.Errorf("volania seamu = %d, očakávam 1 (replay nemutuje)", len(f.calls))
	}
}

// 503 audit fail-closed: audit Create zlyhá → 503 + žiadne volanie seamu
// (mutácia sa nevykoná bez auditu, requirement AK, audit_test.go vzorka).
func TestHandleClusterSplit_AuditErrorIs503NoSplit(t *testing.T) {
	audit := newFakeAuditStore()
	audit.createErr = errAuditStore
	f := &fakeClusterSplitControl{out: SplitOutcome{TargetClusterID: "novy"}}
	srv := splitServer(f, nil, audit, nil)

	rec := postBody(t, srv, splitTarget, `{"member_instance_ids":["m1"]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("audit chyba = %d, očakávam 503 (fail-closed), telo = %s", rec.Code, rec.Body.String())
	}
	if doc := decodeProblem(t, rec); doc.Title != "audit store unavailable" {
		t.Errorf("titulok = %q, očakávam audit store unavailable", doc.Title)
	}
	if len(f.calls) != 0 {
		t.Errorf("volania seamu = %d, očakávam 0 (bez auditu sa nerozdeľuje)", len(f.calls))
	}
}

// Oversize telo (> ackBodyLimit, 4 KiB spoločný strop) → 400: bez audit
// middleware je autoritatívny handler-side MaxBytesReader (decodeOptionalJSON),
// nie 413. handler sa nespustí, seam sa nevolá (ISS-1/L1, audit_test.go vzorka).
func TestHandleClusterSplit_OversizeBodyIs400NoSplit(t *testing.T) {
	f := &fakeClusterSplitControl{out: SplitOutcome{TargetClusterID: "novy"}}
	srv := splitServer(f, nil, nil, nil) // bez audit: 400 z handler-side limitu
	oversize := `{"member_instance_ids":["` + strings.Repeat("m", int(ackBodyLimit)+1) + `"]}`

	rec := postBody(t, srv, splitTarget, oversize)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversize = %d, očakávam 400 (handler-side ackBodyLimit), telo = %s", rec.Code, rec.Body.String())
	}
	if doc := decodeProblem(t, rec); doc.Title != "invalid body" {
		t.Errorf("titulok = %q, očakávam invalid body", doc.Title)
	}
	if len(f.calls) != 0 {
		t.Errorf("volania seamu = %d, očakávam 0 (oversize telo handler odmietne skôr)", len(f.calls))
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
