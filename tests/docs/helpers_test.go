package docs_test

// Shared helpers for the documentation gates in tests/docs
// work package). The exception maps and the file-surface helpers below are also
// consumed by escrow_no_internal_references_test.go (work package step 4b, IMP-3)
// the repository-local mirror of the escrow sanitization gate: the gate itself
// and the profile that decides what leaves the export live in the internal
// export tooling (innovaite-escrow-tools), not in this repository, so keep the
// entries and annotations below in sync with that profile's EXCLUDE map.
//
// Every helper is pure Go standard library: go.mod must stay untouched
// (hard invariant of the issue).

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// nonExportedDevPaths lists permanent dev/CI-only surface that never leaves
// this repository. Interim 1:1 target = the future escrow-tools
// wp6-gnothective profile EXCLUDE list (body; the profile does not
// exist yet, see research U3r gap). Entry semantics: path prefix, trailing
// slash optional.
var nonExportedDevPaths = []string{
	".gitlab-ci.yml",                   // PERMANENT-CI: pipeline definition, runners, registry.
	".gitlab/",                         // PERMANENT-CI: issue templates and CI configuration.
	"sonar-project.properties",         // PERMANENT-CI: Sonar scanner configuration.
	"ana/",                             // PERMANENT-CI: implementation analytics, internal only (holds ana/legacy-docs/ with the legacy design set, quality records, UI artifacts and the runbook).
	"tools/claim-audit/",               // PERMANENT-CI: real claim corpus, no redistribution.
	"helm/gnothective/values-dev.yaml", // PERMANENT-CI: ArgoCD dev overlay with live endpoints.
	"AGENTS.md",                        // PERMANENT-CI: repository governance and working agreements for maintainers, not shipped.
	"cliff.toml",                       // PERMANENT-CI: changelog generator configuration.
	"ci/approval-gate",                 // PERMANENT-CI: internal approval-gate tool.
	"ci/sonar-ratchet",                 // PERMANENT-CI: internal Sonar debt-ratchet tool.
	"TEST_REPORT.md",                   // INTERNAL-QA: measured verification record of the maintainers, not published.
}

// temporaryInternalRefs listed paths that were additionally scheduled for the
// work package documentation rewrite wave. The wave is complete: the
// rewritten pages, the root artifacts and the moved internal documents are
// scanned like any other surface, so the temporary map is empty and the
// tolerated set equals the permanent EXCLUDE-parity list above.
var temporaryInternalRefs = []string{}

// platformProvidedEnv lists variables injected by Kubernetes through the
// downward API. .env.example documents the exclusion itself (header lines
// 14-15: "Kubernetes downward-API attributes (POD_*), which the platform
// injects"); the reads live in internal/telemetry/config.go.
var platformProvidedEnv = map[string]string{
	"POD_NAME":            "internal/telemetry/config.go:57 — downward API, platform-injected.",
	"POD_UID":             "internal/telemetry/config.go:58 — downward API, platform-injected.",
	"POD_NAMESPACE":       "internal/telemetry/config.go:59 — downward API, platform-injected.",
	"POD_CONTAINER_NAME":  "internal/telemetry/config.go:60 — downward API, platform-injected.",
	"POD_DEPLOYMENT_NAME": "internal/telemetry/config.go:61 — downward API, platform-injected.",
}

// envNameRe matches environment-variable names bound through constants. The
// leading underscore group requirement keeps status constants such as
// EnvStateSilent = "SILENT" out.
var envNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)

// directEnvNameRe accepts the argument of an explicit os.Getenv/os.LookupEnv
// call: by construction it is an environment-variable name, so underscore-less
// platform names such as USER are legitimate.
var directEnvNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// dotenvKeyRe matches a valid key on the left side of a KEY=value line.
var dotenvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// repoPathPrefixes are the path families rule B checks when they appear inside
// inline code spans (body, rule B).
var repoPathPrefixes = []string{
	"cmd/", "internal/", "web/", "helm/", "deploy/", "dashboards/", "tests/", "docs/", "ci/",
}

// pathLineSuffixRe strips a ":line" / ":line-line" suffix from a backticked
// reference such as internal/api/server.go:351.
var pathLineSuffixRe = regexp.MustCompile(`:\d+(?:-\d+)?$`)

