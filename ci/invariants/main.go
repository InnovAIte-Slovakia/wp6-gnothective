// invariants (review finding) — deterministický CI ratchet komplexity.
//
// PREČO: za 16 dní narástol agentloop o 80 % LOC a každý ďalší fix pridal
// vrstvu („fixy na fix-och"). Tento job meria päť metrík komplexity a zlyhá,
// keď ktorákoľvek prekročí baseline z `ci/invariants/baseline.json`. PR, ktorý
// metriku zvýši, musí v tom istom PR znížiť inú (viditeľný diff baseline
// súboru) alebo mať waiver s issue ID a dátumom expirácie.
//
// Deterministický kontrakt: žiadna sieť, DB ani LLM — len in-process render
// promptu/manifestu, AST analýza Go zdrojov a porovnanie s baseline súborom.
// Definície metrík:
//   - prompt_bytes: len(agentloop.BuildSystemPrompt()) — existujúci cap
//     11264 B (agentloop.MaxSystemPromptBytes).
//   - manifest_bytes: len(tools.NewCatalog().ManifestWithCookbook()) —
//     existujúci rozpočet 5200 B.
//   - reason_markers: počet distinct snake-case reťazcových literálov
//     (`"[a-z][a-z0-9_]{3,}"`) na nekomentárových riadkoch obsahujúcich
//     "reason" (case-insensitive) v non-test súboroch
//     internal/core/agentloop. Rovnaké počítadlo reprodukuje meranie v issue
//     #268 (48 na builde a0f62de).
//   - decision_points: počet rozhodovacích uzlov AST (if/for/range/case/
//     select-comm) v decisionFiles nižšie. Issue #268 4 kritické súbory
//     nemenuje; zvolená množina = súbory menované v kontexte issue
//     (loop.go, survivor.go) + adjudicate.go (jediná autorita verdiktu po
//     #263/#265) + tematické súbory, na ktoré bol investigate_adapters.go
//     rozložený v work package AK-3 (pure code motion — súčet rozhodovacích
//     uzlov sa re-keyom nemení, meria sa ten istý kód).
//   - status_mutators: počet priradení do `*.RootCause.Status` v non-test
//     zdrojoch internal/ a cmd/ (AST, nie grep — komentáre sa nepočítajú).
//
// Exit kódy: 0 = všetko v medziach, 1 = prekročenie (cap/baseline/waiver),
// 2 = chyba konfigurácie alebo merania.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// metric IDs — jediné povolené kľúče v baseline súbore.
const (
	metricPromptBytes    = "prompt_bytes"
	metricManifestBytes  = "manifest_bytes"
	metricReasonMarkers  = "reason_markers"
	metricDecisionPoints = "decision_points"
	metricStatusMutators = "status_mutators"
)

// metricOrder — deterministické poradie výstupu a evaluácie.
var metricOrder = []string{
	metricPromptBytes,
	metricManifestBytes,
	metricReasonMarkers,
	metricDecisionPoints,
	metricStatusMutators,
}

// layoutISODate — formát evaluačného dňa a expirácie waiveru (YYYY-MM-DD).
const layoutISODate = "2006-01-02"

// errParseFmt — jednotný wrap formát chyby parsovania (súbor alebo JSON).
const errParseFmt = "parse %s: %w"

// decisionFiles — kritické súbory metriky decision_points (viď hlavička).
var decisionFiles = []string{
	filepath.Join("internal", "core", "agentloop", "loop.go"),
	filepath.Join("internal", "core", "agentloop", "survivor.go"),
	filepath.Join("internal", "core", "agentloop", "adjudicate.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_executor.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_context.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_clusters.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_mcp.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_obs.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_gitlab.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_integrations.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_evidence.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_report.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_grounding.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_absence.go"),
	filepath.Join("cmd", "gnothective", "investigate_adapter_report_close.go"),
}

// snakeLiteral — reťazcový literál v snake-case tvare (rovnaké počítadlo ako
// meranie reason markerov v).
var snakeLiteral = regexp.MustCompile(`"([a-z][a-z0-9_]{3,})"`)

// metricBaseline — baseline jednej metriky. Value = nameraná hodnota na
// baseline strome (ratchet); Cap > 0 = tvrdý strop, waiver ho neprebíja.
type metricBaseline struct {
	Value int `json:"value"`
	Cap   int `json:"cap,omitempty"`
}

// waiver — výnimka z ratchetu: issue ID (> 0) a dátum expirácie (YYYY-MM-DD,
// inclusive). Expired waiver sa počíta ako porušenie.
type waiver struct {
	Metric  string `json:"metric"`
	Issue   int    `json:"issue"`
	Expires string `json:"expires"`
	Reason  string `json:"reason,omitempty"`
}

