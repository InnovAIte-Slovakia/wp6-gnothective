// Pamäť investigácie v GUI detaile — AK-7 (review finding S7).
//
// Overujeme: (1) viewmodel assembly — Payload.Memory = seam riadky (turn/fact/
// evidence ids/full_backed); (2) render sekcie pri prítomných riadkoch (aj pred
// reportom — pracovný stav, nie verdikt); (3) prázdna pamäť ⇒ sekcia sa
// nevykreslí (žiadny layout shift); (4) chyba čítania ⇒ úprimná degradácia
// (200, sekcia absent, jadro detailu ide ďalej); (5) fact text je html/template
// auto-escaped (injektované <script> sa NIKDY nevykreslí ako markup); (6) nová
// sekcia nemá hx-* ani inline JS handlery (AK-7, žiadny escape hatch).
package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

const (
	guiMemEvidenceA = "11111111-1111-4111-8111-111111111111"
	guiMemEvidenceB = "22222222-2222-4222-8222-222222222222"
)

// guiMemoryRows — dva fakty: prvý plne podložený (všetky dôkazy plné), druhý
// čiastočný (jeden bounded) — presne rozdiel, ktorý má badge zobrazovať.
func guiMemoryRows() []MemoryRow {
	return []MemoryRow{
		{Turn: 3, Fact: "loki: error rate spike after deploy", EvidenceIDs: []string{guiMemEvidenceA}, FullBacked: true},
		{Turn: 7, Fact: "deploy 1.42 rolled out at 10:04", EvidenceIDs: []string{guiMemEvidenceA, guiMemEvidenceB}, FullBacked: false},
	}
}

// guiMemorySection — vytiahne renderovaný <section class="memory"> z tela
// stránky (prázdny string = sekcia sa nevykreslila).
func guiMemorySection(t *testing.T, body string) string {
	t.Helper()
	const open = `<section class="memory">`
	start := strings.Index(body, open)
	if start < 0 {
		return ""
	}
	end := strings.Index(body[start:], "</section>")
	if end < 0 {
		t.Fatalf("memory sekcia bez uzatváracieho </section> (telo=%s)", body)
	}
	return body[start : start+end]
}

// (1) viewmodel assembly — seam riadky sa dostanú do Payload.Memory verbatim
// (turn/fact/ids/full_backed), bez straty poradia.
func TestGUIInvestigationMemory_PayloadAssembly(t *testing.T) {
	id := guiTestInvestigationID
	want := guiMemoryRows()
	s, _ := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		mem:  want,
	})
	d, code := s.guiInvestigationDetailPayload(context.Background(), id)
	if code != http.StatusOK {
		t.Fatalf("payload status = %d, očakávame 200", code)
	}
	if len(d.Memory) != len(want) {
		t.Fatalf("Payload.Memory = %d riadkov, očakávame %d", len(d.Memory), len(want))
	}
	for i := range want {
		got := d.Memory[i]
		if got.Turn != want[i].Turn || got.Fact != want[i].Fact ||
			got.FullBacked != want[i].FullBacked || len(got.EvidenceIDs) != len(want[i].EvidenceIDs) {
			t.Fatalf("Payload.Memory[%d] = %+v, očakávame %+v", i, got, want[i])
		}
		for j := range want[i].EvidenceIDs {
			if got.EvidenceIDs[j] != want[i].EvidenceIDs[j] {
				t.Fatalf("Payload.Memory[%d].EvidenceIDs[%d] = %q, očakávame %q",
					i, j, got.EvidenceIDs[j], want[i].EvidenceIDs[j])
			}
		}
	}
}

