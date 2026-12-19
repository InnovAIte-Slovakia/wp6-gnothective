// Tests for the enuibaseline extractor.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// helperEnv marks the subprocess that calls main() to observe its usage exit.
const helperEnv = "ENUIBASELINE_MAIN_HELPER"

func TestIncludeString(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"Today", true},
		{"dnes", false},
		{"kpi-verdicts-dnes", false},
		{"/problems?time=dnes", false},
		{"UNRESOLVED", false},
		{"verdict %s", true},
		{"%s", false},
		{"24h: %d · prev. 24h: %d", true},
		{"", false},
		{"ab", false},
		{"···", false},
		{"https://example.test/problems", false},
		{"PENDING", false},
		{"Action failed.", true},
	}
	for _, c := range cases {
		if got := includeString(c.in); got != c.want {
			t.Errorf("includeString(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"  Running\n\t investigations  ", "Running investigations"},
		{"\n\t \r\n", ""},
		{"Fact", "Fact"},
		{"Calls / budget", "Calls / budget"},
	}
	for _, c := range cases {
		if got := normalize(c.in); got != c.want {
			t.Errorf("normalize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAppendCandidateFiltersAndAppends(t *testing.T) {
	got := appendCandidate(nil, "  Overview  ")
	if !equalStrings(got, []string{"Overview"}) {
		t.Fatalf("appendCandidate = %q, want [Overview]", got)
	}
	for _, raw := range []string{"", "   ", "···", "..."} {
		if out := appendCandidate(got, raw); len(out) != 1 {
			t.Errorf("appendCandidate(%q) appended %d entries, want 1", raw, len(out))
		}
	}
}

func TestReadQuoted(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantVal string
		wantEnd int
	}{
		{"double", `"Action failed."`, "Action failed.", 15},
		{"single", `'Downgrade to UNRESOLVED'`, "Downgrade to UNRESOLVED", 24},
		{"escaped quotes", `"it\'s a \"typo\""`, `it's a "typo"`, 17},
		{"escapes n t", `"a\nb\tc"`, "a\nb\tc", 8},
		{"dangling backslash", `"a\\"`, `a\`, 4},
		{"unterminated", `"abc`, "abc", 4},
	}
	for _, c := range cases {
		rs := []rune(c.in)
		gotVal, gotEnd := readQuoted(rs, 0)
		if gotVal != c.wantVal || gotEnd != c.wantEnd {
			t.Errorf("%s: readQuoted(%q) = (%q, %d), want (%q, %d)",
				c.name, c.in, gotVal, gotEnd, c.wantVal, c.wantEnd)
		}
	}
}

func TestExtractTemplateStrings(t *testing.T) {
	fixture := `<!-- skrytý komentár: Akcia zlyhala -->
<div class="card"
     title="Overview {{.Window}}"
     aria-label='Panel problémov'
     placeholder="{{.Hint}}">
  <p>
     Running
     investigations
  </p>
  {{/* interný komentár: Rozsah */}}
  <span>{{ .Count }}</span>
</div>`
	want := []string{"Overview", "Panel problémov", "Running investigations"}
	got := sortedCopy(extractTemplateStrings(fixture))
	if !equalStrings(got, want) {
		t.Fatalf("extractTemplateStrings = %q, want %q", got, want)
	}
}

func TestExtractTemplateStringsAttrVariants(t *testing.T) {
	fixture := `<input placeholder='Search problems'>` +
		`<span title="{{ .Label }}">Static text</span>` +
		`<div aria-label="Panel &amp; more" title=""></div>`
	want := []string{"Panel &amp; more", "Search problems", "Static text"}
	got := sortedCopy(extractTemplateStrings(fixture))
	if !equalStrings(got, want) {
		t.Fatalf("extractTemplateStrings = %q, want %q", got, want)
	}
}

func TestExtractTemplateStringsSkipsRawTextBodies(t *testing.T) {
	fixture := `<p>Before</p>` +
		`<style>/* SK komentár */</style>` +
		`<script>// SK komentár</script>` +
		`<p>After</p>`
	want := []string{"After", "Before"}
	got := sortedCopy(extractTemplateStrings(fixture))
	if !equalStrings(got, want) {
		t.Fatalf("extractTemplateStrings = %q, want %q", got, want)
	}
}

func TestStripMarkupNoise(t *testing.T) {
	src := `<p>Kept</p>` +
		`<script>var x = "ScriptBody"</script>` +
		`<style>.c{color:red}</style>` +
		`<!-- HtmlComment -->` +
		`{{/* TplComment */}}` +
		`<p>{{ .Action }}</p>`
	got := stripMarkupNoise(src)
	for _, banned := range []string{"ScriptBody", "color:red", "HtmlComment", "TplComment", ".Action"} {
		if strings.Contains(got, banned) {
			t.Errorf("stripMarkupNoise leaked %q: %q", banned, got)
		}
	}
	if !strings.Contains(got, "Kept") {
		t.Errorf("stripMarkupNoise dropped text node: %q", got)
	}
}

func TestTemplateFilesSortedHTMLOnly(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "web/templates/b.html", "b")
	writeFixtureFile(t, dir, "web/templates/a.html", "a")
	writeFixtureFile(t, dir, "web/templates/sub/c.html", "c")
	writeFixtureFile(t, dir, "web/templates/notes.txt", "x")
	t.Chdir(dir)
	got, err := templateFiles([]string{"web/templates"})
	if err != nil {
		t.Fatalf("templateFiles: %v", err)
	}
	want := []string{"web/templates/a.html", "web/templates/b.html", "web/templates/sub/c.html"}
	if !equalStrings(got, want) {
		t.Fatalf("templateFiles = %q, want %q", got, want)
	}
	if _, err := templateFiles([]string{"missing-root"}); err == nil {
		t.Fatal("templateFiles(missing-root) = nil error, want walk error")
	}
}

func TestExtractTemplates(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "web/templates/x.html", `<p>Hello gate</p>`)
	t.Chdir(dir)
	got, err := extractTemplates([]string{"web/templates"})
	if err != nil {
		t.Fatalf("extractTemplates: %v", err)
	}
	want := []string{"web/templates/x.html\tHello gate"}
	if !equalStrings(got, want) {
		t.Fatalf("extractTemplates = %q, want %q", got, want)
	}
	if _, err := extractTemplates([]string{"missing-root"}); err == nil {
		t.Fatal("extractTemplates(missing-root) = nil error, want walk error")
	}
}

func TestGoSourceFilesExcludesTests(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "internal/api/gui_b.go", "package api\n")
	writeFixtureFile(t, dir, "internal/api/gui_a.go", "package api\n")
	writeFixtureFile(t, dir, "internal/api/gui_a_test.go", "package api\n")
	writeFixtureFile(t, dir, "internal/api/other.go", "package api\n")
	t.Chdir(dir)
	setGoGlob(t, "internal/api/gui_*.go")
	got, err := goSourceFiles()
	if err != nil {
		t.Fatalf("goSourceFiles: %v", err)
	}
	want := []string{"internal/api/gui_a.go", "internal/api/gui_b.go"}
	if !equalStrings(got, want) {
		t.Fatalf("goSourceFiles = %q, want %q", got, want)
	}
	setGoGlob(t, "internal/api/none_*.go")
	if _, err := goSourceFiles(); err == nil {
		t.Fatal("goSourceFiles(none) = nil error, want no-match error")
	}
}

func TestExtractGoStringLiteralsOnly(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "internal/api/gui_fixture.go", goFixtureSource)
	t.Chdir(dir)
	got, err := extractGo([]string{"internal/api/gui_fixture.go"})
	if err != nil {
		t.Fatalf("extractGo: %v", err)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"internal/api/gui_fixture.go\tDashboard overview",
		"internal/api/gui_fixture.go\tEvaluation in progress",
		"internal/api/gui_fixture.go\traw \"quoted\" label",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("extractGo missing %q; got %q", want, got)
		}
	}
	for _, banned := range []string{"Commented Out", "dnes", "UNRESOLVED", "/problems?time=dnes"} {
		if strings.Contains(joined, banned) {
			t.Errorf("extractGo leaked %q; got %q", banned, got)
		}
	}
}

