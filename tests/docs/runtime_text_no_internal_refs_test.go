package docs_test

// Shipped-text consistency gate for gnothective (escrow reviews
// #7 and #16; widened by): the text the binary serves or ships must
// not carry internal ticket or design-document identifiers. The denied
// families are the task ids (T-…), the internal design documents (docs/0x), the
// analytics tree (ana/NN), the architecture decision records (ADR-YYYY-NNNN),
// the escrow work packages (ESCROW-N), the engineering-review findings (ER-N),
// the pitfall and pattern notes (PIT-N, PAT-N) and the issue references
// ("issue #N"). A bare "#N" is deliberately not a family: CSS hex colours and
// HTML anchors share that shape.
//
// Surfaces, all of them part of the delivered artifact:
//   - the OpenAPI contract served at /openapi.json and /docs (string values
//     of the const openapiSpec, decoded as JSON — not the Go source text, so
//     Go comments are out of scope here);
//   - every embedded template under web/templates (Go-template comments are
//     stripped by the engine, HTML comments are served, so both are scanned);
//   - every embedded static asset under web/assets/static and the Swagger UI
//     shell internal/api/docsui/index.html;
//   - the runtime string literals of the files that produce operator- or
//     recipient-facing text (CLI output, report text, SMTP errors);
//   - the GUI payload literals (DEF-2, remediation): the
//     internal/api/gui_*.go files assemble every server-rendered screen and
//     cmd/gnothective/gui.go composes the /config quorum-collision banner, so
//     their string literals are served text even though they are built in Go;
//   - the served-response literals: the handler files whose literals land in
//     an HTTP response body (RFC 7807 detail/hint or a JSON field);
//   - the dashboard artifacts: the Grafana dashboard as code and
//     its import guide, both part of the export but never served by the
//     binary, so the deny rule reaches them through their own surface.
//
// Boundary of the gate: the deny rule applies to text a client can read, so
// a reference inside served text is in scope wherever it lives — a docs/ or
// ADR identifier served to a user is exactly the defect this gate blocks.
// Out of scope are the classes that never reach a client: structured-logging
// (slog) messages deliberately stay in the development language, and the
// matcher/pattern literals (regexes, SQL, template syntax) are code, not
// prose. Test files are excluded from the globbed GUI set because an
// assertion message may name an internal artefact without serving it.
//
// The pitfall notes (PIT-YYYY-MMDD-NNN) stay the documented near-miss: they
// are engineering memory kept next to the code they explain, so the deny rule
// excises that exact shape instead of reporting it (boundary
// reaffirmed by).

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// internalRefFamily is one denied identifier family. The table is the single
// source of internalRefRe, so a sensitivity test can prove that every family
// still matches a planted sample: a pattern that silently stops matching would
// shrink the gate without any other visible failure.
type internalRefFamily struct {
	name    string
	pattern string
	sample  string
}

// internalRefFamilies lists the denied families: the four of and the
// five of. The analytics-tree pattern carries a leading word
// boundary so a third-party "grafana/…" path is not a hit.
var internalRefFamilies = []internalRefFamily{
	{"task id", `\bT-\d+`, "see T-604 for the decision"},
	{"design document", `docs/0\d`, "per docs/02 the contract holds"},
	{"analytics tree", `\bana/\d\d`, "catalogue ana/09 is authoritative"},
	{"decision record", `ADR-\d{4}-\d+`, "recorded in ADR-2026-0004"},
	{"escrow work package", `\bESCROW-\d+`, "landed with ESCROW-12"},
	{"engineering review", `\bER-\d+`, "finding ER-72 applies here"},
	{"pitfall note", `\bPIT-\d+`, "logged as PIT-1210 in the ledger"},
	{"pattern note", `\bPAT-\d+`, "pattern PAT-0928 covers it"},
	{"issue reference", `issue\s+#\d+`, "fixed in issue #397"},
}

// internalRefRe matches every denied identifier family.
var internalRefRe = regexp.MustCompile(internalRefPattern())

// pitfallNotePrefixRe recognises a pitfall note at the start of a deny match.
// The pitfall family match stops at the first dash group ("pitfall note"), so the
// near-miss shape is tested against the text that follows the match start.
var pitfallNotePrefixRe = regexp.MustCompile(`^PIT-\d{4}-\d{4}-\d{3}\b`)

