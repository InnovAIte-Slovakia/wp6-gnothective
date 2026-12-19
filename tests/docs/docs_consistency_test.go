package docs_test

// Documentation consistency gates for gnothective (work package
// rules A-L inspired by the SyDaFa test_docs_consistency.py oracle).
//
// Activation model (issue body, note on activation): rules that assert on
// artifacts of the work package..12 documentation wave are implemented and
// negative-tested now, but their assertions are gated by
// strictEscrowDocsLock. work package flips the constant to true. The helpers
// themselves are proven functional by the rule J sensitivity suite.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// strictEscrowDocsLock gates the rules that depend on work package..12 artifacts
// (12 EN pages, 5 SVGs). work package: those rules are implemented and
// negative-tested but assert-skipped; work package flips this to true (issue
// #355): all twelve consistency rules are active from here on.
const strictEscrowDocsLock = true

// knownBrokenLinks pins pre-existing broken relative links. No pin is needed
// for the historical artifacts: the legacy design set, the quality records, the
// UI artifacts and the runbook moved under ana/ (ana/legacy-docs)
// and are skipped through the permanent nonExportedDevPaths map. Ratchet
// semantics stay: an entry that stops matching fails the test, so stale pins
// cannot accumulate.
var knownBrokenLinks = map[string]string{}

// knownBrokenPaths pins pre-existing broken backticked paths. Empty since the
// v2.3 exception-map calibration and the work package move of the legacy documents
// under ana/: every scanned Markdown file is clean, including CHANGELOG.md,
// which the rewrite placed back on the scan surface. Same ratchet semantics as
// knownBrokenLinks.
var knownBrokenPaths = map[string]string{}

// TestRuleA_MarkdownLinksResolve asserts that every relative Markdown link
// outside a fenced code block resolves on disk (rule A).
func TestRuleA_MarkdownLinksResolve(t *testing.T) {
	root := repoRoot(t)
	scan := consistencyScanFiles(trackedFiles(t, root))
	findings, err := linkFindings(root, scan)
	if err != nil {
		t.Fatalf("rule A: %v", err)
	}
	unexpected, stale := splitKnownBroken(findings, knownBrokenLinks)
	for _, key := range stale {
		t.Errorf("rule A: stale knownBrokenLinks entry %q — remove it", strings.ReplaceAll(key, "\x00", " -> "))
	}
	for _, f := range unexpected {
		t.Errorf("rule A: broken relative link: %s", f)
	}
	t.Logf("rule A: %d Markdown files scanned, %d pinned legacy references, %d unexpected", len(scan), len(findings)-len(unexpected), len(unexpected))
}

// TestRuleB_BacktickedRepoPathsExist asserts that every backticked repository
// path outside a fenced code block exists and stays inside the repository
// (rule B).
func TestRuleB_BacktickedRepoPathsExist(t *testing.T) {
	root := repoRoot(t)
	scan := consistencyScanFiles(trackedFiles(t, root))
	findings, err := pathFindings(root, scan)
	if err != nil {
		t.Fatalf("rule B: %v", err)
	}
	unexpected, stale := splitKnownBroken(findings, knownBrokenPaths)
	for _, key := range stale {
		t.Errorf("rule B: stale knownBrokenPaths entry %q — remove it", strings.ReplaceAll(key, "\x00", " -> "))
	}
	for _, f := range unexpected {
		t.Errorf("rule B: %s", f)
	}
	t.Logf("rule B: %d Markdown files scanned, %d pinned legacy references, %d unexpected", len(scan), len(findings)-len(unexpected), len(unexpected))
}

// TestRuleC_SVGValidation validates every SVG under docs/ against the house
// style (rule C). Zero SVG files is a vacuous pass until the diagram wave.
func TestRuleC_SVGValidation(t *testing.T) {
	root := repoRoot(t)
	var svgs []string
	for _, f := range trackedFiles(t, root) {
		if strings.HasPrefix(f, "docs/") && strings.HasSuffix(f, ".svg") {
			svgs = append(svgs, f)
		}
	}
	for _, f := range svgs {
		if err := validateSVGFile(filepath.Join(root, filepath.FromSlash(f))); err != nil {
			t.Errorf("rule C: %v", err)
		}
	}
	t.Logf("rule C: validated %d SVG files (zero means vacuous pass until ESCROW-12)", len(svgs))
}

// TestRuleD_PinnedSVGs asserts exactly five pinned diagrams in docs/media/ and
// zero orphan SVGs under docs/ (rule D, locked until work package).
func TestRuleD_PinnedSVGs(t *testing.T) {
	root := repoRoot(t)
	readme := mustReadFile(t, filepath.Join(root, "docs", "README.md"))
	findings := svgInventoryFindings(trackedFiles(t, root), pinnedSVGNames(readme))
	if !strictEscrowDocsLock {
		t.Skipf("ESCROW-12 flips strictEscrowDocsLock; current SVG inventory findings: %v", findings)
	}
	for _, f := range findings {
		t.Errorf("rule D: %s", f)
	}
}