func TestExtractGoParseError(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "internal/api/gui_broken.go", "package\n")
	t.Chdir(dir)
	if _, err := extractGo([]string{"internal/api/gui_broken.go"}); err == nil {
		t.Fatal("extractGo(broken) = nil error, want parse error")
	}
}

func TestExtractJS(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "web/assets/static/app.js", "const a = \"Action failed.\";\n")
	t.Chdir(dir)
	got, err := extractJS("web/assets/static/app.js")
	if err != nil {
		t.Fatalf("extractJS: %v", err)
	}
	want := []string{"web/assets/static/app.js\tAction failed."}
	if !equalStrings(got, want) {
		t.Fatalf("extractJS = %q, want %q", got, want)
	}
	if _, err := extractJS("web/assets/static/missing.js"); err == nil {
		t.Fatal("extractJS(missing) = nil error, want read error")
	}
}

func TestJSStrings(t *testing.T) {
	bt := string(rune('`'))
	fixture := "// comment: \"Action failed\"\n" +
		"const a = \"Action failed (HTTP 500).\";\n" +
		"const b = 'Downgrade to UNRESOLVED';\n" +
		"const c = \"it\\'s a typo\";\n" +
		"const d = " + bt + "template \"ignored\"" + bt + ";\n" +
		"/* block comment: \"Rozsah\" */\n"
	got := jsStrings(fixture)
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"Action failed (HTTP 500).",
		"Downgrade to UNRESOLVED",
		"it's a typo",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("jsStrings missing %q; got %q", want, got)
		}
	}
	for _, notWant := range []string{"ignored", "Rozsah"} {
		if strings.Contains(joined, notWant) {
			t.Errorf("jsStrings leaked %q from comment or template literal; got %q", notWant, got)
		}
	}
}

