// CT-4 robustness testy nízko pokrytých helperov balíka agentloop
// Step D R1-fallback). Čisto in-memory, deterministické, stdlib-only: priame
// unit testy čistých helperov (expectedTypeHint, findingsAsHypotheses, argInt,
// argString, queryOf, canonicalFieldName, parseLegacyTypeError, repairFailureFrom,
// isSlotError, safeUTF8Prefix, TruncateEvidence, subAgentRole, subAgentKind,
// SubAgentAllows, joinOrNone) + path-shaped helper s fake harness (doRefetch,
// fetchEvidenceExcerpt, runRepairTurn). Každý test má nezávislú hodnotu
// (robustnosť hraničných vetiev), coverage je vedľajší produkt (frozen spec
// invariant 2). Žiadne produkčné zmeny, žiadny testify, -race čistý.
//
// nopLogger unreachable-status: l.log.Info/Warn/Error (loop.go:319/324/328) majú
// ZERO coverable statements (-func 0.0 %); Info/Warn volané z runRepairTurn sú
// kryté nopLoggerom (no-op), Error nemá v tomto balíku call site.
package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// --- fake fetcher s chybou (test-file-only wrapper, loop_test.go fakes nestačia) ---

// fakeErrFetcher — EvidenceFetcher vracajúci chybu pre každý Fetch (injekcia
// error vetvy v doRefetch / fetchEvidenceExcerpt).
type fakeErrFetcher struct{ err error }

func (f fakeErrFetcher) Fetch(_ context.Context, _ string) ([]byte, string, error) {
	return nil, "", f.err
}

// TestExpectedTypeHint_CT4 — Go-facing typová nápoveda pre každé kanonické pole
// (všetky switch case) + neznáme pole → "" (instruction nápovedu vynechá).
func TestExpectedTypeHint_CT4(t *testing.T) {
	cases := []struct {
		field string
		want  string
	}{
		{"timeline", expectedJSONStringArray},
		{"evidence_ids", expectedJSONStringArray},
		{"steps", expectedJSONStringArray},
		{"verification_plan", expectedJSONStringArray},
		{"open_questions", expectedJSONStringArray},
		{"hypotheses", "a JSON array of objects"},
		{"claims", "a JSON array of objects"},
		{"args", "a JSON object"},
		{"unknown_field", ""},
		{"", ""},
		{"root_cause.statement", ""},
	}
	for _, tc := range cases {
		if got := expectedTypeHint(tc.field); got != tc.want {
			t.Fatalf("expectedTypeHint(%q)=%q, čakám %q", tc.field, got, tc.want)
		}
	}
}

// TestFindingsAsHypotheses_CT4 — embednutie findings ako UNRESOLVED hypotézy:
// prázdne findings → prázdny (nie nil) rez; findings bez evidence → hypotézy bez
// evidence_ids; findings s evidence → každá hypotéza nesie sortedUnique ids;
// poradie H1..Hn podľa findings.
func TestFindingsAsHypotheses_CT4(t *testing.T) {
	t.Run("prázdne findings → neprázdny rez", func(t *testing.T) {
		got := findingsAsHypotheses(nil, nil)
		if got == nil {
			t.Fatalf("nil findings → nil hypotézy, čakám neprázdny rez")
		}
		if len(got) != 0 {
			t.Fatalf("len=%d, čakám 0", len(got))
		}
	})
	t.Run("findings bez evidence → bez evidence_ids", func(t *testing.T) {
		got := findingsAsHypotheses([]string{"f1", "f2"}, nil)
		if len(got) != 2 {
			t.Fatalf("len=%d, čakám 2", len(got))
		}
		if got[0].ID != "H1" || got[1].ID != "H2" {
			t.Fatalf("ID=%q/%q, čakám H1/H2", got[0].ID, got[1].ID)
		}
		if got[0].Text != "f1" || got[0].Status != StatusUnresolved {
			t.Fatalf("text/status=%q/%q", got[0].Text, got[0].Status)
		}
		if len(got[0].EvidenceIDs) != 0 {
			t.Fatalf("neočakávané evidence_ids: %v", got[0].EvidenceIDs)
		}
	})
	t.Run("findings s evidence → každá hypotéza nesie ids", func(t *testing.T) {
		got := findingsAsHypotheses([]string{"f1"}, []string{"ev-2", "ev-1", "ev-2"})
		if len(got) != 1 {
			t.Fatalf("len=%d, čakám 1", len(got))
		}
		want := []string{"ev-1", "ev-2"}
		if !reflect.DeepEqual(got[0].EvidenceIDs, want) {
			t.Fatalf("EvidenceIDs=%v, čakám %v (sorted+unique)", got[0].EvidenceIDs, want)
		}
	})
}

