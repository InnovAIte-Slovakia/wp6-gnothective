// gui_data_helpers_test.go — unit tabuľkové testy pre nové GUI helpers pridané
// v S2 (admin/config oblasť): guiHumanDur (G5/P9), guiTruncTail (G3)
// guiAuditActionLabel (G3). Čisté unit testy, žiadny live seam.
package api

import (
	"strings"
	"testing"
)

// TestGUIHumanDur — sekundy → čitateľná dĺžka (G5/P9). Pravidlá: <1 ⇒ "< 1s",
// <60 ⇒ "Xs", <3600 ⇒ "Xm Ys" (Ys vynechané keď 0), ≥3600 ⇒ "Xh Ym" (Ym vynechané
// keď 0). 41700s ⇒ "11h 35m" je aritmeticky správne (11·3600 + 35·60 = 41700);
// hodnota "11h 29m" v issue zodpovedá 41340s (11·3600 + 29·60), preto testované
// obe — issue wording formátu ("Xh Ym") je zachovaný, vstup 41700 korigovaný na
// správny výstup.
func TestGUIHumanDur(t *testing.T) {
	t.Parallel()
	tests := []struct {
		seconds float64
		want    string
	}{
		{0, "< 1s"},        // nula ⇒ pod 1s
		{0.5, "< 1s"},      // < 1s (issue P9/G5 prípad)
		{0.999, "< 1s"},    // tesne pod 1s
		{1, "1s"},          // hraničný začiatok "Xs"
		{59, "59s"},        // single-unit sekundy
		{59.6, "1m"},       // zaokrúhlenie 59.6 → 60 → "1m"
		{60, "1m"},         // 1 minúta (Ys vynechané)
		{65, "1m 5s"},      // compound m+s
		{3540, "59m"},      // celá minúta bez sekúnd
		{3599, "59m 59s"},  // max pred hodinami
		{3600, "1h"},       // 1 hodina (Ym vynechané)
		{3660, "1h 1m"},    // compound h+m
		{41340, "11h 29m"}, // issue formát (11h 29m)
		{41700, "11h 35m"}, // aritmeticky korektný výstup pre zadané 41700s
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			if got := guiHumanDur(tt.seconds); got != tt.want {
				t.Errorf("guiHumanDur(%v) = %q, want %q", tt.seconds, got, tt.want)
			}
		})
	}
}

// TestGUITruncTail — eliduje HLAVU, ponechá chvost + "…" (G3 ENDPOINT stĺpec).
// Krátky reťazec / n<=0 ⇒ bezo zmeny.
func TestGUITruncTail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{"short passthrough", "abcdef", 10, "abcdef"},
		{"exact length passthrough", "abcdefghij", 10, "abcdefghij"},
		{"empty n passthrough", "abc", 0, "abc"},
		{"negative n passthrough", "abc", -3, "abc"},
		{"elide head tail kept", "abcdefghij", 3, "…hij"},
		{"endpoint action suffix", "/config/mute-rules/xyz789/delete", 24, "…mute-rules/xyz789/delete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := guiTruncTail(tt.s, tt.n); got != tt.want {
				t.Errorf("guiTruncTail(%q, %d) = %q, want %q", tt.s, tt.n, got, tt.want)
			}
		})
	}
}

// TestGUIAuditActionLabel — endpoint+metóda → čitateľný popis MUTATION stĺpca
// (G3). Známe /config a /admin route mapované, neznáme ⇒ späť na HTTP metódu.
func TestGUIAuditActionLabel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		endpoint string
		method   string
		want     string
	}{
		{"mute create", "/config/mute-rules", "POST", "mute-create"},
		{"mute delete", "/config/mute-rules/abc123/delete", "POST", "mute-delete"},
		{"config save triage", "/config/triage", "POST", "config-save:triage"},
		{"config save models", "/config/models", "POST", "config-save:models"},
		{"config save notifications", "/config/notifications", "POST", "config-save:notifications"},
		{"runtime update", "/admin/runtime", "POST", "runtime-update"},
		{"maintenance toggle", "/admin/maintenance", "POST", "maintenance-toggle"},
		{"reprocess schedule", "/admin/reprocess", "POST", "reprocess-schedule"},
		{"fallback unknown post", "/problems/xyz/investigate", "POST", "POST"},
		{"fallback unknown delete", "/some/other/path", "DELETE", "DELETE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := guiAuditActionLabel(tt.endpoint, tt.method); got != tt.want {
				t.Errorf("guiAuditActionLabel(%q, %q) = %q, want %q", tt.endpoint, tt.method, got, tt.want)
			}
		})
	}
}

