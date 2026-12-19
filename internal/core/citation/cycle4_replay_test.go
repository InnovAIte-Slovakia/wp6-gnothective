// cycle4_replay_test.go — AK-1/AK-2/AK-3 (review finding, remediation
// cyklus 1): replay 10 numeric-FP prípadov cyklu 4 + 401 true-positive guard
// nad reálnymi dumpmi z tools/claim-audit/inv_dataset/.
//
// Dataset sa NEKOPÍRUJE (rovnaký precedent ako cyklus-3 replay v
// cmd/gnothective/investigate_ak1_replay_test.go): test číta dump na mieste,
// skladá fakeStore{data, sources} z evidence[] a púšťa REÁLNY citation.Gate
// s DefaultThreshold. Žiadna simulácia gate logiky, žiadny DB, žiadny LLM.
//
// Ground truth claimov: report.hypotheses[] (status=UNRESOLVED) — po
// ApplyDowngrade nesú plný text claimu, ale staršie dumpy nestratili
// evidence_ids/quoted_evidence (S-7 prišlo neskôr), preto replay skladá:
//   - claim text = hypothesis.text (prefix match, aby test nezávisel od
//     poradia hypotheses[]),
//   - evidence ids = frozen mapping z cyklu-4 klasifikácie
//     (ai_docs/tasks/TASK-2026-10-19-issue198/evidence/cycle4_fail_classification.md),
//   - quoted snippet = verbatim substring citovanej evidence (test overuje
//     strings.Contains pred behom — fixture drift = okamžitý FAIL).
//
// Rozdelenie (frozen classification):
//   - AK-1: 10 numeric-FP claimov musí po S-5a/S-5b/S-5c PASSnúť;
//   - AK-2: fa4aa2d5 „401 noise" musí zostať TRUE POSITIVE
//     (number_mismatch), lebo raw nesie len 201 series;
//   - AK-3: všetkých 5 bec62db8 claimov musí mať NULOVÝ number_mismatch
//     (target PROVEN v reporte).
package citation

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// cycle4Dataset — minimálny výrez dumpu cyklu 4 (rovnaký tvar ako cyklus-3
// replay; evidence row = id/query/raw_result, bez tool stĺpca).
type cycle4Dataset struct {
	InvestigationID string `json:"investigation_id"`
	Report          struct {
		Hypotheses []struct {
			Status            string `json:"status"`
			Text              string `json:"text"`
			EliminationReason string `json:"elimination_reason"`
		} `json:"hypotheses"`
	} `json:"report"`
	Evidence []struct {
		ID        string `json:"id"`
		Query     string `json:"query"`
		RawResult string `json:"raw_result"`
	} `json:"evidence"`
}

// loadCycle4Dataset — dump podľa investigation prefixu; relatívna cesta z
// internal/core/citation (dataset zostáva v repe, žiadna kópia do testdata).
func loadCycle4Dataset(t *testing.T, iid string) cycle4Dataset {
	t.Helper()
	if _, err := os.Stat(filepath.Join("..", "..", "..", "tools", "claim-audit")); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	path := filepath.Join("..", "..", "..", "tools", "claim-audit", "inv_dataset", iid+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("dataset %s sa nedá prečítať: %v", path, err)
	}
	var d cycle4Dataset
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("dataset %s nie je platný JSON: %v", path, err)
	}
	return d
}

// cycle4HypothesisText — UNRESOLVED hypothesis podľa prefixu textu; fail pri
// fixture drift (dataset sa nesmie ticho zmeniť pod testom).
func cycle4HypothesisText(t *testing.T, d cycle4Dataset, prefix string) string {
	t.Helper()
	for _, h := range d.Report.Hypotheses {
		if h.Status == "UNRESOLVED" && strings.HasPrefix(h.Text, prefix) {
			return h.Text
		}
	}
	t.Fatalf("UNRESOLVED hypothesis s prefixom %q nie je v datasete %s", prefix, d.InvestigationID)
	return ""
}

// cycle4Evidence — (query, raw_result) podľa plného evidence id.
func cycle4Evidence(t *testing.T, d cycle4Dataset, id string) (query, raw string) {
	t.Helper()
	for _, e := range d.Evidence {
		if e.ID == id {
			return e.Query, e.RawResult
		}
	}
	t.Fatalf("evidence %s nie je v datasete %s", id, d.InvestigationID)
	return "", ""
}