// internalRefPattern joins the family patterns into the deny alternation.
func internalRefPattern() string {
	parts := make([]string, 0, len(internalRefFamilies))
	for _, family := range internalRefFamilies {
		parts = append(parts, family.pattern)
	}
	return strings.Join(parts, "|")
}

// runtimeLiteralFiles lists the Go files whose string literals reach an
// operator or a mail recipient; only their literals are scanned, because
// bulk structured-logging messages deliberately stay in the development
// language (implementor decision recorded in the MR body).
var runtimeLiteralFiles = []string{
	"internal/core/reportgen/reportgen.go",
	"internal/core/notify/smtp_transport.go",
	"cmd/migrate/main.go",
}

// guiPayloadGlob selects the Go files that build the served GUI payload; the
// glob keeps a future gui_*.go file in scope without editing the gate.
const guiPayloadGlob = "internal/api/gui_*.go"

// guiPayloadExtraFiles lists GUI payload sources outside internal/api: the
// /config quorum-collision banner is composed in the cmd wiring and rendered
// by config.html (DEF-1, remediation).
var guiPayloadExtraFiles = []string{"cmd/gnothective/gui.go"}

// servedResponseFiles lists the handler files whose literals become an HTTP
// response body (RFC 7807 detail/hint or a JSON field), so they are served
// text even though the payload is assembled in Go.
var servedResponseFiles = []string{
	"internal/api/admin.go",
	"internal/api/idempotency.go",
	"internal/api/muterules.go",
	"internal/api/readhandlers.go",
}

// shippedRefFinding is one denied identifier found on a shipped surface.
type shippedRefFinding struct {
	Surface string
	Where   string
	Match   string
}

func (f shippedRefFinding) String() string {
	return f.Surface + " " + f.Where + ": " + f.Match
}

// dashboardSurfaceGlobs select the dashboard artifacts that ship with the
// export: the Grafana dashboard as code and its import guide.
// dashboard_test.go stays out of the set: a test may name an internal artefact
// without shipping it.
var dashboardSurfaceGlobs = []string{
	"dashboards/*.json",
	"dashboards/*.md",
}

// scanShippedText returns every denied identifier in one text blob.
func scanShippedText(surface, where, text string) []shippedRefFinding {
	locations := internalRefRe.FindAllStringIndex(text, -1)
	out := make([]shippedRefFinding, 0, len(locations))
	for _, loc := range locations {
		if pitfallNotePrefixRe.MatchString(text[loc[0]:]) {
			continue
		}
		out = append(out, shippedRefFinding{Surface: surface, Where: where, Match: text[loc[0]:loc[1]]})
	}
	return out
}

// scanDashboardText scans the dashboard artifacts and returns the findings,
// the number of files and the number of bytes inspected.
func scanDashboardText(t *testing.T, root string) ([]shippedRefFinding, int, int) {
	t.Helper()
	var files []string
	for _, glob := range dashboardSurfaceGlobs {
		paths, err := filepath.Glob(filepath.Join(root, glob))
		if err != nil {
			t.Fatalf("glob %s: %v", glob, err)
		}
		files = append(files, paths...)
	}
	sort.Strings(files)
	var findings []shippedRefFinding
	inspected := 0
	for _, path := range files {
		info, statErr := os.Stat(path)
		if statErr != nil || info.IsDir() {
			continue
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		content := mustReadFile(t, path)
		inspected += len(content)
		findings = append(findings, scanShippedText("dashboard artifact", filepath.ToSlash(rel), content)...)
	}
	return findings, len(files), inspected
}

// scanServedSpec decodes the served OpenAPI contract and scans every string
// value in it. The contract is read from the AST so that the Go source text
// (comments included) cannot mask or fake the served payload.
func scanServedSpec(t *testing.T, root string) ([]shippedRefFinding, int) {
	t.Helper()
	path := filepath.Join(root, "internal", "api", "openapi.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var raw string
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if name.Name != "openapiSpec" || i >= len(vs.Values) {
				continue
			}
			lit, ok := vs.Values[i].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			if s, uerr := strconv.Unquote(lit.Value); uerr == nil {
				raw = s
			}
		}
		return true
	})
	if raw == "" {
		t.Fatalf("%s: const openapiSpec not found", path)
	}
	var doc any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("%s: served contract is not valid JSON: %v", path, err)
	}
	var findings []shippedRefFinding
	count := 0
	var walk func(node any, at string)
	walk = func(node any, at string) {
		switch v := node.(type) {
		case map[string]any:
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(v[k], at+"/"+k)
			}
		case []any:
			for i, item := range v {
				walk(item, at+"["+strconv.Itoa(i)+"]")
			}
		case string:
			count++
			findings = append(findings, scanShippedText("served OpenAPI", at, v)...)
		}
	}
	walk(doc, "")
	return findings, count
}

