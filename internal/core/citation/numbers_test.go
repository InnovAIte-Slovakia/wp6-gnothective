// S-5 (requirement, defekt H4) — numeric grounding testy: extrakcia
// číselných tokenov (timestamp/clock/quantity) + AK-3 dôkaz, že halucinované
// číslo v proze claimu FAILuje gate (number_mismatch), zatiaľ čo podporené
// čísla (vrátane fraction-prefix skrátenia a čísel v SourceQuery) PASSujú.
// derived_from marker deklaruje provenance odvodených čísel a je validovaný
// existenciou deklarovaných evidence id.
package citation

import (
	"context"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// numTokensText — pomocník: texty tokenov podľa druhu (deterministické poradie).
func numTokensText(s string, kind byte) []string {
	var out []string
	for _, tok := range numericTokens(s) {
		if tok.kind == kind {
			out = append(out, tok.text)
		}
	}
	return out
}

// TestNumericTokensExtraction — kalibrácia lexikónu: hodnoty dôkazu sa
// extrahujú, identifikátory/časové okná/IP/CIDR/modelové mená sa maskujú.
func TestNumericTokensExtraction(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		kind  byte
		want  []string
		denyk []string
	}{
		{
			name: "counts 1 OK/4 FAILURE", text: "Judgment results - 1 OK, 4 FAILURE out of 5 logs",
			kind: 'n', want: []string{"1", "4", "5"},
		},
		{
			name: "timestamp keeps fraction", text: "emit 2026-10-18T18:35:24.353Z",
			kind: 't', want: []string{"2026-10-18t18:35:24.353z"},
		},
		{
			name: "clock without timestamp", text: "seen at 18:35:24.353Z",
			kind: 'c', want: []string{"18:35:24.353"},
		},
		{
			name: "time window masked", text: "in the 18:10-18:20 UTC window",
			kind: 'n', want: nil,
		},
		{
			name: "time window with seconds masked", text: "during 09:00–09:22Z",
			kind: 'n', want: nil,
		},
		{
			name: "IP and CIDR masked", text: "pod_ip=203.0.113.111 in the same /24",
			kind: 'n', want: nil,
		},
		{
			name: "model name masked", text: "model hosted_vllm/mistral-small-3.2-24b-instruct-awq-w4a16",
			kind: 'n', want: nil,
		},
		{
			name: "uuid and trace id masked", text: "evidence 01a1504c-799c-7ef3-b6ab-6e61e03fd6c0 trace 0aba0a440525341cc7a83b1d429d0589",
			kind: 'n', want: nil,
		},
		{
			name: "decimal rate and percent kept", text: "rate 0.0011904761904761904 (95%)",
			kind: 'n', want: []string{"0.0011904761904761904", "95%"},
		},
		{
			name: "cardinality summary 10+ skipped", text: "across 10+ executions",
			kind: 'n', want: nil,
		},
		{
			name: "quantity with unit word kept", text: "a 4-day-old window",
			kind: 'n', want: []string{"4"},
		},
		{
			name: "key=value counts kept", text: "findings=101 rows=69",
			kind: 'n', want: []string{"101", "69"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := numTokensText(tc.text, tc.kind)
			if len(got) != len(tc.want) {
				t.Fatalf("tokeny(%q, kind=%c) = %v, čakám %v", tc.text, tc.kind, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("tokeny(%q) = %v, čakám %v", tc.text, got, tc.want)
				}
			}
		})
	}
}

// numAK3Evidence — citovaná evidence AK-3: obsahuje 18:35:24.072Z a slovo
// "Judgment results", ale NIE 18:35:24.353Z ani počty 1/4/5.
const numAK3Evidence = "2026-10-18T18:35:24.072Z | Flow 'checkout-canary-judge': Judgment results"

// numAK3Store — fake store s jedinou citovanou evidenciou.
func numAK3Store(raw string) *fakeStore {
	return &fakeStore{data: map[string][]byte{"ev-ak3": []byte(raw)}}
}

