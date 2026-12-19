// GUI report markdown render + verdict block (D7, §5.4).
//
// Overujeme spustiteľnú akceptanciu D7: (1) report markdown sa renderuje
// server-side cez goldmark s GFM rozšírením v bezpečnom profile (DEC-2 v2:
// tabuľky/strikethrough/tasklist/linkify, BEZ WithUnsafe) — raw HTML (<script>)
// ostáva inertná, javascript: URL neutralizovaná, hlavičky/odseky/odkazy/tabuľky
// sa vykreslia sanitizované; (2) verdict chip klasifikácia z
// root_cause_status (RESOLVED/UNRESOLVED/FAILED + css state token); (3)
// confidence → percentá pre šírku baru; (4) celkový verdict-block render v
// detail stránke (chip + confidence bar + vykastrovaný report, žiadny raw <pre>).
// Sieť/netreba: čisté httptest (frozen-spec MUST NOT).
package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// --- guiRenderReportMarkdown (DEC-2: goldmark default profile, bezpečný) ------

// <script> v report markdown musí ostať inertný: goldmark default profile raw
// HTML nevyrenderuje (→ komentár „raw HTML omitted"), nie živý DOM tag.
func TestGUIRenderReportMarkdown_ScriptEscaped(t *testing.T) {
	md := "# Report\n\n<script>alert(1)</script>"
	got := string(guiRenderReportMarkdown(md))
	if strings.Contains(got, "<script>alert(1)</script>") {
		t.Errorf("script sa NEMÁ vykresliť ako živý tag (DEC-2 default profile): got=%q", got)
	}
	if !strings.Contains(got, "raw HTML omitted") {
		t.Errorf("očakávame inertný „raw HTML omitted\" (goldmark default): got=%q", got)
	}
}

// javascript: URL v markdown odkaze: goldmark default profile schému neutralizuje
// na prázdny href (žiadny stored-XSS footgun, DEC-2: default stačí, žiadny extra
// sanitizer dep).
func TestGUIRenderReportMarkdown_JavascriptURLNeutralized(t *testing.T) {
	md := "[x](javascript:alert(1))"
	got := string(guiRenderReportMarkdown(md))
	if strings.Contains(got, "javascript:") {
		t.Errorf("javascript: URL sa NEMÁ objaviť vo vykastrovanom reporte: got=%q", got)
	}
	if !strings.Contains(got, "<a href=\"\"") {
		t.Errorf("očakávame neutralizovaný prázdny href (goldmark default): got=%q", got)
	}
}

// Bežný obsah (hlavička, odsek, bezpečný odkaz) sa vykreslí ako HTML; odkaz so
// bezpečnou https schémou ostane zachovaný.
func TestGUIRenderReportMarkdown_HeadingsParagraphsLinks(t *testing.T) {
	md := "# Root cause\n\nSee [evidence](https://example.com/e1)."
	got := string(guiRenderReportMarkdown(md))
	for _, want := range []string{"<h1>Root cause</h1>", "<p>", `<a href="https://example.com/e1">evidence</a>`} {
		if !strings.Contains(got, want) {
			t.Errorf("očakávame vykastrovaný %q (hlavičky/odseky/odkazy): got=%q", want, got)
		}
	}
}

// GFM tabuľky (DEC-2 v2): markdown tabuľková syntax sa vykreslí ako <table>
// (nie ako obyčajný text) — tým je splnená požiadavka §5.4 na tabuľky
// v reporte. Rozšírenie nemení sanitizačné správanie (overené nižšie).
func TestGUIRenderReportMarkdown_GFMTable(t *testing.T) {
	md := "# Summary\n\n| Stav | Počet |\n| --- | --- |\n| PROVEN | 3 |\n| UNRESOLVED | 1 |"
	got := string(guiRenderReportMarkdown(md))
	if !strings.Contains(got, "<table>") {
		t.Errorf("GFM tabuľka sa NEMÁ zobraziť ako text: očakávame <table>, got=%q", got)
	}
	for _, want := range []string{"<th>Stav</th>", "<th>Počet</th>", "<td>PROVEN</td>", "<td>UNRESOLVED</td>"} {
		if !strings.Contains(got, want) {
			t.Errorf("GFM tabuľka: telu chýba bunka %q, got=%q", want, got)
		}
	}
}