// baselineFile — obsah `ci/invariants/baseline.json` (zdroj pravdy v repozitári,
// nie v kóde jobu).
type baselineFile struct {
	Schema      int                       `json:"schema"`
	Note        string                    `json:"note,omitempty"`
	Metrics     map[string]metricBaseline `json:"metrics"`
	Waivers     []waiver                  `json:"waivers,omitempty"`
	Attribution string                    `json:"_attribution,omitempty"`
}

// measurement — nameraná hodnota jednej metriky.
type measurement struct {
	Metric string
	Value  int
}

func main() {
	root := flag.String("root", ".", "koreň repozitára")
	baselinePath := flag.String("baseline", filepath.Join("ci", "invariants", "baseline.json"), "cesta k baseline JSON (relatívna ku koreňu)")
	printOnly := flag.Bool("print", false, "len vypíš namerané hodnoty a skonči (refresh baseline)")
	todayFlag := flag.String("today", "", "dátum evaluácie waiverov YYYY-MM-DD (default: dnes UTC) — test hook")
	flag.Parse()

	code := run(os.Stdout, *root, *baselinePath, *printOnly, *todayFlag)
	os.Exit(code)
}

// run — celý beh checkera; vracia exit kód (testovateľné bez os.Exit).
func run(w io.Writer, root, baselinePath string, printOnly bool, todayFlag string) int {
	today, err := resolveToday(todayFlag)
	if err != nil {
		_, _ = fmt.Fprintf(w, "ERROR: %v\n", err)
		return 2
	}
	ms, err := measureAll(root)
	if err != nil {
		_, _ = fmt.Fprintf(w, "ERROR: meranie zlyhalo: %v\n", err)
		return 2
	}
	if printOnly {
		writeTable(w, ms, nil, nil)
		return 0
	}
	base, err := loadBaseline(resolvePath(root, baselinePath))
	if err != nil {
		_, _ = fmt.Fprintf(w, "ERROR: baseline: %v\n", err)
		return 2
	}
	applied, violations, err := evaluate(ms, base, today)
	if err != nil {
		_, _ = fmt.Fprintf(w, "ERROR: baseline: %v\n", err)
		return 2
	}
	writeTable(w, ms, &base, applied)
	if len(violations) == 0 {
		_, _ = fmt.Fprintf(w, "OK: všetkých %d invariantov v medziach\n", len(ms))
		return 0
	}
	for _, v := range violations {
		_, _ = fmt.Fprintf(w, "FAIL: %s\n", v)
	}
	return 1
}

// resolvePath — absolútna cesta zostane absolútna, relatívna sa viaže na root.
func resolvePath(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

// resolveToday — evaluačný dátum waiverov (UTC, deň presnosti).
func resolveToday(todayFlag string) (time.Time, error) {
	if todayFlag == "" {
		now := time.Now().UTC()
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	d, err := time.Parse(layoutISODate, todayFlag)
	if err != nil {
		return time.Time{}, fmt.Errorf("-today musí byť YYYY-MM-DD: %w", err)
	}
	return d, nil
}

// measureAll — nameria všetky metriky v deterministickom poradí.
func measureAll(root string) ([]measurement, error) {
	out := make([]measurement, 0, len(metricOrder))
	prompt := len(agentloop.BuildSystemPrompt())
	manifest := len(tools.NewCatalog().ManifestWithCookbook())
	markers, err := reasonMarkers(root)
	if err != nil {
		return nil, err
	}
	points, err := decisionPoints(root)
	if err != nil {
		return nil, err
	}
	mutators, err := statusMutators(root)
	if err != nil {
		return nil, err
	}
	out = append(out,
		measurement{Metric: metricPromptBytes, Value: prompt},
		measurement{Metric: metricManifestBytes, Value: manifest},
		measurement{Metric: metricReasonMarkers, Value: markers},
		measurement{Metric: metricDecisionPoints, Value: points},
		measurement{Metric: metricStatusMutators, Value: mutators},
	)
	return out, nil
}

// reasonMarkers — distinct snake-case literály na riadkoch s "reason" v
// non-test súboroch agentloop (viď hlavička).
func reasonMarkers(root string) (int, error) {
	dir := filepath.Join(root, "internal", "core", "agentloop")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("agentloop dir: %w", err)
	}
	seen := make(map[string]struct{})
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		// #nosec G304 -- meno pochádza z os.ReadDir pevného repo priečinka
		// internal/core/agentloop (žiadny užívateľský vstup, precedens
		// internal/qualityreplay/corpus.go:243).
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return 0, fmt.Errorf("read %s: %w", name, err)
		}
		collectReasonLiterals(string(data), seen)
	}
	return len(seen), nil
}

