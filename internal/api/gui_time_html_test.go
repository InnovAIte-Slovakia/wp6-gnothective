// gui_time_html_test.go — guiTimeHTML / guiTimeStrHTML helper unit testy +
// render prítomnostné testy (P3 S5, §5).
//
// Overenie: (1) helper tvoria presný <time datetime title>absolute</time> tvar
// pre fixný čas (2026-09-09 15:39 UTC), nulový/prázdny/neplatný fallback;
// (2) aspoň jeden vyrenderovaný pohľad nesie <time datetime= (relatívny čas pre
// app.js); (3) data-copy="full-value" sa vyrenderí pre známy fingerprint v
// problems liste aj v detail-e, pričom copy hodnota je CELÁ (nie guiTrunc).
// Čisté httptest, žiadny live seam (newViewRenderer + priamy Payload).
package api

import (
	"html/template"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// guiS5FixTime — fixný čas pre S5 helper testy (2026-09-09 15:39 UTC). Zvolený
// tak, aby datetime (RFC3339) aj absolútny display (guiTime) boli jednoznačné.
var guiS5FixTime = time.Date(2026, 9, 9, 15, 39, 0, 0, time.UTC)

// guiS5WantTime — očakávaný <time> tvar pre guiS5FixTime. datetime = UTC RFC3339,
// title aj text = guiTime output ("2006-01-02 15:04 UTC") — absolutný text
// nezmenený (existujúce Contains-asserty gui_views_test:121 +
// gui_investigation_test:151 ostávajú zelené).
const guiS5WantTime = `<time datetime="2026-09-09T15:39:00Z" title="2026-09-09 15:39 UTC">2026-09-09 15:39 UTC</time>`

func TestGUITimeHTMLHelpers_Unit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		got  template.HTML
		want string
	}{
		{"guiTimeHTML valid", guiTimeHTML(guiS5FixTime), guiS5WantTime},
		{"guiTimeHTML zero", guiTimeHTML(time.Time{}), "—"},
		{"guiTimeStrHTML valid RFC3339", guiTimeStrHTML("2026-09-09T15:39:00Z"), guiS5WantTime},
		{"guiTimeStrHTML empty", guiTimeStrHTML(""), "—"},
		{"guiTimeStrHTML whitespace", guiTimeStrHTML("   "), "—"},
		{"guiTimeStrHTML garbage", guiTimeStrHTML("not-a-timestamp"), "not-a-timestamp"},
		{"guiTimeStrHTML garbage-with-HTML", guiTimeStrHTML("<b>x</b>"), "&lt;b&gt;x&lt;/b&gt;"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if string(tt.got) != tt.want {
				t.Errorf("got  %q\nwant %q", string(tt.got), tt.want)
			}
		})
	}

	// guiTimeStrHTML: ne-UTC vstup → datetime aj absolútny text konvertované na UTC.
	if got := guiTimeStrHTML("2026-09-09T17:39:00+02:00"); got != guiS5WantTime {
		t.Errorf("ne-UTC RFC3339 → UTC konverzia zlyhala: got %q, want %q", got, guiS5WantTime)
	}
	// guiTimeHTML: záporný čas (pred epochou) nie je nulový → stále <time> tvar.
	if got := guiTimeHTML(time.Unix(-100, 0).UTC()); !strings.HasPrefix(string(got), "<time datetime=") {
		t.Errorf("negatívny čas nemá <time> tvar: got %q", got)
	}
}

