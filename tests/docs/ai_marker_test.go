package docs_test

// AI provenance marker gate (work package). Every AI-touched file
// keeps exactly ONE short canonical marker, either as a single comment in code
// or as a single footer line in Markdown; per-edit annotations (issue numbers,
// model notes) live in git history, not in the marker. The canonical shape is
// documented in docs/testing.md.
//
// The count is AST/syntax based, never a naive line dedupe: a marker that is
// DATA (golden-test `_attribution` constants, the dashboard JSON description,
// the SVG/raw-string fixtures, the `enuibaseline` headerLines table) is not a
// provenance comment and is neither counted nor touched. The allow-list below
// documents every file that therefore still carries two marker-bearing lines.
//
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash

import (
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

const aiMarkerPhrase = "Generated/modified by AI"

// aiMarkerCanonical is the single allowed marker shape (docs/testing.md).
var aiMarkerCanonical = regexp.MustCompile(`^Generated/modified by AI [A-Za-z0-9][A-Za-z0-9 ._-]*, used model [A-Za-z0-9][A-Za-z0-9._/-]*$`)

// aiMarkerException documents a file allowed to carry more than one
// marker-bearing line: the prose/comment marker plus a DATA occurrence that
// must stay (a fixture echoes the marker deliberately).
type aiMarkerException struct {
	lines    int
	comments int
	reason   string
}

// aiMarkerAllowList is the complete, audited exception set. A stale entry fails
// the gate, and any other file with two marker lines fails it too.
var aiMarkerAllowList = map[string]aiMarkerException{
	"AGENTS.md": {lines: 2, comments: 1,
		reason: "the AI-marking rule quotes the marker shape inside a fenced block (data) next to the file footer"},
	"ci/enuibaseline/main.go": {lines: 2, comments: 1,
		reason: "headerLines table carries the marker as a string literal so -print reproduces the baseline fixture"},
	"cmd/gnothective/investigate_baseline_corpus_test.go": {lines: 2, comments: 1,
		reason: "er84Attribution constant is fixture payload written into the goldens"},
	"dashboards/APP-GNOTHECTIVE.json": {lines: 2, comments: 0,
		reason: "Grafana dashboard JSON carries the marker in a description string and in _attribution; JSON has no comments"},
	"docs/README.md": {lines: 2, comments: 1,
		reason: "the SVG style guide shows the marker inside a fenced example next to the page footer"},
	"internal/core/citation/citation_golden_set_test.go": {lines: 2, comments: 1,
		reason: "goldenMarkingSubstring constant is asserted against the citation golden set"},
	"internal/core/triage/process_pairs_golden_test.go": {lines: 2, comments: 1,
		reason: "ppMarkingSubstring constant is asserted against the process-pairs golden set"},
	"tests/docs/docs_consistency_test.go": {lines: 3, comments: 1,
		reason: "rule C SVG oracle keeps the marker inside a raw-string fixture (valid) and in its seeded replacement"},
	"tools/sbomgen/notices.go": {lines: 2, comments: 1,
		reason: "noticesFooter raw string renders the marker into THIRD_PARTY_NOTICES.md"},
	"web/embed_test.go": {lines: 2, comments: 1,
		reason: "aiMarkerPrefix constant is the embed test's own marking oracle"},
}

// aiMarkerFrozen files are escrow-excluded and frozen by the 2026-12 campaign
// MUST-NOT-DO list, so their legacy marker set is out of scope for.
var aiMarkerFrozen = map[string]string{
	".gitlab-ci.yml": "escrow-excluded CI definition; the campaign MUST-NOT-DO list freezes it",
}

// markerHit is one marker occurrence found in a comment or prose position.
type markerHit struct {
	line int
	text string
}

type markerScan struct {
	total   int         // marker-bearing lines (any position, data included)
	comment []markerHit // occurrences that are provenance comments/prose
}

// markerLang describes where comments live in a non-Go file.
type markerLang struct {
	lineTokens []string
	blocks     [][2]string
	dataOnly   bool
}

func markerLangFor(rel string) markerLang {
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".json":
		return markerLang{dataOnly: true}
	case ".sql", ".lua":
		return markerLang{lineTokens: []string{"--"}}
	case ".html", ".svg":
		return markerLang{blocks: [][2]string{{"<!--", "-->"}}}
	case ".js", ".css", ".ts":
		return markerLang{lineTokens: []string{"//"}, blocks: [][2]string{{"/*", "*/"}}}
	case ".tpl":
		return markerLang{blocks: [][2]string{{"{{/*", "*/}}"}, {"/*", "*/"}}}
	case ".txt":
		return markerLang{lineTokens: []string{"#", "//"}, blocks: [][2]string{{"<!--", "-->"}}}
	case ".yaml", ".yml", ".toml", ".properties", ".sh", ".mk", ".conf":
		return markerLang{lineTokens: []string{"#"}, blocks: [][2]string{{"{{/*", "*/}}"}, {"/*", "*/"}}}
	case ".mod":
		return markerLang{lineTokens: []string{"//"}}
	}
	switch filepath.Base(rel) {
	case "Makefile", "Dockerfile", ".gitignore", ".dockerignore", ".env.example", ".gitleaks.toml", ".golangci.yml":
		return markerLang{lineTokens: []string{"#"}}
	}
	return markerLang{lineTokens: []string{"#", "//", "--"}, blocks: [][2]string{{"<!--", "-->"}, {"/*", "*/"}}}
}