// mdLinkRe captures the target of an inline Markdown link or image, either in
// angle-bracket form or as the first whitespace-delimited token.
var mdLinkRe = regexp.MustCompile(`\]\(\s*(?:<([^>\n]*)>|([^)\s]+))`)

// schemeRe recognises an absolute URI scheme (http:, mailto:, …).
var schemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// aiMarkingRe recognises the AI-marking sentence in an XML comment.
var aiMarkingRe = regexp.MustCompile(`(?i)(generated/modified by ai|generated by ai|modified by ai)`)

// docFinding is one broken reference found by a consistency helper.
type docFinding struct {
	File   string
	Ref    string
	Reason string
}

func (f docFinding) String() string {
	return fmt.Sprintf("%s: %q — %s", f.File, f.Ref, f.Reason)
}

// docRefKey builds the key used by the known-broken pin maps.
func docRefKey(file, ref string) string {
	return file + "\x00" + ref
}

// mdLine is one Markdown line together with its fence state. Fence is true for
// fence delimiter lines and for every line inside a fenced block.
type mdLine struct {
	Number int
	Text   string
	Fence  bool
}

// fenceRun returns the length and character of a leading fence run.
func fenceRun(s string) (int, byte) {
	if s == "" {
		return 0, 0
	}
	ch := s[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return n, ch
}

// fencedLines splits a Markdown document into lines and marks fenced code
// blocks. Both ``` and ~~~ fences are honoured, with any run length of three
// or more and an optional info string on the opening line.
func fencedLines(content string) []mdLine {
	lines := strings.Split(content, "\n")
	out := make([]mdLine, 0, len(lines))
	var fenceChar byte
	fenceLen := 0
	for i, raw := range lines {
		line := mdLine{Number: i + 1, Text: raw}
		trimmed := strings.TrimLeft(raw, " \t")
		n, ch := fenceRun(trimmed)
		if fenceChar != 0 {
			line.Fence = true
			if ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				fenceChar = 0
				fenceLen = 0
			}
			out = append(out, line)
			continue
		}
		if n >= 3 {
			fenceChar = ch
			fenceLen = n
			line.Fence = true
			out = append(out, line)
			continue
		}
		out = append(out, line)
	}
	return out
}

// markdownLinkTargets returns the inline link and image targets on one line.
// The returned strings are not normalised; callers decide what to resolve.
func markdownLinkTargets(line string) []string {
	matches := mdLinkRe.FindAllStringSubmatch(line, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		target := m[1]
		if target == "" {
			target = m[2]
		}
		if target != "" {
			out = append(out, target)
		}
	}
	return out
}

// markdownCodeSpans returns the inline code spans on one line. Spans are
// delimited by runs of backticks of equal length (CommonMark inline code), so
// double-backtick spans are supported as well.
func markdownCodeSpans(line string) []string {
	var spans []string
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(line) && line[j] == '`' {
			j++
		}
		run := j - i
		found := -1
		for k := j; k < len(line); {
			if line[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(line) && line[m] == '`' {
				m++
			}
			if m-k == run {
				found = k
				break
			}
			k = m
		}
		if found < 0 {
			break
		}
		spans = append(spans, line[j:found])
		i = found + run
	}
	return spans
}

