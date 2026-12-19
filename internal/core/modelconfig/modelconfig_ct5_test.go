// modelconfig CT-5 testy: prístupové metódy (Map, Primary, Chain
// DefaultChain), per-model probe override (ProbeOverrideFor + DefaultProbeOverride),
// env precedence (Load/valueOr), FetchAvailableModels vetvy a QuorumCollision-
// Guaranteed. Čisto in-memory: fakeLookup seam + httptest (žiadny živý LLM, -short).
package modelconfig

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestMap: Chains.Map vracia kópiu role→reťaz mapy pre všetky kanonické roly
// (nezávislá od kanonického poradia All()).
func TestMap(t *testing.T) {
	c := Load(nil)
	m := c.Map()
	for _, r := range All() {
		got, ok := m[r]
		if !ok {
			t.Fatalf("rola %q chýba v mape", r)
		}
		if strings.Join(got, ",") != strings.Join(c.Chain(r), ",") {
			t.Fatalf("Map[%q]=%v, čakám %v", r, got, c.Chain(r))
		}
	}
}

// TestProbeOverrideFor: per-model override sondy (via živá matica); neznámy alebo
// prázdny model padá na DefaultProbeOverride (v1.2 fallback).
func TestProbeOverrideFor(t *testing.T) {
	def := DefaultProbeOverride()
	cases := []struct {
		name  string
		model string
		want  ProbeOverride
	}{
		{"glm known override", modelGLM53, ProbeOverride{MaxTokens: 16, ReasoningEffort: "low"}},
		{"deepseek known override", modelMimo26Flash, ProbeOverride{MaxTokens: 32, ReasoningEffort: "low"}},
		{"deepseek v4.1 known override", modelDeepSeekV41Flash, ProbeOverride{MaxTokens: 32, ReasoningEffort: "low"}},
		{"unknown model default", "ghost-model-xyz", def},
		{"empty name default", "", def},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ProbeOverrideFor(tc.model)
			if got != tc.want {
				t.Fatalf("ProbeOverrideFor(%q)=%+v, čakám %+v", tc.model, got, tc.want)
			}
		})
	}
}

// TestDefaultChain_AllRoles: všetky štyri kanonické roly vracajú §2.3b default;
// verify má vlastný default (lead primár sa v ňom nesmie vyskytnúť — #204 note
// 8341 item 3).
func TestDefaultChain_AllRoles(t *testing.T) {
	cases := []struct {
		role Role
		want string
	}{
		{RoleLead, "deepseek-v4.1-flash,mimo-2.6-flash"},
		{RoleSearch, "mimo-2.6-flash,glm-5.3"},
		{RoleAnalyze, "deepseek-v4.1-flash,mimo-2.6-flash"},
		{RoleVerify, "mimo-2.6-flash,glm-5.3-flash"},
	}
	for _, tc := range cases {
		if got := strings.Join(DefaultChain(tc.role), ","); got != tc.want {
			t.Fatalf("DefaultChain(%q)=%q, čakám %q", tc.role, got, tc.want)
		}
	}
}

// TestDefaultChain_UnknownRole: rola mimo defaultChains → nil reťaz (vetva !ok,
// map lookup miss). Nil-safe výsledok, aby caller spadol na single-model Complete.
func TestDefaultChain_UnknownRole(t *testing.T) {
	if got := DefaultChain(Role("neznama-rola")); got != nil {
		t.Fatalf("DefaultChain(neznama)=%v, čakám nil", got)
	}
}

// TestChainPrimary: Primary vracia prvý prvok reťaze; prázdny alebo nil reťaz → "".
func TestChainPrimary(t *testing.T) {
	if got := (Chain{"a", "b"}).Primary(); got != "a" {
		t.Fatalf("Primary=%q, čakám a", got)
	}
	var empty Chain
	if got := empty.Primary(); got != "" {
		t.Fatalf("Primary(empty)=%q, čakám \"\"", got)
	}
	if got := Chain(nil).Primary(); got != "" {
		t.Fatalf("Primary(nil)=%q, čakám \"\"", got)
	}
}

// TestChainsChain_NilMap: Chains s nil mapou → Chain vracia nil (vetva c.m == nil),
// nil-safe pre volajúcich bez Load().
func TestChainsChain_NilMap(t *testing.T) {
	var c Chains // c.m == nil
	if got := c.Chain(RoleLead); got != nil {
		t.Fatalf("Chain na nil mape=%v, čakám nil", got)
	}
}