func TestJSStringsUnterminatedConstructs(t *testing.T) {
	bt := string(rune('`'))
	for _, src := range []string{
		"/* never closed \"Action failed\"",
		bt + "never closed",
		"\"never closed",
	} {
		got := jsStrings(src)
		if len(got) > 0 && src[0] == '/' {
			t.Errorf("jsStrings(%q) = %q, want no literal from unclosed comment", src, got)
		}
	}
	if got := jsStrings(bt + "never closed"); len(got) != 0 {
		t.Errorf("jsStrings(unclosed template) = %q, want empty", got)
	}
}

func TestUniqueSortedDedupes(t *testing.T) {
	got := uniqueSorted([]string{"b\tBeta", "a\tAlpha", "b\tBeta", "a\tAlpha"})
	want := []string{"a\tAlpha", "b\tBeta"}
	if !equalStrings(got, want) {
		t.Fatalf("uniqueSorted = %q, want %q", got, want)
	}
}

func TestDiffLines(t *testing.T) {
	missing, extra := diffLines(
		[]string{"a\tAlpha", "b\tBeta"},
		[]string{"b\tBeta", "c\tGamma"},
	)
	if !equalStrings(missing, []string{"a\tAlpha"}) {
		t.Errorf("missing = %q, want [a\\tAlpha]", missing)
	}
	if !equalStrings(extra, []string{"c\tGamma"}) {
		t.Errorf("extra = %q, want [c\\tGamma]", extra)
	}
}

func TestPrintDiffCapsAndSkipsEmpty(t *testing.T) {
	var lines []string
	for i := 0; i <= maxDiffLines+4; i++ {
		lines = append(lines, fmt.Sprintf("web/a.html\tLabel %d", i))
	}
	out := captureStdout(t, func() { printDiff("extra", lines) })
	if !strings.Contains(out, fmt.Sprintf("  extra: %d", len(lines))) {
		t.Errorf("printDiff missing header: %q", out)
	}
	if !strings.Contains(out, fmt.Sprintf("... (%d more)", len(lines)-maxDiffLines)) {
		t.Errorf("printDiff missing cap marker: %q", out)
	}
	if empty := captureStdout(t, func() { printDiff("missing", nil) }); empty != "" {
		t.Errorf("printDiff(empty) = %q, want no output", empty)
	}
}