// findModuleRoot walks up from dir until it finds a go.mod file.
func findModuleRoot(dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// repoRoot resolves the repository root from the location of this source file
// first (works from any working directory) and falls back to the current
// working directory walk-up.
func repoRoot(t *testing.T) string {
	t.Helper()
	if _, file, _, ok := runtime.Caller(0); ok {
		if root, found := findModuleRoot(filepath.Dir(file)); found {
			return root
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("repoRoot: getwd: %v", err)
	}
	root, found := findModuleRoot(wd)
	if !found {
		t.Fatalf("repoRoot: go.mod not found above %s", wd)
	}
	return root
}

// trackedFiles returns the repository file inventory. `git ls-files -z` is the
// primary source; the WalkDir fallback keeps the clean-room `git archive`
// export working (no .git directory), skipping exactly what git would not list
// here: .git, the gitignored ai_docs tree, a local .env file and the CI cache
// directories that live inside the checkout.
//
// The listing passes a command-scoped `safe.directory` entry because the CI
// image runs as a different user than the runner checkout owner; without it
// git refuses to work inside the repository ("dubious ownership") and every
// gate would silently fall back to a filesystem walk that also sees the Go
// module cache under .go/pkg/mod (pipeline 6744: 18948 files, 56 violations
// from third-party modules). The exception is scoped to this one git process —
// global git config stays untouched.
func trackedFiles(t *testing.T, root string) []string {
	t.Helper()
	if out, err := exec.Command("git", "-C", root, "-c", "safe.directory="+root, "ls-files", "-z").Output(); err == nil {
		files := splitNul(out)
		if len(files) > 0 {
			return normaliseFiles(files)
		}
	}
	files, err := walkFiles(root)
	if err != nil {
		t.Fatalf("trackedFiles: walk fallback: %v", err)
	}
	return normaliseFiles(files)
}

// splitNul splits a NUL-separated git output and drops empty entries.
func splitNul(out []byte) []string {
	var files []string
	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		files = append(files, string(raw))
	}
	return files
}

// walkFiles is the git-free inventory used by clean-room exports and survives
// a git that refuses the checkout. The CI cache directories that the checkout
// carries next to the sources (.go module cache, .go-build, .sonar) are never
// tracked content and must not enter the gate inventory.
func walkFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "ai_docs" || name == ".go" || name == ".go-build" || name == ".sonar" {
				return filepath.SkipDir
			}
			return nil
		}
		if name == ".git" {
			// In a linked worktree .git is a gitdir pointer file, not a
			// directory, so the SkipDir above never sees it.
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == ".env" {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	return files, err
}

// normaliseFiles converts paths to slash form and sorts them, so both
// inventory modes return the same shape.
func normaliseFiles(files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, filepath.ToSlash(f))
	}
	sort.Strings(out)
	return out
}

// pathMatchesAny reports whether f matches one of the prefix entries.
func pathMatchesAny(f string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(f, p) {
			return true
		}
	}
	return false
}

// pathInExceptionMaps reports whether a repository-relative path is covered by
// the permanent dev-only map or the temporary work package map. References to
// such paths are outside the escrow export surface: a dangling reference to a
// path the export excludes is expected until the rewrite wave removes the
// link, so the consistency rules do not red on it in export mode (v2.3).
func pathInExceptionMaps(rel string) bool {
	if pathMatchesAny(rel, nonExportedDevPaths) || pathMatchesAny(rel, temporaryInternalRefs) {
		return true
	}
	return pathMatchesAny(rel+"/", nonExportedDevPaths) || pathMatchesAny(rel+"/", temporaryInternalRefs)
}

// consistencyScanFiles narrows the inventory to the Markdown files rules A and
// B assert over: tracked .md files outside the permanent dev-only map and the
// temporary work package map. AGENTS.md left the export surface with
// (it lives in nonExportedDevPaths), and the escrow artifacts (docs/README.md)
// stay inside the scan.
func consistencyScanFiles(files []string) []string {
	var out []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".md") {
			continue
		}
		if pathMatchesAny(f, nonExportedDevPaths) || pathMatchesAny(f, temporaryInternalRefs) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// relativeLinkTarget normalises an inline link target into a relative path
// reference. It rejects external schemes, anchors and templated targets.
func relativeLinkTarget(target string) (string, bool) {
	t := strings.TrimSpace(target)
	if strings.HasPrefix(t, "<") && strings.HasSuffix(t, ">") {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "/") {
		return "", false
	}
	if schemeRe.MatchString(t) {
		return "", false
	}
	if i := strings.IndexByte(t, '#'); i >= 0 {
		t = t[:i]
	}
	if t == "" || strings.ContainsAny(t, "{}<>%?") {
		return "", false
	}
	return filepath.ToSlash(t), true
}

// refFinding checks one reference. baseDir is repository-relative ("." for
// root-relative rule-B references, the file directory for rule-A links).
func refFinding(root, file, baseDir, ref, kind string) *docFinding {
	start := filepath.Join(root, filepath.FromSlash(baseDir))
	full := filepath.Join(start, filepath.FromSlash(ref))
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &docFinding{File: file, Ref: ref, Reason: kind + " escapes the repository root"}
	}
	if pathInExceptionMaps(filepath.ToSlash(rel)) {
		return nil
	}
	if _, err := os.Stat(full); err != nil {
		return &docFinding{File: file, Ref: ref, Reason: kind + " target does not exist"}
	}
	return nil
}

