// Package main — translator from the escrow-safe replay corpus
// (testdata/replay_synthetic) into the citation golden-set schema
// escrow-137-1: the synthetic set ships, the real-mined set stays internal).
//
// The emitted JSON is FROZEN testdata: this tool is its only writer and the
// citation test never regenerates it. The tool self-verifies by running the
// real citation.Gate over every pair and failing loudly when a verdict
// disagrees with the frozen label/failure_component, so a drifted artifact
// cannot be committed.
//
// Usage (repo root):
//
//	go run ./tools/goldengen -corpus testdata/replay_synthetic \
//	  -out internal/core/citation/testdata/golden/citation_golden_set.json
//
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// Frozen composition of the exported synthetic set (preserves the
// real-mined counts and pass/fail balance: 169 pairs, 84 expect_pass /
// 85 expect_fail).
const (
	countPass      = 84
	countQuoted    = 30
	countNoUsable  = 22
	countEntity    = 21
	countExistence = 10
	countNumber    = 2
)

const (
	labelPass = "expect_pass"
	labelFail = "expect_fail"
)

// failure_component values (mirror of the golden-set contract).
const (
	componentExistence = "existence"
	componentNoUsable  = "no_usable_evidence"
	componentQuoted    = "quoted"
	componentEntity    = "entity"
	componentNumber    = "number"
)

// attribution — canonical AI marking; the golden loader fails loud when the
// substring is missing from this field. The exported artifact must stay
// grep-clean: no pair-source marker, no internal topology, no internal hosts.
const attribution = "Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash " +
	"(issue #388/escrow-137-1: fully synthetic citation golden set translated from testdata/replay_synthetic — " +
	"neutral RFC 2606/RFC 5737 topology only; the internal corpus set lives in testdata/golden-internal/ " +
	"and is excluded from the escrow export)"

// formatDoc mirrors the frozen schema contract of the golden set.
const formatDoc = "pairs[]: id,label[,failure_component],claim{text,evidence_ids,quoted_evidence},source,annotation; " +
	"evidence{}: evidence_id -> comparison base (exactly what citation.EvidenceStore.Get returns in the gate pipeline); " +
	"ids absent from evidence{} do not exist in the fixture store; evidence_sources{}: evidence_id -> source query " +
	"(entity basis = base ∪ query); evidence_tools{}: evidence_id -> canonical tool name " +
	"(entity basis = base ∪ SourceIdentity(tool, query)); failure_component values: " +
	"existence|no_usable_evidence|quoted|entity|number"

// componentReason maps the declared failure_component to the gate reason.
var componentReason = map[string]string{
	componentExistence: citation.ReasonEvidenceNotFound,
	componentNoUsable:  citation.ReasonNoUsableEvidence,
	componentQuoted:    citation.ReasonExcerptMismatch,
	componentEntity:    citation.ReasonEntityMismatch,
	componentNumber:    citation.ReasonNumberMismatch,
}

// goldenClaim is the claim part of one golden pair.
type goldenClaim struct {
	Text           string   `json:"text"`
	EvidenceIDs    []string `json:"evidence_ids"`
	QuotedEvidence []string `json:"quoted_evidence"`
	DerivedFrom    []string `json:"derived_from,omitempty"`
}

// goldenPair is one claim ↔ evidence pair.
type goldenPair struct {
	ID               string      `json:"id"`
	Label            string      `json:"label"`
	FailureComponent string      `json:"failure_component,omitempty"`
	Claim            goldenClaim `json:"claim"`
	Source           string      `json:"source"`
	Annotation       string      `json:"annotation"`
}

// goldenDoc is the emitted golden-set file.
type goldenDoc struct {
	Attribution     string            `json:"_attribution"`
	Format          string            `json:"_format"`
	Threshold       float64           `json:"threshold"`
	Pairs           []goldenPair      `json:"pairs"`
	Evidence        map[string]string `json:"evidence"`
	EvidenceSources map[string]string `json:"evidence_sources"`
	EvidenceTools   map[string]string `json:"evidence_tools"`
}