// TestArgInt_CT4 — int argument z JSON args: chýbajúci kľúč → 0, float64 (JSON
// číslo), int, int64, numerický reťazec, malformed reťazec → 0, iný typ → 0.
func TestArgInt_CT4(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want int
	}{
		{"missing key", map[string]any{}, 0},
		{"float64", map[string]any{"max_tokens": float64(4096)}, 4096},
		{"int", map[string]any{"max_tokens": 42}, 42},
		{"int64", map[string]any{"max_tokens": int64(100)}, 100},
		{"numeric string", map[string]any{"max_tokens": "256"}, 256},
		{"malformed string → 0", map[string]any{"max_tokens": "not-a-number"}, 0},
		{"bool → 0", map[string]any{"max_tokens": true}, 0},
		{"nil value → 0", map[string]any{"max_tokens": nil}, 0},
	}
	for _, tc := range cases {
		if got := argInt(tc.args, "max_tokens"); got != tc.want {
			t.Fatalf("%s: argInt=%d, čakám %d", tc.name, got, tc.want)
		}
	}
}

// TestArgString_CT4 — string argument: prítomný string, neprítomný kľúč → "",
// prítomný non-string → "".
func TestArgString_CT4(t *testing.T) {
	if got := argString(map[string]any{"task": "investigate"}, "task"); got != "investigate" {
		t.Fatalf("present: %q", got)
	}
	if got := argString(map[string]any{"task": "investigate"}, "missing"); got != "" {
		t.Fatalf("missing: %q", got)
	}
	if got := argString(map[string]any{"task": 42}, "task"); got != "" {
		t.Fatalf("non-string: %q", got)
	}
}

// TestQueryOf_CT4 — derivácia query z args: "query" string priorita, "q"
// fallback, inak JSON marshalling args, nemarshalovateľná hodnota → tool.
func TestQueryOf_CT4(t *testing.T) {
	if got := queryOf("loki", map[string]any{"query": "q1", "q": "q2"}); got != "q1" {
		t.Fatalf("query priorita: %q", got)
	}
	if got := queryOf("loki", map[string]any{"q": "q2"}); got != "q2" {
		t.Fatalf("q fallback: %q", got)
	}
	// non-string query value → preskoč, padni na marshalling.
	if got := queryOf("loki", map[string]any{"query": 42, "x": "y"}); got != `{"query":42,"x":"y"}` {
		t.Fatalf("non-string query → marshal: %q", got)
	}
	// nemarshalovateľná hodnota (chan) → fallback na tool.
	if got := queryOf("loki", map[string]any{"chan": make(chan int)}); got != "loki" {
		t.Fatalf("marshal error → tool: %q", got)
	}
	// D4: litellm_api args (resource+model) → JSON query, takže
	// pomenovaný model sa dostane do evidence.Query (kotva material view).
	if got := queryOf("litellm_api", map[string]any{"resource": "health", "model": "mistral-small"}); got != `{"model":"mistral-small","resource":"health"}` {
		t.Fatalf("litellm args → query JSON: %q", got)
	}
}

// TestCanonicalFieldName_CT4 — redukcia cesty na kanonické meno poľa: každý
// známy segment → dané meno (aj v dlhej ceste), neznámy → orezaný segment.
func TestCanonicalFieldName_CT4(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"History.final_report.history.timeline", "timeline"},
		{"evidence_ids", "evidence_ids"},
		{"root_cause.verification_plan", "verification_plan"},
		{"open_questions", "open_questions"},
		{"a.hypotheses.b", "hypotheses"},
		{"claims", "claims"},
		{"steps", "steps"},
		{"args", "args"},
		{"unknown_segment", "unknown_segment"},
		{"  spaced  ", "spaced"},
	}
	for _, tc := range cases {
		if got := canonicalFieldName(tc.path); got != tc.want {
			t.Fatalf("canonicalFieldName(%q)=%q, čakám %q", tc.path, got, tc.want)
		}
	}
}