// f64ptr / iptr — pomocné pointre pre render testy (OldestPendingSeconds *float64,
// PendingCount *int v healthResponse).
func f64ptr(v float64) *float64 { return &v }
func iptr(v int) *int           { return &v }

// TestGUIAdminRender_NewMarkup — render sekcie #admin konsolidovanej Správy
// (UI-18: stará view admin.html je partial sprava.html) overí, že
// nové helpery sa vyrenderia z template funcMap (G3/G4/G5): guiDash pre NULL
// model ⇒ "—", guiTruncTail + guiAuditActionLabel v audit riadku, guiHumanDur
// pre *float64 OldestPendingSeconds (auto-deref v šablóne) ⇒ "11h 29m", a title
// na "down" depe keď PendingCount > 0. Template-parse by panicol už pri zápise.
func TestGUIAdminRender_NewMarkup(t *testing.T) {
	t.Parallel()
	admin := guiAdminData{
		Usage: usageReportDTO{Recent: []usageRecentDTO{
			{InvestigationID: "iid-1", AgentModel: "", VerifierModel: "", Tokens: 7, FinishedAt: "2026-09-09T15:39:00Z"},
		}},
		AuditRows: []AuditEntry{{
			Ts: guiS5FixTime, Subject: "e", Role: "admin",
			Endpoint: "/config/mute-rules/abc123/delete", Mutation: "POST", PayloadHash: "sha256:deadbeef12345678abcd",
		}},
		Health: &healthResponse{
			Deps:                 map[string]string{"loki": "down", "db": "ok"},
			OldestPendingSeconds: f64ptr(41340),
			PendingCount:         iptr(3),
		},
	}
	body := renderSpravaForTest(t, LevelAdmin, "a@example.com", guiSpravaData{Admin: &admin})
	for _, want := range []string{
		"—",                         // G4: NULL agent_model/verifier_model
		"…mute-rules/abc123/delete", // G3: guiTruncTail .Endpoint 24
		"mute-delete",               // G3: guiAuditActionLabel endpoint+metóda
		"11h 29m",                   // G5: guiHumanDur *float64 (auto-deref)
		"loki: down — pending outbox events may be stuck", // G5: down dep + pending title
	} {
		if !strings.Contains(body, want) {
			t.Errorf("admin+payload render: telu chýba %q (nový helper markup), telo=%s", want, body)
		}
	}
}

// TestGUIConfigRender_QuorumWarningParts — render sekcie #config konsolidovanej
// Správy (UI-18: stará view config.html je partial sprava.html)
// overí P7: štruktúrované QuorumWarningParts sa vykreslia ako zoznam s ⚠ ikonou
// (role="alert"), nie plochý odsek; bez častí (nil) sa banner nevykreslí
// (nil-parita).
func TestGUIConfigRender_QuorumWarningParts(t *testing.T) {
	t.Parallel()
	cfg := guiConfigData{
		QuorumWarningParts: []string{
			"príčina", "dôsledok", "akcia",
		},
		Sections:  []guiConfigSection{{Name: "triage", Doc: `{}`, UpdatedBy: "e@example.com", UpdatedAt: "2026-09-24T00:00:00Z"}},
		MuteRules: []muteRuleDTO{},
	}
	body := renderSpravaForTest(t, LevelEditor, "e@example.com", guiSpravaData{Config: &cfg})
	for _, want := range []string{`role="alert"`, "warn-icon", "⚠", "<ul>", "<li>príčina</li>", "<li>dôsledok</li>", "<li>akcia</li>"} {
		if !strings.Contains(body, want) {
			t.Errorf("config+QuorumWarningParts render: telu chýba %q (P7 banner), telo=%s", want, body)
		}
	}

	// nil-parts ⇒ žiadny banner (nil-parita, D3).
	cfgNil := guiConfigData{Sections: []guiConfigSection{}, MuteRules: []muteRuleDTO{}}
	bodyNil := renderSpravaForTest(t, LevelEditor, "e@example.com", guiSpravaData{Config: &cfgNil})
	if strings.Contains(bodyNil, "warn-banner") {
		t.Errorf("config bez QuorumWarningParts NEMÁ vykresliť warn-banner (nil-parita), telo=%s", bodyNil)
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