// linkFindings implements rule A: every relative Markdown link outside a fenced
// block must resolve on disk, relative to the file that contains it.
func linkFindings(root string, files []string) ([]docFinding, error) {
	var findings []docFinding
	for _, file := range files {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", file, err)
		}
		dir := filepath.Dir(filepath.FromSlash(file))
		for _, line := range fencedLines(string(content)) {
			if line.Fence {
				continue
			}
			for _, target := range markdownLinkTargets(line.Text) {
				ref, ok := relativeLinkTarget(target)
				if !ok {
					continue
				}
				if finding := refFinding(root, file, dir, ref, "relative link"); finding != nil {
					findings = append(findings, *finding)
				}
			}
		}
	}
	return findings, nil
}

// repoPathRef extracts a repository path from one inline code span. Pattern
// references (globs, brace lists, prose elisions) are skipped: they name
// families, not files.
func repoPathRef(span string) (string, bool) {
	s := strings.TrimSpace(span)
	matched := false
	for _, prefix := range repoPathPrefixes {
		if strings.HasPrefix(s, prefix) {
			matched = true
			break
		}
	}
	if !matched {
		return "", false
	}
	if strings.ContainsAny(s, "*?{}<>| \t\"'") || strings.Contains(s, "...") {
		return "", false
	}
	s = pathLineSuffixRe.ReplaceAllString(s, "")
	s = strings.TrimSuffix(s, ",")
	if s == "" {
		return "", false
	}
	return s, true
}

// pathFindings implements rule B: every backticked repository path outside a
// fenced block must exist relative to the repository root and must not escape
// it.
func pathFindings(root string, files []string) ([]docFinding, error) {
	var findings []docFinding
	for _, file := range files {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", file, err)
		}
		for _, line := range fencedLines(string(content)) {
			if line.Fence {
				continue
			}
			for _, span := range markdownCodeSpans(line.Text) {
				ref, ok := repoPathRef(span)
				if !ok {
					continue
				}
				if finding := refFinding(root, file, ".", ref, "backticked repo path"); finding != nil {
					findings = append(findings, *finding)
				}
			}
		}
	}
	return findings, nil
}

// splitKnownBroken separates findings into unexpected ones and stale pins.
func splitKnownBroken(findings []docFinding, known map[string]string) (unexpected []docFinding, stale []string) {
	seen := make(map[string]bool, len(findings))
	for _, f := range findings {
		key := docRefKey(f.File, f.Ref)
		if _, ok := known[key]; ok {
			seen[key] = true
			continue
		}
		unexpected = append(unexpected, f)
	}
	for key := range known {
		if !seen[key] {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	return unexpected, stale
}

// dotenvKeys parses a KEY=value template and returns the key set.
func dotenvKeys(content string) map[string]bool {
	keys := make(map[string]bool)
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if dotenvKeyRe.MatchString(name) {
			keys[name] = true
		}
	}
	return keys
}

// extractEnvReads walks the non-test Go sources under internal/ and cmd/ and
// returns every environment variable name it finds, mapped to the first
// "file:line" where the name appears as a literal.
//
// Two literal shapes are collected (no symbolic resolution beyond a constant's
// own value — that is the literal boundary of the rule):
//
//  1. the string argument of a direct os.Getenv("X") / os.LookupEnv("X") call;
//  2. package-level const/var string bindings whose identifier mentions "env"
//     and whose value has environment-variable shape. config.LoadFromEnv
//     receives its lookup function (internal/core/config/config.go:681) and the
//     loader methods take the Env* constants by name, so the os.* call never
//     sees a literal; the constant value is the literal that binds the name.
//     The same shape covers cmd/gnothective lowercase bindings such as
//     envArbiterMaxTokens and retEnvDays.
func extractEnvReads(root string) (map[string]string, error) {
	found := make(map[string]string)
	for _, dir := range []string{"internal", "cmd"} {
		base := filepath.Join(root, dir)
		if _, statErr := os.Stat(base); errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			return collectEnvFromFile(root, path, found)
		})
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// collectEnvFromFile adds the env names found in one Go file to found.
func collectEnvFromFile(root, path string, found map[string]string) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return err
	}
	rel = filepath.ToSlash(rel)
	add := func(env string, pos token.Pos) {
		if _, ok := found[env]; !ok {
			found[env] = fmt.Sprintf("%s:%d", rel, fset.Position(pos).Line)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		base, ok := sel.X.(*ast.Ident)
		if !ok || base.Name != "os" {
			return true
		}
		if sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv" {
			return true
		}
		if len(call.Args) == 0 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if env, uerr := strconv.Unquote(lit.Value); uerr == nil && directEnvNameRe.MatchString(env) {
			add(env, lit.Pos())
		}
		return true
	})
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if !strings.Contains(strings.ToLower(ident.Name), "env") {
					continue
				}
				env, uerr := strconv.Unquote(lit.Value)
				if uerr != nil || !envNameRe.MatchString(env) {
					continue
				}
				add(env, lit.Pos())
			}
		}
	}
	return nil
}

