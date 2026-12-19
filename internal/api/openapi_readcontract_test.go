// Kontraktove testy STATICKEJ casti OpenAPI dokumenta pre requirement read ops
// (frozen spec D14/D15 — OpenAPI roundtrip).
//
// Meria druhy uhol k readcontract_*_test.go: tie testuju runtime odpovede,
// tento testuje servisovany /openapi.json — ze DEKLARACIA drzi to, co
// handleri v runtime skutocne robia. Parita tela s konštantou je viazana
// v openapi_test.go (TestOpenapiHandlerServesDocument), validnost
// kin-openapi v TestOpenAPIDocumentValidates — tu len read-op kontrakty:
//
//	(a) 12 GET read ops nesie 200.headers.ETag ref + "304" -> NotModified ref
//	(b) NotModified nema klu "content" (304 MUSI mat prazdne telo, RFC 7232)
//	(c) report op: 406 NotAcceptable + 409 Conflict + text/markdown media
//	(d) deklarovane query parametre per op == mnozina, ktoru handleri
//	    skutocne ctu (tabulka nizsie; runtime dukaz: Test*FiltersReachSeam,
//	    TestParseReadLimit, TestStatsDaysParamBounds v readcontract/readapi)
//	(e) StatsResponse/StatsDay/StatsVerifier/StatsQueue required-polia +
//	    pass_rate a backlog_eta volitelne (decision record R1/R6)
//	(f) 9 read ops s permissive "schema": {} — ZAMERNE, ucelovo pripnute
//
// Parse: map[string]any z tela servovaneho /openapi.json (encoding/json),
// nie kin-openapi struktury — testujeme JSON tak, ako ho konzument vidi.
package api

import (
	"encoding/json"
	"net/http"
	"sort"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ocReadGetPaths je 12 GET read ops requirement (frozen spec D1-D12).
// Poradie je citatelne: 2 anomalies, 3 problems+detail+occurrences,
// 2 investigations+report, 2 flows, acks, stats.
var ocReadGetPaths = []string{
	"/api/v1/anomalies",
	"/api/v1/anomalies/{id}",
	"/api/v1/problems",
	"/api/v1/problems/{id}",
	"/api/v1/problems/{id}/occurrences",
	"/api/v1/investigations",
	"/api/v1/investigations/{id}",
	"/api/v1/investigations/{id}/report",
	"/api/v1/flows",
	"/api/v1/flows/{name}",
	"/api/v1/acknowledgements",
	"/api/v1/stats",
}

// ocServedDoc stiahne a parse-ne servisovany /openapi.json. BYTES-parita s
// konštantou openapiSpec je dokazana v openapi_test.go, preto servisovane
// telo je validny predmet testovania (konzument dostava presne toto).
func ocServedDoc(t *testing.T) map[string]any {
	t.Helper()
	s := NewServer(domain.Config{Version: "test"})
	rec := do(t, s, http.MethodGet, "/openapi.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d, chceme 200", rec.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("servovany dokument nie je JSON: %v", err)
	}
	return doc
}

// ocGetOp vrati map operacie GET pre cestu; fatal na akejkolvek chybajucej
// vrstve — test potom nesklze na nil-map porovnavani.
func ocGetOp(t *testing.T, doc map[string]any, path string) map[string]any {
	t.Helper()
	paths, _ := doc["paths"].(map[string]any)
	item, ok := paths[path].(map[string]any)
	if !ok {
		t.Fatalf("cesta %q nie je v dokumente", path)
	}
	op, ok := item["get"].(map[string]any)
	if !ok {
		t.Fatalf("%s: chýba operácia GET", path)
	}
	return op
}

// ocResponses map odpovedi GET operacie.
func ocResponses(t *testing.T, doc map[string]any, path string) map[string]any {
	t.Helper()
	resp, _ := ocGetOp(t, doc, path)["responses"].(map[string]any)
	if resp == nil {
		t.Fatalf("%s: operacia bez responses", path)
	}
	return resp
}

// ocRefRet na hodnote response/header polozky vracia jej $ref, inak fatal.
// Kontext (kde sa na ref sa) ide do parametra what pre citatelny fatal.
func ocRefRef(t *testing.T, v any, what string) string {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: hodnota %T, chceme objekt s $ref", what, v)
	}
	ref, ok := m["$ref"].(string)
	if !ok || ref == "" {
		t.Fatalf("%s: chýba $ref (hodnota %v)", what, m)
	}
	return ref
}