// TestGateNumberGroundingAK3HallucinatedNumberFails — AK-3 (H4): claim cituje
// timestamp 18:35:24.353Z a počty "1 OK/4 FAILURE", ktoré v citovanej evidence
// NIE sú → gate FAILuje s number_mismatch (pred S-5 prešiel: excerpt aj entity
// krok boli splnené).
func TestGateNumberGroundingAK3HallucinatedNumberFails(t *testing.T) {
	store := numAK3Store(numAK3Evidence)
	report := reportWithClaims(agentloop.Claim{
		Text:           "Judgment results at 2026-10-18T18:35:24.353Z were 1 OK/4 FAILURE out of 5 logs",
		EvidenceIDs:    []string{"ev-ak3"},
		QuotedEvidence: []string{"Judgment results"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("verdiktov = %d, want 1", len(verdicts))
	}
	v := verdicts[0]
	if v.Pass {
		t.Fatal("halucinované číslo prešlo gate — H4 diera nie je zatvorená")
	}
	if v.Reason != ReasonNumberMismatch {
		t.Fatalf("reason = %q, čakám %q", v.Reason, ReasonNumberMismatch)
	}
	if v.Number != "2026-10-18t18:35:24.353z" {
		t.Fatalf("Number = %q, čakám halucinovaný timestamp", v.Number)
	}
	if got, want := v.Detail(), `citation gate: numeric token "2026-10-18t18:35:24.353z" is not present in cited evidence`; got != want {
		t.Fatalf("Detail = %q, čakám %q", got, want)
	}
}

// TestGateNumberGroundingSupportedPasses — podporené čísla prejdú: fraction
// prefix (báza .950820166 vs claim .950 — GS-006), clock časť timestampu bázy,
// a číslo prítomné len v SourceQuery (Zabbix trigger id — GS-128).
func TestGateNumberGroundingSupportedPasses(t *testing.T) {
	cases := []struct {
		name  string
		raw   string
		query string
		claim string
	}{
		{
			name:  "fraction prefix",
			raw:   "2026-10-08T09:23:50.950820166Z | MCP client run_with_session failed",
			claim: "MCP client run_with_session failed at 2026-10-08T09:23:50.950Z",
		},
		{
			name:  "clock from base timestamp",
			raw:   "2026-10-18T18:35:24.072Z | Judgment results - 5 logs",
			claim: "Judgment results at 18:35:24.072 were 5 logs",
		},
		{
			name:  "number only in source query",
			raw:   "comments=[GPU]: GPU utilization is very high",
			query: `{"triggerids":["48250"]}`,
			claim: "GPU utilization is very high for trigger 48250",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{
				data:    map[string][]byte{"ev-num": []byte(tc.raw)},
				sources: map[string]string{"ev-num": tc.query},
			}
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.claim,
				EvidenceIDs:    []string{"ev-num"},
				QuotedEvidence: []string{"GPU utilization is very high"},
			})
			if tc.name == "fraction prefix" {
				report.Claims[0].QuotedEvidence = []string{"MCP client run_with_session failed"}
			}
			if tc.name == "clock from base timestamp" {
				report.Claims[0].QuotedEvidence = []string{"Judgment results"}
			}
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 || !verdicts[0].Pass {
				t.Fatalf("verdikt = %+v, čakám PASS (podporené číslo)", verdicts)
			}
		})
	}
}

// TestGateNumberGroundingDerivedFromUnionS5d — S-5d: derived_from
// marker už NEVYNECHÁVA claim z numerického kroku. Čísla odvodené z viacerých
// riadkov sa overujú voči ZJEDNOTENIU primárnych citovaných báz a
// derived_from báz:
//   - číslo len v derived_from báze → PASS (union),
//   - číslo v žiadnej deklarovanej báze → FAIL number_mismatch (pôvodný
//     blanket skip schovával halucináciu za marker),
//   - bez markera zostáva pôvodná semantika (číslo mimo primárnej bázy FAIL),
//   - deklarované id musí existovať (inak evidence_not_found — krok 1b).
func TestGateNumberGroundingDerivedFromUnionS5d(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"ev-window":  []byte("2026-10-14T19:16:39.117Z -> 2026-10-14T19:26:39.117Z executing window"),
		"ev-derived": []byte("run history: 154 executions in the 4-day-old retention window"),
	}}
	base := agentloop.Claim{
		Text:           "4-day-old window (2026-10-14T19:16:39 -> 2026-10-14T19:26:39) keeps re-running after 154 executions",
		EvidenceIDs:    []string{"ev-window"},
		QuotedEvidence: []string{"executing window"},
	}
	gate := func(t *testing.T, cl agentloop.Claim) Verdict {
		t.Helper()
		verdicts, err := Gate(context.Background(), reportWithClaims(cl), store, DefaultThreshold)
		if err != nil {
			t.Fatalf("Gate: %v", err)
		}
		if len(verdicts) != 1 {
			t.Fatalf("verdiktov = %d, čakám 1", len(verdicts))
		}
		return verdicts[0]
	}

	t.Run("union derived base grounds numbers", func(t *testing.T) {
		withDecl := base
		withDecl.DerivedFrom = []string{"ev-derived"}
		if v := gate(t, withDecl); !v.Pass {
			t.Fatalf("derived_from union = %+v, čakám PASS (4 aj 154 sú v derived báze)", v)
		}
	})

	t.Run("number in no declared base still fails", func(t *testing.T) {
		withDecl := base
		withDecl.DerivedFrom = []string{"ev-derived"}
		withDecl.Text = "4-day-old window (2026-10-14T19:16:39 -> 2026-10-14T19:26:39) keeps re-running after 999 executions"
		v := gate(t, withDecl)
		if v.Pass || v.Reason != ReasonNumberMismatch || v.Number != "999" {
			t.Fatalf("derived_from bez podpory = %+v, čakám number_mismatch 999 (blanket skip skončil)", v)
		}
	})

	t.Run("without marker unchanged", func(t *testing.T) {
		v := gate(t, base)
		if v.Pass || v.Reason != ReasonNumberMismatch {
			t.Fatalf("bez derived_from = %+v, čakám number_mismatch (154 nie je v primárnej báze)", v)
		}
	})

	t.Run("missing derived id", func(t *testing.T) {
		withMissing := base
		withMissing.DerivedFrom = []string{"ev-does-not-exist"}
		v := gate(t, withMissing)
		if v.Pass || v.Reason != ReasonEvidenceNotFound || v.EvidenceID != "ev-does-not-exist" {
			t.Fatalf("chýbajúci derived_from = %+v, čakám evidence_not_found ev-does-not-exist", v)
		}
	})
}