func TestReadBaselineSkipsHeaderLines(t *testing.T) {
	useFixtureRepo(t, map[string]string{
		baselinePath: "# header one\n\nweb/a.html\tAlpha\nweb/b.html\tBeta\n",
	})
	got, err := readBaseline()
	if err != nil {
		t.Fatalf("readBaseline: %v", err)
	}
	want := []string{"web/a.html\tAlpha", "web/b.html\tBeta"}
	if !equalStrings(got, want) {
		t.Fatalf("readBaseline = %q, want %q", got, want)
	}
}

func TestReadBaselineMissingFile(t *testing.T) {
	useFixtureRepo(t, map[string]string{})
	if _, err := readBaseline(); err == nil {
		t.Fatal("readBaseline(missing) = nil error, want open error")
	}
}

func TestCheckBaselineMatch(t *testing.T) {
	useFixtureRepo(t, map[string]string{
		baselinePath: "# header\nweb/a.html\tAlpha\n",
	})
	var rc int
	out := captureStdout(t, func() { rc = checkBaseline([]string{"web/a.html\tAlpha"}) })
	if rc != 0 {
		t.Fatalf("checkBaseline = %d, want 0; out=%q", rc, out)
	}
	if !strings.Contains(out, "OK: baseline matches (1 lines)") {
		t.Errorf("checkBaseline output = %q", out)
	}
}

func TestCheckBaselineMismatch(t *testing.T) {
	useFixtureRepo(t, map[string]string{
		baselinePath: "# header\nweb/a.html\tAlpha\n",
	})
	var rc int
	out := captureStdout(t, func() { rc = checkBaseline([]string{"web/b.html\tBeta"}) })
	if rc != 1 {
		t.Fatalf("checkBaseline = %d, want 1; out=%q", rc, out)
	}
	for _, want := range []string{
		"FAIL: baseline mismatch — 1 missing, 1 extra",
		"missing (in baseline, not extracted): 1",
		"extra (extracted, not in baseline): 1",
		"web/a.html\tAlpha",
		"web/b.html\tBeta",
		"hint: conscious text change => go run ./ci/enuibaseline -print > " + baselinePath,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("checkBaseline output missing %q; out=%q", want, out)
		}
	}
}

func TestCheckBaselineReadError(t *testing.T) {
	useFixtureRepo(t, map[string]string{})
	var rc int
	out := captureStdout(t, func() { rc = checkBaseline(nil) })
	if rc != 1 || !strings.Contains(out, "FAIL: open baseline") {
		t.Fatalf("checkBaseline(no baseline) = %d, out=%q; want 1 with open error", rc, out)
	}
}

func TestCheckFragments(t *testing.T) {
	var clean int
	out := captureStdout(t, func() { clean = checkFragments([]string{"web/a.html\tAction failed."}) })
	if clean != 0 || !strings.Contains(out, fmt.Sprintf("OK: %d Slovak regression fragments absent", len(regressionFragments))) {
		t.Fatalf("checkFragments(clean) = %d, out=%q", clean, out)
	}
	var hit int
	out = captureStdout(t, func() { hit = checkFragments([]string{"web/a.html\tverdikt ready"}) })
	if hit != 1 || !strings.Contains(out, `FAIL: Slovak fragment found in dump: "verdikt "`) {
		t.Fatalf("checkFragments(hit) = %d, out=%q", hit, out)
	}
}

func TestCheckDocsLang(t *testing.T) {
	useFixtureRepo(t, map[string]string{docsIndex: `<html lang="en"><body></body></html>`})
	var rc int
	out := captureStdout(t, func() { rc = checkDocsLang() })
	if rc != 0 || !strings.Contains(out, "declares lang=en") {
		t.Fatalf("checkDocsLang(en) = %d, out=%q", rc, out)
	}
}

func TestCheckDocsLangFailSk(t *testing.T) {
	useFixtureRepo(t, map[string]string{docsIndex: `<html lang="sk"><body></body></html>`})
	var rc int
	out := captureStdout(t, func() { rc = checkDocsLang() })
	if rc != 1 || !strings.Contains(out, `does not declare <html lang="en">`) {
		t.Fatalf("checkDocsLang(sk) = %d, out=%q", rc, out)
	}
}