// corpusEvidence is the subset of one replay-corpus evidence row this
// translator needs.
type corpusEvidence struct {
	ID        string `json:"id"`
	Tool      string `json:"tool"`
	Query     string `json:"query"`
	RawResult struct {
		Text string `json:"text"`
	} `json:"raw_result"`
}

// corpusCase is the subset of one replay-corpus investigation this translator
// needs.
type corpusCase struct {
	InvestigationID string           `json:"investigation_id"`
	Evidence        []corpusEvidence `json:"evidence"`
}

// topology — neutral names harvested from the replay corpus; the golden bases
// are composed from them so the exported set stays a translation of that
// corpus rather than an independent fixture.
type topology struct {
	services []string
	hosts    []string
	ips      []string
	nodes    []string
}

// baseSpec is one fixture evidence base.
type baseSpec struct {
	seq   int
	tool  string
	query string
	raw   string
	line  string // verbatim fragment of raw, safe as claim text and quote
}

// fixture is the in-memory evidence store the generator verifies against.
type fixture struct {
	order   []string
	data    map[string][]byte
	sources map[string]string
	tools   map[string]string
}

// Get implements citation.EvidenceStore.
func (f *fixture) Get(_ context.Context, id string) (citation.Material, bool, error) {
	raw, ok := f.data[id]
	if !ok {
		return citation.Material{}, false, nil
	}
	return citation.Material{Raw: raw, SourceQuery: f.sources[id], SourceTool: f.tools[id]}, true, nil
}

// GetGroundingRaw implements citation.EvidenceStore (no DS-08 storage layer in
// this fixture: stored raw equals the comparison base).
func (f *fixture) GetGroundingRaw(_ context.Context, id string) ([]byte, bool, bool, error) {
	raw, ok := f.data[id]
	if !ok {
		return nil, false, false, nil
	}
	return raw, false, true, nil
}

var (
	serviceRe = regexp.MustCompile(`service="?([a-z][a-z0-9-]{2,})"?`)
	hostRe    = regexp.MustCompile(`\b([a-z][a-z0-9-]*(?:\.[a-z0-9-]+)*\.(?:com|net|org|io|local))\b`)
	ipRe      = regexp.MustCompile(`\b(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}(?::\d{2,5})?)\b`)
	nodeRe    = regexp.MustCompile(`\b([a-z][a-z0-9-]*-node-\d+)\b`)
)

func main() {
	corpusDir := flag.String("corpus", "testdata/replay_synthetic", "replay corpus root (escrow-safe synthetic corpus)")
	outPath := flag.String("out", filepath.Join("internal", "core", "citation", "testdata", "golden", "citation_golden_set.json"), "emitted golden-set path")
	flag.Parse()

	if err := run(*corpusDir, *outPath); err != nil {
		fmt.Fprintf(os.Stderr, "goldengen: %v\n", err)
		os.Exit(1)
	}
}

// run — load corpus, compose the fixture, build pairs, verify with the real
// gate, write the artifact.
func run(corpusDir, outPath string) error {
	cases, err := loadCorpus(corpusDir)
	if err != nil {
		return err
	}
	topo := collectTopology(cases)
	bases := readyBases(topo)
	tinies := tinyBases()
	fix := newFixture(bases, tinies)

	pairs := assemble(bases, tinies)
	if err := verify(pairs, fix); err != nil {
		return err
	}
	doc := goldenDoc{
		Attribution:     attribution,
		Format:          formatDoc,
		Threshold:       citation.DefaultThreshold,
		Pairs:           pairs,
		Evidence:        fix.evidenceMap(),
		EvidenceSources: fix.sources,
		EvidenceTools:   fix.tools,
	}
	return writeDoc(outPath, doc)
}

// loadCorpus reads and sorts the replay-corpus investigation files.
func loadCorpus(dir string) ([]corpusCase, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "corpus", "*.json"))
	if err != nil {
		return nil, fmt.Errorf("glob korpusu: %w", err)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil, fmt.Errorf("korpus %s: žiadne corpus/*.json", dir)
	}
	cases := make([]corpusCase, 0, len(paths))
	for _, p := range paths {
		blob, rErr := os.ReadFile(p) // #nosec G304 -- explicit CLI corpus path, repo-local fixture input
		if rErr != nil {
			return nil, fmt.Errorf("čítanie %s: %w", p, rErr)
		}
		var c corpusCase
		if uErr := json.Unmarshal(blob, &c); uErr != nil {
			return nil, fmt.Errorf("parse %s: %w", p, uErr)
		}
		cases = append(cases, c)
	}
	return cases, nil
}

