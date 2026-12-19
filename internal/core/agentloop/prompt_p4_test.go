// AK-4 (P-4) — failure-mechanism-first na strane leada (orchestrátor
// C-1: verifier ostáva citation-only, P-4 je lead guidance — žiadna kauzálna
// adjudikácia vo verifieri). Testy:
//
//	AK-4a — pin: lead systémový prompt nesie novú claimsSection odrážku
//	        VERBATIM v CLAIMS sekcii (style TestAK2a) a prompt ostáva pod
//	        MaxSystemPromptBytes.
//	AK-4b — corpus-driven (fixture c2ea63ea job_trace, READ-ONLY, SHA-pinned
//	        pitfall note): kauzálny claim o zlyhanom CI jobe BEZ citácie
//	        terminálneho erroru je neoveriteľný → reálny citation.Gate ho
//	        zamietne (excerpt_mismatch, žiadny citovateľný quote); ten istý
//	        claim S citáciou terminálneho erroru (`ERROR: Job failed: command
//	        terminated with exit code 1`, FCT-2026-1022-005) prejde.
//
// Test je EXTERNÝ (package agentloop_test), lebo citation importuje agentloop
// (opačný smer by bol import cycle) — gate sa testuje naozaj, nie simulovane.
// Poznámka k disciplíne: gate rozhoduje o CITÁCIÁCH, nie o kauzalite — test
// preto assertuje výsledok gate, nie odôvodnenie verifiera.
package agentloop_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// p4LeadFailureMechanismBullet — presné znenie novej claimsSection odrážky
// (pin; musí sa zhodovať s prompt.go).
const p4LeadFailureMechanismBullet = "- Failure-mechanism-first: for a failed CI job, the causal claim MUST quote the trace's " +
	"terminal error (\"EXECUTION FAILURE\", exit code) and show the precursor lies BEFORE it. " +
	"A cluster event dumped during cleanup (\"Event retrieved from the cluster\") is NOT " +
	"evidence of a failure cause."

const (
	// p4CorpusDir — zmrazený korpus (relatívne k tomuto package: repo root ../../../).
	p4CorpusDir = "../../../tools/claim-audit/golden"
	// p4TerminalError — terminálny error v tvare GitLab runner 18.5.x
	// (FCT-2026-1022-005), doslovne prítomný v job_trace fixture.
	p4TerminalError = "ERROR: Job failed: command terminated with exit code 1"
	// p4TerminalQuote — citovateľné okno terminálneho erroru: v raw trace je
	// pred "ERROR:" ANSI escape (`\x1b[31;1m`), ktorý sa v normalizácii zlepí
	// s prvým tokenom ("merror"), preto sa cituje od "Job failed:" — celý
	// fragment je doslovný contiguous substring (ratio 1.0), stále nesie
	// "exit code" podľa P-4.
	p4TerminalQuote = "Job failed: command terminated with exit code 1"
	// p4CleanupClusterEvent — cluster event vysypaný počas cleanupu (NIE je
	// dôkaz príčiny zlyhania; P-4).
	p4CleanupClusterEvent = "Event retrieved from the cluster"
)

// TestAK4a_LeadPromptFailureMechanismFirst — AK-4a: odrážka VERBATIM v CLAIMS
// sekcii + veľkosť promptu pod MaxSystemPromptBytes.
func TestAK4a_LeadPromptFailureMechanismFirst(t *testing.T) {
	p := agentloop.BuildSystemPrompt()
	idx := strings.Index(p, "CLAIMS\n")
	if idx < 0 {
		t.Fatalf("prompt nemá CLAIMS sekciu:\n%s", p)
	}
	if !strings.Contains(p[idx:], p4LeadFailureMechanismBullet) {
		t.Fatalf("CLAIMS sekcia neobsahuje P-4 odrážku VERBATIM:\n%s", p[idx:])
	}
	// Jadro pravidla: terminálny error + precursor PRED ním + cleanup event nie je príčina.
	for _, want := range []string{"terminal error", "lies BEFORE it", "NOT evidence of a failure cause"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt neobsahuje jadro P-4 pravidla %q", want)
		}
	}
	if len(p) > agentloop.MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), agentloop.MaxSystemPromptBytes)
	}
}

// p4Evidence — minimálny tvar evidence riadku zmrazeného korpusu.
type p4Evidence struct {
	ID        string          `json:"id"`
	Tool      string          `json:"tool"`
	Query     string          `json:"query"`
	RawResult json.RawMessage `json:"raw_result"`
}

// p4Investigation — minimálny tvar korpusového súboru (len evidence).
type p4Investigation struct {
	Evidence []p4Evidence `json:"evidence"`
}

