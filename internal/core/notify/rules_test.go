package notify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// baseCtx — deterministický kontext kopy bez DB (AK-501-5: NotificationContext
// musí byť konštruovateľný v testoch bez databázy).
func baseCtx() domain.NotificationContext {
	return domain.NotificationContext{
		ClusterID:        "cl-1",
		Services:         []string{"appA", "appB"},
		Flows:            []string{"checkout", "orders"},
		MaxSeverity:      domain.SeverityHigh,
		RootCauseStatus:  domain.RootCauseProven,
		QuorumDegraded:   false,
		RecurrenceCount:  5,
		MemberCategories: []string{"app", "conn"},
		Target:           "fallback@example.com",
	}
}

func mustParse(t *testing.T, raw string) Match {
	t.Helper()
	m, err := ParseMatch([]byte(raw), "r1", "email", "target@example.com", "tpl", 3600, 600)
	if err != nil {
		t.Fatalf("ParseMatch(%s): %v", raw, err)
	}
	return m
}

func TestParseMatchUnknownKeyFailsLoud(t *testing.T) {
	_, err := ParseMatch([]byte(`{"severity":"high","ownre":"x"}`), "r1", "email", "t", "", 0, 0)
	if err == nil {
		t.Fatal("neznámy kľúč musí zlyhať (AK-501-1), dostal nil")
	}
	if !strings.Contains(err.Error(), "neznáma match dimenzia") {
		t.Fatalf("chyba nemení dimenziu: %v", err)
	}
}

func TestParseMatchUnknownEnumValueFailsLoud(t *testing.T) {
	cases := []string{
		`{"severity":"catastrophic"}`,
		`{"root_cause_status":"MAYBE"}`,
		`{"quorum_status":"partial"}`,
	}
	for _, c := range cases {
		if _, err := ParseMatch([]byte(c), "r1", "email", "t", "", 0, 0); err == nil {
			t.Fatalf("%s: neznáma enum hodnota musí zlyhať", c)
		}
	}
}

func TestParseMatchInvalidShapes(t *testing.T) {
	cases := []string{
		`{"severity":[]}`,           // prázdna množina
		`{"service":""}`,            // prázdny reťazec
		`{"problem_recurrence":{}}`, // nie číslo
		`{"wildcard":"yes"}`,        // nie bool
		`{"service":123}`,           // nie string/[]string
		`{"severity":["high",""]}`,  // prázdna položka
		`not-json`,
	}
	for _, c := range cases {
		if _, err := ParseMatch([]byte(c), "r1", "email", "t", "", 0, 0); err == nil {
			t.Fatalf("%s: musí zlyhať parsovanie", c)
		}
	}
}

func TestParseMatchAcceptsVariants(t *testing.T) {
	cases := []string{
		`{}`,
		``,
		`{"wildcard":true}`,
		`{"severity":"high"}`,
		`{"severity":["high","critical"]}`,
		`{"problem_recurrence":3}`,
		`{"service":["a","b"],"flow":"checkout","category":"app","quorum_status":"full"}`,
	}
	for _, c := range cases {
		if _, err := ParseMatch([]byte(c), "r1", "email", "t", "", 0, 0); err != nil {
			t.Fatalf("%s: malo prejsť, dostal %v", c, err)
		}
	}
}

func TestEmptyMatchWithoutWildcardMatchesNothing(t *testing.T) {
	empty := mustParse(t, `{}`)
	if MatchRule(empty, baseCtx()) {
		t.Fatal("prázdny match bez wildcard nesmie matchovať (AK-501-1)")
	}
	wild := mustParse(t, `{"wildcard":true}`)
	if !MatchRule(wild, baseCtx()) {
		t.Fatal("explicitný wildcard musí matchovať všetko")
	}
}