// collectReasonLiterals — jeden súbor: nekomentárové riadky s "reason" →
// snake-case literály do množiny.
func collectReasonLiterals(src string, seen map[string]struct{}) {
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}
		if !strings.Contains(strings.ToLower(line), "reason") {
			continue
		}
		for _, m := range snakeLiteral.FindAllStringSubmatch(line, -1) {
			seen[m[1]] = struct{}{}
		}
	}
}

// decisionPoints — počet rozhodovacích uzlov AST v decisionFiles.
func decisionPoints(root string) (int, error) {
	total := 0
	for _, rel := range decisionFiles {
		n, err := countDecisionNodes(filepath.Join(root, rel))
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// countDecisionNodes — if/for/range/case/select-comm uzly jedného súboru.
func countDecisionNodes(path string) (int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return 0, fmt.Errorf(errParseFmt, path, err)
	}
	n := 0
	ast.Inspect(file, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.CaseClause, *ast.CommClause:
			n++
		}
		return true
	})
	return n, nil
}

// statusMutators — počet priradení do `*.RootCause.Status` v non-test
// zdrojoch internal/ a cmd/ (AST).
func statusMutators(root string) (int, error) {
	total := 0
	for _, dir := range []string{"internal", "cmd"} {
		n, err := countStatusAssignmentsInTree(filepath.Join(root, dir))
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// countStatusAssignmentsInTree — rekurzívny walk (lexikálne poradie) nad *.go.
func countStatusAssignmentsInTree(dir string) (int, error) {
	total := 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		n, err := countStatusAssignments(path)
		if err != nil {
			return err
		}
		total += n
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("walk %s: %w", dir, err)
	}
	return total, nil
}

// countStatusAssignments — AssignStmt, ktorého ľavá strana je selektor
// `<x>.RootCause.Status`.
func countStatusAssignments(path string) (int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return 0, fmt.Errorf(errParseFmt, path, err)
	}
	n := 0
	ast.Inspect(file, func(node ast.Node) bool {
		assign, ok := node.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			if isRootCauseStatus(lhs) {
				n++
			}
		}
		return true
	})
	return n, nil
}

// isRootCauseStatus — `<x>.RootCause.Status` selektor.
func isRootCauseStatus(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Status" {
		return false
	}
	inner, ok := sel.X.(*ast.SelectorExpr)
	return ok && inner.Sel.Name == "RootCause"
}