// missingEnvVars returns the sorted env names present in extracted but absent
// from the documented key set and from the explicit skip map.
func missingEnvVars(extracted map[string]string, keys map[string]bool, skip map[string]string) []string {
	var missing []string
	for name := range extracted {
		if keys[name] {
			continue
		}
		if _, ok := skip[name]; ok {
			continue
		}
		missing = append(missing, name)
	}
	sort.Strings(missing)
	return missing
}

// sortedKeys returns the sorted keys of an env-name map.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// validateSVGFile validates one SVG file against the house style of
// rule C.
func validateSVGFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := validateSVGContent(data); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// validateSVGContent validates SVG bytes: well-formed XML, <svg> root, a
// four-component numeric viewBox, <title>, <desc>, role="img", an AI-marking
// comment and no <image>/<script>/<foreignObject> elements. All problems are
// reported together so a seeded defect describes itself.
func validateSVGContent(data []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var (
		rootSeen   bool
		rootSVG    bool
		viewBox    string
		role       string
		titles     int
		descs      int
		hasMarking bool
		forbidden  []string
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("malformed XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := t.Name.Local
			if !rootSeen {
				rootSeen = true
				rootSVG = local == "svg"
				for _, attr := range t.Attr {
					switch attr.Name.Local {
					case "viewBox":
						viewBox = attr.Value
					case "role":
						role = attr.Value
					}
				}
				continue
			}
			switch local {
			case "title":
				titles++
			case "desc":
				descs++
			case "image", "script", "foreignObject":
				forbidden = append(forbidden, local)
			}
		case xml.Comment:
			if aiMarkingRe.Match(t) {
				hasMarking = true
			}
		}
	}
	var problems []string
	if !rootSeen || !rootSVG {
		problems = append(problems, "root element is not <svg>")
	}
	if role != "img" {
		problems = append(problems, `root <svg> has no role="img"`)
	}
	fields := strings.FieldsFunc(viewBox, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(fields) != 4 {
		problems = append(problems, fmt.Sprintf("viewBox %q is not four numeric components", viewBox))
	} else {
		for _, field := range fields {
			if _, err := strconv.ParseFloat(field, 64); err != nil {
				problems = append(problems, fmt.Sprintf("viewBox %q has a non-numeric component %q", viewBox, field))
				break
			}
		}
	}
	if titles == 0 {
		problems = append(problems, "missing <title>")
	}
	if descs == 0 {
		problems = append(problems, "missing <desc>")
	}
	if !hasMarking {
		problems = append(problems, "missing AI-marking XML comment")
	}
	for _, name := range forbidden {
		problems = append(problems, "forbidden element <"+name+">")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// pinnedSVGNames returns the media/*.svg names listed as inline code in the
// docs index (the pinned diagram register).
func pinnedSVGNames(readme string) []string {
	seen := make(map[string]bool)
	for _, line := range fencedLines(readme) {
		if line.Fence {
			continue
		}
		for _, span := range markdownCodeSpans(line.Text) {
			s := strings.TrimSpace(span)
			if !strings.HasPrefix(s, "media/") || !strings.HasSuffix(s, ".svg") {
				continue
			}
			seen[s] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// svgInventoryFindings implements rule D: exactly five pinned diagrams in
// docs/media/, no unpinned SVG inside that directory and no orphan SVG
// elsewhere under docs/.
func svgInventoryFindings(files, pinned []string) []string {
	var findings []string
	if len(pinned) != 5 {
		findings = append(findings, fmt.Sprintf("expected exactly 5 pinned diagrams in docs/README.md, found %d", len(pinned)))
	}
	pins := make(map[string]bool, len(pinned))
	for _, p := range pinned {
		pins[p] = true
	}
	media := make(map[string]bool)
	var orphans []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".svg") {
			continue
		}
		if strings.HasPrefix(f, "docs/media/") {
			media[f] = true
			continue
		}
		if strings.HasPrefix(f, "docs/") {
			orphans = append(orphans, f)
		}
	}
	for p := range pins {
		if !media["docs/"+p] {
			findings = append(findings, "pinned diagram missing on disk: docs/"+p)
		}
	}
	for f := range media {
		if !pins[strings.TrimPrefix(f, "docs/")] {
			findings = append(findings, "unpinned SVG in docs/media: "+f)
		}
	}
	for _, orphan := range orphans {
		findings = append(findings, "orphan SVG outside docs/media: "+orphan)
	}
	sort.Strings(findings)
	return findings
}

// cliSurface is the command-line surface extracted from cmd/gnothective.
type cliSurface struct {
	Main        string
	Subcommands []string
	Flags       []string
}

// extractCLISurface parses cmd/gnothective without building it: the subcommand
// switch on os.Args[1] in main.go is resolved through package constants, and
// flags are collected from every flag.NewFlagSet registration in the package.
// The manually parsed backfill flag (cmd/gnothective/backfill_hypotheses.go:46,
// ":--dry-run", no FlagSet) is intentionally outside this AST shape.
func extractCLISurface(root string) (cliSurface, error) {
	dir := filepath.Join(root, "cmd", "gnothective")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return cliSurface{}, fmt.Errorf("read %s: %w", dir, err)
	}
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if perr != nil {
			return cliSurface{}, fmt.Errorf("parse %s: %w", name, perr)
		}
		files[name] = file
	}
	consts := make(map[string]string)
	for _, file := range files {
		for name, value := range packageConstStrings(file) {
			consts[name] = value
		}
	}
	mainFile, ok := files["main.go"]
	if !ok {
		return cliSurface{}, errors.New("cmd/gnothective/main.go not found")
	}
	subs, err := subcommandsFromMain(mainFile, consts)
	if err != nil {
		return cliSurface{}, err
	}
	flagSet := make(map[string]bool)
	for _, file := range files {
		for name := range flagSetReceivers(file) {
			flagSet[name] = true
		}
	}
	flags := make(map[string]bool)
	for _, file := range files {
		for _, name := range flagNames(file, flagSet) {
			flags[name] = true
		}
	}
	return cliSurface{
		Main:        "cmd/gnothective/main.go",
		Subcommands: sortedSet(subs),
		Flags:       sortedSet(flags),
	}, nil
}

// subcommandsFromMain reads the `switch os.Args[1]` cases and resolves
// identifiers through package const strings.
func subcommandsFromMain(file *ast.File, consts map[string]string) (map[string]bool, error) {
	subs := make(map[string]bool)
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		idx, ok := sw.Tag.(*ast.IndexExpr)
		if !ok {
			return true
		}
		base, ok := idx.X.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		baseIdent, ok := base.X.(*ast.Ident)
		if !ok || baseIdent.Name != "os" || base.Sel.Name != "Args" {
			return true
		}
		found = true
		for _, stmt := range sw.Body.List {
			clause, ok := stmt.(*ast.CaseClause)
			if !ok || clause.List == nil {
				continue
			}
			for _, expr := range clause.List {
				switch v := expr.(type) {
				case *ast.BasicLit:
					if v.Kind == token.STRING {
						if s, uerr := strconv.Unquote(v.Value); uerr == nil {
							subs[s] = true
						}
					}
				case *ast.Ident:
					if s, ok := consts[v.Name]; ok {
						subs[s] = true
					}
				}
			}
		}
		return true
	})
	if !found {
		return nil, errors.New("subcommand switch os.Args[1] not found in cmd/gnothective/main.go")
	}
	return subs, nil
}