// TestNumericTokensTimestampFracMismatch — rovnaká sekunda, iné zlomky NIE je
// zhoda (H4 jadro: .353 vs .072 v tej istej sekunde).
func TestNumericTokensTimestampFracMismatch(t *testing.T) {
	if timeTokenMatches("18:35:24.353", "18:35:24.072") {
		t.Fatal("clock .353 matchol .072 — numerický grounding by nechytil H4")
	}
	if !timeTokenMatches("18:35:24.072", "18:35:24.072198719") {
		t.Fatal("clock bez zlomkov musí matchovať bázu s presnejšími zlomkami")
	}
}

// TestNumericTokensMaximalRunsS5b — S-5b: číslo = MAXIMÁLNY
// súvislý run; časové/CIDR/TZ kontexty nesmú produkovať orphan fragmenty
// ("00" z 08:00Z–12:00Z, "59" z 23:58/23:59, "0000" z +0000) a "3.4.5" je
// jeden token, nie "3.4"+"5". Legitímne quantity zostávajú nedotknuté.
func TestNumericTokensMaximalRunsS5b(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{name: "08:00Z–12:00Z no orphan 00", text: "outage from 08:00Z–12:00Z", want: nil},
		{name: "D1 ISO T-prefixed clock range no orphan 00", text: "nothing in 2026-10-19T08:00Z–12:00Z", want: nil},
		{name: "D1 raw seconds-less ISO range no quantity", text: `in from 2026-10-19T08:00:00Z to 2026-10-19T12:00:00Z`, want: nil},
		{name: "08:00/09:00 CIDR-adjacent no orphan", text: "window 08:00/09:00 overlap", want: nil},
		{name: "23:58/23:59 no orphan 59", text: "E1018 23:58/23:59 repeated", want: nil},
		{name: "3.4.5 one maximal run", text: "release 3.4.5 shipped", want: []string{"3.4.5"}},
		{name: "+0000 TZ offset masked", text: "request at 16:11:56 +0000", want: nil},
		{name: "CIDR /24 still masked", text: "pod ip in the same /24", want: nil},
		{name: "legit quantities preserved", text: "50 rows, 72 errors, 401 status, 5 % and 201 series", want: []string{"50", "72", "401", "5", "201"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := numTokensText(tc.text, 'n')
			if len(got) != len(tc.want) {
				t.Fatalf("tokeny(%q, kind=n) = %v, čakám %v", tc.text, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("tokeny(%q) = %v, čakám %v", tc.text, got, tc.want)
				}
			}
		})
	}
}

// TestNumericTokensWindowMetaS5c — S-5c(b): čísla window-meta
// fráz (truncation header „zobrazených posledných N z M riadkov" a anglické
// „last N of M rows" / „showing N of M" / „top N of M" / „N of M rows") nie
// sú hodnoty dôkazu — nesmú sa stať required numeric tokenmi claimu. Genuine
// quantities a timestampy zostávajú nedotknuté.
func TestNumericTokensWindowMetaS5c(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{name: "issue anchor last 50 of 72 rows", text: "Model catalog (last 50 of 72 rows) contains entries like mistral-small-3.2-24b", want: nil},
		{name: "showing N of M", text: "showing 20 of 100 results", want: nil},
		{name: "top N of M entries", text: "top 10 of 500 entries", want: nil},
		{name: "N of M rows", text: "7 of 41 rows delivered", want: nil},
		{name: "sk truncation header phrase", text: "zobrazených posledných 100 z 19096 riadkov", want: nil},
		{name: "sk last N of M", text: "posledných 50 z 72 riadkov", want: nil},
		{name: "D2 N-row window", text: "not visible within the returned 50-row window", want: nil},
		{name: "D2 N-item window", text: "within the returned 50-item window", want: nil},
		{name: "D2 window of N rows", text: "within a window of 50 rows", want: nil},
		{name: "D2 sk N-riadkové okno", text: "vrátené 50-riadkové okno", want: nil},
		{name: "D2 sk okno N riadkov", text: "okno 50 riadkov", want: nil},
		{name: "genuine quantities stay required", text: "50 % of pods and 72 pods", want: []string{"50", "72"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := numTokensText(tc.text, 'n')
			if len(got) != len(tc.want) {
				t.Fatalf("tokeny(%q, kind=n) = %v, čakám %v", tc.text, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("tokeny(%q) = %v, čakám %v", tc.text, got, tc.want)
				}
			}
		})
	}
	// Timestamp path nesmie byť window-meta maskou dotknutý.
	if got := numTokensText("reported on 2026-10-19", 't'); len(got) != 1 || got[0] != "2026-10-19" {
		t.Fatalf("timestamp tokeny = %v, čakám [2026-10-19]", got)
	}
}

