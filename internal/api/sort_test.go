// Testy parametra ?sort= (S7, requirement).
//
// Dve roviny ako pri kurzore: parser (čistá funkcia, tabuľka vstupov) a
// kontrakt (čo vidí agent — 400 s hintom menujúcim povolené hodnoty, poradie
// položiek, súhra s filtrom a s odtlačkom kurzora).
//
// Determinizmus je časť kontraktu, nie detail: poradie pri zhodnej lowercase
// miere mena musí byť stabilitné aj v zostupnom smere, inak sa keyset
// stránkovanie mení medzi stranami a agent vidí duplikáty.
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ---- parser (čistá funkcia) ------------------------------------------------

func TestParseSortTable(t *testing.T) {
	allowed := []string{"name", "first_seen_at"}
	cases := []struct {
		name    string
		raw     string
		want    SortParam
		wantErr error
	}{
		{name: "prázdny = defaulta prvého poľa vzostupne", raw: "", want: SortParam{Field: "name"}},
		{name: "biely znak okolo = tiež defaulta", raw: "   ", want: SortParam{Field: "name"}},
		{name: "explicitné pole", raw: "name", want: SortParam{Field: "name"}},
		{name: "druhé povolené pole", raw: "first_seen_at", want: SortParam{Field: "first_seen_at"}},
		{name: "zostupne prefixom", raw: "-name", want: SortParam{Field: "name", Desc: true}},
		{name: "zostupne s bielymi znakmi", raw: "  -first_seen_at ", want: SortParam{Field: "first_seen_at", Desc: true}},
		{name: "mimo whitelistu", raw: "events", wantErr: ErrSortUnknownField},
		{name: "veľkosť písmen nie je tolerovaná", raw: "NAME", wantErr: ErrSortUnknownField},
		{name: "len prefix bez poľa", raw: "-", wantErr: ErrSortUnknownField},
		{name: "dvojitý prefix", raw: "--name", wantErr: ErrSortUnknownField},
		{name: "plus prefix nie je kontrakt", raw: "+name", wantErr: ErrSortUnknownField},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseSort(c.raw, allowed)
			if c.wantErr != nil {
				if err == nil {
					t.Fatalf("ParseSort(%q) = %+v, očakávam chybu %v", c.raw, got, c.wantErr)
				}
				if !strings.Contains(err.Error(), c.wantErr.Error()) {
					t.Errorf("ParseSort(%q) chyba = %v, očakávam %v", c.raw, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSort(%q) = %v, očakávam %+v", c.raw, err, c.want)
			}
			if got != c.want {
				t.Errorf("ParseSort(%q) = %+v, očakávam %+v", c.raw, got, c.want)
			}
		})
	}
}

// Handler bez deklarovaných polí je programová chyba montáže, nie vstup:
// musí byť na to samostatný sentinel (inak by hint bol prázdny zoznam).
func TestParseSortWithoutAllowedFieldsIsWiringError(t *testing.T) {
	_, err := ParseSort("", nil)
	if err == nil {
		t.Fatal("allowed = nil musí byť chyba (žiadna defaulta nie je definovaná)")
	}
	if !strings.Contains(err.Error(), ErrSortNoFields.Error()) {
		t.Errorf("chyba = %v, očakávam ErrSortNoFields", err)
	}
}

func TestSortCanonicalAndHint(t *testing.T) {
	if got := (SortParam{Field: "name"}).Canonical(); got != "name" {
		t.Errorf("Canonical(asc) = %q, očakávam name", got)
	}
	if got := (SortParam{Field: "name", Desc: true}).Canonical(); got != "-name" {
		t.Errorf("Canonical(desc) = %q, očakávam -name", got)
	}
	hint := SortHint([]string{"name", "first_seen_at"})
	for _, want := range []string{"name", "-name", "first_seen_at", "-first_seen_at", "descending"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint %q neobsahuje %q (agent sa musí opraviť sám)", hint, want)
		}
	}
}

// ---- kontraktová rovina: handler ------------------------------------------