// (2) render — sekcia s riadkami: turn, fact, evidence id (plný v title),
// full-backed badge aj bounded badge; terminálny report prítomný.
func TestGUIInvestigationMemory_SectionRendered(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		reps: map[string]ReportRow{id: reportRow(id)},
		mem:  guiMemoryRows(),
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	section := guiMemorySection(t, rec.Body.String())
	if section == "" {
		t.Fatalf("memory sekcia sa nevykreslila (telo=%s)", rec.Body.String())
	}
	for _, want := range []string{
		"Investigation memory — what we found and what it rests on",
		"<code>t3</code>", "<code>t7</code>",
		"loki: error rate spike after deploy",
		"deploy 1.42 rolled out at 10:04",
		`<code title="` + guiMemEvidenceA + `">`,
		`<code title="` + guiMemEvidenceB + `">`,
		"✓ full data",
		"⚠ bounded",
		"<th>Fact</th>",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("memory sekcii chýba %q (sekcia=%s)", want, section)
		}
	}
}

// (3) pamäť je pracovný stav — sekcia sa ukáže AJ pred reportom (neteeminál),
// nie je viazaná na terminálny stav.
func TestGUIInvestigationMemory_VisibleBeforeReport(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "investigating")},
		mem:  guiMemoryRows(),
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if guiMemorySection(t, rec.Body.String()) == "" {
		t.Fatalf("memory sekcia sa má vykresliť aj pred reportom (pracovný stav)")
	}
	if !strings.Contains(rec.Body.String(), "Pending - the report is produced") {
		t.Errorf("neteeminál bez reportu: chýba honest 'Pending' placeholder (report ešte neexistuje)")
	}
}

// (4) prázdna pamäť ⇒ sekcia absent (žiadny prázdny box / layout shift).
func TestGUIInvestigationMemory_EmptyNotRendered(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, `<section class="memory">`) {
		t.Errorf("prázdna pamäť: sekcia sa NEMÁ vykresliť")
	}
	if strings.Contains(body, "Investigation memory") {
		t.Errorf("prázdna pamäť: nadpis sekcie sa NEMÁ vykresliť")
	}
}

// (5) chyba čítania pamäte ⇒ úprimná degradácia (200, sekcia absent), jadro
// detailu sa vykreslí naďalej — rovnaká zásada ako hypotézy/dôkazy.
func TestGUIInvestigationMemory_ReadErrorDegrades(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID:   map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		mem:    guiMemoryRows(),
		memErr: errTestRead,
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	if rec.Code != http.StatusOK {
		t.Fatalf("memErr: status = %d, očakávame 200 (jadro ide ďalej), telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, `<section class="memory">`) {
		t.Errorf("memErr: sekcia sa NEMÁ vykresliť pri chybe čítania (úprimná degradácia)")
	}
	if !strings.Contains(body, "Investigation detail") {
		t.Errorf("memErr: jadro detailu sa má vykresliť naďalej")
	}
}

// (6) AK-7 štrukturálna záruka: fact text je auto-escaped html/template — LLM
// free-form text sa NIKDY nevykreslí ako markup (žiadny template.HTML cast).
func TestGUIInvestigationMemory_FactEscaped(t *testing.T) {
	id := guiTestInvestigationID
	const payload = `<script>alert(1)</script>`
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		mem: []MemoryRow{{
			Turn: 2, Fact: payload, EvidenceIDs: []string{guiMemEvidenceA}, FullBacked: true,
		}},
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, payload) {
		t.Errorf("fact text sa vykreslil ako markup — auto-escape zlyhal (telo=%s)", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("fact text nemá escaped formu &lt;script&gt;... (telo=%s)", body)
	}
}

// (7) nová sekcia = plain markup: žiadne hx-* atribúty, žiadny inline JS
// (onclick/onload), žiadny <script>. AK-7 non-goal.
func TestGUIInvestigationMemory_NoHxOrInlineJS(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		mem:  guiMemoryRows(),
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	section := guiMemorySection(t, rec.Body.String())
	if section == "" {
		t.Fatalf("memory sekcia sa nevykreslila")
	}
	for _, forbidden := range []string{"hx-", "onclick=", "onload=", "onerror=", "<script"} {
		if strings.Contains(section, forbidden) {
			t.Errorf("memory sekcia obsahuje zakázaný token %q (AK-7: žiadne hx-*/inline JS)", forbidden)
		}
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