// TestParseLegacyTypeError_CT4 — rozbalenie legacy textu UnmarshalTypeError:
// platný type-error → (pole, value, true); chýbajúci prefix → ok=false; prefix
// bez "into Go struct field" → ok=false.
func TestParseLegacyTypeError_CT4(t *testing.T) {
	valid := repairLegacyTypePrefix + "map[string]interface {} into Go struct field History.timeline of type []string"
	field, value, ok := parseLegacyTypeError("prefix: " + valid)
	if !ok {
		t.Fatalf("valid: ok=false, čakám true")
	}
	if field != "timeline" {
		t.Fatalf("field=%q, čakám timeline", field)
	}
	if value != "map[string]interface {}" {
		t.Fatalf("value=%q", value)
	}
	if _, _, ok := parseLegacyTypeError("no prefix here"); ok {
		t.Fatalf("bez prefixu: ok=true, čakám false")
	}
	if _, _, ok := parseLegacyTypeError(repairLegacyTypePrefix + "no-separator"); ok {
		t.Fatalf("bez separátora: ok=true, čakám false")
	}
}

// TestRepairFailureFrom_CT4 — štruktúrovaný repairFailure z parse chyby:
// ErrInvalidEnvelope s prázdnym Detail → Detail z err.Error(); priamy
// json.UnmarshalTypeError → canonical field + expectedTypeHint + shapeHint;
// obyčajná chyba → posledný fallback (Detail + shapeHint z prázdneho value).
func TestRepairFailureFrom_CT4(t *testing.T) {
	t.Run("envelope s prázdnym Detail → err.Error()", func(t *testing.T) {
		err := &ErrInvalidEnvelope{Field: "action", Detail: ""}
		f := repairFailureFrom(err, "raw")
		if f.Field != "action" {
			t.Fatalf("Field=%q, čakám action", f.Field)
		}
		if f.Detail != err.Error() {
			t.Fatalf("Detail=%q, čakám err.Error() (fallback pre prázdny Detail)", f.Detail)
		}
	})
	t.Run("envelope timeline → type nápoveda", func(t *testing.T) {
		err := &ErrInvalidEnvelope{Field: "timeline", Detail: "x"}
		f := repairFailureFrom(err, "raw")
		if f.ExpectedType != expectedJSONStringArray {
			t.Fatalf("ExpectedType=%q, čakám %q", f.ExpectedType, expectedJSONStringArray)
		}
	})
	t.Run("priamy UnmarshalTypeError → canonical + hint", func(t *testing.T) {
		ute := &json.UnmarshalTypeError{Value: "object", Type: reflect.TypeOf([]string{}), Field: "History.timeline", Offset: 10}
		f := repairFailureFrom(ute, `{"timeline":{}}`)
		if f.Field != "timeline" {
			t.Fatalf("Field=%q, čakám timeline", f.Field)
		}
		if f.ExpectedType != expectedJSONStringArray {
			t.Fatalf("ExpectedType=%q", f.ExpectedType)
		}
		if !strings.Contains(strings.ToLower(f.ActualShape), "object") {
			t.Fatalf("ActualShape=%q, čakám object hint", f.ActualShape)
		}
		if f.Detail != ute.Error() {
			t.Fatalf("Detail=%q, čakám %q", f.Detail, ute.Error())
		}
	})
	t.Run("obyčajná chyba → posledný fallback", func(t *testing.T) {
		plain := errors.New("boom")
		f := repairFailureFrom(plain, "some raw")
		if f.Detail != "boom" {
			t.Fatalf("Detail=%q, čakám boom", f.Detail)
		}
		if f.Field != "" {
			t.Fatalf("Field=%q, čakám prázdne", f.Field)
		}
		// shapeHint("", raw): "some raw" → wrong-shape trieda.
		if f.ActualShape == "" {
			t.Fatalf("ActualShape prázdny, čakám triedu tvaru")
		}
	})
}

// TestIsSlotError_CT4 — slot-wait chyba: nil → false, *ErrSlotWaitTimeout →
// true, context.Canceled → true, context.DeadlineExceeded → true, iná chyba →
// false.
func TestIsSlotError_CT4(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"slot wait timeout", &investigate.ErrSlotWaitTimeout{Priority: investigate.PrioP1, Ceiling: time.Second}, true},
		{"canceled", context.Canceled, true},
		{"deadline", context.DeadlineExceeded, true},
		{"iný error", errors.New("other"), false},
		{"zabalený slot", fmt.Errorf("wrap: %w", &investigate.ErrSlotWaitTimeout{Priority: investigate.PrioP1}), true},
	}
	for _, tc := range cases {
		if got := isSlotError(tc.err); got != tc.want {
			t.Fatalf("%s: isSlotError=%v, čakám %v", tc.name, got, tc.want)
		}
	}
}