// TestGateNumberGroundingWindowMetaExcludedS5c — S-5c(b)
// claim case #1 („Model catalog (last 50 of 72 rows) …") prejde
// numerickým krokom, lebo 50/72 sú window meta, nie hodnoty. Genuine číslo
// mimo deklarovanej bázy naďalej FAILuje number_mismatch.
func TestGateNumberGroundingWindowMetaExcludedS5c(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"ev-catalog": []byte("Model catalog listing for all services"),
	}}
	cases := []struct {
		name     string
		text     string
		wantPass bool
		wantNum  string
	}{
		{name: "issue anchor en", text: "Model catalog (last 50 of 72 rows) shows the listing", wantPass: true},
		{name: "sk truncation header quote", text: "[limit: zobrazených posledných 100 z 19096 riadkov] Model catalog listing", wantPass: true},
		{name: "genuine number outside base still fails", text: "Model catalog (last 50 of 72 rows) shows 999 replicas", wantPass: false, wantNum: "999"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.text,
				EvidenceIDs:    []string{"ev-catalog"},
				QuotedEvidence: []string{"Model catalog listing"},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, čakám 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.wantPass {
				t.Fatalf("verdikt = %+v, čakám Pass=%v", v, tc.wantPass)
			}
			if !tc.wantPass && (v.Reason != ReasonNumberMismatch || v.Number != tc.wantNum) {
				t.Fatalf("verdikt = %+v, čakám number_mismatch %q", v, tc.wantNum)
			}
		})
	}
}

// TestTimeTokenMatchesInstantToleranceS5a — S-5a: timestampy sa
// porovnávajú ako okamihy s toleranciou ±2 s (ingest vs klog pole), ale
// tolerancia je instant-scoped a NIKDY neprepíše H4 fraction-mismatch
// (.353 vs .072 zostáva FAIL).
func TestTimeTokenMatchesInstantToleranceS5a(t *testing.T) {
	cases := []struct {
		name  string
		claim string
		base  string
		want  bool
	}{
		{name: "iso 1.76 s skew", claim: "2026-10-19t17:19:30", base: "2026-10-19t17:19:31.760304948z", want: true},
		{name: "klog fraction exact", claim: "2026-10-19t17:18:29.121174", base: "2026-10-19t17:18:29.121174", want: true},
		{name: "fraction prefix in space separator form", claim: "2026-10-19t17:18:29.121174", base: "2026-10-19 17:18:29.121174000", want: true},
		{name: "boundary 3 s apart", claim: "2026-10-19t17:19:30", base: "2026-10-19t17:19:33", want: false},
		{name: "fraction mismatch stays fail", claim: "2026-10-19t18:35:24.353z", base: "2026-10-19t18:35:24.072z", want: false},
		{name: "clock 1.76 s skew", claim: "17:19:30", base: "17:19:31.760304948", want: true},
		{name: "clock 3 s apart", claim: "17:19:30", base: "17:19:33", want: false},
		{name: "date-only prefix unchanged", claim: "2026-10-19", base: "2026-10-19t17:19:30z", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := timeTokenMatches(tc.claim, tc.base); got != tc.want {
				t.Fatalf("timeTokenMatches(%q, %q) = %v, čakám %v", tc.claim, tc.base, got, tc.want)
			}
		})
	}
}

// TestRawInstantsKlogClockS5a — S-5a: univerzum registruje OBA
// kandidátske okamihy riadku (ingest ISO pole + klog clock s dátumom riadku).
func TestRawInstantsKlogClockS5a(t *testing.T) {
	entries := rawInstants(`2026-10-19T17:19:31.760304948Z | E1019 17:19:30.820767       1 reflector.go:227] "Failed to watch"`)
	if len(entries) != 2 {
		t.Fatalf("rawInstants = %d instantov, čakám 2 (ingest + klog): %+v", len(entries), entries)
	}
	want := []time.Time{
		time.Date(2026, 10, 19, 17, 19, 31, 760304948, time.UTC),
		time.Date(2026, 10, 19, 17, 19, 30, 820767000, time.UTC),
	}
	for i := range want {
		if !entries[i].at.Equal(want[i]) {
			t.Fatalf("instant[%d] = %v, čakám %v (rawInstants: %+v)", i, entries[i].at, want[i], entries)
		}
	}
}