// cycle4Case — jeden replay riadok: frozen mapping hypothesis → evidence ids
// → verbatim quote. wantPass=false znamená očakávaný number_mismatch s
// wantNumber.
type cycle4Case struct {
	name        string
	iid         string
	claimPrefix string
	evidenceIDs []string
	quote       string
	wantPass    bool
	wantNumber  string
}

// cycle4NumericFPCases — AK-1: 10 numeric-FP claimov cyklu 4 (frozen
// classification rows 1/5/6/7/11/12/13/14/15/17).
func cycle4NumericFPCases() []cycle4Case {
	return []cycle4Case{
		{
			name:        "910e7169 ingest vs klog 2-field skew",
			iid:         "910e7169",
			claimPrefix: "csi-snapshotter-",
			evidenceIDs: []string{"01a15553-85cc-7fbc-9025-98774f25e27b"},
			quote:       "E1019 17:45:15.590704       1 reflector.go:227",
			wantPass:    true,
		},
		{
			name:        "6e68f1ca XFF finding three anomaly clocks",
			iid:         "6e68f1ca",
			claimPrefix: "The XFF untrusted-IP finding string appears in three loki-app-logs",
			evidenceIDs: []string{"01a1554f-e6df-7249-ad87-ddcd1a8bf71a"},
			quote:       "Anomalies found in LOKI analysis for flow",
			wantPass:    true,
		},
		{
			name:        "6e68f1ca window 16:50:20-16:55:20",
			iid:         "6e68f1ca",
			claimPrefix: "Anomaly event 16:56:43 (window 16:50:20-16:55:20)",
			evidenceIDs: []string{"01a1554e-1a5c-7dae-816b-7a872be7c22b"},
			quote:       "Rate limit exceeded for LLM model (glm-5.3) causing 429 errors",
			wantPass:    true,
		},
		{
			name:        "6e68f1ca window 16:55:20-17:00:20",
			iid:         "6e68f1ca",
			claimPrefix: "Anomaly event 17:01:28 (window 16:55:20-17:00:20)",
			evidenceIDs: []string{"01a1554e-1a5c-7dae-816b-7a872be7c22b"},
			quote:       "kex_exchange_identification: Connection closed by remote host",
			wantPass:    true,
		},
		{
			name:        "bec62db8 sidecar clock 17:19:30",
			iid:         "bec62db8",
			claimPrefix: "csi-snapshotter sidecar",
			evidenceIDs: []string{"01a1552e-ef0f-78be-ba0c-d0141f2d905d"},
			quote:       "E1019 17:19:30.820767       1 reflector.go:227",
			wantPass:    true,
		},
		{
			name:        "bec62db8 recurring 13:59:45 + 17:18:29",
			iid:         "bec62db8",
			claimPrefix: "Recurring error on worker-node-2 at 13:59:45",
			evidenceIDs: []string{"01a1552a-7ebc-736b-9902-55bd22378aa3", "01a1552c-c922-7daa-9634-7f5c871392c4"},
			quote:       "E1019 13:59:45.074197       1 reflector.go:227",
			wantPass:    true,
		},
		{
			name:        "bec62db8 second confirmation klog fraction",
			iid:         "bec62db8",
			claimPrefix: "Second confirmation at 2026-10-19T17:18:29.121174",
			evidenceIDs: []string{"01a1552c-c922-7daa-9634-7f5c871392c4"},
			quote:       "E1019 17:18:29.121174       1 reflector.go:227",
			wantPass:    true,
		},
		{
			name:        "bec62db8 D1 ISO T-prefixed time range",
			iid:         "bec62db8",
			claimPrefix: "No ",
			evidenceIDs: []string{"01a1552b-45a5-7bf2-b103-592d6ca93fe8"},
			quote:       "0 entries for",
			wantPass:    true,
		},
		{
			name:        "bec62db8 17:16:08.966631 continues",
			iid:         "bec62db8",
			claimPrefix: "Error also recurs at 2026-10-19T17:16:08.966631",
			evidenceIDs: []string{"01a1552a-03e7-7020-9dd4-9783bc6c39f4"},
			quote:       "E1019 17:16:08.966631       1 reflector.go:227",
			wantPass:    true,
		},
		{
			name:        "f37dd89a D2 50-row window",
			iid:         "f37dd89a",
			claimPrefix: "Model catalog (last 50 of 72 rows)",
			evidenceIDs: []string{"01a1551f-bc5f-79f2-be96-4505625ace61"},
			quote:       "azure/gpt-4.1",
			wantPass:    true,
		},
	}
}