// TestSafeUTF8Prefix_CT4 — najdlhší prefix ≤ maxBytes reznutý na UTF-8 hranici:
// maxBytes≤0 → prázdne, vstup ≤ maxBytes → identita, ASCII rez → identita dĺžky,
// viac-bajtový rez → neprereže pokračovanie (0b10xxxxxx).
func TestSafeUTF8Prefix_CT4(t *testing.T) {
	if got := safeUTF8Prefix([]byte("abc"), 0); len(got) != 0 {
		t.Fatalf("maxBytes=0: %q", got)
	}
	if got := safeUTF8Prefix([]byte("hello"), 100); string(got) != "hello" {
		t.Fatalf("krátke: %q", got)
	}
	ascii := bytes.Repeat([]byte("a"), 200)
	if got := safeUTF8Prefix(ascii, 50); len(got) != 50 {
		t.Fatalf("ASCII rez: len=%d, čakám 50", len(got))
	}
	// 3-bajtové znaky (€ = 0xE2 0x82 0xAC); rez v strede pokračovania → späť
	// na hranicu znaku.
	euro := bytes.Repeat([]byte("€"), 50) // 150 bajtov
	if got := safeUTF8Prefix(euro, 5); len(got) != 3 {
		t.Fatalf("UTF-8 rez: len=%d, čakám 3 (jedno €)", len(got))
	}
	if !utf8.ValidString(string(safeUTF8Prefix(euro, 5))) {
		t.Fatalf("rez nie je platný UTF-8")
	}
	// rez tesne po hranici znaku: 4 bajty = jedno € + začiatok ďalšieho → späť na 3.
	if got := safeUTF8Prefix(euro, 4); len(got) != 3 {
		t.Fatalf("rez 4 → %d, čakám 3", len(got))
	}
}

// TestTruncateEvidence_CT4 — DS-08 veľkostný strop: headBudget<64 fallback
// (malý strop), a patologický vstup s hustým escapingom (nulové bajty → \u0000)
// → dolaďovacia slučka scvakne head kým sa nezmestí pod strop (garancia ≤maxBytes
// + platný JSON + original_bytes).
func TestTruncateEvidence_CT4(t *testing.T) {
	t.Run("headBudget<64 fallback (malý strop)", func(t *testing.T) {
		raw := bytes.Repeat([]byte("a"), 2000)
		out, truncated, orig := TruncateEvidence(raw, 1087) // headBudget=1087-1024=63<64
		if !truncated {
			t.Fatalf("truncated=false, čakám true")
		}
		if orig != 2000 {
			t.Fatalf("orig=%d, čakám 2000", orig)
		}
		if len(out) > 1087 {
			t.Fatalf("out=%d bajtov > strop 1087", len(out))
		}
		var env evidenceEnvelope
		if err := json.Unmarshal(out, &env); err != nil {
			t.Fatalf("výsledok nie je JSON: %v", err)
		}
		if !env.Truncated || env.OriginalBytes != 2000 {
			t.Fatalf("obálka: truncated=%v orig=%d", env.Truncated, env.OriginalBytes)
		}
	})
	t.Run("patologický escaping → dolaďovacia slučka", func(t *testing.T) {
		// Nulové bajty sa v JSON eschapú na "\u0000" (6 bajtov/bajt) → marshaled
		// obálka prekračuje strop aj po prvom kole → slučka scvakáva head.
		raw := bytes.Repeat([]byte{0x00}, 3000)
		out, truncated, orig := TruncateEvidence(raw, 2000)
		if !truncated || orig != 3000 {
			t.Fatalf("truncated=%v orig=%d, čakám true/3000", truncated, orig)
		}
		if len(out) > 2000 {
			t.Fatalf("dolaďovacia slučka zlyhala: out=%d > 2000", len(out))
		}
		var env evidenceEnvelope
		if err := json.Unmarshal(out, &env); err != nil {
			t.Fatalf("patologický výsledok nie je JSON: %v", err)
		}
		if !strings.HasPrefix(string(raw), env.PayloadHead) {
			t.Fatalf("payload_head nie je prefix pôvodného obsahu")
		}
	})
}