// TestRuleE_EnvVarsDocumented asserts that every literal runtime env var found
// by AST extraction is present in .env.example (rule E, half 1) with a sanity
// floor that guards a degenerate parser, and - once the page exists - in
// docs/configuration.md (rule E, half 2). Coverage is full: the extraction set
// must be a subset of the template keys, with no inventory-gap pin (D1 runtime
// set complete, amendment v2.2). Only platform-injected POD_* names are
// excluded, and they are excluded by construction in platformProvidedEnv.
func TestRuleE_EnvVarsDocumented(t *testing.T) {
	root := repoRoot(t)
	keys := dotenvKeys(mustReadFile(t, filepath.Join(root, ".env.example")))
	extracted, err := extractEnvReads(root)
	if err != nil {
		t.Fatalf("rule E: %v", err)
	}
	documented := make(map[string]string, len(extracted))
	for name, ref := range extracted {
		if _, platform := platformProvidedEnv[name]; platform {
			continue
		}
		documented[name] = ref
	}
	const floor = 90
	const ceiling = 100
	if len(documented) < floor {
		t.Fatalf("rule E: extraction floor violated: %d < %d (degenerate AST parser?)", len(documented), floor)
	}
	if len(documented) > ceiling {
		t.Fatalf("rule E: extraction runaway: %d > %d names", len(documented), ceiling)
	}
	for _, name := range missingEnvVars(documented, keys, nil) {
		t.Errorf("rule E: env var %s (%s) is read by the runtime but absent from .env.example", name, documented[name])
	}
	t.Logf("rule E: extracted=%d documented=%d example-keys=%d platform-excluded=%d",
		len(extracted), len(documented), len(keys), len(extracted)-len(documented))

	t.Run("configuration page", func(t *testing.T) {
		if !strictEscrowDocsLock {
			t.Skip("ESCROW-12 flips strictEscrowDocsLock; docs/configuration.md lands in ESCROW-09")
		}
		content, err := os.ReadFile(filepath.Join(root, "docs", "configuration.md"))
		if errors.Is(err, fs.ErrNotExist) {
			t.Skip("docs/configuration.md not present yet")
		}
		if err != nil {
			t.Fatalf("rule E (configuration): %v", err)
		}
		for _, name := range missingFromDoc(sortedKeys(documented), string(content)) {
			t.Errorf("rule E (configuration): env var %s is not documented in docs/configuration.md", name)
		}
	})
}