// scanEmbeddedText scans the templates, the static assets and the Swagger UI
// shell. Every one of them is embedded into the binary.
func scanEmbeddedText(t *testing.T, root string) ([]shippedRefFinding, int) {
	t.Helper()
	templates, err := filepath.Glob(filepath.Join(root, "web", "templates", "*.html"))
	if err != nil {
		t.Fatalf("glob templates: %v", err)
	}
	assets, err := filepath.Glob(filepath.Join(root, "web", "assets", "static", "*"))
	if err != nil {
		t.Fatalf("glob assets: %v", err)
	}
	files := make([]string, 0, len(templates)+len(assets)+1)
	files = append(files, templates...)
	files = append(files, assets...)
	files = append(files, filepath.Join(root, "internal", "api", "docsui", "index.html"))
	sort.Strings(files)
	var findings []shippedRefFinding
	for _, path := range files {
		info, serr := os.Stat(path)
		if serr != nil || info.IsDir() {
			continue
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)
		findings = append(findings, scanShippedText("embedded text", rel, mustReadFile(t, path))...)
	}
	return findings, len(files)
}

// scanGoLiteralFiles scans the string literals of the given Go files and
// returns the findings plus the number of literals inspected.
func scanGoLiteralFiles(t *testing.T, root, surface string, rels []string) ([]shippedRefFinding, int) {
	t.Helper()
	var findings []shippedRefFinding
	count := 0
	for _, rel := range rels {
		path := filepath.Join(root, filepath.FromSlash(rel))
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, uerr := strconv.Unquote(lit.Value)
			if uerr != nil {
				return true
			}
			count++
			pos := fset.Position(lit.Pos())
			findings = append(findings, scanShippedText(surface, rel+":"+strconv.Itoa(pos.Line), s)...)
			return true
		})
	}
	return findings, count
}

// guiPayloadFiles resolves the GUI payload glob and drops the tests: a test
// file may name an internal artefact in an assertion message without serving
// it.
func guiPayloadFiles(t *testing.T, root string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, guiPayloadGlob))
	if err != nil {
		t.Fatalf("glob %s: %v", guiPayloadGlob, err)
	}
	rels := make([]string, 0, len(paths)+len(guiPayloadExtraFiles))
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		rels = append(rels, filepath.ToSlash(rel))
	}
	rels = append(rels, guiPayloadExtraFiles...)
	sort.Strings(rels)
	return rels
}

// scanRuntimeLiterals scans the string literals of the runtime output files.
func scanRuntimeLiterals(t *testing.T, root string) ([]shippedRefFinding, int) {
	t.Helper()
	return scanGoLiteralFiles(t, root, "runtime literal", runtimeLiteralFiles)
}