// TestSubAgentRole_CT4 — modelconfig rola pre sub-agent typ vrátane default
// vetvy (neznámy typ → RoleLead).
func TestSubAgentRole_CT4(t *testing.T) {
	if got := subAgentRole(SubAgentSearch); got != modelconfig.RoleSearch {
		t.Fatalf("search: %s", got)
	}
	if got := subAgentRole(SubAgentVerify); got != modelconfig.RoleVerify {
		t.Fatalf("verify: %s", got)
	}
	if got := subAgentRole(SubAgentAnalyze); got != modelconfig.RoleAnalyze {
		t.Fatalf("analyze: %s", got)
	}
	if got := subAgentRole(SubAgentType("lead")); got != modelconfig.RoleLead {
		t.Fatalf("default (neznámy typ): %s, čakám RoleLead", got)
	}
}

// TestSubAgentKind_CT4 — investigate.AgentKind pre sub-agent typ vrátane default
// vetvy (neznámy typ → LeadAgent).
func TestSubAgentKind_CT4(t *testing.T) {
	if got := subAgentKind(SubAgentType("lead")); got != investigate.LeadAgent {
		t.Fatalf("default (neznámy typ): %s, čakám LeadAgent", got)
	}
	// známe typy zostávajú (nezávislé overenie mapovania).
	if got := subAgentKind(SubAgentSearch); got != investigate.SearchAgent {
		t.Fatalf("search: %s", got)
	}
}

// TestSubAgentAllowsUnknown_CT4 — neznámy sub-agent typ → false (fail-closed),
// call_agent → false vždy.
func TestSubAgentAllowsUnknown_CT4(t *testing.T) {
	if SubAgentAllows(SubAgentType("bogus"), "loki_query") {
		t.Fatalf("neznámy typ nemá povoliť žiadny nástroj")
	}
	if SubAgentAllows(SubAgentAnalyze, CallAgentToolName) {
		t.Fatalf("call_agent nemá byť povolený")
	}
	// whitespace trimming: " loki_query " zamietnutý aj pre search.
	if SubAgentAllows(SubAgentSearch, " write ") {
		t.Fatalf("non-whitelisted nástroj nemá byť povolený")
	}
}

// TestJoinOrNone_CT4 — comma-join reťazcov; prázdne → "none".
func TestJoinOrNone_CT4(t *testing.T) {
	if got := joinOrNone(nil); got != "none" {
		t.Fatalf("nil: %q, čakám none", got)
	}
	if got := joinOrNone([]string{}); got != "none" {
		t.Fatalf("empty: %q, čakám none", got)
	}
	if got := joinOrNone([]string{"ev-1", "ev-2"}); got != "ev-1, ev-2" {
		t.Fatalf("join: %q", got)
	}
	if got := joinOrNone([]string{"solo"}); got != "solo" {
		t.Fatalf("single: %q", got)
	}
}

// --- path-shaped helper s fake harness ---

// TestDoRefetch_CT4 — doRefetch: fetcher nil → refetch_error
// (ErrRefetchUnavailable); fetch chyba → refetch_error s textom; úspech →
// append evidence_id do accumulátora + toolResult správa s evidenceID +
// truncovaný head.
func TestDoRefetch_CT4(t *testing.T) {
	t.Run("fetcher nil → ErrRefetchUnavailable", func(t *testing.T) {
		l := &AgentLoop{log: nopLogger{}, lineTrunc: 50}
		msgs := &[]message{}
		var evidenceIDs []string
		parsed := &ModelResponse{Args: map[string]any{"evidence_id": "ev-1"}}
		l.doRefetch(context.Background(), parsed, msgs, &evidenceIDs)
		if len(*msgs) != 1 {
			t.Fatalf("msgs=%d, čakám 1 (refetch_error)", len(*msgs))
		}
		if !strings.Contains((*msgs)[0].content, ErrRefetchUnavailable.Error()) {
			t.Fatalf("content=%q, čakám refetch_error: %s", (*msgs)[0].content, ErrRefetchUnavailable.Error())
		}
		if len(evidenceIDs) != 0 {
			t.Fatalf("evidenceIDs=%v, čakám prázdne (fetch sa neuskutočnil)", evidenceIDs)
		}
	})
	t.Run("fetch chyba → refetch_error s textom", func(t *testing.T) {
		l := &AgentLoop{fetch: fakeErrFetcher{err: errors.New("storage down")}, log: nopLogger{}, lineTrunc: 50}
		msgs := &[]message{}
		var evidenceIDs []string
		parsed := &ModelResponse{Args: map[string]any{"evidence_id": "ev-1"}}
		l.doRefetch(context.Background(), parsed, msgs, &evidenceIDs)
		if !strings.Contains((*msgs)[0].content, "storage down") {
			t.Fatalf("content=%q, čakám chybový text", (*msgs)[0].content)
		}
		if len(evidenceIDs) != 0 {
			t.Fatalf("evidenceIDs=%v, čakám prázdne (fetch zlyhal)", evidenceIDs)
		}
	})
	t.Run("úspech → append evidence_id + toolResult", func(t *testing.T) {
		l := &AgentLoop{fetch: &fakeFetcher{raw: []byte(linesN(80))}, log: nopLogger{}, lineTrunc: 50}
		msgs := &[]message{}
		var evidenceIDs []string
		parsed := &ModelResponse{Args: map[string]any{"evidence_id": "ev-1"}}
		l.doRefetch(context.Background(), parsed, msgs, &evidenceIDs)
		if len(evidenceIDs) != 1 || evidenceIDs[0] != "ev-1" {
			t.Fatalf("evidenceIDs=%v, čakám [ev-1]", evidenceIDs)
		}
		if len(*msgs) != 1 || !(*msgs)[0].toolResult || (*msgs)[0].evidenceID != "ev-1" {
			t.Fatalf("toolResult správa neobsahuje evidence_id: %+v", (*msgs)[0])
		}
		// head je truncovaný per context policy (≤50 riadkov + marker).
		if !strings.Contains((*msgs)[0].content, "line-049") {
			t.Fatalf("truncovaný head chýba line-049: %q", (*msgs)[0].content)
		}
		if strings.Contains((*msgs)[0].content, "line-079") {
			t.Fatalf("head prekročil 50 riadkov")
		}
	})
}