// TestRuleF_OpenAPIPathsDocumented asserts that every /api/v1 path served by
// handleOpenapi is documented in docs/reference.md (rule F, locked until
// work package). The live count is logged before the skip gate.
func TestRuleF_OpenAPIPathsDocumented(t *testing.T) {
	root := repoRoot(t)
	paths, err := openapiV1Paths(root)
	if err != nil {
		t.Fatalf("rule F: %v", err)
	}
	t.Logf("rule F: %d live /api/v1 paths in the handleOpenapi file (issue claim: 41)", len(paths))
	if !strictEscrowDocsLock {
		t.Skip("ESCROW-12 flips strictEscrowDocsLock; docs/reference.md lands in ESCROW-10")
	}
	content, err := os.ReadFile(filepath.Join(root, "docs", "reference.md"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("docs/reference.md not present yet")
	}
	if err != nil {
		t.Fatalf("rule F: %v", err)
	}
	for _, p := range missingFromDoc(paths, string(content)) {
		t.Errorf("rule F: HTTP path %s is missing from docs/reference.md", p)
	}
}

// TestRuleG_CLISurfaceDocumented asserts that the subcommands and flags
// extracted from cmd/gnothective are documented in docs/usage.md (rule G,
// locked until work package). The live counts are logged before the skip gate.
func TestRuleG_CLISurfaceDocumented(t *testing.T) {
	root := repoRoot(t)
	surface, err := extractCLISurface(root)
	if err != nil {
		t.Fatalf("rule G: %v", err)
	}
	t.Logf("rule G: subcommands=%d %v (issue claim: 6), flags=%d %v (issue claim: 16)",
		len(surface.Subcommands), surface.Subcommands, len(surface.Flags), surface.Flags)
	if !strictEscrowDocsLock {
		t.Skip("ESCROW-12 flips strictEscrowDocsLock; docs/usage.md lands in ESCROW-09")
	}
	content, err := os.ReadFile(filepath.Join(root, "docs", "usage.md"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("docs/usage.md not present yet")
	}
	if err != nil {
		t.Fatalf("rule G: %v", err)
	}
	doc := string(content)
	for _, sub := range missingFromDoc(surface.Subcommands, doc) {
		t.Errorf("rule G: subcommand %q is missing from docs/usage.md", sub)
	}
	flags := make([]string, 0, len(surface.Flags))
	for _, flag := range surface.Flags {
		flags = append(flags, "--"+flag)
	}
	for _, flag := range missingFromDoc(flags, doc) {
		t.Errorf("rule G: flag %s is missing from docs/usage.md", flag)
	}
}

// TestRuleH_LiveDocsLinkedFromReadme asserts that every live docs/*.md page and
// every root-level Markdown artifact is linked from README.md (rule H, locked
// until the EN documentation wave replaces the legacy index).
func TestRuleH_LiveDocsLinkedFromReadme(t *testing.T) {
	root := repoRoot(t)
	if !strictEscrowDocsLock {
		t.Skip("ESCROW-12 flips strictEscrowDocsLock; the live-docs index is rewritten with the EN documentation wave")
	}
	missing, err := readmeMissingLinks(root, trackedFiles(t, root))
	if err != nil {
		t.Fatalf("rule H: %v", err)
	}
	for _, m := range missing {
		t.Errorf("rule H: %s is not linked from README.md", m)
	}
}

// TestRuleI_VersionParity asserts that the chart version matches README.md,
// CHANGELOG.md and RELEASE_NOTES.md (rule I, locked until the release page and
// RELEASE_NOTES.md exist).
func TestRuleI_VersionParity(t *testing.T) {
	root := repoRoot(t)
	if !strictEscrowDocsLock {
		t.Skip("ESCROW-12 flips strictEscrowDocsLock; RELEASE_NOTES.md and the release page land with the documentation wave")
	}
	if _, err := os.Stat(filepath.Join(root, "RELEASE_NOTES.md")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("RELEASE_NOTES.md not present yet")
	}
	versions, err := versionsFrom(root)
	if err != nil {
		t.Fatalf("rule I: %v", err)
	}
	if len(versions) < 2 {
		t.Skipf("rule I: not enough version artifacts present: %v", versions)
	}
	for _, mismatch := range versionMismatches(versions) {
		t.Errorf("rule I: version mismatch: %s", mismatch)
	}
	t.Logf("rule I: versions %v", versions)
}

// TestRuleL_PackagesDocumented asserts that every non-test package under
// internal/ and cmd/ is registered in docs/reference.md (rule L, locked until
// work package).
func TestRuleL_PackagesDocumented(t *testing.T) {
	root := repoRoot(t)
	packages, err := nonTestPackages(root, "internal", "cmd")
	if err != nil {
		t.Fatalf("rule L: %v", err)
	}
	t.Logf("rule L: %d non-test packages under internal/ and cmd/", len(packages))
	if !strictEscrowDocsLock {
		t.Skip("ESCROW-12 flips strictEscrowDocsLock; docs/reference.md lands in ESCROW-10")
	}
	content, err := os.ReadFile(filepath.Join(root, "docs", "reference.md"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("docs/reference.md not present yet")
	}
	if err != nil {
		t.Fatalf("rule L: %v", err)
	}
	for _, pkg := range missingFromDoc(packages, string(content)) {
		t.Errorf("rule L: package %s is not registered in docs/reference.md", pkg)
	}
}

// topLevelDirs derives the top-level directory set from the tracked inventory,
// so rule M does not depend on untracked build output or a local ai_docs tree.
func topLevelDirs(files []string) map[string]bool {
	set := make(map[string]bool)
	for _, f := range files {
		if i := strings.IndexByte(f, '/'); i > 0 {
			set[f[:i]] = true
		}
	}
	return set
}

// repoRowPathRef accepts one inline code span as a repository path when its
// first segment is a top-level directory of the tracked tree and the span
// carries no pattern, whitespace, URL or prose character. A trailing slash is
// trimmed, so a row may name a directory either way.
func repoRowPathRef(span string, topDirs map[string]bool) (string, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(span), "/")
	if s == "" || strings.ContainsAny(s, "*?{}<>| \t\"'`") || strings.Contains(s, "...") || strings.Contains(s, ":") {
		return "", false
	}
	first, _, _ := strings.Cut(s, "/")
	if !topDirs[first] {
		return "", false
	}
	return s, true
}

// referenceRowPaths returns the repository paths documented by the Markdown
// table rows of docs/reference.md: inline code spans outside a fenced block
// whose first segment names a top-level directory of the tracked tree. Spans
// that name HTTP paths, metric names, table names or prose are skipped, so the
// rule asserts over the register rows and not over prose elisions.
func referenceRowPaths(t *testing.T, root, content string) []string {
	t.Helper()
	topDirs := topLevelDirs(trackedFiles(t, root))
	seen := make(map[string]bool)
	var out []string
	for _, line := range fencedLines(content) {
		if line.Fence || !strings.HasPrefix(strings.TrimSpace(line.Text), "|") {
			continue
		}
		for _, span := range markdownCodeSpans(line.Text) {
			ref, ok := repoRowPathRef(span, topDirs)
			if !ok || seen[ref] {
				continue
			}
			seen[ref] = true
			out = append(out, ref)
		}
	}
	sort.Strings(out)
	return out
}

// referencePathFindings implements rule M over a parsed row-path set: every
// documented repository path must exist in the tree and must not sit on the
// escrow exclusion surface. The exclusion set is the one the sanitization gate
// already enforces — nonExportedDevPaths plus temporaryInternalRefs through
// pathInExceptionMaps — so a future exclusion automatically applies to the
// register instead of needing a second list.
func referencePathFindings(root string, paths []string) []docFinding {
	const file = "docs/reference.md"
	findings := make([]docFinding, 0, len(paths))
	for _, rel := range paths {
		if pathInExceptionMaps(rel) {
			findings = append(findings, docFinding{File: file, Ref: rel, Reason: "is escrow-excluded, so it is not shipped; the register documents shipped paths only"})
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			findings = append(findings, docFinding{File: file, Ref: rel, Reason: "documented path does not exist in the tree"})
		}
	}
	return findings
}

// TestRuleM_ReferencePathsExported asserts that every repository path named by
// a docs/reference.md table row exists in the tree and is not on the escrow
// exclusion surface (rule M). Rule L checks the reverse direction
// (code -> docs) for internal/ and cmd/ only, so it cannot see a row that
// points at an excluded or vanished path; this rule closes that gap.
func TestRuleM_ReferencePathsExported(t *testing.T) {
	root := repoRoot(t)
	content, err := os.ReadFile(filepath.Join(root, "docs", "reference.md"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("docs/reference.md not present yet")
	}
	if err != nil {
		t.Fatalf("rule M: %v", err)
	}
	paths := referenceRowPaths(t, root, string(content))
	const floor = 25
	if len(paths) < floor {
		t.Fatalf("rule M: register floor violated: %d < %d parsed row paths (degenerate row parser?)", len(paths), floor)
	}
	findings := referencePathFindings(root, paths)
	if !strictEscrowDocsLock {
		t.Skipf("ESCROW-12 flips strictEscrowDocsLock; current row-path findings: %v", findings)
	}
	for _, finding := range findings {
		t.Errorf("rule M: %s", finding)
	}
	t.Logf("rule M: %d documented repository paths, %d findings", len(paths), len(findings))
}

// releaseDocPath is the page whose Included table rule N asserts over.
const releaseDocPath = "docs/release.md"

// releaseIncludedHeading opens the table rule N reads, so the parse cannot
// wander into the Excluded table or into the surrounding prose.
const releaseIncludedHeading = "### Included"

// releaseIncludedRows returns the repository paths documented by the Included
// table of docs/release.md: the inline code spans of the first cell of every
// table row between the Included heading and the next heading. Each cell is
// read on its own, so one row may name several paths while the reason column
// can never contribute a path of its own.
func releaseIncludedRows(content string) []string {
	seen := make(map[string]bool)
	var out []string
	inTable := false
	for _, line := range fencedLines(content) {
		trimmed := strings.TrimSpace(line.Text)
		if line.Fence {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			inTable = strings.EqualFold(trimmed, releaseIncludedHeading)
			continue
		}
		if !inTable || !strings.HasPrefix(trimmed, "|") {
			continue
		}
		cells := strings.Split(trimmed, "|")
		if len(cells) < 2 {
			continue
		}
		for _, span := range markdownCodeSpans(cells[1]) {
			ref := strings.TrimSuffix(strings.TrimSpace(span), "/")
			if ref == "" || seen[ref] {
				continue
			}
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

// releaseRowCovers reports whether one Included row documents a tracked file: a
// directory row covers its whole subtree and a file row covers exactly that
// file. Coverage is prefix-based, so the table stays readable (one row for a
// package tree) without losing the completeness assertion.
func releaseRowCovers(rows []string, file string) bool {
	for _, row := range rows {
		if file == row || strings.HasPrefix(file, row+"/") {
			return true
		}
	}
	return false
}

// releaseExportFindings implements rule N in both directions: every path the
// Included table documents must exist in the tree and must be exported, and
// every tracked file the escrow set exports must be documented by some row, so
// a missing row fails the gate instead of shipping unnoticed. Both directions
// reuse the sanitization gate's exclusion lists through pathInExceptionMaps, so
// the table and the export cannot drift apart without a finding and a future
// exclusion applies here without a second list.
func releaseExportFindings(root string, rows, files []string) []docFinding {
	findings := make([]docFinding, 0, len(rows))
	for _, rel := range rows {
		if pathInExceptionMaps(rel) {
			findings = append(findings, docFinding{File: releaseDocPath, Ref: rel, Reason: "is escrow-excluded, so it is not shipped; the export table documents shipped paths only"})
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			findings = append(findings, docFinding{File: releaseDocPath, Ref: rel, Reason: "documented path does not exist in the tree"})
		}
	}
	undocumented := make(map[string]bool)
	for _, file := range files {
		if pathInExceptionMaps(file) || releaseRowCovers(rows, file) {
			continue
		}
		entry := file
		if i := strings.IndexByte(file, '/'); i > 0 {
			entry = file[:i]
		}
		undocumented[entry] = true
	}
	entries := make([]string, 0, len(undocumented))
	for entry := range undocumented {
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	for _, entry := range entries {
		findings = append(findings, docFinding{File: releaseDocPath, Ref: entry, Reason: "is exported but no Included row documents it"})
	}
	return findings
}

// TestRuleN_ReleaseExportTableMatchesTree asserts that the docs/release.md
// Included table agrees with the export surface in both directions: every row
// names a path that exists and is not escrow-excluded, and every tracked file
// outside the escrow exclusion set is documented by a row (rule N).
// Rule M covers the reference register only, so the export table had no gate at
// all and the rows the escrow review missed could only be found by reading the
// profile by hand.
func TestRuleN_ReleaseExportTableMatchesTree(t *testing.T) {
	root := repoRoot(t)
	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(releaseDocPath)))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("docs/release.md not present yet")
	}
	if err != nil {
		t.Fatalf("rule N: %v", err)
	}
	rows := releaseIncludedRows(string(content))
	const floor = 20
	if len(rows) < floor {
		t.Fatalf("rule N: Included-table floor violated: %d < %d parsed row paths (degenerate row parser?)", len(rows), floor)
	}
	findings := releaseExportFindings(root, rows, trackedFiles(t, root))
	if !strictEscrowDocsLock {
		t.Skipf("ESCROW-12 flips strictEscrowDocsLock; current export-table findings: %v", findings)
	}
	for _, finding := range findings {
		t.Errorf("rule N: %s", finding)
	}
	t.Logf("rule N: %d documented export paths, %d findings", len(rows), len(findings))
}

// TestRuleK_FenceImmunity proves that links and repository paths inside ```
// and ~~~ fences are ignored while the same shapes outside a fence are found
// (rule K).
func TestRuleK_FenceImmunity(t *testing.T) {
	root := t.TempDir()
	doc := strings.Join([]string{
		"Outside before: `internal/missing-before.go` and [link](missing-before.md)",
		"```text",
		"Inside backticks: `internal/missing-inside.go` and [link](missing-inside.md)",
		"```",
		"",
		"~~~",
		"Inside tildes: `internal/missing-tilde.go` and [link](missing-tilde.md)",
		"~~~",
		"Outside after: `cmd/missing-after.go` and [link](missing-after.md)",
	}, "\n")
	writeFile(t, root, "doc.md", doc)

	links, err := linkFindings(root, []string{"doc.md"})
	if err != nil {
		t.Fatalf("rule K links: %v", err)
	}
	wantLinks := map[string]bool{"missing-before.md": true, "missing-after.md": true}
	for _, f := range links {
		if !wantLinks[f.Ref] {
			t.Errorf("rule K: link %q reported but it is inside a fence or unexpected", f.Ref)
		}
		delete(wantLinks, f.Ref)
	}
	if len(wantLinks) != 0 {
		t.Errorf("rule K: links outside fences were not detected: %v", wantLinks)
	}

	paths, err := pathFindings(root, []string{"doc.md"})
	if err != nil {
		t.Fatalf("rule K paths: %v", err)
	}
	wantPaths := map[string]bool{"internal/missing-before.go": true, "cmd/missing-after.go": true}
	for _, f := range paths {
		if !wantPaths[f.Ref] {
			t.Errorf("rule K: path %q reported but it is inside a fence or unexpected", f.Ref)
		}
		delete(wantPaths, f.Ref)
	}
	if len(wantPaths) != 0 {
		t.Errorf("rule K: paths outside fences were not detected: %v", wantPaths)
	}

	lines := fencedLines(doc)
	inFence := map[int]bool{1: true, 2: true, 3: true, 5: true, 6: true, 7: true}
	for idx, line := range lines {
		if line.Fence != inFence[idx] {
			t.Errorf("rule K: line %d fence state = %v, want %v", idx+1, line.Fence, inFence[idx])
		}
	}
}

// TestRuleJ_NegativeSensitivity proves that every helper fails when a seeded
// defect is present: the negative oracle of rule J.
func TestRuleJ_NegativeSensitivity(t *testing.T) {
	t.Run("rule A fails on a broken relative link", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "docs/page.md", "Intro\n\n[missing](no-such-page.md)\n")
		findings, err := linkFindings(root, []string{"docs/page.md"})
		if err != nil {
			t.Fatalf("linkFindings: %v", err)
		}
		if len(findings) != 1 || findings[0].Ref != "no-such-page.md" {
			t.Fatalf("want exactly one finding for no-such-page.md, got %v", findings)
		}
		t.Logf("seeded defect rejected: %v", findings)
	})

	t.Run("rule A fails on a target escaping the repository", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "docs/page.md", "[up](../../outside.md)\n")
		findings, err := linkFindings(root, []string{"docs/page.md"})
		if err != nil {
			t.Fatalf("linkFindings: %v", err)
		}
		if len(findings) != 1 || !strings.Contains(findings[0].Reason, "escapes") {
			t.Fatalf("want one escaping-target finding, got %v", findings)
		}
	})

	t.Run("rule B fails on a backticked missing repo path", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "page.md", "Use `internal/does-not-exist.go` here and `internal/*.go` is a pattern.\n")
		findings, err := pathFindings(root, []string{"page.md"})
		if err != nil {
			t.Fatalf("pathFindings: %v", err)
		}
		if len(findings) != 1 || findings[0].Ref != "internal/does-not-exist.go" {
			t.Fatalf("want one finding for internal/does-not-exist.go (glob skipped), got %v", findings)
		}
	})

	t.Run("rule C fails on every invalid SVG class", func(t *testing.T) {
		const valid = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 320 120" role="img">
  <title>Example</title>
  <desc>Minimal conforming diagram.</desc>
  <!-- Generated/modified by AI csa-implementor, used model test (issue #351) -->
  <rect class="part" x="0" y="0" width="10" height="10"/>
</svg>`
		cases := []struct {
			name string
			body string
		}{
			{"missing title", strings.Replace(valid, "<title>Example</title>", "", 1)},
			{"missing desc", strings.Replace(valid, "<desc>Minimal conforming diagram.</desc>", "", 1)},
			{"missing role", strings.Replace(valid, ` role="img"`, "", 1)},
			{"malformed viewBox", strings.Replace(valid, `viewBox="0 0 320 120"`, `viewBox="0 0 320"`, 1)},
			{"missing AI marking", strings.Replace(valid, "<!-- Generated/modified by AI csa-implementor, used model test (issue #351) -->", "", 1)},
			{"external image", strings.Replace(valid, "</svg>", `<image href="https://example.com/x.png"/></svg>`, 1)},
			{"script element", strings.Replace(valid, "</svg>", "<script>alert(1)</script></svg>", 1)},
			{"foreignObject element", strings.Replace(valid, "</svg>", "<foreignObject><div/></foreignObject></svg>", 1)},
		}
		if err := validateSVGContent([]byte(valid)); err != nil {
			t.Fatalf("control SVG must pass, got %v", err)
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				path := writeFile(t, t.TempDir(), "diagram.svg", tc.body)
				err := validateSVGFile(path)
				if err == nil {
					t.Fatalf("seeded defect %q did not fail validation", tc.name)
				}
				t.Logf("seeded defect rejected: %v", err)
			})
		}
	})

	t.Run("rule E fails on an undocumented env var", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "internal/x/x.go", `package x

import "os"

const EnvPresent = "GNOT_PRESENT_VAR"

func f() string { return os.Getenv("GNOT_DIRECT_VAR") + os.Getenv(EnvPresent) }
`)
		writeFile(t, root, ".env.example", "GNOT_PRESENT_VAR=1\n")
		extracted, err := extractEnvReads(root)
		if err != nil {
			t.Fatalf("extractEnvReads: %v", err)
		}
		if len(extracted) != 2 {
			t.Fatalf("want 2 extracted names, got %v", extracted)
		}
		missing := missingEnvVars(extracted, dotenvKeys(mustReadFile(t, filepath.Join(root, ".env.example"))), nil)
		if len(missing) != 1 || missing[0] != "GNOT_DIRECT_VAR" {
			t.Fatalf("want GNOT_DIRECT_VAR flagged missing, got %v", missing)
		}
		t.Logf("seeded defect rejected: missing=%v", missing)
	})

	t.Run("rule G fails on a missing CLI subcommand", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "cmd/gnothective/main.go", `package main

import (
	"flag"
	"os"
)

const subcmdAlpha = "alpha"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case subcmdAlpha:
			os.Exit(0)
		case "beta":
			os.Exit(0)
		default:
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func parseFlags() {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	_ = fs.String("corpus", "", "corpus directory")
}
`)
		surface, err := extractCLISurface(root)
		if err != nil {
			t.Fatalf("extractCLISurface: %v", err)
		}
		if strings.Join(surface.Subcommands, ",") != "alpha,beta" {
			t.Fatalf("want subcommands alpha,beta, got %v", surface.Subcommands)
		}
		if strings.Join(surface.Flags, ",") != "corpus" {
			t.Fatalf("want flag corpus, got %v", surface.Flags)
		}
		missing := missingFromDoc(surface.Subcommands, "gnothective alpha --corpus DIR")
		if len(missing) != 1 || missing[0] != "beta" {
			t.Fatalf("want beta flagged missing from the seeded usage doc, got %v", missing)
		}
		t.Logf("seeded defect rejected: missing=%v", missing)
	})

	t.Run("rule F fails on a missing HTTP path", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "internal/api/openapi.go", "package api\n\nconst openapiSpec = `{\"openapi\":\"3.0.0\",\"paths\":{\"/api/v1/alpha\":{},\"/api/v1/beta\":{}}}`\n\ntype Server struct{}\n\nfunc (s *Server) handleOpenapi() {}\n")
		paths, err := openapiV1Paths(root)
		if err != nil {
			t.Fatalf("openapiV1Paths: %v", err)
		}
		if strings.Join(paths, ",") != "/api/v1/alpha,/api/v1/beta" {
			t.Fatalf("want two seeded paths, got %v", paths)
		}
		missing := missingFromDoc(paths, "reference: /api/v1/alpha")
		if len(missing) != 1 || missing[0] != "/api/v1/beta" {
			t.Fatalf("want /api/v1/beta flagged missing, got %v", missing)
		}
		t.Logf("seeded defect rejected: missing=%v", missing)
	})

	t.Run("rule I fails on a version mismatch", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "helm/gnothective/Chart.yaml", "version: 0.1.0\n")
		writeFile(t, root, "README.md", "Release version: 0.1.0\n")
		writeFile(t, root, "CHANGELOG.md", "## [0.2.0]\n")
		writeFile(t, root, "RELEASE_NOTES.md", "version: 0.1.0\n")
		writeFile(t, root, "internal/api/openapi.go", versionSeedOpenapi("0.1.0"))
		writeFile(t, root, "internal/core/domain/types.go", versionSeedService("0.1.0-dev"))
		versions, err := versionsFrom(root)
		if err != nil {
			t.Fatalf("versionsFrom: %v", err)
		}
		if len(versions) != 6 {
			t.Fatalf("want six version artifacts, got %v", versions)
		}
		mismatches := versionMismatches(versions)
		if len(mismatches) != 1 || !strings.Contains(mismatches[0], "CHANGELOG.md=0.2.0") {
			t.Fatalf("want the CHANGELOG mismatch reported, got %v", mismatches)
		}
		t.Logf("seeded defect rejected: %v", mismatches)
		writeFile(t, root, "CHANGELOG.md", "## [0.1.0]\n")
		versions, err = versionsFrom(root)
		if err != nil {
			t.Fatalf("versionsFrom (fixed): %v", err)
		}
		if mismatches := versionMismatches(versions); len(mismatches) != 0 {
			t.Fatalf("want parity after the fix, got %v", mismatches)
		}
	})

	// Issue #382: the two shipped version declarations outside the original
	// four artifacts must be able to fail the rule on their own.
	t.Run("rule I fails on openapi server version drift", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "helm/gnothective/Chart.yaml", "version: 1.0.0\n")
		writeFile(t, root, "internal/api/openapi.go", versionSeedOpenapi("1.0.0"))
		versions, err := versionsFrom(root)
		if err != nil {
			t.Fatalf("versionsFrom: %v", err)
		}
		if versions["internal/api/openapi.go"] != "1.0.0" {
			t.Fatalf("want the served OpenAPI version 1.0.0, got %v", versions)
		}
		writeFile(t, root, "internal/api/openapi.go", versionSeedOpenapi("0.1.0"))
		versions, err = versionsFrom(root)
		if err != nil {
			t.Fatalf("versionsFrom (drifted): %v", err)
		}
		mismatches := versionMismatches(versions)
		if len(mismatches) != 1 || !strings.Contains(mismatches[0], "internal/api/openapi.go=0.1.0") {
			t.Fatalf("want the OpenAPI drift reported, got %v", mismatches)
		}
		t.Logf("seeded defect rejected: %v", mismatches)
	})

	t.Run("rule I fails on ServiceVersion drift or a missing -dev suffix", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "helm/gnothective/Chart.yaml", "version: 1.0.0\n")
		writeFile(t, root, "internal/core/domain/types.go", versionSeedService("1.0.0-dev"))
		versions, err := versionsFrom(root)
		if err != nil {
			t.Fatalf("versionsFrom: %v", err)
		}
		if versions["internal/core/domain/types.go"] != "1.0.0" {
			t.Fatalf("want the ServiceVersion numeric core 1.0.0, got %v", versions)
		}
		writeFile(t, root, "internal/core/domain/types.go", versionSeedService("0.1.0-dev"))
		versions, err = versionsFrom(root)
		if err != nil {
			t.Fatalf("versionsFrom (drifted): %v", err)
		}
		mismatches := versionMismatches(versions)
		if len(mismatches) != 1 || !strings.Contains(mismatches[0], "internal/core/domain/types.go=0.1.0") {
			t.Fatalf("want the ServiceVersion drift reported, got %v", mismatches)
		}
		t.Logf("seeded defect rejected: %v", mismatches)
		writeFile(t, root, "internal/core/domain/types.go", versionSeedService("1.0.0"))
		if _, err := versionsFrom(root); err == nil {
			t.Fatal("want a missing -dev suffix to fail the artifact, got no error")
		} else {
			t.Logf("seeded defect rejected: %v", err)
		}
	})

	t.Run("rule D helper detects missing and orphan diagrams", func(t *testing.T) {
		pinned := []string{"media/a.svg", "media/b.svg", "media/c.svg", "media/d.svg", "media/e.svg"}
		files := []string{
			"README.md",
			"docs/README.md",
			"docs/media/a.svg", "docs/media/b.svg", "docs/media/c.svg", "docs/media/d.svg",
			"docs/old.svg",
		}
		findings := svgInventoryFindings(files, pinned)
		if len(findings) != 2 {
			t.Fatalf("want two inventory findings (one missing, one orphan), got %v", findings)
		}
		joined := strings.Join(findings, "\n")
		if !strings.Contains(joined, "docs/media/e.svg") || !strings.Contains(joined, "docs/old.svg") {
			t.Fatalf("findings do not name the seeded defects: %v", findings)
		}
	})

	t.Run("rule H helper detects an unlinked live page", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "README.md", "[a](docs/a.md)\n")
		missing, err := readmeMissingLinks(root, []string{"README.md", "docs/a.md", "docs/b.md", "CHANGELOG.md"})
		if err != nil {
			t.Fatalf("readmeMissingLinks: %v", err)
		}
		if strings.Join(missing, ",") != "CHANGELOG.md,docs/b.md" {
			t.Fatalf("want CHANGELOG.md and docs/b.md flagged missing, got %v", missing)
		}
	})

	t.Run("rule L helper detects an unregistered package", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "internal/foo/foo.go", "package foo\n")
		writeFile(t, root, "internal/foo/foo_test.go", "package foo\n")
		writeFile(t, root, "cmd/bar/main.go", "package main\n")
		packages, err := nonTestPackages(root, "internal", "cmd")
		if err != nil {
			t.Fatalf("nonTestPackages: %v", err)
		}
		if strings.Join(packages, ",") != "cmd/bar,internal/foo" {
			t.Fatalf("want test-only directories skipped, got %v", packages)
		}
		missing := missingFromDoc(packages, "package map: internal/foo")
		if len(missing) != 1 || missing[0] != "cmd/bar" {
			t.Fatalf("want cmd/bar flagged missing, got %v", missing)
		}
	})

	t.Run("rule M flags a missing row path and an excluded row path", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "internal/present/present.go", "package present\n")
		writeFile(t, root, "ana/notes.md", "internal design notes\n")
		writeFile(t, root, "ci/approval-gate/main.go", "package main\n")
		doc := strings.Join([]string{
			"| Package | Role |",
			"|---|---|",
			"| `internal/present` | shipped package |",
			"| `internal/ghost` | bogus row path |",
			"| `ci/approval-gate` | existing but escrow-excluded |",
			"",
			"Prose may mention `internal/unparsed-prose-path` outside a table row.",
		}, "\n")
		paths := referenceRowPaths(t, root, doc)
		if strings.Join(paths, ",") != "ci/approval-gate,internal/ghost,internal/present" {
			t.Fatalf("want exactly the three seeded row paths and no prose reference, got %v", paths)
		}
		findings := referencePathFindings(root, paths)
		if len(findings) != 2 {
			t.Fatalf("want exactly two findings (missing path plus excluded path), got %v", findings)
		}
		joined := findings[0].String() + "\n" + findings[1].String()
		if !strings.Contains(joined, "internal/ghost") || !strings.Contains(joined, "does not exist") {
			t.Fatalf("bogus row path was not flagged as missing: %v", findings)
		}
		if !strings.Contains(joined, "ci/approval-gate") || !strings.Contains(joined, "escrow-excluded") {
			t.Fatalf("escrow-excluded row path was not flagged even though it exists on disk: %v", findings)
		}
		t.Logf("seeded defects rejected: %v", findings)
	})

	t.Run("rule N flags a missing Included row and an excluded row", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "internal/present/present.go", "package present\n")
		writeFile(t, root, "testdata/replay/one.json", "{}\n")
		writeFile(t, root, "ana/notes.md", "internal design notes\n")
		writeFile(t, root, "tools/claim-audit/corpus.json", "{}\n")
		doc := strings.Join([]string{
			"## Escrow Export Boundary",
			"",
			"### Included",
			"",
			"| Path | Why it is delivered |",
			"|---|---|",
			"| `internal/present` | documented shipped path |",
			"| `internal/ghost` | bogus row path |",
			"| `tools/claim-audit/` | existing but escrow-excluded |",
			"",
			"### Excluded",
			"",
			"| Path | Why it is excluded |",
			"|---|---|",
			"| ana/ | not shipped |",
		}, "\n")
		rows := releaseIncludedRows(doc)
		if strings.Join(rows, ",") != "internal/present,internal/ghost,tools/claim-audit" {
			t.Fatalf("want exactly the three seeded Included rows with the trailing slash trimmed and nothing from the Excluded table, got %v", rows)
		}
		findings := releaseExportFindings(root, rows, trackedFiles(t, root))
		var joined strings.Builder
		for _, finding := range findings {
			joined.WriteString(finding.String())
			joined.WriteString("\n")
		}
		if !strings.Contains(joined.String(), "testdata") || !strings.Contains(joined.String(), "no Included row documents it") {
			t.Fatalf("exported path with no Included row was not flagged: %v", findings)
		}
		if !strings.Contains(joined.String(), "internal/ghost") || !strings.Contains(joined.String(), "does not exist") {
			t.Fatalf("bogus row path was not flagged as missing: %v", findings)
		}
		if !strings.Contains(joined.String(), "tools/claim-audit") || !strings.Contains(joined.String(), "escrow-excluded") {
			t.Fatalf("escrow-excluded row path was not flagged even though it exists on disk: %v", findings)
		}
		if strings.Contains(joined.String(), "internal/present") || strings.Contains(joined.String(), "ana/") {
			t.Fatalf("documented shipped row or excluded-tree file was flagged: %v", findings)
		}
		if len(findings) != 3 {
			t.Fatalf("want exactly three findings (missing row, missing path, excluded path), got %v", findings)
		}
		t.Logf("seeded defects rejected: %v", findings)
	})
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