// Raw HTML vo vnútri GFM tabuľkovej bunky ostáva inertné (DEC-2: BEZ WithUnsafe):
// živý <script> tag sa nevykreslí — buď ako „raw HTML omitted" (HTML block), alebo
// escapovaný ako &lt;script&gt; (inline raw HTML v bunke). Obe = bezpečné.
func TestGUIRenderReportMarkdown_GFMTableRawHTMLInert(t *testing.T) {
	md := "| Bunka |\n| --- |\n| <script>alert(1)</script> |"
	got := string(guiRenderReportMarkdown(md))
	if !strings.Contains(got, "<table>") {
		t.Errorf("GFM tabuľka s raw HTML: očakávame <table>, got=%q", got)
	}
	if strings.Contains(got, "<script>alert(1)</script>") {
		t.Errorf("raw HTML v bunke sa NEMÁ vykresliť ako živý tag (DEC-2 default): got=%q", got)
	}
	if !strings.Contains(got, "raw HTML omitted") && !strings.Contains(got, "&lt;script&gt;") {
		t.Errorf("raw HTML v bunke musí byť neutralizovaný (omitted/escapovaný), got=%q", got)
	}
}

// Prázdny / whitespace-only markdown ⇒ prázdne template.HTML (šablóna ukáže
// placeholder).
func TestGUIRenderReportMarkdown_Empty(t *testing.T) {
	if got := string(guiRenderReportMarkdown("")); got != "" {
		t.Errorf("prázdny markdown ⇒ prázdne HTML, got=%q", got)
	}
	if got := string(guiRenderReportMarkdown("   \n  ")); got != "" {
		t.Errorf("whitespace-only markdown ⇒ prázdne HTML, got=%q", got)
	}
}

// --- guiVerdictClassify (D7,  §5.4 chip mapping) ----------------------

// Q8 chip tokeny (C10) — reused v klasifikácii aj v render teste
// (S1192: žiadne duplicitné literály v novom kóde).
const (
	guiStateUnproven    = "unproven"
	guiLabelNeedsDeeper = "NEEDS DEEPER ANALYSIS"
)

func TestGUIVerdictClassify(t *testing.T) {
	cases := []struct {
		status    string
		wantLabel string
		wantState string
	}{
		{"PROVEN", "RESOLVED", "resolved"},
		{"ELIMINATED_ALL", "RESOLVED", "resolved"},
		{"UNRESOLVED", "UNRESOLVED", "unresolved"},
		// Q8 (C10): UNPROVEN = cenný nález — vlastný neutrálny chip
		// ani RESOLVED (nemáme jediného survivora) ani FAILED (nemáme vyvrátenie).
		{"UNPROVEN", guiLabelNeedsDeeper, guiStateUnproven},
		{"unproven", guiLabelNeedsDeeper, guiStateUnproven}, // case-insensitive (normalizeRootCauseStatus)
		// review finding: POTENTIAL_CANDIDATE = rozpoznaný kandidát —
		// vlastný label + vlastný neutrálny token, NIE default FAILED.
		{"POTENTIAL_CANDIDATE", "POTENTIAL CANDIDATE", "potential-candidate"},
		{"potential_candidate", "POTENTIAL CANDIDATE", "potential-candidate"},
		{"", "FAILED", "failed"},          // prázdny ⇒ zlyhané overenie
		{"confirmed", "FAILED", "failed"}, // testovacia hodnota mimo kanónu ⇒ nezelename
		{"probable", "FAILED", "failed"},
	}
	for _, c := range cases {
		got := guiVerdictClassify(ReportRow{RootCauseStatus: c.status})
		if got.Label != c.wantLabel || got.State != c.wantState {
			t.Errorf("guiVerdictClassify(%q) = {%q,%q}, očakávame {%q,%q}",
				c.status, got.Label, got.State, c.wantLabel, c.wantState)
		}
	}
}

// --- guiConfidencePct (D7, confidence bar 0..100) ----------------------------

func TestGUIConfidencePct(t *testing.T) {
	if got := guiConfidencePct(nil); got != 0 {
		t.Errorf("nil Confidence ⇒ 0, got=%d", got)
	}
	cases := []struct {
		val  float64
		want int
	}{
		{0.87, 87},
		{1.0, 100},
		{0.0, 0},
		{0.5, 50},
		{2.0, 100}, // orezané >100
		{-0.5, 0},  // orezané <0
	}
	for _, c := range cases {
		v := c.val
		if got := guiConfidencePct(&v); got != c.want {
			t.Errorf("guiConfidencePct(%.2f) = %d, očakávame %d", c.val, got, c.want)
		}
	}
}

// --- verdict-block render v detail stránke (D7) ------------------------------

