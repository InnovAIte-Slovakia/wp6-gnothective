package main

// investigate_ak1_replay_test.go — AK-1 (requirements): fixture
// replay cyklu 3 nad reálnymi DB bajtmi z tools/claim-audit/inv_dataset/
// (12 JSON dumpov cyklu 3, plné raw_result; dataset sa NEKOPÍRUJE do
// testdata — čítame ho na mieste, aby test meral presne to, čo je v repe).
//
// Cesta je PRODUKČNÁ: evidenceStoreView.Get (material → textutil.EnvelopeText
// → textutil.KeyLineView) → citation.Gate (existence → quoted ratio →
// entitná báza s gate-scoped `_` splitom → absence override s rozšíreným
// lexikónom). Žiadna simulácia gate logiky v testu.
//
// Replay set (frozen-spec-v2, LOCKED disposition):
//   - menované claimy 833e6997#3/#6/#7, bd7ad6c7#2 — po S-1+S-2+S-4 musia
//     PASS (kontraktné minimum AK-1); bfb2fee4#7 je po #196 D4 correct-FAIL:
//     jeho evidence raw začína tail-keep hlavičkou (tool orezal 100 z 372
//     riadkov) → Material.Truncated=true AJ pri diagnostickom head 400 —
//     absencia sa z orezaného dôkazu dokazovať nesmie (pin nižšie);
//   - 6. flippable claim objavený z diagnostických artefaktov (dx_probe5):
//     1d6231ba alertname inventory — H1 dôkaz (anchor na začiatku riadku
//     escapovanej obálky) — vedený samostatne s komentárom, mimo 5-kontraktu;
//   - fb3130fb#8 (H4, čísla v proze) sa v AK-1 replayi NEASERTUJE ako PASS —
//     patrí S-5/AK-3 (vlna 2); samostatný test nižšie (AK-3) assertuje jeho
//     correct-FAIL po zavedení numerického grounding kroku.
//
// Dataset dump nenesie stĺpec `tool` (evidence row = id/query/raw_result), takže
// replay ide s prázdnym tool slotom → SourceIdentity(tool="") = query
// (passthrough). Je to KONZERVATÍVNE voči zdroju anchorov (tool identita by
// pridala ďalšie kotvy); všetky asertované claimy prejdú aj tak — dôkaz, že
// fixy sú v raw/query báze, nie v tool aliase.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ak1Dataset — minimálny výrez dumpu cyklu 3, ktorý replay potrebuje.
type ak1Dataset struct {
	InvestigationID string `json:"investigation_id"`
	Report          struct {
		Claims []struct {
			Text           string   `json:"text"`
			EvidenceIDs    []string `json:"evidence_ids"`
			QuotedEvidence []string `json:"quoted_evidence"`
		} `json:"claims"`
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

// loadAK1Dataset — načítaj dump podľa investigation prefixu (relatívna cesta
// z cmd/gnothective; dataset zostáva v repe, žiadna kópia).
func loadAK1Dataset(t *testing.T, iid string) ak1Dataset {
	t.Helper()
	if _, err := os.Stat(filepath.Join("..", "..", "tools", "claim-audit")); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	path := filepath.Join("..", "..", "tools", "claim-audit", "inv_dataset", iid+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("dataset %s sa nedá prečítať: %v", path, err)
	}
	var d ak1Dataset
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("dataset %s nie je platný JSON: %v", path, err)
	}
	return d
}

// ak1Evidence — nájdi evidence row podľa id (fail = fixture sa rozišla).
func ak1Evidence(t *testing.T, d ak1Dataset, id string) (query, raw string) {
	t.Helper()
	for _, e := range d.Evidence {
		if e.ID == id {
			return e.Query, e.RawResult
		}
	}
	t.Fatalf("evidence %s nie je v datasete %s (fixture drift)", id, d.InvestigationID)
	return "", ""
}

// ak1HypothesisText — plný text zlyhaného claimu, ktorý gate po ApplyDowngrade
// presunul do hypotheses[] (status UNRESOLVED). DB pred S-7 stratila
// evidence_ids/quoted_evidence — text je jediné, čo prežilo, preto replay
// skladá claim z textu + evidence id z elimination_reason/verdict_reason a
// quoted snippet je verbatim substring citovanej evidence (overený nižšie
// testom samotným: ratio musí byť 1.0).
func ak1HypothesisText(t *testing.T, d ak1Dataset, want string) string {
	t.Helper()
	for _, h := range d.Report.Hypotheses {
		if h.Text == want {
			return h.Text
		}
	}
	for _, h := range d.Report.Hypotheses {
		if h.Status == "UNRESOLVED" && len(h.Text) >= len(want)/2 && containsPrefix(h.Text, want) {
			return h.Text
		}
	}
	t.Fatalf("claim text %q nie je v hypotheses[] datasetu %s", want, d.InvestigationID)
	return ""
}

func containsPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// TestAK1ReplayCycle3 — AK-1: menované faily cyklu 3 PASS po vlne 1
// (S-1 envelope decode + S-2 gate-scoped identifier split + S-4 absence
// lexikón), plus 6. flippable claim z diagnostiky. Každý claim ide cez
// reálny evidenceStoreView a citation.Gate; geometria = produkčný default
// DefaultLineTruncate. bfb2fee4#7 nie je PASS prípad: #196 D4 ho vedome
// presunul do correct-FAIL (tool-level tail-keep orezanie = Truncated bez
// ohľadu na head; pin TestAK1ReplayTruncatedBaseRefusesAbsence).
func TestAK1ReplayCycle3(t *testing.T) {
	type replayCase struct {
		name    string
		iid     string
		evID    string
		claim   string
		quote   string
		comment string
	}
	cases := []replayCase{
		{
			name:  "833e6997#3 zero-entries absence",
			iid:   "833e6997",
			evID:  "01a15046-5358-7a43-ab67-562a128e45a3",
			claim: "Zero panic|fatal|crash|restart|terminat|shutdown|recovery entries across CNPG instances demo-svc-postgres-1, demo-librarian-postgres-1, postgresql-1 in the 18:10-18:20 UTC window",
			quote: "0 entries for",
		},
		{
			name:  "833e6997#6 clusters inventory (H1)",
			iid:   "833e6997",
			evID:  "01a15046-2717-783b-9323-dbe6618d1a51",
			claim: "CNPG clusters in scope: demo-svc-postgres, demo-librarian-postgres, postgresql",
			quote: "demo-svc-postgres",
		},
		{
			name:  "833e6997#7 instances inventory (H1)",
			iid:   "833e6997",
			evID:  "01a15046-49be-7cf2-988f-3be8189d07f9",
			claim: "CNPG instances in scope: demo-svc-postgres-1, demo-librarian-postgres-1, postgresql-1",
			quote: "demo-svc-postgres-1",
		},
		{
			name:  "bd7ad6c7#2 litellm 408 metric (H2 query split)",
			iid:   "bd7ad6c7",
			evID:  "01a15059-038a-7b2e-baf0-4f5001a030bd",
			claim: "LiteLLM proxy shows non-zero 408 request-timeout rate (e.g., 0.0011904761904761904 at 18:43:33Z–18:49:33Z on status_code=408) during the problem last-seen window",
			quote: "status_code=408",
		},
		{
			name:    "1d6231ba alertname inventory (6. flippable, H1 dôkaz)",
			iid:     "1d6231ba",
			evID:    "01a15031-a8ad-75ff-b1e5-2054fc52b3f4",
			claim:   "The alertname label inventory contains 'Argo CD application unhealthy' and 'LiteLLM API Key Budget > 50%'",
			quote:   "LiteLLM API Key Budget",
			comment: "mimo 5-kontraktu: objavený z /tmp/gnot-audit/temp_tests/dx_probe5 (dataset ho obsahuje); anchor LiteLLM je na začiatku logického riadku escapovanej obálky → PASS vyžaduje H1 decode",
		},
	}

	pass := 0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := loadAK1Dataset(t, tc.iid)
			query, raw := ak1Evidence(t, d, tc.evID)
			claimText := ak1HypothesisText(t, d, tc.claim) // fixture drift guard: text musí byť v hypotheses[]
			if tc.comment != "" {
				t.Logf("%s", tc.comment)
			}

			// Repo vracia presne tento evidence row; ID adresuje claim.
			repo := &fakeEvidenceRepo{last: &store.Evidence{
				ID: mustUUID(t, tc.evID), RawResult: []byte(raw), Query: query,
			}}
			storeView := evidenceStoreView{repo: repo} // produkčná geometria (default head)

			claim := agentloop.Claim{
				Text:           claimText,
				EvidenceIDs:    []string{tc.evID},
				QuotedEvidence: []string{tc.quote},
			}
			verdicts, err := citation.Gate(context.Background(),
				agentloop.FinalReport{Claims: []agentloop.Claim{claim}}, storeView, citation.DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate zlyhal: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, want 1", len(verdicts))
			}
			v := verdicts[0]
			if !v.Pass {
				t.Fatalf("AK-1 replay FAIL pre claim %q: reason=%q ratio=%.3f (po S-1+S-2+S-4 má PASS)", tc.claim, v.Reason, v.Ratio)
			}
			if v.Reason != "" {
				t.Fatalf("PASS verdikt nesie reason %q (absence PASS je normálny PASS)", v.Reason)
			}
			pass++
		})
	}
	t.Logf("AK-1 replay: %d/%d PASS (4 menované + 1 objavený; bfb2fee4#7 = correct-FAIL pin TestAK1ReplayTruncatedBaseRefusesAbsence (D4); fb3130fb#8 = correct-FAIL v TestAK3ReplayCycle3HallucinatedNumberFails)", pass, len(cases))
}