// runCycle4Case — postav fakeStore z datasetu a spusti reálny Gate pre jeden
// claim; vráti verdikt (fail = fixture/store problém, nie verdict FAIL).
func runCycle4Case(t *testing.T, tc cycle4Case) Verdict {
	t.Helper()
	d := loadCycle4Dataset(t, tc.iid)
	text := cycle4HypothesisText(t, d, tc.claimPrefix)
	store := &fakeStore{data: map[string][]byte{}, sources: map[string]string{}}
	quoteFound := false
	for _, id := range tc.evidenceIDs {
		q, raw := cycle4Evidence(t, d, id)
		if strings.Contains(raw, tc.quote) {
			quoteFound = true
		}
		store.data[id] = []byte(raw)
		store.sources[id] = q
	}
	if !quoteFound {
		t.Fatalf("%s: quote %q nie je verbatim v žiadnej citovanej evidence (fixture drift)", tc.name, tc.quote)
	}
	report := reportWithClaims(agentloop.Claim{
		Text:           text,
		EvidenceIDs:    tc.evidenceIDs,
		QuotedEvidence: []string{tc.quote},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("%s: Gate: %v", tc.name, err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("%s: verdiktov = %d, want 1", tc.name, len(verdicts))
	}
	return verdicts[0]
}

// TestCycle4ReplayAK1NumericFPPasses — AK-1: všetkých 10 numeric-FP claimov
// cyklu 4 musí po S-5a/S-5b/S-5c PASSnúť. Zlyhanie = regresia fixov D1/D2.
func TestCycle4ReplayAK1NumericFPPasses(t *testing.T) {
	for _, tc := range cycle4NumericFPCases() {
		t.Run(tc.name, func(t *testing.T) {
			v := runCycle4Case(t, tc)
			if !v.Pass {
				t.Fatalf("AK-1 numeric-FP musí PASS, got reason=%q number=%q ratio=%.3f", v.Reason, v.Number, v.Ratio)
			}
		})
	}
}

// TestCycle4ReplayAK2TruePositive401 — AK-2: fa4aa2d5 claim s „401 noise"
// zostáva TRUE POSITIVE — raw nesie len 201 series, takže gate musí FAILnúť
// number_mismatch presne na 401. Zoslabenie na PASS by bola anti-halucinačná
// regresia.
func TestCycle4ReplayAK2TruePositive401(t *testing.T) {
	tc := cycle4Case{
		name:        "fa4aa2d5 401 not model-tagged",
		iid:         "fa4aa2d5",
		claimPrefix: "Filtering the failed-request metric for the mistral model matched nothing",
		evidenceIDs: []string{"01a15524-5d53-7ce9-be96-53a3728b43f9"},
		quote:       "query litellm_proxy_failed_requests_metric_total returned 201 series",
		wantPass:    false,
		wantNumber:  "401",
	}
	v := runCycle4Case(t, tc)
	if v.Pass {
		t.Fatal("AK-2: 401 true positive prešiel gate — anti-halucinačný guard zoslabol")
	}
	if v.Reason != ReasonNumberMismatch || v.Number != tc.wantNumber {
		t.Fatalf("AK-2: reason=%q number=%q, čakám %q %q", v.Reason, v.Number, ReasonNumberMismatch, tc.wantNumber)
	}
}

// TestCycle4ReplayAK3Bec62db8NoNumberMismatch — AK-3: všetkých 5 bec62db8
// claimov musí mať NULOVÝ number_mismatch (target PROVEN). Iteruje tie isté
// frozen riadky ako AK-1 a explicitne zlyhá na akýkoľvek number_mismatch —
// aj keby claim padol z iného dôvodu, AK-3 nie je splnený.
func TestCycle4ReplayAK3Bec62db8NoNumberMismatch(t *testing.T) {
	checked := 0
	for _, tc := range cycle4NumericFPCases() {
		if tc.iid != "bec62db8" {
			continue
		}
		checked++
		t.Run(tc.name, func(t *testing.T) {
			v := runCycle4Case(t, tc)
			if v.Reason == ReasonNumberMismatch {
				t.Fatalf("AK-3: bec62db8 stále number_mismatch token %q", v.Number)
			}
			if !v.Pass {
				t.Fatalf("AK-3: bec62db8 claim neprešiel (reason=%q), čakám PASS", v.Reason)
			}
		})
	}
	if checked != 5 {
		t.Fatalf("AK-3: bec62db8 replay riadkov = %d, want 5", checked)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