// reportMarkdownInv — terminálna investigácia s reportom (root_cause_status +
// confidence + markdown) pre verdict-block render testy.
func reportMarkdownInv(id, state, rootCause string, conf float64, md string) (InvestigationRow, ReportRow) {
	inv := invDetailRow(id, state)
	inv.RootCauseStatus = rootCause
	rep := ReportRow{
		ID: "rep-" + id, InvestigationID: id, RootCauseStatus: rootCause,
		Confidence: &conf, Markdown: md,
		VerifierVerdict: "approved", CreatedAt: time.Date(2026, 9, 24, 10, 30, 0, 0, time.UTC),
	}
	return inv, rep
}

// Terminal (reported) + PROVEN report ⇒ verdict-block: RESOLVED chip v banneri
// (verdict-chip--resolved + inv-verdict-chip testid), vykastrovaný report
// (<h1>), žiadny raw <pre>. UI-14: holá confidence ("87%") sa už
// NERENDERUJE — nahradená banner certainty riadkom (replacement asercia).
func TestGUIInvestigationDetail_VerdictBlockResolved(t *testing.T) {
	id := guiTestInvestigationID
	inv, rep := reportMarkdownInv(id, "reported", "PROVEN", 0.87, "# Root cause\n\nSee [evidence](https://example.com/e1).")
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"verdict-chip", "verdict-chip--resolved", "RESOLVED",
		`data-testid="inv-verdict-chip"`, `data-testid="banner-certainty"`,
		"<h1>Root cause</h1>", `<a href="https://example.com/e1">evidence</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("verdict-block RESOLVED: telu chýba %q (D7/#299)", want)
		}
	}
	if strings.Contains(body, "confidence-bar") || strings.Contains(body, "87%") {
		t.Errorf("verdict-block: holá confidence (bar/87%%) sa nesmie renderovať (issue #299 AK)")
	}
	if strings.Contains(body, "<pre") {
		t.Errorf("verdict-block: report sa NEMÁ renderovať ako raw <pre> (D7: markdown → HTML)")
	}
}

// UNRESOLVED root_cause_status ⇒ UNRESOLVED chip (verdict-chip--unresolved).
func TestGUIInvestigationDetail_VerdictBlockUnresolved(t *testing.T) {
	id := guiTestInvestigationID
	inv, rep := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "unclear")
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"verdict-chip--unresolved", "UNRESOLVED"} {
		if !strings.Contains(body, want) {
			t.Errorf("verdict-block UNRESOLVED: telu chýba %q (D7)", want)
		}
	}
}

// UNPROVEN root_cause_status (Q8 C10 / #208 S-R2) ⇒ vlastný chip
// „NEEDS DEEPER ANALYSIS" (verdict-chip--unproven): ani resolved, ani failed
// trieda — payload nesie status verbatim a šablóna ho vykreslí bez zelenania.
func TestGUIInvestigationDetail_VerdictBlockUnproven(t *testing.T) {
	id := guiTestInvestigationID
	inv, rep := reportMarkdownInv(id, "reported", "UNPROVEN", 0.55, "two survivors remain")
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"verdict-chip--unproven", guiLabelNeedsDeeper,
		`data-testid="inv-verdict-chip"`, `data-testid="banner-certainty"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("verdict-block UNPROVEN: telu chýba %q (#204 AK-4/#299)", want)
		}
	}
	// UI-14: confidence bar (55%) odstránený — náhrada = banner certainty.
	if strings.Contains(body, "confidence-bar") || strings.Contains(body, "55%") {
		t.Errorf("verdict-block UNPROVEN: holá confidence (bar/55%%) sa nesmie renderovať (#299 AK)")
	}
	// Neutrálny chip: nesmie niesť success ani fail triedu (C10).
	for _, unwanted := range []string{"verdict-chip--resolved", "verdict-chip--failed"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("verdict-block UNPROVEN: telo nesie %q (chip musí byť neutrálny)", unwanted)
		}
	}
}

// Neznámy root_cause_status (mimo kanónu PROVEN/ELIMINATED_ALL/UNRESOLVED/UNPROVEN) ⇒
// FAILED chip (nezelenáme neoverený/neznaný status).
func TestGUIInvestigationDetail_VerdictBlockFailed(t *testing.T) {
	id := guiTestInvestigationID
	inv, rep := reportMarkdownInv(id, "reported", "confirmed", 0.99, "x")
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "verdict-chip--failed") {
		t.Errorf("verdict-block FAILED: telu chýba verdict-chip--failed (D7: neznámy status ⇒ FAILED)")
	}
}

// --- verdict reason row (S3: štruktúrovaný surface v GUI) ----------