func TestCheckDocsLangMissing(t *testing.T) {
	useFixtureRepo(t, map[string]string{})
	var rc int
	out := captureStdout(t, func() { rc = checkDocsLang() })
	if rc != 1 || !strings.Contains(out, "FAIL: read "+docsIndex) {
		t.Fatalf("checkDocsLang(missing) = %d, out=%q", rc, out)
	}
}

func TestCheckSanityFloor(t *testing.T) {
	var rc int
	out := captureStdout(t, func() { rc = checkSanity(minDumpLines) })
	if rc != 0 || !strings.Contains(out, "OK: dump has 100 lines") {
		t.Fatalf("checkSanity(at floor) = %d, out=%q", rc, out)
	}
	out = captureStdout(t, func() { rc = checkSanity(3) })
	if rc != 1 || !strings.Contains(out, "FAIL: dump has 3 lines, expected at least 100") {
		t.Fatalf("checkSanity(3) = %d, out=%q", rc, out)
	}
}

func TestDumpFixtureTree(t *testing.T) {
	useFixtureRepo(t, baseFixtureFiles())
	got, err := dump()
	if err != nil {
		t.Fatalf("dump: %v", err)
	}
	want := []string{
		"internal/api/gui_data.go\tDashboard",
		"web/assets/static/app.js\tAction failed.",
		"web/templates/dashboard.html\tOverview",
		"web/templates/dashboard.html\tRunning investigations",
	}
	if !equalStrings(got, want) {
		t.Fatalf("dump = %q, want %q", got, want)
	}
}

func TestPrintDumpHeaderThenLines(t *testing.T) {
	useFixtureRepo(t, baseFixtureFiles())
	out := captureStdout(t, func() {
		if err := printDump(); err != nil {
			t.Errorf("printDump: %v", err)
		}
	})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != len(headerLines)+4 {
		t.Fatalf("printDump emitted %d lines, want %d: %q", len(lines), len(headerLines)+4, lines)
	}
	for i, h := range headerLines {
		if lines[i] != h {
			t.Errorf("printDump header[%d] = %q, want %q", i, lines[i], h)
		}
	}
	if lines[len(headerLines)] != "internal/api/gui_data.go\tDashboard" {
		t.Errorf("printDump first data line = %q", lines[len(headerLines)])
	}
}

func TestRunCheckPass(t *testing.T) {
	useFixtureRepo(t, runCheckFixture())
	lines, err := dump()
	if err != nil {
		t.Fatalf("dump: %v", err)
	}
	if len(lines) < minDumpLines {
		t.Fatalf("fixture dump has %d lines, need at least %d", len(lines), minDumpLines)
	}
	writeBaseline(t, lines)
	var rc int
	out := captureStdout(t, func() { rc = runCheck() })
	if rc != 0 {
		t.Fatalf("runCheck = %d, want 0; out=%q", rc, out)
	}
	if !strings.Contains(out, fmt.Sprintf("OK: baseline matches (%d lines)", len(lines))) {
		t.Errorf("runCheck output missing baseline match; out=%q", out)
	}
}

func TestRunCheckTamperedBaseline(t *testing.T) {
	useFixtureRepo(t, runCheckFixture())
	lines, err := dump()
	if err != nil {
		t.Fatalf("dump: %v", err)
	}
	extra := "web/templates/dashboard.html\tBogus label"
	tampered := append(append([]string(nil), lines[1:]...), extra)
	writeBaseline(t, tampered)
	var rc int
	out := captureStdout(t, func() { rc = runCheck() })
	if rc != 1 {
		t.Fatalf("runCheck(tampered) = %d, want 1; out=%q", rc, out)
	}
	for _, want := range []string{
		"FAIL: baseline mismatch — 1 missing, 1 extra",
		"missing (in baseline, not extracted): 1",
		"extra (extracted, not in baseline): 1",
		lines[0],
		extra,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("runCheck(tampered) output missing %q; out=%q", want, out)
		}
	}
}

func TestRunCheckExtractionError(t *testing.T) {
	useFixtureRepo(t, baseFixtureFiles())
	templateRoots = []string{"missing-root"}
	var rc int
	out := captureStdout(t, func() { rc = runCheck() })
	if rc != 2 || !strings.Contains(out, "FAIL: extraction error") {
		t.Fatalf("runCheck(broken fixture) = %d, out=%q; want 2", rc, out)
	}
}