// caseVariantInventory — dve mená s tou istou lowercase mierou: presne ten
// prípad, kde o poradí rozhoduje iba bytový tie-break.
func caseVariantInventory() *fakeInventory {
	return &fakeInventory{recs: []domain.FlowRecord{
		{Name: "Alpha_flow", State: domain.FlowOn},
		{Name: "alpha_flow", State: domain.FlowOff},
	}}
}

// Defaulta (bez parametra) = name ASC; -name = obrátené poradie. Poradie je
// súčasť kontraktu, preto sa overuje na menách, nie na počte položiek.
func TestFlowsSortAppliesOrder(t *testing.T) {
	srv := signedServer(t)

	wantAsc := []string{"alpha_silent_flow", "prometheus_litellm_failed_requests", "prometheus_node_health"}
	assertNames(t, itemNames(t, do(t, srv, http.MethodGet, "/api/v1/flows")), wantAsc, "defaulta (bez sort)")
	assertNames(t, itemNames(t, do(t, srv, http.MethodGet, "/api/v1/flows?sort=-name")), reverse(wantAsc), "sort=-name")
	assertNames(t, itemNames(t, do(t, srv, http.MethodGet, "/api/v1/flows?sort=name")), wantAsc, "sort=name (explicitná defaulta)")
}

// Neznáme pole = 400 s hintom, ktorý MENUJE povolené hodnoty (LLM self-repair
// konvencia §2.7.2). Tichá defaulta by bola klamlivá spokojnosť.
func TestFlowsSortUnknownFieldIs400WithAllowedList(t *testing.T) {
	rec := do(t, signedServer(t), http.MethodGet, "/api/v1/flows?sort=events")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400", rec.Code)
	}
	doc := decodeProblem(t, rec)
	wantFieldError(t, doc, "sort")
	hint := doc.Errors[0].Hint
	if !strings.Contains(hint, "name") || !strings.Contains(hint, "-name") {
		t.Errorf("hint = %q, očakávam menovité povolené hodnoty (name, -name)", hint)
	}
}

// Zoradenie sa musí uplatniť aj na stránkovaní, aj v kombinácii s filtrom:
// kurzor je keyset nad ZORADENÝM zoznamom, nie nad defaultným.
func TestFlowsSortWithFilterAndPaging(t *testing.T) {
	srv := signedServer(t)

	filtered := itemNames(t, do(t, srv, http.MethodGet, "/api/v1/flows?sort=-name&category=prometheus"))
	assertNames(t, filtered, []string{"prometheus_node_health", "prometheus_litellm_failed_requests"},
		"sort=-name + category=prometheus")

	// Stránkovanie v zostupnom smere: prvá strana + kurzor → zvyšok,
	// poradie klesá, posledná strana už kurzor nemá.
	p1 := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?sort=-name&limit=2"))
	assertNames(t, namesOf(t, p1),
		[]string{"prometheus_node_health", "prometheus_litellm_failed_requests"}, "strana 1 (desc)")

	next, ok := p1["next_cursor"].(string)
	if !ok || next == "" {
		t.Fatalf("next_cursor = %v, očakávam kurzor (desc stránkovanie)", p1["next_cursor"])
	}
	p2 := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?sort=-name&limit=2&cursor="+next))
	assertNames(t, namesOf(t, p2), []string{"alpha_silent_flow"}, "strana 2 (desc)")
	if p2["next_cursor"] != nil {
		t.Errorf("posledná strana (desc) má next_cursor = %v, očakávam null", p2["next_cursor"])
	}
}

// Sort je súčasť odtlačku: ten istý kurzor po zmene zoradenia
// musí padnúť, lebo kľúčová pozícia znamená v zostupnom smere opak.
func TestFlowsSortChangeInvalidatesCursor(t *testing.T) {
	srv := signedServer(t)

	p1 := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?limit=2"))
	next := p1["next_cursor"].(string)

	rec := do(t, srv, http.MethodGet, "/api/v1/flows?limit=2&sort=-name&cursor="+next)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zmena sortu so starým kurzorom = %d, očakávam 400", rec.Code)
	}
	doc := decodeProblem(t, rec)
	wantFieldError(t, doc, "cursor")
	if !strings.Contains(doc.Errors[0].Hint, "filters/sort changed") {
		t.Errorf("hint = %q, očakávam poukaz na zmenu filter/sort a restart stránkovania", doc.Errors[0].Hint)
	}
}