// scanAIMarkers classifies one file. Markdown is fence- and code-span aware;
// every other non-Go format is scanned for line and block comment regions.
func scanAIMarkers(t *testing.T, root, rel string) markerScan {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	src := string(data)
	var scan markerScan
	for _, line := range strings.Split(src, "\n") {
		if strings.Contains(line, aiMarkerPhrase) {
			scan.total++
		}
	}
	if scan.total == 0 || markerLangFor(rel).dataOnly {
		return scan
	}
	switch {
	case strings.HasSuffix(rel, ".go"):
		scan.comment = goMarkerHits(t, root, rel, src)
	case strings.EqualFold(filepath.Ext(rel), ".md"):
		scan.comment = markdownMarkerHits(src)
	default:
		scan.comment = blockMarkerHits(src, markerLangFor(rel))
	}
	return scan
}

func goMarkerHits(t *testing.T, root, rel, src string) []markerHit {
	t.Helper()
	var hits []markerHit
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join(root, rel), src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			start := fset.Position(c.Pos()).Line
			for i, line := range strings.Split(c.Text, "\n") {
				if !strings.Contains(line, aiMarkerPhrase) {
					continue
				}
				hits = append(hits, markerHit{line: start + i, text: stripMarkerDecoration(line)})
			}
		}
	}
	return hits
}

func markdownMarkerHits(src string) []markerHit {
	var hits []markerHit
	inFence, fenceTok := false, ""
	for i, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			tok := trimmed[:3]
			switch {
			case !inFence:
				inFence, fenceTok = true, tok
			case tok == fenceTok:
				inFence = false
			}
			continue
		}
		idx := strings.Index(line, aiMarkerPhrase)
		if idx < 0 {
			continue
		}
		if inFence || strings.Count(line[:idx], "`")%2 == 1 {
			continue
		}
		hits = append(hits, markerHit{line: i + 1, text: stripMarkerDecoration(trimmed)})
	}
	return hits
}

