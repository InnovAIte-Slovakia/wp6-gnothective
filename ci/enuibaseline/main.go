// enuibaseline — English UI baseline gate.
//
// WHY: UI waves UI-6..UI-17 replaced Slovak labels with English ones, but the
// replacement was point-wise — nothing stopped a Slovak string from coming
// back through a later template, handler or JS edit. This checker freezes the
// set of user-visible strings extracted from the rendered UI sources and fails
// when a string appears, disappears or changes. A conscious text change is a
// visible baseline diff in the MR; an accidental Slovak label is a red gate.
//
// Sources (deterministic, sorted):
//   - T1: web/templates/**/*.html
//   - T2: internal/api/docsui/*.html
//   - G1: internal/api/gui_*.go (test files excluded)
//   - J1: web/assets/static/app.js
//
// Extraction rules:
//   - templates: script/style bodies are stripped (raw-text elements — their
//     content is JS/CSS, not rendered text nodes), HTML and template comments
//     are stripped, remaining {{...}} actions are stripped, text nodes plus
//     title/aria-label/placeholder attribute values are kept, whitespace is
//     collapsed;
//   - Go: string literals only, read through go/parser and the AST
//     (BasicLit with token.STRING), so comments never contribute;
//   - JS: "..." and '...' literals with escape handling; line comments, block
//     comments and template literals are skipped.
//
// Single lowercase tokens (test ids, CSS classes, routes, events), screaming
// enum values and URLs are not user-visible text and are dropped. The wire
// value "dnes" stays the documented exception.
//
// Exit codes: 0 = baseline match, 1 = baseline mismatch or regression fragment
// found, 2 = configuration or extraction error.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// baselinePath is the committed source of truth; the checker never writes
	// it, a conscious text change regenerates it in the MR.
	baselinePath = "tests/ui/fixtures/en_ui_baseline.txt"
	// docsIndex is checked literally (R5b) — the docs shell is English.
	docsIndex = "internal/api/docsui/index.html"
	// minDumpLines is the sanity floor (R5c): an extraction bug that returns
	// almost nothing must fail loud instead of passing an empty baseline.
	minDumpLines = 100
	// maxDiffLines caps the readable diff so the job log stays usable.
	maxDiffLines = 20
)

// headerLines are prepended by -print; -check ignores lines starting with "#".
var headerLines = []string{
	"# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash",
	"# Regenerate: go run ./ci/enuibaseline -print > tests/ui/fixtures/en_ui_baseline.txt",
	"# DO NOT EDIT BY HAND — zmeny baseline len vedome v MR (baseline gate)",
}

// regressionFragments are Slovak strings already removed by earlier waves; a
// reappearance fails even when a careless regeneration captured it.
var regressionFragments = []string{
	"verdikt ",
	"pred. 24h",
	"Akcia zlyhala",
	"<th>Fakt",
	"Volania / budget",
	"Digest korpusu",
	"Rozsah",
	"(od ",
	"otvor frontu",
	"pred 24 h",
	"ochrana proti preklepu",
	"Downgrade na UNRESOLVED",
}

// excludeStrings are documented non-UI wire values that must not be reported.
var excludeStrings = map[string]bool{
	"dnes": true,
}

var (
	templateRoots = []string{"web/templates", "internal/api/docsui"}
	goGlob        = "internal/api/gui_*.go"
	jsPath        = "web/assets/static/app.js"
)

