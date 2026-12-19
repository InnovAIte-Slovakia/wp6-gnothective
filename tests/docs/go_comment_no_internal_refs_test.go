package docs_test

// Go comment reference gate: the delivered source tree must not carry internal
// ticket, design-document or review identifiers inside Go comments. The
// shipped-text gate covers what a client can read; this gate covers the other
// half of the same surface — the comments an escrow recipient reads when they
// open the source. A recipient cannot resolve an internal identifier, so a
// comment that points at one is a dead reference even though it never reaches
// an HTTP response.
//
// The deny rule is the shared family table of the shipped-text gate (task ids,
// internal design documents, the analytics tree, decision records, work
// packages, review findings, pitfall and pattern notes, and ticket
// references). The pitfall near-miss that the shipped-text gate excuses does
// NOT apply here: a comment is exactly where engineering memory lives, so the
// sweep removed those notes from the comments and the gate keeps them out.
//
// Scope: every tracked Go file, minus the profile EXCLUDE set the sanitization
// plan carves out (the escrow gate's own oracle file, one golden-tool test and
// the internal golden corpus subtree). The comments are read through
// go/parser, so string literals, numbers and code are out of scope by
// construction — a literal that carries an identifier is a shipped-text
// concern, not a comment concern.
//
// Anti-vacuity: the scan asserts a floor on file count and bytes inspected and
// the sensitivity test proves that every family still matches inside a comment
// and that the two documented near-misses stay clean; a scan that silently
// stops seeing comments therefore fails instead of passing empty.
//
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// goCommentExcludePaths lists the profile EXCLUDE files for this campaign: the
// sanitization oracle composes its own needles as prose, and the golden tool
// test documents the internal corpus layout on purpose.
var goCommentExcludePaths = []string{
	"tests/docs/escrow_no_internal_references_test.go",
	"tools/goldengen/main_test.go",
}

// goCommentExcludePrefix is the internal golden corpus subtree; it never ships
// and its fixtures are generated from internal data.
const goCommentExcludePrefix = "testdata/golden-internal/"

const (
	// minGoCommentFiles is the anti-vacuity floor on inspected files. The tree
	// carries 882 tracked Go files at the time of writing; the floor leaves
	// room for the exclusion set to grow without letting the scan collapse.
	minGoCommentFiles = 800
	// minGoCommentBytes is the anti-vacuity floor on inspected source bytes.
	minGoCommentBytes = 8_000_000
	// maxGoCommentFindings caps the failure report so the job log stays usable.
	maxGoCommentFindings = 25
)

// commentRefFinding is one denied identifier inside a Go comment.
type commentRefFinding struct {
	File  string
	Line  int
	Match string
}

func (f commentRefFinding) String() string {
	return fmt.Sprintf("%s:%d: %s", f.File, f.Line, f.Match)
}

// excludedGoCommentPath reports whether rel is outside the comment surface.
func excludedGoCommentPath(rel string) bool {
	for _, p := range goCommentExcludePaths {
		if rel == p {
			return true
		}
	}
	return strings.HasPrefix(rel, goCommentExcludePrefix)
}

// exportedGoCommentFiles returns the tracked Go files that the scan inspects.
func exportedGoCommentFiles(t *testing.T, root string) []string {
	t.Helper()
	all := trackedFiles(t, root)
	files := make([]string, 0, len(all))
	for _, rel := range all {
		if strings.HasSuffix(rel, ".go") {
			files = append(files, rel)
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		t.Fatalf("no tracked Go files under %s", root)
	}
	return files
}

// scanGoCommentRefs scans the comments of the given files and returns the
// findings plus the inspected file and byte counts. files are repo-relative.
func scanGoCommentRefs(t *testing.T, root string, files []string) ([]commentRefFinding, int, int) {
	t.Helper()
	var findings []commentRefFinding
	filesScanned := 0
	bytesScanned := 0
	for _, rel := range files {
		if !strings.HasSuffix(rel, ".go") || excludedGoCommentPath(rel) {
			continue
		}
		path := filepath.Join(root, rel)
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, src, parser.ParseComments)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", rel, parseErr)
		}
		filesScanned++
		bytesScanned += len(src)
		for _, group := range file.Comments {
			for _, c := range group.List {
				for _, loc := range internalRefRe.FindAllStringIndex(c.Text, -1) {
					line := fset.PositionFor(c.Slash, false).Line
					findings = append(findings, commentRefFinding{
						File:  rel,
						Line:  line,
						Match: c.Text[loc[0]:loc[1]],
					})
				}
			}
		}
	}
	return findings, filesScanned, bytesScanned
}

// TestGoCommentsCarryNoInternalRefs is the gate.
func TestGoCommentsCarryNoInternalRefs(t *testing.T) {
	root := repoRoot(t)
	files := exportedGoCommentFiles(t, root)
	findings, filesScanned, bytesScanned := scanGoCommentRefs(t, root, files)
	if filesScanned < minGoCommentFiles {
		t.Fatalf("comment scan inspected only %d files (floor %d) — the scan lost its surface",
			filesScanned, minGoCommentFiles)
	}
	if bytesScanned < minGoCommentBytes {
		t.Fatalf("comment scan inspected only %d bytes (floor %d) — the scan lost its surface",
			bytesScanned, minGoCommentBytes)
	}
	if len(findings) == 0 {
		return
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		return findings[i].Line < findings[j].Line
	})
	lines := make([]string, 0, maxGoCommentFindings)
	for i, f := range findings {
		if i >= maxGoCommentFindings {
			lines = append(lines, fmt.Sprintf("... and %d more", len(findings)-maxGoCommentFindings))
			break
		}
		lines = append(lines, f.String())
	}
	t.Fatalf("Go comments carry %d internal reference(s) across %d inspected files:\n%s\n"+
		"hint: rewrite the comment token to neutral prose or delete the reference",
		len(findings), filesScanned, strings.Join(lines, "\n"))
}