// blockMarkerHits walks line and block comment regions, returning them in order.
func blockMarkerHits(src string, lang markerLang) []markerHit {
	var hits []markerHit
	inBlock := false
	blockEnd := ""
	for i, line := range strings.Split(src, "\n") {
		if !strings.Contains(line, aiMarkerPhrase) {
			inBlock, blockEnd = advanceMarkerBlock(line, lang, inBlock, blockEnd)
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		isComment := inBlock || hasMarkerLineToken(trimmed, lang)
		if !isComment {
			for _, pair := range lang.blocks {
				if strings.HasPrefix(trimmed, pair[0]) {
					isComment = true
					break
				}
			}
		}
		if isComment {
			hits = append(hits, markerHit{line: i + 1, text: stripMarkerDecoration(strings.TrimSpace(line))})
		}
		inBlock, blockEnd = advanceMarkerBlock(line, lang, inBlock, blockEnd)
	}
	return hits
}

// advanceMarkerBlock updates the block-comment state across one line. Block
// openers are only honoured at the start of a line so minified payloads cannot
// open a phantom comment.
func advanceMarkerBlock(line string, lang markerLang, inBlock bool, blockEnd string) (bool, string) {
	rest := strings.TrimLeft(line, " \t")
	for {
		if inBlock {
			idx := strings.Index(rest, blockEnd)
			if idx < 0 {
				return true, blockEnd
			}
			rest = strings.TrimLeft(rest[idx+len(blockEnd):], " \t")
			inBlock = false
			continue
		}
		opened := false
		for _, pair := range lang.blocks {
			if !strings.HasPrefix(rest, pair[0]) {
				continue
			}
			inBlock, blockEnd = true, pair[1]
			rest = strings.TrimLeft(rest[len(pair[0]):], " \t")
			opened = true
			break
		}
		if !opened {
			return false, ""
		}
	}
}

func hasMarkerLineToken(trimmed string, lang markerLang) bool {
	for _, tok := range lang.lineTokens {
		if strings.HasPrefix(trimmed, tok) {
			return true
		}
	}
	return false
}

func stripMarkerDecoration(line string) string {
	s := strings.TrimSpace(line)
	for _, tok := range []string{"//", "{{/*", "<!--", "/*", "#", "--"} {
		s = strings.TrimSpace(strings.TrimPrefix(s, tok))
	}
	for _, tok := range []string{"*/}}", "-->", "*/"} {
		s = strings.TrimSpace(strings.TrimSuffix(s, tok))
	}
	return strings.TrimSpace(s)
}

// markerFindings returns one finding per violated rule; empty means green.
func markerFindings(t *testing.T, root string, files []string, auditAllowList bool) []string {
	t.Helper()
	var findings []string
	seen := make(map[string]bool, len(files))
	for _, rel := range files {
		if strings.HasPrefix(rel, "ana/") || strings.HasPrefix(rel, ".kilo/") {
			continue
		}
		seen[rel] = true
		if _, frozen := aiMarkerFrozen[rel]; frozen {
			continue
		}
		scan := scanAIMarkers(t, root, rel)
		findings = append(findings, markerFileFindings(rel, scan)...)
	}
	if auditAllowList {
		for rel := range aiMarkerAllowList {
			if !seen[rel] && !markerExportExcludedAbsent(root, rel) {
				findings = append(findings, rel+": allow-listed file is no longer tracked")
			}
		}
		for rel := range aiMarkerFrozen {
			if !seen[rel] && !markerExportExcludedAbsent(root, rel) {
				findings = append(findings, rel+": frozen exemption names a file that is no longer tracked")
			}
		}
	}
	sort.Strings(findings)
	return findings
}

// markerExportExcludedAbsent reports whether the export legitimately omits rel:
// the path is covered by the export-exclusion maps and nothing exists at that
// path in the scanned tree. Such an entry is not a stale allow-list row, so an
// export root stays green. Presence on disk keeps the original
// finding even without an inventory entry — an untracked file still means a
// forgotten git add, and a file outside the exception maps still means a stale
// row.
func markerExportExcludedAbsent(root, rel string) bool {
	if !pathInExceptionMaps(rel) {
		return false
	}
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return os.IsNotExist(err)
}

func markerFileFindings(rel string, scan markerScan) []string {
	if scan.total == 0 && len(scan.comment) == 0 {
		return nil
	}
	exc, listed := aiMarkerAllowList[rel]
	var findings []string
	if listed && scan.total != exc.lines {
		findings = append(findings, rel+": allow-list expects "+itoa(exc.lines)+" marker lines, found "+itoa(scan.total))
	}
	if listed && len(scan.comment) != exc.comments {
		findings = append(findings, rel+": allow-list expects "+itoa(exc.comments)+" comment markers, found "+itoa(len(scan.comment)))
	}
	if !listed && len(scan.comment) > 1 {
		findings = append(findings, rel+": more than one AI marker comment")
	}
	for _, hit := range scan.comment {
		if !aiMarkerCanonical.MatchString(hit.text) {
			findings = append(findings, rel+":"+itoa(hit.line)+": marker deviates from the canonical form: "+hit.text)
		}
	}
	return append(findings, duplicateMarkerFindings(rel, scan)...)
}

// duplicateMarkerFindings rejects the same marker line repeated in one file —
// the defect pattern the per-edit appends produced before.
func duplicateMarkerFindings(rel string, scan markerScan) []string {
	var findings []string
	seen := make(map[string]int, scan.total)
	for _, hit := range scan.comment {
		seen[hit.text]++
	}
	for text, n := range seen {
		if n > 1 {
			findings = append(findings, rel+": identical marker line repeated "+itoa(n)+" times: "+text)
		}
	}
	sort.Strings(findings)
	return findings
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestAIMarkerGate(t *testing.T) {
	root := repoRoot(t)
	findings := markerFindings(t, root, trackedFiles(t, root), true)
	for _, f := range findings {
		t.Error(f)
	}
	if len(findings) > 0 {
		t.Fatalf("AI marker gate: %d finding(s); keep one canonical marker per file "+
			"(see docs/testing.md) and extend aiMarkerAllowList only for DATA markers", len(findings))
	}
}

// aiMarkerExportCanon is the canonical marker used by the export-root fixtures.
const aiMarkerExportCanon = "Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash"

// markerExportRoot seeds a synthetic escrow export tree: every allow-listed
// file that ships is copied verbatim and stays in the scan inventory, while the
// export-excluded entries (AGENTS.md, .gitlab-ci.yml) exist nowhere in it.
func markerExportRoot(t *testing.T) (string, []string) {
	t.Helper()
	src := repoRoot(t)
	root := t.TempDir()
	writeFile(t, root, "go/file.go", "package file\n\n// "+aiMarkerExportCanon+"\n")
	files := []string{"go/file.go"}
	for rel := range aiMarkerAllowList {
		if pathInExceptionMaps(rel) {
			continue
		}
		writeFile(t, root, rel, mustReadFile(t, filepath.Join(src, filepath.FromSlash(rel))))
		files = append(files, rel)
	}
	sort.Strings(files)
	return root, files
}

// TestAIMarkerGateExportRoot pins the export behaviour of the allow-list audit:
// a file the export legitimately omits is not a stale allow-list row, but a
// file that is present on disk without an inventory entry stays a failure.
func TestAIMarkerGateExportRoot(t *testing.T) {
	t.Run("export excludes absent allow-listed and frozen files", func(t *testing.T) {
		root, files := markerExportRoot(t)
		if findings := markerFindings(t, root, files, true); len(findings) > 0 {
			t.Fatalf("want no findings in an export root without AGENTS.md/.gitlab-ci.yml, got %v", findings)
		}
	})
	t.Run("present but untracked allow-listed file still fails", func(t *testing.T) {
		root, files := markerExportRoot(t)
		writeFile(t, root, "AGENTS.md", "# AGENTS.md\n")
		findings := markerFindings(t, root, files, true)
		if len(findings) != 1 || !strings.Contains(findings[0], "AGENTS.md: allow-listed file is no longer tracked") {
			t.Fatalf("want exactly the AGENTS.md tracking finding, got %v", findings)
		}
	})
	t.Run("present but untracked frozen file still fails", func(t *testing.T) {
		root, files := markerExportRoot(t)
		writeFile(t, root, ".gitlab-ci.yml", "stages: []\n")
		findings := markerFindings(t, root, files, true)
		if len(findings) != 1 || !strings.Contains(findings[0], ".gitlab-ci.yml: frozen exemption names a file that is no longer tracked") {
			t.Fatalf("want exactly the .gitlab-ci.yml tracking finding, got %v", findings)
		}
	})
	t.Run("deleted shipped file outside the exception maps still fails", func(t *testing.T) {
		root, files := markerExportRoot(t)
		if err := os.Remove(filepath.Join(root, "web", "embed_test.go")); err != nil {
			t.Fatalf("remove web/embed_test.go: %v", err)
		}
		kept := files[:0]
		for _, rel := range files {
			if rel != "web/embed_test.go" {
				kept = append(kept, rel)
			}
		}
		findings := markerFindings(t, root, kept, true)
		if len(findings) != 1 || !strings.Contains(findings[0], "web/embed_test.go: allow-listed file is no longer tracked") {
			t.Fatalf("want exactly the web/embed_test.go tracking finding, got %v", findings)
		}
	})
}

func TestAIMarkerGateSensitivity(t *testing.T) {
	const canon = "Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash"
	cases := []struct {
		name   string
		files  map[string]string
		failOn string
	}{
		{
			name: "duplicate markers in one file",
			files: map[string]string{
				"go/file.go": "package file\n\n// " + canon + "\n// " + canon + "\n",
			},
			failOn: "more than one AI marker comment",
		},
		{
			name: "annotated marker deviates from the canonical form",
			files: map[string]string{
				"go/file.go": "package file\n\n// " + canon + " (issue #1: per-edit note)\n",
			},
			failOn: "marker deviates from the canonical form",
		},
		{
			name: "markdown footer plus per-edit footer",
			files: map[string]string{
				"docs/page.md": "# Page\n\n" + canon + "\n\n" + canon + "\n",
			},
			failOn: "more than one AI marker comment",
		},
		{
			name: "marker as Go string data is not a provenance marker",
			files: map[string]string{
				"go/file.go": "package file\n\n// " + canon + "\n\nconst attribution = \"" + canon + "\"\n",
			},
			failOn: "",
		},
		{
			name: "marker inside a fenced example is data",
			files: map[string]string{
				"docs/page.md": "# Page\n\n```xml\n<!-- " + canon + " -->\n```\n\n" + canon + "\n",
			},
			failOn: "",
		},
		{
			name: "two comments in a yaml header",
			files: map[string]string{
				"conf.yaml": "# " + canon + "\n# " + canon + "\nkey: value\n",
			},
			failOn: "more than one AI marker comment",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var files []string
			for rel, body := range tc.files {
				writeFile(t, root, rel, body)
				files = append(files, rel)
			}
			findings := markerFindings(t, root, files, false)
			if tc.failOn == "" {
				if len(findings) > 0 {
					t.Fatalf("want no findings, got %v", findings)
				}
				return
			}
			joined := strings.Join(findings, "\n")
			if !strings.Contains(joined, tc.failOn) {
				t.Fatalf("want finding %q, got %q", tc.failOn, joined)
			}
		})
	}
}