// Determinizmus pri zhodnej lowercase miere: asc => bajtovo väčšie meno až po
// menšom, desc => presne obrátene. Zároveň dôkaz, že zostupné zoradenie
// nepoužilo zlú komparáciu (inak by tieto dve mená splývali).
func TestFlowsSortDeterministicOnCaseTie(t *testing.T) {
	srv := newServerWith(caseVariantInventory())

	assertNames(t, itemNames(t, do(t, srv, http.MethodGet, "/api/v1/flows")),
		[]string{"Alpha_flow", "alpha_flow"}, "asc tie-break")
	assertNames(t, itemNames(t, do(t, srv, http.MethodGet, "/api/v1/flows?sort=-name")),
		[]string{"alpha_flow", "Alpha_flow"}, "desc tie-break (obrat)")
}

// buildFlowPage priamo: zostupná kľúčová komparácia musí pokračovať ZA
// kurzorom v smere klesania a `last` musí byť pozícia posledného vráteného.
func TestBuildFlowPageDescendingKeyset(t *testing.T) {
	all := newServerWith(caseVariantInventory()).mergeFlows()

	// asc: po pozícii „alpha_flow" už nič nie je — obe mená sú na hranici
	// (lowercase porovnanie), teda kľúčová komparácia ich vylúči.
	items, total, last := buildFlowPage(all, 10, "", nil, "alpha_flow", SortParam{Field: "name"})
	if total != 0 || len(items) != 0 || last != "" {
		t.Errorf("asc po kurzore = (%d položiek, total %d, last %q), očakávam prázdno", len(items), total, last)
	}

	// desc: tou istou komparáciou obrátene — opäť prázdno (tá istá hranica).
	items, total, last = buildFlowPage(all, 10, "", nil, "alpha_flow", SortParam{Field: "name", Desc: true})
	if total != 0 || len(items) != 0 || last != "" {
		t.Errorf("desc po kurzore = (%d položiek, total %d, last %q), očakávam prázdno", len(items), total, last)
	}

	// Bez kurzora: desc vráti obrátené poradie a last je kanonická pozícia.
	items, total, last = buildFlowPage(all, 1, "", nil, "", SortParam{Field: "name", Desc: true})
	if total != 2 || len(items) != 1 {
		t.Fatalf("desc prvá strana = %d/%d, očakávam 1 položku z 2", len(items), total)
	}
	if items[0].Name != "alpha_flow" || last != "alpha_flow" {
		t.Errorf("desc prvá položka = %q, last = %q, očakávam alpha_flow/alpha_flow", items[0].Name, last)
	}
}

// ---- pomôcky ---------------------------------------------------------------

// itemNames — mená položiek z odpovede (poradie je to, čo sa testuje).
func itemNames(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	return namesOf(t, decodeEnvelope(t, rec))
}

// namesOf — mená z rozbalenej obálky, v tom poradí, ako vyšli z JSON.
func namesOf(t *testing.T, env map[string]any) []string {
	t.Helper()
	items := envelopeItems(t, env)
	out := make([]string, 0, len(items))
	for _, it := range items {
		name, ok := it.(map[string]any)["name"].(string)
		if !ok {
			t.Fatalf("položka bez reťazcového poľa name: %v", it)
		}
		out = append(out, name)
	}
	return out
}

func reverse(in []string) []string {
	out := make([]string, 0, len(in))
	for i := len(in) - 1; i >= 0; i-- {
		out = append(out, in[i])
	}
	return out
}

func assertNames(t *testing.T, got, want []string, why string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: poradie = %v, očakávam %v", why, got, want)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