// guiVerdictReason — helper table unit: nil/prázdny document, starý report bez
// poľa, {} aj neplatné JSON degradujú na ""; s fieldom (+ viacsegmentový
// "; "-joined text) sa vráti verbatim.
func TestGUIVerdictReason(t *testing.T) {
	cases := []struct {
		name string
		doc  json.RawMessage
		want string
	}{
		{"nil document", nil, ""},
		{"prazdny document", json.RawMessage(``), ""},
		{"empty object (report bez reason)", json.RawMessage(`{}`), ""},
		{"stary report bez verdict_reason", json.RawMessage(`{"root_cause_status":"PROVEN"}`), ""},
		{"s verdict_reason", json.RawMessage(`{"verdict_reason":"no evidence citations"}`), "no evidence citations"},
		{"viac segmentov ('; '-joined)", json.RawMessage(`{"verdict_reason":"quorum disagreement; phantom claims downgraded"}`), "quorum disagreement; phantom claims downgraded"},
		{"neplatny JSON", json.RawMessage(`{"verdict_reason":`), ""},
	}
	for _, c := range cases {
		if got := guiVerdictReason(c.doc); got != c.want {
			t.Errorf("%s: guiVerdictReason = %q, want %q", c.name, got, c.want)
		}
	}
}

// Terminál s report.json nesúcim verdict_reason ⇒ riadok „Verdict reason" sa
// renderuje s textom a LLM free-form obsah je html-template-escapovaný
// (<script> → &lt;script&gt;, žiadny živý tag — XSS seam #148). Markdown
// sekcia „## Verdict Reason" (reportgen) navyše pretečie do ReportHTML (h2).
func TestGUIInvestigationDetail_VerdictReasonRowEscaped(t *testing.T) {
	id := guiTestInvestigationID
	inv, rep := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4,
		"# Root cause\n\n## Verdict Reason\n\nPROVEN conclusion downgraded to UNRESOLVED: no evidence citations")
	rep.Document = json.RawMessage(`{"verdict_reason":"PROVEN conclusion downgraded to UNRESOLVED: no evidence citations; <script>alert(1)</script>"}`)
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Verdict reason", // dt label (EN, zrkadlo „Verifier verdict")
		"PROVEN conclusion downgraded to UNRESOLVED: no evidence citations;", // segment 1 verbatim
		"&lt;script&gt;alert(1)&lt;/script&gt;",                              // segment 2 escapovaný (auto-escape, nie template.HTML)
		"<h2>Verdict Reason</h2>",                                            // (c) markdown sekcia reportgen → ReportHTML flow
	} {
		if !strings.Contains(body, want) {
			t.Errorf("verdict reason row: telu chýba %q (issue #148 S3)", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Errorf("verdict reason: NEMÁ sa renderovať živý <script> (auto-escape string, XSS seam #148)")
	}
}

// Starý report bez verdict_reason (Document bez poľa) ani {} ⇒ riadok sa
// renderuje s „—" fallbackom (guiDash, zrkadlo ostatných prázdnych riadkov),
// žiadna chyba, 200.
func TestGUIInvestigationDetail_VerdictReasonMissingDash(t *testing.T) {
	id := guiTestInvestigationID
	for name, doc := range map[string]json.RawMessage{
		"stary report bez pola": json.RawMessage(`{"root_cause_status":"PROVEN"}`),
		"empty object":          json.RawMessage(`{}`),
		"nil document (legacy)": nil,
	} {
		inv, rep := reportMarkdownInv(id, "reported", "PROVEN", 0.87, "# Root cause")
		rep.Document = doc
		s, store := newGUIInvestigationServer(t, &fakeInvDetail{
			byID: map[string]InvestigationRow{id: inv},
			reps: map[string]ReportRow{id: rep},
		})
		cookie := guiMint(t, store, LevelViewer, "v")
		rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, očakávame 200 (bez pola ≠ chyba), telo=%s", name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "<dt>Verdict reason</dt><dd>—</dd>") {
			t.Errorf("%s: chýba dash fallback row <dt>Verdict reason</dt><dd>—</dd> (issue #148 S3)", name)
		}
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D7 — CSA Phase 4 remediation cycle 1: DEC-2 v2 GFM rozšírenie — nové testy TestGUIRenderReportMarkdown_GFMTable (markdown tabuľka → <table>, §5.4) a TestGUIRenderReportMarkdown_GFMTableRawHTMLInert (raw HTML v bunke ostáva inertný, živý <script> nie je vykreslený); hlavičkový komentár aktualizovaný na „goldmark s GFM rozšírením, BEZ WithUnsafe"; existujúcich 9 testov vrátane ScriptEscaped/JavascriptURLNeutralized zostáva zelených)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (S5b: S1192 — Q8 chip tokeny do constov, správanie nezmenené)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
