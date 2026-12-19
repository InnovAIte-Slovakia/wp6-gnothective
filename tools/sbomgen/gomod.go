package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// goModule mirrors the subset of `go list -m -json` output this generator
// consumes.
type goModule struct {
	Path     string    `json:"Path"`
	Version  string    `json:"Version"`
	Main     bool      `json:"Main"`
	Indirect bool      `json:"Indirect"`
	Dir      string    `json:"Dir"`
	Replace  *goModule `json:"Replace"`
}

// moduleRecord is one resolved Go dependency, ready for the SBOM.
type moduleRecord struct {
	Path     string
	Version  string
	Indirect bool
	License  string
}

// requirement is one require directive of go.mod.
type requirement struct {
	path     string
	version  string
	indirect bool
}

// go.mod syntax fragments used by the parser below.
const (
	moduleKeyword    = "module "
	requireKeyword   = "require"
	requireBlockOpen = "require ("
	blockClose       = ")"
	indirectMarker   = "// indirect"
)

// parseRequirementLine parses one require spec line: "path version [// indirect]".
func parseRequirementLine(line string) (requirement, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 || strings.HasPrefix(fields[0], "//") {
		return requirement{}, false
	}
	return requirement{
		path:     fields[0],
		version:  fields[1],
		indirect: strings.Contains(line, indirectMarker),
	}, true
}

// goModScanner accumulates the module path and the require directives while the
// parser walks go.mod line by line.
type goModScanner struct {
	modulePath string
	reqs       []requirement
	inBlock    bool
}

// newGoModScanner returns a scanner ready to walk one go.mod file.
func newGoModScanner() *goModScanner {
	return &goModScanner{reqs: make([]requirement, 0, 96)}
}

// isSkippableGoModLine reports whether a trimmed go.mod line carries no
// directive: blank lines and full-line comments are skipped.
func isSkippableGoModLine(line string) bool {
	return line == "" || strings.HasPrefix(line, "//")
}

// scan advances the scanner state by one trimmed, non-skippable go.mod line.
// The case order applies go.mod precedence: a module directive is recognised
// before the require block form, which precedes the block body, which precedes
// a single-line require directive.
func (s *goModScanner) scan(line string) {
	switch {
	case strings.HasPrefix(line, moduleKeyword) && s.modulePath == "":
		s.modulePath = strings.TrimSpace(strings.TrimPrefix(line, moduleKeyword))
	case strings.HasPrefix(line, requireBlockOpen):
		s.inBlock = true
	case s.inBlock && line == blockClose:
		s.inBlock = false
	case s.inBlock:
		s.appendRequirement(line)
	case strings.HasPrefix(line, requireKeyword+" "):
		s.appendRequirement(strings.TrimSpace(strings.TrimPrefix(line, requireKeyword)))
	}
}

// appendRequirement records one require spec line when it is well-formed.
func (s *goModScanner) appendRequirement(line string) {
	if req, ok := parseRequirementLine(line); ok {
		s.reqs = append(s.reqs, req)
	}
}

// parseGoMod returns the module path and the require directives of go.mod. Only
// the subset the SBOM needs is parsed, so replace, exclude, retract and tool
// directives are deliberately ignored.
func parseGoMod(root string) (string, []requirement, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", nil, fmt.Errorf("read go.mod: %w", err)
	}
	scanner := newGoModScanner()
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if isSkippableGoModLine(line) {
			continue
		}
		scanner.scan(line)
	}
	return scanner.modulePath, scanner.reqs, nil
}

// localProxyURL returns a file:// GOPROXY backed by the local module cache.
// go.mod files are then resolved purely from disk, which turns the "no network
// calls at runtime" requirement of into an enforced property instead
// of a convention: the proxy scheme cannot reach a remote host.
func localProxyURL() (string, error) {
	out, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMODCACHE: %w", err)
	}
	cache := strings.TrimSpace(string(out))
	if cache == "" {
		return "", errors.New("go env GOMODCACHE is empty")
	}
	return "file://" + filepath.ToSlash(filepath.Join(cache, "cache", "download")), nil
}

// runGoList executes one `go list` invocation and decodes its JSON stream.
func runGoList(root string, env []string, args []string) ([]goModule, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", strings.Join(args[:3], " "), err, bytes.TrimSpace(stderr.Bytes()))
	}
	return decodeModules(stdout.Bytes())
}