var (
	// reRawScript/reRawStyle match a whole <script>/<style> element including
	// its body (case-insensitive). Their content is raw text by the HTML
	// parsing model, never a rendered text node (spec v1.1 R1 skip rule).
	reRawScript   = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	reRawStyle    = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	reTplComment  = regexp.MustCompile(`(?s)\{\{/\*.*?\*/\}\}`)
	reTplAction   = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	reTag         = regexp.MustCompile(`(?s)<[^>]*>`)
	reAttr        = regexp.MustCompile(`(?is)(?:^|[\s<])(?:title|aria-label|placeholder)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	reSpace       = regexp.MustCompile(`\s+`)
	reHasAlnum    = regexp.MustCompile(`[A-Za-z0-9]`)
	// reLowerToken matches one lowercase token: test ids, CSS classes, events
	// and routes. Route punctuation ?&= belongs to the class because route
	// strings such as "/problems?time=dnes" are not user-visible text
	// (spec case list R2); without it the route table would flood the dump.
	reLowerToken = regexp.MustCompile(`^[a-z0-9_.:?&=/-]+$`)
	// reEnumToken matches screaming enum values (UNRESOLVED, PENDING).
	reEnumToken = regexp.MustCompile(`^[A-Z0-9_]{3,}$`)
)

func main() {
	printFlag := flag.Bool("print", false, "dump extracted strings to stdout")
	checkFlag := flag.Bool("check", false, "compare extraction with "+baselinePath)
	flag.Parse()
	if *printFlag == *checkFlag {
		fmt.Fprintln(os.Stderr, "usage: enuibaseline -print | -check")
		os.Exit(2)
	}
	if *checkFlag {
		os.Exit(runCheck())
	}
	if err := printDump(); err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		os.Exit(2)
	}
}

// printDump writes the header lines followed by every extracted line.
func printDump() error {
	lines, err := dump()
	if err != nil {
		return err
	}
	w := bufio.NewWriter(os.Stdout)
	for _, h := range headerLines {
		if _, err := fmt.Fprintln(w, h); err != nil {
			return err
		}
	}
	for _, l := range lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	return w.Flush()
}

// dump extracts all four sources and returns sorted, deduplicated lines.
func dump() ([]string, error) {
	tpl, err := extractTemplates(templateRoots)
	if err != nil {
		return nil, err
	}
	goFiles, err := goSourceFiles()
	if err != nil {
		return nil, err
	}
	goLines, err := extractGo(goFiles)
	if err != nil {
		return nil, err
	}
	jsLines, err := extractJS(jsPath)
	if err != nil {
		return nil, err
	}
	all := make([]string, 0, len(tpl)+len(goLines)+len(jsLines))
	all = append(all, tpl...)
	all = append(all, goLines...)
	all = append(all, jsLines...)
	return uniqueSorted(all), nil
}

// extractTemplates walks the roots and returns "<relpath>\t<string>" lines.
func extractTemplates(roots []string) ([]string, error) {
	files, err := templateFiles(roots)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f, err)
		}
		rel := filepath.ToSlash(f)
		for _, s := range extractTemplateStrings(string(b)) {
			out = append(out, rel+"\t"+s)
		}
	}
	return out, nil
}

// templateFiles returns every *.html path under the roots, sorted.
func templateFiles(roots []string) ([]string, error) {
	var files []string
	for _, root := range roots {
		err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() && strings.HasSuffix(p, ".html") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", root, err)
		}
	}
	sort.Strings(files)
	return files, nil
}

// extractTemplateStrings implements R1 for a single template body.
func extractTemplateStrings(src string) []string {
	clean := stripMarkupNoise(src)
	var out []string
	for _, part := range reTag.Split(clean, -1) {
		out = appendCandidate(out, part)
	}
	for _, m := range reAttr.FindAllStringSubmatch(clean, -1) {
		out = appendCandidate(out, m[1]+m[2])
	}
	return out
}

// stripMarkupNoise drops raw-text element bodies first (script/style content is
// not text), then comments (they may contain actions), then the remaining
// template actions including trim markers.
func stripMarkupNoise(src string) string {
	s := reRawScript.ReplaceAllString(src, " ")
	s = reRawStyle.ReplaceAllString(s, " ")
	s = reHTMLComment.ReplaceAllString(s, " ")
	s = reTplComment.ReplaceAllString(s, " ")
	return reTplAction.ReplaceAllString(s, " ")
}

// appendCandidate normalizes and filters one raw candidate text.
func appendCandidate(dst []string, raw string) []string {
	s := normalize(raw)
	if s == "" || !reHasAlnum.MatchString(s) {
		return dst
	}
	return append(dst, s)
}

// normalize collapses whitespace runs to one space and trims the edges.
func normalize(raw string) string {
	return strings.TrimSpace(reSpace.ReplaceAllString(raw, " "))
}

// goSourceFiles returns the sorted non-test G1 files.
func goSourceFiles() ([]string, error) {
	matches, err := filepath.Glob(goGlob)
	if err != nil {
		return nil, fmt.Errorf("glob %s: %w", goGlob, err)
	}
	var files []string
	for _, p := range matches {
		if !strings.HasSuffix(p, "_test.go") {
			files = append(files, p)
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("no Go sources matched %s", goGlob)
	}
	return files, nil
}

// extractGo implements R2: AST string literals only, so comments are ignored.
func extractGo(files []string) ([]string, error) {
	fset := token.NewFileSet()
	var out []string
	for _, p := range files {
		file, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		rel := filepath.ToSlash(p)
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				s = lit.Value
			}
			if includeString(s) {
				out = append(out, rel+"\t"+s)
			}
			return true
		})
	}
	return out, nil
}

// extractJS implements R3 for the single JS asset.
func extractJS(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var out []string
	for _, s := range jsStrings(string(b)) {
		if includeString(s) {
			out = append(out, path+"\t"+s)
		}
	}
	return out, nil
}

// jsStrings returns the raw value of every "..." and '...' literal. Line
// comments, block comments and template literals are skipped so documentation
// prose and markup fragments never reach the baseline.
func jsStrings(src string) []string {
	rs := []rune(src)
	var out []string
	for i := 0; i < len(rs); i++ {
		switch {
		case rs[i] == '/' && i+1 < len(rs) && rs[i+1] == '/':
			i = skipLine(rs, i)
		case rs[i] == '/' && i+1 < len(rs) && rs[i+1] == '*':
			i = skipBlock(rs, i)
		case rs[i] == '`':
			i = skipTemplate(rs, i)
		case rs[i] == '"' || rs[i] == '\'':
			var s string
			s, i = readQuoted(rs, i)
			out = append(out, s)
		}
	}
	return out
}