// packageConstStrings collects package-level string constants of one file.
func packageConstStrings(file *ast.File) map[string]string {
	out := make(map[string]string)
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if value, uerr := strconv.Unquote(lit.Value); uerr == nil {
					out[ident.Name] = value
				}
			}
		}
	}
	return out
}

// flagSetReceivers returns the identifiers assigned from flag.NewFlagSet.
func flagSetReceivers(file *ast.File) map[string]bool {
	recv := make(map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		ident, ok := assign.Lhs[0].(*ast.Ident)
		if !ok {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "NewFlagSet" {
			return true
		}
		recv[ident.Name] = true
		return true
	})
	return recv
}

// flagNames returns the flag names registered on the given FlagSet values.
func flagNames(file *ast.File, receivers map[string]bool) []string {
	var names []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		base, ok := sel.X.(*ast.Ident)
		if !ok || !receivers[base.Name] {
			return true
		}
		argIndex := 1
		if !strings.HasSuffix(sel.Sel.Name, "Var") {
			switch sel.Sel.Name {
			case "String", "Bool", "Int", "Int64", "Uint", "Uint64", "Float64", "Duration":
				argIndex = 0
			default:
				return true
			}
		}
		if len(call.Args) <= argIndex {
			return true
		}
		lit, ok := call.Args[argIndex].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if value, uerr := strconv.Unquote(lit.Value); uerr == nil && value != "" {
			names = append(names, strings.TrimLeft(value, "-"))
		}
		return true
	})
	return names
}