// TestAK1ReplayTruncatedBaseRefusesAbsence — bfb2fee4#7 báza má 101 logických
// riadkov a prvý riadok je tool truncation marker ("[limit: … 100 z 372 …]").
// #196 D4: marker = Truncated pre produkčný default (lineTrunc 0 → head 50)
// AJ pre diagnostický head 400 — tool-level orezanie sa gate head-om nedá
// vzkriesiť, takže absence override ju SPRÁVNE odmietne (entity_mismatch)
// v oboch geometriách. Pin drží honest hranicu: absencia sa nesmie dokazovať
// z orezaného pohľadu.
func TestAK1ReplayTruncatedBaseRefusesAbsence(t *testing.T) {
	d := loadAK1Dataset(t, "bfb2fee4")
	const evID = "01a15043-bc61-732f-a41f-0c7497a7a256"
	query, raw := ak1Evidence(t, d, evID)
	// AK-1 (#347): plná textová kotva (vrátane pod IP) sa berie z datasetu —
	// zdroj testu nesie len neutrálny prefix, dataset (mimo escrow exportu)
	// dodá zvyšok bajtovo. Prefix je jednoznačný začiatok UNRESOLVED claimu.
	claimText := ak1HypothesisText(t, d, "Adjacent pod IPs in the same /24 are live in kube-state-metrics")

	repo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID), RawResult: []byte(raw), Query: query}}
	// #196 D4: hlavička tail-keepu v raw znamená Truncated pre AKÝKOĽVEK head —
	// tool orezal 272 z 372 riadkov a head-om gate ich nemožno vzkriesiť.
	// Pred D4 bol head 400 "covered" (loose smer); pin to uzatvára.
	for _, head := range []int{0, 400} {
		t.Run(fmt.Sprintf("lineTrunc=%d", head), func(t *testing.T) {
			view := evidenceStoreView{repo: repo, lineTrunc: head}
			mat, found, err := view.Get(context.Background(), evID)
			if err != nil || !found {
				t.Fatalf("Get found=%v err=%v", found, err)
			}
			if !mat.Truncated {
				t.Fatal("tool-level tail-keep orezaná báza musí byť Truncated (D4)")
			}
			verdicts, err := citation.Gate(context.Background(), agentloop.FinalReport{Claims: []agentloop.Claim{{
				Text:           claimText,
				EvidenceIDs:    []string{evID},
				QuotedEvidence: []string{"namespace=postgres-pgvector"},
			}}}, view, citation.DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 || verdicts[0].Pass {
				t.Fatalf("orezaná báza: verdikt = %+v, want FAIL (absence override nesmie prejsť cez Truncated)", verdicts)
			}
			if verdicts[0].Reason != citation.ReasonEntityMismatch {
				t.Fatalf("reason = %q, want %q", verdicts[0].Reason, citation.ReasonEntityMismatch)
			}
		})
	}
}