// klCT4Raw — 60-riadková fixture pre key-line testy: riadok 53 nesie anchor
// entitu, zvyšok bez anchorov (jediný match = riadok 53).
func klCT4Raw(entity string) string {
	out := make([]string, 0, 60)
	for i := 1; i <= 60; i++ {
		if i == 53 {
			out = append(out, fmt.Sprintf("line-%03d entity=%s state=broken", i, entity))
			continue
		}
		out = append(out, fmt.Sprintf("line-%03d state=steady", i))
	}
	return strings.Join(out, "\n")
}

// TestDoRefetchKeyLineView_CT4 — requirement S2 (AK-1): doRefetch vracia
// KEY-LINE ENTITY-VIEW — riadky okolo anchor entity z PLNÉHO raw (window ±5;
// entita na riadku 53 je za head-50 hranicou), s tail truncation markerom, keď
// view nepokrýva celý raw (symetria s AK-1: "truncated marker ak window nie je
// celý raw"). Bez query (žiadne anchory) = byte-parita pôvodného
// truncateLines(raw, lineTrunc) — behavior-preserving fallback (#153 zóna).
func TestDoRefetchKeyLineView_CT4(t *testing.T) {
	const entity = "report-service.example.com"
	raw := klCT4Raw(entity)

	t.Run("query s entitou → riadok 53 vo view + marker", func(t *testing.T) {
		l := &AgentLoop{
			fetch:     &fakeFetcher{raw: []byte(raw), query: `{host="` + entity + `"}`},
			log:       nopLogger{},
			lineTrunc: 50,
		}
		msgs := &[]message{}
		var evidenceIDs []string
		l.doRefetch(context.Background(), &ModelResponse{Args: map[string]any{"evidence_id": "ev-1"}}, msgs, &evidenceIDs)
		if len(*msgs) != 1 {
			t.Fatalf("msgs=%d, čakám 1", len(*msgs))
		}
		content := (*msgs)[0].content
		// S8: prvý riadok je JSON príznak orezania (head-keep, riadková jednotka).
		if !strings.HasPrefix(content, textutil.TruncationFlagLinePrefix) {
			t.Fatalf("prvý riadok musí byť JSON príznak orezania: %q", content)
		}
		if want := textutil.TruncationFlagLine(true, 60, 58, textutil.LinesOmittedHint(60, 58)); !strings.HasPrefix(content, want+"\n") {
			t.Fatalf("príznak = %q, chcem %q", strings.SplitN(content, "\n", 2)[0], want)
		}
		if !strings.Contains(content, "entity="+entity) {
			t.Fatalf("riadok 53 (anchor entita) musí byť v entity-view: %q", content)
		}
		if !strings.HasSuffix(content, "... [truncated: 2 more lines]") {
			t.Fatal("tail marker (riadky 59..60 vynechané) musí byť prítomný")
		}
		if strings.Contains(content, "line-059") || strings.Contains(content, "line-060") {
			t.Fatal("riadky 59..60 nesmú byť vo view (bounded okno ±5)")
		}
	})

	t.Run("bez query → byte-parita truncateLines", func(t *testing.T) {
		raw80 := linesN(80)
		l := &AgentLoop{fetch: &fakeFetcher{raw: []byte(raw80)}, log: nopLogger{}, lineTrunc: 50}
		msgs := &[]message{}
		var evidenceIDs []string
		l.doRefetch(context.Background(), &ModelResponse{Args: map[string]any{"evidence_id": "ev-1"}}, msgs, &evidenceIDs)
		if got, want := (*msgs)[0].content, truncateLines(raw80, 50); got != want {
			t.Fatalf("bez query: content != truncateLines(raw,50)\ngot  %q\nwant %q", got, want)
		}
	})
}