// sortedSet returns the sorted keys of a string set.
func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// openapiV1Paths locates the file that declares handleOpenapi and extracts
// every /api/v1/* path from the OpenAPI document literal in that file.
func openapiV1Paths(root string) ([]string, error) {
	base := filepath.Join(root, "internal")
	located := ""
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || located != "" {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return fmt.Errorf("parse %s: %w", path, perr)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if ok && fn.Name.Name == "handleOpenapi" {
				located = path
			}
			return true
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if located == "" {
		return nil, errors.New("handleOpenapi not found under internal/")
	}
	return openapiV1PathsFromFile(located)
}

// openapiV1PathsFromFile extracts /api/v1/* path keys from the OpenAPI JSON
// document literal(s) of the file that serves GET /openapi.json.
func openapiV1PathsFromFile(path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	serves := false
	ast.Inspect(file, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "handleOpenapi" {
			serves = true
		}
		return true
	})
	if !serves {
		return nil, fmt.Errorf("%s: handleOpenapi not declared", path)
	}
	paths := make(map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		raw, uerr := strconv.Unquote(lit.Value)
		if uerr != nil || !strings.Contains(raw, `"paths"`) {
			return true
		}
		var doc struct {
			Paths map[string]json.RawMessage `json:"paths"`
		}
		if json.Unmarshal([]byte(raw), &doc) != nil {
			return true
		}
		for p := range doc.Paths {
			if strings.HasPrefix(p, "/api/v1/") {
				paths[p] = true
			}
		}
		return true
	})
	if len(paths) == 0 {
		return nil, fmt.Errorf("%s: no /api/v1 paths found in the OpenAPI literal", path)
	}
	return sortedSet(paths), nil
}

// nonTestPackages returns every directory under dirs that holds at least one
// non-test .go file, as slash paths relative to the repository root.
func nonTestPackages(root string, dirs ...string) ([]string, error) {
	packages := make(map[string]bool)
	for _, dir := range dirs {
		base := filepath.Join(root, dir)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(root, filepath.Dir(path))
			if rerr != nil {
				return rerr
			}
			packages[filepath.ToSlash(rel)] = true
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return sortedSet(packages), nil
}

// Version extraction patterns. Chart.yaml carries a plain `version:` key;
// CHANGELOG.md carries release headers; README.md and RELEASE_NOTES.md are
// expected to state the version on a line that mentions "version". The served
// OpenAPI contract and the ldflags-injected ServiceVersion default carry the
// same release identity, so they are version artifacts too.
var (
	chartVersionRe     = regexp.MustCompile(`(?m)^version:\s*v?(\d+\.\d+\.\d+)\s*$`)
	changelogVersionRe = regexp.MustCompile(`(?m)^##\s*\[?v?(\d+\.\d+\.\d+)\]?`)
	textVersionRe      = regexp.MustCompile(`(?im)^.*?\bversion\b[^0-9\n]{0,12}v?(\d+\.\d+\.\d+)`)
	// openapiVersionRe matches the info.version value of the served OpenAPI
	// document; the other "version" keys in that file are schema properties
	// (objects, no quoted number), so the quoted value is unique.
	openapiVersionRe = regexp.MustCompile(`(?m)^[ \t]*"version":[ \t]*"v?(\d+\.\d+\.\d+)"`)
	// serviceVersionRe matches the ServiceVersion default via its numeric core:
	// the `-dev` suffix marks a non-release build and is dropped the same way
	// the chart pattern tolerates a leading `v`, but the suffix itself must be
	// present — a missing suffix fails the artifact, never passes silently.
	serviceVersionRe = regexp.MustCompile(`(?m)^var ServiceVersion\s*=\s*"v?(\d+\.\d+\.\d+)-dev"`)
)

// versionSeedOpenapi renders a minimal served-spec seed whose info.version
// carries the given value; versionSeedService renders the ServiceVersion
// declaration with the given value. Both keep the seeded artifacts small: the
// negative suite only needs the lines the rule patterns anchor to.
func versionSeedOpenapi(version string) string {
	return "const openapiSpec = `{\n  \"openapi\": \"3.1.0\",\n  \"info\": {\n    \"version\": \"" + version + "\"\n  }\n}`\n"
}

// versionSeedService renders the ldflags target declaration for a version.
func versionSeedService(version string) string {
	return "var ServiceVersion = \"" + version + "\"\n"
}

// versionsFrom reads the version artifacts present under root. Absent files are
// skipped silently; present files must yield a version.
func versionsFrom(root string) (map[string]string, error) {
	specs := []struct {
		name string
		re   *regexp.Regexp
	}{
		{"helm/gnothective/Chart.yaml", chartVersionRe},
		{"README.md", textVersionRe},
		{"CHANGELOG.md", changelogVersionRe},
		{"RELEASE_NOTES.md", textVersionRe},
		{"internal/api/openapi.go", openapiVersionRe},
		{"internal/core/domain/types.go", serviceVersionRe},
	}
	versions := make(map[string]string)
	for _, spec := range specs {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(spec.name)))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		match := spec.re.FindStringSubmatch(string(data))
		if match == nil {
			return nil, fmt.Errorf("%s: version not found", spec.name)
		}
		versions[spec.name] = match[1]
	}
	return versions, nil
}