func TestMainUsageHelper(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("subprocess helper for TestMainUsageExitCode")
	}
	main()
}

func TestMainUsageExitCode(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainUsageHelper$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("helper exit = %v (out=%q), want exit status 2", err, out)
	}
	if exitErr.ExitCode() != 2 {
		t.Fatalf("helper exit code = %d, want 2 (out=%q)", exitErr.ExitCode(), out)
	}
	if !strings.Contains(string(out), "usage: enuibaseline -print | -check") {
		t.Fatalf("helper output = %q, want usage line", out)
	}
}

// goFixtureSource is the G1 fixture: string literals kept, everything else
// (comments, numbers, runes, wire values, routes, enum values) filtered out.
const goFixtureSource = "package api\n" +
	"\n" +
	"// comment with \"Commented Out\"\n" +
	"const greeting = \"Dashboard overview\"\n" +
	"const progress = \"Evaluation in progress\"\n" +
	"const raw = `raw \"quoted\" label`\n" +
	"const wire = \"dnes\"\n" +
	"const route = \"/problems?time=dnes\"\n" +
	"const state = \"UNRESOLVED\"\n" +
	"var count = 42\n" +
	"var flag = true\n" +
	"var ch = 'x'\n"

// runCheckFixture is a repo-shaped tree whose extraction clears the sanity
// floor (120 distinct text nodes).
func runCheckFixture() map[string]string {
	files := baseFixtureFiles()
	files["web/templates/dashboard.html"] = manyLabelsTemplate(120)
	return files
}

// baseFixtureFiles is the minimal tree covering all four extraction sources.
func baseFixtureFiles() map[string]string {
	return map[string]string{
		"web/templates/dashboard.html": "<!-- comment \"Hidden Note\" -->\n" +
			"<div class=\"card\" title=\"Overview\">\n" +
			"  <p>Running investigations</p>\n" +
			"  <p>Running investigations</p>\n" +
			"  <span>{{ .Count }}</span>\n" +
			"</div>\n",
		docsIndex:                       `<html lang="en"><body></body></html>`,
		"internal/api/gui_data.go":      "package api\n\nconst label = \"Dashboard\"\nconst wire = \"dnes\"\n",
		"internal/api/gui_data_test.go": "package api\n\nconst leak = \"Leaked Test Label\"\n",
		"web/assets/static/app.js":      "const label = \"Action failed.\";\nconst tpl = `ignored template`;\n",
	}
}

// manyLabelsTemplate renders n distinct paragraph text nodes.
func manyLabelsTemplate(n int) string {
	var b strings.Builder
	b.WriteString("<html lang=\"en\"><body>\n")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "<p>Insight %d label</p>\n", i)
	}
	b.WriteString("</body></html>\n")
	return b.String()
}

// writeBaseline writes headerLines plus data lines to the fixture baseline path.
func writeBaseline(t *testing.T, lines []string) {
	t.Helper()
	var b strings.Builder
	for _, h := range headerLines {
		b.WriteString(h + "\n")
	}
	b.WriteString("\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	writeFixtureFile(t, ".", baselinePath, b.String())
}

// setGoGlob points goGlob at a fixture glob and restores it on cleanup.
func setGoGlob(t *testing.T, glob string) {
	t.Helper()
	old := goGlob
	goGlob = glob
	t.Cleanup(func() { goGlob = old })
}

// useFixtureRepo builds a repo-shaped tree, chdirs into it and restores the
// extractor globals after the test.
func useFixtureRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		writeFixtureFile(t, dir, rel, content)
	}
	oldRoots, oldGlob, oldJS := templateRoots, goGlob, jsPath
	t.Cleanup(func() { templateRoots, goGlob, jsPath = oldRoots, oldGlob, oldJS })
	t.Chdir(dir)
	return dir
}

// writeFixtureFile writes content under dir, creating parent directories.
func writeFixtureFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// captureStdout runs fn with os.Stdout redirected to a pipe and returns what
// was written.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() {
		os.Stdout = old
		_ = w.Close()
		_ = r.Close()
	}()
	fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	return <-done
}

// sortedCopy returns a sorted copy without touching the input.
func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// equalStrings reports element-wise equality.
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

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