// TestGateNumberGroundingTimestampInstantS5a — S-5a gate-level
// anchory: bec62db8 ingest vs klog 2-field skew (Δ<2 s) PASSuje, claim
// s klog zlomkom v ISO tvare PASSuje, klog dátum+čas combo PASSuje; 3 s
// vzdialené okamihy zostávajú FAIL (number_mismatch).
func TestGateNumberGroundingTimestampInstantS5a(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		claim    string
		wantPass bool
		wantNum  string
	}{
		{
			name:     "bec62db8 ingest vs klog 2-field skew",
			raw:      `2026-10-19T17:19:31.760304948Z | E1019 17:19:30.820767       1 reflector.go:227] "Failed to watch" err="failed to list"`,
			claim:    "Failed to watch at 2026-10-19T17:19:30",
			wantPass: true,
		},
		{
			name:     "claim fraction from klog field",
			raw:      `2026-10-19T17:18:29.760251387Z | E1019 17:18:29.121174       1 reflector.go:227] "Failed to watch"`,
			claim:    "Failed to watch at 2026-10-19T17:18:29.121174",
			wantPass: true,
		},
		{
			name:     "klog date+clock combo claim",
			raw:      `2026-10-19T16:43:44.512Z | E1019 16:43:43.900       1 reflector.go:227] "Failed to watch"`,
			claim:    "Failed to watch at 2026-10-19 16:43:43",
			wantPass: true,
		},
		{
			name:     "boundary 3 s apart fails",
			raw:      `2026-10-19T17:19:33.100Z | reflector.go:227] "Failed to watch"`,
			claim:    "Failed to watch at 2026-10-19T17:19:30",
			wantPass: false,
			wantNum:  "2026-10-19t17:19:30",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{data: map[string][]byte{"ev-ts": []byte(tc.raw)}}
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.claim,
				EvidenceIDs:    []string{"ev-ts"},
				QuotedEvidence: []string{"Failed to watch"},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, want 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.wantPass {
				t.Fatalf("verdict = %+v, čakám pass=%v", v, tc.wantPass)
			}
			if !tc.wantPass {
				if v.Reason != ReasonNumberMismatch {
					t.Fatalf("reason = %q, čakám %q", v.Reason, ReasonNumberMismatch)
				}
				if tc.wantNum != "" && v.Number != tc.wantNum {
					t.Fatalf("Number = %q, čakám %q", v.Number, tc.wantNum)
				}
			}
		})
	}
}