// loadBaseline — načítaj JSON baseline súbor.
func loadBaseline(path string) (baselineFile, error) {
	var base baselineFile
	// #nosec G304 -- baseline cesta je explicitný CLI flag operátora
	// (precedens cmd/gnothective/replay_quality.go:301).
	data, err := os.ReadFile(path)
	if err != nil {
		return base, fmt.Errorf("read %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&base); err != nil {
		return base, fmt.Errorf(errParseFmt, path, err)
	}
	return base, nil
}

// evaluate — porovnaj merania s baseline; vráti aplikované waivery a porušenia.
func evaluate(ms []measurement, base baselineFile, today time.Time) ([]string, []string, error) {
	if err := validateBaseline(base); err != nil {
		return nil, nil, err
	}
	measured := make(map[string]int, len(ms))
	for _, m := range ms {
		measured[m.Metric] = m.Value
	}
	var applied, violations []string
	for _, id := range metricOrder {
		got := measured[id]
		limit := base.Metrics[id]
		if limit.Cap > 0 && got > limit.Cap {
			violations = append(violations, fmt.Sprintf(
				"%s %d > hard cap %d (cap neprebíja waiver)", id, got, limit.Cap))
			continue
		}
		if got <= limit.Value {
			continue
		}
		status, note := findWaiver(base.Waivers, id, today)
		switch status {
		case waiverValid:
			applied = append(applied, fmt.Sprintf("%s %d > baseline %d — waiver %s", id, got, limit.Value, note))
		case waiverExpired:
			violations = append(violations, fmt.Sprintf(
				"%s %d > baseline %d — waiver %s expiroval (%s)", id, got, limit.Value, note, today.Format(layoutISODate)))
		default:
			violations = append(violations, fmt.Sprintf(
				"%s %d > baseline %d (ratchet: zníž inú metriku alebo pridaj waiver s issue ID a expiráciou do baseline súboru)",
				id, got, limit.Value))
		}
	}
	return applied, violations, nil
}

// waiverStatus — výsledok hľadania waiveru pre metriku.
type waiverStatus int

const (
	waiverNone waiverStatus = iota
	waiverValid
	waiverExpired
)

// findWaiver — prvý waiver metriky rozhoduje: platný = pass; expirovaný =
// fail (expirovaný waiver sa nedá obísť druhým platným — poradie je fixné).
func findWaiver(waivers []waiver, metric string, today time.Time) (waiverStatus, string) {
	for _, w := range waivers {
		if w.Metric != metric {
			continue
		}
		exp, err := time.Parse(layoutISODate, w.Expires)
		if err != nil {
			return waiverExpired, fmt.Sprintf("#%d (neplatný dátum %q)", w.Issue, w.Expires)
		}
		note := fmt.Sprintf("#%d do %s", w.Issue, w.Expires)
		if exp.Before(today) {
			return waiverExpired, note
		}
		return waiverValid, note
	}
	return waiverNone, ""
}

// validateBaseline — štrukturálna kontrola baseline súboru (fail-loud na
// typo/neznámu metriku/nulové hodnoty).
func validateBaseline(base baselineFile) error {
	if base.Schema != 1 {
		return fmt.Errorf("schema=%d, očakávam 1", base.Schema)
	}
	if err := validateMetricSet(base.Metrics); err != nil {
		return err
	}
	return validateWaivers(base.Waivers)
}

// validateMetricSet — známe kľúče, úplnosť a vzťah value ≤ cap.
func validateMetricSet(metrics map[string]metricBaseline) error {
	for id := range metrics {
		if !knownMetric(id) {
			return fmt.Errorf("neznáma metrika %q v baseline", id)
		}
	}
	for _, id := range metricOrder {
		m, ok := metrics[id]
		if !ok {
			return fmt.Errorf("chýba metrika %q v baseline", id)
		}
		if m.Value < 0 || m.Cap < 0 {
			return fmt.Errorf("metrika %q má negatívnu hodnotu (value=%d cap=%d)", id, m.Value, m.Cap)
		}
		if m.Cap > 0 && m.Value > m.Cap {
			return fmt.Errorf("metrika %q: baseline %d > cap %d (cap musí byť strop)", id, m.Value, m.Cap)
		}
	}
	return nil
}

// validateWaivers — každý waiver musí mať známu metriku, issue ID > 0 a
// parsovateľný dátum expirácie.
func validateWaivers(waivers []waiver) error {
	for i, w := range waivers {
		if !knownMetric(w.Metric) {
			return fmt.Errorf("waiver[%d]: neznáma metrika %q", i, w.Metric)
		}
		if w.Issue <= 0 {
			return fmt.Errorf("waiver[%d] (%s): issue ID musí byť > 0 (máš %d)", i, w.Metric, w.Issue)
		}
		if _, err := time.Parse(layoutISODate, w.Expires); err != nil {
			return fmt.Errorf("waiver[%d] (%s): expires musí byť YYYY-MM-DD (máš %q)", i, w.Metric, w.Expires)
		}
	}
	return nil
}

// knownMetric — či ID patrí do metricOrder.
func knownMetric(id string) bool {
	for _, m := range metricOrder {
		if m == id {
			return true
		}
	}
	return false
}

// writeTable — tabuľka meraní + baseline/cap + stav.
func writeTable(w io.Writer, ms []measurement, base *baselineFile, applied []string) {
	bw := bufio.NewWriter(w)
	defer func() { _ = bw.Flush() }()
	_, _ = fmt.Fprintf(bw, "%-18s %8s %8s %8s  %s\n", "metric", "measured", "baseline", "cap", "status")
	for _, m := range ms {
		baseVal, capVal := "-", "-"
		if b, ok := lookupMetric(base, m.Metric); ok {
			baseVal = fmt.Sprintf("%d", b.Value)
			if b.Cap > 0 {
				capVal = fmt.Sprintf("%d", b.Cap)
			}
		}
		_, _ = fmt.Fprintf(bw, "%-18s %8d %8s %8s  %s\n", m.Metric, m.Value, baseVal, capVal, metricStatus(base, m))
	}
	for _, a := range applied {
		_, _ = fmt.Fprintf(bw, "waiver: %s\n", a)
	}
}

// lookupMetric — baseline metriky (nil-safe).
func lookupMetric(base *baselineFile, id string) (metricBaseline, bool) {
	if base == nil {
		return metricBaseline{}, false
	}
	m, ok := base.Metrics[id]
	return m, ok
}

// metricStatus — stavový stĺpec riadku (nil baseline = n/a).
func metricStatus(base *baselineFile, m measurement) string {
	b, ok := lookupMetric(base, m.Metric)
	if !ok {
		return "n/a"
	}
	switch {
	case b.Cap > 0 && m.Value > b.Cap:
		return "CAP EXCEEDED"
	case m.Value > b.Value:
		return "RATCHET"
	default:
		return "OK"
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