// skipLine moves to the end of the current line comment.
func skipLine(rs []rune, i int) int {
	for i < len(rs) && rs[i] != '\n' {
		i++
	}
	return i
}

// skipBlock moves past a block comment; i points at the closing slash.
func skipBlock(rs []rune, i int) int {
	i += 2
	for i+1 < len(rs) && (rs[i] != '*' || rs[i+1] != '/') {
		i++
	}
	if i+1 >= len(rs) {
		return len(rs) - 1
	}
	return i + 1
}

// skipTemplate moves past a backtick literal; i points at the closing backtick.
func skipTemplate(rs []rune, i int) int {
	i++
	for i < len(rs) && rs[i] != '`' {
		if rs[i] == '\\' {
			i++
		}
		i++
	}
	return i
}

// readQuoted reads one quoted literal starting at i and returns its unescaped
// value plus the index of the closing quote.
func readQuoted(rs []rune, i int) (string, int) {
	quote := rs[i]
	var b strings.Builder
	i++
	for i < len(rs) && rs[i] != quote {
		if rs[i] == '\\' && i+1 < len(rs) {
			i++
			switch rs[i] {
			case 'n':
				b.WriteRune('\n')
			case 't':
				b.WriteRune('\t')
			default:
				b.WriteRune(rs[i])
			}
			i++
			continue
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String(), i
}

// includeString is the shared R2/R3 inclusion rule.
func includeString(s string) bool {
	if len(s) < 3 || !reHasAlnum.MatchString(s) {
		return false
	}
	if excludeStrings[s] || strings.Contains(s, "://") {
		return false
	}
	if reLowerToken.MatchString(s) || reEnumToken.MatchString(s) {
		return false
	}
	return true
}

// uniqueSorted sorts by (path, string) — the tab sorts before any printable
// path character, so sorting whole lines equals sorting the pair — and drops
// duplicates of the same pair.
func uniqueSorted(lines []string) []string {
	sort.Strings(lines)
	out := lines[:0]
	for i, l := range lines {
		if i == 0 || l != lines[i-1] {
			out = append(out, l)
		}
	}
	return out
}

// runCheck performs every gate check and returns the process exit code.
func runCheck() int {
	lines, err := dump()
	if err != nil {
		fmt.Printf("FAIL: extraction error: %v\n", err)
		return 2
	}
	rc := checkFragments(lines)
	rc |= checkDocsLang()
	rc |= checkSanity(len(lines))
	rc |= checkBaseline(lines)
	return rc
}

// checkFragments implements R5.
func checkFragments(lines []string) int {
	joined := strings.Join(lines, "\n")
	hits := 0
	for _, frag := range regressionFragments {
		if strings.Contains(joined, frag) {
			fmt.Printf("FAIL: Slovak fragment found in dump: %q\n", frag)
			hits++
		}
	}
	if hits > 0 {
		return 1
	}
	fmt.Printf("OK: %d Slovak regression fragments absent\n", len(regressionFragments))
	return 0
}

// checkDocsLang implements R5b.
func checkDocsLang() int {
	b, err := os.ReadFile(docsIndex)
	if err != nil {
		fmt.Printf("FAIL: read %s: %v\n", docsIndex, err)
		return 1
	}
	if !strings.Contains(string(b), `<html lang="en">`) {
		fmt.Printf("FAIL: %s does not declare <html lang=\"en\">\n", docsIndex)
		return 1
	}
	fmt.Printf("OK: %s declares lang=en\n", docsIndex)
	return 0
}

// checkSanity implements R5c.
func checkSanity(n int) int {
	if n < minDumpLines {
		fmt.Printf("FAIL: dump has %d lines, expected at least %d (extractor broken?)\n", n, minDumpLines)
		return 1
	}
	fmt.Printf("OK: dump has %d lines (at least %d)\n", n, minDumpLines)
	return 0
}

// checkBaseline implements R4 comparison with a readable diff.
func checkBaseline(lines []string) int {
	want, err := readBaseline()
	if err != nil {
		fmt.Printf("FAIL: %v\n", err)
		return 1
	}
	missing, extra := diffLines(want, lines)
	if len(missing) == 0 && len(extra) == 0 {
		fmt.Printf("OK: baseline matches (%d lines)\n", len(lines))
		return 0
	}
	fmt.Printf("FAIL: baseline mismatch — %d missing, %d extra\n", len(missing), len(extra))
	printDiff("missing (in baseline, not extracted)", missing)
	printDiff("extra (extracted, not in baseline)", extra)
	fmt.Println("hint: conscious text change => go run ./ci/enuibaseline -print > " + baselinePath)
	return 1
}

// readBaseline reads the data lines, ignoring the "#" header lines.
func readBaseline() ([]string, error) {
	f, err := os.Open(baselinePath)
	if err != nil {
		return nil, fmt.Errorf("open baseline: %w", err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var out []string
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read baseline: %w", err)
	}
	return out, nil
}

// diffLines returns baseline-only and extraction-only lines, both sorted.
func diffLines(want, got []string) (missing, extra []string) {
	inWant := make(map[string]bool, len(want))
	for _, l := range want {
		inWant[l] = true
	}
	inGot := make(map[string]bool, len(got))
	for _, l := range got {
		inGot[l] = true
	}
	for _, l := range want {
		if !inGot[l] {
			missing = append(missing, l)
		}
	}
	for _, l := range got {
		if !inWant[l] {
			extra = append(extra, l)
		}
	}
	return missing, extra
}

// printDiff prints a capped section of the diff.
func printDiff(label string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Printf("  %s: %d\n", label, len(lines))
	for i, l := range lines {
		if i == maxDiffLines {
			fmt.Printf("    ... (%d more)\n", len(lines)-maxDiffLines)
			break
		}
		fmt.Printf("    %s\n", l)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