// TestGateNumberGroundingTruePositive401S5a — AK-2 guard (fa4aa2d5
// claim 14): citovaná báza nesie len "201 series", takže 401 musí zostať
// TRUE POSITIVE (number_mismatch) — tolerance S-5a nesmie prepustiť
// vymyslenú hodnotu.
func TestGateNumberGroundingTruePositive401S5a(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"ev-401": []byte(`query litellm_proxy_failed_requests_metric_total returned 201 series, none matched filter requested_model=~".*mistral.*"`),
	}}
	report := reportWithClaims(agentloop.Claim{
		Text:           `Query returned 201 series and no 401 entry`,
		EvidenceIDs:    []string{"ev-401"},
		QuotedEvidence: []string{"returned 201 series"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("verdiktov = %d, want 1", len(verdicts))
	}
	v := verdicts[0]
	if v.Pass || v.Reason != ReasonNumberMismatch || v.Number != "401" {
		t.Fatalf("verdict = %+v, čakám FAIL number_mismatch 401 (AK-2 true positive)", v)
	}
}

// TestNumericClaimTokensTemporalModifiersB1 — B1 (review finding)
// claim-side modifikátorové tvary (±N, N±M, ~N, ≈N, approx/around/about N,
// intervaly N-M / N–M / N to M) nesmú vyrobiť required numerický token
// claimu, kým bázová extrakcia (numericTokens) tie isté čísla VIDÍ —
// univerzum sa nesmie meniť (exemption je claim-side only).
func TestNumericClaimTokensTemporalModifiersB1(t *testing.T) {
	cases := []struct {
		name      string
		text      string
		wantClaim []string
		wantBase  []string
	}{
		{name: "±N tolerancia", text: "error rate ±5 min around the deploy", wantClaim: nil, wantBase: []string{"5"}},
		{name: "N±M tolerancia", text: "jitter 50±5 ms observed", wantClaim: nil, wantBase: []string{"50", "5"}},
		{name: "±N s medzerou", text: "drift ± 5 s in the window", wantClaim: nil, wantBase: []string{"5"}},
		{name: "~N približne", text: "the queue drained in ~30 s", wantClaim: nil, wantBase: []string{"30"}},
		{name: "≈N približne", text: "round trip ≈12 ms", wantClaim: nil, wantBase: []string{"12"}},
		{name: "approx N", text: "approx 3 min of retries", wantClaim: nil, wantBase: []string{"3"}},
		{name: "around N", text: "around 5 % of pods restarted", wantClaim: nil, wantBase: []string{"5"}},
		{name: "about N", text: "about 200 rows affected", wantClaim: nil, wantBase: []string{"200"}},
		{name: "interval N-M", text: "latency 3-5 min at peak", wantClaim: nil, wantBase: []string{"3-5"}},
		{name: "interval N–M (en dash)", text: "timeout 10–20 ms", wantClaim: nil, wantBase: []string{"10", "20"}},
		{name: "interval N to M", text: "from 3 to 5 min elapsed", wantClaim: nil, wantBase: []string{"3", "5"}},
		{name: "modifikátor + plain číslo", text: "peak 42 req/s with ±5 min tolerance", wantClaim: []string{"42"}, wantBase: []string{"42", "5"}},
		{name: "interval + plain číslo", text: "3-5 min window, 42 errors", wantClaim: []string{"42"}, wantBase: []string{"3-5", "42"}},
		{name: "plain číslo nezmenené", text: "latency 250 ms", wantClaim: []string{"250"}, wantBase: []string{"250"}},
		{name: "čiarka v desatinnom modifikátore", text: "drift ±2,5 s", wantClaim: nil, wantBase: []string{"2,5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claim := numTokensTextClaim(tc.text, 'n')
			if !equalStrings(claim, tc.wantClaim) {
				t.Fatalf("claim tokeny(%q) = %v, čakám %v", tc.text, claim, tc.wantClaim)
			}
			base := numTokensText(tc.text, 'n')
			if !equalStrings(base, tc.wantBase) {
				t.Fatalf("bázové tokeny(%q) = %v, čakám %v (univerzum sa nesmie meniť)", tc.text, base, tc.wantBase)
			}
		})
	}
	// Timestamp claimu nesmie byť modifikátorovou maskou dotknutý.
	if got := numTokensTextClaim("at 2026-10-18T18:35:24.353Z ±5 min", 't'); len(got) != 1 || got[0] != "2026-10-18t18:35:24.353z" {
		t.Fatalf("claim timestamp tokeny = %v, čakám [2026-10-18t18:35:24.353z]", got)
	}
	// Časové okno nesmie po maske vyrobiť orphan fragmenty.
	if got := numTokensTextClaim("during 09:00–09:22Z window", 'n'); got != nil {
		t.Fatalf("claim quantity tokeny časového okna = %v, čakám nil", got)
	}
}

// numTokensTextClaim — pomocník: texty claim-side tokenov podľa druhu.
func numTokensTextClaim(s string, kind byte) []string {
	var out []string
	for _, tok := range numericClaimTokens(s) {
		if tok.kind == kind {
			out = append(out, tok.text)
		}
	}
	return out
}

// equalStrings — porovnanie dvoch zoznamov tokenov (nil == prázdny).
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

// TestGateNumberGroundingTemporalModifiersB1 — B1 (review finding)
// claim s modifikátorovým tvarom prejde numerickým krokom, hoci presná
// hodnota v báze nie je (tolerancia/odhad nie je tvrdenie o hodnote);
// fabricated plain číslo aj obyčajné nepodložené číslo FAILujú ako doteraz.
func TestGateNumberGroundingTemporalModifiersB1(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"ev-latency": []byte("2026-10-27T10:12:44Z level=warn host=web01 msg=\"latency spike detected on proxy\""),
	}}
	cases := []struct {
		name     string
		text     string
		wantPass bool
		wantNum  string
	}{
		{name: "±N tolerancia bez hodnoty v báze", text: "latency spike detected on web01 with ±5 min tolerance", wantPass: true},
		{name: "~N približne bez hodnoty v báze", text: "latency spike detected on web01 for ~30 s", wantPass: true},
		{name: "approx N bez hodnoty v báze", text: "latency spike detected on web01 approx 3 min", wantPass: true},
		{name: "interval 3-5 min bez hodnôt v báze", text: "latency spike detected on web01 for 3-5 min", wantPass: true},
		{name: "interval 10–20 ms bez hodnôt v báze", text: "latency spike detected on web01 within 10–20 ms", wantPass: true},
		{name: "modifikátor + fabricated plain číslo", text: "latency spike detected on web01 with ±5 min tolerance and 42 retries", wantPass: false, wantNum: "42"},
		{name: "plain číslo mimo bázy nezmenené", text: "latency spike detected on web01 with 250 retries", wantPass: false, wantNum: "250"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.text,
				EvidenceIDs:    []string{"ev-latency"},
				QuotedEvidence: []string{"latency spike detected"},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, čakám 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.wantPass {
				t.Fatalf("verdikt = %+v, čakám Pass=%v", v, tc.wantPass)
			}
			if !tc.wantPass && (v.Reason != ReasonNumberMismatch || v.Number != tc.wantNum) {
				t.Fatalf("verdikt = %+v, čakám number_mismatch %q", v, tc.wantNum)
			}
		})
	}
}

