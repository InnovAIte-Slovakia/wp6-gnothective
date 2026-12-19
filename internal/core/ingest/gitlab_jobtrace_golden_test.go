// gitlab_jobtrace_golden_test.go — AK-2 (requirement): zlatý test
// failure_summary + phase markerov job_trace na ~22 KB trace.
//
// Fixture testdata/gitlab_job_trace_22kb.txt je syntetický trace
// escrow review 137-2) s tvarmi runnera 18.5.x (kubernetes executor): sekcie
// prepare_executor / prepare_script / get_sources / step_script / archive_cache
// / cleanup_file_variables, ANSI prefixy na runner riadkoch a terminálna chyba
// jobu. Všetky identifikátory (pod, runner token, system ID, project id,
// /builds cesta, MR ref, scanner server id) sú vymyslené — pôvodný reálny log
// súkromnej inštancie sa do exportu nedodáva; tvary a veľkostná aritmetika
// ostávajú rovnaké, takže testujeme tie isté triedy výsledkov. Rozhodujúce dáta
// (section_end step_script, cleanup_file_variables, "ERROR: Job failed: … exit
// code 1") sú ZÁMERNE až v tail oblasti — presne scenár, ktorý satisficing
// head/tail výrez strácal.
package ingest

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// gitLabJobTraceGoldenFixture — relatívna cesta fixture z balíka ingest.
const gitLabJobTraceGoldenFixture = "testdata/gitlab_job_trace_22kb.txt"

// TestGitLabJobTraceFailureSummaryGolden — 22 KB trace: failure_summary nesie
// exit kód + terminálnu chybu + VEĽKOSŤ PLNÉHO trace; phase markery označia
// step_script aj teardown (obe viditeľné v držanom výreze); tail-keep ostáva
// bounded na 8192 runov a terminálna chyba v ňom JE.
func TestGitLabJobTraceFailureSummaryGolden(t *testing.T) {
	raw, err := os.ReadFile(gitLabJobTraceGoldenFixture)
	if err != nil {
		t.Fatalf("čítanie fixture: %v", err)
	}
	full := strings.TrimRight(string(raw), "\n")
	total := utf8.RuneCountInString(full)
	if total <= 2*gitLabJobTraceMaxRunes {
		t.Fatalf("fixture má %d runov, očakávam > %d (golden musí byť nad budgetom)", total, 2*gitLabJobTraceMaxRunes)
	}

	s := newGitLabStub(t)
	s.respond(http.StatusOK, string(raw))
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.JobTrace(context.Background(), "example/project", "1001")
	if err != nil {
		t.Fatalf("JobTrace error: %v", err)
	}
	lines := strings.Split(out, "\n")
	t.Logf("job_trace header:\n%s", strings.Join(lines[:3], "\n"))

	wantSummary := `[failure_summary exit_code=1 last_error_block="ERROR: Job failed: command terminated with exit code 1" trace_bytes=` +
		strconv.Itoa(len(full)) + `]`
	if lines[0] != wantSummary {
		t.Fatalf("failure_summary = %q, očakávam %q", lines[0], wantSummary)
	}
	// trace_bytes = veľkosť PLNÉHO trace (nielen držaného výrezu).
	if len(full) <= gitLabJobTraceMaxRunes {
		t.Fatalf("trace_bytes nemá čo dokazovať: full=%d B", len(full))
	}
	for _, want := range []string{
		"[phase=step_script runes=",
		"[phase=teardown runes=",
		".." + strconv.Itoa(total) + " kept=true]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("chýba phase marker %q:\n%s", want, strings.Join(lines[:3], "\n"))
		}
	}
	if got := strings.Count(out, "kept=true]"); got != 2 {
		t.Fatalf("kept=true markerov = %d, očakávam 2 (step_script + teardown)", got)
	}

	wantHeader := "[excerpt truncated: shown last " + strconv.Itoa(gitLabJobTraceMaxRunes) +
		" of " + strconv.Itoa(total) + " runes, first " + strconv.Itoa(total-gitLabJobTraceMaxRunes) + " trimmed]"
	headerAt := strings.Index(out, wantHeader)
	if headerAt < 0 {
		t.Fatalf("chýba tail-keep hlavička %q", wantHeader)
	}
	body := out[headerAt+len(wantHeader)+1:]
	if got := utf8.RuneCountInString(body); got != gitLabJobTraceMaxRunes {
		t.Fatalf("držané runy = %d, očakávam %d", got, gitLabJobTraceMaxRunes)
	}
	if !strings.Contains(body, "ERROR: Job failed: command terminated with exit code 1") {
		t.Fatalf("terminálna chyba nie je v držanom výreze (regresia satisfice výrezu)")
	}
}