// loadFrozenP4Trace — prečíta fixture c2ea63ea READ-ONLY, overí SHA-256 proti
// manifestu a vráti job_trace evidence (text + query + id). Fixture sa nikdy
// nezapisuje ani nedumpuje (pitfall note).
func loadFrozenP4Trace(t *testing.T) p4Evidence {
	t.Helper()
	if _, err := os.Stat(p4CorpusDir); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	paths, err := filepath.Glob(filepath.Join(p4CorpusDir, "corpus", "c2ea63ea*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("fixture c2ea63ea nenájdená (paths=%v err=%v)", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	verifyP4FrozenHash(t, filepath.Base(paths[0]), raw)

	var inv p4Investigation
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	for _, ev := range inv.Evidence {
		if ev.Tool == "gitlab_code_search" && strings.Contains(ev.Query, "job_trace") {
			return ev
		}
	}
	t.Fatalf("fixture neobsahuje job_trace evidence (korpus drift)")
	return p4Evidence{}
}

// verifyP4FrozenHash — SHA-256 súboru proti manifest.files[].sha256 (korpus je
// immutable; inak by replay stratil bázu).
func verifyP4FrozenHash(t *testing.T, name string, raw []byte) {
	t.Helper()
	manRaw, err := os.ReadFile(filepath.Join(p4CorpusDir, "manifest.json"))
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

// p4TraceText — text poľa raw_result (job_trace obálka {"text":…}).
func p4TraceText(t *testing.T, ev p4Evidence) string {
	t.Helper()
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(ev.RawResult, &obj); err != nil {
		t.Fatalf("raw_result nie je JSON objekt: %v", err)
	}
	if obj.Text == "" {
		t.Fatalf("raw_result bez text poľa: %s", string(ev.RawResult))
	}
	return obj.Text
}

// p4Store — jednoduchý read-only Evidence Store port pre jeden dôkaz.
type p4Store struct {
	id  string
	mat citation.Material
}

func (s p4Store) Get(_ context.Context, evidenceID string) (citation.Material, bool, error) {
	if evidenceID != s.id {
		return citation.Material{}, false, nil
	}
	return s.mat, true, nil
}

// GetGroundingRaw — review finding: fake nemá druhú vrstvu — plné uložené
// raw = Material.Raw (storageTruncated=false). P4 fixtures nie sú orezané,
// takže fail-closed D13 vetva sa tu neuplatní.
func (s p4Store) GetGroundingRaw(_ context.Context, evidenceID string) ([]byte, bool, bool, error) {
	if evidenceID != s.id {
		return nil, false, false, nil
	}
	return s.mat.Raw, false, true, nil
}

// TestAK4b_GateRejectsUnquotedTerminalError — AK-4b (fixture c2ea63ea):
// kauzálny claim o zlyhanom CI jobe, ktorý NECITUJE terminálny error traceu,
// je pre gate neoveriteľný (žiadny citovateľný quote) → FAIL excerpt_mismatch;
// ten istý claim s doslovnou citáciou terminálneho erroru prejde. Fixture
// nesie obe formy (FCT-2026-1022-005) a cleanup cluster event leží PRED
// terminálnym errorom (precursor-before-terminal geometria P-4).
func TestAK4b_GateRejectsUnquotedTerminalError(t *testing.T) {
	ev := loadFrozenP4Trace(t)
	text := p4TraceText(t, ev)

	// Formy prítomné vo fixture (drift = okamžitý FAIL, nie tichý preskok).
	if !strings.Contains(text, "EXECUTION FAILURE") {
		t.Fatalf("job_trace neobsahuje `EXECUTION FAILURE` (korpus drift)")
	}
	if !strings.Contains(text, p4TerminalError) {
		t.Fatalf("job_trace neobsahuje terminálny error %q (FCT-2026-1022-005 forma)", p4TerminalError)
	}
	clusterIdx := strings.Index(text, p4CleanupClusterEvent)
	terminalIdx := strings.Index(text, p4TerminalError)
	if clusterIdx < 0 || terminalIdx < 0 || clusterIdx > terminalIdx {
		t.Fatalf("cleanup cluster event nie je PRED terminálnym errorom (cluster=%d terminal=%d)", clusterIdx, terminalIdx)
	}

	store := p4Store{id: ev.ID, mat: citation.Material{
		Raw:         []byte(text),
		SourceQuery: ev.Query,
		SourceTool:  ev.Tool,
	}}
	const claimText = "The CI job failed: EXECUTION FAILURE after the quality gate reported FAILED."

	// Negatívny prípad: claim bez quoted_evidence (model terminálny error
	// neprečítal/necituje) → neoveriteľný → gate FAIL.
	unquoted := agentloop.FinalReport{Claims: []agentloop.Claim{{
		Text:        claimText,
		EvidenceIDs: []string{ev.ID},
	}}}
	verdicts, err := citation.Gate(context.Background(), unquoted, store, citation.DefaultThreshold)
	if err != nil {
		t.Fatalf("citation.Gate zlyhal: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("gate vrátil %d verdiktov, čakám 1", len(verdicts))
	}
	if verdicts[0].Pass {
		t.Fatalf("gate PRIJAL claim bez citácie terminálneho erroru (neoveriteľný claim musí FAIL): %+v", verdicts[0])
	}
	if verdicts[0].Reason != citation.ReasonExcerptMismatch {
		t.Fatalf("reason=%q, čakám %q (žiadny citovateľný quote)", verdicts[0].Reason, citation.ReasonExcerptMismatch)
	}

	// Pozitívny kontrolný prípad: identický claim + doslovná citácia
	// terminálneho erroru → gate PASS (quote je to, čo gate vyžaduje).
	quoted := unquoted
	quoted.Claims = []agentloop.Claim{{
		Text:           claimText,
		EvidenceIDs:    []string{ev.ID},
		QuotedEvidence: []string{p4TerminalQuote},
	}}
	verdicts, err = citation.Gate(context.Background(), quoted, store, citation.DefaultThreshold)
	if err != nil {
		t.Fatalf("citation.Gate (quoted) zlyhal: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("gate ZAMIETOL claim s doslovnou citáciou terminálneho erroru: %+v", verdicts)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