// renderGUIForTest — priamy render pohľadu s Payloadom (bez seamov). Vracia telo.
func renderGUIForTest(t *testing.T, view string, data guiViewData) string {
	t.Helper()
	r := newViewRenderer()
	rec := httptest.NewRecorder()
	r.render(rec, view, data)
	if rec.Code != 200 {
		t.Fatalf("%s render status = %d, očakávame 200, telo=%s", view, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// renderSpravaForTest — render konsolidovanej Správy s explicitnými sekciami
// (UI-18). Staré samostatné view „admin"/„config"/„quality" už
// neexistujú — sú to sekcie sprava.html, preto render testy skladajú
// guiSpravaData (Admin/Config pointer = sekcia sa vykreslí, nil = nie).
// Obsahové asserty zostávajú tie isté, len sa čítajú na novom mieste.
func renderSpravaForTest(t *testing.T, level RoleLevel, email string, data guiSpravaData) string {
	t.Helper()
	return renderGUIForTest(t, guiSpravaView, guiViewData{
		Level: int(level), Email: email, Role: level.String(), Payload: data,
	})
}

func TestGUITimeHTML_RenderContainsTimeDatetime(t *testing.T) {
	t.Parallel()
	score := 0.91
	body := renderGUIForTest(t, "dashboard", guiViewData{
		Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		Payload: guiDashboardData{
			ActiveP1: []ProblemRow{{
				ID: guiTestInvestigationID, Fingerprint: "fp=prod.api.v1.users",
				State: "active", Severity: "critical", PriorityScore: &score,
				FirstSeen: guiS5FixTime, RecurrenceCount: 7,
			}},
		},
	})
	// relatívny-čas markup prítomný: <time datetime= (app.js cieľ) + title (no-JS hover)
	for _, want := range []string{
		"<time datetime=", `datetime="2026-09-09T15:39:00Z"`,
		`title="2026-09-09 15:39 UTC"`, "2026-09-09 15:39 UTC",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard+payload render: telu chýba %q (relatívny-čas markup)", want)
		}
	}
	// absolútny text zostáva nezmenený (existujúci test-friendly substring).
	if !strings.Contains(body, "2026-09-09 15:39 UTC") {
		t.Errorf("absolútny čas sa stratil")
	}
}

// TestGUIFingerprintTooltip_ProblemsList — UI-7 (nález B): fingerprint
// a score sa v zozname problémov PRESUNULI do title riadku; viditeľná fingerprint
// bunka (code + data-copy) zanikla, takže starý copy kontrakt platí už len pre
// detail (TestGUICopyDataCopy_ProblemDetail). Nahrádza pôvodný
// TestGUICopyDataCopy_ProblemsList — mazať bez náhrady je zakázané.
func TestGUIFingerprintTooltip_ProblemsList(t *testing.T) {
	t.Parallel()
	fpFull := "fp=prod.api.v1.users.orders.v2.callback"
	score := 0.87
	body := renderGUIForTest(t, "problems", guiViewData{
		Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		Payload: guiProblemsData{Rows: []ProblemRow{{
			ID: "prob-1", Fingerprint: fpFull, State: "active", Severity: "high",
			FirstSeen: guiS5FixTime, LastSeen: guiS5FixTime, RecurrenceCount: 3,
			PriorityScore: &score, Band: "P1",
		}}},
	})
	if !strings.Contains(body, "fingerprint "+fpFull) {
		t.Errorf("problems list: fingerprint nie je v title riadku (%q), telo=%s", fpFull, body)
	}
	if !strings.Contains(body, "score 0.87") {
		t.Errorf("problems list: score nie je v title riadku, telo=%s", body)
	}
	// Viditeľná bunka s fingerprintom (code/data-copy/guiTrunc display) zanikla.
	if strings.Contains(body, `data-copy="`+fpFull+`"`) {
		t.Errorf("problems list: data-copy fingerprintu ostal — riadok má mať fingerprint len v tooltipe, telo=%s", body)
	}
	if strings.Contains(body, guiTrunc(fpFull, 24)) {
		t.Errorf("problems list: skrátený fingerprint %q je stále viditeľný text, telo=%s", guiTrunc(fpFull, 24), body)
	}
}

func TestGUICopyDataCopy_ProblemDetail(t *testing.T) {
	t.Parallel()
	fpFull := "fp=detail.correlation.cluster.head"
	body := renderGUIForTest(t, "problem_detail", guiViewData{
		Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		Payload: guiProblemDetailData{
			Problem: &ProblemRow{
				ID: "prob-1", Fingerprint: fpFull, State: "active", Severity: "high",
				FirstSeen: guiS5FixTime, LastSeen: guiS5FixTime, RecurrenceCount: 3,
			},
			Occurrences: []occurrenceItemDTO{{
				ID: "occ-1", Ts: "2026-09-09T15:39:00Z", Fingerprint: fpFull,
			}},
			Investigations: []guiProblemInvestigationRow{{
				ID: "inv-1", State: "reported", VerdictText: "Root cause found",
				StartedAt: guiS5FixTime,
			}},
		},
	})
	// hlavičkový fingerprint (full, nie truncated) v data-copy
	if !strings.Contains(body, `data-copy="`+fpFull+`"`) {
		t.Errorf("problem detail: chýba data-copy s CELÝM fingerprintom %q (telo=%s)", fpFull, body)
	}
	// <time datetime= z hlavičky (First seen) aj z evidence/occurrence (guiTimeStrHTML)
	for _, want := range []string{`data-copy="`, "<time datetime=", "2026-09-09 15:39 UTC"} {
		if !strings.Contains(body, want) {
			t.Errorf("problem detail: telu chýba %q", want)
		}
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