// TestGitLabJobTraceFailureSummaryVariants — hrany extrakcie bez falošných dát:
// terminálna chyba bez exit kódu (segment sa vynechá, blok ostane), žiadna
// terminálna chyba (len trace_bytes), prázdny trace (prázdny výstup).
func TestGitLabJobTraceFailureSummaryVariants(t *testing.T) {
	t.Run("bez exit kodu", func(t *testing.T) {
		const trace = "job log\nERROR: Job failed: runner system failure"
		out := gitLabJobTraceRender(trace)
		first := strings.SplitN(out, "\n", 2)[0]
		want := `[failure_summary last_error_block="ERROR: Job failed: runner system failure" trace_bytes=` +
			strconv.Itoa(len(trace)) + `]`
		if first != want {
			t.Fatalf("header = %q, očakávam %q (exit_code sa NESMIE vyrobiť)", first, want)
		}
	})
	t.Run("bez terminalnej chyby", func(t *testing.T) {
		const trace = "job log\nall good"
		out := gitLabJobTraceRender(trace)
		if first := strings.SplitN(out, "\n", 2)[0]; first != "[failure_summary trace_bytes="+strconv.Itoa(len(trace))+"]" {
			t.Fatalf("header = %q, očakávam len trace_bytes", first)
		}
	})
	t.Run("prazdny trace", func(t *testing.T) {
		if out := gitLabJobTraceRender(""); out != "" {
			t.Fatalf("prázdny trace → %q, očakávam prázdny výstup", out)
		}
	})
	t.Run("exit status zo skriptu nie je exit kod jobu", func(t *testing.T) {
		const trace = "step_script: exit status 1\nbez terminálnej chyby"
		out := gitLabJobTraceRender(trace)
		if first := strings.SplitN(out, "\n", 2)[0]; first != "[failure_summary trace_bytes="+strconv.Itoa(len(trace))+"]" {
			t.Fatalf("header = %q, očakávam len trace_bytes", first)
		}
	})
}

// TestGitLabJobTracePhaseKeptFlag — kept flag hovorí, či fáza zasahuje do
// držaného výrezu: malý step_script na začiatku dlhého trace je orezaný
// (kept=false), teardown oblasť (vrátane terminálnej chyby) držaná (kept=true).
func TestGitLabJobTracePhaseKeptFlag(t *testing.T) {
	trace := "section_start:100:step_script\nrun\nsection_end:101:step_script\n" +
		"section_start:102:cleanup_file_variables\n" +
		strings.Repeat("z", gitLabJobTraceMaxRunes+200) +
		"\nsection_end:103:cleanup_file_variables"

	out := gitLabJobTraceRender(trace)
	if !strings.Contains(out, "[phase=step_script runes=0..") || !strings.Contains(out, "kept=false]") {
		t.Fatalf("step_script má byť orezaný (kept=false):\n%s", strings.Join(strings.Split(out, "\n")[:3], "\n"))
	}
	if !strings.Contains(out, "[phase=teardown runes=") || strings.Count(out, "kept=true]") != 1 {
		t.Fatalf("teardown má byť držaný (kept=true):\n%s", strings.Join(strings.Split(out, "\n")[:3], "\n"))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