// TestGoCommentRefScannerIsSensitive proves every family still matches inside a
// comment and that the documented near-misses stay clean, so a pattern that
// silently stops matching cannot shrink this gate unnoticed.
func TestGoCommentRefScannerIsSensitive(t *testing.T) {
	for _, family := range internalRefFamilies {
		t.Run("family/"+strings.ReplaceAll(family.name, " ", "_"), func(t *testing.T) {
			root := t.TempDir()
			rel := "sample.go"
			src := "package sample\n\n// " + family.sample + "\nfunc F() {}\n"
			if err := os.WriteFile(filepath.Join(root, rel), []byte(src), 0o644); err != nil {
				t.Fatalf("write sample: %v", err)
			}
			findings, scanned, _ := scanGoCommentRefs(t, root, []string{rel})
			if scanned != 1 {
				t.Fatalf("scanned = %d, want 1", scanned)
			}
			if len(findings) != 1 {
				t.Fatalf("family %q: findings = %d, want 1 (sample %q)", family.name, len(findings), family.sample)
			}
			if findings[0].Line != 3 {
				t.Fatalf("family %q: reported line %d, want 3", family.name, findings[0].Line)
			}
		})
	}

	nearMisses := []struct {
		name string
		code string
	}{
		{"bare hash", "package sample\n\n// see #12 for the anchor\nfunc F() {}\n"},
		{"third-party path", "package sample\n\n// vendored grafana/09 dashboard schema\nfunc F() {}\n"},
		{"literal only", "package sample\n\nvar note = \"see T-604\"\n\nfunc F() {}\n"},
		{"code only", "package sample\n\nfunc F() { _ = 1 }\n"},
	}
	for _, nm := range nearMisses {
		t.Run("nearmiss/"+strings.ReplaceAll(nm.name, " ", "_"), func(t *testing.T) {
			root := t.TempDir()
			rel := "sample.go"
			if err := os.WriteFile(filepath.Join(root, rel), []byte(nm.code), 0o644); err != nil {
				t.Fatalf("write sample: %v", err)
			}
			findings, scanned, _ := scanGoCommentRefs(t, root, []string{rel})
			if scanned != 1 {
				t.Fatalf("scanned = %d, want 1", scanned)
			}
			if len(findings) != 0 {
				t.Fatalf("%s: findings = %v, want none", nm.name, findings)
			}
		})
	}
}

// TestGoCommentGateExclusionsAreLive keeps the exclusion set honest: every
// excluded path must exist in the tree (a stale entry would silently widen the
// gate), and bypassing the exclusion must produce findings (a wrong exclusion
// would silently hollow the scan out).
func TestGoCommentGateExclusionsAreLive(t *testing.T) {
	root := repoRoot(t)
	tracked := make(map[string]bool)
	for _, rel := range trackedFiles(t, root) {
		tracked[rel] = true
	}
	live := make([]string, 0, len(goCommentExcludePaths))
	for _, rel := range goCommentExcludePaths {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			if os.IsNotExist(err) && !tracked[rel] {
				// Export copy: a profile-excluded source-only file is absent and
				// untracked, so its exclusion is vacuous rather than stale.
				continue
			}
			t.Fatalf("excluded path %s does not exist: %v — remove the stale exclusion", rel, err)
		}
		live = append(live, rel)
	}
	if len(live) == 0 {
		return
	}
	// The oracle file composes its needles as prose in comments; scanning it
	// without the exclusion must yield hits, which proves the skip is load
	// bearing rather than decorative.
	findings, scanned, _ := scanGoCommentRefsRaw(t, root, live)
	if scanned != len(live) {
		t.Fatalf("raw scan inspected %d files, want %d", scanned, len(live))
	}
	if len(findings) == 0 {
		t.Fatalf("excluded files carry no findings; the exclusion is no longer load bearing")
	}
}

// scanGoCommentRefsRaw is scanGoCommentRefs without the exclusion filter, used
// only to prove that the exclusions matter.
func scanGoCommentRefsRaw(t *testing.T, root string, files []string) ([]commentRefFinding, int, int) {
	t.Helper()
	var findings []commentRefFinding
	filesScanned := 0
	bytesScanned := 0
	for _, rel := range files {
		path := filepath.Join(root, rel)
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, src, parser.ParseComments)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", rel, parseErr)
		}
		filesScanned++
		bytesScanned += len(src)
		for _, group := range file.Comments {
			for _, c := range group.List {
				for _, loc := range internalRefRe.FindAllStringIndex(c.Text, -1) {
					findings = append(findings, commentRefFinding{
						File:  rel,
						Line:  fset.PositionFor(c.Slash, false).Line,
						Match: c.Text[loc[0]:loc[1]],
					})
				}
			}
		}
	}
	return findings, filesScanned, bytesScanned
}