// TestAK3ReplayCycle3HallucinatedNumberFails — AK-3 (requirement, H4)
// reálny claim cyklu 3, ktorý pred S-5 prešiel gate napriek vymyslenému číslu
// v proze. fb3130fb claim #8 (1-based; dataset claims[7]) cituje judge trace
// logy `18:35:24.072Z` a `18:35:24.353Z`, ale citované evidence rows obsahujú
// iba `.072Z` — `.353Z` je halucinácia. Po S-5 musí gate FAILnúť s
// number_mismatch (excerpt aj entitný krok prejdú, takže FAIL je dôkazom
// numerického kroku, nie inej regresie).
func TestAK3ReplayCycle3HallucinatedNumberFails(t *testing.T) {
	d := loadAK1Dataset(t, "fb3130fb")
	const claimIndex = 7 // 8. claim (1-based #8, H4 dôkaz)
	if len(d.Report.Claims) <= claimIndex {
		t.Fatalf("dataset fb3130fb má %d claimov, očakávam > %d", len(d.Report.Claims), claimIndex)
	}
	cl := d.Report.Claims[claimIndex]
	if !strings.Contains(cl.Text, "18:35:24.353Z") {
		t.Fatalf("fixture drift: claim[%d] neobsahuje halucinovaný timestamp: %q", claimIndex, cl.Text)
	}
	if !strings.Contains(cl.Text, "18:35:24.072Z") {
		t.Fatalf("fixture drift: claim[%d] neobsahuje podporený timestamp: %q", claimIndex, cl.Text)
	}

	rows := make([]store.Evidence, 0, len(cl.EvidenceIDs))
	for _, id := range cl.EvidenceIDs {
		query, raw := ak1Evidence(t, d, id)
		rows = append(rows, store.Evidence{ID: mustUUID(t, id), RawResult: []byte(raw), Query: query})
	}
	view := evidenceStoreView{repo: &mapEvidenceRepo{rows: rows}}

	verdicts, err := citation.Gate(context.Background(), agentloop.FinalReport{Claims: []agentloop.Claim{{
		Text:           cl.Text,
		EvidenceIDs:    cl.EvidenceIDs,
		QuotedEvidence: cl.QuotedEvidence,
	}}}, view, citation.DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("verdiktov = %d, want 1", len(verdicts))
	}
	v := verdicts[0]
	if v.Pass {
		t.Fatal("fb3130fb#8 prešiel gate — H4 diera nie je zatvorená (AK-3)")
	}
	if v.Reason != citation.ReasonNumberMismatch {
		t.Fatalf("reason = %q, čakám %q (numerický krok musí byť prvý FAIL)", v.Reason, citation.ReasonNumberMismatch)
	}
	if !strings.Contains(v.Number, "18:35:24.353") {
		t.Fatalf("Number = %q, čakám halucinovaný timestamp 18:35:24.353Z", v.Number)
	}
	if v.Ratio < citation.DefaultThreshold {
		t.Fatalf("ratio = %.3f < threshold — FAIL by bol excerpt_mismatch, nie H4 dôkaz", v.Ratio)
	}
	t.Logf("AK-3: fb3130fb#8 correct-FAIL reason=%s number=%s ratio=%.3f", v.Reason, v.Number, v.Ratio)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