// versionMismatches implements rule I: every present version artifact must
// report the same version. The Helm chart is the release source of truth, so it
// anchors the comparison whenever it is present; otherwise the alphabetically
// first artifact does. The returned entries name the deviating artifacts.
func versionMismatches(versions map[string]string) []string {
	names := make([]string, 0, len(versions))
	for name := range versions {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) < 2 {
		return nil
	}
	want := versions[names[0]]
	if chart, ok := versions["helm/gnothective/Chart.yaml"]; ok {
		want = chart
	}
	var out []string
	for _, name := range names {
		if name == "helm/gnothective/Chart.yaml" {
			continue
		}
		if versions[name] != want {
			out = append(out, fmt.Sprintf("%s=%s (want %s)", name, versions[name], want))
		}
	}
	return out
}

// missingFromDoc returns the required strings that do not appear in doc.
func missingFromDoc(required []string, doc string) []string {
	var missing []string
	for _, req := range required {
		if !strings.Contains(doc, req) {
			missing = append(missing, req)
		}
	}
	sort.Strings(missing)
	return missing
}

// readmeMissingLinks implements rule H: every live docs/*.md page and every
// root-level Markdown artifact must be linked from the root README.
func readmeMissingLinks(root string, files []string) ([]string, error) {
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		return nil, err
	}
	linked := make(map[string]bool)
	for _, line := range fencedLines(string(readme)) {
		if line.Fence {
			continue
		}
		for _, target := range markdownLinkTargets(line.Text) {
			if ref, ok := relativeLinkTarget(target); ok {
				linked[filepath.ToSlash(filepath.Clean(ref))] = true
			}
		}
	}
	var required []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".md") || f == "README.md" {
			continue
		}
		// Rule H only indexes the export surface: a root artifact that lives in
		// nonExportedDevPaths (AGENTS.md since) never ships, so
		// linking it from README.md would be a broken link in the export.
		if pathMatchesAny(f, nonExportedDevPaths) {
			continue
		}
		if !strings.Contains(f, "/") {
			required = append(required, f)
			continue
		}
		if strings.HasPrefix(f, "docs/") && !strings.Contains(strings.TrimPrefix(f, "docs/"), "/") {
			required = append(required, f)
		}
	}
	var missing []string
	for _, req := range required {
		if !linked[filepath.ToSlash(filepath.Clean(req))] {
			missing = append(missing, req)
		}
	}
	sort.Strings(missing)
	return missing, nil
}

// mustReadFile reads a file or fails the test.
func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// writeFile seeds one file below root and returns its absolute path.
func writeFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
	return path
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