// TestFetchEvidenceExcerpt_CT4 — fetchEvidenceExcerpt: nil fetcher → krátky
// záznam; chyba → záznam s eid + textom; úspech:
//   - malý evidence (< verifierExcerptMax) → celý, bez markeru;
//   - veľký evidence (> verifierExcerptMax) → FRESHEST-FIRST tail-keep: drží
//     POSLEDNÉ riadky, prvé riadky orezané, hlavička s počtami.
func TestFetchEvidenceExcerpt_CT4(t *testing.T) {
	l := &AgentLoop{log: nopLogger{}}
	if got := l.fetchEvidenceExcerpt(context.Background(), "ev-1", nil); !strings.Contains(got, "fetcher not wired") {
		t.Fatalf("nil fetcher: %q", got)
	}
	l.fetch = fakeErrFetcher{err: errors.New("nope")}
	if got := l.fetchEvidenceExcerpt(context.Background(), "ev-9", nil); !strings.Contains(got, "ev-9") || !strings.Contains(got, "nope") {
		t.Fatalf("fetch error: %q", got)
	}

	// Malý evidence (~4900 run < verifierExcerptMax 8192): celý, bez hlavičky;
	// S8: prvý riadok je príznak truncated=false (kompletný render, R2).
	small := linesN(500)
	l.fetch = &fakeFetcher{raw: []byte(small)}
	gotSmall := l.fetchEvidenceExcerpt(context.Background(), "ev-1", nil)
	if want := textutil.TruncationFlagLine(false, len([]rune(small)), len([]rune(small)), ""); !strings.HasPrefix(gotSmall, want+"\n"+small) {
		t.Fatalf("malý evidence: príznak=false + telo byte-identické, got %q", gotSmall)
	}
	if strings.Contains(gotSmall, "excerpt truncated") {
		t.Fatalf("malý evidence nesmie mať marker: %q", gotSmall)
	}

	// Veľký evidence (> 8192 run): tail-keep — najnovšie riadky prítomné, prvé
	// orezané, hlavička nesie runové počty, príznak je HNED za hlavičkou (W4).
	large := linesN(1500) // ~15000 run > verifierExcerptMax
	l.fetch = &fakeFetcher{raw: []byte(large)}
	got := l.fetchEvidenceExcerpt(context.Background(), "ev-1", nil)
	if !strings.HasPrefix(got, "[excerpt truncated:") {
		t.Fatalf("veľký evidence musí mať tail-keep hlavičku: %q", got)
	}
	head := strings.SplitN(got, "\n", 3)
	if len(head) < 3 || !strings.HasPrefix(head[1], textutil.TruncationFlagLinePrefix) {
		t.Fatalf("príznak musí byť DRUHÝ riadok (hned za zmrazenou hlavičkou): %q", got)
	}
	total := len([]rune(large))
	if want := textutil.TruncationFlagLine(true, total, verifierExcerptMax, textutil.RunesOmittedHint(total, verifierExcerptMax)); head[1] != want {
		t.Fatalf("príznak = %q, chcem %q", head[1], want)
	}
	if !strings.Contains(got, "line-1499") {
		t.Fatalf("freshest-first: posledný riadok (line-1499) musí byť prítomný: %q", got)
	}
	if strings.Contains(got, "line-000") {
		t.Fatalf("najstarší riadok (line-000) musí byť orezaný: %q", got)
	}
	if !strings.Contains(got, "of "+fmt.Sprintf("%d", len([]rune(large)))+" runes") {
		t.Fatalf("hlavička musí niesť celkový runový počet %d: %q", len([]rune(large)), got)
	}
}