func TestMatchDimensions(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		ctx  domain.NotificationContext
		want bool
	}{
		{"severity exact hit", `{"severity":"high"}`, baseCtx(), true},
		{"severity exact miss", `{"severity":"low"}`, baseCtx(), false},
		{"severity set OR hit", `{"severity":["low","high"]}`, baseCtx(), true},
		{"severity set OR miss", `{"severity":["low","medium"]}`, baseCtx(), false},
		{"service single hit", `{"service":"appA"}`, baseCtx(), true},
		{"service single miss", `{"service":"appC"}`, baseCtx(), false},
		{"service set OR hit", `{"service":["appC","appB"]}`, baseCtx(), true},
		{"flow hit", `{"flow":"checkout"}`, baseCtx(), true},
		{"flow miss", `{"flow":"nope"}`, baseCtx(), false},
		{"root cause hit", `{"root_cause_status":"PROVEN"}`, baseCtx(), true},
		{"root cause miss", `{"root_cause_status":"UNRESOLVED"}`, baseCtx(), false},
		{"quorum full hit", `{"quorum_status":"full"}`, baseCtx(), true},
		{"quorum degraded miss", `{"quorum_status":"degraded"}`, baseCtx(), false},
		{"recurrence >= N hit", `{"problem_recurrence":5}`, baseCtx(), true},
		{"recurrence >= N below", `{"problem_recurrence":6}`, baseCtx(), false},
		{"category OR hit", `{"category":"app"}`, baseCtx(), true},
		{"category miss", `{"category":"dns"}`, baseCtx(), false},
		{"AND across dims hit", `{"severity":"high","service":"appA","quorum_status":"full"}`, baseCtx(), true},
		{"AND across dims one miss", `{"severity":"high","service":"appC"}`, baseCtx(), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MatchRule(mustParse(t, tc.raw), tc.ctx)
			if got != tc.want {
				t.Fatalf("MatchRule(%s) = %v, chcem %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestMatchQuorumDegraded(t *testing.T) {
	ctx := baseCtx()
	ctx.QuorumDegraded = true
	if !MatchRule(mustParse(t, `{"quorum_status":"degraded"}`), ctx) {
		t.Fatal("degraded kontext musí matchovať degraded pravidlo")
	}
	if MatchRule(mustParse(t, `{"quorum_status":"full"}`), ctx) {
		t.Fatal("degraded kontext nesmie matchovať full pravidlo")
	}
}

func TestMatchRecurrenceAbsentDimNoFilter(t *testing.T) {
	ctx := baseCtx()
	ctx.RecurrenceCount = 0
	// Bez dimenzie recurrence pravidlo matchuje aj pri 0 recidívach
	// (absencia dimenzie = žiadny filter, NIE implicitný prah).
	if !MatchRule(mustParse(t, `{"severity":"high"}`), ctx) {
		t.Fatal("absencia recurrence dimenzie nesmie filtrovať")
	}
}

func TestNoImplicitTwelveHourWindow(t *testing.T) {
	// F-501 problem_recurrence je prah počtu recidív; 12 h okno je investigate
	// gate F-208 (antiredundancy.go:33), NIE matcher. Kontext nesie len
	// RecurrenceCount — žiadny čas. RecurrenceCount=1 pri prahu 1 matchuje.
	ctx := baseCtx()
	ctx.RecurrenceCount = 1
	if !MatchRule(mustParse(t, `{"problem_recurrence":1}`), ctx) {
		t.Fatal("prah 1 musí matchovať pri 1 recidíve (žiadne 12 h okno)")
	}
}

func TestEvaluateRulesDeterministicOrder(t *testing.T) {
	rules := []Match{
		mustParse(t, `{"severity":"high"}`),
		mustParse(t, `{"severity":"low"}`),
		mustParse(t, `{"service":"appA"}`),
		mustParse(t, `{}`),
	}
	got := EvaluateRules(rules, baseCtx())
	if len(got) != 2 {
		t.Fatalf("chcem 2 matchy, dostal %d", len(got))
	}
	// poradie = poradie vstupu
	if got[0].RuleID != "r1" || got[1].RuleID != "r1" {
		t.Fatalf("nečakané poradie: %+v", got)
	}
	// determinizmus: dva behy rovnaký výsledok
	if len(EvaluateRules(rules, baseCtx())) != len(got) {
		t.Fatal("EvaluateRules nie je deterministické")
	}
}

func TestParseRules(t *testing.T) {
	views := []domain.NotificationRuleView{
		{ID: "a", Match: []byte(`{"severity":"high"}`), Channel: "email", Target: "x", Template: "t", MuteWindow: 60, MinInterval: 30},
		{ID: "b", Match: json.RawMessage(`{"wildcard":true}`), Channel: "webhook", Target: "y", Template: "t2"},
	}
	rules, err := ParseRules(views)
	if err != nil {
		t.Fatalf("ParseRules: %v", err)
	}
	if len(rules) != 2 || rules[0].MuteWindow != 60 || !rules[1].Wildcard {
		t.Fatalf("nečakané pravidlá: %+v", rules)
	}
	// jeden zlý riadok = chyba celku
	if _, err := ParseRules([]domain.NotificationRuleView{{ID: "bad", Match: []byte(`{"nope":1}`)}}); err == nil {
		t.Fatal("zlý riadok musí zhodiť celý load")
	}
}

func TestParseMatchNoImplicit12h(t *testing.T) {
	// regresný test: match jsonb nesmie poznať 12 h kľúč
	if _, err := ParseMatch([]byte(`{"window12h":12}`), "r", "email", "t", "", 0, 0); err == nil {
		t.Fatal("window12h nie je platná match dimenzia (je to investigate gate F-208)")
	}
}

// TestParseMatchRootCauseStatusUnproven — C11: `UNPROVEN` je platná
// hodnota dimenzie root_cause_status — je to ROUTING ATRIBÚT, ktorým sa #208
// review queue prihlási na odber cenných nálezov. Bez nej by ParseMatch
// fail-loud odmietol takú rule a #208 by nemal ako sa pripojiť. Hodnota ostáva
// case-sensitive (kanonické uppercase) — lowercase musí fail-loud.
func TestParseMatchRootCauseStatusUnproven(t *testing.T) {
	rule := mustParse(t, `{"root_cause_status":"UNPROVEN"}`)

	unproven := baseCtx()
	unproven.RootCauseStatus = domain.RootCauseUnproven
	if !MatchRule(rule, unproven) {
		t.Fatal("UNPROVEN kontext musí matchovať UNPROVEN pravidlo (#208 seam)")
	}
	if MatchRule(rule, baseCtx()) {
		t.Fatal("PROVEN kontext nesmie matchovať UNPROVEN pravidlo")
	}

	// OR množina: review queue môže odoberať aj UNRESOLVED spolu s UNPROVEN.
	set := mustParse(t, `{"root_cause_status":["UNPROVEN","UNRESOLVED"]}`)
	if !MatchRule(set, unproven) {
		t.Fatal("UNPROVEN musí matchovať v množine")
	}
	unresolved := baseCtx()
	unresolved.RootCauseStatus = domain.RootCauseUnresolved
	if !MatchRule(set, unresolved) {
		t.Fatal("UNRESOLVED musí matchovať v množine")
	}

	// Enum je case-sensitive: lowercase nie je kanonická hodnota (normalizácia
	// na uppercase je zodpovednosť producenta — normalizeRootCauseStatus).
	if _, err := ParseMatch([]byte(`{"root_cause_status":"unproven"}`), "r1", "email", "t", "", 0, 0); err == nil {
		t.Fatal("lowercase unproven musí fail-loud (enum nesie uppercase kanoniku)")
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (Q8 C11: TestParseMatchRootCauseStatusUnproven — enum prijíma UNPROVEN, matchuje len UNPROVEN kontext, lowercase fail-loud)

// TestParseMatchRootCauseStatusPotentialCandidate — review finding
// `POTENTIAL_CANDIDATE` je platná hodnota dimenzie root_cause_status (routing
// atribút review queue pre rozpoznaných kandidátov); lowercase fail-loud.
func TestParseMatchRootCauseStatusPotentialCandidate(t *testing.T) {
	rule := mustParse(t, `{"root_cause_status":"POTENTIAL_CANDIDATE"}`)
	pc := baseCtx()
	pc.RootCauseStatus = domain.RootCausePotentialCandidate
	if !MatchRule(rule, pc) {
		t.Fatal("POTENTIAL_CANDIDATE kontext musí matchovať rovnomenné pravidlo")
	}
	if MatchRule(rule, baseCtx()) {
		t.Fatal("PROVEN kontext nesmie matchovať POTENTIAL_CANDIDATE pravidlo")
	}
	if _, err := ParseMatch([]byte(`{"root_cause_status":"potential_candidate"}`), "r1", "email", "t", "", 0, 0); err == nil {
		t.Fatal("lowercase potential_candidate musí fail-loud (enum nesie uppercase kanoniku)")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