// ocParamNames zozbiera MENA query parametrov operacie: inline
// (in=query pouzije name) aj $ref na components/parameters (Limit, Cursor,
// Sort) sa resolve-nu na ich name. Path parametre sa ZAMERNE vynechavaju —
// test (d) meria query mnozinu. Vystup zoradeny pre porovnanie.
func ocParamNames(t *testing.T, doc map[string]any, op map[string]any) []string {
	t.Helper()
	comps, _ := doc["components"].(map[string]any)
	compParams, _ := comps["parameters"].(map[string]any)
	var names []string
	params, _ := op["parameters"].([]any)
	for _, p := range params {
		m, ok := p.(map[string]any)
		if !ok {
			t.Fatalf("parameter %T, chceme objekt", p)
		}
		if ref, isRef := m["$ref"].(string); isRef {
			key := refComponentKey(t, ref, "components/parameters")
			cp, ok := compParams[key].(map[string]any)
			if !ok {
				t.Fatalf("components.parameters.%s neexistuje", key)
			}
			name, _ := cp["name"].(string)
			if name == "" {
				t.Fatalf("components.parameters.%s bez name", key)
			}
			names = append(names, name)
			continue
		}
		if in, _ := m["in"].(string); in == "query" {
			name, _ := m["name"].(string)
			if name == "" {
				t.Fatal("inline query parameter bez name")
			}
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// refComponentKey "…"#/components/parameters/Limit" -> "Limit" s kontrolou
// ocakavaneho prefixu (aby zly ref niekde inde nesplaval test).
func refComponentKey(t *testing.T, ref, wantPrefix string) string {
	t.Helper()
	const prefix = "#/" + "components/"
	if len(ref) <= len(prefix) || ref[:len(prefix)] != prefix {
		t.Fatalf("$ref %q nezacina %q", ref, prefix)
	}
	rest := ref[len(prefix):]
	want := wantPrefix[len("components/"):] + "/"
	if len(rest) <= len(want) || rest[:len(want)] != want {
		t.Fatalf("$ref %q nie je z %s", ref, wantPrefix)
	}
	return rest[len(want):]
}

// ocSetEq porovna dve mnoziny ako sety (obe volajuci dodavaju zoradene).
func ocSetEq(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// (a) ETag hlavicka + 304 ref na vsetkych 12 GET read ops — D13/Veta
// "ETag present on ALL 12". Testuje DEKLARACIU; runtime spravy meria
// TestReadContractETagOnEveryGetOp.
func TestOpenAPIReadContractETagAndNotModifiedOnAllTwelveGetOps(t *testing.T) {
	doc := ocServedDoc(t)
	if len(ocReadGetPaths) != 12 {
		t.Fatalf("tabulka ma %d cest, ocakavame 12", len(ocReadGetPaths))
	}
	for _, path := range ocReadGetPaths {
		resp := ocResponses(t, doc, path)

		r200, ok := resp["200"].(map[string]any)
		if !ok {
			t.Errorf("%s: chýba odpoved 200", path)
			continue
		}
		hdrs, _ := r200["headers"].(map[string]any)
		etag, ok := hdrs["ETag"]
		if !ok {
			t.Errorf("%s: 200.headers.ETag chýba", path)
		} else if ref := ocRefRef(t, etag, path+" 200.headers.ETag"); ref != "#/components/headers/ETag" {
			t.Errorf("%s: ETag ref = %q, chceme #/components/headers/ETag", path, ref)
		}

		r304, ok := resp["304"]
		if !ok {
			t.Errorf("%s: chýba odpoved 304", path)
			continue
		}
		if ref := ocRefRef(t, r304, path+" 304"); ref != "#/components/responses/NotModified" {
			t.Errorf("%s: 304 ref = %q, chceme #/components/responses/NotModified", path, ref)
		}
	}
}

// (b) NotModified komponent: ZIADNY klu "content" (304 ma byt bez tela,
// RFC 7232 + writeNotModified to tak drzi) a ETag hlavičku OPAKUJE.
func TestOpenAPINotModifiedComponentHasNoContent(t *testing.T) {
	doc := ocServedDoc(t)
	resps, _ := doc["components"].(map[string]any)["responses"].(map[string]any)
	nm, ok := resps["NotModified"].(map[string]any)
	if !ok {
		t.Fatal("components.responses.NotModified neexistuje")
	}
	if _, has := nm["content"]; has {
		t.Error(`NotModified obsahuje klu "content" — 304 MUSI mat prazdne telo`)
	}
	hdrs, _ := nm["headers"].(map[string]any)
	etag, ok := hdrs["ETag"]
	if !ok {
		t.Fatal("NotModified neopakuje hlavičku ETag")
	}
	if ref := ocRefRef(t, etag, "NotModified.headers.ETag"); ref != "#/components/headers/ETag" {
		t.Errorf("NotModified.headers.ETag ref = %q", ref)
	}
}

// (c) report op (D8, decision record R5): 406 NotAcceptable ref, 409 Conflict
// ref (existujuca investigacia bez reportu) a 200 nesie obe media —
// application/json + text/markdown (string schema).
func TestOpenAPIReportOpNegotiationContract(t *testing.T) {
	const path = "/api/v1/investigations/{id}/report"
	doc := ocServedDoc(t)
	resp := ocResponses(t, doc, path)

	if ref := ocRefRef(t, resp["406"], "report 406"); ref != "#/components/responses/NotAcceptable" {
		t.Errorf("406 ref = %q, chceme #/components/responses/NotAcceptable", ref)
	}
	if ref := ocRefRef(t, resp["409"], "report 409"); ref != "#/components/responses/Conflict" {
		t.Errorf("409 ref = %q, chceme #/components/responses/Conflict", ref)
	}

	r200, _ := resp["200"].(map[string]any)
	content, _ := r200["content"].(map[string]any)
	for _, media := range []string{"application/json", "text/markdown"} {
		if _, ok := content[media].(map[string]any); !ok {
			t.Errorf("report 200.content postráda %q", media)
		}
	}
	md, _ := content["text/markdown"].(map[string]any)
	mdSchema, _ := md["schema"].(map[string]any)
	if typ, _ := mdSchema["type"].(string); typ != "string" {
		t.Errorf("text/markdown schema.type = %v, chceme string", mdSchema["type"])
	}

	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	if _, ok := schemas["Problem"].(map[string]any); !ok {
		t.Error("components.schemas.Problem neexistuje (406/409 na ne ukazuju)")
	}
}

// ocHandlerHonoredQueryParams je TABULKA handlerom skutocne citanych query
// parametrov. Puvod: zdrojovy kod readhandlers.go/flows.go + runtime
// dukazy (TestAnomaliesListFiltersReachSeam, TestProblemsListFiltersReachSeam,
// TestInvestigationsListFiltersReachSeam, TestAcknowledgementsKindFilterAndValidation,
// TestAcknowledgementsExpiresBeforeIsStrict, TestFlowsListFilters,
// TestStatsDaysParamBounds, TestParseReadLimit). Detail ops maju prazdnu
// mnozinu — ctu iba path parameter (a report Accept hlavičku, nie query).
//
// Explicitne negative: anomalies/occurrences/investigations/acks a stats
// NIE MAJU sort — zoradenie je fixne (ts DESC / ts ASC / id DESC /
// expires_at ASC / dni kronologicky; presne to drzi tuto mnozinu parametrov.
var ocHandlerHonoredQueryParams = map[string][]string{
	"/api/v1/anomalies":                  {"cursor", "flow", "level", "limit", "since", "until"},
	"/api/v1/anomalies/{id}":             {},
	"/api/v1/problems":                   {"cursor", "entity_host", "entity_ip", "flow", "limit", "priority", "since", "sort", "state"},
	"/api/v1/problems/{id}":              {},
	"/api/v1/problems/{id}/occurrences":  {"cursor", "limit"},
	"/api/v1/investigations":             {"cursor", "limit", "problem_id", "since", "state", "verdict"},
	"/api/v1/investigations/{id}":        {},
	"/api/v1/investigations/{id}/report": {},
	"/api/v1/flows":                      {"category", "cursor", "limit", "muted", "sort"},
	"/api/v1/flows/{name}":               {},
	"/api/v1/acknowledgements":           {"cursor", "expires_before", "kind", "limit"},
	"/api/v1/stats":                      {"days"},
}

// (d) deklaracia == implikacia: mnozina query parametrov v dokumente sa
// rovna handlerom-honored mnozine EXAKTNE (ani navic, ani menej) —
// OpenAPI je kontrakt, nie dekoracia. $ref na Limit/Cursor/Sort sa
// resolve-nu, path parametre sa nevztahuju.
func TestOpenAPIReadOpQueryParamsMatchHandlers(t *testing.T) {
	doc := ocServedDoc(t)
	for _, path := range ocReadGetPaths {
		op := ocGetOp(t, doc, path)
		got := ocParamNames(t, doc, op)
		want := append([]string{}, ocHandlerHonoredQueryParams[path]...)
		sort.Strings(want)
		if !ocSetEq(got, want) {
			t.Errorf("%s: deklarovane query parametre %v, handleri ctu %v", path, got, want)
		}
	}
}

// ocSchemaObj vrati components.schemas[name] ako map; fatal ak chýba.
func ocSchemaObj(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	s, ok := schemas[name].(map[string]any)
	if !ok {
		t.Fatalf("components.schemas.%s neexistuje", name)
	}
	return s
}

// ocWantRequired asserting the schema's required list is exactly the want
// set (order-insensitive). Exactness, not superset: a silently-required
// extra would break clients, a dropped one would lie about nullability.
func ocWantRequired(t *testing.T, schema map[string]any, name string, want ...string) {
	t.Helper()
	raw, _ := schema["required"].([]any)
	got := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("schemas.%s required: %T, chceme string", name, v)
		}
		got = append(got, s)
	}
	sort.Strings(got)
	wantSorted := append([]string{}, want...)
	sort.Strings(wantSorted)
	if !ocSetEq(got, wantSorted) {
		t.Errorf("schemas.%s required = %v, chceme %v", name, got, wantSorted)
	}
}

// ocWantOptional: klu je v properties, NIE je v required (volitelne pole).
func ocWantOptional(t *testing.T, schema map[string]any, name, prop string) {
	t.Helper()
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props[prop]; !ok {
		t.Errorf("schemas.%s: properties postráda %q", name, prop)
	}
	raw, _ := schema["required"].([]any)
	for _, v := range raw {
		if s, _ := v.(string); s == prop {
			t.Errorf("schemas.%s: %q je v required, pritom ma byt volitelne", name, prop)
		}
	}
}

// (e) Stats schema (D12 AUTHORED, decision record R1/R6): required-polia
// su invarianty odpovede, pass_rate a backlog_eta su VYNECHANIA kym
// domena nedefinuje pass-hodnoty / kym fronta nedohrnutele nerastie.
// getStats tiez viaze 200 na $ref StatsResponse (nie permissive {}).
func TestOpenAPIStatsSchemasRequiredAndOptional(t *testing.T) {
	doc := ocServedDoc(t)

	resp := ocResponses(t, doc, "/api/v1/stats")
	r200, _ := resp["200"].(map[string]any)
	content, _ := r200["content"].(map[string]any)
	appJSON, _ := content["application/json"].(map[string]any)
	sch, _ := appJSON["schema"].(map[string]any)
	if ref, _ := sch["$ref"].(string); ref != "#/components/schemas/StatsResponse" {
		t.Fatalf("stats 200 schema = %v, chceme $ref StatsResponse", sch)
	}

	ocWantRequired(t, ocSchemaObj(t, doc, "StatsResponse"), "StatsResponse",
		"window_from", "window_to", "days", "queue")
	ocWantRequired(t, ocSchemaObj(t, doc, "StatsDay"), "StatsDay",
		"day", "new_problems", "verdicts", "verifier", "investigations_finished", "token_cost")
	ocWantRequired(t, ocSchemaObj(t, doc, "StatsVerifier"), "StatsVerifier",
		"reports_total", "reports_verified", "reports_passed")
	ocWantOptional(t, ocSchemaObj(t, doc, "StatsVerifier"), "StatsVerifier", "pass_rate")
	ocWantRequired(t, ocSchemaObj(t, doc, "StatsQueue"), "StatsQueue",
		"depth", "concurrency_limit", "throughput_per_hour", "arrival_rate_per_hour")
	ocWantOptional(t, ocSchemaObj(t, doc, "StatsQueue"), "StatsQueue", "backlog_eta")
}

// ocPermissiveSchemaPaths: 9 read ops, ktorych 200 application/json schema
// je vedome permissive {} (prazdny objekt).
//
// ZAMERNE (ORCHESTRATOR DECISION, binding): frozen spec D14 ukladá pre
// requirement IBA autorstvo Stats schémy a pridanie ETag/304 hlavičiek
// autorstvo DTO schém pre zvyšných 9 read ops nie je súčasťou zadania.
// Permissive {} je pravdivá deklarácia (server nesľubuje žiadnu validáciu
// navyše) a drží kin-openapi invarianty (FCT-2026-0055). Pin nutný, aby
// zavedenie schém v budúcom tasku (schema-tightening) bolo ZMENOU tohto
// testu, nie tichým driftom dokumentu.
// OUT_OF_SCOPE_FINDING: schema-tightening = budúci task, poznámka pre
// S5 issue comment.
var ocPermissiveSchemaPaths = []string{
	"/api/v1/anomalies",
	"/api/v1/anomalies/{id}",
	"/api/v1/problems",
	"/api/v1/problems/{id}",
	"/api/v1/problems/{id}/occurrences",
	"/api/v1/investigations",
	"/api/v1/investigations/{id}",
	"/api/v1/investigations/{id}/report",
	"/api/v1/acknowledgements",
}

// oc200SchemaJSON vracia schema 200.content["application/json"]; ok=false
// ak media alebo schema chýbaju.
func oc200SchemaJSON(t *testing.T, doc map[string]any, path string) (map[string]any, bool) {
	t.Helper()
	resp := ocResponses(t, doc, path)
	r200, ok := resp["200"].(map[string]any)
	if !ok {
		return nil, false
	}
	content, _ := r200["content"].(map[string]any)
	appJSON, ok := content["application/json"].(map[string]any)
	if !ok {
		return nil, false
	}
	sch, ok := appJSON["schema"].(map[string]any)
	return sch, ok
}

// (f) permissive {} pin: presne 9 read ops ma prazdnu json schému a
// zvysne 3 (flows list/detail, stats) viazu na $ref — mnozina je
// uzemena na presne 9, aby pribudnutie dalsej permissive schémy nie bolo
// bez zmeny tohto testu.
func TestOpenAPIPermissiveSchemasPinnedIntentional(t *testing.T) {
	doc := ocServedDoc(t)

	refOps := map[string]string{
		"/api/v1/flows":        "#/components/schemas/FlowListEnvelope",
		"/api/v1/flows/{name}": "#/components/schemas/FlowItem",
		"/api/v1/stats":        "#/components/schemas/StatsResponse",
	}
	permissive := make(map[string]bool)
	for _, path := range ocReadGetPaths {
		sch, ok := oc200SchemaJSON(t, doc, path)
		if !ok {
			t.Errorf("%s: 200.content[application/json].schema neexistuje", path)
			continue
		}
		if ref, isRef := sch["$ref"].(string); isRef {
			want, known := refOps[path]
			if !known {
				t.Errorf("%s: prekvapivy $ref %q (nie je v 9-permissive tabulke)", path, ref)
				continue
			}
			if ref != want {
				t.Errorf("%s: $ref = %q, chceme %q", path, ref, want)
			}
			continue
		}
		if len(sch) == 0 {
			permissive[path] = true
			continue
		}
		t.Errorf("%s: schema nie je {} ani $ref: %v", path, sch)
	}

	if len(permissive) != len(ocPermissiveSchemaPaths) {
		t.Errorf("permissive ops = %d, chceme %d (pin je na mnozinu, nie na pocitadlo)",
			len(permissive), len(ocPermissiveSchemaPaths))
	}
	for _, path := range ocPermissiveSchemaPaths {
		if !permissive[path] {
			t.Errorf("%s: ocakavame permissive {} schema (intentional pin), nie je", path)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