// TestLoad_EnvPrecedence: tri režimy prepisu cez fakeLookup seam — (a) neprázdny
// env vyhráva na oboch pozíciách reťaze, (b) present-but-blank env padá na default
// (modelconfig blank toleruje; fail-fast validáciu robí až config.Load, divergencia
// oproti config vrstve je zámerom single-responsibility tohto balíka), (c) absent
// env padá na default. Verify rola dedí search env (potvrdzujúce čítanie kódu:
// roleEnv[RoleVerify] = {EnvSearchPrimary, EnvSearchFallback}).
func TestLoad_EnvPrecedence(t *testing.T) {
	t.Run("env wins both positions", func(t *testing.T) {
		c := Load(fakeLookup(map[string]string{
			EnvLeadPrimary:    "env-lead",
			EnvLeadFallback:   "env-lead-fb",
			EnvSearchPrimary:  "env-search",
			EnvSearchFallback: "env-search-fb",
		}))
		if got := strings.Join(c.Chain(RoleLead), ","); got != "env-lead,env-lead-fb" {
			t.Fatalf("lead=%q, čakám env-lead,env-lead-fb", got)
		}
		// verify dedí search env (potvrdzujúce čítanie: žiadna vlastná premenná).
		if got := strings.Join(c.Chain(RoleVerify), ","); got != "env-search,env-search-fb" {
			t.Fatalf("verify=%q, čakám dedené search env", got)
		}
	})
	t.Run("blank env falls back to default", func(t *testing.T) {
		c := Load(fakeLookup(map[string]string{
			EnvLeadPrimary:  "   ",
			EnvLeadFallback: "\t",
		}))
		if got := strings.Join(c.Chain(RoleLead), ","); got != "deepseek-v4.1-flash,mimo-2.6-flash" {
			t.Fatalf("lead=%q, čakám celý default (blank env padá na default)", got)
		}
	})
	t.Run("absent env falls back to default", func(t *testing.T) {
		c := Load(fakeLookup(map[string]string{EnvAnalyzePrimary: "x"}))
		// lead úplne absent → celý default.
		if got := strings.Join(c.Chain(RoleLead), ","); got != "deepseek-v4.1-flash,mimo-2.6-flash" {
			t.Fatalf("lead=%q, čakám default (absent env)", got)
		}
	})
}

// TestFetchAvailableModels_Malformed: neplatné JSON telo → chyba (nie panic).
func TestFetchAvailableModels_Malformed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3"`)) // neukončený JSON objekt
	}))
	defer srv.Close()
	if _, err := FetchAvailableModels(context.Background(), srv.URL, "k"); err == nil {
		t.Fatal("čakám chybu pre malformed JSON telo")
	}
}

// TestFetchAvailableModels_SkipsBlank: prázdne alebo whitespace model IDs sa
// preskakujú (strings.TrimSpace porovnané s "").
func TestFetchAvailableModels_SkipsBlank(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3"},{"id":"   "},{"id":"mimo-2.6-flash"}]}`))
	}))
	defer srv.Close()
	ids, err := FetchAvailableModels(context.Background(), srv.URL, "k")
	if err != nil {
		t.Fatalf("FetchAvailableModels = %v", err)
	}
	if strings.Join(ids, ",") != "glm-5.3,mimo-2.6-flash" {
		t.Fatalf("ids=%v, čakám preskočené blank model ID", ids)
	}
}

// TestFetchAvailableModels_DeadServer: nedostupný server (uzavretý ešte pred
// volaním) → transport error z client.Do (nie panic, nie prázdny zoznam).
func TestFetchAvailableModels_DeadServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	if _, err := FetchAvailableModels(context.Background(), url, "k"); err == nil {
		t.Fatal("čakám transport error pre mŕtvy server")
	}
}

// TestFetchAvailableModels_TrailingSlash: baseURL s trailing slash → strings.
// TrimRight(baseURL, "/") pred pripojením "/v1/models" (cesta ostane /v1/models).
func TestFetchAvailableModels_TrailingSlash(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path=%q, čakám /v1/models (trailing slash trim)", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"ornith-1.5"}]}`))
	}))
	defer srv.Close()
	ids, err := FetchAvailableModels(context.Background(), srv.URL+"/", "k")
	if err != nil {
		t.Fatalf("FetchAvailableModels = %v", err)
	}
	if strings.Join(ids, ",") != "ornith-1.5" {
		t.Fatalf("ids=%v, čakám ornith-1.5", ids)
	}
}

// TestQuorumCollisionGuaranteed: tabuľka všetkých vetiev — (a) kolízia len keď
// KAŽDÝ člen verify reťaze == lead primár (producent), (a2) jeden kolidujúci
// fallback člen ešte garanciu netvorí (#204 note 8341 item 3), (b) prázdny
// producent → early return, (c) prázdna verify reťaz → early return, (d) čistý
// prípad bez prekrytia.
func TestQuorumCollisionGuaranteed(t *testing.T) {
	cases := []struct {
		name         string
		lead         Chain
		verify       Chain
		wantCollides bool
		wantModel    string
	}{
		{
			name:         "all members equal producer",
			lead:         Chain{"glm-5.3", "mimo-2.6-flash"},
			verify:       Chain{"glm-5.3", "glm-5.3"},
			wantCollides: true,
			wantModel:    "glm-5.3",
		},
		{
			name:         "single colliding fallback member is not guaranteed",
			lead:         Chain{"glm-5.3", "mimo-2.6-flash"},
			verify:       Chain{"mimo-2.6-flash", "glm-5.3"},
			wantCollides: false,
			wantModel:    "",
		},
		{
			name:         "empty producer early return",
			lead:         nil,
			verify:       Chain{"a", "glm-5.3"},
			wantCollides: false,
			wantModel:    "",
		},
		{
			name:         "empty verify chain early return",
			lead:         Chain{"glm-5.3"},
			verify:       Chain{},
			wantCollides: false,
			wantModel:    "",
		},
		{
			name:         "clean no overlap",
			lead:         Chain{"lead-model", "fb"},
			verify:       Chain{"verify-model", "verify-fb"},
			wantCollides: false,
			wantModel:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Chains{m: map[Role]Chain{RoleLead: tc.lead, RoleVerify: tc.verify}}
			collides, model := c.QuorumCollisionGuaranteed()
			if collides != tc.wantCollides || model != tc.wantModel {
				t.Fatalf("QuorumCollisionGuaranteed=(%v,%q), čakám (%v,%q)", collides, model, tc.wantCollides, tc.wantModel)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: default chain tabuľka verify = mimo-2.6-flash → glm-5.3-flash; kolízna tabuľka na all-members semantiku)