// TestNumericTokensFlagLineExemptD5 — D5 (review finding): JSON príznak
// orezania renderu (R2) nesie total/shown/K v omitted_hint — to sú
// metadata renderu, nie hodnoty dôkazu; extrakcia ich nesmie vidieť (rovnaká
// trieda výnimky ako window-meta fráza SK tail-keep hlavičky
// S-5c(b)). Čísla zo SKUTOČNÝCH obsahových riadkov okolo príznaku sa
// extrahujú ďalej — maska nesmie byť širšia než príznak.
func TestNumericTokensFlagLineExemptD5(t *testing.T) {
	truncatedFlag := `{"truncated": true, "total": 78, "shown": 11, "omitted_hint": "67 entries not shown; refine the query or fetch full payload"}`
	completeFlag := `{"truncated": false, "total": 5, "shown": 5, "omitted_hint": ""}`
	skHeader := "[limit: zobrazených posledných 11 z 78 riadkov, 67 najstarších orezaných]"
	cases := []struct {
		name string
		text string
		want []string
	}{
		{name: "samotný orezaný príznak", text: truncatedFlag, want: nil},
		{name: "kompletný príznak (truncated=false)", text: completeFlag, want: nil},
		// Chvost SK hlavičky („K najstarších orezaných") je pôvodný surface
		// S-5c(b) — D5 ho NEMENÍ; pinuje sa, že príznak za hlavičkou
		// NEPRIDÁ žiadne ďalšie číslo (78/11/67 z flagu sú preč, ostáva len 67
		// z hlavičky, ktoré tam bolo aj predtým).
		{name: "príznak za bajtovo zmrazenou SK hlavičkou nepridá čísla", text: skHeader + "\n" + truncatedFlag, want: []string{"67"}},
		{name: "obsahové čísla okolo príznaku ostávajú", text: skHeader + "\n" + truncatedFlag + "\ncarrier errors=72 and 7 pods", want: []string{"67", "72", "7"}},
		// Príznak vložený do jedného riadku s prozou: maže sa LEN JSON objekt,
		// číslo za ním (72) ostáva hodnotou dôkazu.
		{name: "inline príznak + prozaické číslo na tom istom riadku", text: truncatedFlag + " carrier errors=72", want: []string{"72"}},
		{name: "riadok začínajúci slovom total nie je príznak", text: "total 78 endpoints listed", want: []string{"78"}},
		{name: "príznak s odsadením", text: "  " + truncatedFlag, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := numTokensText(tc.text, 'n')
			if !equalStrings(got, tc.want) {
				t.Fatalf("tokeny(%q) = %v, čakám %v", tc.text, got, tc.want)
			}
		})
	}
	// Claim-side extrakcia (numericClaimTokens) používa tú istú masku —
	// príznak v proze claimu nevytvorí required token.
	if got := numTokensTextClaim(truncatedFlag, 'n'); got != nil {
		t.Fatalf("claim tokeny príznaku = %v, čakám nil", got)
	}
}

// TestGateNumberGroundingFlagLineExemptD5 — D5 (review finding): claim
// citujúci JSON príznak orezania nevyprodukuje number_mismatch na
// total/shown/K (pred výnimkou by 78/11/67 boli required tokeny mimo bázy);
// skutočné číslo mimo bázy naďalej FAILuje number_mismatch.
func TestGateNumberGroundingFlagLineExemptD5(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"ev-flag": []byte("Model catalog listing for all services"),
	}}
	flag := `{"truncated": true, "total": 78, "shown": 11, "omitted_hint": "67 entries not shown; refine the query or fetch full payload"}`
	cases := []struct {
		name     string
		text     string
		wantPass bool
		wantNum  string
	}{
		{name: "príznak orezania v claime", text: flag + " Model catalog listing", wantPass: true},
		{name: "príznak + skutočné číslo mimo bázy", text: flag + " Model catalog listing shows 999 replicas", wantPass: false, wantNum: "999"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.text,
				EvidenceIDs:    []string{"ev-flag"},
				QuotedEvidence: []string{"Model catalog listing"},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, čakám 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.wantPass {
				t.Fatalf("verdikt = %+v, čakám Pass=%v", v, tc.wantPass)
			}
			if !tc.wantPass && (v.Reason != ReasonNumberMismatch || v.Number != tc.wantNum) {
				t.Fatalf("verdikt = %+v, čakám number_mismatch %q", v, tc.wantNum)
			}
		})
	}
}

