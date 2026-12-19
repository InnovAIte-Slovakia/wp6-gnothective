// Command sbomgen generates the committed supply-chain artifacts of this
// repository:
//
//	docs/sbom.cdx.json      CycloneDX 1.6 software bill of materials
//	THIRD_PARTY_NOTICES.md  third-party license inventory
//
// The generator is deterministic and performs no network access: it reads
// go.mod, go.sum, the local module cache and the Dockerfile, and derives every
// value from repository content. Running it twice produces byte-identical
// files (AK-3).
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// result holds the generated artifacts and the component counts used for the
// console summary.
type result struct {
	sbom     []byte
	notices  []byte
	goDeps   int
	vendored int
}

// moduleRoot returns the root directory of the enclosing Go module.
func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	path := strings.TrimSpace(string(out))
	if path == "" || path == os.DevNull {
		return "", errors.New("not inside a Go module")
	}
	return filepath.Dir(path), nil
}

// generate resolves every input and renders both artifacts in memory.
func generate(root string) (result, error) {
	mainPath, reqs, err := parseGoMod(root)
	if err != nil {
		return result{}, err
	}
	if mainPath == "" {
		return result{}, errors.New("go.mod: module directive not found")
	}
	modules, err := listModules(root, reqs)
	if err != nil {
		return result{}, err
	}
	deps, err := resolveModules(modules, reqs)
	if err != nil {
		return result{}, err
	}
	base, err := containerBase(root)
	if err != nil {
		return result{}, err
	}
	input := assemble{
		root:     root,
		mainPath: mainPath,
		goDeps:   deps,
		vendored: vendorAssets,
		base:     base,
	}
	doc, err := buildDocument(input)
	if err != nil {
		return result{}, err
	}
	sbomData, err := marshalDocument(doc)
	if err != nil {
		return result{}, err
	}
	return result{
		sbom:     sbomData,
		notices:  renderNotices(input),
		goDeps:   len(deps),
		vendored: len(vendorAssets),
	}, nil
}

// writeArtefacts writes both artifacts under target.
func writeArtefacts(target string, res result) error {
	sbomPath := filepath.Join(target, "docs", "sbom.cdx.json")
	if err := os.MkdirAll(filepath.Dir(sbomPath), 0o750); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	if err := os.WriteFile(sbomPath, res.sbom, 0o644); err != nil {
		return fmt.Errorf("write sbom: %w", err)
	}
	noticesPath := filepath.Join(target, "THIRD_PARTY_NOTICES.md")
	if err := os.WriteFile(noticesPath, res.notices, 0o644); err != nil {
		return fmt.Errorf("write notices: %w", err)
	}
	return nil
}

// run executes the command and reports the generated component counts.
//
// The flags live on a per-call FlagSet (ExitOnError keeps the CLI contract for
// bad flags: usage + exit 2) so the command is re-entrant and testable
// in-process - the global flag.CommandLine would panic on a second call.
func run() error {
	fs := flag.NewFlagSet("sbomgen", flag.ExitOnError)
	outdir := fs.String("outdir", "", "output root directory (default: Go module root)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}

	root, err := moduleRoot()
	if err != nil {
		return err
	}
	res, err := generate(root)
	if err != nil {
		return err
	}
	target := *outdir
	if target == "" {
		target = root
	}
	if err := writeArtefacts(target, res); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(os.Stdout, "sbomgen: %d Go modules, %d vendored assets, 1 container image -> %s\n",
		res.goDeps, res.vendored, target); err != nil {
		return err
	}
	return nil
}

// exitProcess is a package-level seam so the CLI failure path is testable
// in-process: os.Exit would kill the test run. Production default is unchanged.
var exitProcess = os.Exit

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "sbomgen:", err)
		exitProcess(1)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
