// AK-1(b) — feed citability (P-1 S5): help riadok pridaný do
// prom_query raw_result sa dostane do EVIDENCE EXCERPTS verifier feedu
// (fetchEvidenceExcerpt = TailKeepChars 8 kB), takže verifier ho vidí ako
// citovateľný text bez zmeny promptu aj bez zmeny feed formátu.
//
// Fixture 70f5bcb8 sa číta READ-ONLY (pitfall note): test overí SHA-256
// proti manifestu, transformáciu robí IBA in-memory (kópia bajtov). Súbor sa
// nikdy nezapisuje ani nedumpuje.
package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	// goldenCorpusDir — zmrazený korpus (relatívne k tomuto package:
	// internal/core/agentloop → repo root je ../../../).
	goldenCorpusDir = "../../../tools/claim-audit/golden"
	// metricHelpProdLine — help riadok v EXACT formáte produkovanom adaptérom
	// (P-1 bod 2); text = live prod metadata (research U3).
	metricHelpProdLine = "\nmetric help: litellm_deployment_state: LLM Deployment Analytics - " +
		"The state of the deployment: 0 = healthy, 1 = partial outage, 2 = complete outage"
	// metricHelpCounterProofQuery — ev[16] fixture: `== 1` counter-proof, 0 sérií.
	metricHelpCounterProofQuery = `litellm_deployment_state{litellm_model_name=~".*mistral-small.*"} == 1`
)

// corpusEvidence — minimálny tvar evidence riadku zmrazeného korpusu.
type corpusEvidence struct {
	ID        string          `json:"id"`
	Tool      string          `json:"tool"`
	Query     string          `json:"query"`
	RawResult json.RawMessage `json:"raw_result"`
}

// corpusInvestigation — minimálny tvar korpusového súboru (len evidence).
type corpusInvestigation struct {
	InvestigationID string           `json:"investigation_id"`
	Evidence        []corpusEvidence `json:"evidence"`
}

// loadFrozenInvestigation — prečíta korpusový súbor READ-ONLY a overí jeho
// SHA-256 proti manifestu (fail-loud pri akejkoľvek zmene fixture).
func loadFrozenInvestigation(t *testing.T) (corpusInvestigation, []byte) {
	t.Helper()
	if _, err := os.Stat(goldenCorpusDir); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	paths, err := filepath.Glob(filepath.Join(goldenCorpusDir, "corpus", "70f5bcb8*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("fixture 70f5bcb8 nenájdená (paths=%v err=%v)", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	verifyFrozenHash(t, filepath.Base(paths[0]), raw)

	var inv corpusInvestigation
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return inv, raw
}

// verifyFrozenHash — SHA-256 súboru proti manifest.files[].sha256 (korpus je
// immutable; inak by replay aj AK-1(b) stratili bázu).
func verifyFrozenHash(t *testing.T, name string, raw []byte) {
	t.Helper()
	manRaw, err := os.ReadFile(filepath.Join(goldenCorpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var mf struct {
		Files []struct {
			File   string `json:"file"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(manRaw, &mf); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	for _, f := range mf.Files {
		if filepath.Base(f.File) != name {
			continue
		}
		if f.SHA256 != got {
			t.Fatalf("fixture %s NIE je pristine: sha256=%s, manifest=%s", name, got, f.SHA256)
		}
		return
	}
	t.Fatalf("fixture %s nie je v manifeste (korpus drift)", name)
}

// promEvidenceText — extrahuje text poľa raw_result (prom_query obálka
// {"text":…,"empty":true}); iné tvary → fail.
func promEvidenceText(t *testing.T, ev corpusEvidence) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(ev.RawResult, &obj); err != nil {
		t.Fatalf("raw_result nie je JSON objekt: %v", err)
	}
	if _, ok := obj["text"].(string); !ok {
		t.Fatalf("raw_result bez text poľa: %s", string(ev.RawResult))
	}
	return obj
}

// feedForEvidence — verifier feed (user message) s jedným claimom + root cause
// odkazujúcim na daný evidence id; fetcher vracia raw bajty podľa zadania.
func feedForEvidence(raw []byte, evID, statement string) string {
	loop := NewAgentLoop(Config{EvidenceFetcher: &fakeFetcher{raw: raw}})
	rep := FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: statement, EvidenceIDs: []string{evID}},
		Claims:    []Claim{{Text: statement, EvidenceIDs: []string{evID}}},
	}
	return loop.buildVerifierRequest(context.Background(), &rep).Messages[0].Content
}

// TestAK1b_VerifierFeedExcerptCarriesHelp — in-memory transformácia ev[16]
// (`== 1` counter-proof): po pridaní help riadku ho feed excerpt OBSAHUJE
// (verifier ho vidí); bez transformácie (kontrola) ho neobsahuje.
func TestAK1b_VerifierFeedExcerptCarriesHelp(t *testing.T) {
	inv, _ := loadFrozenInvestigation(t)

	var ev *corpusEvidence
	for i := range inv.Evidence {
		if inv.Evidence[i].Tool == "prom_query" && inv.Evidence[i].Query == metricHelpCounterProofQuery {
			ev = &inv.Evidence[i]
			break
		}
	}
	if ev == nil {
		t.Fatalf("fixture neobsahuje counter-proof query %q (korpus drift)", metricHelpCounterProofQuery)
	}

	pristineFeed := feedForEvidence(ev.RawResult, ev.ID, "counter-proof overenie")
	if strings.Contains(pristineFeed, "metric help:") {
		t.Fatalf("kontrolný feed (bez transformácie) nesmie obsahovať help riadok:\n%s", pristineFeed)
	}
	if !strings.Contains(pristineFeed, "[evidence_id="+ev.ID+"]") {
		t.Fatalf("kontrolný feed nemá excerpt pre %s:\n%s", ev.ID, pristineFeed)
	}

	obj := promEvidenceText(t, *ev)
	text, _ := obj["text"].(string)
	obj["text"] = text + metricHelpProdLine // simulácia budúceho tool výstupu
	transformed, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal transformovaného raw_result: %v", err)
	}

	feed := feedForEvidence(transformed, ev.ID, "counter-proof overenie")
	if !strings.Contains(feed, "metric help: litellm_deployment_state: ") {
		t.Fatalf("feed excerpt neobsahuje metric help riadok:\n%s", feed)
	}
	if !strings.Contains(feed, "0 = healthy") {
		t.Fatalf("feed excerpt neobsahuje polaritu 0 = healthy:\n%s", feed)
	}
	// Help je v TAILI excerptu (posledné riadky pred ďalšou sekciou) — tail-keep
	// ho preto nikdy neoreže.
	if !strings.Contains(feed, "0 = healthy, 1 = partial outage, 2 = complete outage") {
		t.Fatalf("help text je orezaný v excerpte:\n%s", feed)
	}
}

// TestAK1b_FixtureIsPristine — samostatný integrity guard: fixture aj manifest
// sú čitateľné a hash sedí (žiadny zápis testom).
func TestAK1b_FixtureIsPristine(t *testing.T) {
	inv, raw := loadFrozenInvestigation(t)
	if len(inv.Evidence) == 0 {
		t.Fatalf("fixture bez evidence (drift): %d bajtov", len(raw))
	}
	if inv.InvestigationID == "" {
		t.Fatal("fixture bez investigation_id")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