// TestNumericClaimTokensCompoundIdentifiersER63 — review finding: zložené
// alfanumerické ID (PC-YYYYMMDD-ref-suffix, SBVR-…, ANOM-…, sha-…) je JEDEN
// token a nesmie vyrobiť required quantity claimu. Pred opravou B1 intervalová
// maska (`\\d+(-|–|—|to)\\d+`) matchnúť VNÚTRI ID („20251207-260000049"),
// vyprázdnila číslice a rezíduum „-049" sa stalo quantity mimo univerza bázy
// (FP number_mismatch — claim doslovne pravdivý a doslovne citovaný).
// Bázová extrakcia sa NEMENÍ (claim-side výnimka, rovnaká zmluva ako B1).
func TestNumericClaimTokensCompoundIdentifiersER63(t *testing.T) {
	cases := []struct {
		name      string
		text      string
		wantClaim []string
		wantBase  []string
	}{
		{name: "PC zložené ID", text: "The polycontext id is PC-20251207-260000049-049", wantClaim: nil, wantBase: nil},
		{name: "SBVR zložené ID", text: "see SBVR-20251207-260000049-012", wantClaim: nil, wantBase: nil},
		{name: "sha zložené ID", text: "artifact sha-20251207-260000049-777", wantClaim: nil, wantBase: nil},
		// ANOM-… je dátumové ID: báza ho vidí po časovej maske ako rezíduum
		// „003" (bázová extrakcia sa zámerne nemení — nadmnožina je bezpečná),
		// claim nesmie požadovať ani číslo, ani timestamp z ID.
		{name: "ANOM dátumové ID", text: "anomaly ANOM-2025-11-07-003 detected", wantClaim: nil, wantBase: []string{"003"}},
		{name: "ID + samostatné číslo", text: "PC-20251207-260000049-049 findings=4", wantClaim: []string{"4"}, wantBase: []string{"4"}},
		{name: "B1 interval v proze ostáva maskovaný", text: "latency 3-5 min at peak", wantClaim: nil, wantBase: []string{"3-5"}},
		{name: "B1 tolerancia ostáva maskovaná", text: "jitter 50±5 ms", wantClaim: nil, wantBase: []string{"50", "5"}},
		{name: "plain číslo ostáva required", text: "latency 250 ms", wantClaim: []string{"250"}, wantBase: []string{"250"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := numTokensTextClaim(tc.text, 'n'); !equalStrings(got, tc.wantClaim) {
				t.Fatalf("claim quantity(%q) = %v, čakám %v", tc.text, got, tc.wantClaim)
			}
			if got := numTokensText(tc.text, 'n'); !equalStrings(got, tc.wantBase) {
				t.Fatalf("bázové quantity(%q) = %v, čakám %v (univerzum sa nesmie meniť)", tc.text, got, tc.wantBase)
			}
		})
	}
	// Timestamp z dátumového ID (ANOM-…) nesmie byť required token claimu.
	if got := numTokensTextClaim("anomaly ANOM-2025-11-07-003 detected", 't'); got != nil {
		t.Fatalf("claim timestampy dátumového ID = %v, čakám nil", got)
	}
}

// TestGateNumberGroundingCompoundIDVerbatimER63 — AK-1: claim
// ktorý cituje zložené ID VERBATIM, prejde gate (žiadny chýbajúci token
// „049"); AK-2: vymyslené číslo na tom istom dôkaze padá ďalej
// (anti-halucinačná poistka bez zmeny).
func TestGateNumberGroundingCompoundIDVerbatimER63(t *testing.T) {
	raw := `{"polyId": "PC-20251207-260000049-049", "reference": 260000049, "findings": 4}`
	quote := `"polyId": "PC-20251207-260000049-049"`
	store := &fakeStore{data: map[string][]byte{"ev-pc": []byte(raw)}}
	cases := []struct {
		name     string
		text     string
		wantPass bool
		wantNum  string
	}{
		{
			name:     "AK-1 verbatim zložené ID",
			text:     "The polycontext id is PC-20251207-260000049-049",
			wantPass: true,
		},
		{
			name:     "AK-1 ID + reference 260000049 (dôkaz ju nesie samostatne)",
			text:     "The anomaly is tied to polycontext id PC-20251207-260000049-049 (reference 260000049)",
			wantPass: true,
		},
		{
			name:     "AK-2 vymyslené číslo naďalej padá",
			text:     "The polycontext id is PC-20251207-260000049-049 findings=7",
			wantPass: false,
			wantNum:  "7",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.text,
				EvidenceIDs:    []string{"ev-pc"},
				QuotedEvidence: []string{quote},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, čakám 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.wantPass {
				t.Fatalf("verdikt = %+v, čakám Pass=%v", v, tc.wantPass)
			}
			if !tc.wantPass && (v.Reason != ReasonNumberMismatch || v.Number != tc.wantNum) {
				t.Fatalf("verdikt = %+v, čakám number_mismatch %q", v, tc.wantNum)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