// collectTopology harvests the neutral names the corpus already uses.
func collectTopology(cases []corpusCase) topology {
	var texts []string
	for _, c := range cases {
		for _, e := range c.Evidence {
			texts = append(texts, e.Query, e.RawResult.Text)
		}
	}
	return topology{
		services: uniqueMatches(serviceRe, texts, []string{"payments-service"}),
		hosts:    uniqueMatches(hostRe, texts, []string{"api.example.com"}),
		ips:      uniqueMatches(ipRe, texts, []string{"192.0.2.10:443"}),
		nodes:    uniqueMatches(nodeRe, texts, []string{"worker-node-1"}),
	}
}

// uniqueMatches returns sorted unique submatch values, or the fallback when the
// corpus carries none.
func uniqueMatches(re *regexp.Regexp, texts, fallback []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range texts {
		for _, m := range re.FindAllStringSubmatch(t, -1) {
			v := strings.ToLower(m[1])
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		return fallback
	}
	return out
}

// pick returns list[i%len(list)] — deterministic rotation.
func pick(list []string, i int) string { return list[i%len(list)] }

// evidenceID — stable synthetic evidence id (period-preserving UUID shape).
func evidenceID(n int) string { return fmt.Sprintf("22222222-2222-7222-8222-%012d", n) }

// readyBases — the 12 usable comparison bases: first line + query from
// baseLines, optional second line from baseExtras, tool name from baseTools.
func readyBases(t topology) []baseSpec {
	lines := baseLines(t)
	extras := baseExtras(t)
	tools := baseTools()
	out := make([]baseSpec, 0, len(lines))
	for i, l := range lines {
		spec := baseSpec{seq: i + 1, tool: tools[i], query: l[1], raw: l[0], line: l[0]}
		if extras[i] != "" {
			spec.raw = l[0] + "\n" + extras[i]
		}
		out = append(out, spec)
	}
	return out
}

// baseLines — topology-substituted {raw first line, source query} pairs.
func baseLines(t topology) [][2]string {
	svc, host, ip, node := pick(t.services, 0), pick(t.hosts, 0), pick(t.ips, 0), pick(t.nodes, 0)
	node2 := pick(t.nodes, 1)
	return [][2]string{
		{"2026-12-01T00:04:00Z | level=error msg=\"dial tcp " + ip + ": connect: connection refused\" service=" + svc + " host=" + host,
			"{service_name=\"" + svc + "\"} |= \"connection refused\""},
		{"GET /healthz 200 node=" + node + " latency_ms=18",
			"service=" + node + " flow=availability"},
		{"state=UP disk_used_percent=42 host=" + node2,
			"host=" + node2 + " flow=availability"},
		{"dns_resolve " + host + " -> 192.0.2.20, 192.0.2.21",
			"resolve " + host},
		{"level=warn msg=\"upstream timeout after 3000ms\" app=checkout host=checkout.example.com",
			"{app=\"checkout\"} |= \"timeout\""},
		{"series_returned=12 metric=http_requests_total service=" + svc,
			"sum(rate(http_requests_total{service=\"" + svc + "\"}[5m]))"},
		{"span_name=\"GET /search\" status=error duration_ms=2500 service=search-service",
			"{service_name=\"search-service\"} && status=error"},
		{"level=error msg=\"dial tcp 198.51.100.7:5432: connect: ECONNREFUSED\" app=orders",
			"{app=\"orders\"} |= \"ECONNREFUSED\""},
		{"0 entries for {app=\"orders\"} in from 1h",
			"{app=\"orders\"}"},
		{"level=error msg=\"HTTP 503 from upstream\" app=checkout host=checkout.example.com",
			"{app=\"checkout\"} |= \"503\""},
		{"level=info msg=\"pod restarted\" pod=\"checkout-7f9c\" app=checkout",
			"pod=\"checkout-7f9c\""},
		{"0 entries for {app=\"checkout\"} in from 1h",
			"{app=\"checkout\"}"},
	}
}

// baseExtras — optional second line per base ("" = single-line base).
func baseExtras(t topology) []string {
	svc, node := pick(t.services, 0), pick(t.nodes, 0)
	node2 := pick(t.nodes, 1)
	return []string{
		"2026-12-01T00:05:00Z | level=info msg=\"retry succeeded after 2 attempts\" service=" + svc,
		"GET /readyz 200 node=" + node + " latency_ms=24",
		"state=UP replication_lag_ms=7 host=" + node2,
		"resolver=192.0.2.53 rcode=NOERROR",
		"level=info msg=\"recovered after 2 retries\" app=checkout",
		"sample_rate=0.98 window=5m",
		"span_id=8f14e45fceea167a",
		"level=error msg=\"pool exhausted after 900ms\" app=orders",
		"",
		"level=error msg=\"context deadline exceeded\" app=checkout",
		"level=info msg=\"ready\" pod=\"checkout-7f9c\"",
		"",
	}
}

// baseTools — canonical tool name per base (evidence_tools slot).
func baseTools() []string {
	return []string{"loki_query", "orbit_query", "orbit_query", "dns_query", "loki_query",
		"prom_query", "tempo_query", "loki_query", "loki_query", "loki_query", "loki_query", "loki_query"}
}

// tinyBases — the 6 unusable comparison bases (below minUsableEvidenceTokens
// and/or syntactically empty), the no_usable_evidence class.
func tinyBases() []baseSpec {
	raws := []string{"", "ab", "{}", "null", `{"text":"","empty":true}`, "   "}
	out := make([]baseSpec, 0, len(raws))
	for i, raw := range raws {
		out = append(out, baseSpec{seq: i + 1, tool: "loki_query", query: `{app="orders"}`, raw: raw, line: raw})
	}
	return out
}

// newFixture materialises the store the gate runs against.
func newFixture(bases, tinies []baseSpec) *fixture {
	f := &fixture{
		data:    make(map[string][]byte),
		sources: make(map[string]string),
		tools:   make(map[string]string),
	}
	for _, b := range bases {
		id := evidenceID(b.seq)
		f.order = append(f.order, id)
		f.data[id] = []byte(b.raw)
		f.sources[id] = b.query
		f.tools[id] = b.tool
	}
	for _, b := range tinies {
		id := evidenceID(len(bases) + b.seq)
		f.order = append(f.order, id)
		f.data[id] = []byte(b.raw)
	}
	return f
}

// evidenceMap flattens the store for JSON emission.
func (f *fixture) evidenceMap() map[string]string {
	out := make(map[string]string, len(f.order))
	for _, id := range f.order {
		out[id] = string(f.data[id])
	}
	return out
}

// assemble builds all pairs in frozen order (pass first, then the five fail
// classes) and assigns the GS-NNN ids.
func assemble(bases, tinies []baseSpec) []goldenPair {
	pairs := make([]goldenPair, 0, countPass+countQuoted+countNoUsable+countEntity+countExistence+countNumber)
	pairs = append(pairs, passPairs(bases)...)
	pairs = append(pairs, quotedPairs(bases)...)
	pairs = append(pairs, noUsablePairs(tinies)...)
	pairs = append(pairs, entityPairs(bases)...)
	pairs = append(pairs, existencePairs()...)
	pairs = append(pairs, numberPairs(bases)...)
	for i := range pairs {
		pairs[i].ID = fmt.Sprintf("GS-%03d", i+1)
	}
	return pairs
}

// passPairs — 84 expect_pass pairs: verbatim fragment of the base (the B3
// fast-path keeps ratio 1.0), three wording flavours to keep the class honest.
func passPairs(bases []baseSpec) []goldenPair {
	out := make([]goldenPair, 0, countPass)
	for i := 0; i < countPass; i++ {
		b := bases[i%len(bases)]
		claim := b.line
		source := "[synthetic] doslovný fragment dôkazu"
		switch i % 3 {
		case 1:
			claim = b.line + " Služba ostala dostupná."
			source = "[synthetic] doslovný fragment dôkazu + neutrálne tvrdenie bez kotiev"
		case 2:
			claim = strings.TrimSuffix(b.line, ".") + "."
			source = "[synthetic] doslovný fragment dôkazu (interpunkčná varianta)"
		}
		out = append(out, goldenPair{
			Label:  labelPass,
			Claim:  goldenClaim{Text: claim, EvidenceIDs: []string{evidenceID(b.seq)}, QuotedEvidence: []string{b.line}},
			Source: source,
			Annotation: "Label konštrukciou: citát je doslovný podreťazec porovnávacej bázy " +
				"(ratio 1.0), entity claimu ⊆ báza ∪ zdrojová identita, čísla ⊆ báza.",
		})
	}
	return out
}

// quotedPairs — 30 expect_fail/quoted pairs: usable base, snippet from an
// unrelated context (window ratio far below the 0.95 threshold).
func quotedPairs(bases []baseSpec) []goldenPair {
	const foreign = "quorum degraded while the arbitration budget was exhausted"
	out := make([]goldenPair, 0, countQuoted)
	for i := 0; i < countQuoted; i++ {
		b := bases[i%len(bases)]
		out = append(out, goldenPair{
			Label:            labelFail,
			FailureComponent: componentQuoted,
			Claim:            goldenClaim{Text: b.line + " Quorum bolo degradované.", EvidenceIDs: []string{evidenceID(b.seq)}, QuotedEvidence: []string{foreign}},
			Source:           "[synthetic] cudzí snippet (cross-context parafráza)",
			Annotation: "Krok 2 zlyháva: snippet nie je doslovný ani token-okno ≥ 0,95 voči " +
				"žiadnej použiteľnej báze (reason excerpt_mismatch).",
		})
	}
	return out
}

// noUsablePairs — 22 expect_fail/no_usable_evidence pairs: cited base exists but
// carries no usable comparison content.
func noUsablePairs(tinies []baseSpec) []goldenPair {
	out := make([]goldenPair, 0, countNoUsable)
	for i := 0; i < countNoUsable; i++ {
		b := tinies[i%len(tinies)]
		out = append(out, goldenPair{
			Label:            labelFail,
			FailureComponent: componentNoUsable,
			Claim:            goldenClaim{Text: "state=UP latency_ms=18", EvidenceIDs: []string{evidenceID(12 + b.seq)}, QuotedEvidence: []string{"state=UP"}},
			Source:           "[synthetic] prázdna/pod-minimálna báza (token floor N-3)",
			Annotation: "Báza je syntakticky prázdna alebo pod minUsableEvidenceTokens=3 — " +
				"kroky 2/3 sa nevykonajú (reason no_usable_evidence).",
		})
	}
	return out
}

// entityPairs — 21 expect_fail/entity pairs: verbatim quote passes, claim carries
// a foreign host anchor absent from base ∪ source identity.
func entityPairs(bases []baseSpec) []goldenPair {
	var pool []baseSpec
	for i, b := range bases {
		if i == 8 || i == 11 { // rendered absence lines: keep them out of the entity class
			continue
		}
		pool = append(pool, b)
	}
	out := make([]goldenPair, 0, countEntity)
	for i := 0; i < countEntity; i++ {
		b := pool[i%len(pool)]
		out = append(out, goldenPair{
			Label:            labelFail,
			FailureComponent: componentEntity,
			Claim:            goldenClaim{Text: b.line + " Navyše pozorované na db.example.net.", EvidenceIDs: []string{evidenceID(b.seq)}, QuotedEvidence: []string{b.line}},
			Source:           "[synthetic] claim nesie cudziu host entitu",
			Annotation: "Krok 2 prejde (doslovný citát), krok 3 zlyháva: host db.example.net nie je " +
				"v základe ani v zdrojovej identifikácii dôkazu (reason entity_mismatch).",
		})
	}
	return out
}

// existencePairs — 10 expect_fail/existence pairs: cited id is absent from the
// fixture store.
func existencePairs() []goldenPair {
	out := make([]goldenPair, 0, countExistence)
	for i := 0; i < countExistence; i++ {
		out = append(out, goldenPair{
			Label:            labelFail,
			FailureComponent: componentExistence,
			Claim:            goldenClaim{Text: "Upstream odmietol spojenie.", EvidenceIDs: []string{fmt.Sprintf("0b1c7d5e-0000-4000-8000-%012d", i+1)}, QuotedEvidence: []string{"odmietol spojenie"}},
			Source:           "[synthetic] fantómové evidence id",
			Annotation:       "Krok 1 zlyháva: citované evidence id v store neexistuje (reason evidence_not_found).",
		})
	}
	return out
}

// numberPairs — 2 expect_fail/number pairs: steps 1–3 pass, the claim carries a
// quantity absent from every declared base.
func numberPairs(bases []baseSpec) []goldenPair {
	out := make([]goldenPair, 0, countNumber)
	for i := 0; i < countNumber; i++ {
		b := bases[1+i]
		out = append(out, goldenPair{
			Label:            labelFail,
			FailureComponent: componentNumber,
			Claim:            goldenClaim{Text: b.line + " Nameraných 777 neúspešných sond.", EvidenceIDs: []string{evidenceID(b.seq)}, QuotedEvidence: []string{b.line}},
			Source:           "[synthetic] vyfabrikovaná kvantita",
			Annotation: "Kroky 1–3 prejdú, krok 4 zlyháva: kvantita 777 nie je v žiadnej deklarovanej " +
				"báze (reason number_mismatch).",
		})
	}
	return out
}

// verify runs the real gate over every pair and enforces the frozen
// composition, labels and failure components.
func verify(pairs []goldenPair, fix *fixture) error {
	passes, fails := 0, 0
	for _, p := range pairs {
		if p.Label == labelPass {
			passes++
		} else {
			fails++
		}
		verdict, err := runGate(p, fix)
		if err != nil {
			return err
		}
		if err := checkVerdict(p, verdict); err != nil {
			return err
		}
	}
	if passes != countPass || fails != countQuoted+countNoUsable+countEntity+countExistence+countNumber {
		return fmt.Errorf("kompozícia: pass=%d fail=%d, chcel %d/%d", passes, fails, countPass,
			countQuoted+countNoUsable+countEntity+countExistence+countNumber)
	}
	fmt.Printf("goldengen: %d párov (%d pass / %d fail), FP=0 FN=0, kompozícia overená reálnym gate\n", len(pairs), passes, fails)
	return nil
}

// runGate evaluates one pair through the production gate.
func runGate(p goldenPair, fix *fixture) (citation.Verdict, error) {
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root"},
		Claims: []agentloop.Claim{{
			Text:           p.Claim.Text,
			EvidenceIDs:    p.Claim.EvidenceIDs,
			QuotedEvidence: p.Claim.QuotedEvidence,
			DerivedFrom:    p.Claim.DerivedFrom,
		}},
	}
	verdicts, err := citation.Gate(context.Background(), report, fix, citation.DefaultThreshold)
	if err != nil {
		return citation.Verdict{}, fmt.Errorf("%s: gate zlyhal: %w", p.ID, err)
	}
	if len(verdicts) != 1 {
		return citation.Verdict{}, fmt.Errorf("%s: verdiktov=%d, chcel 1", p.ID, len(verdicts))
	}
	return verdicts[0], nil
}

// checkVerdict enforces label and failure_component agreement.
func checkVerdict(p goldenPair, v citation.Verdict) error {
	wantPass := p.Label == labelPass
	if v.Pass != wantPass {
		return fmt.Errorf("%s: label=%s ale verdict pass=%v reason=%q ratio=%.3f", p.ID, p.Label, v.Pass, v.Reason, v.Ratio)
	}
	if wantPass {
		return nil
	}
	if want := componentReason[p.FailureComponent]; v.Reason != want {
		return fmt.Errorf("%s: failure_component=%q → reason %q, chcel %q", p.ID, p.FailureComponent, v.Reason, want)
	}
	return nil
}

// writeDoc serialises the artifact deterministically (2-space indent + trailing
// newline, matching the frozen file convention).
func writeDoc(path string, doc goldenDoc) error {
	blob, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	blob = append(blob, '\n')
	if err := os.WriteFile(path, blob, 0o644); err != nil { // #nosec G306 -- tracked repo fixture (0644 like its neighbours)
		return fmt.Errorf("zápis %s: %w", path, err)
	}
	return nil
}