// explicitQueryArgs builds a `go list -m -json path@version ...` invocation for
// every go.mod requirement.
func explicitQueryArgs(reqs []requirement) []string {
	args := make([]string, 0, len(reqs)+3)
	args = append(args, "list", "-m", "-json")
	for _, req := range reqs {
		args = append(args, req.path+"@"+req.version)
	}
	return args
}

// listModules enumerates the modules of the build list.
//
// The issue-mandated `go list -m -json all` runs first. When the local module
// cache holds only the modules the build needs — and therefore lacks go.mod
// files for the wider module graph — the query falls back to resolving every
// go.mod requirement explicitly. Both paths describe the same module set, so
// the generated artefacts do not depend on which one ran.
func listModules(root string, reqs []requirement) ([]goModule, error) {
	proxy, err := localProxyURL()
	if err != nil {
		return nil, err
	}
	env := append(os.Environ(), "GOPROXY="+proxy, "GOFLAGS=-mod=readonly")
	modules, allErr := runGoList(root, env, []string{"list", "-m", "-json", "all"})
	if allErr == nil {
		return modules, nil
	}
	modules, err = runGoList(root, env, explicitQueryArgs(reqs))
	if err != nil {
		return nil, fmt.Errorf("resolve module list: %v; fallback: %w", allErr, err)
	}
	return modules, nil
}

// decodeModules parses the stream of concatenated JSON objects emitted by
// `go list -m -json`.
func decodeModules(data []byte) ([]goModule, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	modules := make([]goModule, 0, 128)
	for {
		var mod goModule
		err := decoder.Decode(&mod)
		if errors.Is(err, io.EOF) {
			return modules, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		modules = append(modules, mod)
	}
}

// sortRecords orders dependency records by path and then version using byte
// comparison, which keeps output identical regardless of `go list` order.
func sortRecords(records []moduleRecord) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].Path != records[j].Path {
			return records[i].Path < records[j].Path
		}
		return records[i].Version < records[j].Version
	})
}

// resolveModules turns `go list` output into the records of every module listed
// in go.mod.
//
// Scope is deliberately limited to go.mod requirements: those are the modules
// whose sources are present in the local module cache, because the build needs
// them. That is what makes license detection — and therefore the whole
// document — reproducible on any machine. Modules that only participate in the
// wider module graph have no cached source, so they would resolve to
// NOT DECLARED on one machine and to a real license on another, which would
// break the byte-identical requirement of AK-3.
func resolveModules(modules []goModule, reqs []requirement) ([]moduleRecord, error) {
	wanted := make(map[string]requirement, len(reqs))
	for _, req := range reqs {
		wanted[req.path] = req
	}
	records := make([]moduleRecord, 0, len(reqs))
	found := make(map[string]bool, len(reqs))
	for _, mod := range modules {
		if mod.Main {
			continue
		}
		req, ok := wanted[mod.Path]
		if !ok {
			continue
		}
		found[mod.Path] = true
		records = append(records, toRecord(mod, req))
	}
	if missing := missingModules(reqs, found); len(missing) > 0 {
		return nil, fmt.Errorf("go.mod modules missing from go list output: %s", strings.Join(missing, ", "))
	}
	sortRecords(records)
	return records, nil
}

// missingModules returns the required module paths that go list did not report.
func missingModules(reqs []requirement, found map[string]bool) []string {
	missing := make([]string, 0, 4)
	for _, req := range reqs {
		if !found[req.path] {
			missing = append(missing, req.path)
		}
	}
	sort.Strings(missing)
	return missing
}

// toRecord resolves the effective module — a replace directive wins because it
// describes what is actually built — and reads its license from the local
// module cache. The direct/indirect class comes from go.mod, which is the
// authoritative source for it.
func toRecord(mod goModule, req requirement) moduleRecord {
	effective := mod
	if mod.Replace != nil {
		effective = *mod.Replace
	}
	path := effective.Path
	if path == "" {
		path = mod.Path
	}
	version := effective.Version
	if version == "" {
		version = mod.Version
	}
	return moduleRecord{
		Path:     path,
		Version:  version,
		Indirect: req.indirect,
		License:  moduleLicense(effective.Dir),
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