// TestRunRepairTurn_CT4 — jeden repair LLM request cez scripted fakeLLM:
// úspech (validná odpoveď), LLM chyba → chatErr (wrapLLM reťaz), token exhaust →
// typed ErrBudgetTokens, druhý nevalidný parse → ErrProtocolError + WARN,
// extracted flag → Info log (nopLogger no-op).
func TestRunRepairTurn_CT4(t *testing.T) {
	newLoop := func(llm LLMClient) *AgentLoop {
		return NewAgentLoop(Config{LLMClient: llm})
	}
	guardSmall := func() *investigate.BudgetGuard {
		g := investigate.NewBudgetGuard(investigate.BudgetLimits{TokenTotal: 10}, time.Now)
		g.Begin(time.Now())
		return g
	}
	repair := repairFailure{Field: "action", Detail: "d"}
	in := baseInput()

	t.Run("úspech", func(t *testing.T) {
		llm := &fakeLLM{responses: []LLMResponse{resp(`{"action":"plan"}`, 1, 1)}}
		msgs := &[]message{}
		parsed, raw, err := newLoop(llm).runRepairTurn(context.Background(), in, guardSmall(), msgs, "raw-content", nil, repair)
		if err != nil {
			t.Fatalf("úspech: err=%v", err)
		}
		if parsed == nil || parsed.Action != ActionPlan {
			t.Fatalf("parsed=%+v, čakám plan", parsed)
		}
		if raw != `{"action":"plan"}` {
			t.Fatalf("raw=%q, čakám content repair odpovede", raw)
		}
		// repair inštrukcia + pôvodný content appendnuté do msgs.
		if len(*msgs) != 2 {
			t.Fatalf("msgs=%d, čakám 2 (assistant raw + user repair inštrukcia)", len(*msgs))
		}
	})
	t.Run("LLM chyba → chatErr (wrapLLM)", func(t *testing.T) {
		llm := &fakeLLM{} // žiadne odpovede → Complete vracia chybu
		msgs := &[]message{}
		_, raw, err := newLoop(llm).runRepairTurn(context.Background(), in, guardSmall(), msgs, "orig", nil, repair)
		if err == nil {
			t.Fatalf("LLM chyba: err=nil, čakám chatErr")
		}
		if !errors.Is(err, ErrLLMUnavailable) {
			t.Fatalf("err=%v, čakám wrapLLM → ErrLLMUnavailable", err)
		}
		if raw != "orig" {
			t.Fatalf("raw=%q, čakám orig (transportná chyba vracia pôvodný content)", raw)
		}
	})
	t.Run("token exhaust → ErrBudgetTokens", func(t *testing.T) {
		llm := &fakeLLM{responses: []LLMResponse{resp(`{"action":"plan"}`, 100, 100)}}
		msgs := &[]message{}
		_, raw, err := newLoop(llm).runRepairTurn(context.Background(), in, guardSmall(), msgs, "c", nil, repair)
		if !errors.Is(err, investigate.ErrBudgetTokens) {
			t.Fatalf("err=%v, čakám ErrBudgetTokens", err)
		}
		if raw != `{"action":"plan"}` {
			t.Fatalf("raw=%q, čakám content odpovede", raw)
		}
	})
	t.Run("druhý nevalidný parse → ErrProtocolError + WARN", func(t *testing.T) {
		llm := &fakeLLM{responses: []LLMResponse{resp(`{bad json`, 1, 1)}}
		msgs := &[]message{}
		_, raw, err := newLoop(llm).runRepairTurn(context.Background(), in, guardSmall(), msgs, "c", nil, repair)
		if !errors.Is(err, ErrProtocolError) {
			t.Fatalf("err=%v, čakám ErrProtocolError", err)
		}
		if raw != `{bad json` {
			t.Fatalf("raw=%q, čakám content odpovede", raw)
		}
	})
	t.Run("extracted flag → Info log", func(t *testing.T) {
		// fenced JSON blok → parseModelResponseExt vracia extracted=true.
		llm := &fakeLLM{responses: []LLMResponse{resp("```json\n{\"action\":\"plan\"}\n```", 1, 1)}}
		msgs := &[]message{}
		parsed, _, err := newLoop(llm).runRepairTurn(context.Background(), in, guardSmall(), msgs, "c", nil, repair)
		if err != nil {
			t.Fatalf("extracted: err=%v", err)
		}
		if parsed == nil || parsed.Action != ActionPlan {
			t.Fatalf("parsed=%+v, čakám plan (extrahovaný z fenced bloku)", parsed)
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