// TestShippedTextHasNoInternalRefs is the acceptance gate.
func TestShippedTextHasNoInternalRefs(t *testing.T) {
	if !strictEscrowDocsLock {
		t.Skip("ESCROW-12 flips strictEscrowDocsLock; the shipped-text gate lands with it")
	}
	root := repoRoot(t)

	specFindings, specStrings := scanServedSpec(t, root)
	embedFindings, embedFiles := scanEmbeddedText(t, root)
	litFindings, literals := scanRuntimeLiterals(t, root)
	guiFiles := guiPayloadFiles(t, root)
	guiFindings, guiLiterals := scanGoLiteralFiles(t, root, "GUI payload literal", guiFiles)
	bodyFindings, bodyLiterals := scanGoLiteralFiles(t, root, "served response literal", servedResponseFiles)
	dashboardFindings, dashFiles, dashBytes := scanDashboardText(t, root)
	t.Logf("scanned: openapi strings=%d embedded files=%d runtime literals=%d GUI files=%d GUI literals=%d served-response files=%d served-response literals=%d dashboard files=%d dashboard bytes=%d",
		specStrings, embedFiles, literals, len(guiFiles), guiLiterals, len(servedResponseFiles), bodyLiterals, dashFiles, dashBytes)

	// Anti-vacuity: a gate over an empty surface would be green by accident.
	if specStrings < 1000 {
		t.Fatalf("served OpenAPI strings scanned = %d, want at least 1000", specStrings)
	}
	if embedFiles < 20 {
		t.Fatalf("embedded files scanned = %d, want at least 20", embedFiles)
	}
	if literals < 100 {
		t.Fatalf("runtime literals scanned = %d, want at least 100", literals)
	}
	if len(guiFiles) < 12 {
		t.Fatalf("GUI payload files scanned = %d, want at least 12 (11 gui_*.go + cmd/gnothective/gui.go)", len(guiFiles))
	}
	// Floors are the counts measured when the widened gate landed
	// remediation): 1181 GUI payload literals and 379 served-response literals.
	// A drop means a file silently left the surface set, so it fails here
	// instead of shrinking the gate.
	if guiLiterals < 1181 {
		t.Fatalf("GUI payload literals scanned = %d, want at least 1181", guiLiterals)
	}
	if len(servedResponseFiles) < 4 {
		t.Fatalf("served-response files scanned = %d, want at least 4", len(servedResponseFiles))
	}
	if bodyLiterals < 379 {
		t.Fatalf("served-response literals scanned = %d, want at least 379", bodyLiterals)
	}
	// The dashboard artifacts are the surface: two files (the JSON
	// dashboard and the import guide) and the 33436 bytes measured when the
	// surface landed. A collapse below either floor means the new surface went
	// vacuous, so the gate fails instead of passing over nothing.
	if dashFiles < 2 {
		t.Fatalf("dashboard artifacts scanned = %d, want at least 2", dashFiles)
	}
	if dashBytes < 30000 {
		t.Fatalf("dashboard bytes scanned = %d, want at least 30000", dashBytes)
	}

	findings := append(append(append(append(append(specFindings, embedFindings...), litFindings...), guiFindings...), bodyFindings...), dashboardFindings...)
	if len(findings) == 0 {
		return
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].String() < findings[j].String() })
	var b strings.Builder
	for _, f := range findings {
		b.WriteString("\n  " + f.String())
	}
	t.Fatalf("shipped text carries internal references (issue #386):%s", b.String())
}

// TestShippedTextScannerIsSensitive proves the gate is not green by
// construction: every denied family must be reported when it appears, and
// near-miss identifiers such as the pitfall notes, CSS hex colours and
// third-party "grafana/" paths must not be.
func TestShippedTextScannerIsSensitive(t *testing.T) {
	// Per-family sensitivity: each family pattern must still match
	// its planted sample, both alone and through the composed deny rule. A
	// family edited into something that never matches fails here instead of
	// shrinking the gate silently.
	for _, family := range internalRefFamilies {
		t.Run(family.name, func(t *testing.T) {
			if !regexp.MustCompile(family.pattern).MatchString(family.sample) {
				t.Fatalf("family %q pattern %q no longer matches its sample %q", family.name, family.pattern, family.sample)
			}
			if got := scanShippedText("seeded", family.name, family.sample); len(got) == 0 {
				t.Fatalf("seeded %s not flagged: %q", family.name, family.sample)
			}
		})
	}
	seeded := map[string]string{
		"gui payload":     "quorum: collision deterministically guaranteed (T-306/S4)",
		"served response": "re-ingest window must be ≤ 24 h (docs/02:422 re-ingest okna)",
		"dashboard":       "panels sourced from the metrics endpoint (issue #219/ER-39)",
	}
	for family, text := range seeded {
		if got := scanShippedText("seeded", family, text); len(got) == 0 {
			t.Fatalf("seeded %s not flagged: %q", family, text)
		}
	}
	clean := []string{
		"a pitfall note PIT-2026-0927-004 is not a task id",
		"a pitfall note PIT-2026-1216-002 keeps the async guard honest",
		"background: #1f2937; border-color: #fff; color: #0b0c0e",
		"the board imports grafana/dashboards as code",
		"RFC 9110 §15.5.11 and WCAG 2.2 stay",
		"the endpoint returns 304 with an empty body",
	}
	for _, text := range clean {
		if got := scanShippedText("clean", "near-miss", text); len(got) != 0 {
			t.Fatalf("near-miss flagged: %q -> %v", text, got)
		}
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-2: gate widened to the GUI payload set (glob internal/api/gui_*.go minus tests + cmd/gnothective/gui.go) and the served-response files (admin/idempotency/muterules/readhandlers), anti-vacuity floors pinned at the measured 1181 GUI and 379 served-response literals, negative subtest seeded with the DEF-1 GUI banner and DEF-2 served-body references; boundary documented — slog and matcher classes stay out, docs/ADR refs served to a user stay in).
